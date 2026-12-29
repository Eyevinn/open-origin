package ingest

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/mp4ff/mp4"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// The parameter sets and the AudioSpecificConfig every CMAF-Ingest test builds
// its tracks from.
//
// They are not invented. They are what ffmpeg 9.0.1's dash muxer wrote into the
// init segments of internal/channel/testdata/capture.ts on 2026-09-15, read
// back with mp4ff, so a test here and the lane's second feeder describe the same
// stream:
//
//	ffmpeg -i internal/channel/testdata/capture.ts -c copy -tag:v avc1 -tag:a mp4a \
//	  -f dash -seg_duration 2 -use_template 1 -use_timeline 0 \
//	  -init_seg_name 'init-$RepresentationID$.m4s' out.mpd
//
// The video mdhd timescale that muxer declared is 90000 and the audio one is
// 48000, which is the measurement the wire-learned-timescale decision in
// cmafread.go's header rests on.
const (
	testCaptureSPS = "6764001facb402802dd808800000030080000019078c1950"
	testCapturePPS = "68ef3cb0"
)

func decodeHex(t *testing.T, s string) []byte {
	t.Helper()
	raw, err := hex.DecodeString(s)
	if err != nil {
		t.Fatalf("decoding a test record: %v", err)
	}
	return raw
}

// testAVCInit builds one video track's CMAF header at a given mdhd timescale.
func testAVCInit(t *testing.T, timescale uint32) *mp4.InitSegment {
	t.Helper()
	init := mp4.CreateEmptyInit()
	trak := init.AddEmptyTrack(timescale, "video", "und")
	err := trak.SetAVCDescriptor("avc1",
		[][]byte{decodeHex(t, testCaptureSPS)}, [][]byte{decodeHex(t, testCapturePPS)}, true)
	if err != nil {
		t.Fatalf("building a test avc1 descriptor: %v", err)
	}
	return init
}

func encodeInit(t *testing.T, init *mp4.InitSegment) []byte {
	t.Helper()
	var out bytes.Buffer
	if err := init.Encode(&out); err != nil {
		t.Fatalf("encoding a test init segment: %v", err)
	}
	return out.Bytes()
}

// testFragment builds one moof+mdat pair with the given decode time and
// samples, the way an encoder does: default-base-is-moof, one trun, the data
// offset pointing into the mdat that follows.
func testFragment(t *testing.T, sequence uint32, tfdt uint64, samples []mp4.Sample, payload int) []byte {
	t.Helper()
	fragment, err := mp4.CreateFragment(sequence, 1)
	if err != nil {
		t.Fatalf("creating a test fragment: %v", err)
	}
	at := tfdt
	for i := range samples {
		full := mp4.FullSample{
			Sample:     samples[i],
			DecodeTime: at,
			Data:       bytes.Repeat([]byte{byte(i + 1)}, payload),
		}
		full.Size = uint32(payload)
		fragment.AddFullSample(full)
		at += uint64(samples[i].Dur)
	}
	var out bytes.Buffer
	if err := fragment.Encode(&out); err != nil {
		t.Fatalf("encoding a test fragment: %v", err)
	}
	return out.Bytes()
}

// syncSample is a random-access sample's flags as an encoder writes them: not
// non-sync, and depending on nothing.
const syncSample uint32 = 0x02000000

// nonSyncSample is every other sample's.
const nonSyncSample uint32 = 0x01010000

func testVideoSamples(n int, duration uint32) []mp4.Sample {
	samples := make([]mp4.Sample, 0, n)
	for i := range n {
		flags := nonSyncSample
		if i == 0 {
			flags = syncSample
		}
		samples = append(samples, mp4.Sample{Flags: flags, Dur: duration})
	}
	return samples
}

// collect reads a whole body and returns the items it produced.
func collect(body []byte, budget int64) ([]ingestItem, error) {
	var items []ingestItem
	err := readIngestBoxes(bytes.NewReader(body), budget, nil, func(item ingestItem) error {
		items = append(items, item)
		return nil
	})
	return items, err
}

