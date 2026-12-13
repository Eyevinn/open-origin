package ingest

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/Eyevinn/mp4ff/hevc"
	"github.com/Eyevinn/mp4ff/mp4"

	"github.com/Eyevinn/open-origin/internal/paramsets"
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
// # The wire-learned timescale, and what it costs
//
// A CMAF track's timescale is in its init segment's mdhd and is known only from
// the wire. The anchoring stage holds **one** inbound timescale for the whole
// channel (timing.StageOptions.SourceTimescale, read at stage.go:816, :857,
// :997, :1104, :1505 and :1816 for every track of every input), and the tracks
// of one CMAF-Ingest input do not agree: ffmpeg's dash muxer over
// internal/channel/testdata/capture.ts declares mdhd timescale 90000 on the
// video track and 48000 on the audio track, measured 2026-09-15. So *some*
// track has to be converted whatever else is decided, and "carry the init's
// mdhd to the stage" cannot be the whole answer.
//
// **The decision: the receiver delivers every track in 90 kHz, which is the
// timescale ingest.SourceTimescale reports for this transport, and it converts
// each track's tfdt and trun durations from that track's own mdhd timescale
// into it.** The stage is unchanged, internal/timing and internal/channel are
// untouched, pkg/api is not widened (NFR-11), and no zero can reach the stage —
// SourceTimescale returns a non-zero constant for this transport and an init
// whose mdhd timescale is zero is refused by name.
//
// The rounding argument, which is the reason this is defensible rather than a
// shortcut:
//
//   - The conversion the task file warned about — 90000 → 240000, ×8/3, not
//     integer — is the *stage's output* conversion into the Configuration's
//     timescale (timing.VideoTimescale). It happens to every input on this node
//     already and this decision neither adds nor removes it.
//   - The inbound conversions this adds are exact on both feeders the lane runs.
//     Video arrives in 90000 and the conversion is the identity, so the video
//     tfdt reaches the stage **verbatim** — which is the half that matters,
//     because the anchor is taken from a video track and #159's tfdt/d is
//     computed there. Audio arrives in 48000 with 1024-sample AAC frames, and
//     1024 × 90000/48000 = 1920 exactly; every AAC frame boundary in 48 kHz is a
//     multiple of 8 and 90000/48000 = 15/8, so the whole track converts without
//     residue.
//   - More generally a fragment boundary converts exactly whenever the track's
//     timescale divides 90000 times the sample count, which holds for every
//     frame-rate-multiple timescale §6.3 item 2 recommends at 25, 30, 50 and 60
//     fps. Where it does not — 44.1 kHz audio, or 24000/1001 video — the residue
//     is the same one an MPEG-2 transport stream has imposed on this pipeline
//     since M1, because a TS timestamp is itself a 90 kHz quantisation of the
//     encoder's clock. A conversion that is not exact is counted and named once
//     (see rescaleTicks) rather than being silent.
//   - §6.3 item 4 ("Media tracks SHOULD use a timescale for video streams based
//     on the framerate and 44.1 KHz or 48 KHz for audio streams or any another
//     timescale that enables integer increments of the decode times of
//     fragments signaled in the 'tfdt' box based on this scale") is addressed to
//     the ingest *source*. The document says nothing about whether a receiving
//     entity may convert a timescale, so this decision rests on the arithmetic
//     above and not on a clause.
//
// A **mid-stream change** is refused rather than followed: a second CMAF header
// for a track that declares a different mdhd timescale is refused by name and
// counted, because the samples already delivered were converted under the old
// one and re-deriving them is re-timing this packager does not do (PKG-6).
//
// **What #159 must do with this.** The unit it reads carries DTS and PTS in
// 90 kHz and nothing else; its tfdt/d must therefore be computed in 90 kHz,
// against the channel's d expressed in 90 kHz, and it needs no per-track
// timescale to do it. If #159 decides it must have the encoder's own number
// instead — for a track whose timescale is not a divisor of 90000 — the lever is
// this file's rescaleTicks and the stage's one-value-per-channel constraint, in
// that order, and it is a change in internal/timing.
//
// # The grid, and the two refusals a channel on an inherited timeline needs
//
// A channel whose anchorSource is cmaf-ingest-tfdt takes its grid position from
// the fragment's own tfdt — the position is tfdt / d exactly, in the delivered
// timescale — and the encoder therefore owns the numbering (ING-14,
// m3-contribution AD-6). That buys two obligations on this door, both of them
// checks nothing downstream can make:
//
//  1. **A video fragment whose boundary is not a multiple of d is refused**
//     (RefusedOffGrid). No anchor can place it: timing.InheritedSegment is the
//     one division both this door and the anchor read, so a boundary this door
//     takes is one the anchor can place. Re-fragmenting it to fit would be
//     re-timing (PKG-6), so the fragment is dropped whole and the channel keeps
//     running. Audio is exempt by arithmetic and not by choice — an AAC frame
//     at 48 kHz never lands on a 2 s boundary (93.75 frames in), which is the
//     same fact TIME-4 states from the packaging side.
//  2. **A fragment whose first sample is not a sync sample is refused on a
//     video track** (RefusedNotSyncStart). On an inherited timeline the stage
//     estimates nothing, so it locks no IDR cadence — and PKG-6's checkGOP and
//     checkSegmentStart both return early on a zero cadence, which silently
//     disables the two checks that would otherwise catch a segment starting on
//     a non-random-access sample. This door is where that is checked instead.
//
// d arrives on CompositeOptions.SegmentDuration, set by internal/channel only
// for a channel that declared the inherited anchor. Zero states no grid, which
// is every arrival-time channel: neither check runs, an off-grid boundary costs
// nothing, and the anchor is snapped from an arrival instant as before.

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

	// RefusedFragmentTooLarge is a fragment over the per-fragment byte budget,
	// however it got there: an mdat bigger than the whole budget, boxes that
	// together outgrow what the budget has left, or bytes read past it. A
	// request's declared Content-Length is not one of them (#553). This is
	// AD-9's bound, and it is one reason across all three shapes because it is the one an operator can act on — the fragment this
	// encoder is sending is bigger than this door accepts.
	RefusedFragmentTooLarge = "fragment-too-large"

	// RefusedBoxTooLarge is a box that is not an mdat and is bigger than
	// maxIngestMetadataBox.
	//
	// It is a separate reason from the fragment overrun because it is a
	// different fact about the peer: a megabyte of moof or moov is not a
	// fragment an encoder has produced too large, it is a box no encoder
	// produces at all — and it is the shape three of mp4ff v0.56.0's four
	// bounded allocations are reached through. An operator who sees this is
	// looking at a hostile or broken peer, not at their fragment duration.
	RefusedBoxTooLarge = "box-too-large"

	// RefusedFragmentMalformed is a fragment mp4ff could not decode, or one
	// whose boxes do not make a fragment.
	RefusedFragmentMalformed = "fragment-malformed"

	// RefusedNoInit is a fragment for a track whose CMAF header has not arrived.
	RefusedNoInit = "no-init"

	// RefusedInitUnpackageable is a codec this build packages, arriving with a
	// decoder configuration this build cannot turn into an init segment: one
	// carrying no parameter set at all, or one whose values internal/paramsets
	// refuses — an AudioSpecificConfig outside the audio M1 packages
	// (channel_configuration 0 or above stereo, HE-AAC, a sampling frequency
	// that does not fit an mp4a sample entry), or a codec string or coded size
	// it will not answer for.
	//
	// It is a separate reason from RefusedUnsupportedCodec because it is a
	// different fact about the peer and a different fix: that one is a codec
	// this build has no packager for at all, and this one is a codec it
	// packages whose parameters it cannot put in a manifest. An operator who
	// sees this one looks at what their encoder puts in the sequence header; an
	// operator who sees the other one changes codec.
	//
	// **Both reasons are the whole package's and not this door's** (#180). An
	// eRTMP sequence header internal/paramsets refuses is this reason too, and
	// was RefusedUnsupportedCodec until #180 — so an operator counting either
	// label across doors was adding two different failures together. Which door
	// met the fact is on the `transport` label; the reason is the fact. The
	// absent-parameter-set shapes below are this reason rather than the other
	// one for the same rule: a codec this build packages, carrying nothing it
	// can describe, is not a codec it cannot package.
	//
	// Nothing here separates "no parameter set" from "a parameter set out of
	// bounds", because the label is the class of refusal and the log line is
	// where the detail goes — the reader's own words travel into it unwrapped.
	//
	// An avcC or hvcC declaring NAL unit lengths other than 4 bytes is this
	// reason too (#408, refuseNALLengthSize): a conformant decoder configuration
	// this build cannot package, fixed on the encoder with the codec left alone.
	// It was fragment-malformed until then, by way of mp4ff's decoder.
	RefusedInitUnpackageable = "init-unpackageable"

	// RefusedUnsupportedCodec is a codec this build does not package, at any
	// door: a CMAF header whose sample entry names one, or an Enhanced RTMP
	// publisher that declares or sends one. The eRTMP door spelled it "fourcc"
	// until #180, after the field it reads it off — a transport's word for the
	// fact rather than the fact.
	RefusedUnsupportedCodec = "unsupported-codec"

	// RefusedTimescaleChanged is a second CMAF header for a track that declares
	// a different mdhd timescale.
	RefusedTimescaleChanged = "timescale-changed"

	// RefusedTimescaleUnusable is an init whose mdhd timescale is zero or
	// negative, which would reach the stage as "unknown" (timescale.go).
	RefusedTimescaleUnusable = "timescale-unusable"

	// RefusedBoxNotAllowed is a box this receiver refuses to let mp4ff decode
	// at all. See deniedIngestBoxes.
	RefusedBoxNotAllowed = "box-not-allowed"

	// RefusedTooManySamples is a fragment declaring more samples than
	// fragmentSamples allows.
	//
	// It is the bound the *byte* budget cannot express, and the fuzz target
	// found the gap: the cost of a fragment is not proportional to the bytes
	// it occupies. A moof inside the metadata bound can declare a quarter of a
	// million samples — mp4ff checks the count against the box size, and four
	// bytes of trun entry buy one — and each of those becomes an
	// api.MediaUnit, so a 16 MiB body of such fragments allocates hundreds of
	// megabytes and takes seconds. Measured: 11 fuzz workers reached 3.9 GiB
	// of resident memory and one was killed, with the engine reporting stalls
	// of several seconds per input on a single worker too.
	RefusedTooManySamples = "too-many-samples"

	// RefusedOffGrid is a *video* fragment whose boundary is not a multiple of
	// the channel's segment duration, on a channel that declared the inherited
	// anchor and therefore told this door what d is.
	//
	// It is the encoder's own numbering that is refused and not its media: the
	// position of a fragment on such a channel is tfdt / d (ING-14), so a
	// boundary between two positions is a fragment no anchor can place, and
	// re-fragmenting it is re-timing this packager does not do (PKG-6). The
	// fragment is dropped whole and the channel keeps running.
	//
	// Audio is not held to it, because it arithmetically cannot be: 2 s is
	// 96000 ticks of 48 kHz and an AAC frame is 1024 samples, so a boundary
	// falls 93.75 frames in and every audio fragment sits between two
	// positions (see cmafTrack.units).
	RefusedOffGrid = "off-grid"

	// RefusedTfdtNotWallclock is the *first* fragment of a session on an
	// inherited-timeline channel whose tfdt is nowhere near this door's own
	// clock.
	//
	// On that anchor the segment number is tfdt / d against a grid whose origin
	// is the Unix epoch, so an encoder that counts its timeline from **zero**
	// is exactly on the grid and refused by nothing else: the off-grid rule
	// does not fire, and place's 60 s plausibility clamp is deliberately off on
	// this path. The channel's live edge then lands in 1970, the packager's
	// deadline backstop fails the stage, and the only symptom an operator gets
	// is a restart every few seconds (runbook A25).
	RefusedTfdtNotWallclock = "tfdt-not-wallclock"

	// RefusedNotSyncStart is a video fragment whose first sample is not a sync
	// sample, on a channel that declared the inherited anchor.
	//
	// A segment can only start on a random-access point. On this path nothing
	// downstream checks that any more — the stage locks no IDR cadence, so
	// PKG-6's checkGOP and checkSegmentStart both return early on a zero
	// cadence — so it is checked here, where the fragment can still be refused
	// rather than packaged.
	RefusedNotSyncStart = "not-sync-start"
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

