package timing

import (
	"testing"
	"time"
)

// TestTheDefaultLeadBoundRefusesAUnitPastThirtySecondsAndHoldsOneInsideIt pins
// defaultMaxLead's value, which every other pace test overrides (#980 row 7).
//
// The runbook's A16 argues the cost of a burst from this number — a feed ahead
// of the clock by more than thirty seconds loses units, one inside it waits —
// so a change to it is a change to what an operator is told, and no test held
// it: thirty seconds read as three hundred left every unit test green.
//
// The stage is the bare delay line with MaxLead left zero, so the default is
// what judges. One second either side of thirty, on separate tracks so the held
// unit cannot hide the refused one.
func TestTheDefaultLeadBoundRefusesAUnitPastThirtySecondsAndHoldsOneInsideIt(t *testing.T) {
	t.Parallel()
	report := &recordingReporter{}
	s := pacer(StageOptions{Report: report})
	out := make(chan GridUnit, 4)

	held, alive := s.emit(t.Context(), pacedFixture("v720", 1), stageEpoch.Add(29*time.Second), out)
	if !alive {
		t.Fatal("emit gave up mid-send")
	}
	if !held {
		t.Error("the pacer refused a unit 29 s ahead of the clock; the default bound is 30 s")
	}
	if got := len(s.paced["v720"]); got != 1 {
		t.Errorf("v720's queue holds %d units, want 1 — a unit inside the bound waits for the "+
			"clock, it is neither released early nor dropped", got)
	}

	carried, alive := s.emit(t.Context(), pacedFixture("a-main", 2), stageEpoch.Add(31*time.Second), out)
	if !alive {
		t.Fatal("emit gave up mid-send")
	}
	if carried {
		t.Error("the pacer carried a unit 31 s ahead of the clock; the default bound is 30 s")
	}
	if got := len(report.implausible); got != 1 {
		t.Errorf("the stage counted %d refusals, want 1 — the 31 s unit, and only it", got)
	}
	if got := drained(out); len(got) != 0 {
		t.Errorf("the pacer released %v before the clock reached either unit", got)
	}
}
