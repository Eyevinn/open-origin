package ingest

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Eyevinn/hls-m3u8/m3u8"
	"github.com/Eyevinn/mp4ff/mp4"

	"github.com/Eyevinn/open-origin/internal/demux"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// hls-pull: the one input the node pulls rather than is pushed (ING-15,
// ADR-0015). It reads an origin's master playlist, binds each declared track to
// a rendition by URI substring, follows each bound track's media playlist from
// its newest listed segment, fetches the EXT-X-MAP header and every new
// segment, and hands the bytes to the CMAF-Ingest door's decode path
// (decodeItem), so a fetched fragment meets the door's box bounds, refusals and
// unit building.
//
// # What is decided where
//
//   - The first read (ReadFirst) is the composition root's: it selects the
//     declared tracks the cap and the AUDIO groups take, and reads the source's
//     segment duration, before the channel is admitted (#1248, the lead's
//     decisions 1 and 2, and O2). A session therefore pulls every track it is
//     given and binds it again only to find its playlist.
//   - The join is the newest listed segment (an audio track's first in a
//     session is at its video's first position, withVideo), and reloads follow the bridge's
//     pacing: the newest segment's PDT plus twice its EXTINF after a load that
//     found one, half the target duration after one that did not, clamped to
//     [0, T] (ADR-0015, "Pulling"; hack/cmafposter/bridge.go).
//   - A request for a segment still in time is bounded by its position's
//     deadline alone (the user's decision on #1325), and a failed attempt is
//     retried every T/2 until that deadline (decision 4); one already past its
//     deadline has its headers within T/2 and the whole within T (#1286,
//     below). A playlist request has the whole of it within T and no bound on
//     its headers alone, the bridge's bound (the user's decision on #1327).
//     Either, with no headers after T/2, is sent again on a new connection
//     beside the first, the first to succeed used and the other cancelled and
//     logged: a hung request on the shared connection otherwise costs its
//     position (the user's decision of 2026-10-30, after the hls-pull
//     pre-trials). Before T is known, every request is bounded by 8 s,
//     whatever a CMAF-Ingest door declares (#2677), and a failure retried
//     after the branch's redial delay (decision 9).
//   - A position's deadline is d·(N+1) plus the 2·d grace on the
//     hls-program-date-time anchor, N from the segment's PDT. Elsewhere, or with
//     no PDT, it is the instant the segment was first listed plus 2·EXTINF, on
//     the node's clock only: arrival-time does not trust the source's clock, so
//     its PDT is never read there (the lead's O3, revised for B1).
//   - A segment that completes after its deadline is decoded and its units
//     counted on the hls-pull edge, never offered (decision 6); one whose
//     deadline passed before its first request is requested once, its
//     headers within T/2 and the whole within T, after the load's segments still in time, and counted
//     there too (#1286). One the origin never
//     served is counted on open_origin_pull_fetch_failures_total per failed
//     request (decision 5) and costs its position, which concealment or the
//     filler covers. Nothing here re-anchors. A segment lying wholly on media
//     the track already offered, a backward step's overlap, given up at its
//     deadline is expected: its units would be dropped as overlap anyway, so
//     the attempt that gives it up is not counted and nothing is said (#1361).
//   - On the PDT anchor, every video segment is placed by itself, with nothing
//     carried from the segments before it (the user's decision of 2026-10-23 on
//     #1314, ADR-0015 behaviour 2). A video segment's position is PDT / d: within
//     R, the PDT text's printed resolution plus one tick, of a whole d it is
//     placed on that d, and otherwise refused pdt-off-grid. An audio segment is
//     placed at its own offset, PDT − tfdt, moved by what its session's latest
//     placed video was moved, the one thing carried (ADR-0015's 2026-11-25
//     amendment, #2354). A PDT off the track's own ticks is refused
//     pdt-off-grid on either (the user's (b) on #1249). The units after a
//     segment's first keep their tfdt spacing. A step is told to the timeline
//     when a segment's offset differs by more than the larger R of the two from
//     the one placed before it in media-sequence order, which moves nothing; a
//     segment fetched after a later one (#1286's late ones) tells nothing. A
//     segment listed with no PDT takes the nearest stamped one's before it in
//     the same read plus the EXTINFs between, its R grown by half each EXTINF's
//     printed resolution and capped at d/2 (#2360); with no stamp before it in
//     the read it is refused pdt-missing unfetched.
//   - Media follows PDT and nothing re-anchors: a forward step leaves its
//     positions to the filler, which the channel fills on the step told
//     (internal/channel's fillStep), and a backward one's units for media the
//     track already offered are dropped and counted on the hls-pull edge, until
//     the media passes what was offered. Only the input carrying the channel
//     tells its steps (Composite's withPDTOf).
//   - Idle is per track (ADR-0015, "Idle and loss"): a track the origin served
//     nothing for 3·T, T its EXT-X-TARGETDURATION, is counted
//     refusals{reason="idle"} once per silence and joins its playlist again at
//     the newest segment. A refused segment, pdt-off-grid included, was served.
//     When every track is idle the input is reported SourceLost,
//     "playlist.unreachable", and when a track delivers again
//     SourceReconnected, "playlist.recovered"; the session is never torn down
//     for it.
//   - A trun whose samples disagree with the segment's EXTINF by more than
//     EXTINF's printed resolution is placed by the sample table and named once
//     per track (decision 7).
//
// # The host rule
//
// Every request and every redirect hop goes to the master's scheme and host, at
// any port, or to an allowHosts entry on the master's scheme; anything else is
// refused host-not-allowed (ADR-0015, "The outbound-request policy"). An entry
// with a leading dot (".example.com") admits that domain's subdomains, not the
// domain itself, as NO_PROXY does (#2357). The master's renditions resolve
// against the URL its final response came from, after every redirect hop (RFC
// 3986 section 5.1.3, #2357). The
// environment's proxy is never read (decision 8), so the rule judges the host
// the node actually connects to.
//
// # Bounds (ING-12)
//
// Every object fetched is held to the door's per-fragment budget, 16 MiB, and
// a media playlist's segment count to the input's PlaylistEntries before the
// parser sees it (decision 3). hls-m3u8 v0.7.0 reads a line of any length, so a
// byte bound per line would bound nothing it does not already.

// TransportHLSPull is the transport name, as the schema spells it (input.cue's
// #Address disjunction).
const TransportHLSPull = "hls-pull"

// HLSPullEdge is the open_origin_dropped_units_total edge an hls-pull input
// counts on: a segment that completed after its position's deadline, decoded
// and never offered, and what a closing session still held. A segment never
// fetched has no units and is not counted here (decision 6 on #1248).
const HLSPullEdge = TransportHLSPull

// The refusals an hls-pull input adds to open_origin_ingest_refusals_total
// {transport="hls-pull"} (ADR-0015, "Names"). Its segments reuse the door's
// reasons.
const (
	// RefusedHostNotAllowed is a request or redirect hop to a host the rule
	// does not admit.
	RefusedHostNotAllowed = "host-not-allowed"

	// RefusedPlaylistTooLarge is a playlist over the object budget, or a media
	// playlist listing more segments than the input's PlaylistEntries, which
	// names the window that would admit them (#2362).
	RefusedPlaylistTooLarge = "playlist-too-large"

	// RefusedPlaylistMalformed is a playlist the parser refused, or one of the
	// other kind than the one asked for.
	RefusedPlaylistMalformed = "playlist-malformed"

	// RefusedNoRenditionUnderCap is a selection the cap leaves without a
	// declared video track, or without any track.
	RefusedNoRenditionUnderCap = "no-rendition-under-cap"

	// RefusedRenditionUnknown and RefusedRenditionAmbiguous are a declared
	// track's rendition substring matching no rendition of its kind, or more
	// than one (the first read's, ADR-0015).
	RefusedRenditionUnknown   = "rendition-unknown"
	RefusedRenditionAmbiguous = "rendition-ambiguous"

	// RefusedExtinfUnequal is a first read whose selected video renditions do
	// not list one EXTINF (PRD F6a).
	RefusedExtinfUnequal = "extinf-unequal"

	// RefusedSegmentDurationOffGrid is a written segmentDuration that does not
	// divide the source's (PRD F6a).
	RefusedSegmentDurationOffGrid = "segment-duration-off-grid"

	// RefusedPDTMissing is a segment listed with no EXT-X-PROGRAM-DATE-TIME,
	// and no stamped segment before it in the same read to derive one from
	// (#2360), on the hls-program-date-time anchor (PRD F8), refused unfetched.
	RefusedPDTMissing = "pdt-missing"

	// RefusedPDTOffGrid is a segment whose PDT is not a whole number of the
	// track's ticks within the PDT text's printed resolution, or, on a video
	// track, not within R of a whole number of d, R that resolution plus one
	// tick (PRD F7; the user's (b) on #1249, and #1314); or a video rendition
	// moved onto the grid otherwise than another at the same position (#2354).
	RefusedPDTOffGrid = "pdt-off-grid"
)

// What an hls-pull input's SourceLost and SourceReconnected carry as their
// Detail (ADR-0015, "Names"): the user's event names, so the input-loss
// detector runs on them unchanged and an operator reads which fact it was.
const (
	PlaylistUnreachable = "playlist.unreachable"
	PlaylistRecovered   = "playlist.recovered"
)

// eventDetail is a branch event's Detail: the input's address, or on an
// hls-pull input's loss and recovery the event's name.
func eventDetail(address Address, kind api.SourceEventKind) string {
	switch {
	case address.Transport != TransportHLSPull:
	case kind == api.SourceLost:
		return PlaylistUnreachable
	case kind == api.SourceReconnected:
		return PlaylistRecovered
	}
	return address.String()
}

// PullSpec is what one hls-pull input is told of its document and its channel
// (InputSpec.Pull).
type PullSpec struct {
	// Renditions is each track's rendition substring: a track binds to the
	// rendition whose URI contains it.
	Renditions map[api.TrackID]string

	// PlaylistEntries is the most segments the input's media playlist may list:
	// the channel's window over its d, plus the three of the live-edge rule (the
	// user's bound, #1248), with d the loader's 1 s floor while the source's is
	// unread. Zero bounds nothing.
	PlaylistEntries int

	// SegmentDuration is the channel's d, or zero while the first read has not
	// read it, so a refusal can name the window that would admit what a playlist
	// lists (#2362). It is not CompositeOptions.SegmentDuration, which is zero on
	// every channel whose anchor inherits no timeline.
	SegmentDuration time.Duration
}

// PullOptions is what a channel's hls-pull inputs share (CompositeOptions.Pull).
type PullOptions struct {
	// PDT is told every transition an input's PDT makes on the
	// hls-program-date-time anchor, for the channel's timeline (#1249). Nil
	// tells nothing.
	PDT *PDTFacts

	// ReferenceVideo is the channel's timing reference track, the timing
	// stage's: the declared reference, else the first video track declared. An
	// input on the hls-program-date-time anchor reports each track's move off its
	// own PDT against this one's (#2356). Empty reports none.
	ReferenceVideo api.TrackID

	// moves is the channel's track moves those inputs record, one per start
	// (Composite). Nil reports none.
	moves *trackMoves
}

// PDTFact is one transition of a pulled track's PDT: a step of its offset, or
// its PDT going missing. The channel appends it to its timeline as
// api.PDTOffsetChanged or api.PDTMissing under the Configuration it runs, which
// the input does not know.
type PDTFact struct {
	Track api.TrackID

	// Missing is a PDT gone missing; otherwise the fact is a step.
	Missing bool

	// Position and Step are a step's: the first grid position at the new offset
	// and how far it moved.
	Position int64
	Step     time.Duration

	At time.Time
}

// PDTFacts carries an hls-pull input's PDT transitions beside the media to the
// channel that records them, as Resumptions carries a resumption: the stage
// between them is frozen (api.IngestSource), and the facts are a handful per
// fault, never per segment.
type PDTFacts struct {
	mu   sync.Mutex
	held []PDTFact
	told atomic.Bool // held is not empty, so a Take with nothing told takes no lock

	// to is the channel's facts when this is one input's view of them, which
	// passes a fact on only while carrying says the input carries the channel:
	// a hot standby's facts are discarded as its units are (Composite).
	to       *PDTFacts
	carrying func() bool
}

