package store

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Eyevinn/mp4ff/mp4"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// This file is the start-up sweep's recovery pass (#2261): a pack a crash left
// with no footer keeps every whole segment behind its marker, is cut after the
// last one and committed, and a FLXPACK2 pack, which has no markers, still reads
// when it committed and recovers nothing when it did not.

// recoverStride is the mfhd stride the packager would freeze for these
// segments' tracks: three fragments a position.
const recoverStride = 3

// gridSegment is one segment numbered the way the packager numbers a position
// (internal/packager/fragment.go, sequenceNumber): a styp, then one moof and
// mdat per fragment, the first numbered position·stride + 1 and the rest after
// it. payload is each sample's size, so a test can make a segment span pages.
func gridSegment(t *testing.T, position int64, payload int) []byte {
	t.Helper()

	var out bytes.Buffer
	if err := mp4.NewStyp("cmfs", 0, []string{"cmfs", "cmfc"}).Encode(&out); err != nil {
		t.Fatal(err)
	}
	decodeTime := uint64(position) * recoverStride * testDur
	for n := range uint32(recoverStride) {
		fragment, err := mp4.CreateFragment(uint32(position)*recoverStride+n+1, 1)
		if err != nil {
			t.Fatal(err)
		}
		data := bytes.Repeat([]byte{byte(position), byte(n)}, payload/2)
		fragment.AddFullSample(mp4.FullSample{
			Sample:     mp4.Sample{Flags: mp4.SyncSampleFlags, Dur: testDur, Size: uint32(len(data))},
			DecodeTime: decodeTime,
			Data:       data,
		})
		decodeTime += testDur
		if err = fragment.Encode(&out); err != nil {
			t.Fatal(err)
		}
	}
	return out.Bytes()
}

// recoveryCounter is the tier's Reporter with the sweep's one series beside it.
type recoveryCounter struct {
	*recordingReporter
	recovered int
}

func (r *recoveryCounter) SpillSegmentsRecovered(segments int) { r.recovered += segments }

// footerlessPack writes segments through a tier and leaves the pack open, which
// is the file a SIGKILL leaves: the markers and segments the node wrote, and no
// footer. It returns the file's bytes and where each segment's marker starts.
func footerlessPack(t *testing.T, segments map[int64][]byte, order []int64) (raw []byte, starts []int) {
	t.Helper()

	dir := t.TempDir()
	spill := newSpillWith(t, dir, time.Minute, 0, nil)
	at := 0
	for _, seg := range order {
		starts = append(starts, at)
		at += packMarkerSize + len(segments[seg])
		if err := spill.Put(refFor(trackV0, 1), seg, segments[seg]); err != nil {
			t.Fatalf("Put(%d): %v", seg, err)
		}
	}
	raw, err := os.ReadFile(packPathIn(dir, order[0]/testPartition))
	if err != nil {
		t.Fatal(err)
	}
	return raw, starts
}

// sweepPack puts raw where a previous run left partition's pack, sweeps the
// volume as a start does, and returns the new tier, what it did and the counter.
func sweepPack(t *testing.T, raw []byte, partition int64) (*Spill, Reclamation, *recoveryCounter, string) {
	t.Helper()

	dir := t.TempDir()
	markSegDir(t, dir)
	path := packPathIn(dir, partition)
	if err := os.MkdirAll(filepath.Dir(path), spillDirMode); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, spillFileMode); err != nil {
		t.Fatal(err)
	}
	counter := &recoveryCounter{recordingReporter: newRecordingReporter()}
	spill := newSpillWith(t, dir, time.Minute, 0, counter)
	done, err := spill.ReclaimPreviousRuns([]api.ChannelID{channelA})
	if err != nil {
		t.Fatalf("ReclaimPreviousRuns: %v", err)
	}
	return spill, done, counter, path
}

// assertRecovered holds a swept pack to exactly the segments want of all:
// committed, each one served byte for byte, and every other position a miss.
func assertRecovered(t *testing.T, spill *Spill, path string, all map[int64][]byte, want []int64) {
	t.Helper()

	positions, err := spill.CommittedPositions(refFor(trackV0, 1))
	if err != nil {
		t.Fatalf("CommittedPositions: %v", err)
	}
	if !equalInts(positions, want) {
		t.Fatalf("the swept pack commits positions %v, want %v", positions, want)
	}
	for seg, data := range all {
		got, getErr := spill.Get(refFor(trackV0, 1), seg)
		kept := false
		for _, w := range want {
			kept = kept || w == seg
		}
		switch {
		case kept && (getErr != nil || !bytes.Equal(got, data)):
			t.Errorf("Get(%d) = %d bytes, %v; want the %d bytes written", seg, len(got), getErr, len(data))
		case !kept && getErr == nil:
			t.Errorf("Get(%d) served %d bytes from a segment recovery should have stopped before", seg, len(got))
		}
	}
	if exists(t, path) {
		if _, committed, commitErr := packCommitted(path); commitErr != nil || !committed {
			t.Errorf("the swept pack is committed=%t (%v), want an ordinary committed pack", committed, commitErr)
		}
	}
}