func TestAPostCarriesAHeaderThenFragmentsAndBothArriveAsItems(t *testing.T) {
	body := encodeInit(t, testAVCInit(t, 90000))
	body = append(body, testFragment(t, 1, 0, testVideoSamples(2, 3600), 64)...)
	body = append(body, testFragment(t, 2, 7200, testVideoSamples(2, 3600), 64)...)

	items, err := collect(body, defaultFragmentBudget)
	if err != nil {
		t.Fatalf("reading a well-formed stream: %v", err)
	}
	if len(items) != 3 {
		t.Fatalf("got %d items, want a header and two fragments", len(items))
	}
	if items[0].Init == nil || items[0].Init.Moov == nil {
		t.Fatal("the first item is not a CMAF header")
	}
	for _, index := range []int{1, 2} {
		if items[index].Fragment == nil || items[index].Fragment.Moof == nil {
			t.Fatalf("item %d is not a fragment", index)
		}
	}
	if got := items[2].Fragment.Moof.Traf.Tfdt.BaseMediaDecodeTime(); got != 7200 {
		t.Errorf("the second fragment's tfdt is %d, want 7200", got)
	}
}

// The same bytes as one POST per fragment: three requests, each read to a clean
// end, which is §6.2 item 3's shape.
func TestOnePostPerFragmentIsReadToACleanEnd(t *testing.T) {
	for _, body := range [][]byte{
		encodeInit(t, testAVCInit(t, 90000)),
		testFragment(t, 1, 0, testVideoSamples(2, 3600), 64),
		testFragment(t, 2, 7200, testVideoSamples(2, 3600), 64),
	} {
		items, err := collect(body, defaultFragmentBudget)
		if err != nil {
			t.Fatalf("reading one request's body: %v", err)
		}
		if len(items) != 1 {
			t.Fatalf("got %d items from one request, want 1", len(items))
		}
	}
}

// The budget is the reader, and this is the test that says so.
//
// The body is unbounded: a moof, and then well-formed padding boxes forever —
// which is what a chunked POST with no Content-Length can be, and the cheapest
// hostile shape there is. Every one of those boxes is inside its own bound, so
// nothing but the *fragment* budget can stop them, and a budget applied as a
// check after the read would never get to run at all. The assertion is
// therefore not only that the refusal happens but that it happens having taken
// a bounded number of bytes off an endless body.
func TestTheBudgetRefusesAnUnboundedBodyHavingReadOnlyTheBudget(t *testing.T) {
	const budget = 1 << 16
	fragment := testFragment(t, 1, 0, testVideoSamples(1, 3600), 32)
	moofEnd := bytes.Index(fragment, []byte("mdat")) - 4
	if moofEnd <= 0 {
		t.Fatal("the test fragment has no mdat")
	}

	endless := &byteCountingReader{from: &freeBoxReader{}}
	body := io.MultiReader(bytes.NewReader(fragment[:moofEnd]), endless)

	err := readIngestBoxes(body, budget, nil, func(ingestItem) error { return nil })

	var refused *errIngestRefused
	if !errors.As(err, &refused) || refused.reason != RefusedFragmentTooLarge {
		t.Fatalf("err = %v, want a %s refusal", err, RefusedFragmentTooLarge)
	}
	if endless.n > budget {
		t.Errorf("the reader took %d bytes off an unbounded body and the budget is %d",
			endless.n, budget)
	}
}