// carries reports whether this view's input carries the channel: a nil
// PDTFacts carries nothing, and the channel's own facts are carried.
func (p *PDTFacts) carries() bool {
	return p != nil && (p.to == nil || p.carrying())
}

// Add tells one fact; a nil PDTFacts tells nothing.
func (p *PDTFacts) Add(fact PDTFact) {
	if p == nil {
		return
	}
	if p.to != nil {
		if p.carrying() {
			p.to.Add(fact)
		}
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.held = append(p.held, fact)
	p.told.Store(true)
}

// Take returns the facts told since the last Take, in the order told. The
// channel asks once per unit, so one with nothing told costs an atomic load.
func (p *PDTFacts) Take() []PDTFact {
	if p == nil || !p.told.Load() {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	held := p.held
	p.held = nil
	p.told.Store(false)
	return held
}

// What open_origin_pull_fetch_failures_total counts a failed request under: its
// object, and why the origin did not serve it, closed sets both (ADR-0015).
const (
	FetchedPlaylist = "playlist" // a master or a media playlist
	FetchedSegment  = "segment"  // a media segment, or the EXT-X-MAP header it needs

	FetchHTTP4xx  = "http-4xx" // any answer that is not a success and not a 5xx
	FetchHTTP5xx  = "http-5xx"
	FetchTimeout  = "timeout" // its headers or its body past its bound
	FetchConnect  = "connect" // no answer: DNS, refused, reset, TLS
	maxRedirects  = 10        // Go's own default, kept with the rule applied at each hop
	pullUserAgent = "open-origin"
)

// hlsPullCaller is a follower as the shared decode path knows it.
var hlsPullCaller = itemCaller{named: "an hls-pull", judgesLateness: true}

// What open_origin_pull_hedges_total counts a hedged request under, its outcome:
// which of its two requests answered, a closed set (ADR-0015).
const (
	HedgeFresh   = "fresh"   // the one sent again on a new connection
	HedgeShared  = "shared"  // the first, on the shared connection, late
	HedgeNeither = "neither" // both failed: the first one's failure is counted
)

// pullRequestBound is decision 9's bound on a request made before the
// playlist's target duration is known: listeners.cmafIngest.sourceIdleTimeout's
// schema default, "the one configured bound for an input said nothing". It does
// not follow a declared door's sourceIdleTimeout: that is the door's, and an
// hls-pull input is not behind it (#2677, group D).
const pullRequestBound = 8 * time.Second

// errFetchFailed is one request the origin did not serve.
type errFetchFailed struct{ object, reason, detail string }

func (e *errFetchFailed) Error() string {
	return fmt.Sprintf("ingest: an hls-pull %s fetch failed (%s): %s", e.object, e.reason, e.detail)
}

// RefusedReason is the refusal reason an error carries, for a caller outside
// this package that counts it: the composition root's first read.
func RefusedReason(err error) (string, bool) {
	var refused *errIngestRefused
	if errors.As(err, &refused) {
		return refused.reason, true
	}
	return "", false
}

// shownURI is an origin's URI as a refusal detail or a log line prints it:
// scheme://host/path, with no userinfo, query or fragment, since a query can
// carry a signed token (the lead's N4 on #1248).
func shownURI(u *url.URL) string { return u.Scheme + "://" + u.Host + u.EscapedPath() }

// shown is a URI this input fetches as a fetch detail or a refusal prints it
// (the user's decisions on #2405): its relative form, then the configured
// master in parentheses. The master's own request is the master alone.
func (p *puller) shown(u *url.URL) string {
	if u.String() == p.master.String() {
		return shownURI(p.master)
	}
	return p.relative(u) + " (master " + shownURI(p.master) + ")"
}

// relative is a URI this input fetches as a log line's url or object prints it,
// beside a master key (the user's decisions on #2405): its path relative to the
// URL the master was read from, after its redirect hops, so that a token a CDN
// carries in its path is never printed. One on another host is printed whole,
// as shownURI shows it, as the playlist printed it, a token in its path
// included: a known limit (docs/user-guide.md).
func (p *puller) relative(u *url.URL) string {
	base := p.base
	if base == nil {
		base = p.master
	}
	if u.Scheme != base.Scheme || u.Host != base.Host {
		return shownURI(u)
	}
	from := strings.Split(base.EscapedPath(), "/")
	from = from[:len(from)-1] // the master's directory
	to := strings.Split(u.EscapedPath(), "/")
	common := 0
	for common < len(from) && common < len(to)-1 && from[common] == to[common] {
		common++
	}
	return strings.Repeat("../", len(from)-common) + strings.Join(to[common:], "/")
}

// shownAt is a playlist's reference as shown shows it once resolved against
// the playlist that names it, or as shownReference shows it when it does not
// parse.
func (p *puller) shownAt(playlist *url.URL, reference string) string {
	if u, err := playlist.Parse(reference); err == nil {
		return p.shown(u)
	}
	return shownReference(reference)
}

// shownReference is a playlist's reference as the playlist printed it, up to
// its query or fragment.
func shownReference(reference string) string {
	shown, _, _ := strings.Cut(reference, "?")
	shown, _, _ = strings.Cut(shown, "#")
	return shown
}

// refusePull is refuse, naming hls-pull rather than the door (the lead's N3
// on #1248).
func refusePull(reason, format string, args ...any) error {
	return &errIngestRefused{reason: reason, detail: fmt.Sprintf(format, args...), transport: TransportHLSPull}
}

// hostRule is ADR-0015's request rule for one input.
type hostRule struct {
	scheme  string
	hosts   map[string]bool
	domains []string // a leading-dot entry, ".example.com": its subdomains (#2357)
}

func newHostRule(master *url.URL, allow []string) hostRule {
	rule := hostRule{scheme: master.Scheme, hosts: map[string]bool{hostKey(master.Hostname()): true}}
	for _, entry := range allow {
		if key := hostKey(entry); strings.HasPrefix(key, ".") && len(key) > 1 {
			rule.domains = append(rule.domains, key)
			continue
		}
		rule.hosts[hostKey(strings.TrimSuffix(strings.TrimPrefix(entry, "["), "]"))] = true
	}
	return rule
}

// hostKey is a host name as the rule compares it: case folded, as a host is
// case-insensitive (RFC 3986 section 3.2.2), and one trailing dot trimmed, as
// the absolute name is the same host (#1615).
func hostKey(host string) string { return strings.TrimSuffix(strings.ToLower(host), ".") }

func (r hostRule) check(u *url.URL) error {
	host := hostKey(u.Hostname())
	if u.Scheme != r.scheme || !(r.hosts[host] || slices.ContainsFunc(r.domains, func(domain string) bool {
		return strings.HasSuffix(host, domain)
	})) {
		return refusePull(RefusedHostNotAllowed,
			"%s://%s is neither the master playlist's host on its scheme nor an allowHosts entry",
			u.Scheme, u.Host)
	}
	return nil
}

// puller is one input's HTTP side: the client, its rule and its master. fresh
// is the client a hedge is sent on: a new connection for every request. base is
// the URL the master was read from, set by readMaster before any other request.
type puller struct {
	master    *url.URL
	base      *url.URL
	rule      hostRule
	transport *http.Transport
	client    *http.Client
	fresh     *http.Client
}

// pullerMade, when set, sees each puller newPuller builds: the tests' read of
// the pool a session's caller sized (#1812).
var pullerMade func(*puller)

// newPuller builds the puller of an input of tracks tracks. Each track's
// follower has one request on the shared connections at a time, so the pool
// keeps one idle connection per track and a round of fetches reuses them
// rather than opening new ones (#1616).
func newPuller(address Address, tracks int) (*puller, error) {
	master, err := url.Parse(address.URL)
	if err != nil || !master.IsAbs() || master.Host == "" {
		// The loader refuses it (checkPull), so a started input never reaches it.
		return nil, fmt.Errorf("ingest: an hls-pull input's url %q is not an absolute URL", shownURL(address.URL))
	}
	rule := newHostRule(master, address.AllowHosts)
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil // decision 8: the rule judges the host connected to
	transport.MaxIdleConnsPerHost = tracks
	redirect := func(next *http.Request, via []*http.Request) error {
		if len(via) >= maxRedirects {
			return fmt.Errorf("stopped after %d redirects", len(via))
		}
		return rule.check(next.URL)
	}
	fresh := transport.Clone()
	fresh.DisableKeepAlives = true
	p := &puller{master: master, rule: rule, transport: transport,
		client: &http.Client{Transport: transport, CheckRedirect: redirect},
		fresh:  &http.Client{Transport: fresh, CheckRedirect: redirect}}
	if pullerMade != nil {
		pullerMade(p)
	}
	return p, nil
}

func (p *puller) close() { p.transport.CloseIdleConnections() }

// hedge is what hedged did: whether it sent the request again, which request
// answered (one of the Hedge* words), and how long after the hedge was sent.
type hedge struct {
	sent bool
	won  string
	took time.Duration
}

// request is one object asked of the origin: where it is, which object it is,
// its response headers within headers (no bound of their own when zero), the
// whole of it by deadline, and the reason a body over defaultFragmentBudget is
// refused under.
type request struct {
	target   *url.URL
	object   string
	headers  time.Duration
	deadline time.Time
	tooLarge string
}

// hedged is the request on the shared connection, and, when the response's
// headers have not come after the clock's after, the same request sent again on
// a new connection beside it: the first to succeed is used and the other
// cancelled. The shared one's failure is returned when both fail, or at once
// when the origin answered it with one. A request with a headers bound of its
// own, or a zero after, is not hedged.
func (p *puller) hedged(ctx context.Context, ask request, after time.Duration, clock timing.Scheduler) (
	[]byte, hedge, error) {

	if after <= 0 || ask.headers > 0 {
		body, _, err := p.send(ctx, p.client, ask, nil)
		return body, hedge{}, err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	type result struct {
		body  []byte
		err   error
		fresh bool
	}
	results := make(chan result, 2)
	answered := make(chan struct{})
	var once sync.Once
	go func() {
		body, _, err := p.send(ctx, p.client, ask, func() { once.Do(func() { close(answered) }) })
		results <- result{body: body, err: err}
	}()
	ticker := clock.NewTicker(after)
	defer ticker.Stop()
	select {
	case r := <-results:
		return r.body, hedge{}, r.err
	case <-answered:
		r := <-results
		return r.body, hedge{}, r.err
	case <-ticker.Ticks():
	}
	sent := clock.Now()
	go func() {
		body, _, err := p.send(ctx, p.fresh, ask, nil)
		results <- result{body: body, err: err, fresh: true}
	}()
	var shared error
	for range 2 {
		r := <-results
		if r.err == nil {
			return r.body, hedge{sent: true, won: map[bool]string{true: HedgeFresh, false: HedgeShared}[r.fresh],
				took: clock.Since(sent)}, nil
		}
		if !r.fresh {
			shared = r.err
			select {
			case <-answered:
				// The origin answered the shared request, late: its failure stands, as unhedged.
				return nil, hedge{sent: true, won: HedgeNeither, took: clock.Since(sent)}, shared
			default:
			}
		}
	}
	return nil, hedge{sent: true, won: HedgeNeither, took: clock.Since(sent)}, shared
}

// resolve is a playlist's reference against the playlist that named it.
func resolve(base *url.URL, reference string) (*url.URL, error) {
	at, err := base.Parse(reference)
	if err != nil {
		return nil, refusePull(RefusedPlaylistMalformed, "a playlist names %q, which is not a URI",
			shownReference(reference))
	}
	return at, nil
}

// get fetches one object: its response headers within headers (no bound of
// their own when zero), the whole of it by deadline, at most
// defaultFragmentBudget bytes, refused as tooLarge past it.
func (p *puller) get(ctx context.Context, target *url.URL, object string, headers time.Duration,
	deadline time.Time, tooLarge string) ([]byte, error) {

	body, _, err := p.send(ctx, p.client, request{target: target, object: object, headers: headers,
		deadline: deadline, tooLarge: tooLarge}, nil)
	return body, err
}

// send is the request on client, calling answered, when it is not nil, once the
// final response's headers have come. It returns the body and the URL the final
// response came from, after any redirect hops.
func (p *puller) send(ctx context.Context, client *http.Client, ask request, answered func()) (
	[]byte, *url.URL, error) {
	target, object, headers, deadline, tooLarge := ask.target, ask.object, ask.headers, ask.deadline, ask.tooLarge

	if err := p.rule.check(target); err != nil {
		return nil, nil, err
	}
	bounded, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	var late atomic.Bool
	stop := func() bool { return true }
	if headers > 0 {
		timer := time.AfterFunc(headers, func() { late.Store(true); cancel() })
		defer timer.Stop()
		stop = timer.Stop
	}

	shown := p.shown(target)
	request, err := http.NewRequestWithContext(bounded, http.MethodGet, target.String(), nil)
	if err != nil { // the target's String() does not parse again; err would quote its query
		return nil, nil, refusePull(RefusedPlaylistMalformed, "a playlist names an unusable URI: %s", shown)
	}
	request.Header.Set("User-Agent", pullUserAgent)
	var path atomic.Pointer[string]
	var headersAt atomic.Bool
	request = request.WithContext(httptrace.WithClientTrace(bounded, &httptrace.ClientTrace{
		GotConn: func(info httptrace.GotConnInfo) {
			via := fmt.Sprintf("%s from %s, connection %s", info.Conn.RemoteAddr(), info.Conn.LocalAddr(),
				map[bool]string{true: "reused", false: "new"}[info.Reused])
			path.Store(&via)
		},
		GotFirstResponseByte: func() { headersAt.Store(true) },
	}))
	// failed names where the request stopped and on which connection, so that failures that meet on
	// one local address are one connection's and ones that meet on a remote address are one edge's.
	failed := func(err error) error {
		var timeout net.Error
		reason := FetchConnect
		if late.Load() || errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &timeout) && timeout.Timeout()) {
			reason = FetchTimeout
		}
		stage, via := "no connection yet", ""
		if at := path.Load(); at != nil {
			stage, via = "awaiting headers", " via "+*at
			if headersAt.Load() {
				stage = "reading the body"
			}
		}
		return &errFetchFailed{object: object, reason: reason, detail: "GET " + shown + ": " + reason + " (" + stage + ")" + via}
	}

	response, err := client.Do(request)
	if err != nil {
		if ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}
		var hop *errIngestRefused
		if errors.As(err, &hop) && hop.reason == RefusedHostNotAllowed {
			// A redirect hop the rule refused (CheckRedirect).
			return nil, nil, hop
		}
		return nil, nil, failed(err)
	}
	defer func() { _ = response.Body.Close() }()
	if answered != nil {
		answered() // the final response's, not a redirect hop's
	}
	if !stop() && late.Load() {
		return nil, nil, failed(context.DeadlineExceeded)
	}
	if response.StatusCode/100 != 2 {
		reason := FetchHTTP4xx
		if response.StatusCode >= 500 {
			reason = FetchHTTP5xx
		}
		return nil, nil, &errFetchFailed{object: object, reason: reason,
			detail: "GET " + shown + " answered " + strconv.Itoa(response.StatusCode)}
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, defaultFragmentBudget+1))
	if err != nil {
		if ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}
		return nil, nil, failed(err)
	}
	if len(body) > defaultFragmentBudget {
		return nil, nil, refusePull(tooLarge, "%s is over the %d-byte budget every fetched object is held to", shown,
			defaultFragmentBudget)
	}
	return body, response.Request.URL, nil
}

