//go:build live

package live

import (
	"fmt"
	"regexp"
	"strings"
	"testing"
	"time"
)

// Concern: a leg outside the band is alarmed, not arbitrated (#1262 criteria 3
// and 4), on a real two-rendition feed.

// outOfBandWarning is the WARN line the timing stage writes once when a leg
// other than the reference leaves the band (#1262).
const outOfBandWarning = "a rendition's keyframes do not open the positions the channel's map gives them"

// outOfBandLine is that line for one track, and when the node wrote it.
func outOfBandLine(track string) *regexp.Regexp {
	return regexp.MustCompile(`(?m)^time=(\S+) level=WARN .*` + regexp.QuoteMeta(outOfBandWarning) + `.* track=` + regexp.QuoteMeta(track) + `\b.*$`)
}

// TestALegOutsideTheBandIsAlarmedNotArbitrated is #1262's criteria 3 and 4 on
// the two-encoder ladder (#1255): hi, the channel's reference video (v1080,
// the first declared), and lo, another encoder stamping its own timeline,
// each jittering ±1 ms on its own seed. A reference stamped ±1 ms on a
// millisecond clock moves the map now and then by itself (the cut rule's
// judgement on one frame, #1101; on seed 1262 at its keyframes 10, 14, 22,
// 24 and 44 s in).
//
// This lane reaches #1450's mechanism, a leg released from the hold past the
// band after the reference moves the map, only now and then (#1449's run at
// c41bed7c did), so it does not prove that fix; the timing stage's unit rows
// do. lo arrives a lag after the instant its units map to that no re-anchor
// changes: its start after hi's, plus how far into its position hi's
// anchoring keyframe arrived, which a re-anchor on hi's own jitter keeps. The
// bypass needs about 3 s of it (the lane's own streams replayed through the
// stage), and a lo that late from its start is held from its first unit, its
// parameter sets read as a run only the reference may act on, until hi next
// moves the map, 8.5 s in or later, against the strict start's ten seconds:
// lo started 4.2 s behind hi failed the channel in every outside arm (#1459).
//
// Outside the band: lo starts 10 ms late, inside the band, so its keyframes
// open their positions and it is placed there (decision 1 of 2026-10-28 on
// PR #1449: a rendition off the grid from its first segment is the sink's
// PKG-6 stop, not this), and steps at its 150th frame, one of its keyframes.
// Not on time to start with: lo shares hi's timestamp origin, and a first
// keyframe stamped 1 ms early maps below the channel's first Interval and
// takes its GOP with it (#1451). The band is a frame late and half a frame
// early (decisions 2 of 2026-10-28 on PR #1449 and its revision on #1262 the
// same day: the packager moves a position's presentation by at most half a
// frame, decision 28), so each arm sits clear of its edge and of ±1 ms:
//
//   - late, 40 ms more, to 50 ms on 40 ms frames (not 60 ms: there lo's
//     frames sit half a frame off the lattice, where ±1 ms flips them from one
//     side to the other and the noise estimator warns). From the step the
//     frame before each keyframe sits 10 ms past the boundary, so each
//     position opens on a frame the packager drops whole. The stepped
//     keyframe still opens its position, the next is the first whose position
//     lo had already opened. The frame lo stamps past the boundary before it
//     is placed, and the packager drops it once: at most
//     floor(50 ms / 40 ms) = 1 unit of lo.
//   - early, 35 ms back, to 25 ms early (not a whole frame back, which would
//     stamp the keyframe on the frame before it). From the step each keyframe
//     sits in the position before its boundary, and the frame after it opens
//     the position off a sync sample. The stepped keyframe lands in a position
//     lo opened on a keyframe, as a scene cut does, so the next is the first
//     that shows the departure, and the GOP between, one position of lo, is
//     placed and the packager drops it once.
//
// Only the reference moves the map (decision O1 of 2026-10-28): every Interval
// the channel opens is anchored on one of hi's keyframes, none on lo's,
// whatever order the legs' units arrive in.
// One WARN names lo within one segment of the first keyframe that shows the
// departure, as the leg is held a segment from there ("persistently", one
// segment duration), so the line comes about two segments after the step; the
// bound adds half a segment for the delivery. lo's media is refused and
// counted on fluxpackr_units_unanchorable_total (A26), the filler covers its
// positions, and hi loses nothing: no position of it filled, no unit dropped
// by the packager (decision 3).
//
// Inside the band, 30 ms late from the start, lo's keyframes open their
// positions (the frame before each sits 10 ms before the boundary): no WARN,
// nothing refused, nothing filled on either leg, no Interval on lo
// (criterion 4). The teardown sweep holds every arm to every other counter and
// WARN line.
//
// The rig's start is #1448's: lo starts once the channel places hi's video.
func TestALegOutsideTheBandIsAlarmedNotArbitrated(t *testing.T) {
	t.Parallel()
	const (
		d      = 2 * time.Second
		frame  = 40 * time.Millisecond
		settle = 4                     // segments after the WARN, or after lo is on air, over which nothing else may move
		onset  = 10 * time.Millisecond // lo's offset before its step, inside the band
		stepAt = 150                   // lo's video packet that steps, a keyframe three segments in
		gop    = 50                    // the harness encoders' keyframe cadence, in frames
		jitter = 2                     // ms an anchor may sit off hi's keyframe lattice: its own ±1 and hi's first frame's
	)
	metric := func(h *Harness, name, track string) float64 {
		body, err := h.metrics()
		if err != nil {
			t.Fatalf("metrics: %v", err)
		}
		return ParseMetrics(body)[fmt.Sprintf(`%s{channel="twoencoders",track=%q}`, name, track)]
	}
	// reanchoredOnHi is decision O1 read off the timeline: every Interval the
	// channel opened is anchored on a keyframe of hi, which keys every gop'th
	// frame from its first, and none on lo's, which sit at least 8 ms off
	// them. It returns the channel's re-anchors.
	reanchoredOnHi := func(t *testing.T, h *Harness) float64 {
		body, err := h.metrics()
		if err != nil {
			t.Fatalf("metrics: %v", err)
		}
		hi := h.taps["hi"].videoPTS()
		if len(hi) == 0 {
			t.Fatal("the hi tap saw no video")
		}
		const tick = 90 // 90 kHz ticks per millisecond
		key := int64(gop*frame/time.Millisecond) * tick
		for _, interval := range openedIntervals(t, h, "twoencoders") {
			if interval.Timescale <= 0 {
				t.Fatalf("an Interval anchored at %v in a Configuration with no timescale", interval.Anchor)
			}
			off := (interval.Anchor.PTS*90000/interval.Timescale - hi[0]) % key
			if off > key/2 {
				off -= key
			} else if off < -key/2 {
				off += key
			}
			if off < -jitter*tick || off > jitter*tick {
				t.Errorf("an Interval opened at %s anchored %.1f ms off hi's keyframes, want within %d ms: only "+
					"the reference moves the map (decision O1)", interval.Logged.Format(time.RFC3339Nano),
					float64(off)/tick, jitter)
			}
		}
		return reanchorsOf(ParseMetrics(body), "twoencoders")
	}
	start := func(t *testing.T, offset, step time.Duration) *Harness {
		h := newHarnessFromBody(t, "twoencoders", []byte(twoLegLadderDocument), feedChoice{coldStart: true})
		h.expectsReanchors("twoencoders", 0, "judged jump on hi", anyAmount, jitterReanchors+": hi is sent with "+
			"jitter 1, and the arms re-anchored 1 to 2 times in the survey of #1674, each held to hi's keyframes below")
		h.startLadderSenders(ladderLeg{input: "hi", size: "640x360", audio: true, jitter: 1, seed: 1262})
		h.WaitFor(15*time.Second, "the channel placing the hi leg's video, so it anchored on hi", func() (bool, string, error) {
			body, err := h.metrics()
			if err != nil {
				return false, err.Error(), nil
			}
			_, placed := ParseMetrics(body)[`fluxpackr_ingest_clock_skew_seconds{channel="twoencoders",track="v1080"}`]
			return placed, string(body), nil
		})
		h.startLadderSenders(ladderLeg{input: "lo", size: "320x180", offset: offset, jitter: 1, seed: 1106, step: step, stepAt: stepAt})
		hi, _ := h.taps["hi"].returnedAt()
		if lo, ok := h.taps["lo"].returnedAt(); ok {
			t.Logf("lo's first datagram came %s after hi's", lo.Sub(hi))
		}
		return h
	}

	for _, arm := range []struct {
		name   string
		step   time.Duration // lo's step at stepAt, from onset
		why    string        // how lo leaves the band
		placed string        // what lo places before the keyframe that shows it left
		bound  float64       // the most of that the packager drops
	}{
		{"outside the band, late", 40 * time.Millisecond,
			"lo steps to 50 ms late, a frame of its own or more, so its keyframes open no position (#1262)",
			"the frames lo stamps past the boundary", float64(50 * time.Millisecond / frame)},
		{"outside the band, early", -35 * time.Millisecond,
			"lo steps to 25 ms early, more than half a frame, so its keyframes open no position (#1262)",
			"the GOP after lo's first keyframe in the position before its boundary, taken for a scene cut,", float64(d / frame)},
	} {
		t.Run(arm.name, func(t *testing.T) {
			h := start(t, onset, arm.step)
			h.expectsWarning(outOfBandWarning, arm.why)
			h.expectsCounterToMove("fluxpackr_units_unanchorable_total",
				"lo's media is refused outside the band and counted on A26 (#1262, decision O3)")
			h.expectsDiscards("packager", arm.placed+" before the keyframe that shows lo left the band open a "+
				"position off a sync sample, and the packager drops them (loseHead) before the stage can know; "+
				"asserted below (#1262, decision 3 of 2026-10-28 on PR #1449)")
			var warned time.Time
			h.WaitFor(stepAt*frame+5*d, "one WARN naming v540", func() (bool, string, error) {
				log := processText(h.node)
				match := outOfBandLine("v540").FindStringSubmatch(log)
				if match == nil {
					return false, log, nil
				}
				instant, err := time.Parse("2006-01-02T15:04:05.999Z", match[1])
				warned = instant
				return true, match[0], err
			})
			first, ok := h.taps["lo"].returnedAt()
			if !ok {
				t.Fatal("the lo tap saw no datagram")
			}
			// -re paces lo at its frame rate from its first datagram.
			stepped := first.Add(stepAt * frame)
			if after, bound := warned.Sub(stepped), 2*d+d/2; after > bound {
				t.Errorf("the WARN came %s after lo stepped, want within %s: one segment after its keyframe after the step", after, bound)
			} else {
				t.Logf("the WARN came %s after lo stepped", after)
			}
			h.WaitFor(settle*d+5*time.Second, "lo's positions filled and its media counted", func() (bool, string, error) {
				filled, refused := metric(h, "fluxpackr_segments_filled_total", "v540"), metric(h, "fluxpackr_units_unanchorable_total", "v540")
				return filled >= settle && refused > 0, fmt.Sprintf("v540 filled %v, refused %v", filled, refused), nil
			})
			if n := strings.Count(processText(h.node), outOfBandWarning); n != 1 {
				t.Errorf("the node wrote the WARN %d times, want once while lo stays outside the band", n)
			}
			if got := metric(h, "fluxpackr_units_unanchorable_total", "v1080"); got != 0 {
				t.Errorf("v1080 had %v units refused, want none: only the leg outside the band loses media", got)
			}
			if got := metric(h, "fluxpackr_segments_filled_total", "v1080"); got != 0 {
				t.Errorf("v1080 had %v positions filled, want none", got)
			}
			t.Logf("the channel re-anchored %v times", reanchoredOnHi(t, h))
			dropped := func(track string) float64 {
				body, err := h.metrics()
				if err != nil {
					t.Fatalf("metrics: %v", err)
				}
				return ParseMetrics(body)[fmt.Sprintf(`fluxpackr_dropped_units_total{channel="twoencoders",edge="packager",track=%q}`, track)]
			}
			if got := dropped("v540"); got > arm.bound {
				t.Errorf("the packager dropped %v units of v540, want at most %v: %s before the keyframe that shows "+
					"the departure, once", got, arm.bound, arm.placed)
			} else {
				t.Logf("the packager dropped %v units of v540", got)
			}
			if got := dropped("v1080"); got != 0 {
				t.Errorf("the packager dropped %v units of v1080, want none", got)
			}
		})
	}

	t.Run("inside the band", func(t *testing.T) {
		h := start(t, 30*time.Millisecond, 0)
		waitForLiveChannel(t, h, "twoencoders", "v1080", "v540", "a-main")
		h.WaitFor(settle*d+5*time.Second, fmt.Sprintf("%d segments on air", settle), func() (bool, string, error) {
			lo := len(h.taps["lo"].videoPTS())
			return time.Duration(lo)*frame >= settle*d+d, fmt.Sprintf("lo %d frames", lo), nil
		})
		for _, track := range []string{"v1080", "v540"} {
			if got := metric(h, "fluxpackr_segments_filled_total", track); got != 0 {
				t.Errorf("%s had %v positions filled, want none: inside the band nothing is lost", track, got)
			}
		}
		t.Logf("the channel re-anchored %v times", reanchoredOnHi(t, h))
		if strings.Contains(processText(h.node), outOfBandWarning) {
			t.Error("the node warned that a leg left the band, 30 ms late: its keyframes still open their positions")
		}
	})
}
