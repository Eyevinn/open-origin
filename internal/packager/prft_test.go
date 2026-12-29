package packager

import (
	"bytes"
	"errors"
	"io"
	"math/big"
	"testing"
	"time"

	"github.com/Eyevinn/mp4ff/mp4"

	"github.com/Eyevinn/open-origin/internal/paramsets"
	"github.com/Eyevinn/open-origin/internal/slate"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// prftOrigin is an availabilityStartTime off the whole second, so the NTP
// timestamp's fraction carries the origin's nanoseconds as well as tfdt's
// remainder of a second, and a stamp that dropped either would not match.
var prftOrigin = time.Date(2026, time.August, 14, 10, 59, 0, 123456789, time.UTC)

// Every media segment opens with exactly one prft before its first moof, and it
// pairs media_time = tfdt with NTP = availabilityStartTime + tfdt (dev-1064). Both
// halves are the grid's, so the packager runs on a clock that panics on any read:
// a stamp taken from Now would fail here rather than make two nodes disagree.
func TestEveryMediaSegmentOpensWithOneGridStampedPrft(t *testing.T) {
	grid := prftGrid(t)

	t.Run("video and audio", func(t *testing.T) {
		written := newRecordingWriter()
		media, err := New(Options{
			Writer: written,
			Tracks: []TrackSpec{videoSpec(), audioSpec()},
			Clock:  panickingClock{},
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		// Sixty seconds past the origin is thirty whole segments, so video lands
		// on d·N and audio opens up to a frame after it.
		anchor := timing.Anchor{PTS: 0, Timescale: timing.MPEG2TSTimescale, At: prftOrigin.Add(time.Minute)}
		for _, unit := range fixtureUnitsOn(grid, anchor) {
			if err := media.Push(unit); err != nil {
				t.Fatalf("Push: %v", err)
			}
		}
		for _, spec := range []TrackSpec{videoSpec(), audioSpec()} {
			segments := written.completed(spec.ID)
			if len(segments) < 2 {
				t.Fatalf("%s completed %v, want at least two segments", spec.ID, segments)
			}
			for _, seg := range segments {
				body, _ := written.segment(spec.ID, seg)
				assertGridPrft(t, spec, seg, body)
			}
		}
	})

	t.Run("filler", func(t *testing.T) {
		sets := api.ParamSets{Codec: api.CodecHEVC, Records: [][]byte{testHEVCVPS, testHEVCSPS, fillableHEVCPPS}}
		spec := TrackSpec{ID: "v720h", Kind: paramsets.KindVideo, Timescale: timing.VideoTimescale, ParamSets: sets}
		const position = 1000
		units, err := slate.New(slate.Options{}).Generate(api.SlateTarget{
			Track: spec.ID, Timescale: timing.VideoTimescale, Grid: grid.Config(), ParamSets: sets,
		}, api.SlateSpan{FirstSegment: position, Segments: 2, Elapsed: 90 * time.Second})
		if err != nil {
			t.Fatalf("generating the filler span: %v", err)
		}
		written := newRecordingWriter()
		media, err := New(Options{Writer: written, Tracks: []TrackSpec{spec}, Clock: panickingClock{}})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		anchor := timing.Anchor{PTS: 0, Timescale: timing.VideoTimescale, At: prftOrigin}
		for _, unit := range units {
			gridUnit := timing.GridUnit{Unit: unit, Grid: grid, Anchor: anchor, Segment: unit.PTS / grid.Config().SegmentDuration}
			if err := media.Push(gridUnit); err != nil {
				t.Fatalf("Push: %v", err)
			}
		}
		body, complete := written.segment(spec.ID, position)
		if !complete {
			t.Fatalf("the filler segment was never completed; completed: %v", written.completed(spec.ID))
		}
		assertGridPrft(t, spec, position, body)
	})
}

func prftGrid(t *testing.T) timing.Grid {
	t.Helper()
	grid, err := timing.NewGrid(api.GridConfig{
		SegmentDuration:   2 * timing.VideoTimescale,
		Timescale:         timing.VideoTimescale,
		FrameRate:         api.Rational{Num: 25, Den: 1},
		AvailabilityStart: prftOrigin,
	}, 500*time.Millisecond)
	if err != nil {
		t.Fatalf("the grid: %v", err)
	}
	return grid
}

// assertGridPrft walks a segment's top-level boxes: one prft, after the styp and
// before the first moof, whose media_time is the first fragment's tfdt and whose
// NTP timestamp is prftOrigin + tfdt, floored to 2^-32 s. The expected NTP value
// is computed in exact rationals, not by the arithmetic under test.
func assertGridPrft(t *testing.T, spec TrackSpec, seg int64, body []byte) {
	t.Helper()
	var (
		types []string
		prft  *mp4.PrftBox
		tfdt  uint64
		moofs int
	)
	reader := bytes.NewReader(body)
	for pos := uint64(0); ; {
		box, err := mp4.DecodeBox(pos, reader)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("%s segment %d: decoding the box at %d: %v", spec.ID, seg, pos, err)
		}
		pos += box.Size()
		types = append(types, box.Type())
		switch b := box.(type) {
		case *mp4.PrftBox:
			if prft != nil {
				t.Fatalf("%s segment %d carries more than one prft: %v", spec.ID, seg, types)
			}
			if moofs > 0 {
				t.Fatalf("%s segment %d's prft follows a moof: %v", spec.ID, seg, types)
			}
			prft = b
		case *mp4.MoofBox:
			if moofs == 0 {
				tfdt = b.Traf.Tfdt.BaseMediaDecodeTime()
			}
			moofs++
		}
	}
	if prft == nil || len(types) < 3 || types[0] != "styp" || types[1] != "prft" {
		t.Fatalf("%s segment %d opens %v, want styp then one prft before the first moof", spec.ID, seg, types)
	}
	if prft.Version != 1 || prft.Flags != 0 || prft.ReferenceTrackID != defaultTrackID {
		t.Errorf("%s segment %d: prft version %d flags %d reference track %d, want 1, 0, %d",
			spec.ID, seg, prft.Version, prft.Flags, prft.ReferenceTrackID, defaultTrackID)
	}
	if prft.MediaTime != tfdt {
		t.Errorf("%s segment %d: prft media_time %d, want the tfdt %d", spec.ID, seg, prft.MediaTime, tfdt)
	}

	// floor(2^32 · (NTP seconds of the origin + tfdt / timescale)).
	exact := new(big.Rat).SetFrac(
		big.NewInt(prftOrigin.UnixNano()+mp4.NTPEpochOffset*int64(time.Second)),
		big.NewInt(int64(time.Second)))
	exact.Add(exact, new(big.Rat).SetFrac(new(big.Int).SetUint64(tfdt), big.NewInt(spec.Timescale)))
	exact.Mul(exact, new(big.Rat).SetInt(new(big.Int).Lsh(big.NewInt(1), 32)))
	want := new(big.Int).Quo(exact.Num(), exact.Denom()).Uint64()
	if uint64(prft.NTPTimestamp) != want {
		t.Errorf("%s segment %d: prft NTP %#x (%s), want availabilityStartTime + tfdt %d = %#x",
			spec.ID, seg, uint64(prft.NTPTimestamp), prft.NTPTimestamp, tfdt, want)
	}
	if prft.NTPTimestamp.Fraction() == 0 {
		t.Errorf("%s segment %d: the NTP fraction is zero, so this case cannot tell a dropped sub-second part", spec.ID, seg)
	}
}

// panickingClock fails any packager path that reads the time.
type panickingClock struct{}

func (panickingClock) Now() time.Time                { panic("packager: read Clock.Now") }
func (panickingClock) Since(time.Time) time.Duration { panic("packager: read Clock.Since") }

var _ timing.Clock = panickingClock{}
