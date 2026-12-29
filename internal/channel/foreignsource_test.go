package channel

import (
	"context"
	"io"
	"testing"

	"github.com/Eyevinn/open-origin/internal/monitor"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// foreignSource is an api.IngestSource written the way one outside this
// repository would be: it can set the frozen SourceEvent's fields and nothing
// else, so the internal/ingest error types are out of its reach.
type foreignSource struct {
	events chan api.SourceEvent
}

var _ api.IngestSource = (*foreignSource)(nil)

func (s *foreignSource) Start(context.Context) (<-chan api.MediaUnit, error) {
	return make(chan api.MediaUnit), nil
}

func (s *foreignSource) Events() <-chan api.SourceEvent { return s.events }

func (s *foreignSource) Describe() api.SourceInfo { return api.SourceInfo{Transport: "foreign"} }

func (s *foreignSource) Close() error { return nil }

// TestAForeignSourcesSourceLostFillsOnlyTheInputItNames is dev-510: the sink
// decides per-input fill from the frozen SourceEvent.Input, so an IngestSource
// that is not ingest.Composite takes part in it.
//
// It is dev-349's shape — every video rendition from input v, the audio from input
// a, and a loses its socket while v keeps delivering — with the SourceLost
// coming from a source that carries a plain io.EOF. The sink used to find the
// input by errors.As on internal/ingest's InputLost, which such a source can
// never build, so the loss read as every track: the video's open position was
// padded behind slate and the channel said FILLER while its video kept arriving.
func TestAForeignSourcesSourceLostFillsOnlyTheInputItNames(t *testing.T) {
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
	source := &foreignSource{events: make(chan api.SourceEvent, 1)}

	half := 0
	for half < len(units) && units[half].arrivalOffset < 2*sinkSegment {
		half++
	}
	run.feedPaced(units[:half])
	run.starve(2*sinkSegment - run.clock.Now().Sub(sinkEpoch))
	source.events <- api.SourceEvent{
		Kind:   api.SourceLost,
		At:     run.clock.Now(),
		Detail: "foreign://ladder/a",
		Input:  "a",
		Err:    io.EOF,
	}
	run.said <- <-source.Events()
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
		t.Errorf("input a's loss put the channel in FILLER while input v's video kept "+
			"arriving; states: %v", run.states.states)
	}
	if !run.states.sawState(monitor.ChannelDegraded) {
		t.Errorf("input a's loss never reported DEGRADED; states: %v", run.states.states)
	}
	if len(run.states.filled["a-main"]) == 0 {
		t.Errorf("the named input's track was never filled; fills: %v", run.states.filled)
	}
	for _, track := range []api.TrackID{"v1080", "v720", "v540"} {
		if positions := run.states.filled[track]; len(positions) != 0 {
			t.Errorf("input a's loss filled %s at %v, a track of the input still delivering",
				track, positions)
		}
	}
}