// errIngestRefused is what the read path returns when a rule refuses, carrying
// the reason the counter and the status are both derived from.
//
// A type rather than a sentinel per reason, because the reasons are a closed set
// of label values and a caller wants the one that applies rather than a chain of
// errors.Is: the handler counts it, answers ingestRefusalStatus and logs the
// detail.
type errIngestRefused struct {
	reason string
	detail string

	// counted says the refusal has already reached
	// open_origin_ingest_refusals_total. The door limiter counts its own three
	// (limits.go), so a handler that counted every refusal it answered would
	// double every rate refusal.
	counted bool

	// transport is the input that refused when it is not this door: an
	// hls-pull input's refusals name hls-pull (refusePull, #1248).
	transport string
}

func (e *errIngestRefused) Error() string {
	transport := e.transport
	if transport == "" {
		transport = TransportCMAFIngest
	}
	return fmt.Sprintf("ingest: %s refused %s: %s", transport, e.reason, e.detail)
}

func refuse(reason, format string, args ...any) error {
	return &errIngestRefused{reason: reason, detail: fmt.Sprintf(format, args...)}
}

// errIngestTruncated is a POST that ended in the middle of a box.
//
// It is the one error on this path that means "the connection dropped" rather
// than "the peer sent something wrong", and the difference is what separates a
// SourceLost from an ordinary end of request: a per-fragment POST ends cleanly
// thousands of times over a channel's life, and only a body that stopped
// mid-box says the encoder went away.
var errIngestTruncated = errors.New("ingest: a cmaf-ingest POST ended inside a box")

// errIngestIdle is a read deadline expiring under an open POST: the encoder
// holds its request and has sent nothing for as long as this receiver was
// prepared to wait.
//
// It is the second error on this path that is not the peer sending something
// wrong, and it was the last one that read as if it were. Every deadline a
// net.Conn enforces surfaces as os.ErrDeadlineExceeded, which arrives here out
// of mp4ff's box reader as an ordinary decode failure — so before #237 both of
// them, this door's own idle bound and the whole-request listeners.readTimeout,
// were logged and counted as RefusedFragmentMalformed with the detail "reading
// a box header: ... i/o timeout". An operator was being told their encoder sent
// garbage when this receiver's own clock had run out.
var errIngestIdle = errors.New("ingest: a cmaf-ingest POST delivered nothing before a read deadline")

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

// The per-fragment byte budget and the per-box bound (m3-contribution AD-9).
//
// The budget is 16 MiB, which is about 21 Mbps over the six-second fragment
// §6.3 item 3 gives as the upper end — generous for a contribution feed and
// four orders of magnitude below the allocation a single malformed length field
// asked for before mp4ff v0.56.0 bounded it. The metadata bound is 256 KiB
// (maxIngestMetadataBox) and applies to every top-level box that is not an
// mdat: a moof for a six-second fragment at 60 fps carries 360 sample entries
// and is a few kilobytes, a CMAF header is smaller, and a quarter megabyte of
// either is a box no encoder produces.
//
// Both are bounds on what is *read*, not checks on what was read. See
// budgetReader.
const (
	defaultFragmentBudget = 16 << 20

	// maxIngestMetadataBox is 256 KiB rather than a megabyte, and the reason is
	// the nesting rather than the width. mp4ff decodes a container's children
	// recursively, so the deepest nesting a box can ask for is its size over
	// eight bytes — 131 072 frames at a megabyte, which is stack exhaustion and
	// therefore the one failure `guard` cannot contain. 256 KiB caps it at
	// 32 768, and it still holds every real object by a wide margin: an ffmpeg
	// AVC CMAF header is 823 bytes, an HEVC one about a kilobyte, and the
	// largest legitimate moof this door accepts is a 4096-sample trun at 16
	// bytes an entry, which is 64 KiB.
	maxIngestMetadataBox = 256 << 10
)

// deniedIngestBoxes are the boxes this receiver refuses to hand to mp4ff, at
// any depth inside any object an encoder posts.
//
// **`sgpd` and `sbgp` are refused because mp4ff v0.56.0 amplified through one
// of them, and the fuzz target measured it.** go.mod now pins v0.61.0, whose
// `DecodeSgpdSR` bounds `descriptionLength` against the bytes left in the box
// (mp4/sgpd.go:64-72), so the refusal is defence in depth and no longer the
// only bound. At v0.56.0 `DecodeSgpdSR` read a
// per-entry `description_length` as a uint32 and never bounds it against the
// box it came out of, and `DecodeAlstSampleGroupEntry` then sizes two slices
// from `(description_length - mandatory) / 4`. A **478-byte** moof carrying one
// `alst` entry with `description_length` near 2^32 therefore allocates **4 GB**
// — measured with pprof: 99.85% of allocated space in that one function, and
// 96% of CPU, for seven seconds on one input.
//
// This is a *fifth* allocation of the class v0.56.0 bounded four of, and the
// v0.56.0 `alst` fix is the reason it is easy to miss: that fix stopped the
// *underflow* when the mandatory part is larger than the description, and left
// the case where the description is larger than the box. So the epic's premise
// that the four fixes are this decoder's whole hostile surface is not right, and
// the bound has to be ours.
//
// **Why a denylist and not an allowlist.** An allowlist of the boxes this
// receiver reads would close the whole class rather than one decoder, and it is
// the better bound — but the legitimate box set inside a CMAF header's `moov`
// is large (some thirty types before any codec-specific one), and an allowlist
// there would refuse conforming headers from encoders this door exists to
// serve. A denylist closes the hole that was measured, at the cost of not
// closing the next one, and that cost is stated rather than hidden: the class
// stays open for any other box until this receiver grows the allowlist.
//
// Nothing is lost by refusing these two. A sample-group description tells a
// reader which samples belong to which group; this packager reads none — not
// `traf.Sgpd`, not `stbl`'s — and CMAF requires neither in a fragment or a
// header. An encoder that sends one is told by name.
var deniedIngestBoxes = map[string]string{
	"sgpd": "a sample-group description, which this packager reads nowhere and " +
		"whose entry decoder allocates from a length field mp4ff does not bound",
	"sbgp": "a sample-to-group map, which is only meaningful beside the sgpd this door refuses",
}

// ingestContainers are the box types whose payload is a list of boxes, and
// therefore the only types scanIngestBoxes descends into.
//
// **The list mirrors mp4ff's own**, because a scan that descended anywhere mp4ff
// does not would read field bytes as box headers, and a scan that descended
// nowhere mp4ff does would miss what it is looking for. These are the types
// whose decoder in mp4ff v0.56.0 calls DecodeContainerChildren, plus the four
// sample-entry types this build can meet — a sample entry carries fields *and
// then* children (avcC, hvcC, esds, btrt), which is why they are here and why
// their fixed part is skipped before the walk.
//
// Getting this wrong the other way is what the first strict version of the scan
// did: it descended into every non-mdat box, read an ftyp's brand codes as a box
// header, and refused every well-formed stream in the suite. Seven tests said so
// at once, which is the cheapest possible way to learn it.
var ingestContainers = map[string]int{
	// The ISOBMFF containers, payload offset 0.
	"moov": 0, "trak": 0, "mdia": 0, "minf": 0, "stbl": 0, "mvex": 0,
	"moof": 0, "traf": 0, "edts": 0, "dinf": 0, "udta": 0, "sinf": 0,
	"schi": 0, "mfra": 0, "trgr": 0, "tref": 0, "trep": 0, "ilst": 0,
	"ludt": 0, "vexu": 0, "wvtt": 0,
	// The full boxes, whose version, flags and count precede their children.
	"stsd": 8, "dref": 8, "meta": 4,
	// The sample entries, whose fixed part precedes their children. A
	// SampleEntry is 8 bytes after the box header (reserved[6] plus
	// data_reference_index); a VisualSampleEntry adds 70 and an
	// AudioSampleEntry 20 (ISO/IEC 14496-12 12.1.3 and 12.2.3). So 78 and 28.
	//
	// These two numbers are the only arithmetic in this table and they are
	// therefore the only thing in it that can be wrong. 70 was wrong for the
	// visual one — the SampleEntry's own 8 bytes counted twice — and the walk
	// then landed on `depth` and `pre_defined`, read 0x0018/0xffff as a box
	// header, and refused every well-formed AVC header in the suite. Both are
	// pinned by TestAWellFormedHeaderPassesTheScanAndAHiddenSgpdDoesNot.
	"avc1": 78, "avc3": 78, "hvc1": 78, "hev1": 78,
	"mp4a": 28, "ac-3": 28, "ec-3": 28,
}

// maxIngestBoxDepth bounds the box tree this receiver walks before decoding.
//
// Eight is deeper than any object Interface 1 carries — moov/trak/mdia/minf/
// stbl/stsd/avc1/avcC is the deepest chain in a CMAF header, at eight — and it
// is what stops a peer from spending this node's stack on nesting alone.
const maxIngestBoxDepth = 8

// scanIngestBoxes walks a box's own bytes and refuses one that nests deeper
// than maxIngestBoxDepth, before mp4ff is asked to decode any of it.
//
// **The denial is not here.** It was, and the byte search in decodeScannedBox
// replaced it: that search runs over the whole payload this walk is handed a
// suffix of, and it runs first, so a denied name this walk could reach has
// already been refused by the time the walk starts. What is left here is the
// nesting bound.
//
// It walks headers only: four bytes of size, four of type, and a skip. It never
// looks at a payload, which is what makes it cheap enough to run on every box
// and honest enough to be a gate — there is nothing here to get wrong about a
// box's contents.
//
// **A box tree this function cannot walk is abandoned rather than refused**, and
// the round trip that arrived at that is worth the sentence. The first version
// returned without a refusal when a child's declared size did not fit what
// remained — on the reasoning that mp4ff would report the malformation itself —
// and the fuzz target went straight through the gap in one run: a 442-byte body
// whose `mfhd` declares 18 bytes instead of 16 desynchronises this walk from
// mp4ff's, the walk gives up, and mp4ff then reaches an `sgpd` the scan never
// looked at. Four point six gigabytes, same function as before. That made the
// walk strict; strict then refused well-formed streams in the suite the moment
// the container table was one offset out. The denial moved into
// decodeScannedBox's byte search, which does not depend on this walk tiling at
// all, and the leniency came back with it.
//
// So exactly two things here are refusals: a depth past the bound, and a
// container box declaring fewer bytes than its own fixed part. A size below a
// header and a size that does not fit return nil, which the comment inside that
// branch is what explains — the nesting bound is all that is left here, and a
// tree that does not tile does not nest.
func scanIngestBoxes(body []byte, depth int) error {
	if depth > maxIngestBoxDepth {
		return refuse(RefusedBoxNotAllowed,
			"an object nests boxes more than %d deep", maxIngestBoxDepth)
	}
	for at := 0; at+8 <= len(body); {
		size := int(binary.BigEndian.Uint32(body[at:]))
		name := string(body[at+4 : at+8])
		if size < 8 || at+size > len(body) {
			// Lenient again, and deliberately: a strict version of this refused
			// every well-formed stream in the suite the moment the container
			// table was one offset out, and the *denial* no longer depends on
			// this walk at all (see decodeScannedBox's byte search). What is
			// left here is the nesting bound, and a tree that does not tile
			// does not nest.
			return nil
		}
		if offset, container := ingestContainers[name]; container {
			if at+8+offset > at+size {
				return refuse(RefusedFragmentMalformed,
					"a %q box declares %d bytes, which is less than its own fixed part", name, size)
			}
			if err := scanIngestBoxes(body[at+8+offset:at+size], depth+1); err != nil {
				return err
			}
		}
		at += size
	}
	return nil
}

