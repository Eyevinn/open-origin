package demux

import (
	"slices"
	"testing"
	"time"

	gots "github.com/Comcast/gots/v3"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// TestTheCapturesMuxDelaySeparatesTheIDRFromTheFramesAfterIt is MON-17's
// measurement on the committed capture (#1662): PTS less the PCR last read, at
// each video PES start. ffmpeg's default -muxdelay is 0.7 s, and an IDR leaves
// at it; the frames behind a large IDR leave late against their own PTS, so the
// one after the first IDR is measured near 0.62 s and the GOP climbs back to
// 0.7 s within a dozen frames.
//
// The bounds are the decision's bucket edges (0.05 s from 0.1 to 2 s), which are
// what the console reads the distribution through: every IDR in le=0.70, the
// frame after the first one in le=0.65, and nothing outside 0.60 to 0.75.
func TestTheCapturesMuxDelaySeparatesTheIDRFromTheFramesAfterIt(t *testing.T) {
	paired := muxDelaysOn(t, readCaptureAt(t, capturePath))
	if len(paired) == 0 {
		t.Fatal("the capture produced no mux-delay sample: the PCR is not read, or no video PES start was measured")
	}

	idrs := 0
	for _, p := range paired {
		seconds := p.delay.Seconds()
		if seconds <= 0.60 || seconds > 0.75 {
			t.Errorf("video unit at DTS %d has a mux delay of %v, outside the capture's (0.60 s, 0.75 s]",
				p.unit.DTS, p.delay)
		}
		if !p.unit.RandomAccess {
			continue
		}
		idrs++
		if seconds <= 0.65 || seconds > 0.70 {
			t.Errorf("the IDR at DTS %d has a mux delay of %v, want it in the bucket (0.65 s, 0.70 s]",
				p.unit.DTS, p.delay)
		}
	}
	if idrs != 3 {
		t.Errorf("measured %d IDRs, want the capture's 3", idrs)
	}
	first := slices.IndexFunc(paired, func(p muxDelayed) bool { return p.unit.RandomAccess })
	if first < 0 || first+1 >= len(paired) {
		t.Fatal("the capture has no measured frame after its first IDR")
	}
	if after := paired[first+1].delay.Seconds(); after <= 0.60 || after > 0.65 {
		t.Errorf("the frame after the first IDR has a mux delay of %v, want it in the bucket (0.60 s, 0.65 s]",
			paired[first+1].delay)
	}
}

// TestAWrapOfTheProgramClockLeavesTheMuxDelayAsItWas moves the capture's every
// PCR and PES timestamp by one offset, chosen so the 33-bit wrap falls half way
// through it: the PTS crosses the wrap about 0.7 s before the PCR does, and
// for those frames the plain difference is 26.5 hours. Measured modulo the wrap,
// every sample is the unmoved capture's to the tick (MON-17, criterion 2).
func TestAWrapOfTheProgramClockLeavesTheMuxDelayAsItWas(t *testing.T) {
	packets := readCaptureAt(t, capturePath)
	base, ok := firstPCRBase(packets)
	if !ok {
		t.Fatal("the capture carries no PCR")
	}
	const wrap = uint64(1) << 33
	offset := wrap - base - 3*90000 // the PCR wraps three seconds in

	want := samplesOf(t, packets)
	got := samplesOf(t, shiftTimeBase(packets, 0, offset))
	if !slices.Equal(got, want) {
		t.Fatalf("with the wrap three seconds in, the mux delays differ from the unmoved capture's:\n got %v\nwant %v",
			got, want)
	}
}

// TestABreakInTheProgramClockIsNotMeasuredAcross is the decision's reset and
// continue (#1662, 2026-11-12). From a video PES start on, the capture moves to
// a new time base an hour on, and that packet's PCR is taken off it, so the frame
// it opens has a PTS on the new base and only the old PCR to meet: it is not
// measured. The next PCR is the new base's, and every frame after it is measured
// against that one. The break is said with the discontinuity_indicator on that
// packet, or detected from a lost packet before it on the PCR PID, or from a
// silence before it longer than MaxArrivalSilence with every counter intact
// (MON-17's arrival gap, session.go's tear): no packet is lost there and nothing
// is signalled, so only the silence drops the old PCR.
func TestABreakInTheProgramClockIsNotMeasuredAcross(t *testing.T) {
	packets := readCaptureAt(t, capturePath)
	want := samplesOf(t, packets)
	if len(want) == 0 {
		t.Fatal("the unbroken capture produced no mux-delay sample, so nothing here is tested")
	}
	const hour = 3600 * 90000

	// at opens a frame and carries a PCR, and the video packet before it, the
	// one lost, carries a payload: a packet with none does not advance the
	// counter, so its loss would not show, and an old-base PCR between the loss
	// and at would rightly be the reference again.
	at, lost := 2000, 0
	for ; ; at++ {
		if packetPID(packets[at]) != captureVideoPID || packets[at][1]&0x40 == 0 || !hasPCR(packets[at]) {
			continue
		}
		lost = at - 1
		for packetPID(packets[lost]) != captureVideoPID {
			lost--
		}
		if packets[lost][3]&0x10 != 0 {
			break
		}
	}
	moved := func(signal bool) [][]byte {
		out := shiftTimeBase(packets, at, hour)
		out[at][5] &^= 0x10 // PCR_flag: the PCR now rides a later packet
		if signal {
			out[at][5] |= 0x80 // discontinuity_indicator
		}
		return out
	}

	epoch := time.Unix(0, 0).UTC()
	together := func(int) time.Time { return epoch }
	silentBeforeAt := func(i int) time.Time {
		if i < at {
			return epoch
		}
		return epoch.Add(2 * MaxArrivalSilence)
	}

	for _, tc := range []struct {
		name    string
		packets [][]byte
		arrival func(i int) time.Time
	}{
		{"signalled", moved(true), together},
		{"a lost packet", slices.Delete(moved(false), lost, lost+1), together},
		{"an arrival gap", moved(false), silentBeforeAt},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := samplesArriving(t, tc.packets, tc.arrival)
			lo, hi := slices.Min(want), slices.Max(want)
			for i, delay := range got {
				if delay < lo || delay > hi {
					t.Errorf("sample %d is %v, outside the unbroken capture's [%v, %v]: measured across the break",
						i, delay, lo, hi)
				}
			}
			if len(got) != len(want)-1 {
				t.Errorf("measured %d samples, want the unbroken capture's %d less the frame opened across the break",
					len(got), len(want))
			}
		})
	}
}

