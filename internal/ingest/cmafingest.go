package ingest

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// DASH-IF CMAF-Ingest Interface 1: the receiver half (ING-14, FR-3,
// m3-contribution AD-2, AD-4, AD-9).
//
// # The specification this was written against, pinned on reading
//
// DASH-IF Live Media Ingest Protocol, as served at https://dashif.org/Ingest/
// and read on 2026-09-15. The document's masthead prints "Technical
// Specification, 28 February 2024" and §1.1 states "The current version of the
// protocol is 1.2"; §5.4 gives the identifier http://dashif.org/ingest/v1.2.
//
// The pin has a caveat that matters, so it is written down rather than
// discovered later: **the served document is built from the project's master
// branch and carries content added after v1.2 was published.** The masthead date
// is hardcoded (it stopped tracking content in 2024), and the labl clause this
// file implements — §6.3 item 12 — entered master on 2026-08-07. So a reader who
// fetches the frozen v1.2 will not find §6.3 item 12 at all. Every clause cited
// below is cited by the section number the 2026-09-15 rendering prints.
//
// Clause citations are per rule, at the rule. What the document does *not* say
// is recorded too, in the deviations below, because four of the things this
// receiver does are ours and not the protocol's.
//
// # Deviations from the read specification
//
//  1. **Both POST shapes are accepted; only one of them is the protocol's.**
//     §6.2 item 3 says "a single HTTP POST or PUT request message body MUST
//     contain one CMAF segment", and §6.2 item 4 allows chunked transfer
//     encoding within such a request when the length is unknown. A
//     long-running chunked POST carrying an init segment and then every
//     fragment of a track is therefore *not* what Interface 1 specifies — it is
//     what several deployed encoders do, and what this receiver's own poster
//     does. Accepting it is a superset: the specified shape is accepted
//     unchanged, and the extra shape costs nothing because the decoder reads
//     boxes from a stream either way.
//  2. **Bearer authentication is not in the document.** §5.2 item 5 requires at
//     least one of HTTP Basic (RFC 7617), TLS client certificates, or HTTP
//     Digest (RFC 7616). There is no bearer-token clause anywhere in it. The
//     door's schema declares "none", "bearer" and "basic" (listeners.cue
//     #IngestAuth) and this implements all three; bearer is this project's
//     addition, chosen for the reason the control listener's is, and Digest is
//     not implemented. An encoder that can only do Digest is not served by this
//     door.
//  3. **An unauthenticated request is answered 401, not 403.** §5.3 item 4 says
//     the receiving entity SHALL return 403 Forbidden when it cannot process a
//     request "due to authentication or permission problems, or incorrect
//     path". This answers 401 Unauthorized with a WWW-Authenticate challenge,
//     because RFC 9110 §15.5.2 reserves 401 for a request that has not
//     authenticated and 403 for one that has and is still refused, and because
//     a basic-auth encoder needs the challenge to know which realm to present.
//     The consequence is stated rather than hidden: §5.2 item 8 tells an ingest
//     source to retry with updated credentials on a *403*, so an encoder that
//     implements that clause literally will not recognise this 401 as the
//     credential error it is. An incorrect *path* is answered under §5.3's own
//     codes (see the table below), which is where the clause's other half is
//     honoured.
//  4. **The per-fragment byte budget is ours.** The document says nothing about
//     a receiver bounding what it accepts: there is no maximum body, fragment
//     or segment size, no 413, and no clause permitting a receiver to close an
//     in-flight POST (every connection-closing obligation in §5.3 item 3a,
//     §6.2 items 5 and 7 and §5.2 items 9 and 10 is the *source's*). The budget
//     exists because this is the epic's largest hostile surface (AD-9) and a
//     chunked POST has no length to cap. Its refusal is answered 400 under
//     §5.3 item 5e, which is a MUST for "all other scenarios" and therefore
//     forecloses the 413 Content Too Large that would otherwise be the natural
//     code.
//
// # The status code each refusal earns
//
// §5.3 item 5 is the whole of the vocabulary the document gives a receiver, and
// it does not give one code per condition — so several reasons share a code and
// each one says which clause it is answering under. A reason is a metric label
// (MON-12) and the code is what the encoder acts on; they are not the same
// alphabet and this table is deliberately not a bijection.
//
//	404 Not Found          the publishing point is not available (§5.3 item 5a):
//	                       no declared input's path is a prefix of this one, or
//	                       the input that declares it has no branch bound yet.
//	403 Forbidden          an incorrect path (§5.3 item 4): the prefix matched
//	                       and the object names no declared track, or names a
//	                       track on an input whose transport is not this one.
//	401 Unauthorized       no or wrong credential. Deviation 3 above.
//	405 Method Not Allowed anything but POST or PUT (§5.2's NOTE: the two are
//	                       functionally interchangeable throughout).
//	408 Request Timeout    one of this receiver's own deadlines expired under an
//	                       open POST: its idle bound (RefusedIdle, a reported
//	                       loss once every track is past it) or
//	                       listeners.readTimeout's whole-request one
//	                       (RefusedRequestDeadline, which is never a loss).
//	                       Not a condition the document has a code for
//	                       either, and RFC 9110 §15.5.9 is exactly it — "the
//	                       server did not receive a complete request message
//	                       within the time that it was prepared to wait" —
//	                       including its closing advice that the client MAY
//	                       repeat the request.
//	503 Service Unavail.   the publishing point exists and its branch is *still*
//	                       rebinding after a loss, having outlasted the wait the
//	                       door gives such a request (RefusedRebinding),
//	                       answered with a Retry-After. §5.3 item 5a's 404 is
//	                       the answer for a path that names nothing, and telling
//	                       a recovering encoder that would be telling it the
//	                       wrong thing about itself (#232). Also a new source
//	                       while the node drains (RefusedDraining), with no
//	                       Retry-After: this node will not be ready again.
//	412 Precondition Fail  a fragment before the track's CMAF header
//	                       (§5.3 item 5c, "missing or incorrect initialization
//	                       fragment").
//	415 Unsupported Media  a codec this build does not package, or one it
//	                       packages carrying values it cannot describe — an
//	                       audio layout outside mono and stereo, a coded size
//	                       that does not fit its fields (§5.3 item 5b).
//	429 Too Many Requests  a door limit (AD-9's limiter). Not a condition the
//	                       document has a code for, so RFC 6585 §4's is used:
//	                       400 would send a conforming source into §5.3 item 2's
//	                       "resend the object" loop, which is the opposite of
//	                       what a rate refusal is asking for.
//	                       A fragment that cannot be placed on the channel's
//	                       grid — off it, opening on a non-sync sample, or on a
//	                       timeline that is not wall-clock at all — is a 400 by
//	                       the same clause: the document has no code for "your
//	                       timeline is wrong", and 400 is what §5.3 item 5e
//	                       requires of everything it does not name.
//	400 Bad Request        everything else (§5.3 item 5e, a MUST): a malformed
//	                       path, a fragment over the budget or over the sample
//	                       bound, a metadata box over its bound, an undecodable
//	                       fragment, a timescale change.
//
// The document specifies no success code (the word does not appear in §5.3's
// list). A completed request is answered 200 with an empty body.
//
// # The fragment reader
//
// How a POST's boxes become access units is cmafread.go, which hls-pull reads its
// segments through as well: the bounds on what is read, the timescale learned
// from the wire, and the refusals a channel on an inherited timeline needs. This
// file is the door: the paths, the credentials, the sessions and the answers.

// TransportCMAFIngest is the transport name, as the schema spells it
// (input.cue's #Address disjunction).
const TransportCMAFIngest = "cmaf-ingest"

// CMAFIngestEdge is the open_origin_dropped_units_total edge this door counts on
// (#658): the units a session still held when it closed, and the rest of any
// fragment a POST was delivering into it. internal/monitor names it in its edge
// vocabulary from here, so the string is spelled once.
const CMAFIngestEdge = TransportCMAFIngest

