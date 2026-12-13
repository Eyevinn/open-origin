package preview

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"image/jpeg"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Eyevinn/hi264/pkg/yuv"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/Eyevinn/open-origin/internal/testsupport"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// MON-4 names four hardening properties, and this file is one assertion per
// property plus the picture itself. Each of them is written against the mechanism
// rather than against the symptom, because each of them is a mutation somebody
// will one day make while cleaning something up: raise a permit's capacity to two,
// drop the deadline, move the pixel check after the decode, delete the recover,
// let a poisoned frame be retried. Every test below fails for exactly one of those.

// harness is a decoder with a scriptable unit of work in place of hi264, so the
// machinery around the decode can be driven into states a bitstream cannot be
// crafted to produce on demand — a decode that never returns, one that panics,
// one that fails forever.
type harness struct {
	*Decoder
	*concurrency
	cells *Cells
	clock *timing.ScriptedClock
	calls atomic.Int64
}

func newHarness(t *testing.T, work func(*IDR, Budget) ([]byte, error)) *harness {
	t.Helper()

	cells := NewCells()
	clock := timing.NewScriptedClock(epoch)
	h := &harness{cells: cells, clock: clock}
	h.Decoder = New(Options{Cells: cells, Clock: clock, Cadence: defaultCadence, Budget: Budget{Deadline: 200 * time.Millisecond, MaxPixels: defaultMaxPixels}})
	h.work = func(idr *IDR, budget Budget) ([]byte, error) {
		h.calls.Add(1)
		return work(idr, budget)
	}
	h.concurrency = watch(h.Decoder)
	return h
}

// concurrency is how many units of work ran at once, and the highest that number
// ever reached.
//
// It wraps the decoder's work seam rather than living on the Decoder itself.
// Nothing in production reads this figure — the permit is the mechanism and this
// is only the assertion that the mechanism holds — so counting here keeps two
// atomics off the decode path for the sake of a test.
type concurrency struct {
	inflight, peak atomic.Int64
}

// watch wraps whatever unit of work the decoder currently holds. The wrapper runs
// inside the permit, so what it counts is decodes that were actually admitted.
func watch(d *Decoder) *concurrency {
	c := &concurrency{}
	work := d.work
	d.work = func(idr *IDR, budget Budget) ([]byte, error) {
		c.enter()
		defer c.inflight.Add(-1)
		return work(idr, budget)
	}
	return c
}

// Peak is the highest overlap ever observed. It is a compare-and-swap maximum
// rather than a counter, so "this never exceeded one" is a fact recorded at the
// instant it would have been violated, not a sample a test might miss.
func (c *concurrency) Peak() int64 { return c.peak.Load() }

func (c *concurrency) enter() {
	running := c.inflight.Add(1)
	for {
		highest := c.peak.Load()
		if running <= highest || c.peak.CompareAndSwap(highest, running) {
			return
		}
	}
}

// reasons is MON-12's bounded label set, written out here rather than exported
// from the package. Nothing in production ranges over it, and a test that read
// the list from the package it is testing would be asserting the package against
// itself.
func reasons() []Reason {
	return []Reason{ReasonBudget, ReasonPanic, ReasonDecode, ReasonUnsupported}
}

// overrun runs call, waits until it has armed one more deadline on the scripted
// clock than were armed when it started, steps the clock by deadline, and returns
// call's answer. The deadline is on the injected clock (#1433), so this is how a
// test fires it: on an observed fact, never a sleep a loaded runner can outlast.
func (h *harness) overrun(t *testing.T, deadline time.Duration, call func() error) error {
	t.Helper()
	armed := h.clock.Tickers() + 1
	answered := make(chan error, 1)
	go func() { answered <- call() }()

	limit := time.Now().Add(testsupport.WaitCap(t))
	for h.clock.Tickers() < armed {
		if time.Now().After(limit) {
			t.Fatal("the decode never armed its deadline on the decoder's clock")
		}
		time.Sleep(time.Millisecond)
	}
	h.clock.Advance(deadline)

	select {
	case err := <-answered:
		return err
	case <-time.After(time.Until(limit)):
		t.Fatalf("a decode was still waited on after its %s deadline had passed on the decoder's clock", deadline)
		return nil
	}
}

// put delivers an access unit the way the media path would.
func (h *harness) put(channel api.ChannelID) {
	h.cells.For(channel).Put(api.CodecAVC, [][]byte{{0x67}}, []byte{0, 0, 0, 1, 0x65}, h.clock.Now())
}

func reasonOf(t *testing.T, err error) Reason {
	t.Helper()
	var failure *Failure
	if !errors.As(err, &failure) {
		t.Fatalf("error %v is not a preview.Failure, so it carries no bounded reason", err)
	}
	return failure.Reason
}