// TestAPMTThatMovesThePCRPIDIsNotMeasuredAcross is MON-17's other reset: a PMT
// naming a new PCR PID drops the PCR read on the old one (session.go's adopt).
// From a PMT on, the capture moves to a new time base an hour on and its PMT
// names movedPCRPID, which carries nothing until a later video PES start: from
// there each of the video PID's PCRs, still sent and no longer the program's, is
// repeated on movedPCRPID just ahead of it. The frames opened between the PMT
// and that first PCR have only the old PID's clock, on the old base, to meet: not
// one is measured, and every frame after it is measured as the unmoved capture's.
func TestAPMTThatMovesThePCRPIDIsNotMeasuredAcross(t *testing.T) {
	packets := readCaptureAt(t, capturePath)
	want := samplesOf(t, packets)
	if len(want) == 0 {
		t.Fatal("the unmoved capture produced no mux-delay sample, so nothing here is tested")
	}
	const (
		hour        = 3600 * 90000
		pmtPID      = 0x1000
		movedPCRPID = 0x102 // a PID the capture never sends on
	)

	pmtAt := 2000
	for pid, _, _ := inspect(packets[pmtAt]); pid != pmtPID; pid, _, _ = inspect(packets[pmtAt]) {
		pmtAt++
	}
	// resume is the first video PCR after a video PES start past the PMT, so
	// at least one frame opens with no PCR on movedPCRPID yet.
	opened, resume := 0, pmtAt+1
	for ; opened == 0 || packetPID(packets[resume]) != captureVideoPID || !hasPCR(packets[resume]); resume++ {
		if packetPID(packets[resume]) == captureVideoPID && packets[resume][1]&0x40 != 0 {
			opened++
		}
	}
	if packets[resume][1]&0x40 != 0 {
		opened-- // the PES start at resume meets the PCR repeated ahead of it
	}

	moved := shiftTimeBase(packets, pmtAt, hour)
	pmt := pmtSection(1, 1, movedPCRPID, []craftedStream{
		{Type: 0x1B, PID: captureVideoPID},
		{Type: 0x0F, PID: captureVideoPID + 1},
	})
	fed := slices.Clone(moved[:pmtAt])
	for i := pmtAt; i < len(moved); i++ {
		pid, _, counter := inspect(moved[i])
		switch {
		case pid == pmtPID:
			fed = append(fed, psiPacket(pmtPID, counter, pmt))
			continue
		case i >= resume && pid == captureVideoPID && hasPCR(moved[i]):
			fed = append(fed, pcrOnlyPacket(movedPCRPID, moved[i][6:12]))
		}
		fed = append(fed, moved[i])
	}

	before := len(samplesOf(t, packets[:pmtAt]))
	wantMoved := slices.Concat(want[:before], want[before+opened:])
	if got := samplesOf(t, fed); !slices.Equal(got, wantMoved) {
		t.Fatalf("with the PCR PID moved at packet %d, the mux delays are not the unmoved capture's less the frames opened before the new PID's first PCR (%d): measured across the move\n got %v\nwant %v",
			pmtAt, opened, got, wantMoved)
	}
}

