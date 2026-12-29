package demux

import (
	"slices"
	"testing"
	"time"

	"github.com/Comcast/gots/v3/packet"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// captureAudioPID is the fixture's audio elementary stream. The capture's PCR
// rides on its video PID, captureVideoPID, as an ffmpeg mux puts it.
const captureAudioPID = 257

// TestThePCRPIDsIndicatorMarksTheNextUnitOfEveryDeclaredTrack is DEMUX-10's
// signalled detector (dev-980, dev-1124): the discontinuity_indicator on the PCR PID,
// where ISO/IEC 13818-1 §2.4.3.5 gives it its time-base meaning, is latched
// from whichever of that PID's packets carries it and raises
// MediaUnit.Discontinuity and SignalledDiscontinuity on the next unit every
// declared track opens. A time base is the program's, not one PID's, so the
// audio's next unit is on the new timeline as surely as the video's.
//
// Before dev-1124 the indicator reached a unit only on a PES-start packet of a
// declared track: the assembler read it there alone and observePCR only logged
// it. In this capture 296 of the 304 PCR-bearing packets open no PES, 112 of
// them adaptation-only, so an encoder flagging its PCR packet re-anchored
// nothing (dev-1062) and fell back to the handling before it.
//
// One packet of the committed capture is changed and nothing else, so the
// counter and the arrivals stay unbroken: the flag is the only evidence there is.
// Each flagged packet already has an adaptation field with a flags byte, so
// setting the bit moves no byte of the payload.
func TestThePCRPIDsIndicatorMarksTheNextUnitOfEveryDeclaredTrack(t *testing.T) {
	packets := readCaptureAt(t, capturePath)
	for _, tc := range []struct {
		name  string
		which func(pkt *packet.Packet) bool
	}{
		{"a PES start", func(pkt *packet.Packet) bool {
			return packet.PayloadUnitStartIndicator(pkt)
		}},
		{"a PCR-bearing continuation packet", func(pkt *packet.Packet) bool {
			return !packet.PayloadUnitStartIndicator(pkt) && packet.ContainsPayload(pkt) && pkt[5]&0x10 != 0
		}},
		{"an adaptation-only PCR packet", func(pkt *packet.Packet) bool {
			return !packet.ContainsPayload(pkt) && pkt[5]&0x10 != 0
		}},
		{"a continuation packet with no PCR", func(pkt *packet.Packet) bool {
			return !packet.PayloadUnitStartIndicator(pkt) && packet.ContainsPayload(pkt) && pkt[5]&0x10 == 0
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			at := flagCapturePacket(t, packets, captureVideoPID, tc.which)

			units, opened := feedPastAFlag(t, at.packets, at.index, nil)

			for i, unit := range units {
				want := opened[unit.TrackID] == i
				if unit.SignalledDiscontinuity != want || unit.Discontinuity != want {
					t.Errorf("access unit %d on %s has Discontinuity %t and SignalledDiscontinuity %t, want %t: "+
						"the flag on packet %d marks the first unit each track opens after it (%v) and no other",
						i, unit.TrackID, unit.Discontinuity, unit.SignalledDiscontinuity, want, at.index, opened)
				}
			}
		})
	}
}

// TestAnIndicatorOffThePCRPIDIsNotASignal is dev-1124's other half. On any PID
// but the PCR's, ISO/IEC 13818-1 gives the discontinuity_indicator one meaning:
// this packet's continuity counter may jump. So it marks no unit: it is neither
// the encoder's word that the time base broke (SignalledDiscontinuity) nor a
// break the demuxer detected (Discontinuity), and the counter jump it vouches
// for is not one either.
//
// Before dev-1124 a flag on the audio PES start raised both flags on the audio
// unit it opened. That cost nothing at the stage, since a signalled step
// re-anchors only through a video track (canBreakAnchor), but it put the
// encoder's time-base word on a PID the standard does not give it to. The
// issue's settle-first case is the second row: audio lost and the counter jump
// flagged on the next packet. It loses the three audio packets before the
// flagged start, not whole PES packets: each of this capture's is sixteen
// packets long, so losing whole ones never moves the counter (dev-252).
func TestAnIndicatorOffThePCRPIDIsNotASignal(t *testing.T) {
	packets := readCaptureAt(t, capturePath)
	at := flagCapturePacket(t, packets, captureAudioPID, func(pkt *packet.Packet) bool {
		return packet.PayloadUnitStartIndicator(pkt)
	})

	// The three audio packets before the flagged one, and the counter before them.
	var before []int
	last := -1
	for i := at.index - 1; i >= 0 && last < 0; i-- {
		if pid, _, counter := inspect(at.packets[i]); pid == captureAudioPID {
			if len(before) == 3 {
				last = counter
			} else {
				before = append(before, i)
			}
		}
	}
	// The loss is a counter jump, asserted rather than assumed.
	if _, _, next := inspect(at.packets[at.index]); last < 0 || next == (last+1)&0x0F {
		t.Fatalf("losing packets %v leaves the audio counter unbroken, so nothing here is tested", before)
	}
	lost := func(i int) bool { return slices.Contains(before, i) }

	for _, tc := range []struct {
		name string
		skip func(i int) bool
	}{
		{"nothing lost", func(int) bool { return false }},
		{"the three audio packets before it lost", lost},
	} {
		t.Run(tc.name, func(t *testing.T) {
			units, _ := feedPastAFlag(t, at.packets, at.index, tc.skip)
			for i, unit := range units {
				if unit.Discontinuity || unit.SignalledDiscontinuity {
					t.Errorf("access unit %d on %s has Discontinuity %t and SignalledDiscontinuity %t; "+
						"an indicator on PID %d, not the PCR PID, marks no unit",
						i, unit.TrackID, unit.Discontinuity, unit.SignalledDiscontinuity, captureAudioPID)
				}
			}
		})
	}
}

// flaggedCapture is the capture with one packet's discontinuity_indicator set.
type flaggedCapture struct {
	packets [][]byte
	index   int
}

// flagCapturePacket sets the discontinuity_indicator on the first packet past
// packet 2000 on pid that has an adaptation field with a flags byte and that
// which accepts, in a copy of packets.
func flagCapturePacket(t *testing.T, packets [][]byte, pid int, which func(*packet.Packet) bool) flaggedCapture {
	t.Helper()
	for i := 2000; i < len(packets); i++ {
		var parsed packet.Packet
		copy(parsed[:], packets[i])
		if packet.Pid(&parsed) != pid || !packet.ContainsAdaptationField(&parsed) || parsed[4] == 0 ||
			!which(&parsed) {
			continue
		}
		flagged := slices.Clone(packets)
		flagged[i] = slices.Clone(packets[i])
		flagged[i][5] |= 0x80 // discontinuity_indicator, the first bit of the adaptation field's flags
		return flaggedCapture{packets: flagged, index: i}
	}
	t.Fatalf("the capture has no such packet on PID %d past packet 2000", pid)
	return flaggedCapture{}
}

// feedPastAFlag feeds the capture, less the packets skip names, and returns
// every unit out with, for each declared track, the index of the first unit
// opened by its first PES start at or after packet from. A PES packet is closed
// by the next one's start, so that unit comes out when the PID's following
// start is fed.
func feedPastAFlag(t *testing.T, packets [][]byte, from int, skip func(int) bool) ([]api.MediaUnit, map[api.TrackID]int) {
	t.Helper()
	if skip == nil {
		skip = func(int) bool { return false }
	}
	tracks := map[int]api.TrackID{captureVideoPID: videoTrack, captureAudioPID: audioTrack}
	closes := map[int]int{}
	for pid := range tracks {
		opens := -1
		for i := from; i < len(packets); i++ {
			var parsed packet.Packet
			copy(parsed[:], packets[i])
			if skip(i) || packet.Pid(&parsed) != pid || !packet.PayloadUnitStartIndicator(&parsed) {
				continue
			}
			if opens >= 0 {
				closes[i] = pid
				break
			}
			opens = i
		}
	}

	session := newCaptureSession(t)
	var units []api.MediaUnit
	opened := map[api.TrackID]int{}
	for i, pkt := range packets {
		if skip(i) {
			continue
		}
		before := len(units)
		// A frame a loss truncates may fail to parse; that is the damage.
		_ = session.Feed(pkt, arrivalAt(i), &units)
		if pid, closing := closes[i]; closing && len(units) > before {
			opened[tracks[pid]] = before
		}
	}
	if err := session.Flush(&units); err != nil {
		t.Fatalf("flushing: %v", err)
	}
	if len(opened) != len(tracks) {
		t.Fatalf("found the unit opened after packet %d on %d of %d tracks (%v), so nothing here was tested",
			from, len(opened), len(tracks), opened)
	}
	return units, opened
}

// TestADetectedBreakIsNotASignalledOne is dev-1062's other half: a continuity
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
				return arrivalAt(i).Add(2 * MaxArrivalSilence)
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
