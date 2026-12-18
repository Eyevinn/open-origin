package packager

import (
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/slate"
	"github.com/Eyevinn/open-origin/internal/testgolden"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// TestAnEAC3FillerSegmentIsAGolden puts a segment of generated E-AC-3 silence in
// front of the conformance oracles, which had never seen one.
//
// It is the video filler's sibling (TestAnHEVCFillerSegmentIsAGolden) and it is
// here for the reason #108 could not put it here: that task's record said a
// committed artifact was impossible because `internal/packager` cannot import
// `internal/slate` — an import cycle. **That was wrong.** The dependency is one
// way outside tests: this package does not import internal/slate, and
// internal/slate imports this one only from its own test files, so neither test
// binary has a cycle in it. #101 had already demonstrated it next door. What was
// owed was the work.
//
// The difference a committed reading makes is the whole point of it. #108
// measured a filled E-AC-3 span against the digest-pinned GPAC image by hand and
// recorded what it printed; nothing re-read it, so a change to the fragmenter,
// to the silence frame or to the grid arithmetic would have left that paragraph
// describing bytes the tree no longer produces. oracle.go finds its inputs by
// walking this directory, so a golden here is an oracle input, and
// `make oracle-check` now reads this fragment on every run.
//
// The init is already covered: `eac3-init.golden` is written by
// TestTheHEVCAndDolbyInitSegmentsAreGoldens from the same `dec3` record, and it
// is what GPAC and Shaka both read. What was missing was the *media* — a
// fragment of frames internal/slate produced rather than an encoder, laid on the
// grid, which is what a player is handed when a Dolby track's input goes away.
func TestAnEAC3FillerSegmentIsAGolden(t *testing.T) {
	spec := eac3Spec(t)
	track := spec.ID

	config := api.GridConfig{
		SegmentDuration:   2 * timing.VideoTimescale,
		Timescale:         timing.VideoTimescale,
		FrameRate:         api.Rational{Num: 25, Den: 1},
		AvailabilityStart: timing.Epoch(),
	}
	grid, err := timing.NewGrid(config, 500*time.Millisecond)
	if err != nil {
		t.Fatalf("the filler's grid: %v", err)
	}
	// The audio track's own segment duration, asked of the same function the
	// backend asks, rather than divided out here. An E-AC-3 syncframe is 1536
	// samples and a 2 s segment at 48 kHz is 96000, so a segment holds exactly
	// 62.5 of them — the boundary falls inside a frame, and a test that did the
	// arithmetic itself would be the second opinion about where a segment starts.
	segment, err := timing.TrackSegmentDuration(config, spec.Timescale)
	if err != nil {
		t.Fatalf("the audio segment duration: %v", err)
	}

	// A position far from zero, for the reason the HEVC filler golden states: a
	// tfdt computed from the segment's index rather than from the grid would be
	// visibly wrong here and accidentally right at zero. Two segments are
	// generated and the first is the golden, because a fragmenter completes a
	// segment when the next one opens.
	const position = 1000
	units, err := slate.New(slate.Options{}).Generate(api.SlateTarget{
		Track: track, Timescale: spec.Timescale, Grid: config, ParamSets: spec.ParamSets,
	}, api.SlateSpan{FirstSegment: position, Segments: 2, Elapsed: 90 * time.Second})
	if err != nil {
		t.Fatalf("generating the E-AC-3 filler span: %v", err)
	}
	if len(units) == 0 {
		t.Fatal("the E-AC-3 backend produced no units; there is nothing for the oracle to read")
	}

	writer := newRecordingWriter()
	media, err := New(Options{
		Writer: writer,
		Tracks: []TrackSpec{spec},
		Clock:  frozenClock{at: packagerEpoch},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	// The identity anchor a filler span has: internal/slate lays its units on
	// grid positions directly (AD-3), so there is no encoder timeline to
	// translate from.
	anchor := timing.Anchor{PTS: 0, Timescale: spec.Timescale, At: timing.Epoch()}
	for _, unit := range units {
		if err := media.Push(timing.GridUnit{
			Unit:    unit,
			Grid:    grid,
			Anchor:  anchor,
			Segment: unit.PTS / segment,
		}); err != nil {
			t.Fatalf("Push: %v", err)
		}
	}

	body, complete := writer.segment(track, position)
	if !complete {
		t.Fatalf("the E-AC-3 filler segment was never completed; completed: %v", writer.completed(track))
	}
	testgolden.Assert(t, "eac3-filler-segment", body)
}
