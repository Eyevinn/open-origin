package timing

import (
	"bytes"
	"context"
	"fmt"
	"maps"
	"math/rand"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/testsupport/timingshapes"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// The invariant runner (task #1676): every named shape, the oracle's draw and,
// under `make test ORACLE_SHAPES=100000`, 100,000 shapes, each through the
// oracle's stage one unit at a time, violated asked after every forward and
// after the flush. A failure names the shape, the unit index and the
// invariant. An invariant red at HEAD on a shape is an expected-red class tied
// to its issue (timingshapes.ExpectedRed, the invariant's ID as the law's
// name), held to exactly what it breaks.

// invariantsOf runs units through a stage built from o and returns, per
// invariant, the first violation, as "unit N: ID: what broke"; "unit flush"
// for one found after the stream's end.
func invariantsOf(o StageOptions, units []api.MediaUnit) map[string]string {
	first := map[string]string{}
	ctx := context.Background()
	s, err := newStage(o)
	if err != nil {
		return map[string]string{"newStage": err.Error()}
	}
	out := make(chan GridUnit, 4*len(units)+16)
	w := newWatch()
	check := func(at string) {
		for len(out) > 0 {
			w.emitted = append(w.emitted, <-out)
		}
		for _, v := range s.violated(w) {
			id, _, _ := strings.Cut(v, ":")
			if _, seen := first[id]; !seen {
				first[id] = "unit " + at + ": " + v
			}
		}
		w = s.watched(w)
	}
	for i, u := range units {
		if _, declared := o.Tracks[u.TrackID]; declared {
			w.in++
		}
		alive := s.forward(ctx, u, out)
		check(fmt.Sprint(i))
		if !alive {
			break
		}
	}
	s.flush(ctx, out)
	check("flush")
	return first
}

// invariantKeys is every key the runner judges: each invariant's ID, and each
// clause violated keys apart (invariantClauses), so a class excuses only what
// it lists.
var invariantKeys = append(slices.Clone(invariantIDs), invariantClauses...)

// judgeInvariants judges one shape for every key on tallies, each held to its
// class under the key and suffix: "" on the shape's own option vector,
// " inherited" on an inherited timeline's.
func judgeInvariants(tallies map[string]*timingshapes.Tally, f timingshapes.Feed, o StageOptions,
	units []api.MediaUnit, suffix string) {
	first := invariantsOf(o, units)
	if v, failed := first["newStage"]; failed {
		first = map[string]string{"A1": "newStage: " + v}
	}
	for _, id := range invariantKeys {
		// E1's domain (a step back of more than a frame is outside it) is
		// violated's own, read off what the stage emitted, so the production
		// check and this runner judge one predicate (#1678).
		tallies[id].Judge(f, timingshapes.Expected(f, id+suffix), first[id])
	}
}

func newTallies() map[string]*timingshapes.Tally {
	tallies := map[string]*timingshapes.Tally{}
	for _, id := range invariantKeys {
		tallies[id] = &timingshapes.Tally{}
	}
	return tallies
}

func reportInvariants(t *testing.T, tallies map[string]*timingshapes.Tally, suffix string, draw int) {
	t.Helper()
	for _, id := range invariantKeys {
		tallies[id].Report(t, id+suffix, "the stage's state invariant "+id+" (docs/timing/invariants.md)", draw)
	}
}

func mediaUnits(units []timingshapes.Unit) []api.MediaUnit {
	out := make([]api.MediaUnit, len(units))
	for i, u := range units {
		out[i] = u.MediaUnit
	}
	return out
}

// eachShape judges every feed on all of the machine's cores.
func eachShape(feeds []timingshapes.Feed, judge func(timingshapes.Feed)) {
	work := make(chan timingshapes.Feed)
	var wg sync.WaitGroup
	for range runtime.GOMAXPROCS(0) {
		wg.Go(func() {
			for f := range work {
				judge(f)
			}
		})
	}
	for _, f := range feeds {
		work <- f
	}
	close(work)
	wg.Wait()
}

// TestEveryInvariantHoldsAfterEveryUnitOfEachNamedShape is criterion 1 over
// the named shapes, on the oracle's stage.
func TestEveryInvariantHoldsAfterEveryUnitOfEachNamedShape(t *testing.T) {
	t.Parallel()
	tallies := newTallies()
	eachShape(timingshapes.Named(), func(f timingshapes.Feed) {
		judgeInvariants(tallies, f, oracleOptions(t, f), mediaUnits(f.Units()), "")
	})
	reportInvariants(t, tallies, "", timingshapes.NamedDraw)
}

// TestEveryInvariantHoldsAfterEveryUnitOfTheOraclesDraw is criterion 1 over
// the oracle's draw: its budget of shapes from every family, from the logged
// seed, then a draw of the same size of the same-map lag family, the one that
// reaches breakAnchor's same-map branch (#1767), drawn after so that every
// shape before it keeps its seed. It reports under Draw(shapes, seed) while it
// judges twice shapes, so a class recorded for this runner at that draw covers
// the drawn shapes and the same-map lag draw after them.
func TestEveryInvariantHoldsAfterEveryUnitOfTheOraclesDraw(t *testing.T) {
	t.Parallel()
	shapes, seed := oracleBudget(t)
	t.Logf("ORACLE_SEED=%d ORACLE_SHAPES=%d", seed, shapes)
	r := rand.New(rand.NewSource(seed))
	feeds := make([]timingshapes.Feed, shapes, 2*shapes)
	for i := range feeds {
		feeds[i] = timingshapes.Fuzz(r, timingshapes.Families[r.Intn(len(timingshapes.Families))])
	}
	for range shapes {
		feeds = append(feeds, timingshapes.Fuzz(r, timingshapes.SameMapLag))
	}
	tallies := newTallies()
	eachShape(feeds, func(f timingshapes.Feed) {
		judgeInvariants(tallies, f, oracleOptions(t, f), mediaUnits(f.Units()), "")
	})
	reportInvariants(t, tallies, "", timingshapes.Draw(shapes, seed))
}

// TestEveryInvariantHoldsOnAnInheritedTimeline runs the named shapes an
// inherited door admits through
// the option vector of those doors (CMAF-Ingest on tfdt, hls-pull on PDT):
// the rate declared, the timeline moved so the first video IDR sits on
// d·N, as those doors refuse a fragment off it. Its expected reds are listed
// under the invariant's ID and " inherited".
func TestEveryInvariantHoldsOnAnInheritedTimeline(t *testing.T) {
	t.Parallel()
	tallies := newTallies()
	var admitted []timingshapes.Feed
	for _, f := range timingshapes.Named() {
		if inheritable(f) {
			admitted = append(admitted, f)
		}
	}
	t.Logf("%d of the named shapes are ones an inherited door admits", len(admitted))
	eachShape(admitted, func(f timingshapes.Feed) {
		o := oracleOptions(t, f)
		o.InheritedTimeline, o.FrameRate = true, f.Rate
		judgeInvariants(tallies, f, o, inheritedUnits(f), " inherited")
	})
	reportInvariants(t, tallies, " inherited", timingshapes.NamedDraw)
}

// inheritable reports whether an inherited door admits f's timeline: no step,
// no restart, and every video keyframe on its slot, since those doors refuse
// a video fragment off d·N (timing/predicates.md §2).
func inheritable(f timingshapes.Feed) bool {
	if f.StepAt >= 0 || f.Restart != nil {
		return false
	}
	for _, u := range f.Units() {
		if u.TrackID != timingshapes.Audio && u.RandomAccess && u.Offset != 0 {
			return false
		}
	}
	return true
}

// inheritedUnits is f's units with every timestamp moved so the first video
// IDR's decode time is a whole number of segments.
func inheritedUnits(f timingshapes.Feed) []api.MediaUnit {
	units := mediaUnits(f.Units())
	d, _ := f.SegmentTicks(f.Source)
	i := slices.IndexFunc(units, func(u api.MediaUnit) bool { return u.TrackID != timingshapes.Audio && u.RandomAccess })
	if i < 0 || d <= 0 {
		return units
	}
	shift := (d - (units[i].DTS%d+d)%d) % d
	for j := range units {
		units[j].PTS += shift
		units[j].DTS += shift
	}
	return units
}

// TestConservationHoldsWhenTheStageIsAbandonedMidShape is D2 at abandon
// (#1677, criterion 2; the runner judges it at flush). Every named shape is
// stopped as a channel's context stops it, its send cancelled mid-unit, then
// abandon: at the first unit after which each holding field holds anything,
// and at the first units that release from each (a judged IDR decided, a held
// run released by the unit continuing it), where the unit in hand was once
// lost (review r1). Each stop leaves every holding field empty and every unit
// the stage took emitted or counted (D1), and breaks no other invariant
// (#1763): what violated says after abandon is a red the stage already held
// before it, and one the shape's class declares (#1467's A1). The production
// check judges the stopped stage once, at abandon, and counts what violated
// says there (gap 5): a stop's red is not left to the runner alone.
func TestConservationHoldsWhenTheStageIsAbandonedMidShape(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	abandoned := map[string]int{}
	eachShape(timingshapes.Named(), func(f timingshapes.Feed) {
		o, units := oracleOptions(t, f), mediaUnits(f.Units())
		_, _, stops := forwardUntil(t, o, units, len(units))
		for _, stop := range stops {
			report, on := &recordingReporter{}, o
			on.TimingInvariants, on.Report = true, report
			s, w, _ := forwardUntil(t, on, units, stop)
			_, holding := s.holding()
			held := map[string]bool{}
			for _, v := range s.violated(w) {
				key, _, _ := strings.Cut(v, ":")
				held[key] = true
			}
			counted := maps.Clone(report.invariants)
			s.abandon()
			var broken []string
			judged := map[string]bool{}
			for _, v := range s.violated(w) {
				key, _, _ := strings.Cut(v, ":")
				id, _, _ := strings.Cut(key, " ")
				judged[id] = true
				if !held[key] || timingshapes.Expected(f, id) == nil {
					broken = append(broken, v)
				}
			}
			for _, id := range invariantIDs {
				if n := report.invariants[id] - counted[id]; n != 0 && n != 1 || (n == 1) != judged[id] {
					broken = append(broken, fmt.Sprintf("the production check counted %s %d times at abandon", id, n))
				}
			}
			mu.Lock()
			for field := range strings.SplitSeq(holding, ", ") {
				if name, _, cut := strings.Cut(field, " "); cut {
					abandoned[name]++
				}
			}
			if len(broken) > 0 {
				t.Errorf("%s abandoned at unit %d holding %s: %v", f, stop, holding, broken)
			}
			mu.Unlock()
		}
	})
	t.Logf("stops abandoning each holding field: %v", abandoned)
	for _, field := range []string{"held", "suspect", "bands", "judging", "unsent"} {
		if abandoned[field] == 0 {
			t.Errorf("no named shape was abandoned holding anything in %s", field)
		}
	}
}

// TestAStopIsJudgedOnceOnTheStateItStopsIn is where the production check runs
// at a stop (#1763, gap 5): once, after abandon, on every path the run loop
// stops by. The context's stop and releaseLost's call abandon and nothing
// else; a forward whose send a stop cancels is not judged, since abandon
// follows it; and a stream's end is judged by the abandon flush ends in, not
// a second time by flush.
func TestAStopIsJudgedOnceOnTheStateItStopsIn(t *testing.T) {
	t.Parallel()
	f := timingshapes.Named()[0]
	o, units := oracleOptions(t, f), mediaUnits(f.Units())
	o.TimingInvariants = true
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	for _, path := range []string{"abandon", "send", "flush"} {
		s, err := newStage(o)
		if err != nil {
			t.Fatal(err)
		}
		var judged []bool
		s.invariants.judge = func(watch) []string {
			judged = append(judged, s.stopped)
			return nil
		}
		out, failed := make(chan GridUnit, 4*len(units)+16), false
		for _, u := range units {
			if path == "send" && len(out) > 0 {
				before := len(judged)
				if failed = !s.forward(cancelled, u, make(chan GridUnit)); failed {
					if len(judged) != before {
						t.Errorf("a forward whose send was cancelled was judged")
					}
					break
				}
				continue
			}
			s.forward(t.Context(), u, out)
		}
		if path == "send" && !failed {
			t.Fatalf("%s: no forward's send was cancelled", f)
		}
		judged = nil
		if path == "flush" {
			s.flush(t.Context(), out)
		} else {
			s.abandon()
		}
		if !slices.Equal(judged, []bool{true}) {
			t.Errorf("%s: the stopped stage was judged %d times (stopped: %v), want once, stopped", path, len(judged), judged)
		}
	}
}

// TestAStopThatCatchesThePacerBreaksNoInvariant is the production check's
// view of a paced stage a stop catches mid-drain, before abandon runs (#1677;
// TestANonDividingGOPIsRefused's B1 on a Linux gate run): every named shape,
// paced to arrival, stopped at each of the first pacedStops units after which
// the pacer holds anything. lastPlaced names a unit the pacer still holds or one that
// went out, so B1 and every other invariant hold.
func TestAStopThatCatchesThePacerBreaksNoInvariant(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	judged := 0
	eachShape(timingshapes.Named(), func(f timingshapes.Feed) {
		o, units := oracleOptions(t, f), mediaUnits(f.Units())
		o.PaceToArrival = true
		var at []int
		s, err := newStage(o)
		if err != nil {
			t.Fatal(err)
		}
		out := make(chan GridUnit, 4*len(units)+16)
		for i, u := range units {
			if !s.forward(t.Context(), u, out) {
				break
			}
			for len(out) > 0 {
				<-out
			}
			for _, queue := range s.paced {
				if len(queue) > 0 && len(at) < pacedStops {
					at = append(at, i+1)
					break
				}
			}
		}
		for _, stop := range at {
			if stop >= len(units) {
				continue
			}
			s, w, _ := forwardUntil(t, o, units, stop)
			v := s.violated(w)
			mu.Lock()
			judged++
			if len(v) > 0 {
				t.Errorf("%s stopped at unit %d: %v", f, stop, v)
			}
			mu.Unlock()
		}
	})
	if judged == 0 {
		t.Fatal("no named shape left the pacer holding anything")
	}
	t.Logf("%d stops judged with the pacer holding units", judged)
}

// pacedStops is how many stops TestAStopThatCatchesThePacerBreaksNoInvariant
// makes on each shape.
const pacedStops = 40

// TestAUnitTheStageFaultsOnIsCounted is D1 where forward stops on a unit it
// took and cannot keep (#1677): held at MaxHeld with no grid stated, the stage
// faults (ING-12), and the unit it faulted on is counted on StageEdge, as
// abandon counts what it held (#658). The other such unit, one a stop finds
// while the pacer drains, is TestConservationHoldsWhenTheStageIsAbandonedMidShape's.
func TestAUnitTheStageFaultsOnIsCounted(t *testing.T) {
	t.Parallel()
	o := oracleOptions(t, timingshapes.Named()[0])
	o.MaxHeld = 4
	s, err := newStage(o)
	if err != nil {
		t.Fatal(err)
	}
	w := newWatch()
	for i := range o.MaxHeld + 1 {
		w.in++
		u := api.MediaUnit{TrackID: timingshapes.Audio, PTS: int64(i) * 1920, DTS: int64(i) * 1920, RandomAccess: true,
			ArrivalTS: timingshapes.Epoch.Add(time.Duration(i) * 40 * time.Millisecond)}
		if !s.forward(t.Context(), u, make(chan GridUnit, 1)) {
			break
		}
	}
	s.abandon()
	if v := s.violated(w); len(v) > 0 {
		t.Errorf("after the fault at MaxHeld %d and abandon: %v", o.MaxHeld, v)
	}
}

// forwardUntil forwards units to a stage built from o up to the one at index
// stop, which it forwards as a stop does: its context cancelled and its output
// taken by nobody. It returns the stage, the watch of what it emitted, and the
// stops worth abandoning at, in order: the index of the first unit after which
// each holding field held anything, and of the first releasesPerField units
// after which each held less than before.
func forwardUntil(t *testing.T, o StageOptions, units []api.MediaUnit, stop int) (*stage, watch, []int) {
	s, err := newStage(o)
	if err != nil {
		t.Fatal(err)
	}
	stopped, cancel := context.WithCancel(t.Context())
	cancel()
	out := make(chan GridUnit, 4*len(units)+16)
	w, filled, released, stops := newWatch(), map[string]bool{}, map[string]int{}, map[int]bool{}
	before := map[string]int{}
	for i, u := range units[:min(stop+1, len(units))] {
		if _, declared := o.Tracks[u.TrackID]; declared {
			w.in++
		}
		var alive bool
		if i == stop {
			alive = s.forward(stopped, u, make(chan GridUnit))
		} else {
			alive = s.forward(t.Context(), u, out)
		}
		for len(out) > 0 {
			w.emitted = append(w.emitted, <-out)
		}
		_, holding := s.holding()
		now := map[string]int{}
		for field := range strings.SplitSeq(holding, ", ") {
			if name, n, cut := strings.Cut(field, " "); cut {
				now[name], _ = strconv.Atoi(n)
			}
		}
		for name, n := range before {
			if now[name] < n && released[name] < releasesPerField {
				released[name]++
				stops[i] = true
			}
		}
		for name := range now {
			if !filled[name] {
				filled[name], stops[i] = true, true
			}
		}
		before = now
		if !alive {
			break
		}
		w = s.watched(w)
	}
	return s, w, slices.Sorted(maps.Keys(stops))
}

// releasesPerField is how many units releasing from each holding field
// forwardUntil names as stops.
const releasesPerField = 3

// TestViolatedWritesNothingAndReadsOnlyTheStage is criterion 4: on one state,
// violated and watched each answer the same twice and leave every field of the
// stage, and of the watch they are given, as they found it.
//
// It drives the stage from this goroutine alone (newStage and forward, not
// Stage), so the race detector has nothing to find in it, and under -race its
// reflection over every seventh state was two thirds of the package's time,
// past make race's timeout on a CI runner (#2170). make test still runs it.
func TestViolatedWritesNothingAndReadsOnlyTheStage(t *testing.T) {
	if raceDetector {
		t.Skip("one goroutine: nothing for the race detector, and make test runs it")
	}
	t.Parallel()
	checked := 0
	for _, f := range timingshapes.Named() {
		s, err := newStage(oracleOptions(t, f))
		if err != nil {
			t.Fatal(err)
		}
		units := f.Units()
		out := make(chan GridUnit, 4*len(units)+16)
		w := newWatch()
		for i, u := range units {
			s.forward(t.Context(), u.MediaUnit, out)
			for len(out) > 0 {
				w.emitted = append(w.emitted, <-out)
			}
			if i%7 == 0 {
				before, given := dump(s), dump(w)
				first, second := s.violated(w), s.violated(w)
				if !slices.Equal(first, second) {
					t.Fatalf("%s unit %d: violated answered %q, then %q", f, i, first, second)
				}
				if next, again := dump(s.watched(w)), dump(s.watched(w)); next != again {
					t.Fatalf("%s unit %d: watched answered two watches", f, i)
				}
				if dump(s) != before || dump(w) != given {
					t.Fatalf("%s unit %d: violated or watched changed the stage or the watch", f, i)
				}
				checked++
			}
			w = s.watched(w)
		}
	}
	t.Logf("%d states checked twice", checked)
}

// TestAReferenceIDRHeldWhereTheCountEndsCameAfterTheWait is A4's edge (review
// r1 of PR #1707): forward holds a unit before chooseAnchor reads it, and the
// count ends the wait first, so the reference's IDR held where the count ends
// (waitEnd, #1416; half of MaxHeld before it) is not waited for (#1390) and
// the channel anchoring on the sibling breaks no invariant. The sibling's
// frames alternate with audio until a reference IDR would be held there.
func TestAReferenceIDRHeldWhereTheCountEndsCameAfterTheWait(t *testing.T) {
	t.Parallel()
	f := timingshapes.Named()[0]
	for _, g := range timingshapes.Named() {
		if len(g.Legs) > 1 && g.Audio {
			f = g
			break
		}
	}
	for _, maxHeld := range []int{300, DefaultMaxHeld, 1024} {
		o := oracleOptions(t, f)
		o.MaxHeld = maxHeld
		s, err := newStage(o)
		if err != nil {
			t.Fatal(err)
		}
		out := make(chan GridUnit, maxHeld)
		w := newWatch()
		at := timingshapes.Epoch
		unit := func(i int, track api.TrackID, idr bool) api.MediaUnit {
			return api.MediaUnit{TrackID: track, PTS: int64(i) * 90, DTS: int64(i) * 90, RandomAccess: idr,
				ArrivalTS: at.Add(time.Duration(i) * time.Millisecond)}
		}
		var sent []api.MediaUnit
		for i := 0; ; i++ {
			u := unit(i, f.Legs[1].ID, i == 0)
			if i%2 == 1 {
				u = unit(i, timingshapes.Audio, true)
			}
			if reference := unit(i, f.Reference(), true); i > 0 &&
				s.waitEnd(append(slices.Clone(s.held), reference), s.firstIDR) == len(s.held) {
				u = reference
			} else if i >= maxHeld {
				t.Fatalf("MaxHeld %d: the count never ended the wait", maxHeld)
			}
			w.in++
			sent = append(sent, u)
			s.forward(t.Context(), u, out)
			for len(out) > 0 {
				w.emitted = append(w.emitted, <-out)
			}
			if v := s.violated(w); len(v) > 0 {
				t.Errorf("MaxHeld %d, unit %d (%s): %v", maxHeld, i, u.TrackID, v)
			}
			w = s.watched(w)
			if u.TrackID == f.Reference() {
				break
			}
		}
		if s.anchorTrack != f.Legs[1].ID {
			t.Errorf("MaxHeld %d: anchored on %s, want the sibling %s past the wait", maxHeld, s.anchorTrack, f.Legs[1].ID)
		}

		// One unit earlier the same IDR is within the wait, and a stage that
		// anchored on the sibling there breaks A4: its scan ends where the
		// count does, not at half of MaxHeld.
		within, err := newStage(o)
		if err != nil {
			t.Fatal(err)
		}
		for _, u := range sent[:len(sent)-2] {
			within.forward(t.Context(), u, out)
			for len(out) > 0 {
				<-out
			}
		}
		within.held = append(within.held, sent[len(sent)-1])
		if end := within.waitEnd(within.held, within.firstIDR); within.anchored || end < len(within.held) {
			t.Fatalf("MaxHeld %d: the reference's IDR held %dth is not within the wait (anchored %t, the count ends at %d)",
				maxHeld, len(within.held), within.anchored, end)
		}
		within.anchorIndex, within.anchored, within.waiting = within.firstIDR, true, false
		within.anchorTrack = f.Legs[1].ID
		if v := within.violated(newWatch()); !slices.ContainsFunc(v, func(b string) bool { return strings.HasPrefix(b, "A4:") }) {
			t.Errorf("MaxHeld %d: a stage anchored on the sibling with the reference's IDR held %dth, within the "+
				"wait, breaks %v, want A4", maxHeld, len(within.held), v)
		}
	}
}

// dump is every field reachable from v, pointers followed and maps in key
// order, as text: what TestViolatedWritesNothingAndReadsOnlyTheStage compares.
// Scalars are appended with strconv, not fmt.Sprint: under -race, dump was
// 97% of that test's time and fmt.Sprint nine tenths of dump (#2170).
func dump(v any) string {
	seen := map[uintptr]bool{}
	var walk func([]byte, reflect.Value) []byte
	walk = func(b []byte, v reflect.Value) []byte {
		switch v.Kind() {
		case reflect.Pointer:
			if v.IsNil() || seen[v.Pointer()] {
				return append(b, "<p>"...)
			}
			seen[v.Pointer()] = true
			return walk(b, v.Elem())
		case reflect.Interface:
			if !v.IsNil() {
				return walk(b, v.Elem())
			}
		case reflect.Struct:
			for i := range v.NumField() {
				b = append(append(b, v.Type().Field(i).Name...), ':')
				b = append(walk(b, v.Field(i)), ',')
			}
		case reflect.Slice, reflect.Array:
			b = append(strconv.AppendInt(append(b, '['), int64(v.Len()), 10), '|')
			for i := range v.Len() {
				b = walk(b, v.Index(i))
			}
			return append(b, ']')
		case reflect.Map:
			type entry struct {
				text []byte
				key  reflect.Value
			}
			keys := make([]entry, 0, v.Len())
			for _, k := range v.MapKeys() {
				keys = append(keys, entry{walk(nil, k), k})
			}
			// Values in key order, so a pointer two values share is followed
			// at the same one each time.
			slices.SortFunc(keys, func(a, c entry) int { return bytes.Compare(a.text, c.text) })
			b = append(b, '{')
			for _, k := range keys {
				b = walk(append(append(b, k.text...), '='), v.MapIndex(k.key))
			}
			return append(b, '}')
		case reflect.Bool:
			return append(strconv.AppendBool(b, v.Bool()), ' ')
		case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
			return append(strconv.AppendInt(b, v.Int(), 10), ' ')
		case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
			return append(strconv.AppendUint(b, v.Uint(), 10), ' ')
		case reflect.Float32, reflect.Float64:
			return append(strconv.AppendFloat(b, v.Float(), 'g', -1, 64), ' ')
		case reflect.String:
			return append(append(b, v.String()...), ' ')
		case reflect.Func, reflect.Chan, reflect.UnsafePointer:
		default:
			return append(b, fmt.Sprint(v)+" "...)
		}
		return b
	}
	return string(walk(nil, reflect.ValueOf(v)))
}