// listed is one segment's EXTINF and PDT as its playlist writes them: the text,
// because its resolution is what decision 7's tolerance is. A PDT derived from
// an earlier stamp (derivePDTs) carries that stamp's text, and slack, half the
// printed resolution of each EXTINF summed into it, which its R grows by.
type listed struct {
	extinf, pdt string
	slack       time.Duration
}

// scanPlaylist counts a media playlist's segments against limit before the
// parser reads it, and keeps each segment URI's EXTINF and PDT text. Zero
// limits nothing. Past limit it only counts, holding nothing more, so a
// refusal names every segment listed and the window that admits them, the
// inverse of limit's window/d + 3, at the channel's d, or while that is unread
// (zero) at the longest EXTINF kept, the source's d the read will take (#2362).
func scanPlaylist(body []byte, limit int, d time.Duration) (map[string]listed, error) {
	out := map[string]listed{}
	var pending listed
	segments := 0
	for line := range bytes.Lines(body) {
		raw := bytes.TrimSpace(line)
		if limit > 0 && segments >= limit {
			if len(raw) > 0 && raw[0] != '#' {
				segments++
			}
			continue
		}
		text := string(raw)
		switch {
		case strings.HasPrefix(text, "#EXTINF:"):
			value, _, _ := strings.Cut(strings.TrimPrefix(text, "#EXTINF:"), ",")
			pending.extinf = strings.TrimSpace(value)
		case strings.HasPrefix(text, "#EXT-X-PROGRAM-DATE-TIME:"):
			pending.pdt = strings.TrimPrefix(text, "#EXT-X-PROGRAM-DATE-TIME:")
		case text == "" || strings.HasPrefix(text, "#"):
		default:
			segments++
			out[text], pending = pending, listed{}
		}
	}
	if limit > 0 && segments > limit {
		if d > 0 {
			return nil, refusePull(RefusedPlaylistTooLarge,
				"a media playlist lists %d segments, more than the %d this channel's window over its d %s, "+
					"plus three, allows: a window of %s admits them", segments, limit, d, time.Duration(segments-3)*d)
		}
		source := timing.MinSegmentDuration
		for _, kept := range out {
			if extinf, _, ok := seconds(kept.extinf); ok {
				source = max(source, extinf)
			}
		}
		return nil, refusePull(RefusedPlaylistTooLarge,
			"a media playlist lists %d segments, more than the %d this channel's window over %s, the d an "+
				"unread one counts as, plus three, allows: at the source's %s segments, a window of %s admits them",
			segments, limit, timing.MinSegmentDuration, source, time.Duration(segments-3)*source)
	}
	return out, nil
}

// decodePlaylist is hls-m3u8's parse, under guard, of the kind asked for.
func decodePlaylist(body []byte, want m3u8.ListType) (playlist m3u8.Playlist, err error) {
	err = guard("an hls-pull playlist", func() error {
		decoded, kind, err := m3u8.DecodeFrom(bytes.NewReader(body), false)
		switch {
		case err != nil:
			return refusePull(RefusedPlaylistMalformed, "the playlist does not parse: %v", err)
		case kind != want || decoded == nil:
			return refusePull(RefusedPlaylistMalformed, "the playlist is not the kind its reference names")
		}
		playlist = decoded
		return nil
	})
	if errors.Is(err, ErrSourcePanic) {
		return nil, refusePull(RefusedPlaylistMalformed, "the playlist parser panicked on it")
	}
	return playlist, err
}

// parseMedia is a media playlist, bounded, then parsed.
func parseMedia(body []byte, limit int, d time.Duration) (*m3u8.MediaPlaylist, map[string]listed, error) {
	texts, err := scanPlaylist(body, limit, d)
	if err != nil {
		return nil, nil, err
	}
	playlist, err := decodePlaylist(body, m3u8.MEDIA)
	if err != nil {
		return nil, nil, err
	}
	return playlist.(*m3u8.MediaPlaylist), texts, nil
}

// derivePDTs gives each segment listed with no PDT the PDT of the nearest
// stamped segment before it in this read plus the EXTINFs between them (RFC
// 8216's extrapolation; the user's decision of 2026-11-25 on #2360). Its R is
// the stamp's plus half the printed resolution of each EXTINF summed (the
// user's option (a) on #2360), so rounded audio EXTINFs tell no step; place
// caps it at d/2. The derivation stops at an EXTINF that does not read
// exactly (seconds), and the segments after it keep no PDT until the next
// stamp (the user's decision on #2360, N4). Nothing is carried from another
// read, so every node reading the same playlist derives alike, and a segment
// with no stamp before it in the read keeps none.
func derivePDTs(segments []*m3u8.MediaSegment, texts map[string]listed) {
	for i := 1; i < len(segments); i++ {
		previous, segment := segments[i-1], segments[i]
		if !segment.ProgramDateTime.IsZero() || previous.ProgramDateTime.IsZero() {
			continue
		}
		before := texts[previous.URI]
		extinf, digits, ok := seconds(before.extinf)
		if !ok {
			continue
		}
		segment.ProgramDateTime = previous.ProgramDateTime.Add(extinf)
		text := texts[segment.URI]
		text.pdt, text.slack = before.pdt, before.slack+time.Duration(math.Pow10(9-digits))/2
		texts[segment.URI] = text
	}
}

// seconds is a decimal number of seconds as written, exactly to the
// nanosecond, and how many fractional digits it was written to (at most nine).
func seconds(text string) (time.Duration, int, bool) {
	whole, fraction, _ := strings.Cut(text, ".")
	n, err := strconv.ParseInt(whole, 10, 64)
	if err != nil || n < 0 || n > 1<<20 || strings.TrimLeft(fraction, "0123456789") != "" {
		return 0, 0, false
	}
	digits := min(len(fraction), 9)
	fraction = (fraction + "000000000")[:9]
	f, _ := strconv.ParseInt(fraction, 10, 64)
	return time.Duration(n)*time.Second + time.Duration(f), digits, true
}

// pdtDigits is how many fractional digits of a second a PDT's text carries, at
// most nine: its printed resolution, #1244's tolerance.
func pdtDigits(text string) int {
	_, fraction, _ := strings.Cut(text, ".")
	digits := 0
	for digits < len(fraction) && fraction[digits] >= '0' && fraction[digits] <= '9' {
		digits++
	}
	return min(digits, 9)
}

// rendition is one rendition the master lists.
type rendition struct {
	uri       string
	audio     bool
	bandwidth uint32 // video only
	group     string // a video's AUDIO group, or an audio rendition's own GROUP-ID
}

// ladderOf is the master's renditions: its variants, I-frame ones excepted
// (ADR-0015, out of scope), and the AUDIO alternatives they name.
func ladderOf(master *m3u8.MasterPlaylist) []rendition {
	var ladder []rendition
	seen := map[string]bool{}
	for _, variant := range master.Variants {
		if variant == nil || variant.Iframe {
			continue
		}
		if !seen[variant.URI] {
			seen[variant.URI] = true
			ladder = append(ladder, rendition{uri: variant.URI, bandwidth: variant.Bandwidth, group: variant.Audio})
		}
		for _, alternative := range variant.Alternatives {
			if alternative == nil || alternative.Type != "AUDIO" || alternative.URI == "" || seen[alternative.URI] {
				continue
			}
			seen[alternative.URI] = true
			ladder = append(ladder, rendition{uri: alternative.URI, audio: true, group: alternative.GroupId})
		}
	}
	return ladder
}

// bind matches every declared track to the one rendition of its kind whose URI
// holds its rendition substring. shown is how a refusal prints a rendition's URI.
func bind(shown func(reference string) string, ladder []rendition, tracks []demux.TrackBinding, renditions map[api.TrackID]string) (
	map[api.TrackID]rendition, error) {

	bound := make(map[api.TrackID]rendition, len(tracks))
	for _, track := range tracks {
		match := renditions[track.ID]
		var found []rendition
		for _, r := range ladder {
			if r.audio == (track.Kind == demux.KindAudio) && match != "" && strings.Contains(r.uri, match) {
				found = append(found, r)
			}
		}
		switch len(found) {
		case 0:
			return nil, refusePull(RefusedRenditionUnknown,
				"track %s's rendition %q matches no %s rendition the master lists", track.ID, match, track.Kind)
		case 1:
			bound[track.ID] = found[0]
		default:
			return nil, refusePull(RefusedRenditionAmbiguous,
				"track %s's rendition %q matches %s and %s", track.ID, match,
				shown(found[0].uri), shown(found[1].uri))
		}
	}
	return bound, nil
}