// fragmentSamples bounds what a fragment may cost in *units*, which is the
// cost the byte budget cannot see, on a reader that waits at most ceiling for a
// fragment (#2677; recommended, awaiting the user's decision).
//
// It is that ceiling times the fastest unit rate a reader takes: E-AC-3 at
// 48 kHz with one block per syncframe, 256 samples a unit (the shortest audio
// frame a door carries; timing's suspectBound states the same 256), 187.5
// units a second, above 60 fps video's 60. On the CMAF-Ingest door the ceiling
// is listeners.cmafIngest.sourceIdleTimeout, the bound past which the door
// takes a track to be gone, so a fragment it waits for is one it can take:
// 1500 at the default 8 s, and more for an operator who raised it for longer
// fragments, up to uncappedSamplesPerFragment from about 21.8 s (#2731 review
// r2 B4; recommended, awaiting the user's decision), so no sourceIdleTimeout
// reopens the amplification below.
//
// A reader nothing caps keeps uncappedSamplesPerFragment, the bound every
// reader had before: hls-pull, whose segment is one moof as long as the
// origin's EXTINF, and a CMAF-Ingest door with sourceIdleTimeout "0s".
//
// Each sits far below what a moof inside the metadata bound can declare —
// mp4ff validates a trun's sample count against the box size and four bytes of
// entry buy one sample, so a megabyte of moof can ask for a quarter of a
// million api.MediaUnits. It is checked before mp4ff is asked for the samples,
// for the same reason the box bound is checked before it is asked for a box.
func fragmentSamples(ceiling time.Duration) int {
	if ceiling <= 0 || ceiling >= uncappedSamplesPerFragment*eac3UnitSamples*time.Second/eac3SampleRate {
		return uncappedSamplesPerFragment
	}
	return int(int64(ceiling) * eac3SampleRate / eac3UnitSamples / int64(time.Second))
}

// uncappedSamplesPerFragment is fragmentSamples on a reader nothing caps:
// 4096, unchanged and with no source (#2677, owed).
const uncappedSamplesPerFragment = 4096

// eac3SampleRate and eac3UnitSamples are fragmentSamples' fastest unit rate.
const (
	eac3SampleRate  = 48000
	eac3UnitSamples = 256
)

// sourceIdleDefault is listeners.cmafIngest.sourceIdleTimeout's schema
// default, which sizes ingestUnitBuffer.
const sourceIdleDefault = 8 * time.Second

// budgetReader is the per-fragment byte budget, and it is the reader.
//
// This is the whole of AD-9's CMAF answer and the reason it is a type rather
// than a comparison: http.Request.Body on a chunked request yields bytes until
// the client stops and ContentLength is -1, so a budget applied *after* reading
// a fragment has already allocated it, and a decoder handed the body directly
// can be asked for as much memory as the peer feels like sending. This sits
// between the body and the box decoder, counts the fragment in progress, and
// refuses the moment the budget would be exceeded — so the decoder is never
// handed a reader that can outrun it.
//
// It also truncates the caller's buffer to what the budget leaves, which is
// what makes the refusal exact rather than approximate: mp4ff reads a box body
// with io.ReadFull, and a short read that then refuses is a refusal at the
// budget's byte rather than at the end of whatever block the kernel had ready.
//
// deliver is the door limiter's byte bound on the same bytes (limits.go), asked
// per read rather than per fragment because it is a rate and a fragment is a
// second or more of it.
type budgetReader struct {
	from      io.Reader
	budget    int64 // the per-fragment budget in force, which the refusal names
	remaining int64
	deliver   func(int) error

	// read is every byte this reader has taken off the body, across every
	// fragment. It is the assertion the budget's own test makes: a decoder
	// handed the body directly would read without bound, and this number is how
	// a test sees the difference.
	read int64

	// ended records that the body itself has run out.
	//
	// It is how a truncation is told from a malformation, and it has to be
	// recorded here because mp4ff does not pass one through: readBoxBody reads a
	// box payload with io.ReadAll over a LimitReader and reports a short body as
	// its own length mismatch rather than as io.ErrUnexpectedEOF (mp4/box.go:457
	// at v0.56.0). A receiver that read that message would be parsing an error
	// string; a receiver that asks the reader knows.
	ended bool

	// framed says the body's plain io.EOF is a framing met (Content-Length
	// reached, or the terminating zero chunk read), and a cut is the distinct
	// io.ErrUnexpectedEOF, as net/http's HTTP/1 server body reports them. Only
	// the CMAF-Ingest door knows that of its body; every other reader leaves it
	// false and a plain EOF stays the dropped connection the rule above says.
	framed bool
	// complete is that framed EOF having been seen.
	complete bool
	// gone is the input having gone away, whatever the box in hand was: the
	// peer reset the connection, or the door's body said so (errBodyGone).
	gone bool
}

// errBodyGone marks a CMAF-Ingest request body's read error as the input going
// away rather than the peer sending something wrong. See doorBody.
var errBodyGone = errors.New("ingest: the cmaf-ingest request body went away before it was complete")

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

func (r *budgetReader) Read(p []byte) (int, error) {
	if r.remaining <= 0 {
		return 0, refuse(RefusedFragmentTooLarge,
			"the fragment in progress reached the %d-byte budget", r.budget)
	}
	if int64(len(p)) > r.remaining {
		p = p[:r.remaining]
	}
	n, err := r.from.Read(p)
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		// io.ErrUnexpectedEOF is net/http's chunked reader reporting a body
		// cut inside a chunk: the same dropped connection as a plain EOF.
		r.ended = true
	}
	if r.framed && errors.Is(err, io.EOF) {
		r.complete = true
	}
	if errors.Is(err, syscall.ECONNRESET) || errors.Is(err, errBodyGone) {
		r.gone = true
	}
	r.remaining -= int64(n)
	r.read += int64(n)
	if n > 0 && r.deliver != nil {
		if refused := r.deliver(n); refused != nil {
			// The limiter has already counted this one under its own reason.
			// Zero bytes and not n: io.ReadFull, which mp4ff reads a header
			// with, drops an error that comes back with a full buffer, so a
			// refused read that filled it handed its bytes to the parser and
			// was counted again at every read after it (#492).
			return 0, &errIngestRefused{reason: RefusedBytes, detail: refused.Error(), counted: true}
		}
	}
	return n, err
}

// boundIngestBox refuses a box before mp4ff is asked to decode it.
//
// Three bounds and two reasons, and the split between the reasons is the fact
// an operator can act on rather than the shape of the check. A box that is not
// an mdat and is bigger than a megabyte is a box no encoder produces — it is
// the shape three of mp4ff v0.56.0's four bounded allocations are reached
// through, a *parameter set* inside a CMAF header rather than a moof/mdat pair —
// so it is named as the hostile box it is. The other two bounds are both the
// fragment being too big for this door, whether the excess is in one mdat or
// accumulates across the boxes of one fragment, and they share the reason an
// operator would look up: the fragment is larger than the budget.
//
// It is called with the remaining budget *after* DecodeHeader has taken the
// header's own bytes, so the comparison is against the payload.
func boundIngestBox(hdr mp4.BoxHeader, budget, remaining int64) error {
	payload := int64(hdr.Size) - int64(hdr.Hdrlen)
	switch {
	case hdr.Name != "mdat" && int64(hdr.Size) > maxIngestMetadataBox:
		return refuse(RefusedBoxTooLarge,
			"a %s box declares %d bytes and a box that is not an mdat may be %d",
			hdr.Name, hdr.Size, maxIngestMetadataBox)
	case int64(hdr.Size) > budget:
		return refuse(RefusedFragmentTooLarge,
			"a %s box declares %d bytes and the whole per-fragment budget is %d",
			hdr.Name, hdr.Size, budget)
	case payload > remaining:
		return refuse(RefusedFragmentTooLarge,
			"a %s box needs %d more bytes and the fragment budget has %d left",
			hdr.Name, payload, remaining)
	}
	return nil
}

// decodeScannedBox reads one box's payload, refuses a denied box anywhere
// inside it, and only then hands it to mp4ff.
//
// The payload is read into memory first, which costs nothing this receiver was
// not already paying: every non-mdat box is inside maxIngestMetadataBox, and
// mp4ff's own decoders read a box body into a slice before parsing it. What the
// buffer buys is the order — the scan happens before any decoder runs, which is
// the only place a bound on a decoder's allocation can go.
func decodeScannedBox(at uint64, header mp4.BoxHeader, from io.Reader) (mp4.Box, error) {
	// The box's own type first. scanIngestBoxes walks a payload, so without
	// this a denied box at the top level of a POST would never be looked at —
	// which is exactly what the first run of this function's test measured:
	// seven seconds and four gigabytes for one 32-byte sgpd.
	if why, denied := deniedIngestBoxes[header.Name]; denied {
		return nil, refuse(RefusedBoxNotAllowed, "a %s box is %s", header.Name, why)
	}
	payload := make([]byte, header.Size-uint64(header.Hdrlen))
	if _, err := io.ReadFull(from, payload); err != nil {
		return nil, err
	}

	// **The denial is a byte search and not a tree walk, and that is the third
	// version of this check rather than the first.**
	//
	// Walking the tree cannot be made to agree with mp4ff, because the two
	// advance differently: this walk steps over a child's *declared* size and
	// mp4ff's container decode continues from what the child's decoder actually
	// *consumed*. So a box that declares more than it reads — a 117-byte `mfhd`
	// whose decoder takes 8 — hides everything in the difference from the walk
	// while leaving it perfectly visible to mp4ff. The fuzz target found that
	// in the run after the walk was fixed, for another 4.6 GiB in the same
	// function, and a fourth version of the walk would have been the third
	// wrong one.
	//
	// Searching the bytes has no such assumption: if the four bytes are
	// anywhere in this box, no decoder in this process is going to be handed
	// them. The cost is a false positive on a metadata box that happens to
	// contain the four bytes in a field, and the consequence of one is a named
	// refusal rather than four gigabytes — which is the right way round. mdat
	// is not searched, because media bytes contain everything eventually.
	for name, why := range deniedIngestBoxes {
		if bytes.Contains(payload, []byte(name)) {
			return nil, refuse(RefusedBoxNotAllowed, "this %s box carries a %s box, which is %s",
				header.Name, name, why)
		}
	}

	// The nesting bound, which is all the walk is still for. It is best-effort
	// by construction — a tree that does not tile is not walked — and a tree
	// that does not tile does not nest either, because mp4ff's own recursion
	// ends where its children stop making sense.
	if offset, container := ingestContainers[header.Name]; container && len(payload) >= offset {
		if err := scanIngestBoxes(payload[offset:], 1); err != nil {
			return nil, err
		}
	}
	if header.Name == "moov" {
		if err := refuseNALLengthSize(payload); err != nil {
			return nil, err
		}
	}
	return mp4.DecodeBoxBody(at, header, bytes.NewReader(payload))
}

// nalLengthOffsets are the two video decoder configuration records and the byte
// each keeps lengthSizeMinusOne in, as its low two bits (ISO/IEC 14496-15
// §5.3.2.1.2 for avcC, §8.3.2.1.2 for hvcC).
var nalLengthOffsets = map[string]int{"avcC": 4, "hvcC": 21}

// nalSampleEntries are the sample entries whose child is an avcC or an hvcC.
var nalSampleEntries = map[string]bool{"avc1": true, "avc3": true, "hvc1": true, "hev1": true}

const (
	// stsdPreamble is stsd's version, flags and entry_count, before its first
	// sample entry (ISO/IEC 14496-12 §8.5.2).
	stsdPreamble = 8
	// visualSampleEntryFields is a VisualSampleEntry's fixed fields before its
	// child boxes: SampleEntry's 8 bytes and VisualSampleEntry's 70
	// (ISO/IEC 14496-12 §12.1.3).
	visualSampleEntryFields = 78
)