// pcrOnlyPacket is a packet on pid that carries the PCR field pcr and no
// payload, so its continuity counter does not advance and stays 0.
func pcrOnlyPacket(pid int, pcr []byte) []byte {
	pkt := transportHeader(pid, 0, false)
	pkt[3] = 0x20 // adaptation field only
	pkt[4] = PacketSize - 5
	pkt[5] = 0x10 // PCR_flag
	copy(pkt[6:12], pcr)
	for i := 12; i < PacketSize; i++ {
		pkt[i] = 0xFF
	}
	return pkt
}

// muxDelayed is one video access unit and the mux delay sampled at the PES start
// that opened it.
type muxDelayed struct {
	unit  api.MediaUnit
	delay time.Duration
}

// muxDelaysOn feeds packets, draining the session after each as internal/ingest
// does after each datagram, and pairs each video unit with the sample its PES
// start produced. A frame's sample is taken at its first packet and the unit is
// emitted when the next PES start closes it, so the pairing carries one sample
// forward; a unit whose start produced none is left out, as is the frame still
// open at the end.
func muxDelaysOn(t *testing.T, packets [][]byte) []muxDelayed {
	t.Helper()
	session, err := New(Options{
		Input:  "capture",
		Tracks: []TrackBinding{{ID: videoTrack, Kind: KindVideo}, {ID: audioTrack, Kind: KindAudio}},
	})
	if err != nil {
		t.Fatalf("building the session: %v", err)
	}
	arrival := time.Unix(0, 0).UTC()
	var (
		paired  []muxDelayed
		units   []api.MediaUnit
		samples []time.Duration
		open    *time.Duration
	)
	for i, pkt := range packets {
		units = units[:0]
		if err := session.Feed(pkt, arrival, &units); err != nil {
			t.Fatalf("feeding packet %d: %v", i, err)
		}
		for _, unit := range units {
			if unit.TrackID != videoTrack {
				continue
			}
			if open != nil {
				paired = append(paired, muxDelayed{unit: unit, delay: *open})
			}
			open = nil
		}
		samples = session.MuxDelays(samples[:0])
		if len(samples) > 1 {
			t.Fatalf("packet %d produced %d samples; one packet opens one PES", i, len(samples))
		}
		if packetPID(pkt) == captureVideoPID && pkt[1]&0x40 != 0 {
			open = nil
			if len(samples) == 1 {
				open = &samples[0]
				samples = nil
			}
		}
	}
	return paired
}

