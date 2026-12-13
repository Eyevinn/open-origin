package timeline

import (
	"errors"
	"fmt"
	"slices"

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
	if t.held.State() == held.Off {
		t.heldFrom = len(t.records)
	}
	t.held.Hold()
}

// Drop discards the rows held and every later one, which neither the process's
// records nor its watchers see: the process has handed the file to another.
func (t *InProcess) Drop() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.held.Drop()
}

// TakeBack is the running node's take-back before its seal, which held nothing
// and so runs no Release: a file the taker marked untrusted meanwhile, at a
// failed Open, is said once, closed and gone on from in memory, as Release
// does (#2686).
func (t *InProcess) TakeBack() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.file != nil && t.file.markedElsewhere() {
		t.file = nil
	}
}

// Release writes the rows held, in order, after the newest row the file holds,
// and lets later rows through. The file's newest row is read back rather than
// counted here: the process that held the file before wrote rows this one never
// loaded. Release after Drop writes nothing and the log stays dropped. A file
// the other process marked untrusted while this one held, at a failed write or
// a failed Open, is set aside at the next start whatever this one writes: the
// release adopts the other process's unkept rows from it as below, then says so
// once, closes it and goes on in memory (#2686).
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
//
// It also adopts into memory, not into the file again, each segments.missing
// row the volume did not keep (Unkept) that another process wrote to the file
// after this one loaded it: the running node's marks, made after the taker's
// start or at its answer (D-2576-2, #2576). A taker reads the file once, at
// Open, so without them it would list each of those positions with no gap
// mark. Release adopts every such row whole; ReleaseServing leaves out the
// positions this process serves itself.
func (t *InProcess) Release(fromVolume func(api.TrackRef, int64) bool) error {
	return t.ReleaseServing(fromVolume, nil)
}

// ReleaseServing is Release, adopting each unkept span without the positions
// serves names: the taker's own copies, which its ring serves until it lets
// them go and marks then (store.Spill.Release, #2576). A span adopted over
// them would list a gap over media the taker serves, and mark them twice.
func (t *InProcess) ReleaseServing(fromVolume, serves func(api.TrackRef, int64) bool) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.held.State() != held.On {
		return nil
	}
	released := t.held.Release()
	released = slices.DeleteFunc(released, func(i int) bool { return t.through[i] })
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
	if err := t.adoptUnkept(t.file.next, newest, serves); err != nil {
		t.file.failed(err)
		t.file = nil
		return fmt.Errorf("timeline: reading another process's rows back: %w", err)
	}
	t.file.next = newest + 1
	if t.file.markedElsewhere() {
		t.file = nil
		return nil
	}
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

// adoptUnkept appends to records, and to every watcher, each unkept
// segments.missing row the file holds in [from, to], with the positions serves
// names left out. The caller holds t.mu.
//
// serves is asked once per position, so a span's two rows split alike even if
// the taker's ring lets a position go between them (review-2601-r2 N2). It
// runs under t.mu, and the taker's serves is a store read, which waits for a
// commit in flight on the position's partition, and that commit's fence takes
// t.mu (WriterTerm): a cycle. It is unreachable while the taker commits only
// past the volume's top and an adopted position lies at or below it, in a
// partition the running node let go unwritten (review-2601-r2 N3).
func (t *InProcess) adoptUnkept(from, to int, serves func(api.TrackRef, int64) bool) error {
	type position struct {
		ref api.TrackRef
		seg int64
	}
	asked := map[position]bool{}
	served := func(ref api.TrackRef, seg int64) bool {
		if serves == nil {
			return false
		}
		at := position{ref, seg}
		is, ok := asked[at]
		if !ok {
			is = serves(ref, seg)
			asked[at] = is
		}
		return is
	}
	rows, err := t.file.db.Query(`SELECT channel, config_id, term, event_type, payload
		FROM timeline_event WHERE seq >= $1 AND seq <= $2 ORDER BY seq`, from, to)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var (
			channel, eventType, payload string
			configID, term              int64
		)
		if err := rows.Scan(&channel, &configID, &term, &eventType, &payload); err != nil {
			return err
		}
		event, err := api.UnmarshalEvent(api.EventType(eventType), []byte(payload))
		if err != nil {
			return err
		}
		row, ok := event.(api.SegmentsMissing)
		if !ok || !row.Unkept {
			continue
		}
		scope := api.WriteScope{Channel: api.ChannelID(channel), ConfigID: api.ConfigID(configID), Term: api.Term(term)}
		ref := api.TrackRef{Channel: scope.Channel, ConfigID: row.ConfigID, Track: row.Track}
		for seg := row.From; seg < row.To; {
			for seg < row.To && served(ref, seg) {
				seg++
			}
			end := seg
			for end < row.To && !served(ref, end) {
				end++
			}
			if end > seg {
				part := row
				part.From, part.To = seg, end
				t.adopt(Record{Scope: scope, Event: part})
			}
			seg = end
		}
	}
	return rows.Err()
}

// adopt appends a row another process wrote to records and fans it out, as
// append does with a row of this process's own. The caller holds t.mu.
func (t *InProcess) adopt(record Record) {
	t.records = append(t.records, record)
	for id, records := range t.watchers {
		select {
		case records <- record:
		default:
			delete(t.watchers, id)
			close(records)
		}
	}
}

// WriteUnkept writes to the file, while the log is held, each held
// segments.missing row the volume did not keep (Unkept) whose span's other row
// is held too, after the file's newest row, and keeps the hold: Release does
// not write them again, and Drop
// leaves them in the file. It is the running node's, once a taker's answer has
// succeeded and before it drops (D-2576-3, #2576): those marks are true of the
// volume the taker serves from, and every other held row describes positions
// the taker cut itself. A log not held, or with no file, writes nothing.
func (t *InProcess) WriteUnkept() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.held.State() != held.On || t.file == nil {
		return nil
	}
	var newest int
	if err := t.file.db.QueryRow(`SELECT COALESCE(MAX(seq), -1) FROM timeline_event`).Scan(&newest); err != nil {
		t.file.failed(err)
		t.file = nil
		return fmt.Errorf("timeline: reading the newest row back: %w", err)
	}
	t.file.next = newest + 1
	// A closed span is two equal rows, appended one at a time: a row whose
	// twin is not held yet stays held, so the file never holds one row alone,
	// which every reader takes for an open span (review-2601-r2 N1).
	type twin struct {
		scope api.WriteScope
		row   api.SegmentsMissing
	}
	first := map[twin]int{}
	for i := t.heldFrom; i < len(t.records); i++ {
		row, ok := t.records[i].Event.(api.SegmentsMissing)
		if !ok || !row.Unkept || t.through[i] {
			continue
		}
		key := twin{t.records[i].Scope, row}
		j, paired := first[key]
		if !paired {
			first[key] = i
			continue
		}
		delete(first, key)
		for _, k := range []int{j, i} {
			if err := t.file.insert(t.records[k]); err != nil {
				t.file.failed(err)
				t.file = nil
				return err
			}
			if t.through == nil {
				t.through = map[int]bool{}
			}
			t.through[k] = true
		}
	}
	return nil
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