// refuseNALLengthSize refuses a CMAF header whose avcC or hvcC declares a NAL
// unit length other than 4 bytes (#408).
//
// Every sample this door accepts is passed through as it arrives, and the
// packager declares lengthSizeMinusOne 3 on every init it writes
// (internal/packager's nalLengthPrefix) — so a header declaring 1 or 2 bytes,
// which ISO/IEC 14496-15 allows, would have its samples served under a 4-byte
// declaration and not one of them would decode.
//
// **It reads the byte itself and runs before mp4ff sees the moov.** mp4ff
// v0.56.0 refuses both records with ErrLengthSize while decoding, which reached
// the operator as fragment-malformed — a conformant header blamed as a broken
// one, and a guarantee that was a library's side effect: an mp4ff that learned
// to accept other sizes would have turned this refusal into mis-framed output
// with nothing here noticing.
//
// **It walks the tree and does not search the bytes**, unlike the denial in
// decodeScannedBox, because the two mistakes cost opposite things. A denial's
// false positive is a named refusal of a box no encoder sends; this check's
// would be a conformant 4-byte encoder refused for carrying the four bytes
// "avcC" in a udta string or a free box, which is an outage. So the byte is read
// only where a record lives — moov/trak/mdia/minf/stbl/stsd, a visual sample
// entry, its avcC or hvcC child — by declared sizes. What a walk can miss is a
// tree that does not tile, which mp4ff then decodes on its own terms: a header
// no encoder writes, and not the case this exists for.
func refuseNALLengthSize(moov []byte) error {
	return withinBoxes(moov, []string{"trak", "mdia", "minf", "stbl", "stsd"}, func(stsd []byte) error {
		if len(stsd) < stsdPreamble {
			return nil
		}
		return eachChildBox(stsd[stsdPreamble:], func(entry string, body []byte) error {
			if !nalSampleEntries[entry] || len(body) < visualSampleEntryFields {
				return nil
			}
			return eachChildBox(body[visualSampleEntryFields:], func(name string, record []byte) error {
				offset, isRecord := nalLengthOffsets[name]
				if !isRecord || len(record) <= offset || record[0] != 1 {
					// Not a record, or one too short or of a version mp4ff
					// refuses on its own grounds.
					return nil
				}
				length := int(record[offset]&0x03) + 1
				if length == 4 {
					return nil
				}
				standing := "the header is conformant"
				if length == 3 {
					standing = "a size ISO/IEC 14496-15 does not allow"
				}
				return refuse(RefusedInitUnpackageable,
					"the CMAF header's %s declares %d-byte NAL unit lengths (lengthSizeMinusOne %d): "+
						"%s, but this receiver accepts 4-byte NAL unit lengths only; configure the "+
						"encoder to write 4-byte lengths (lengthSizeMinusOne 3)",
					name, length, length-1, standing)
			})
		})
	})
}

// withinBoxes calls visit with the payload of every box reached from body along
// path, one box type per level.
func withinBoxes(body []byte, path []string, visit func([]byte) error) error {
	if len(path) == 0 {
		return visit(body)
	}
	return eachChildBox(body, func(name string, payload []byte) error {
		if name != path[0] {
			return nil
		}
		return withinBoxes(payload, path[1:], visit)
	})
}

// eachChildBox calls visit with each box laid end to end in body, by declared
// size, and stops at the first one that does not fit.
func eachChildBox(body []byte, visit func(name string, payload []byte) error) error {
	for len(body) >= 8 {
		size, header := uint64(binary.BigEndian.Uint32(body)), uint64(8)
		switch size {
		case 0: // to the end of the enclosing box
			size = uint64(len(body))
		case 1: // a 64-bit largesize follows the type
			if len(body) < 16 {
				return nil
			}
			size, header = binary.BigEndian.Uint64(body[8:16]), 16
		}
		if size < header || size > uint64(len(body)) {
			return nil
		}
		if err := visit(string(body[4:8]), body[header:size]); err != nil {
			return err
		}
		body = body[size:]
	}
	return nil
}

// ingestItem is one complete unit of work read off a POST: a CMAF header, or a
// fragment.
//
// The budget is per item and the item is what the encoder sends as a whole, so
// this is also the granularity the drain closes a connection at (see
// cmafSession.read): never mid-box, so the encoder's retry of §6.2 item 5
// starts where a fragment starts.
type ingestItem struct {
	// Init is a CMAF header — §6.2 item 2's "at least one CMAF header after
	// step 1 for each track" — and is nil on a fragment.
	Init *mp4.InitSegment

	// Fragment is a moof and its mdat, and is nil on a CMAF header.
	Fragment *mp4.Fragment

	// Bytes is what this item cost off the wire, for the log and for the byte
	// accounting a queue-depth reading would want.
	Bytes int64

	// Prft is the last prft box read since the item before, on a fragment: the
	// sender's wall clock the door reports a one-way latency from (MON-17).
	Prft *mp4.PrftBox
}

// readIngestBoxes is one POST's read loop: top-level boxes off the body, under
// the budget, assembled into items.
//
// It owns the moof/mdat pairing rather than leaving it to the caller, because
// the pairing *is* what "the fragment in progress" means and the budget is
// expressed in those terms. Everything else a stream can carry at the top level
// — styp, prft, emsg, sidx, free, the mfra of §6.2 item 7's deprecated stop
// signal — is read, bounded, and dropped: none of it is a fragment and none of
// it changes a sample.
//
// The budget and the position both reset at the start of each item, and the
// position resetting is what makes GetFullSamples arithmetic work on a
// long-running POST: mp4ff computes a sample's offset as
// moof.StartPos + trun.DataOffset - mdat.PayloadAbsoluteOffset(), which is
// invariant under a shift of all three, so decoding every fragment in
// fragment-local coordinates gives the same answer as decoding it at its true
// offset in a stream that has been running for an hour.
//
// A clean end of body between items is a successful return: that is a
// per-fragment POST finishing, which happens once per fragment forever. A body
// that ends inside an item is errIngestTruncated, which is the dropped
// connection.
func readIngestBoxes(
	body io.Reader, budget int64, deliver func(int) error, onItem func(ingestItem) error,
) error {
	return readBoxes(body, budget, deliver, onItem, false)
}

// readFramedIngestBoxes is readIngestBoxes for a body whose plain io.EOF means
// the framing was met (budgetReader.framed): the CMAF-Ingest door's. A body
// that is complete by its framing and still ends inside a box, a box header, or
// a moof is the peer's malformed fragment and not a dropped connection (#1787).
func readFramedIngestBoxes(
	body io.Reader, budget int64, deliver func(int) error, onItem func(ingestItem) error,
) error {
	return readBoxes(body, budget, deliver, onItem, true)
}

func readBoxes(
	body io.Reader, budget int64, deliver func(int) error, onItem func(ingestItem) error, framed bool,
) error {
	reader := &budgetReader{from: body, budget: budget, remaining: budget, deliver: deliver, framed: framed}

	var (
		moof *mp4.MoofBox
		prft *mp4.PrftBox
		at   uint64 // the next box's position in item-local coordinates
		// begun is a styp having opened a fragment that only prft and emsg
		// boxes have followed since: they reset at and leave it begun (#1951).
		begun bool
	)
	for {
		if moof == nil && at == 0 {
			reader.remaining = budget
		}
		boxStart := reader.read
		header, err := mp4.DecodeHeader(reader)
		switch {
		case errors.Is(err, io.EOF) && moof == nil && at == 0 && (!framed || reader.read == boxStart && !begun):
			// The body ended between items: a per-fragment POST completing, or
			// a long-running one the encoder closed at a fragment boundary.
			return nil
		case reader.complete && (errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)) &&
			(reader.read > boxStart || moof != nil):
			// The framing was met and the body still stops mid-header or after
			// a moof: the peer sent it that way.
			return refuse(RefusedFragmentMalformed,
				"the body ended after %d bytes of a box header, with a moof pending: %t",
				reader.read-boxStart, moof != nil)
		case reader.complete && errors.Is(err, io.EOF) && (at != 0 || begun):
			// The framing was met right after a styp, or after a styp and then
			// prft or emsg boxes: a fragment begun that never started its media,
			// the peer's as the cases above are (#1790 O-b; the styp-led prft and
			// emsg by the user's decision on #1951). Other boxes after a styp
			// end the item as before.
			return refuse(RefusedFragmentMalformed, "the body ended after a styp, with no moof or mdat")
		case errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF):
			return errIngestTruncated
		case err != nil:
			var refused *errIngestRefused
			if errors.As(err, &refused) {
				return err
			}
			if reader.gone {
				return errIngestTruncated
			}
			if errors.Is(err, os.ErrDeadlineExceeded) {
				return errIngestIdle
			}
			return refuse(RefusedFragmentMalformed, "reading a box header: %v", err)
		}
		if err := boundIngestBox(header, budget, reader.remaining); err != nil {
			return err
		}

		var box mp4.Box
		if header.Name == "mdat" {
			// Streamed, not buffered: an mdat is the big box and mp4ff reads
			// its payload into MdatBox.Data anyway, so buffering it here would
			// hold it twice. It carries no boxes to scan.
			box, err = mp4.DecodeBoxBody(at, header, reader)
		} else {
			box, err = decodeScannedBox(at, header, reader)
		}
		if err != nil {
			var refused *errIngestRefused
			if errors.As(err, &refused) {
				return err
			}
			if errors.Is(err, os.ErrDeadlineExceeded) {
				return errIngestIdle
			}
			if reader.gone {
				return errIngestTruncated
			}
			if reader.ended && !reader.complete && uint64(reader.read-boxStart) < header.Size {
				// The body ran out inside this box: the connection dropped
				// rather than the peer sending something wrong. A box whose
				// every byte arrived with the body's end is a malformed one.
				return errIngestTruncated
			}
			return refuse(RefusedFragmentMalformed, "decoding a %s box: %v", header.Name, err)
		}
		at += header.Size

		switch typed := box.(type) {
		case *mp4.MoovBox:
			// A CMAF header. ftyp is read for its brands and is not required:
			// what this receiver needs from a header is the moov, and an
			// encoder that omits the ftyp on a repeat header (§6.2 item 6
			// retransmits it after an error) has still told us everything.
			item := mp4.NewMP4Init()
			item.AddChild(typed)
			cost := int64(at)
			at = 0
			if err := onItem(ingestItem{Init: item, Bytes: cost}); err != nil {
				return err
			}
		case *mp4.MoofBox:
			if moof != nil {
				return refuse(RefusedFragmentMalformed,
					"a second moof arrived before the first one's mdat")
			}
			moof = typed
		case *mp4.MdatBox:
			if moof == nil {
				return refuse(RefusedFragmentMalformed, "an mdat arrived with no moof before it")
			}
			fragment := mp4.NewFragment()
			fragment.AddChild(moof)
			fragment.AddChild(typed)
			cost := int64(at)
			moof, at = nil, 0
			item := ingestItem{Fragment: fragment, Bytes: cost, Prft: prft}
			prft = nil
			if err := onItem(item); err != nil {
				return err
			}
		default:
			// styp, prft, emsg, sidx, free, skip, mfra, anything unknown. Read
			// under the same bounds and dropped: an item's meaning comes from
			// its moov or its moof/mdat pair. A prft is kept for the fragment
			// it stamps, which is the next one (ISO/IEC 14496-12 §8.16.5),
			// and only with flags 24, its time taken as the box was written:
			// any other flags time the encoder or another clock, not the
			// send, and a latency from them would be wrong, not absent (#1663).
			if p, ok := box.(*mp4.PrftBox); ok && p.Flags == 24 {
				prft = p
			}
			if moof == nil && header.Name != "styp" {
				// Not part of a fragment and not the brand box that opens one,
				// so it is an item of its own that is now complete. Resetting
				// hands the next item a full budget rather than letting a
				// stream of free boxes spend a fragment's.
				at = 0
			}
		}
		begun = moof == nil && (header.Name == "styp" || begun && (header.Name == "prft" || header.Name == "emsg"))
	}
}

