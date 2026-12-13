package store

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// The programme journal, and why this tier keeps one.
//
// internal/timeline's log lives in the process, which resumption.go explains
// costs a restart its Configuration; it costs the Programmes too. The writer
// appends a programme.entry row for each Programme, stamped with its start,
// when the channel first has it on air, with what the schedule said of it,
// and a node restarted over a volume full of that media
// listed none of the Programmes it aired as: the guide and the recordings
// started over (user, 2026-11-04). So this file keeps those rows beside the
// channel's namespaces, at segdir/{channel}/.programmes.jsonl, appended as each
// is recorded and read back when the channel opens, so the log is told them
// again. A line each, in the resumption record's framing ({"type","event"}):
// an append is one write of one line, a crash inside one costs that line, and
// an operator reads the file with jq a line at a time (user, 2026-11-04: JSON
// lines for now).
//
// It is not the log and does not try to be. With the timeline's database under
// segdir (HA-1, #2259) the log answers for itself: the journal is still read at
// every open, and internal/channel replays only the Programmes the log does not
// hold (journalledProgrammes), so a log the database brought back gets nothing
// twice and a segdir written before the database gets its Programmes back.

// programmeJournalName is the journal's file name, a sibling of the namespaces
// and of the resumption record, and hidden for the record's reason.
const programmeJournalName = ".programmes.jsonl"

// ErrJournalCorrupt reports a journal line that does not decode: one a process
// died while appending, or one this binary does not recognise. The rows around
// it are still returned, and the next rewrite leaves it out.
var ErrJournalCorrupt = errors.New("store: a programme journal line does not decode")

// RecordProgramme appends one Programme row to the channel's journal and syncs
// it before returning, since the point of the line is to outlive the process.
//
// It takes no lock, for RecordConfiguration's reason: it writes one file beside
// the layout, and the one other writer of that file, Programmes' rewrite, runs
// when the channel opens, before its writer records anything, and under the same
// hold as this write: while the tier is held it waits for Release.
func (s *Spill) RecordProgramme(channel api.ChannelID, entry api.ProgrammeEntry) error {
	write := func() error { return s.writeProgramme(channel, entry) }
	return s.unlessHeld(heldWrite{write: write}, write)
}

// writeProgramme is RecordProgramme's write, once the tier is not held.
func (s *Spill) writeProgramme(channel api.ChannelID, entry api.ProgrammeEntry) error {
	line, err := journalLine(entry)
	if err != nil {
		return fmt.Errorf("store: encoding %s's programme %s: %w", channel, entry.ProgrammeID, err)
	}
	dir := filepath.Join(s.dir, pathComponent(string(channel)))
	if err = os.MkdirAll(dir, spillDirMode); err != nil {
		return fmt.Errorf("store: making %s for the programme journal: %w", dir, err)
	}
	path := filepath.Join(dir, programmeJournalName)
	file, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, spillFileMode) //nolint:gosec // segdir plus a sanitised channel id
	if err != nil {
		return fmt.Errorf("store: opening %s: %w", path, err)
	}
	if err = writeAndSync(file, line); err != nil {
		_ = file.Close()
		return fmt.Errorf("store: appending to %s: %w", path, err)
	}
	if err = file.Close(); err != nil {
		return fmt.Errorf("store: closing %s: %w", path, err)
	}
	return nil
}

// Programmes reads the channel's journal back: the rows whose span ends after
// floor, in the order they were recorded. When it read anything else — a row
// that has left the window, a line that does not decode — it rewrites the file
// to the rows it returns, temp file plus rename as for the resumption record,
// so the journal holds no more than the window. A missing journal is no rows
// and no error; a line that does not decode is reported as ErrJournalCorrupt
// beside the rows that did.
//
// The rewrite is a write like RecordProgramme's, so a held tier does not run it:
// the running node may still append to the file. It keeps it, and Release runs
// it, reading the file again then, with the floor this read was given (#2687).
func (s *Spill) Programmes(channel api.ChannelID, floor time.Time) ([]api.ProgrammeEntry, error) {
	dir := filepath.Join(s.dir, pathComponent(string(channel)))
	rows, dropped, corrupt, err := readJournal(filepath.Join(dir, programmeJournalName), floor)
	if err != nil {
		return nil, err
	}
	if dropped {
		prune := func() error { return pruneJournal(dir, floor) }
		if err = s.unlessHeld(heldWrite{write: prune}, prune); err != nil {
			return rows, errors.Join(corrupt, err)
		}
	}
	return rows, corrupt
}

