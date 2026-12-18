package output

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/config"
	"github.com/Eyevinn/open-origin/internal/schedule"
	"github.com/Eyevinn/open-origin/internal/store"
	"github.com/Eyevinn/open-origin/internal/testsupport"
	"github.com/Eyevinn/open-origin/internal/timeline"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// A concern file: the writer's Programme rows (DEMUX-12, #1293, #1402, #1404),
// one generation's RecordProgramme against a schedule whose poll loop runs on a
// scripted clock. internal/channel/programme_test.go shares this basename and
// tests the read-back across generations that keeps a Programme to one row.

// polledSchedule is source's schedule with its poll loop running on clk until the
// test ends, once that poll loop has read the file good: what a channel's sink
// asks by its first segment (#1402). The hourly default reads nothing.
func polledSchedule(t *testing.T, clk timing.Scheduler, source *config.Schedule) *schedule.Schedule {
	t.Helper()
	plan := schedule.New("ch-a", source)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go plan.Run(ctx, clk)
	if source != nil {
		testsupport.AwaitFirstRead(t, clk, "the schedule's file", func() *schedule.Schedule { return plan })
	}
	return plan
}

// programmeWriter opens a writer on events with source's schedule (nil: the
// hourly default), at clk's instant, under term.
func programmeWriter(t *testing.T, events *timeline.InProcess, clk timing.Scheduler, term api.Term,
	source *config.Schedule) *Writer {
	t.Helper()
	return programmeWriterOn(t, events, clk, term, polledSchedule(t, clk, source))
}

// programmeWriterOn is programmeWriter on a schedule the caller built, with
// recorded the Programmes the generation read back from the log.
func programmeWriterOn(t *testing.T, events *timeline.InProcess, clk timing.Clock, term api.Term,
	plan Schedule, recorded ...api.ProgrammeID) *Writer {
	t.Helper()
	return programmeWriterWith(t, programmeOptions(events, clk, term, plan, recorded...))
}

// programmeWriterWith opens a writer on o, closed when the test ends.
func programmeWriterWith(t *testing.T, o WriterOptions) *Writer {
	t.Helper()
	writer, err := NewWriter(t.Context(), o)
	if err != nil {
		t.Fatalf("NewWriter: %v", err)
	}
	t.Cleanup(func() { _ = writer.Close() })
	return writer
}

// programmeOptions are programmeWriterOn's options.
func programmeOptions(events *timeline.InProcess, clk timing.Clock, term api.Term,
	plan Schedule, recorded ...api.ProgrammeID) WriterOptions {
	return WriterOptions{
		Channel:     "ch-a",
		ConfigID:    1,
		Term:        term,
		Store:       store.NewMemory(store.Options{}),
		Timeline:    events,
		Checkpoints: events,
		Clock:       clk,
		Grid: api.GridConfig{
			SegmentDuration:   2 * timing.VideoTimescale,
			Timescale:         timing.VideoTimescale,
			FrameRate:         api.Rational{Num: 25, Den: 1},
			AvailabilityStart: timing.Epoch(),
		},
		Tracks: []api.TrackID{"v720"},
		Inits: []Init{
			{Ref: api.InitRef{Track: "v720", Version: 1, ParamSets: videoParamSets}, Data: []byte("video-init-bytes")},
		},
		Anchor:     api.TimingAnchor{PTS: 0, At: clk.Now()},
		Schedule:   plan,
		Programmes: recorded,
	}
}

// writeSegments completes one segment every 2 s of clk until it reaches end:
// the writer's own per-segment cadence, which is all the producer runs on.
func writeSegments(t *testing.T, writer *Writer, clk *timing.ScriptedClock, end time.Time) {
	t.Helper()
	for seg := int64(1); clk.Now().Before(end); seg++ {
		completeSegment(t, writer, seg)
		clk.Advance(2 * time.Second)
	}
}

