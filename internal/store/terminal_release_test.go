package store

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/config"
	"github.com/Eyevinn/open-origin/internal/hub"
	"github.com/Eyevinn/open-origin/internal/testsupport"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// dev-785 (dev-748): a channel that fails and stays configured writes nothing
// more, and before dev-785 nothing marked it for dev-568's release, so its ring, its
// packs and its quota share stayed until an operator re-admitted it: two hours
// after the failure the namespace and the quota total were unchanged. The hub
// now releases it (hub.Options.Release, wired to Forget as cmd/open-origin wires
// it), and the store ages it out one window after it stopped, with the previous
// run's kept packs one window after the store found it idle.

// terminalStop is the instant the failing pipeline's last segment ends, on the
// grid: d=2s from the epoch.
var terminalStop = time.Date(2026, time.October, 3, 12, 0, 0, 0, time.UTC)

func TestAFailedChannelIsReleasedOneWindowAfterItStops(t *testing.T) {
	memory, spill, dir, channels := failingChannelOver(t, nil)
	defer stopTerminalHub(t, channels)

	last := int64(terminalStop.Sub(time.Unix(0, 0)) / testD)
	ref := api.TrackRef{Channel: channelA, ConfigID: 1, Track: trackV0}
	var releasedAt, emptyAt time.Time
	step := time.Second
	for now := terminalStop; now.Before(terminalStop.Add(2 * time.Hour)); now = now.Add(step) {
		if now.After(terminalStop.Add(3 * removedWindow)) {
			step = time.Minute
		}
		memory.SweepRemoved(now)
		if now.Before(terminalStop.Add(removedWindow)) {
			if _, _, err := memory.Read(ref, last-1); err != nil {
				t.Fatalf("%s after ch-a failed, its last position inside the window does not read back: %v",
					now.Sub(terminalStop), err)
			}
		}
		if releasedAt.IsZero() && !holdsNamespace(memory, channelA) {
			releasedAt = now
		}
		if emptyAt.IsZero() && spill.quotaTotal() == 0 && packBytes(t, dir) == 0 {
			emptyAt = now
		}
	}

	if releasedAt.IsZero() {
		t.Fatalf("ch-a failed and is still held 2h later with a %s window: its ring, packs and quota share "+
			"(%d bytes) stay until it is re-admitted", removedWindow, spill.quotaTotal())
	}
	if after := releasedAt.Sub(terminalStop); after < removedWindow || after > removedWindow+2*10*time.Second+time.Second {
		t.Errorf("ch-a was released %s after it failed, want one %s window and at most two partitions", after,
			removedWindow)
	}
	if emptyAt.IsZero() {
		t.Fatalf("2h after ch-a failed the quota counts %d and its packs on the volume %d bytes, want both 0",
			spill.quotaTotal(), packBytes(t, dir))
	}
	if after := emptyAt.Sub(releasedAt); after > removedWindow {
		t.Errorf("ch-a's kept packs left %s after its namespace was released, want at most one %s window",
			after, removedWindow)
	}
}

// TestAFailedChannelReAdmittedInsideTheWindowIsNotReleased: the re-admitted
// pipeline's write session takes the release mark back (OpenWrite), so the
// channel resumes on what it held.
func TestAFailedChannelReAdmittedInsideTheWindowIsNotReleased(t *testing.T) {
	resumed := make(chan struct{})
	memory, spill, _, channels := failingChannelOver(t, resumed)
	defer stopTerminalHub(t, channels)

	readmitAt := terminalStop.Add(removedWindow / 2)
	for now := terminalStop; now.Before(readmitAt); now = now.Add(time.Second) {
		memory.SweepRemoved(now)
	}
	// A SIGHUP that edits the failed channel re-admits it as a restart.
	plan := channels.Reconcile(t.Context(), loadTerminalConfig(t, "30m"))
	if len(plan) != 1 || plan[0].Action != hub.ReconcileRestart {
		t.Fatalf("the re-admission's plan is %+v, want one restart of ch-a", plan)
	}
	select {
	case <-resumed:
	case <-time.After(testsupport.WaitCap(t)):
		t.Fatal("the re-admitted ch-a never opened its write session")
	}
	held := spill.quotaTotal()
	for now := readmitAt; now.Before(readmitAt.Add(time.Hour)); now = now.Add(time.Second) {
		memory.SweepRemoved(now)
	}

	if !holdsNamespace(memory, channelA) {
		t.Error("ch-a, re-admitted inside its window, was released after it resumed")
	}
	if total := spill.quotaTotal(); total != held {
		t.Errorf("the re-admitted ch-a's quota share went from %d to %d on the node clock", held, total)
	}
	last := int64(terminalStop.Sub(time.Unix(0, 0)) / testD)
	if _, _, err := memory.Read(api.TrackRef{Channel: channelA, ConfigID: 1, Track: trackV0}, last-1); err != nil {
		t.Errorf("the re-admitted ch-a's position before the failure does not read back: %v", err)
	}
}

