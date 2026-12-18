package packager

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// Concern: the cut rule's nearest-slot placement (epic #1254): a keyframe that
// opens off its boundary still starts a segment at d*N, and in-flight audio is
// packaged in the position the judged jump gives it.

// cutRuleFeed is 20 s of 25 fps video, GOP 50 (d), and AAC audio on a 90 kHz
// clock. shift moves frame k's timestamps; frames in [lost[0], lost[1]) are
// never sent.
func cutRuleFeed(shift func(k int) int64, lost [2]int) []api.MediaUnit {
	const frames = 500
	var units []api.MediaUnit
	for k := range frames {
		if k >= lost[0] && k < lost[1] {
			continue
		}
		src := int64(k) * videoStep
		pts := src + shift(k)
		units = append(units, api.MediaUnit{TrackID: "v720", Payload: payload(0x21, 64), PTS: pts, DTS: pts,
			ArrivalTS:    packagerEpoch.Add(time.Duration(src) * time.Second / time.Duration(timing.MPEG2TSTimescale)),
			RandomAccess: k%50 == 0})
	}
	for src := int64(0); src < frames*videoStep; src += audioStep {
		units = append(units, api.MediaUnit{TrackID: "a-main", Payload: payload(0x01, 96), PTS: src, DTS: src,
			ArrivalTS:    packagerEpoch.Add(time.Duration(src) * time.Second / time.Duration(timing.MPEG2TSTimescale)),
			RandomAccess: true})
	}
	slices.SortStableFunc(units, func(a, b api.MediaUnit) int { return a.ArrivalTS.Compare(b.ArrivalTS) })
	return units
}

// TestAPositionAKeyframeOpensOffItsBoundaryStillStartsAtDN is the cut rule's
// packager half (epic #1254 decision 10; criteria 3, 6 and 12 of #1257),
// through the real stage. An IDR up to half a frame off its boundary, early or
// late, opens that boundary's position, and the packager moves the position by
// the IDR's offset: tfdt = d·N and the first picture at d·N (TIME-3). Placed
// as it was, a late IDR's position had tfdt = d·N + ε, and so had every one
// after a late step past half a frame, which now re-anchors. Every position's
// decode times run on from the one before's (the chain is unbroken) and sum to
// d. A hole on the lattice is a gap: the position it is in ends at the hole and
// the policy covers the rest (ADR-0008, no frame stretched over it), and the
// next position opens on its IDR at d·N.
func TestAPositionAKeyframeOpensOffItsBoundaryStillStartsAtDN(t *testing.T) {
	idrs := func(ticks int64) func(int) int64 {
		return func(k int) int64 {
			if k > 0 && k%50 == 0 {
				return ticks
			}
			return 0
		}
	}
	from := func(frame int, ticks int64) func(int) int64 {
		return func(k int) int64 {
			if k >= frame {
				return ticks
			}
			return 0
		}
	}
	for _, tc := range []struct {
		name  string
		shift func(int) int64
		lost  [2]int
		hole  bool // a position ends short, at a hole
	}{
		{"every IDR a tick early", idrs(-1), [2]int{}, false},
		{"every IDR half a frame early", idrs(-videoStep / 2), [2]int{}, false},
		{"every IDR 10 ms late", idrs(900), [2]int{}, false},
		{"every IDR half a frame late", idrs(videoStep / 2), [2]int{}, false},
		{"a late step of 20.01 ms", from(263, videoStep/2+1), [2]int{}, false},
		{"a hole of 26 frames", func(int) int64 { return 0 }, [2]int{160, 186}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := make(chan api.MediaUnit)
			out, err := timing.Stage(t.Context(), in, timing.StageOptions{
				Classification:    api.ClassificationPolicy{DriftTolerance: time.Second, Debounce: 8, JudgeFrames: 1},
				SegmentDuration:   2 * timing.VideoTimescale,
				ChunkDuration:     500 * time.Millisecond,
				AvailabilityStart: timing.Epoch(),
				Tracks: map[api.TrackID]timing.Track{
					"v720":   {Timescale: timing.VideoTimescale, Video: true},
					"a-main": {Timescale: timing.AudioTimescale},
				},
				ReferenceVideo: "v720", ReferenceAudio: "a-main",
			})
			if err != nil {
				t.Fatalf("Stage: %v", err)
			}
			go func() {
				defer close(in)
				for _, unit := range cutRuleFeed(tc.shift, tc.lost) {
					in <- unit
				}
			}()
			written := newRecordingWriter()
			media, err := New(Options{
				Writer:    written,
				Tracks:    []TrackSpec{videoSpec(), audioSpec()},
				Clock:     frozenClock{at: packagerEpoch},
				Missing:   written,
				Concealed: written,
			})
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			for placed := range out {
				if err := media.Push(placed); err != nil {
					t.Fatalf("Push: %v", err)
				}
			}
			if err := media.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}

			const d = 2 * timing.VideoTimescale
			segments := written.completed("v720")
			if len(segments) < 8 {
				t.Fatalf("%d video positions completed, want the feed's 9", len(segments))
			}
			short := 0
			for i, seg := range segments {
				if i > 0 && seg != segments[i-1]+1 {
					t.Errorf("position %d follows %d: a position is missing", seg, segments[i-1])
				}
				data, _ := written.segment("v720", seg)
				var tfdt, decode, sum int64
				for f, fragment := range mustParseSegment(t, data).Segments[0].Fragments {
					if f == 0 {
						tfdt = int64(fragment.Moof.Traf.Tfdt.BaseMediaDecodeTime())
						decode = tfdt
						first := fragment.Moof.Traf.Trun.Samples[0]
						if pts := tfdt + int64(first.CompositionTimeOffset); pts != seg*d {
							t.Errorf("position %d's first picture is at %d, want d·N = %d", seg, pts, seg*d)
						}
					} else if got := int64(fragment.Moof.Traf.Tfdt.BaseMediaDecodeTime()); got != decode {
						t.Errorf("position %d: a fragment's tfdt is %d, want %d, where the one before ended", seg, got, decode)
					}
					for _, sample := range fragment.Moof.Traf.Trun.Samples {
						decode += int64(sample.Dur)
						sum += int64(sample.Dur)
					}
				}
				if tfdt != seg*d {
					t.Errorf("position %d's tfdt is %d, want d·N = %d", seg, tfdt, seg*d)
				}
				if sum != d {
					short++
				}
			}
			want := 0
			if tc.hole {
				want = 1
				if len(written.concealedOn("v720")) == 0 {
					t.Error("the position ended at the hole and the policy covered nothing")
				}
			}
			// The last position the feed reaches is closed by the stream's end,
			// not a next IDR, so it is the one other short position allowed.
			if short > want+1 {
				t.Errorf("%d positions sum to other than d, want at most %d", short, want+1)
			}
		})
	}
}

