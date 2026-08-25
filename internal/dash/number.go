package dash

import (
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/Eyevinn/dash-mpd/mpd"

	"github.com/Eyevinn/fluxpackr/internal/packager"
	"github.com/Eyevinn/fluxpackr/internal/timing"
	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// The $Number$ mode is the grid-native one, which is why it is the canonical
// document rather than one of two options. Segment N covers [d·N, d·(N+1)) since
// the grid's origin (TIME-1), so a client derives both the number and the
// availability of every segment from availabilityStartTime and d: the MPD is
// nearly static, and a missing segment is simply absent — the client 404s and
// falls back, which is ADR-0012's DASH mechanism and needs no manifest support at
// all.
//
// Everything here is a pure function of api.ManifestInput. There is no clock, no
// store and no channel state, which is what makes the live tail and a catch-up
// window over the same Interval byte-identical by construction (ARC-3, OUT-6) and
// what lets the whole document be a golden.

// contentType is what OUT-1 requires an MPD to be served as.
const contentType = "application/dash+xml"

// liveProfile is the DASH-IF live profile every dynamic $Number$ MPD claims.
const liveProfile = "urn:mpeg:dash:profile:isoff-live:2011"

// Registration happens at init because api.RenderManifest is a dispatcher in a
// package that may not import this one. A build that does not link internal/dash
// simply does not answer for DASH.
func init() {
	api.RegisterRenderer(api.ProtocolDASH, renderNumber)
}

// renderNumber renders the canonical $Number$ MPD.
func renderNumber(in api.ManifestInput) ([]byte, string, error) {
	now := time.UnixMilli(in.NowMS).UTC()

	lock, err := api.TimingLockAt(in.Events, now)
	if err != nil {
		return nil, "", fmt.Errorf("dash: projecting the timeline at %s: %w", now.Format(time.RFC3339), err)
	}
	if in.Grid.Timescale <= 0 || in.Grid.SegmentDuration <= 0 {
		return nil, "", fmt.Errorf("dash: configuration %d has no grid to render against", lock.ConfigID)
	}

	segment := time.Duration(in.Grid.SegmentDuration) * time.Second / time.Duration(in.Grid.Timescale)

	document := mpd.NewMPD(mpd.DYNAMIC_TYPE)
	document.Profiles = mpd.ListOfProfilesType(liveProfile)
	document.Id = fmt.Sprintf("cfg-%d", lock.ConfigID)
	document.AvailabilityStartTime = mpd.DateTime(instant(in.Grid.AvailabilityStart))
	document.PublishTime = mpd.DateTime(instant(now))
	document.MinimumUpdatePeriod = duration(segment)
	document.MinBufferTime = duration(segment)
	spans := periods(in, lock, now)
	document.TimeShiftBufferDepth = duration(timeShiftBufferDepth(in, spans, now, segment))
	document.SuggestedPresentationDelay = duration(2 * segment)
	document.UTCTimings = []*mpd.DescriptorType{
		// A client that anchors on its own clock computes a different live edge
		// from the same MPD, which on a wall-clock grid is the difference between
		// a 404 and a segment.
		mpd.NewDescriptor("urn:mpeg:dash:utc:http-iso:2014", "https://time.akamai.com/?iso", ""),
	}

	// One Period per Configuration, in the order their numbering took over, and
	// no Period@duration: the extent of a closed Period is the start of the one
	// after it, which is the DASH default and the only statement of the two that
	// cannot disagree with the other. Stating both would also make the oldest
	// Period announce the ~56 years between the epoch and now as a duration,
	// which is arithmetically true and reads as a defect.
	for _, span := range spans {
		period := mpd.NewPeriod()
		period.Id = fmt.Sprintf("cfg-%d", span.configID)
		period.Start = duration(instantOfSegment(span.grid, span.start).Sub(span.grid.AvailabilityStart))

		for _, group := range adaptationSets(span.inits) {
			set, setErr := renderAdaptationSet(in, span, group)
			if setErr != nil {
				return nil, "", setErr
			}
			period.AdaptationSets = append(period.AdaptationSets, set)
		}
		document.Periods = append(document.Periods, period)
	}

	body, err := document.WriteToString("  ", true)
	if err != nil {
		return nil, "", fmt.Errorf("dash: encoding the MPD for configuration %d: %w", lock.ConfigID, err)
	}
	return []byte(body), contentType, nil
}

// timeShiftBufferDepth is how far back the manifest says a client may seek: the
// window the caller asked for, narrowed to what the node can still serve, and
// floored at one segment so a depth of zero can never be advertised.
//
// @timeShiftBufferDepth is an MPD-level attribute, so unlike the per-track
// bounds the two renderers apply to their segment runs it has no
// per-Representation floor to spend. It is clamped by the *worst* — the highest
// — floor across the tracks in this document, because a depth is a promise about
// every Representation at once: a client that seeks to the back of the buffer
// expects every rendition it might switch to to have bytes there, and a depth
// sized by the luckiest track would strand it on the others. Averaging or taking
// the median would be a depth that is true of no Representation in particular.
//
// A track with no entry contributes nothing rather than a zero. Zero is a real
// grid position and the floor is one, so folding an absent claim in as one would
// make "nobody is claiming" the loosest possible claim instead of no claim at
// all — the same distinction api.ManifestInput.PackagedThrough draws for the
// other end of the window.
//
// It is also clamped by the oldest Period's own start, because a depth reaching
// behind the first Period in the document is a depth naming presentation time no
// Period covers. That clamp is free on a single-Configuration channel — the
// oldest Configuration in the log takes over at the grid origin, which is before
// any window — and it is the whole of the answer once the document's oldest
// Period is a Configuration that started an hour ago.
//
// The retention floor applies only when the oldest Period *is* the Configuration
// in force. api.ManifestInput's floors describe that Configuration alone, and a
// floor of ~the reconfiguration instant is exactly what a fresh Configuration
// reports — so applying it to a document that also lists the Configuration
// before it would collapse the advertised depth to one segment at every
// reconfiguration, on a document that goes on listing a full window.
func timeShiftBufferDepth(
	in api.ManifestInput, spans []periodSpan, now time.Time, segment time.Duration,
) time.Duration {
	if in.Window.From.IsZero() {
		return segment
	}
	upper := now
	if !in.Window.To.IsZero() {
		upper = in.Window.To
	}

	oldest := spans[0]
	earliest := in.Window.From
	if at := instantOfSegment(oldest.grid, oldest.start); at.After(earliest) {
		earliest = at
	}
	if floor, claimed := worstRetainedFrom(in); claimed && oldest.current {
		if at := instantOfSegment(oldest.grid, floor); at.After(earliest) {
			earliest = at
		}
	}
	if depth := upper.Sub(earliest); depth > segment {
		return depth
	}
	return segment
}

// worstRetainedFrom is the highest retention floor among the tracks this
// document describes, and it reads Inits rather than the whole map: a per-track
// media playlist narrows Inits to one rendition and a full MPD carries the
// ladder, so a floor for a track that is not in this document is a floor about
// somebody else's manifest.
func worstRetainedFrom(in api.ManifestInput) (int64, bool) {
	var (
		worst   int64
		claimed bool
	)
	for track := range in.Inits {
		floor, known := in.RetainedFrom[track]
		if !known {
			continue
		}
		if !claimed || floor > worst {
			worst, claimed = floor, true
		}
	}
	return worst, claimed
}

// instantOfSegment inverts timelineSegmentAt: the wall-clock instant grid
// position seg begins at.
//
// The whole seconds are scaled separately from the remainder because the obvious
// one-line form overflows an int64 for any instant within decades of now — the
// same split internal/timing makes, and for the same reason.
func instantOfSegment(grid api.GridConfig, seg int64) time.Time {
	ticks := seg * grid.SegmentDuration
	seconds := timelineFloorDiv(ticks, grid.Timescale)
	remainder := ticks - seconds*grid.Timescale
	return grid.AvailabilityStart.
		Add(time.Duration(seconds) * time.Second).
		Add(time.Duration(remainder) * time.Second / time.Duration(grid.Timescale))
}

// adaptationSet is one group of renditions a client switches within: video
// together, audio together, and never across a language. The tracks inside are
// sorted by TrackID, and the groups themselves are emitted in a fixed order,
// because api.ManifestInput.Inits is a map and HA-4 requires the bytes to be
// stable (the renderer's own test renders repeatedly to catch a regression here).
type adaptationSet struct {
	kind     packager.TrackKind
	language string
	tracks   []api.InitRef
}

// adaptationSets groups the input's inits by what they carry and what language
// they carry it in.
//
// The language is part of the grouping rather than an attribute chosen after it,
// because DASH puts @lang on the AdaptationSet and nowhere below it: a
// Representation has no @lang, so a set holding two languages either states one
// of them — a lie about half its Representations — or states none, which throws
// away the operator's answer. An AdaptationSet is also what a client switches
// *within*, and switching from Swedish to English mid-stream because the
// bandwidth changed is not a rendition switch. Two languages are two sets, which
// is the shape the specification already has for this.
//
// It costs nothing where nobody declared a language: every track's is empty, one
// group per kind comes out, and the attribute is omitted — which is what every
// Configuration in this tree renders as today.
//
// The order is fixed rather than derived from a map: video before audio so that
// adding a codec cannot reorder an existing manifest, and within a kind by
// language, which puts the undeclared group first because the empty string sorts
// first. Sorting by the language rather than by the first track's name keeps the
// groups stable when a track is added to one of them.
func adaptationSets(inits map[api.TrackID]api.InitRef) []adaptationSet {
	type group struct {
		kind     packager.TrackKind
		language string
	}

	byGroup := map[group][]api.InitRef{}
	for _, ref := range inits {
		key := group{kind: packager.KindOf(ref.ParamSets), language: ref.Language}
		byGroup[key] = append(byGroup[key], ref)
	}

	languages := map[packager.TrackKind][]string{}
	for key := range byGroup {
		languages[key.kind] = append(languages[key.kind], key.language)
	}

	groups := make([]adaptationSet, 0, len(byGroup))
	for _, kind := range []packager.TrackKind{packager.KindVideo, packager.KindAudio} {
		spoken := languages[kind]
		slices.Sort(spoken)
		for _, language := range spoken {
			refs := byGroup[group{kind: kind, language: language}]
			slices.SortFunc(refs, func(a, b api.InitRef) int {
				return strings.Compare(string(a.Track), string(b.Track))
			})
			groups = append(groups, adaptationSet{kind: kind, language: language, tracks: refs})
		}
	}
	return groups
}

func renderAdaptationSet(in api.ManifestInput, span periodSpan, group adaptationSet) (*mpd.AdaptationSetType, error) {
	mimeType := "video/mp4"
	if group.kind == packager.KindAudio {
		mimeType = "audio/mp4"
	}

	set := mpd.NewAdaptationSetWithParams(string(group.kind), mimeType, true, 1)
	// @lang is written only when the operator stated one. It is omitted rather
	// than filled with a placeholder for the same reason HLS's LANGUAGE is: a
	// stand-in for a fact nobody has is a claim, and "und" is the claim a
	// conformance run already refused on the other protocol. The library omits an
	// empty attribute, so this line is the whole of it.
	set.Lang = group.language

	for _, ref := range group.tracks {
		representation, err := renderRepresentation(in, span, group.kind, ref)
		if err != nil {
			return nil, err
		}
		set.Representations = append(set.Representations, representation)
	}
	return set, nil
}

func renderRepresentation(
	in api.ManifestInput, span periodSpan, kind packager.TrackKind, ref api.InitRef,
) (*mpd.RepresentationType, error) {
	var (
		representation *mpd.RepresentationType
		// The template's timescale is the track's own media timescale — the one its
		// mdhd declares and its tfdt counts in. Video counts in the Configuration's
		// timescale by definition (TIME-2); audio keeps its sample rate.
		trackTimescale = span.grid.Timescale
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
			string(ref.Track), codec, "video/mp4", frameRate(span.grid.FrameRate),
			bandwidthOf(in, span, ref, nominalVideoBandwidth(width, height, span.grid.FrameRate)), width, height)

	case packager.KindAudio:
		codec, rate, channels, err := packager.AACCodecString(ref.ParamSets)
		if err != nil {
			return nil, fmt.Errorf("dash: describing track %s: %w", ref.Track, err)
		}
		representation = mpd.NewAudioRepresentation(
			string(ref.Track), codec, "audio/mp4",
			bandwidthOf(in, span, ref, nominalAudioBandwidth(channels)), rate)
		trackTimescale = int64(rate)

	default:
		return nil, fmt.Errorf("dash: track %s has kind %q, which has no representation", ref.Track, kind)
	}

	template, err := segmentTemplate(span, trackTimescale, ref)
	if err != nil {
		return nil, fmt.Errorf("dash: addressing track %s: %w", ref.Track, err)
	}
	representation.SegmentTemplate = template
	return representation, nil
}

