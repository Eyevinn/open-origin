package hls

import (
	"math"
	"slices"
	"time"

	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// A media playlist is a sliding window over *time*, not over a Configuration.
//
// Clipping it to the Configuration in force is what this file replaces, and the
// argument for clipping was half right, which is why it survived two phases.
// The right half: a Configuration that has produced nothing advertises nothing,
// and empty is honest. That is the produced-through watermark working exactly as
// designed — advertising positions that do not exist is the defect the watermark
// was built to close, and every measurement taken from the origin agreed, because
// from the origin the question is "does this URL serve" and the answer was always
// yes (17-manual-verification-players-phase-4.md's "5 segments, all 200").
//
// The wrong half is the shape. A brand-new Configuration has produced nothing
// yet, so for a moment the playlist renders as a valid, live, *empty* one —
// EXT-X-MAP and no segments — and hls.js escalates an empty level to
// networkError/levelEmptyError with fatal=true on a rendition with no alternate.
// Measured under Chrome 141 at 1 of 2 reconfiguration boundaries before the DASH
// Period fix and 1 of 3 after it, the difference being how long the encoder took
// to deliver its first post-reconfiguration segment
// (24-manual-verification-dash-periods.md). A client that is playing is not
// asking whether a URL serves; it is asking whether the document still describes
// where it is. Clipping throws away the tail of the previous Configuration that
// is still inside the window — the same bytes internal/dash now keeps in the
// older Period, and the same bytes the origin happily serves.
//
// HLS has the tag for it. EXT-X-MAP applies to the segments that follow it until
// the next one, so two Configurations in one document is what that tag is for;
// EXT-X-DISCONTINUITY says the media-time bookkeeping resets at the boundary; and
// EXT-X-DISCONTINUITY-SEQUENCE keeps a client's discontinuity count stable as the
// window slides past one.
//
// The projection below is internal/dash's periodSpan restated, deliberately: a
// reader comparing the two protocols should find one rule, not two. One span per
// Configuration whose handover is still in the window, the later Configuration
// winning wherever two overlap, and a span leaving the document when the position
// it hands over at leaves the window. It is restated rather than shared because
// the two renderer packages are not coupled (see this package's charter) — but
// the *rule* is one rule, and where the two documents differ they differ for a
// reason a reader can check:
//
//   - A Period is an element with a stable @start, so internal/dash keeps one
//     even when it owns no positions. A playlist has no such element: a
//     Configuration that lists nothing is simply not in the document.
//   - A Period carries no @startNumber here beyond its own handover, and an MPD
//     may leave a hole in an S run. A media playlist may not: EXT-X-MEDIA-SEQUENCE
//     numbers the first segment and every later one is the previous plus one, so
//     the listed positions have to be one contiguous run for a media sequence
//     number to go on meaning a grid position (PKG-6). Everything below that
//     shortens the document does so at one end or the other, never in the middle.

// openBound is the bound of the Configuration no later one follows: the live
// one, which a playlist leaves open rather than closing at the view instant.
const openBound = int64(math.MaxInt64)

// configSpan is one Configuration's place in the playlist: the run of grid
// positions its numbering owns, described against its own grid and its own
// inits.
type configSpan struct {
	configID api.ConfigID
	grid     api.GridConfig
	inits    map[api.TrackID]api.InitRef

	// handover is the grid position this Configuration's numbering takes over
	// at — its earliest Interval's anchor — and it is both where its content
	// starts and where the Configuration before it stops.
	//
	// internal/dash needs two numbers here and this file needs one. There a
	// Period@start must be stable across every update of the document, so the
	// oldest Configuration in the log starts at the grid origin decades before
	// its first segment and states its content separately. A playlist has no
	// attribute that carries a start: it enumerates, so where the numbering
	// began and where the content begins are the same question.
	handover int64

	// bound is the position the next Configuration takes over at, or openBound
	// when there is none. It is a handover and not an end: the live
	// Configuration runs to the live edge.
	bound int64

	// current reports whether this is the Configuration api.TimingLockAt landed
	// on. It matters because every per-track fact in api.ManifestInput —
	// PackagedThrough, RetainedFrom, MeasuredPeak — describes that Configuration
	// alone, so a span for an earlier one must render from the log rather than
	// from evidence about somebody else.
	current bool
}

// bounded reports whether a later Configuration takes over from this one.
func (c configSpan) bounded() bool { return c.bound != openBound }

// configurations projects the chain of Configurations from the events, oldest
// first, ending on the one in force at the view instant. Every span's bound is
// filled in and nothing has been dropped for the window yet: the chain is what
// the discontinuity count is taken over, and a boundary a client already passed
// still counts after the Configuration it belonged to has left the document.
//
// Everything it needs is already in api.ManifestInput. Each ConfigurationOpened
// row carries its own Grid and its own Inits, and internal/output queries the
// whole log rather than the window — an event opening the Configuration in force
// may predate the window — so a second Configuration's grid and inits are on
// hand without a field being added above this package. api.ManifestInput's
// per-track evidence is not: a watermark, a retention floor and a measured
// bitrate are all keyed by track for the Configuration the projection landed on,
// which is why the run of a Configuration that has ended is bounded by its
// handover instead (see mediaRuns).
//
// Two rows may open one ConfigID: a channel restarting on a stream that matches
// the Configuration it left resumes it rather than minting a new one
// (internal/channel's nextConfigID), so the log holds one ConfigurationOpened per
// run and both name the same Configuration. The first row wins, because the
// handover is when the numbering took over and a resumption is not a handover.
func configurations(in api.ManifestInput, lock api.TimingLock, now time.Time) []configSpan {
	var spans []configSpan
	seen := map[api.ConfigID]bool{}
	for _, event := range in.Events {
		opened, ok := event.(api.ConfigurationOpened)
		if !ok || opened.Opened.After(now) || opened.ConfigID > lock.ConfigID || seen[opened.ConfigID] {
			continue
		}
		seen[opened.ConfigID] = true
		span := configSpan{
			configID: opened.ConfigID,
			grid:     opened.Grid,
			inits:    initsByTrack(opened.Inits),
			bound:    openBound,
			current:  opened.ConfigID == lock.ConfigID,
		}
		if span.current {
			// The Configuration in force is described by the input rather than
			// by the row that opened it, and the two are the same thing —
			// api.TimingLockAt copies the row's grid and inits into the lock and
			// internal/output copies those into api.ManifestInput. Reading the
			// input keeps the one thing that is *not* a copy: Inits is narrowed
			// to a single track by the route, and that narrowing is the whole of
			// the track selector.
			span.grid, span.inits = in.Grid, in.Inits
		}
		if span.grid.Timescale <= 0 || span.grid.SegmentDuration <= 0 {
			// A row that states no grid states no arithmetic either. Every
			// Configuration of a channel shares an availability start, a
			// timescale and a d — changing d is a restart, and a restart mints a
			// Configuration under the new one — so the projection's own grid is
			// the right answer rather than a reason to refuse the document.
			span.grid = in.Grid
		}
		span.handover = handoverOf(in, opened.ConfigID, span.grid, opened.Opened)
		spans = append(spans, span)
	}
	if len(spans) == 0 {
		// api.TimingLockAt already refused a projection with no Configuration at
		// all, so an empty list here means every row the loop saw was one it
		// could not describe. The Configuration in force still has to be
		// described, and describing it from the lock is exactly what this
		// renderer did before there were spans — so the floor of this change is
		// the behaviour it replaces rather than a playlist with no Configuration
		// in it, which is one a player retries forever.
		return []configSpan{{
			configID: lock.ConfigID,
			grid:     in.Grid,
			inits:    in.Inits,
			handover: anchoredAt(in, lock.ConfigID, in.Grid),
			bound:    openBound,
			current:  true,
		}}
	}
	return handovers(spans)
}

// handovers fills in each span's bound from the next one's handover, walking
// backwards so that the spans it keeps have strictly increasing handovers and
// each bound is the handover of the one that actually follows it.
//
// A Configuration can own nothing because ADR-0002 snaps an anchor *down* to a
// grid boundary: the Interval that opens a reconfiguration may land in the same
// cell the Configuration before it wrote its short trailing segment into, or in
// an earlier one. Where the two overlap the later Configuration wins — its
// segments are the ones a client fetching that instant should get — so the
// earlier one is truncated, and truncated to nothing it lists nothing.
//
// Backwards rather than forwards because dropping one is what makes the two
// directions differ: a forward walk would leave the span before a dropped one
// bounded at a handover that is no longer in the chain, and that is a
// Configuration claiming its neighbour's positions under its own configID —
// which is a URL that 404s rather than a document that is merely short.
func handovers(spans []configSpan) []configSpan {
	kept := make([]configSpan, 0, len(spans))
	next := openBound
	for i := len(spans) - 1; i >= 0; i-- {
		span := spans[i]
		if next != openBound && span.handover >= next {
			continue
		}
		span.bound = next
		next = span.handover
		kept = append(kept, span)
	}
	slices.Reverse(kept)
	return kept
}

// listable is the suffix of the chain a playlist for one track may carry: as far
// back as every Configuration in it carries that track, and no further.
//
// A track set is not stable across a reconfiguration. A Configuration that never
// carried this rendition has no init to name and no bytes to point at, so its
// positions belong to nobody in this document — and every Configuration older
// than it goes with it, because the alternative is a hole in the middle of the
// playlist, and a hole is the one thing the media sequence numbering cannot
// express (see this file's opening comment). Dropping a prefix moves the first
// position the document lists and nothing else.
//
// It is not reachable from the multivariant playlist in this tree — the ladder is
// the Configuration in force, so a client only asks for a track that one carries
// — and where it is reachable it costs a joining client depth rather than
// correctness.
//
// Leaving the window is deliberately not a rule here, where internal/dash states
// it as one. A Configuration whose handover has left the window lists nothing,
// and mediaRuns drops a Configuration that lists nothing; an MPD cannot do the
// same, because a Period is an element with a @start that must not appear and
// disappear. One rule, two documents, and the difference is which of them has to
// keep an empty container.
func listable(chain []configSpan, track api.TrackID) []configSpan {
	first := 0
	for i, span := range chain {
		if _, carried := span.inits[track]; !carried {
			first = i + 1
		}
	}
	if first >= len(chain) {
		// The Configuration in force carries the track by construction —
		// soleTrack refused the request otherwise — so this is unreachable while
		// the chain ends on it. If a caller ever hands this renderer a chain that
		// does not, the honest answer is the live one alone rather than no
		// document at all.
		return chain[len(chain)-1:]
	}
	return chain[first:]
}

// handoverOf is the grid position a Configuration's numbering takes over at: the
// position its earliest Interval anchored to.
//
// It reads the events rather than the lock, because the lock carries the
// Interval open *now* and a Configuration that has re-anchored has an earlier
// one whose segments are still in the window. Events arrive in ascending order,
// so the first match is the earliest.
//
// A Configuration with no Interval falls back to the instant it was opened at,
// and that fallback is not reachable in this tree: internal/output's writer
// appends ConfigurationOpened and the Interval's own row in one call, so a
// Configuration is never on the log without an anchor. It is here because the
// arithmetic needs an instant, and because a view service replaying rows from an
// external adapter is not this writer. If it ever fires it is the later of the
// two answers by at most one position — ADR-0002 snaps an anchor down — so it is
// a Configuration claiming to start after its own first segment rather than
// before it, which is the direction that omits rather than the direction that
// lies.
func handoverOf(in api.ManifestInput, configID api.ConfigID, grid api.GridConfig, opened time.Time) int64 {
	at := opened
	for _, event := range in.Events {
		interval, ok := event.(api.IntervalOpened)
		if !ok || interval.ConfigID != configID {
			continue
		}
		at = interval.Anchor.At
		break
	}
	if position := segmentAt(grid, at); position > 0 {
		return position
	}
	return 0
}

// anchoredAt is handoverOf for a Configuration with no ConfigurationOpened row
// to read a grid or an opening instant from — the projection's own fallback.
func anchoredAt(in api.ManifestInput, configID api.ConfigID, grid api.GridConfig) int64 {
	for _, event := range in.Events {
		interval, ok := event.(api.IntervalOpened)
		if !ok || interval.ConfigID != configID {
			continue
		}
		if position := segmentAt(grid, interval.Anchor.At); position > 0 {
			return position
		}
		return 0
	}
	return 0
}

// initsByTrack indexes a Configuration's inits the way a renderer addresses
// them.
func initsByTrack(inits []api.InitRef) map[api.TrackID]api.InitRef {
	byTrack := make(map[api.TrackID]api.InitRef, len(inits))
	for _, ref := range inits {
		byTrack[ref.Track] = ref
	}
	return byTrack
}