// deliveredTimescale is the timescale this receiver delivers every CMAF-Ingest
// track's timestamps in, and it is what ingest.SourceTimescale reports for this
// transport (timescale.go).
//
// 90 kHz, and the argument for it is in this file's header: the stage holds one
// inbound timescale for a whole channel, a CMAF-Ingest input's tracks do not
// agree about theirs, so some track has to be converted whatever is decided —
// and converting into 90 kHz is the identity for a video track counted in
// 90 kHz (which is what ffmpeg's dash muxer produces) and exact for 48 kHz
// audio in 1024-sample frames.
const deliveredTimescale = timing.MPEG2TSTimescale

// rescaleTicks converts a tick count from one timescale into another and says
// whether it was exact.
//
// The exactness is returned rather than logged here because the caller knows
// which track and can say it once (cmafTrack.rescale).
//
// The whole quotient is scaled separately from the remainder rather than
// multiplying first, and that is not a micro-optimisation: a **wall-clock-based
// tfdt** is what a conforming contribution encoder for the inherited anchor
// produces (the position there is tfdt / d, so only a tfdt counted from the
// grid's own origin puts a channel at the live edge), and that is ~1.6e14 ticks
// at 90 kHz today. The one-line value × to form overflows an int64 at 48 kHz
// audio inside the next decade and at 240000 immediately. Splitting is exactly
// as exact: the remainder is below `from` by construction, so the residue test
// is the same test, and remainder × to stays below 2^32 × to.
//
// **What splitting does not bound is quotient × to** (#555), which grows with
// to/from: a value at maxIngestTicks from a 25 Hz track is 2^52 × 3600 ticks of
// 90 kHz, past an int64. A result that cannot be held is therefore returned as
// math.MaxInt64 and inexact rather than wrapped negative, and the caller's
// bound on the converted value (maxIngestTicks) refuses it.
func rescaleTicks(value, from, to int64) (int64, bool) {
	if from == to {
		return value, true
	}
	quotient, remainder := value/from, value%from
	if quotient > (math.MaxInt64-to)/to {
		return math.MaxInt64, false
	}
	scaled := remainder * to
	return quotient*to + scaled/from, scaled%from == 0
}

// wallclockPositions is how far from the clock its channel judges positions on
// (branch.judged) the first fragment of an inherited timeline may sit, counted
// in grid positions, on a channel whose packager's deadline backstop is
// backstop positions (CompositeOptions.DeadlineBackstop): the backstop itself,
// the window's positions as the channel was started (#2677; awaiting the
// user's decision), 30 at the defaults, 60 s. It was 10000 from the wall
// clock, 5.6 hours at d = 2 s, an order of magnitude inside a backstop of
// 100000. Zero, a session no channel built, bounds nothing.
//
// It is measured on the channel's clock and not the wall's because that is the
// clock the restart loop below runs on, and because a resumed
// hls-program-date-time channel's catch-up starts the window behind the
// origin's listed edge (D-2520-6), which is itself behind the wall: on the
// wall clock that first segment is past the window by the origin's latency,
// and on the held clock it is not.
//
// The failure it catches is a timeline that was never wall-clock: an encoder
// counting from zero is ~1.79e9 seconds away today, hundreds of millions of
// positions, so that shape is caught at any bound. The bound has to be *small
// enough to fire before the restart loop* and *large enough that nothing
// legitimate trips it*:
//
//   - Small enough: past the backstop the channel restarts every few seconds
//     with the restart loop as its only symptom (runbook A25). A feed k
//     positions behind leaves the packager about k less its deadline grace
//     overdue at once, so refusing past the backstop means the packager never
//     meets more than it resolves, and this refusal — named, counted, one
//     line — is what an operator meets instead.
//   - Large enough: a feed late by less than the window is one the inherited
//     anchor takes and counts late, and a resumed hls-pull channel's catch-up
//     fetches media up to the window behind the held clock from an origin that
//     still lists it (#2520); media further behind is past anything the
//     channel lists. A tenth of the backstop, the recommendation posted on
//     #2677, refused both.
//     A resumed encoder that was paused is checked against the *door's* clock
//     and not against its own last fragment, so a pause of any length is not
//     what this measures.
//
// It is a count of positions rather than a duration for the reason d reaches
// this door at all: the thing that breaks is `tfdt / d`, so the bound belongs
// in the units of that division and scales with the grid the operator chose.
func wallclockPositions(backstop int64) int64 {
	return backstop
}

// judgedAt is the instant a first fragment's distance is measured from: the
// clock the channel judges its positions on at arrival (branch.judged), or
// arrival itself on a track no channel's branch set up.
func (t *cmafTrack) judgedAt(arrival time.Time) time.Time {
	if t.judged == nil {
		return arrival
	}
	return t.judged(arrival)
}

// judged is the clock the channel judges its positions on at wall instant t,
// the one the packager's deadline backstop runs on, read through this input's
// views of the channel's clocks: t less the arrival clock's catch-up hold (an
// arrival-time catch-up; a view reads no socket queue's) and the frontier's
// lag (an hls-program-date-time channel's listings, and its catch-up,
// D-2520-6). The sink reads frontier.At(Arrivals.At(wall)) through a
// FrontierView, which also holds back for its pushed tracks, so this clock can
// run ahead of the sink's by that hold: the check is stricter than the sink's
// clock, never laxer. A CMAF-Ingest channel has no frontier and no
// catch-up, so there it is the wall clock.
func (b *branch) judged(t time.Time) time.Time {
	at := b.options.Arrivals.At(t)
	return at.Add(-b.options.Frontier.Lag(at))
}

// wallclock refuses a first fragment whose timeline is not this door's.
//
// The comparison is against the instant the POST arrived, which came off
// CompositeOptions.Clock (NFR-5) — the same clock the anchor would snap an
// arrival-time channel to, so a test scripts this refusal rather than waiting
// for a real one.
func (t *cmafTrack) wallclock(base int64, arrival time.Time) error {
	expected := arrival.Unix()*deliveredTimescale +
		int64(arrival.Nanosecond())*deliveredTimescale/int64(time.Second)
	delivered, _ := t.rescale(base)

	away := delivered - expected
	if away < 0 {
		away = -away
	}
	positions := wallclockPositions(t.backstop)
	if bound := positions * t.grid; positions > 0 && away > bound {
		return refuse(RefusedTfdtNotWallclock,
			"this channel numbers its segments tfdt/d against a grid that starts at the Unix "+
				"epoch, and the first fragment's tfdt is %d positions from this channel's clock "+
				"(bound %d): the encoder's timeline is not wall-clock, so the channel's live "+
				"edge would be at %s",
			away/t.grid, positions,
			time.Unix(delivered/deliveredTimescale, 0).UTC().Format(time.RFC3339))
	}
	return nil
}

// maxIngestTicks is the largest decode time this receiver accepts.
//
// 2^52 ticks, which is 1585 years at 90 kHz. A tfdt beyond it is refused rather
// than wrapped: api.MediaUnit.DTS is an int64, and a wrapped decode time would
// place a fragment before the epoch.
//
// It was 2^44 — 194 days at 90 kHz — on the argument that no live channel runs
// longer and that value × 90000 then stays inside an int64. The first half was
// true of a timeline that starts at zero and false of the one ING-14 needs: the
// inherited anchor numbers a fragment by tfdt / d against a grid whose origin is
// the Unix epoch, so an encoder that puts a channel at the live edge counts from
// that origin too and is at 2^47 ticks today — refused outright by the old
// bound. The second half is now rescaleTicks' own business, which divides before
// it multiplies and saturates a product it cannot hold, so this bound is about
// what a decode time can *mean* rather than about what an intermediate product
// can hold.
//
// It is a count of *delivered* ticks, 90 kHz, and it is applied to the tfdt
// after conversion (#555). Applied to the encoder's own number it held only for
// a timescale near 90000: from a 25 Hz track a tfdt inside 2^52 converts to
// 3600 times that, and the conversion wrapped an int64 negative.
//
// The bound is on the converted tfdt, not on every unit after it (#795). A
// fragment's later units can pass it by at most one fragment's span, at most
// fragmentSamples × (2^32 − 1) encoder ticks, and the metadata bound keeps the
// samples under a quarter million: under 4.1e18 delivered at an mdhd timescale
// of 25, which cannot wrap an int64. A negative PTS at tfdt 0 is legal (a
// signed trun version 1 composition offset), and the stage rebases it.
const maxIngestTicks = int64(1) << 52

// cmafTrack is one track's state across the POSTs that carry it: what its CMAF
// header said, and what the last fragment left behind.
//
// It lives for the life of the session and not for the life of a request,
// because §6.2 item 3's shape is one request per segment: the header arrives in
// its own POST and every fragment after it in another. A per-request state would
// refuse every fragment after the first under RefusedNoInit.
type cmafTrack struct {
	// id is the declared track this feeds.
	id api.TrackID

	// timescale is the mdhd timescale this track's header declared — the
	// encoder's own, before conversion. Zero means no header has arrived.
	timescale int64

	// trex is the track's defaults from the header's mvex, which a trun relies
	// on for any per-sample field it does not carry itself.
	trex *mp4.TrexBox

	// sets is the parameter-set epoch the header opened, and announced says it
	// has ridden out on a unit. api.MediaUnit's rule is that the sets ride on
	// the one unit that opens the epoch (media.go), and for this transport that
	// unit is the first sample of the first fragment after the header.
	sets      *api.ParamSets
	announced bool

	// hdr is the HDR SEI this track's samples carried, which a CMAF header
	// does not hold (hdrsei.go). What a unit announces is sets joined with
	// it, and sets alone is what a header is compared against.
	hdr hdrSEI

	// label is the group label of §6.3 item 12, empty when the header carried
	// none.
	label string

	// inexact records that a conversion into the delivered timescale left a
	// residue, so the warning is said once per track rather than per sample.
	inexact bool

	// grid is the channel's segment duration in the delivered timescale, or
	// zero when the channel stated none. Non-zero is a channel on the inherited
	// anchor, and it is what the two checks above are made against — see this
	// file's header and CompositeOptions.SegmentDuration.
	grid int64

	// backstop is CompositeOptions.DeadlineBackstop, which the wall-clock
	// bound is derived from (wallclockPositions), and judged the clock it is
	// measured on (branch.judged); nil measures on the arrival instant.
	backstop int64
	judged   func(time.Time) time.Time

	// ceiling is the longest this reader waits for a fragment, which the
	// sample bound is derived from (fragmentSamples): the CMAF-Ingest door's
	// sourceIdleTimeout, and zero for hls-pull, whose segments nothing caps.
	ceiling time.Duration

	// placed records that a fragment of this session has already been accepted,
	// so the wall-clock bound is checked on the first one and on the first
	// after a resume — a session is one bind, so the first fragment of a
	// session is both. Checking every fragment would refuse a stream whose
	// encoder drifts hours over a long run, which is not what the bound is
	// about.
	placed bool

	// video says this track's header declared a video codec, from
	// paramsets.KindOf rather than from a second reading of the codec list. The
	// sync-start rule is a video rule: an audio track opens no segment and has
	// no random-access points to lose.
	video bool

	// lastItem is when this track last had a complete item handed to it — a
	// CMAF header or a fragment — and zero until the first one. It is what the
	// door's idle bound is measured against (cmafSession.watchIdle), and it is
	// written under the session's writing lock like everything else here.
	lastItem time.Time

	// idled is the lastItem whose silence the door has already counted under
	// the idle bound, so one silence is counted once whichever of the door's
	// two clocks saw it first, and the next item re-arms the count.
	idled time.Time

	// editList says this track's header carried an edit list that displaces
	// its media (an elst entry with a positive media_time), and offsetRead
	// that the first fragment after that header has been read for the IDR
	// offset undisplacedOffset reports.
	editList, offsetRead bool

	// displacement is that edit list's media_time in delivered ticks, or zero:
	// how much earlier than its composition times the encoder says this
	// track's media presents. units applies it to audio on both anchors (#828)
	// and to video on the arrival anchor (#739).
	displacement int64

	// waiting is the end, in delivered ticks, of the position this track's
	// last fragment left open, and leftOpen says it left one: its last sample
	// ended short of that position's end, so the packager completes the
	// position only on this track's next unit (behind, #1266).
	waiting  int64
	leftOpen bool
}

