package live

import (
	"fmt"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"testing"
)

// The feed's video encoder is a choice made at run time, and this file is the
// third untagged half of internal/live alongside config_test.go and
// probe_test.go: the choice is pure, so it is unit-tested in `make check`,
// while the ffmpeg process that acts on it belongs to the `live` build tag.
//
// The lane runs on developer Macs, where VideoToolbox is the hardware encoder
// and the media engine is idle while the cores are busy. Every live scenario
// runs three encodes at once (the ladder's legs) and LIVE_PARALLEL lets four
// harnesses run beside each other, so twelve concurrent software encodes
// compete with the node whose timing the lane is trying to measure — the
// contention the Makefile's LIVE_PARALLEL default already documents. Moving
// them onto the media engine leaves the cores to the subject.
//
// The flag sets are not translations of each other, which is why this is a
// choice of set rather than a substitution of one flag. `-preset`, `-tune`,
// `-keyint_min` and `-sc_threshold` are x264's private options; ffmpeg does not
// silently ignore them for another encoder, it refuses the command outright
// with "Unrecognized option 'preset'" and exits before a frame is produced. A
// harness that swapped only `-c:v` would wait out its full feed-progress
// deadline and then report a timeout, which says nothing about the encoder.
//
// What the lane actually needs from any of them is three properties, and all
// three deliver them:
//
//   - an IDR every 50 frames, so a 2 s segment at 25 fps has a random-access
//     point on every grid boundary (PKG-6) — libx264 by `-g 50 -keyint_min 50`
//     with scene-cut detection off, VideoToolbox by `-g 50`, which it honours
//     as a hard maximum and does not undercut on a scene change, libx265 by
//     `-g 50`, which ffmpeg hands x265 as keyframeMax, plus
//     `min-keyint=50:scenecut=0:open-gop=0` inside `-x265-params`, because
//     x265's own defaults leave the GOP open — the periodic key frame is then a
//     CRA and not an IDR — and leave the minimum interval at a tenth of the
//     maximum, which a scene cut may take;
//   - no frame reordering, so the live lane's PTS equal its DTS and reorder
//     coverage stays where its fixture is (internal/channel/testdata/
//     capture-bframes.ts, TestAReorderedSegmentsFragmentsDoNotOverlapIn
//     Presentation) rather than varying with the machine — libx264 by
//     `-tune zerolatency`, VideoToolbox by defaulting frame reordering off
//     until `-bf` asks for it, libx265 by its own tune of the same name, which
//     is x265's and not x264's however alike they spell;
//   - real-time pacing — libx264 and libx265 by `-preset ultrafast`,
//     VideoToolbox by `-realtime 1`.
//
// The libx265 set carries a fourth flag the other two have no equivalent of, and
// it is the reason an HEVC filler lane is worth running at all: `weightp=0`.
// x265 enables weighted prediction from the `veryfast` preset upward, so
// ffmpeg's own default `medium` has it set and only `ultrafast` escapes; hi265
// v0.5.0 writes no `pred_weight_table` and so refuses to
// code a P slice against such a picture parameter set at all (ISO/IEC 23008-2
// 7.3.6.1, issue #111). No P-skip is no filler run, so the track goes DEGRADED
// rather than FILLER (#24) — and a lane fed with ffmpeg's defaults would
// exercise the *refusal* path while its name, its log and its green result all
// said it had exercised filler. That is M1's verification method 2, a vacuous
// gate, with the worst possible outcome. The flag costs a little compression
// efficiency and buys the lane its subject back. It is not a tidy-up candidate:
// TestTheHEVCChoiceTurnsWeightedPredictionOff exists so that removing it is red
// rather than quiet.
//
// libx265 is last in the auto order and is meant to be pinned rather than
// chosen: it is a software HEVC encode, several times the cost of the AVC one,
// and the lane's subject is the node rather than the encoder. It is here so an
// operator can point the harness at the HEVC ingest path deliberately
// (LIVE_VIDEO_ENCODER=libx265, DEMUX-13 and PKG-15) and get a feed whose IDRs
// really are on the grid. Measured on ffmpeg 9.0.1 with x265 4.3 before it was
// wired: the full set above gives IDR_N_LP at frames 0, 50 and 100 of a
// 150-frame clip with PTS == DTS throughout and three copies each of VPS, SPS
// and PPS, while `-g 50` on its own gives key frames at 0 and 50 of a 75-frame
// clip and ffmpeg's default `-g` gives one at frame 0.
//
// Measured on macOS 15 (Apple silicon, ffmpeg N-120228) before the choice was
// wired: three concurrent h264_videotoolbox legs at 640x360 / 480x270 /
// 320x180 held keyframes at exactly every 50th frame across ~3000 frames per
// leg, with has_b_frames=0 and PTS == DTS throughout.
//
// The committed captures are deliberately NOT covered by this. They are
// byte-exact fixtures derived by `make fixtures` (internal/channel/gen.go) and
// read by the oracle and by every golden in the tree; deriving them on
// whichever encoder the deriving machine happens to have would make a golden a
// fact about that machine. They stay libx264, pinned, and this choice applies
// only to the live lane's own generated feed.

