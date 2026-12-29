package dash

import (
	"fmt"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// The MPDs' timeShiftBufferDepth across a change of segment duration (dev-722):
// it covers every position the oldest Period lists and says the same thing on
// every refresh inside one position, swept over d increases, decreases and a
// young oldest Period. The oldest Period is the projection's first span, not
// the first one the timeline lists, since dev-316's gate can leave one out.

// TestTheDepthCoversTheOldestPeriodAndAgreesWithItself is dev-722. Both MPDs state
// a timeShiftBufferDepth that has to do two things at once: cover every
// position the oldest Period lists, and say the same thing on every refresh
// inside one position, so that two nodes serving one second agree. It was
// truncated on the live d, which after a d increase dropped more than a whole
// retired position, and then on the oldest d from the window's bottom snapped
// to the grid, which on a window that is not a whole number of positions flips
// between two values inside one.
//
// A segment is in the time-shift buffer while it has time after now minus the
// depth: its end is after that edge. Swept at 250 ms refreshes on a 61 s
// window, from the handover until the retired Period has left, for the same d,
// increases to 4 s and 6 s, and a decrease to 1 s, and for a channel whose
// oldest Configuration is on 4 s under a live 6 s:
//
//   - every position the timeline lists in the oldest Period ends after the
//     edge, and the one before its first does not;
//   - the edge never reaches back past that Period's handover;
//   - timeline.mpd's raise to the suggested presentation delay is a whole
//     number of the oldest Period's positions too;
//   - the depth is the window itself or a whole number of the oldest Period's
//     positions, and two refreshes inside one of them agree while the same
//     bound binds (the switch from the handover binding to the window
//     binding, once, as the handover leaves the window, is a step of less than
//     one position).
//
// The oldest Period is the projection's first span, not whichever Period the
// timeline happens to list first: dev-316's gate can leave a Period out.
func TestTheDepthCoversTheOldestPeriodAndAgreesWithItself(t *testing.T) {
	const window = 61 * time.Second
	for _, c := range []struct {
		name     string
		d1, d2   time.Duration
		handover time.Duration // after reconfigureEpoch, where cfg-1 anchors
	}{
		{"2s to 2s", 2 * time.Second, 2 * time.Second, 30 * time.Second},
		{"2s to 4s", 2 * time.Second, 4 * time.Second, 30 * time.Second},
		{"2s to 6s", 2 * time.Second, 6 * time.Second, 30 * time.Second},
		{"2s to 1s", 2 * time.Second, time.Second, 30 * time.Second},
		{"4s to 6s", 4 * time.Second, 6 * time.Second, 30 * time.Second},
		// A first Configuration on 4 s for one position, then 6 s: the oldest
		// Period is a young one on a shorter d than the live one.
		{"4s briefly, then 6s", 4 * time.Second, 6 * time.Second, 6 * time.Second},
		// And on a longer one, where the presentation delay timeline.mpd raises a
		// young channel's depth to (2·4 s) is not a whole number of 6 s positions.
		{"6s briefly, then 4s", 6 * time.Second, 4 * time.Second, 8 * time.Second},
	} {
		t.Run(c.name, func(t *testing.T) {
			checked := 0
			type seen struct {
				position int64
				windowed bool
				depth    time.Duration
			}
			previous := map[string]seen{}
			for step := range 4 * 75 {
				handoverAt := reconfigureEpoch.Add(c.handover)
				at := handoverAt.Add(time.Duration(step) * 250 * time.Millisecond)
				in := regridded(at, c.d2, handoverAt)
				in.Window.From = at.Add(-window)
				first := in.Events[0].(api.ConfigurationOpened)
				first.Grid.SegmentDuration = int64(c.d1/time.Second) * first.Grid.Timescale
				in.Events[0] = first

				lock, err := api.TimingLockAt(in.Events, at)
				if err != nil {
					t.Fatal(err)
				}
				oldest := periods(in, lock, at)[0]
				d := timing.SegmentDuration(oldest.Grid)
				handover := timing.InstantOfSegment(oldest.Grid, oldest.Handover)
				timeline := mustRenderTimeline(t, in)
				positions := periodPositions(t, timeline, fmt.Sprintf("cfg-%d", oldest.ConfigID), "v720")
				cell := timing.SegmentAt(oldest.Grid, at)
				windowed := timing.SegmentAt(oldest.Grid, in.Window.From) >= oldest.Handover

				for document, body := range map[string]string{"manifest.mpd": mustRender(t, in), "timeline.mpd": timeline} {
					depth := advertisedDepth(t, body)
					edge := at.Add(-depth)
					stamp := at.Format("15:04:05.000")
					if depth != window && depth%d != 0 {
						t.Errorf("at %s %s advertises a depth of %s: neither the window nor a whole number of "+
							"cfg-%d's %s positions", stamp, document, depth, oldest.ConfigID, d)
					}
					if last, ok := previous[document]; ok && last.position == cell && last.windowed == windowed &&
						last.depth != depth {
						t.Errorf("at %s %s advertises %s and advertised %s earlier in the same %s position",
							stamp, document, depth, last.depth, d)
					}
					previous[document] = seen{cell, windowed, depth}
					// timeline.mpd raises a shorter depth to the suggested
					// presentation delay, past the handover in a young channel's
					// first moments: dev-350's decided cost.
					delay := 2 * c.d2
					covered := document == "timeline.mpd" && depth == (delay+d-1)/d*d
					if edge.Before(handover) && !covered {
						t.Errorf("at %s %s's depth of %s reaches %s, before cfg-%d's handover at %s",
							stamp, document, depth, edge.Format("15:04:05.000"), oldest.ConfigID,
							handover.Format("15:04:05"))
					}
					if len(positions) == 0 {
						continue
					}
					checked++
					for _, position := range positions {
						if !position.end.After(edge) {
							t.Errorf("at %s %s advertises a depth of %s, so cfg-%d's position ending at %s, which "+
								"the timeline lists, is outside it", stamp, document, depth, oldest.ConfigID,
								position.end.Format("15:04:05.000"))
						}
					}
					if before := positions[0].start; before.After(edge) && !covered {
						t.Errorf("at %s %s advertises a depth of %s, so the position ending at %s, which the "+
							"timeline does not list, is inside it", stamp, document, depth,
							before.Format("15:04:05.000"))
					}
				}
			}
			if checked == 0 {
				t.Fatal("the oldest Period listed no position at any refresh")
			}
		})
	}
}