// --- Property 1: at most one decode per channel -----------------------------

// TestOneChannelsDecodeNeverRefusesAnothers is #1604's decision: the permit is
// per channel, so a decode that hangs on one channel's bytes leaves every other
// channel's preview decoding inside its own deadline, where a node-wide permit
// would refuse each of them as `budget` and count it against them. That a
// channel's tile and preview still exclude each other is
// TestImageTakesTheSamePermitAsJPEG; two `/preview.jpg` callers of one channel
// are already one decode by the tried mark
// (TestASecondCallerForOneChannelIsRefusedRatherThanHandedNothing).
func TestOneChannelsDecodeNeverRefusesAnothers(t *testing.T) {
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	entered := make(chan struct{}, 1)

	h := newHarness(t, func(idr *IDR, _ Budget) ([]byte, error) {
		if idr.Payload[0] == 0xff {
			entered <- struct{}{}
			<-release
		}
		return []byte("jpeg"), nil
	})
	h.SetLimits(defaultCadence, Budget{Deadline: 30 * time.Second, MaxPixels: defaultMaxPixels})
	h.cells.For("stuck").Put(api.CodecAVC, [][]byte{{0x67}}, []byte{0xff}, epoch)
	go func() { _, _ = h.JPEG(context.Background(), "stuck") }()
	<-entered

	// The deadline is on the scripted clock and nothing steps it, so a decode
	// queued behind the hung one's permit waits until the cap and names itself.
	for _, channel := range []api.ChannelID{"ch-a", "ch-b"} {
		h.put(channel)
		answered := make(chan error, 1)
		go func() {
			_, err := h.JPEG(t.Context(), channel)
			answered <- err
		}()
		select {
		case err := <-answered:
			if err != nil {
				t.Fatalf("%s's preview failed while another channel's decode hung: %v", channel, err)
			}
		case <-time.After(testsupport.WaitCap(t)):
			t.Fatalf("%s's preview waited behind another channel's hung decode", channel)
		}
	}
	if peak := h.Peak(); peak != 2 {
		t.Fatalf("%d decodes ran at once, want 2: the hung one and each other channel's beside it", peak)
	}
}

// --- Property 2: hard budgets ----------------------------------------------

// TestADecodeThatOverrunsTheDeadlineIsAbandonedNotAwaited pins the deadline
// half. The work here never returns, which is the shape of the input this budget
// exists for: a decoder that spins is indistinguishable from a healthy quiet node
// unless something stops waiting for it.
func TestADecodeThatOverrunsTheDeadlineIsAbandonedNotAwaited(t *testing.T) {
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })

	h := newHarness(t, func(*IDR, Budget) ([]byte, error) {
		<-release
		return nil, nil
	})
	h.put("ch-a")

	err := h.overrun(t, 200*time.Millisecond, func() error {
		_, err := h.JPEG(t.Context(), "ch-a")
		return err
	})
	if got := reasonOf(t, err); got != ReasonBudget {
		t.Fatalf("a decode that never returned was reported as %q, want %q", got, ReasonBudget)
	}
}

// TestAnOversizedPictureIsRefusedBeforeTheSliceIsDecoded is the pixel half, and it
// is written so that "before" is what is actually asserted.
//
// The sample carries a well-formed SPS for a picture larger than the budget and a
// slice body that has been corrupted past decoding. If the budget is read off the
// SPS first, the answer is `budget`. If the slice is decoded first and the size
// checked afterwards — the mutation — the decoder reaches the corrupt bytes and
// the answer is `decode`. One input, two distinguishable answers, and only one of
// them is MON-4's.
func TestAnOversizedPictureIsRefusedBeforeTheSliceIsDecoded(t *testing.T) {
	records, payload := generatedIDR(t, 1280, 720)
	corrupt := bytes.Clone(payload)
	for i := len(corrupt) / 2; i < len(corrupt); i++ {
		corrupt[i] ^= 0xFF
	}

	budget := Budget{Deadline: time.Second, MaxPixels: 320 * 240}
	_, err := decodeAVC(&IDR{Codec: api.CodecAVC, Records: records, Payload: corrupt}, budget)
	if err == nil {
		t.Fatal("a 1280x720 picture was admitted under a 320x240 budget")
	}
	if got := reasonOf(t, err); got != ReasonBudget {
		t.Fatalf("an oversized picture was refused as %q, want %q — the size was read after the slice was decoded, not before",
			got, ReasonBudget)
	}

	// And the same bytes under a budget that admits them reach the decoder and
	// fail there, which is what makes the discriminator above meaningful rather
	// than a refusal that happens to have the right name.
	budget.MaxPixels = defaultMaxPixels
	if _, err := decodeAVC(&IDR{Codec: api.CodecAVC, Records: records, Payload: corrupt}, budget); err == nil {
		t.Fatal("a corrupted slice decoded cleanly, so the test above cannot tell the two paths apart")
	} else if got := reasonOf(t, err); got != ReasonDecode && got != ReasonPanic {
		t.Fatalf("a corrupted slice under a sufficient budget failed as %q, want %q", got, ReasonDecode)
	}
}

