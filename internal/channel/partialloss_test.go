package channel

import (
	"io"
	"testing"

	"github.com/Eyevinn/open-origin/internal/ingest"
	"github.com/Eyevinn/open-origin/internal/monitor"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// TestOneInputsSourceLostFillsOnlyThatInputsTracks is #349 at the sink: a
// channel fed by two inputs — every video rendition from one, the audio from
// the other — loses the audio input's socket while the video input keeps
// delivering.
//
// The SourceLost used to latch the whole channel. Every track was filled at the
// instant it arrived, so the video's open position was completed short and
// padded out behind slate pictures, and the channel reported FILLER — whole
// loss — until the video's own hysteresis ran out, while its video never
// stopped arriving. The schema says the opposite: loss is per track, and video
// present with audio gone fills audio only and reports DEGRADED.
func TestOneInputsSourceLostFillsOnlyThatInputsTracks(t *testing.T) {
	t.Parallel()
	units := ladderFixture(readFixture(t))
	run := startLadderWith(t, func(o *SinkOptions) {
		filled(o)
		for i := range o.Tracks {
			o.Tracks[i].input = "v"
			if o.Tracks[i].id == "a-main" {
				o.Tracks[i].input = "a"
			}
		}
	})

	// The loss lands as the clock enters a position while the video's previous
	// one is still open, which is where the evidence caught it: the fill takes
	// the position the clock is in and closes whatever is open below it.
	half := 0
	for half < len(units) && units[half].arrivalOffset < 2*sinkSegment {
		half++
	}
	run.feedPaced(units[:half])
	run.starve(2*sinkSegment - run.clock.Now().Sub(sinkEpoch))
	run.said <- api.SourceEvent{
		Kind:   api.SourceLost,
		At:     run.clock.Now(),
		Detail: "srt://ladder/a",
		Input:  "a",
		Err:    &ingest.InputLost{Input: "a", Err: io.EOF},
	}
	var video []fixtureUnit
	for _, unit := range units[half:] {
		if unit.track != "a-main" {
			video = append(video, unit)
		}
	}
	run.feedPaced(video)
	if err := run.stop(); err != nil {
		t.Fatalf("Drain: %v", err)
	}

	if run.states.sawState(monitor.ChannelFiller) {
		t.Errorf("the audio input's loss put the channel in FILLER while its video kept "+
			"arriving; states: %v", run.states.states)
	}
	if !run.states.sawState(monitor.ChannelDegraded) {
		t.Errorf("the audio input's loss never reported DEGRADED; states: %v", run.states.states)
	}
	if len(run.states.filled["a-main"]) == 0 {
		t.Errorf("the lost input's track was never filled; fills: %v", run.states.filled)
	}
	for _, track := range []api.TrackID{"v1080", "v720", "v540"} {
		if positions := run.states.filled[track]; len(positions) != 0 {
			t.Errorf("the audio input's loss filled %s at %v, a track of the input still "+
				"delivering", track, positions)
		}
	}
	for _, row := range concealedPositions(t, run) {
		if row.Track != "a-main" {
			t.Errorf("the audio input's loss concealed %s position %d (%s short); only the "+
				"lost input's tracks may be", row.Track, row.Position, row.Shortfall)
		}
	}
}
