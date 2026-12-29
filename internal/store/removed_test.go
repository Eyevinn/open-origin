package store

import (
	"bytes"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// A channel a reapply removes writes nothing more, and a namespace sweeps itself
// only on its own writes, so before dev-568 everything it held — the ring, its
// inits, its open pack and fd, and every committed pack against the quota —
// stayed for the life of the process. Now the node clock sweeps it with the
// window it last ran with, and it goes one window after it stopped.

// channelB is a second channel that keeps writing throughout.
const channelB = api.ChannelID("ch-b")

// removedWindow is three partitions of K=5 at d=2s: resident is
// ceil(20s/10s)+1 = 3, so a namespace is released once the clock is in the
// third partition past its last one.
const removedWindow = 20 * time.Second

func TestARemovedChannelIsReleasedOneWindowAfterItStops(t *testing.T) {
	for _, spilled := range []bool{false, true} {
		name := "ring"
		if spilled {
			name = "spill"
		}
		t.Run(name, func(t *testing.T) {
			var removed atomic.Bool
			// The live snapshot: once removed, channelA is not declared, and the
			// lookup answers the zero Retention a removed channel gets.
			live := func(channel api.ChannelID) Retention {
				if channel == channelA && removed.Load() {
					return Retention{}
				}
				return Retention{Window: removedWindow, SegmentDuration: testD}
			}
			reporter := newRecordingReporter()
			dir := t.TempDir()
			options := Options{Retention: live, Reporter: reporter}
			var spill *Spill
			if spilled {
				var err error
				spill, err = NewSpill(SpillOptions{Dir: dir, Retention: live, Reporter: reporter})
				if err != nil {
					t.Fatal(err)
				}
				options.WriteThrough = spill
			}
			memory := NewMemory(options)

			epoch := time.Unix(0, 0).UTC()
			start := time.Date(2026, time.October, 1, 12, 0, 1, 0, time.UTC)
			// On a grid boundary, so the stop opens a segment of its own.
			stopped := start.Add(2*time.Minute - time.Second)
			end := stopped.Add(removedWindow + time.Minute)
			positionAt := func(at time.Time) int64 { return int64(at.Sub(epoch) / testD) }

			sessions := map[api.ChannelID]api.SegmentWriteSession{}
			for _, channel := range []api.ChannelID{channelA, channelB} {
				_ = memory.RecordConfiguration(channel, api.ConfigurationOpened{ConfigID: 1, Grid: gridOf(testD)})
				session, err := memory.OpenWrite(t.Context(), api.WriteScope{Channel: channel, ConfigID: 1})
				if err != nil {
					t.Fatal(err)
				}
				if err := session.PutInit(trackV0, 1, []byte("init "+channel)); err != nil {
					t.Fatal(err)
				}
				sessions[channel] = session
			}
			write := func(channel api.ChannelID, seg int64) {
				t.Helper()
				if err := sessions[channel].AppendChunk(trackV0, seg, bytesFor(seg)); err != nil {
					t.Fatalf("%s AppendChunk(%d): %v", channel, seg, err)
				}
				if err := sessions[channel].CompleteSegment(trackV0, seg); err != nil {
					t.Fatalf("%s CompleteSegment(%d): %v", channel, seg, err)
				}
			}
			refA := api.TrackRef{Channel: channelA, ConfigID: 1, Track: trackV0}
			refB := api.TrackRef{Channel: channelB, ConfigID: 1, Track: trackV0}
			held := func(channel api.ChannelID) bool {
				memory.mu.Lock()
				defer memory.mu.Unlock()
				_, known := memory.tracks[trackKey{channel: channel, configID: 1, track: trackV0}]
				return known
			}

			last := map[api.ChannelID]int64{channelA: -1, channelB: -1}
			var releasedAt time.Time
			for now := start; now.Before(end); now = now.Add(250 * time.Millisecond) {
				if now.Equal(stopped) {
					// A reapply installs the snapshot without the channel
					// before it stops it, and the stop pads and completes the
					// segment in flight: channelA's last segment opens under
					// the zero Retention the live lookup now answers.
					removed.Store(true)
				}
				for channel := range sessions {
					if seg := positionAt(now); seg > last[channel] {
						write(channel, seg)
						last[channel] = seg
					}
				}
				if now.Equal(stopped) {
					_ = sessions[channelA].Close()
					delete(sessions, channelA)
					memory.Forget(channelA)
				}
				if now.Sub(start)%time.Second == 0 {
					memory.SweepRemoved(now)
				}
				if now.Before(stopped) {
					continue
				}

				// Until one window after its last segment ended, every position
				// of it the window at now still covers reads back — what a view
				// pinned at now lists — and so does its init.
				lastInstant := epoch.Add(time.Duration(last[channelA]+1) * testD)
				if now.Before(lastInstant.Add(removedWindow)) {
					oldest := max(last[channelA]-int64(removedWindow/testD)+1, positionAt(now.Add(-removedWindow)))
					for seg := oldest; seg <= last[channelA]; seg++ {
						if _, _, err := memory.Read(refA, seg); err != nil {
							t.Fatalf("at %s, %s after channelA stopped, its position %d inside the window "+
								"does not read back: %v", now.Format(time.TimeOnly), now.Sub(stopped), seg, err)
						}
					}
					if _, err := memory.ReadInit(refA, 1); err != nil {
						t.Fatalf("at %s, channelA's init is gone inside the window: %v", now.Format(time.TimeOnly), err)
					}
				}
				if releasedAt.IsZero() && !held(channelA) {
					releasedAt = now
					if releasedAt.Before(lastInstant.Add(removedWindow)) {
						t.Errorf("channelA was released %s after its last segment ended, inside its %s window",
							releasedAt.Sub(lastInstant), removedWindow)
					}
				}
			}

			if releasedAt.IsZero() {
				t.Fatalf("channelA is still held %s after it stopped, with a %s window", end.Sub(stopped), removedWindow)
			}
			if late := releasedAt.Sub(stopped); late > removedWindow+2*10*time.Second+time.Second {
				t.Errorf("channelA was released %s after it stopped, past its window and two partitions", late)
			}
			for key := range memory.inits {
				if key.channel == channelA {
					t.Errorf("channelA's init v%d is still held after its release", key.version)
				}
			}
			if _, _, err := memory.Read(refA, last[channelA]); !errors.Is(err, ErrNotFound) {
				t.Errorf("channelA's last position after the release: %v, want ErrNotFound", err)
			}
			reporter.mu.Lock()
			reported := append([]api.TrackRef(nil), reporter.released...)
			reporter.mu.Unlock()
			if len(reported) != 1 || reported[0] != refA {
				t.Errorf("the reporter was told of releases %v, want only %v", reported, refA)
			}

			// The channel that kept writing is untouched: its window reads back.
			if !held(channelB) {
				t.Fatal("channelB, which kept writing, was released")
			}
			for seg := last[channelB] - int64(removedWindow/testD) + 1; seg <= last[channelB]; seg++ {
				if _, _, err := memory.Read(refB, seg); err != nil {
					t.Fatalf("channelB's position %d inside its window does not read back: %v", seg, err)
				}
			}

			if spill == nil {
				return
			}
			spill.Settle()
			var packsA []string
			var onDisk int64
			if err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
				if err != nil || entry.IsDir() || !strings.HasSuffix(path, packSuffix) {
					return err
				}
				info, statErr := entry.Info()
				if statErr != nil {
					return statErr
				}
				onDisk += info.Size()
				if strings.Contains(path, string(os.PathSeparator)+string(channelA)+string(os.PathSeparator)) {
					packsA = append(packsA, path)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if len(packsA) != 0 {
				t.Errorf("channelA's packs are still on the volume after its release: %v", packsA)
			}
			spill.mu.Lock()
			defer spill.mu.Unlock()
			if _, open := spill.open[keyOf(refA)]; open {
				t.Error("channelA's open pack, and its fd, are still held after its release")
			}
			if spill.total != onDisk {
				t.Errorf("the quota counts %d bytes and the volume holds %d: channelA's were not credited back",
					spill.total, onDisk)
			}
			if _, kept := spill.resident[keyOf(refA)]; kept {
				t.Error("channelA is still on the spill's resident books")
			}
		})
	}
}

// TestACorruptSpillPackIsCountedAndNamedOnce is dev-570's store half: a committed
// pack that does not read back reaches the caller as ErrPackCorrupt through
// Memory.Read, every such read is counted, and the pack is named in one WARN
// however many viewers seek through it. A clean miss is neither.
func TestACorruptSpillPackIsCountedAndNamedOnce(t *testing.T) {
	dir := t.TempDir()
	ret := fixedRetention(Retention{Window: time.Minute, SegmentDuration: testD})
	reporter := newRecordingReporter()
	spill, err := NewSpill(SpillOptions{Dir: dir, Retention: ret, Reporter: reporter})
	if err != nil {
		t.Fatal(err)
	}
	var log bytes.Buffer
	memory := NewMemory(Options{WriteThrough: spill, Retention: ret, Reporter: reporter,
		Logger: slog.New(slog.NewTextHandler(&log, nil))})
	session := openSession(t, memory, 1)
	// Three partitions: the ring keeps the hot tail of the last two, so
	// partition 0 is read back from its committed pack.
	writeSegments(t, session, 3*testPartition)
	if _, _, err := memory.Read(refFor(trackV0, 1), 0); err != nil {
		t.Fatalf("partition 0 does not read back before it is corrupted: %v", err)
	}

	path := packPathIn(dir, 0)
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// One bit of the index, which the footer's CRC covers.
	body[len(body)-int(mfraSize(nil))-packFooterSize-1] ^= 0x01
	if err := os.WriteFile(path, body, 0o644); err != nil {
		t.Fatal(err)
	}

	for range 2 {
		if _, _, err := memory.Read(refFor(trackV0, 1), 0); !errors.Is(err, ErrPackCorrupt) {
			t.Fatalf("a corrupt pack read back as %v, want ErrPackCorrupt", err)
		}
	}
	if _, _, err := memory.Read(refFor(trackV0, 1), 10*testPartition); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a position never written read back as %v, want ErrNotFound", err)
	}

	reporter.mu.Lock()
	failures := reporter.readFailures
	reporter.mu.Unlock()
	if failures != 2 {
		t.Errorf("two reads of a corrupt pack and one miss counted %d read failures, want 2", failures)
	}
	lines := strings.Split(strings.TrimSpace(log.String()), "\n")
	if len(lines) != 1 || !strings.Contains(lines[0], "level=WARN") || !strings.Contains(lines[0], path) {
		t.Errorf("want one WARN naming %s, got:\n%s", path, log.String())
	}
}

// TestKeptPacksOfAChannelThatNeverWritesLeaveOneWindowAfterStartup (dev-661): a
// configured channel's previous run's packs are kept and counted at startup, and
// only an eviction of one of this run's namespaces took them off the books. A
// channel that opens no namespace in this run (its encoder never came back, the
// hub refused it, a reapply removed it first) held them against the quota until
// the next restart. The node clock now ages them: one window after the first
// sweep that found the channel idle, they leave the volume and the quota.
func TestKeptPacksOfAChannelThatNeverWritesLeaveOneWindowAfterStartup(t *testing.T) {
	for _, forgotten := range []bool{true, false} {
		name := "never started"
		if forgotten {
			name = "forgotten"
		}
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			for p := int64(0); p < 3; p++ {
				seedCommittedPack(t, dir, string(channelA), "1", "v0", p, testPartition)
			}
			spill := newSpillWith(t, dir, removedWindow, 1<<20, nil)
			if _, err := spill.ReclaimPreviousRuns([]api.ChannelID{channelA}); err != nil {
				t.Fatal(err)
			}
			kept := spill.quotaTotal()
			if kept == 0 || onTheVolume(t, dir) != kept {
				t.Fatalf("the fixture kept %d bytes against %d on the volume", kept, onTheVolume(t, dir))
			}
			memory := memoryOver(spill, removedWindow)
			if forgotten {
				memory.Forget(channelA)
			}

			start := time.Date(2026, time.October, 3, 12, 0, 0, 0, time.UTC)
			memory.SweepRemoved(start)
			memory.SweepRemoved(start.Add(removedWindow - time.Nanosecond))
			if total := spill.quotaTotal(); total != kept {
				t.Fatalf("inside the first window the quota counts %d, want the kept %d still there", total, kept)
			}
			memory.SweepRemoved(start.Add(removedWindow))
			if total, volume := spill.quotaTotal(), onTheVolume(t, dir); total != 0 || volume != 0 {
				t.Errorf("one window after startup the quota counts %d and the volume holds %d, want 0 and 0",
					total, volume)
			}
		})
	}
}