// videoEncoderVar pins the choice for one run. `auto` (the default) prefers
// VideoToolbox where ffmpeg has it; a named encoder is used or the run fails.
const videoEncoderVar = "LIVE_VIDEO_ENCODER"

const (
	encoderAuto         = "auto"
	encoderVideoToolbox = "h264_videotoolbox"
	encoderX264         = "libx264"
	encoderX265         = "libx265"
)

// preferredEncoders is the auto order: the hardware encoder first, the
// portable one behind it. It is also the list an error names, so adding an
// encoder here is the only edit a third choice needs.
var preferredEncoders = []string{encoderVideoToolbox, encoderX264, encoderX265}

// videoEncoderArgs is the encoder half of one leg's ffmpeg command — the `-c:v`
// and everything that configures it, ending before `-c:a`.
//
// The two sets are kept whole rather than assembled from a shared `-g 50`,
// because what makes them equivalent is the three properties above rather than
// any flag they have in common, and a reader comparing them should see both in
// full.
func videoEncoderArgs(encoder string) []string {
	switch encoder {
	case encoderVideoToolbox:
		return []string{"-c:v", encoderVideoToolbox, "-realtime", "1", "-g", "50"}
	case encoderX264:
		return []string{"-c:v", encoderX264, "-preset", "ultrafast", "-tune", "zerolatency",
			"-g", "50", "-keyint_min", "50", "-sc_threshold", "0"}
	case encoderX265:
		return []string{"-c:v", encoderX265, "-preset", "ultrafast", "-tune", "zerolatency",
			"-g", "50", "-x265-params", "min-keyint=50:scenecut=0:open-gop=0:repeat-headers=1:weightp=0"}
	default:
		return nil
	}
}

// chooseVideoEncoder resolves the request against what ffmpeg reports it can
// encode with.
//
// An explicitly named encoder is never quietly replaced by the other one. The
// lane's reports are evidence, and evidence produced by an encoder the operator
// did not ask for is evidence about the wrong thing — so a pin ffmpeg cannot
// honour is an error naming both what was asked for and what this build has,
// rather than a fallback with a warning nobody reads.
func chooseVideoEncoder(requested string, has func(string) bool) (string, error) {
	if requested == "" {
		requested = encoderAuto
	}
	if requested != encoderAuto {
		if !slices.Contains(preferredEncoders, requested) {
			return "", fmt.Errorf("%s=%q is not one of %s",
				videoEncoderVar, requested, strings.Join(preferredEncoders, ", "))
		}
		if !has(requested) {
			return "", fmt.Errorf("%s=%q but this ffmpeg has no such encoder", videoEncoderVar, requested)
		}
		return requested, nil
	}
	for _, candidate := range preferredEncoders {
		if has(candidate) {
			return candidate, nil
		}
	}
	return "", fmt.Errorf("this ffmpeg has none of %s; the live lane needs one of them "+
		"(a --enable-libx264 or --enable-libx265 build, or macOS for VideoToolbox)",
		strings.Join(preferredEncoders, ", "))
}

// parseEncoders reads the names out of `ffmpeg -encoders`.
//
// The listing is a legend, a `------` rule, and then one encoder per line whose
// second field is the name. Parsing from the rule rather than from the first
// line that looks like an encoder is what keeps a legend row — `.....D =
// Supports direct rendering method 1` — from being read as an encoder named
// "=".
func parseEncoders(listing string) map[string]bool {
	encoders := map[string]bool{}
	body := false
	for line := range strings.SplitSeq(listing, "\n") {
		if !body {
			body = strings.HasPrefix(strings.TrimSpace(line), "------")
			continue
		}
		if fields := strings.Fields(line); len(fields) >= 2 {
			encoders[fields[1]] = true
		}
	}
	return encoders
}

// ffmpegEncoders asks the ffmpeg on PATH once per test binary. A probe that ran
// per leg would fork ffmpeg twelve times a scenario to learn something that
// cannot change during a run.
var ffmpegEncoders = sync.OnceValue(func() map[string]bool {
	out, err := exec.Command("ffmpeg", "-hide_banner", "-encoders").Output()
	if err != nil {
		return map[string]bool{}
	}
	return parseEncoders(string(out))
})