// failingChannelOver runs ch-a under a hub over a spilled store whose volume
// holds a previous run's pack of it. Its first pipeline writes the window up to
// terminalStop and fails on a permanent defect; a later one, when resumed is
// not nil, opens its write session, writes one position, closes resumed and runs
// until stopped. It returns once ch-a has been released or two seconds after it
// failed, whichever comes first, so a hub that does not release reads as a
// store that holds.
func failingChannelOver(t *testing.T, resumed chan struct{}) (*Memory, *Spill, string, *hub.Hub) {
	t.Helper()
	dir := t.TempDir()
	seedCommittedPack(t, dir, string(channelA), "1", "v0", 0, testPartition)
	spill := newSpillWith(t, dir, removedWindow, 1<<20, nil)
	if _, err := spill.ReclaimPreviousRuns([]api.ChannelID{channelA}); err != nil {
		t.Fatal(err)
	}
	memory := memoryOver(spill, removedWindow)

	last := int64(terminalStop.Sub(time.Unix(0, 0)) / testD)
	var mu sync.Mutex
	builds := 0
	stages := func(o hub.StageOptions) (hub.Source, hub.Sink) {
		mu.Lock()
		builds++
		first := builds == 1
		mu.Unlock()
		source := func(ctx context.Context) (<-chan api.MediaUnit, <-chan api.SourceEvent, error) {
			media, events := make(chan api.MediaUnit), make(chan api.SourceEvent)
			go func() {
				<-ctx.Done()
				close(media)
				close(events)
			}()
			return media, events, nil
		}
		// A drain asks the chain to finish (Graceful) before it cancels it.
		stopped := func(ctx context.Context) {
			select {
			case <-ctx.Done():
			case <-o.Graceful:
			}
		}
		sink := func(ctx context.Context, _ <-chan api.MediaUnit, _ <-chan api.SourceEvent) error {
			if !first && resumed == nil {
				stopped(ctx)
				return nil
			}
			_ = memory.RecordConfiguration(channelA, api.ConfigurationOpened{ConfigID: 1, Grid: gridOf(testD)})
			session, err := memory.OpenWrite(ctx, api.WriteScope{Channel: channelA, ConfigID: 1})
			if err != nil {
				return err
			}
			if err := session.PutInit(trackV0, 1, []byte("init")); err != nil {
				return err
			}
			from, to := last-int64(removedWindow/testD), last
			if !first {
				from, to = last+int64(removedWindow/testD/2), last+int64(removedWindow/testD/2)
			}
			for seg := from; seg <= to; seg++ {
				if err := session.AppendChunk(trackV0, seg, bytesFor(seg)); err != nil {
					return err
				}
				if err := session.CompleteSegment(trackV0, seg); err != nil {
					return err
				}
			}
			if !first {
				close(resumed)
				stopped(ctx)
				return session.Close()
			}
			_ = session.Close()
			return fmt.Errorf("GOP 1.92s does not divide segmentDuration 2s: %w", hub.ErrPermanentDefect)
		}
		return source, sink
	}

	failed := make(chan struct{})
	var failOnce sync.Once
	released := make(chan struct{}, 1)
	channels := hub.New(hub.Options{
		Config: loadTerminalConfig(t, "1h"),
		Clock:  timing.SystemClock{},
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Stages: stages,
		Trace: func(event hub.TraceEvent) {
			if event.Fatal {
				failOnce.Do(func() { close(failed) })
			}
		},
		Release: func(id api.ChannelID) {
			memory.Forget(id)
			select {
			case released <- struct{}{}:
			default:
			}
		},
	})
	channels.Start(t.Context())
	select {
	case <-failed:
	case <-time.After(testsupport.WaitCap(t)):
		t.Fatal("ch-a never failed")
	}
	select {
	case <-released:
	case <-time.After(2 * time.Second):
	}
	return memory, spill, dir, channels
}

func loadTerminalConfig(t *testing.T, heartbeat string) *config.Config {
	t.Helper()
	document := fmt.Sprintf("channels: \"ch-a\": heartbeatInterval: %q\n", heartbeat)
	cfg, err := config.Load(config.FromBytes("config.cue", []byte(document)))
	if err != nil {
		t.Fatalf("loading the fixture configuration:\n%v", err)
	}
	return cfg
}

func holdsNamespace(memory *Memory, channel api.ChannelID) bool {
	memory.mu.Lock()
	defer memory.mu.Unlock()
	for key := range memory.tracks {
		if key.channel == channel {
			return true
		}
	}
	return false
}

func stopTerminalHub(t *testing.T, channels *hub.Hub) {
	t.Helper()
	stop, cancel := context.WithTimeout(context.Background(), testsupport.WaitCap(t))
	defer cancel()
	if err := channels.Stop(stop); err != nil {
		t.Errorf("Stop: %v", err)
	}
}
