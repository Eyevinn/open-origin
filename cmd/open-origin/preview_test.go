package main

import (
	"encoding/binary"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/hi264/pkg/encode"
	"github.com/Eyevinn/hi264/pkg/yuv"
	"github.com/Eyevinn/mp4ff/avc"

	"github.com/Eyevinn/open-origin/internal/config"
	"github.com/Eyevinn/open-origin/internal/preview"
	"github.com/Eyevinn/open-origin/internal/testsupport"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// TestThePreviewBlockBoundsTheNodesDecoder is MON-4's three knobs, from a loaded
// document to what newPreviewer's decoder answers (dev-287). Each arm moves one of
// them off its default (10s, 2s, 8912896) and reads the consequence, so a copy
// replaced by its default fails the arm that moved it.
//
// The deadline arm steps the decoder's clock by 1ms while a 1920x1088 decode
// runs (decodeOnTheClock): the decoder's deadline is on that clock (dev-1433), so
// under deadline: "1ms" it fires and under the default 2s it does not.
func TestThePreviewBlockBoundsTheNodesDecoder(t *testing.T) {
	for _, arm := range []struct {
		name, document string
		check          func(t *testing.T, decoder *preview.Decoder, cell *preview.Cell, clock *timing.ScriptedClock)
	}{
		{
			// 80x64 is 5120 luma samples, past a 4096 budget and far inside the
			// default one.
			name:     "maxPixels",
			document: `preview: maxPixels: 4096`,
			check: func(t *testing.T, decoder *preview.Decoder, cell *preview.Cell, clock *timing.ScriptedClock) {
				records, payload := previewTestIDR(t, 80, 64)
				cell.Put(api.CodecAVC, records, payload, clock.Now())
				_, err := decoder.JPEG(t.Context(), "ch-a")
				var failure *preview.Failure
				if !errors.As(err, &failure) || failure.Reason != preview.ReasonBudget ||
					!strings.Contains(err.Error(), "4096-sample budget") {
					t.Errorf("an 80x64 picture under maxPixels: 4096 answered %v, want the pixel budget's refusal", err)
				}
			},
		},
		{
			// A picture, then bytes that cannot decode: 20s later the cached
			// picture is still the answer under a 30s cadence, where the 10s
			// default would already have decoded the garbage.
			name:     "cadence",
			document: `preview: cadence: "30s"`,
			check: func(t *testing.T, decoder *preview.Decoder, cell *preview.Cell, clock *timing.ScriptedClock) {
				records, payload := previewTestIDR(t, 64, 64)
				cell.Put(api.CodecAVC, records, payload, clock.Now())
				if _, err := decoder.JPEG(t.Context(), "ch-a"); err != nil {
					t.Fatalf("the first decode: %v", err)
				}
				cell.Put(api.CodecAVC, records, []byte{0xff, 0xff, 0xff, 0xff}, clock.Now())
				clock.Advance(20 * time.Second)
				if _, err := decoder.JPEG(t.Context(), "ch-a"); err != nil {
					t.Errorf("20s into a 30s cadence the decoder answered %v, want the cached picture", err)
				}
			},
		},
		{
			name:     "deadline",
			document: `preview: deadline: "1ms"`,
			check: func(t *testing.T, decoder *preview.Decoder, cell *preview.Cell, clock *timing.ScriptedClock) {
				records, payload := previewTestIDR(t, 1920, 1088)
				cell.Put(api.CodecAVC, records, payload, clock.Now())
				// The step can land before the decode takes the free permit, so
				// either of the decoder's two budget refusals is the deadline's.
				if err := decodeOnTheClock(t, decoder, clock, "ch-a", time.Millisecond); err == nil ||
					!strings.Contains(err.Error(), "1ms budget") {
					t.Errorf("a 1080p decode under deadline: \"1ms\" answered %v, want the deadline's refusal", err)
				}
			},
		},
	} {
		t.Run(arm.name, func(t *testing.T) {
			cfg, err := config.Load(config.FromBytes("config.cue", []byte(arm.document)))
			if err != nil {
				t.Fatalf("loading %s: %v", arm.document, err)
			}
			cells := preview.NewCells()
			clock := timing.NewScriptedClock(time.Date(2026, 9, 24, 12, 0, 0, 0, time.UTC))
			arm.check(t, newPreviewer(cells, clock, cfg.Preview), cells.For("ch-a"), clock)
		})
	}
}

// previewTestIDR is a real AVC IDR of width x height in the shape the media path
// delivers one: the SPS and PPS as bare records, the slices length-prefixed.
func previewTestIDR(t *testing.T, width, height int) (records [][]byte, payload []byte) {
	t.Helper()

	params := encode.EncodeParams{Width: width, Height: height, QP: 26}
	sps, err := encode.GenerateSPS(params)
	if err != nil {
		t.Fatalf("generating an SPS: %v", err)
	}
	pps, err := encode.GeneratePPS(params)
	if err != nil {
		t.Fatalf("generating a PPS: %v", err)
	}
	grid, colors := yuv.SolidGrid(width, height, yuv.RGBToYCbCr(20, 140, 90))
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

// decodeOnTheClock asks decoder for channel's JPEG and, once the decode has armed
// its deadline on clock, steps clock by step and returns the answer. The deadline
// is on the decoder's injected clock (dev-1433), so a deadline no longer than step
// fires while the decode runs, and a longer one lets the decode answer. The step
// follows the arming by the poll's millisecond, and the 1920x1088 decodes these
// tests ask for take 71 ms (internal/preview/budget.go).
func decodeOnTheClock(t *testing.T, decoder *preview.Decoder, clock *timing.ScriptedClock,
	channel api.ChannelID, step time.Duration,
) error {
	t.Helper()
	armed := clock.Tickers() + 1
	answered := make(chan error, 1)
	go func() {
		_, err := decoder.JPEG(t.Context(), channel)
		answered <- err
	}()

	limit := time.Now().Add(testsupport.WaitCap(t))
	for clock.Tickers() < armed {
		select {
		case err := <-answered:
			t.Fatalf("the decode of %s answered %v without arming a deadline on the decoder's clock", channel, err)
		default:
		}
		if time.Now().After(limit) {
			t.Fatalf("the decode of %s never armed its deadline on the decoder's clock", channel)
		}
		time.Sleep(time.Millisecond)
	}
	clock.Advance(step)

	select {
	case err := <-answered:
		return err
	case <-time.After(time.Until(limit)):
		t.Fatalf("the decode of %s had not answered before the test's deadline", channel)
		return nil
	}
}
