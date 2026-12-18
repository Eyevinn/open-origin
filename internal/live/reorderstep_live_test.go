//go:build live

package live

import (
	"fmt"
	"testing"
	"time"
)

// reorderStepDocument is one input, one rendition with audio, on the arrival
// anchor: the shape of #2019.
const reorderStepDocument = `listeners: {
	control: {host: "127.0.0.1", port: @CONTROL_PORT@}
	public: {host: "127.0.0.1", port: @PUBLIC_PORT@}
}
logging: {handler: "text", level: "info", utc: true}
node: role: "all-in-one"
node: timingInvariants: true
channels: reorderstep: {
	inputs: {
		hi: {address: {transport: "udp", host: "127.0.0.1", port: @INPUT_HI_PORT@}, tracks: [{name: "v1080", kind: "video", bandwidth: 3000000}, {name: "a-main", kind: "audio", bandwidth: 128000, language: "en"}]}
	}
	segmentDuration: "2s"
	chunkDuration: "500ms"
	window: "20s"
	startPolicy: "strict"
}
`

// TestAReorderedFeedSteppedMidGOPOpensNoPositionBack is #2034, the live lane
// of #2019: one leg, libx264 with two B-frames, its video stepped 80 ms
// forward (two frames, the oracle's +7200 on 90 kHz) at a P frame mid-GOP,
// jitter 0. The audio is not stepped, where #2019's oracle shape stepped it
// too. Video stepped apart from its audio is outside the input contract (C11,
// docs/timing/predicates.md); the lane keeps the shape (user on #2034,
// 2026-11-16), and holds E1 because E1 applies to every input, in the contract
// or out of it.
//
// The step moves the GOP's tail past the boundary its next IDR opens before
// that IDR arrives: the last mini-GOP's P frame presents past it and its two
// B-frames before it. Placed by PTS on the arrival anchor, the P opens the next
// position and the B-frames go back to the one before: the stage breaks E1
// (a track's position goes back on one anchor). Unreordered, the tail crosses
// in order and nothing goes back.
//
// What the lane asserts is what the oracle asserts there: the step opens no
// position back (E1 never broken): the stage refuses the B-frames behind their
// P on StageEdge rather than place them a position back (#2019, #2123). That
// refusal and the step's other costs are declared as the user decided them on
// #2034 (2026-11-16): the refusal (2 units of v1080) is required at the
// re-anchor; the step re-anchors the channel exactly once; the re-anchor's
// discards (15 units of a-main on base) are bounded by it; and the packager's
// loss on v1080 (69 units on base: the stepped GOP from the step on, and the
// next position whole, which the tail opened off a sync sample) is any amount,
// the forward step's loss of up to two video positions ADR-0008's #1156
// correction accepts (#2040).
//
// The timing declaration is the edge's, summed over tracks and over the
// channel's start, so the lane holds each track's part itself (user on #2034,
// 2026-11-16): v1080's refusals after the channel started are above zero, and
// a-main's are zero.
func TestAReorderedFeedSteppedMidGOPOpensNoPositionBack(t *testing.T) {
	t.Parallel()
	const (
		d      = 2 * time.Second
		frame  = 40 * time.Millisecond
		gop    = 50
		stepAt = 6*gop + 1 + 3*10 // a P frame in the seventh GOP, nineteen packets before its IDR
		settle = 3                // segments after the step's GOP closes
	)
	h := newHarnessFromBody(t, "reorderstep", []byte(reorderStepDocument), feedChoice{coldStart: true})
	h.expectsReanchors("reorderstep", 1, "timeline step", requiredAtEvents, "the 80 ms step is a jump, which "+
		"re-anchors at its next IDR (ADR-0008; user on #2034, 2026-11-16)")
	h.expectsReanchorDiscards(boundedByEvents, "the step's re-anchor discards the units no Interval can place, "+
		"15 of a-main on base (user on #2034, 2026-11-16)")
	h.expectsTruncationDiscards(anyAmount, "a forward step of two frames mid-GOP loses up to two positions of "+
		"video, 69 units of v1080 on base (ADR-0008's #1156 correction, #2040; user on #2034, 2026-11-16)")
	h.declareDiscards("timing", eachReanchor, requiredAtEvents, "the stage refuses the B-frames behind their P "+
		"the step carries across a boundary (#2019, #2123): 2 units of v1080 (user on #2034, 2026-11-16)")
	h.startLadderSenders(ladderLeg{input: "hi", size: "640x360", audio: true, bframes: 2,
		step: 2 * frame, stepAt: stepAt})
	waitForLiveChannel(t, h, "reorderstep", "v1080", "a-main")
	h.WaitFor(stepAt*frame+settle*d+15*time.Second, fmt.Sprintf("%d segments past the step", settle), func() (bool, string, error) {
		sent := len(h.taps["hi"].videoPTS())
		return sent >= stepAt+gop+settle*gop, fmt.Sprintf("hi %d frames", sent), nil
	})
	body, err := h.metrics()
	if err != nil {
		t.Fatalf("metrics: %v", err)
	}
	if got := ParseMetrics(body)[`open_origin_timing_invariant_violations_total{channel="reorderstep",invariant="E1"}`]; got != 0 {
		t.Errorf("the stage broke E1 %v times, want never: the step opens no position back (#2019)", got)
	}
	for _, track := range []struct {
		name    string
		refused bool
	}{{"v1080", true}, {"a-main", false}} {
		series := `open_origin_dropped_units_total{channel="reorderstep",edge="timing",track="` + track.name + `"}`
		start, published := h.timingAtStart(series)
		if !published {
			t.Fatalf("channel reorderstep never published a segment of its own media")
		}
		if after := ParseMetrics(body)[series] - start; track.refused && after <= 0 {
			t.Errorf("%s: %v units refused on the timing edge after the channel started, want above 0: the stage "+
				"refuses the B-frames behind their P (#2019, #2123)", track.name, after)
		} else if !track.refused && after != 0 {
			t.Errorf("%s: %v units refused on the timing edge after the channel started, want none: the step "+
				"refuses only video", track.name, after)
		}
	}
}