func equalInts(a, b []int64) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// TestAFooterlessPackCutAtEveryByteOfItsLastSegmentKeepsTheWholeOnesBeforeIt is
// criterion 3: a crash can stop the last write at any byte of the marker or the
// segment behind it, and each cut keeps exactly the whole segments before it.
// Uncut, the pack keeps all of them.
func TestAFooterlessPackCutAtEveryByteOfItsLastSegmentKeepsTheWholeOnesBeforeIt(t *testing.T) {
	order := []int64{5, 6, 7, 8}
	segments := map[int64][]byte{}
	for _, seg := range order {
		segments[seg] = gridSegment(t, seg, 8)
	}
	raw, starts := footerlessPack(t, segments, order)
	last := starts[len(starts)-1]

	for cut := last; cut <= len(raw); cut++ {
		want := order[:len(order)-1]
		if cut == len(raw) {
			want = order
		}
		spill, done, counter, path := sweepPack(t, raw[:cut], 1)
		if done.Unfinished != 1 || done.Recovered != len(want) || done.Kept != 1 || done.Packs != 0 {
			t.Fatalf("cut at %d of %d: Unfinished=%d Recovered=%d Kept=%d Packs=%d, want 1, %d, 1, 0",
				cut, len(raw), done.Unfinished, done.Recovered, done.Kept, done.Packs, len(want))
		}
		media := int64(len(raw))
		if cut < len(raw) {
			media = int64(last)
		}
		if done.Dropped != int64(cut)-media {
			t.Fatalf("cut at %d: Dropped=%d, want the %d bytes after the last whole segment",
				cut, done.Dropped, int64(cut)-media)
		}
		if counter.recovered != len(want) {
			t.Fatalf("cut at %d: the counter was handed %d recovered segments, want %d", cut, counter.recovered, len(want))
		}
		assertRecovered(t, spill, path, segments, want)
		if t.Failed() {
			t.Fatalf("cut at %d of %d", cut, len(raw))
		}
	}
}

// TestAZeroedPageInsideTheLastSegmentFailsItsCRC is criterion 5: the length
// fits, so only the CRC can refuse the segment, and recovery keeps the ones
// before it.
func TestAZeroedPageInsideTheLastSegmentFailsItsCRC(t *testing.T) {
	order := []int64{5, 6, 7}
	segments := map[int64][]byte{5: gridSegment(t, 5, 8), 6: gridSegment(t, 6, 8), 7: gridSegment(t, 7, 4096)}
	raw, starts := footerlessPack(t, segments, order)
	page := (starts[2]/4096 + 1) * 4096
	if page+4096 > len(raw) {
		t.Fatalf("the last segment [%d,%d) holds no whole page", starts[2], len(raw))
	}
	torn := bytes.Clone(raw)
	clear(torn[page : page+4096])

	spill, done, _, path := sweepPack(t, torn, 1)
	if done.Recovered != 2 || done.Dropped != int64(len(raw)-starts[2]) {
		t.Fatalf("Recovered=%d Dropped=%d, want 2 and the %d bytes of the zeroed segment",
			done.Recovered, done.Dropped, len(raw)-starts[2])
	}
	assertRecovered(t, spill, path, segments, order[:2])
}

// TestASegmentWhoseMfhdDisagreesWithItsMarkerStopsRecovery is the user's rule
// for the position check (2026-11-21): a marker that says position 7 over a
// segment the packager numbered as 8 stops recovery there, as a failed CRC does,
// though its CRC passes.
func TestASegmentWhoseMfhdDisagreesWithItsMarkerStopsRecovery(t *testing.T) {
	order := []int64{5, 6, 7, 8}
	segments := map[int64][]byte{5: gridSegment(t, 5, 8), 6: gridSegment(t, 6, 8), 7: gridSegment(t, 8, 8),
		8: gridSegment(t, 8, 8)}
	raw, _ := footerlessPack(t, segments, order)

	spill, done, _, path := sweepPack(t, raw, 1)
	if done.Recovered != 2 {
		t.Fatalf("Recovered=%d, want 2: the segment at 7 carries position 8's numbers", done.Recovered)
	}
	assertRecovered(t, spill, path, segments, order[:2])
}

