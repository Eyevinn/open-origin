package channel

import (
	"bytes"
	"encoding/binary"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/demux/psi"
	"github.com/Eyevinn/open-origin/internal/store"
	"github.com/Eyevinn/open-origin/internal/timeline"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// spliceAt is a splice_insert out of the network whose splice time is pts.
func spliceAt(pts int64) []byte {
	section := []byte{
		0xFC, 0x30, 0x20, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0xFF, 0xF0, 0x0F,
		0x05, 0x00, 0x00, 0x12, 0x34, 0x7F, 0xCF, 0xFE | byte(pts>>32&1), 0, 0, 0, 0, 0x00, 0x01, 0x00, 0x00, 0x00, 0x00,
	}
	binary.BigEndian.PutUint32(section[21:], uint32(pts))
	return binary.BigEndian.AppendUint32(section, psi.CRC32(section))
}

// cueRun drains the fixture with cues[i] riding on its i-th video unit.
func cueRun(t *testing.T, segments *store.Memory, events *timeline.InProcess, base time.Time,
	units []fixtureUnit, cues map[int][]byte, log *slog.Logger) trunkRun {
	t.Helper()
	options := sinkOptions(segments, events, base)
	options.Logger = log
	sink := NewSink(options)

	media := make(chan api.MediaUnit, len(units))
	video := 0
	for _, unit := range units {
		u := unit.mediaUnit(base)
		if u.TrackID == "v720" {
			if cue, carries := cues[video]; carries {
				u.Cues = [][]byte{cue}
			}
			video++
		}
		media <- u
	}
	close(media)
	if err := sink.Drain(t.Context(), media, nil); err != nil {
		t.Fatalf("Drain: %v", err)
	}
	return trunkRun{sink: sink, segments: segments, events: events}
}

func cuesOf(t *testing.T, events *timeline.InProcess) []api.SpliceCue {
	t.Helper()
	var cues []api.SpliceCue
	for _, event := range publishedBy(t, events, "ch-a") {
		if cue, ok := event.(api.SpliceCue); ok {
			cues = append(cues, cue)
		}
	}
	return cues
}

// videoOf is the fixture's video units and the index of the last IDR among them.
func videoOf(units []fixtureUnit) (video []fixtureUnit, idr int) {
	for _, unit := range units {
		if unit.track != "v720" {
			continue
		}
		if unit.randomAccess {
			idr = len(video)
		}
		video = append(video, unit)
	}
	return video, idr
}

// TestACueSplicesAtThePictureItNames is AD-2's mapping: the splice time of a cue
// that names an IDR's PTS is that IDR's instant on the grid, wherever between the
// two the cue arrived and with the 33-bit clock wrapping between them.
func TestACueSplicesAtThePictureItNames(t *testing.T) {
	const wrap = 1 << 33
	_, idr := videoOf(readFixture(t))
	for name, c := range map[string]struct {
		on    int
		start int64
	}{
		"on the first unit": {0, 0},
		"one unit ahead":    {idr - 1, 0},
		"with the picture":  {idr, 0},
		"across the wrap":   {0, wrap - timing.MPEG2TSTimescale},
		"after the wrap":    {idr - 1, wrap - timing.MPEG2TSTimescale},
	} {
		t.Run(name, func(t *testing.T) {
			units := readFixture(t)
			for i := range units {
				units[i].pts = (units[i].pts + c.start) % wrap
				units[i].dts = (units[i].dts + c.start) % wrap
			}
			video, _ := videoOf(units)
			segments, events := store.NewMemory(store.Options{}), timeline.New()
			t.Cleanup(func() { _ = events.Close() })
			section := spliceAt(video[idr].pts)
			run := cueRun(t, segments, events, sinkEpoch, units, map[int][]byte{c.on: section}, nil)

			cues := cuesOf(t, events)
			if len(cues) != 1 {
				t.Fatalf("the log holds %d cues, want 1", len(cues))
			}
			grid := run.grid(t).Config()
			picture := timing.InstantOfSegment(grid, timing.SegmentAt(grid, sinkEpoch)+int64(idr/50))
			if !cues[0].Splice.Equal(picture) {
				t.Errorf("the cue splices at %s, want its IDR's instant %s",
					cues[0].Splice.Format(time.RFC3339Nano), picture.Format(time.RFC3339Nano))
			}
			if !bytes.Equal(cues[0].Section, section) {
				t.Errorf("the log holds section %x, want it as sent", cues[0].Section)
			}
			if want := sinkEpoch.Add(video[c.on].arrivalOffset); !cues[0].Announced.Equal(want) {
				t.Errorf("the cue is announced at %s, want its unit's arrival %s", cues[0].Announced, want)
			}
		})
	}
}

// TestACueOnADroppedPictureIsNotLost: a feed joined inside a GOP has its pictures
// up to the next IDR dropped, and a cue that came with one is as good as any.
func TestACueOnADroppedPictureIsNotLost(t *testing.T) {
	units := readFixture(t)
	video, idr := videoOf(units)
	first := slices.IndexFunc(units, func(u fixtureUnit) bool { return u.track == "v720" })
	units[first].randomAccess = false
	segments, events := store.NewMemory(store.Options{}), timeline.New()
	t.Cleanup(func() { _ = events.Close() })

	run := cueRun(t, segments, events, sinkEpoch, units, map[int][]byte{1: spliceAt(video[idr].pts)}, nil)
	cues := cuesOf(t, events)
	if len(cues) != 1 {
		t.Fatalf("the log holds %d cues, want the one that came with a dropped picture", len(cues))
	}
	grid := run.grid(t).Config()
	if at := timing.SegmentAt(grid, cues[0].Splice); !cues[0].Splice.Equal(timing.InstantOfSegment(grid, at)) {
		t.Errorf("the cue splices at %s, which is not its IDR's instant", cues[0].Splice.Format(time.RFC3339Nano))
	}
}

// TestARepeatedCueIsOneRow holds inside a run and across a restart, where the
// second sink has only the log to know it by.
func TestARepeatedCueIsOneRow(t *testing.T) {
	units := readFixture(t)
	video, idr := videoOf(units)
	section := spliceAt(video[idr].pts)
	segments, events := store.NewMemory(store.Options{}), timeline.New()
	t.Cleanup(func() { _ = events.Close() })

	cueRun(t, segments, events, sinkEpoch, units, map[int][]byte{1: section, 3: section, 5: section}, nil)
	if got := len(cuesOf(t, events)); got != 1 {
		t.Fatalf("a cue sent three times is %d rows, want 1", got)
	}
	cueRun(t, segments, events, sinkEpoch, units, map[int][]byte{1: section}, nil)
	if got := len(cuesOf(t, events)); got != 1 {
		t.Errorf("the same cue after a restart makes %d rows, want 1", got)
	}
}

func TestAnUnreadableCueIsSaidOnceAndChangesNothing(t *testing.T) {
	encrypted := spliceAt(0)
	encrypted[4] |= 0x80
	var said bytes.Buffer
	segments, events := store.NewMemory(store.Options{}), timeline.New()
	t.Cleanup(func() { _ = events.Close() })

	cueRun(t, segments, events, sinkEpoch, readFixture(t), map[int][]byte{1: encrypted, 2: {0xFC}, 3: encrypted},
		slog.New(slog.NewTextHandler(&said, nil)))
	if got := cuesOf(t, events); len(got) != 0 {
		t.Errorf("the log holds %d cues, want none", len(got))
	}
	if got := strings.Count(said.String(), "cannot be read"); got != 1 {
		t.Errorf("the log says so %d times, want once:\n%s", got, said.String())
	}
}
