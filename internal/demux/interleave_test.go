package demux

import (
	"bytes"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// dev-737: two transport streams on one input.
//
// The first sender is the committed capture as ffmpeg wrote it (program 1, PMT on
// 0x1000, video 256, audio 257). The second is the same capture re-muxed the way
// GStreamer's mpegtsmux announces itself (PMT on 0x20, video 65, audio 66), so the
// two disagree about every PID but the PAT's. Before the fix each PAT moved the
// session to the program it named, so an overlap spliced the two senders into one
// track every PSI interval; the splice's IDRs missed the grid's boundaries and the
// channel failed for good on misalignedSegmentStart.

const (
	secondPMTPID   = 0x20
	secondVideoPID = 65
	secondAudioPID = 66
)

// remuxAsSecondSender rewrites the capture's PSI and elementary PIDs as a second
// muxer would announce the same program.
func remuxAsSecondSender(packets [][]byte) [][]byte {
	pat := patSection(1, secondPMTPID)
	pmt := pmtSection(1, 0, secondVideoPID, []craftedStream{
		{Type: 0x1B, PID: secondVideoPID},
		{Type: 0x0F, PID: secondAudioPID},
	})
	remap := map[int]int{captureVideoPID: secondVideoPID, captureVideoPID + 1: secondAudioPID}

	out := make([][]byte, 0, len(packets))
	for _, pkt := range packets {
		pid, _, counter := inspect(pkt)
		switch pid {
		case 0:
			out = append(out, psiPacket(0, counter, pat))
		case 0x1000:
			out = append(out, psiPacket(secondPMTPID, counter, pmt))
		default:
			to, mapped := remap[pid]
			if !mapped {
				out = append(out, pkt)
				continue
			}
			rewritten := append([]byte(nil), pkt...)
			rewritten[1] = rewritten[1]&0xE0 | byte(to>>8)
			rewritten[2] = byte(to)
			out = append(out, rewritten)
		}
	}
	return out
}

// overlapRun is what one interleaved run left behind.
type overlapRun struct {
	units     []api.MediaUnit
	stoppedAt time.Time
	rebinds   map[api.TrackID]int
}

// overlap feeds the first sender throughout and the second, datagram by datagram
// after each of the first's, from a third of the way in to two thirds.
func overlap(t *testing.T, first, second [][]byte) overlapRun {
	t.Helper()
	return overlapBetween(t, first, second, len(first)/3, 2*len(first)/3)
}

// overlapBetween is overlap with the second sender joining at packet joins of
// the first and leaving at packet leaves.
func overlapBetween(t *testing.T, first, second [][]byte, joins, leaves int) overlapRun {
	t.Helper()

	session := newCaptureSession(t)
	run := overlapRun{rebinds: map[api.TrackID]int{}}
	bound := mappedTracks(session)
	j := 0
	for i := 0; i < len(first); i += packetsPerDatagram {
		at := arrivalAt(i)
		for _, pkt := range first[i:min(i+packetsPerDatagram, len(first))] {
			_ = session.Feed(pkt, at, &run.units)
		}
		if i >= joins && i < leaves {
			for _, pkt := range second[j:min(j+packetsPerDatagram, len(second))] {
				_ = session.Feed(pkt, at, &run.units)
			}
			j += packetsPerDatagram
		}
		if i >= leaves && run.stoppedAt.IsZero() {
			run.stoppedAt = at
		}
		now := mappedTracks(session)
		for track, pid := range now {
			if was, held := bound[track]; held && was != pid && i >= joins && i < leaves {
				run.rebinds[track]++
			}
		}
		bound = now
	}
	return run
}

// unitsAfter counts each track's units that arrived after an instant.
func unitsAfter(units []api.MediaUnit, instant time.Time) map[api.TrackID]int {
	after := map[api.TrackID]int{}
	for _, unit := range units {
		if unit.ArrivalTS.After(instant) {
			after[unit.TrackID]++
		}
	}
	return after
}

func TestASecondSenderInterleavedOnTheInputDoesNotTakeTheTracks(t *testing.T) {
	first := readCaptureAt(t, capturePath)
	run := overlap(t, first, remuxAsSecondSender(first))

	after := unitsAfter(run.units, run.stoppedAt)
	t.Logf("rebinds while both senders delivered: %v; units after the second stopped: %v", run.rebinds, after)
	for _, track := range []api.TrackID{videoTrack, audioTrack} {
		if run.rebinds[track] != 0 {
			t.Errorf("track %s moved between the two senders %d times while both delivered", track, run.rebinds[track])
		}
		if after[track] == 0 {
			t.Errorf("track %s published nothing from the remaining sender after the other stopped", track)
		}
	}
}

// The overlap with the same PIDs on both senders never reaches the rule above, since
// both PATs name one PMT PID: the remaining sender is followed once the other stops,
// as it was before dev-737.
func TestASameProgramOverlapIsStillFollowedOnceTheSecondSenderStops(t *testing.T) {
	first := readCaptureAt(t, capturePath)
	run := overlap(t, first, first)

	after := unitsAfter(run.units, run.stoppedAt)
	for _, track := range []api.TrackID{videoTrack, audioTrack} {
		if after[track] == 0 {
			t.Errorf("track %s published nothing from the remaining sender after the other stopped", track)
		}
	}
}

// A clean swap to a muxer with other PSI PIDs is still followed: the first
// sender's PMT goes quiet, and the next PAT after MaxArrivalSilence moves the
// session, so the tracks are on the new PIDs within that bound and one PSI
// interval of the swap.
func TestACleanSwapToAnotherMuxerIsFollowedWithinTheSilenceBound(t *testing.T) {
	first := readCaptureAt(t, capturePath)
	assertSwapFollowedWithinTheSilenceBound(t, first, remuxAsSecondSender(first), secondVideoPID, secondAudioPID)
}

// The same on one PMT PID and one version, the way two ffmpeg instances with
// other elementary PIDs announce themselves (dev-846). Before dev-846 the repeat check
// read the version alone, so the second muxer's PMT was taken for a repeat of
// the first's and its tracks were never followed.
func TestACleanSwapOnTheSamePMTPIDAndVersionIsFollowedWithinTheSilenceBound(t *testing.T) {
	first := readCaptureAt(t, capturePath)
	assertSwapFollowedWithinTheSilenceBound(t, first,
		remuxOnTheSamePMTPID(first, 0, samePMTVideoPID, samePMTAudioPID), samePMTVideoPID, samePMTAudioPID)
}

// assertSwapFollowedWithinTheSilenceBound swaps first for second halfway, with
// no gap in arrivals, and asserts the tracks are on video and audio within
// MaxArrivalSilence and one PSI interval of the swap.
func assertSwapFollowedWithinTheSilenceBound(t *testing.T, first, second [][]byte, video, audio int) {
	t.Helper()

	// The PSI interval is the capture's own PAT spacing.
	var pats []int
	for i, pkt := range first {
		if pid, _, _ := inspect(pkt); pid == 0 {
			pats = append(pats, i)
		}
	}
	psiInterval := time.Duration(pats[1]-pats[0]) * capturePacketRate

	swap := len(first) / 2 / packetsPerDatagram * packetsPerDatagram
	session := newCaptureSession(t)
	var units []api.MediaUnit
	var followed time.Time
	for i := 0; i < len(first); i += packetsPerDatagram {
		from := first
		if i >= swap {
			from = second
		}
		at := arrivalAt(i)
		for _, pkt := range from[i:min(i+packetsPerDatagram, len(from))] {
			_ = session.Feed(pkt, at, &units)
		}
		if bound := mappedTracks(session); followed.IsZero() &&
			bound[videoTrack] == video && bound[audioTrack] == audio {
			followed = at
		}
	}

	if followed.IsZero() {
		t.Fatal("the tracks never moved to the second muxer's PIDs")
	}
	took, bound := followed.Sub(arrivalAt(swap)), MaxArrivalSilence+psiInterval
	t.Logf("followed %s after the swap; the bound is %s", took, bound)
	if took > bound {
		t.Errorf("the swap was followed %s after it, past MaxArrivalSilence and one PSI interval (%s)", took, bound)
	}
	if after := unitsAfter(units, followed); after[audioTrack] == 0 {
		t.Error("nothing was published from the second muxer after the session followed it")
	}
}

// slowPSI is the capture repeated n times with its PAT and PMT thinned to one
// of each per interval: a sender whose PSI repeats slower than
// MaxArrivalSilence, which TR 101 290 does not allow and an encoder can still do.
func slowPSI(packets [][]byte, n int, interval time.Duration) [][]byte {
	every := int(interval / capturePacketRate)
	var out [][]byte
	kept := map[int]int{0: -1, 0x1000: -1}
	for range n {
		for _, pkt := range packets {
			at := len(out)
			if pid, _, _ := inspect(pkt); pid == 0 || pid == 0x1000 {
				if at/every == kept[pid] {
					continue
				}
				kept[pid] = at / every
			}
			out = append(out, pkt)
		}
	}
	return out
}

// A first sender whose PMT repeats every 2 s goes quiet for longer than
// MaxArrivalSilence between repeats, so a second sender's PAT is followed in
// that silence and the session moves to its PMT PID. Before dev-846 that moved the
// tracks once. Now the second sender's PMT withdraws PIDs the tracks are bound
// to while the first sender's media is still arriving on them, so it is not
// adopted until they go quiet: the tracks never leave the first sender, however
// slowly its PSI repeats.
func TestASlowPSISenderOverlappedByAFastOneKeepsTheTracks(t *testing.T) {
	capture := readCaptureAt(t, capturePath)
	first := slowPSI(capture, 3, 2*time.Second)
	var fast [][]byte
	for range 3 {
		fast = append(fast, capture...)
	}
	run := overlapBetween(t, first, remuxAsSecondSender(fast), len(first)/6, 4*len(first)/6)

	after := unitsAfter(run.units, run.stoppedAt)
	t.Logf("rebinds while both senders delivered: %v; units after the second stopped: %v", run.rebinds, after)
	for _, track := range []api.TrackID{videoTrack, audioTrack} {
		if run.rebinds[track] != 0 {
			t.Errorf("track %s moved between the two senders %d times while both delivered", track, run.rebinds[track])
		}
		if after[track] == 0 {
			t.Errorf("track %s published nothing from the remaining sender after the other stopped", track)
		}
	}
}

// dev-846: two senders on one PMT PID.
//
// dev-737's rule is keyed on the PMT PID a PAT names, so it never sees a second
// sender that announces the same one with other elementary PIDs. Before dev-846
// each such PMT with a version other than the one in force was adopted, so the
// tracks moved between the two senders on every PMT: dev-737's splice again.

const (
	samePMTVideoPID = 0x200
	samePMTAudioPID = 0x201
)

// remuxOnTheSamePMTPID rewrites the capture's elementary PIDs to video and audio
// and announces them on the capture's own PMT PID at version.
func remuxOnTheSamePMTPID(packets [][]byte, version, video, audio int) [][]byte {
	pmt := pmtSection(1, version, video, []craftedStream{
		{Type: 0x1B, PID: video},
		{Type: 0x0F, PID: audio},
	})
	remap := map[int]int{captureVideoPID: video, captureVideoPID + 1: audio}

	out := make([][]byte, 0, len(packets))
	for _, pkt := range packets {
		pid, _, counter := inspect(pkt)
		if pid == 0x1000 {
			out = append(out, psiPacket(0x1000, counter, pmt))
			continue
		}
		to, mapped := remap[pid]
		if !mapped {
			out = append(out, pkt)
			continue
		}
		rewritten := append([]byte(nil), pkt...)
		rewritten[1] = rewritten[1]&0xE0 | byte(to>>8)
		rewritten[2] = byte(to)
		out = append(out, rewritten)
	}
	return out
}

// Measured before the fix: 40 moves of each track in the 2 s overlap, one per
// PMT either sender sent.
func TestASecondSenderOnTheSamePMTPIDDoesNotTakeTheTracks(t *testing.T) {
	first := readCaptureAt(t, capturePath)
	run := overlap(t, first, remuxOnTheSamePMTPID(first, 1, samePMTVideoPID, samePMTAudioPID))

	after := unitsAfter(run.units, run.stoppedAt)
	t.Logf("rebinds while both senders delivered: %v; units after the second stopped: %v", run.rebinds, after)
	for _, track := range []api.TrackID{videoTrack, audioTrack} {
		if run.rebinds[track] != 0 {
			t.Errorf("track %s moved between the two senders %d times while both delivered", track, run.rebinds[track])
		}
		if after[track] == 0 {
			t.Errorf("track %s published nothing from the remaining sender after the other stopped", track)
		}
	}
}

// An encoder restarted onto other elementary PIDs keeps its PMT PID and starts
// again at version 0. After an outage the old PIDs are silent past
// MaxArrivalSilence already, so the restarted encoder's first PMT is followed.
func TestAnEncoderRestartedOntoOtherPIDsIsFollowedAtItsFirstPMT(t *testing.T) {
	first := readCaptureAt(t, capturePath)
	restarted := remuxOnTheSamePMTPID(first, 0, samePMTVideoPID, samePMTAudioPID)
	outage := 2 * MaxArrivalSilence

	half := len(first) / 2 / packetsPerDatagram * packetsPerDatagram
	session := newCaptureSession(t)
	var units []api.MediaUnit
	for i := 0; i < half; i += packetsPerDatagram {
		for _, pkt := range first[i:min(i+packetsPerDatagram, half)] {
			_ = session.Feed(pkt, arrivalAt(i), &units)
		}
	}
	for i, pkt := range restarted[half:] {
		_ = session.Feed(pkt, arrivalAt(half+i).Add(outage), &units)
		if pid, _, _ := inspect(pkt); pid != 0x1000 {
			continue
		}
		bound := mappedTracks(session)
		if bound[videoTrack] != samePMTVideoPID || bound[audioTrack] != samePMTAudioPID {
			t.Fatalf("the restarted encoder's first PMT left the tracks on %v", bound)
		}
		return
	}
	t.Fatal("the restarted encoder sent no PMT")
}

// A PMT that changes the streams in force without withdrawing a sending one
// (a stream added, that stream removed again, a codec changed on the PID a
// track is bound to) is the sender's own reconfiguration and is adopted at
// the PMT that announces it, with the capture's media still arriving. The
// first version change is said once, naming both versions: DEMUX-10's PMT
// version change, detected (dev-1479).
func TestAPMTChangingTheStreamsInPlaceIsAdoptedAtOnce(t *testing.T) {
	first := readCaptureAt(t, capturePath)
	half := len(first) / 2 / packetsPerDatagram * packetsPerDatagram
	session := newCaptureSession(t)
	var units []api.MediaUnit
	for i := 0; i < half; i += packetsPerDatagram {
		for _, pkt := range first[i:min(i+packetsPerDatagram, half)] {
			_ = session.Feed(pkt, arrivalAt(i), &units)
		}
	}
	counter, _ := lastCounter(first[:half], 0x1000)
	at := arrivalAt(half)
	video, audio, added := captureVideoPID, captureVideoPID+1, captureVideoPID+2
	var logged bytes.Buffer
	session.log = slog.New(slog.NewTextHandler(&logged, nil))
	from := session.pmtVersion

	// The added stream is sending when it is removed, and no track claims it:
	// only a stream a track is bound to holds a PMT back.
	var onAdded []byte
	for _, pkt := range first[:half] {
		if pid, payload, _ := inspect(pkt); pid == audio && payload {
			onAdded = append([]byte(nil), pkt...)
			onAdded[1] = onAdded[1]&0xE0 | byte(added>>8)
			onAdded[2] = byte(added)
			break
		}
	}

	for version, step := range []struct {
		name    string
		streams []craftedStream
		check   func() string
		then    []byte
	}{
		{name: "a stream added", streams: []craftedStream{
			{Type: 0x1B, PID: video}, {Type: 0x0F, PID: audio}, {Type: 0x0F, PID: added},
		}, check: func() string {
			if _, held := session.streams[added]; !held {
				return "the added stream is not in force"
			}
			return ""
		}, then: onAdded},
		{name: "that stream removed", streams: []craftedStream{
			{Type: 0x1B, PID: video}, {Type: 0x0F, PID: audio},
		}, check: func() string {
			if _, held := session.streams[added]; held {
				return "the removed stream is still in force"
			}
			return ""
		}},
		{name: "the video's codec changed", streams: []craftedStream{
			{Type: 0x24, PID: video}, {Type: 0x0F, PID: audio},
		}, check: func() string {
			if codec := session.streams[video].what.Codec; codec != codecHEVC {
				return "the video PID still carries " + codec
			}
			return ""
		}},
	} {
		counter = (counter + 1) & 0x0F
		_ = session.Feed(psiPacket(0x1000, counter, pmtSection(1, version+1, video, step.streams)), at, &units)
		if session.pmtVersion != version+1 {
			t.Errorf("%s: the PMT in force is version %d, want %d", step.name, session.pmtVersion, version+1)
		}
		if problem := step.check(); problem != "" {
			t.Errorf("%s: %s", step.name, problem)
		}
		if bound := mappedTracks(session); bound[videoTrack] != video || bound[audioTrack] != audio {
			t.Errorf("%s: the tracks moved to %v", step.name, bound)
		}
		if step.then != nil {
			_ = session.Feed(step.then, at, &units)
		}
	}
	const changed = "the PMT version changed"
	if n, want := strings.Count(logged.String(), changed), fmt.Sprintf("from=%d to=1", from); n != 1 ||
		!strings.Contains(logged.String(), want) {
		t.Errorf("the session said %q %d times, want once, with %s:\n%s", changed, n, want, logged.String())
	}
}
