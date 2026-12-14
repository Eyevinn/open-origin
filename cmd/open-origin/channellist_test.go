package main

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/channel"
	"github.com/Eyevinn/open-origin/internal/config"
	"github.com/Eyevinn/open-origin/internal/hub"
	"github.com/Eyevinn/open-origin/internal/monitor"
	"github.com/Eyevinn/open-origin/internal/schedule"
	"github.com/Eyevinn/open-origin/internal/store"
	"github.com/Eyevinn/open-origin/internal/testsupport"
	"github.com/Eyevinn/open-origin/internal/timeline"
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

// TestARejectedChannelIsNotListedWhileItsLeftoverRuns is OUT-13's 2026-12-10
// note (the user's decision on #2663), read off GET /channels: a reapply that
// rejects ch-a while its stop overruns leaves the old pipeline running under
// the id, and the channel is absent from the list, as from /api/streams
// (internal/monitor/axes_test.go's P2), until that pipeline ends; then it is
// listed, STOPPED, as any rejected channel is. The list is newOrigin's, over a
// real hub, so what it reads is hub.Snapshot's filter and not a stub's copy of
// it (#2793, the close-out audit's gap 9).
func TestARejectedChannelIsNotListedWhileItsLeftoverRuns(t *testing.T) {
	const document = `channels: "ch-a": heartbeatInterval: "1h"
`
	cfg, err := config.Load(config.FromBytes("config.cue", []byte(document)))
	if err != nil {
		t.Fatalf("loading the document: %v", err)
	}
	next, err := config.Load(config.FromBytes("config.cue", []byte(document+`node: role: "view"
`)))
	if err != nil {
		t.Fatalf("loading the edited document: %v", err)
	}

	// ch-a's first sink is a write stuck on a stalled volume: deaf to its stop
	// until the stall is released.
	stall, entered := make(chan struct{}), make(chan struct{})
	var release, first sync.Once
	t.Cleanup(func() { release.Do(func() { close(stall) }) })
	stages := func(o hub.StageOptions) (hub.Source, hub.Sink) {
		source, sink := idleStages(o)
		deaf := false
		first.Do(func() { deaf = true })
		if !deaf {
			return source, sink
		}
		return source, func(context.Context, <-chan api.MediaUnit, <-chan api.SourceEvent) error {
			close(entered)
			<-stall
			return nil
		}
	}
	traced := make(chan hub.Lifecycle, 32)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	clock := timing.SystemClock{}
	channels := hub.New(hub.Options{
		Config: cfg, Clock: clock, Logger: logger, Stages: stages,
		Trace: func(event hub.TraceEvent) {
			if event.Kind == "lifecycle" {
				traced <- hub.Lifecycle(strings.SplitN(event.Detail, " (", 2)[0])
			}
		},
	})
	channels.Start(t.Context())

	events := timeline.New()
	t.Cleanup(func() { _ = events.Close() })
	origin, err := newOrigin(store.NewMemory(store.Options{}), events, clock, config.NewStore(cfg), channel.NewSlates(nil), nil,
		schedule.NewSchedules(nil), channels, monitor.NewHealth(clock), nil, logger)
	if err != nil {
		t.Fatalf("newOrigin: %v", err)
	}
	type listing struct {
		ID    string `json:"id"`
		State string `json:"state"`
	}
	list := func() []listing {
		t.Helper()
		body, code := get(t, origin, "/channels")
		var listed []listing
		if err := json.Unmarshal(body, &listed); code != http.StatusOK || err != nil {
			t.Fatalf("GET /channels = %d (%v): %s", code, err, body)
		}
		return listed
	}

	select {
	case <-entered:
	case <-time.After(testsupport.WaitCap(t)):
		t.Fatal("ch-a's first sink never started")
	}
	if listed := list(); len(listed) != 1 || listed[0].ID != "ch-a" {
		t.Fatalf("before the reapply /channels lists %+v, want ch-a", listed)
	}

	deadline, cancel := context.WithCancel(t.Context())
	cancel()
	if plan := channels.Reconcile(deadline, next); len(plan) != 1 || !plan[0].Unfinished {
		t.Fatalf("the reapply's plan is %+v, not one step whose stop overran", plan)
	}
	for wait := time.After(testsupport.WaitCap(t)); ; {
		select {
		case got := <-traced:
			if got != hub.LifecycleRejected {
				continue
			}
		case <-wait:
			t.Fatal("ch-a was never rejected")
		}
		break
	}
	if listed := list(); len(listed) != 0 {
		t.Errorf("while ch-a's leftover runs /channels lists %+v, want no channel (#2663)", listed)
	}

	release.Do(func() { close(stall) })
	if err := channels.Stop(t.Context()); err != nil {
		t.Fatalf("Stop after the leftover was released: %v", err)
	}
	if listed := list(); len(listed) != 1 || listed[0] != (listing{ID: "ch-a", State: string(monitor.ChannelStopped)}) {
		t.Errorf("once ch-a's leftover ended /channels lists %+v, want ch-a STOPPED", listed)
	}
}