// TestASequenceParameterSetCannotAskForAHundredTerabytes is the allocation half of
// the budget, and it is the same crafted set internal/demux committed as a fuzz
// crasher: mp4ff v0.55.0 read num_ref_frames_in_pic_order_cnt_cycle unbounded and
// allocated a slice of that many words. v0.56.0 bounds the field upstream, which
// is why this test now pins a refusal of our own rather than a dependency's — and
// why it keeps its subject: a downgrade or an upstream regression must not make
// this pass by accident.
//
// It matters here for a reason it does not matter there. The demux refuses this at
// the edge of the process, but /preview.jpg reaches the same parser over the same
// class of bytes, and a hardening boundary that relies on somebody upstream having
// checked is not a boundary. Note also that the refusal has to arrive *before*
// mp4ff sees the set — a recover cannot save a process from an allocation the
// kernel answers with a kill.
func TestASequenceParameterSetCannotAskForAHundredTerabytes(t *testing.T) {
	// The seed verbatim, as the NAL unit inside it: internal/demux/es's committed
	// crasher testdata/fuzz/FuzzAVCAccessUnit/706a43f10995be73. It asks for
	// 13,245,881,256,971 reference frames, and mp4ff allocates one word each.
	crafted, err := hex.DecodeString("277a30308c8c8c8c00002f00000000000000303030303030303058000030")
	if err != nil {
		t.Fatal(err)
	}

	if err := boundSPS(crafted); err == nil {
		t.Fatal("a crafted sequence parameter set passed the allocation bound; it asks mp4ff for 105 TB")
	}

	// Through admit, over a sample that is otherwise well formed, so that what
	// is being asserted is the order of the checks and not a refusal that would
	// have happened for some other reason. Removing boundSPS from admit does not
	// make this test fail — it makes it kill the test binary, which is exactly
	// what the check exists to prevent and why it must run before mp4ff and not
	// behind a recover.
	_, payload := generatedIDR(t, 320, 240)
	if _, _, err := defaultBudget().admit(&IDR{
		Codec:   api.CodecAVC,
		Records: [][]byte{crafted},
		Payload: payload,
	}); err == nil {
		t.Fatal("a crafted sequence parameter set was admitted for decoding")
	} else if got := reasonOf(t, err); got != ReasonBudget {
		t.Errorf("the crafted set was refused as %q, want %q", got, ReasonBudget)
	}
}

// TestAPictureCannotBeDecodedWithoutItsSizeHavingBeenRead is the strong form of the
// rule: the pixel budget is required, not merely applied when a parameter set
// happens to be present.
func TestAPictureCannotBeDecodedWithoutItsSizeHavingBeenRead(t *testing.T) {
	_, payload := generatedIDR(t, 320, 240)

	_, _, err := defaultBudget().admit(&IDR{Codec: api.CodecAVC, Payload: payload})
	if err == nil {
		t.Fatal("an access unit with no sequence parameter set was admitted, so its picture size was never bounded")
	}
	if got := reasonOf(t, err); got != ReasonDecode {
		t.Errorf("an unmeasurable access unit was refused as %q, want %q", got, ReasonDecode)
	}
}

// --- Property 3: panic recovery at the goroutine boundary -------------------

// TestAPanicInTheDecoderNeverLeavesItsGoroutine also asserts the thing a missing
// recover would silently take with it: the decode permit. A panic that unwound
// past the boundary would either kill the process or, with a recover somewhere
// less careful, leave the token held and every later preview blocked.
func TestAPanicInTheDecoderNeverLeavesItsGoroutine(t *testing.T) {
	var panics atomic.Int64
	h := newHarness(t, func(*IDR, Budget) ([]byte, error) {
		if panics.Add(1) == 1 {
			panic("a crafted macroblock indexed past the frame")
		}
		return []byte("jpeg"), nil
	})
	h.put("ch-a")

	_, err := h.JPEG(t.Context(), "ch-a")
	if err == nil {
		t.Fatal("a panicking decode reported success")
	}
	if got := reasonOf(t, err); got != ReasonPanic {
		t.Fatalf("a panicking decode was reported as %q, want %q", got, ReasonPanic)
	}

	// The permit came back, so the channel is not dead. A second access unit
	// on the same channel, past the cadence window, and the ordinary path works.
	h.put("ch-a")
	h.clock.Advance(2 * defaultCadence)
	if _, err := h.JPEG(t.Context(), "ch-a"); err != nil {
		t.Fatalf("the decode after a panic failed: %v — the panicking goroutine kept the decode permit", err)
	}
}

