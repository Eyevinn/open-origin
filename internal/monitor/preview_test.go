package monitor

import (
	"bytes"
	"context"
	"encoding/binary"
	"image/jpeg"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/hi264/pkg/encode"
	"github.com/Eyevinn/hi264/pkg/yuv"
	h265 "github.com/Eyevinn/hi265/pkg/encode"
	"github.com/Eyevinn/mp4ff/avc"
	"github.com/Eyevinn/mp4ff/hevc"

	"github.com/Eyevinn/open-origin/internal/config"
	"github.com/Eyevinn/open-origin/internal/hub"
	"github.com/Eyevinn/open-origin/internal/preview"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// MON-4's HTTP surface. Everything that makes the decode safe lives in
// internal/preview and is asserted there; what is asserted here is the mapping
// from a refusal onto a status code, because the three refusals are three
// different instructions to whoever is reading them:
//
//	404 — you named a channel this node does not run: fix the name
//	503 — the channel is here and has no picture right now: ask again
//	422 — this codec will never decode here: stop asking
//
// The 401 is not asserted in this file. auth_test.go walks the router's own route
// tree and requires every route but the two probes to answer 401 unauthenticated, so
// /preview.jpg is covered there by construction — and would be covered on the
// commit that moved it out of the guarded group, which a test naming the path here
// could not promise.

const previewChannel = api.ChannelID("ch-a")

func previewControl(t *testing.T, cells *preview.Cells) (http.Handler, *timing.ScriptedClock) {
	t.Helper()
	return previewControlLogging(t, cells, io.Discard)
}

// previewControlLogging is previewControl with the node's log written to log.
func previewControlLogging(t *testing.T, cells *preview.Cells, log io.Writer) (http.Handler, *timing.ScriptedClock) {
	t.Helper()
	return previewControlAnswering(t, cells, log, nil)
}

// previewControlAnswering is previewControlLogging with previews, when it is not
// nil, answering /preview.jpg in place of the decoder over cells.
func previewControlAnswering(t *testing.T, cells *preview.Cells, log io.Writer, previews jpegs) (http.Handler, *timing.ScriptedClock) {
	t.Helper()

	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("loading the built-in configuration: %v", err)
	}
	clock := timing.NewScriptedClock(time.Date(2026, 9, 3, 12, 0, 0, 0, time.UTC))
	metrics := NewMetrics()
	channels := scripted{{ID: previewChannel, Lifecycle: hub.LifecycleRunning}}

	decoder := preview.New(preview.Options{
		Cells:   cells,
		Clock:   clock,
		Cadence: cfg.Preview.Cadence.Duration(),
		Budget: preview.Budget{
			Deadline:  cfg.Preview.Deadline.Duration(),
			MaxPixels: cfg.Preview.MaxPixels,
		},
	})
	metrics.RegisterPreview(decoder)

	return NewControlHandler(Options{
		Store:     config.NewStore(cfg),
		Channels:  channels,
		Health:    NewHealth(clock),
		Preview:   decoder,
		previews:  previews,
		Readiness: &Readiness{},
		Metrics:   metrics,
		Clock:     clock,
		Logger:    slog.New(slog.NewTextHandler(log, nil)),
		Auth:      unguardedAuth(t, io.Discard),
		Reconcile: noReconcile,
	}), clock
}

