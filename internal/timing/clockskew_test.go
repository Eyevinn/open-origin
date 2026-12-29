package timing

import (
	"fmt"
	"testing"
	"time"
)

// TestASkewedClockIsLetDriftAndNeverReanchored pins TIME-5's refusal to correct a
// drifting clock (ADR-0008's 2026-10-12 addendum; dev-980): a source clock at ±1500
// ppm for two hours drifts 10.8 s from its arrivals, far past the margin the drift
// half of `anomalous` judges by, and the stage opens no Interval for it.
//
// This is the behaviour as it is, and an accepted departure from TIME-5 (its
// REQUIREMENTS.md note, dev-1065): the row asks for a fast or slow clock to be
// detected, and the stage instead lets a fast clock lead until the pacer refuses
// it at MaxLead and a slow one lag until its positions pass the packager's
// grace. The skew gauge (runbook A16) is the detection, and no estimator returns
// (removed in dev-955). Were one ever built, this test would change with it.
//
// What holds it is the step arm, which returns before the drift is read whenever
// a unit continues its track by about one frame. No test held that arm against
// a skewed clock: re-adding dev-609's offset bound — a small step falls through to
// the drift judgement once its offset passes d — failed only the burst-delivery
// tests, and the +1 % fixture asks for at least one boundary with no upper bound.
// A periodic re-anchor on a skewed clock would have returned silently.
//
// Unpaced, because the property is the classifier's and a fast clock's lead is
// inside the pacer's 30 s bound at two hours anyway (TIME-5, defaultlead_test.go).
func TestASkewedClockIsLetDriftAndNeverReanchored(t *testing.T) {
	t.Parallel()
	const frames = 2 * 60 * 60 * 25 // two hours at 25 fps

	options := videoOnly()
	options.Classification = ladderPolicy()
	d := time.Duration(options.SegmentDuration) * time.Second / time.Duration(VideoTimescale)

	for _, ppm := range []float64{+1500, -1500} {
		t.Run(fmt.Sprintf("%+.0f ppm", ppm), func(t *testing.T) {
			units := skewedVideoUnits(frames, ppm)

			// The fixture has to reach the regime it claims: by its last unit the
			// source clock has drifted past one segment from the arrivals, the
			// drift half's margin, so only the step arm stands between the stage
			// and a re-anchor.
			first, last := units[0], units[len(units)-1]
			source := time.Duration(last.DTS-first.DTS) * time.Second / time.Duration(MPEG2TSTimescale)
			if drifted := source - last.ArrivalTS.Sub(first.ArrivalTS); drifted.Abs() <= d {
				t.Fatalf("two hours at %+.0f ppm drift %v, inside one segment (%v); the fixture "+
					"never drifts far enough to test anything", ppm, drifted, d)
			}

			placed := runStage(t, units, options)

			if len(placed) == 0 {
				t.Fatal("the stage placed nothing, so nothing here was tested")
			}
			if len(placed) != frames {
				t.Errorf("the stage placed %d of %d units; a skewed clock loses nothing at the stage",
					len(placed), frames)
			}
			boundaries := 0
			for _, unit := range placed {
				if unit.Boundary {
					boundaries++
				}
			}
			if boundaries != 0 {
				t.Errorf("a clock at %+.0f ppm opened %d Intervals in two hours, want none: TIME-5's "+
					"drift is accepted, not corrected by re-anchoring (ADR-0008, 2026-10-12)",
					ppm, boundaries)
			}
		})
	}
}
