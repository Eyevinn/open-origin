package dash

import (
	"maps"
	"slices"
	"time"

	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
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
//
// A channel whose periodPolicy is "interval" splits a Configuration's Period
// further, at each Interval that opened under that policy (intervalPeriods).
// The policy is read off the Interval's own api.IntervalOpened row, never off
// the configuration, so an Interval keeps the policy it opened under and an
// edit to it cannot re-split a Period a client already has.

// periodSpan is one Period: the shared projection plus the facts only an MPD
// needs.
type periodSpan struct {
	timing.ConfigSpan

	// interval is the Interval a periodPolicy "interval" Period begins at, or
	// zero for a Configuration's first Period. It names the Period: cfg-<C>
	// for the first, cfg-<C>-i<I> for each later one.
	interval api.IntervalID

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
	// earlier Configuration, or from the Period before it in its own
	// Configuration under periodPolicy "interval", rather than the grid
	// origin. It is the one fact
	// only the whole chain can state and the document cannot: the Periods kept
	// are a suffix of the chain, so once the oldest has left the window the
	// document's own first Period looks exactly like a channel's first one.
	// @minimumUpdatePeriod is shortened around a takeover, so reading it off
	// the document would stop shortening for the Configuration whose handover
	// it was the moment its predecessor was dropped.
	takeover bool

	// floored reports that this Period's own retention floor raises its run
	// (#723): the Period in force, and every Period from the oldest up to the
	// first one its floor leaves anything in (heldFrom). A floor spent on a
	// Period between two others could empty it, and #316's gate would then
	// take it out of the middle of timeline.mpd, which a dynamic MPD may not
	// do; its positions under the floor stay listed instead, the cost
	// internal/hls pays for the same reason.
	floored bool

	// held marks the oldest Period its own namespace still holds anything of
	// (heldFrom), computed once with floored: timeShiftBufferDepth measures from
	// it.
	held bool
}

// periods projects the document's Periods from the events, oldest first, ending
// on the Configuration in force at the view instant: timing.Listed, the one
// rule internal/output reads retention floors by too.
//
// The oldest Configuration in the log takes over at the grid origin rather than
// at its own first content, which is what every document in this tree said
// before a second Configuration existed, and why a single-Configuration channel
// renders byte-identically to how it did. It is the oldest in the *log* and not
// the oldest in the *document*: deriving it from the rendered set would move
// cfg-2's start from its handover to the origin on the update that drops cfg-1,
// an in-place mutation of a Period a client already has.
func periods(in api.ManifestInput, lock api.TimingLock, now time.Time) []periodSpan {
	listed := timing.Listed(in, lock, now)
	spans := make([]periodSpan, 0, len(listed))
	for _, span := range listed {
		first := periodSpan{ConfigSpan: span.ConfigSpan, start: span.Start, takeover: span.Takeover}
		spans = append(spans, first)
		spans = append(spans, intervalPeriods(in, first, now)...)
	}
	if len(spans) > len(listed) {
		spans = boundIntervals(in, spans)
	}
	if !in.Window.To.IsZero() {
		spans = programmePeriods(in, spans)
	}
	if len(spans) > 0 {
		held := heldFrom(in, spans)
		for i := range spans[:held+1] {
			spans[i].floored = true
		}
		spans[held].held = true
		return spans
	}
	// api.TimingLockAt already refused a projection with no Configuration at
	// all, so an empty list here means every row the chain saw was one it
	// could not describe. The Configuration in force still has to be
	// described, and describing it from the lock is exactly what this renderer
	// did before there were Periods — so the floor of this change is the
	// behaviour it replaces rather than a document with no Period in it, which
	// is one a player retries forever.
	return []periodSpan{{ConfigSpan: timing.ConfigSpan{
		ConfigID: lock.ConfigID,
		Grid:     in.Grid,
		Inits:    in.Inits,
		Bound:    timing.OpenBound,
		Current:  true,
	}}}
}

// intervalPeriods is the Periods a Configuration's later Intervals open under
// periodPolicy "interval", oldest first, each starting at the grid position its
// anchor snapped to. With tfdt = d·N that one position states @start,
// @startNumber and @presentationTimeOffset as it does for a Configuration's.
//
// Every rule reads the log alone, so the answer for an Interval never changes
// once it has opened:
//
//   - The Configuration's first Interval is its first Period, whatever its
//     policy, as timing.AnchoredAt reads it.
//   - An Interval whose (ConfigID, IntervalID) the log has already shown opens
//     nothing. Before #1076 an in-process resume opened its ConfigID again at
//     Interval 1, so a log written then holds an IntervalID twice. The first
//     row wins, as it does in timing.ConfigChain, and a Period id never repeats.
//   - An Interval whose anchor is the same map as the Interval before it opens
//     nothing (timing.SameMap). An in-process resume whose feed ran on through
//     the restart opens one (#1076), and its media continues the Period in
//     front of it on the timeline that Period already states.
//   - An Interval that starts at or before the Period in front of it opens
//     nothing. timing.FillBounds would otherwise drop that Period, which a
//     client may already have, for a new one at the same start.
func intervalPeriods(in api.ManifestInput, first periodSpan, now time.Time) []periodSpan {
	var (
		spans  []periodSpan
		seen   = map[api.IntervalID]bool{}
		before = first.start
		mapped api.TimingAnchor
	)
	for _, event := range in.Events {
		opened, ok := event.(api.IntervalOpened)
		if !ok || opened.ConfigID != first.ConfigID || opened.Opened.After(now) {
			continue
		}
		previous, later := mapped, len(seen) > 0
		mapped = opened.Anchor
		if !later || seen[opened.IntervalID] {
			seen[opened.IntervalID] = true
			continue
		}
		seen[opened.IntervalID] = true
		if timing.SameMap(previous, opened.Anchor, first.Grid.Timescale) {
			continue
		}
		start := timing.SegmentAt(first.Grid, opened.Anchor.At)
		if opened.PeriodPolicy != api.PeriodPerInterval || start <= before {
			continue
		}
		span := first
		span.Handover, span.start, span.takeover, span.interval = start, start, true, opened.IntervalID
		spans = append(spans, span)
		before = start
	}
	return spans
}

// programmePeriods is a programme's Periods (Window.To set): a Period with no
// position starting below To is not the programme's (the cut internal/output's
// programmeInits makes), and every Period starts no
// earlier than From's position, so the first one starts at From and the
// document rebases to it (availabilityStart). A start raised to From is not a
// takeover in this document. The filter is here and not in timing.Listed,
// which internal/output reads retention floors by (lead decision 2026-11-02).
//
// in.Inits is the programme's ladder, the renditions every Configuration
// overlapping [From, To) carries (decision, user 2026-11-02, #1503). The Period
// in force describes it already; a retired Period renders its own row's inits,
// so it is narrowed to the same tracks here.
func programmePeriods(in api.ManifestInput, spans []periodSpan) []periodSpan {
	spans = slices.DeleteFunc(spans, func(s periodSpan) bool {
		return s.start >= timing.PositionPast(s.Grid, in.Window.To)
	})
	for i, span := range spans {
		if from := timing.SegmentAt(span.Grid, in.Window.From); span.start < from {
			spans[i].start, spans[i].takeover = from, false
		}
		spans[i].Inits = maps.Clone(span.Inits)
		maps.DeleteFunc(spans[i].Inits, func(track api.TrackID, _ api.InitRef) bool {
			_, carried := in.Inits[track]
			return !carried
		})
	}
	return slices.DeleteFunc(spans, func(s periodSpan) bool { return len(s.Inits) == 0 })
}

// boundIntervals bounds every Period by the start of the one after it, by the
// rule timing.Listed bounds Configurations by, and drops each the window has
// wholly passed, as timing.Listed does: an Interval's Period is dropped once it
// has left the window, like a Configuration's.
func boundIntervals(in api.ManifestInput, spans []periodSpan) []periodSpan {
	spans = timing.FillBounds(spans,
		func(s periodSpan) int64 { return s.start },
		func(s periodSpan) api.GridConfig { return s.Grid },
		func(s periodSpan, bound int64) periodSpan { s.Bound = bound; return s })
	return slices.DeleteFunc(spans, func(s periodSpan) bool { return s.PassedBy(in.Window.From) })
}
