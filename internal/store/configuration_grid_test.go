package store

import (
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// A change to segmentDuration mints a new Configuration, and the node goes on
// holding the previous one's window: it drains under the old grid while the new
// one starts, and its span stays advertised until the window passes it (dev-498).
// The live snapshot's d is the new Configuration's, so everything this file
// asserts is about the older namespace being swept, read back and released on
// its own grid rather than on that one.

// gridOf is the grid a Configuration with segment duration d records. Its
// origin is the epoch, which every grid shares (TIME-1).
func gridOf(d time.Duration) api.GridConfig {
	return api.GridConfig{
		SegmentDuration:   int64(d) * 240000 / int64(time.Second),
		Timescale:         240000,
		FrameRate:         api.Rational{Num: 25, Den: 1},
		AvailabilityStart: time.Unix(0, 0).UTC(),
	}
}

// swap drives one channel through a segmentDuration change at the pace a live
// node sees it: config 1 on the old grid, then the snapshot swaps, config 2
// opens on the new grid while config 1 drains for a while, and then only config
// 2 writes. After every write it asks the question a manifest puts to the
// store: can every position of config 1 whose instant the window still covers
// be read back.
func swap(t *testing.T, memory *Memory, spill *Spill, live *atomic.Int64, oldD, newD time.Duration) {
	t.Helper()
	const drain = 40 * time.Second

	_ = memory.RecordConfiguration(channelA, api.ConfigurationOpened{ConfigID: 1, Grid: gridOf(oldD)})
	old := openScope(t, memory, 1)

	start := time.Date(2026, time.September, 30, 12, 0, 0, 0, time.UTC)
	epoch := time.Unix(0, 0).UTC()
	positionAt := func(at time.Time, d time.Duration) int64 { return int64(at.Sub(epoch) / d) }
	instantOf := func(seg int64, d time.Duration) time.Time { return epoch.Add(time.Duration(seg) * d) }

	write := func(session api.SegmentWriteSession, seg int64) {
		t.Helper()
		if err := session.AppendChunk(trackV0, seg, bytesFor(seg)); err != nil {
			t.Fatalf("AppendChunk(%d): %v", seg, err)
		}
		if err := session.CompleteSegment(trackV0, seg); err != nil {
			t.Fatalf("CompleteSegment(%d): %v", seg, err)
		}
	}

	oldFirst, oldHighest := positionAt(start, oldD), int64(-1)
	checkAdvertised := func(now time.Time) {
		t.Helper()
		// The retention floor a manifest trims config 1's span with, read on
		// config 1's own grid: a floor above a position the window covers
		// withdraws it from the playlist, which is the same loss as a 404.
		floor, floored := memory.RetainedFrom(channelA, 1)[trackV0]
		for seg := oldFirst; seg <= oldHighest; seg++ {
			if instantOf(seg, oldD).Before(now.Add(-window)) {
				continue
			}
			if floored && seg < floor {
				t.Fatalf("at %s, config 1's retention floor is %d, above position %d (%s) the window still covers",
					now.Format(time.TimeOnly), floor, seg, instantOf(seg, oldD).Format(time.TimeOnly))
			}
			if _, _, err := memory.Read(refFor(trackV0, 1), seg); err != nil {
				t.Fatalf("at %s, config 1's position %d (%s, inside the %s window) does not read back: %v",
					now.Format(time.TimeOnly), seg, instantOf(seg, oldD).Format(time.TimeOnly), window, err)
			}
		}
	}

	swapped := start.Add(2 * time.Minute)
	stop := swapped.Add(drain)
	end := stop.Add(window + 2*time.Minute)
	var fresh api.SegmentWriteSession
	newHighest := int64(-1)
	for now := start; now.Before(end); now = now.Add(250 * time.Millisecond) {
		if now.Equal(swapped) {
			live.Store(int64(newD))
			_ = memory.RecordConfiguration(channelA, api.ConfigurationOpened{ConfigID: 2, Grid: gridOf(newD)})
			fresh = openScope(t, memory, 2)
		}
		if now.Before(stop) {
			if seg := positionAt(now, oldD); seg > oldHighest {
				write(old, seg)
				oldHighest = seg
			}
		} else if old != nil {
			_ = old.Close()
			old = nil
			if spill != nil {
				checkSpilled(t, spill, oldFirst, oldHighest, oldD, now.Add(-window))
			}
		}
		if fresh != nil {
			if seg := positionAt(now, newD); seg > newHighest {
				write(fresh, seg)
				newHighest = seg
			}
		}
		if now.Sub(start)%(2*time.Second) == 0 {
			checkAdvertised(now)
		}
		if spill != nil {
			settle(spill)
		}
	}

	// Long past the window: config 1 is released from RAM and from the volume.
	memory.mu.Lock()
	_, held := memory.tracks[trackKey{channel: channelA, configID: 1, track: trackV0}]
	memory.mu.Unlock()
	if held {
		t.Errorf("config 1's namespace is still in RAM %s after its last write, holding %d segments; "+
			"a namespace the window has passed must be released",
			end.Sub(stop), len(memory.SegmentNumbers(refFor(trackV0, 1))))
	}
	if spill != nil {
		if packs := packsUnder(t, spill.trackDir(refFor(trackV0, 1))); len(packs) > 0 {
			t.Errorf("config 1 still has %d packs on the volume %s after its last write: %v",
				len(packs), end.Sub(stop), packs)
		}
	}
}

// checkSpilled reads config 1 out of the spill tier itself rather than through
// the chain, where the ring would answer first: every position in a committed
// pack (every partition but the one the drain ended in, which never rolled)
// whose instant is at or after from reads back through config 1's own K.
func checkSpilled(t *testing.T, spill *Spill, first, highest int64, d time.Duration, from time.Time) {
	t.Helper()
	k := partitionSize(d)
	epoch := time.Unix(0, 0).UTC()
	for seg := first; seg <= highest; seg++ {
		if partitionOf(seg, k) == partitionOf(highest, k) || epoch.Add(time.Duration(seg)*d).Before(from) {
			continue
		}
		if _, err := spill.Get(refFor(trackV0, 1), seg); err != nil {
			t.Fatalf("config 1's position %d is in a committed pack inside the window and the spill "+
				"does not read it back while the live d is another: %v", seg, err)
		}
	}
}

// settle waits for every rolled pack's commit to land. A live node's commits
// land within a partition ("one commit later", commitLocked), but swap steps
// minutes of writes in well under a second, so without this every sweep would
// meet packs still committing, whose partitions the ring keeps (dev-2307), and none
// would be left to sweep them once they land.
func settle(spill *Spill) {
	spill.committing.Range(func(_, value any) bool {
		<-value.(*committingPack).done
		return true
	})
}

// openScope opens a session for one Configuration of channelA.
func openScope(t *testing.T, memory *Memory, configID api.ConfigID) api.SegmentWriteSession {
	t.Helper()
	session, err := memory.OpenWrite(t.Context(), api.WriteScope{Channel: channelA, ConfigID: configID})
	if err != nil {
		t.Fatalf("OpenWrite(config %d): %v", configID, err)
	}
	return session
}

// packsUnder lists the pack files in one track directory.
func packsUnder(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var packs []string
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), packSuffix) {
			packs = append(packs, filepath.Join(filepath.Base(dir), entry.Name()))
		}
	}
	return packs
}