// undisplacedOffset is the IDR composition offset the packager normalises away
// on this channel with nothing in the encoder's own header to say it should
// (#317), or zero.
//
// On the inherited anchor the packager writes every video position's offsets
// less its IDR's, so the IDR presents at d·N (internal/packager's normOf, the
// user decision of 2026-09-24). A writer that gives its IDR a positive offset
// and carries an elst of it on video means exactly that, and loses nothing.
// One that carries no elst meant its first picture that much later against its
// audio, and is now shown that much earlier. Only the encoder's header can tell
// the two apart, and the door is the one place that reads it.
//
// It reads the first fragment after a header and no other, because that is the
// encoder's stated shape; the caller says it once per track either way.
func (t *cmafTrack) undisplacedOffset(units []api.MediaUnit) time.Duration {
	if t.offsetRead || !t.video || t.grid == 0 || len(units) == 0 {
		return 0
	}
	t.offsetRead = true
	if first := units[0]; !t.editList && first.RandomAccess && first.PTS > first.DTS {
		return time.Duration((first.PTS - first.DTS) * int64(time.Second) / deliveredTimescale)
	}
	return 0
}

// behind is how far a fragment arrived after the end of the earliest position
// it completes, and the bound it is past, or zeros when it is within it (#346).
//
// On the inherited anchor a position is tfdt / d with no arrival residual, and
// the packager's deadline backstop closes position N at d·(N+1) plus
// timing.DeadlineGraceSegments·d on the wall clock. The packager completes a
// position on the sample whose stated end reaches the next one (#1266), so a
// fragment is in time when it arrives no more than that grace after the end of
// the position its first sample falls in — for a whole-segment fragment, its
// own end. One exception: when this track's last fragment left a position
// open, this fragment's first unit is what completes it, and that position's
// end is the earlier one to be in time for — unless the fragment starts past
// that end: the track was quiet, the backstop closed the open position in the
// gap, and the fragment is measured against its own (#1275). The arrival
// anchors absorb an encoder's delivery delay in the anchor; this one cannot,
// so an encoder running further behind than the grace loses the channel for
// as long as it runs. Behaviour is not changed for it — the user's decision on
// #346 is to name it.
func (t *cmafTrack) behind(units []api.MediaUnit, arrival time.Time) (lag, bound time.Duration) {
	if t.grid == 0 || len(units) == 0 {
		return 0, 0
	}
	ends := (units[0].DTS/t.grid + 1) * t.grid
	if t.leftOpen && units[0].DTS <= t.waiting {
		ends = min(ends, t.waiting)
	}
	last := units[len(units)-1]
	t.waiting = (last.DTS/t.grid + 1) * t.grid
	t.leftOpen = last.DTS+last.Duration < t.waiting

	now := arrival.Unix()*deliveredTimescale +
		int64(arrival.Nanosecond())*deliveredTimescale/int64(time.Second)
	ticks, limit := now-ends, timing.DeadlineGraceSegments*t.grid
	if ticks <= limit {
		return 0, 0
	}
	return time.Duration(ticks * int64(time.Second) / deliveredTimescale),
		time.Duration(limit * int64(time.Second) / deliveredTimescale)
}

// displacesMedia is how far a track's edit list moves its presentation, in the
// track's timescale: the media_time of its first entry whose media_time is
// positive, or zero. An empty edit, media_time -1, and an identity one,
// media_time 0, move nothing.
func displacesMedia(trak *mp4.TrakBox) int64 {
	if trak.Edts == nil {
		return 0
	}
	for _, elst := range trak.Edts.Elst {
		for _, entry := range elst.Entries {
			if entry.MediaTime > 0 {
				return entry.MediaTime
			}
		}
	}
	return 0
}

// readInitSegment is what a CMAF header tells this receiver about a track.
//
// It reads four things and refuses rather than guessing about any of them: the
// mdhd timescale (§6.3 item 4's number, and the one the conversion is from), the
// mvex defaults a trun leans on, the decoder configuration the parameter-set
// epoch is built from, and the labl of §6.3 item 12.
//
// No mp4ff type reaches pkg/api through it (NFR-10): what crosses out is an
// api.ParamSets of raw records, an int64 and two strings, which is the same rule
// internal/paramsets states for the parse half of the wrap.
func readInitSegment(init *mp4.InitSegment) (timescale int64, trex *mp4.TrexBox,
	sets *api.ParamSets, label string, err error) {

	if init.Moov == nil {
		return 0, nil, nil, "", refuse(RefusedFragmentMalformed, "a CMAF header carries no moov")
	}
	if len(init.Moov.Traks) != 1 {
		// §6.2 item 8 has one track per connection, and a header with two
		// tracks does not say which one this POST is for. Refused rather than
		// resolved by taking the first, which would silently package one track
		// as another.
		return 0, nil, nil, "", refuse(RefusedFragmentMalformed,
			"a CMAF header carries %d tracks and Interface 1 posts one track per connection",
			len(init.Moov.Traks))
	}
	// Every box on the way to the two things this reads is checked, including
	// tkhd — which is not there for symmetry. A trak with no tkhd panicked
	// this function on the trex lookup below, found by FuzzCMAFIngestFragment
	// in three and a half minutes on an input whose whole moov is the letter
	// "0" repeated with valid box headers around it. A malformed CMAF header
	// is the *ordinary* case on a door reachable from the internet (ING-12),
	// so every one of these is a named refusal and not a nil dereference.
	trak := init.Moov.Traks[0]
	if trak.Tkhd == nil || trak.Mdia == nil || trak.Mdia.Mdhd == nil || trak.Mdia.Minf == nil ||
		trak.Mdia.Minf.Stbl == nil || trak.Mdia.Minf.Stbl.Stsd == nil {
		return 0, nil, nil, "", refuse(RefusedFragmentMalformed,
			"a CMAF header's track is missing a box this receiver reads: "+
				"tkhd, mdia, mdhd, minf, stbl or stsd")
	}
	if declared := trak.Mdia.Mdhd.Timescale; declared == 0 {
		return 0, nil, nil, "", refuse(RefusedTimescaleUnusable,
			"a CMAF header declares an mdhd timescale of 0, so no decode time it carries has a unit")
	}
	timescale = int64(trak.Mdia.Mdhd.Timescale)

	if init.Moov.Mvex != nil {
		for _, candidate := range init.Moov.Mvex.Trexs {
			if candidate.TrackID == trak.Tkhd.TrackID {
				trex = candidate
				break
			}
		}
	}

	sets, err = paramSetsFromStsd(trak.Mdia.Minf.Stbl.Stsd)
	if err != nil {
		return 0, nil, nil, "", err
	}
	if err := describable(*sets); err != nil {
		return 0, nil, nil, "", err
	}
	return timescale, trex, sets, groupLabel(trak), nil
}

// describable asks the packager's own reader whether it can describe this epoch,
// and refuses the header at the door if it cannot (#178).
//
// **Why the door and not two packages later.** internal/paramsets is what turns
// an epoch into the things a manifest and an init segment need — a codec
// string, a coded size, a channel count — and it bounds what it will answer
// for: an AudioSpecificConfig outside the audio M1 packages is refused by name
// (boundedAACConfig), as is a coded size that does not fit its fields
// (boundedDimensions). Until this call existed, this receiver never asked. Such
// an epoch was accepted here, reached internal/channel, failed in
// describeTrack → InitSegment → describeAudio, and the sink's answer was
// s.unpackageable: **that track's units were dropped silently**, with no
// counter and no log at that site. The channel ran without its audio and
// nothing said why.
//
// Asking here changes nothing about the media — those units were never going to
// be packaged — and everything about the operator: one counter under a closed
// reason, one log line naming the reader's own objection, one 415, and the
// channel carrying on with its other tracks.
//
// It asks exactly what the packager asks and nothing more. The video half is
// the codec string and the dimensions; the audio half is the codec string,
// which is where the channel count and the sampling frequency are bounded. A
// check of this package's own invention would be a second opinion to keep equal
// with the first, which is the failure this call exists to remove.
func describable(sets api.ParamSets) error {
	if paramsets.KindOf(sets) == paramsets.KindAudio {
		if _, _, _, err := paramsets.AudioCodecString(sets); err != nil {
			return refuse(RefusedInitUnpackageable,
				"this packager cannot describe the CMAF header's audio: %v", err)
		}
		return nil
	}
	if _, err := paramsets.VideoCodecString(sets); err != nil {
		return refuse(RefusedInitUnpackageable,
			"this packager cannot describe the CMAF header's video: %v", err)
	}
	if _, _, err := paramsets.VideoDimensions(sets); err != nil {
		return refuse(RefusedInitUnpackageable,
			"this packager cannot describe the CMAF header's coded size: %v", err)
	}
	return nil
}

// paramSetsFromStsd builds the parameter-set epoch from a CMAF header's decoder
// configuration.
//
// The records are the ones internal/packager's mux half expects to read back —
// raw SPS/PPS/VPS NAL units for the two video codecs, the AudioSpecificConfig
// for AAC, and the whole encoded dac3 or dec3 box for the two Dolby codecs,
// which is the shape internal/demux/es already produces for each
// (internal/demux/es/avc.go, adts.go, ac3.go). Reading them off a CMAF header
// rather than out of the samples is the one asymmetry with the transport-stream
// path, and it is what §6.3 item 8 permits: "avc1/hvc1 MAY be used (parameter
// sets in the CMAF header)".
//
// A codec this build does not package is refused by name with 415, which is
// §5.3 item 5b's own code for it. A codec it *does* package whose decoder
// configuration carries no parameter set earns RefusedInitUnpackageable and the
// same 415: the four shapes below are a sequence header this build cannot turn
// into an init segment, which is that reason's fact and not this one's (#180).
func paramSetsFromStsd(stsd *mp4.StsdBox) (*api.ParamSets, error) {
	switch {
	case stsd.AvcX != nil && stsd.AvcX.AvcC != nil:
		records := append([][]byte{}, stsd.AvcX.AvcC.SPSnalus...)
		records = append(records, stsd.AvcX.AvcC.PPSnalus...)
		if len(stsd.AvcX.AvcC.SPSnalus) == 0 || len(stsd.AvcX.AvcC.PPSnalus) == 0 {
			// internal/paramsets.SplitAVC refuses the same shape one stage
			// later, and refusing it here names the CMAF header rather than
			// the packager.
			return nil, refuse(RefusedInitUnpackageable,
				"an avcC carries %d SPS and %d PPS records, and an avc track needs at least one of each",
				len(stsd.AvcX.AvcC.SPSnalus), len(stsd.AvcX.AvcC.PPSnalus))
		}
		return &api.ParamSets{Codec: api.CodecAVC, Records: records}, nil

	case stsd.HvcX != nil && stsd.HvcX.HvcC != nil:
		var records [][]byte
		for _, kind := range []hevc.NaluType{hevc.NALU_VPS, hevc.NALU_SPS, hevc.NALU_PPS} {
			records = append(records, stsd.HvcX.HvcC.GetNalusForType(kind)...)
		}
		if len(records) == 0 {
			return nil, refuse(RefusedInitUnpackageable, "an hvcC carries no parameter sets")
		}
		return &api.ParamSets{Codec: api.CodecHEVC, Records: records}, nil

	case stsd.Mp4a != nil:
		if stsd.Mp4a.Esds == nil || stsd.Mp4a.Esds.DecConfigDescriptor == nil ||
			stsd.Mp4a.Esds.DecConfigDescriptor.DecSpecificInfo == nil {
			return nil, refuse(RefusedInitUnpackageable,
				"an mp4a sample entry carries no AudioSpecificConfig")
		}
		config := stsd.Mp4a.Esds.DecConfigDescriptor.DecSpecificInfo.DecConfig
		if len(config) == 0 {
			return nil, refuse(RefusedInitUnpackageable,
				"an mp4a sample entry carries an empty AudioSpecificConfig")
		}
		return &api.ParamSets{Codec: api.CodecAAC, Records: [][]byte{bytes.Clone(config)}}, nil

	case stsd.AC3 != nil && stsd.AC3.Dac3 != nil:
		record, err := encodeIngestBox(stsd.AC3.Dac3)
		if err != nil {
			return nil, err
		}
		return &api.ParamSets{Codec: api.CodecAC3, Records: [][]byte{record}}, nil

	case stsd.EC3 != nil && stsd.EC3.Dec3 != nil:
		record, err := encodeIngestBox(stsd.EC3.Dec3)
		if err != nil {
			return nil, err
		}
		return &api.ParamSets{Codec: api.CodecEAC3, Records: [][]byte{record}}, nil
	}
	return nil, refuse(RefusedUnsupportedCodec,
		"a CMAF header's sample entry is for a codec this build does not package")
}