func TestAutoPrefersVideoToolboxWhereFFmpegHasIt(t *testing.T) {
	t.Parallel()

	chosen, err := chooseVideoEncoder(encoderAuto, func(string) bool { return true })
	if err != nil {
		t.Fatalf("auto against an ffmpeg with both encoders: %v", err)
	}
	if chosen != encoderVideoToolbox {
		t.Errorf("auto chose %q, want %q — the hardware encoder is the default on the machines the lane runs on",
			chosen, encoderVideoToolbox)
	}
}

func TestAutoFallsBackToX264WhereVideoToolboxIsAbsent(t *testing.T) {
	t.Parallel()

	chosen, err := chooseVideoEncoder(encoderAuto, func(name string) bool { return name == encoderX264 })
	if err != nil {
		t.Fatalf("auto against a Linux ffmpeg: %v", err)
	}
	if chosen != encoderX264 {
		t.Errorf("auto chose %q, want %q", chosen, encoderX264)
	}
}

func TestAPinnedEncoderThisFFmpegLacksIsRefusedRatherThanSubstituted(t *testing.T) {
	t.Parallel()

	// The substitution this refuses is the dangerous one: VideoToolbox is
	// present, so a fallback would succeed and the run would report itself as
	// the libx264 run that was asked for.
	_, err := chooseVideoEncoder(encoderX264, func(name string) bool { return name == encoderVideoToolbox })
	if err == nil {
		t.Fatal("a pinned encoder ffmpeg does not have was accepted; the run would have recorded evidence from the other one")
	}
	if !strings.Contains(err.Error(), encoderX264) {
		t.Errorf("the error does not name the encoder that was asked for: %v", err)
	}
}

func TestAnEncoderNameTheLaneDoesNotKnowIsRefused(t *testing.T) {
	t.Parallel()

	// has() says yes to everything, so only the name check can reject this —
	// which is the point: an encoder ffmpeg has but videoEncoderArgs carries no
	// flags for would otherwise reach ffmpeg as a bare -c:v with the wrong
	// keyframe cadence, and the lane would measure a feed with no IDR on the
	// grid.
	_, err := chooseVideoEncoder("h264_nvenc", func(string) bool { return true })
	if err == nil {
		t.Fatal("an encoder with no flag set was accepted")
	}
}

func TestNoEncoderPresentNamesEveryChoiceInTheError(t *testing.T) {
	t.Parallel()

	_, err := chooseVideoEncoder(encoderAuto, func(string) bool { return false })
	if err == nil {
		t.Fatal("an ffmpeg with neither encoder was accepted")
	}
	for _, name := range preferredEncoders {
		if !strings.Contains(err.Error(), name) {
			t.Errorf("the error does not name %q, so it does not say what to install: %v", name, err)
		}
	}
}

func TestEveryChoiceCarriesTheFiftyFrameKeyframeCadence(t *testing.T) {
	t.Parallel()

	// The cadence is the one property that silently produces a running-but-wrong
	// feed: without it the encoder still emits, the channel still ingests, and
	// segments simply have no random-access point on their boundary. Every other
	// difference between the two sets fails loudly.
	for _, encoder := range preferredEncoders {
		args := videoEncoderArgs(encoder)
		if len(args) == 0 {
			t.Errorf("%s is offered by chooseVideoEncoder but has no flag set", encoder)
			continue
		}
		if args[0] != "-c:v" || args[1] != encoder {
			t.Errorf("%s: flag set does not open with -c:v %s: %v", encoder, encoder, args)
		}
		if i := slices.Index(args, "-g"); i < 0 || i+1 >= len(args) || args[i+1] != "50" {
			t.Errorf("%s: flag set does not pin -g 50, so IDRs need not land on a 2 s grid boundary: %v",
				encoder, args)
		}
	}
}

func TestTheHEVCChoiceClosesItsGOPWhereMinusGCannotSayIt(t *testing.T) {
	t.Parallel()

	// The test above reads `-g 50` out of every set, and for libx265 that is
	// necessary and not sufficient: `-g` reaches x265 as keyframeMax and nothing
	// else, so x265's own defaults still leave the GOP open — making the
	// periodic key frame a CRA rather than an IDR — and still allow a scene cut
	// to place one off the grid. Both produce a feed that encodes, muxes and
	// ingests, with no random-access point where a segment has to start: the
	// same silently-wrong outcome the cadence check exists to prevent, one layer
	// below the flag it reads.
	args := videoEncoderArgs(encoderX265)
	i := slices.Index(args, "-x265-params")
	if i < 0 || i+1 >= len(args) {
		t.Fatalf("the libx265 set passes no -x265-params, so only keyframeMax is pinned: %v", args)
	}
	for _, pinned := range []string{"min-keyint=50", "scenecut=0", "open-gop=0", "repeat-headers=1"} {
		if !strings.Contains(args[i+1], pinned) {
			t.Errorf("the libx265 set does not pin %s: %q", pinned, args[i+1])
		}
	}
}