// completeSegment writes and completes segment seg at the clock's instant.
func completeSegment(t *testing.T, writer *Writer, seg int64) {
	t.Helper()
	segment, err := writer.BeginSegment("v720", seg)
	if err != nil {
		t.Fatalf("BeginSegment %d: %v", seg, err)
	}
	if err := segment.Append([]byte("moof")); err != nil {
		t.Fatalf("Append %d: %v", seg, err)
	}
	if err := segment.Complete(); err != nil {
		t.Fatalf("Complete %d: %v", seg, err)
	}
}

func programmeRows(t *testing.T, events *timeline.InProcess) []api.ProgrammeEntry {
	t.Helper()
	log, err := events.QueryChannel("ch-a", time.Time{}, time.Time{})
	if err != nil {
		t.Fatalf("QueryChannel: %v", err)
	}
	var rows []api.ProgrammeEntry
	for _, event := range log {
		if row, ok := event.(api.ProgrammeEntry); ok {
			rows = append(rows, row)
		}
	}
	return rows
}

// TestTwoHoursOfTheHourlyScheduleRecordTwoProgrammesAtTheirStarts is #1293's
// criterion 1: two hours of segments on the hourly default leave exactly two
// ProgrammeEntry rows, each stamped at its From on the hour.
func TestTwoHoursOfTheHourlyScheduleRecordTwoProgrammesAtTheirStarts(t *testing.T) {
	start := time.Date(2026, time.October, 26, 10, 0, 0, 0, time.UTC)
	clk := timing.NewScriptedClock(start)
	events := timeline.New()
	t.Cleanup(func() { _ = events.Close() })

	writer := programmeWriter(t, events, clk, 0, nil)
	writeSegments(t, writer, clk, start.Add(2*time.Hour))

	rows := programmeRows(t, events)
	if len(rows) != 2 {
		t.Fatalf("two hours of segments recorded %d Programmes, want 2: %+v", len(rows), rows)
	}
	for i, row := range rows {
		want := start.Add(time.Duration(i) * time.Hour)
		if !row.At().Equal(want) || !row.From.Equal(want) {
			t.Errorf("Programme %d is stamped %v with From %v, want both %v (its start on the hour)",
				i, row.At(), row.From, want)
		}
		if row.ProgrammeID != schedule.ProgrammeID("ch-a", want) {
			t.Errorf("Programme %d is %q, want %q", i, row.ProgrammeID, schedule.ProgrammeID("ch-a", want))
		}
	}
}

// TestAGenerationOpenedMidProgrammeRecordsItOnceAtItsPlannedStart is #1293's
// criterion 2: a writer that opens 37 minutes into a Programme records it at
// once, with its planned From rather than the opening instant, and the
// segments after do not record it again.
func TestAGenerationOpenedMidProgrammeRecordsItOnceAtItsPlannedStart(t *testing.T) {
	hour := time.Date(2026, time.October, 26, 10, 0, 0, 0, time.UTC)
	clk := timing.NewScriptedClock(hour.Add(37 * time.Minute))
	events := timeline.New()
	t.Cleanup(func() { _ = events.Close() })

	writer := programmeWriter(t, events, clk, 0, nil)
	if rows := programmeRows(t, events); len(rows) != 1 {
		t.Fatalf("the opening recorded %d Programmes, want the one on air", len(rows))
	}
	writeSegments(t, writer, clk, hour.Add(40*time.Minute))

	rows := programmeRows(t, events)
	if len(rows) != 1 {
		t.Fatalf("a generation opened mid-Programme recorded %d rows for it, want 1", len(rows))
	}
	if !rows[0].From.Equal(hour) {
		t.Errorf("the Programme was recorded from %v, want its planned start %v", rows[0].From, hour)
	}
}

