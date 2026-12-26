package ingest

import (
	"net"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Address is where an input is read from — structured fields, mirroring
// internal/config's #Address, because a URL is one opaque leaf nothing can
// validate.
//
// It carries no credential and never will. A #SecretRef in the document is
// resolved by the composition root and handed to the transport that needs it, so
// an SRT passphrase and an eRTMP stream key do not exist in this struct at all —
// which is what makes String() below safe to put in a log line and in
// api.SourceInfo.Endpoint without a redaction pass somebody has to remember
// (OPS-5, DRM-8).
type Address struct {
	Transport string

	// Host and Port are the udp, rtp and SRT-caller fields. A listener-mode SRT
	// input, an eRTMP publish and a CMAF-Ingest POST have neither: their
	// listener is node-level and their peer is learnt at connect.
	Host string
	Port int

	// Interface is the interface the multicast join happens on (ING-3). On a host
	// with more than one route the default is usually the wrong one.
	Interface string

	// AllowSources is an optional source allowlist. Anyone on the segment can
	// inject into a group, so a source that can be named should be — and when one
	// is, the join becomes source-specific and the kernel does the filtering.
	AllowSources []string

	// Mode is SRT's direction, "listener" or "caller" (ING-4), and StreamID is
	// the key a listener-mode connection is routed by.
	Mode     string
	StreamID string

	// Latency is SRT's TSBPD delay.
	Latency time.Duration

	// App is Enhanced RTMP's application name (ING-5) — the half of the routing
	// pair that is not a secret. The other half is a #SecretRef and is not here.
	App string

	// Republish is what a second publisher on one routing key does: "refuse"
	// keeps the incumbent, "replace" hands the channel over (MEDIA-2).
	Republish string

	// Path is the CMAF-Ingest URL path prefix this input receives on (ING-14).
	Path string

	// URL, MaxBandwidth and AllowHosts are hls-pull's (ING-15, ADR-0015): the
	// master playlist, the cap on a video rendition's BANDWIDTH in b/s (0 is
	// none), and the hosts besides the master's own a request may go to. The
	// loader refuses a URL carrying userinfo, so it holds no credential either.
	URL          string
	MaxBandwidth int
	AllowHosts   []string
}

// String renders the address the way a log line and a SourceInfo endpoint want
// it, per transport.
//
// It renders per transport because a single rendering was already wrong for
// three of the five. branch's logger is built once, at construction, from this
// string, and emit's Detail and Describe both read it — so a listener-mode SRT
// input, an eRTMP app and a CMAF-Ingest path, none of which has a configured
// host or port, would have spent the life of the channel logging "srt://:0" and
// serving it on /api/streams as the endpoint. The peer is learnt at connect; what
// the document declared is the routing key, so the routing key is what this
// renders.
//
// No branch of it can render a credential, because Address does not carry one.
func (a Address) String() string {
	switch a.Transport {
	case TransportSRT:
		if a.Mode == "listener" {
			// The streamid is the whole of what routes a connection here, and
			// it is not a secret: the passphrase is, and it is a #SecretRef the
			// composition root resolves.
			return a.Transport + "://" + a.StreamID
		}
	case TransportERTMP:
		// The app and never the stream key (OPS-5).
		return a.Transport + "://" + a.App
	case TransportCMAFIngest:
		return a.Transport + "://" + a.Path
	case TransportHLSPull:
		// The master's host and path, and never its query, which is where an
		// origin's token would ride.
		return a.Transport + "://" + shownURL(a.URL)
	}
	return a.Transport + "://" + net.JoinHostPort(a.Host, strconv.Itoa(a.Port))
}

// shownURL renders a URL without its userinfo and its query, which is where a
// credential or an origin's token would ride (OPS-5).
func shownURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Opaque != "" {
		return "(an address that does not parse)"
	}
	return u.Host + u.EscapedPath()
}

// endpoint is the address as /api/streams shows it: String(), except an
// hls-pull master, which is its host alone, since an origin's token can ride in
// its path (the user's D-2538-1). The logs keep String()'s host and path.
func (a Address) endpoint() string {
	if a.Transport != TransportHLSPull {
		return a.String()
	}
	return MastersAsHosts(a.String(), a.URL)
}

// MastersAsHosts is text as /api/streams shows it: each of these hls-pull
// masters, wherever text names it with its path, as an address or as a URI, is
// its host alone, as endpoint shows it (the user's D-2538-1 on #2538). A
// channel's reason passes through it; the logs keep the path.
func MastersAsHosts(text string, masters ...string) string {
	shown := make([]string, 0, len(masters))
	for _, master := range masters {
		shown = append(shown, shownURL(master))
	}
	// The longest first, so that a master whose path extends another's is not
	// left with its tail.
	slices.SortFunc(shown, func(a, b string) int { return len(b) - len(a) })
	for _, master := range shown {
		host, _, _ := strings.Cut(master, "/")
		text = strings.ReplaceAll(text, master, host)
	}
	return text
}

// PeerAddr is the address an SRT allowSources entry or a peer names: an exact
// IP address, with an optional port dropped, IPv6 bracketed or not, and
// IPv4-in-IPv6 unmapped so the two spellings of one IPv4 peer are one value.
// Anything else — a CIDR prefix, a host name — is an error: the allowlist names
// exact addresses and resolves nothing (#513).
//
// Exported because internal/config refuses an entry this does not parse, and
// the loader and the accept path must read an entry the same way.
func PeerAddr(entry string) (netip.Addr, error) {
	host := entry
	if h, _, err := net.SplitHostPort(entry); err == nil {
		host = h
	} else if inner, bracketed := strings.CutPrefix(entry, "["); bracketed {
		if h, closed := strings.CutSuffix(inner, "]"); closed {
			host = h
		}
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return netip.Addr{}, err
	}
	return addr.Unmap(), nil
}