func TestTheHEVCChoiceTurnsWeightedPredictionOff(t *testing.T) {
	t.Parallel()

	// This is the flag whose absence produces a green lane that measured the
	// wrong thing, so it is asserted on its own rather than folded into the
	// cadence checks above — those are about where an IDR lands, and this is
	// about whether the channel under test can fill at all.
	//
	// x265 sets weighted prediction from `veryfast` upward and hi265 v0.5.0
	// refuses to code a P-skip against a weighted-pred PPS (#111). An HEVC
	// filler lane on such a feed watches the channel go DEGRADED with every
	// video position marked EXT-X-GAP, and every assertion that only counts
	// filler spans passes with zero of them expected and zero found. The check
	// is written against the value and not merely the key, because
	// `weightp=1` would satisfy a substring search for "weightp".
	args := videoEncoderArgs(encoderX265)
	i := slices.Index(args, "-x265-params")
	if i < 0 || i+1 >= len(args) {
		t.Fatalf("the libx265 set passes no -x265-params: %v", args)
	}
	params := args[i+1]
	if !strings.Contains(params, "weightp=0") {
		t.Fatalf("the libx265 set does not pin weightp=0, so an HEVC channel fed by this lane cannot be filled "+
			"and every filler assertion over it is vacuous (#111): %q", params)
	}
	for _, forbidden := range []string{"weightp=1", "weightp=2"} {
		if strings.Contains(params, forbidden) {
			t.Errorf("the libx265 set pins %s: %q", forbidden, params)
		}
	}
}

func TestTheEncoderProbeAgreesWithThisMachinesFFmpeg(t *testing.T) {
	t.Parallel()

	// parseEncoders is checked above against a listing this file wrote, which
	// proves it parses the shape but not that the shape is real. This runs the
	// probe against the ffmpeg actually on PATH, because the failure it guards
	// is the confident wrong answer: a probe that returned nothing would make
	// chooseVideoEncoder say "this ffmpeg has none of ..." on a machine that has
	// both, which reads as a fact about the build and is a fact about the probe.
	encoders := ffmpegEncoders()

	if _, err := exec.LookPath("ffmpeg"); err != nil {
		if len(encoders) != 0 {
			t.Errorf("no ffmpeg on PATH, but the probe reported %d encoders", len(encoders))
		}
		return
	}
	if len(encoders) == 0 {
		t.Fatal("ffmpeg is on PATH but the probe found no encoders at all; it is not reading the listing")
	}
	// aac is ffmpeg's own encoder and is in every build, so its absence is the
	// probe misreading rather than a build without it.
	if !encoders["aac"] {
		t.Errorf("the probe did not find the aac encoder that every ffmpeg build has; it is misreading the listing")
	}
	if !slices.ContainsFunc(preferredEncoders, func(name string) bool { return encoders[name] }) {
		t.Logf("this ffmpeg has neither %s; the live lane cannot run on this machine",
			strings.Join(preferredEncoders, " nor "))
	}
}

func TestTheEncoderListingIsReadFromBelowItsLegend(t *testing.T) {
	t.Parallel()

	// The legend rows are the trap: ".....D = Supports direct rendering method 1"
	// has a second field too, and a parser that started at line one would report
	// an encoder named "=".
	listing := strings.Join([]string{
		"Encoders:",
		" V..... = Video",
		" .....D = Supports direct rendering method 1",
		" ------",
		" V....D h264_videotoolbox    VideoToolbox H.264 Encoder (codec h264)",
		" V....D libx264              libx264 H.264 / AVC / MPEG-4 AVC (codec h264)",
		" V....D libx265              libx265 H.265 / HEVC (codec hevc)",
		"",
	}, "\n")

	encoders := parseEncoders(listing)
	for _, want := range preferredEncoders {
		if !encoders[want] {
			t.Errorf("parseEncoders did not find %q in the listing", want)
		}
	}
	if encoders["="] {
		t.Error("parseEncoders read a legend row as an encoder")
	}
	if len(encoders) != 3 {
		t.Errorf("parseEncoders found %d encoders, want the 3 below the rule: %v", len(encoders), encoders)
	}
}
