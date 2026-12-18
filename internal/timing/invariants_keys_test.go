package timing

import (
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/testsupport/timingshapes"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// Concern: every clause violated judges has a state that breaks it alone
// (#1756): the runner and the oracle's draw reach most clauses on no shape, so
// a predicate emptied in violated turns only its row here red.

// TestEachInvariantKeyHasAStateThatBreaksItAlone takes a plain feed's state
// after its last unit, where nothing is broken, and per clause of violated
// changes the stage or the watch so that exactly that clause breaks: violated
// says one thing, under the clause's key, and the production check counts its
// invariant once and no other. A state that holds or emits a unit more counts
// it in (w.in), so D1 holds of it. A new key with no crafted state fails here.
func TestEachInvariantKeyHasAStateThatBreaksItAlone(t *testing.T) {
	t.Parallel()
	// Two video legs and one audio track on one clock, nothing wrong with any:
	// Named's base with a second leg, no defect cut into it.
	f := timingshapes.Feed{
		Name: "plain", Family: "named", Source: timingshapes.MPEGTS, Rate: api.Rational{Num: 25, Den: 1},
		Declared: true, GOP: 50, Segment: 2 * time.Second, Frames: 250,
		Legs:  []timingshapes.Leg{{ID: timingshapes.V720}, {ID: timingshapes.V540}},
		Audio: true, StepAt: -1, Phase: 600 * time.Millisecond,
	}
	video, leg, audio := f.Reference(), timingshapes.V540, timingshapes.Audio
	unit := func(track api.TrackID, arrival int) api.MediaUnit {
		return api.MediaUnit{TrackID: track, ArrivalTS: timingshapes.Epoch.Add(time.Duration(arrival) * time.Millisecond)}
	}
	// next is the reference's last emitted unit moved one frame on, emitted
	// and placed, so B1, D1 and E1 hold of it.
	next := func(s *stage, w *watch) GridUnit {
		gu := w.last[video]
		gu.Boundary, gu.Unit.ParamSets = false, nil
		gu.Unit.PTS += 3600
		gu.Unit.DTS += 3600
		s.lastPlaced[video] = gu.Unit.DTS
		w.in++
		return gu
	}
	// hold is n of track's units, in arrival order, counted in.
	hold := func(w *watch, track api.TrackID, n int) []api.MediaUnit {
		held := make([]api.MediaUnit, n)
		for i := range held {
			held[i] = unit(track, i)
		}
		w.in += n
		return held
	}
	type state struct {
		clause, key string
		craft       func(t *testing.T, s *stage, w *watch)
	}
	crafted := []state{
		{"A1 anchor with no grid", "A1", func(_ *testing.T, s *stage, _ *watch) { s.built = false }},
		{"A1 no grid", "A1 no grid", func(_ *testing.T, s *stage, w *watch) {
			// The anchoring track past the rate window, units held, no grid and
			// no anchor in force: the state #1467's capture stopped in.
			s.anchor, w.anchor, s.built, s.held = Anchor{}, Anchor{}, false, hold(w, video, 1)
			s.rates[video].steps = maxRateSteps
		}},
		{"A1 whole frames", "A1", func(_ *testing.T, s *stage, _ *watch) { s.options.SegmentDuration++ }},
		{"A1 broadcast rate", "A1", func(t *testing.T, s *stage, _ *watch) {
			config := s.grid.Config()
			config.FrameRate = api.Rational{Num: 40, Den: 1}
			grid, err := NewGrid(config, s.grid.chunk)
			if err != nil {
				t.Fatal(err)
			}
			s.grid = grid
		}},
		{"A2", "A2", func(_ *testing.T, _ *stage, w *watch) { w.anchor.PTS++ }},
		{"A3 anchored", "A3", func(_ *testing.T, s *stage, w *watch) {
			s.waiting, s.firstIDR, s.held = true, 0, hold(w, video, 1)
			s.held[0].RandomAccess = true
		}},
		{"A3 firstIDR range", "A3", func(_ *testing.T, s *stage, _ *watch) { s.waiting, s.anchored = true, false }},
		{"A3 not a video IDR", "A3", func(_ *testing.T, s *stage, w *watch) {
			s.waiting, s.anchored, s.firstIDR, s.held = true, false, 0, hold(w, video, 1)
		}},
		{"A4", "A4", func(_ *testing.T, s *stage, w *watch) { s.anchorTrack, w.waited = audio, true }},
		{"A5", "A5", func(_ *testing.T, s *stage, w *watch) { s.reanchored, w.boundaries = true, 0 }},
		{"B1 no unit placed", "B1", func(_ *testing.T, _ *stage, w *watch) { delete(w.placed, video) }},
		{"B1 lastPlaced", "B1", func(_ *testing.T, s *stage, _ *watch) { s.lastPlaced[video]++ }},
		{"B1 placedDTS bound", "B1", func(_ *testing.T, s *stage, _ *watch) {
			s.placed[video] = make([]placedUnit, s.suspectBound(video)+1)
		}},
		{"B1 repeat", "B1 repeat", func(_ *testing.T, _ *stage, w *watch) {
			gu := w.last[video]
			gu.Boundary, gu.Unit.ParamSets = false, nil
			w.emitted, w.in = []GridUnit{gu}, w.in+1
		}},
		{"B2", "B2", func(_ *testing.T, s *stage, _ *watch) { delete(s.lastPlaced, video) }},
		{"B3 placed before", "B3", func(_ *testing.T, s *stage, _ *watch) {
			s.boundaryOwed = map[api.TrackID]boundaryKind{video: {interval: true}}
		}},
		{"B3 unit out while owed", "B3", func(_ *testing.T, s *stage, w *watch) {
			s.boundaryOwed = map[api.TrackID]boundaryKind{video: {interval: true}}
			delete(w.on, video)
			w.emitted = []GridUnit{next(s, w)}
		}},
		{"B3 cleared with no Boundary", "B3", func(_ *testing.T, s *stage, w *watch) {
			w.boundaryOwed = map[api.TrackID]bool{video: true}
			delete(w.on, video)
			w.emitted = []GridUnit{next(s, w)}
		}},
		{"B4 no replaced anchor", "B4", func(_ *testing.T, s *stage, _ *watch) { s.inFlight = map[api.TrackID]bool{video: true} }},
		{"B4 carried past the boundary", "B4", func(_ *testing.T, s *stage, w *watch) {
			gu := next(s, w)
			gu.Anchor.PTS++
			s.inFlight, s.abandonedAnchor = map[api.TrackID]bool{video: false}, gu.Anchor
			w.emitted = []GridUnit{gu}
		}},
		{"B5 arrival order", "B5", func(_ *testing.T, s *stage, w *watch) {
			held := hold(w, video, 2)
			held[0], held[1] = held[1], held[0]
			s.suspect = map[api.TrackID]*suspicion{video: {held: held}}
		}},
		{"B5 bound", "B5", func(_ *testing.T, s *stage, w *watch) {
			s.suspect = map[api.TrackID]*suspicion{video: {held: hold(w, video, s.suspectBound(video)+1)}}
		}},
		{"B6", "B6", func(_ *testing.T, s *stage, w *watch) {
			s.suspect = map[api.TrackID]*suspicion{video: {held: hold(w, video, 1)}}
			s.judging = map[api.TrackID]*judgement{video: {idr: hold(w, video, 1)[0], anchor: s.anchor}}
		}},
		{"C1", "C1", func(_ *testing.T, s *stage, _ *watch) { s.trackAnchors = map[api.TrackID]Anchor{video: s.anchor} }},
		{"C2", "C2", func(_ *testing.T, s *stage, w *watch) {
			s.trackAnchors = map[api.TrackID]Anchor{audio: s.anchor}
			w.intervalDrift = map[api.TrackID]int64{audio: 0}
			s.intervalDrift = map[api.TrackID]int64{audio: s.tracks[audio].Timescale}
		}},
		{"C3 no video leg", "C3", func(_ *testing.T, s *stage, _ *watch) { s.bands = map[api.TrackID]*legBand{audio: {}} }},
		{"C3 a segment held", "C3", func(t *testing.T, s *stage, w *watch) {
			// A frame past the segment: the instant one segment on, within
			// half a frame of it, is still held (band, #1700).
			segment, known := s.segmentTicks()
			frame, err := s.grid.frameDuration()
			if !known || err != nil {
				t.Fatal("no segment or frame on the source clock")
			}
			held := hold(w, leg, 2)
			held[1].DTS = held[0].DTS + segment + Rescale(frame, s.options.Timescale, s.options.SourceTimescale)
			s.bands = map[api.TrackID]*legBand{leg: {held: held}}
		}},
		{"C4", "C4", func(_ *testing.T, s *stage, _ *watch) {
			s.options.InheritedTimeline = true
			s.lastIDR = map[api.TrackID]placedIDR{video: {anchor: s.anchor}}
		}},
		{"D1", "D1", func(_ *testing.T, _ *stage, w *watch) { w.in++ }},
		{"D2", "D2", func(_ *testing.T, s *stage, w *watch) {
			s.stopped, s.unsent = true, append(s.unsent, hold(w, video, 1)...)
		}},
		{"E1", "E1", func(_ *testing.T, s *stage, w *watch) {
			gu := next(s, w)
			gu.Segment = w.last[video].Segment - 1
			w.emitted = []GridUnit{gu}
		}},
		{"E2", "E2", func(_ *testing.T, s *stage, w *watch) {
			gu := next(s, w)
			gu.Anchor.PTS++
			w.emitted = []GridUnit{gu}
		}},
		// An override a break replaced before the last check is in force
		// nowhere now (review-1928-r2 N1 on #1927).
		{"E2 on a stale override", "E2", func(_ *testing.T, s *stage, w *watch) {
			gu := next(s, w)
			gu.Anchor.PTS++
			s.abandonedOverrides = map[api.TrackID]Anchor{video: gu.Anchor}
			w.emitted = []GridUnit{gu}
		}},
	}
	for _, key := range invariantKeys {
		if !slices.ContainsFunc(crafted, func(c state) bool { return c.key == key }) {
			t.Errorf("%s has no crafted state", key)
		}
	}
	for _, c := range crafted {
		t.Run(c.clause, func(t *testing.T) {
			s, w, report := settled(t, f)
			c.craft(t, s, &w)
			v := s.violated(w)
			if key, _, _ := strings.Cut(strings.Join(v, ""), ":"); len(v) != 1 || key != c.key {
				t.Errorf("violated says %q, want one thing under %s", v, c.key)
			}
			id, _, _ := strings.Cut(c.key, " ")
			before := maps.Clone(report.invariants)
			s.invariants.watch = w
			s.checkInvariants()
			for _, other := range invariantIDs {
				want := 0
				if other == id {
					want = 1
				}
				if got := report.invariants[other] - before[other]; got != want {
					t.Errorf("the production check counted %s %d times, want %d", other, got, want)
				}
			}
		})
	}
}

// settled is f run through the oracle's stage, the production check on, up to
// its last unit and not flushed, with the watch of what it emitted; it fails
// unless that state breaks nothing, so a crafted state's red is its own.
func settled(t *testing.T, f timingshapes.Feed) (*stage, watch, *recordingReporter) {
	t.Helper()
	o := oracleOptions(t, f)
	report := &recordingReporter{}
	o.TimingInvariants, o.Report = true, report
	s, err := newStage(o)
	if err != nil {
		t.Fatal(err)
	}
	units := f.Units()
	out := make(chan GridUnit, 4*len(units)+16)
	w := newWatch()
	for _, u := range units {
		if _, declared := o.Tracks[u.TrackID]; declared {
			w.in++
		}
		s.forward(t.Context(), u.MediaUnit, out)
		for len(out) > 0 {
			w.emitted = append(w.emitted, <-out)
		}
		w = s.watched(w)
	}
	if v := s.violated(w); len(v) > 0 {
		t.Fatalf("%s: the settled state breaks %q", f, v)
	}
	for id, n := range report.invariants {
		if n > 0 {
			t.Fatalf("%s: the production check counted %s on %d units before any state was crafted", f, id, n)
		}
	}
	return s, w, report
}