// TestAPreviewDecodePanicIsLoggedOncePerPanic is #1139's /preview.jpg half: a
// decode that panics writes one ERROR line naming the channel, the codec and the
// recovered value, and the requests that read its cached answer (inside the
// cadence window, and after it while those bytes stay the newest) write none.
// A new access unit that panics too is a second panic and a second line.
//
// The panic is injected. It used to be hi265's own, a picture parameter set
// whose init_qp_minus26 of -27 indexed hi265's level-scale table at -1; hi265
// v0.6.2 refuses that QP, and no bitstream is known to panic it since. Which
// answer is the decoding one is preview's to say (Picture.Decoded, asserted
// there); what is asserted here is that this route logs that one and no other.
func TestAPreviewDecodePanicIsLoggedOncePerPanic(t *testing.T) {
	previews := &panickingPreviews{}
	var logged bytes.Buffer
	handler, _ := previewControlAnswering(t, preview.NewCells(), &logged, previews)
	panics := func() int { return bytes.Count(logged.Bytes(), []byte("the preview decoder panicked")) }

	previews.put()
	if response := do(t, handler, http.MethodGet, "/preview.jpg?channel=ch-a", nil); response.Code != http.StatusServiceUnavailable ||
		!bytes.Contains(response.Body.Bytes(), []byte("panicked")) {
		t.Fatalf("the panicking decode = %d (%s), want a 503 naming the panic", response.Code, response.Body.String())
	}
	line := logged.String()
	for _, want := range []string{"level=ERROR", "channel=ch-a", "codec=hevc", "error=\"the decoder panicked: "} {
		if !strings.Contains(line, want) {
			t.Errorf("the panic's log line does not carry %s:\n%s", want, line)
		}
	}

	_ = do(t, handler, http.MethodGet, "/preview.jpg?channel=ch-a", nil)
	_ = do(t, handler, http.MethodGet, "/preview.jpg?channel=ch-a", nil)
	if got := panics(); got != 1 {
		t.Fatalf("one panic and three requests wrote %d lines, want 1:\n%s", got, logged.String())
	}

	previews.put()
	_ = do(t, handler, http.MethodGet, "/preview.jpg?channel=ch-a", nil)
	if got := panics(); got != 2 {
		t.Errorf("a second panicking IDR wrote %d lines in all, want 2:\n%s", got, logged.String())
	}
}

// panickingPreviews answers every request with a recovered panic, the way
// preview.Decoder does: the first request after put ran the decode, and every
// other reads its cached answer.
type panickingPreviews struct{ fresh bool }

func (p *panickingPreviews) put() { p.fresh = true }

func (p *panickingPreviews) JPEG(context.Context, api.ChannelID) (preview.Picture, error) {
	decoded := p.fresh
	p.fresh = false
	return preview.Picture{Decoded: decoded}, &preview.Failure{
		Reason: preview.ReasonPanic, Codec: api.CodecHEVC,
		Detail: "the decoder panicked: runtime error: index out of range [-1]",
	}
}

func TestThePreviewRouteAnswersEachRefusalWithItsOwnInstruction(t *testing.T) {
	cells := preview.NewCells()
	handler, _ := previewControl(t, cells)

	for _, probe := range []struct {
		name   string
		target string
		want   int
		says   string
	}{
		{"no channel named", "/preview.jpg", http.StatusBadRequest, "channel"},
		{"a channel this node does not run", "/preview.jpg?channel=ch-typo", http.StatusNotFound, "ch-typo"},
		{"a running channel with no IDR yet", "/preview.jpg?channel=ch-a", http.StatusServiceUnavailable, "no IDR yet"},
	} {
		t.Run(probe.name, func(t *testing.T) {
			response := do(t, handler, http.MethodGet, probe.target, nil)
			if response.Code != probe.want {
				t.Fatalf("%s = %d, want %d (%s)", probe.target, response.Code, probe.want, response.Body.String())
			}
			if !bytes.Contains(response.Body.Bytes(), []byte(probe.says)) {
				t.Errorf("%s said %q, which does not mention %q", probe.target, response.Body.String(), probe.says)
			}
			if got := response.Header().Get("Content-Type"); got == "image/jpeg" {
				t.Error("a refusal was served as an image; a placeholder is the picture an operator mistakes for the channel")
			}
		})
	}
}

// TestACodecWithNoInProcessDecoderIsUnprocessable is 422 and not 503, which is
// the whole point of separating them: 503 means ask again and 422 means never.
// AV1 has no in-process path at all and is not getting one — hiav1 is
// generator-only (ADR-0014). HEVC was in this list until hi265 landed.
func TestACodecWithNoInProcessDecoderIsUnprocessable(t *testing.T) {
	const codec = api.CodecAV1

	cells := preview.NewCells()
	handler, _ := previewControl(t, cells)
	cells.For(previewChannel).Put(codec, nil, []byte{1, 2, 3}, time.Now())

	response := do(t, handler, http.MethodGet, "/preview.jpg?channel=ch-a", nil)
	if response.Code != http.StatusUnprocessableEntity {
		t.Errorf("%s = %d, want %d (%s)", codec, response.Code, http.StatusUnprocessableEntity, response.Body.String())
	}
	if !bytes.Contains(response.Body.Bytes(), []byte(codec)) {
		t.Errorf("%s's refusal does not name the codec: %s", codec, response.Body.String())
	}
}

