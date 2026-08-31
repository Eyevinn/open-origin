package dash

import (
	"fmt"
	"slices"
	"strings"

	"github.com/Eyevinn/dash-mpd/mpd"

	"github.com/Eyevinn/fluxpackr/internal/paramsets"
	"github.com/Eyevinn/fluxpackr/internal/timing"
	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// This package renders two documents — renderNumber's $Number$ MPD and
// renderTimeline's SegmentTimeline MPD — and both describe one packaging, so
// what an AdaptationSet or a Representation *is* must never disagree between
// them: the codec string, the dimensions, the frame rate, the declared or
// nominal bandwidth, the language grouping. A player switches renditions on
// exactly these attributes, and a track whose two documents described it
// differently would be one track a conformance run reads as two.
//
// Each renderer used to restate the other's derivation and pin the mirror with
// a comment ("mirrors renderAdaptationSet") and an assertion — a claim a reader
// has to check. This file makes the claim structural: the derivation is written
// once and both documents render through it. The one thing that lawfully
// differs at this level is how a Representation's SegmentTemplate addresses its
// segments — implicit $Number$ arithmetic against a flat @duration, or an
// enumerated S run under $Time$ — and that difference arrives as the addressing
// each renderer passes in, so a third mode would add an addressing rather than
// a second copy of what a Representation is.

// segmentTemplateBuilder is the per-document part of a Representation: how its
// SegmentTemplate names the segments the shared derivation describes.
// renderNumber passes segmentTemplate; renderTimeline passes a closure over
// segmentTimelineTemplate, because an S run also depends on that document's own
// window, which a flat @duration never needs.
type segmentTemplateBuilder func(
	span periodSpan, trackTimescale int64, ref api.InitRef,
) (*mpd.SegmentTemplateType, error)

// adaptationSet is one group of renditions a client switches within: video
// together, audio together, and never across a language. The tracks inside are
// sorted by TrackID, and the groups themselves are emitted in a fixed order,
// because api.ManifestInput.Inits is a map and HA-4 requires the bytes to be
// stable (the renderer's own test renders repeatedly to catch a regression here).
type adaptationSet struct {
	kind     paramsets.TrackKind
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
		kind     paramsets.TrackKind
		language string
	}

	byGroup := map[group][]api.InitRef{}
	for _, ref := range inits {
		key := group{kind: paramsets.KindOf(ref.ParamSets), language: ref.Language}
		byGroup[key] = append(byGroup[key], ref)
	}

	languages := map[paramsets.TrackKind][]string{}
	for key := range byGroup {
		languages[key.kind] = append(languages[key.kind], key.language)
	}

	groups := make([]adaptationSet, 0, len(byGroup))
	for _, kind := range []paramsets.TrackKind{paramsets.KindVideo, paramsets.KindAudio} {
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

// renderAdaptationSet renders one group for either document; only the
// addressing each Representation carries tells the two apart.
func renderAdaptationSet(
	in api.ManifestInput, span periodSpan, group adaptationSet, buildTemplate segmentTemplateBuilder,
) (*mpd.AdaptationSetType, error) {
	mimeType := "video/mp4"
	if group.kind == paramsets.KindAudio {
		mimeType = "audio/mp4"
	}

	set := mpd.NewAdaptationSetWithParams(string(group.kind), mimeType, true, 1)
	// mimeType is a DASH common attribute. It may be stated on the
	// AdaptationSet or on its Representations, but not at both levels. The
	// representation constructors below need it for every track, so keep the
	// per-Representation value and clear the constructor's duplicate here.
	// DASH-IF's MPEG-DASH Schematron enforces this independently.
	set.MimeType = ""
	// @lang is written only when the operator stated one. It is omitted rather
	// than filled with a placeholder for the same reason HLS's LANGUAGE is: a
	// stand-in for a fact nobody has is a claim, and "und" is the claim a
	// conformance run already refused on the other protocol. The library omits an
	// empty attribute, so this line is the whole of it.
	set.Lang = group.language

	for _, ref := range group.tracks {
		representation, err := renderRepresentation(in, span, group.kind, ref, buildTemplate)
		if err != nil {
			return nil, err
		}
		set.Representations = append(set.Representations, representation)
	}
	return set, nil
}

// renderRepresentation is the one derivation of what a Representation is. The
// codec string, the resolution, the frame rate and the declared or nominal
// bandwidth are stated here for both documents, because the two describe one
// packaging and must never disagree about a Representation — the reasoning
// that once kept two identical copies of this switch in step is exactly the
// reasoning for there being one.
func renderRepresentation(
	in api.ManifestInput, span periodSpan, kind paramsets.TrackKind, ref api.InitRef,
	buildTemplate segmentTemplateBuilder,
) (*mpd.RepresentationType, error) {
	var (
		representation *mpd.RepresentationType
		// The template's timescale is the track's own media timescale — the one its
		// mdhd declares and its tfdt counts in. Video counts in the Configuration's
		// timescale by definition (TIME-2); audio keeps its sample rate.
		trackTimescale = span.Grid.Timescale
	)

	switch kind {
	case paramsets.KindVideo:
		codec, err := paramsets.VideoCodecString(ref.ParamSets)
		if err != nil {
			return nil, fmt.Errorf("dash: describing track %s: %w", ref.Track, err)
		}
		width, height, err := paramsets.VideoDimensions(ref.ParamSets)
		if err != nil {
			return nil, fmt.Errorf("dash: describing track %s: %w", ref.Track, err)
		}
		representation = mpd.NewVideoRepresentation(
			string(ref.Track), codec, "video/mp4", frameRate(span.Grid.FrameRate),
			bandwidthOf(in, span, ref, timing.NominalVideoBandwidth(width, height, span.Grid.FrameRate)), width, height)

	case paramsets.KindAudio:
		codec, rate, channels, err := paramsets.AudioCodecString(ref.ParamSets)
		if err != nil {
			return nil, fmt.Errorf("dash: describing track %s: %w", ref.Track, err)
		}
		representation = mpd.NewAudioRepresentation(
			string(ref.Track), codec, "audio/mp4",
			bandwidthOf(in, span, ref, timing.NominalAudioBandwidth(channels)), rate)
		trackTimescale = int64(rate)

	default:
		return nil, fmt.Errorf("dash: track %s has kind %q, which has no representation", ref.Track, kind)
	}

	template, err := buildTemplate(span, trackTimescale, ref)
	if err != nil {
		return nil, fmt.Errorf("dash: addressing track %s: %w", ref.Track, err)
	}
	representation.SegmentTemplate = template
	return representation, nil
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
	if !span.Current {
		return declared
	}
	return max(declared, in.MeasuredPeak[ref.Track], in.MeasuredAverage[ref.Track])
}

// frameRate renders a rate the way DASH spells one: "25" when the denominator is
// one, "30000/1001" otherwise.
func frameRate(rate api.Rational) string {
	if rate.Den <= 1 {
		return fmt.Sprintf("%d", rate.Num)
	}
	return fmt.Sprintf("%d/%d", rate.Num, rate.Den)
}