// TestKeptPacksOfAChannelThatWritesAreLeftToItsEvictions: a channel holding a
// namespace in this run is not idle, so the node clock leaves its kept packs to
// the evictions its own writes drive (dev-661).
func TestKeptPacksOfAChannelThatWritesAreLeftToItsEvictions(t *testing.T) {
	dir := t.TempDir()
	seedCommittedPack(t, dir, string(channelA), "1", "v0", 0, testPartition)
	spill := newSpillWith(t, dir, removedWindow, 1<<20, nil)
	if _, err := spill.ReclaimPreviousRuns([]api.ChannelID{channelA}); err != nil {
		t.Fatal(err)
	}
	kept := spill.quotaTotal()
	memory := memoryOver(spill, removedWindow)
	session, err := memory.OpenWrite(t.Context(), api.WriteScope{Channel: channelA, ConfigID: 1})
	if err != nil {
		t.Fatal(err)
	}
	if err := session.AppendChunk(trackV0, 3*testPartition, []byte("live")); err != nil {
		t.Fatal(err)
	}

	start := time.Date(2026, time.October, 3, 12, 0, 0, 0, time.UTC)
	memory.SweepRemoved(start)
	memory.SweepRemoved(start.Add(time.Hour))
	if total := spill.quotaTotal(); total != kept {
		t.Errorf("a channel holding a namespace had its kept packs aged on the clock: the quota counts %d, want %d",
			total, kept)
	}
}

