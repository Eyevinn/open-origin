package timeline

import (
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/Eyevinn/open-origin/pkg/api"

	// The driver is pure Go, so the binary keeps building with CGO_ENABLED=0
	// (Makefile, build:; user, 2026-11-18).
	_ "modernc.org/sqlite"
)

// The database is the in-process log made durable (HA-1, #2259): every row the
// sink appends is also written to an SQLite file under segdir, and Open reads the
// file back into the log before anything appends, so a restarted process projects
// the log the previous one left. Queries and watches stay in memory. The log is a
// few rows per channel per day (ADR-0004), so holding it whole costs nothing, and
// it keeps the fence, the floor and the watcher policy exactly as they are.
//
// What is not in the file is what the charter says is not a row: the
// packaged-through watermark, the resolved-through checkpoint and the measured
// bitrate move once per segment, so they reset with the process, as counters do.
// A restart reads how far each track got off the volume's packs instead
// (internal/channel's packagedThrough).
//
// The SQL is the portable subset: TEXT and BIGINT columns, $n placeholders and
// no AUTOINCREMENT, so the same statements run on Postgres when the timeline
// moves to a database server. The append order is the seq column, assigned here,
// because WatchRecordsFrom's offset is an index into that order.
//
// Every row carries the schema version that wrote it (HA-10): a binary reads each
// version up to its own, and a file holding a newer one is not opened (no
// rollback), since a row it cannot decode is how a manifest quietly loses a
// period.

// schemaVersion is the format this binary writes. testdata/timeline-v<N>.db is
// a file written at version N, which every later binary must go on reading.
// Version 2 adds api.IntervalDriftMeasured (#2260). Every row this binary
// writes is stamped 2, so a version-1 binary refuses any file this binary wrote
// to by its version, not by a row it cannot parse.
const schemaVersion = 2

// schema creates the two tables. timeline_term holds each channel's writer term,
// the spill's fence (TakeTerm, #2262).
var schema = []string{
	`CREATE TABLE IF NOT EXISTS timeline_event (
		seq            BIGINT  NOT NULL PRIMARY KEY,
		schema_version INTEGER NOT NULL,
		channel        TEXT    NOT NULL,
		config_id      BIGINT  NOT NULL,
		term           BIGINT  NOT NULL,
		event_type     TEXT    NOT NULL,
		payload        TEXT    NOT NULL,
		at             TEXT    NOT NULL
	)`,
	`CREATE TABLE IF NOT EXISTS timeline_term (
		channel        TEXT    NOT NULL PRIMARY KEY,
		schema_version INTEGER NOT NULL,
		term           BIGINT  NOT NULL
	)`,
}

// ErrNewerSchema reports a database file written by a newer binary.
var ErrNewerSchema = errors.New("timeline: the database was written by a newer schema version")

// Open opens the database file at path, creating it and its directory if they
// do not exist, and returns the log it holds. A file that does not open, does
// not decode or was written by a newer binary is an error, and the caller
// decides what a start without it costs.
//
// A row that cannot be written later is logged once, nothing more is written,
// and the file is marked untrusted (user, 2026-11-21): it no longer holds what
// the run served, so the next Open sets it aside, beside it as
// timeline.db.broken-<time> for whoever looks into it, and starts an empty one.
// That start resumes each channel from its packs and .configuration, exactly as
// a node without the database does.
func Open(path string, logger *slog.Logger) (*InProcess, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return nil, fmt.Errorf("timeline: creating the directory of %s: %w", path, err)
	}
	if err := setAside(path, logger); err != nil {
		return nil, err
	}
	if err := refuseNewer(path); err != nil {
		return nil, fmt.Errorf("timeline: reading %s: %w", path, err)
	}
	// FULL rather than WAL's usual NORMAL: NORMAL loses the newest rows on a
	// power cut, and a row is a Configuration, an Interval or a programme, a
	// few per channel per day (ADR-0004).
	db, err := sql.Open("sqlite", "file:"+path+
		"?_pragma=journal_mode(WAL)&_pragma=synchronous(FULL)&_pragma=busy_timeout(5000)")
	if err != nil {
		return nil, fmt.Errorf("timeline: opening %s: %w", path, err)
	}
	db.SetMaxOpenConns(1)

	t := New()
	if err := t.load(db); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("timeline: reading %s: %w", path, err)
	}
	t.file = &database{db: db, path: path, logger: logger, next: len(t.records)}
	return t, nil
}