// A box whose declared size exceeds what the budget leaves is refused before
// mp4ff is called at all — asserted by supplying no payload bytes whatsoever:
// a receiver that called the decoder first would block on a read or report a
// truncation instead.
func TestABoxBiggerThanTheBudgetIsRefusedBeforeTheDecoderIsCalled(t *testing.T) {
	for _, each := range []struct {
		name   string
		header []byte
		budget int64
		reason string
	}{
		{
			name:   "an mdat bigger than the whole budget",
			header: []byte{0x7f, 0xff, 0xff, 0xff, 'm', 'd', 'a', 't'},
			budget: defaultFragmentBudget,
			reason: RefusedFragmentTooLarge,
		},
		{
			name:   "a moof bigger than a box that is not an mdat may be",
			header: []byte{0x00, 0x40, 0x00, 0x00, 'm', 'o', 'o', 'f'},
			budget: defaultFragmentBudget,
			reason: RefusedBoxTooLarge,
		},
	} {
		t.Run(each.name, func(t *testing.T) {
			counting := &byteCountingReader{from: bytes.NewReader(each.header)}
			err := readIngestBoxes(counting, each.budget, nil, func(ingestItem) error { return nil })

			var refused *errIngestRefused
			if !errors.As(err, &refused) || refused.reason != each.reason {
				t.Fatalf("err = %v, want a %s refusal", err, each.reason)
			}
			if counting.n != int64(len(each.header)) {
				t.Errorf("the reader took %d bytes and the header is %d: a payload byte was read",
					counting.n, len(each.header))
			}
		})
	}
}

// A body that stops inside a box is the dropped connection, and it is not the
// same answer as a body that stops between them.
func TestABodyThatStopsInsideABoxIsATruncation(t *testing.T) {
	fragment := testFragment(t, 1, 0, testVideoSamples(2, 3600), 512)
	if err := readIngestBoxes(bytes.NewReader(fragment[:len(fragment)-100]),
		defaultFragmentBudget, nil, func(ingestItem) error { return nil }); !errors.Is(err, errIngestTruncated) {
		t.Fatalf("err = %v, want errIngestTruncated", err)
	}
	if err := readIngestBoxes(bytes.NewReader(fragment),
		defaultFragmentBudget, nil, func(ingestItem) error { return nil }); err != nil {
		t.Fatalf("a whole fragment: %v", err)
	}
}

// The budget is per fragment and not per POST: a long-running POST delivers far
// more than one budget's worth of bytes and is not refused for it.
func TestTheBudgetIsPerFragmentAndNotPerRequest(t *testing.T) {
	const budget = 1 << 14
	body := encodeInit(t, testAVCInit(t, 90000))
	for i := range 40 {
		body = append(body, testFragment(t, uint32(i+1), uint64(i)*7200, testVideoSamples(2, 3600), 4096)...)
	}
	if int64(len(body)) <= budget {
		t.Fatalf("the test body is %d bytes and the budget is %d: it proves nothing", len(body), budget)
	}
	items, err := collect(body, budget)
	if err != nil {
		t.Fatalf("reading 40 fragments under a %d-byte per-fragment budget: %v", budget, err)
	}
	if len(items) != 41 {
		t.Fatalf("got %d items, want a header and 40 fragments", len(items))
	}
}

// An mdat with no moof, and a second moof before the first one's mdat, are both
// refused as malformed rather than decoded into something.
func TestBoxesThatDoNotMakeAFragmentAreRefused(t *testing.T) {
	lone := testFragment(t, 1, 0, testVideoSamples(1, 3600), 32)
	moofEnd := bytes.Index(lone, []byte("mdat")) - 4

	for _, each := range []struct {
		name string
		body []byte
	}{
		{name: "an mdat with no moof", body: lone[moofEnd:]},
		{name: "two moofs and one mdat", body: append(append([]byte{}, lone[:moofEnd]...), lone...)},
	} {
		t.Run(each.name, func(t *testing.T) {
			var refused *errIngestRefused
			err := readIngestBoxes(bytes.NewReader(each.body), defaultFragmentBudget, nil,
				func(ingestItem) error { return nil })
			if !errors.As(err, &refused) || refused.reason != RefusedFragmentMalformed {
				t.Fatalf("err = %v, want a %s refusal", err, RefusedFragmentMalformed)
			}
		})
	}
}