// encodeIngestBox serialises one box, which is the record shape the packager
// decodes back for the two Dolby codecs — the whole box rather than its payload,
// so the record says what it is (internal/demux/es/ac3.go's encodeBox).
func encodeIngestBox(box mp4.Box) ([]byte, error) {
	var out bytes.Buffer
	if err := box.Encode(&out); err != nil {
		return nil, refuse(RefusedFragmentMalformed, "re-encoding a %s record: %v", box.Type(), err)
	}
	return out.Bytes(), nil
}

// groupLabel is the track's label, per §6.3 item 12 and the NOTE under it.
//
// The clause is a SHOULD and its NOTE is specific about which of several labels
// is the name: "For localized names (e.g. labels in different languages)
// multiple 'labl' boxes need to be used as well as a single group label. In this
// case the group label will be set as the 'NAME' attribute in HLS, and the other
// labels will be included in a localization dictionary." So the group label is
// the one to report and the per-language ones are not.
//
// A header with exactly one labl and no group flag is read as that label, which
// is the single-language case the same clause admits ("Multiple 'labl' boxes MAY
// be present"). A header with several labls and no group label is a header this
// receiver cannot pick a name out of, and it reports none rather than picking
// the first — the caller says so once.
//
// It never renames anything. §6.3 item 12's own fallback is that "the receiving
// entity MAY derive a label from other available track metadata, or the output
// label field remains unset", and in this pipeline the track's name is a
// storage-key component declared by the operator (input.cue #Track.name): it
// appears in every segment URL and every store key, so a label off the wire
// cannot become it.
func groupLabel(trak *mp4.TrakBox) string {
	if trak.Udta == nil || len(trak.Udta.Labls) == 0 {
		return ""
	}
	for _, labl := range trak.Udta.Labls {
		if labl.IsGroupLabel() {
			return labl.Label
		}
	}
	if len(trak.Udta.Labls) == 1 {
		return trak.Udta.Labls[0].Label
	}
	return ""
}

// header applies one CMAF header to this track's state.
//
// A repeat of the same header is not an event: §6.2 item 6 has an ingest source
// retransmit the CMAF header after any error response, and §3's own definition
// of a CMAFstream says "because of retransmission of fragments and headers"
// such a stream "may not fully conform to a CMAF track file" and that "the
// receiving entity can filter out retransmitted fragments and headers". So an
// identical header is absorbed silently, and a header whose parameter sets
// differ opens a new epoch — which is ADR-0004's rule, reached here through the
// same comparison the transport-stream path makes on records.
//
// A header that changes the *timescale* is refused by name, because the samples
// already delivered were converted under the old one and re-deriving them would
// be re-timing this packager does not do (PKG-6).
func (t *cmafTrack) header(init *mp4.InitSegment) (opened bool, label string, err error) {
	timescale, trex, sets, labl, err := readInitSegment(init)
	if err != nil {
		return false, "", err
	}
	if t.timescale != 0 && timescale != t.timescale {
		return false, "", refuse(RefusedTimescaleChanged,
			"a second CMAF header declares an mdhd timescale of %d and this track has been counting in %d",
			timescale, t.timescale)
	}
	// The edit list moves every unit's times, so its media_time meets the bound
	// a tfdt meets (maxIngestTicks), on the delivered value for the same reason
	// (#555); a conversion that saturates is past it. Unbounded, a version 1
	// elst of 2^62 put every unit that far before the epoch (#955).
	mediaTime := displacesMedia(init.Moov.Traks[0])
	displacement, exact := rescaleTicks(mediaTime, timescale, deliveredTimescale)
	if displacement > maxIngestTicks {
		return false, "", refuse(RefusedFragmentMalformed,
			"a CMAF header's edit list declares a media_time of %d at timescale %d, past the %d "+
				"ticks of %d Hz this receiver counts to", mediaTime, timescale, maxIngestTicks,
			deliveredTimescale)
	}
	t.timescale, t.trex, t.label = timescale, trex, labl
	t.displacement, t.editList, t.offsetRead = displacement, mediaTime > 0, false
	t.inexact = t.inexact || !exact
	// The kind, from the codec identity the header declared, because the
	// sync-start rule below is a video rule (paramsets.KindOf is the one place
	// "AAC is audio" lives).
	t.video = sets != nil && paramsets.KindOf(*sets) == paramsets.KindVideo
	if t.sets != nil && sameParamSets(t.sets, sets) {
		return false, labl, nil
	}
	// The HDR SEI in force ends here when the new SPS is not HDR (#557); the
	// first sample after this header is observed after it, so its own SEI
	// still joins the epoch.
	t.hdr.renew(sets, t.sets)
	t.sets, t.announced = sets, false
	return true, labl, nil
}

// sameParamSets is the epoch comparison, and it is the same one
// internal/demux/es makes: two epochs are the same epoch when their codec
// matches and their records are equal as an *ordered* sequence of byte strings
// (api.ParamSets' own rule), so a header that re-sent the same sets in a
// different order would open a Configuration for nothing.
//
// It is one function for both producer doors rather than one each. A CMAF
// header and an Enhanced RTMP sequence header are the same event — a track
// re-declaring its parameter sets — and the rule that decides whether one of
// them opens a Configuration is ADR-0004's, not the transport's. Two copies of
// it could drift, and a copy that loosened on one door would open an epoch the
// other door would have absorbed.
//
// nil is a track that has no sets yet, so two of them are the same epoch and a
// declared one never matches an undeclared one.
func sameParamSets(a, b *api.ParamSets) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Codec == b.Codec && slices.EqualFunc(a.Records, b.Records, bytes.Equal)
}

// rescale converts one of this track's tick counts into the delivered
// timescale and records that a conversion left a residue, so the caller can say
// it once per track rather than once per sample.
func (t *cmafTrack) rescale(value int64) (int64, bool) {
	converted, exact := rescaleTicks(value, t.timescale, deliveredTimescale)
	if !exact {
		t.inexact = true
	}
	return converted, exact
}

