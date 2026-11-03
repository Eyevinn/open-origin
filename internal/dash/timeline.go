package dash

import (
	"fmt"
	"time"

	"github.com/Eyevinn/dash-mpd/mpd"

	"github.com/Eyevinn/fluxpackr/internal/iframe"
	"github.com/Eyevinn/fluxpackr/internal/timing"
	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// The SegmentTimeline mode describes the same packaging renderNumber does — the
// same Period per Configuration, the same handover arithmetic, the same
// AdaptationSet grouping — addressed differently at the Representation level:
// enumerated S elements instead of a $Number$ template's implicit arithmetic.
// Both documents are always served, at distinct URLs, so a conformance run diffs
// both from one channel.
//
// The reason to enumerate at all is the missing span. $Number$ needs nothing for
// one — a segment nobody wrote is simply absent, and the client 404s and falls
// back (ADR-0012) — but a tool or a player that does not trust arithmetic reads
// SegmentTimeline, and this package's own charter states the DASH mechanism for
// a gap plainly: omit it from the S run. No gap attribute exists on S; the
// timeline just restarts with an explicit @t and @n on the segment after the
// break, which is what makes the missing span visible at all.
//
// Segment *numbers* are shared across every Representation (PKG-6) — the same
// integer names the same wall-clock instant in every rendition — so the window
// this file walks is computed once, in the Configuration's own grid, and only
// converted into a Representation's media timescale at the last step, the same
// division of labour renderNumber's segmentTemplate already has.

// ProtocolTimeline is the SegmentTimeline registry key.
const ProtocolTimeline api.Protocol = "dash-timeline"

func init() {
	api.RegisterRenderer(ProtocolTimeline, renderTimeline)
}

// renderTimeline renders the SegmentTimeline mode.
func renderTimeline(in api.ManifestInput) ([]byte, string, error) {
	now := time.UnixMilli(in.NowMS).UTC()

	lock, err := api.TimingLockAt(in.Events, now)
	if err != nil {
		return nil, "", fmt.Errorf("dash: projecting the timeline at %s: %w", now.Format(time.RFC3339), err)
	}
	if in.Grid.Timescale <= 0 || in.Grid.SegmentDuration <= 0 {
		return nil, "", fmt.Errorf("dash: configuration %d has no grid to render against", lock.ConfigID)
	}

	spans := periods(in, lock, now)
	document := newDocument(in, fmt.Sprintf("cfg-%d-timeline", documentConfig(lock, in, spans)), now, spans)
	coverThePresentationDelay(document, timing.SegmentDuration(spans[0].Grid))
	refreshTwiceASegment(document, timing.SegmentDuration(in.Grid))
	document.Periods, err = listedPeriods(in, lock, spans, now)
	if err != nil {
		return nil, "", err
	}
	if closed(in, spans, now) {
		static(document, in, spans, now, true)
	}

	body, err := document.WriteToString("  ", true)
	if err != nil {
		return nil, "", fmt.Errorf("dash: encoding the timeline MPD for configuration %d: %w", lock.ConfigID, err)
	}
	return []byte(body), contentType, nil
}

// coverThePresentationDelay raises @timeShiftBufferDepth to
// @suggestedPresentationDelay when it is shorter, which happens for the first
// 2·d of a channel's life (and after a restart that mints), while the handover
// clamp still holds it at one segment.
//
// A document whose suggested presentation point lies outside its own time-shift
// buffer contradicts itself: a segment stays available for @timeShiftBufferDepth
// after it ends, so a depth shorter than the delay no longer promises the segment
// the delay tells a client to present. dash.js resolves the contradiction by
// taking the shorter one as its live delay, once, at load (min(SPD, TSBD) in
// PlaybackController.computeAndSetLiveDelay), and never revisits it. A player
// loaded in that window therefore sits d behind the wall clock, which on a
// SegmentTimeline that lists a segment only once it is complete is no lead at
// all: its picture stops for 2.5–4 s until a DVR-window clamp seeks it forward,
// and it goes on rebuffering at every segment boundary (#350).
//
// Only here, not in newDocument: an S run lists exactly the segments that exist,
// so a deeper buffer here promises nothing about positions before the handover.
// A $Number$ template has no such list. Its depth is the only thing that bounds
// which positions a client computes as available, so the one-segment floor
// stays there (#39).
//
// The raised depth is rounded up to whole positions of the oldest Period, the
// quantum timeShiftBufferDepth works in, so it stays a number of the positions
// it describes when that Period's d is not the live one (#722).
func coverThePresentationDelay(document *mpd.MPD, quantum time.Duration) {
	delay := time.Duration(*document.SuggestedPresentationDelay)
	if time.Duration(*document.TimeShiftBufferDepth) < delay {
		if quantum > 0 {
			delay = (delay + quantum - 1) / quantum * quantum
		}
		document.TimeShiftBufferDepth = mpd.Ptr(mpd.Duration(delay))
	}
}

// refreshTwiceASegment caps @minimumUpdatePeriod at d/2. The shorter
// announcement around a handover (updatePeriod) is kept, since it is shorter
// still.
//
// This document lists a segment only once it is complete, so a player at the
// suggested 2·d behind the live edge has d of slack. It spends that slack
// waiting for its next refresh and then fetching the segment. dash.js 4.7.4
// refreshes every MUP plus its own fetch and parse time, 2.02–2.03 s at
// d = 2 s. Its refresh phase therefore drifts across the grid, and while it
// sits just after the instant a segment is listed, the lead runs out at every
// boundary. Chrome's audio renderer doubles its resume threshold on each such
// underflow (200 ms up to its 3 s cap), until it waits for a whole segment:
// a ~2 s stall, 2 of 7 dash.js sessions on the #360 rig. At d/2 the wait for
// the listing is at most half a segment and the same rig stalled 0 of 7
// times. The cost is one more MPD request per segment per dash.js viewer.
//
// Only here, not in newDocument: a $Number$ client computes availability from
// the clock and needs no refresh to learn that a segment exists, so
// manifest.mpd keeps d.
func refreshTwiceASegment(document *mpd.MPD, segment time.Duration) {
	if half := mpd.Duration(segment / 2); *document.MinimumUpdatePeriod > half {
		document.MinimumUpdatePeriod = mpd.Ptr(half)
	}
}

// listedPeriods renders the Periods the SegmentTimeline document lists, and is
// api.ErrNothingListed when there are none.
//
// The same Period sequence renderNumber builds, from the same projection, so
// the two documents cannot disagree about where a Configuration ends. What
// differs is how each says it: $Number$ leaves the extent to the next Period's
// @start, and here the S run is clipped to it, because an S run is an assertion
// and a template is arithmetic. The S run is the one thing this document adds
// to a Representation, so it is the addressing this renderer hands the shared
// derivation (see representation.go) — a closure, because an S run also
// depends on the document's own window, which segmentTemplate's flat @duration
// never needs.
//
// renderNumber asks it too, and serves its own document exactly when this one
// lists a Period (#338). $Number$ has nothing to list, but it advertises by
// time: a client handed it before the first segment completes derives a
// segment that 404s, and dash.js 4.7.4 then froze with error 27 in 2 of 4
// loads in that window. Asking the timeline is what makes both DASH documents
// one "not yet".
func listedPeriods(in api.ManifestInput, lock api.TimingLock, spans []periodSpan, now time.Time) ([]*mpd.Period, error) {
	buildTemplate := func(span periodSpan, trackTimescale int64, ref api.InitRef) (*mpd.SegmentTemplateType, error) {
		return segmentTimelineTemplate(in, span, trackTimescale, ref, timelineWindow(in, span, now))
	}
	sheets := func(span periodSpan, track api.TrackID) *mpd.SegmentTemplateType {
		return listedSheets(in, span, track, timelineWindow(in, span, now))
	}
	var document mpd.MPD
	if err := renderPeriods(&document, in, spans, buildTemplate, sheets); err != nil {
		return nil, err
	}
	listed := listing(document.Periods)
	if len(listed) == 0 {
		return nil, fmt.Errorf("dash: configuration %d has no segment to list yet: %w", lock.ConfigID, api.ErrNothingListed)
	}
	return listed, nil
}

// listing keeps the Periods whose every Representation lists a segment (#316).
//
// A Configuration that has just taken over has nothing complete for about one
// segment, and rendering its Period then gives it `<SegmentTimeline>` with no S.
// ISO/IEC 23009-1's schema is not settled on whether that is even valid (the
// 1st–3rd and 6th editions require an S, the 4th and 5th do not), and a Period
// with nothing to address is not one a client can play: dash.js 4.7.4 reads
// S.length off every Representation of a Period it is about to play, throws,
// and never finishes the switch. It froze at a cold-started channel's join that
// way whenever its buffer reached the handover inside that segment.
//
// So the new Period is held back until it has a segment to list, and the
// document ends on the one before, which is an ordinary live edge: the update
// rules let a Period be appended, and its @start is the handover either way.
// The same rule also drops a Period a client already saw, whenever one of its
// Representations' runs empties again. That happens while the Period is still
// live: a track recorded missing for a whole window (an unfillable Dolby
// shape, or a lossTimeout longer than the window) lists no S while its siblings
// play on. The live Period then leaves both documents, and the channel answers
// 404 over DASH until the track returns, while HLS carries the hole as
// EXT-X-GAP (#565). The gate stays anyway, by decision (2026-10-02): keeping
// the Period would hand dash.js 4.7.4 that empty S run in a Period it is
// playing, and it throws on the same S.length read and wedges, with no error
// event and no recovery once the S come back. It did so 3 of 3 times against
// hack/player: after the throw it fetched neither a segment nor the document
// again.
//
// When no Period is left there is no document to give: an MPD needs a Period,
// and the one there is has nothing to address. That is a channel's first
// Period before its first segment completes, and dash.js 4.7.4 loading then
// fails the same way from the other end, reading a DVR range off the empty
// timeline in _initializeForFirstStream (#322). renderTimeline answers it with
// api.ErrNothingListed, on which the origin holds the request until there is a
// segment to list, and past its bound answers the 404 a channel gets before its
// first Configuration opens (#338).
func listing(periods []*mpd.Period) []*mpd.Period {
	kept := make([]*mpd.Period, 0, len(periods))
	for _, period := range periods {
		if listsEverywhere(period) {
			kept = append(kept, period)
		}
	}
	return kept
}

// listsEverywhere reports whether every Representation in the Period lists at
// least one S.
func listsEverywhere(period *mpd.Period) bool {
	for _, set := range period.AdaptationSets {
		for _, representation := range set.Representations {
			template := representation.SegmentTemplate
			if template == nil || template.SegmentTimeline == nil || len(template.SegmentTimeline.S) == 0 {
				return false
			}
		}
	}
	return true
}

// timelineWindow is the run of segment numbers a client may address in one
// Period at the view instant, exactly as renderMedia's window computes it for
// HLS: the upper bound is the newest complete segment, and the lower bound is
// the later of the requested window and the Configuration's own handover.
//
// Both bounds are then narrowed to the Period. Above, a closed Period stops
// where the next Configuration takes over — which is a stronger statement than
// any watermark, because nothing beyond it belongs to this Configuration at all.
// Below, it is the Period's handover and not its start: a Period may begin
// before its first segment, and the run says where the content is.
func timelineWindow(in api.ManifestInput, span periodSpan, now time.Time) timing.SegmentRun {
	first := int64(0)
	if !in.Window.From.IsZero() {
		first = timing.SegmentAt(span.Grid, in.Window.From)
	}
	if span.Handover > first {
		first = span.Handover
	}
	if first < 0 {
		first = 0
	}

	last := timing.SegmentAt(span.Grid, now) - 1
	if !in.Window.To.IsZero() {
		last = min(last, positionPast(span.Grid, in.Window.To)-1)
	}
	if span.Bounded() && span.Bound-1 < last {
		last = span.Bound - 1
	}
	return timing.SegmentRun{First: first, Last: last}
}

// segmentTimelineTemplate is the SegmentTimeline counterpart of segmentTemplate:
// the same init path, an explicit S run instead of @duration, and — the one new
// thing — a break in that run wherever a api.SegmentsMissing span for this
// track covers a listed segment.
//
// It addresses by $Time$ where segmentTemplate addresses by $Number$, and that
// is not a stylistic difference. $Number$ under a SegmentTimeline is only
// unambiguous if a client reads S@n, because the timeline lists a window rather
// than a whole Period and so its first entry is not the Period's first segment.
// dash.js 4.7.4 does not read S@n anywhere — it derives the number as
// startNumber + the entry's index — so with the epoch-anchored numbering
// ADR-0002 fixes, it asked for segment 28 while the real numbers were around
// 893788121 and 404ed on every one. It had never played this document
// (17-manual-verification-players-phase-4.md). $Time$ carries S@t, which every
// client reads because it is also what a seek is computed from, so the
// addressing cannot drift from the timeline that states it.
//
// @timescale is the *grid's*, not the track's, and the S values are grid ticks.
// Under $Time$ these numbers are addresses in a URL space shared by every track
// of a Configuration, so letting video and audio name one grid position with
// two different integers would give the same instant two names — which is the
// confusion $Number$ did not have. One timescale for the addressing document
// keeps a URL, a store key and a grid position derivable from each other. It
// costs nothing in precision: every segment starts at exactly N·d on the grid
// by construction, and @timescale governs the MPD's own arithmetic rather than
// the media timescale in the track's mdhd, which is unchanged.
func segmentTimelineTemplate(
	in api.ManifestInput, span periodSpan, trackTimescale int64, ref api.InitRef, window timing.SegmentRun,
) (*mpd.SegmentTemplateType, error) {
	// The per-track duration is still derived, and still refuses a grid that
	// does not divide into this track's timescale. The addressing below no
	// longer needs the value, but a Representation this packager could not
	// segment has to be refused here exactly as renderNumber refuses it —
	// the two documents describe one packaging.
	if _, err := timing.TrackSegmentDuration(span.Grid, trackTimescale); err != nil {
		return nil, err
	}

	template := mpd.NewSegmentTemplate()
	template.Initialization = fmt.Sprintf("../%d/%s/init-%d.mp4", span.ConfigID, ref.Track, ref.Version)
	template.Media = fmt.Sprintf("../%d/%s/time/$Time$.m4s", span.ConfigID, ref.Track)
	// No @startNumber: nothing in this template substitutes $Number$, so a
	// startNumber could only mislead — and stating it as 0 beside numbers that
	// count from the epoch is exactly what misled dash.js.
	template.Timescale = mpd.Ptr(uint32(span.Grid.Timescale))
	if span.start > 0 {
		// @presentationTimeOffset is the Period's start restated in this
		// template's timescale, and under $Time$ it is what keeps S@t an
		// absolute grid time rather than a Period-relative one: a client maps
		// S@t to periodStart + (S@t − offset), which with the two equal is the
		// instant the grid already puts the segment at. Omitted at the origin,
		// where the default zero says the same thing.
		template.PresentationTimeOffset = mpd.Ptr(uint64(span.start) * uint64(span.Grid.SegmentDuration))
	}

	// The window arrives shared, because a segment number names the same instant
	// in every Representation (PKG-6) — but neither production nor retention is:
	// one leg of a ladder stalls while its siblings keep completing, which is
	// the whole of ADR-0012's blast radius, and a full volume refuses whichever
	// track's pack happened to be open. So both bounds are narrowed here, per
	// track, against that track's own evidence.
	//
	// The watermark applies to the Configuration in force and to no other: it is
	// keyed by track for that Configuration alone, and a closed Period is already
	// bounded above by the handover, which is a stronger claim than a watermark.
	// The floor is each Period's own namespace's (api.ManifestInput.
	// RetainedFromByConfig, #723): a retired namespace on a node whose spill
	// refused packs has let its early positions go too, and a Period listed down
	// to the window's bottom over them was a run of 404s for up to a window. Never
	// the one in force's: a floor of ~the reconfiguration instant applied to the
	// Period before it would erase that Period's whole run. It is spent on the
	// Period in force, as it always was, and on a retired one only where
	// periodSpan.floored says so — from the oldest Period up to the first one it
	// leaves anything in — because a floor that emptied a Period between two
	// others would take it out of the middle of the document (#316's gate).
	//
	// The Period in force is the exception that gate already lives with: its
	// floor empties its run only when the node has let go of everything it wrote.
	window, gaps := trackRun(in, span, ref.Track, window)
	template.SegmentTimeline = buildSegmentTimeline(window, span.Grid.SegmentDuration, gaps)
	if !in.Window.To.IsZero() && window.Last >= window.First && !gaps[window.Last] {
		endAtTo(template.SegmentTimeline, span.Grid, window.Last, in.Window.To)
	}
	return template, nil
}

// endAtTo states a programme's position holding an off-grid To for what it
// presents, To less its start, as the origin serves it trimmed (#1577): the
// last S, split off its run, is shortened. A last position ending by To is
// left as it is.
func endAtTo(timeline *mpd.SegmentTimelineType, grid api.GridConfig, last int64, to time.Time) {
	held := timing.TicksIn(to.Sub(timing.InstantOfSegment(grid, last)), grid.Timescale)
	if len(timeline.S) == 0 || held >= grid.SegmentDuration {
		return
	}
	s := timeline.S[len(timeline.S)-1]
	if s.R > 0 {
		s.R--
		t := uint64(last) * uint64(grid.SegmentDuration)
		s = &mpd.S{T: &t}
		timeline.S = append(timeline.S, s)
	}
	s.D = uint64(held)
}

// trackRun is window narrowed to one track's evidence, as above, and the
// positions in it recorded missing.
func trackRun(in api.ManifestInput, span periodSpan, track api.TrackID, window timing.SegmentRun) (timing.SegmentRun, map[int64]bool) {
	if span.floored || span.Current {
		window.First = timing.RetainedFrom(in, span.ConfigSpan, track, window)
	}
	gaps := timing.MissingSegments(in, span.ConfigID, span.Grid, track, window)
	if span.Current {
		window.Last = timing.PackagedThrough(in, track, window, gaps)
	}
	return window, gaps
}

// closed reports whether a programme's documents end (static says when they
// turn static): To is at or
// before the view instant, and every track of the last Period runs to the last
// position below To, packaged or ruled missing. Until then both documents stay
// the start-over dynamic one, because a static MPD is never re-fetched: one
// served in the packaging lag after To is a SegmentTimeline short of the
// programme, or a $Number$ template naming positions not yet written, for the
// player that got it (lead decision 2026-11-02, #1502). Only the Period in
// force is trimmed by the watermark; a retired last Period, which a
// Configuration taking over at or after To's position leaves, is finished
// once handedOver says so. A track that is not a Representation (an I-frame or
// thumbnail track) is not judged.
func closed(in api.ManifestInput, spans []periodSpan, now time.Time) bool {
	if in.Window.To.IsZero() || in.Window.To.After(now) {
		return false
	}
	last := spans[len(spans)-1]
	if !last.Current && !handedOver(in, last) {
		return false
	}
	end := programmeEnd(in, last) - 1
	for track := range last.Inits {
		if _, kind := iframe.ParentOf(track); kind != iframe.KindNone {
			continue
		}
		if run, _ := trackRun(in, last, track, timelineWindow(in, last, now)); run.Last < end {
			return false
		}
	}
	return true
}

// programmeEnd is the first position of span's grid past the programme: the
// one after To's (positionPast), or a retired span's bound where that comes
// first, which it does when the takeover is off the successor's grid
// (timing.BoundOn rounds down).
func programmeEnd(in api.ManifestInput, span periodSpan) int64 {
	end := positionPast(span.Grid, in.Window.To)
	if span.Bounded() && span.Bound < end {
		return span.Bound
	}
	return end
}

// positionPast is the first position of grid that starts at or past to: a
// programme's positions are the ones below it, so one whose To is off the grid
// ends on the position holding To, listed and served trimmed at To (decision,
// user, 2026-11-02, #1577).
func positionPast(grid api.GridConfig, to time.Time) int64 {
	end := timing.SegmentAt(grid, to)
	if timing.InstantOfSegment(grid, end).Before(to) {
		end++
	}
	return end
}

// handedOver reports whether packaging has moved past a retired span: every
// Representation track of the Configuration in force has a watermark at or
// past the position the span hands over at, on the grid in force. A retired
// span's run is the log's prediction, and in.PackagedThrough is about the
// Configuration in force alone, on its own grid. The writer before is closed
// before the one in force opens (internal/channel's commitReconfigure), so the
// new Configuration packaging its first position is the first fact that the old
// run is finished (lead decision 2026-11-02, #1502). A track with no entry
// claims nothing, as everywhere else.
func handedOver(in api.ManifestInput, span periodSpan) bool {
	at := timing.SegmentAt(in.Grid, timing.InstantOfSegment(span.Grid, span.Bound))
	for track, through := range in.PackagedThrough {
		if _, kind := iframe.ParentOf(track); kind == iframe.KindNone && through < at {
			return false
		}
	}
	return true
}

// buildSegmentTimeline walks the listed run once, opening a new S element on
// the first segment and on whatever segment follows a gap, and folding every
// further consecutive same-duration segment into that S's repeat count. Every
// segment this Configuration produces has the one constant duration d, so
// there is exactly one S per contiguous run — never one per segment — and the
// number of runs is exactly one more than the number of gaps inside the
// window.
//
// No S@n. Under $Time$ addressing the segment's identity is @t, and @n would be
// a second name for the same segment that no client reads — which is how a
// document ends up stating a number nobody checks beside a time everybody uses.
// The grid position is recoverable exactly, as t/d, which is the division the
// origin's own time-addressed route performs.
func buildSegmentTimeline(window timing.SegmentRun, segmentDuration int64, gaps map[int64]bool) *mpd.SegmentTimelineType {
	timeline := mpd.NewSegmentTimeline()
	if window.Last < window.First {
		return timeline
	}

	var open *mpd.S
	for seg := window.First; seg <= window.Last; seg++ {
		if gaps[seg] {
			open = nil
			continue
		}
		if open != nil {
			open.R++
			continue
		}
		t := uint64(seg) * uint64(segmentDuration)
		open = &mpd.S{T: &t, D: uint64(segmentDuration)}
		timeline.S = append(timeline.S, open)
	}
	return timeline
}
