package channel

import (
	"bytes"
	"image/jpeg"
	"testing"
	"time"

	"github.com/Eyevinn/fluxpackr/internal/preview"
	"github.com/Eyevinn/fluxpackr/internal/store"
	"github.com/Eyevinn/fluxpackr/internal/timeline"
	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// The preview tap's two claims, over the committed capture rather than over
// hand-made units: what lands in the cell is a real IDR of the real video track,
// and the media path runs to completion with nobody ever reading the cell.
//
// The second is the one that matters. MON-4 buys an operator a picture; a picture
// that can stall delivery is worth less than no picture at all, so "the cell never
// blocks deliver" is asserted here — against the whole write chain, with the
// reader absent for the entire run — rather than stated in a comment beside the
// atomic that makes it true.

func TestThePreviewTapTakesTheChannelsIDRsFromTheMediaPath(t *testing.T) {
	segments := store.NewMemory(store.Options{})
	events := timeline.New()
	t.Cleanup(func() { _ = events.Close() })

	cells := preview.NewCells()
	options := sinkOptions(segments, events, sinkEpoch)
	options.Preview = cells.For(options.Channel)

	sink := NewSink(options)
	source := syntheticSource(readFixture(t), sinkEpoch)
	media, sourceEvents, err := source(t.Context())
	if err != nil {
		t.Fatalf("starting the synthetic source: %v", err)
	}
	go func() {
		for range sourceEvents {
		}
	}()
	if err := sink.Drain(t.Context(), media, nil); err != nil {
		t.Fatalf("Drain: %v", err)
	}

	latest := cells.Latest(options.Channel)
	if latest == nil {
		t.Fatal("six seconds of capture went through the write chain and the preview cell is empty")
	}
	if latest.Codec != api.CodecAVC {
		t.Errorf("the cell holds codec %q; the capture's video track is AVC", latest.Codec)
	}
	if len(latest.Records) == 0 {
		t.Error("the cell holds an access unit with no parameter sets; the decoder cannot bound a picture it cannot measure")
	}
	if len(latest.Payload) == 0 {
		t.Error("the cell holds an empty access unit")
	}
	if latest.At.IsZero() {
		t.Error("the cell holds no arrival stamp, so the handler cannot say how old the picture is")
	}

	// Lossy by design, and the capture is long enough to prove it: the six-second
	// clip carries several IDRs and nothing read the cell between them, so every
	// one but the last was overwritten unread. Seq counts what arrived, Dropped
	// what was replaced.
	if latest.Seq < 2 {
		t.Fatalf("the capture delivered %d IDRs; it carries more than one", latest.Seq)
	}
	if got, want := cells.For(options.Channel).Dropped(), latest.Seq-1; got != want {
		t.Errorf("the cell dropped %d access units, want %d — one per IDR that arrived before the last", got, want)
	}

	// And it decodes. Every other test of the decoder in internal/preview feeds
	// it hi264's own encoder output, which codes I_16x16 DC blocks and nothing
	// else; this capture is libx264 at ultrafast, so it carries I_4x4 and I_8x8
	// partitions, real residuals and a deblocking filter with something to do.
	// It is the only place in the tree where a real broadcast IDR goes all the
	// way from a transport stream to a JPEG, and it is here because this is the
	// package that owns the capture.
	decoder := preview.New(preview.Options{Cells: cells, Clock: options.Clock})
	picture, err := decoder.JPEG(t.Context(), options.Channel)
	if err != nil {
		t.Fatalf("decoding the capture's own IDR: %v", err)
	}
	image, err := jpeg.Decode(bytes.NewReader(picture.Bytes))
	if err != nil {
		t.Fatalf("the capture's IDR did not encode to a JPEG: %v", err)
	}
	if got := image.Bounds(); got.Dx() < 16 || got.Dy() < 16 {
		t.Errorf("the capture decoded to a %v picture", got)
	}
	t.Logf("the capture's IDR decoded to %v and encoded to %d bytes of JPEG",
		image.Bounds(), len(picture.Bytes))
}

// TestOnlyTheFirstVideoTrackFeedsThePreview pins ADR-0010's "one video variant":
// the ladder is not previewed leg by leg, and the leg that is previewed is chosen
// by declaration order so that two nodes showing one channel show one picture.
func TestOnlyTheFirstVideoTrackFeedsThePreview(t *testing.T) {
	sink := NewSink(SinkOptions{Tracks: declaredFixtureTracks()})

	chosen := sink.previewTrack()
	if chosen == "" {
		t.Fatal("the fixture declares a video track and previewTrack named none")
	}
	for _, declared := range declaredFixtureTracks() {
		if declared.id == chosen {
			break
		}
		if declared.kind == "video" {
			t.Fatalf("previewTrack chose %q over the earlier video track %q", chosen, declared.id)
		}
	}

	audioOnly := NewSink(SinkOptions{Tracks: []trackSpec{{id: "a-main", kind: "audio"}}})
	if got := audioOnly.previewTrack(); got != "" {
		t.Errorf("an audio-only channel named %q as its preview track; it has no picture to show", got)
	}
}

// TestAFullPreviewCellNeverBlocksTheWriter is the liveness half, stated without a
// reader at all: a writer that has to wait for one would not finish this loop.
//
// It is a bound rather than a measurement — the number is four orders of magnitude
// past what the work costs — because the mutation it exists to catch (a cell built
// on a capacity-one channel, or on a lock a reader holds across a decode) does not
// take longer, it never returns.
func TestAFullPreviewCellNeverBlocksTheWriter(t *testing.T) {
	cell := preview.NewCells().For("ch-a")
	payload := make([]byte, 64<<10)

	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := range 1000 {
			cell.Put(api.CodecAVC, [][]byte{{0x67}}, payload, sinkEpoch.Add(time.Duration(i)))
		}
	}()

	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("a thousand writes into an unread preview cell did not finish: the cell can block the media path")
	}
	if got := cell.Latest().Seq; got != 1000 {
		t.Errorf("the cell holds sequence %d after a thousand writes, want 1000", got)
	}
	if got := cell.Dropped(); got != 999 {
		t.Errorf("the cell dropped %d of a thousand unread writes, want 999", got)
	}
}