// The reasons this door refuses, which are the reason label values of
// open_origin_ingest_refusals_total{transport="cmaf-ingest"} (#156's series).
//
// A closed set declared in the transport's own file, which is the contract that
// series' help text states: the limiter's three live in limits.go and these are
// this transport's. They are bounded by the code and never by the wire (MON-12),
// and none of them carries a path, a credential or a peer (OPS-5) — the label is
// the class of refusal and the log line is where the detail goes.
const (
	// RefusedPathEmpty is a request whose path is empty or is the bare root, so
	// it names no publishing point at all.
	RefusedPathEmpty = "path-empty"

	// RefusedPathTooLong is a path longer than maxIngestPath, or one with more
	// segments after the declared prefix than Interface 1 can produce. It is
	// refused on its length before anything indexes it.
	RefusedPathTooLong = "path-too-long"

	// RefusedPathTraversal is a path with a "." or ".." segment. Nothing in this
	// receiver opens a file, so traversal cannot escape a directory here — it is
	// refused because a path that needs normalising to be matched is a path two
	// implementations will match differently, and the routing table is a
	// security boundary between channels.
	RefusedPathTraversal = "path-traversal"

	// RefusedPathUnknownChannel is a path no declared input's prefix matches.
	RefusedPathUnknownChannel = "path-unknown-channel"

	// RefusedPathUnknownTrack is a path whose prefix matched and whose object
	// names no declared track on that input.
	RefusedPathUnknownTrack = "path-unknown-track"

	// RefusedPathTransport is a path that matched an input whose transport is
	// not cmaf-ingest. It is unreachable through the composition root, which
	// builds the routing table from this transport's branches only, and it is
	// refused here anyway: the table is what separates two operators' channels,
	// and a guard on a boundary is worth its four lines even when the caller is
	// this repository.
	RefusedPathTransport = "path-transport"

	// RefusedUnauthorized is a missing, malformed or wrong credential. The
	// refusal names neither the credential nor which half of it was wrong
	// (OPS-5).
	RefusedUnauthorized = "unauthorized"

	// RefusedMethod is a request that is not a POST or a PUT.
	RefusedMethod = "method"

	// RefusedNotBound is a path whose input is declared and whose branch has not
	// bound yet — a node still starting, or a channel that is stopped.
	RefusedNotBound = "not-bound"

	// RefusedRebinding is a path whose branch has just reported a loss and is
	// between that report and its next bind (#232).
	//
	// It exists because the encoder that arrives in that window is almost
	// always the one whose loss opened it — the dying poster's other track,
	// retrying, which is what every reconnect loop does — and until this reason
	// existed it was answered 404 path-unknown-channel, "the request path
	// routes nowhere". That is the answer a *misconfigured* encoder earns and
	// it is not one a sensible client retries, so an ordinary recovery both
	// read like an operator error and moved the counter an operator alerts on
	// for one.
	//
	// It is a *rare* reason by design, because such a request is now held
	// until the route comes back rather than refused at all (rebindHold): a
	// status an encoder may retry is worth nothing when the encoder does not,
	// which the live matrix measured. What is left here is a rebind that
	// outlasted the door's patience, answered 503 with a Retry-After — the
	// publishing point exists, this receiver is still not ready for it, come
	// back.
	RefusedRebinding = "rebinding"

	// RefusedRequestDeadline is a request this door ended because
	// listeners.cmafIngest.readTimeout expired — http.Server's deadline on the
	// whole request, measured from the instant it started. It is reachable
	// only with sourceIdleTimeout at "0s": while that is set it re-arms the
	// read deadline on every read, and the loader refuses a readTimeout beside
	// it (#1152).
	//
	// **It is deliberately not RefusedIdle, and the difference is not
	// pedantry.** An idle bound expiring means the source stopped sending, and
	// this door reports that as a loss once every track has. A whole-request
	// deadline expiring means only that a request got old, which on this door
	// is what happens to a perfectly healthy chunked encoder every readTimeout
	// seconds — so reporting *that* as a loss would give such an encoder a
	// branch rebind on a timer for ever. Measured on 2026-09-21 before the two were split: a
	// wedged arm with readTimeout 5s and no idle bound filled 4.3 s after the
	// freeze and logged "the input went away", which looks like an improvement
	// and is a healthy encoder's outage in disguise.
	//
	// So the request is ended and answered 408, and nothing is reported. It is
	// still not the encoder's fault and still not RefusedFragmentMalformed,
	// which is what it was counted as until #237. An operator who sees this
	// counter move is looking at their own readTimeout, and the answer is to
	// set it to "0s" and use sourceIdleTimeout instead.
	RefusedRequestDeadline = "request-deadline"

	// The reason a bound input that has delivered nothing earns is
	// RefusedIdle, and it is declared in ertmp.go rather than here for the
	// reason RefusedRepublish is declared in srt.go: "the peer stopped sending
	// and this node let go" is one fact wherever it happens, and MON-12 wants
	// one label for it and not one spelling per door.
	//
	// On this door it is what CMAFIngestOptions.SourceIdleTimeout counts,
	// whether the silence falls inside an open POST or between two of them
	// (#235, #237), once per track per silence — and it is the only reason
	// this door uses that can be a *loss* as well as a refusal. When every
	// track is past the bound the branch above is told its input went away,
	// which is what ends the outage; one track past it while another delivers
	// is counted and logged and nothing more, and the channel's own starvation
	// rule fills that track alone (#1271). The refusal — 408, where there is
	// still a request to answer — is what releases the connection a wedged
	// encoder is holding. Before it, a receiver-side deadline expiring was
	// counted and logged as RefusedFragmentMalformed, so "your encoder sent
	// something bad" and "your encoder sent nothing for N seconds" were one
	// line and one counter.
)

// maxIngestPath bounds a request path before anything walks it.
//
// 1024 bytes, which is far more than Interface 1 needs — a publishing point, a
// track name and an object name — and far less than the 8 KB of request line
// Go's server will read. The bound exists so that the refusal is on the length
// and not on the work: a path is split, lower-cased and compared against every
// declared prefix, and all of that is linear in a number the peer chooses.
const maxIngestPath = 1024

// maxIngestPathSegments is how many segments may follow a declared prefix.
//
// Two: the track and the object. §6.2 item 9 lets an ingest source append "a
// separate relative path ... for ingesting each different track or track
// segment", and the two shapes that reach this door are <track> (the whole
// stream or one fragment posted to the track's own URL) and <track>/<object>
// (ffmpeg's dash muxer, whose media segment name is templated per fragment).
// Anything deeper is a path this receiver cannot route, refused on its shape
// rather than searched.
const maxIngestPathSegments = 2

// ingestRoute is one bound input as the door's routing table holds it: the path
// an encoder POSTs to, and the tracks it may post.
//
// The track set is a map from the operator's declared name to the TrackID
// because those are the same string today and need not stay so — and because a
// declared track name is a storage-key component (input.cue #Track.name), which
// is exactly why the wire may select one and never mint one.
type ingestRoute struct {
	// Prefix is the input's declared path, normalised by normaliseIngestPath.
	Prefix string

	// Transport is the input's declared transport. Anything but
	// TransportCMAFIngest is refused under RefusedPathTransport.
	Transport string

	// Channel and Input name the route for the log.
	Channel api.ChannelID
	Input   string

	// Tracks is the declared track set, keyed by name.
	Tracks map[string]api.TrackID

	// session is what a POST on this route delivers into. It is nil only in a
	// test of the path decision, which needs no session to reach a refusal.
	session *cmafSession

	// owner is the context of the branch that attached the route. Once it has
	// ended, the route belongs to a stopped channel whose session has not
	// detached yet, and attach lets a successor take it (#556).
	owner context.Context
}

// normaliseIngestPath is the one spelling of a path this door compares.
//
// A leading slash and no trailing one, so that a document's "live/ch1",
// "/live/ch1" and "/live/ch1/" are one publishing point rather than three, and
// so that a prefix match cannot succeed on half a segment: with the trailing
// slash gone, "/live/ch1" is a prefix of "/live/ch1/video" and is not a prefix
// of "/live/ch10".
func normaliseIngestPath(path string) string {
	path = strings.TrimSuffix("/"+strings.Trim(path, "/"), "/")
	if path == "" {
		return "/"
	}
	return path
}

// routeIngestPath is the whole path decision: which declared input a POST is
// for, which of its tracks, and what the object is called.
//
// It is a pure function over the routing table so that its table test is the
// six refusals and nothing else has to be stood up to reach them. The refusal
// order is the order of cost, which is also the order of trust: the length
// before the split, the split before the traversal scan, and the routing table
// last, because that is the only step whose cost is the table's size.
//
// Two shapes route to no track at all, and the caller tells them apart by the
// object name:
//
//   - **No remainder** is the liveness probe of §6.2 item 1 — "an HTTP POST or
//     HTTP PUT request with the CMAF header, or an empty request, to the
//     POST_URL" — which names no track by construction. The caller answers it
//     without reading a body.
//   - **One remaining segment ending in `.mpd`** is the manifest of §6.2 item
//     2: before the CMAF headers, an ingest source "SHOULD post a DASH manifest
//     with extension .mpd to the publishing_point_URL with no extra relative
//     path beyond the manifest filename". ffmpeg's dash muxer does, every time
//     it refreshes — measured on the lane, once a fragment, for the length of
//     the stream. It names no track because it is about all of them, and this
//     receiver derives its own manifests from the grid, so the object is read
//     under the budget and discarded. Refusing it, which is what this function
//     did first, produced a 403 per manifest refresh and a channel that was
//     live while its door logged a warning every two seconds.
func routeIngestPath(path string, routes []ingestRoute) (
	route *ingestRoute, track api.TrackID, object string, reason string) {

	if len(path) > maxIngestPath {
		return nil, "", "", RefusedPathTooLong
	}
	if path == "" || path == "/" {
		return nil, "", "", RefusedPathEmpty
	}

	// Every segment, including the prefix's, is checked for traversal before the
	// table is consulted: a "." or ".." anywhere means the peer sent a path that
	// has to be normalised to be understood, and this door compares paths it
	// does not normalise.
	segments := strings.Split(strings.Trim(path, "/"), "/")
	for _, segment := range segments {
		switch segment {
		case "":
			// An empty segment is "//" or a trailing slash inside the path. It
			// is the same class as traversal for the same reason: two
			// implementations collapse it differently.
			return nil, "", "", RefusedPathTraversal
		case ".", "..":
			return nil, "", "", RefusedPathTraversal
		}
	}

	normalised := normaliseIngestPath(path)
	for i := range routes {
		prefix := routes[i].Prefix
		if normalised != prefix && !strings.HasPrefix(normalised, prefix+"/") {
			continue
		}
		if routes[i].Transport != TransportCMAFIngest {
			return nil, "", "", RefusedPathTransport
		}

		remainder := strings.Trim(strings.TrimPrefix(normalised, prefix), "/")
		if remainder == "" {
			// The probe: the POST_URL itself, naming no track.
			return &routes[i], "", "", ""
		}
		parts := strings.Split(remainder, "/")
		if len(parts) > maxIngestPathSegments {
			return nil, "", "", RefusedPathTooLong
		}
		if len(parts) == 1 && isIngestManifest(parts[0]) {
			// §6.2 item 2's manifest: no track, and an object name the caller
			// reads the body of and drops.
			return &routes[i], "", parts[0], ""
		}
		named, ok := declaredIngestTrack(routes[i].Tracks, parts[0])
		if !ok {
			return nil, "", "", RefusedPathUnknownTrack
		}
		if len(parts) == 2 {
			object = parts[1]
		}
		return &routes[i], named, object, ""
	}
	return nil, "", "", RefusedPathUnknownChannel
}

// isIngestManifest reports whether a path segment is the DASH manifest of §6.2
// item 2.
//
// By its extension and case-insensitively, which is what the clause says ("a
// DASH manifest with extension .mpd") and all it says: the filename is the
// source's to choose, and ffmpeg's dash muxer takes it from the output URL. An
// HLS playlist is not accepted, because Interface 1 names only the DASH one —
// the HLS half of this protocol is Interface 2 and is another task's.
func isIngestManifest(segment string) bool {
	return strings.EqualFold(filepath.Ext(segment), ".mpd")
}

// declaredIngestTrack is the declared track a path segment selects.
//
// Two spellings are unwrapped, both from §6.2 item 9. The deprecated
// Streams(name) keyword — "if not [derived from the manifest], the
// Streams(stream_name) keyword (deprecated) shall be used to signal the name of
// the cmaf track representation" — and a file extension, because a track posted
// to its own URL is posted to an object name, and "video.cmfv" and "video" are
// the same track under CMAF's own file extensions.
//
// The whole segment is looked up first, so a track an operator named "audio.en"
// is reached as "audio.en" and never truncated to a declared "audio". Only on a
// miss is the last extension dropped, and only from the end, so "audio.en.cmfa"
// still reaches it. Nothing here mints a name: a miss is
// RefusedPathUnknownTrack.
func declaredIngestTrack(tracks map[string]api.TrackID, segment string) (api.TrackID, bool) {
	if wrapped := strings.TrimPrefix(segment, "Streams("); wrapped != segment {
		segment = strings.TrimSuffix(wrapped, ")")
	}
	if track, ok := tracks[segment]; ok {
		return track, true
	}
	if dot := strings.LastIndex(segment, "."); dot > 0 {
		track, ok := tracks[segment[:dot]]
		return track, ok
	}
	return "", false
}

