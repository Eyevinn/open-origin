package dash

import (
	"fmt"
	"time"

	"github.com/Eyevinn/dash-mpd/mpd"

	"github.com/Eyevinn/fluxpackr/internal/packager"
	"github.com/Eyevinn/fluxpackr/internal/timing"
	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// The SegmentTimeline mode describes the same packaging renderNumber does — one
// Configuration, one Period starting at the grid origin, the same AdaptationSet
// grouping — addressed differently at the Representation level: enumerated S
// elements instead of a $Number$ template's implicit arithmetic. Both documents
// are always served, at distinct URLs, so a conformance run diffs both from one
// channel.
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

	segment := time.Duration(in.Grid.SegmentDuration) * time.Second / time.Duration(in.Grid.Timescale)
	window := timelineWindow(in, lock.ConfigID, now)

	document := mpd.NewMPD(mpd.DYNAMIC_TYPE)
	document.Profiles = mpd.ListOfProfilesType(liveProfile)
	document.Id = fmt.Sprintf("cfg-%d-timeline", lock.ConfigID)
	document.AvailabilityStartTime = mpd.DateTime(instant(in.Grid.AvailabilityStart))
	document.PublishTime = mpd.DateTime(instant(now))
	document.MinimumUpdatePeriod = duration(segment)
	document.MinBufferTime = duration(segment)
	document.TimeShiftBufferDepth = duration(timeShiftBufferDepth(in, now, segment))
	document.SuggestedPresentationDelay = duration(2 * segment)
	document.UTCTimings = []*mpd.DescriptorType{
		mpd.NewDescriptor("urn:mpeg:dash:utc:http-iso:2014", "https://time.akamai.com/?iso", ""),
	}

	period := mpd.NewPeriod()
	period.Id = fmt.Sprintf("cfg-%d", lock.ConfigID)
	period.Start = duration(0)
	document.Periods = []*mpd.Period{period}

	for _, group := range adaptationSets(in) {
		set, setErr := renderTimelineAdaptationSet(in, lock.ConfigID, group, window)
		if setErr != nil {
			return nil, "", setErr
		}
		period.AdaptationSets = append(period.AdaptationSets, set)
	}

	body, err := document.WriteToString("  ", true)
	if err != nil {
		return nil, "", fmt.Errorf("dash: encoding the timeline MPD for configuration %d: %w", lock.ConfigID, err)
	}
	return []byte(body), contentType, nil
}

// timelineSegments is the shared run of grid positions this document lists —
// the same live-edge and anchor-floor rule internal/hls's media playlist
// applies, restated here rather than shared with it: the two renderer packages
// are deliberately not coupled to each other (see this package's charter), and
// each already carries its own copy of the handful of small arithmetic
// functions this needs.
type timelineSegments struct{ first, last int64 }

// timelineWindow is the run of segment numbers a client may address at the view
// instant, exactly as renderMedia's liveWindow computes it for HLS: the upper
// bound is the newest complete segment, and the lower bound is the later of the
// requested window and the Configuration's earliest Interval anchor.
func timelineWindow(in api.ManifestInput, configID api.ConfigID, now time.Time) timelineSegments {
	edge := now
	if !in.Window.To.IsZero() && in.Window.To.Before(edge) {
		edge = in.Window.To
	}

	first := int64(0)
	if !in.Window.From.IsZero() {
		first = timelineSegmentAt(in.Grid, in.Window.From)
	}
	if anchored, ok := earliestAnchorSegment(in, configID); ok && anchored > first {
		first = anchored
	}
	if first < 0 {
		first = 0
	}
	return timelineSegments{first: first, last: timelineSegmentAt(in.Grid, edge) - 1}
}

// earliestAnchorSegment is the first grid position the Configuration can have
// produced, read from the events rather than from the lock for the same reason
// internal/hls reads it that way: a re-anchored Configuration's earliest
// Interval may be well before the one open now, and its segments are still in
// the window.
func earliestAnchorSegment(in api.ManifestInput, configID api.ConfigID) (int64, bool) {
	for _, event := range in.Events {
		opened, ok := event.(api.IntervalOpened)
		if !ok || opened.ConfigID != configID {
			continue
		}
		return timelineSegmentAt(in.Grid, opened.Anchor.At), true
	}
	return 0, false
}

