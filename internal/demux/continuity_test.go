package demux

import (
	"fmt"
	"testing"
	"time"

	"github.com/Comcast/gots/v3/packet"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// The two halves of DEMUX-10's detector, measured on the committed capture: a
// cut the continuity counter cannot see, and a healthy stream at three pacings
// that must not be mistaken for one.
//
// The capture rather than a crafted stream, because the defect is about how much
// of a real feed a cut takes: the counter is four bits wide, and what decides
// whether a loss is visible in it is how many payload packets on the PID went
// missing. A fixture of a dozen hand-built packets can state that arithmetic but
// cannot be a cut, and it was the absence of a test that lost a *real* number of
// them that let a four-bit counter look sufficient (dev-252).

// The capture's own pacing, as the arrival stamps here model it: seven 188-byte
// packets to a datagram — the 1316-byte payload every MPEG-TS-over-UDP sender in
// this tree uses — and one millisecond a packet, which is what the fixture's
// 6002 packets across its six seconds of PCR come to.
const (
	packetsPerDatagram = 7
	capturePacketRate  = time.Millisecond

	// captureVideoPID is the fixture's video elementary stream. It carries 4551
	// of the capture's 4663 payload packets, which is the density that makes a
	// video PID the one a cut hides in.
	captureVideoPID = 256
)

// TestACutLosingAWholeMultipleOfSixteenPayloadPacketsIsStillTorn is dev-252 as a
// unit-level statement.
//
// The continuity counter advances modulo sixteen, so a cut that takes an exact
// multiple of sixteen payload packets off a PID leaves the packet after it
// carrying precisely the counter an unbroken stream would have carried. The test
// builds exactly that cut — the premise is asserted, not assumed — and requires
// the media after it to be marked torn anyway.
//
// It is a cut and not a drop of sixteen packets: the packets that vanish are a
// contiguous run of the capture, every PID in them, and the arrival stamps are a
// function of each packet's place in the *original* stream. So the gap in
// arrivals is exactly the cut's own duration, as it is on a relay that was
// unplugged, and the fixture cannot claim an outage while delivering one
// uninterrupted second.
//
// Video is the track asserted on. Measured over the hysteresis lane, the audio
// and PSI PIDs' cuts were detected every time and a video PID's one time in
// three, for the reason this fixture reproduces: the dense PID is the one whose
// loss lands on a multiple of sixteen.
func TestACutLosingAWholeMultipleOfSixteenPayloadPacketsIsStillTorn(t *testing.T) {
	packets := readCaptureAt(t, capturePath)

	// Two seconds of the capture, extended to the next whole multiple of sixteen
	// payload packets on the video PID.
	const cutFrom, cutPackets = 2000, 2000
	cutTo, lost := cutFrom, 0
	for cutTo < len(packets) && (cutTo-cutFrom < cutPackets || lost%16 != 0) {
		if pid, payload, _ := inspect(packets[cutTo]); pid == captureVideoPID && payload {
			lost++
		}
		cutTo++
	}
	if lost == 0 || lost%16 != 0 {
		t.Fatalf("the fixture's cut takes %d payload packets off PID %d, and the point of it is "+
			"that the number is a whole multiple of sixteen", lost, captureVideoPID)
	}

	before, known := lastCounter(packets[:cutFrom], captureVideoPID)
	after, arrived := firstCounter(packets[cutTo:], captureVideoPID)
	if !known || !arrived {
		t.Fatalf("the capture carries no PID %d payload on one side of the cut", captureVideoPID)
	}
	if want := (before + 1) & 0x0F; after != want {
		t.Fatalf("the cut leaves continuity counter %d after %d, and the counter would read %d as "+
			"a break: this fixture has to be invisible to it, or it proves nothing", after, before, want)
	}

	session := newCaptureSession(t)

	var units []api.MediaUnit
	boundary := 0
	for i, pkt := range packets {
		if i >= cutFrom && i < cutTo {
			continue
		}
		if i == cutTo {
			boundary = len(units)
		}
		// A frame straddling the cut is truncated, so its parse may fail. That
		// is the damage being detected, not a failure of the test: one bad
		// packet is one bad packet (ING-12), and the discontinuity outlives it
		// to be stamped on the next unit that completes.
		_ = session.Feed(pkt, arrivalAt(i), &units)
	}
	if err := session.Flush(&units); err != nil {
		t.Logf("flushing after the cut: %v", err)
	}

	// The cut has to be an outage rather than a hiccup, on both instruments: a
	// silence on the wire longer than a healthy input's, and a second of video
	// that never reaches a track. Neither is assumed from the packet count —
	// stated here, they are what a reader checks the arithmetic above against.
	if silence := arrivalAt(cutTo).Sub(arrivalAt(cutFrom - 1)); silence < time.Second {
		t.Fatalf("the cut is %s of silence on the wire; the fixture is meant to model an "+
			"outage, not a hiccup", silence)
	}
	if missing := widestVideoStep(units); missing < 90000 {
		t.Fatalf("the widest step in the video timeline is %d ticks of 90 kHz; the cut is "+
			"meant to have taken a second of media with it", missing)
	}

	followed, torn := 0, 0
	for _, unit := range units[boundary:] {
		if unit.TrackID != videoTrack {
			continue
		}
		followed++
		if unit.Discontinuity && torn == 0 {
			torn = followed
		}
	}
	if followed == 0 {
		t.Fatal("no video access unit was produced after the cut, so nothing here was tested")
	}
	if torn != 1 {
		which := "none of them is"
		if torn > 0 {
			which = fmt.Sprintf("the first that is, is number %d", torn)
		}
		t.Errorf("the first of %d video access units after a cut that took %d payload packets off "+
			"PID %d — a whole multiple of sixteen, so the four-bit continuity counter reads unbroken "+
			"across it — is not marked discontinuous: %s",
			followed, lost, captureVideoPID, which)
	}
}

// TestAnUninterruptedInputIsNeverTornHoweverFastItIsReplayed is the other
// direction, and it is the constraint that decides what evidence a gap detector
// is allowed to read.
//
// A capture replayed at socket speed arrives *faster* than real time — that is
// what the ingest's own pacing bound is written around (internal/timing's
// PaceToArrival note) and what the live suite's fixtures depend on. So the rule
// has to be an absolute silence and never a departure from the input's measured
// spacing: at socket speed every gap is microseconds, and a rule scaled to that
// would read one scheduling hiccup as a thousandfold excursion.
//
// The last case is the bound's own edge from below: an input pacing far slower
// than any real feed, but never silent for longer than the threshold, is slow
// and not torn.
func TestAnUninterruptedInputIsNeverTornHoweverFastItIsReplayed(t *testing.T) {
	packets := readCaptureAt(t, capturePath)

	for _, replay := range []struct {
		name     string
		perDgram time.Duration
	}{
		{"at the capture's own rate", packetsPerDatagram * capturePacketRate},
		{"at socket speed", time.Microsecond},
		{"with every packet at one instant", 0},
		{"slower than any real feed, inside the bound", MaxArrivalSilence - MaxArrivalSilence/10},
	} {
		t.Run(replay.name, func(t *testing.T) {
			session := newCaptureSession(t)
			base := time.Unix(0, 0).UTC()

			var units []api.MediaUnit
			for i, pkt := range packets {
				at := base.Add(time.Duration(i/packetsPerDatagram) * replay.perDgram)
				if err := session.Feed(pkt, at, &units); err != nil {
					t.Fatalf("feeding packet %d of %d: %v", i, len(packets), err)
				}
			}
			if err := session.Flush(&units); err != nil {
				t.Fatalf("flushing: %v", err)
			}

			if len(units) == 0 {
				t.Fatal("the capture produced no access units, so the zero below proves nothing")
			}
			for i, unit := range units {
				if unit.Discontinuity {
					t.Fatalf("access unit %d of %d, on %s, is marked discontinuous on a capture "+
						"nothing was taken out of", i, len(units), unit.TrackID)
				}
			}
		})
	}
}

func newCaptureSession(t *testing.T) *Session {
	t.Helper()

	session, err := New(Options{
		Input: "capture",
		Tracks: []TrackBinding{
			{ID: videoTrack, Kind: KindVideo},
			{ID: audioTrack, Kind: KindAudio},
		},
	})
	if err != nil {
		t.Fatalf("building the session: %v", err)
	}
	return session
}

// arrivalAt is when packet i of the capture reaches a receiver on a feed
// delivering at the capture's own rate. It is a function of the packet's place in
// the original stream rather than of how many packets were fed, which is what
// makes a cut made by skipping packets open a gap of exactly its own duration.
func arrivalAt(i int) time.Time {
	datagram := time.Duration(i/packetsPerDatagram*packetsPerDatagram) * capturePacketRate
	return time.Unix(0, 0).UTC().Add(datagram)
}

// inspect reads the three things these tests ask of a raw packet, through the
// same library the demuxer reads them with.
func inspect(pkt []byte) (pid int, payload bool, counter int) {
	var parsed packet.Packet
	copy(parsed[:], pkt)
	return packet.Pid(&parsed), packet.ContainsPayload(&parsed), int(packet.ContinuityCounter(&parsed))
}

func lastCounter(packets [][]byte, pid int) (int, bool) {
	for i := len(packets) - 1; i >= 0; i-- {
		if found, payload, counter := inspect(packets[i]); found == pid && payload {
			return counter, true
		}
	}
	return 0, false
}

func firstCounter(packets [][]byte, pid int) (int, bool) {
	for _, pkt := range packets {
		if found, payload, counter := inspect(pkt); found == pid && payload {
			return counter, true
		}
	}
	return 0, false
}

// widestVideoStep is the largest step between two consecutive video access units,
// in the source's own 90 kHz ticks — how much media the stream is missing at its
// worst. Measured over the whole run rather than across a recorded boundary,
// because which unit a truncated frame lands on is exactly what the detector
// under test changes.
func widestVideoStep(units []api.MediaUnit) int64 {
	widest, previous := int64(0), int64(-1)
	for _, unit := range units {
		if unit.TrackID != videoTrack {
			continue
		}
		if step := unit.PTS - previous; previous >= 0 && step > widest {
			widest = step
		}
		previous = unit.PTS
	}
	return widest
}