// segmentTemplate is the $Number$ template, per Representation.
//
// The paths are relative to the manifest's own directory and mirror the storage
// key one-to-one: channel/{configID}/{track}/$Number$ (ARC-1). A URL, a store key
// and a grid position are therefore the same identifier all the way to the
// player, and a CDN caches each segment once however the protocols are mixed.
//
// @startNumber is the Period's own start — the grid position its Configuration's
// numbering took over at — and @presentationTimeOffset is that same position
// restated in the template's timescale. The three attributes are one statement
// written three times, and the client-visible consequence is that $Number$ stays
// the grid position: DASH resolves segment k to periodStart + (k − startNumber)·d,
// which with periodStart = startNumber·d is k·d, the instant the grid already
// puts it at. @presentationTimeOffset carries the same equality into the media
// timeline, where a tfdt of k·D has to land at k·d rather than at a Period's own
// offset — so a client's presentation timeline runs continuously across a
// Configuration boundary instead of restarting at it.
//
// The oldest Configuration in the log takes over at position 0, so the whole of
// this collapses to the shape it had before there were Periods: start PT0S,
// startNumber 0, no @presentationTimeOffset. That is not a compatibility branch
// but the same arithmetic with nothing in front of it, and it is why a
// single-Configuration channel's document is unchanged to the byte.
//
// Raising @startNumber *without* moving Period@start would be the defect the old
// comment here warned about — it would re-index every segment in the document
// and put a whole window's worth of URLs on the wrong bytes. The two move
// together or not at all, which is why they are derived from one field.
//
// How far back a client may seek is still @timeShiftBufferDepth and nothing
// else, which is where the retention floor is spent.
//
// @timescale is the track's own media timescale, not the grid's, and @duration is d
// restated in it through timing.TrackSegmentDuration — the same function the
// packager derives a segment's tfdt from.
//
// Declaring the grid's 240000 for every track would also be arithmetically right in
// this mode: 480000/240000 and 96000/48000 are both two seconds, and every
// Representation's boundaries would still be the same instants. It is wrong for what
// comes next. SegmentTimeline's S@t is a presentation time in @timescale units, and
// the value that lands there is a tfdt, which is counted in the track's media
// timescale — so a declared timescale that is not the media one makes every S@t a
// conversion, exact only when the two happen to divide. 48000 into 240000 is x5 and
// would survive; 44100 does not, and the grid already admits a 44.1 kHz track
// (a 2 s segment is a whole 88200 ticks, and the track's timescale comes from the
// discovered parameter sets rather than being forced to 48000). Declaring the media
// timescale now means the manifest and the boxes cannot disagree later, in the one
// mode where the disagreement would be silent.
func segmentTemplate(
	span periodSpan, trackTimescale int64, ref api.InitRef,
) (*mpd.SegmentTemplateType, error) {
	duration, err := timing.TrackSegmentDuration(span.grid, trackTimescale)
	if err != nil {
		return nil, err
	}
	if span.start < 0 || span.start > math.MaxUint32 {
		// @startNumber is an xs:unsignedInt, so the spec itself caps the
		// handover a $Number$ document can state. On an epoch-anchored grid the
		// position is the age of the epoch over d — 32 bits runs out below
		// roughly a quarter-second d, and only once a second Configuration
		// exists, since the first hands over at zero. Refusing by name beats
		// emitting a wrapped number, which would address a client at bytes
		// 4294967296 positions away.
		return nil, fmt.Errorf(
			"dash: configuration %d hands over at grid position %d, which @startNumber cannot state in 32 bits",
			span.configID, span.start)
	}

	template := mpd.NewSegmentTemplate()
	template.Initialization = fmt.Sprintf("../%d/%s/init-%d.mp4", span.configID, ref.Track, ref.Version)
	template.Media = fmt.Sprintf("../%d/%s/$Number$.m4s", span.configID, ref.Track)
	template.StartNumber = mpd.Ptr(uint32(span.start))
	template.Timescale = mpd.Ptr(uint32(trackTimescale))
	template.Duration = mpd.Ptr(uint32(duration))
	if span.start > 0 {
		// Zero is the attribute's default, so the Period that takes over at the
		// grid origin states nothing: an attribute written to say what its
		// absence already says is one more thing to keep consistent.
		template.PresentationTimeOffset = mpd.Ptr(uint64(span.start) * uint64(duration))
	}
	return template, nil
}