// load creates the schema if it is absent and replays every row into t.
func (t *InProcess) load(db *sql.DB) error {
	for _, statement := range schema {
		if _, err := db.Exec(statement); err != nil {
			return err
		}
	}
	if err := newer(db); err != nil {
		return err
	}

	rows, err := db.Query(`SELECT seq, channel, config_id, term, event_type, payload
		FROM timeline_event ORDER BY seq`)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var (
			seq                int64
			channel, eventType string
			configID, term     int64
			payload            string
		)
		if err := rows.Scan(&seq, &channel, &configID, &term, &eventType, &payload); err != nil {
			return err
		}
		if seq != int64(len(t.records)) {
			return fmt.Errorf("row %d follows row %d: the append order has a hole", seq, len(t.records)-1)
		}
		event, err := api.UnmarshalEvent(api.EventType(eventType), []byte(payload))
		if err != nil {
			return fmt.Errorf("row %d: %w", seq, err)
		}
		scope := api.WriteScope{Channel: api.ChannelID(channel), ConfigID: api.ConfigID(configID), Term: api.Term(term)}
		t.records = append(t.records, Record{Scope: scope, Event: t.floored(scope.Channel, event)})
		t.terms[scope.Channel] = max(t.terms[scope.Channel], scope.Term)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	t.replayed = len(t.records)
	return nil
}

// refuseNewer refuses a file a newer binary wrote before Open writes anything
// to it (HA-10 leaves its bytes as they are): the connection Open reads through
// creates the schema, and closing it folds a -wal a killed newer node left into
// the file and removes the -wal and -shm. This one reads without writing any of
// the three: with no -wal the file holds every row and immutable opens nothing
// beside it, and a -wal is read through a read-only -shm. A file this cannot
// read, or that is not there yet, is left to load, which checks again.
func refuseNewer(path string) error {
	query := "?immutable=1"
	if _, err := os.Lstat(path + "-wal"); err == nil {
		query = "?mode=ro&readonly_shm=1"
	}
	db, err := sql.Open("sqlite", "file:"+path+query)
	if err != nil {
		return nil
	}
	defer func() { _ = db.Close() }()
	if err := newer(db); errors.Is(err, ErrNewerSchema) {
		return err
	}
	return nil
}

// newer refuses a database holding a row stamped with a version above this
// binary's (HA-10).
func newer(db *sql.DB) error {
	for _, table := range []string{"timeline_event", "timeline_term"} {
		var newest int
		if err := db.QueryRow("SELECT COALESCE(MAX(schema_version), 0) FROM " + table).Scan(&newest); err != nil {
			return err
		}
		if newest > schemaVersion {
			return fmt.Errorf("%s holds version %d and this binary reads up to %d: %w",
				table, newest, schemaVersion, ErrNewerSchema)
		}
	}
	return nil
}

// Replayed is how many records Open read back from the file: the log the
// previous process left, which a consumer following only this process's rows
// watches from.
func (t *InProcess) Replayed() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.replayed
}

// TakeTerm raises channel's writer term by one and returns it (HA-3, #2262).
// The term is in the database, where every process on the segdir reads it, so a
// process that wrote under the old one is refused from its next spill write or
// commit (store.Spill.FenceWith). A log with no file, or whose file has stopped
// taking rows, holds the term in memory for the rest of the run, as it does the
// rows.
func (t *InProcess) TakeTerm(channel api.ChannelID) (api.Term, error) {
	return t.take(channel, nil)
}

