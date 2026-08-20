package dash

import (
	"fmt"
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
	document.TimeShiftBufferDepth = duration(timeShiftBufferDepth(in, now, segment))
	document.SuggestedPresentationDelay = duration(2 * segment)
	document.UTCTimings = []*mpd.DescriptorType{
		// A client that anchors on its own clock computes a different live edge
		// from the same MPD, which on a wall-clock grid is the difference between
		// a 404 and a segment.
		mpd.NewDescriptor("urn:mpeg:dash:utc:http-iso:2014", "https://time.akamai.com/?iso", ""),
	}

	period := mpd.NewPeriod()
	// One Period per Configuration, starting at the grid origin so that $Number$
	// is the grid position and not an offset into a period (ADR-0004, PKG-14).
	period.Id = fmt.Sprintf("cfg-%d", lock.ConfigID)
	period.Start = duration(0)
	document.Periods = []*mpd.Period{period}

	for _, group := range adaptationSets(in) {
		set, setErr := renderAdaptationSet(in, lock.ConfigID, group)
		if setErr != nil {
			return nil, "", setErr
		}
		period.AdaptationSets = append(period.AdaptationSets, set)
	}

	body, err := document.WriteToString("  ", true)
	if err != nil {
		return nil, "", fmt.Errorf("dash: encoding the MPD for configuration %d: %w", lock.ConfigID, err)
	}
	return []byte(body), contentType, nil
}

// timeShiftBufferDepth is how far back the manifest says a client may seek: the
// window the caller asked for, floored at one segment so a depth of zero can
// never be advertised.
func timeShiftBufferDepth(in api.ManifestInput, now time.Time, segment time.Duration) time.Duration {
	if in.Window.From.IsZero() {
		return segment
	}
	upper := now
	if !in.Window.To.IsZero() {
		upper = in.Window.To
	}
	if depth := upper.Sub(in.Window.From); depth > segment {
		return depth
	}
	return segment
}

// adaptationSet is one group of renditions a client switches within: video
// together, audio together. The tracks inside are sorted by TrackID, and the
// groups themselves are emitted in a fixed order, because api.ManifestInput.Inits
// is a map and HA-4 requires the bytes to be stable (the renderer's own test
// renders repeatedly to catch a regression here).
type adaptationSet struct {
	kind   packager.TrackKind
	tracks []api.InitRef
}

// adaptationSets groups the input's inits by what they carry.
func adaptationSets(in api.ManifestInput) []adaptationSet {
	byKind := map[packager.TrackKind][]api.InitRef{}
	for _, ref := range in.Inits {
		byKind[kindOf(ref)] = append(byKind[kindOf(ref)], ref)
	}

	groups := make([]adaptationSet, 0, len(byKind))
	// Video before audio, always: the order is fixed here rather than derived
	// from a map so that adding a codec cannot reorder an existing manifest.
	for _, kind := range []packager.TrackKind{packager.KindVideo, packager.KindAudio} {
		refs, present := byKind[kind]
		if !present {
			continue
		}
		slices.SortFunc(refs, func(a, b api.InitRef) int { return strings.Compare(string(a.Track), string(b.Track)) })
		groups = append(groups, adaptationSet{kind: kind, tracks: refs})
	}
	return groups
}

// kindOf maps a codec identity onto what a manifest groups by.
func kindOf(ref api.InitRef) packager.TrackKind {
	switch ref.ParamSets.Codec {
	case api.CodecAAC, api.CodecAC3, api.CodecEAC3:
		return packager.KindAudio
	default:
		return packager.KindVideo
	}
}

func renderAdaptationSet(in api.ManifestInput, configID api.ConfigID, group adaptationSet) (*mpd.AdaptationSetType, error) {
	mimeType := "video/mp4"
	if group.kind == packager.KindAudio {
		mimeType = "audio/mp4"
	}

	set := mpd.NewAdaptationSetWithParams(string(group.kind), mimeType, true, 1)

	for _, ref := range group.tracks {
		representation, err := renderRepresentation(in, configID, group.kind, ref)
		if err != nil {
			return nil, err
		}
		set.Representations = append(set.Representations, representation)
	}
	return set, nil
}

func renderRepresentation(
	in api.ManifestInput, configID api.ConfigID, kind packager.TrackKind, ref api.InitRef,
) (*mpd.RepresentationType, error) {
	var (
		representation *mpd.RepresentationType
		// The template's timescale is the track's own media timescale — the one its
		// mdhd declares and its tfdt counts in. Video counts in the Configuration's
		// timescale by definition (TIME-2); audio keeps its sample rate.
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
			bandwidthOf(ref, nominalVideoBandwidth(width, height, in.Grid.FrameRate)), width, height)

	case packager.KindAudio:
		codec, rate, channels, err := packager.AACCodecString(ref.ParamSets)
		if err != nil {
			return nil, fmt.Errorf("dash: describing track %s: %w", ref.Track, err)
		}
		representation = mpd.NewAudioRepresentation(
			string(ref.Track), codec, "audio/mp4",
			bandwidthOf(ref, nominalAudioBandwidth(channels)), rate)
		trackTimescale = int64(rate)

	default:
		return nil, fmt.Errorf("dash: track %s has kind %q, which has no representation", ref.Track, kind)
	}

	template, err := segmentTemplate(in.Grid, trackTimescale, configID, ref)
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
// startNumber is 0 because the grid's origin is the epoch: $Number$ is the grid
// position itself, floor(t/d), rather than an index into a period.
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
	grid api.GridConfig, trackTimescale int64, configID api.ConfigID, ref api.InitRef,
) (*mpd.SegmentTemplateType, error) {
	duration, err := timing.TrackSegmentDuration(grid, trackTimescale)
	if err != nil {
		return nil, err
	}

	template := mpd.NewSegmentTemplate()
	template.Initialization = fmt.Sprintf("../%d/%s/init-%d.mp4", configID, ref.Track, ref.Version)
	template.Media = fmt.Sprintf("../%d/%s/$Number$.m4s", configID, ref.Track)
	template.StartNumber = mpd.Ptr(uint32(0))
	template.Timescale = mpd.Ptr(uint32(trackTimescale))
	template.Duration = mpd.Ptr(uint32(duration))
	return template, nil
}

// @bandwidth is required by DASH and is not something the stream states.
//
// The operator's declared per-track bitrate is the value a Representation carries,
// and it reaches here now: api.InitRef.Bandwidth is what internal/channel folded
// the configuration's declaration into when it announced the Configuration, so the
// figure in the MPD is the figure in the operator's file. The PRD fixes it as the
// one manifest field the operator declares, because a PCR-derived measurement
// differs run to run and node to node and would fight byte-identical manifests —
// "you built the ladder, you know its bitrates".
//
// Zero means undeclared, and the nominal figures below are what an undeclared
// track gets. Two things produce one: a timeline row written before InitRef
// carried the field, which decodes with a zero, and a generated track that has no
// operator declaration to fold in. They are derived from the paramsets and the
// grid, so a fallback is still identical on every node, and they are rounded hard
// enough that nobody mistakes one for a measurement. What they cannot be is an ABR
// switching order — a resolution-derived figure inverts a high-bitrate 720p60
// against a low-bitrate 1080p25 — which is why a ladder declares.

// bandwidthOf is the @bandwidth a Representation states: the declaration when
// there is one, the nominal figure when there is not.
func bandwidthOf(ref api.InitRef, nominal int) int {
	if ref.Bandwidth > 0 {
		return ref.Bandwidth
	}
	return nominal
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
