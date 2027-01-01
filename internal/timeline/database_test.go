package timeline

import (
	"database/sql"
	"errors"
	"flag"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/testsupport"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// The embedded timeline database (dev-2259, HA-1, HA-10, HA-3): the log projected
// across a reopen, each stored version's fixture, a file set aside, and the
// writer term.

// writeV1Fixture and its successors rewrite testdata/timeline-v<N>.db. They are
// not -update: a fixture is the bytes a released version-N binary wrote, which a
// later binary reads unchanged, so it is written once, on purpose, and never by
// a golden run.
var (
	writeV1Fixture = flag.Bool("write-v1-fixture", false, "rewrite testdata/timeline-v1.db, then fail")
	writeV2Fixture = flag.Bool("write-v2-fixture", false, "rewrite testdata/timeline-v2.db, then fail")
	writeV3Fixture = flag.Bool("write-v3-fixture", false, "rewrite testdata/timeline-v3.db, then fail")
)

const (
	fixtureV1 = "testdata/timeline-v1.db"
	fixtureV2 = "testdata/timeline-v2.db"
	fixtureV3 = "testdata/timeline-v3.db"
)

// fixtureRowsV3 is fixtureRowsV2 and the row version 3 added: an SCTE-35 cue on
// channel A, a splice_null as TSDuck builds it.
func fixtureRowsV3(t *testing.T, log *InProcess) {
	t.Helper()

	fixtureRowsV2(t, log)
	appender := openAppender(t, log, 1)
	mustAppend(t, appender, api.SpliceCue{
		Splice: epoch.Add(5 * time.Minute), Announced: epoch.Add(5*time.Minute - 6*time.Second),
		Section: []byte{0xFC, 0x30, 0x11, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0xFF, 0xF0, 0x00, 0x00, 0x00, 0x00,
			0x7A, 0x4F, 0xBF, 0xFF},
	})
	_ = appender.Close()
}

// fixtureRowsV2 is fixtureRows and the row version 2 added: a same-map
// release's drift on channel A's Interval.
func fixtureRowsV2(t *testing.T, log *InProcess) {
	t.Helper()

	fixtureRows(t, log)
	appender := openAppender(t, log, 1)
	mustAppend(t, appender, api.IntervalDriftMeasured{ConfigID: 1, IntervalID: 0, Drift: -1500,
		Measured: epoch.Add(4 * time.Minute)})
	_ = appender.Close()
}

// fixtureRows feeds a log every kind of row the database holds, over two
// channels and two terms, including an Interval row its Configuration floors.
func fixtureRows(t *testing.T, log *InProcess) {
	t.Helper()

	grid := api.GridConfig{
		SegmentDuration: 2 * 90000, Timescale: 90000,
		FrameRate: api.Rational{Num: 25, Den: 1}, AvailabilityStart: epoch,
	}
	a, err := log.OpenAppend(t.Context(), api.WriteScope{Channel: channelA, ConfigID: 1, Term: 1})
	if err != nil {
		t.Fatalf("OpenAppend: %v", err)
	}
	mustAppend(t, a,
		api.ConfigurationOpened{
			ConfigID: 1, Grid: grid, Tracks: []api.TrackID{"a-main", "v720"},
			Inits:  []api.InitRef{{Track: "a-main", Version: 1}, {Track: "v720", Version: 1, Bandwidth: 3_000_000}},
			Opened: epoch, ReferenceVideo: "v720",
		},
		api.IntervalOpened{ConfigID: 1, IntervalID: 0, Anchor: api.TimingAnchor{PTS: 900, At: epoch},
			Opened: epoch.Add(-time.Second)},
		api.StateChange{ChannelID: channelA, State: api.ChannelState("LIVE"), Changed: epoch},
		api.ProgrammeEntry{ProgrammeID: "news-1", From: epoch, To: epoch.Add(30 * time.Minute), Title: "News"},
		api.FillerOpened{ConfigID: 1, From: epoch.Add(time.Minute)},
		api.SegmentsMissing{ConfigID: 1, Track: "v720", From: 30, To: 32, Detected: epoch.Add(time.Minute)},
		api.FillerClosed{ConfigID: 1, To: epoch.Add(2 * time.Minute)},
		api.IntervalClosed{ConfigID: 1, IntervalID: 0, Reason: api.IntervalAnchorBroken, Closed: epoch.Add(3 * time.Minute)},
	)
	_ = a.Close()

	b, err := log.OpenAppend(t.Context(), api.WriteScope{Channel: "ch-b", ConfigID: 4, Term: 2})
	if err != nil {
		t.Fatalf("OpenAppend: %v", err)
	}
	mustAppend(t, b,
		api.ConfigurationOpened{ConfigID: 4, Grid: grid, Tracks: []api.TrackID{"v720"},
			Inits: []api.InitRef{{Track: "v720", Version: 1}}, Opened: epoch.Add(time.Hour)},
		api.IntervalOpened{ConfigID: 4, IntervalID: 0, Anchor: api.TimingAnchor{PTS: 0, At: epoch.Add(time.Hour)},
			Opened: epoch.Add(time.Hour)},
	)
	_ = b.Close()
}

// wire is a record as the codec renders it, which is what "the same row" means
// across a file: the scope and the bytes MarshalEvent writes.
type wire struct {
	scope   api.WriteScope
	kind    api.EventType
	payload string
}

func wireOf(t *testing.T, records []Record) []wire {
	t.Helper()

	out := make([]wire, 0, len(records))
	for _, record := range records {
		kind, payload, err := api.MarshalEvent(record.Event)
		if err != nil {
			t.Fatalf("MarshalEvent: %v", err)
		}
		out = append(out, wire{record.Scope, kind, string(payload)})
	}
	return out
}

// sameProjection fails unless got holds the records want holds, in the same
// append order, and every channel queries to the same events.
func sameProjection(t *testing.T, got, want *InProcess) {
	t.Helper()

	if g, w := wireOf(t, allRecords(got)), wireOf(t, allRecords(want)); !slices.Equal(g, w) {
		t.Fatalf("the reopened log holds\n%v\nand the in-process sink fed the same rows holds\n%v", g, w)
	}
	for _, channel := range []api.ChannelID{channelA, "ch-b"} {
		g, _ := got.QueryChannel(channel, time.Time{}, time.Time{})
		w, _ := want.QueryChannel(channel, time.Time{}, time.Time{})
		if len(g) != len(w) {
			t.Fatalf("%s queries to %d events from the file and %d in memory", channel, len(g), len(w))
		}
	}
}

func openFile(t *testing.T, path string) *InProcess {
	t.Helper()

	log, err := Open(path, nil)
	if err != nil {
		t.Fatalf("Open(%s): %v", path, err)
	}
	t.Cleanup(func() { _ = log.Close() })
	return log
}

// TestALogWrittenClosedAndReopenedProjectsWhatTheInProcessSinkDoes (dev-2259): a
// restarted process projects the log the previous one left, row for row, with
// the Interval floor and the fence carried across.
func TestALogWrittenClosedAndReopenedProjectsWhatTheInProcessSinkDoes(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".state", "timeline.db")

	written := openFile(t, path)
	fixtureRows(t, written)
	if err := written.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	memory := New()
	fixtureRows(t, memory)

	reopened := openFile(t, path)
	sameProjection(t, reopened, memory)
	if got := reopened.Replayed(); got != len(allRecords(memory)) {
		t.Errorf("Replayed() = %d, want the %d rows the file holds", got, len(allRecords(memory)))
	}

	// The fence survives: the file says channel A reached term 1.
	if _, err := reopened.OpenAppend(t.Context(), api.WriteScope{Channel: channelA, Term: 0}); !errors.Is(err, api.ErrStaleTerm) {
		t.Errorf("OpenAppend at term 0 over a file holding term 1: %v, want ErrStaleTerm", err)
	}

	// And a row appended after the reopen lands after the replayed ones, and in
	// the file: a third process reads all of them.
	appender := openAppender(t, reopened, 1)
	mustAppend(t, appender, api.StateChange{ChannelID: channelA, State: api.ChannelState("DEGRADED"), Changed: epoch.Add(time.Hour)})
	_ = appender.Close()
	_ = reopened.Close()
	again := openFile(t, path)
	if got, want := len(allRecords(again)), len(allRecords(memory))+1; got != want {
		t.Errorf("a third open reads %d rows, want %d", got, want)
	}
}