// selectUnderCap is the declared tracks the cap selects, in declared order:
// every video track whose rendition's BANDWIDTH is at or under it (0 is no
// cap), and every audio track in an AUDIO group a rendition under the cap
// names (ADR-0015, "What it pulls").
func selectUnderCap(ladder []rendition, tracks []demux.TrackBinding, bound map[api.TrackID]rendition,
	limit int) ([]api.TrackID, error) {

	under := func(r rendition) bool { return limit <= 0 || int64(r.bandwidth) <= int64(limit) }
	groups := map[string]bool{}
	for _, r := range ladder {
		if !r.audio && under(r) {
			groups[r.group] = true
		}
	}
	var selected []api.TrackID
	video, videoSelected := false, false
	for _, track := range tracks {
		r := bound[track.ID]
		switch {
		case !r.audio:
			video = true
			if under(r) {
				selected, videoSelected = append(selected, track.ID), true
			}
		case groups[r.group]:
			selected = append(selected, track.ID)
		}
	}
	if len(selected) == 0 || (video && !videoSelected) {
		return nil, refusePull(RefusedNoRenditionUnderCap,
			"no declared video track's rendition is at or under maxBandwidth %d", limit)
	}
	return selected, nil
}

// readMaster fetches, parses and binds one input's master playlist, and
// returns the base its renditions resolve against: the URL its final response
// came from, after any redirect hops (RFC 3986 section 5.1.3, #2357).
func (p *puller) readMaster(ctx context.Context, input InputSpec, now time.Time) (
	*url.URL, []rendition, map[api.TrackID]rendition, error) {

	body, base, err := p.send(ctx, p.client, request{target: p.master, object: FetchedPlaylist,
		headers: pullRequestBound, deadline: now.Add(pullRequestBound), tooLarge: RefusedPlaylistTooLarge}, nil)
	if err != nil {
		return nil, nil, nil, err
	}
	p.base = base
	playlist, err := decodePlaylist(body, m3u8.MASTER)
	if err != nil {
		return nil, nil, nil, err
	}
	ladder := ladderOf(playlist.(*m3u8.MasterPlaylist))
	bound, err := bind(func(reference string) string { return p.shownAt(base, reference) }, ladder, input.Tracks, input.Pull.Renditions)
	return base, ladder, bound, err
}

// FirstRead is what the first read of a channel's hls-pull inputs found
// (ADR-0015, #1248).
type FirstRead struct {
	// SegmentDuration is the source's d: the one EXTINF every selected video
	// rendition lists.
	SegmentDuration time.Duration

	// Selected is, per input, the declared tracks the cap and the AUDIO
	// groups select, in declared order. A declared track missing from it is
	// not built (the lead's decision 2).
	Selected map[string][]api.TrackID

	// Target is the longest EXT-X-TARGETDURATION read, or zero: what a retry
	// after a refusal is paced by.
	Target time.Duration

	// LongestSegment is the longest EXTINF any selected video rendition of
	// any input lists. It is SegmentDuration where EXTINFs must be equal (the
	// PDT anchor), and on arrival-time, where they need not be, it is what the
	// channel's silence threshold is sized by, so one short first sample does
	// not under-read k (#1285).
	LongestSegment time.Duration
}

// RetryFirstRead is how long a failed first read waits before the next: half
// the target duration once a playlist has said it, after a refusal, as
// ADR-0015 retries the read "at the reload pacing"; otherwise the branch's
// redial delay, decision 9's.
func RetryFirstRead(read FirstRead, err error) time.Duration {
	if _, refused := RefusedReason(err); refused && read.Target > 0 {
		return read.Target / 2
	}
	return redialDelay
}

// errNothingListed is a first read whose selected video renditions list no
// segment yet: a live playlist that has just started, retried and not refused.
var errNothingListed = errors.New("ingest: no selected video rendition of the hls-pull input lists a segment yet")

// ReadFirst is the first read of a channel's hls-pull inputs: each master's
// selection, and the source's segment duration from the selected video
// renditions' EXTINFs, which must all be one value (extinf-unequal) and, when
// the channel wrote its own d, a multiple of it (segment-duration-off-grid).
// Both refusals are the inherited timeline's, where the source sets the segment
// length (ADR-0015): on arrival-time a written d is the channel's own, so
// neither applies there (the lead's B6 on #1248). An arrival-time channel that
// wrote none (declared zero) takes the source's, so unequal EXTINFs are refused
// there too, asking for segmentDuration (the user's decision on #2362). Inputs
// of other transports are skipped.
//
// Each request is bounded as decision 9 bounds one made before T is known.
// The error is a refusal (RefusedReason), a failed fetch, or errNothingListed;
// Target is filled as far as the read got.
func ReadFirst(ctx context.Context, inputs []InputSpec, declared time.Duration, clock timing.Clock) (
	FirstRead, error) {

	read := FirstRead{Selected: map[string][]api.TrackID{}}
	var source time.Duration
	timed := false // the source sets the channel's grid: the PDT anchor
	for _, input := range inputs {
		if input.Address.Transport != TransportHLSPull {
			continue
		}
		p, err := newPuller(input.Address, len(input.Tracks))
		if err != nil {
			return read, err
		}
		defer p.close()
		base, ladder, bound, err := p.readMaster(ctx, input, clock.Now())
		if err != nil {
			return read, err
		}
		selected, err := selectUnderCap(ladder, input.Tracks, bound, input.Address.MaxBandwidth)
		if err != nil {
			return read, err
		}
		read.Selected[input.Name] = selected
		timed = timed || input.InheritedTimeline
		for _, id := range selected {
			if bound[id].audio {
				continue
			}
			at, err := resolve(base, bound[id].uri)
			if err != nil {
				return read, err
			}
			body, err := p.get(ctx, at, FetchedPlaylist, pullRequestBound, clock.Now().Add(pullRequestBound),
				RefusedPlaylistTooLarge)
			if err != nil {
				return read, err
			}
			media, texts, err := parseMedia(body, input.Pull.PlaylistEntries, input.Pull.SegmentDuration)
			if err != nil {
				return read, err
			}
			read.Target = max(read.Target, time.Duration(media.TargetDuration)*time.Second)
			for _, segment := range media.Segments {
				if segment == nil {
					continue
				}
				d, _, ok := seconds(texts[segment.URI].extinf)
				if !ok || d <= 0 {
					return read, refusePull(RefusedPlaylistMalformed, "segment %s's EXTINF %q is not a duration",
						p.shownAt(at, segment.URI), texts[segment.URI].extinf)
				}
				read.LongestSegment = max(read.LongestSegment, d)
				switch {
				case source == 0:
					source = d
				case d != source && input.InheritedTimeline:
					return read, refusePull(RefusedExtinfUnequal,
						"the selected video renditions list segments of %s and of %s", source, d)
				case d != source && declared == 0:
					return read, refusePull(RefusedExtinfUnequal,
						"the selected video renditions list segments of %s and of %s, so the source "+
							"states no one segment duration: write the channel's segmentDuration", source, d)
				}
			}
		}
	}
	if source == 0 {
		return read, errNothingListed
	}
	if timed && declared > 0 && source%declared != 0 {
		return read, refusePull(RefusedSegmentDurationOffGrid,
			"the source's segments are %s, which the channel's segmentDuration %s does not divide",
			source, declared)
	}
	read.SegmentDuration = source
	return read, nil
}

// hlsSession is one bound hls-pull input: a follower per track, and the
// unitProducer the branch reads.
type hlsSession struct {
	branch *branch
	puller *puller

	// tracks is the declared track set's decode state; writing serialises it
	// and the unit order, as the door's session does.
	tracks  map[api.TrackID]*cmafTrack
	writing sync.Mutex

	// grid is the channel's d in delivered ticks on the inherited anchor, zero
	// elsewhere.
	grid int64

	// opened is when the session bound, what a track that has delivered
	// nothing yet is idle from. quiet is each track its follower has found
	// idle and that has decoded nothing since, and gone is a SourceLost told
	// and no delivery since; both under writing.
	opened time.Time
	quiet  map[api.TrackID]bool
	gone   bool

	// videoAt is the first video move placed at each grid position within
	// the input's PlaylistEntries of the newest, moved the move of the
	// newest position placed, which the session's audio is moved by (#2354),
	// nil before the first video placement, and first the position of that
	// placement, where the audio joins, and margin how long the fetch of that
	// placement's segment took, which the audio's join leaves for its own
	// (D-2536-1). Under writing.
	videoAt map[int64]videoMove
	moved   *videoMove
	first   int64
	margin  time.Duration

	// video is whether the session has offered a video unit, which an audio
	// track on the arrival-time anchor waits for before it joins (#2528).
	// Under writing.
	video bool

	// videoed is closed once video is set, for an audio track that waits for
	// it to wake on (wake), made by the first that asks. Under writing.
	videoed chan struct{}

	// passed is how many of each track's units the branch has passed on, batch
	// how many it was handed last and may still hold, and ends each fetched
	// segment the channel's clocks have not been told of (tell). Under passing.
	passing sync.Mutex
	passed  map[api.TrackID]uint64
	batch   map[api.TrackID]uint64
	ends    []segmentEnd

	units     chan api.MediaUnit
	lost      chan error
	closed    chan struct{}
	stop      context.CancelFunc
	following sync.WaitGroup
	closing   sync.Once
	said      *refusalLog
}

// dialHLSPull binds an hls-pull input: the master read and every track bound
// to its rendition, then a follower per track. A failure here ends the dial, so
// the branch reports the input lost and redials after redialDelay (decision 9).
// Once bound the session never ends on a failed fetch: a track the origin
// stops serving is the channel's to fill, and the session tells the input lost
// and recovered itself (idle).
func dialHLSPull(ctx context.Context, b *branch) (session, error) {
	p, err := newPuller(b.input.Address, len(b.input.Tracks))
	if err != nil {
		return nil, err
	}
	s := &hlsSession{
		branch: b, puller: p,
		tracks: map[api.TrackID]*cmafTrack{},
		opened: b.options.Clock.Now(),
		quiet:  map[api.TrackID]bool{},
		units:  make(chan api.MediaUnit, ingestUnitBuffer),
		lost:   make(chan error, 1),
		closed: make(chan struct{}),
		said:   newRefusalLog(b.options.Clock),
	}
	base, _, bound, err := p.readMaster(ctx, b.input, b.options.Clock.Now())
	if err != nil {
		s.failed("", err)
		p.close()
		return nil, err
	}
	if s.grid, err = b.options.gridTicks(deliveredTimescale); err != nil {
		p.close()
		return nil, err
	}
	following, stop := context.WithCancel(ctx)
	s.stop = stop
	for _, track := range b.input.Tracks {
		s.tracks[track.ID] = &cmafTrack{id: track.ID}
	}
	for _, track := range b.input.Tracks {
		playlist, err := resolve(base, bound[track.ID].uri)
		if err != nil {
			_ = s.Close()
			return nil, err
		}
		f := &follower{s: s, track: track.ID, playlist: playlist}
		s.following.Add(1)
		go func() {
			defer s.following.Done()
			if err := guard("the hls-pull follower for "+b.input.Name+"/"+string(track.ID), func() error {
				s.follow(following, f)
				return nil
			}); err != nil {
				select {
				case s.lost <- err:
				default:
				}
			}
		}()
	}
	b.log.Info("bound the hls-pull input", "master", shownURI(p.master), "tracks", len(b.input.Tracks))
	return &unitSession{branch: b, producer: s}, nil
}

// Produce is the unitProducer half: whatever the followers have delivered. The
// branch calls it again once it has passed on every unit of the call before.
func (s *hlsSession) Produce(ctx context.Context, units *[]api.MediaUnit) error {
	s.passedOn()
	first := len(*units)
	select {
	case <-ctx.Done():
		return nil
	case err := <-s.lost:
		return err
	case unit := <-s.units:
		*units = append(*units, unit)
	}
	for {
		select {
		case unit := <-s.units:
			*units = append(*units, unit)
		default:
			s.handed((*units)[first:])
			return nil
		}
	}
}

