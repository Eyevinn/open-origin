package dash

import (
	"math"
	"slices"
	"time"

	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// A dynamic MPD's Periods accumulate. The update rules let a client see a Period
// appended, the last one extended, and one dropped once it has left the
// time-shift buffer — but never a Period replaced in place, because a client
// that is playing holds the Period covering its current media time and resolves
// every segment through that Period's own start.
//
// Rendering only the Configuration api.TimingLockAt landed on did exactly the
// forbidden thing at every reconfiguration: `<Period id="cfg-1" start="PT0S">`
// was deleted and `<Period id="cfg-2" start="PT0S">` put at the same start with
// availabilityStartTime unmoved. Measured under Chrome 141, dash.js froze at the
// boundary and never recovered on 3 of 3 runs — while fetching the new init and
// every one of the new Configuration's segments with a 200 and appending none of
// them, because the document had told it nothing had begun
// (23-manual-verification-players-phase-6.md). hls.js passed the same boundary 3
// of 3 on the same channel, which is what isolates this to the document rather
// than to the media. The outline carried it as a depth bug — "a window
// straddling a reconfiguration costs seekable depth rather than correctness",
// measured from the origin side where every advertised URL served 200. Every URL
// did serve; for a client already playing it is still a stop.
//
// So the document is a sequence of Periods, one per Configuration whose span
// reaches into the advertised window, and this file is the projection that
// derives them. Both renderers walk the same list: the $Number$ document
// expresses a Period's extent through @startNumber and the next Period's @start,
// the SegmentTimeline document through the S run it clips — and the two would
// otherwise be two chances to disagree about where a Configuration ends.

// openBound is the bound of the Period no later Configuration follows: the live
// one, which a dynamic MPD leaves open rather than closing at the view instant.
const openBound = int64(math.MaxInt64)

// periodSpan is one Configuration's place in the document: the run of grid
// positions its numbering owns, described against its own grid and its own
// inits.
type periodSpan struct {
	configID api.ConfigID
	grid     api.GridConfig
	inits    map[api.TrackID]api.InitRef

	// start is the grid position this Configuration's numbering takes over at.
	// Period@start, @startNumber and @presentationTimeOffset are all derived
	// from it and nothing else, which is what keeps the three consistent: the
	// client-visible arithmetic is start·d for the first, start for the second,
	// and start restated in the template's own timescale for the third.
	start int64

	// floor is the earliest position this Configuration can have produced — its
	// first Interval's anchor — and it is not the same as start. A Period may
	// begin before its first segment: the oldest Configuration in the log takes
	// its numbering over at the grid origin, decades before it produced
	// anything, and a SegmentTimeline says so by starting its run where the
	// content starts. Folding the two into one field is what a first attempt did
	// here, and it moved every listed run back to the epoch.
	floor int64

	// bound is the position the next Configuration takes over at, or openBound
	// when there is none. A Period is not closed at the view instant — the last
	// one runs to the live edge — so this is a handover and not an end.
	bound int64

	// current reports whether this is the Configuration api.TimingLockAt landed
	// on. It matters because every per-track fact in api.ManifestInput —
	// PackagedThrough, RetainedFrom, MeasuredPeak, MeasuredAverage — describes
	// that Configuration alone, so a Period for an earlier one must render from
	// the log rather than from evidence about somebody else.
	current bool
}

// bounded reports whether a later Configuration takes over from this one.
func (p periodSpan) bounded() bool { return p.bound != openBound }

// periods projects the document's Periods from the events, oldest first, ending
// on the Configuration in force at the view instant.
//
// Everything it needs is already in api.ManifestInput. Each ConfigurationOpened
// row carries its own Grid and its own Inits, and the origin queries the whole
// log rather than the window (an event opening the Configuration in force may
// predate the window), so a second Configuration's grid and inits are on hand
// without a field being added above this package. That is worth stating because
// the obvious reading — "TimingLockAt lands on one Configuration, so the input
// carries one" — is what made this look structural. The lock is a projection of
// the events, not a replacement for them.
//
// What is genuinely not on hand is the per-track evidence for an earlier
// Configuration: a watermark, a retention floor and a measured bitrate are all
// keyed by track for the Configuration the projection landed on. A closed Period
// needs none of the first two — its upper bound is the handover, which is
// stronger evidence than a watermark, and its lower bound is the window, which
// is the documented "nobody is claiming" fallback for a floor. The third it
// declines to use, because a peak measured on the ladder that is running now
// describes tracks the previous one may not even have had.
//
// Two rows may open one ConfigID: a channel restarting on a stream that matches
// the Configuration it left resumes it rather than minting a new one
// (internal/channel's nextConfigID), so the log holds one ConfigurationOpened
// per run and both name the same Configuration. The first row wins, because the
// handover is when the numbering took over and a resumption is not a handover.
func periods(in api.ManifestInput, lock api.TimingLock, now time.Time) []periodSpan {
	var spans []periodSpan
	seen := map[api.ConfigID]bool{}
	for _, event := range in.Events {
		opened, ok := event.(api.ConfigurationOpened)
		if !ok || opened.Opened.After(now) || opened.ConfigID > lock.ConfigID || seen[opened.ConfigID] {
			continue
		}
		seen[opened.ConfigID] = true
		span := periodSpan{
			configID: opened.ConfigID,
			grid:     opened.Grid,
			inits:    initsByTrack(opened.Inits),
			bound:    openBound,
			current:  opened.ConfigID == lock.ConfigID,
		}
		if span.current {
			// The Configuration in force is described by the input rather than
			// by the row that opened it, and the two are the same thing —
			// TimingLockAt copies the row's grid and inits into the lock, and
			// the origin copies those into api.ManifestInput. Reading the input
			// keeps the one thing that is *not* a copy: Inits is narrowed when a
			// route asks for a single track, and that narrowing is the whole of
			// the track selector (api.ManifestInput has no track field).
			span.grid, span.inits = in.Grid, in.Inits
		}
		if span.grid.Timescale <= 0 || span.grid.SegmentDuration <= 0 {
			// A row that states no grid states no arithmetic either. Every
			// Configuration of a channel shares an availability start, a
			// timescale and a d — changing d is a restart, and a restart mints
			// a Configuration under the new one — so the projection's own grid
			// is the right answer rather than a reason to refuse the document.
			span.grid = in.Grid
		}
		span.floor = handover(in, opened.ConfigID, span.grid, opened.Opened)
		span.start = span.floor
		spans = append(spans, span)
	}
	// The oldest Configuration in the log takes over at the grid origin rather
	// than at its own first content, and that is not a special case so much as
	// the general rule with nothing in front of it: there is no earlier
	// numbering for it to hand over from, so it owns the grid from the epoch —
	// which is what every document in this tree said before a second
	// Configuration existed, and why a single-Configuration channel renders
	// byte-identically to how it did.
	//
	// It is the oldest in the *log* and not the oldest in the *document*. A
	// Period's @start must not move between two updates of a dynamic MPD, and
	// deriving it from the rendered set would move cfg-2's start from its
	// handover to the origin on the update that drops cfg-1 — the same in-place
	// mutation this file exists to stop, one Period along.
	if len(spans) > 0 {
		spans[0].start = 0
		spans = inWindow(in, handovers(describable(spans)))
	}
	if len(spans) == 0 {
		// api.TimingLockAt already refused a projection with no Configuration at
		// all, so an empty list here means every row the loop saw was one it
		// could not describe. The Configuration in force still has to be
		// described, and describing it from the lock is exactly what this
		// renderer did before there were Periods — so the floor of this change
		// is the behaviour it replaces rather than a document with no Period in
		// it, which is one a player retries forever.
		return []periodSpan{{
			configID: lock.ConfigID,
			grid:     in.Grid,
			inits:    in.Inits,
			bound:    openBound,
			current:  true,
		}}
	}
	return spans
}

// describable drops a closed Period whose Configuration left no inits behind.
// An AdaptationSet is what a Period is made of, so a Period with no track to
// describe is not a shorter document but an invalid one — and the row that has
// no inits is the row a renderer could not have rendered anyway.
func describable(spans []periodSpan) []periodSpan {
	kept := make([]periodSpan, 0, len(spans))
	for _, span := range spans {
		if !span.current && len(span.inits) == 0 {
			continue
		}
		kept = append(kept, span)
	}
	return kept
}

// handovers fills in each Period's bound from the next Period's start, walking
// backwards so that the Periods it keeps have strictly increasing starts and
// each bound is the start of the one that actually follows it in the document.
//
// A Configuration can own nothing because ADR-0002 snaps an anchor *down* to a
// grid boundary: the Interval that opens a reconfiguration may land in the same
// cell the Configuration before it wrote its short trailing segment into, or in
// an earlier one. Where the two overlap the later Configuration wins — its
// segments are the ones a client fetching that instant should get — so the
// earlier Period is truncated, and truncated to nothing it is not a Period.
//
// Backwards rather than forwards because dropping one is what makes the two
// directions differ: a forward walk would leave the Period before a dropped one
// bounded at a start that is no longer in the document, and with the extent
// carried by the successor's @start that is a Period claiming its neighbour's
// positions.
func handovers(spans []periodSpan) []periodSpan {
	kept := make([]periodSpan, 0, len(spans))
	next := openBound
	for i := len(spans) - 1; i >= 0; i-- {
		span := spans[i]
		if next != openBound && span.start >= next {
			continue
		}
		span.bound = next
		next = span.start
		kept = append(kept, span)
	}
	slices.Reverse(kept)
	return kept
}

// inWindow drops the Periods that have left the advertised window, which is what
// keeps the document bounded: a Period leaves when the position it hands over at
// is no longer in the window, because every position it owns is below that one.
//
// The live Period is never dropped, and not by a special case: it is the one
// Period with no handover above it, so there is no position for the window to
// have passed. A channel with nothing listed still has to serve a manifest a
// client reloads.
func inWindow(in api.ManifestInput, spans []periodSpan) []periodSpan {
	if in.Window.From.IsZero() {
		return spans
	}
	kept := make([]periodSpan, 0, len(spans))
	for _, span := range spans {
		if span.bounded() && span.bound <= timelineSegmentAt(span.grid, in.Window.From) {
			continue
		}
		kept = append(kept, span)
	}
	return kept
}

// handover is the grid position a Configuration's numbering takes over at: the
// position its earliest Interval anchored to.
//
// It reads the events rather than the lock for the reason internal/hls reads the
// same fact that way — a re-anchored Configuration's earliest Interval may be
// well before the one open now, and its segments are still in the window.
//
// A Configuration with no Interval falls back to the instant it was opened at,
// and that fallback is not reachable in this tree: internal/output's writer
// appends ConfigurationOpened and the Interval's own row in one call, so a
// Configuration is never on the log without an anchor. It is here because the
// arithmetic below needs an instant, and because a view service replaying rows
// from an external adapter is not this writer. If it ever fires it is the later
// of the two answers by at most one position — ADR-0002 snaps an anchor down —
// so it is a Period claiming to start after its own first segment rather than
// before it, which is the direction that omits rather than the direction that
// lies.
func handover(in api.ManifestInput, configID api.ConfigID, grid api.GridConfig, opened time.Time) int64 {
	at := opened
	for _, event := range in.Events {
		interval, ok := event.(api.IntervalOpened)
		if !ok || interval.ConfigID != configID {
			continue
		}
		at = interval.Anchor.At
		break
	}
	if position := timelineSegmentAt(grid, at); position > 0 {
		return position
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
