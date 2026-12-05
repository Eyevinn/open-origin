package timeline

import (
	"errors"
	"fmt"

	"github.com/Eyevinn/open-origin/internal/held"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// A takeover (#2264) runs two processes on one timeline file for a while, and
// only one of them may write rows. The taker holds from its start until the
// running node has sealed and it answers; the running node holds from its seal
// on and drops once the taker answered. A held log still takes every row in
// memory, so the process reads its own appends as before; only the file waits.
// A dropped log takes no row at all, in memory or for its watchers (#2389). The
// states are internal/held's; the rows and their Release are this log's.

// Hold keeps every later row out of the file until Release or Drop.
func (t *InProcess) Hold() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.held.Hold()
}

// Drop discards the rows held and every later one, which neither the process's
// records nor its watchers see: the process has handed the file to another.
func (t *InProcess) Drop() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.held.Drop()
}

// Release writes the rows held, in order, after the newest row the file holds,
// and lets later rows through. The file's newest row is read back rather than
// counted here: the process that held the file before wrote rows this one never
// loaded. Release after Drop writes nothing and the log stays dropped.
//
// A held segment.concealed row for a position fromVolume names, which the
// taker serves as the volume holds it, the running node's cut, not as it cut it
// (store.Yielded.FromVolume, #2489), describes bytes nobody serves: it is not
// written, and QueryChannel no longer reads it. So is a held segments.missing
// row whose whole span, at the widest extent its held rows give it, fromVolume
// names: the running node completed it while the taker ruled it missing
// (#2501). A row for a position the taker serves as it cut it stays, and so
// does a span the volume holds only in part, whole. A withdrawn row keeps its
// place in the records, whose offsets WatchRecordsFrom counts; a watcher saw
// it at append, as it saw every held row. The row is named by its index, so a
// replayed row equal to it stays. The running node releases with a nil
// fromVolume and withdraws none. A later row of a withdrawn span is judged at
// its append (closeWithdrawnSpan), so it never stands alone as an open span.
func (t *InProcess) Release(fromVolume func(api.TrackRef, int64) bool) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.held.State() != held.On {
		return nil
	}
	released := t.held.Release()
	widest := map[missingSpan]int64{}
	for _, i := range released {
		if span, row, ok := spanOf(t.records[i]); ok {
			widest[span] = max(widest[span], row.To)
		}
	}
	var rows []Record
	for _, i := range released {
		record := t.records[i]
		if fromVolume != nil {
			if row, ok := record.Event.(api.SegmentConcealed); ok &&
				fromVolume(api.TrackRef{Channel: record.Scope.Channel, ConfigID: row.ConfigID, Track: row.Track}, row.Position) {
				t.withdraw(i)
				continue
			}
			if span, row, ok := spanOf(record); ok && volumeHolds(fromVolume, span, row.From, widest[span]) {
				t.withdraw(i)
				if t.withdrawnSpans == nil {
					t.withdrawnSpans, t.fromVolume = map[missingSpan][]int{}, fromVolume
				}
				t.withdrawnSpans[span] = append(t.withdrawnSpans[span], i)
				continue
			}
		}
		rows = append(rows, record)
	}
	if t.file == nil {
		return nil
	}
	var newest int
	if err := t.file.db.QueryRow(`SELECT COALESCE(MAX(seq), -1) FROM timeline_event`).Scan(&newest); err != nil {
		t.file.failed(err)
		t.file = nil
		return fmt.Errorf("timeline: reading the newest row back: %w", err)
	}
	t.file.next = newest + 1
	var errs []error
	for _, record := range rows {
		if err := t.file.insert(record); err != nil {
			t.file.failed(err)
			t.file = nil
			errs = append(errs, err)
			break
		}
	}
	return errors.Join(errs...)
}

// Withdrawn is the rows Release withdrew, in the order they were appended: a
// taker logs them once it has released (cmd/open-origin/takeover.go), having
// logged each at append as it logs every row. It is every row withdrawn since
// the process started, not only the latest release's, which here is the same:
// a taker holds and releases once, at its start, and a running node, which may
// hold and release at each press, releases with a nil fromVolume and withdraws
// none.
func (t *InProcess) Withdrawn() []Record {
	t.mu.Lock()
	defer t.mu.Unlock()
	var rows []Record
	for i, record := range t.records {
		if t.withdrawn[i] {
			rows = append(rows, record)
		}
	}
	return rows
}

// missingSpan names one segments.missing span, as the renderers group its
// rows (timing.MissingSegments): by channel, Configuration, track and From.
type missingSpan struct {
	ref  api.TrackRef
	from int64
}

func spanOf(record Record) (missingSpan, api.SegmentsMissing, bool) {
	row, ok := record.Event.(api.SegmentsMissing)
	ref := api.TrackRef{Channel: record.Scope.Channel, ConfigID: row.ConfigID, Track: row.Track}
	return missingSpan{ref: ref, from: row.From}, row, ok
}

// volumeHolds reports whether fromVolume names every position of [from, to).
func volumeHolds(fromVolume func(api.TrackRef, int64) bool, span missingSpan, from, to int64) bool {
	for seg := from; seg < to; seg++ {
		if !fromVolume(span.ref, seg) {
			return false
		}
	}
	return true
}

// withdraw marks the row at index i withdrawn. The caller holds t.mu.
func (t *InProcess) withdraw(i int) {
	if t.withdrawn == nil {
		t.withdrawn = map[int]bool{}
	}
	t.withdrawn[i] = true
}

// closeWithdrawnSpan judges a segments.missing row appended after Release, at
// index i, whose span Release withdrew: its closing row (#2501). Written alone
// it would read as a span still open, growing to the live edge. If the volume
// holds its span too, it is withdrawn with the rest; if not, the span is the
// taker's gap after all and stays whole: the rows withdrawn before it are
// written ahead of it and read again. It reports whether the row is withdrawn.
// The caller holds t.mu.
func (t *InProcess) closeWithdrawnSpan(i int, record Record) bool {
	span, row, ok := spanOf(record)
	earlier, withdrawn := t.withdrawnSpans[span]
	if !ok || !withdrawn {
		return false
	}
	if volumeHolds(t.fromVolume, span, row.From, row.To) {
		t.withdraw(i)
		t.withdrawnSpans[span] = append(earlier, i)
		return true
	}
	delete(t.withdrawnSpans, span)
	for _, j := range earlier {
		delete(t.withdrawn, j)
		t.insert(t.records[j])
	}
	return false
}

// insert writes record to the file, which stops taking rows at its first
// failure. The caller holds t.mu.
func (t *InProcess) insert(record Record) {
	if t.file == nil {
		return
	}
	if err := t.file.insert(record); err != nil {
		t.file.failed(err)
		t.file = nil
	}
}