// --- Property 4: skip-on-error, no retry loop -------------------------------

// TestAMalformedAccessUnitCostsExactlyOneDecode is MON-4's no-retry rule stated
// as arithmetic: one decode for those bytes, however many requests and however
// many cadence ticks arrive while they are the newest thing the channel produced.
func TestAMalformedAccessUnitCostsExactlyOneDecode(t *testing.T) {
	h := newHarness(t, func(*IDR, Budget) ([]byte, error) {
		return nil, failed(ReasonDecode, "this access unit will never decode")
	})
	h.put("ch-a")

	for range 3 {
		if _, err := h.JPEG(t.Context(), "ch-a"); err == nil {
			t.Fatal("a permanently malformed access unit decoded")
		}
	}
	if got := h.calls.Load(); got != 1 {
		t.Fatalf("three requests inside one cadence window cost %d decodes, want 1", got)
	}

	// Ten cadence periods later, with the channel stalled on the same bytes,
	// still one decode: not one per request and not one per tick.
	for range 10 {
		h.clock.Advance(2 * defaultCadence)
		if _, err := h.JPEG(t.Context(), "ch-a"); err == nil {
			t.Fatal("a permanently malformed access unit decoded")
		}
	}
	if got := h.calls.Load(); got != 1 {
		t.Fatalf("ten cadence ticks over one malformed access unit cost %d decodes, want 1", got)
	}

	// A new access unit is a new fact, and the next tick tries it.
	h.put("ch-a")
	h.clock.Advance(2 * defaultCadence)
	if _, err := h.JPEG(t.Context(), "ch-a"); err == nil {
		t.Fatal("a permanently malformed access unit decoded")
	}
	if got := h.calls.Load(); got != 2 {
		t.Fatalf("a fresh access unit after a failure cost %d decodes in total, want 2", got)
	}
}

// --- The cadence throttle and the answers with no picture -------------------

func TestARequestInsideTheCadenceWindowProvokesNoDecode(t *testing.T) {
	h := newHarness(t, func(*IDR, Budget) ([]byte, error) { return []byte("jpeg"), nil })
	h.put("ch-a")

	if _, err := h.JPEG(t.Context(), "ch-a"); err != nil {
		t.Fatalf("the first request failed: %v", err)
	}
	// A fresh access unit every time, so nothing but the window can be what
	// stops the decode.
	for range 50 {
		h.put("ch-a")
		h.clock.Advance(defaultCadence / 100)
		if _, err := h.JPEG(t.Context(), "ch-a"); err != nil {
			t.Fatalf("a cached request failed: %v", err)
		}
	}
	if got := h.calls.Load(); got != 1 {
		t.Fatalf("fifty requests inside one %s window cost %d decodes, want 1", defaultCadence, got)
	}

	h.clock.Advance(defaultCadence)
	if _, err := h.JPEG(t.Context(), "ch-a"); err != nil {
		t.Fatalf("the request after the window failed: %v", err)
	}
	if got := h.calls.Load(); got != 2 {
		t.Fatalf("the request after the window cost %d decodes in total, want 2", got)
	}
}

func TestAChannelWithNoIDRHasNoPictureAndNoPlaceholder(t *testing.T) {
	h := newHarness(t, func(*IDR, Budget) ([]byte, error) { return []byte("jpeg"), nil })

	picture, err := h.JPEG(t.Context(), "ch-a")
	if !errors.Is(err, ErrNoIDR) {
		t.Fatalf("a channel with no IDR answered %v, want ErrNoIDR", err)
	}
	if picture.Bytes != nil {
		t.Error("a channel with no IDR was given a placeholder image")
	}
	if got := h.calls.Load(); got != 0 {
		t.Errorf("a channel with no IDR cost %d decodes", got)
	}
}