// missingTimelineSegments is every grid position a api.SegmentsMissing span for
// this track and Configuration covers, extended to liveEdge for a span still
// open — read from the events and nothing else, which is what lets this
// document render identically whether the request reaches a live channel or a
// stateless view with nothing running (ARC-3).
//
// internal/packager only ever appends two rows for one outage — one when the
// span opens, one amending it with the true extent when the track recovers or
// the Configuration ends (ADR-0004's row budget) — so a span recorded under
// exactly one row has not closed yet, and its own To is a lower bound rather
// than the current truth. Extending it to this document's own live edge costs
// nothing new: it is the same window bound buildSegmentTimeline's caller
// already computed. A span with a second row has closed, and its recorded
// extent is exact — extending past it would relabel real segments produced
// after recovery as still missing.
func missingTimelineSegments(in api.ManifestInput, configID api.ConfigID, track api.TrackID, liveEdge int64) map[int64]bool {
	type span struct {
		to   int64
		rows int
	}
	byFrom := map[int64]*span{}
	for _, event := range in.Events {
		missing, ok := event.(api.SegmentsMissing)
		if !ok || missing.ConfigID != configID || missing.Track != track {
			continue
		}
		s, tracked := byFrom[missing.From]
		if !tracked {
			s = &span{}
			byFrom[missing.From] = s
		}
		s.rows++
		if missing.To > s.to {
			s.to = missing.To
		}
	}

	out := map[int64]bool{}
	for from, s := range byFrom {
		to := s.to
		if s.rows == 1 && liveEdge+1 > to {
			to = liveEdge + 1
		}
		for seg := from; seg < to; seg++ {
			out[seg] = true
		}
	}
	return out
}

// timelineSegmentAt is the grid position of an instant, in the Configuration's
// own timescale — the same arithmetic ADR-0002 fixes.
func timelineSegmentAt(grid api.GridConfig, at time.Time) int64 {
	return timelineFloorDiv(
		timing.TicksIn(at.Sub(grid.AvailabilityStart), grid.Timescale), grid.SegmentDuration)
}

// timelineFloorDiv is integer division that rounds towards negative infinity,
// which plain Go division does not.
func timelineFloorDiv(a, b int64) int64 {
	quotient := a / b
	if (a%b != 0) && ((a < 0) != (b < 0)) {
		quotient--
	}
	return quotient
}

// renderTimelineAdaptationSet mirrors renderAdaptationSet, differing only in how
// each Representation's SegmentTemplate addresses its segments.
func renderTimelineAdaptationSet(
	in api.ManifestInput, configID api.ConfigID, group adaptationSet, window timelineSegments,
) (*mpd.AdaptationSetType, error) {
	mimeType := "video/mp4"
	if group.kind == packager.KindAudio {
		mimeType = "audio/mp4"
	}

	set := mpd.NewAdaptationSetWithParams(string(group.kind), mimeType, true, 1)
	// The same @lang renderNumber's sets carry, and it is stated here rather
	// than inherited because the two documents share the grouping and not the
	// rendering: "mirrors renderAdaptationSet" is a claim a reader checks, and
	// an attribute present in one mode and absent in the other is exactly the
	// drift that sentence exists to prevent.
	set.Lang = group.language

	for _, ref := range group.tracks {
		representation, err := renderTimelineRepresentation(in, configID, group.kind, ref, window)
		if err != nil {
			return nil, err
		}
		set.Representations = append(set.Representations, representation)
	}
	return set, nil
}