// The door limiter's byte bound is asked about the same bytes, and its refusal
// arrives already counted so the handler does not count it twice.
func TestTheDoorsByteBoundRefusesOnTheSameBytesAndIsAlreadyCounted(t *testing.T) {
	body := encodeInit(t, testAVCInit(t, 90000))
	body = append(body, testFragment(t, 1, 0, testVideoSamples(2, 3600), 4096)...)

	var delivered int
	err := readIngestBoxes(bytes.NewReader(body), defaultFragmentBudget,
		func(n int) error {
			delivered += n
			if delivered > 1024 {
				return ErrDoorLimit
			}
			return nil
		},
		func(ingestItem) error { return nil })

	var refused *errIngestRefused
	if !errors.As(err, &refused) || refused.reason != RefusedBytes {
		t.Fatalf("err = %v, want a %s refusal", err, RefusedBytes)
	}
	if !refused.counted {
		t.Error("the limiter's refusal is not marked as already counted, so it would be counted twice")
	}
}

// A box the fragment's budget has no room left for is refused as the fragment
// overrun it is, and not as a box too large — because the box would have fitted
// a fragment of its own, and an operator told otherwise would go looking at
// their box sizes rather than at their fragment duration.
func TestABoxTheFragmentHasNoRoomLeftForIsTheFragmentsOverrun(t *testing.T) {
	fragment := testFragment(t, 1, 0, testVideoSamples(1, 3600), 512)
	moofEnd := bytes.Index(fragment, []byte("mdat")) - 4
	// Thirty-two bytes short of the whole fragment: the mdat would fit a budget
	// of its own, and it does not fit what this fragment has left.
	budget := int64(len(fragment)) - 32

	counting := &byteCountingReader{from: bytes.NewReader(fragment)}
	err := readIngestBoxes(counting, budget, nil, func(ingestItem) error { return nil })

	var refused *errIngestRefused
	if !errors.As(err, &refused) || refused.reason != RefusedFragmentTooLarge {
		t.Fatalf("err = %v, want a %s refusal", err, RefusedFragmentTooLarge)
	}
	if counting.n != int64(moofEnd)+8 {
		t.Errorf("the reader took %d bytes and the moof plus the mdat header is %d: "+
			"a payload byte was read", counting.n, moofEnd+8)
	}
}

// freeBoxReader is an endless stream of well-formed 1 KiB free boxes: padding
// no receiver has to keep and every receiver has to read.
type freeBoxReader struct{ pending []byte }

func (r *freeBoxReader) Read(p []byte) (int, error) {
	if len(r.pending) == 0 {
		box := make([]byte, 1024)
		box[2], box[3] = 0x04, 0x00
		copy(box[4:], "free")
		r.pending = box
	}
	n := copy(p, r.pending)
	r.pending = r.pending[n:]
	return n, nil
}

type byteCountingReader struct {
	from io.Reader
	n    int64
}

func (r *byteCountingReader) Read(p []byte) (int, error) {
	n, err := r.from.Read(p)
	r.n += int64(n)
	return n, err
}

// The reader's own invariant, tested directly rather than only through the box
// loop: it never hands a caller a byte past the budget, whatever the caller
// asks for.
//
// boundIngestBox is what refuses in practice — it reads a box's declared size
// and refuses before mp4ff allocates — so this clause is the invariant that
// holds if a box shape ever gets past that check. Untested it would be a
// comment; tested it is the reason the budget is a reader type at all.
func TestTheBudgetReaderNeverDeliversPastTheBudget(t *testing.T) {
	reader := &budgetReader{from: &freeBoxReader{}, budget: 10, remaining: 10}

	buffer := make([]byte, 64)
	n, err := reader.Read(buffer)
	if err != nil {
		t.Fatalf("the first read: %v", err)
	}
	if n != 10 {
		t.Errorf("the first read took %d bytes and the budget was 10", n)
	}
	if _, err := reader.Read(buffer); err == nil {
		t.Fatal("a read past the budget was not refused")
	} else {
		var refused *errIngestRefused
		if !errors.As(err, &refused) || refused.reason != RefusedFragmentTooLarge {
			t.Fatalf("err = %v, want a %s refusal", err, RefusedFragmentTooLarge)
		}
		// The budget in force, and not defaultFragmentBudget (dev-553).
		if !strings.Contains(err.Error(), "the 10-byte budget") {
			t.Errorf("the refusal %q does not name the 10-byte budget it was built with", err)
		}
	}
	if reader.read != 10 {
		t.Errorf("the reader took %d bytes off the body in total, want 10", reader.read)
	}
}