// segmentEnd is a segment whose fetch is over, delivered or given up: the end
// of its media on the PDT anchor, zero without a PDT, what the load of began
// lists after it (past), and how many units its track had offered by then.
type segmentEnd struct {
	track   api.TrackID
	offered uint64
	end     time.Time
	past    time.Duration
	began   time.Time
}

// handed notes the batch the branch was handed.
func (s *hlsSession) handed(units []api.MediaUnit) {
	s.passing.Lock()
	defer s.passing.Unlock()
	if s.batch == nil {
		s.batch = map[api.TrackID]uint64{}
	}
	for _, unit := range units {
		s.batch[unit.TrackID]++
	}
}

// passedOn counts the batch handed last as passed on, and tells the channel's
// clocks of each segment that completes.
func (s *hlsSession) passedOn() {
	s.passing.Lock()
	defer s.passing.Unlock()
	if s.passed == nil {
		s.passed = map[api.TrackID]uint64{}
	}
	for track, units := range s.batch {
		s.passed[track] += units
	}
	clear(s.batch)
	s.tell()
}

// tell reports to the channel's clocks, which a catch-up follows (#2520), each
// fetched segment whose units the branch has passed on. Reported at its fetch, a
// backlog fetched faster than the channel takes it ended the catch-up with
// that media still in units: the clock went to the wall and the backstop ruled
// its positions missing (#39). Called with passing held, so a track's segments are
// told in the order they were fetched.
func (s *hlsSession) tell() {
	options := s.branch.options
	s.ends = slices.DeleteFunc(s.ends, func(e segmentEnd) bool {
		if e.offered > s.passed[e.track] {
			return false
		}
		if s.grid == 0 {
			options.Arrivals.Fetched(e.track, e.past, e.began, options.Clock.Now())
		}
		options.Frontier.Fetched(e.track, e.end, options.Clock.Now())
		return true
	})
}

// Close stops the followers and counts what the buffer still held on the
// hls-pull edge, idempotently.
func (s *hlsSession) Close() error {
	s.closing.Do(func() {
		if s.stop != nil {
			s.stop()
		}
		close(s.closed)
		s.following.Wait()
		var held []api.MediaUnit
		for drained := false; !drained; {
			select {
			case unit := <-s.units:
				held = append(held, unit)
			default:
				drained = true
			}
		}
		s.branch.report.droppedUnits(HLSPullEdge, held)
		s.puller.close()
	})
	return nil
}

// abandoned counts a cancelled batch's unforwarded tail on the hls-pull edge
// (#766's rule, as the door's session does).
func (s *hlsSession) abandoned(units []api.MediaUnit) {
	s.branch.report.droppedUnits(HLSPullEdge, units)
}

// offer is the door's session's offer: false once the session has closed.
func (s *hlsSession) offer(unit api.MediaUnit) bool {
	select {
	case <-s.closed:
		return false
	default:
	}
	select {
	case <-s.closed:
		return false
	case s.units <- unit:
		return true
	}
}

// failed counts and names one thing that went wrong on a track: a failed
// request on open_origin_pull_fetch_failures_total, a refusal on
// open_origin_ingest_refusals_total, each logged under the door's rate limit.
func (s *hlsSession) failed(track api.TrackID, err error) {
	b := s.branch
	route := b.input.Name + "/" + string(track)
	args := []any{"channel", string(b.options.Channel), "input", b.input.Name, "track", string(track)}
	var fetch *errFetchFailed
	var refused *errIngestRefused
	switch {
	case errors.As(err, &fetch):
		b.report.FetchFailed(b.input.Name, fetch.object, fetch.reason)
		s.said.warn(b.log, "fetch-"+fetch.reason, route, "an hls-pull request was not served by the origin",
			append(args, "object", fetch.object, "reason", fetch.reason, "detail", fetch.detail)...)
	case errors.As(err, &refused):
		if b.options.Refusals != nil {
			b.options.Refusals.DoorRefused(TransportHLSPull, refused.reason)
		}
		s.said.warn(b.log, refused.reason, route, "an hls-pull object was refused",
			append(args, "reason", refused.reason, "detail", refused.detail)...)
	case errors.Is(err, ErrSourcePanic):
		// A panic contained by deliver's guard (box decoding, the PDT shift,
		// decoding or the offer, for a segment or its init), answered as the
		// CMAF-Ingest door answers it: counted as the malformation it almost
		// certainly is, and logged at ERROR with the guard's stack (#1617). Its
		// own key, so a truncation's WARN, the other fragment-malformed, cannot
		// mute it.
		if b.options.Refusals != nil {
			b.options.Refusals.DoorRefused(TransportHLSPull, RefusedFragmentMalformed)
		}
		s.said.say(b.log, slog.LevelError, "panic", route, "an hls-pull object panicked under guard (box decoding or delivery) "+
			"and is refused", append(args, "reason", RefusedFragmentMalformed, "error", err)...)
	default:
		s.said.warn(b.log, "error", route, "an hls-pull object could not be used", append(args, "error", err)...)
	}
}

// follower is one track's media playlist, followed.
type follower struct {
	s        *hlsSession
	track    api.TrackID
	playlist *url.URL

	target time.Duration // EXT-X-TARGETDURATION, zero before the first load
	joined bool
	rejoin bool   // joined once in this session: a later join, after idle, is at the newest
	next   uint64 // the next media sequence to fetch
	mapURI string // the EXT-X-MAP the track's header came from

	// last is the offset the last segment placed in media-sequence order was
	// placed by, and judged its media sequence, which tell compares the next
	// against to name a step. They tell and never place: a segment's offset is
	// its own (place, the user's decision of 2026-10-23 on #1314).
	last   int64
	lastR  int64 // the R the last segment was placed within, in its ticks
	judged uint64
	told   bool

	// through is the end, in delivered ticks, of the media the track has
	// offered: a unit before it is one a backward step repeats. offered is
	// the highest media sequence a unit was offered from (#2410).
	through int64
	offered uint64
	sent    uint64 // how many units it has offered (segmentEnd)

	// missing is a pdt.missing told and no PDT listed since; idled is the
	// silence last counted idle; waiting is an audio track whose last load
	// waited for its session's first video (#2354, #2528).
	missing bool
	idled   time.Time
	waiting bool

	// segmentOffset is the offset deliver places the current segment's
	// fragments by, judged on its first (placed).
	segmentOffset int64
	placed        bool
}

func (s *hlsSession) follow(ctx context.Context, f *follower) {
	for ctx.Err() == nil {
		wait := f.step(ctx)
		if wait > 0 && !f.sleep(ctx, wait) {
			return
		}
	}
}

// sleep is the branch's wait, cut short for an audio track waiting for its
// session's first video unit on the arrival-time anchor when that is offered
// (wake), so it joins its newest then rather than at its next load, a T/2 on,
// by when its newest may be a segment the video's first does not start with
// (#2528, D-2528-4; review r1 of #2531, B2).
func (f *follower) sleep(ctx context.Context, d time.Duration) bool {
	wake := f.wake()
	if wake == nil {
		return f.s.branch.wait(ctx, d)
	}
	ticker := f.s.branch.options.Clock.NewTicker(d)
	defer ticker.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-ticker.Ticks():
	case <-wake:
	}
	return true
}

// wake is closed once the session offers a video unit, for an audio track on
// the arrival-time anchor whose last load waited for it, and nil otherwise.
func (f *follower) wake() <-chan struct{} {
	s := f.s
	if !f.waiting || s.grid != 0 {
		return nil
	}
	s.writing.Lock()
	defer s.writing.Unlock()
	if s.videoed == nil {
		s.videoed = make(chan struct{})
		if s.video {
			close(s.videoed)
		}
	}
	return s.videoed
}

// half is T/2, zero before T is known: a failed request's wait, a late
// request's headers bound, an empty load's next one, and when a request with no
// headers is hedged.
func (f *follower) half() time.Duration { return f.target / 2 }

// retry is how long a failed request waits: T/2 once T is known, the
// branch's redial delay before (decisions 4 and 9).
func (f *follower) retry() time.Duration {
	if f.target > 0 {
		return f.half()
	}
	return redialDelay
}

// hedgeSaid counts a request sent again on a new connection on
// open_origin_pull_hedges_total and logs which one answered and how long after:
// whether a hung request is its connection's or its object's.
func (f *follower) hedgeSaid(h hedge, target *url.URL, object string) {
	if !h.sent {
		return
	}
	b := f.s.branch
	b.report.Hedged(b.input.Name, object, h.won)
	b.log.Info("an hls-pull request had no headers after T/2 and was sent again on a new connection",
		"channel", string(b.options.Channel), "input", b.input.Name, "track", string(f.track), "object", object,
		"url", f.s.puller.relative(target), "master", shownURI(f.s.puller.master), "answered", h.won, "after", h.took.Round(time.Millisecond))
}

// bounds is a request's past its deadline: its headers within T/2 and the whole
// of it within T once T is known, pullRequestBound each before. A
// playlist request uses the whole alone (#1327).
func (f *follower) bounds() (headers, whole time.Duration) {
	if f.target > 0 {
		return f.half(), f.target
	}
	return pullRequestBound, pullRequestBound
}

// step loads the media playlist once, fetches every segment it lists past the
// last one fetched, and says how long after the load began the next is due.
func (f *follower) step(ctx context.Context) time.Duration {
	s := f.s
	f.idle()
	f.waiting = false // set again only by a load that waits: a failed one was not served
	began := s.branch.options.Clock.Now()
	_, whole := f.bounds()
	body, h, err := s.puller.hedged(ctx, request{target: f.playlist, object: FetchedPlaylist,
		deadline: began.Add(whole), tooLarge: RefusedPlaylistTooLarge}, f.half(), s.branch.options.Clock)
	f.hedgeSaid(h, f.playlist, FetchedPlaylist)
	if err != nil {
		if ctx.Err() == nil {
			s.failed(f.track, err)
		}
		return f.retry()
	}
	playlist, texts, err := parseMedia(body, s.branch.input.Pull.PlaylistEntries, s.branch.input.Pull.SegmentDuration)
	if err != nil {
		s.failed(f.track, err)
		return f.retry()
	}
	f.target = time.Duration(playlist.TargetDuration) * time.Second
	var segments []*m3u8.MediaSegment
	for _, segment := range playlist.Segments {
		if segment != nil {
			segments = append(segments, segment)
		}
	}
	if s.grid > 0 {
		derivePDTs(segments, texts)
	}
	if newest := len(segments) - 1; s.grid > 0 && newest >= 0 && !segments[newest].ProgramDateTime.IsZero() {
		// The origin's live edge, for the channel's clock (Frontier, #1342):
		// before this load's deadlines are taken, so a backward step's repeats
		// are judged on the edge that announced them.
		edge := segments[newest].ProgramDateTime.Add(extinfOf(segments[newest], texts[segments[newest].URI]))
		s.branch.options.Frontier.Listed(f.track, edge, f.target, s.branch.options.Clock.Now())
	}
	if f.waiting = !f.joined && f.waits(segments); f.waiting {
		return f.retry()
	}
	if !f.joined {
		// At the newest listed, but never back onto what the track fetched
		// unless the sequence restarted below it (the hls-sequence-back rule
		// below): a frozen playlist's idle rejoin fetches nothing again (#1614).
		listed := playlist.SeqNo + uint64(max(len(segments)-1, 0))
		newest := listed
		if playlist.SeqNo+uint64(len(segments)) >= f.next {
			newest = max(listed, f.next)
		}
		if !f.rejoin {
			newest = f.catchUp(playlist.SeqNo, segments, texts, began, newest)
		}
		if at, ok := f.withVideo(playlist.SeqNo, segments, texts, began); ok {
			newest = at
		}
		if newest < f.offered {
			// A sequence restarted below what the track offered: no sequence it
			// offered is a later one fetched first (#2410), so a repeat of its
			// media is told as one (#1342). through, in media time, stays.
			f.offered = 0
		}
		f.next, f.joined, f.rejoin = newest, true, true
		s.branch.log.Info("joining an hls-pull media playlist", "track", string(f.track),
			"newest", listed, "sequence", newest)
	}
	if f.next < playlist.SeqNo {
		s.said.warn(s.branch.log, "left", s.branch.input.Name+"/"+string(f.track),
			"hls-pull media sequences left the playlist before they were fetched",
			"track", string(f.track), "from", f.next, "to", playlist.SeqNo-1)
		f.next = playlist.SeqNo
	}
	if newest := playlist.SeqNo + uint64(len(segments)); len(segments) > 0 && newest < f.next {
		// An origin that restarted its sequence: everything it lists is behind
		// what this track fetched, so it fetches nothing until the sequence
		// passes it again. Said once per track (the lead's N6 on #1248).
		s.branch.once("hls-sequence-back-"+string(f.track),
			"an hls-pull media playlist's sequence went backwards; the track fetches nothing until it "+
				"passes the last sequence fetched", "track", string(f.track), "fetched", f.next-1, "newest", newest-1)
	}
	// A segment already past its deadline when its turn comes is fetched after
	// the load's others, so no segment still deliverable waits behind one only
	// counted late (#1286, the lead's revised decision).
	fetched := false
	var late []*m3u8.MediaSegment
	sequences := map[*m3u8.MediaSegment]uint64{}
	past := make([]time.Duration, len(segments)) // what is listed after each (fetched)
	for i := len(segments) - 2; i >= 0; i-- {
		past[i] = past[i+1] + extinfOf(segments[i+1], texts[segments[i+1].URI])
	}
	for i, segment := range segments {
		sequence := playlist.SeqNo + uint64(i)
		if sequence < f.next {
			continue
		}
		f.next, fetched = sequence+1, true
		extinf := extinfOf(segment, texts[segment.URI])
		if !s.branch.options.Clock.Now().Before(f.deadline(segment.ProgramDateTime, extinf, began)) {
			late, sequences[segment] = append(late, segment), sequence
			continue
		}
		f.segment(ctx, segment, texts[segment.URI], mapOf(playlist, segment), began, sequence)
		if ctx.Err() != nil {
			return 0
		}
		f.fetched(segment, extinf, past[i], began)
	}
	for _, segment := range late {
		f.segment(ctx, segment, texts[segment.URI], mapOf(playlist, segment), began, sequences[segment])
		f.fetched(segment, extinfOf(segment, texts[segment.URI]), past[sequences[segment]-playlist.SeqNo], began)
		if ctx.Err() != nil {
			return 0
		}
	}
	if !fetched || len(segments) == 0 {
		return f.half()
	}
	newest := segments[len(segments)-1]
	if newest.ProgramDateTime.IsZero() {
		return f.target
	}
	extinf := extinfOf(newest, texts[newest.URI])
	due := newest.ProgramDateTime.Add(2 * extinf).Sub(s.branch.options.Clock.Now())
	return min(max(due, 0), f.target)
}

