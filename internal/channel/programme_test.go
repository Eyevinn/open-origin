package channel

import (
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/schedule"
	"github.com/Eyevinn/open-origin/internal/store"
	"github.com/Eyevinn/open-origin/internal/timeline"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// A concern file: a Programme on air across a channel's generations, a
// Configuration change's and a restart's, is recorded once, because each
// generation reads the log's rows back before its writer appends (#1293).
// internal/output/programme_test.go shares this basename and tests the writer
// itself, one generation's RecordProgramme against a schedule.

// programmesOn counts the channel's ProgrammeEntry rows by ProgrammeID.
func programmesOn(t *testing.T, events *timeline.InProcess) map[api.ProgrammeID]int {
	t.Helper()
	rows := map[api.ProgrammeID]int{}
	for _, event := range channelEvents(t, events) {
		if row, ok := event.(api.ProgrammeEntry); ok {
			rows[row.ProgrammeID]++
		}
	}
	return rows
}

// TestAConfigurationChangeInsideAProgrammeRecordsItOnce is #1293's criterion 3,
// Configuration-change half: the second generation's writer opens inside the
// Programme the first one recorded, and reads the log back before it appends,
// so the log holds one row for it, not one per generation.
func TestAConfigurationChangeInsideAProgrammeRecordsItOnce(t *testing.T) {
	t.Parallel()
	segments := store.NewMemory(store.Options{})
	events := newEvents(t)
	options := sinkOptions(segments, events, sinkEpoch)
	options.Schedule = schedule.New("ch-a", nil)
	sink := NewSink(options)

	in := make(chan api.MediaUnit)
	go func() {
		defer close(in)
		for _, unit := range reconfigureUnits(sinkEpoch) {
			in <- unit
		}
	}()
	if err := sink.Drain(t.Context(), in, nil); err != nil {
		t.Fatalf("Drain: %v", err)
	}
	if got := sink.ConfigID(); got != 2 {
		t.Fatalf("the run ended under Configuration %d, want 2 (one Configuration change)", got)
	}

	want := schedule.ProgrammeID("ch-a", sinkEpoch.Truncate(time.Hour))
	if rows := programmesOn(t, events); len(rows) != 1 || rows[want] != 1 {
		t.Errorf("two generations inside one Programme recorded %v, want %q once", rows, want)
	}
}

// TestAChannelRestartInsideAProgrammeRecordsItOnce is criterion 3's restart
// half, on the restart the rebuild can see: a channel restarted in-process,
// over a log that outlived its first run. A node restart in the standalone
// profile reads back an empty log, since the log dies with the process, so it
// cannot record a second row whether or not the rebuild exists.
func TestAChannelRestartInsideAProgrammeRecordsItOnce(t *testing.T) {
	t.Parallel()
	segments, events := store.NewMemory(store.Options{}), newEvents(t)
	withSchedule := func(o *SinkOptions) { o.Schedule = schedule.New("ch-a", nil) }

	first := startDeclaredOn(t, segments, events, withSchedule)
	first.starve(3 * sinkSegment)
	if err := first.stop(); err != nil {
		t.Fatalf("the first run: %v", err)
	}
	second := startDeclaredAtOn(t, restartInstantAfter(first), segments, events, withSchedule)
	second.starve(3 * sinkSegment)
	if err := second.stop(); err != nil {
		t.Fatalf("the second run: %v", err)
	}

	want := schedule.ProgrammeID("ch-a", sinkEpoch.Truncate(time.Hour))
	if rows := programmesOn(t, events); len(rows) != 1 || rows[want] != 1 {
		t.Errorf("two runs inside one Programme recorded %v, want %q once", rows, want)
	}
}
