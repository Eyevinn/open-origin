package channel

import (
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/schedule"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// A concern file: a node restart in the standalone profile reads back an
// empty log, so the Programmes the channel aired before it are listed again
// only because the volume's programme journal replays them (DEMUX-12, #2221).
// programme_test.go asserts the other half, that a log which outlived the run
// gets no second row.

// TestANodeRestartListsTheProgrammeThatAiredBeforeIt is #2221's criterion 1:
// a channel over a segdir records a Programme, stops, and a new process opens
// it on the same directory with a fresh timeline and store, inside the next
// Programme and inside the window. The earlier Programme is on the new log
// once, read back from the journal, and the journal still holds it.
func TestANodeRestartListsTheProgrammeThatAiredBeforeIt(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	withSchedule := func(o *SinkOptions) { o.Schedule = schedule.New("ch-a", nil) }

	before := schedule.ProgrammeID("ch-a", sinkEpoch.Truncate(time.Hour))
	first := startDeclaredOn(t, spilledStore(t, dir), newEvents(t), withSchedule)
	first.starve(3 * sinkSegment)
	if err := first.stop(); err != nil {
		t.Fatalf("the first run: %v", err)
	}
	if rows := programmesOn(t, first.events); rows[before] != 1 {
		t.Fatalf("the first run recorded %v, want %q once; with nothing aired there is "+
			"nothing for the restart to replay", rows, before)
	}

	// The restart opens inside the next hour's Programme, so the earlier one
	// is not on air and only the journal can bring it back; and a sinkSegment
	// past its end, well inside the 60 s window the journal is read to.
	reopened := sinkEpoch.Truncate(time.Hour).Add(time.Hour + sinkSegment)
	events := newEvents(t)
	second := startDeclaredAtOn(t, reopened, spilledStore(t, dir), events, withSchedule)
	second.starve(3 * sinkSegment)
	if err := second.stop(); err != nil {
		t.Fatalf("the second run: %v", err)
	}

	after := schedule.ProgrammeID("ch-a", reopened.Truncate(time.Hour))
	if rows := programmesOn(t, events); len(rows) != 2 || rows[before] != 1 || rows[after] != 1 {
		t.Errorf("the restarted node's log holds %v, want %q (aired before the restart, from the "+
			"journal) and %q (on air) once each", rows, before, after)
	}

	journal, err := spilledStore(t, dir).Programmes("ch-a", reopened.Add(-time.Minute))
	if err != nil {
		t.Fatalf("reading the journal back: %v", err)
	}
	kept := map[api.ProgrammeID]int{}
	for _, entry := range journal {
		kept[entry.ProgrammeID]++
	}
	if kept[before] != 1 {
		t.Errorf("the journal holds %v after the restart, want %q once", kept, before)
	}
}
