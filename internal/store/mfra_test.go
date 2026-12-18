package store

import (
	"bytes"
	"encoding/binary"
	"hash/crc32"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/Eyevinn/mp4ff/bits"
	"github.com/Eyevinn/mp4ff/mp4"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// testSample is one sample of a test chunk: whether it is a sync sample, and its
// composition offset.
type testSample struct {
	sync bool
	cto  int32
}

// testDur is every test sample's duration: one frame at 30 fps in 90 kHz.
const testDur = 3000

// fmp4Segment is one segment laid out the way the packager writes one: a styp,
// then a moof and an mdat per chunk, with decode times running on from
// decodeTime.
func fmp4Segment(t *testing.T, decodeTime uint64, chunks ...[]testSample) []byte {
	t.Helper()

	var out bytes.Buffer
	if err := mp4.NewStyp("cmfs", 0, []string{"cmfs", "cmfc"}).Encode(&out); err != nil {
		t.Fatal(err)
	}
	for n, chunk := range chunks {
		fragment, err := mp4.CreateFragment(uint32(n+1), 1)
		if err != nil {
			t.Fatal(err)
		}
		for _, sample := range chunk {
			flags := mp4.NonSyncSampleFlags
			if sample.sync {
				flags = mp4.SyncSampleFlags
			}
			fragment.AddFullSample(mp4.FullSample{
				Sample:     mp4.Sample{Flags: flags, Dur: testDur, Size: 4, CompositionTimeOffset: sample.cto},
				DecodeTime: decodeTime,
				Data:       []byte{0, 0, 0, 0},
			})
			decodeTime += testDur
		}
		if err = fragment.Encode(&out); err != nil {
			t.Fatal(err)
		}
	}
	return out.Bytes()
}

// trexOnlySegment is a segment of one sync sample whose flags are written in
// neither the trun nor the tfhd, so only the init's trex could say what it is.
func trexOnlySegment(t *testing.T, decodeTime uint64) []byte {
	t.Helper()

	fragment, err := mp4.CreateFragment(1, 1)
	if err != nil {
		t.Fatal(err)
	}
	fragment.AddFullSample(mp4.FullSample{
		Sample:     mp4.Sample{Flags: mp4.SyncSampleFlags, Dur: testDur, Size: 4},
		DecodeTime: decodeTime,
		Data:       []byte{0, 0, 0, 0},
	})
	fragment.Moof.Traf.Trun.Flags &^= mp4.TrunSampleFlagsPresentFlag
	var out bytes.Buffer
	if err = fragment.Encode(&out); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

// mfraOf finds a pack's mfra the way a reader that knows MP4 and nothing of this
// tier does: by the mfro's size field in the file's last four bytes.
func mfraOf(t *testing.T, raw []byte) *mp4.MfraBox {
	t.Helper()

	start := len(raw) - int(binary.BigEndian.Uint32(raw[len(raw)-4:]))
	if start < 0 {
		t.Fatalf("the last four bytes say the mfra is longer than the %d-byte pack", len(raw))
	}
	box, err := mp4.DecodeBoxSR(uint64(start), bits.NewFixedSliceReader(raw[start:]))
	if err != nil {
		t.Fatalf("decoding the mfra the last four bytes point at: %v", err)
	}
	mfra, isMfra := box.(*mp4.MfraBox)
	if !isMfra || mfra.Mfro == nil || uint64(mfra.Mfro.ParentSize) != mfra.Size() ||
		start+int(mfra.Size()) != len(raw) {
		t.Fatalf("the box the last four bytes point at is a %s, not an mfra ending the pack in its mfro", box.Type())
	}
	return mfra
}

// moofOffsets walks a pack's top-level boxes from its first byte, failing on
// anything that is not a box, and returns where each moof starts.
func moofOffsets(t *testing.T, raw []byte) []uint64 {
	t.Helper()

	var offsets []uint64
	var types []string
	sr := bits.NewFixedSliceReader(raw)
	for sr.GetPos() < len(raw) {
		at := uint64(sr.GetPos())
		box, err := mp4.DecodeBoxSR(at, sr)
		if err != nil {
			t.Fatalf("the pack is not a run of boxes: at byte %d after %v: %v", at, types, err)
		}
		types = append(types, box.Type())
		if box.Type() == "moof" {
			offsets = append(offsets, at)
		}
	}
	if n := len(types); n < 2 || types[n-2] != "free" || types[n-1] != "mfra" {
		t.Fatalf("the pack's boxes are %v, want the segments, then free, then mfra last", types)
	}
	return offsets
}

// TestAPackEndsInAnMfraOfEachFragmentsFirstSyncSample is the pack as a standard
// reader sees it (ISO/IEC 14496-12 8.8.9 to 8.8.11, A.11): a run of boxes ending
// in an mfra, found by the mfro, with an entry for the first sync sample of each
// track fragment and none for a fragment that opens on anything else, at
// offsets counted from the pack's first byte.
func TestAPackEndsInAnMfraOfEachFragmentsFirstSyncSample(t *testing.T) {
	dir := t.TempDir()
	spill := newSpillWith(t, dir, time.Minute, 0, nil)
	refOf := func(track api.TrackID) api.TrackRef {
		return api.TrackRef{Channel: channelA, ConfigID: 1, Track: track}
	}

	video := [][]byte{
		// An IDR with a composition offset opens the segment; the second chunk
		// holds no sync sample, and the third has one as its second sample.
		fmp4Segment(t, 0,
			[]testSample{{sync: true, cto: 2 * testDur}, {}, {}},
			[]testSample{{}, {}, {}},
			[]testSample{{}, {sync: true}, {}}),
		fmp4Segment(t, 9*testDur, []testSample{{sync: true}, {}}, []testSample{{}, {}}),
		trexOnlySegment(t, 13*testDur),
	}
	audio := [][]byte{
		fmp4Segment(t, 0, []testSample{{sync: true}, {sync: true}}, []testSample{{sync: true}, {sync: true}}),
	}
	thumbnail := [][]byte{{0xFF, 0xD8, 0xFF, 0xE0, 0x00, 0x10, 'J', 'F', 'I', 'F', 0x00, 0xFF, 0xD9}}

	tracks := map[api.TrackID][][]byte{"v0": video, "a0": audio, "img": thumbnail}
	for track, segments := range tracks {
		for seg, data := range segments {
			if err := spill.Put(refOf(track), int64(seg), data); err != nil {
				t.Fatalf("Put(%s, %d): %v", track, seg, err)
			}
		}
	}
	if _, err := spill.CommitOpenPacks(t.Context()); err != nil {
		t.Fatalf("CommitOpenPacks: %v", err)
	}

	read := func(track api.TrackID) []byte {
		raw, err := os.ReadFile(filepath.Join(dir, string(channelA), "1", string(track), "0"+packSuffix))
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	entry := func(time, offset uint64, sample uint32) mp4.TfraEntry {
		return mp4.TfraEntry{Time: time, MoofOffset: offset, TrafNumber: 1, TrunNumber: 1, SampleNumber: sample}
	}

	raw := read("v0")
	moofs := moofOffsets(t, raw)
	if len(moofs) != 6 {
		t.Fatalf("the video pack holds %d moofs, want the 6 it was written", len(moofs))
	}
	assertTfra(t, "video", mfraOf(t, raw), []mp4.TfraEntry{
		entry(2*testDur, moofs[0], 1),
		entry(7*testDur, moofs[2], 2),
		entry(9*testDur, moofs[3], 1),
	})

	raw = read("a0")
	moofs = moofOffsets(t, raw)
	assertTfra(t, "audio", mfraOf(t, raw), []mp4.TfraEntry{entry(0, moofs[0], 1), entry(2*testDur, moofs[1], 1)})

	if mfra := mfraOf(t, read("img")); len(mfra.Tfras) != 0 {
		t.Errorf("a pack of JPEG tiles has %d tfra boxes, want none: it has no moof to point at", len(mfra.Tfras))
	}

	for track, segments := range tracks {
		for seg, want := range segments {
			got, err := spill.Get(refOf(track), int64(seg))
			if err != nil || !bytes.Equal(got, want) {
				t.Errorf("Get(%s, %d) = %d bytes, %v; want the %d bytes written", track, seg, len(got), err, len(want))
			}
		}
	}
}

// assertTfra checks that an mfra holds one version 1 tfra, for track 1, with
// exactly these entries.
func assertTfra(t *testing.T, name string, mfra *mp4.MfraBox, want []mp4.TfraEntry) {
	t.Helper()

	if len(mfra.Tfras) != 1 {
		t.Fatalf("the %s pack's mfra has %d tfra boxes, want one for its one track", name, len(mfra.Tfras))
	}
	tfra := mfra.Tfras[0]
	if tfra.TrackID != 1 || tfra.Version != 1 {
		t.Errorf("the %s tfra is version %d for track %d, want version 1 for track 1", name, tfra.Version, tfra.TrackID)
	}
	if !slices.Equal(tfra.Entries, want) {
		t.Errorf("the %s tfra entries =\n  %+v\nwant\n  %+v", name, tfra.Entries, want)
	}
}

// TestAPackAnEarlierVersionCommittedStillReadsBack: before packs carried an
// mfra, the footer was a pack's last 24 bytes, under the magic FLXPACK1, with
// the index right after the media. A node upgraded mid-window starts on a
// volume of them, and they are still its depth. The pack is laid out by hand,
// not with this file's encoders, because no encoder writes that layout now.
func TestAPackAnEarlierVersionCommittedStillReadsBack(t *testing.T) {
	dir := t.TempDir()
	var media, index []byte
	for seg := range int64(testPartition) {
		index = binary.LittleEndian.AppendUint64(index, uint64(seg))
		index = binary.LittleEndian.AppendUint64(index, uint64(len(media)))
		index = binary.LittleEndian.AppendUint64(index, uint64(len(bytesFor(seg))))
		media = append(media, bytesFor(seg)...)
	}
	footer := []byte("FLXPACK1")
	footer = binary.LittleEndian.AppendUint32(footer, testPartition)
	footer = binary.LittleEndian.AppendUint32(footer, crc32.Checksum(index, crc32.MakeTable(crc32.Castagnoli)))
	footer = binary.LittleEndian.AppendUint64(footer, uint64(len(media)))

	path := packPathIn(dir, 0)
	if err := os.MkdirAll(filepath.Dir(path), spillDirMode); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, slices.Concat(media, index, footer), spillFileMode); err != nil {
		t.Fatal(err)
	}

	spill := newSpillWith(t, dir, time.Minute, 0, nil)
	for seg := range int64(testPartition) {
		got, err := spill.Get(refFor(trackV0, 1), seg)
		if err != nil || !bytes.Equal(got, bytesFor(seg)) {
			t.Errorf("Get(%d) from a FLXPACK1 pack = %v, %v; want %v", seg, got, err, bytesFor(seg))
		}
	}
}