// units is one fragment's samples as access units.
//
// The two facts this exists for:
//
//   - **The tfdt is the first unit's decode time, verbatim.** Not the first
//     sample's accumulated position, not a value derived from arrival, and not
//     rescaled when the track counts in 90 kHz — which is what ffmpeg's dash
//     muxer produces and therefore what the lane measures. mp4ff's
//     GetFullSamples accumulates from the tfdt's baseMediaDecodeTime and adds
//     each trun sample duration in turn, so the first sample's DecodeTime *is*
//     the tfdt and the rest are the trun's durations, which is exactly what
//     AD-6's anchor needs.
//   - **RandomAccess comes off the sample flags and nothing else.** A sample is
//     a random-access point when it is not marked non-sync, which is the
//     ISOBMFF meaning and is true of every AAC frame and of a video IDR.
//     mp4ff's own Sample.IsSync additionally demands sample_depends_on == 2,
//     which an encoder that leaves the dependency field unset does not set —
//     and a video track whose IDRs all read as non-sync is a channel that can
//     never start a segment (PKG-6's checkSegmentStart).
//
// ArrivalTS is arrival for every sample of this fragment, taken off
// CompositeOptions.Clock by the caller once the fragment is complete: on the
// CMAF-Ingest door when the read loop has its mdat, not when the POST carrying it
// began; on hls-pull once per fetched object, after the fetch (DS1). A receiver
// that knows when the bytes showed up has a better instant than the one the parse
// happens to reach, which is the case unitSession.produce's doc comment describes
// (seam.go).
//
// The parameter sets ride on the first unit of the first fragment after a
// header opened an epoch, and on no other unit (api.MediaUnit's rule).
func (t *cmafTrack) units(
	fragment *mp4.Fragment, arrival time.Time, out *[]api.MediaUnit,
) (int, error) {

	if t.timescale == 0 {
		return 0, refuse(RefusedNoInit,
			"a fragment arrived for a track whose CMAF header has not")
	}
	if fragment.Moof == nil || fragment.Moof.Traf == nil ||
		fragment.Moof.Traf.Tfdt == nil || fragment.Moof.Traf.Tfhd == nil {
		// tfhd for the same reason as tkhd above: mp4ff's GetFullSamples reads
		// traf.Tfhd without checking it, so a traf with a tfdt and no tfhd is
		// a nil dereference one call down.
		return 0, refuse(RefusedFragmentMalformed, "a fragment carries no tfdt or no tfhd")
	}
	// The bound is on the delivered value and not on the encoder's (#555): a
	// raw tfdt inside 2^52 of a 25 Hz track is 3600 times that in 90 kHz.
	base := int64(fragment.Moof.Traf.Tfdt.BaseMediaDecodeTime())
	if delivered, _ := rescaleTicks(base, t.timescale, deliveredTimescale); base < 0 ||
		delivered > maxIngestTicks {
		return 0, refuse(RefusedFragmentMalformed,
			"a fragment declares a baseMediaDecodeTime of %d at timescale %d, past the %d "+
				"ticks of %d Hz this receiver counts to",
			fragment.Moof.Traf.Tfdt.BaseMediaDecodeTime(), t.timescale, maxIngestTicks,
			deliveredTimescale)
	}

	// **The first fragment of a session, on a channel that inherits its
	// timeline: is this timeline wall-clock at all?**
	//
	// This is the one thing about an inherited timeline that nothing else in
	// the pipeline can refuse. tfdt / d is a position on a grid whose origin is
	// the Unix epoch, so an encoder counting from zero is *on* the grid — the
	// off-grid rule below is satisfied — and place's 60 s plausibility clamp is
	// deliberately off on this path, because on this anchor the encoder's
	// number is the answer rather than a claim to sanity-check. The channel's
	// live edge then sits in 1970 and the only symptom is the packager's
	// deadline backstop failing the stage and the channel restarting every few
	// seconds, over and over, with nothing naming the cause.
	//
	// Every track, not only video: on this anchor every track's tfdt *is* the
	// timeline. The off-grid rule below is video-only for an arithmetic reason
	// that does not apply here (an audio boundary can never be a multiple of
	// d), and nothing about wall-clock proximity is codec-specific.
	//
	// First fragment only. A bound applied to every fragment would refuse a
	// stream whose encoder clock has drifted hours over a long run, which is
	// drift and is #160's business; what this catches is a timeline that was
	// never wall-clock to begin with, and that is decided by the first fragment
	// the session sees.
	if t.grid > 0 && !t.placed {
		if err := t.wallclock(base, t.judgedAt(arrival)); err != nil {
			return 0, err
		}
	}

	// The boundary, on a video track of a channel that told this door its grid:
	// the position is tfdt / d and timing.InheritedSegment is the division the
	// anchor makes, so what is accepted here is exactly what the anchor can
	// place. Before GetFullSamples, because a fragment that cannot be placed is
	// not a fragment to allocate samples for.
	//
	// **Video only, and that is arithmetic rather than a policy choice.** An
	// audio fragment boundary cannot be a multiple of d at all: a 2 s segment
	// is 96000 ticks of 48 kHz and an AAC frame is 1024 samples, so a boundary
	// falls 93.75 frames in and every audio fragment an encoder produces sits
	// between two positions. TIME-4 is the same fact from the other side — an
	// audio segment starts at the first frame at or past the boundary, not on
	// it. The anchor is taken from a video track (ADR-0002), so video is where
	// the grid can be honoured and where refusing costs the channel nothing it
	// should have had.
	//
	// The boundary is judged once converted into delivered ticks, which
	// rescaleTicks floors (#795). So from a track counting above 90 kHz, a
	// boundary less than one delivered tick (11 µs) past N·d is on the grid and
	// is delivered exactly on N·d; one any amount before N·d is refused.
	if t.grid > 0 && t.video {
		boundary, _ := t.rescale(base)
		if _, err := timing.InheritedSegment(boundary, t.grid); err != nil {
			return 0, refuse(RefusedOffGrid,
				"a video fragment boundary is not on the channel's grid: %v", err)
		}
	}

	t.placed = true

	// Before GetFullSamples, which allocates a FullSample per declared sample
	// and whose result this turns into one api.MediaUnit each.
	declared := 0
	for _, trun := range fragment.Moof.Traf.Truns {
		declared += int(trun.SampleCount())
	}
	if bound := fragmentSamples(t.ceiling); declared > bound {
		return 0, refuse(RefusedTooManySamples,
			"a fragment declares %d samples and this door accepts %d",
			declared, bound)
	}

	samples, err := fragment.GetFullSamples(t.trex)
	if err != nil {
		return 0, refuse(RefusedFragmentMalformed, "reading a fragment's samples: %v", err)
	}
	if len(samples) == 0 {
		return 0, refuse(RefusedFragmentMalformed, "a fragment carries no samples")
	}
	// A segment can only start on a random-access point, and on a channel whose
	// grid this door knows nothing downstream is left to say so: the stage
	// estimates no IDR cadence on an inherited timeline, so PKG-6's two checks
	// see a zero cadence and return early. See this file's header.
	if t.grid > 0 && t.video &&
		mp4.DecodeSampleFlags(samples[0].Flags).SampleIsNonSync {
		return 0, refuse(RefusedNotSyncStart,
			"a video fragment at tfdt %d opens on a sample marked non-sync, so no segment can "+
				"start on it", base)
	}

	inexact := 0
	for i := range samples {
		decode, exact := t.rescale(int64(samples[i].DecodeTime))
		if !exact {
			inexact++
		}
		presentation, exact := t.rescale(samples[i].PresentationTime())
		if !exact {
			inexact++
		}
		// Rescaled as the next sample's decode time will be, so the two agree
		// to the tick (api.MediaUnit.Duration, #1266).
		end, _ := rescaleTicks(int64(samples[i].DecodeTime)+int64(samples[i].Dur), t.timescale, deliveredTimescale)
		duration := end - decode
		// **A video edit list, on the arrival anchor (#739).** An encoder that
		// reorders gives its IDR a composition offset and its video an elst
		// of the same: present the IDR at its decode time, which is where its
		// audio's composition times put it. The anchor snaps the IDR's PTS to
		// the grid and maps the audio by the same offset, so a PTS kept
		// verbatim showed the video the elst's span late. Both times move, as
		// the elst moves the whole media timeline, so the offsets stay the
		// encoder's. Not on the inherited anchor: there the tfdt is the
		// timeline, and the packager's normOf lands the IDR at d·N instead.
		//
		// **An audio edit list, on both anchors (#828).** An AAC encoder
		// starts with a priming frame and an elst that skips it: every sample
		// presents the elst's media_time earlier than its composition time,
		// one AAC frame (21.3 ms at 48 kHz). Nothing downstream normalises audio
		// the way normOf does video, so the door moves it on either anchor,
		// or the audio plays that frame late against the video.
		if !t.video || t.grid == 0 {
			decode, presentation = decode-t.displacement, presentation-t.displacement
		}
		unit := api.MediaUnit{
			TrackID:      t.id,
			Payload:      samples[i].Data,
			DTS:          decode,
			PTS:          presentation,
			ArrivalTS:    arrival,
			RandomAccess: !mp4.DecodeSampleFlags(samples[i].Flags).SampleIsNonSync,
			Duration:     duration,
		}
		// The HDR SEI rides in the samples and not in the header (hdrsei.go),
		// so it is read here: it joins the epoch the header opened before that
		// epoch is announced, and a change to it later announces a new one on
		// the unit that carried it, as the transport stream path does.
		changed := t.video && t.hdr.observe(t.sets.Codec, lengthPrefixedNALs(unit.Payload))
		if !t.announced && i == 0 || changed {
			// The one unit that opens the epoch.
			unit.ParamSets = t.hdr.epoch(t.sets)
			t.announced = true
		}
		*out = append(*out, unit)
	}
	return inexact, nil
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

// ingestUnitBuffer is how many access units a session holds before a POST's
// read blocks.
//
// It blocks rather than drops, which is the opposite of the datagram
// transports' policy and is right for this one: TCP has flow control, so a
// receiver that stops reading is a receiver that tells the encoder to slow down
// — and NFR-3 permits loss on the ingest edge only where the transport cannot
// be asked to wait. It is two of the largest fragments a door at the default
// sourceIdleTimeout takes (fragmentSamples, 1500 each) before back-pressure
// reaches the socket; a larger fragment, on a door raised past the default or
// on hls-pull, which shares it, only reaches the block sooner.
var ingestUnitBuffer = 2 * fragmentSamples(sourceIdleDefault)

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

// decodeItem is the decode path the CMAF-Ingest door and hls-pull share
// (ING-14, ADR-0015's "one box reader"): one item off the wire, a CMAF header
// or a fragment, against its track's state, out as the units the caller offers.
// A header returns no units.
//
// It is the door's session half lifted off the session, so a second caller
// meets the same refusals, the same grid and the same warnings. What it leaves
// to the caller is the order lock and the offer, whose dropped-units edge is
// the caller's own. named is the transport as the log lines name it ("a
// cmaf-ingest", "an hls-pull").
func decodeItem(b *branch, tracks map[api.TrackID]*cmafTrack, named string,
	track api.TrackID, item ingestItem, arrival time.Time) ([]api.MediaUnit, error) {

	state, declared := tracks[track]
	if !declared {
		// Unreachable through routeIngestPath, which resolves a track name
		// against this input's declared set before anything reaches here.
		return nil, refuse(RefusedPathUnknownTrack, "track %s is not this input's", track)
	}
	// The idle bound is re-armed here and not at the end, because an item the
	// door went on to refuse is still an encoder that is sending: what the
	// bound is about is silence, and a refused fragment is the opposite of it.
	state.lastItem = arrival

	if item.Init != nil {
		opened, label, err := state.header(item.Init)
		if err != nil {
			return nil, err
		}
		// **The channel's grid reaches the track here, and until #173 nothing
		// took it off CompositeOptions at all** — so every inherited-timeline
		// rule in this file read a zero and did nothing in production, while
		// their unit tests set the field by hand and passed.
		//
		// **d is in the delivered timescale and never in the track's own**
		// (#551). Every rule that reads it — the off-grid boundary, the
		// wall-clock bound, the deadline grace — reads it against a tfdt or a
		// DTS already converted into deliveredTimescale, so a grid in the
		// encoder's mdhd timescale agreed with them only when that timescale
		// was 90000: at 12800 it refused on-grid fragments, and at 1000 it took
		// one half a segment off the grid.
		//
		// gridTicks errors rather than rounding, and CompositeOptions.validate
		// has already refused such a channel at construction, so the error is
		// unreachable from a started channel — refused by name rather than
		// ignored, because an unreachable branch that silently accepted would
		// be a door enforcing a rounded grid.
		grid, err := b.options.gridTicks(deliveredTimescale)
		if err != nil {
			return nil, refuse(RefusedFragmentMalformed,
				"this channel's segment duration is not a whole number of the %d ticks this "+
					"door delivers in: %v", deliveredTimescale, err)
		}
		state.grid, state.backstop, state.judged = grid, b.options.DeadlineBackstop, b.judged
		if opened {
			b.log.Info(named+" track declared its format",
				"track", string(track), "timescale", state.timescale,
				"codec", string(state.sets.Codec), "grid", grid)
		}
		labelled(b, named, track, label)
		return nil, nil
	}

	var units []api.MediaUnit
	inexact, err := state.units(item.Fragment, arrival, &units)
	if err != nil {
		return nil, err
	}
	if inexact > 0 {
		b.once("cmaf-timescale-residue",
			named+" track's decode times do not convert exactly into the delivered "+
				"timescale, so they are rounded — the same residue an MPEG-2 transport stream "+
				"imposes on this pipeline",
			"track", string(track),
			"encoderTimescale", state.timescale,
			"deliveredTimescale", deliveredTimescale)
	}
	if offset := state.undisplacedOffset(units); offset > 0 {
		b.once("cmaf-undisplaced-offset-"+string(track),
			named+" video track's IDR presents after it decodes and its CMAF header carries "+
				"no edit list; this channel's anchor lands every IDR at its grid start, so the video "+
				"is presented that much earlier against the audio than the encoder stamped it — "+
				"enable the encoder's edit list (elst) to keep its A/V sync",
			"track", string(track),
			"offsetMs", offset.Milliseconds())
	}
	// Not on hls-pull: its positions are judged on the origin's own edge there
	// (Frontier, #1342), and its follower says a segment is late against the
	// deadline that clock gives it.
	if lag, bound := state.behind(units, arrival); lag > 0 && named != hlsPullNamed {
		b.once("cmaf-tfdt-behind",
			named+" fragment arrived further behind the wall clock than this channel's anchor "+
				"allows; its positions pass their deadline before its media arrives, so every audio "+
				"position is closed short and its frames refused and every video position is reported "+
				"missing — the encoder's clock or latency must be within the bound",
			"track", string(track),
			"lagMs", lag.Milliseconds(),
			"boundMs", bound.Milliseconds())
	}
	return units, nil
}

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

// labelled says once what a track's labl called it, and says once when that
// disagrees with the declared name.
//
// It is a warning with both names and never a rename. §6.3 item 12's own
// fallback is that a receiver "MAY derive a label from other available track
// metadata, or the output label field remains unset", and in this pipeline the
// declared track name is a storage-key component (input.cue #Track.name): it
// appears in every segment URL and every store key for the track, so a label
// off the wire cannot become it. An operator who sees this line knows their
// encoder and their document disagree, and which one the URLs follow.
func labelled(b *branch, named string, track api.TrackID, label string) {
	if label == "" {
		return
	}
	if label == string(track) {
		b.once("cmaf-labl-"+string(track), named+" track carries a labl",
			"track", string(track), "label", label)
		return
	}
	b.once("cmaf-labl-"+string(track),
		named+" track's labl disagrees with its declared name; the declared name is what "+
			"every segment URL and store key for this track uses, and the label is not applied",
		"track", string(track), "declared", string(track), "label", label)
}

// errIngestSessionClosed is the session going away under a POST still being
// read: the channel stopped, or the node is shutting down. It is not a refusal.
// The units it cost are counted on CMAFIngestEdge, by deliver and Close.
var errIngestSessionClosed = errors.New("ingest: the cmaf-ingest session is closed")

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
