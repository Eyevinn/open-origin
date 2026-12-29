package channel

import (
	"slices"
	"testing"

	"github.com/Eyevinn/open-origin/internal/config"
	"github.com/Eyevinn/open-origin/internal/monitor"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// TestASplitLadderLostActiveFillsOnlyItsOwnTracks is dev-1992 at the sink. On a
// pair with two actives, the pair says a Lost naming one active while its
// sibling still carries. Mapped to every track the pair declares (dev-1723), it
// filled the sibling's renditions with their media still arriving and put the
// channel in FILLER. It is the tracks that active declares, whichever input
// owns them: here the standby, sorted first, owns every track.
func TestASplitLadderLostActiveFillsOnlyItsOwnTracks(t *testing.T) {
	t.Parallel()
	units := ladderFixture(readFixture(t))
	run := startLadderWith(t, func(o *SinkOptions) {
		filled(o)
		for i := range o.Tracks {
			o.Tracks[i].input = "backup"
			o.Tracks[i].pair = true
			o.Tracks[i].active = "hi"
			if o.Tracks[i].id == "v540" {
				o.Tracks[i].active = "lo"
			}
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
		Detail: "udp://127.0.0.1:5001 input lo",
		Input:  "lo",
	}
	var carried []fixtureUnit
	for _, unit := range units[half:] {
		if unit.track != "v540" {
			carried = append(carried, unit)
		}
	}
	run.feedPaced(carried)
	if err := run.stop(); err != nil {
		t.Fatalf("Drain: %v", err)
	}

	if run.states.sawState(monitor.ChannelFiller) {
		t.Errorf("lo's loss put the channel in FILLER while hi kept carrying; states: %v",
			run.states.states)
	}
	if !run.states.sawState(monitor.ChannelDegraded) {
		t.Errorf("lo's loss never reported DEGRADED; states: %v", run.states.states)
	}
	if len(run.states.filled["v540"]) == 0 {
		t.Errorf("lo's track was never filled; fills: %v", run.states.filled)
	}
	for _, track := range []api.TrackID{"v1080", "v720", "a-main"} {
		if positions := run.states.filled[track]; len(positions) != 0 {
			t.Errorf("lo's loss filled %s at %v, a track hi still carries", track, positions)
		}
	}
}

// TestASplitLadderDeclaresEachTrackOnTheActiveThatCarriesIt is the declaration
// the sink's scope reads: a pair's Lost naming an active is the tracks that
// active declares, though the standby, sorted first, owns all of them.
func TestASplitLadderDeclaresEachTrackOnTheActiveThatCarriesIt(t *testing.T) {
	t.Parallel()
	cfg := config.ChannelConfig{Inputs: map[string]config.Input{
		"hi": {Tracks: []config.Track{{Name: "v1080", Kind: "video"}, {Name: "aud", Kind: "audio"}}},
		"lo": {Tracks: []config.Track{{Name: "v540", Kind: "video"}}},
		"backup": {Role: config.InputStandby, Tracks: []config.Track{
			{Name: "v1080", Kind: "video"}, {Name: "v540", Kind: "video"}, {Name: "aud", Kind: "audio"},
		}},
	}}
	sink := NewSink(SinkOptions{SegmentDuration: sinkSegment, Channel: "ch-a", Tracks: declaredTracks(cfg)})
	for input, want := range map[string][]api.TrackID{"hi": {"v1080", "aud"}, "lo": {"v540"}} {
		got := sink.lostTracks(api.SourceEvent{Kind: api.SourceLost, Input: input})
		slices.Sort(got)
		slices.Sort(want)
		if !slices.Equal(got, want) {
			t.Errorf("a Lost naming %s scopes %v, want %v", input, got, want)
		}
	}
}
