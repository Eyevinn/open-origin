package main

import (
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/store"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// A concern file: the node's timeline as the database under segdir, and what a
// start does with a file it cannot open or a newer binary wrote (#2259, HA-1).

// TestTheNodesTimelineIsTheDatabaseUnderSegdir is #2259's wiring: with segdir
// the log is the database at <segdir>/.state/timeline.db (user, 2026-11-21),
// which a second open reads back; a file that will not open costs the history
// with a warning, never the start; without segdir the log is in memory.
func TestTheNodesTimelineIsTheDatabaseUnderSegdir(t *testing.T) {
	cfg := configWithChannels("demo")
	cfg.Node.SegDir = t.TempDir()
	cfg.Node.SegDirQuota = 1 << 30
	logger, out := captureLog(t)

	events := openTimeline(cfg, logger)
	appender, err := events.OpenAppend(t.Context(), api.WriteScope{Channel: "demo", ConfigID: 1})
	if err != nil {
		t.Fatalf("OpenAppend: %v", err)
	}
	for i := range 3 {
		row := api.StateChange{ChannelID: "demo", State: "LIVE", Changed: time.Unix(int64(i), 0)}
		if err := appender.Append(row); err != nil {
			t.Fatalf("Append: %v", err)
		}
	}
	if err := events.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := os.Stat(store.TimelineDatabase(cfg.Node.SegDir)); err != nil {
		t.Fatalf("no database at %s: %v", store.TimelineDatabase(cfg.Node.SegDir), err)
	}
	reopened := openTimeline(cfg, logger)
	if got := reopened.Replayed(); got != 3 {
		t.Errorf("the second start read back %d rows, want the 3 the first wrote", got)
	}
	_ = reopened.Close()
	if out.Len() != 0 {
		t.Errorf("a database that opens logged %q", out.String())
	}

	if err := os.WriteFile(store.TimelineDatabase(cfg.Node.SegDir), []byte("not a database"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, suffix := range []string{"-wal", "-shm"} {
		_ = os.Remove(store.TimelineDatabase(cfg.Node.SegDir) + suffix)
	}
	corrupt := openTimeline(cfg, logger)
	t.Cleanup(func() { _ = corrupt.Close() })
	if got := corrupt.Replayed(); got != 0 {
		t.Errorf("a corrupt file replayed %d rows", got)
	}
	if !strings.Contains(out.String(), "the timeline database could not be opened") {
		t.Errorf("a corrupt database started without a warning; the log holds %q", out.String())
	}
	if body, _ := os.ReadFile(store.TimelineDatabase(cfg.Node.SegDir)); string(body) != "not a database" {
		t.Errorf("the start rewrote a file it could not open; it is left for whoever looks into it")
	}

	cfg.Node.SegDir = ""
	if memory := openTimeline(cfg, logger); memory.Replayed() != 0 {
		t.Errorf("a node without segdir replayed rows")
	}
}

// TestAFileANewerBinaryWroteIsMarkedSoTheReupgradeSetsItAside is HA-10's
// marker over a rollback: the older binary cannot read the newer file, serves
// from memory, and marks it, leaving its bytes alone. The newer binary that
// comes back sets it aside instead of replaying a log older than what the
// rollback served. The row's version is lowered back to stand in for the newer
// binary, which reads it.
func TestAFileANewerBinaryWroteIsMarkedSoTheReupgradeSetsItAside(t *testing.T) {
	cfg := configWithChannels("demo")
	cfg.Node.SegDir = t.TempDir()
	cfg.Node.SegDirQuota = 1 << 30
	logger, _ := captureLog(t)
	path := store.TimelineDatabase(cfg.Node.SegDir)

	events := openTimeline(cfg, logger)
	appender, err := events.OpenAppend(t.Context(), api.WriteScope{Channel: "demo", ConfigID: 1})
	if err != nil {
		t.Fatalf("OpenAppend: %v", err)
	}
	if err := appender.Append(api.StateChange{ChannelID: "demo", State: "LIVE", Changed: time.Unix(1, 0)}); err != nil {
		t.Fatalf("Append: %v", err)
	}
	_ = events.Close()
	version := func(v int) {
		t.Helper()
		db, err := sql.Open("sqlite", path)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = db.Close() }()
		if _, err := db.Exec(`UPDATE timeline_event SET schema_version = $1`, v); err != nil {
			t.Fatal(err)
		}
	}
	version(99) // written by a newer binary

	rollback := openTimeline(cfg, logger)
	_ = rollback.Close()
	if _, err := os.Stat(path + ".untrusted"); err != nil {
		t.Fatalf("the rollback that could not read a newer file left no marker beside it: %v", err)
	}

	version(1) // the newer binary, back, reads its own rows
	reupgrade := openTimeline(cfg, logger)
	t.Cleanup(func() { _ = reupgrade.Close() })
	if got := reupgrade.Replayed(); got != 0 {
		t.Errorf("the re-upgrade replayed %d rows older than what the rollback served; it must start empty", got)
	}
	if aside, _ := filepath.Glob(path + ".broken-*"); len(aside) == 0 {
		t.Errorf("no timeline.db.broken-<time> beside the new file; the newer one is kept")
	}
}

// TestAFileThatFailedToOpenIsSetAsideByTheNextStartThatCanOpenIt is the user's
// decision of 2026-11-21 on a failed open: the run that could not open the file
// served from memory, so its rows are not in it, and a later start that opens
// it must not replay the older log it holds. The file refuses one start (its
// mode denies the read) and opens at the next, which sets it aside and starts
// from an empty log, so each channel resumes from its packs and .configuration.
func TestAFileThatFailedToOpenIsSetAsideByTheNextStartThatCanOpenIt(t *testing.T) {
	cfg := configWithChannels("demo")
	cfg.Node.SegDir = t.TempDir()
	cfg.Node.SegDirQuota = 1 << 30
	logger, _ := captureLog(t)
	path := store.TimelineDatabase(cfg.Node.SegDir)

	events := openTimeline(cfg, logger)
	appender, err := events.OpenAppend(t.Context(), api.WriteScope{Channel: "demo", ConfigID: 1})
	if err != nil {
		t.Fatalf("OpenAppend: %v", err)
	}
	if err := appender.Append(api.StateChange{ChannelID: "demo", State: "LIVE", Changed: time.Unix(1, 0)}); err != nil {
		t.Fatalf("Append: %v", err)
	}
	_ = events.Close()

	if err := os.Chmod(path, 0); err != nil {
		t.Fatal(err)
	}
	refused := openTimeline(cfg, logger)
	_ = refused.Close()
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}

	next := openTimeline(cfg, logger)
	t.Cleanup(func() { _ = next.Close() })
	if got := next.Replayed(); got != 0 {
		t.Errorf("the start after a failed open replayed %d rows the failed run never saw; it must start "+
			"empty and resume each channel from its packs and .configuration", got)
	}
	if aside, _ := filepath.Glob(path + ".broken-*"); len(aside) == 0 {
		t.Errorf("no timeline.db.broken-<time> beside the new file; the old one is kept for forensics")
	}
}