// TestACodecWithNoInProcessDecoderIsNamedAndCostsNoPermit is AV1's test now, and
// AV1's alone. HEVC was in this list until hi265 landed; what hi265 will not
// reconstruct is a sample depth and a chroma format rather than a codec, and that
// refusal is asserted in hevc_test.go because reaching it means reading a
// sequence parameter set — which is exactly the difference between the two.
//
// AV1 is the standing answer this gate exists for: hiav1 is generator-only, so
// the answer is the same on every cadence tick forever and must therefore cost
// nothing — not a decode, and above all not the channel's permit.
func TestACodecWithNoInProcessDecoderIsNamedAndCostsNoPermit(t *testing.T) {
	const codec = api.CodecAV1

	h := newHarness(t, func(*IDR, Budget) ([]byte, error) {
		t.Fatal("an unsupported codec reached the decoder")
		return nil, nil
	})
	h.cells.For("ch-a").Put(codec, nil, []byte{1}, epoch)

	_, err := h.JPEG(t.Context(), "ch-a")
	if !UnsupportedCodec(err) {
		t.Fatalf("%s answered %v, want an unsupported-codec failure", codec, err)
	}
	if !bytes.Contains([]byte(err.Error()), []byte(codec)) {
		t.Errorf("%s's refusal does not name the codec: %v", codec, err)
	}
	if h.Peak() != 0 {
		t.Errorf("%s took the channel's decode permit; a standing answer must not queue behind one", codec)
	}
}

// --- The picture, and the metric contract -----------------------------------

// TestTheLatestIDRComesBackAsADecodableJPEG is the feature itself, end to end over
// real hi264 rather than the harness: bytes into the cell, a JPEG out, at the
// channel's own resolution.
func TestTheLatestIDRComesBackAsADecodableJPEG(t *testing.T) {
	records, payload := generatedIDR(t, 640, 360)

	cells := NewCells()
	clock := timing.NewScriptedClock(epoch)
	d := New(Options{Cells: cells, Clock: clock, Cadence: defaultCadence, Budget: defaultBudget()})
	cells.For("ch-a").Put(api.CodecAVC, records, payload, epoch)

	picture, err := d.JPEG(t.Context(), "ch-a")
	if err != nil {
		t.Fatalf("decoding a generated 640x360 IDR: %v", err)
	}
	if !picture.At.Equal(epoch) {
		t.Errorf("the picture is stamped %v, want the access unit's arrival %v", picture.At, epoch)
	}

	image, err := jpeg.Decode(bytes.NewReader(picture.Bytes))
	if err != nil {
		t.Fatalf("the answer is not a JPEG: %v", err)
	}
	// 360 is not a whole number of macroblocks, so the coded picture is 368 rows
	// and that is what the channel's decoder reconstructs and what an operator is
	// shown. Pinned rather than glossed: a preview that silently cropped would be
	// a preview that disagreed with the stream.
	if got := image.Bounds(); got.Dx() != 640 || got.Dy() != 368 {
		t.Errorf("the picture is %v, want 640x368", got)
	}
}

func TestEveryFailureCountsUnderABoundedReason(t *testing.T) {
	permitted := map[string]bool{}
	for _, reason := range reasons() {
		permitted[string(reason)] = true
	}

	h := newHarness(t, func(idr *IDR, _ Budget) ([]byte, error) {
		switch idr.Payload[0] {
		case 1:
			return nil, failed(ReasonDecode, "no")
		case 2:
			panic("no")
		default:
			return nil, errors.New("an error from outside this package's taxonomy")
		}
	})

	for _, marker := range []byte{1, 2, 3} {
		h.cells.For("ch-a").Put(api.CodecAVC, [][]byte{{0x67}}, []byte{marker}, epoch)
		h.clock.Advance(2 * defaultCadence)
		if _, err := h.JPEG(t.Context(), "ch-a"); err == nil {
			t.Fatal("a failing decode reported success")
		}
	}
	h.cells.For("ch-a").Put(api.CodecAV1, nil, []byte{9}, epoch)
	h.clock.Advance(2 * defaultCadence)
	_, _ = h.JPEG(t.Context(), "ch-a")

	labels := gatheredReasons(t, h.Decoder, "ch-a")
	if len(labels) == 0 {
		t.Fatal("four failures produced no counter samples")
	}
	for _, label := range labels {
		if !permitted[label] {
			t.Errorf("the failure counter carries the label %q, which is not one of MON-12's bounded set %v",
				label, reasons())
		}
	}
}

// gatheredReasons reads the reason labels the failure counter actually emitted,
// through a registry rather than through the struct, so what is asserted is what a
// scrape would see, and fails on a series carrying any channel but channel.
func gatheredReasons(t *testing.T, d *Decoder, channel api.ChannelID) []string {
	t.Helper()

	registry := prometheus.NewRegistry()
	registry.MustRegister(d.Collectors()...)
	families, err := registry.Gather()
	if err != nil {
		t.Fatalf("gathering: %v", err)
	}

	var labels []string
	for _, family := range families {
		if family.GetName() != "open_origin_preview_failures_total" {
			continue
		}
		for _, metric := range family.GetMetric() {
			for _, pair := range metric.GetLabel() {
				switch pair.GetName() {
				case "reason":
					labels = append(labels, pair.GetValue())
				case "channel":
					if pair.GetValue() != string(channel) {
						t.Errorf("a failure on %s was counted under channel %q", channel, pair.GetValue())
					}
				default:
					t.Errorf("the failure counter carries a %q label; it has only channel and reason", pair.GetName())
				}
			}
		}
	}
	return labels
}