// TestANodeWithNoPreviewDecoderAnswersNotFoundAndSaysWhy is the 404 a node with
// no decoder gives for a channel it does run: the resource does not exist here,
// and the body names the reason rather than "no such channel".
func TestANodeWithNoPreviewDecoderAnswersNotFoundAndSaysWhy(t *testing.T) {
	handler, _ := control(t, config.Load, scripted{{ID: previewChannel, Lifecycle: hub.LifecycleRunning}})

	response := do(t, handler, http.MethodGet, "/preview.jpg?channel=ch-a", nil)
	if response.Code != http.StatusNotFound {
		t.Errorf("no decoder = %d, want %d (%s)", response.Code, http.StatusNotFound, response.Body.String())
	}
	if !bytes.Contains(response.Body.Bytes(), []byte("no preview decoder")) {
		t.Errorf("the refusal does not say why: %s", response.Body.String())
	}
}

// tenBitHEVCSPS is the sequence parameter set of
// internal/demux/testdata/capture-hevc-hdr10.ts — libx265's Main 10 output at
// 1280x720 — carried here as bytes for the reason every package in this tree
// keeps its own literal fixtures. It is the sequence parameter set alone because
// that is where the refusal happens: no slice of this stream is needed to prove
// that no slice of it will be decoded.
var tenBitHEVCSPS = []byte{
	0x42, 0x01, 0x01, 0x02, 0x20, 0x00, 0x00, 0x03, 0x00, 0x90, 0x00, 0x00,
	0x03, 0x00, 0x00, 0x03, 0x00, 0x5D, 0xA0, 0x02, 0x80, 0x80, 0x2D, 0x13,
	0x65, 0x95, 0x9A, 0x49, 0x32, 0xBC, 0x05, 0xA8, 0x48, 0x80, 0x48, 0x20,
	0x00, 0x00, 0x03, 0x00, 0x20, 0x00, 0x00, 0x03, 0x03, 0x21,
}

// TestATenBitHEVCChannelIsUnprocessableRatherThanUnavailable is the second shape
// of 422, and it is worth a test of its own now that HEVC decodes here.
//
// A supported codec is not the same thing as a decodable picture. hi265
// reconstructs 8-bit 4:2:0, so a Main 10 channel is as permanent an answer as
// AV1 — and a 503 would tell an operator to wait for a decode that is never
// going to happen, about a channel that is packaging perfectly. The body names
// the depth rather than the codec, because "hevc has no in-process decoder"
// would be false on this node.
func TestATenBitHEVCChannelIsUnprocessableRatherThanUnavailable(t *testing.T) {
	cells := preview.NewCells()
	handler, clock := previewControl(t, cells)
	cells.For(previewChannel).Put(api.CodecHEVC, [][]byte{tenBitHEVCSPS}, nil, clock.Now())

	response := do(t, handler, http.MethodGet, "/preview.jpg?channel=ch-a", nil)
	if response.Code != http.StatusUnprocessableEntity {
		t.Errorf("a 10-bit HEVC channel = %d, want %d (%s)",
			response.Code, http.StatusUnprocessableEntity, response.Body.String())
	}
	if !bytes.Contains(response.Body.Bytes(), []byte("10-bit")) {
		t.Errorf("the refusal does not name the depth: %s", response.Body.String())
	}
}