// TakeTermFrom raises channel's writer term by one only while it is still from,
// and returns the new one; a term another process has raised since is refused
// with api.ErrStaleTerm. A taker takes each term so from the one the running
// node sealed under, so a running node that took its terms back is never
// fenced out by a taker that resumes after (#2331, the user 2026-11-24).
func (t *InProcess) TakeTermFrom(channel api.ChannelID, from api.Term) (api.Term, error) {
	return t.take(channel, &from)
}

// take raises channel's writer term by one, from any term when from is nil and
// only while it is still *from otherwise, and returns the new one.
func (t *InProcess) take(channel api.ChannelID, from *api.Term) (api.Term, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.file != nil {
		upsert := `INSERT INTO timeline_term (channel, schema_version, term)
			VALUES ($1, $2, $3)
			ON CONFLICT (channel) DO UPDATE SET term = timeline_term.term + 1, schema_version = $2`
		args := []any{string(channel), schemaVersion, int64(t.writers[channel]) + 1}
		if from != nil {
			upsert += `
			WHERE timeline_term.term = $4`
			args = []any{string(channel), schemaVersion, int64(*from) + 1, int64(*from)}
		}
		var term int64
		err := t.file.db.QueryRow(upsert+`
			RETURNING term`, args...).Scan(&term)
		switch {
		case from != nil && errors.Is(err, sql.ErrNoRows):
			return 0, fmt.Errorf("timeline: channel %s has moved past term %d: %w", channel, *from, api.ErrStaleTerm)
		case err == nil:
			t.writers[channel] = api.Term(term)
			return api.Term(term), nil
		}
		t.file.failed(err)
		t.file = nil
	}
	if from != nil && t.writers[channel] != *from {
		return 0, fmt.Errorf("timeline: channel %s has moved past term %d: %w", channel, *from, api.ErrStaleTerm)
	}
	t.writers[channel]++
	return t.writers[channel], nil
}

// WriterTerm is channel's writer term as the database holds it: zero for a
// channel no process has taken, and what this process took once there is no
// file.
func (t *InProcess) WriterTerm(channel api.ChannelID) (api.Term, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.file != nil {
		var term int64
		err := t.file.db.QueryRow(`SELECT term FROM timeline_term WHERE channel = $1`,
			string(channel)).Scan(&term)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			return 0, nil
		case err == nil:
			return api.Term(term), nil
		}
		t.file.failed(err)
		t.file = nil
	}
	return t.writers[channel], nil
}

// database is the file behind a durable InProcess.
type database struct {
	db     *sql.DB
	path   string
	logger *slog.Logger

	// next is the seq the next row takes: the count of rows at Open, and the
	// file's own count after a takeover's release, since the process that held
	// the file before wrote rows this one never read (takeover.go).
	next int
}

// insert writes one record at the next position in the append order.
func (d *database) insert(record Record) error {
	seq := d.next
	eventType, payload, err := api.MarshalEvent(record.Event)
	if err != nil {
		return err
	}
	_, err = d.db.Exec(`INSERT INTO timeline_event
		(seq, schema_version, channel, config_id, term, event_type, payload, at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`,
		seq, schemaVersion, string(record.Scope.Channel), int64(record.Scope.ConfigID),
		int64(record.Scope.Term), string(eventType), string(payload),
		record.Event.At().UTC().Format(time.RFC3339Nano))
	if err == nil {
		d.next++
	}
	return err
}

// untrusted is the marker a failed write leaves beside the file, and broken
// the name the next Open sets the file aside under, before a UTC time.
const (
	untrusted = ".untrusted"
	broken    = ".broken-"
)

