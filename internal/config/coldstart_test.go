package config

import (
	"slices"
	"strings"
	"testing"

	"github.com/Eyevinn/open-origin/internal/slate"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// GEN-5's declaration rule, read as tests against the two functions that hold
// it: which codecs a channel may declare and still be on air before its first
// ingest, and which coded sizes the one video codec with a size rule accepts.
//
// The last test imports internal/slate, which nothing else in this package does
// and nothing in this package's non-test code may. It is the price of restating
// hi265's rule here instead of reaching for it: a restated rule that drifts from
// its original is worse than no rule, so the two are put side by side and asked
// the same questions.

// TestEveryColdStartCodecIsOneTheSchemaOffers keeps the two vocabularies from
// parting. ColdStartCodecs names a subset of what an operator may write in the
// document, and a name in it that the schema does not offer would be a promise
// the loader makes and CUE refuses one line earlier — reported as a mistyped
// codec against a closed disjunction, with nothing pointing here.
func TestEveryColdStartCodecIsOneTheSchemaOffers(t *testing.T) {
	vocabulary := Codecs()
	for kind, codecs := range ColdStartCodecs() {
		for _, codec := range codecs {
			carries, known := vocabulary[codec]
			if !known {
				t.Errorf("cold start offers %q for %s tracks, and the schema has no such codec", codec, kind)
				continue
			}
			if carries != kind {
				t.Errorf("cold start offers %q for %s tracks, and it is %s codec", codec, kind, article(carries))
			}
		}
	}
}

// TestAChannelMayDeclareItsFormatAsHEVC is GEN-2 reaching GEN-5: the one
// behaviour change a channel document can see from this build gaining an HEVC
// slate backend.
//
// The negative case beside it is the point of the positive one. A build that
// admitted every codec would pass the first assertion and be exactly the failure
// the rule exists to prevent — a channel on air under a Configuration whose
// slate no client can decode.
func TestAChannelMayDeclareItsFormatAsHEVC(t *testing.T) {
	for _, declared := range []struct {
		codec string
		kind  string
		want  bool
	}{
		{codec: "hevc", kind: "video", want: true},
		{codec: "avc", kind: "video", want: true},
		{codec: "", kind: "video", want: true},
		{codec: "aac", kind: "audio", want: true},
		{codec: "eac3", kind: "audio", want: false},
		{codec: "ac3", kind: "audio", want: false},
	} {
		t.Run(declared.kind+"/"+declared.codec, func(t *testing.T) {
			channel := declaringChannel(declared.kind, declared.codec)
			if got := channel.DeclaresFormat(); got != declared.want {
				t.Errorf("a channel declaring codec %q on its %s track reports DeclaresFormat %v, want %v",
					declared.codec, declared.kind, got, declared.want)
			}

			errs := checkColdStart(channel, "")
			if refused := len(errs) > 0; refused == declared.want {
				t.Errorf("checkColdStart returned %v for codec %q, which disagrees with "+
					"DeclaresFormat; the loader and the sink would then disagree about whether "+
					"this channel goes on air before its first ingest", errs, declared.codec)
			}
		})
	}
}

// declaringChannel is a channel with the whole of its format declared, whose
// track of the given kind carries the given codec. The other track always
// carries one this build can synthesise, so a refusal names the track under test
// and no other.
func declaringChannel(kind, codec string) ChannelConfig {
	video := Track{Name: "v720", Kind: "video", Bandwidth: 3_000_000, Resolution: "1280x720"}
	audio := Track{Name: "a-main", Kind: "audio", Bandwidth: 128_000, Channels: 2}
	if kind == "audio" {
		audio.Codec = codec
	} else {
		video.Codec = codec
	}
	return ChannelConfig{
		FrameRate: "25",
		Inputs:    map[string]Input{"main": {Tracks: []Track{video, audio}}},
	}
}

// TestTheLoaderAndTheEncoderRefuseTheSameHEVCSizes holds this package's restated
// coding-block rule against the library that owns it.
//
// Both are asked about the same sizes, and a disagreement in either direction is
// a failure. A size the loader accepts and hi265 refuses is a channel that
// passes validation and then dies at its first cold start, which is the failure
// this clause was added to prevent. A size the loader refuses and hi265 accepts
// is worse in the way that is harder to notice: a document an operator cannot
// load for a reason that is not true.
//
// The sizes are chosen to cover both dimensions independently and both sides of
// the boundary, including a 4:2:0-legal even size that is still not a multiple
// of 8 — because the constraint is the minimum coding block and not chroma
// subsampling, and a test that only used odd numbers would pass against the
// wrong rule.
func TestTheLoaderAndTheEncoderRefuseTheSameHEVCSizes(t *testing.T) {
	rate := api.Rational{Num: 25, Den: 1}
	for _, resolution := range []string{
		"1280x720", "1920x1080", "640x360", "1366x768", "1280x722", "1282x720", "1281x721", "8x8",
	} {
		t.Run(resolution, func(t *testing.T) {
			refusal := hevcCodedSize(resolution)

			width, height, _ := strings.Cut(resolution, "x")
			w, h := atoiOrZero(width), atoiOrZero(height)
			_, err := slate.SynthesiseHEVC(w, h, rate)

			switch {
			case refusal == "" && err != nil:
				t.Errorf("the loader accepts %s and the encoder refuses it (%v); this channel "+
					"validates and then cannot go on air", resolution, err)
			case refusal != "" && err == nil:
				t.Errorf("the loader refuses %s (%q) and the encoder codes it; this document "+
					"cannot be loaded for a reason that is not true", resolution, refusal)
			}
		})
	}
}

// TestAnHEVCSizeRefusalNamesTheNumberToTypeInstead: the message is the whole
// value of refusing at load rather than at the first cold start, so it is
// asserted rather than left to a reviewer.
func TestAnHEVCSizeRefusalNamesTheNumberToTypeInstead(t *testing.T) {
	refusal := hevcCodedSize("1366x768")
	for _, want := range []string{"1366x768", "1368x768", "multiple of 8"} {
		if !strings.Contains(refusal, want) {
			t.Errorf("the refusal %q does not say %q", refusal, want)
		}
	}
	if got := hevcCodedSize("1280x720"); got != "" {
		t.Errorf("1280x720 was refused with %q, and it is a multiple of 8 in both dimensions", got)
	}
	// A resolution the schema's own pattern has already refused gets nothing to
	// say here: two messages about one field would be this rule guessing at
	// which half was mistyped.
	for _, malformed := range []string{"", "720p", "1280x", "x720", "1280x0"} {
		if got := hevcCodedSize(malformed); got != "" {
			t.Errorf("%q was refused by the coding-size rule with %q, and it is the schema "+
				"pattern's refusal to make", malformed, got)
		}
	}
}

// TestTheCodecRefusalOffersEveryCodecItCould is the message half of the shape
// change: a kind with two synthesisable codecs has to offer both, or an operator
// reading "avc is the video codec it can" would conclude HEVC is still refused.
func TestTheCodecRefusalOffersEveryCodecItCould(t *testing.T) {
	for _, list := range []struct {
		items []string
		want  string
	}{
		{items: nil, want: "there is no"},
		{items: []string{"aac"}, want: `"aac" is`},
		{items: []string{"avc", "hevc"}, want: `"avc" and "hevc" are`},
		{items: []string{"a", "b", "c"}, want: `"a", "b" and "c" are`},
	} {
		if got := quotedList(list.items); got != list.want {
			t.Errorf("quotedList(%v) = %q, want %q", list.items, got, list.want)
		}
	}

	channel := declaringChannel("audio", "ac3")
	errs := checkColdStart(channel, "")
	if len(errs) != 1 {
		t.Fatalf("a channel declaring ac3 audio produced %d refusals, want 1", len(errs))
	}
	for _, offered := range ColdStartCodecs()["audio"] {
		if !strings.Contains(errs[0].Msg, offered) {
			t.Errorf("the refusal %q does not offer %q, which this build can synthesise",
				errs[0].Msg, offered)
		}
	}
	if slices.Contains(strings.Fields(errs[0].Msg), "hevc") {
		t.Errorf("the refusal %q offers a video codec to an audio track", errs[0].Msg)
	}
}

// atoiOrZero is the test's own reading of a dimension, deliberately not the
// production parser: a helper that shared the parser would agree with it about a
// malformed size by construction.
func atoiOrZero(s string) int {
	n := 0
	for _, r := range s {
		if r < '0' || r > '9' {
			return 0
		}
		n = n*10 + int(r-'0')
	}
	return n
}