// TestAnAVCChannelHi264CannotReconstructIsUnprocessable is the same 422 over AVC
// (#1157). The sequence parameter sets are x264's High 10 (which panics hi264)
// and an MBAFF 1080i, from the 24h-trial self-review's measurement; the refusal
// is taken on them alone, before any slice.
func TestAnAVCChannelHi264CannotReconstructIsUnprocessable(t *testing.T) {
	for _, c := range []struct {
		what  string
		sps   []byte
		names string
	}{
		{"High 10", []byte{
			0x67, 0x6e, 0x00, 0x28, 0xa6, 0xcd, 0x94, 0x07, 0x80, 0x22, 0x7e, 0x5c, 0x04, 0x40,
			0x00, 0x00, 0x03, 0x00, 0x40, 0x00, 0x00, 0x0c, 0x83, 0xc6, 0x0c, 0x65, 0x80,
		}, "10-bit"},
		{"MBAFF 1080i", []byte{
			0x67, 0x64, 0x00, 0x28, 0xac, 0xd9, 0x40, 0x78, 0x04, 0x4f, 0xde, 0x02, 0x20,
			0x00, 0x00, 0x03, 0x00, 0x20, 0x00, 0x00, 0x06, 0x43, 0xe2, 0xc5, 0xb2, 0xc0,
		}, "MBAFF"},
	} {
		t.Run(c.what, func(t *testing.T) {
			cells := preview.NewCells()
			handler, clock := previewControl(t, cells)
			cells.For(previewChannel).Put(api.CodecAVC, [][]byte{c.sps}, nil, clock.Now())

			response := do(t, handler, http.MethodGet, "/preview.jpg?channel=ch-a", nil)
			if response.Code != http.StatusUnprocessableEntity {
				t.Errorf("a %s AVC channel = %d, want %d (%s)",
					c.what, response.Code, http.StatusUnprocessableEntity, response.Body.String())
			}
			if !bytes.Contains(response.Body.Bytes(), []byte(c.names)) {
				t.Errorf("the refusal does not name %s: %s", c.names, response.Body.String())
			}
		})
	}
}

// TestAnHEVCChannelsLatestIDRIsServedAsAJPEG is the criterion the whole task
// turns on, at the surface an operator actually uses: 200 and image/jpeg on an
// HEVC channel. The node's deadline is on its clock and is not asserted here as
// a wall-clock elapsed bound (user decision, 2026-11-09, #1433): that it fires is
// internal/preview's TestADecodeThatOverrunsTheDeadlineIsAbandonedNotAwaited.
func TestAnHEVCChannelsLatestIDRIsServedAsAJPEG(t *testing.T) {
	cells := preview.NewCells()
	handler, clock := previewControl(t, cells)

	records, payload := monitorTestHEVCIDR(t)
	cells.For(previewChannel).Put(api.CodecHEVC, records, payload, clock.Now())

	response := do(t, handler, http.MethodGet, "/preview.jpg?channel=ch-a", nil)

	if response.Code != http.StatusOK {
		t.Fatalf("/preview.jpg on an HEVC channel = %d (%s)", response.Code, response.Body.String())
	}
	if got := response.Header().Get("Content-Type"); got != "image/jpeg" {
		t.Errorf("Content-Type is %q, want image/jpeg", got)
	}
	image, err := jpeg.Decode(bytes.NewReader(response.Body.Bytes()))
	if err != nil {
		t.Fatalf("the body is not a JPEG: %v", err)
	}
	if got := image.Bounds(); got.Dx() != 64 || got.Dy() != 64 {
		t.Errorf("the picture is %v, want the channel's own 64x64", got)
	}
}