// TestOnlyTheFirstIDRInAnAccessUnitIsDecoded pins the choice of hi264 entry point,
// which is a budget decision rather than a convenience one. DecodeIDRAVC decodes
// every IDR in the buffer and appends a picture for each, so a crafted access unit
// carrying a thousand slices would allocate a thousand pictures under a budget
// that measured one — the pixel budget bounds a frame, and nothing bounds the
// count.
//
// The discriminator is the second slice: it is corrupt, so a decoder that walked
// past the first would fail on it. DecodeAVC returns at the first and succeeds.
func TestOnlyTheFirstIDRInAnAccessUnitIsDecoded(t *testing.T) {
	records, payload := generatedIDR(t, 320, 240)

	corrupt := bytes.Clone(payload)
	for i := len(corrupt) / 2; i < len(corrupt); i++ {
		corrupt[i] ^= 0xFF
	}

	image, err := decodeAVC(&IDR{
		Codec:   api.CodecAVC,
		Records: records,
		Payload: append(bytes.Clone(payload), corrupt...),
	}, defaultBudget())
	if err != nil {
		t.Fatalf("an access unit whose second IDR is corrupt failed to decode: %v — every IDR in the buffer is being decoded, not just the first", err)
	}
	if len(image) == 0 {
		t.Fatal("no picture came back")
	}
}

// TestAnAccessUnitCannotCarryMoreNALUnitsThanALegalOneOfItsCodec is the walk's
// own bound: a crafted sample of four-byte prefixes is cheap to write and not
// free to walk, and the slice that holds the result is this package's
// allocation, not hi264's. It pins maxAccessUnitNALUs at two settings of each
// of its sources (#2677 row 6): HEVC's 600 slice segments and 99 non-VCL units
// at either budget, and AVC's one slice per macroblock of MaxPixels and 291
// non-VCL units, 35107 at the default 4096x2176 and 8451 at 1920x1088. The
// numbers are written out rather than read from maxAccessUnitNALUs, which a
// moved derivation would agree with.
func TestAnAccessUnitCannotCarryMoreNALUnitsThanALegalOneOfItsCodec(t *testing.T) {
	small := Budget{Deadline: defaultDeadline, MaxPixels: 1920 * 1088}
	for _, step := range []struct {
		codec  api.CodecID
		budget Budget
		bound  int
	}{
		{api.CodecHEVC, defaultBudget(), 699},
		{api.CodecHEVC, small, 699},
		{api.CodecAVC, defaultBudget(), 35107},
		{api.CodecAVC, small, 8451},
	} {
		refusal := fmt.Sprintf("carries more than %d NAL units", step.bound)
		for _, count := range []int{step.bound, step.bound + 1} {
			crafted := bytes.Repeat([]byte{0, 0, 0, 1, 0x09}, count)
			_, _, err := step.budget.admit(&IDR{Codec: step.codec, Payload: crafted})
			refused := err != nil && strings.Contains(err.Error(), "NAL units")
			if want := count > step.bound; refused != want || refused && !strings.Contains(err.Error(), refusal) {
				t.Errorf("%s at maxPixels %d: an access unit of %d NAL units: %v; want refused by the walk = %t at %d",
					step.codec, step.budget.MaxPixels, count, err, want, step.bound)
			}
		}
	}
}

