package schedule

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/testsupport"
	"github.com/Eyevinn/open-origin/internal/timing"
)

// A concern file: the XMLTV poll loop, Run, and what a slow read of the file
// costs the readers, which answer from the last good read (#1402).

// A read of the file that never returns delays no reader: NowNext,
// Observed and a table's For answer from the last good read while a poll hangs
// inside the read, and the poll's rewrite is picked up once the read returns
// (#1402 criterion 1, PRD NFR-3). The read is the seam a stalled mount would
// hang in.
func TestAHungReadDelaysNoReader(t *testing.T) {
	path := filepath.Join(t.TempDir(), "svt1.xml")
	writeXMLTV(t, path, utc("2026-10-22T13:00:00Z"), scheduleA)
	table := NewSchedules(nil)
	s := table.For("svt1", xmltvSchedule(path))
	read := utc("2026-10-22T14:00:10Z")
	s.poll(read)

	entered, release := make(chan struct{}), make(chan struct{})
	s.readFile = func(name string) ([]byte, error) {
		close(entered)
		<-release
		return os.ReadFile(name)
	}
	writeXMLTV(t, path, utc("2026-10-22T13:01:00Z"), scheduleB)
	polled := make(chan struct{})
	go func() {
		defer close(polled)
		s.poll(read.Add(PollInterval))
	}()
	<-entered

	at := read.Add(PollInterval + time.Second)
	answered := make(chan struct{})
	go func() {
		defer close(answered)
		if title := titleOn(t, s, time.Time{}, at); title != "A" {
			t.Errorf("during a hung read: %q on air, want the last good read, A", title)
		}
		if title := titleOn(t, table.For("svt1", xmltvSchedule(path)), time.Time{}, at); title != "A" {
			t.Errorf("during a hung read: a table's For answers %q on air, want A", title)
		}
		if observed, ok := s.Observed(at); !ok || !observed.Equal(read) {
			t.Errorf("during a hung read: observed %v (%t), want the last good read, %v", observed, ok, read)
		}
	}()
	select {
	case <-answered:
	case <-time.After(time.Second):
		t.Fatal("a reader waited on a read of the file that had not returned")
	}

	close(release)
	<-polled
	if title := titleOn(t, s, time.Time{}, at); title != "B" {
		t.Errorf("after the read returned: %q, want the rewrite, B", title)
	}
}

// Run polls at once and then at every PollInterval of the clock it is handed,
// stamping each good read with that clock's instant, and returns when its
// context ends (#1402).
func TestRunPollsOnItsClockUntilItsContextEnds(t *testing.T) {
	path := filepath.Join(t.TempDir(), "svt1.xml")
	writeXMLTV(t, path, utc("2026-10-22T13:00:00Z"), scheduleA)
	s := New("svt1", xmltvSchedule(path))
	reads := make(chan struct{}, 1)
	s.readFile = func(name string) ([]byte, error) {
		reads <- struct{}{}
		return os.ReadFile(name)
	}
	// waitRead returns once a poll has read the file and published what it
	// read: the poll holds s.mu from its read to its publish.
	waitRead := func() {
		<-reads
		s.mu.Lock()
		s.mu.Unlock() //nolint:staticcheck // an empty critical section: waiting for the poll to finish
	}

	clock := timing.NewScriptedClock(utc("2026-10-22T14:00:10Z"))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.Run(ctx, clock)
	}()

	waitRead()
	if observed, _ := s.Observed(clock.Now()); !observed.Equal(utc("2026-10-22T14:00:10Z")) {
		t.Errorf("the first poll's read is observed at %v, want Run's start", observed)
	}
	// Run asked for its ticker before its first poll, so no advance is lost.
	// The file is not looked at again before PollInterval has passed (decision,
	// user, 2026-10-22): a second short of it, the rewrite is still unread.
	writeXMLTV(t, path, utc("2026-10-22T13:01:00Z"), scheduleB)
	early := clock.Advance(PollInterval - time.Second)
	if !clock.SettleTicks(testsupport.WaitCap(t)) {
		t.Fatal("Run did not take its tick within the wait cap")
	}
	select {
	case <-reads:
		t.Fatal("the file was read again before PollInterval had passed")
	default:
	}
	if title := titleOn(t, s, time.Time{}, early); title != "A" {
		t.Errorf("a second before the next poll: %q, want A still", title)
	}
	at := clock.Advance(time.Second)
	waitRead()
	if title := titleOn(t, s, time.Time{}, at); title != "B" {
		t.Errorf("after one PollInterval: %q, want the rewrite, B", title)
	}
	if observed, _ := s.Observed(at); !observed.Equal(at) {
		t.Errorf("the rewrite is observed at %v, want the tick's instant, %v", observed, at)
	}

	cancel()
	<-done
	if n := clock.Tickers(); n != 0 {
		t.Errorf("Run returned holding %d tickers", n)
	}
}