// TestTheLatestIDRIsServedAsAJPEGAndThenCachedForACadence is the feature and the
// throttle in one pass, because they are only meaningful together: the picture is
// real, and asking for it again inside the window costs nothing.
func TestTheLatestIDRIsServedAsAJPEGAndThenCachedForACadence(t *testing.T) {
	cells := preview.NewCells()
	handler, clock := previewControl(t, cells)

	records, payload := monitorTestIDR(t)
	cells.For(previewChannel).Put(api.CodecAVC, records, payload, clock.Now())

	response := do(t, handler, http.MethodGet, "/preview.jpg?channel=ch-a", nil)
	if response.Code != http.StatusOK {
		t.Fatalf("/preview.jpg = %d (%s)", response.Code, response.Body.String())
	}
	if got := response.Header().Get("Content-Type"); got != "image/jpeg" {
		t.Errorf("Content-Type is %q, want image/jpeg", got)
	}
	if got := response.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control is %q, want no-store: a cached preview shows an operator a channel's past", got)
	}
	image, err := jpeg.Decode(bytes.NewReader(response.Body.Bytes()))
	if err != nil {
		t.Fatalf("the body is not a JPEG: %v", err)
	}
	if got := image.Bounds(); got.Dx() != 64 || got.Dy() != 64 {
		t.Errorf("the picture is %v, want the channel's own 64x64", got)
	}

	// The cell is refilled with something that cannot decode. Inside the cadence
	// window the answer must still be the cached picture — if the window were not
	// honoured, this would be a 503.
	cells.For(previewChannel).Put(api.CodecAVC, records, []byte{0xff, 0xff, 0xff, 0xff}, clock.Now())
	if again := do(t, handler, http.MethodGet, "/preview.jpg?channel=ch-a", nil); again.Code != http.StatusOK {
		t.Fatalf("a request inside the cadence window = %d, want the cached picture (%s)",
			again.Code, again.Body.String())
	}

	clock.Advance(11 * time.Second)
	if after := do(t, handler, http.MethodGet, "/preview.jpg?channel=ch-a", nil); after.Code != http.StatusServiceUnavailable {
		t.Fatalf("the request after the cadence window = %d, want %d: the throttle never expired",
			after.Code, http.StatusServiceUnavailable)
	}
}

// monitorTestIDR is a small real AVC access unit, in the shape the media path
// delivers one. It is generated rather than committed because the bytes are not
// the fixture — what is being asserted is that a picture comes back at the size
// the parameter sets declare, and a checked-in blob would only make that harder to
// read.
func monitorTestIDR(t *testing.T) (records [][]byte, payload []byte) {
	t.Helper()

	params := encode.EncodeParams{Width: 64, Height: 64, QP: 26}
	sps, err := encode.GenerateSPS(params)
	if err != nil {
		t.Fatalf("generating an SPS: %v", err)
	}
	pps, err := encode.GeneratePPS(params)
	if err != nil {
		t.Fatalf("generating a PPS: %v", err)
	}
	grid, colors := yuv.SolidGrid(64, 64, yuv.RGBToYCbCr(20, 140, 90))
	idr, err := encode.GenerateIDR(params, grid, colors, 0)
	if err != nil {
		t.Fatalf("generating an IDR: %v", err)
	}

	for _, record := range [][]byte{sps, pps} {
		records = append(records, avc.ExtractNalusFromByteStream(record)...)
	}
	for _, nalu := range avc.ExtractNalusFromByteStream(idr) {
		payload = binary.BigEndian.AppendUint32(payload, uint32(len(nalu)))
		payload = append(payload, nalu...)
	}
	return records, payload
}

// monitorTestHEVCIDR is monitorTestIDR's sibling over the other codec: a small
// real HEVC access unit with its VPS, SPS and PPS as bare records, which is the
// shape the media path delivers an HEVC epoch in and the shape hi265 needs to see
// in the NAL list.
func monitorTestHEVCIDR(t *testing.T) (records [][]byte, payload []byte) {
	t.Helper()

	params := h265.EncodeParams{Width: 64, Height: 64, QP: 26, ColorSpace: yuv.BT709}
	sets, err := h265.GenerateVPSSPSPPS(params)
	if err != nil {
		t.Fatalf("generating a VPS/SPS/PPS triple: %v", err)
	}
	for _, kind := range []hevc.NaluType{hevc.NALU_VPS, hevc.NALU_SPS, hevc.NALU_PPS} {
		records = append(records, hevc.ExtractNalusOfTypeFromByteStream(kind, sets, true)...)
	}

	grid, colors := yuv.SolidGrid(64, 64, yuv.RGBToYCbCr(20, 140, 90))
	idr, err := h265.GenerateIDR(params, grid, colors)
	if err != nil {
		t.Fatalf("generating an IDR: %v", err)
	}
	for _, nalu := range avc.ExtractNalusFromByteStream(idr) {
		payload = binary.BigEndian.AppendUint32(payload, uint32(len(nalu)))
		payload = append(payload, nalu...)
	}
	return records, payload
}
