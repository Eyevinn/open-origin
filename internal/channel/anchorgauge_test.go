package channel

import (
	"slices"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/config"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// TestADeclaredTfdtAnchorIsNeverAnArrivalSoItsGaugeReadsZero pins why A25
// cannot fire in this build (docs/runbook.md section 8, #365).
//
// open_origin_channel_anchor_nondeterministic's value is the boolean the
// anchoring stage's bypass is switched by, and its label is the word that
// boolean was translated from (stages.go's inheritedTimeline). So the one
// reading A25 alarms on, a 1 under cmaf-ingest-tfdt, needs a stage built on
// the bypass to anchor from an arrival anyway. None does: the arrival snap is
// reached only through the rate lock and through a re-anchor, and on the bypass
// the first is never called and the second is never judged
// (timing.StageOptions.InheritedTimeline).
//
// The feed is one that makes the arrival-time anchor estimate twice. Its first
// anchor is an arrival snapped to the grid, and an encoder that comes back
// twelve seconds on in its own timeline but moments later by the wall clock is
// re-anchored. Both halves of the reading are asserted: the gauge says
// deterministic, and every Interval the channel opened maps the encoder's own
// timeline onto the epoch grid with no arrival instant in it. A change that
// gives the bypass an arrival fallback this feed reaches fails the second
// assertion. A change that reports something other than the stage's switch
// fails the first (probe B2 of the M3 close-out audit). Either change makes
// A25 reachable, and the section 8 row goes with it.
func TestADeclaredTfdtAnchorIsNeverAnArrivalSoItsGaugeReadsZero(t *testing.T) {
	t.Parallel()
	feed := reconnectedFeed(readFixture(t), 6)

	for _, want := range []struct {
		source    string
		inherited bool
	}{
		{config.AnchorCMAFIngestTfdt, true},
		// #1249's criterion 6: a pulled segment's position is its PDT over d,
		// the same inherited path (ADR-0015, "Determinism").
		{config.AnchorHLSProgramDateTime, true},
		// The control: the same feed on the fallback anchor, which is what shows
		// the assertions below can tell the two apart.
		{config.AnchorArrivalTime, false},
	} {
		t.Run(want.source, func(t *testing.T) {
			report := &anchorReport{inheritedReport: &inheritedReport{recordingStates: &recordingStates{}}}
			run, _ := runTrunkWith(t, feed, func(o *SinkOptions) {
				// The bypass as Stages translates the declared word, so a source
				// the translation leaves out reads 1 here.
				o.AnchorSource, o.Report = want.source, report
				o.InheritedTimeline = inheritedTimeline(config.ChannelConfig{AnchorSource: want.source})
			})

			if len(report.anchored) == 0 {
				t.Fatal("no generation reported its anchor, so the gauge was never set")
			}
			for _, got := range report.anchored {
				if got.source != want.source || got.deterministic != want.inherited {
					t.Errorf("a generation reported Anchored(%q, %t), want (%q, %t): the value is "+
						"what the anchoring stage runs on, and this channel's stage was built with "+
						"InheritedTimeline=%t", got.source, got.deterministic, want.source,
						want.inherited, want.inherited)
				}
			}

			var intervals, onTimeline int
			for _, event := range run.timelineEvents(t) {
				if opened, ok := event.(api.IntervalOpened); ok {
					intervals++
					if onTheEncodersTimeline(opened.Anchor) {
						onTimeline++
					}
				}
			}
			switch {
			case intervals == 0:
				t.Fatal("the run opened no Interval")
			case want.inherited && onTimeline != intervals:
				t.Errorf("%d of %d Intervals are anchored on an arrival instant, on a channel whose "+
					"gauge reads 0. That is the state A25 alarms on: remove A25's row from "+
					"docs/runbook.md section 8 and make the gauge report the stage's anchor",
					intervals-onTimeline, intervals)
			case !want.inherited && onTimeline == intervals:
				t.Errorf("every one of %d Intervals on the arrival-time anchor maps the encoder's "+
					"timeline, so this test cannot tell the two anchors apart", intervals)
			}
		})
	}
}

// anchorReport records what each generation told the metrics plane about its
// anchor.
type anchorReport struct {
	*inheritedReport
	anchored []anchoredCall
}

type anchoredCall struct {
	source        string
	deterministic bool
}

func (r *anchorReport) Anchored(source string, deterministic bool) {
	r.anchored = append(r.anchored, anchoredCall{source, deterministic})
}

// onTheEncodersTimeline reports whether a published anchor is the map
// timing.InheritTimeline builds: the encoder's own decode time, read as time
// since the epoch the grid counts from. An arrival-snapped anchor pins a
// timestamp to the instant it arrived, which the committed capture's timeline,
// starting at 0, does not share.
func onTheEncodersTimeline(anchor api.TimingAnchor) bool {
	since := time.Duration(anchor.PTS) * time.Second / time.Duration(timing.VideoTimescale)
	return anchor.At.Equal(timing.Epoch().Add(since))
}

// reconnectedFeed is the capture, then gap positions of nothing, then the same
// encoder again continuing its own decode times. The return arrives 40 ms after
// the last unit, which is how an encoder that buffered through its outage
// delivers it.
func reconnectedFeed(units []fixtureUnit, gap int64) []fixtureUnit {
	var lastVideo int64
	var lastArrival time.Duration
	for _, unit := range units {
		if unit.track == "v720" {
			lastVideo = max(lastVideo, unit.pts)
		}
		lastArrival = max(lastArrival, unit.arrivalOffset)
	}
	resume := (lastVideo/inheritedD + 1 + gap) * inheritedD

	feed := slices.Clone(units)
	for _, unit := range units {
		unit.pts += resume
		unit.dts += resume
		unit.arrivalOffset += lastArrival + 40*time.Millisecond
		feed = append(feed, unit)
	}
	return feed
}
