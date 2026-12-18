package channel

import (
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/config"
	"github.com/Eyevinn/open-origin/internal/hub"
	"github.com/Eyevinn/open-origin/internal/schedule"
	"github.com/Eyevinn/open-origin/internal/store"
	"github.com/Eyevinn/open-origin/internal/testsupport"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// A concern file: the channel's stage owns its schedule's poll loop, starting
// it with the sink and stopping it when the sink returns (#1402).

// TestTheSchedulePollRunsWithItsChannelAndStopsWithIt is #1402's criterion 4:
// the stage a node builds starts the channel's schedule poll loop, which reads the
// file while the sink runs, and the sink returning stops it, so no goroutine
// outlives the channel. The sink returns here because its input ended, with the
// node's context still live: what stops the poll loop is the sink's return, not
// a shutdown.
func TestTheSchedulePollRunsWithItsChannelAndStopsWithIt(t *testing.T) {
	file := filepath.Join(t.TempDir(), "guide.xml")
	if err := os.WriteFile(file, []byte(`<tv><programme channel="c" start="20260814100000 +0000" stop="20260814120000 +0000"><title>On air</title></programme></tv>`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(config.FromBytes("config.cue", []byte(fmt.Sprintf(`
channels: b: {
	heartbeatInterval: "1h"
	window:            "60s"
	schedule: xmltv: {file: %q, channel: "c", refresh: "15m"}
}
`, file))))
	if err != nil {
		t.Fatal(err)
	}
	declared := cfg.Channels["b"]
	schedules := schedule.NewSchedules(nil)
	clock := timing.NewScriptedClock(sinkEpoch)
	baseline := goroutineBaseline(t)

	_, sink := Stages(Options{Store: store.NewMemory(store.Options{}), Timeline: newEvents(t), Schedules: schedules})(
		hub.StageOptions{ID: "b", Config: declared, Clock: clock})
	in := make(chan api.MediaUnit)
	drained := make(chan error, 1)
	go func() { drained <- sink(t.Context(), in, nil) }()

	plan := schedules.For("b", declared.Schedule)
	testsupport.AwaitFirstRead(t, clock, "the running channel's schedule file (no poll loop runs with it)",
		func() *schedule.Schedule { return plan })

	close(in)
	if err := <-drained; err != nil {
		t.Fatalf("Drain: %v", err)
	}
	assertNoGoroutineGrowth(t, baseline)
}

// TestAScheduleEditIsFollowedWithinOnePollAndStopsTheOldLoop is #1423's
// criteria 2 and 3: a running channel whose live configuration moves its
// schedule to another file reads the new file within one poll, and the table
// /api/streams reads holds it; a removed schedule puts it on the hourly
// default; and each swap stops the loop it replaced, so a running channel holds
// as many goroutines after an edit as before it.
func TestAScheduleEditIsFollowedWithinOnePollAndStopsTheOldLoop(t *testing.T) {
	dir := t.TempDir()
	guide := func(name, title string) *config.Schedule {
		file := filepath.Join(dir, name)
		if err := os.WriteFile(file, []byte(`<tv><programme channel="c" start="20260814100000 +0000" stop="20260814120000 +0000"><title>`+title+`</title></programme></tv>`), 0o600); err != nil {
			t.Fatal(err)
		}
		return &config.Schedule{XMLTV: config.XMLTVSchedule{File: file, Channel: "c", Refresh: config.Duration(15 * time.Minute)}}
	}
	first, second := guide("first.xml", "First"), guide("second.xml", "Second")
	cfg, err := config.Load(config.FromBytes("config.cue", []byte(fmt.Sprintf(`
channels: b: {
	heartbeatInterval: "1h"
	window:            "60s"
	schedule: xmltv: {file: %q, channel: "c", refresh: "15m"}
}
`, first.XMLTV.File))))
	if err != nil {
		t.Fatal(err)
	}
	declared := cfg.Channels["b"]
	var live atomic.Pointer[config.Schedule]
	live.Store(declared.Schedule)
	schedules := schedule.NewSchedules(nil)
	clock := timing.NewScriptedClock(sinkEpoch)
	baseline := goroutineBaseline(t)

	_, sink := Stages(Options{Store: store.NewMemory(store.Options{}), Timeline: newEvents(t), Schedules: schedules,
		LiveSchedule: func(api.ChannelID) (*config.Schedule, bool) { return live.Load(), true }})(
		hub.StageOptions{ID: "b", Config: declared, Clock: clock})
	in := make(chan api.MediaUnit)
	drained := make(chan error, 1)
	go func() { drained <- sink(t.Context(), in, nil) }()

	// onAir waits for the table's schedule for source to have been read, and
	// returns the title it says is on air. The read it waits for is the poll
	// loop's first, which comes at once and not on a tick, so SettleTicks cannot
	// stand in for it (testsupport.AwaitFirstRead).
	onAir := func(source *config.Schedule) string {
		t.Helper()
		plan := testsupport.AwaitFirstRead(t, clock, fmt.Sprintf("the schedule %+v", source),
			func() *schedule.Schedule { return schedules.Lookup("b", source) })
		if now, _ := plan.NowNext(clock.Now()); now != nil {
			return now.Title
		}
		return ""
	}
	// held reports whether the table still holds the schedule that has title on
	// air, which only the channel's stage installs. A lookup answers whatever
	// schedule the table holds for the channel (#1637), so the one held is told
	// by what it has on air.
	held := func(title string) bool {
		now, _ := schedules.Lookup("b", nil).NowNext(clock.Now())
		return now != nil && now.Title == title
	}
	// poll is one PollInterval, over once the follower has come round its loop
	// again: by then it has asked for the live source and, if it moved, installed
	// the new one in the table and started its poll loop.
	poll := func() {
		t.Helper()
		clock.Advance(schedule.PollInterval)
		if !clock.SettleTicks(testsupport.WaitCap(t)) {
			t.Fatal("a poll's ticks were not settled within the wait cap")
		}
	}

	// The follower asks for its cadence before it starts the poll loop, and the
	// poll loop asks for its own before its first read, so once that read is seen
	// both are on the clock and the first Advance cannot step past either.
	if title := onAir(declared.Schedule); title != "First" {
		t.Fatalf("the channel's schedule has %q on air, want the first file's", title)
	}
	running := settledGoroutines(t)

	live.Store(second)
	poll()
	if held("First") {
		t.Error("the table still holds the first file's schedule one poll after the edit")
	}
	if title := onAir(second); title != "Second" {
		t.Fatalf("one poll after the edit the channel's schedule has %q on air, want the second file's", title)
	}
	assertNoGoroutineGrowth(t, running)

	live.Store(nil)
	poll()
	if held("Second") {
		t.Fatal("one poll after the schedule was removed the table still holds the second file's")
	}
	assertNoGoroutineGrowth(t, running)

	close(in)
	if err := <-drained; err != nil {
		t.Fatalf("Drain: %v", err)
	}
	assertNoGoroutineGrowth(t, baseline)
}
