package preview

import (
	"bytes"
	"encoding/hex"
	"errors"
	"image/jpeg"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/fluxpackr/internal/timing"
	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// FuzzPreviewDecode drives the whole hardened path over attacker-controlled bytes:
// parameter sets and access unit both come from the fuzzer, and what is asserted
// is the boundary rather than the picture.
//
// It fuzzes Decoder.JPEG and not hi264, which is the deliberate choice. hi264 has
// its own fuzzing and its own bugs are its own to fix; fluxpackr's claim is that
// none of them can reach past this boundary — so the properties here are the ones
// MON-4 promises an operator, and every one of them would still have to hold if
// the decoder underneath were replaced tomorrow:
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
func FuzzPreviewDecode(f *testing.F) {
	records, payload := generatedIDR(f, 64, 64)
	f.Add(records[0], records[1], payload)
	f.Add(records[0], records[1], payload[:len(payload)/2])
	f.Add(records[0], []byte(nil), []byte(nil))

	// internal/demux/es's committed crasher: a sequence parameter set that asks
	// mp4ff for a hundred terabytes.
	crafted, err := hex.DecodeString("277a30308c8c8c8c00002f00000000000000303030303030303058000030")
	if err != nil {
		f.Fatal(err)
	}
	f.Add(crafted, []byte{0x28}, payload)

	f.Add([]byte{0x67}, []byte{0x68}, []byte{0, 0, 0, 1, 0x65})
	f.Add([]byte{}, []byte{}, []byte{0xff, 0xff, 0xff, 0xff, 0x65})
	f.Add([]byte(nil), []byte(nil), []byte(nil))

	f.Fuzz(func(t *testing.T, sps, pps, payload []byte) {
		latest := &IDR{
			Seq:     1,
			Codec:   api.CodecAVC,
			Records: [][]byte{sps, pps},
			Payload: payload,
		}

		// The two pre-parse walks, on their own, outside any recover.
		if nalus, err := splitAVC(avcSample(latest.Records, latest.Payload)); err == nil {
			for _, nalu := range nalus {
				_ = boundSPS(nalu)
			}
		}

		budget := Budget{Deadline: 5 * time.Second, MaxPixels: defaultMaxPixels}
		cells := NewCells()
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
			var failure *Failure
			if !errors.As(err, &failure) {
				t.Fatalf("a failed decode returned %v, which carries no bounded reason", err)
			}
			if !bytes.Contains([]byte(reasonList()), []byte(failure.Reason)) {
				t.Fatalf("a failed decode reported reason %q, outside MON-12's bounded set %v",
					failure.Reason, reasons())
			}
			if picture.Bytes != nil {
				t.Fatal("a failed decode still produced an image")
			}
		} else {
			image, decodeErr := jpeg.Decode(bytes.NewReader(picture.Bytes))
			if decodeErr != nil {
				t.Fatalf("a successful decode produced something that is not a JPEG: %v", decodeErr)
			}
			if pixels := image.Bounds().Dx() * image.Bounds().Dy(); pixels > budget.MaxPixels {
				t.Fatalf("a %d-sample picture came back under a %d-sample budget",
					pixels, budget.MaxPixels)
			}
		}

		if peak := overlap.Peak(); peak > 1 {
			t.Fatalf("%d decodes ran at once for one request", peak)
		}
	})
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
// leak shapes differ: a refusal that never reaches hi264 exercises this package's
// own allocations, one that reaches it and fails inside exercises the decoder's,
// and one that panics exercises the recover's. A run over one malformed input
// would prove one of the three.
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
		// Admitted at 32x32 and then fails, or panics, inside hi264 — the only
		// entry that reaches the decoder, and the reason the budget below is set
		// exactly at the boundary between the two sizes.
		{Codec: api.CodecAVC, Records: smallRecords, Payload: corrupt},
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

	seen := map[Reason]int{}
	reached := 0
	var slowest time.Duration
	drive := func(n int) {
		for i := range n {
			latest := corpus[i%len(corpus)]
			cell.Put(latest.Codec, latest.Records, latest.Payload, epoch)
			clock.Advance(time.Second)
			started := time.Now()
			_, err := decoder.JPEG(t.Context(), "ch")
			if elapsed := time.Since(started); elapsed > slowest {
				slowest = elapsed
			}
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
	// the two paths that allocate most: the one that reaches hi264 and the one
	// that recovers from it.
	for _, reason := range []Reason{ReasonBudget, ReasonUnsupported} {
		if seen[reason] == 0 {
			t.Errorf("no refusal in %d decodes was a %q; the corpus does not exercise that path",
				refusedDecodes, reason)
		}
	}
	// No budget overrun, stated as the budget itself rather than as a number of
	// this test's own: the deadline is what every one of these ten thousand calls
	// promised to return inside, and the promise is the assertion.
	if slowest > decoder.budget.Deadline {
		t.Errorf("the slowest of %d refusals took %s, past the %s budget it promised",
			refusedDecodes, slowest, decoder.budget.Deadline)
	}
	if reached == 0 {
		t.Errorf("no refusal in %d decodes reached hi264; the corpus never gets past the budget",
			refusedDecodes)
	}
	t.Logf("%d refused decodes by reason: %v, of which %d reached the decoder; slowest %s against a %s budget",
		refusedDecodes, seen, reached, slowest, decoder.budget.Deadline)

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
