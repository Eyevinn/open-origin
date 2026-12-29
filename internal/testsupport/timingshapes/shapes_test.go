package timingshapes

import (
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// TestUnitsSendAReorderedGOPInDecodeOrder holds Reorder (dev-1625): at two
// B-frames, each closed GOP of six frames goes I P B B and a tail of two in
// presentation order; the d-th unit sent keeps the unreordered d-th's decode
// time and arrival and presents its frame two frames later, and the audio is
// sent as unreordered.
func TestUnitsSendAReorderedGOPInDecodeOrder(t *testing.T) {
	plain := Feed{Source: MPEGTS, Rate: api.Rational{Num: 25, Den: 1}, Declared: true, GOP: 6,
		Segment: 240 * time.Millisecond, Frames: 12, Legs: []Leg{{ID: V720}}, Audio: true, StepAt: -1}
	reordered := plain
	reordered.Reorder = 2
	frame := int64(plain.FrameTicks())
	split := func(f Feed) (video, audio []Unit) {
		for _, u := range f.Units() {
			if u.TrackID == Audio {
				audio = append(audio, u)
			} else {
				video = append(video, u)
			}
		}
		return video, audio
	}
	pv, pa := split(plain)
	rv, ra := split(reordered)
	if !reflect.DeepEqual(pa, ra) {
		t.Errorf("the audio moved under Reorder")
	}
	var order []int
	for d, u := range rv {
		order = append(order, u.Frame)
		if u.DTS != pv[d].DTS || !u.ArrivalTS.Equal(pv[d].ArrivalTS) || u.RandomAccess != pv[d].RandomAccess {
			t.Errorf("unit %d sent: DTS %d, arrival %v, sync %v, want the unreordered %d, %v, %v",
				d, u.DTS, u.ArrivalTS, u.RandomAccess, pv[d].DTS, pv[d].ArrivalTS, pv[d].RandomAccess)
		}
		if want := pv[u.Frame].PTS + 2*frame; u.PTS != want {
			t.Errorf("frame %d presents at %d, want %d, two frames past its unreordered PTS", u.Frame, u.PTS, want)
		}
	}
	if want := []int{0, 3, 1, 2, 4, 5, 6, 9, 7, 8, 10, 11}; !slices.Equal(order, want) {
		t.Errorf("frames sent in the order %v, want %v", order, want)
	}
}

// TestAReorderedFeedIsOutsideByEitherStamp holds Outside under Reorder
// (dev-1625): a 1 kHz clock cuts a reordered frame's PTS and DTS apart, so an IDR
// jittered exactly half a frame early has its DTS past half a frame, which
// the stage reads as a step; and the video presenting its Reorder frames past
// its arrival takes them off the audio's lead.
func TestAReorderedFeedIsOutsideByEitherStamp(t *testing.T) {
	jittered := Feed{Source: MPEGTS, Rate: api.Rational{Num: 30, Den: 1}, Declared: true, GOP: 60, Segment: 2 * time.Second,
		Frames: 600, Legs: []Leg{{ID: V720, Jitter: map[int]int64{240: -1500}}}, StepAt: -1, Clock: 90, Round: true, Reorder: 2}
	if jittered.Outside() == "" {
		t.Error("a reordered IDR whose DTS is cut past half a frame early is inside the contract")
	}
	late := Feed{Source: MPEGTS, Rate: api.Rational{Num: 30, Den: 1}, Declared: true, GOP: 30, Segment: time.Second,
		Frames: 300, Legs: []Leg{{ID: V720}}, StepAt: -1, Audio: true, AudioLead: -495 * time.Millisecond, Reorder: 2}
	if late.Outside() == "" {
		t.Error("audio 495 ms behind a video presenting two frames past its arrival, at d 1s, is inside the contract")
	}
	for _, f := range []Feed{jittered, late} {
		f.Reorder = 0
		if f.Clock = 0; f.Outside() != "" {
			t.Errorf("unreordered, %s is outside: %s", f, f.Outside())
		}
	}
}
