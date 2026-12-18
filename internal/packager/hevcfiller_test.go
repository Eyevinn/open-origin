package packager

import (
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/paramsets"
	"github.com/Eyevinn/open-origin/internal/slate"
	"github.com/Eyevinn/open-origin/internal/testgolden"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// fillableHEVCPPS is the picture parameter set the filler below is coded
// against, and it differs from testHEVCPPS above in one bit:
// weighted_pred_flag is clear.
//
// That bit is the whole reason there are two. The committed capture is x265 at
// its defaults, which enable weighted prediction from the veryfast preset upward
// — the default medium has it set, and only ultrafast escapes —
// and a P slice in such a stream owes a pred_weight_table (ISO 23008-2 7.3.6.1)
// that hi265 v0.5.0 does not write — so internal/slate refuses the stream and
// there is no filler to package. Everything else about the two streams, the
// sequence parameter set included, is the same.
var fillableHEVCPPS = []byte{0x44, 0x01, 0xC1, 0x72, 0xB0, 0x62, 0x40}

// TestAnHEVCFillerSegmentIsAGolden puts a segment of generated HEVC in front of
// the conformance oracles, which had never seen one.
//
// oracle.go finds its inputs by walking this directory, so a golden here is also
// an oracle input — the same reason the three concealed segments are goldens.
// What is new about this one is where its samples come from: not an encoder and
// not a concealment of an encoder's frames, but internal/slate, coded against
// parameter sets it did not choose, in the only shape a live HEVC channel's
// outage produces. An init built from those same records and this segment behind
// it is what a player is handed across a filler span (GEN-4), and until this
// existed nothing checked that an independent reader accepts the pair.
//
// It reaches across to internal/slate, which no other test here does. That is
// deliberate and it is safe: the dependency is one way — internal/packager does
// not import internal/slate outside its tests, and internal/slate imports this
// package only in its own — so neither test binary has a cycle in it. The
// alternative, a hand-built fragment of plausible HEVC, would be a golden that
// pins this file rather than the filler a channel actually publishes.
func TestAnHEVCFillerSegmentIsAGolden(t *testing.T) {
	const track api.TrackID = "v720h"

	sets := api.ParamSets{
		Codec:   api.CodecHEVC,
		Records: [][]byte{testHEVCVPS, testHEVCSPS, fillableHEVCPPS},
	}
	spec := TrackSpec{
		ID: track, Kind: paramsets.KindVideo,
		Timescale: timing.VideoTimescale, ParamSets: sets,
	}
	testgolden.Assert(t, "hevc-filler-init", mustInitBytes(t, spec))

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

	// A position far from zero, so a tfdt that had been computed from the
	// segment's index rather than from the grid would be visibly wrong rather
	// than accidentally right. Two positions are generated and the first is the
	// golden: a fragmenter completes a segment when the next one opens, which is
	// exactly how a filler span reaches the writer on a live channel.
	const position = 1000
	units, err := slate.New(slate.Options{}).Generate(api.SlateTarget{
		Track: track, Timescale: timing.VideoTimescale, Grid: config, ParamSets: sets,
	}, api.SlateSpan{FirstSegment: position, Segments: 2, Elapsed: 90 * time.Second})
	if err != nil {
		t.Fatalf("generating the filler span: %v", err)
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
	// The anchor maps presentation time onto the grid, and the identity map is
	// what a filler span has: internal/slate lays its units on grid positions
	// directly (AD-3), so there is no encoder timeline to translate from.
	anchor := timing.Anchor{PTS: 0, Timescale: timing.VideoTimescale, At: timing.Epoch()}
	for _, unit := range units {
		if err := media.Push(timing.GridUnit{
			Unit:    unit,
			Grid:    grid,
			Anchor:  anchor,
			Segment: unit.PTS / config.SegmentDuration,
		}); err != nil {
			t.Fatalf("Push: %v", err)
		}
	}

	body, complete := writer.segment(track, position)
	if !complete {
		t.Fatalf("the filler segment was never completed; completed: %v", writer.completed(track))
	}
	testgolden.Assert(t, "hevc-filler-segment", body)
}

// mustInitBytes is mustInit without the decode: the bytes, for a golden.
func mustInitBytes(t *testing.T, spec TrackSpec) []byte {
	t.Helper()
	data, err := InitSegment(spec)
	if err != nil {
		t.Fatalf("the init for %s: %v", spec.ID, err)
	}
	return data
}