// catchUp is a session's first join on a resumed channel (#2520, D-2520-2): the
// newest listed segment whose PDT is at or before where the channel's catch-up
// starts (Frontier.CatchUp), so the track fetches what the volume lacks and the
// origin still lists, back to back as any load does (D-2520-4). Anything else,
// and a start past the newest listed, joins at newest. On the arrival-time
// anchor the listing has no PDT to start by: Arrivals.CatchUp reads its
// segments' instants back from the load (D-2520-10).
func (f *follower) catchUp(seqNo uint64, segments []*m3u8.MediaSegment, texts map[string]listed, began time.Time,
	newest uint64) uint64 {
	if f.s.grid == 0 {
		extinfs := make([]time.Duration, len(segments))
		for i, segment := range segments {
			extinfs[i] = extinfOf(segment, texts[segment.URI])
		}
		if i, ok := f.s.branch.options.Arrivals.CatchUp(f.track, extinfs, began); ok {
			return min(newest, seqNo+uint64(i))
		}
		return newest
	}
	if len(segments) == 0 || segments[0].ProgramDateTime.IsZero() {
		return newest
	}
	last := segments[len(segments)-1]
	edge := last.ProgramDateTime.Add(extinfOf(last, texts[last.URI]))
	start, ok := f.s.branch.options.Frontier.CatchUp(f.track, segments[0].ProgramDateTime, edge, began)
	for i := len(segments) - 1; ok && i >= 0; i-- {
		if pdt := segments[i].ProgramDateTime; !pdt.IsZero() && !pdt.After(start) {
			return min(newest, seqNo+uint64(i))
		}
	}
	return newest
}

// fetched notes that a segment's fetch is over, delivered or given up, for the
// channel's clocks to be told once its units are passed on (hlsSession.tell).
// past is what the load of began lists after it, which the arrival-time
// anchor's clock reads.
func (f *follower) fetched(segment *m3u8.MediaSegment, extinf, past time.Duration, began time.Time) {
	e := segmentEnd{track: f.track, offered: f.sent, past: past, began: began}
	if !segment.ProgramDateTime.IsZero() {
		e.end = segment.ProgramDateTime.Add(extinf)
	}
	f.s.passing.Lock()
	defer f.s.passing.Unlock()
	f.s.ends = append(f.s.ends, e)
	f.s.tell()
}

// mapOf is the EXT-X-MAP a segment's header comes from: its own, else the
// playlist's.
func mapOf(playlist *m3u8.MediaPlaylist, segment *m3u8.MediaSegment) string {
	if segment.Map != nil {
		return segment.Map.URI
	}
	if playlist.Map != nil {
		return playlist.Map.URI
	}
	return ""
}

// extinfOf is a segment's EXTINF, from its text when it reads exactly and from
// the parser's float otherwise.
func extinfOf(segment *m3u8.MediaSegment, text listed) time.Duration {
	if d, _, ok := seconds(text.extinf); ok {
		return d
	}
	return time.Duration(segment.Duration * float64(time.Second))
}

// deadline is when a segment is given up: its position's packaging deadline on
// the inherited anchor, d·(N+1) plus the 2·d grace with N from its PDT, on the
// channel's clock (Frontier, #1342) and so moved by how far the origin's edge
// stands behind the node's when the segment is listed; and otherwise the
// instant it was first listed plus 2·EXTINF, on the node's clock alone (the
// lead's O3 on #1248, revised for B1: an origin whose PDT runs behind the
// node's clock must not put every deadline in the past).
//
// The lag is the listings' own, not the sink's: the sink's clock is bounded by
// the media it was handed as well (FrontierView), so it is at or behind this
// one, and a segment in time here is never one the backstop has already
// concluded.
func (f *follower) deadline(pdt time.Time, extinf time.Duration, listedAt time.Time) time.Time {
	if grid := f.s.grid; grid > 0 && !pdt.IsZero() {
		at := pdt.Unix()*deliveredTimescale + int64(pdt.Nanosecond())*deliveredTimescale/int64(time.Second)
		end := (at/grid + 1 + timing.DeadlineGraceSegments) * grid
		lag := f.s.branch.options.Frontier.Lag(listedAt)
		return time.Unix(end/deliveredTimescale, (end%deliveredTimescale)*int64(time.Second)/deliveredTimescale).
			Add(lag)
	}
	// Held, as the channel's clock is, while a resumed channel catches up (#2520).
	return listedAt.Add(time.Duration(timing.DeadlineGraceSegments)*extinf + f.s.branch.options.Arrivals.Lag())
}

// repeats says whether a segment listed on the PDT anchor lies wholly on media
// the track already offered, as a backward step's overlap does. Its units are
// dropped as repeats whatever its deadline (deliver; a late segment behind a
// later sequence already offered is told as late instead, #2410), and that deadline is
// where the step moved it back to, in time or not by however far the channel's
// Frontier has yet moved (#1361), so giving it up there is expected (fetch).
func (f *follower) repeats(pdt time.Time, extinf time.Duration) bool {
	if f.s.grid <= 0 || pdt.IsZero() {
		return false
	}
	end := pdt.Add(extinf)
	return end.Unix()*deliveredTimescale+int64(end.Nanosecond())*deliveredTimescale/int64(time.Second) <= f.through
}

// segment fetches one segment, its header first when the playlist names a new
// one, and delivers it.
func (f *follower) segment(ctx context.Context, segment *m3u8.MediaSegment, text listed, mapURI string,
	listedAt time.Time, sequence uint64) {

	s := f.s
	asked := s.branch.options.Clock.Now()
	extinf := extinfOf(segment, text)
	deadline := f.deadline(segment.ProgramDateTime, extinf, listedAt)
	repeat := f.repeats(segment.ProgramDateTime, extinf)
	if s.grid > 0 {
		if segment.ProgramDateTime.IsZero() {
			f.pdtMissing(sequence)
			return
		}
		f.missing = false
	}
	if mapURI == "" {
		s.failed(f.track, refusePull(RefusedPlaylistMalformed, "the media playlist names no EXT-X-MAP"))
		return
	}
	if mapURI != f.mapURI {
		at, err := resolve(f.playlist, mapURI)
		if err != nil {
			s.failed(f.track, err)
			return
		}
		header, ok := f.fetch(ctx, at, deadline, repeat)
		if !ok || !f.deliver(header, pulled{}, deadline) {
			return
		}
		f.mapURI = mapURI
	}
	at, err := resolve(f.playlist, segment.URI)
	if err != nil {
		s.failed(f.track, err)
		return
	}
	body, ok := f.fetch(ctx, at, deadline, repeat)
	if !ok {
		return
	}
	_, digits, _ := seconds(text.extinf)
	f.deliver(body, pulled{sequence: sequence, pdt: segment.ProgramDateTime, pdtDigits: pdtDigits(text.pdt),
		pdtSlack: text.slack, extinf: extinf, digits: digits, took: s.branch.options.Clock.Since(asked)}, deadline)
}

// pdtMissing refuses a segment listed with no PDT on the PDT anchor, and tells
// the timeline once per transition (the user's (c) on #1249). The origin
// served the playlist that listed it, so the track is not idle for it.
func (f *follower) pdtMissing(sequence uint64) {
	s := f.s
	now := s.branch.options.Clock.Now()
	s.failed(f.track, refusePull(RefusedPDTMissing,
		"media sequence %d lists no EXT-X-PROGRAM-DATE-TIME, which the hls-program-date-time anchor places "+
			"every segment by", sequence))
	f.served(now)
	if !f.missing {
		f.missing = true
		s.branch.options.Pull.PDT.Add(PDTFact{Track: f.track, Missing: true, At: now})
	}
}

// served marks the track as having been served something at now, which
// idle measures silence from.
func (f *follower) served(now time.Time) {
	f.s.writing.Lock()
	defer f.s.writing.Unlock()
	if track := f.s.tracks[f.track]; track != nil {
		track.lastItem = now
	}
}

// idle is ADR-0015's per-track idle, checked by the track's own follower before
// each playlist load, which runs at least every T while the origin answers and
// every T/2 to 1.5·T while it does not. A track the origin served nothing for
// 3·T (decision 9's bound, 3 × pullRequestBound, 24 s, before T is known) is
// counted refusals{reason="idle"} once per silence and joins its playlist
// again at the newest segment. A segment refused, pdt-off-grid
// included, was served, so only real silence is idle (the user's decision of
// 2026-10-23 on #1314, superseding #1249's B3). An audio track waiting for its session's
// first video (#2354, #2528) goes quiet the same way but is not counted or
// warned of: its playlist was served. When every track is quiet the
// input is told lost, once, until a track delivers.
func (f *follower) idle() {
	s := f.s
	b := s.branch
	bound := 3 * f.target
	if f.target == 0 {
		bound = 3 * pullRequestBound
	}
	now := b.options.Clock.Now()

	s.writing.Lock()
	defer s.writing.Unlock()
	track := s.tracks[f.track]
	if track == nil {
		return
	}
	last := track.lastItem
	if last.IsZero() {
		last = s.opened
	}
	if now.Sub(last) < bound || f.idled.Equal(last) {
		return
	}
	f.joined = false
	if s.quiet == nil {
		s.quiet = map[api.TrackID]bool{}
	}
	s.quiet[f.track] = true
	if !f.waiting { // a waiting audio was served its playlist: quiet, but not idle (#2354)
		f.idled = last // only a counted silence is handled: a wait that then fails is still owed its count (#2452)
		if b.options.Refusals != nil {
			b.options.Refusals.DoorRefused(TransportHLSPull, RefusedIdle)
		}
		s.said.warn(b.log, RefusedIdle, b.input.Name+"/"+string(f.track),
			"an hls-pull track was served nothing for its idle timeout; it joins its playlist again at the "+
				"newest segment, and the input is reported gone only when every track is",
			"channel", string(b.options.Channel), "input", b.input.Name, "track", string(f.track),
			"silence", now.Sub(last), "idleTimeout", bound)
	}
	for id := range s.tracks {
		if !s.quiet[id] {
			return
		}
	}
	if s.gone {
		return
	}
	s.gone = true
	b.log.Warn("every track of an hls-pull input was served nothing for its idle timeout; the input is "+
		"reported gone", "channel", string(b.options.Channel), "input", b.input.Name, "idleTimeout", bound)
	b.emit(api.SourceEvent{Kind: api.SourceLost, At: now, Detail: PlaylistUnreachable, Input: b.input.Name,
		Err: &InputLost{Input: b.input.Name, Err: fmt.Errorf("ingest: every track of the hls-pull input %s was "+
			"served nothing for %s", b.input.Name, bound)}})
}