// renderTimelineRepresentation is renderRepresentation with one difference: the
// SegmentTemplate it builds carries a SegmentTimeline rather than a flat
// @duration. Every other attribute — the codec string, the resolution, the
// declared or nominal bandwidth — is the identical derivation, because the two
// documents describe one packaging and must never disagree about what a
// Representation is.
func renderTimelineRepresentation(
	in api.ManifestInput, configID api.ConfigID, kind packager.TrackKind, ref api.InitRef, window timelineSegments,
) (*mpd.RepresentationType, error) {
	var (
		representation *mpd.RepresentationType
		trackTimescale = in.Grid.Timescale
	)

	switch kind {
	case packager.KindVideo:
		codec, err := packager.AVCCodecString(ref.ParamSets)
		if err != nil {
			return nil, fmt.Errorf("dash: describing track %s: %w", ref.Track, err)
		}
		width, height, err := packager.VideoDimensions(ref.ParamSets)
		if err != nil {
			return nil, fmt.Errorf("dash: describing track %s: %w", ref.Track, err)
		}
		representation = mpd.NewVideoRepresentation(
			string(ref.Track), codec, "video/mp4", frameRate(in.Grid.FrameRate),
			bandwidthOf(in, ref, nominalVideoBandwidth(width, height, in.Grid.FrameRate)), width, height)

	case packager.KindAudio:
		codec, rate, channels, err := packager.AACCodecString(ref.ParamSets)
		if err != nil {
			return nil, fmt.Errorf("dash: describing track %s: %w", ref.Track, err)
		}
		representation = mpd.NewAudioRepresentation(
			string(ref.Track), codec, "audio/mp4",
			bandwidthOf(in, ref, nominalAudioBandwidth(channels)), rate)
		trackTimescale = int64(rate)

	default:
		return nil, fmt.Errorf("dash: track %s has kind %q, which has no representation", ref.Track, kind)
	}

	template, err := segmentTimelineTemplate(in, configID, trackTimescale, ref, window)
	if err != nil {
		return nil, fmt.Errorf("dash: addressing track %s: %w", ref.Track, err)
	}
	representation.SegmentTemplate = template
	return representation, nil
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
	in api.ManifestInput, configID api.ConfigID, trackTimescale int64, ref api.InitRef, window timelineSegments,
) (*mpd.SegmentTemplateType, error) {
	// The per-track duration is still derived, and still refuses a grid that
	// does not divide into this track's timescale. The addressing below no
	// longer needs the value, but a Representation this packager could not
	// segment has to be refused here exactly as renderNumber refuses it —
	// the two documents describe one packaging.
	if _, err := timing.TrackSegmentDuration(in.Grid, trackTimescale); err != nil {
		return nil, err
	}

	template := mpd.NewSegmentTemplate()
	template.Initialization = fmt.Sprintf("../%d/%s/init-%d.mp4", configID, ref.Track, ref.Version)
	template.Media = fmt.Sprintf("../%d/%s/time/$Time$.m4s", configID, ref.Track)
	// No @startNumber: nothing in this template substitutes $Number$, so a
	// startNumber could only mislead — and stating it as 0 beside numbers that
	// count from the epoch is exactly what misled dash.js.
	template.Timescale = mpd.Ptr(uint32(in.Grid.Timescale))

	// The window arrives shared, because a segment number names the same instant
	// in every Representation (PKG-6) — but neither production nor retention is:
	// one leg of a ladder stalls while its siblings keep completing, which is
	// the whole of ADR-0012's blast radius, and a full volume refuses whichever
	// track's pack happened to be open. So both bounds are narrowed here, per
	// track, against that track's own evidence.
	window.first = retainedFrom(in, ref.Track, window)
	gaps := missingTimelineSegments(in, configID, ref.Track, window.last)
	window.last = packagedThrough(in, ref.Track, window, gaps)
	template.SegmentTimeline = buildSegmentTimeline(window, in.Grid.SegmentDuration, gaps)
	return template, nil
}

// packagedThrough is timelineWindow's upper bound corrected by evidence, exactly
// as internal/hls's function of the same name corrects liveWindow's — restated
// here rather than shared for the same reason the arithmetic around it is (see
// timelineSegments): the two renderer packages are deliberately not coupled.
//
// timelineWindow's bound is predictive: a position is listed once its nominal end
// has passed. The packager's marking is reactive and cannot fire until d·(N+1)
// plus a grace, so between those instants this document would positively claim a
// segment exists that nothing began — worse than $Number$'s silence, because an S
// run is an assertion where a template is arithmetic a client may find nothing at
// the end of (ADR-0012). Walking the top of the window down while a position is
// neither known reached nor covered by a recorded missing span is what closes
// that, and stopping at a covered position is what keeps the break in the S run
// that makes an outage visible at all.
//
// A track with no entry in api.ManifestInput.PackagedThrough leaves the bound
// predictive, which is what a golden test and a view service with no checkpoint
// get.
func packagedThrough(
	in api.ManifestInput, track api.TrackID, window timelineSegments, gaps map[int64]bool,
) int64 {
	watermark, claimed := in.PackagedThrough[track]
	if !claimed {
		return window.last
	}
	last := window.last
	for last >= window.first && last > watermark && !gaps[last] {
		last--
	}
	return last
}

// retainedFrom is timelineWindow's lower bound corrected by evidence, exactly as
// packagedThrough above corrects its upper one, and restated here rather than
// shared with internal/hls for the same reason everything else in this file is:
// the two renderer packages are deliberately not coupled.
//
// An S run is an assertion where a $Number$ template is arithmetic (ADR-0012),
// so this is the mode where the cost of naming a position nothing can serve is
// highest — a client reading the timeline is told the segment is there. The
// floor is what keeps the bottom of that run true after a refused pack or an
// unlinked one has taken the positions away.
//
// It raises and never lowers: the floor narrows the window an operator
// configured, it does not widen one. A track with no entry leaves the bound
// where timelineWindow put it, which is what a golden and a view service with no
// local tier get.
func retainedFrom(in api.ManifestInput, track api.TrackID, window timelineSegments) int64 {
	floor, claimed := in.RetainedFrom[track]
	if !claimed || floor <= window.first {
		return window.first
	}
	return floor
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
func buildSegmentTimeline(window timelineSegments, segmentDuration int64, gaps map[int64]bool) *mpd.SegmentTimelineType {
	timeline := mpd.NewSegmentTimeline()
	if window.last < window.first {
		return timeline
	}

	var open *mpd.S
	for seg := window.first; seg <= window.last; seg++ {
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