// MarkUntrusted marks the file at path untrusted, so the next Open sets it
// aside: what the caller is about to serve will not be in it. It is how a start
// whose Open failed keeps a later one from replaying the older log the file
// still holds (user, 2026-11-21).
//
// The marker and its directory are synced: the rows are synced FULL, and a
// power cut that kept them and lost the marker would have the next start trust
// them.
func MarkUntrusted(path string) error {
	marker, err := os.OpenFile(path+untrusted, os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	if err := errors.Join(marker.Sync(), marker.Close()); err != nil {
		return err
	}
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	return errors.Join(dir.Sync(), dir.Close())
}

// failed says once that the file stopped taking rows, marks it untrusted and
// closes it. The marker is an empty file, which a volume too full for a row can
// usually still take; if it cannot, the file is set aside now instead.
func (d *database) failed(err error) {
	marked := MarkUntrusted(d.path)
	_ = d.db.Close()
	if marked != nil {
		marked = setAsideNow(d.path)
	}
	if d.logger != nil {
		d.logger.Warn("the timeline database could not take a row, so nothing more is written to it this "+
			"run and the timeline goes on in memory; the next start sets the file aside and resumes "+
			"each channel from its packs and .configuration", "path", d.path, "error", err,
			"markError", marked)
	}
}

// markedElsewhere reports whether the file carries the marker another process
// sharing it during a takeover left (#2686), and if so says once that nothing
// more is written to it this run and closes it, as failed does, less the marker,
// which is there already. A marker it cannot read is not one: the next Open
// fails on it rather than setting the file aside, so this line would not hold.
func (d *database) markedElsewhere() bool {
	if _, err := os.Lstat(d.path + untrusted); err != nil {
		return false
	}
	_ = d.db.Close()
	if d.logger != nil {
		d.logger.Warn("another process sharing the timeline database during the takeover marked it untrusted, "+
			"so nothing more is written to it this run and the timeline goes on in memory; the next start "+
			"sets the file aside and resumes each channel from its packs and .configuration", "path", d.path)
	}
	return true
}

// setAside renames a file a failed write marked untrusted, with the two files
// SQLite keeps beside it, to timeline.db.broken-<time>, and removes the marker.
// A stale -wal left under the old name would be replayed into the new file, so
// all three move. A rename that fails fails the open: the caller then runs in
// memory, which never trusts the file either.
func setAside(path string, logger *slog.Logger) error {
	if _, err := os.Lstat(path + untrusted); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return fmt.Errorf("timeline: reading %s: %w", path+untrusted, err)
	}
	if err := setAsideNow(path); err != nil {
		return err
	}
	if err := os.Remove(path + untrusted); err != nil {
		return fmt.Errorf("timeline: removing %s: %w", path+untrusted, err)
	}
	if logger != nil {
		logger.Warn("the timeline database stopped taking rows in a previous run, so it was set aside and "+
			"this start resumes each channel from its packs and .configuration; the old file is kept",
			"path", path)
	}
	return nil
}

// setAsideNow renames the file and its -wal and -shm to timeline.db.broken-<time>,
// with -1, -2 and so on after the time where an earlier set-aside already holds
// that name, so none is ever overwritten.
func setAsideNow(path string) error {
	suffixes := []string{"", "-wal", "-shm"}
	stamp := path + broken + time.Now().UTC().Format("20060102T150405Z")
	aside := stamp
	for n := 1; taken(aside, suffixes); n++ {
		aside = stamp + "-" + strconv.Itoa(n)
	}
	for _, suffix := range suffixes {
		if err := os.Rename(path+suffix, aside+suffix); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("timeline: setting %s aside: %w", path+suffix, err)
		}
	}
	return nil
}

// taken reports whether any of name's files is already on the volume. A name
// that cannot be read at all is not taken: the rename that follows fails on the
// same volume and says why, where counting it taken would loop for good under
// the lock every append takes (review r3).
func taken(name string, suffixes []string) bool {
	for _, suffix := range suffixes {
		if _, err := os.Lstat(name + suffix); err == nil {
			return true
		}
	}
	return false
}