// @bandwidth is required by DASH and is not something the stream states.
//
// The operator's declared per-track bitrate is the floor, and it reaches here
// through api.InitRef.Bandwidth, which internal/channel folded the
// configuration's declaration into when it announced the Configuration — so the
// figure in the MPD is the figure in the operator's file until the bytes say
// otherwise. The PRD fixes the declaration as the one manifest field an operator
// states, because "you built the ladder, you know its bitrates".
//
// What the PRD rejected was a *PCR-derived* measurement, which differs run to
// run and node to node and would fight byte-identical manifests. The measurement
// this folds in is not that one. It is the weight of the segments the packager
// wrote, published by the leader through the timeline's checkpoint and read back
// here, so two nodes rendering one instant read one number rather than forming
// two opinions from bytes they can each see (HA-4). And it is what the other
// protocol's conformance gate measures: mediastreamvalidator found a declared
// BANDWIDTH 10.58% under the delivered peak, and a track whose MPD and playlist
// disagreed about its bitrate would fail one gate while passing the other.
//
// Zero means undeclared, and the nominal figures below are what an undeclared and
// unmeasured track gets. Two things produce one: a timeline row written before
// InitRef carried the field, which decodes with a zero, and a generated track
// that has no operator declaration to fold in. They are derived from the
// paramsets and the grid, so a fallback is still identical on every node, and
// they are rounded hard enough that nobody mistakes one for a measurement. What
// they cannot be is an ABR switching order — a resolution-derived figure inverts
// a high-bitrate 720p60 against a low-bitrate 1080p25 — which is why a ladder
// declares.

