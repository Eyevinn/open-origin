package preview

import (
	"bytes"
	"encoding/hex"
	"errors"
	"image"
	"image/jpeg"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// FuzzPreviewDecode drives the whole hardened path over attacker-controlled bytes:
// parameter sets and access unit both come from the fuzzer, and what is asserted
// is the boundary rather than the picture.
//
// It fuzzes Decoder.JPEG and neither decoder, which is the deliberate choice.
// hi264 and hi265 have their own fuzzing and their own bugs are their own to fix;
// open-origin's claim is that none of them can reach past this boundary — so the
// properties here are the ones MON-4 promises an operator, and every one of them
// would still have to hold if the decoder underneath were replaced tomorrow:
//
//   - the call returns; it does not hang, whatever the input
//   - it does not panic; a panic inside the decoder is recovered and counted
//   - every failure carries one of the four bounded reasons (MON-12)
//   - no more than one decode ever ran at a time
//   - a picture that comes back is a real JPEG, and no larger than the budget
//     admitted
//
// The pre-parse helpers are exercised directly too, because they run before any
// decoder does and a panic in them would be a panic outside the goroutine that
// has the recover on it.
//
// The codec is fuzzed as well, and it is a bool rather than a codec identity
// because only two of them have a decoder: the mutator spends its budget on the
// bytes, where the bugs are, rather than on a string it would almost never guess
// correctly. Three records go in either way — an AVC epoch is an SPS and a PPS
// with a third the walk will ignore, and an HEVC one is the VPS, SPS and PPS
// hi265 needs to see in the list.
func FuzzPreviewDecode(f *testing.F) {
	seedPreviewCorpus(f)

	f.Fuzz(func(t *testing.T, useHEVC bool, first, second, third, payload []byte) {
		latest := fuzzedIDR(useHEVC, first, second, third, payload)

		// The two pre-parse walks, on their own, outside any recover.
		bound := defaultBudget().maxAccessUnitNALUs(latest.Codec)
		if nalus, err := splitNALUs(framedSample(latest.Records, latest.Payload), bound); err == nil {
			for _, nalu := range nalus {
				_ = boundSPS(nalu)
			}
		}

		budget := Budget{Deadline: 5 * time.Second, MaxPixels: defaultMaxPixels}
		cells := NewCells()
		// Nothing steps this clock: a hung decode shows as the run's timeout,
		// not as ReasonBudget (#1433).
		decoder := New(Options{
			Cells:   cells,
			Clock:   timing.NewScriptedClock(epoch),
			Budget:  budget,
			Cadence: time.Second,
		})
		cells.For("ch").Put(latest.Codec, latest.Records, latest.Payload, epoch)
		overlap := watch(decoder)

		picture, err := decoder.JPEG(t.Context(), "ch")
		if err != nil {
			requireBoundedReason(t, err)
			if picture.Bytes != nil {
				t.Fatal("a failed decode still produced an image")
			}
		} else {
			decoded, decodeErr := jpeg.Decode(bytes.NewReader(picture.Bytes))
			if decodeErr != nil {
				t.Fatalf("a successful decode produced something that is not a JPEG: %v", decodeErr)
			}
			if pixels := decoded.Bounds().Dx() * decoded.Bounds().Dy(); pixels > budget.MaxPixels {
				t.Fatalf("a %d-sample picture came back under a %d-sample budget",
					pixels, budget.MaxPixels)
			}
		}

		if peak := overlap.Peak(); peak > 1 {
			t.Fatalf("%d decodes ran at once for one request", peak)
		}
	})
}

// FuzzPreviewImage is FuzzPreviewDecode for the decode-to-image half a
// thumbnail tile is made from (#479): the same corpus, through Decoder.Image,
// then Tile and Sheet, so the scaler and the compositor see every picture size
// the mutator can get past the budget. The boundary asserted is the same — the
// call returns, it does not panic, a failure carries a bounded reason, a picture
// is inside the pixel budget — plus the tile's own: never wider than 320 and
// never wider than the picture.
func FuzzPreviewImage(f *testing.F) {
	seedPreviewCorpus(f)

	f.Fuzz(func(t *testing.T, useHEVC bool, first, second, third, payload []byte) {
		budget := Budget{Deadline: 5 * time.Second, MaxPixels: defaultMaxPixels}
		decoder := New(Options{Cells: NewCells(), Budget: budget, Cadence: defaultCadence})

		picture, err := decoder.Image(t.Context(), "fuzz", fuzzedIDR(useHEVC, first, second, third, payload))
		if err != nil {
			requireBoundedReason(t, err)
			if picture != nil {
				t.Fatal("a failed decode still produced a picture")
			}
			return
		}
		bounds := picture.Bounds()
		if pixels := bounds.Dx() * bounds.Dy(); pixels > budget.MaxPixels {
			t.Fatalf("a %d-sample picture came back under a %d-sample budget", pixels, budget.MaxPixels)
		}

		width, height := TileSize(bounds.Dx(), bounds.Dy(), 1, 1)
		tile := Tile(picture, width, height)
		if width := tile.Bounds().Dx(); width > tileWidth || width > bounds.Dx() {
			t.Fatalf("a %v picture gave a %v tile", bounds.Size(), tile.Bounds().Size())
		}
		if _, err := Sheet(width, height, [SheetTiles]*image.NRGBA{tile, nil, picture}); err != nil {
			t.Fatalf("composing a sheet of a %v picture: %v", bounds.Size(), err)
		}
	})
}

// fuzzedIDR is the access unit both fuzz targets build from the mutator's
// arguments.
func fuzzedIDR(useHEVC bool, first, second, third, payload []byte) *IDR {
	codec := api.CodecAVC
	if useHEVC {
		codec = api.CodecHEVC
	}
	return &IDR{
		Seq:     1,
		Codec:   codec,
		Records: [][]byte{first, second, third},
		Payload: payload,
	}
}

// requireBoundedReason is MON-12's half of both fuzz targets: every failure is
// a Failure, under one of the four reasons.
func requireBoundedReason(t *testing.T, err error) {
	t.Helper()
	var failure *Failure
	if !errors.As(err, &failure) {
		t.Fatalf("a failed decode returned %v, which carries no bounded reason", err)
	}
	if !bytes.Contains([]byte(reasonList()), []byte(failure.Reason)) {
		t.Fatalf("a failed decode reported reason %q, outside MON-12's bounded set %v",
			failure.Reason, reasons())
	}
}

// seedPreviewCorpus is both fuzz targets' seeds, described on FuzzPreviewDecode.
func seedPreviewCorpus(f *testing.F) {
	f.Helper()

	records, payload := generatedIDR(f, 64, 64)
	f.Add(false, records[0], records[1], []byte(nil), payload)
	f.Add(false, records[0], records[1], []byte(nil), payload[:len(payload)/2])
	f.Add(false, records[0], []byte(nil), []byte(nil), []byte(nil))

	// internal/demux/es's committed crasher: a sequence parameter set that asks
	// mp4ff for a hundred terabytes.
	crafted, err := hex.DecodeString("277a30308c8c8c8c00002f00000000000000303030303030303058000030")
	if err != nil {
		f.Fatal(err)
	}
	f.Add(false, crafted, []byte{0x28}, []byte(nil), payload)

	f.Add(false, []byte{0x67}, []byte{0x68}, []byte(nil), []byte{0, 0, 0, 1, 0x65})
	f.Add(false, []byte{}, []byte{}, []byte(nil), []byte{0xff, 0xff, 0xff, 0xff, 0x65})
	f.Add(false, []byte(nil), []byte(nil), []byte(nil), []byte(nil))

	// The HEVC seeds, in the three shapes worth starting a mutation from: an
	// access unit that decodes end to end, the same one with the picture
	// parameter set that panicked hi265 until v0.6.2 refused its QP, so that the
	// mutator starts one field from a recover, and a real 10-bit set so that the named refusal is one flip away
	// from everything around it.
	//
	// The 10-bit set is capture-hevc-hdr10.ts's own, so the two sides of that
	// capture's claim are seeded from the same bytes: the demux packages it and
	// the preview refuses it.
	hevcRecordSet, hevcPayload := generatedHEVCIDR(f, 64, 64)
	f.Add(true, hevcRecordSet[0], hevcRecordSet[1], hevcRecordSet[2], hevcPayload)
	f.Add(true, hevcRecordSet[0], hevcRecordSet[1], hevcRecordSet[2], hevcPayload[:len(hevcPayload)/2])
	poisonedRecordSet := hevcRecords(f, hevcRecordSet, qpBelowRangeHEVCPPS)
	f.Add(true, poisonedRecordSet[0], poisonedRecordSet[1], poisonedRecordSet[2], hevcPayload)
	f.Add(true, hevcRecordSet[0], hdr10HEVCSPS, hevcRecordSet[2], hevcPayload)

	// #112's vector and its legal neighbour, seeded as picture parameter sets
	// against the conforming VPS and SPS they belong beside. hi265 turns
	// num_tile_columns_minus1 + 1 into a make([]int, n) before any geometry check,
	// so the first two are an 8 GB allocation each if admit stops looking at the
	// sequence parameter set; the third is the widest grid Annex A permits, and it
	// is here so the mutator has a legal tiled stream a single bit away from an
	// illegal one in either direction.
	f.Add(true, hevcRecordSet[0], hevcRecordSet[1], craftedHEVCPPS(1<<30, 0), hevcPayload)
	f.Add(true, hevcRecordSet[0], hevcRecordSet[1], craftedHEVCPPS(0, 1<<30), hevcPayload)
	f.Add(true, hevcRecordSet[0], hevcRecordSet[1], craftedHEVCPPS(maxTileColumns-1, maxTileRows-1),
		hevcPayload)

	// And a real encoder's parameter sets, which is a different shape again:
	// hi265's generator writes the sets it needs for its own slices, and these
	// are ffmpeg's for internal/demux/testdata/capture-hevc.ts and its Main 10
	// sibling capture-hevc-hdr10.ts — a different profile, tier and level, a VUI,
	// and the emulation-prevention sequences a real set carries. They are copied rather than read out of that package's
	// testdata for the reason every fixture in this tree is copied: a fixture
	// shared between two packages is a fixture neither one can change. The
	// payload beside them is not that capture's, so this seed does not decode —
	// what it seeds is the parse.
	f.Add(true, captureHEVCVPS, captureHEVCSPS, captureHEVCPPS, hevcPayload)
	f.Add(true, captureHEVCVPS, captureHEVCSPS, captureHEVCPPS, []byte(nil))
	f.Add(true, hdr10HEVCVPS, hdr10HEVCSPS, hdr10HEVCPPS, hevcPayload)
	f.Add(true, hdr10HEVCVPS, hdr10HEVCSPS, hdr10HEVCPPS, []byte(nil))
}

func reasonList() string {
	var out []byte
	for _, reason := range reasons() {
		out = append(out, ' ')
		out = append(out, reason...)
	}
	return string(out)
}

// refusedDecodes is how many the soak below drives. Ten thousand is MON-4's own
// number and it is not arbitrary: it is roughly a day of an operator refreshing
// a broken channel's preview every eight seconds, which is the shape of the real
// abuse — not a burst, a patient loop.
const refusedDecodes = 10_000

// TestTenThousandRefusedDecodesLeaveTheHeapFlat is the proof MON-4 asks for, and
// it is a leak test rather than a correctness test: every one of these decodes is
// refused, and the question is only whether the refusals accumulate.
//
// The corpus is deliberately malformed in several different ways, because the
// leak shapes differ: a refusal that never reaches a decoder exercises this
// package's own allocations, one that reaches it and fails inside exercises the
// decoder's, and one that panics exercises the recover's. A run over one
// malformed input would prove one of the three.
//
// It says three because there are now three, which is #66. Until hi265 landed,
// the third shape was a sentence in this comment and nothing else: the histogram
// this test logs never had a `panic` bucket in it, because no entry could produce
// one — hi264 refuses hostile input rather than panicking on it — and the vacuity
// guard below did not insist on the reason it could not have seen. The entry that
// closed it was qpBelowRangeHEVCPPS: a conforming HEVC access unit with one
// picture parameter set field set so that hi265 dequantized at a negative QP, a
// real decoder panic over crafted bytes. hi265 v0.6.2 refuses that QP, and no
// bitstream is known to panic it since, so the `panic` bucket is filled by an
// injected panic over a conforming 32x32 access unit, and that entry is what
// shows a recover leaks nothing; whether a bitstream can reach the recover is
// what this run no longer shows. The QP entry stays, as a refusal from inside
// hi265.
//
// Flat is asserted on the Go heap after a forced collection, plus the goroutine
// count. In a pure-Go process with no cgo the resident set *is* the runtime's
// heap plus a fixed base, so a heap that does not grow across ten thousand
// refusals is the fact "RSS is flat" is made of; the goroutine count is the other
// half, because the decode permit is returned by a goroutine and a leaked one
// would hold both the memory and the permit.
func TestTenThousandRefusedDecodesLeaveTheHeapFlat(t *testing.T) {
	if testing.Short() {
		t.Skip("ten thousand decodes is not a -short test")
	}

	records, payload := generatedIDR(t, 64, 64)
	smallRecords, smallPayload := generatedIDR(t, 32, 32)
	crafted, err := hex.DecodeString("277a30308c8c8c8c00002f00000000000000303030303030303058000030")
	if err != nil {
		t.Fatal(err)
	}

	// Corrupted inside the NAL unit and not across it: the four-byte length
	// prefix and the NAL header stay intact, so this access unit walks cleanly,
	// measures cleanly, and is handed to hi264 — which is the point of it. A
	// blanket XOR would break the framing and be refused by this package's own
	// walk, leaving the decoder never reached and the run proving less than it
	// looks like it proves.
	corrupt := bytes.Clone(smallPayload)
	for i := 5; i < len(corrupt); i++ {
		corrupt[i] ^= 0x5A
	}

	// The HEVC half, at the two sizes the budget below sits between, so that the
	// same corpus carries entries refused on either side of it for both codecs.
	hevcSets, hevcPayload := generatedHEVCIDR(t, 64, 64)
	smallHEVCRecords, smallHEVCPayload := generatedHEVCIDR(t, 32, 32)
	qpRecords := hevcRecords(t, smallHEVCRecords, qpBelowRangeHEVCPPS)
	// A clean 32x32 access unit, distinct from every other entry by its bytes,
	// that the work below panics on.
	panickingHEVC := bytes.Clone(smallHEVCPayload)
	panickingHEVC = append(panickingHEVC, 0, 0, 0, 0)

	// Truncated rather than corrupted, which is not the arbitrary choice it looks
	// like: hi265 reconstructs a garbled picture from a garbled slice and returns
	// it, so a corrupted entry would decode and this run would prove nothing about
	// refusals. See truncatedHEVCPayload.
	truncatedHEVC := truncatedHEVCPayload(t, smallHEVCPayload)

	corpus := []*IDR{
		// Refused before hi264: the allocation bound.
		{Codec: api.CodecAVC, Records: [][]byte{crafted}, Payload: payload},
		// Refused before hi264: the pixel budget. 64x64 is four times the
		// ceiling set below.
		{Codec: api.CodecAVC, Records: records, Payload: payload},
		// Refused before hi264: not framed as an access unit at all.
		{Codec: api.CodecAVC, Records: records, Payload: []byte{0xff, 0xff, 0xff, 0xff, 0x65}},
		// Refused before hi264: nothing to measure the picture with.
		{Codec: api.CodecAVC, Payload: payload},
		// Admitted at 32x32 and then fails inside hi264 — the AVC entry that
		// reaches the decoder, and the reason the budget below is set exactly at
		// the boundary between the two sizes.
		{Codec: api.CodecAVC, Records: smallRecords, Payload: corrupt},
		// The same four shapes over the other codec, because the allocations
		// differ on both sides of the boundary: this package parses a different
		// sequence parameter set, and hi265's frame carries a per-sample flag
		// plane hi264's does not.
		{Codec: api.CodecHEVC, Records: hevcSets, Payload: hevcPayload},
		{Codec: api.CodecHEVC, Records: hevcSets, Payload: []byte{0xff, 0xff, 0xff, 0xff, 0x26}},
		{Codec: api.CodecHEVC, Payload: hevcPayload},
		{Codec: api.CodecHEVC, Records: smallHEVCRecords, Payload: truncatedHEVC},
		// The set #66 was opened for: admitted at 32x32 and refused inside
		// hi265 at SliceQpY -1, where it used to panic.
		{Codec: api.CodecHEVC, Records: qpRecords, Payload: smallHEVCPayload},
		// And the entry that puts a `panic` in the histogram this test logs,
		// which the vacuity guard below insists on seeing: admitted at 32x32,
		// and then the work panics.
		{Codec: api.CodecHEVC, Records: smallHEVCRecords, Payload: panickingHEVC},
		// A standing refusal that must not take the permit.
		{Codec: api.CodecAV1, Records: records, Payload: payload},
	}

	cells := NewCells()
	clock := timing.NewScriptedClock(epoch)
	cell := cells.For("ch")
	decoder := New(Options{
		Cells:   cells,
		Clock:   clock,
		Budget:  Budget{Deadline: 5 * time.Second, MaxPixels: 32 * 32},
		Cadence: time.Nanosecond,
	})
	decode := decoder.work
	decoder.work = func(idr *IDR, budget Budget) ([]byte, error) {
		if bytes.Equal(idr.Payload, panickingHEVC) {
			panic("runtime error: index out of range [-1]")
		}
		return decode(idr, budget)
	}

	seen := map[Reason]int{}
	reached := 0
	drive := func(n int) {
		for i := range n {
			latest := corpus[i%len(corpus)]
			cell.Put(latest.Codec, latest.Records, latest.Payload, epoch)
			clock.Advance(time.Second)
			_, err := decoder.JPEG(t.Context(), "ch")
			if err == nil {
				t.Fatalf("corpus entry %d decoded; this run proves nothing about refusals", i%len(corpus))
			}
			var failure *Failure
			if !errors.As(err, &failure) {
				t.Fatalf("corpus entry %d failed without a bounded reason: %v", i%len(corpus), err)
			}
			seen[failure.Reason]++
			// The one entry that is meant to get past every pre-parse gate and
			// into the decoder, identified by the sentence only that path
			// produces.
			if strings.HasPrefix(failure.Detail, "decoding the access unit") ||
				failure.Reason == ReasonPanic {
				reached++
			}
		}
	}

	// A warm-up first: the first pass allocates the counters, the decoder's
	// maps, and whatever hi264 keeps per size. Measuring from cold would report
	// that one-off as growth.
	drive(len(corpus) * 20)
	before, beforeGoroutines := heapInUse(), runtime.NumGoroutine()

	drive(refusedDecodes)
	after, afterGoroutines := heapInUse(), runtime.NumGoroutine()

	// Every refusal path was actually walked. Without this the run could pass
	// while refusing everything at the first gate, which would say nothing about
	// the two paths that allocate most: the one that reaches a decoder and the
	// one that recovers from it.
	//
	// ReasonPanic is in this list now, and it is the whole of #66: the guard used
	// to require the two reasons the corpus could not avoid producing and to stay
	// silent about the one it could never produce at all. A corpus that stops
	// panicking — because a decoder was fixed, or because the entry that panics
	// was quietly dropped — now fails here rather than passing with an emptier
	// histogram and the same doc comment.
	for _, reason := range []Reason{ReasonBudget, ReasonUnsupported, ReasonPanic} {
		if seen[reason] == 0 {
			t.Errorf("no refusal in %d decodes was a %q; the corpus does not exercise that path",
				refusedDecodes, reason)
		}
	}
	// No elapsed bound on these ten thousand calls: the deadline is on the
	// decoder's clock, which is scripted here, so how long real compute took on
	// this machine is not this test's verdict (user decision, 2026-11-09, #1433).
	// That the deadline fires is TestADecodeThatOverrunsTheDeadlineIsAbandonedNotAwaited.
	if reached == 0 {
		t.Errorf("no refusal in %d decodes reached a decoder; the corpus never gets past the budget",
			refusedDecodes)
	}
	t.Logf("%d refused decodes by reason: %v, of which %d reached the decoder",
		refusedDecodes, seen, reached)

	// A tolerance rather than equality: the heap is a live allocator and the
	// test's own frames are in it. What is being refused is *accumulation* — a
	// leak of even a kilobyte per refusal would be ten megabytes here, two
	// orders of magnitude past this bar.
	const tolerance = 1 << 20
	if after > before+tolerance {
		t.Errorf("%d refused decodes grew the heap from %d to %d bytes (+%d); refusals are accumulating",
			refusedDecodes, before, after, after-before)
	}
	if afterGoroutines > beforeGoroutines {
		t.Errorf("%d refused decodes left %d goroutines behind; each one holds a decode permit",
			refusedDecodes, afterGoroutines-beforeGoroutines)
	}
}

// heapInUse is the live heap after a forced collection, twice: the first pass
// runs finalizers and the second collects what they freed, which is what makes
// two readings taken this way comparable.
func heapInUse() uint64 {
	runtime.GC()
	runtime.GC()

	var stats runtime.MemStats
	runtime.ReadMemStats(&stats)
	return stats.HeapAlloc
}