// The box mp4ff v0.56.0 still amplifies through is refused before any decoder
// runs, at any depth.
//
// A 478-byte moof carrying one `alst` sample-group entry whose
// `description_length` is near 2^32 made mp4ff allocate **4 GB** —
// DecodeSgpdSR never bounds that field against the box it came out of, and
// DecodeAlstSampleGroupEntry sizes two slices from it. Measured with pprof:
// 99.85% of allocated space and 96% of CPU in that one function, seven seconds
// on one input, found by FuzzCMAFIngestFragment.
//
// The refusal is asserted at three depths, because the amplifying box is nested
// two containers deep in the input that found it and a scan that only looked at
// the top level would have missed it.
func TestTheBoxThatStillAmplifiesIsRefusedBeforeAnyDecoderRuns(t *testing.T) {
	// An sgpd whose single alst entry declares nearly 4 GiB of description.
	payload := []byte{0x01, 0x00, 0x00, 0x00, 'a', 'l', 's', 't'}
	payload = binary.BigEndian.AppendUint32(payload, 0)          // default_length
	payload = binary.BigEndian.AppendUint32(payload, 1)          // entry_count
	payload = binary.BigEndian.AppendUint32(payload, 0xfffffff0) // description_length
	payload = append(payload, 0x00, 0x01, 0x00, 0x00)            // roll_count, first_output_sample
	sgpd := testBox("sgpd", payload)

	for _, each := range []struct {
		name string
		body []byte
	}{
		{name: "at the top level", body: sgpd},
		{name: "one container deep", body: testBox("moof", sgpd)},
		{name: "two containers deep", body: testBox("moof", testBox("traf", sgpd))},
	} {
		t.Run(each.name, func(t *testing.T) {
			var refused *errIngestRefused
			err := readIngestBoxes(bytes.NewReader(each.body), defaultFragmentBudget, nil,
				func(ingestItem) error { return nil })
			if !errors.As(err, &refused) || refused.reason != RefusedBoxNotAllowed {
				t.Fatalf("err = %v, want a %s refusal", err, RefusedBoxNotAllowed)
			}
			if !strings.Contains(refused.detail, "sgpd") {
				t.Errorf("the refusal does not name the box: %s", refused.detail)
			}
		})
	}

	// And nesting alone is refused, so a peer cannot spend this node's stack on
	// containers with nothing in them.
	deep := testBox("free", nil)
	for range maxIngestBoxDepth + 2 {
		deep = testBox("moof", deep)
	}
	var refused *errIngestRefused
	err := readIngestBoxes(bytes.NewReader(deep), defaultFragmentBudget, nil,
		func(ingestItem) error { return nil })
	if !errors.As(err, &refused) || refused.reason != RefusedBoxNotAllowed {
		t.Fatalf("err = %v, want a %s refusal for the nesting", err, RefusedBoxNotAllowed)
	}
}

// fatChild is the shape that defeated the tree walk: a moof whose mfhd
// declares far more than the eight bytes its decoder reads, with the denied box
// sitting in the difference. The walk steps over the declared size and sees
// nothing; mp4ff continues from what the decoder consumed and sees everything.
func fatChild(hidden []byte) []byte {
	mfhd := testBox("mfhd", append([]byte{0, 0, 0, 0, 0, 0, 0, 1}, hidden...))
	// The mfhd keeps its declared size and gives up its children to the moof,
	// so the bytes are in the moof either way and only the walk disagrees.
	return testBox("moof", mfhd)
}