// bandwidthOf is the @bandwidth a Representation states: the largest of the
// declaration (or the nominal figure standing in for it) and what the track's
// segments have actually weighed.
//
// It is deliberately the same rule internal/hls applies to BANDWIDTH, restated
// rather than shared, and the measured average is folded into the maximum on
// both sides for the same reason: HLS may state an AVERAGE-BANDWIDTH beside the
// peak, and a Representation whose @bandwidth sat below the average its playlist
// declares would be the two protocols disagreeing about one track.
// A Period for a Configuration that is no longer in force states the declaration
// alone. api.ManifestInput's measurements are scoped to the Configuration the
// projection landed on — a re-encode is exactly when the bitrates change, and a
// peak taken off the ladder running now describes tracks the previous one may
// not even have had — so folding them into an earlier Period's Representation
// would be stating one ladder's bytes as another's. That is the same "a track
// with no entry is a track nobody has measured" fallback the field already
// documents, reached by Configuration rather than by track.
func bandwidthOf(in api.ManifestInput, span periodSpan, ref api.InitRef, nominal int) int {
	declared := ref.Bandwidth
	if declared <= 0 {
		declared = nominal
	}
	if !span.current {
		return declared
	}
	return max(declared, in.MeasuredPeak[ref.Track], in.MeasuredAverage[ref.Track])
}