// ingestRefusalStatus is the HTTP status one refusal earns, and the table in
// this file's header is its documentation.
//
// A switch and not a map, because a reason this build adds and forgets to place
// here is a refusal answered 400 by the default arm — which is §5.3 item 5e's
// own answer and therefore never wrong, only less specific. A map with a
// missing key would answer 0.
func ingestRefusalStatus(reason string) int {
	switch reason {
	case RefusedPathUnknownChannel, RefusedNotBound:
		return 404
	case RefusedPathUnknownTrack, RefusedPathTransport:
		return 403
	case RefusedUnauthorized:
		return 401
	case RefusedMethod:
		return 405
	case RefusedIdle, RefusedRequestDeadline:
		return http.StatusRequestTimeout
	case RefusedRebinding, RefusedDraining:
		return http.StatusServiceUnavailable
	case RefusedNoInit:
		return 412
	case RefusedUnsupportedCodec, RefusedInitUnpackageable:
		return 415
	case RefusedConnections, RefusedAttempts, RefusedBytes:
		return 429
	default:
		return 400
	}
}

// idleBody is the per-request half of the door's idle clock: a read deadline
// re-armed on every read, so what it bounds is the gap between bytes rather
// than the length of the request.
//
// That distinction is the whole of #237's first point. listeners.readTimeout
// reaches http.Server.ReadTimeout, which Go measures from the instant the
// request *starts*, and on this door a healthy chunked POST lasts as long as
// the programme — so any positive value there cuts a healthy encoder on a timer
// (measured: 5.002 s after the request began, 3.5 s after the encoder froze).
// A deadline pushed forward by every read cuts only an encoder that has stopped
// sending.
//
// **The deadline is read off time.Now and not the node's injected clock**, for
// the reason ertmp.go's handshake deadline is: it is a socket deadline in the
// kernel's own time base, and NFR-5's rule is about the instants this pipeline
// reasons about — arrival stamps, grid positions, backoff — not about when a
// file descriptor gives up. The clock-driven half of the same bound is
// cmafSession.watchIdle, which does take the injected one.
//
// A connection that cannot carry a deadline — HTTP/2, or a test's recorder —
// disarms this after the first attempt and is covered by that watchdog alone.
type idleBody struct {
	from io.Reader
	set  func(time.Time) error
	idle time.Duration

	// armed says this reader has set a deadline of its own at least once, so a
	// deadline error on this request is *its* and not http.Server.ReadTimeout's.
	// The two are answered differently — RefusedIdle is a loss and
	// RefusedRequestDeadline is not — and they are otherwise indistinguishable:
	// both arrive as os.ErrDeadlineExceeded off the same connection. A
	// readTimeout short enough to fire before this reader's first Read is the
	// one case the flag decides, and it decides it the honest way round.
	armed bool
}

func (b *idleBody) Read(p []byte) (int, error) {
	if b.set != nil {
		if err := b.set(time.Now().Add(b.idle)); err != nil {
			b.set = nil
		} else {
			b.armed = true
		}
	}
	return b.from.Read(p)
}

// doorBody is the CMAF-Ingest door's request body, which marks the one HTTP/2
// read error that says the input went away (#1491) beyond the ECONNRESET
// budgetReader reads itself: an END_STREAM short of the declared Content-Length,
// the HTTP/2 form of HTTP/1's body cut short of it (user, 2026-11-12, #1790).
//
// Every other HTTP/2 read error, and net.ErrClosed over HTTP/1, is left as it is,
// and readBoxes refuses it fragment-malformed (user, 2026-11-12, #1960): a
// RST_STREAM (an http2StreamError), a dropped connection ("client
// disconnected"), DATA past the Content-Length (the peer's malformed request,
// RFC 9113 §8.1.1), and the node closing the connection under a POST, at
// shutdown or on Serve's failure path.
// An h2 encoder that dies mid-POST therefore gets no immediate SourceLost; the
// user accepted that.
type doorBody struct {
	from io.Reader
	h2   bool
}

// h2ShortOf and h2ShortWrote are how Go's h2 server (net/http's h2_bundle.go,
// endStream) words the error it ends a body with at an END_STREAM short of the
// declared Content-Length: "request declared a Content-Length of %d but only
// wrote %d bytes". It has no type or value of its own to match, so it is matched
// by its words, and TestOverHTTP2ABodyShortOfItsContentLengthIsALoss goes red if
// Go rewords it.
const (
	h2ShortOf    = "request declared a Content-Length of "
	h2ShortWrote = " but only wrote "
)

func (b doorBody) Read(p []byte) (int, error) {
	n, err := b.from.Read(p)
	if err != nil && b.h2 &&
		strings.Contains(err.Error(), h2ShortOf) && strings.Contains(err.Error(), h2ShortWrote) {
		err = fmt.Errorf("%w: %w", errBodyGone, err)
	}
	return n, err
}

// The door: one node-level HTTP handler, and the routing table the branches
// write into (m3-contribution AD-4).
//
// There is exactly one CMAF-Ingest door per process — listeners.cmafIngest is
// node-level, not per channel — and two things have to find each other across
// it: the handler, which cmd/open-origin builds from the document and hands to
// internal/output for binding, and each input's branch, which the registry
// builds when its channel starts. Neither can reach the other through a
// parameter, so the door is a package-level pointer this package owns.
//
// The alternative was a field on CompositeOptions, filled by internal/channel
// and carried to the constructor. It was rejected twice over: a node-level door
// is not a per-channel option, and internal/channel belongs to another task
// this phase. A package-level pointer is honest about what it is — there is one
// door, it is installed once at startup by the composition root, and a build
// with no door installed refuses every cmaf-ingest dial by name rather than
// silently producing nothing.

// The authentication modes, spelled as the schema spells them
// (listeners.cue #IngestAuth).
//
// They are declared here rather than imported because internal/ingest must not
// import internal/config (limits.go's header: the config plane imports this
// package for the transport registry). The composition root passes the
// document's own value straight through, so CUE's disjunction is the only
// source of it — and a mode this package does not know fails the door's
// construction, which fails the start, rather than being read as "none".
const (
	CMAFIngestAuthNone   = "none"
	CMAFIngestAuthBearer = "bearer"
	CMAFIngestAuthBasic  = "basic"
)

// CMAFIngestAuth is the door's resolved credential.
//
// Bytes and not a config.SecretRef: the composition root resolves the reference
// once at bind (config.ResolveSecret) and hands the value down, so a request
// never reads an environment variable or touches the filesystem, and this
// package never learns what a #SecretRef is. The value is compared and never
// logged, rendered or put in a SourceInfo (OPS-5).
type CMAFIngestAuth struct {
	// Mode is one of the three constants above.
	Mode string

	// Credential is the expected bearer token, or the expected
	// "user:password" for basic. One field rather than two because the two
	// modes are exclusive and a second would be a second thing to leave
	// half-set — which is the same argument the schema's own comment makes.
	Credential []byte
}

// CMAFIngestOptions are what the door is built from.
type CMAFIngestOptions struct {
	// Auth is how the door is guarded.
	Auth CMAFIngestAuth

	// Limits are the door's declared bounds (AD-9). Zero on any of them is no
	// limit.
	Limits Limits

	// Clock stamps the instant a POST arrived, which becomes
	// api.MediaUnit.ArrivalTS, and paces the limiter. It is the node's one
	// clock and not time.Now, which is the whole of NFR-5 here.
	Clock timing.Clock

	// Report receives the refusals. Nil reports nothing.
	Report DoorReporter

	// Logger is where the door's own lines go. Nil discards.
	Logger *slog.Logger

	// FragmentBudget is the per-fragment byte budget. Zero means
	// defaultFragmentBudget.
	FragmentBudget int64

	// SourceIdleTimeout is how long a track of a bound input may deliver
	// nothing before this door counts it idle, and the input is reported gone
	// when every track is (#235, #237, #1271). Zero leaves the door with no
	// clock of its own, which is what it had before the field existed; the
	// schema's default is what a node actually runs on
	// (listeners.cmafIngest.sourceIdleTimeout).
	//
	// It is a bound on the gap between *items* and not on a request, which is
	// what makes it the one clock both POST shapes are under: a chunked
	// encoder's open request stops delivering, and a per-fragment encoder stops
	// opening requests, and the door sees the same silence either way.
	SourceIdleTimeout time.Duration
}

// CMAFIngestDoor is the process's CMAF-Ingest door.
type CMAFIngestDoor struct {
	auth CMAFIngestAuth

	// credentialDigest is auth.Credential's CredentialDigest, computed once,
	// when the door is built, as monitor.Auth holds the control token's: a
	// request digests only what it presents (#777). A door in mode none
	// compares nothing with it.
	credentialDigest [sha256.Size]byte

	limiter *Limiter
	clock   timing.Clock
	report  DoorReporter
	log     *slog.Logger
	budget  int64

	// said is the door's refusal lines under refusalLog's rule (#1153).
	said *refusalLog
	idle time.Duration

	// draining refuses every new source. See CMAFIngestDoor.Drain.
	draining atomic.Bool

	// mu guards routes, which the branches write on every bind and redial and
	// the handler reads on every request, and rebinding beside them.
	mu     sync.Mutex
	routes []ingestRoute

	// rebinding is the publishing point of every session that has detached,
	// each held until the instant its grace expires (#232). A request whose
	// path matches one of these waits for the branch to come back rather than
	// being refused at all.
	rebinding map[string]*rebindWait
}

// rebindWait is one publishing point between a reported loss and its next
// bind: a channel attach closes when the route is back, and the instant after
// which this stops being a rebind at all.
type rebindWait struct {
	done  chan struct{}
	until time.Time
}

// rebindGrace is how long a detached publishing point goes on being treated as
// one that is coming back, before it goes back to being an unknown path.
//
// Five redials, and the shape of the number is the point rather than its size:
// a branch that is coming back is back one redialDelay after it reported its
// loss (measured 1.001–1.003 s over three runs, #232), so any grace over one of
// those covers the whole window with margin. What the grace must *not* do is
// last for ever, because detach is also what a stopped channel does — and an
// encoder posting to a publishing point nobody will ever bind again is
// misconfigured, which is exactly what 404 is for. Five seconds of patience
// before that answer is a courtesy; five minutes would be a lie.
const rebindGrace = 5 * redialDelay