// TestAJudgedJumpsInFlightAudioIsPackagedInItsPosition is decision 26's
// packager half (epic #1254): a transport stream muxes its audio behind its
// video, so a judged jump on a video IDR finds the closed Interval's audio for
// the position before it still in flight. The stage carries that audio on the
// anchor the jump replaced, and the packager takes it into the position it was
// going to, still open on the audio track: no unit dropped, no position
// concealed. Discarded, it left that position 480 ms short here, padded.
//
// The late row is a looped capture's seam (decision 33): ffmpeg's loop steps
// video and audio 37.33 ms late, more than half a frame, and the next loop's
// first audio frame starts before its IDR. The new anchor maps that frame below
// its boundary and the replaced one inside the new Interval, where, carried, it
// overlapped the next frame and the packager dropped one a-main unit a seam.
// It is the new anchor's: no packager drop, and the closed Interval's audio
// before it is still carried.
func TestAJudgedJumpsInFlightAudioIsPackagedInItsPosition(t *testing.T) {
	const lag = 480 * time.Millisecond
	audioFrame := time.Duration(audioStep) * time.Second / time.Duration(timing.MPEG2TSTimescale)
	for _, tc := range []struct {
		step int64
		// audio: the step moves the audio too, from the frame that covers IDR 300.
		audio bool
	}{{-900, false}, {900, false}, {3360, true}} {
		name := fmt.Sprintf("video %+d ticks from IDR 300", tc.step)
		if tc.audio {
			name = fmt.Sprintf("video and audio %+d ticks from IDR 300, a looped capture's seam", tc.step)
		}
		t.Run(name, func(t *testing.T) {
			units := cutRuleFeed(func(k int) int64 {
				if k >= 300 {
					return tc.step
				}
				return 0
			}, [2]int{})
			for i := range units {
				if units[i].TrackID != "a-main" {
					continue
				}
				units[i].ArrivalTS = units[i].ArrivalTS.Add(lag)
				if tc.audio && units[i].PTS+audioStep > 300*videoStep {
					units[i].PTS += tc.step
					units[i].DTS += tc.step
				}
			}
			slices.SortStableFunc(units, func(a, b api.MediaUnit) int { return a.ArrivalTS.Compare(b.ArrivalTS) })
			in := make(chan api.MediaUnit)
			out, err := timing.Stage(t.Context(), in, timing.StageOptions{
				Classification:    api.ClassificationPolicy{DriftTolerance: time.Second, Debounce: 8, JudgeFrames: 1},
				SegmentDuration:   2 * timing.VideoTimescale,
				ChunkDuration:     500 * time.Millisecond,
				AvailabilityStart: timing.Epoch(),
				Tracks: map[api.TrackID]timing.Track{
					"v720":   {Timescale: timing.VideoTimescale, Video: true},
					"a-main": {Timescale: timing.AudioTimescale},
				},
				ReferenceVideo: "v720", ReferenceAudio: "a-main",
			})
			if err != nil {
				t.Fatalf("Stage: %v", err)
			}
			go func() {
				defer close(in)
				for _, unit := range units {
					in <- unit
				}
			}()
			written, report := newRecordingWriter(), &recordingReporter{}
			media, err := New(Options{
				Writer:    written,
				Tracks:    []TrackSpec{videoSpec(), audioSpec()},
				Clock:     frozenClock{at: packagerEpoch},
				Missing:   written,
				Concealed: written,
				Report:    report,
			})
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			boundaries, opened := 0, map[timing.Anchor]bool{}
			var last int64
			for placed := range out {
				// One per anchor: every track's first unit on it carries one.
				if placed.Boundary && !opened[placed.Anchor] {
					opened[placed.Anchor] = true
					boundaries++
				}
				if placed.Unit.TrackID == "a-main" {
					last = placed.Segment
				}
				if err := media.Push(placed); err != nil {
					t.Fatalf("Push: %v", err)
				}
			}
			if err := media.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}

			if boundaries != 1 {
				t.Fatalf("%d Intervals opened, want the jump's one", boundaries)
			}
			if got := report.droppedTracks["a-main"]; got != 0 {
				t.Errorf("the packager dropped %d a-main units, want 0", got)
			}
			// The last position the feed reaches is closed by the stream's end. At
			// the seam, the frame that straddles the boundary on the new map is
			// below it, and the stage discards it: the closed position may be
			// short by that one frame.
			for _, row := range written.concealedOn("a-main") {
				straddler := tc.audio && row.Shortfall <= audioFrame
				if row.Position != last && !straddler {
					t.Errorf("a-main position %d concealed %v short", row.Position, row.Shortfall)
				}
			}
		})
	}
}