// testBox wraps a payload in a box header.
func testBox(name string, payload []byte) []byte {
	out := binary.BigEndian.AppendUint32(nil, uint32(8+len(payload)))
	out = append(out, name...)
	return append(out, payload...)
}

// A box tree this receiver cannot walk is refused rather than abandoned, and
// the amplifying box behind such a tree never reaches a decoder.
//
// The first version of the scan gave up silently when a child's declared size
// did not fit what remained, on the reasoning that mp4ff would report the
// malformation itself. The fuzz target went through the gap in one run: an
// `mfhd` declaring 18 bytes instead of 16 desynchronises this walk from
// mp4ff's, the walk gives up, and mp4ff then reaches an `sgpd` the scan never
// looked at — 4.67 GiB, the same function as before.
func TestABoxTreeThatCannotBeWalkedIsRefusedRatherThanAbandoned(t *testing.T) {
	// An sgpd behind a child whose declared size overruns its parent.
	sgpd := testBox("sgpd", []byte{0x01, 0x00, 0x00, 0x00, 'a', 'l', 's', 't',
		0, 0, 0, 0, 0, 0, 0, 1, 0xff, 0xff, 0xff, 0xf0, 0x00, 0x01, 0x00, 0x00})
	overrunning := testBox("mfhd", []byte{0, 0, 0, 0, 0, 0, 0, 1})
	overrunning[3] += 8 // declares eight bytes more than it carries
	body := testBox("moof", append(overrunning, sgpd...))

	var refused *errIngestRefused
	err := readIngestBoxes(bytes.NewReader(body), defaultFragmentBudget, nil,
		func(ingestItem) error { return nil })
	if !errors.As(err, &refused) {
		t.Fatalf("err = %v, want a refusal", err)
	}
	if refused.reason != RefusedFragmentMalformed && refused.reason != RefusedBoxNotAllowed {
		t.Fatalf("reason = %q, want the tree refused as malformed or the box refused by name",
			refused.reason)
	}
	if !strings.Contains(refused.detail, "cannot be walked") &&
		!strings.Contains(refused.detail, "sgpd") {
		t.Errorf("the refusal says neither which box nor that the tree is unwalkable: %s",
			refused.detail)
	}
}

// The two numbers in the container table that can be wrong, pinned from both
// sides: a well-formed header of each codec walks clean, and a denied box
// hidden where the table says to look is found.
//
// The visual offset was wrong once — 70 rather than 78, the SampleEntry's own
// eight bytes counted twice — and the walk then read an avc1's `depth` and
// `pre_defined` fields (0x0018, 0xffff) as a box header and refused every
// well-formed AVC header in the suite. Seven tests said so at once, which is
// why both directions are asserted here rather than one.
func TestAWellFormedHeaderPassesTheScanAndAHiddenSgpdDoesNot(t *testing.T) {
	clean := func(name string, body []byte) {
		t.Helper()
		if err := readIngestBoxes(bytes.NewReader(body), defaultFragmentBudget, nil,
			func(ingestItem) error { return nil }); err != nil {
			t.Errorf("a well-formed %s walked into a refusal: %v", name, err)
		}
	}
	clean("AVC header", encodeInit(t, testAVCInit(t, 90000)))
	clean("AAC header", encodeInit(t, testAACInit(t, 48000)))
	clean("fragment", testFragment(t, 1, 0, testVideoSamples(2, 3600), 64))

	// And the denied box is found wherever it is, including behind a child
	// that declares more than its decoder consumes — a 117-byte mfhd whose
	// decoder takes 8, which is exactly how the fuzz target got past the
	// tree-walking version of this check for another 4.6 GiB.
	sgpd := testBox("sgpd", []byte{0x01, 0x00, 0x00, 0x00, 'a', 'l', 's', 't',
		0, 0, 0, 0, 0, 0, 0, 1, 0xff, 0xff, 0xff, 0xf0, 0x00, 0x01, 0x00, 0x00})
	for _, each := range []struct {
		name string
		body []byte
	}{
		{name: "inside stbl", body: testBox("moov", testBox("trak", testBox("mdia",
			testBox("minf", testBox("stbl", sgpd)))))},
		{name: "inside a traf", body: testBox("moof", testBox("traf", sgpd))},
		{name: "behind a child that declares more than it consumes", body: fatChild(sgpd)},
	} {
		t.Run(each.name, func(t *testing.T) {
			var refused *errIngestRefused
			err := readIngestBoxes(bytes.NewReader(each.body), defaultFragmentBudget, nil,
				func(ingestItem) error { return nil })
			if !errors.As(err, &refused) || refused.reason != RefusedBoxNotAllowed {
				t.Fatalf("err = %v, want a %s refusal", err, RefusedBoxNotAllowed)
			}
		})
	}
}