// rebindHold is how long one request waits for the branch that serves its
// publishing point to come back, before it is refused instead.
//
// **Waiting rather than refusing is the whole of the second half of #232, and
// the first half was not enough.** Answering the rebind window 503 instead of
// 404 told the truth, and the live matrix then measured what an encoder
// actually does with it: ffmpeg's dash muxer posted its two init objects
// 259 ms into the window, took the 503 and the Connection: close that goes
// with it, went on producing locally for two more seconds against a connection
// the server had shut, and died of a broken pipe without ever retrying — so
// the channel that had just reported a loss never came back at all
// (2026-09-21, TestAnInputThatGoesAwayFillsAndComesBackOnEveryTransport, the
// per-fragment arm, 47 s to the harness's own timeout). A status an encoder
// *may* retry is worth nothing when the encoder does not, and "the receiver
// will be ready in under a second" is not a fact worth ending a contribution
// over.
//
// So the door does what it knows it can: it holds the request until the route
// is back and then serves it, and the encoder sees a POST that took a moment.
// Two redials, because the rebind takes one and the margin is what stops a
// slow branch turning a wait into a refusal after all.
//
// What bounds the cost: a held request is one goroutine and one connection,
// both already counted by the door limiter, and nothing is read off the wire
// while it waits. A node that is draining does not hold at all — there is
// nothing to come back to — and a client that gives up cancels its own
// request, which ends the wait with it.
const rebindHold = 2 * redialDelay

// maxIdleCheck is how coarsely the idle watchdog may sample its bound. See
// cmafSession.arrived.
const maxIdleCheck = 500 * time.Millisecond

// cmafIngestDoor is the one door, installed by NewCMAFIngestDoor.
//
// An atomic pointer rather than a plain variable because a test installs one
// and the read path is concurrent with nothing else at runtime but is
// concurrent with a test's installation.
var cmafIngestDoor atomic.Pointer[CMAFIngestDoor]

// NewCMAFIngestDoor builds the process's CMAF-Ingest door and returns the
// handler internal/output binds.
//
// It installs the door where this package's cmaf-ingest constructor can find
// it, so calling it twice in one process is a programming error rather than two
// doors: the second call would leave the branches of the first pointing at a
// routing table nothing serves.
func NewCMAFIngestDoor(o CMAFIngestOptions) (*CMAFIngestDoor, error) {
	switch o.Auth.Mode {
	case CMAFIngestAuthNone:
		if len(o.Auth.Credential) > 0 {
			return nil, fmt.Errorf("ingest: the cmaf-ingest door has a credential and mode %q, "+
				"so the credential would be resolved and never compared", CMAFIngestAuthNone)
		}
	case CMAFIngestAuthBearer, CMAFIngestAuthBasic:
		if len(o.Auth.Credential) == 0 {
			return nil, fmt.Errorf("ingest: the cmaf-ingest door is in mode %q with an empty "+
				"credential, which no request could present", o.Auth.Mode)
		}
	default:
		return nil, fmt.Errorf("ingest: %q is not a cmaf-ingest authentication mode; "+
			"use %q, %q or %q", o.Auth.Mode,
			CMAFIngestAuthNone, CMAFIngestAuthBearer, CMAFIngestAuthBasic)
	}
	if o.Clock == nil {
		return nil, errors.New("ingest: the cmaf-ingest door needs a clock")
	}
	limiter, err := NewLimiter(TransportCMAFIngest, o.Limits, o.Clock, o.Report)
	if err != nil {
		return nil, err
	}
	log := o.Logger
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	budget := o.FragmentBudget
	if budget <= 0 {
		budget = defaultFragmentBudget
	}

	door := &CMAFIngestDoor{
		auth:             o.Auth,
		credentialDigest: CredentialDigest(o.Auth.Credential),
		limiter:          limiter,
		clock:            o.Clock,
		report:           o.Report,
		log:              log.With("door", "cmafIngest", "transport", TransportCMAFIngest),
		budget:           budget,
		idle:             o.SourceIdleTimeout,
		rebinding:        map[string]*rebindWait{},
		said:             newRefusalLog(o.Clock),
	}
	if !cmafIngestDoor.CompareAndSwap(nil, door) {
		return nil, errors.New("ingest: a cmaf-ingest door is already installed in this process")
	}
	return door, nil
}

// Drain refuses every new source from now on, as RefusedDraining, and keeps the
// ones already publishing (NFR-13, SM3).
//
// A source is new unless its peer is already a publishing point's publisher
// and presents no wrong credential: the test the limiter's exemption makes
// (#249). So a per-fragment encoder's next POST, and a two-track encoder's
// second track, are kept, and a POST in flight goes on delivering. The
// channel's own stop ends those (errIngestSessionClosed), and the node closes
// the door after the channel phase, which is what lets each channel finish the
// position it was writing on its own input.
//
// It is idempotent and it never blocks.
func (d *CMAFIngestDoor) Drain() { d.draining.Store(true) }

// Close uninstalls the door, so the process has none.
//
// It is idempotent and it releases nothing else: the socket is
// internal/output's, and the sessions are the branches' — each one detaches
// itself when its branch closes. What this releases is the package-level
// installation, which is what makes "one door per process" a rule a node can
// obey twice in a row (a reload) and a test can obey at all.
func (d *CMAFIngestDoor) Close() error {
	cmafIngestDoor.CompareAndSwap(d, nil)
	return nil
}

// attach registers one branch's input in the routing table and returns the
// session its POSTs deliver into.
//
// A path that overlaps one already attached is refused by name. internal/config
// refuses overlapping paths in one document, across channels as well as within
// one (checkRouting), and this is the same rule at the door: the floor under the
// loader's, holding for whatever reaches attach whether or not a document check
// ran first. It refuses at bind rather than letting a fragment reach either of
// two inputs.
//
// A route whose owner's context has ended is the one exception, and it is the
// SRT door's #495 rule on this door (#556). The hub cancels a channel whose
// drain overran and starts its successor without waiting, while the old
// session detaches on its own branch's goroutine, so a restarted channel's
// branch can arrive first. The predecessor can never deliver again, so its
// route is dropped and the successor takes the prefix. detach matches on the
// session, so the predecessor's late Close then finds no route of its own and
// leaves the successor's in place, with no rebinding mark. A route whose owner
// is still running stays refused, and that refusal never meets a restarted
// channel's predecessor: the hub never starts a source beside its
// predecessor's live run, which internal/hub's
// TestASourceNeverStartsBesideItsPredecessorsLiveRun holds (#791).
func (d *CMAFIngestDoor) attach(ctx context.Context, b *branch, prefix string) (*cmafSession, error) {
	tracks := make(map[string]api.TrackID, len(b.input.Tracks))
	for _, track := range b.input.Tracks {
		tracks[string(track.ID)] = track.ID
	}

	session := &cmafSession{
		door:      d,
		branch:    b,
		prefix:    prefix,
		tracks:    map[api.TrackID]*cmafTrack{},
		units:     make(chan api.MediaUnit, ingestUnitBuffer),
		lost:      make(chan error, 1),
		connected: make(chan struct{}),
		closed:    make(chan struct{}),
	}
	for _, track := range b.input.Tracks {
		session.tracks[track.ID] = &cmafTrack{id: track.ID, ceiling: d.idle}
	}

	d.mu.Lock()
	defer d.mu.Unlock()
	overlaps := func(held string) bool {
		return held == prefix || strings.HasPrefix(prefix, held+"/") || strings.HasPrefix(held, prefix+"/")
	}
	ended := func(route ingestRoute) bool { return route.owner != nil && route.owner.Err() != nil }
	for _, route := range d.routes {
		if overlaps(route.Prefix) && !ended(route) {
			return nil, fmt.Errorf("ingest: input %s posts to %q and channel %s's input %s already "+
				"holds %q, which is a prefix of it: a fragment could reach either",
				b.input.Name, prefix, route.Channel, route.Input, route.Prefix)
		}
	}
	d.routes = slices.DeleteFunc(d.routes, func(route ingestRoute) bool {
		return overlaps(route.Prefix) && ended(route)
	})
	// The publishing point is served again, so it is no longer rebinding, and
	// every request holding for it is released. Both happen under d.mu and the
	// route is appended before it is dropped, so a released waiter that goes
	// back to snapshot() blocks here until this returns and then finds the
	// route — which is what makes the hand-over exact rather than a retry.
	if wait, held := d.rebinding[prefix]; held {
		close(wait.done)
		delete(d.rebinding, prefix)
	}
	d.routes = append(d.routes, ingestRoute{
		Prefix:    prefix,
		Transport: b.input.Address.Transport,
		Channel:   b.options.Channel,
		Input:     b.input.Name,
		Tracks:    tracks,
		session:   session,
		owner:     ctx,
	})
	return session, nil
}

// detach removes one session's route and marks its publishing point as
// rebinding. It is called exactly once per session, by the session's own Close.
//
// **The mark, and not keeping the route, is the answer to #232.** A route with
// no session behind it would answer RefusedNotBound, which is the same 404 the
// unknown path earns, and leaving the route in place would also make the
// branch's own rebind collide with itself in attach's overlap check — the
// prefix it is about to take is the prefix it still holds. A mark with an
// expiry is the smaller thing: the table says what is servable, and this says
// what is coming back.
func (d *CMAFIngestDoor) detach(session *cmafSession) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for i := range d.routes {
		if d.routes[i].session == session {
			d.routes = append(d.routes[:i], d.routes[i+1:]...)
			d.rebinding[session.prefix] = &rebindWait{
				done: make(chan struct{}), until: d.clock.Now().Add(rebindGrace),
			}
			return
		}
	}
}