// TestAFLXPACK2PackStillReadsAndAFooterlessOneRecoversNothing is criterion 4
// and the other half of HA-10: testdata/flxpack2.pack is a pack the previous
// version committed (three segments at positions 0 to 2), which this version
// serves byte for byte, and the same pack with its footer cut has no markers,
// so the sweep unlinks it as it did.
func TestAFLXPACK2PackStillReadsAndAFooterlessOneRecoversNothing(t *testing.T) {
	raw, err := os.ReadFile("testdata/flxpack2.pack")
	if err != nil {
		t.Fatal(err)
	}
	want := [][]byte{
		fmp4Segment(t, 0, []testSample{{sync: true, cto: 2 * testDur}, {}, {}}, []testSample{{}, {}, {}}),
		fmp4Segment(t, 6*testDur, []testSample{{sync: true}, {}}, []testSample{{}, {}}),
		fmp4Segment(t, 10*testDur, []testSample{{sync: true}, {}, {}}),
	}

	spill, done, _, path := sweepPack(t, raw, 0)
	if done.Kept != 1 || done.Unfinished != 0 {
		t.Fatalf("Kept=%d Unfinished=%d, want the committed FLXPACK2 pack kept", done.Kept, done.Unfinished)
	}
	for seg, data := range want {
		got, getErr := spill.Get(refFor(trackV0, 1), int64(seg))
		if getErr != nil || !bytes.Equal(got, data) {
			t.Errorf("Get(%d) from a FLXPACK2 pack = %d bytes, %v; want the %d bytes it committed", seg, len(got), getErr, len(data))
		}
	}
	if after, _ := os.ReadFile(path); !bytes.Equal(after, raw) {
		t.Error("the sweep changed a committed FLXPACK2 pack")
	}
	if mfra := mfraOf(t, raw); len(mfra.Tfras) != 1 {
		t.Errorf("the fixture's mfra holds %d tfras, want 1", len(mfra.Tfras))
	}

	cut := len(raw) - int(mfraOf(t, raw).Size()) - packFooterSize
	_, done, counter, path := sweepPack(t, raw[:cut], 0)
	if done.Unfinished != 1 || done.Recovered != 0 || done.Packs != 1 || done.Dropped != int64(cut) || exists(t, path) {
		t.Fatalf("a footerless FLXPACK2 pack: Unfinished=%d Recovered=%d Packs=%d Dropped=%d present=%t, "+
			"want 1, 0, 1, %d and unlinked", done.Unfinished, done.Recovered, done.Packs, done.Dropped, exists(t, path), cut)
	}
	if counter.recovered != 0 {
		t.Errorf("the counter was handed %d recovered segments from a pack that recovered none", counter.recovered)
	}
}

// TestAFLXPACK3PackStillReadsAndItsMarkersStillRecover pins the current pack
// format the way the FLXPACK2 test pins the last one, so a build that changes
// packMagic or packMarkerSize fails here and not on a node upgraded with packs
// on its volume. testdata/flxpack3.pack is a pack committed by this format's first
// writer (three segments at positions 0 to 2, the FLXPACK2 fixture's, then
// CommitOpenPacks): this version serves it byte for byte, and the same pack
// with its footer cut is recovered whole from its markers. A deliberate format
// change keeps this file, which is what the previous build left on a volume,
// and cuts a new fixture beside it; regenerating it would defeat the pin.
func TestAFLXPACK3PackStillReadsAndItsMarkersStillRecover(t *testing.T) {
	raw, err := os.ReadFile("testdata/flxpack3.pack")
	if err != nil {
		t.Fatal(err)
	}
	segments := map[int64][]byte{
		0: fmp4Segment(t, 0, []testSample{{sync: true, cto: 2 * testDur}, {}, {}}, []testSample{{}, {}, {}}),
		1: fmp4Segment(t, 6*testDur, []testSample{{sync: true}, {}}, []testSample{{}, {}}),
		2: fmp4Segment(t, 10*testDur, []testSample{{sync: true}, {}, {}}),
	}
	mfraSize := int(mfraOf(t, raw).Size())
	if magic := raw[len(raw)-mfraSize-packFooterSize:][:8]; string(magic) != "FLXPACK3" {
		t.Fatalf("the fixture's footer starts %q, want FLXPACK3", magic)
	}

	spill, done, _, path := sweepPack(t, raw, 0)
	if done.Kept != 1 || done.Unfinished != 0 {
		t.Fatalf("Kept=%d Unfinished=%d, want the committed FLXPACK3 pack kept", done.Kept, done.Unfinished)
	}
	assertRecovered(t, spill, path, segments, []int64{0, 1, 2})
	if after, _ := os.ReadFile(path); !bytes.Equal(after, raw) {
		t.Error("the sweep changed a committed FLXPACK3 pack")
	}

	cut := len(raw) - mfraSize - packFooterSize
	spill, done, counter, path := sweepPack(t, raw[:cut], 0)
	if done.Unfinished != 1 || done.Recovered != 3 || done.Kept != 1 || counter.recovered != 3 {
		t.Fatalf("a footerless FLXPACK3 pack: Unfinished=%d Recovered=%d Kept=%d counted=%d, want 1, 3, 1, 3",
			done.Unfinished, done.Recovered, done.Kept, counter.recovered)
	}
	assertRecovered(t, spill, path, segments, []int64{0, 1, 2})
}
