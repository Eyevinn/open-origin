package timeline

import (
	"errors"
	"fmt"
)

// A takeover (#2264) runs two processes on one timeline file for a while, and
// only one of them may write rows. The taker holds from its start until the
// running node has sealed and it answers; the running node holds from its seal
// on and drops once the taker answered. A held log still takes every row in
// memory, so the process reads its own appends as before; only the file waits.
type heldRows struct {
	dropped bool
	rows    []Record
}

func (h *heldRows) keep(record Record) {
	if !h.dropped {
		h.rows = append(h.rows, record)
	}
}

// Hold keeps every later row out of the file until Release or Drop.
func (t *InProcess) Hold() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.held == nil {
		t.held = &heldRows{}
	}
}

// Drop discards the rows held and every later one: the process has handed the
// file to another.
func (t *InProcess) Drop() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.held = &heldRows{dropped: true}
}

// Release writes the rows held, in order, after the newest row the file holds,
// and lets later rows through. The file's newest row is read back rather than
// counted here: the process that held the file before wrote rows this one never
// loaded. Release after Drop writes nothing and the log stays dropped.
func (t *InProcess) Release() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	held := t.held
	if held == nil || held.dropped {
		return nil
	}
	t.held = nil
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
	for _, record := range held.rows {
		if err := t.file.insert(record); err != nil {
			t.file.failed(err)
			t.file = nil
			errs = append(errs, err)
			break
		}
	}
	return errors.Join(errs...)
}
