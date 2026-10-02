package dash

import (
	"time"

	"github.com/Eyevinn/fluxpackr/internal/timing"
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
// than to the media.
//
// So the document is a sequence of Periods, one per Configuration whose span
// reaches into the advertised window. The chain itself — which Configuration
// owns which run of grid positions — is timing.ConfigChain, shared with
// internal/hls; this file is the Period policy on top of it: a Period@start
// that must never move between updates, a Period kept only while it has an
// AdaptationSet to carry, and a Period dropped once the window has passed its
// handover.

// periodSpan is one Configuration's Period: the shared projection plus the one
// fact only an MPD needs.
type periodSpan struct {
	timing.ConfigSpan

	// start is the grid position Period@start, @startNumber and
	// @presentationTimeOffset are all derived from, and nothing else — which is
	// what keeps the three consistent. It is not the same as Handover: a Period
	// may begin before its first segment. The oldest Configuration in the log
	// takes its numbering over at the grid origin, decades before it produced
	// anything, and where its content starts is Handover's answer. Folding the
	// two into one field is what a first attempt did here, and it moved every
	// listed run back to the epoch.
	start int64

	// takeover reports whether this Period's start is a handover *from* an
	// earlier Configuration rather than the grid origin. It is the one fact
	// only the whole chain can state and the document cannot: the Periods kept
	// are a suffix of the chain, so once the oldest has left the window the
	// document's own first Period looks exactly like a channel's first one.
	// @minimumUpdatePeriod is shortened around a takeover, so reading it off
	// the document would stop shortening for the Configuration whose handover
	// it was the moment its predecessor was dropped.
	takeover bool
}

// periods projects the document's Periods from the events, oldest first, ending
// on the Configuration in force at the view instant.
//
// The oldest Configuration in the log takes over at the grid origin rather than
// at its own first content: there is no earlier numbering for it to hand over
// from, so it owns the grid from the epoch — which is what every document in
// this tree said before a second Configuration existed, and why a
// single-Configuration channel renders byte-identically to how it did.
//
// It is the oldest in the *log* and not the oldest in the *document*. A
// Period's @start must not move between two updates of a dynamic MPD, and
// deriving it from the rendered set would move cfg-2's start from its handover
// to the origin on the update that drops cfg-1 — the same in-place mutation
// this file exists to stop, one Period along.
func periods(in api.ManifestInput, lock api.TimingLock, now time.Time) []periodSpan {
	chain := timing.ConfigChain(in, lock, now)
	spans := make([]periodSpan, 0, len(chain))
	for i, span := range chain {
		spans = append(spans, periodSpan{
			ConfigSpan: span, start: span.Handover, takeover: i > 0,
		})
	}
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
		return []periodSpan{{ConfigSpan: timing.ConfigSpan{
			ConfigID: lock.ConfigID,
			Grid:     in.Grid,
			Inits:    in.Inits,
			Bound:    timing.OpenBound,
			Current:  true,
		}}}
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
		if !span.Current && len(span.Inits) == 0 {
			continue
		}
		kept = append(kept, span)
	}
	return kept
}

// handovers is timing.FillBounds over start rather than Handover, because the
// extent of a Period is carried by its successor's @start: the Periods kept
// have strictly increasing starts, and each bound is the start of the one that
// actually follows it in the document. The walk is backwards for the shared
// function's reason — a forward walk would leave the Period before a dropped
// one bounded at a start no longer in the document.
func handovers(spans []periodSpan) []periodSpan {
	return timing.FillBounds(spans,
		func(s periodSpan) int64 { return s.start },
		func(s periodSpan) api.GridConfig { return s.Grid },
		func(s periodSpan, bound int64) periodSpan { s.Bound = bound; return s })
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
		if span.Bounded() && span.Bound <= timing.SegmentAt(span.Grid, in.Window.From) {
			continue
		}
		kept = append(kept, span)
	}
	return kept
}