// publishing reports whether this peer is already publishing into the
// publishing point this path names, which is what makes its next request
// delivery rather than a fresh attempt (#249).
//
// **Both halves of that are load-bearing, and the second one is #250.** The
// failure this answers is one encoder competing with itself: it opens a request
// per track (§6.2 item 8) and, on §6.2 item 3's shape, a request per fragment,
// all from one address — so the first of them declared its format while the
// rest went on being refused under `attempts` until the feeder gave up, leaving
// the channel running on audio alone. The peer is what makes those one subject.
// The *publishing point* is what stops that being a hole: keyed on the peer
// alone, one publisher behind a NAT exempted every other client sharing its
// address, and there are a great many deployments where "the peer address" and
// "the encoder" are not the same thing.
//
// **It does not key the attempt table on the path, and that distinction is the
// reason this is safe.** The table in limits.go is still keyed by peer, which is
// the thing maxTrackedSources bounds and the thing an attacker cannot choose.
// The path here is only ever *matched* against the routing table — a set the
// document bounds — so a peer spraying paths gets no entry, no allocation and
// no exemption. Nothing about the decision is answered either: see ServeHTTP's
// gate 2 for why the credential is read before it, which is what stops the
// timing of a 429 becoming the oracle gate 3 exists to close.
//
// It is a walk of the routing table and not a second index, for snapshot's
// reason inverted: the table is bounded by the document, this runs once per
// request, and a second map would be a third thing to keep in step with
// attach, detach and arrival.
//
// What it deliberately does not exempt: a peer whose session has been detached
// — a channel that stopped, or a branch between a loss and its rebind, which
// awaitRebind holds rather than refuses — a peer no encoder has yet arrived
// from, and a peer posting anywhere but the publishing point it is publishing
// into. All three are a source turning up, which is what the bound counts.
func (d *CMAFIngestDoor) publishing(peer, path string) bool {
	if len(path) > maxIngestPath {
		// Over the bound routeIngestPath refuses on, so this request is not
		// going to be served whatever the table says. Checked before the path
		// is normalised rather than after, so an enormous path is not copied.
		return false
	}
	path = normaliseIngestPath(path)

	d.mu.Lock()
	defer d.mu.Unlock()
	for i := range d.routes {
		route := &d.routes[i]
		if route.session == nil {
			continue
		}
		publisher := route.session.publisher.Load()
		if publisher == nil || *publisher != peer {
			continue
		}
		// normaliseIngestPath is what makes this a publishing-point match and
		// not a string one: with the trailing slash gone, "/live/ch1" is a
		// prefix of "/live/ch1/video" and is not a prefix of "/live/ch10".
		if path == route.Prefix || strings.HasPrefix(path, route.Prefix+"/") {
			return true
		}
	}
	return false
}

// rebindOf is the wait a path belongs to, or nil when its publishing point is
// not one that is coming back.
//
// It expires what it walks past rather than running a sweep of its own: the map
// holds one entry per bound input at worst, it is only consulted on a request
// that already failed to route, and a door that needed a goroutine to forget
// five seconds would be a door with a second thing to stop.
func (d *CMAFIngestDoor) rebindOf(path string) *rebindWait {
	now := d.clock.Now()
	d.mu.Lock()
	defer d.mu.Unlock()
	var found *rebindWait
	for prefix, wait := range d.rebinding {
		switch {
		case !now.Before(wait.until):
			delete(d.rebinding, prefix)
		case path == prefix || strings.HasPrefix(path, prefix+"/"):
			found = wait
		}
	}
	return found
}

// awaitRebind holds a request whose publishing point is between a reported loss
// and its next bind, and reports whether the route came back. See rebindHold.
//
// The three ways out are the three facts that can end the wait: the branch
// bound again, this door's patience ran out, or the client gave up. A draining
// node does not wait at all, because nothing is coming back to it.
func (d *CMAFIngestDoor) awaitRebind(ctx context.Context, path string) bool {
	if d.draining.Load() {
		return false
	}
	wait := d.rebindOf(path)
	if wait == nil {
		return false
	}
	// Real time and not the injected clock, for the reason the socket deadlines
	// in this file are: this is how long one request is prepared to sit in a
	// handler, not an instant the pipeline reasons about (NFR-5).
	patience := time.NewTimer(rebindHold)
	defer patience.Stop()
	select {
	case <-wait.done:
		return true
	case <-patience.C:
		return false
	case <-ctx.Done():
		return false
	}
}

// snapshot is the routing table as one request sees it.
//
// A copy under the lock rather than the lock held across the request, because a
// request holds its route for the length of a POST — hours, on the long-running
// shape — and a branch binding or redialing must not wait for it.
func (d *CMAFIngestDoor) snapshot() []ingestRoute {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Clone(d.routes)
}

// cmafSession is one bound input as the door sees it, and the unitProducer the
// branch above it reads (seam.go).
//
// It outlives a request and that is the point. §6.2 item 3's shape is one POST
// per segment, so the CMAF header arrives in its own request and every fragment
// after it in another: per-track state that lived for the length of a request
// would refuse every fragment after the first under RefusedNoInit. It does not
// outlive a *session* — a reconnect builds a fresh one, and the encoder
// retransmits its header, which §6.2 item 6 makes a MUST on exactly this
// trigger ("MUST handle any error responses from the receiving entity ... by
// retransmitting the CMAF header").
type cmafSession struct {
	door   *CMAFIngestDoor
	branch *branch
	prefix string

	// tracks is the declared track set's state, keyed by TrackID.
	tracks map[api.TrackID]*cmafTrack

	// writing serialises the tracks map and the unit order.
	//
	// §6.2 item 8 has an ingest source use "a separate parallel TCP connection
	// for ingest of each different CMAF track", so two POSTs on one session are
	// two tracks and could be decoded in parallel. They are not, and the reason
	// is the branch above: it forwards units in the order they are appended,
	// and two tracks interleaved by the scheduler would hand the timing stage
	// two clocks in an order that differs run to run. One lock, held for one
	// item.
	writing sync.Mutex

	units     chan api.MediaUnit
	lost      chan error
	connected chan struct{}
	closed    chan struct{}

	// opened is the instant the session's first POST was routed, and it is what
	// the idle bound is measured from until a track has delivered anything. It
	// is written inside connecting and read under writing, so the watchdog that
	// starts after the same Once never races it.
	opened time.Time

	// publisher is the peer whose first POST opened this session, and nil until
	// one has. It is what makes the *second* request of a multi-track encoder
	// not a fresh attempt on the door limiter (#249) — see
	// CMAFIngestDoor.publishing.
	//
	// Atomic and not under writing, because it is read on the admission path of
	// every request on this door, which is before anything is routed and long
	// before that lock would be taken.
	publisher atomic.Pointer[string]

	connecting sync.Once
	closing    sync.Once
}

// Produce is the unitProducer half of the seam: whatever has arrived, out as
// access units.
//
// It blocks for the first unit and then takes what is already buffered, which
// is what makes a fragment's worth of samples one append rather than several
// hundred channel receives.
func (s *cmafSession) Produce(ctx context.Context, units *[]api.MediaUnit) error {
	select {
	case <-ctx.Done():
		// The branch's own loop sees the same cancellation and returns without
		// reporting a loss.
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
			return nil
		}
	}
}

// Close releases the session and takes its route out of the door, idempotently
// (api.IngestSource.Close's rule, by way of unitProducer.Close).
//
// What the buffer still holds is counted on CMAFIngestEdge (#658), after any
// deliver in flight has returned: closed is what unblocks one, and the writing
// lock is what waits for it, so a unit it put in the buffer on its way out is
// counted here and the rest of its fragment by deliver.
func (s *cmafSession) Close() error {
	s.closing.Do(func() {
		close(s.closed)
		s.door.detach(s)
		s.writing.Lock()
		defer s.writing.Unlock()
		var held []api.MediaUnit
		for drained := false; !drained; {
			select {
			case unit := <-s.units:
				held = append(held, unit)
			default:
				drained = true
			}
		}
		s.branch.report.droppedUnits(CMAFIngestEdge, held)
	})
	return nil
}

// abandoned counts on CMAFIngestEdge the tail of a batch Produce took out of the
// buffer and a stopping branch never forwarded (#766): Close cannot, because
// the buffer no longer holds it, and each unit is in one of the two places.
func (s *cmafSession) abandoned(units []api.MediaUnit) {
	s.branch.report.droppedUnits(CMAFIngestEdge, units)
}

// arrived says the first POST of this session has been routed, which is what
// the dial waits for and therefore what makes the branch's SourceConnected and
// SourceReconnected the instant the *encoder* appeared rather than the instant
// the node got round to binding.
//
// It also records which peer that first POST came from, which is what the door
// limiter reads to tell a second track of one encoder from a second encoder
// (#249).
func (s *cmafSession) arrived(peer string) {
	s.connecting.Do(func() {
		s.opened = s.door.clock.Now()
		s.publisher.Store(&peer)
		close(s.connected)
		if idle := s.door.idle; idle > 0 {
			// A quarter of the bound, capped, so the report lands inside half
			// a second of the bound itself. The cap is what makes the bound a
			// number an operator can reason about: a quarter of a sixty-second
			// bound would put the report anywhere in fifteen seconds, and a
			// door-side clock whose own quantisation is a third of a channel's
			// lossTimeout is not a clock. One timer per bound input is the
			// cost, which is nothing beside a POST.
			tick := min(idle/4, maxIdleCheck)
			if tick <= 0 {
				tick = idle
			}
			// The ticker is built *here* and not inside the goroutine: it has
			// to be registered on the clock by the time the POST that opened
			// the session is answered, or a test that advanced a scripted
			// clock in between would be advancing past a cadence that did not
			// exist yet.
			go s.watchIdle(idle, s.branch.options.Clock.NewTicker(tick))
		}
	})
}

// watchIdle is the door's idle bound as a clock rather than as a read deadline,
// and it is the half of it that sees a *per-fragment* encoder die.
//
// **Why the read deadline is not enough, which is the whole of #235.** A
// chunked encoder holds one POST per track for the length of the programme, so
// its silence happens inside a read and idleBody's deadline ends it. The shape
// DASH-IF Interface 1 §6.2 item 3 actually describes — one object per request,
// which is what ffmpeg's dash muxer sends — has no open request between
// fragments at all, so there is nothing to time out and the encoder's death was
// indistinguishable from silence: measured 10.22 s, 10.53 s and 10.61 s to
// FILLER against a written-down 10 s lossTimeout, which is the starvation path
// to the millisecond and the same figure connectionless UDP produced on the
// same run. What this watches instead is the gap between *items*, which both
// shapes have.
//
// It is per track, and the input is gone only when every track is (#1271, the
// user's decision on #1246). One track going quiet under a live one is counted
// and logged and nothing more: the channel's per-track starvation rule fills
// that track alone, as it does for a stalled PID on every other transport.
// Before #1271 one track's bound reported the whole input gone, and on a
// seven-track pulled ladder that turned each late segment into a rebind, a
// no-init refusal per track and three to five positions of filler on every
// track.
//
// The cadence is the branch's injected scheduler's, handed in by arrived, so a
// test advances the clock rather than sleeping.
func (s *cmafSession) watchIdle(idle time.Duration, ticker timing.Ticker) {
	defer ticker.Stop()
	for {
		select {
		case <-s.closed:
			return
		case <-ticker.Ticks():
			quiet, gone := s.quietTracks(idle)
			if gone && len(quiet) == 0 {
				// The last silence was a read deadline's, and the handler
				// that saw it has already reported the input gone.
				return
			}
			s.idled(quiet, gone, idle)
			if gone {
				return
			}
		}
	}
}

