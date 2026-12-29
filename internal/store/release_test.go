package store

import (
	"strings"
	"sync/atomic"
	"testing"
	"time"

	// The MPD renderer registers itself; the test renders through api.
	_ "github.com/Eyevinn/open-origin/internal/dash"
	"github.com/Eyevinn/open-origin/internal/hls"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// A namespace a newer Configuration took over from is released once the window
// has passed it (dev-498), and a release leaves nothing behind (dev-525): not its
// inits, and not its two spill book entries. An init goes later than the
// namespace can, and the documents say when. Both renderers name a retired
// Configuration's init until the window's start passes the position its
// successor took over at, and a writer that stopped long before that handover
// leaves a namespace the window has already passed while its init is still
// named. So the manifests themselves are rendered here. Whatever they name, the
// store must read back. They are rendered at one d because across a d change the
// renderers put the bound on the wrong grid (dev-533).
//
// internal/hub's release_test.go (same basename) is a different release: the hub
// telling Options.Release that a configured channel's pipeline ended (dev-785).

// retiredInit is config 1's one init, the bytes a manifest names at
// ../1/v0/init-1.mp4.
var retiredInit = []byte("config 1 init")

// aac is the parameter sets of an AAC track, all a renderer needs to describe
// one.
var aac = api.ParamSets{Codec: api.CodecAAC, Records: [][]byte{{0x11, 0x90}}}

// namedInit reports whether the HLS media playlist or the MPD for trackV0, rendered
// at now over events, names config 1's init.
func namedInit(t *testing.T, grid api.GridConfig, events []api.TimelineEvent, now time.Time) bool {
	t.Helper()
	in := api.ManifestInput{
		Grid:   grid,
		Inits:  map[api.TrackID]api.InitRef{trackV0: {Track: trackV0, Version: 1, ParamSets: aac, Bandwidth: 128_000}},
		Events: events,
		Window: api.Window{From: now.Add(-window)},
		NowMS:  now.UnixMilli(),
	}
	named := false
	for _, protocol := range []api.Protocol{hls.ProtocolMedia, api.ProtocolDASH} {
		in.Protocol = protocol
		body, _, err := api.RenderManifest(in)
		if err != nil {
			t.Fatalf("rendering %s at %s: %v", protocol, now.Format(time.TimeOnly), err)
		}
		// EXT-X-MAP's URI and SegmentTemplate@initialization are one path.
		named = named || strings.Contains(string(body), `"../1/v0/init-1.mp4"`)
	}
	return named
}

func TestARetiredConfigurationsInitReadsBackWhileAManifestNamesItAndIsForgottenAfter(t *testing.T) {
	for _, gap := range []struct {
		name string
		gap  time.Duration
	}{
		{"handed over at its last segment", 0},
		{"its writer stopped 5m before the handover", 5 * time.Minute},
	} {
		for _, spilled := range []bool{false, true} {
			name := gap.name + "/ring"
			if spilled {
				name = gap.name + "/spill"
			}
			t.Run(name, func(t *testing.T) {
				const d = 2 * time.Second
				var live atomic.Int64
				live.Store(int64(d))
				var spill *Spill
				options := Options{Retention: liveRetention(&live)}
				if spilled {
					var err error
					spill, err = NewSpill(SpillOptions{Dir: t.TempDir(), Retention: liveRetention(&live)})
					if err != nil {
						t.Fatal(err)
					}
					options.WriteThrough = spill
				}
				memory := NewMemory(options)
				retire(t, memory, spill, d, d, gap.gap, true)
			})
		}
	}
}

// TestAReleasedNamespaceLeavesNoInitAndNoSpillBooksAfterADChange is dev-525's own
// regression test: after a segmentDuration change and a window, nothing of
// config 1 is left in the store's books.
func TestAReleasedNamespaceLeavesNoInitAndNoSpillBooksAfterADChange(t *testing.T) {
	for _, change := range gridChanges {
		t.Run(change.oldD.String()+"->"+change.newD.String(), func(t *testing.T) {
			var live atomic.Int64
			live.Store(int64(change.oldD))
			spill, err := NewSpill(SpillOptions{Dir: t.TempDir(), Retention: liveRetention(&live)})
			if err != nil {
				t.Fatal(err)
			}
			memory := NewMemory(Options{WriteThrough: spill, Retention: liveRetention(&live)})
			retire(t, memory, spill, change.oldD, change.newD, 0, false)
		})
	}
}

// retire runs config 1 on oldD for two minutes, then config 2 on newD from gap
// later for a window and two minutes more. With render set, every 2 s it
// renders both documents and reads back every init they name. At the end, config
// 1 must be gone from the ring's inits and from the spill's books.
func retire(t *testing.T, memory *Memory, spill *Spill, oldD, newD, gap time.Duration, render bool) {
	t.Helper()
	epoch := time.Unix(0, 0).UTC()
	start := time.Date(2026, time.September, 30, 12, 0, 0, 0, time.UTC)
	stopped := start.Add(2 * time.Minute)
	handover := stopped.Add(gap)
	end := handover.Add(window + 2*time.Minute)
	positionAt := func(at time.Time, d time.Duration) int64 { return int64(at.Sub(epoch) / d) }
	closed := api.IntervalReconfigured
	if gap > 0 {
		closed = api.IntervalChannelStopped
	}

	opened1 := api.ConfigurationOpened{ConfigID: 1, Grid: gridOf(oldD), Tracks: []api.TrackID{trackV0},
		Inits: []api.InitRef{{Track: trackV0, Version: 1, ParamSets: aac, Bandwidth: 128_000}}, Opened: start}
	opened2 := api.ConfigurationOpened{ConfigID: 2, Grid: gridOf(newD), Tracks: []api.TrackID{trackV0},
		Inits: []api.InitRef{{Track: trackV0, Version: 1, ParamSets: aac, Bandwidth: 128_000}}, Opened: handover}
	events := []api.TimelineEvent{
		opened1,
		api.IntervalOpened{ConfigID: 1, IntervalID: 1, Anchor: api.TimingAnchor{At: start}, Opened: start},
		api.IntervalClosed{ConfigID: 1, IntervalID: 1, Reason: closed, Closed: stopped},
		opened2,
		api.IntervalOpened{ConfigID: 2, IntervalID: 1, Anchor: api.TimingAnchor{At: handover}, Opened: handover},
	}

	write := func(session api.SegmentWriteSession, seg int64) {
		t.Helper()
		if err := session.AppendChunk(trackV0, seg, bytesFor(seg)); err != nil {
			t.Fatalf("AppendChunk(%d): %v", seg, err)
		}
		if err := session.CompleteSegment(trackV0, seg); err != nil {
			t.Fatalf("CompleteSegment(%d): %v", seg, err)
		}
	}

	_ = memory.RecordConfiguration(channelA, opened1)
	old := openScope(t, memory, 1)
	if err := old.PutInit(trackV0, 1, retiredInit); err != nil {
		t.Fatal(err)
	}
	var fresh api.SegmentWriteSession
	oldHighest, newHighest := int64(-1), int64(-1)
	namedEver, namedAfterRelease := false, false
	for now := start; now.Before(end); now = now.Add(250 * time.Millisecond) {
		if old != nil && !now.Before(stopped) {
			_ = old.Close()
			old = nil
		}
		if now.Equal(handover) {
			_ = memory.RecordConfiguration(channelA, opened2)
			fresh = openScope(t, memory, 2)
			if err := fresh.PutInit(trackV0, 1, []byte("config 2 init")); err != nil {
				t.Fatal(err)
			}
		}
		if old != nil {
			if seg := positionAt(now, oldD); seg > oldHighest {
				write(old, seg)
				oldHighest = seg
			}
		}
		if fresh != nil {
			if seg := positionAt(now, newD); seg > newHighest {
				write(fresh, seg)
				newHighest = seg
			}
		}
		if spill != nil {
			settle(spill)
		}
		// Before the handover config 1 is the Configuration in force, and its
		// namespace is live.
		if !render || now.Before(handover) || now.Sub(start)%(2*time.Second) != 0 ||
			!namedInit(t, gridOf(newD), events, now) {
			continue
		}
		if data, err := memory.ReadInit(refFor(trackV0, 1), 1); err != nil || string(data) != string(retiredInit) {
			t.Fatalf("at %s, a manifest names config 1's init and the store answers %q, %v",
				now.Format(time.TimeOnly), data, err)
		}
		memory.mu.Lock()
		_, held := memory.tracks[trackKey{channel: channelA, configID: 1, track: trackV0}]
		memory.mu.Unlock()
		namedEver, namedAfterRelease = true, namedAfterRelease || !held
	}
	if fresh != nil {
		_ = fresh.Close()
	}

	if render {
		if namedInit(t, gridOf(newD), events, end) {
			t.Fatalf("at %s, a window past the handover, a manifest still names config 1's init; this "+
				"test measures nothing about when it may leave", end.Format(time.TimeOnly))
		}
		if !namedEver {
			t.Fatal("no manifest ever named config 1's init after the handover, so this measured nothing")
		}
		if gap > 0 && !namedAfterRelease {
			t.Errorf("no manifest named config 1's init after its namespace was released, so this case does " +
				"not tell an init released with its namespace from one released when the documents let go")
		}
	}
	for key := range memory.inits {
		if key.configID == 1 {
			t.Errorf("config 1's init v%d is still held %s after the handover", key.version, end.Sub(handover))
		}
	}
	if spill == nil {
		return
	}
	spill.mu.Lock()
	defer spill.mu.Unlock()
	for key := range spill.resident {
		if key.configID == 1 {
			t.Errorf("the spill's resident book still has config 1's %s: %d", key.track, spill.resident[key])
		}
	}
	for key := range spill.contiguous {
		if key.configID == 1 {
			t.Errorf("the spill's contiguous book still has config 1's %s: %d", key.track, spill.contiguous[key])
		}
	}
}