// TestTheHeadReadsTheVersionOneFixtureUnchanged (dev-2259, HA-10): a file a
// version-1 binary wrote projects, under this one, the rows that binary was fed.
// A schema change that cannot read it fails here.
func TestTheHeadReadsTheVersionOneFixtureUnchanged(t *testing.T) {
	readsFixture(t, fixtureV1, *writeV1Fixture, fixtureRows)
}

// TestTheHeadReadsTheVersionTwoFixtureUnchanged is HA-10 for version 2, the
// version that added api.IntervalDriftMeasured: its rows are stamped 2, and the
// head projects them.
func TestTheHeadReadsTheVersionTwoFixtureUnchanged(t *testing.T) {
	readsFixture(t, fixtureV2, *writeV2Fixture, fixtureRowsV2)
	assertNewestRow(t, fixtureV2, 2)
}

// TestTheHeadReadsTheVersionThreeFixtureUnchanged is HA-10 for version 3, which
// added api.SpliceCue.
func TestTheHeadReadsTheVersionThreeFixtureUnchanged(t *testing.T) {
	readsFixture(t, fixtureV3, *writeV3Fixture, fixtureRowsV3)
	assertNewestRow(t, fixtureV3, 3)
}

// assertNewestRow fails unless the newest rows of the file at fixture are stamped
// version.
func assertNewestRow(t *testing.T, fixture string, version int) {
	t.Helper()

	db, err := sql.Open("sqlite", fixture+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	var newest int
	if err := db.QueryRow(`SELECT MAX(schema_version) FROM timeline_event`).Scan(&newest); err != nil {
		t.Fatal(err)
	}
	if newest != version {
		t.Errorf("%s holds rows up to version %d, want %d", fixture, newest, version)
	}
}

// readsFixture fails unless the checked-in file at fixture projects, under the
// head, the rows feed writes, or rewrites it when write is set.
func readsFixture(t *testing.T, fixture string, write bool, feed func(*testing.T, *InProcess)) {
	t.Helper()

	if write {
		_ = os.Remove(fixture)
		log := openFile(t, fixture)
		feed(t, log)
		_ = log.Close()
		for _, suffix := range []string{"-wal", "-shm"} {
			if _, err := os.Stat(fixture + suffix); err == nil {
				t.Fatalf("%s%s is still beside the fixture after Close; the fixture is one file", fixture, suffix)
			}
		}
		t.Fatalf("rewrote %s; review it, then run the test without the flag", fixture)
	}

	// A copy, since opening a file may write to it (the schema, the WAL).
	bytes, err := os.ReadFile(fixture)
	if err != nil {
		t.Fatalf("reading the fixture: %v", err)
	}
	path := filepath.Join(t.TempDir(), "timeline.db")
	if err := os.WriteFile(path, bytes, 0o600); err != nil {
		t.Fatal(err)
	}

	memory := New()
	feed(t, memory)
	sameProjection(t, openFile(t, path), memory)
}

// TestAFileANewerBinaryWroteIsNotOpened is HA-10's other half: rollback is out,
// so a row stamped with a newer version is refused rather than read as one
// this binary half understands.
func TestAFileANewerBinaryWroteIsNotOpened(t *testing.T) {
	path := filepath.Join(t.TempDir(), "timeline.db")
	log := openFile(t, path)
	fixtureRows(t, log)
	_ = log.Close()

	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE timeline_event SET schema_version = $1 WHERE seq = 0`, schemaVersion+1); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()

	if _, err := Open(path, nil); !errors.Is(err, ErrNewerSchema) {
		t.Errorf("Open over a newer row: %v, want ErrNewerSchema", err)
	}
}

// TestANewerDatabaseIsLeftAsItIs is HA-10's "leaving its bytes as they are"
// (dev-2791): the refusal changes neither the file nor its -wal and -shm. A newer
// node stopped cleanly leaves the file alone; one killed leaves its newest rows
// in the -wal, here the newer stamp itself, copied while the writer holds it.
func TestANewerDatabaseIsLeftAsItIs(t *testing.T) {
	suffixes := []string{"", "-wal", "-shm"}
	for _, killed := range []bool{false, true} {
		path := filepath.Join(t.TempDir(), "timeline.db")
		log := openFile(t, path)
		fixtureRows(t, log)
		_ = log.Close()

		db, err := sql.Open("sqlite", "file:"+path+"?_pragma=journal_mode(WAL)")
		if err != nil {
			t.Fatal(err)
		}
		db.SetMaxOpenConns(1)
		if _, err := db.Exec(`UPDATE timeline_event SET schema_version = $1 WHERE seq = 0`, schemaVersion+1); err != nil {
			t.Fatal(err)
		}
		newer := path
		if killed {
			newer = filepath.Join(t.TempDir(), "timeline.db")
			for _, suffix := range suffixes {
				bytes, err := os.ReadFile(path + suffix)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(newer+suffix, bytes, 0o600); err != nil {
					t.Fatal(err)
				}
			}
		}
		_ = db.Close()

		before := map[string]string{}
		for _, suffix := range suffixes {
			bytes, err := os.ReadFile(newer + suffix)
			if err == nil {
				before[suffix] = string(bytes)
			}
		}
		if _, err := Open(newer, nil); !errors.Is(err, ErrNewerSchema) {
			t.Fatalf("killed %v: Open over a newer row: %v, want ErrNewerSchema", killed, err)
		}
		for _, suffix := range suffixes {
			bytes, err := os.ReadFile(newer + suffix)
			if was, had := before[suffix]; had != (err == nil) || was != string(bytes) {
				t.Errorf("killed %v: the refusal changed timeline.db%s (there before %v, after %v)",
					killed, suffix, had, err == nil)
			}
		}
	}
}

// TestEveryRowThisBinaryWritesIsStampedWithItsSchemaVersion is HA-10's stamp:
// a row stamped below this binary's version would let an older binary read the
// file as its own. The rows an append, a TakeTerm and a TakeTermFrom write are
// each read back, and so are the term rows those two take over from a row an
// older binary stamped.
func TestEveryRowThisBinaryWritesIsStampedWithItsSchemaVersion(t *testing.T) {
	path := filepath.Join(t.TempDir(), "timeline.db")
	other := api.ChannelID("ch-b")
	check := func(when string) {
		t.Helper()
		db, err := sql.Open("sqlite", path)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = db.Close() }()
		for _, table := range []string{"timeline_event", "timeline_term"} {
			rows, err := db.Query(`SELECT DISTINCT schema_version FROM ` + table)
			if err != nil {
				t.Fatal(err)
			}
			var got []int
			for rows.Next() {
				var v int
				if err := rows.Scan(&v); err != nil {
					t.Fatal(err)
				}
				got = append(got, v)
			}
			_ = rows.Close()
			if !slices.Equal(got, []int{schemaVersion}) {
				t.Errorf("%s: %s holds rows stamped %v, want only %d", when, table, got, schemaVersion)
			}
		}
	}

	log := openFile(t, path)
	fixtureRows(t, log)
	if _, err := log.TakeTerm(channelA); err != nil {
		t.Fatal(err)
	}
	if _, err := log.TakeTermFrom(other, 0); err != nil {
		t.Fatal(err)
	}
	_ = log.Close()
	check("rows written new")

	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE timeline_term SET schema_version = 1`); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()
	again := openFile(t, path)
	if _, err := again.TakeTerm(channelA); err != nil {
		t.Fatal(err)
	}
	if _, err := again.TakeTermFrom(other, 1); err != nil {
		t.Fatal(err)
	}
	_ = again.Close()
	check("term rows taken over")
}