// TestAProgrammeAfterTheTermIsSupersededIsRefusedAndNotLogged is #1293's
// criterion 4: the row rides the generation's fenced appender, so once a newer
// term has opened the channel the append fails with api.ErrStaleTerm and the
// log holds no row for it (HA-3).
func TestAProgrammeAfterTheTermIsSupersededIsRefusedAndNotLogged(t *testing.T) {
	hour := time.Date(2026, time.October, 26, 10, 0, 0, 0, time.UTC)
	clk := timing.NewScriptedClock(hour.Add(50 * time.Minute))
	events := timeline.New()
	t.Cleanup(func() { _ = events.Close() })

	writer := programmeWriter(t, events, clk, 1, nil)
	successor, err := events.OpenAppend(t.Context(), api.WriteScope{Channel: "ch-a", ConfigID: 1, Term: 2})
	if err != nil {
		t.Fatalf("opening term 2: %v", err)
	}
	t.Cleanup(func() { _ = successor.Close() })

	clk.Advance(15 * time.Minute) // 11:05, the next Programme is on air
	if err := writer.RecordProgramme(); !errors.Is(err, api.ErrStaleTerm) {
		t.Fatalf("a superseded writer's Programme append returned %v, want %v", err, api.ErrStaleTerm)
	}
	for _, row := range programmeRows(t, events) {
		if row.From.Equal(hour.Add(time.Hour)) {
			t.Errorf("the log holds %q, which a superseded term appended", row.ProgrammeID)
		}
	}
}

// A Programme row that fails to append after a segment is tried again after
// every segment, and logged once per kind of failure, not once per segment: five
// segments under a superseded term log one WARN, and five more against a closed
// timeline log one more (#1422 criterion 3; decision, user, 2026-10-27).
func TestAFailedProgrammeAppendWarnsOncePerKind(t *testing.T) {
	hour := time.Date(2026, time.October, 26, 10, 0, 0, 0, time.UTC)
	clk := timing.NewScriptedClock(hour.Add(50 * time.Minute))
	events := timeline.New()
	t.Cleanup(func() { _ = events.Close() })
	var logged strings.Builder
	o := programmeOptions(events, clk, 1, polledSchedule(t, clk, nil))
	o.Logger = slog.New(slog.NewTextHandler(&logged, nil))
	writer := programmeWriterWith(t, o)
	successor, err := events.OpenAppend(t.Context(), api.WriteScope{Channel: "ch-a", ConfigID: 1, Term: 2})
	if err != nil {
		t.Fatalf("opening term 2: %v", err)
	}
	t.Cleanup(func() { _ = successor.Close() })
	warnings := func() int { return strings.Count(logged.String(), "level=WARN") }

	clk.Advance(15 * time.Minute) // 11:05, the next Programme is on air and unrecorded
	for seg := int64(1); seg <= 5; seg++ {
		completeSegment(t, writer, seg)
	}
	if n := warnings(); n != 1 {
		t.Fatalf("five segments under a superseded term logged %d WARN lines, want 1:\n%s", n, logged.String())
	}
	if !strings.Contains(logged.String(), api.ErrStaleTerm.Error()) {
		t.Errorf("the WARN line does not carry the stale term:\n%s", logged.String())
	}

	if err := events.Close(); err != nil {
		t.Fatal(err)
	}
	for seg := int64(6); seg <= 10; seg++ {
		completeSegment(t, writer, seg)
	}
	if n := warnings(); n != 2 {
		t.Errorf("five segments against a closed timeline logged %d WARN lines in all, want 2:\n%s",
			n, logged.String())
	}
}

// TestAWriterOpenedAfterPastProgrammesRecordsOnlyTheOneOnAir guards the
// decision on #1293: a generation opening, or writing resuming, records only
// the Programme on air, never one that started and ended before it. On an
// XMLTV schedule every held entry whose From has passed is due, so a producer
// that appended what is due would record the two past entries as well (#1292
// review note 1).
func TestAWriterOpenedAfterPastProgrammesRecordsOnlyTheOneOnAir(t *testing.T) {
	file := filepath.Join(t.TempDir(), "guide.xml")
	if err := os.WriteFile(file, []byte(`<tv>
<programme channel="c" start="20261026080000 +0000" stop="20261026090000 +0000"><title>Past</title></programme>
<programme channel="c" start="20261026090000 +0000" stop="20261026093000 +0000"><title>Also past</title></programme>
<programme channel="c" start="20261026093000 +0000" stop="20261026110000 +0000"><title>On air</title></programme>
<programme channel="c" start="20261026110000 +0000" stop="20261026120000 +0000"><title>Next</title></programme>
</tv>`), 0o600); err != nil {
		t.Fatal(err)
	}
	clk := timing.NewScriptedClock(time.Date(2026, time.October, 26, 10, 0, 0, 0, time.UTC))
	events := timeline.New()
	t.Cleanup(func() { _ = events.Close() })

	writer := programmeWriter(t, events, clk, 0,
		&config.Schedule{XMLTV: config.XMLTVSchedule{File: file, Channel: "c"}})
	writeSegments(t, writer, clk, clk.Now().Add(time.Minute))

	rows := programmeRows(t, events)
	if len(rows) != 1 || rows[0].Title != "On air" {
		t.Fatalf("a writer opened at 10:00 recorded %+v, want only the Programme on air (09:30-11:00)", rows)
	}
}

