package main

import (
	"testing"

	"github.com/Eyevinn/open-origin/internal/config"
	"github.com/Eyevinn/open-origin/internal/hub"
	"github.com/Eyevinn/open-origin/internal/monitor"
	"github.com/Eyevinn/open-origin/internal/schedule"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// listedChannels is a hub's snapshot of two channels, in the hub's order.
type listedChannels []hub.State

func (l listedChannels) Snapshot() []hub.State { return l }

// TestTheChannelListIsTheHubsChannelsWithTheirStreamsStateAndNowNext is
// #2393's wiring: channelList is the origin's Channels (OUT-13), every channel
// the hub holds in its order, each with the content state /api/streams reports
// (STOPPED for one no stage has reported on) and its schedule's now/next. With
// `return nil` in its place the public listener lists no channel and every
// internal/output test stays green.
func TestTheChannelListIsTheHubsChannelsWithTheirStreamsStateAndNowNext(t *testing.T) {
	cfg, err := config.Load(config.FromBytes("config.cue", []byte(`channels: {
	reporting: {}
	silent: {}
}
`)))
	if err != nil {
		t.Fatalf("loading the document: %v", err)
	}
	at := instantOf(t, "2026-11-02T14:10:00Z")
	health := monitor.NewHealth(timing.NewScriptedClock(at))
	health.Open("reporting", []api.TrackID{"v1"}, nil, false).State(monitor.ChannelFiller)
	want := health.ContentAsOf(at)["reporting"].State

	list := channelList(config.NewStore(cfg), schedule.NewSchedules(nil),
		listedChannels{{ID: "silent"}, {ID: "reporting"}}, health)(at)

	if len(list) != 2 || list[0].ID != "silent" || list[1].ID != "reporting" {
		t.Fatalf("listed %+v, want silent then reporting, the hub's order", list)
	}
	if list[0].State != string(monitor.ChannelStopped) || list[1].State != string(want) || want == monitor.ChannelStopped {
		t.Errorf("states %q, %q, want STOPPED and the health store's %q, not STOPPED", list[0].State, list[1].State, want)
	}
	for _, row := range list {
		title := row.ID + " 14:00"
		if row.Programme == nil || row.Programme.Now == nil || row.Programme.Now.Title != title {
			t.Errorf("%s's programme = %+v, want the hourly default's %q now", row.ID, row.Programme, title)
		}
	}
}

// TestARejectedChannelIsListedAsStopped is OUT-13's "rejected ones included":
// a channel admission refused is in the hub's snapshot and so in the list, as
// /api/streams lists it, STOPPED since no stage ever reports for it. A page
// that lost it would show fewer channels than the node holds.
func TestARejectedChannelIsListedAsStopped(t *testing.T) {
	cfg, err := config.Load(config.FromBytes("config.cue", []byte(`channels: {
	admitted: {}
	refused: {}
}
`)))
	if err != nil {
		t.Fatalf("loading the document: %v", err)
	}
	at := instantOf(t, "2026-11-02T14:10:00Z")

	list := channelList(config.NewStore(cfg), schedule.NewSchedules(nil),
		listedChannels{{ID: "admitted"}, {ID: "refused", Lifecycle: hub.LifecycleRejected, Reason: "capacity"}},
		monitor.NewHealth(timing.NewScriptedClock(at)))(at)

	if len(list) != 2 || list[1].ID != "refused" || list[1].State != string(monitor.ChannelStopped) {
		t.Fatalf("listed %+v, want admitted then refused, STOPPED", list)
	}
}