// TestASetAsideMovesTheFileItsWalAndItsShmTogether is HA-10's set-aside: left
// under its old name, a -wal would replay its frames into the empty log that
// replaces the file. Each of the three takes the one name and its own suffix,
// and none stays where it was.
func TestASetAsideMovesTheFileItsWalAndItsShmTogether(t *testing.T) {
	path := filepath.Join(t.TempDir(), "timeline.db")
	suffixes := []string{"", "-wal", "-shm"}
	for _, suffix := range suffixes {
		if err := os.WriteFile(path+suffix, []byte("body"+suffix), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := setAsideNow(path); err != nil {
		t.Fatalf("setAsideNow: %v", err)
	}
	for _, suffix := range suffixes {
		if _, err := os.Stat(path + suffix); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s is still under its old name: %v", filepath.Base(path+suffix), err)
		}
	}
	aside, _ := filepath.Glob(path + ".broken-*")
	if len(aside) != len(suffixes) {
		t.Fatalf("the set-aside left %v, want timeline.db.broken-<time> and its -wal and -shm", aside)
	}
	stamp := strings.TrimSuffix(strings.TrimSuffix(slices.Min(aside), "-shm"), "-wal")
	for _, suffix := range suffixes {
		body, err := os.ReadFile(stamp + suffix)
		if err != nil || string(body) != "body"+suffix {
			t.Errorf("%s = %q, %v; want %q", filepath.Base(stamp+suffix), body, err, "body"+suffix)
		}
	}
}

// TestAFileThatStoppedTakingRowsIsSetAsideAtTheNextStart: a write that fails
// marks the file untrusted, since what the run goes on serving is no longer in
// it, and the next Open moves the file, its -wal and its -shm aside as
// timeline.db.broken-<time> and starts from an empty log, so the channels resume
// from their packs and .configuration.
func TestAFileThatStoppedTakingRowsIsSetAsideAtTheNextStart(t *testing.T) {
	dir := filepath.Join(t.TempDir(), ".state")
	path := filepath.Join(dir, "timeline.db")

	log := openFile(t, path)
	fixtureRows(t, log)
	written := len(allRecords(log))
	_ = log.file.db.Close() // the volume stops taking the file's writes
	appender := openAppender(t, log, 1)
	mustAppend(t, appender, api.StateChange{ChannelID: channelA, State: "DEGRADED", Changed: epoch.Add(time.Hour)})
	if got := len(allRecords(log)); got != written+1 {
		t.Errorf("the log in memory holds %d rows after a failed write, want %d: the run goes on", got, written+1)
	}
	_ = log.Close()
	if _, err := os.Stat(path + ".untrusted"); err != nil {
		t.Fatalf("a failed write left no marker beside the file: %v", err)
	}

	next := openFile(t, path)
	if got := next.Replayed(); got != 0 {
		t.Errorf("the next start replayed %d rows of a file that stopped taking them; its log must be empty, "+
			"so each channel resumes from its packs and .configuration", got)
	}
	_ = next.Close()
	if _, err := os.Stat(path + ".untrusted"); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the marker is still beside the new file: %v", err)
	}
	aside, _ := filepath.Glob(path + ".broken-*")
	var kept string
	for _, name := range aside {
		if !strings.HasSuffix(name, "-wal") && !strings.HasSuffix(name, "-shm") {
			kept = name
		}
	}
	if kept == "" {
		t.Fatalf("no timeline.db.broken-<time> beside the new file (%v); the old one is kept for forensics", aside)
	}
	if old := openFile(t, kept); len(allRecords(old)) != written {
		t.Errorf("the file set aside holds %d rows, want the %d it took", len(allRecords(old)), written)
	}
}

