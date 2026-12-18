package timing

import (
	"bytes"
	"fmt"
	"log/slog"
	"math/rand"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/Eyevinn/open-origin/internal/testsupport/timingshapes"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// Concern: the state invariants' production call site (task #1678,
// invariantcheck.go): off, nothing is judged and no series exists; on, a
// broken invariant counts once per unit and logs once per Interval.

// TestWithTheOptionOffNoInvariantIsJudgedAndNoSeriesExists is criterion 1: a
// stage built without StageOptions.TimingInvariants has no check, so violated
// is never asked, and reports no invariant series; with it on, every invariant
// is reported from zero as the stage starts.
func TestWithTheOptionOffNoInvariantIsJudgedAndNoSeriesExists(t *testing.T) {
	t.Parallel()
	f := timingshapes.Named()[0]
	units := mediaUnits(f.Units())
	for _, on := range []bool{false, true} {
		o := oracleOptions(t, f)
		o.TimingInvariants = on
		report := &recordingReporter{}
		o.Report = report
		s, err := newStage(o)
		if err != nil {
			t.Fatal(err)
		}
		if checked := s.invariants != nil; checked != on {
			t.Errorf("option %v: the stage has a check: %v", on, checked)
		}
		report.invariants = nil
		runStage(t, units, o)
		if !on && report.invariants != nil {
			t.Errorf("option off: invariant series reported %v", report.invariants)
		}
		for _, id := range invariantIDs {
			if _, reported := report.invariants[id]; on && !reported {
				t.Errorf("option on: %s is not reported from zero (%v)", id, report.invariants)
			}
		}
	}
}

// TestABrokenInvariantCountsOncePerUnitAndWarnsOncePerInterval is criterion 2,
// on a shape whose encoder restarts, so the stage opens a second Interval: a
// violation forced after every unit counts each invariant once per unit, two
// lines keyed to one invariant (a clause of B1 among them) counting once, and
// logs one WARN per invariant per Interval, the second Interval logging again.
func TestABrokenInvariantCountsOncePerUnitAndWarnsOncePerInterval(t *testing.T) {
	t.Parallel()
	var f timingshapes.Feed
	for _, g := range timingshapes.Named() {
		if g.Restart != nil {
			f = g
			break
		}
	}
	if f.Restart == nil {
		t.Fatal("no named shape restarts its encoder")
	}
	o := oracleOptions(t, f)
	o.TimingInvariants = true
	report := &recordingReporter{}
	var logged bytes.Buffer
	o.Report, o.Logger = report, slog.New(slog.NewTextHandler(&logged, nil))
	s, err := newStage(o)
	if err != nil {
		t.Fatal(err)
	}
	s.invariants.judge = func(watch) []string {
		return []string{"B5: forced", "B5: forced again", "B1 repeat: forced", "B1: forced"}
	}

	units := f.Units()
	out := make(chan GridUnit, 4*len(units)+16)
	checks, intervals := 0, 0
	var on Anchor
	var gen int
	saw := func() {
		checks++
		if checks == 1 || s.anchor != on || s.breaks != gen {
			on, gen = s.anchor, s.breaks
			intervals++
		}
		for len(out) > 0 {
			<-out
		}
	}
	for _, u := range units {
		s.forward(t.Context(), u.MediaUnit, out)
		saw()
	}
	s.flush(t.Context(), out)
	saw()
	if intervals < 3 {
		t.Fatalf("%s: %d anchors in force across the checks, want the start, the first and a re-anchor's", f, intervals)
	}
	t.Logf("%s: %d checks across %d anchors in force", f, checks, intervals)

	for id, want := range map[string]int{"B1": checks, "B5": checks, "B1 repeat": 0, "A1": 0} {
		if got := report.invariants[id]; got != want {
			t.Errorf("%s counted %d, want %d (one per unit and flush)", id, got, want)
		}
	}
	for _, id := range []string{"B1", "B5"} {
		got := strings.Count(logged.String(), "level=WARN msg=\"timing: the stage's state breaks a timing invariant; "+
			"nothing is refused, and the invariant is not logged again while this anchor is in force\" invariant="+id+" ")
		if got != intervals {
			t.Errorf("%s logged %d WARN lines, want one per Interval, %d:\n%s", id, got, intervals, logged.String())
		}
	}
}

// TestTheProductionCheckCountsWhatTheRunnerJudges holds the production check
// to the invariant runner over the named shapes and the oracle's draw under
// each of its vectors (oracleVectors), an inherited shape's class listed under
// the invariant's ID and " inherited": on
// each shape, the stage built as the oracle builds it (the option on) counts
// exactly the invariants the runner finds broken, a clause as its invariant,
// and only where the expected-red list holds the shape in a class for that
// invariant (review r1 of PR #1730: E1 outside its domain).
func TestTheProductionCheckCountsWhatTheRunnerJudges(t *testing.T) {
	t.Parallel()
	shapes, seed := oracleBudget(t)
	t.Logf("ORACLE_SEED=%d ORACLE_SHAPES=%d", seed, shapes)
	feeds := timingshapes.Named()
	for i, vector := range oracleVectors {
		// A vector whose laws draw from none of Families (law 1c's follower
		// vector) would only add more plain draws of vector 0's kind here.
		if !slices.ContainsFunc(vector.laws, func(l oracleLaw) bool {
			return slices.ContainsFunc(l.families, func(f string) bool { return slices.Contains(timingshapes.Families, f) })
		}) {
			continue
		}
		r := rand.New(rand.NewSource(seed + int64(i)))
		for range shapes {
			feeds = append(feeds, vector.fuzz(r, timingshapes.Families[r.Intn(len(timingshapes.Families))]))
		}
	}
	var mu sync.Mutex
	var failures []string
	counted := map[bool]int{}
	eachShape(feeds, func(f timingshapes.Feed) {
		suffix := ""
		if f.Inherited != "" {
			suffix = " inherited"
		}
		judged := map[string]bool{}
		for key := range invariantsOf(oracleOptions(t, f), mediaUnits(f.Units())) {
			id, _, _ := strings.Cut(key, " ")
			judged[id] = true
		}
		report := checked(t, f)
		mu.Lock()
		defer mu.Unlock()
		for _, id := range invariantIDs {
			n, reported := report.invariants[id]
			if !reported {
				failures = append(failures, fmt.Sprintf("%s: %s is not reported", f, id))
				continue
			}
			counted[suffix != ""] += n
			if broke := n > 0; broke != judged[id] || broke && timingshapes.Expected(f, id+suffix) == nil {
				failures = append(failures, fmt.Sprintf("%s: %s counted on %d units, the runner finds it broken: %v",
					f, id, n, judged[id]))
			}
		}
	})
	t.Logf("%d shapes, %d invariant-units counted on the arrival vector and %d on the inherited one",
		len(feeds), counted[false], counted[true])
	if len(failures) > 0 {
		t.Errorf("%d disagreements; the first:\n\t%s", len(failures), strings.Join(failures[:min(5, len(failures))], "\n\t"))
	}
}

// checked is what the production check reported on f, run through the
// oracle's stage with the check on, as the oracle runs it (runOracle).
func checked(t *testing.T, f timingshapes.Feed) *recordingReporter {
	o := oracleOptions(t, f)
	report := &recordingReporter{}
	o.TimingInvariants, o.Report = true, report
	s, err := newStage(o)
	if err != nil {
		t.Errorf("%s: newStage: %v", f, err)
		return report
	}
	units := f.Units()
	out := make(chan GridUnit, 4*len(units)+16)
	for _, u := range units {
		alive := s.forward(t.Context(), u.MediaUnit, out)
		for len(out) > 0 {
			<-out
		}
		if !alive {
			break
		}
	}
	s.flush(t.Context(), out)
	return report
}

// TestE1JudgesATrackAgainOnceItsDecodeTimePassesTheNewest is E1's domain per
// unit (review r2 of PR #1730): a unit decoding behind its track's newest is
// outside it, and the track's later units, ahead again, are inside it. A
// position going back while the decode time rises, after a back-step on the
// same anchor, is E1 broken.
func TestE1JudgesATrackAgainOnceItsDecodeTimePassesTheNewest(t *testing.T) {
	t.Parallel()
	f := timingshapes.Named()[0]
	s, err := newStage(oracleOptions(t, f))
	if err != nil {
		t.Fatal(err)
	}
	track, on := f.Reference(), Anchor{PTS: 1}
	unit := func(dts, segment int64) GridUnit {
		return GridUnit{Unit: api.MediaUnit{TrackID: track, PTS: dts, DTS: dts}, Anchor: on, Segment: segment}
	}
	for _, c := range []struct {
		name    string
		emitted []GridUnit
		broken  bool
	}{
		{"a unit behind the newest", []GridUnit{unit(9000, 10), unit(3600, 9)}, false},
		{"a later unit ahead again", []GridUnit{unit(9000, 10), unit(3600, 10), unit(12600, 11), unit(16200, 9)}, true},
	} {
		w := newWatch()
		w.emitted = c.emitted
		var e1 []string
		s.trackViolations(w, track, func(id, format string, args ...any) {
			if id == "E1" {
				e1 = append(e1, fmt.Sprintf(format, args...))
			}
		})
		if broken := len(e1) > 0; broken != c.broken {
			t.Errorf("%s: E1 broken %v (%q), want %v", c.name, broken, e1, c.broken)
		}
	}
}

// TestAPacerTailAStreamsEndDiscardsBreaksNoInvariant is a paced stage whose
// feed ends in a burst, so the pacer still holds a tail when the stream ends
// and flush discards it on the timing edge (#1680's replays, F2): lastPlaced
// names a unit that was placed and then discarded, which breaks nothing, in
// the production check or the runner.
func TestAPacerTailAStreamsEndDiscardsBreaksNoInvariant(t *testing.T) {
	t.Parallel()
	f := timingshapes.Named()[0]
	o := oracleOptions(t, f)
	o.PaceToArrival, o.TimingInvariants = true, true
	report := &recordingReporter{}
	o.Report = report
	units := mediaUnits(f.Units())
	burst := units[len(units)*3/5].ArrivalTS
	for i := len(units) * 3 / 5; i < len(units); i++ {
		units[i].ArrivalTS = burst
	}
	s, err := newStage(o)
	if err != nil {
		t.Fatal(err)
	}
	out := make(chan GridUnit, 4*len(units)+16)
	for _, u := range units {
		s.forward(t.Context(), u, out)
	}
	tail := 0
	for _, queue := range s.paced {
		tail += len(queue)
	}
	if tail == 0 {
		t.Fatalf("%s: the pacer holds nothing at the stream's end", f)
	}
	s.flush(t.Context(), out)
	for id, n := range report.invariants {
		if n > 0 {
			t.Errorf("the production check counted %s on %d units, a %d-unit pacer tail discarded", id, n, tail)
		}
	}
	o.Report = nil
	for id, v := range invariantsOf(o, units) {
		t.Errorf("the runner finds %s broken: %s", id, v)
	}
}

// TestAValueEqualReAnchorWarnsAgain holds the reset to the break generation, not
// the anchor's value alone (#1836): an encoder replaying the same IDR re-anchors
// to an equal value (s.breaks moves, s.anchor does not), and the invariant it
// breaks again is logged once more, once per generation and not per unit.
func TestAValueEqualReAnchorWarnsAgain(t *testing.T) {
	var f timingshapes.Feed
	for _, g := range timingshapes.Named() {
		f = g
		break
	}
	o := oracleOptions(t, f)
	o.TimingInvariants = true
	var logged bytes.Buffer
	o.Logger = slog.New(slog.NewTextHandler(&logged, nil))
	s, err := newStage(o)
	if err != nil {
		t.Fatal(err)
	}
	s.invariants.judge = func(watch) []string { return []string{"B5: forced"} }
	warns := func() int { return strings.Count(logged.String(), "level=WARN") }
	s.checkInvariants()
	s.checkInvariants()
	if got := warns(); got != 1 {
		t.Fatalf("%d WARNs within one anchor generation, want 1", got)
	}
	s.breaks++
	s.checkInvariants()
	s.checkInvariants()
	if got := warns(); got != 2 {
		t.Fatalf("%d WARNs after a value-equal re-anchor, want 2:\n%s", got, logged.String())
	}
}