// nominalVideoBandwidth is a rough bits-per-pixel-per-second figure, rounded to
// the nearest 100 kbit/s.
func nominalVideoBandwidth(width, height int, rate api.Rational) int {
	pixels := int64(width) * int64(height)
	if pixels <= 0 || rate.Num <= 0 || rate.Den <= 0 {
		return 1_000_000
	}

	// One twentieth of a bit per pixel per frame: about 1.2 Mbit/s for 720p25,
	// which is the right order of magnitude for the ladders this packages.
	bits := pixels * rate.Num / (rate.Den * 20)
	rounded := (bits + 50_000) / 100_000 * 100_000
	if rounded < 200_000 {
		return 200_000
	}
	return int(rounded)
}

// nominalAudioBandwidth is 64 kbit/s a channel, which is what a broadcast AAC
// ladder is built on.
func nominalAudioBandwidth(channels int) int {
	if channels <= 0 {
		channels = 2
	}
	return channels * 64_000
}

// frameRate renders a rate the way DASH spells one: "25" when the denominator is
// one, "30000/1001" otherwise.
func frameRate(rate api.Rational) string {
	if rate.Den <= 1 {
		return fmt.Sprintf("%d", rate.Num)
	}
	return fmt.Sprintf("%d/%d", rate.Num, rate.Den)
}

// duration wraps a Go duration as the pointer dash-mpd's XML attributes need.
func duration(d time.Duration) *mpd.Duration {
	value := mpd.Duration(d)
	return &value
}

// instant renders a time the one way this package ever renders one: UTC,
// second-resolution, so two nodes' manifests are comparable byte for byte.
func instant(t time.Time) string { return t.UTC().Format(time.RFC3339) }