// window is the channels' advertised depth throughout.
const window = 60 * time.Second

// liveRetention is the live snapshot's lookup, whose d the test swaps when
// config 2 opens — before config 1 has finished draining.
func liveRetention(d *atomic.Int64) func(api.ChannelID) Retention {
	return func(api.ChannelID) Retention {
		return Retention{Window: window, SegmentDuration: time.Duration(d.Load())}
	}
}

var gridChanges = []struct{ oldD, newD time.Duration }{
	{2 * time.Second, 6 * time.Second},
	{6 * time.Second, 2 * time.Second},
	{1 * time.Second, 2 * time.Second},
	{2 * time.Second, 1 * time.Second},
	{500 * time.Millisecond, 2 * time.Second},
}

func TestAPreviousConfigurationIsSweptOnItsOwnGridAndReleasedFromTheRing(t *testing.T) {
	for _, change := range gridChanges {
		t.Run(change.oldD.String()+"->"+change.newD.String(), func(t *testing.T) {
			var d atomic.Int64
			d.Store(int64(change.oldD))
			memory := NewMemory(Options{Retention: liveRetention(&d)})
			swap(t, memory, nil, &d, change.oldD, change.newD)
		})
	}
}

func TestAPreviousConfigurationIsReadBackOnItsOwnGridAndReleasedFromTheVolume(t *testing.T) {
	for _, change := range gridChanges {
		t.Run(change.oldD.String()+"->"+change.newD.String(), func(t *testing.T) {
			var d atomic.Int64
			d.Store(int64(change.oldD))
			spill, err := NewSpill(SpillOptions{Dir: t.TempDir(), Retention: liveRetention(&d)})
			if err != nil {
				t.Fatal(err)
			}
			memory := NewMemory(Options{WriteThrough: spill, Retention: liveRetention(&d)})
			swap(t, memory, spill, &d, change.oldD, change.newD)
		})
	}
}