// The scan is checked against a real muxer's bytes and not only against the
// ones mp4ff's own writer produces.
//
// This matters more than it looks. Every other test here builds its header with
// mp4.CreateEmptyInit, so the container table is validated against the writer
// that shares the reader's assumptions — and a real muxer emits boxes that
// writer does not (btrt, pasp, colr, an edts, a uuid). A container offset that
// is right for mp4ff's output and wrong for ffmpeg's would pass this whole file
// and fail the lane, which is the worst place to find it.
//
// The bytes are test/cmafposter's committed fixture: ffmpeg 9.0.1's dash muxer
// over internal/channel/testdata/capture.ts, derived by that package's gen.go
// and therefore re-derivable rather than opaque. Read by relative path because
// a second copy inside this package would be a second thing to keep equal.
func TestARealMuxersHeadersAndFragmentsWalkTheScanClean(t *testing.T) {
	fixture := filepath.Join("..", "..", "test", "cmafposter", "testdata")
	for _, name := range []string{
		filepath.Join("stream0", "init.cmf"), filepath.Join("stream0", "0001.cmf"),
		filepath.Join("stream1", "init.cmf"), filepath.Join("stream1", "0001.cmf"),
	} {
		body, err := os.ReadFile(filepath.Join(fixture, name))
		if err != nil {
			t.Fatalf("reading the committed fixture %s: %v", name, err)
		}
		items := 0
		if err := readIngestBoxes(bytes.NewReader(body), defaultFragmentBudget, nil,
			func(ingestItem) error { items++; return nil }); err != nil {
			t.Errorf("ffmpeg's %s walked into a refusal: %v", name, err)
		}
		if items != 1 {
			t.Errorf("ffmpeg's %s produced %d items, want 1", name, items)
		}
	}

	// And the whole of both tracks reaches units, which is the decode and not
	// only the scan: a container offset that let the scan pass and the decoder
	// misread would show up here.
	for _, track := range []struct{ dir, id string }{{"stream0", "v"}, {"stream1", "a"}} {
		state := &cmafTrack{id: api.TrackID(track.id)}
		var units []api.MediaUnit
		for _, object := range []string{"init.cmf", "0001.cmf", "0002.cmf"} {
			body, err := os.ReadFile(filepath.Join(fixture, track.dir, object))
			if err != nil {
				t.Fatal(err)
			}
			if err := readIngestBoxes(bytes.NewReader(body), defaultFragmentBudget, nil,
				func(item ingestItem) error {
					if item.Init != nil {
						_, _, err := state.header(item.Init)
						return err
					}
					_, err := state.units(item.Fragment, time.Unix(0, 0), &units)
					return err
				}); err != nil {
				t.Fatalf("%s/%s: %v", track.dir, object, err)
			}
		}
		if len(units) == 0 {
			t.Errorf("%s produced no units", track.dir)
		}
		if state.inexact {
			t.Errorf("%s converted inexactly, and both of the muxer's timescales divide 90 kHz "+
				"exactly at these frame sizes", track.dir)
		}
	}
}
