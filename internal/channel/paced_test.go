package channel

import (
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/monitor"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// A live channel's anchoring stage is a delay line (timing.StageOptions
// PaceToArrival): it holds every placed unit until the wall clock reaches the
// grid position it landed on, so a feed that opens with a burst — which that
// option's own comment names as the legitimate case, and budgets thirty seconds
// of lead for — hands the packager units whose arrival stamps are a fixed lead
// old, for as long as the Interval lasts.
//
// presence's absolute clause reads those stamps against the poll's clock, and
// its recovery reads the packager. dev-185 is what the two cost when a lead sits
// between them: on the eRTMP lane a channel that never dropped a frame and never
// disconnected entered DEGRADED at every poll and left it about 26 ms later,
// twice a second for the life of the run. Whether a run did that at all was
// drawn once, from the lead its feed's opening burst happened to establish —
// which is why the same lane read 121 rows over 60 s and 1 over 240 s and
// neither reading was wrong.
//
// Both tests below drive the tracker directly, on presence_test.go's probe. The
// clause needs no media and no sink: what it is about is which of two readings
// a poll believes, and a fixture that fed real units through a stage would be
// measuring the stage.

// pacedLead is the delay line's lead in these tests: longer than the silence
// threshold, which is what makes the defect reachable at all, and shorter than
// the thirty seconds the stage will hold.
const pacedLead = 3 * time.Second

// sawWithLead hands each named track a unit now, stamped as having arrived a
// lead ago — which is what a paced stage delivers.
func (p *fillProbe) sawWithLead(lead time.Duration, tracks ...api.TrackID) {
	p.seg++
	for _, track := range tracks {
		p.presence.saw(track, p.seg, p.clock.Now().Add(-lead))
	}
}

// TestATrackTheStageIsStillDeliveringIsNotCalledSilent is dev-185, in the smallest
// place it is true.
//
// The channel is healthy by every reading the tracker has: every poll is
// preceded by a unit on every track, the leading edge advances, nothing is
// filled and no deadline fires. Only the stamps those units carry are older
// than the threshold, because the stage held them that long on purpose.
func TestATrackTheStageIsStillDeliveringIsNotCalledSilent(t *testing.T) {
	t.Parallel()
	probe := newFillProbe(t)

	for poll := range 8 {
		probe.clock.Advance(pollStep)
		probe.sawWithLead(pacedLead, "v1", "a1")
		probe.presence.checkStarvation(probe.clock.Now(), sinkSegment-pollStep)
		if state := probe.presence.State(); state != monitor.ChannelLive {
			t.Fatalf("poll %d: state = %q on a channel the stage delivered to before every "+
				"poll, want LIVE; the whole sequence was %v",
				poll, state, probe.report.states)
		}
	}
	if len(probe.report.states) != 0 {
		t.Errorf("a channel nothing went wrong on published %v; a healthy channel does not "+
			"change state at all", probe.report.states)
	}
	for _, flag := range probe.report.missing {
		if flag.missing {
			t.Errorf("%s was reported missing while the stage was still delivering to it; the "+
				"%d reports were %v", flag.track, len(probe.report.missing), probe.report.missing)
			break
		}
	}
}

// TestASilenceVerdictStillLandsWithinASegmentOfTheLastDelivery is what the fix
// above must not have cost.
//
// The verdict is allowed to wait for the poll after a delivery — that is the
// whole of what "delivered since the previous poll" buys — and no longer.
// starvationThreshold is written to guarantee a verdict by d after the last
// accepted unit, and two polls is d.
func TestASilenceVerdictStillLandsWithinASegmentOfTheLastDelivery(t *testing.T) {
	t.Parallel()
	probe := newFillProbe(t)
	probe.clock.Advance(pollStep)
	probe.sawWithLead(pacedLead, "v1", "a1")
	last := probe.clock.Now()

	for probe.presence.State() == monitor.ChannelLive {
		if waited := probe.clock.Now().Sub(last); waited > sinkSegment {
			t.Fatalf("the channel still read LIVE %s after the last unit reached the "+
				"packager, and nothing has arrived since; the verdict is guaranteed by %s",
				waited, sinkSegment)
		}
		probe.clock.Advance(pollStep)
		probe.presence.checkStarvation(probe.clock.Now(), sinkSegment-pollStep)
	}
	if state := probe.presence.State(); state != monitor.ChannelDegraded {
		t.Fatalf("state = %q on a channel nothing is being delivered to, want DEGRADED", state)
	}
	if waited := probe.clock.Now().Sub(last); waited > sinkSegment {
		t.Errorf("the silence verdict landed %s after the last delivery, want no more than %s",
			waited, sinkSegment)
	}
}