// TestSegmentsCompleteWhileTheScheduleFileHangs is #1402's criterion 2 (PRD
// NFR-3): with the schedule's poll loop hung inside a read of its file, every
// segment still completes and records the Programme on air from the last good
// read, and the readout only ages. The file is a FIFO with no writer, which is
// what a read off a stalled mount does: it never returns.
func TestSegmentsCompleteWhileTheScheduleFileHangs(t *testing.T) {
	file := filepath.Join(t.TempDir(), "guide.xml")
	if err := os.WriteFile(file, []byte(`<tv>
<programme channel="c" start="20261026093000 +0000" stop="20261026110000 +0000"><title>On air</title></programme>
</tv>`), 0o600); err != nil {
		t.Fatal(err)
	}
	read := time.Date(2026, time.October, 26, 10, 0, 0, 0, time.UTC)
	clk := timing.NewScriptedClock(read)
	events := timeline.New()
	t.Cleanup(func() { _ = events.Close() })
	plan := polledSchedule(t, clk, &config.Schedule{XMLTV: config.XMLTVSchedule{File: file, Channel: "c"}})
	writer := programmeWriterOn(t, events, clk, 0, plan)

	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(file, 0o600); err != nil {
		t.Fatal(err)
	}
	clk.Advance(schedule.PollInterval)
	// A FIFO opens for writing without blocking only once a reader holds it:
	// that is the poll loop, inside its read. Holding the write end open keeps the
	// read from ever reaching an end until the test lets it go. SettleTicks is no
	// barrier here: the poll it would wait out is the one this test holds hung.
	var hung *os.File
	for deadline := time.Now().Add(testsupport.WaitCap(t)); hung == nil; time.Sleep(time.Millisecond) {
		if opened, err := os.OpenFile(file, os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
			hung = opened
		} else if time.Now().After(deadline) {
			t.Fatalf("the poll loop did not open the schedule file by the test's deadline: %v", err)
		}
	}
	t.Cleanup(func() { _ = hung.Close() })

	written := make(chan struct{})
	go func() {
		defer close(written)
		writeSegments(t, writer, clk, clk.Now().Add(time.Minute))
	}()
	select {
	case <-written:
	case <-time.After(testsupport.WaitCap(t)):
		t.Fatal("a segment's completion waited on the schedule's hung read")
	}
	if rows := programmeRows(t, events); len(rows) != 1 || rows[0].Title != "On air" {
		t.Errorf("the log holds %+v, want the Programme on air from the last good read", rows)
	}
	if observed, ok := plan.Observed(clk.Now()); !ok || !observed.Equal(read) {
		t.Errorf("observed %v (%t) a minute into the hang, want the last good read at %v", observed, ok, read)
	}
}

// TestNoProgrammeIsRecordedBeforeItsStart is FR-3's late binding below one
// segment (#1404 criterion 1): a writer opened a second before a Programme's
// From, and segments completed a second and a millisecond before it, record
// nothing for it; the first completion at its From does. A row is never logged
// ahead of the Programme it names, however close to the boundary a segment ends.
func TestNoProgrammeIsRecordedBeforeItsStart(t *testing.T) {
	from := time.Date(2026, time.October, 26, 11, 0, 0, 0, time.UTC)
	clk := timing.NewScriptedClock(from.Add(-time.Second))
	events := timeline.New()
	t.Cleanup(func() { _ = events.Close() })

	writer := programmeWriter(t, events, clk, 0, nil)
	starting := schedule.ProgrammeID("ch-a", from)
	var logged time.Time
	noteLogged := func() {
		for _, row := range programmeRows(t, events) {
			if row.ProgrammeID == starting && logged.IsZero() {
				logged = clk.Now()
			}
		}
	}
	noteLogged()
	for seg, at := range []time.Time{from.Add(-time.Second), from.Add(-time.Millisecond), from} {
		clk.Advance(at.Sub(clk.Now()))
		completeSegment(t, writer, int64(seg+1))
		noteLogged()
	}
	if !logged.Equal(from) {
		t.Errorf("the Programme starting at %v was logged at %v, want at its From and not before", from, logged)
	}
}

