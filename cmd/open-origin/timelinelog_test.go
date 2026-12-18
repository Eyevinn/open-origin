package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/testsupport"
	"github.com/Eyevinn/open-origin/internal/timeline"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// This file is #1686: the node's timeline log follows the sink with
// WatchRecordsFrom and recovers by offset when the sink drops a watcher that fell
// behind, so a burst of appends past the watcher buffer leaves a complete log and
// repeated bursts leave no goroutine behind.

// burstRows is more rows than the sink lets a watcher fall behind by (64).
const burstRows = 100

// heldLog is a log destination the test can hold: while hold is locked, a
// write waits, so the timeline logger stops reading while a burst is appended
// behind it.
type heldLog struct {
	hold sync.RWMutex

	mu    sync.Mutex
	lines []string
}

func (h *heldLog) Write(p []byte) (int, error) {
	h.hold.RLock()
	defer h.hold.RUnlock()
	h.mu.Lock()
	defer h.mu.Unlock()
	h.lines = append(h.lines, string(bytes.TrimSpace(p)))
	return len(p), nil
}

// waitForLines reports whether n lines were written before t's wait cap.
func (h *heldLog) waitForLines(t testing.TB, n int) bool {
	for deadline := time.Now().Add(testsupport.WaitCap(t)); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		h.mu.Lock()
		written := len(h.lines)
		h.mu.Unlock()
		if written >= n {
			return true
		}
	}
	return false
}

// reasons returns the Reason of every logged StateChange, in the order the
// lines were written.
func (h *heldLog) reasons(t *testing.T) []string {
	t.Helper()
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []string
	for _, line := range h.lines {
		var entry struct {
			Msg   string `json:"msg"`
			Event string `json:"event"`
		}
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			t.Fatalf("a log line is not JSON: %v: %s", err, line)
		}
		if entry.Msg != "timeline event" {
			continue
		}
		var change api.StateChange
		if err := json.Unmarshal([]byte(entry.Event), &change); err != nil {
			t.Fatalf("a timeline event line does not carry a state change: %v: %s", err, entry.Event)
		}
		out = append(out, change.Reason)
	}
	return out
}

// startTimelineLog runs logTimeline into held for the test's lifetime and
// returns a function that appends one state change carrying reason.
func startTimelineLog(t *testing.T, held *heldLog) func(reason string) {
	t.Helper()
	events := timeline.New()
	t.Cleanup(func() { _ = events.Close() })
	if err := logTimeline(t.Context(), events, slog.New(slog.NewJSONHandler(held, nil))); err != nil {
		t.Fatalf("logTimeline: %v", err)
	}
	appender, err := events.OpenAppend(t.Context(), api.WriteScope{Channel: "ch-a", ConfigID: 1, Term: 1})
	if err != nil {
		t.Fatalf("OpenAppend: %v", err)
	}
	t.Cleanup(func() { _ = appender.Close() })
	at := time.Date(2026, 11, 4, 9, 12, 48, 0, time.UTC)
	return func(reason string) {
		t.Helper()
		if appendErr := appender.Append(api.StateChange{
			ChannelID: "ch-a", State: "running", Reason: reason, Changed: at,
		}); appendErr != nil {
			t.Fatalf("Append: %v", appendErr)
		}
	}
}

// heldBurst appends burstRows rows while the log is held, and returns their
// reasons.
func heldBurst(held *heldLog, appendRow func(string), label string) []string {
	held.hold.Lock()
	defer held.hold.Unlock()
	reasons := make([]string, burstRows)
	for i := range reasons {
		reasons[i] = fmt.Sprintf("%s %03d", label, i)
		appendRow(reasons[i])
	}
	return reasons
}

// TestABurstPastTheWatcherBufferLeavesTheTimelineLogComplete: a resume that
// rebuilds a long window appends more rows at once than a watcher may fall
// behind by, and the sink disconnects the operator's log as it would any slow
// reader (#1686). The log recovers what it missed and follows on: every row of
// the burst and a row appended after it are logged once each, in append order.
func TestABurstPastTheWatcherBufferLeavesTheTimelineLogComplete(t *testing.T) {
	held := &heldLog{}
	appendRow := startTimelineLog(t, held)

	want := heldBurst(held, appendRow, "burst")
	const later = "after the burst"
	appendRow(later)
	want = append(want, later)

	if !held.waitForLines(t, len(want)) {
		t.Errorf("the row appended after the burst was never logged")
	}
	if got := held.reasons(t); !slices.Equal(got, want) {
		t.Errorf("the timeline log holds %d rows, want the %d appended, once each and in order;\ngot  %q\nwant %q",
			len(got), len(want), got, want)
	}
}

// TestRepeatedBurstsLeaveNoGoroutineOfTheTimelineLogBehind: every burst closes
// the logger's watch and the logger watches again, so a goroutine kept per
// watch would grow by one a burst for the node's life, and the field trial's
// flat-goroutines check would read it as the leak it is (#1686).
func TestRepeatedBurstsLeaveNoGoroutineOfTheTimelineLogBehind(t *testing.T) {
	const bursts = 10
	held := &heldLog{}
	appendRow := startTimelineLog(t, held)

	logged := 0
	burst := func(label string) {
		t.Helper()
		logged += len(heldBurst(held, appendRow, label))
		if !held.waitForLines(t, logged) {
			t.Fatalf("the timeline log did not catch up with %s", label)
		}
	}

	burst("warm-up")
	baseline := testsupport.SettledGoroutineCount(t, testsupport.GoroutineOptions{})
	for i := range bursts {
		burst(fmt.Sprintf("burst %d", i))
	}
	testsupport.AssertNoGoroutineGrowth(t, baseline, testsupport.GoroutineOptions{
		LeakMessage: "a closed timeline watch kept its goroutine: the logger watched again " +
			"without ending the watch it lost",
	})
}
