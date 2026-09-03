package monitor

import (
	"bytes"
	"encoding/binary"
	"image/jpeg"
	"io"
	"log/slog"
	"net/http"
	"testing"
	"time"

	"github.com/Eyevinn/hi264/pkg/encode"
	"github.com/Eyevinn/hi264/pkg/yuv"
	"github.com/Eyevinn/mp4ff/avc"

	"github.com/Eyevinn/fluxpackr/internal/config"
	"github.com/Eyevinn/fluxpackr/internal/hub"
	"github.com/Eyevinn/fluxpackr/internal/preview"
	"github.com/Eyevinn/fluxpackr/internal/timing"
	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// MON-4's HTTP surface. Everything that makes the decode safe lives in
// internal/preview and is asserted there; what is asserted here is the mapping
// from a refusal onto a status code, because the three refusals are three
// different instructions to whoever is reading them:
//
//	404 — you named a channel this node does not run: fix the name
//	503 — the channel is here and has no picture right now: ask again
//	501 — this codec will never decode here: stop asking
//
// The 401 is not asserted in this file. auth_test.go walks the router's own route
// tree and requires every route but /healthz to answer 401 unauthenticated, so
// /preview.jpg is covered there by construction — and would be covered on the
// commit that moved it out of the guarded group, which a test naming the path here
// could not promise.

const previewChannel = api.ChannelID("ch-a")

func previewControl(t *testing.T, cells *preview.Cells) (http.Handler, *timing.ScriptedClock) {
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
		Readiness: &Readiness{},
		Metrics:   metrics,
		Clock:     clock,
		Logger:    slog.New(slog.NewTextHandler(io.Discard, nil)),
		Auth:      unguardedAuth(t, io.Discard),
	}), clock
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

// TestACodecWithNoInProcessDecoderIsNotImplemented is 501 and not 503, which is
// the whole point of separating them: 503 means ask again and 501 means never.
// HEVC waits for hi265 in M3; AV1 has no in-process path at all (ADR-0014).
func TestACodecWithNoInProcessDecoderIsNotImplemented(t *testing.T) {
	for _, codec := range []api.CodecID{api.CodecHEVC, api.CodecAV1} {
		cells := preview.NewCells()
		handler, _ := previewControl(t, cells)
		cells.For(previewChannel).Put(codec, nil, []byte{1, 2, 3}, time.Now())

		response := do(t, handler, http.MethodGet, "/preview.jpg?channel=ch-a", nil)
		if response.Code != http.StatusNotImplemented {
			t.Errorf("%s = %d, want %d (%s)", codec, response.Code, http.StatusNotImplemented, response.Body.String())
		}
		if !bytes.Contains(response.Body.Bytes(), []byte(codec)) {
			t.Errorf("%s's refusal does not name the codec: %s", codec, response.Body.String())
		}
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
