package timing

import (
	"slices"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// The second review of #727: what a concealing release may and may not count.

// TestACoherentStretchThatDidNotCorroborateIsNotCounted: a run of units that
// continue one another but not the last unit placed, held and then concealed
// because its steps did not corroborate (a second gap inside the debounce, a
// rate that changed), is media. Counting every unit of it as a lone outlier
// dropped real content and fired A8.
func TestACoherentStretchThatDidNotCorroborateIsNotCounted(t *testing.T) {
	t.Parallel()
	units := flipFeed(false, nil)
	// From flipAt to flipAt+7 the timeline sits 3 s ahead of its arrivals,
	// with one frame missing among them, so the run's steps do not
	// corroborate and it is concealed as a whole; then the feed carries on.
	for i := flipAt; i < flipAt+8; i++ {
		units[i].PTS += 3 * MPEG2TSTimescale
		units[i].DTS = units[i].PTS
	}
	units = append(units[:flipAt+3:flipAt+3], units[flipAt+4:]...)
	report := &recordingReporter{}
	options := videoOnly()
	options.Classification = issue233Policy()
	options.Report = report
	runStage(t, units, options)
	if got := len(report.implausible); got != 0 {
		t.Errorf("a coherent stretch counted %d units implausible, want none", got)
	}
}

// TestAnOutlierHeldWhenTheInputEndsIsCounted: the stop path releases what the
// stage holds, and it placed a lone outlier positions off and uncounted.
func TestAnOutlierHeldWhenTheInputEndsIsCounted(t *testing.T) {
	t.Parallel()
	units := flipFeed(false, func(u *api.MediaUnit) { u.PTS += 5 * MPEG2TSTimescale; u.DTS = u.PTS })
	got := runFlip(t, units[:flipAt+1], false)
	if got.flipped || got.implausible != 1 {
		t.Errorf("an outlier held at the input's end: emitted %t, counted %d implausible; want it dropped and counted once",
			got.flipped, got.implausible)
	}
}

// TestASingleUnitReDeliveredFromBehindIsNotCounted: one unit sent again from
// 1.5 s back lands on a decode time already placed: an honest duplicate,
// refused one layer down, and no corrupt timestamp.
func TestASingleUnitReDeliveredFromBehindIsNotCounted(t *testing.T) {
	t.Parallel()
	units := flipFeed(false, nil)
	again := units[flipAt-37]
	again.ArrivalTS = units[flipAt].ArrivalTS
	units = append(units[:flipAt:flipAt], append([]api.MediaUnit{again}, units[flipAt:]...)...)
	if got := runFlip(t, units, false); got.implausible != 0 {
		t.Errorf("a unit re-delivered from 1.5 s back counted %d implausible, want none", got.implausible)
	}
}

// TestASingleUnitReDeliveredOnAFractionalRateIsNotCounted is the same
// re-delivery on timelines whose frame duration is no whole number of ticks:
// 59.94 fps on the 90 kHz clock (steps of 1501 and 1502) and 30 fps stamped in
// milliseconds (2970 and 3060). The unit sits on a DTS already placed, though
// it is no whole number of the last step back from the last unit placed. On
// the same feeds a unit whose one timestamp a flip moved back by 2^17 or 2^20
// ticks is still counted once: it sits on no DTS placed.
func TestASingleUnitReDeliveredOnAFractionalRateIsNotCounted(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name    string
		dts     func(n int64) int64
		rate    api.Rational
		segment int64 // in VideoTimescale
		back    int
	}{
		{"59.94fps", func(n int64) int64 { return (n*2*MPEG2TSTimescale*1001/60000 + 1) / 2 },
			api.Rational{Num: 60000, Den: 1001}, 2002 * VideoTimescale / 1000, 90},
		{"30fps-in-ms", func(n int64) int64 { return n * 1000 / 30 * 90 },
			api.Rational{Num: 30, Den: 1}, 2 * VideoTimescale, 45},
	} {
		t.Run(c.name, func(t *testing.T) {
			const base = int64(1) << 32
			fps := float64(c.rate.Num) / float64(c.rate.Den)
			units := make([]api.MediaUnit, 0, 1200)
			for n := range int64(1200) {
				units = append(units, api.MediaUnit{
					TrackID:      "v720",
					PTS:          base + c.dts(n),
					DTS:          base + c.dts(n),
					ArrivalTS:    stageEpoch.Add(time.Duration(float64(n) / fps * float64(time.Second))),
					RandomAccess: n%60 == 0,
				})
			}
			const at = 600
			options := videoOnly()
			options.FrameRate = c.rate
			options.SegmentDuration = c.segment
			for _, shift := range []int64{1 << 17, 1 << 20} {
				flipped := slices.Clone(units)
				flipped[at].DTS -= shift
				flipped[at].PTS = flipped[at].DTS
				flipped[at].Payload = []byte{1}
				if got := runFlipWith(t, flipped, options); got.flipped || got.implausible != 1 {
					t.Errorf("a flip of %d ticks back: emitted %t, counted %d implausible; want it dropped and counted once",
						shift, got.flipped, got.implausible)
				}
			}
			again := units[at-c.back]
			again.ArrivalTS = units[at].ArrivalTS
			units = append(units[:at:at], append([]api.MediaUnit{again}, units[at:]...)...)
			if got := runFlipWith(t, units, options); got.implausible != 0 {
				t.Errorf("a unit re-delivered %d frames back counted %d implausible, want none", c.back, got.implausible)
			}
		})
	}
}

// TestACorruptIDRAtTheStartDoesNotAnchorTheChannel: the first GOP-start IDR,
// with its PTS a segment or more off its DTS, was taken as the anchor before
// any check saw it; the Interval sat that far off its own media, which then
// failed the anchor and re-anchored on the next IDR. It is counted and dropped
// before the anchor is chosen, and the next IDR anchors with no re-anchor.
func TestACorruptIDRAtTheStartDoesNotAnchorTheChannel(t *testing.T) {
	t.Parallel()
	units := skewedVideoUnits(500, 0)
	units[0].PTS += 3 * MPEG2TSTimescale
	report := &recordingReporter{}
	options := videoOnly()
	options.Classification = issue233Policy()
	options.Report = report
	placed := runStage(t, units, options)
	if got := len(boundaryUnits(placed)); got != 0 || len(report.implausible) != 1 {
		t.Errorf("a corrupt first IDR opened %d Intervals and was counted %d times, want none and once",
			got, len(report.implausible))
	}
}