// TestASecondCallerForOneChannelIsRefusedRatherThanHandedNothing is the defect this
// test was written against, found by reading the concurrent path rather than by a
// failure: tried is marked *before* the decode and the cached answer is written
// *after* it, so between those two instants a second caller for the same channel
// found an access unit already marked tried and a cached answer that did not exist
// yet — and was handed the zero Picture with a nil error, which the HTTP surface
// serves as a 200 with an empty body. An operator would see a blank image for a
// channel that was working perfectly.
//
// It is deliberately a refusal and not a wait. Queueing the second caller behind a
// decode that may be about to hit its deadline buys them a slower version of the
// same nothing, and the next cadence tick has a real answer for both of them.
func TestASecondCallerForOneChannelIsRefusedRatherThanHandedNothing(t *testing.T) {
	inside, release := make(chan struct{}), make(chan struct{})
	t.Cleanup(func() { close(release) })

	var once sync.Once
	h := newHarness(t, func(*IDR, Budget) ([]byte, error) {
		once.Do(func() { close(inside) })
		<-release
		return []byte("jpeg"), nil
	})
	h.SetLimits(defaultCadence, Budget{Deadline: 30 * time.Second, MaxPixels: defaultMaxPixels})
	h.put("ch-a")

	go func() { _, _ = h.JPEG(t.Context(), "ch-a") }()
	<-inside

	picture, err := h.JPEG(t.Context(), "ch-a")
	if err == nil {
		t.Fatalf("a second caller was handed a %d-byte picture with no error while the first decode was still running",
			len(picture.Bytes))
	}
	if got := reasonOf(t, err); got != ReasonBudget {
		t.Errorf("the second caller was refused as %q, want %q", got, ReasonBudget)
	}
	if picture.Bytes != nil {
		t.Error("a refused caller was given an image")
	}
	if got := h.calls.Load(); got != 1 {
		t.Errorf("two concurrent callers for one channel cost %d decodes, want 1", got)
	}
}

// TestACancelledRequestIsNotTheChannelsAnswer separates the one failure that
// belongs to a caller from the ones that belong to the bytes.
//
// Everything else JPEG records is a fact the next caller would discover for
// itself, so caching it and counting it is right. A cancellation is not: it is
// something one client did — a browser navigating away from the operator page,
// a scrape that timed out, an operator closing the tab. Cached, it became the
// channel's answer for the rest of the cadence period, which is what Status
// hands the page, so one abandoned request rendered "the request was cancelled"
// to everybody looking at a channel that was working. Counted, it moved
// failures_total{reason="budget"} — the series MON-4's budget is alarmed on —
// whenever somebody closed a tab.
//
// The work here never returns, so the cancellation is the only way out and the
// decode is genuinely still running when the assertions are made.
func TestACancelledRequestIsNotTheChannelsAnswer(t *testing.T) {
	inside, release := make(chan struct{}), make(chan struct{})
	// Released once, whether by the recovery step below or by a failure on the
	// way to it: a t.Fatal that left the work parked would hang the binary.
	finish := sync.OnceFunc(func() { close(release) })
	t.Cleanup(finish)

	var once sync.Once
	h := newHarness(t, func(*IDR, Budget) ([]byte, error) {
		once.Do(func() { close(inside) })
		<-release
		return []byte("jpeg"), nil
	})
	h.SetLimits(defaultCadence, Budget{Deadline: 30 * time.Second, MaxPixels: defaultMaxPixels})
	h.put("ch-a")

	ctx, cancel := context.WithCancel(t.Context())
	gone := make(chan error, 1)
	go func() {
		_, err := h.JPEG(ctx, "ch-a")
		gone <- err
	}()
	<-inside
	cancel()

	err := <-gone
	if err == nil {
		t.Fatal("a cancelled request reported a picture")
	}
	if failure := (*Failure)(nil); errors.As(err, &failure) {
		t.Errorf("a cancellation came back as a %q failure; it is not one of MON-12's causes, "+
			"because there is no series it belongs in", failure.Reason)
	}

	// Nothing was counted. The caller went away; the node's budget did not move.
	if labels := gatheredReasons(t, h.Decoder, "ch-a"); len(labels) != 0 {
		t.Errorf("a cancelled request wrote the failure counter under %v; the budget series is what "+
			"MON-4 is alarmed on, and a closed tab must not move it", labels)
	}

	// Nothing was cached, so the page does not tell every other operator about
	// one client's cancelled request.
	if err := h.Status("ch-a"); err != nil {
		t.Errorf("Status = %v after a cancelled request, want nil: the channel has decodable bytes, "+
			"and what one caller did with its own context is not this channel's condition", err)
	}

	// And the channel recovers on its own. A fresh access unit is a fresh fact
	// and the next tick decodes it, with no cached refusal in the way.
	h.put("ch-a")
	h.clock.Advance(2 * defaultCadence)
	finish()
	picture, err := h.JPEG(t.Context(), "ch-a")
	if err != nil {
		t.Fatalf("the tick after a cancelled request = %v, want a picture", err)
	}
	if !bytes.Equal(picture.Bytes, []byte("jpeg")) {
		t.Errorf("the picture after a cancelled request is %q, want the decoded bytes", picture.Bytes)
	}
}

