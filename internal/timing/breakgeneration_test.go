package timing

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// Concern: a break onto an anchor equal in value to the one in force (dev-1821,
// dev-1888): the runner tells the two anchors apart by the stage's break count, so
// no invariant counts a violation on units placed before the break, and B3
// still counts one on a unit placed after it that lacks its Boundary.

// TestAReplayBrokenOntoAnEqualAnchorBreaksNoInvariant is dev-1821: an encoder
// restarted inside the position its first IDR arrived in replays that IDR's
// PTS, so breakAnchor snaps an anchor equal in value to the one in force and
// owes every track a Boundary on it. Compared by value, B3 read the audio's
// units on the old anchor as placed on the new one, and counted a violation on
// every check until the audio's first unit paid the Boundary: the corruption
// lane's teardown sweep counted 18. The stage did nothing wrong; the runner
// tells the two anchors apart by the stage's break count.
func TestAReplayBrokenOntoAnEqualAnchorBreaksNoInvariant(t *testing.T) {
	for _, before := range []time.Duration{200 * time.Millisecond, 500 * time.Millisecond, 900 * time.Millisecond} {
		report := &recordingReporter{}
		options := twoTracks()
		options.PaceToArrival = true
		options.Classification = issue233Policy()
		options.TimingInvariants = true
		options.Report = report
		f := restartFixture{before: before, gap: 100 * time.Millisecond, after: 6 * time.Second, videoReturns: true}
		all := runStage(t, f.units(), options)

		// The shape is dev-1821's only if the replay opened an Interval on an
		// anchor equal in value to the first.
		seam := stageEpoch.Add(f.before + f.gap)
		equal := false
		for _, opened := range boundaryUnits(all) {
			equal = equal || !opened.Unit.ArrivalTS.Before(seam) && opened.Anchor == all[0].Anchor
		}
		if !equal {
			t.Fatalf("before=%s: the replay opened no Interval on an anchor equal to %v, so this is not "+
				"dev-1821's shape", before, all[0].Anchor)
		}
		for id, n := range report.invariants {
			if n != 0 {
				t.Errorf("before=%s: %s counted %d violations on a replay broken onto an anchor equal "+
					"in value to the one in force", before, id, n)
			}
		}
	}
}

// TestAudioPacedOnTheReplacedEqualAnchorBreaksNoInvariant is dev-1888, dev-1821's
// shape with the first session's audio running past its video and sent ahead
// of it, as a TS mux leads its audio: when the replay breaks onto an anchor
// equal in value to the one in force, the pacer still holds that audio, placed
// on the replaced anchor, and releases it while the audio owes its Boundary,
// whose returning frames come a second behind the video's. Compared by value,
// B3 read each released frame as placed on the new anchor with no Boundary:
// 18 counts on the corruption lane's teardown sweep. The stage did
// nothing wrong; the runner tells the units placed before the break apart.
//
// Since dev-2149 the break waits for the next position, and the pacer releases
// that audio before it, still on the replaced anchor; the placement is the
// same as before the wait, and the Interval opens up to one position later.
func TestAudioPacedOnTheReplacedEqualAnchorBreaksNoInvariant(t *testing.T) {
	const before, gap, lead, late = 500 * time.Millisecond, 100 * time.Millisecond, 1200 * time.Millisecond, time.Second
	ticks := func(d time.Duration) int64 { return int64(d) * MPEG2TSTimescale / int64(time.Second) }
	var units []api.MediaUnit
	session := func(track api.TrackID, step int64, span, from, ahead time.Duration) {
		for pts := int64(0); pts < ticks(span); pts += step {
			units = append(units, api.MediaUnit{TrackID: track, PTS: pts, DTS: pts,
				ArrivalTS:    stageEpoch.Add(from + ticksDuration(pts, MPEG2TSTimescale) - ahead),
				RandomAccess: track == "a-main" || pts%ticks(2*time.Second) == 0})
		}
	}
	session("v720", videoStep, before, 0, 0)
	session("a-main", audioStep, before+lead, 0, lead)
	session("v720", videoStep, 6*time.Second, before+gap, 0)
	session("a-main", audioStep, 6*time.Second, before+gap+late, 0)
	slices.SortStableFunc(units, func(a, b api.MediaUnit) int { return a.ArrivalTS.Compare(b.ArrivalTS) })

	report := &recordingReporter{}
	options := twoTracks()
	options.PaceToArrival = true
	options.Classification = issue233Policy()
	options.TimingInvariants = true
	options.Report = report
	placed := runStageClocked(t, units, options)

	// The shape is dev-1888's only if the replay opened an Interval on an anchor
	// equal in value to the first, and the pacer still held audio of the first
	// session, placed on the replaced anchor, once the replay had arrived. The
	// replay's IDR is off the lattice and snaps behind placed video, so its break
	// waits for the next position (steppedOffLattice, dev-2149) and that audio goes
	// out before the Interval opens: none of it is placed on the map the break
	// set (OnInterval).
	seam := stageEpoch.Add(before + gap)
	opened := slices.IndexFunc(placed, func(u clockedUnit) bool {
		return u.Boundary && !u.Unit.ArrivalTS.Before(seam) && u.Anchor == placed[0].Anchor
	})
	if opened < 0 {
		t.Fatalf("the replay opened no Interval on an anchor equal to %v, so this is not dev-1888's shape", placed[0].Anchor)
	}
	first := func(u clockedUnit) bool { return u.Unit.TrackID == "a-main" && u.Unit.ArrivalTS.Before(seam) }
	if !slices.ContainsFunc(placed[:opened], func(u clockedUnit) bool { return first(u) && !u.clock.Before(seam) }) {
		t.Fatal("the pacer held no audio of the first session once the replay had arrived, so this is not dev-1888's shape")
	}
	if i := slices.IndexFunc(placed, func(u clockedUnit) bool { return first(u) && u.OnInterval }); i >= 0 {
		t.Errorf("audio of the first session, pts %d, went out on the map the replay's break set, not on the "+
			"replaced anchor", placed[i].Unit.PTS)
	}
	for id, n := range report.invariants {
		if n != 0 {
			t.Errorf("%s counted %d violations on audio the replaced anchor placed, released after a replay "+
				"broke onto an anchor equal in value to it", id, n)
		}
	}
}