// pulled is one listed segment as deliver needs it; a header is the zero one.
type pulled struct {
	sequence  uint64
	pdt       time.Time
	pdtDigits int           // the PDT text's fractional digits: its printed resolution
	pdtSlack  time.Duration // a derived PDT's slack (listed), added to its R
	extinf    time.Duration
	digits    int // EXTINF's fractional digits
	// took is from its first request, its header's if new, to its body's
	// arrival, hedges and retries included.
	took time.Duration
}

// fetch is one object's attempts: each bounded by the position's deadline
// alone, so an origin slow to answer is waited for while its answer can still
// be offered (the user's decision on #1325), and a failed one retried every T/2
// while a retry can still finish before it (decision 4). A refusal is not
// retried: the origin served it. One whose deadline passed before its first
// request is requested once, its headers within T/2 and the whole within T, and
// deliver counts its units as late (#1286). A repeat, a segment lying wholly on
// media the track already offered, is bounded by its position's deadline like
// any segment, and given up at that deadline it is expected: its units would be
// dropped as overlap anyway, so the attempt that gives it up counts no fetch
// failure and nothing is said (#1361, the user's decision of 2026-10-26).
func (f *follower) fetch(ctx context.Context, target *url.URL, deadline time.Time, repeat bool) ([]byte, bool) {
	s := f.s
	clock := s.branch.options.Clock
	headers, by := time.Duration(0), deadline
	if now := clock.Now(); !now.Before(deadline) {
		var whole time.Duration
		headers, whole = f.bounds()
		by = now.Add(whole)
	}
	for {
		body, h, err := s.puller.hedged(ctx, request{target: target, object: FetchedSegment, headers: headers,
			deadline: by, tooLarge: RefusedFragmentTooLarge}, f.half(), clock)
		f.hedgeSaid(h, target, FetchedSegment)
		if err == nil {
			return body, true
		}
		if ctx.Err() != nil {
			return nil, false
		}
		_, refused := RefusedReason(err)
		givenUp := !clock.Now().Add(f.retry()).Before(deadline)
		if repeat && givenUp && !refused {
			return nil, false
		}
		s.failed(f.track, err)
		if refused {
			return nil, false
		}
		if givenUp {
			s.said.warn(s.branch.log, "given-up", s.branch.input.Name+"/"+string(f.track),
				"an hls-pull segment was given up at its position's deadline; the position is the "+
					"channel's to conceal or fill", "track", string(f.track), "object", s.puller.relative(target),
				"master", shownURI(s.puller.master))
			return nil, false
		}
		if !s.branch.wait(ctx, f.retry()) {
			return nil, false
		}
	}
}

// deliver decodes one fetched object through the door's decode path and
// offers its units, or counts them on the hls-pull edge when the object
// completed after its deadline, or repeats media the track already offered. A
// header is delivered as the zero segment. It reports whether nothing was
// refused.
func (f *follower) deliver(body []byte, seg pulled, deadline time.Time) bool {
	s := f.s
	arrival := s.branch.options.Clock.Now()
	late := arrival.After(deadline)
	behind := late && seg.sequence < f.offered
	var span, tardy int64
	var repeated []api.MediaUnit
	f.placed = false
	err := guard("an hls-pull object on "+s.branch.input.Name, func() error {
		return readIngestBoxes(bytes.NewReader(body), defaultFragmentBudget, nil, func(item ingestItem) error {
			s.writing.Lock()
			defer s.writing.Unlock()
			if track := s.tracks[f.track]; track != nil {
				// Served, refused by the door, pdt-off-grid included, or not:
				// the origin is not silent (decodeItem's rule; #1314).
				track.lastItem = arrival
			}
			delete(s.quiet, f.track)
			if item.Fragment != nil {
				if err := f.shift(item.Fragment, seg); err != nil {
					return err
				}
			}
			units, err := decodeItem(s.branch, s.tracks, hlsPullCaller, f.track, item, arrival)
			if err != nil {
				return err
			}
			for _, unit := range units {
				span += unit.Duration
			}
			for i, unit := range units {
				// A repeat before a late one: a backward step's overlap is
				// media the track already offered whatever its deadline, and
				// is told as such (#1342). A late segment behind a later
				// sequence already offered lies behind it only for being
				// fetched after it (#1286), and is told as late (#2410).
				if s.grid > 0 && unit.DTS < f.through && !behind {
					repeated = append(repeated, unit)
					continue
				}
				if late {
					tardy++
					s.branch.report.droppedUnits(HLSPullEdge, units[i:i+1])
					continue
				}
				if !s.offer(unit) {
					s.branch.report.droppedUnits(HLSPullEdge, units[i:])
					return errIngestSessionClosed
				}
				f.sent++
				f.through = max(f.through, unit.DTS+unit.Duration)
				f.offered = max(f.offered, seg.sequence)
				if track := s.tracks[f.track]; track != nil && track.video && !s.video {
					s.video = true
					if s.videoed != nil {
						close(s.videoed)
					}
				}
				f.recovered(arrival)
			}
			return nil
		})
	})
	if len(repeated) > 0 {
		s.branch.report.droppedUnits(HLSPullEdge, repeated)
		s.said.warn(s.branch.log, "repeated", s.branch.input.Name+"/"+string(f.track),
			"an hls-pull segment repeats media the track already offered; its units "+
				"are dropped and counted on the hls-pull edge until the media passes what was offered",
			"track", string(f.track), "units", len(repeated))
	}
	if errors.Is(err, errIngestSessionClosed) {
		return false
	}
	if err != nil {
		if errors.Is(err, errIngestTruncated) {
			err = refusePull(RefusedFragmentMalformed, "the object ends inside a box")
		}
		s.failed(f.track, err)
		return false
	}
	if tardy > 0 {
		s.said.warn(s.branch.log, "late", s.branch.input.Name+"/"+string(f.track),
			"an hls-pull segment completed after its position's deadline; its units are dropped and "+
				"counted on the hls-pull edge", "track", string(f.track),
			"lateMs", arrival.Sub(deadline).Milliseconds())
	}
	if seg.extinf > 0 {
		f.checkExtinf(span, seg.extinf, seg.digits)
	}
	return true
}

// recovered tells the input back, once, when a track delivers after every
// track went idle (ADR-0015, "Idle and loss"). Called under writing.
func (f *follower) recovered(at time.Time) {
	s := f.s
	if !s.gone {
		return
	}
	s.gone = false
	b := s.branch
	b.log.Info("an hls-pull input delivers again", "input", b.input.Name, "track", string(f.track))
	b.emit(api.SourceEvent{Kind: api.SourceReconnected, At: at, Detail: PlaylistRecovered, Input: b.input.Name})
}

// shift moves a fragment's tfdt onto its PDT on the inherited anchor: the
// segment's first fragment by the offset place gives it, and the fragments after
// it in the segment by the same one, so units inside a segment keep their tfdt
// spacing. Called under writing. A fragment the decode path would refuse is
// left alone.
func (f *follower) shift(fragment *mp4.Fragment, seg pulled) error {
	track := f.s.tracks[f.track]
	if f.s.grid == 0 || seg.pdt.IsZero() || track == nil || track.timescale == 0 || fragment.Moof == nil ||
		fragment.Moof.Traf == nil || fragment.Moof.Traf.Tfdt == nil {
		return nil
	}
	tfdt := fragment.Moof.Traf.Tfdt
	if !f.placed {
		offset, err := f.place(int64(tfdt.BaseMediaDecodeTime()), track.timescale, track.video, seg)
		if err != nil {
			return err
		}
		f.segmentOffset, f.placed = offset, true
	}
	if shifted := int64(tfdt.BaseMediaDecodeTime()) + f.segmentOffset; shifted >= 0 {
		tfdt.SetBaseMediaDecodeTime(uint64(shifted))
	}
	return nil
}

// place is the offset a segment whose first fragment is at tfdt is placed by,
// in the track's ticks of scale, decided by the segment alone (the user's
// decision of 2026-10-23 on #1314, ADR-0015 behaviour 2): nothing carried from
// another segment moves a video one, so every node computes it alike from the
// same playlist. An audio one is moved by its session's latest video move
// (#2354), below.
//
//   - The PDT must be a whole number of the track's ticks within R, the PDT
//     text's printed resolution (#1244's tolerance; the user's (b) on #1249),
//     or the segment is refused pdt-off-grid.
//   - A video segment's position is PDT / d. Within R plus one tick of a whole
//     d, its first unit is placed on that d; otherwise it is refused
//     pdt-off-grid, a gap the channel fills.
//   - An audio segment is placed at its own offset, PDT − tfdt, moved by
//     what the session's latest placed video was moved (#2354, the one thing
//     carried, so the channel keeps the source's own A/V relation), and
//     judged against no d.
func (f *follower) place(tfdt, scale int64, video bool, seg pulled) (int64, error) {
	b := f.s.branch
	// The PDT's fraction of a second in ticks, in units of 10⁻⁹ of a tick,
	// and the text's resolution in the same units, as the bridge judges it
	// (hack/cmafposter/bridge.go, shiftToPDT), plus a derived PDT's slack
	// (derivePDTs), which every use of R below takes.
	const nano = int64(time.Second)
	product := int64(seg.pdt.Nanosecond()) * scale
	whole, residue := product/nano, product%nano
	if 2*residue >= nano {
		whole++
	}
	resolution := scale * (int64(math.Pow10(9-seg.pdtDigits)) + int64(seg.pdtSlack)) // in 10⁻⁹ of a tick
	tolerance := "the PDT text's printed resolution"
	if seg.pdtSlack > 0 {
		tolerance += " plus the slack of the EXTINFs it was derived across"
	}
	if distance := min(residue, nano-residue); distance > resolution {
		return 0, refusePull(RefusedPDTOffGrid,
			"media sequence %d's PDT is %.3g of a tick from a whole one of the track's 1/%d s, beyond %s",
			seg.sequence, float64(distance)/float64(nano), scale, tolerance)
	}
	// R in whole ticks: the printed resolution plus the tick the PDT was
	// rounded to. A whole number of ticks is within it when no more than this.
	r := (resolution + nano) / nano
	if half := int64(b.options.SegmentDuration) * scale / 2 / nano; seg.pdtSlack > 0 && half > 0 {
		// A derived R is capped at d/2, half the channel's grid segment
		// (options.SegmentDuration, the user's decision on #2360): past it a
		// forward step of one d, on whole-second EXTINFs, would not be told.
		r = min(r, half)
	}
	at := seg.pdt.Unix()*scale + whole
	onPDT := at
	d, err := b.options.gridTicks(scale)
	if video {
		switch {
		case err != nil:
			return 0, refusePull(RefusedPDTOffGrid,
				"media sequence %d's PDT cannot be placed on the grid: the channel's %s segments are not a whole "+
					"number of the video track's 1/%d s", seg.sequence, b.options.SegmentDuration, scale)
		case d > 0:
			n := nearest(at, d)
			if gap := at - n*d; max(gap, -gap) > r {
				return 0, refusePull(RefusedPDTOffGrid,
					"media sequence %d's PDT is %s from the channel's %s grid, beyond %s", seg.sequence,
					ticksDuration(gap, scale), b.options.SegmentDuration, tolerance)
			}
			at = n * d
			if err := f.placedVideo(videoMove{track: f.track, position: n, ticks: at - onPDT, scale: scale}, seg); err != nil {
				return 0, err
			}
		}
	} else if moved := f.s.moved; moved != nil {
		at += moved.in(scale)
	}
	offset := at - tfdt
	f.tell(offset, at, scale, r, seg.sequence)
	f.s.movedOffPDT(f.track, ticksDuration(at-onPDT, scale))
	return offset, nil
}