// TestTwoSetAsidesInOneSecondKeepBothFiles: the name carries the time to the
// second, and a second set-aside inside it takes the next free name rather than
// overwrite the first one's forensics.
func TestTwoSetAsidesInOneSecondKeepBothFiles(t *testing.T) {
	path := filepath.Join(t.TempDir(), "timeline.db")
	for _, body := range []string{"first", "second"} {
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := setAsideNow(path); err != nil {
			t.Fatalf("setAsideNow: %v", err)
		}
	}
	aside, _ := filepath.Glob(path + ".broken-*")
	kept := map[string]bool{}
	for _, name := range aside {
		body, _ := os.ReadFile(name)
		kept[string(body)] = true
	}
	if !kept["first"] || !kept["second"] {
		t.Errorf("the set-aside files %v hold %v; both must be kept", aside, kept)
	}
}

// TestAWriteThatFailsWhereNothingCanBeReadStillReturns: an insert fails and
// .state/ is no longer a directory, so the marker, the rename and every Lstat
// beside the file fail with something other than "not there". The append must
// still return, since it holds the lock every append and every QueryChannel
// takes; a name that cannot be read is not a name that is taken.
func TestAWriteThatFailsWhereNothingCanBeReadStillReturns(t *testing.T) {
	dir := filepath.Join(t.TempDir(), ".state")
	// Not openFile: its cleanup Close takes the lock a stuck append holds, so a
	// regression would hang the run past the t.Fatal below instead of failing
	// it (dev-2272). The log is closed only once the append has returned.
	log, err := Open(filepath.Join(dir, "timeline.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	returned := false
	t.Cleanup(func() {
		if returned {
			_ = log.Close()
		}
	})
	fixtureRows(t, log)
	_ = log.file.db.Close()
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dir, []byte("not a directory"), 0o600); err != nil {
		t.Fatal(err)
	}

	appender := openAppender(t, log, 1)
	done := make(chan error, 1)
	go func() {
		done <- appender.Append(api.StateChange{ChannelID: channelA, State: "DEGRADED", Changed: epoch.Add(time.Hour)})
	}()
	select {
	case err := <-done:
		returned = true
		if err != nil {
			t.Errorf("Append: %v; a row the file will not take is still the log's", err)
		}
	case <-time.After(testsupport.WaitCap(t)):
		t.Fatal("the append did not return after the file failed; it holds the timeline's lock, so " +
			"every append and every QueryChannel is blocked behind it")
	}
}

// TestTheWriterTermIsTheDatabasesAndOutlivesTheProcess is the timeline half of
// dev-2262: two processes on one segdir read one writer term per channel, a take
// by either is seen by the other, and a restarted process finds it.
func TestTheWriterTermIsTheDatabasesAndOutlivesTheProcess(t *testing.T) {
	path := filepath.Join(t.TempDir(), "timeline.db")
	first, second := openFile(t, path), openFile(t, path)
	steps := []struct {
		taker, other *InProcess
		want         api.Term
	}{{first, second, 1}, {second, first, 2}, {first, second, 3}}
	for _, step := range steps {
		taken, err := step.taker.TakeTerm(channelA)
		if err != nil || taken != step.want {
			t.Fatalf("TakeTerm = %d, %v; want %d", taken, err, step.want)
		}
		if seen, err := step.other.WriterTerm(channelA); err != nil || seen != step.want {
			t.Fatalf("the other process reads term %d, %v; want %d", seen, err, step.want)
		}
	}
	_ = first.Close()
	_ = second.Close()
	if seen, err := openFile(t, path).WriterTerm(channelA); err != nil || seen != 3 {
		t.Errorf("after a restart the term is %d, %v; want 3", seen, err)
	}
}

// TestATermIsTakenFromTheOneTheSealCarriedOnly is dev-2331's guard in the
// database: a take from the term as it stands raises it, and a take from one
// another process has raised since is refused with api.ErrStaleTerm and takes
// nothing, a channel no process took included.
func TestATermIsTakenFromTheOneTheSealCarriedOnly(t *testing.T) {
	path := filepath.Join(t.TempDir(), "timeline.db")
	running, taker := openFile(t, path), openFile(t, path)
	if taken, err := taker.TakeTermFrom(channelA, 0); err != nil || taken != 1 {
		t.Fatalf("TakeTermFrom(0) on a channel no process took = %d, %v; want 1", taken, err)
	}
	if _, err := running.TakeTerm(channelA); err != nil { // the take-back: term 2
		t.Fatal(err)
	}
	if taken, err := taker.TakeTermFrom(channelA, 1); !errors.Is(err, api.ErrStaleTerm) {
		t.Fatalf("TakeTermFrom(1) after a take-back = %d, %v; want api.ErrStaleTerm", taken, err)
	}
	if taken, err := taker.TakeTermFrom(channelA, 2); err != nil || taken != 3 {
		t.Fatalf("TakeTermFrom(2) = %d, %v; want 3", taken, err)
	}
	if seen, err := running.WriterTerm(channelA); err != nil || seen != 3 {
		t.Errorf("the running process reads term %d, %v; want 3", seen, err)
	}
}