// TestB3StillReadsANewAnchorUnitWithNoBoundaryOnAnEqualAnchor is dev-1888's
// constraint: the units the pacer held at the last check are the replaced
// anchor's, and none placed after them, whether or not the break discarded
// them. A unit placed on the new anchor, equal in value to the replaced one,
// that goes out without the Boundary its track owes is still B3's, in the
// check it goes out in and on every check after.
func TestB3StillReadsANewAnchorUnitWithNoBoundaryOnAnEqualAnchor(t *testing.T) {
	s, err := newStage(twoTracks())
	if err != nil {
		t.Fatal(err)
	}
	a := Anchor{PTS: 127920, Timescale: MPEG2TSTimescale, At: stageEpoch}
	s.anchor, s.breaks = a, 2
	s.boundaryOwed = map[api.TrackID]boundaryKind{"a-main": {interval: true}, "v720": {interval: true}}
	audio := func(pts int64) GridUnit {
		return GridUnit{Unit: api.MediaUnit{TrackID: "a-main", PTS: pts, DTS: pts}, Anchor: a}
	}
	b3 := func(w watch) []string {
		var out []string
		for _, v := range s.violated(w) {
			if strings.HasPrefix(v, "B3:") {
				out = append(out, v)
			}
		}
		return out
	}

	want := func(pts int64) []string {
		return []string{fmt.Sprintf("B3: a-main owes a Boundary on %v, and pts %d went out on it", a, pts)}
	}

	// The break came after the last check, at which the pacer held one audio
	// unit, and discarded it: the unit that goes out was placed on the new one.
	w := newWatch()
	w.anchor, w.breaks = a, 1
	w.queued = map[api.TrackID]map[heldUnit]bool{"a-main": {held(audio(202800).Unit): true}}
	w.emitted = []GridUnit{audio(204720)}
	if v := b3(w); !slices.Equal(v, want(204720)) {
		t.Errorf("a unit placed on the new anchor after the break discarded the queue breaks %q, want %q", v, want(204720))
	}

	// The break kept it: that one went out on the replaced anchor, the next on
	// the new one.
	w.emitted = []GridUnit{audio(202800)}
	if v := b3(w); len(v) > 0 {
		t.Errorf("the unit the pacer held before the break breaks %q", v)
	}
	if next := s.watched(w); next.on["a-main"] {
		t.Error("the unit the pacer held before the break is read as placed on the new anchor")
	}
	w.emitted = append(w.emitted, audio(204720))
	if v := b3(w); !slices.Equal(v, want(204720)) {
		t.Errorf("a unit placed on the new anchor with no Boundary breaks %q, want %q", v, want(204720))
	}
	if v := b3(s.watched(w)); len(v) != 1 || !strings.Contains(v[0], "placed on it before this check") {
		t.Errorf("on the check after, it breaks %q, want B3's placed-before clause", v)
	}
}