// TestAChannelReAdmittedWhileTheSweepSealsKeepsItsOpenPack: SweepRemoved reads
// the removed set under m.mu and seals each channel's open packs after letting
// it go. A writer that re-opened the channel in between (OpenWrite takes the
// mark back) and wrote had its open pack sealed under it, and its next write to
// the same partition opened a second pack beside the first (dev-970, the
// pre-existing gap dev-955's G3 recorded; dev-900's failed-then-re-admitted path
// reaches it too).
func TestAChannelReAdmittedWhileTheSweepSealsKeepsItsOpenPack(t *testing.T) {
	spill := newSpillWith(t, t.TempDir(), removedWindow, 1<<20, nil)
	memory := memoryOver(spill, removedWindow)
	write := func(session api.SegmentWriteSession, seg int64) {
		t.Helper()
		if err := session.AppendChunk(trackV0, seg, bytesFor(seg)); err != nil {
			t.Fatal(err)
		}
		if err := session.CompleteSegment(trackV0, seg); err != nil {
			t.Fatal(err)
		}
	}

	seg := int64(100 * testPartition)
	stopped := openSession(t, memory, 0)
	write(stopped, seg)
	_ = stopped.Close()
	memory.Forget(channelA)

	memory.afterRemovedCopy = func() {
		resumed := openSession(t, memory, 0)
		write(resumed, seg+1)
	}
	memory.SweepRemoved(time.Unix(0, 0).Add(time.Duration(seg+2) * testD))

	spill.mu.Lock()
	open := spill.open[keyOf(refFor(trackV0, 1))]
	spill.mu.Unlock()
	if open == nil {
		t.Error("the sweep sealed the open pack of a channel a writer had re-opened after the sweep read the " +
			"removed set: its next write to the partition opens a second pack")
	}
}