// pruneJournal is Programmes' rewrite: it reads the journal again and rewrites
// it to the rows past floor, when it holds any other. It does not ask whether
// the tier is held, for Release runs it with the gate taken.
func pruneJournal(dir string, floor time.Time) error {
	rows, dropped, _, err := readJournal(filepath.Join(dir, programmeJournalName), floor)
	if err != nil || !dropped {
		return err
	}
	return rewriteJournal(dir, rows)
}

// readJournal decodes the journal at path: the rows past floor, whether it read
// any other line, and the first line that does not decode, as ErrJournalCorrupt.
func readJournal(path string, floor time.Time) (rows []api.ProgrammeEntry, dropped bool, corrupt, err error) {
	body, err := os.ReadFile(path) //nolint:gosec // segdir plus a sanitised channel id
	switch {
	case errors.Is(err, os.ErrNotExist):
		return nil, false, nil, nil
	case err != nil:
		return nil, false, nil, fmt.Errorf("store: reading %s: %w", path, err)
	}
	for i, line := range bytes.Split(body, []byte("\n")) {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		entry, err := decodeJournalLine(line)
		if err != nil {
			if corrupt == nil {
				corrupt = fmt.Errorf("%w: %s line %d: %w", ErrJournalCorrupt, path, i+1, err)
			}
			dropped = true
			continue
		}
		if !entry.To.After(floor) {
			dropped = true
			continue
		}
		rows = append(rows, entry)
	}
	return rows, dropped, corrupt, nil
}

func journalLine(entry api.ProgrammeEntry) ([]byte, error) {
	eventType, payload, err := api.MarshalEvent(entry)
	if err != nil {
		return nil, err
	}
	body, err := json.Marshal(configurationRecord{Type: eventType, Event: payload})
	if err != nil {
		return nil, err
	}
	return append(body, '\n'), nil
}

func decodeJournalLine(line []byte) (api.ProgrammeEntry, error) {
	var framed configurationRecord
	if err := json.Unmarshal(line, &framed); err != nil {
		return api.ProgrammeEntry{}, err
	}
	event, err := api.UnmarshalEvent(framed.Type, framed.Event)
	if err != nil {
		return api.ProgrammeEntry{}, err
	}
	entry, ok := event.(api.ProgrammeEntry)
	if !ok {
		return api.ProgrammeEntry{}, fmt.Errorf("a %s and not a programme.entry", framed.Type)
	}
	return entry, nil
}

// rewriteJournal replaces the journal with rows, or removes it when there are
// none, so a reader never sees half a file.
func rewriteJournal(dir string, rows []api.ProgrammeEntry) error {
	path := filepath.Join(dir, programmeJournalName)
	if len(rows) == 0 {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("store: removing %s: %w", path, err)
		}
		return nil
	}
	var body []byte
	for _, entry := range rows {
		line, err := journalLine(entry)
		if err != nil {
			return fmt.Errorf("store: encoding %s for %s: %w", entry.ProgrammeID, path, err)
		}
		body = append(body, line...)
	}
	temp, err := os.CreateTemp(dir, programmeJournalName+".*")
	if err != nil {
		return fmt.Errorf("store: opening a temporary file for %s: %w", path, err)
	}
	name := temp.Name()
	if err = writeAndSync(temp, body); err == nil {
		err = temp.Chmod(spillFileMode)
	}
	if closeErr := temp.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = os.Rename(name, path)
	}
	if err != nil {
		_ = os.Remove(name)
		return fmt.Errorf("store: rewriting %s: %w", path, err)
	}
	return nil
}

// isProgrammeJournal reports whether one entry at the ConfigID level is a
// channel's journal: the exact name, and a regular file, for
// isConfigurationRecord's reasons.
func isProgrammeJournal(entry os.DirEntry) bool {
	return entry.Type().IsRegular() && entry.Name() == programmeJournalName
}

// isProgrammeJournalTemp reports whether one entry at the ConfigID level is a
// rewrite that never reached its rename, which the sweep unlinks under any
// channel for isConfigurationRecordTemp's reasons.
func isProgrammeJournalTemp(entry os.DirEntry) bool {
	return entry.Type().IsRegular() && strings.HasPrefix(entry.Name(), programmeJournalName+".")
}