// quietTrack is one track whose silence has just passed the idle bound.
type quietTrack struct {
	id      api.TrackID
	silence time.Duration
}

// quietTracks marks and returns the tracks whose silence has passed the idle
// bound since they last delivered, and says whether every track has: the
// input gone.
//
// A declared track that has never delivered is neither quiet nor live, so a
// session waiting for its second track is not reported gone for holding one,
// and is not held open by it either. A session where no track has delivered
// yet is measured from the instant its first POST was routed, and reported as
// one quiet track with no name.
func (s *cmafSession) quietTracks(idle time.Duration) (quiet []quietTrack, gone bool) {
	s.writing.Lock()
	defer s.writing.Unlock()

	now := s.branch.options.Clock.Now()
	delivered := false
	gone = true
	for id, track := range s.tracks {
		if track.lastItem.IsZero() {
			continue
		}
		delivered = true
		silence := now.Sub(track.lastItem)
		if silence < idle {
			gone = false
			continue
		}
		if !track.idled.Equal(track.lastItem) {
			track.idled = track.lastItem
			quiet = append(quiet, quietTrack{id: id, silence: silence})
		}
	}
	if !delivered {
		silence := now.Sub(s.opened)
		if silence < idle {
			return nil, false
		}
		return []quietTrack{{silence: silence}}, true
	}
	return quiet, gone
}

// stalledTrack is quietTracks for a POST whose read deadline expired: track is
// past the bound whatever the injected clock says. It marks track, and says
// whether its silence was already counted, by watchIdle, and whether every
// other track that has delivered is past the bound too, which makes this
// silence the input's.
func (s *cmafSession) stalledTrack(track api.TrackID, idle time.Duration) (counted, gone bool) {
	s.writing.Lock()
	defer s.writing.Unlock()

	now := s.branch.options.Clock.Now()
	gone = true
	for id, state := range s.tracks {
		switch {
		case id == track:
			if !state.lastItem.IsZero() {
				counted = state.idled.Equal(state.lastItem)
				state.idled = state.lastItem
			}
		case !state.lastItem.IsZero() && now.Sub(state.lastItem) < idle:
			gone = false
		}
	}
	return counted, gone
}

// idled reports what one sweep of the idle bound found: each quiet track
// counted once, and either a line per track or, when every track is past the
// bound, one line and one loss for the input.
//
// The counter is open_origin_ingest_refusals_total{reason="idle"} and the line is
// its own rather than "a cmaf-ingest request was refused", because there is no
// request here to refuse — this is the arm that fires between two of them. What
// makes them the same reason is the operator's question, which is the same
// either way: this input stopped sending, on one track or on all of them.
func (s *cmafSession) idled(quiet []quietTrack, gone bool, idle time.Duration) {
	if s.door.report != nil {
		for range quiet {
			s.door.report.DoorRefused(TransportCMAFIngest, RefusedIdle)
		}
	}
	if !gone {
		for _, track := range quiet {
			s.door.said.warn(s.door.log, RefusedIdle, s.prefix+"/"+string(track.id),
				"a cmaf-ingest input delivered nothing for the door's idle bound on one track; "+
					"the input is not reported gone while another track is still inside the bound",
				"channel", string(s.branch.options.Channel),
				"input", s.branch.input.Name, "track", string(track.id),
				"silence", track.silence, "idleTimeout", idle)
		}
		return
	}
	// The input is named by the track that went quiet last: the one whose
	// silence ended it.
	last := quiet[0]
	for _, track := range quiet[1:] {
		if track.silence < last.silence {
			last = track
		}
	}
	named := string(last.id)
	if named == "" {
		named = "none yet"
	}
	s.door.said.warn(s.door.log, RefusedIdle, s.prefix,
		"a cmaf-ingest input delivered nothing for the door's idle bound; the input is reported gone",
		"channel", string(s.branch.options.Channel),
		"input", s.branch.input.Name, "track", named, "silence", last.silence, "idleTimeout", idle)
	s.dropped(fmt.Errorf("ingest: the cmaf-ingest input %s delivered nothing for %s on track %q, "+
		"past this door's %s idle bound", s.branch.input.Name, last.silence, named, idle))
}

// dropped reports a POST that ended inside a box: the connection went away.
//
// Offered and never waited for, and only the first one is kept: the branch
// reacts to one loss by tearing this session down, so a second track's
// truncation a microsecond later has nowhere to go and nothing to add.
func (s *cmafSession) dropped(err error) {
	select {
	case s.lost <- err:
	default:
	}
}

// deliver hands one item's units to the branch, under the session's order lock.
func (s *cmafSession) deliver(track api.TrackID, item ingestItem, arrival time.Time) error {
	s.writing.Lock()
	defer s.writing.Unlock()

	units, err := decodeItem(s.branch, s.tracks, cmafIngestNamed, track, item, arrival)
	if err != nil {
		return err
	}
	for i, unit := range units {
		if !s.offer(unit) {
			s.branch.report.droppedUnits(CMAFIngestEdge, units[i:])
			return errIngestSessionClosed
		}
	}
	return nil
}

// cmafIngestNamed is how the shared decode path's log lines name the door's
// transport, so the door's lines read as they always have.
const cmafIngestNamed = "a cmaf-ingest"

