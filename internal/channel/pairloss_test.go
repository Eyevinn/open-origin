package channel

import (
	"io"
	"testing"

	"github.com/Eyevinn/open-origin/internal/ingest"
	"github.com/Eyevinn/open-origin/internal/monitor"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// TestAPairLostFillsEveryTrackOfThePair is dev-1723 at the sink. A redundant pair
// says one SourceLost when no leg carries, and it names the pair's declared
// active, which need not be the input that owns a track: ownership goes to the
// sorted-first declarer, and on a pair every leg declares every track. Scoped
// to the named input's tracks as dev-349 scopes a lone input's loss, the pair's
// loss filled only the tracks that leg happened to own and left the rest open
// with nothing arriving on any leg.
func TestAPairLostFillsEveryTrackOfThePair(t *testing.T) {
	t.Parallel()
	// v owns the video and a the audio; s is a leg that owns no track.
	for _, named := range []string{"v", "a", "s"} {
		t.Run(named, func(t *testing.T) {
			t.Parallel()
			units := ladderFixture(readFixture(t))
			run := startLadderWith(t, func(o *SinkOptions) {
				filled(o)
				for i := range o.Tracks {
					o.Tracks[i].input = "v"
					if o.Tracks[i].id == "a-main" {
						o.Tracks[i].input = "a"
					}
					o.Tracks[i].pair = true
				}
			})

			half := 0
			for half < len(units) && units[half].arrivalOffset < 2*sinkSegment {
				half++
			}
			run.feedPaced(units[:half])
			run.starve(2*sinkSegment - run.clock.Now().Sub(sinkEpoch))
			run.said <- api.SourceEvent{
				Kind:   api.SourceLost,
				At:     run.clock.Now(),
				Detail: "srt://ladder/" + named + " input " + named,
				Input:  named,
				Err:    &ingest.InputLost{Input: named, Err: io.EOF},
			}
			if err := run.stop(); err != nil {
				t.Fatalf("Drain: %v", err)
			}

			if !run.states.sawState(monitor.ChannelFiller) {
				t.Errorf("the pair's loss never reported FILLER; states: %v", run.states.states)
			}
			for _, track := range []api.TrackID{"v1080", "v720", "v540", "a-main"} {
				if len(run.states.filled[track]) == 0 {
					t.Errorf("the pair's loss, naming %s, never filled %s; fills: %v",
						named, track, run.states.filled)
				}
			}
		})
	}
}
