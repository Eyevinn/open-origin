package channel

import (
	"bytes"
	"image/jpeg"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/config"
	"github.com/Eyevinn/open-origin/internal/preview"
	"github.com/Eyevinn/open-origin/internal/slate"
	"github.com/Eyevinn/open-origin/internal/store"
	"github.com/Eyevinn/open-origin/internal/testsupport"
	"github.com/Eyevinn/open-origin/internal/timeline"
	"github.com/Eyevinn/open-origin/pkg/api"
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
	// clip carries several IDRs, nothing read the cell between them, and the cell
	// holds one — the last. Seq counts what arrived, so a Seq above one over a
	// single-slot cell is the overwriting having happened.
	if latest.Seq < 2 {
		t.Fatalf("the capture delivered %d IDRs; it carries more than one", latest.Seq)
	}

	// And it decodes. Every other test of the decoder in internal/preview feeds
	// it hi264's own encoder output, which codes I_16x16 DC blocks and nothing
	// else; this capture is libx264 at ultrafast, so it carries I_4x4 and I_8x8
	// partitions, real residuals and a deblocking filter with something to do.
	// It is the only place in the tree where a real broadcast IDR goes all the
	// way from a transport stream to a JPEG, and it is here because this is the
	// package that owns the capture.
	node := builtinPreview(t, cells)
	node.Clock = options.Clock
	decoder := preview.New(node)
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

// TestTheSmallestVideoTrackFeedsThePreview pins ADR-0010's "one video variant"
// and O8's choice of it: the ladder is not previewed leg by leg, and the leg that
// is previewed is the smallest picture the Configuration opened, measured off its
// parameter sets, with ties going to declaration order — so two nodes showing one
// channel show one picture.
func TestTheSmallestVideoTrackFeedsThePreview(t *testing.T) {
	t.Parallel()
	type rendition struct {
		id            api.TrackID
		width, height int
	}
	for _, tc := range []struct {
		name   string
		ladder []rendition
		absent api.TrackID
		want   api.TrackID
	}{
		{
			name:   "a ladder declared largest first gives its smallest rendition",
			ladder: []rendition{{"v1080", 1920, 1080}, {"v540", 960, 540}, {"v252", 448, 252}},
			want:   "v252",
		},
		{
			name:   "two renditions of one size give the earlier-declared one",
			ladder: []rendition{{"v1080", 1920, 1080}, {"v360a", 640, 360}, {"v360b", 640, 360}},
			want:   "v360a",
		},
		{
			name:   "a track absent under the degraded start policy is never chosen",
			ladder: []rendition{{"v1080", 1920, 1080}, {"v540", 960, 540}, {"v252", 448, 252}},
			absent: "v252",
			want:   "v540",
		},
		{
			name: "an audio-only channel has no picture to show",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tracks := []trackSpec{{id: "a-main", kind: kindOf("audio")}}
			for _, r := range tc.ladder {
				tracks = append(tracks, trackSpec{id: r.id, kind: kindOf("video")})
			}
			sink := NewSink(SinkOptions{SegmentDuration: sinkSegment, Tracks: tracks})
			for _, r := range tc.ladder {
				// The absent track is described too: its sets are what a late
				// arrival states before a new Configuration adopts it, and this
				// one opened without it, so it is still no candidate.
				if r.id == tc.absent {
					sink.absent[r.id] = true
				}
				sets, err := slate.SynthesiseAVC(r.width, r.height, api.Rational{Num: 25, Den: 1})
				if err != nil {
					t.Fatalf("synthesising %dx%d: %v", r.width, r.height, err)
				}
				sink.observed.sets[r.id] = sets
			}
			if got := sink.previewTrack(); got != tc.want {
				t.Errorf("previewTrack chose %q, want %q", got, tc.want)
			}
		})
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
	t.Parallel()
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
	case <-time.After(testsupport.WaitCap(t)):
		t.Fatal("a thousand writes into an unread preview cell did not finish: the cell can block the media path")
	}
	if got := cell.Latest().Seq; got != 1000 {
		t.Errorf("the cell holds sequence %d after a thousand writes, want 1000", got)
	}
}

// builtinPreview is the options of a decoder over cells bounded by the built-in
// document's preview block, as the node's own decoder is (newPreviewer).
func builtinPreview(t testing.TB, cells *preview.Cells) preview.Options {
	t.Helper()
	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("loading the built-in configuration: %v", err)
	}
	return preview.Options{Cells: cells, Cadence: cfg.Preview.Cadence.Duration(),
		Budget: preview.Budget{Deadline: cfg.Preview.Deadline.Duration(), MaxPixels: cfg.Preview.MaxPixels}}
}