// offer puts one unit in the session's buffer, and is false once the session
// has closed.
//
// The closed check comes first and alone, so that a deliver taking the writing
// lock after Close has emptied the buffer never puts a unit back in it: a
// select with both arms ready picks either, and a unit sent there would be one
// nobody reads and nobody counts (#658).
func (s *cmafSession) offer(unit api.MediaUnit) bool {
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

// ServeHTTP is Interface 1.
//
// The order of the gates is the order of what each one costs and what each one
// is allowed to learn, and it is the load-bearing part of this function:
//
//  1. **The method.** One string comparison.
//  2. **The door limiter** (AD-9), before authentication, because its attempt
//     bound exists precisely for a source that costs this node a TLS handshake
//     "whether or not it is ever admitted" (limits.go's header). The peer is
//     named by its address and never by anything it sent — a streamid, a
//     header, an X-Forwarded-For — because naming it by something the peer
//     chose would let one attacker be a thousand sources. Whether this request
//     is *charged* an attempt depends on the credential and the publishing
//     point (#249, #250), so both are read here; neither is answered here.
//     Last in this gate, while the node drains, a new source (one not already
//     publishing that point with a good credential) is refused `draining`
//     (#1724, SM3).
//  3. **Authentication**, answered before a single body byte is read, with a
//     constant-time comparison whose result gate 2 has already taken. It is
//     answered before the routing table so that an unauthenticated peer learns
//     nothing about which publishing points exist — from a status, and since
//     #250 from the attempt bound either. The drain refusal in gate 2 is the
//     one exception, and it tells only node state: every unauthenticated peer
//     is a new source, so it learns that the node drains and nothing of a path.
//  4. **The path.** Refused before the body is read, by name, with its own
//     status.
//  5. **The body, through the bounded reader**, which is what actually holds.
//     A declared Content-Length is not compared with the budget, because the
//     budget is per fragment and a request may carry a whole segment of them
//     (#553).
//
// Nothing between 1 and 4 reads the body. Go's server drains a small unread
// body to keep the connection reusable and closes the connection otherwise, and
// every refusal here sets Connection: close so the decision is the door's
// rather than a heuristic's.
func (d *CMAFIngestDoor) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// §5.2's NOTE: POST and PUT are functionally interchangeable throughout
	// the specification, so both are served.
	if r.Method != http.MethodPost && r.Method != http.MethodPut {
		// Without the method, which is a token the peer chose (#734, OPS-5).
		d.deny(w, r, refuse(RefusedMethod, "the method is not a POST or a PUT"))
		return
	}

	// **An attempt on this door is a source turning up, not a request** (#249).
	// A peer already publishing into a publishing point opens a request per
	// track and, on the per-fragment shape, a request per fragment — so
	// charging each of them an attempt made a two-track encoder spend its
	// budget on itself and left channels running on one track while the other
	// was refused. The admission bound, the connection count and the byte
	// budget are unchanged for everyone else.
	//
	// **The credential is compared here rather than at gate 3, and the two
	// halves of this condition are what keep the exemption from being a hole**
	// (#250). Answered nothing changes: the limiter still refuses before
	// authentication does, because this compare only decides whether to charge
	// an attempt and never what to say. What it buys is that an
	// *unauthenticated* peer is never exempt — so the timing of a 429 tells it
	// nothing about which publishing points are live, which is the same thing
	// gate 3's ordering buys for the status codes.
	peer, credential := peerOf(r), d.authorize(r)
	established := credential == "" && d.publishing(peer, r.URL.Path)
	admit := d.limiter.Admit
	if established {
		admit = d.limiter.AdmitEstablished
	}
	admitted, err := admit(peer)
	if err != nil {
		d.deny(w, r, &errIngestRefused{
			reason:  limiterReason(err),
			detail:  err.Error(),
			counted: true,
		})
		return
	}
	defer admitted.Close()

	if !established && d.draining.Load() {
		// A new source while the node drains (Drain). The established one is
		// the same test as the limiter's exemption, so a per-fragment
		// encoder's next POST is not a new connect.
		d.deny(w, r, refuse(RefusedDraining, "the node is draining"))
		return
	}

	if reason := credential; reason != "" {
		// A challenge, so a basic-auth encoder learns which scheme to present.
		// The realm is the door's name and carries nothing about the document.
		if d.auth.Mode == CMAFIngestAuthBasic {
			w.Header().Set("WWW-Authenticate", `Basic realm="cmaf-ingest"`)
		} else {
			w.Header().Set("WWW-Authenticate", `Bearer realm="cmaf-ingest"`)
		}
		// No detail: neither which half was wrong nor what was presented
		// (OPS-5).
		d.deny(w, r, refuse(reason, "the request presented no acceptable credential"))
		return
	}

	route, track, object, reason := routeIngestPath(r.URL.Path, d.snapshot())
	if reason == RefusedPathUnknownChannel {
		// #232: the branch that serves this publishing point reported a loss
		// and is rebinding. The request arriving here is almost certainly the
		// encoder coming back — the dying poster's other track, or the whole
		// of a restarted one — so it is *held* for the second the rebind takes
		// and then served, rather than refused with a status the encoder may
		// or may not retry. rebindHold has what the live matrix measured about
		// the version of this that refused.
		if d.awaitRebind(r.Context(), normaliseIngestPath(r.URL.Path)) {
			route, track, object, reason = routeIngestPath(r.URL.Path, d.snapshot())
		}
	}
	if reason != "" {
		if reason == RefusedPathUnknownChannel && d.rebindOf(normaliseIngestPath(r.URL.Path)) != nil {
			// Still rebinding after all that patience. The 503 is then the
			// honest answer and the Retry-After is a real one: the publishing
			// point exists and this receiver is not ready for it yet.
			d.deny(w, r, refuse(RefusedRebinding,
				"this publishing point's receiver reported a loss and is still rebinding"))
			return
		}
		d.deny(w, r, refuse(reason, "the request path routes nowhere"))
		return
	}
	if route.session == nil {
		d.deny(w, r, refuse(RefusedNotBound, "input %s has not bound yet", route.Input))
		return
	}
	if track == "" && object == "" {
		// §6.2 item 1's liveness probe: "an HTTP POST or HTTP PUT request with
		// the CMAF header, or an empty request, to the POST_URL", which names
		// no track. A body here has nowhere to go, so an empty one is answered
		// and anything else is refused rather than parsed against a guess.
		if r.ContentLength > 0 {
			d.deny(w, r, refuse(RefusedPathUnknownTrack,
				"a body was posted to the publishing point itself, which names no track"))
			return
		}
		w.WriteHeader(http.StatusOK)
		return
	}
	if track == "" {
		// §6.2 item 2's manifest. It is read — under a bound, off the same
		// connection, because a body left unread is a connection Go's server
		// cannot reuse and §5.2 item 19 asks the source to keep — and then
		// dropped: this node derives its manifests from its own grid, and an
		// encoder's view of the presentation is not a fact about the media.
		//
		// Bounded by the metadata box bound rather than the fragment budget,
		// because an MPD is metadata and a megabyte of it is a manifest no
		// muxer writes.
		if _, err := io.Copy(io.Discard, io.LimitReader(r.Body, maxIngestMetadataBox)); err != nil {
			d.log.Debug("a cmaf-ingest manifest POST ended early", "error", err)
		}
		w.WriteHeader(http.StatusOK)
		return
	}
	// **No gate on a declared Content-Length** (#553). The budget is per
	// fragment and a request is not one: §6.2 item 3's shape is a POST per
	// segment, and a segment of several CMAF chunks may be over one fragment's
	// budget while every chunk is well inside it. A gate comparing the request
	// with the budget refused exactly that POST, and it bounded nothing a
	// chunked POST — no Content-Length at all — did not walk past anyway. What
	// bounds a request is what bounds every POST shape: readIngestBoxes refuses
	// a box declaring more than the budget at its header, before its payload is
	// read, and the bounded reader refuses a fragment at its budget's byte; the
	// limiter's byte budget below bounds a source's rate.

	// **The byte budget is the source's and not this request's** (#492). A
	// source makes a request per fragment, and each one admitted with a full
	// bucket of its own made bytesPerSecond a bound on one request. The key
	// is the attempt exemption's: the peer's address and the publishing point,
	// for a request that presented the door's one accepted credential — so a
	// second client behind the same NAT, posting to another publishing point,
	// spends a budget of its own. Named here, after authentication and
	// routing, so the table only ever holds a source the door has trusted and
	// a publishing point the document declares.
	if err := admitted.Share(peer + " " + route.Prefix); err != nil {
		d.deny(w, r, &errIngestRefused{
			reason:  limiterReason(err),
			detail:  err.Error(),
			counted: true,
		})
		return
	}

	route.session.arrived(peer)

	// The door's idle bound on this request's own reads. The deadline is
	// cleared on the way out, always: this connection is kept alive for the
	// next fragment of a per-fragment encoder, and a deadline left armed on it
	// would cut that encoder between two perfectly healthy requests.
	var (
		body io.Reader = doorBody{from: r.Body, h2: r.ProtoMajor == 2}
		idle *idleBody
	)
	if d.idle > 0 {
		controller := http.NewResponseController(w)
		idle = &idleBody{from: body, idle: d.idle, set: controller.SetReadDeadline}
		body = idle
		defer func() { _ = controller.SetReadDeadline(time.Time{}) }()
	}

	// **Under guard, because this is the adversarial surface** (AD-9: every
	// new session runs under guard, and a panic costs one connection on one
	// leg — NFR-4). Everything inside it is a decoder reading bytes a peer
	// chose: mp4ff's box decoders, this file's own box walking, and the
	// parameter-set records on the way out. The read loop is inside too, and
	// not only deliver, because the boxes are decoded before any item reaches
	// deliver (#1148). net/http would recover such a panic too, but it would
	// kill the connection with a stack in the node's log and no name, no
	// counter and no status — which is a refusal an operator cannot act on and
	// a dashboard cannot see.
	err = guard("a cmaf-ingest fragment on "+route.Input, func() error {
		return readFramedIngestBoxes(body, d.budget, admitted.Deliver, func(item ingestItem) error {
			// **The instant is taken per item and not per request.** A
			// long-running chunked POST is one request for the life of the
			// channel, so a stamp taken where this function begins would put
			// every unit of every fragment at the instant the encoder connected
			// — and api.MediaUnit.ArrivalTS is what the timing stage snaps an
			// anchor from (TIME-8), so a channel anchored by arrival time would
			// place its whole stream at one instant, never advance its grid, and
			// produce no segments at all. Measured exactly that way on the lane's
			// first run: both tracks declared their format, units reached the
			// stage, the skew gauge climbed a second a second, and the channel
			// failed its start policy with "no input after 10s".
			//
			// Per item is also the honest reading of "when did this arrive": the
			// item is complete at this call, and the clock is
			// CompositeOptions.Clock and nothing else (NFR-5).
			arrival := d.clock.Now()
			if err := route.session.deliver(track, item, arrival); err != nil {
				return err
			}
			// A prft's NTP time is the sender's wall clock, so arrival less it
			// is the fragment's one-way latency under TIME-10's NTP-synced
			// hosts (MON-17). Reported once the door accepted the fragment.
			if item.Prft != nil {
				if latency, ok := oneWayLatency(arrival, uint64(item.Prft.NTPTimestamp)); ok {
					route.session.branch.report.OneWayLatency(route.Input, OneWayPRFT, latency)
				}
			}
			return nil
		})
	})

	switch {
	case err == nil:
		w.WriteHeader(http.StatusOK)
	case errors.Is(err, errIngestSessionClosed):
		// The channel stopped under this POST. The units it cost are counted
		// (deliver, Close), and the encoder's retry will find the door or not.
		w.Header().Set("Connection", "close")
		w.WriteHeader(http.StatusOK)
	case errors.Is(err, ErrSourcePanic):
		// A contained decoder panic. It is answered as the malformation it
		// almost certainly is, counted under that reason so a dashboard sees
		// it, and logged with the stack the guard captured — and the door goes
		// on accepting.
		d.log.Error("a cmaf-ingest fragment panicked under guard (box decoding or "+
			"delivery); the connection is closed and the door goes on accepting", "error", err,
			"channel", string(route.Channel), "input", route.Input, "track", string(track))
		d.deny(w, r, refuse(RefusedFragmentMalformed, "the decoder panicked on this fragment"))
	case errors.Is(err, errIngestIdle) && idle != nil && idle.armed:
		// This door's own idle bound expired under an open POST: the source
		// stopped sending. Both halves of the answer matter and they are
		// different halves. The *loss* is what ends the outage — before it,
		// cutting the request bought the channel nothing and it still reached
		// FILLER by starvation — and the *refusal* is what releases the
		// connection a wedged encoder is holding, answered 408 so an encoder
		// coming back from a stall knows it may simply repeat the request.
		// The loss is the input's only when every other track is past the
		// bound too (#1271); otherwise this track alone is left to starve.
		counted, gone := route.session.stalledTrack(track, d.idle)
		if gone {
			route.session.dropped(fmt.Errorf("ingest: the cmaf-ingest POST for track %s on input %s "+
				"delivered nothing for this door's %s idle bound", track, route.Input, d.idle))
		}
		d.deny(w, r, &errIngestRefused{reason: RefusedIdle, counted: counted, detail: fmt.Sprintf(
			"no fragment arrived on track %s within this door's %s idle bound", track, d.idle)})
	case errors.Is(err, errIngestIdle):
		// listeners.readTimeout instead: a whole-request deadline, measured
		// from the instant the request started, which says nothing about
		// whether the source is still sending. The request ends and nothing is
		// reported — see RefusedRequestDeadline for why reporting it would
		// give a healthy chunked encoder a rebind on a timer.
		d.deny(w, r, refuse(RefusedRequestDeadline,
			"the whole-request readTimeout expired while track %s was still delivering; this "+
				"door's own clock is sourceIdleTimeout", track))
	case errors.Is(err, errIngestTruncated) && d.draining.Load():
		// A peer's cut inside a fragment while the node is draining, in the
		// window between Drain and output.Listeners.CloseIngest: refused
		// fragment-malformed over HTTP/1 and HTTP/2 alike, not a loss (user,
		// 2026-11-12, #1960). The node closing the POST itself at CloseIngest
		// is refused by readBoxes already. The drain and restart live lanes
		// declare the WARN this logs (#1958, #1790).
		d.deny(w, r, refuse(RefusedFragmentMalformed,
			"the body was cut inside a fragment while the node is draining"))
	case errors.Is(err, errIngestTruncated):
		// The dropped connection. There is no status to answer with — the peer
		// is gone — but the branch above must hear about it at once, which is
		// what makes SourceLost immediate rather than a starvation timeout.
		// Without the object name, which is the peer's: this loss is a
		// SourceLost detail and reaches /api/streams (#734, OPS-5).
		route.session.dropped(fmt.Errorf("ingest: the cmaf-ingest POST for track %s on input %s ended "+
			"inside a box", track, route.Input))
	default:
		d.deny(w, r, err)
	}
}