// videoMove is a video segment's move off its PDT onto the grid: the track
// that placed it, its grid position, and the move in ticks of scale.
type videoMove struct {
	track                  api.TrackID
	position, ticks, scale int64
}

// in is the move in ticks of another scale, to the nearest.
func (m videoMove) in(scale int64) int64 {
	return int64(math.Round(float64(m.ticks) * float64(scale) / float64(m.scale)))
}

// agrees is whether m and o are one move within place's rounding of each to
// its own ticks (#2681). place takes a fraction in [k − ½, k + ½) of a tick to
// k, so two moves from one PDT differ by less than half a tick of each scale:
// in seconds |m − o| < 1/(2·m.scale) + 1/(2·o.scale), multiplied through by
// 2·m.scale·o.scale. At one timescale that is no difference at all.
func (m videoMove) agrees(o videoMove) bool {
	diff := m.ticks*o.scale - o.ticks*m.scale
	return 2*max(diff, -diff) < m.scale+o.scale
}

// placedVideo holds a video segment's move as the session's when its position
// is the latest placed (#2354). A rendition moved otherwise than the one that
// first placed the same position is refused, whichever of them is ahead: the
// audio follows one move. A position is held while it is within the input's
// PlaylistEntries (the channel's window over d, plus three) of the newest
// placed, at most that many plus one: a rendition behind places what its
// playlist lists, and one further behind is past what the channel can still
// publish. The first placement's fetch time is the session's margin (D-2536-1).
// Moves are compared within place's rounding, so renditions at two timescales
// under one PDT agree (#2681). Called under writing.
func (f *follower) placedVideo(m videoMove, seg pulled) error {
	s := f.s
	if other, ok := s.videoAt[m.position]; ok && other.track != f.track && !m.agrees(other) {
		return refusePull(RefusedPDTOffGrid,
			"media sequence %d's PDT moves the video %s onto the grid, and the rendition %s's at the same "+
				"position moved %s; renditions must agree, since the audio follows one move", seg.sequence,
			ticksDuration(m.ticks, m.scale), other.track, ticksDuration(other.ticks, other.scale))
	} else if !ok {
		if s.videoAt == nil {
			s.videoAt = map[int64]videoMove{}
		}
		s.videoAt[m.position] = m
	}
	if s.moved == nil {
		s.first, s.margin = m.position, seg.took
	}
	if s.moved == nil || m.position >= s.moved.position {
		s.moved = &m
	}
	for position := range s.videoAt {
		if position < s.moved.position-int64(s.branch.input.Pull.PlaylistEntries) {
			delete(s.videoAt, position)
		}
	}
	return nil
}

// waits is whether an audio track holds off joining its playlist until its
// session's first video: on the inherited anchor its first video placement, so
// the audio is moved by it from its first segment (#2354); on the arrival-time
// anchor its first video unit offered, so audio fetched a whole segment at a
// time cannot fill the anchoring stage's hold before any video reaches it
// (#2528). A session with no video track, or an inherited-anchor playlist that
// lists no PDT, has nothing to wait for.
func (f *follower) waits(segments []*m3u8.MediaSegment) bool {
	if !f.followsVideo(segments) {
		return false
	}
	f.s.writing.Lock()
	defer f.s.writing.Unlock()
	if f.s.grid == 0 {
		return !f.s.video
	}
	return f.s.moved == nil
}

// followsVideo is an audio track, whose playlist lists a PDT on the inherited
// anchor, in a session that declares a video track.
func (f *follower) followsVideo(segments []*m3u8.MediaSegment) bool {
	s := f.s
	if len(segments) == 0 || s.grid > 0 && segments[len(segments)-1].ProgramDateTime.IsZero() {
		return false
	}
	audio, video := false, false
	for _, track := range s.branch.input.Tracks {
		audio = audio || (track.ID == f.track && track.Kind == demux.KindAudio)
		video = video || track.Kind == demux.KindVideo
	}
	return audio && video
}

// withVideo is the media sequence an audio track joins its playlist at on its
// first join in a session, its video placed: the earliest listed segment that,
// moved as its video was, ends after the start of the session's first placed
// position and whose deadline is more than the session's margin away, so audio
// and video start at the same position on every start, restart and redial (the
// user's option 2 on #2428, 2026-11-25), and nothing is fetched only to be
// dropped (review r4's B4). The margin is how long the fetch that placed the
// session's first video took, measured on this rig, not tuned (D-2536-1): a
// segment due sooner would land late, so it is skipped as one past its deadline
// is. Not ok for a later join, after idle, or when no listed segment is both:
// the track joins at its newest as before.
func (f *follower) withVideo(seqNo uint64, segments []*m3u8.MediaSegment, texts map[string]listed,
	began time.Time) (uint64, bool) {
	s := f.s
	if f.rejoin || !f.followsVideo(segments) {
		return 0, false
	}
	s.writing.Lock()
	moved, first, margin := s.moved, s.first, s.margin
	s.writing.Unlock()
	if moved == nil {
		return 0, false
	}
	start := time.Unix(0, 0).Add(time.Duration(first) * s.branch.options.SegmentDuration)
	move := ticksDuration(moved.ticks, moved.scale)
	now := s.branch.options.Clock.Now()
	for i, segment := range segments {
		extinf := extinfOf(segment, texts[segment.URI])
		if !segment.ProgramDateTime.IsZero() && segment.ProgramDateTime.Add(move+extinf).After(start) &&
			now.Add(margin).Before(f.deadline(segment.ProgramDateTime, extinf, began)) {
			return seqNo + uint64(i), true
		}
	}
	return 0, false
}

// trackMoves is each track's latest move off its own PDT on one channel, beside
// the session that placed it (#2356). Every branch of one Composite start shares
// it, so a track reads against the reference whichever input carries each.
// Lock order: mu, then the arbiter's (carries), then the reporter's (Health.mu).
type trackMoves struct {
	mu    sync.Mutex
	moves map[api.TrackID]trackMove
}

type trackMove struct {
	move time.Duration
	by   *hlsSession
}

// movedOffPDT records how far place moved a track off its own PDT, a video onto
// a whole d and an audio by its session's video (#2354), and reports it less the timing reference
// track's latest move as the track's offset (#2356): 0 on any source whose
// tracks place on their PDTs. A move of the reference reports every track again.
// A standby's moves, for media the channel never carried, report nothing, and
// an input that stops carrying the channel drops the moves it recorded.
func (s *hlsSession) movedOffPDT(track api.TrackID, move time.Duration) {
	b := s.branch
	channel, reference := b.options.Pull.moves, b.options.Pull.ReferenceVideo
	if channel == nil || reference == "" {
		return
	}
	channel.mu.Lock()
	defer channel.mu.Unlock()
	if !b.options.Pull.PDT.carries() {
		for id, moved := range channel.moves {
			if moved.by == s {
				delete(channel.moves, id)
			}
		}
		return
	}
	if channel.moves == nil {
		channel.moves = map[api.TrackID]trackMove{}
	}
	channel.moves[track] = trackMove{move: move, by: s}
	ref, placed := channel.moves[reference]
	switch {
	case !placed:
	case track == reference:
		for id, moved := range channel.moves {
			b.report.TrackOffset(id, moved.move-ref.move)
		}
	default:
		b.report.TrackOffset(track, move-ref.move)
	}
}

// tell names a step: a segment whose offset differs by more than r ticks, the
// larger R of the two (#2360), from the one placed before it in media-sequence
// order (ADR-0015 behaviour 1, the user's (c) on #1249). It tells only and
// moves nothing. A step within r of a whole number of d is told as that many
// d, so audio's text rounding does not make the forward step the channel
// fills look fractional. A segment fetched after a later one (#1286) judges
// nothing, so the order a load was fetched in tells no step.
func (f *follower) tell(offset, at, scale, r int64, sequence uint64) {
	b := f.s.branch
	if f.told && sequence < f.judged {
		return
	}
	previous, first := f.last, !f.told
	r, f.lastR = max(r, f.lastR), r
	f.last, f.judged, f.told = offset, sequence, true
	if first {
		b.log.Info("an hls-pull track is placed on its playlist's PDT", "track", string(f.track),
			"offsetTicks", offset, "timescale", scale)
		return
	}
	diff := offset - previous
	if max(diff, -diff) <= r {
		return
	}
	step := ticksDuration(diff, scale)
	if d, err := b.options.gridTicks(scale); err == nil && d > 0 {
		if k := nearest(diff, d); k != 0 && max(diff-k*d, k*d-diff) <= r {
			step = time.Duration(k) * b.options.SegmentDuration
		}
	}
	position := f.positionOf(at, scale)
	f.s.said.warn(b.log, "pdt-step", b.input.Name+"/"+string(f.track),
		"an hls-pull track's PDT stepped against its media; the media follows the PDT, so a forward step leaves "+
			"its positions to the filler and a backward one's repeated media is dropped",
		"track", string(f.track), "sequence", sequence, "step", step, "position", position)
	b.options.Pull.PDT.Add(PDTFact{Track: f.track, Position: position, Step: step, At: b.options.Clock.Now()})
}

// nearest is the whole number of d nearest ticks, a half rounded away from
// zero.
func nearest(ticks, d int64) int64 {
	k := ticks / d
	if rest := ticks - k*d; 2*rest >= d {
		k++
	} else if 2*rest <= -d {
		k--
	}
	return k
}

// ticksDuration is ticks of a 1/scale s timescale as a duration.
func ticksDuration(ticks, scale int64) time.Duration {
	return time.Duration(float64(ticks) / float64(scale) * float64(time.Second))
}

// positionOf is the grid position a time in a track's ticks of scale lands in:
// the division by d in those ticks, or, where d is not a whole number of them,
// the same division done in floating point.
func (f *follower) positionOf(ticks, scale int64) int64 {
	options := f.s.branch.options
	if d, err := options.gridTicks(scale); err == nil && d > 0 {
		return ticks / d
	}
	return int64(math.Floor(float64(ticks) * float64(time.Second) /
		(float64(options.SegmentDuration) * float64(scale))))
}

// checkExtinf names once per track a segment whose samples last longer or
// shorter than its EXTINF by more than the EXTINF's printed resolution
// (decision 7). The units are placed by the sample table either way.
func (f *follower) checkExtinf(span int64, extinf time.Duration, digits int) {
	samples := time.Duration(span * int64(time.Second) / deliveredTimescale)
	resolution := time.Second / time.Duration(math.Pow10(digits))
	if gap := samples - extinf; gap > resolution || -gap > resolution {
		f.s.branch.once("hls-extinf-"+string(f.track),
			"an hls-pull segment's samples last other than its EXTINF says, past the EXTINF's printed "+
				"resolution; the units are placed by their sample table",
			"track", string(f.track), "samplesMs", samples.Milliseconds(), "extinfMs", extinf.Milliseconds())
	}
}

var (
	_ unitProducer = (*hlsSession)(nil)
	_ tailCounter  = (*hlsSession)(nil)
	_ constructor  = newHLSPullSource
)

// newHLSPullSource is ING-15's constructor.
var newHLSPullSource = branchSource(dialHLSPull)

// This file is the whole of hls-pull, registration included (registry.go).
func init() { register(TransportHLSPull, newHLSPullSource) }
