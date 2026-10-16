package demux

import (
	"slices"
	"testing"
	"time"

	"github.com/Comcast/gots/v3/packet"

	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// TestASignalledDiscontinuityMarksTheUnitItOpens is DEMUX-10's other detector
// (#980 row 5): the adaptation field's discontinuity_indicator, which an encoder
// sets when its PCR and timestamps restart, raises MediaUnit.Discontinuity on the
// access unit the flagged packet opens.
//
// continuity_test.go proves the detectors the demuxer infers — a counter break,
// a silence on the wire. The signalled one had no test: forcing the read to
// false left every demux, ingest, timing, channel and live test green, and the
// timing stage reads the flag to rebind a torn source (stage.go's `torn`).
//
// One packet of the committed capture is changed and nothing else, so the
// counter and the arrivals stay unbroken: the flag is the only evidence there is.
// The packet is a video PES start with an adaptation field already present, so
// setting the bit moves no byte of the payload.
func TestASignalledDiscontinuityMarksTheUnitItOpens(t *testing.T) {
	packets := readCaptureAt(t, capturePath)

	flagged := -1
	for i := 2000; i < len(packets); i++ {
		var parsed packet.Packet
		copy(parsed[:], packets[i])
		if packet.Pid(&parsed) == captureVideoPID && packet.PayloadUnitStartIndicator(&parsed) &&
			packet.ContainsAdaptationField(&parsed) && parsed[4] > 0 {
			flagged = i
			break
		}
	}
	if flagged < 0 {
		t.Fatalf("the capture has no PID %d PES start with an adaptation field past packet 2000",
			captureVideoPID)
	}
	mutated := slices.Clone(packets[flagged])
	mutated[5] |= 0x80 // discontinuity_indicator, the first bit of the adaptation field's flags
	packets[flagged] = mutated

	session := newCaptureSession(t)
	var units []api.MediaUnit
	boundary := 0
	for i, pkt := range packets {
		if err := session.Feed(pkt, arrivalAt(i), &units); err != nil {
			t.Fatalf("feeding packet %d of %d: %v", i, len(packets), err)
		}
		if i == flagged {
			// The flagged start closes the frame before it; what it opens is the
			// next video unit out.
			boundary = len(units)
		}
	}
	if err := session.Flush(&units); err != nil {
		t.Fatalf("flushing: %v", err)
	}

	marked := -1
	for i, unit := range units {
		if !unit.Discontinuity {
			continue
		}
		if marked >= 0 {
			t.Errorf("access unit %d on %s is marked discontinuous too; one flagged packet marks "+
				"one unit", i, unit.TrackID)
			continue
		}
		marked = i
	}

	opened := -1
	for i := boundary; i < len(units); i++ {
		if units[i].TrackID == videoTrack {
			opened = i
			break
		}
	}
	if opened < 0 {
		t.Fatal("no video access unit followed the flagged packet, so nothing here was tested")
	}
	if marked != opened {
		t.Errorf("the discontinuous unit is index %d, want %d: the first video unit after packet "+
			"%d, whose adaptation field signalled the discontinuity (-1 is none)",
			marked, opened, flagged)
	}
	// The encoder's word is carried apart from every break the demuxer detects
	// (#1062), on the same unit and on no other.
	for i, unit := range units {
		if unit.SignalledDiscontinuity != (i == opened) {
			t.Errorf("access unit %d on %s has SignalledDiscontinuity %t, want it on unit %d alone",
				i, unit.TrackID, unit.SignalledDiscontinuity, opened)
		}
	}
}

// TestADetectedBreakIsNotASignalledOne is #1062's other half: a continuity
// break and a silence on the wire both raise MediaUnit.Discontinuity, and
// neither raises SignalledDiscontinuity, which is the encoder's word alone and
// what the timing stage re-anchors a small step on. Read off loss, every lost
// datagram would re-anchor.
func TestADetectedBreakIsNotASignalledOne(t *testing.T) {
	packets := readCaptureAt(t, capturePath)
	dropped := -1
	for i := 2000; i < len(packets); i++ {
		if pid, payload, _ := inspect(packets[i]); pid == captureVideoPID && payload {
			dropped = i
			break
		}
	}
	if dropped < 0 {
		t.Fatalf("the capture has no PID %d payload past packet 2000", captureVideoPID)
	}

	for _, tc := range []struct {
		name string
		skip func(i int) bool
		at   func(i int) time.Time
	}{
		// One video payload packet lost: the counter steps by two.
		{"a continuity break", func(i int) bool { return i == dropped }, arrivalAt},
		// Nothing lost, and the input silent for longer than a healthy one can be
		// from that packet on.
		{"an arrival gap", func(int) bool { return false }, func(i int) time.Time {
			if i >= dropped {
				return arrivalAt(i).Add(2 * maxArrivalSilence)
			}
			return arrivalAt(i)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			session := newCaptureSession(t)
			var units []api.MediaUnit
			for i, pkt := range packets {
				if tc.skip(i) {
					continue
				}
				// The frame the break truncates may fail to parse; that is the
				// damage, and the flag outlives it to the next unit.
				_ = session.Feed(pkt, tc.at(i), &units)
			}
			_ = session.Flush(&units)

			detected := 0
			for i, unit := range units {
				if unit.Discontinuity {
					detected++
				}
				if unit.SignalledDiscontinuity {
					t.Errorf("access unit %d on %s carries SignalledDiscontinuity after %s, "+
						"which no encoder signalled", i, unit.TrackID, tc.name)
				}
			}
			if detected == 0 {
				t.Fatalf("%s marked no unit discontinuous, so nothing here was tested", tc.name)
			}
		})
	}
}