// rewriteGuide writes body to file stamped modified, as a converter's rewrite
// would, and waits for plan's poll loop to read it at the next PollInterval of
// clk.
func rewriteGuide(t *testing.T, plan *schedule.Schedule, clk *timing.ScriptedClock, file string,
	modified time.Time, body string) {
	t.Helper()
	if err := os.WriteFile(file, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(file, modified, modified); err != nil {
		t.Fatal(err)
	}
	read := clk.Advance(schedule.PollInterval)
	if !clk.SettleTicks(testsupport.WaitCap(t)) {
		t.Fatal("the schedule's poll loop had not finished its poll within the wait cap")
	}
	if observed, _ := plan.Observed(read); !observed.Equal(read) {
		t.Fatalf("the poll at %v read the rewrite at %v, want at the poll", read, observed)
	}
}

// TestARecordedProgrammeIsNeverRetracted is FR-4's no retraction (#1404
// criterion 2): a rewrite of the file after a row is written changes and
// removes nothing on the log. A rewrite that renames the Programme on air keeps
// its id and adds no row; one that moves its start mints a new ProgrammeID, so
// the same air time gets a second row (decision, user, 2026-10-26).
func TestARecordedProgrammeIsNeverRetracted(t *testing.T) {
	file := filepath.Join(t.TempDir(), "guide.xml")
	guide := func(start, title string) string {
		return `<tv><programme channel="c" start="` + start + ` +0000" stop="20261026110000 +0000"><title>` +
			title + `</title></programme></tv>`
	}
	modified := time.Date(2026, time.October, 26, 9, 0, 0, 0, time.UTC)
	if err := os.WriteFile(file, []byte(guide("20261026093000", "On air")), 0o600); err != nil {
		t.Fatal(err)
	}
	clk := timing.NewScriptedClock(time.Date(2026, time.October, 26, 10, 0, 0, 0, time.UTC))
	events := timeline.New()
	t.Cleanup(func() { _ = events.Close() })
	plan := polledSchedule(t, clk, &config.Schedule{XMLTV: config.XMLTVSchedule{File: file, Channel: "c"}})
	writer := programmeWriterOn(t, events, clk, 0, plan)
	first := programmeRows(t, events)
	if len(first) != 1 || first[0].Title != "On air" {
		t.Fatalf("the opening recorded %+v, want the Programme on air", first)
	}

	rewriteGuide(t, plan, clk, file, modified.Add(time.Minute), guide("20261026093000", "Renamed"))
	writeSegments(t, writer, clk, clk.Now().Add(10*time.Second))
	if rows := programmeRows(t, events); len(rows) != 1 || rows[0] != first[0] {
		t.Fatalf("after a rewrite that renamed the Programme on air the log holds %+v, want only %+v unchanged",
			rows, first[0])
	}

	rewriteGuide(t, plan, clk, file, modified.Add(2*time.Minute), guide("20261026094500", "Renamed"))
	writeSegments(t, writer, clk, clk.Now().Add(10*time.Second))
	rows := programmeRows(t, events)
	moved := schedule.ProgrammeID("ch-a", time.Date(2026, time.October, 26, 9, 45, 0, 0, time.UTC))
	if len(rows) != 2 || rows[0] != first[0] || rows[1].ProgrammeID != moved {
		t.Fatalf("after a rewrite that moved the start of the Programme on air the log holds %+v, "+
			"want %+v unchanged and a second row %q", rows, first[0], moved)
	}
}

// TestANewTermOverAProgrammeTheLogHoldsAddsNoSecondRow is FR-4/SC-3's new term
// (#1404 criterion 3): a term-2 writer opened inside a Programme a term-1 writer
// recorded, over the Programmes read back from the log as the generation reads
// them, adds no second row for it and appends the next one, and the log reads
// back both. No production code sets a term yet (HA-1's standalone profile is
// term 0), so this holds the dedupe for when one does.
func TestANewTermOverAProgrammeTheLogHoldsAddsNoSecondRow(t *testing.T) {
	hour := time.Date(2026, time.October, 26, 10, 0, 0, 0, time.UTC)
	clk := timing.NewScriptedClock(hour.Add(50 * time.Minute))
	events := timeline.New()
	t.Cleanup(func() { _ = events.Close() })

	programmeWriter(t, events, clk, 1, nil)
	clk.Advance(5 * time.Minute)
	var recorded []api.ProgrammeID
	for _, row := range programmeRows(t, events) {
		recorded = append(recorded, row.ProgrammeID)
	}
	successor := programmeWriterOn(t, events, clk, 2, polledSchedule(t, clk, nil), recorded...)
	writeSegments(t, successor, clk, hour.Add(65*time.Minute))

	rows := programmeRows(t, events)
	want := []api.ProgrammeID{schedule.ProgrammeID("ch-a", hour), schedule.ProgrammeID("ch-a", hour.Add(time.Hour))}
	if len(rows) != 2 || rows[0].ProgrammeID != want[0] || rows[1].ProgrammeID != want[1] {
		t.Fatalf("a term-2 writer over a term-1 Programme left %+v on the log, want %v once each", rows, want)
	}
}

// The journal's side of the writer (user, 2026-11-04: recordings survive a
// restart). The rows a restart read back from the volume (Replayed) go on the
// log once, at the opening, the one on air included and with what the schedule
// said of it then; each Programme the writer records itself goes to Journal
// once; and no replayed row is journalled again.
func TestARestartsJournalledProgrammesGoBackOnTheLogAndOnlyNewOnesAreJournalled(t *testing.T) {
	hour := time.Date(2026, time.October, 26, 10, 0, 0, 0, time.UTC)
	clk := timing.NewScriptedClock(hour.Add(30 * time.Minute))
	events := timeline.New()
	t.Cleanup(func() { _ = events.Close() })

	replayed := func(from time.Time, about string) api.ProgrammeEntry {
		return api.ProgrammeEntry{
			ProgrammeID: schedule.ProgrammeID("ch-a", from), From: from, To: from.Add(time.Hour),
			Title: fmt.Sprintf("ch-a %02d:00", from.Hour()), Description: about,
		}
	}
	earlier, onAir := replayed(hour.Add(-time.Hour), "aired before the restart"), replayed(hour, "on air across it")
	var journalled []api.ProgrammeID
	o := programmeOptions(events, clk, 0, polledSchedule(t, clk, nil))
	o.Replayed = []api.ProgrammeEntry{earlier, onAir}
	o.Journal = func(entry api.ProgrammeEntry) { journalled = append(journalled, entry.ProgrammeID) }
	writer := programmeWriterWith(t, o)
	writeSegments(t, writer, clk, hour.Add(90*time.Minute))

	rows := programmeRows(t, events)
	next := schedule.ProgrammeID("ch-a", hour.Add(time.Hour))
	var ids []api.ProgrammeID
	for _, row := range rows {
		ids = append(ids, row.ProgrammeID)
	}
	if want := []api.ProgrammeID{earlier.ProgrammeID, onAir.ProgrammeID, next}; !slices.Equal(ids, want) {
		t.Fatalf("the log holds %v, want %v: the two replayed once, then the next as it aired", ids, want)
	}
	if rows[0].Description != earlier.Description || rows[1].Description != onAir.Description {
		t.Errorf("the replayed rows lost what the schedule said of them: %q, %q", rows[0].Description, rows[1].Description)
	}
	if want := []api.ProgrammeID{next}; !slices.Equal(journalled, want) {
		t.Errorf("journalled %v, want only %v: a replayed row is on the volume already", journalled, want)
	}
}
