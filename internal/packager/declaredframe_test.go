package packager

import (
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// A sample whose duration nothing measured — a track's first, with no unit after
// it to step to — lasts one frame as the track declares it: audio's codec frame,
// video's frame at the grid's rate. It lasted one tick (dev-2678), and the trun and
// GEN-8's segEnd both said so.

// declaredFrames is one frame of each fixture track in its own timescale: a
// 1024-sample AAC frame at 48 kHz, and a 25 fps frame at 240000.
var declaredFrames = map[api.TrackID]uint32{"v720": 9600, "a-main": 1024}

// TestALoneFirstSampleLastsItsDeclaredFrame is the deadline backstop's road and a
// Configuration's end, each closing a position that holds one sample per track.
func TestALoneFirstSampleLastsItsDeclaredFrame(t *testing.T) {
	roads := []struct {
		name  string
		close func(*testing.T, *Packager, *steppingClock)
	}{
		{"backstop", func(t *testing.T, media *Packager, clock *steppingClock) {
			grace := time.Duration(timing.DeadlineGraceSegments) * 2 * time.Second
			clock.at = timing.InstantOfSegment(fixtureGrid(t).Config(), firstSegment+1).Add(grace + time.Second)
			if err := media.CheckDeadlines(clock.at); err != nil {
				t.Fatalf("CheckDeadlines: %v", err)
			}
		}},
		{"configuration_end", func(t *testing.T, media *Packager, _ *steppingClock) {
			if err := media.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}
		}},
	}
	for _, road := range roads {
		t.Run(road.name, func(t *testing.T) {
			written := newRecordingWriter()
			clock := &steppingClock{at: packagerEpoch}
			media, err := New(Options{
				Writer: written,
				Tracks: []TrackSpec{videoSpec(), audioSpec()},
				Clock:  clock,
			})
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			pushed := map[api.TrackID]bool{}
			for _, unit := range fixtureUnits() {
				if pushed[unit.Unit.TrackID] {
					continue
				}
				if unit.Segment != firstSegment {
					t.Fatalf("%s's first unit is in position %d, want %d", unit.Unit.TrackID, unit.Segment, firstSegment)
				}
				pushed[unit.Unit.TrackID] = true
				if err := media.Push(unit); err != nil {
					t.Fatalf("Push: %v", err)
				}
			}
			road.close(t, media, clock)

			for track, frame := range declaredFrames {
				body, complete := written.segment(track, firstSegment)
				if !complete {
					t.Fatalf("%s's position %d was not completed", track, firstSegment)
				}
				samples := allSamples(t, body)
				if len(samples) != 1 {
					t.Fatalf("%s's position holds %d samples, want its one", track, len(samples))
				}
				if got := samples[0].Dur; got != frame {
					t.Errorf("%s's lone sample lasts %d ticks, want one declared frame of %d", track, got, frame)
				}
			}
		})
	}
}

// oneUnitConcealer answers a video position with a single concealing frame, the
// shortest run a lost head can lay.
type oneUnitConcealer struct{}

func (oneUnitConcealer) Conceal(request Concealment) ([]api.MediaUnit, error) {
	if request.Track != "v720" {
		return nil, nil
	}
	return []api.MediaUnit{{TrackID: request.Track, Payload: payload(0x41, 64), PTS: request.From, DTS: request.From}}, nil
}

// TestALostHeadsOneUnitRunBeforeAnyCadenceStepsByTheDeclaredFrame: the first
// position video reaches lost its head, so no step was ever measured, and a run
// of one unit has no later or earlier unit to step by.
func TestALostHeadsOneUnitRunBeforeAnyCadenceStepsByTheDeclaredFrame(t *testing.T) {
	written := newRecordingWriter()
	media, err := New(Options{
		Writer:    written,
		Tracks:    []TrackSpec{videoSpec(), audioSpec()},
		Clock:     frozenClock{at: packagerEpoch},
		Missing:   written,
		Concealed: written,
		GOPPolicy: PolicySplice,
		Conceal:   oneUnitConcealer{},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	placed, seg := firstLostHead(t)
	for _, unit := range placed {
		if err := media.Push(unit); err != nil {
			t.Fatalf("Push: %v", err)
		}
	}
	if err := media.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	body, complete := written.segment("v720", seg)
	if !complete {
		t.Fatalf("video's lost-head position %d was not completed", seg)
	}
	samples := allSamples(t, body)
	if len(samples) != 1 {
		t.Fatalf("the lost head's run is %d samples, want the concealer's one", len(samples))
	}
	if got, want := samples[0].Dur, declaredFrames["v720"]; got != want {
		t.Errorf("the run's one frame lasts %d ticks, want one declared frame of %d", got, want)
	}
}

// TestTheDolbyPairDeclaresItsFrameInAudioBlocks: an AC-3 syncframe is six blocks
// of 256 samples, and an E-AC-3 one the count its numblkscod names.
func TestTheDolbyPairDeclaresItsFrameInAudioBlocks(t *testing.T) {
	syncframe := func(numblkscod byte) []byte { return []byte{0x0b, 0x77, 0x00, 0x00, numblkscod << 4} }
	cases := []struct {
		name    string
		spec    TrackSpec
		payload []byte
		want    int64
	}{
		{"ac3", ac3Spec(t), nil, 1536},
		{"eac3_one_block", eac3Spec(t), syncframe(0), 256},
		{"eac3_two_blocks", eac3Spec(t), syncframe(1), 512},
		{"eac3_three_blocks", eac3Spec(t), syncframe(2), 768},
		{"eac3_six_blocks", eac3Spec(t), syncframe(3), 1536},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := &fragmenter{spec: tc.spec}
			if got := f.declaredFrame(tc.payload); got != tc.want {
				t.Errorf("one frame is declared as %d ticks, want %d", got, tc.want)
			}
		})
	}
}
