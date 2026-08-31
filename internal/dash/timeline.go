package dash

import (
	"fmt"
	"time"

	"github.com/Eyevinn/dash-mpd/mpd"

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
	document := newDocument(in, fmt.Sprintf("cfg-%d-timeline", lock.ConfigID), now, spans)

	// The same Period sequence renderNumber builds, from the same projection, so
	// the two documents cannot disagree about where a Configuration ends. What
	// differs is how each says it: $Number$ leaves the extent to the next
	// Period's @start, and here the S run is clipped to it, because an S run is
	// an assertion and a template is arithmetic. The S run is the one thing this
	// document adds to a Representation, so it is the addressing this renderer
	// hands the shared derivation (see representation.go) — a closure, because
	// an S run also depends on the document's own window, which segmentTemplate's
	// flat @duration never needs.
	buildTemplate := func(span periodSpan, trackTimescale int64, ref api.InitRef) (*mpd.SegmentTemplateType, error) {
		return segmentTimelineTemplate(in, span, trackTimescale, ref, timelineWindow(in, span, now))
	}
	if err := renderPeriods(document, in, spans, buildTemplate); err != nil {
		return nil, "", err
	}

	body, err := document.WriteToString("  ", true)
	if err != nil {
		return nil, "", fmt.Errorf("dash: encoding the timeline MPD for configuration %d: %w", lock.ConfigID, err)
	}
	return []byte(body), contentType, nil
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
	edge := now
	if !in.Window.To.IsZero() && in.Window.To.Before(edge) {
		edge = in.Window.To
	}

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

	last := timing.SegmentAt(span.Grid, edge) - 1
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
	// Both narrowings apply to the Configuration in force and to no other. The
	// watermark and the floor in api.ManifestInput are keyed by track for that
	// Configuration alone, so a closed Period reads neither: above it is already
	// bounded by the handover, which is a stronger claim than a watermark, and
	// below it falls back to the window, which is what the floor's own doc
	// comment calls the "nobody is claiming" case. A floor of ~the
	// reconfiguration instant applied to the Period before it would erase that
	// Period's whole run.
	gaps := timing.MissingSegments(in, span.ConfigID, ref.Track, window.Last)
	if span.Current {
		window.First = timing.RetainedFrom(in, ref.Track, window)
		window.Last = timing.PackagedThrough(in, ref.Track, window, gaps)
	}
	template.SegmentTimeline = buildSegmentTimeline(window, span.Grid.SegmentDuration, gaps)
	return template, nil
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
