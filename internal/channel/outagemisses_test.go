package channel

import (
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// TestAFillableOutageMissesAtMostOnePositionPerTrack is the premise runbook
// A6's forgiveness rests on (#984 gap 10, decided on #1033): on a channel the
// generator can fill, an ordinary outage moves
// open_origin_segments_missed_deadline_total by at most one per track.
//
// The one is the position the loss landed in. It holds real media, and it is
// the backstop's only when its deadline, two positions past its end
// (timing.DeadlineGraceSegments), falls on an earlier tick than the fill's loss
// decision. That happens when the last unit arrived after its position's end
// on the grid, which a live encoder's flush at exit can make it do. Every
// position after it is the fill's because the fill reaches back as far as the
// backstop's grace (fillBacklog, fill.go), so no position the backstop could
// already have judged is left between the landed one and the fill. The fill
// also runs first on a shared tick (sink.go's deadline poll), though in this
// rig the reach-back is what holds the bound. Live measured it
// both ways on #1033: 0 per track on a cut tap, 1 per track on one of three
// encoders that died. The scripted feed here arrives on its own PTS, so it
// reads 0. A second miss on any track is a position the fill should have
// written and did not, and that is what A6 tickets.
//
// The outage is cut at several phases of the 2 s grid, so the loss lands early,
// mid and late in its position, and each runs silent (the loss timeout
// decides) and told (SourceLost decides at once).
func TestAFillableOutageMissesAtMostOnePositionPerTrack(t *testing.T) {
	t.Parallel()
	for _, cut := range []time.Duration{
		3 * time.Second, 4500 * time.Millisecond, 5300 * time.Millisecond, lastArrival + time.Millisecond,
	} {
		for _, told := range []bool{false, true} {
			name := cut.String() + map[bool]string{false: " silent", true: " told"}[told]
			t.Run(name, func(t *testing.T) {
				var units []fixtureUnit
				for _, unit := range ladderFixture(readFixture(t)) {
					if unit.arrivalOffset < cut {
						units = append(units, unit)
					}
				}
				run := startFilledLadder(t)
				run.feed(units)
				if told {
					run.say(api.SourceLost)
				}
				run.starve(20 * time.Second)
				if err := run.stop(); err != nil {
					t.Fatalf("Drain: %v", err)
				}

				for _, track := range ladderTrackIDs() {
					if len(run.states.filled[track]) == 0 {
						t.Fatalf("track %s was never filled, so this is not the fillable outage the "+
							"claim is about; filled: %v", track, run.states.filled)
					}
					if missed := run.states.missed[track]; len(missed) > 1 {
						t.Errorf("track %s missed %d positions %v in one fillable outage, want at most "+
							"the one the loss landed in: runbook A6 forgives one per track and tickets "+
							"the second", track, len(missed), missed)
					}
				}
			})
		}
	}
}