// deny answers one refusal: the status its reason earns, the counter, a log
// line under refusalLog's rule, and Connection: close.
//
// The response body is empty on every path. §5.3 gives a receiver status codes
// and says nothing about a body, and a body here would be a place for a detail
// about the document to reach an unauthenticated peer.
func (d *CMAFIngestDoor) deny(w http.ResponseWriter, r *http.Request, err error) {
	var refused *errIngestRefused
	if !errors.As(err, &refused) {
		// Not one of this file's refusals: a defect rather than a bad request,
		// answered under §5.3 item 5d's "receiver-side error" and logged with
		// its cause.
		d.log.Error("a cmaf-ingest request failed for a reason this door does not classify",
			"error", err, "method", r.Method)
		w.Header().Set("Connection", "close")
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	if !refused.counted && d.report != nil {
		d.report.DoorRefused(TransportCMAFIngest, refused.reason)
	}
	w.Header().Set("Connection", "close")
	if refused.reason == RefusedRebinding {
		// The encoder is being asked to come back rather than told it is
		// wrong, so it is told when (RFC 9110 §10.2.3). One second is what the
		// branch's own redial takes; a client that honours it arrives about
		// when the route does.
		w.Header().Set("Retry-After", strconv.Itoa(int(redialDelay/time.Second)))
	}
	w.WriteHeader(ingestRefusalStatus(refused.reason))

	// The path by its declared parts and the credential never (OPS-5). An
	// operator debugging a misconfigured encoder needs to see which publishing
	// point and track it reached; the rest of the path is the peer's string, and
	// an encoder carries a token in it as readily as in the header (#734).
	// Under refusalLog's rule, keyed by that declared path (#1153).
	path := d.declaredPath(r.URL.Path)
	d.said.warn(d.log, refused.reason, path, "a cmaf-ingest request was refused",
		"reason", refused.reason,
		"status", ingestRefusalStatus(refused.reason),
		"path", path,
		"peer", peerOf(r),
		"detail", refused.detail)
}

// The placeholders a refusal names an undeclared path by (#734, OPS-5).
const (
	undeclaredPath  = "(not a declared path)"
	undeclaredTrack = "(not a declared track)"
)

// declaredPath is a request path as a log line may name it: by the parts the
// document declares and by nothing else the peer chose (#734, OPS-5). The
// publishing point, plus the track when it is a declared one;
// "<prefix>/(not a declared track)" under a declared prefix; and "(not a
// declared path)" otherwise. The query is never part of it, and neither is an
// object name after the track.
//
// A publishing point whose branch is rebinding is named by its prefix alone:
// it is declared, and its tracks went with the route.
func (d *CMAFIngestDoor) declaredPath(path string) string {
	normalised := normaliseIngestPath(path)
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, route := range d.routes {
		if normalised == route.Prefix {
			return route.Prefix
		}
		remainder, under := strings.CutPrefix(normalised, route.Prefix+"/")
		if !under {
			continue
		}
		segment, _, _ := strings.Cut(remainder, "/")
		if track, declared := declaredIngestTrack(route.Tracks, segment); declared {
			return route.Prefix + "/" + string(track)
		}
		return route.Prefix + "/" + undeclaredTrack
	}
	for prefix := range d.rebinding {
		if normalised == prefix || strings.HasPrefix(normalised, prefix+"/") {
			return prefix
		}
	}
	return undeclaredPath
}

// authorize answers the credential, before a body byte, in constant time.
//
// It returns the reason on a refusal and the empty string on success, and the
// reason is the same one whether the credential was missing, malformed or
// wrong: three outcomes an attacker could tell apart are three bits about the
// door's configuration (OPS-5, MON-12's closed label set).
//
// The comparison is credentialMatches, of the whole presented value's digest
// with the one the door computed when it was built, and never a raw
// subtle.ConstantTimeCompare: see that function for why.
//
// Digest is not implemented, and §5.2 item 5 names it as one of three
// acceptable schemes — recorded as a deviation in this file's header.
func (d *CMAFIngestDoor) authorize(r *http.Request) string {
	switch d.auth.Mode {
	case CMAFIngestAuthNone:
		return ""
	case CMAFIngestAuthBearer:
		presented, ok := credentialOf(r, "Bearer")
		if !ok {
			return RefusedUnauthorized
		}
		if !credentialMatches(CredentialDigest([]byte(presented)), d.credentialDigest) {
			return RefusedUnauthorized
		}
		return ""
	case CMAFIngestAuthBasic:
		presented, ok := credentialOf(r, "Basic")
		if !ok {
			return RefusedUnauthorized
		}
		// The whole "user:password", decoded here rather than through
		// Request.BasicAuth, so the comparison is one constant-time call over
		// the pair the document points at (listeners.cue #IngestAuth) instead
		// of two over its halves.
		decoded, err := base64.StdEncoding.DecodeString(presented)
		if err != nil {
			return RefusedUnauthorized
		}
		if !credentialMatches(CredentialDigest(decoded), d.credentialDigest) {
			return RefusedUnauthorized
		}
		return ""
	}
	// Unreachable: NewCMAFIngestDoor refuses any other mode, so this build has
	// no door with one. Fail closed anyway.
	return RefusedUnauthorized
}

// CredentialDigest is a credential as the doors compare it: its SHA-256 digest,
// which never leaves the process and is never logged (OPS-5). It is the node's
// one digest function: the composition root's secretDigest (#733) is this, so
// the digest it computes for an eRTMP key at install (ERTMPKey.Digest) is the
// one the door compares a presented key's with.
//
// A configured credential is digested once — the CMAF-Ingest door's when the
// door is built, each eRTMP key when its generation's table is installed — and
// a presented one once per request or publish, as monitor.Auth does for the
// control token (#777).
func CredentialDigest(value []byte) [sha256.Size]byte { return sha256.Sum256(value) }

// credentialMatches compares a presented credential's digest with a configured
// one's, as the control token is compared (internal/monitor/auth.go,
// Auth.Verify), and in constant time.
//
// It takes digests and hashes nothing. subtle.ConstantTimeCompare is
// constant-time only across inputs of one length: it returns 0 at once when
// the lengths differ, so over the raw values the time a refusal takes tells a
// peer the configured credential's length. Two digests are always 32 bytes
// (#504). And the configured digest is computed once, not per call, so a
// refusal no longer takes time per 64-byte block of the configured credential
// (#777): what is left is the presented value's own hashing, which the peer
// already knows the length of.
func credentialMatches(presented, configured [sha256.Size]byte) bool {
	return subtle.ConstantTimeCompare(presented[:], configured[:]) == 1
}

// credentialOf reads one Authorization header's parameter for a scheme.
//
// The scheme is matched case-insensitively, which RFC 9110 §11.1 requires, and
// the parameter is taken verbatim: trimming or re-encoding it would make two
// credentials compare equal that the operator wrote differently.
func credentialOf(r *http.Request, scheme string) (string, bool) {
	header := r.Header.Get("Authorization")
	if len(header) <= len(scheme)+1 {
		return "", false
	}
	if !strings.EqualFold(header[:len(scheme)], scheme) || header[len(scheme)] != ' ' {
		return "", false
	}
	return header[len(scheme)+1:], true
}

// peerOf names the far side by its address and by nothing it sent.
//
// Not X-Forwarded-For and not any other header: the limiter's attempt bound is
// keyed on this, and a key the peer chooses is a bound one attacker evades by
// picking a new name per connection (limits.go's Admit). The port is dropped so
// that one source reconnecting is one source.
func peerOf(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// limiterReason is which of the limiter's three bounds an ErrDoorLimit was.
//
// The limiter has already counted it under that reason and its error text names
// it, which is what this reads: the alternative is a second error type carrying
// a reason the limiter already reported, for a value only the status map needs.
func limiterReason(err error) string {
	message := err.Error()
	switch {
	case strings.HasSuffix(message, RefusedConnections):
		return RefusedConnections
	case strings.HasSuffix(message, RefusedAttempts):
		return RefusedAttempts
	case strings.HasSuffix(message, RefusedBytes):
		return RefusedBytes
	}
	return RefusedConnections
}

// dialCMAFIngest opens one CMAF-Ingest session: it registers the input in the
// door's routing table and then waits for the encoder.
//
// Waiting is the whole design decision here, and it is what makes the branch's
// events mean what they say. A door transport has nothing to dial — the
// listener is the node's and the peer arrives — so a dial that returned as soon
// as it had registered would make the branch emit SourceConnected at bind and
// SourceReconnected one redialDelay after every loss, whether or not an encoder
// had come back. Blocking until the first POST is routed instead makes
// SourceConnected the instant the encoder appeared and SourceReconnected the
// instant it came back, which is what GEN-7's filler switchover and #159's
// resume both read.
//
// A POST that arrives before this registration is answered 404 — §5.3 item 5a's
// "publishing point not available", which is exactly true — and the encoder
// retries under §5.3 item 1.
//
// Silence on a bound session is the door's idle bound's, sourceIdleTimeout,
// and it has two clocks: idleBody's read deadline inside an open POST, and
// cmafSession.watchIdle between items, which a per-fragment encoder needs
// because it has no open POST to time out. Both are per track, and either
// reports the input gone only when every track is past the bound (#1271); one
// quiet track is left to the channel's own starvation rule (internal/channel's
// lossDetector, after lossTimeout).
func dialCMAFIngest(ctx context.Context, b *branch) (session, error) {
	door := cmafIngestDoor.Load()
	if door == nil {
		return nil, fmt.Errorf("ingest: input %s declares the %s transport and this node binds no "+
			"%s listener; add a listeners.cmafIngest block", b.input.Name, TransportCMAFIngest,
			TransportCMAFIngest)
	}
	open, err := door.attach(ctx, b, normaliseIngestPath(b.input.Address.Path))
	if err != nil {
		return nil, err
	}
	b.log.Info("waiting for a cmaf-ingest POST", "path", normaliseIngestPath(b.input.Address.Path))

	select {
	case <-ctx.Done():
		_ = open.Close()
		return nil, ctx.Err()
	case <-open.connected:
		return &unitSession{branch: b, producer: open}, nil
	}
}

var (
	_ unitProducer     = (*cmafSession)(nil)
	_ constructor      = newCMAFIngestSource
	_ http.Handler     = (*CMAFIngestDoor)(nil)
	_ api.IngestSource = (*branch)(nil)
)

// newCMAFIngestSource is ING-14's constructor.
var newCMAFIngestSource = branchSource(dialCMAFIngest)

// This file is the whole of CMAF-Ingest, registration included: nothing shared
// is edited to add or remove a transport (registry.go).
func init() { register(TransportCMAFIngest, newCMAFIngestSource) }