// samplesOf is every mux delay a session measures on packets, in order, all
// arriving at one instant.
func samplesOf(t *testing.T, packets [][]byte) []time.Duration {
	t.Helper()
	arrival := time.Unix(0, 0).UTC()
	return samplesArriving(t, packets, func(int) time.Time { return arrival })
}

// samplesArriving is every mux delay a session measures on packets, in order,
// packet i arriving at arrival(i).
func samplesArriving(t *testing.T, packets [][]byte, arrival func(i int) time.Time) []time.Duration {
	t.Helper()
	session, err := New(Options{
		Input:  "capture",
		Tracks: []TrackBinding{{ID: videoTrack, Kind: KindVideo}, {ID: audioTrack, Kind: KindAudio}},
	})
	if err != nil {
		t.Fatalf("building the session: %v", err)
	}
	var units []api.MediaUnit
	for i, pkt := range packets {
		// A frame the move, the loss or the silence cut is the demux's to drop
		// and count, and is not what these tests are about.
		_ = session.Feed(pkt, arrival(i), &units)
	}
	return session.MuxDelays(nil)
}

func packetPID(raw []byte) int { return int(raw[1]&0x1F)<<8 | int(raw[2]) }

// firstPCRBase is the 90 kHz base of the first PCR in packets.
func firstPCRBase(packets [][]byte) (uint64, bool) {
	for _, raw := range packets {
		if hasPCR(raw) {
			return gots.ExtractPCR(raw[6:12]) / 300, true
		}
	}
	return 0, false
}

func hasPCR(raw []byte) bool {
	return raw[3]&0x20 != 0 && raw[4] >= 7 && raw[5]&0x10 != 0
}

// shiftTimeBase returns packets with every PCR and every PES PTS and DTS from
// packet from onward moved by offset 90 kHz ticks, modulo the 33-bit wrap. The
// packets before from are shared, the rest are copies.
func shiftTimeBase(packets [][]byte, from int, offset uint64) [][]byte {
	const wrap = uint64(1) << 33
	out := slices.Clone(packets)
	for i := from; i < len(out); i++ {
		raw := slices.Clone(out[i])
		out[i] = raw
		if hasPCR(raw) {
			pcr := gots.ExtractPCR(raw[6:12])
			gots.InsertPCR(raw[6:12], (pcr/300+offset)%wrap*300+pcr%300)
		}
		if raw[1]&0x40 == 0 || raw[3]&0x10 == 0 {
			continue
		}
		at := 4
		if raw[3]&0x20 != 0 {
			at += 1 + int(raw[4])
		}
		pes := raw[at:]
		if len(pes) < 14 || pes[0] != 0 || pes[1] != 0 || pes[2] != 1 {
			continue
		}
		flags := pes[7] >> 6
		if flags&0b10 != 0 {
			shiftTimestamp(pes[9:14], offset)
		}
		if flags == 0b11 && len(pes) >= 19 {
			shiftTimestamp(pes[14:19], offset)
		}
	}
	return out
}

// shiftTimestamp moves one five-byte PES timestamp, keeping its four-bit prefix,
// which InsertPTS would overwrite with a PTS-only one.
func shiftTimestamp(field []byte, offset uint64) {
	prefix := field[0] & 0xF0
	gots.InsertPTS(field, (gots.ExtractTime(field)+offset)%(uint64(1)<<33))
	field[0] = field[0]&0x0F | prefix
}