// TestThePreviewColourComesFromTheEpochAndNotFromTheFrame: the AVC path used to
// read the colour off hi264's reconstructed frame and the HEVC path used to
// re-parse the sequence parameter set, which was two readings of a VUI where
// the tree now has one. What that buys is that a preview cannot describe a
// colour volume the init does not: internal/packager writes the colr box from
// the same paramsets.VideoColour this asks.
func TestThePreviewColourComesFromTheEpochAndNotFromTheFrame(t *testing.T) {
	// x264 with colorprim=bt709:transfer=bt709:colormatrix=bt709:fullrange=on,
	// produced for internal/slate's test of the same reader and copied here
	// because each package in this tree keeps its own literal fixture bytes.
	bt709SPS := []byte{
		0x67, 0x42, 0xC0, 0x0D, 0xDA, 0x05, 0x07, 0xEC, 0x05, 0xB8, 0x08, 0x08,
		0x0A, 0x00, 0x00, 0x03, 0x00, 0x02, 0x00, 0x00, 0x03, 0x00, 0x64, 0x1E,
		0x28, 0x55, 0x40,
	}
	bt709PPS := []byte{0x68, 0xCE, 0x0F, 0xC8}

	space, valueRange := previewColour(colourOf(&IDR{
		Codec: api.CodecAVC, Records: [][]byte{bt709SPS, bt709PPS},
	}))
	if space != yuv.BT709 || valueRange != yuv.FullRange {
		t.Errorf("a BT.709 full-range channel renders in %v at %v, want BT709 at FullRange",
			space, valueRange)
	}

	// An epoch this reader cannot describe is not an error here, unlike in
	// internal/slate: the picture has already been admitted, budgeted and
	// decoded, and throwing it away over the caption would be the wrong trade.
	// What is left is a stream that says nothing, which means BT.601 limited.
	space, valueRange = previewColour(colourOf(&IDR{Codec: api.CodecAVC}))
	if space != yuv.BT601 || valueRange != yuv.LimitedRange {
		t.Errorf("an undescribable epoch renders in %v at %v, want BT601 at LimitedRange",
			space, valueRange)
	}
}

// TestAForgottenChannelLeavesNoAnswerBehind is #579's preview half: the decoder
// keeps one cached answer per channel it was asked about, and a channel the hub
// removed (Cells.Forget beside it, #572) must not keep one for the life of the
// process.
func TestAForgottenChannelLeavesNoAnswerBehind(t *testing.T) {
	h := newHarness(t, func(*IDR, Budget) ([]byte, error) { return []byte("jpeg"), nil })
	for _, channel := range []api.ChannelID{"ch-a", "ch-b"} {
		if _, err := h.JPEG(t.Context(), channel); !errors.Is(err, ErrNoIDR) {
			t.Fatalf("%s answered %v, want ErrNoIDR", channel, err)
		}
	}
	h.cells.For("ch-a").Put(api.CodecAV1, nil, []byte{1}, epoch)
	h.clock.Advance(2 * defaultCadence)
	_, _ = h.JPEG(t.Context(), "ch-a")
	if len(gatheredReasons(t, h.Decoder, "ch-a")) == 0 {
		t.Fatal("ch-a's failure was not counted, so the check below proves nothing")
	}
	h.Forget("ch-a")
	if left := gatheredReasons(t, h.Decoder, "ch-a"); len(left) != 0 {
		t.Errorf("the forgotten channel's failure series are still exported: %v", left)
	}

	h.mu.Lock()
	_, kept := h.state["ch-a"]
	_, other := h.state["ch-b"]
	h.mu.Unlock()
	if kept {
		t.Error("the forgotten channel's cached answer is still held")
	}
	if !other {
		t.Error("forgetting one channel dropped another's answer")
	}
}

// TestADecodeThatFailsAfterItsChannelIsForgottenCountsNothing is the ordering
// the test above cannot reach: a `/preview.jpg` decode is not part of the
// channel's pipeline, so it can still be running when the hub forgets the
// channel, and its failure must not export the removed channel's series again
// for the life of the process.
func TestADecodeThatFailsAfterItsChannelIsForgottenCountsNothing(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	h := newHarness(t, func(*IDR, Budget) ([]byte, error) {
		close(entered)
		<-release
		return nil, errors.New("a malformed slice")
	})
	h.SetLimits(defaultCadence, Budget{Deadline: 30 * time.Second, MaxPixels: defaultMaxPixels})
	h.put("gone")

	answered := make(chan error, 1)
	go func() {
		_, err := h.JPEG(t.Context(), "gone")
		answered <- err
	}()
	<-entered
	h.Forget("gone")
	close(release)
	if err := <-answered; err == nil {
		t.Fatal("the decode succeeded; it can no longer show where its failure is counted")
	}
	if left := gatheredReasons(t, h.Decoder, "gone"); len(left) != 0 {
		t.Errorf("a decode that failed after its channel was forgotten exported the series again: %v", left)
	}
}
