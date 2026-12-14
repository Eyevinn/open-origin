package channel

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Eyevinn/dash-mpd/mpd"
	"github.com/Eyevinn/open-origin/internal/iframe"
	"github.com/Eyevinn/open-origin/internal/monitor"
	"github.com/Eyevinn/open-origin/internal/output"
	"github.com/Eyevinn/open-origin/internal/packager"
	"github.com/Eyevinn/open-origin/internal/paramsets"
	"github.com/Eyevinn/open-origin/internal/preview"
	"github.com/Eyevinn/open-origin/internal/slate"
	"github.com/Eyevinn/open-origin/internal/store"
	"github.com/Eyevinn/open-origin/internal/testsupport"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// The thumbnail stage's criteria (#481). The assembly is driven through handle,
// one position at a time and on the test's goroutine, so "not before" and
// "exactly once" are statements about a sequence rather than about a race; the
// queue is driven through tap with the stage's own goroutine running; and the
// fill, the declaration and the archive through a real sink.
//
// internal/dash/thumbnail_test.go (same basename) renders the image track the
// sink declares here into the DASH documents.

// greyOf is the picture the fake decoder makes of position p's tile: a flat
// grey that no other position in these tests shares, and never the blank
// tile's black.
func greyOf(p int64) uint8 { return uint8(60 + 9*p%180) }

// greyDecoder is a TileDecoder whose picture of an IDR is a flat 640x360 grey
// named by the payload's first byte, the position it was taken at. It records
// what it was asked and under which channel, fails the positions in fail, and
// when block is set waits on it for every position from blockFrom on, with
// entered told on the first such call, the way a decode holding the channel's
// permit does.
type greyDecoder struct {
	mu        sync.Mutex
	asked     []int64
	channels  []api.ChannelID
	fail      map[int64]error
	block     chan struct{}
	blockFrom int64
	blocked   bool
	entered   chan struct{}
}

func (d *greyDecoder) Image(ctx context.Context, channel api.ChannelID, idr *preview.IDR) (*image.NRGBA, error) {
	position := int64(idr.Payload[0])
	d.mu.Lock()
	d.asked = append(d.asked, position)
	d.channels = append(d.channels, channel)
	blocks := d.block != nil && position >= d.blockFrom
	first := blocks && !d.blocked
	d.blocked = d.blocked || blocks
	d.mu.Unlock()
	if blocks {
		if first && d.entered != nil {
			close(d.entered)
		}
		select {
		case <-d.block:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if err := d.fail[position]; err != nil {
		return nil, err
	}
	picture := image.NewNRGBA(image.Rect(0, 0, 640, 360))
	grey := greyOf(position)
	for i := 0; i < len(picture.Pix); i += 4 {
		copy(picture.Pix[i:i+4], []byte{grey, grey, grey, 0xff})
	}
	return picture, nil
}

// Admits admits every picture: its tiles are 640x360 whatever the sets say.
func (d *greyDecoder) Admits(int, int) error { return nil }

func (d *greyDecoder) positions() []int64 {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]int64(nil), d.asked...)
}

// storedSheet is one sheet a stage wrote.
type storedSheet struct {
	track    api.TrackID
	position int64
	body     []byte
}

func (s storedSheet) String() string { return fmt.Sprintf("%s@%d", s.track, s.position) }

// sheetStore is a sheetWriter that keeps what it was handed.
type sheetStore struct {
	mu     sync.Mutex
	sheets []storedSheet
}

func (s *sheetStore) BeginSegment(track api.TrackID, seg int64) (api.SegmentWriter, error) {
	return &sheetSegment{store: s, sheet: storedSheet{track: track, position: seg}}, nil
}

func (s *sheetStore) written() []storedSheet {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]storedSheet(nil), s.sheets...)
}

type sheetSegment struct {
	store *sheetStore
	sheet storedSheet
}

func (w *sheetSegment) Append(chunk []byte) error {
	w.sheet.body = append(w.sheet.body, chunk...)
	return nil
}

func (w *sheetSegment) Complete() error {
	w.store.mu.Lock()
	defer w.store.mu.Unlock()
	w.store.sheets = append(w.store.sheets, w.sheet)
	return nil
}

// failureCounts is a reporter that keeps open_origin_thumbnail_failures_total
// and nothing else.
type failureCounts struct {
	monitor.Reporter
	mu     sync.Mutex
	counts map[string]int
}

func (f *failureCounts) ThumbnailFailed(reason string, n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.counts == nil {
		f.counts = map[string]int{}
	}
	f.counts[reason] += n
}

func (f *failureCounts) of(reason string) (int, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	n, ok := f.counts[reason]
	return n, ok
}

// gridOf is a grid of d at the video timescale.
func gridOf(d time.Duration) api.GridConfig {
	return api.GridConfig{SegmentDuration: timing.TicksIn(d, timing.VideoTimescale), Timescale: timing.VideoTimescale}
}

// stageOn is a stage for v720 on a grid of d, writing into a sheetStore. Its
// tiles are 320x180, the TileSize of greyDecoder's square-sampled 640x360.
func stageOn(d time.Duration, decoder *greyDecoder) (*thumbnails, *sheetStore, *failureCounts) {
	sheets, counts := &sheetStore{}, &failureCounts{}
	stage := newThumbnails("v720", gridOf(d), 320, 180, decoder, counts, nil)
	stage.writer = sheets
	return stage, sheets, counts
}

// tileAt is the job deliver queues for a position: with its first sample when
// the position is a tile's.
func tileAt(stage *thumbnails, position int64) tileJob {
	job := tileJob{position: position}
	if position%timing.ThumbnailCadence(stage.grid) == 0 {
		job.idr = &preview.IDR{Codec: api.CodecAVC, Records: [][]byte{{0x67}}, Payload: []byte{byte(position)}}
	}
	return job
}

// tileGreys is the grey at the centre of each of a sheet's tiles.
func tileGreys(t *testing.T, body []byte) [preview.SheetTiles]uint8 {
	t.Helper()
	decoded, err := jpeg.Decode(bytes.NewReader(body))
	if err != nil {
		t.Fatalf("a stored sheet is not a JPEG: %v", err)
	}
	if got := decoded.Bounds(); got.Dx() != preview.SheetTiles*320 || got.Dy() != 180 {
		t.Fatalf("a sheet of 640x360 tiles is %v, want %dx180", got, preview.SheetTiles*320)
	}
	var greys [preview.SheetTiles]uint8
	for i := range greys {
		grey := color.GrayModel.Convert(decoded.At(i*320+160, 90)).(color.Gray)
		greys[i] = grey.Y
	}
	return greys
}

// near is whether two greys are the same after a JPEG round trip.
func near(a, b uint8) bool { return a+4 >= b && b+4 >= a }

// TestASheetHoldsTheDecodesOfItsThreeTilePositions is criterion 1: on a 2 s
// grid sheet 0 holds positions 0, 5 and 10, on a 3.2 s grid 0, 3 and 6, and it
// is stored under its last tile's position.
func TestASheetHoldsTheDecodesOfItsThreeTilePositions(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		d     time.Duration
		tiles []int64
	}{
		{2 * time.Second, []int64{0, 5, 10}},
		{3200 * time.Millisecond, []int64{0, 3, 6}},
	} {
		t.Run(tc.d.String(), func(t *testing.T) {
			decoder := &greyDecoder{}
			stage, sheets, _ := stageOn(tc.d, decoder)
			for position := range tc.tiles[2] + 1 {
				stage.handle(t.Context(), tileAt(stage, position))
			}

			written := sheets.written()
			if len(written) != 1 || written[0].track != "v720-thumbs" || written[0].position != tc.tiles[2] {
				t.Fatalf("the stage wrote %v, want sheet 0 once, as v720-thumbs at %d", written, tc.tiles[2])
			}
			if got := decoder.positions(); fmt.Sprint(got) != fmt.Sprint(tc.tiles) {
				t.Errorf("the decoder was asked for positions %v, want %v", got, tc.tiles)
			}
			for i, grey := range tileGreys(t, written[0].body) {
				if want := greyOf(tc.tiles[i]); !near(grey, want) {
					t.Errorf("tile %d is grey %d, want position %d's %d", i, grey, tc.tiles[i], want)
				}
			}
		})
	}
}

// TestASheetIsWrittenOnceWhenItsLastTilesPositionIsPackaged is criterion 2,
// and V5 beside it: a sheet is written by the position that packages its last
// tile and by no earlier one, never twice, and when that position is never
// packaged it is written by the next one, with that tile blank and uncounted.
func TestASheetIsWrittenOnceWhenItsLastTilesPositionIsPackaged(t *testing.T) {
	t.Parallel()
	t.Run("in order", func(t *testing.T) {
		stage, sheets, _ := stageOn(2*time.Second, &greyDecoder{})
		for position := range int64(46) {
			stage.handle(t.Context(), tileAt(stage, position))
			want := 0
			for sheet := int64(0); stage.key(sheet) <= position; sheet++ {
				want++
			}
			if got := len(sheets.written()); got != want {
				t.Fatalf("after position %d the stage has written %d sheets, want %d", position, got, want)
			}
		}
		for i, sheet := range sheets.written() {
			if want := stage.key(int64(i)); sheet.position != want {
				t.Errorf("sheet %d was written at %d, want %d", i, sheet.position, want)
			}
		}
	})

	t.Run("its last tile never packaged", func(t *testing.T) {
		stage, sheets, counts := stageOn(2*time.Second, &greyDecoder{})
		for position := range int64(10) {
			stage.handle(t.Context(), tileAt(stage, position))
		}
		if written := sheets.written(); len(written) != 0 {
			t.Fatalf("the stage wrote %v before sheet 0's last tile or any later position", written)
		}
		stage.handle(t.Context(), tileAt(stage, 11))
		written := sheets.written()
		if len(written) != 1 || written[0].position != 10 {
			t.Fatalf("the stage wrote %v, want sheet 0 at 10 once position 11 is packaged", written)
		}
		greys := tileGreys(t, written[0].body)
		if !near(greys[0], greyOf(0)) || !near(greys[1], greyOf(5)) || !near(greys[2], 0) {
			t.Errorf("sheet 0's tiles are %v, want positions 0 and 5 and a blank", greys)
		}
		for _, reason := range thumbnailFailureReasons {
			if n, _ := counts.of(reason); n != 0 {
				t.Errorf("a position never packaged counted %d under %q, want nothing: nothing failed", n, reason)
			}
		}
	})
}

// TestAFailedDecodeIsOneBlankTileCountedOnce is criterion 4's unit half: a
// decoder that refuses one IDR costs that tile and one count under its reason,
// and the sheet is still written. The media half is structural: the stage
// writes only its own track, after deliver has pushed. Each of preview's
// reasons is its own row, since A22 pages on a tile's panic by reason="panic"
// (#996) and a budget refusal is not a malformed IDR (#1004).
func TestAFailedDecodeIsOneBlankTileCountedOnce(t *testing.T) {
	t.Parallel()
	for _, failed := range []preview.Reason{
		preview.ReasonDecode, preview.ReasonPanic, preview.ReasonBudget, preview.ReasonUnsupported,
	} {
		t.Run(string(failed), func(t *testing.T) {
			decoder := &greyDecoder{fail: map[int64]error{
				5: &preview.Failure{Reason: failed, Detail: "a refused IDR"},
			}}
			stage, sheets, counts := stageOn(2*time.Second, decoder)
			for position := range int64(11) {
				stage.handle(t.Context(), tileAt(stage, position))
			}

			written := sheets.written()
			if len(written) != 1 {
				t.Fatalf("the stage wrote %d sheets, want sheet 0 once", len(written))
			}
			greys := tileGreys(t, written[0].body)
			if !near(greys[0], greyOf(0)) || !near(greys[1], 0) || !near(greys[2], greyOf(10)) {
				t.Errorf("sheet 0's tiles are %v, want position 0's, a blank, and position 10's", greys)
			}
			for _, reason := range thumbnailFailureReasons {
				want := 0
				if reason == string(failed) {
					want = 1
				}
				if n, _ := counts.of(reason); n != want {
					t.Errorf("open_origin_thumbnail_failures_total{reason=%q} = %d, want %d", reason, n, want)
				}
			}
		})
	}
}

// TestAnAnamorphicTrackIsTiledAtItsDisplayAspect is #1160 at the stage: a PAL
// 16:9 tile track (720x576, 16:11 samples) composes 320x176 tiles, the size
// internal/hls and internal/dash advertise for the same parameter sets, and a
// decoded picture is scaled straight to that slot rather than to its pixel
// grid's 320x256 first.
func TestAnAnamorphicTrackIsTiledAtItsDisplayAspect(t *testing.T) {
	t.Parallel()
	pal169 := api.ParamSets{Codec: api.CodecAVC, Records: [][]byte{{
		0x67, 0x64, 0x00, 0x1e, 0xac, 0xd9, 0x40, 0xb4, 0x12, 0x6c, 0x10, 0x40, 0x00, 0x00, 0x03, 0x00,
		0x40, 0x00, 0x00, 0x0c, 0x83, 0xc5, 0x8b, 0x65, 0x80,
	}, {0x68, 0xeb, 0xe3, 0xcb, 0x22, 0xc0}}}
	sink := NewSink(SinkOptions{
		SegmentDuration: sinkSegment,
		Channel:         "ch-a",
		Tracks:          []trackSpec{{id: "v576", kind: kindOf("video")}},
		Thumbnails:      &greyDecoder{},
		Report:          &failureCounts{},
	})
	_, stage := sink.thumbnailInit(observation{sets: map[api.TrackID]api.ParamSets{"v576": pal169}, grid: mustGrid(t)})
	if stage == nil {
		t.Fatal("the sink declared no thumbnail stage")
	}
	if stage.width != 320 || stage.height != 176 {
		t.Errorf("a 720x576 16:11 rendition's tile is %dx%d, want 320x176", stage.width, stage.height)
	}
	tile := stage.decode(t.Context(), tileAt(stage, 0))
	if got := tile.Bounds(); got.Dx() != stage.width || got.Dy() != stage.height {
		t.Errorf("a decoded picture became a %dx%d tile, want the %dx%d slot", got.Dx(), got.Dy(),
			stage.width, stage.height)
	}
}

// TestATilesDecodeIsAskedUnderItsSinksChannel is #1604's stage half: the
// decoder's permit is per channel, so a stage that asked under any id but its
// sink's would share a permit with other channels' tiles and none with its own
// channel's /preview.jpg.
func TestATilesDecodeIsAskedUnderItsSinksChannel(t *testing.T) {
	t.Parallel()
	sets, err := slate.SynthesiseAVC(960, 540, api.Rational{Num: 25, Den: 1})
	if err != nil {
		t.Fatal(err)
	}
	decoder := &greyDecoder{}
	sink := NewSink(SinkOptions{
		SegmentDuration: sinkSegment,
		Channel:         "ch-a",
		Tracks:          []trackSpec{{id: "v540", kind: kindOf("video")}},
		Thumbnails:      decoder,
		Report:          &failureCounts{},
	})
	_, stage := sink.thumbnailInit(observation{sets: map[api.TrackID]api.ParamSets{"v540": sets}, grid: mustGrid(t)})
	if stage == nil {
		t.Fatal("the sink declared no thumbnail stage")
	}
	stage.decode(t.Context(), tileAt(stage, 0))
	decoder.mu.Lock()
	defer decoder.mu.Unlock()
	if len(decoder.channels) != 1 || decoder.channels[0] != "ch-a" {
		t.Errorf("the tile's decode was asked under %q, want the sink's channel ch-a", decoder.channels)
	}
}

// TestATilesDecodePanicIsLoggedOnce is #1139's tile half: a tile whose decode
// panics writes one ERROR line naming the channel, the codec, the tile's
// position and the recovered value, and a tile refused for any other reason
// writes none. The stage is the one the sink builds, so the channel is the
// sink's own log attribute.
func TestATilesDecodePanicIsLoggedOnce(t *testing.T) {
	t.Parallel()
	sets, err := slate.SynthesiseAVC(960, 540, api.Rational{Num: 25, Den: 1})
	if err != nil {
		t.Fatal(err)
	}
	var logged bytes.Buffer
	decoder := &greyDecoder{}
	sink := NewSink(SinkOptions{
		SegmentDuration: sinkSegment,
		Channel:         "ch-a",
		Tracks:          []trackSpec{{id: "v540", kind: kindOf("video")}},
		Thumbnails:      decoder,
		Report:          &failureCounts{},
		Logger:          slog.New(slog.NewTextHandler(&logged, nil)),
	})
	_, stage := sink.thumbnailInit(observation{sets: map[api.TrackID]api.ParamSets{"v540": sets}, grid: mustGrid(t)})
	if stage == nil {
		t.Fatal("the sink declared no thumbnail stage")
	}
	stage.writer = &sheetStore{}
	k := timing.ThumbnailCadence(stage.grid)
	decoder.fail = map[int64]error{
		k:     &preview.Failure{Reason: preview.ReasonPanic, Detail: "the decoder panicked: integer divide by zero"},
		2 * k: &preview.Failure{Reason: preview.ReasonDecode, Detail: "a malformed slice"},
	}
	for position := range timing.SheetSpan(stage.grid) {
		stage.handle(t.Context(), tileAt(stage, position))
	}

	text := logged.String()
	if got := strings.Count(text, "the thumbnail decoder panicked"); got != 1 {
		t.Fatalf("one panicking tile and one malformed one wrote %d panic lines, want 1:\n%s", got, text)
	}
	for _, want := range []string{"level=ERROR", "channel=ch-a", "codec=avc", fmt.Sprintf("position=%d", k),
		"error=\"the decoder panicked: integer divide by zero\""} {
		if !strings.Contains(text, want) {
			t.Errorf("the tile's panic line does not carry %s:\n%s", want, text)
		}
	}
	if strings.Contains(text, "a malformed slice") {
		t.Errorf("a tile refused as decode was logged; only a panic is:\n%s", text)
	}
}

// TestABlockedDecoderNeverDelaysDeliver is criterion 5: with the decoder's
// permit held, the tap still returns at once for every position, and each tile
// the queue has no room for is counted under queue.
func TestABlockedDecoderNeverDelaysDeliver(t *testing.T) {
	t.Parallel()
	decoder := &greyDecoder{block: make(chan struct{}), entered: make(chan struct{})}
	stage, _, counts := stageOn(2*time.Second, decoder)
	stage.start(t.Context(), &sheetStore{}, 0)
	defer stage.close()
	defer close(decoder.block)

	tap := func(position int64) {
		stage.tap(timing.GridUnit{Segment: position, Unit: api.MediaUnit{
			TrackID: "v720", RandomAccess: true, Payload: []byte{byte(position)},
		}}, api.ParamSets{Codec: api.CodecAVC, Records: [][]byte{{0x67}}}, time.Time{})
	}

	tap(0)
	select {
	case <-decoder.entered:
	case <-time.After(testsupport.WaitCap(t)):
		t.Fatal("the stage never started decoding position 0")
	}
	// The decode of position 0 holds the permit from here on. A queue of one
	// sheet's positions takes 1 to 15, and every later tile is dropped.
	k, span := timing.ThumbnailCadence(stage.grid), int64(cap(stage.queue))
	tapped := make(chan struct{})
	go func() {
		defer close(tapped)
		for position := int64(1); position <= 4*span; position++ {
			tap(position)
		}
	}()
	select {
	case <-tapped:
	case <-time.After(testsupport.WaitCap(t)):
		t.Fatal("deliver's tap waited on a decoder holding the permit")
	}

	dropped := 0
	for position := span + 1; position <= 4*span; position++ {
		if position%k == 0 {
			dropped++
		}
	}
	if n, _ := counts.of(reasonQueue); n != dropped {
		t.Errorf("open_origin_thumbnail_failures_total{reason=\"queue\"} = %d, want the %d tiles past a full queue", n, dropped)
	}
}

// TestASheetInsideAGapIsWrittenBlank is V5 applied per tile (review-995 N4):
// a jump past whole sheets writes each of them, all blank and uncounted, at
// the first later packaged position, because the renderers list an image
// track's sheets by its watermark alone and a skipped one would 404.
func TestASheetInsideAGapIsWrittenBlank(t *testing.T) {
	t.Parallel()
	stage, sheets, counts := stageOn(2*time.Second, &greyDecoder{})
	for position := range int64(11) {
		stage.handle(t.Context(), tileAt(stage, position))
	}
	stage.handle(t.Context(), tileAt(stage, 50))

	written := sheets.written()
	if fmt.Sprint(written) != "[v720-thumbs@10 v720-thumbs@25 v720-thumbs@40]" {
		t.Fatalf("after a jump from 10 to 50 the stage wrote %v, want sheets 0, 1 and 2", written)
	}
	for _, sheet := range written[1:] {
		if greys := tileGreys(t, sheet.body); !near(greys[0], 0) || !near(greys[1], 0) || !near(greys[2], 0) {
			t.Errorf("the sheet at %d inside the gap has tiles %v, want three blanks", sheet.position, greys)
		}
	}
	for _, reason := range thumbnailFailureReasons {
		if n, _ := counts.of(reason); n != 0 {
			t.Errorf("a gap counted %d under %q, want nothing: nothing failed", n, reason)
		}
	}
}

// TestAJumpWritesNoSheetTheWindowHasPassed is review-995 N4's bound: a jump of
// hours writes the gap's sheets from the live window's floor, not from where
// the tile track left off, since no document lists a sheet below the window.
func TestAJumpWritesNoSheetTheWindowHasPassed(t *testing.T) {
	t.Parallel()
	stage, sheets, _ := stageOn(2*time.Second, &greyDecoder{})
	stage.window = func() int64 { return 30 }
	for position := range int64(11) {
		stage.handle(t.Context(), tileAt(stage, position))
	}
	stage.handle(t.Context(), tileAt(stage, 10000))

	if written := fmt.Sprint(sheets.written()); written != "[v720-thumbs@10 v720-thumbs@9970 v720-thumbs@9985 v720-thumbs@10000]" {
		t.Errorf("after a jump from 10 to 10000 under a 30-position window the stage wrote %v, want sheet 0 "+
			"and then only the sheets from 9970, the window's floor, on", written)
	}
}

// TestAJumpWritesEverySheetTheLiveWindowLists is #1142: window is a live field,
// so a stage built at a 60 s window whose channel is then raised to 300 s
// floors a jump at the 300 s window the renderers list sheets across
// (timing.SheetsIn over the run the window holds), not at the 60 s one, which
// would leave every sheet between the two floors listed and 404. A lookup that
// reads 0, a channel the snapshot no longer holds, floors at the built window.
func TestAJumpWritesEverySheetTheLiveWindowLists(t *testing.T) {
	t.Parallel()
	sets, err := slate.SynthesiseAVC(960, 540, api.Rational{Num: 25, Den: 1})
	if err != nil {
		t.Fatalf("synthesising the tile track: %v", err)
	}
	const built = time.Minute
	for _, tc := range []struct {
		name       string
		live, want time.Duration
	}{
		{"a window raised live floors at the live window", 5 * time.Minute, 5 * time.Minute},
		{"a channel the snapshot no longer holds floors at the built window", 0, built},
	} {
		t.Run(tc.name, func(t *testing.T) {
			live := built
			sink := NewSink(SinkOptions{
				SegmentDuration: sinkSegment,
				Channel:         "ch-a",
				Tracks:          []trackSpec{{id: "v540", kind: kindOf("video")}},
				Thumbnails:      &greyDecoder{},
				Window:          built,
				LiveWindow: func(id api.ChannelID) time.Duration {
					if id != "ch-a" {
						return 0
					}
					return live
				},
			})
			_, stage := sink.thumbnailInit(observation{sets: map[api.TrackID]api.ParamSets{"v540": sets}, grid: mustGrid(t)})
			if stage == nil {
				t.Fatal("a 960x540 AVC track opened no thumbnail stage")
			}
			sheets := &sheetStore{}
			stage.writer = sheets
			live = tc.live

			d := timing.SegmentDuration(stage.grid)
			const jump = int64(10000)
			stage.handle(t.Context(), tileAt(stage, 0))
			stage.handle(t.Context(), tileAt(stage, jump))

			first, last, ok := timing.SheetsIn(stage.grid, timing.SegmentRun{First: jump - int64(tc.want/d), Last: jump})
			if !ok {
				t.Fatalf("the %v window at %d lists no sheet: this row asserts nothing", tc.want, jump)
			}
			var want []int64
			for sheet := first; sheet <= last; sheet++ {
				want = append(want, stage.key(sheet))
			}
			var got []int64
			for _, sheet := range sheets.written() {
				got = append(got, sheet.position)
			}
			if fmt.Sprint(got) != fmt.Sprint(want) {
				t.Errorf("after a jump from 0 to %d with the window built at %v and read as %v, the stage wrote "+
					"sheets keyed %v, want every sheet the %v window lists, %v", jump, built, tc.live, got, tc.want, want)
			}
		})
	}
}

// TestAStageWritesFromItsRunsFirstPosition is the other half of B2's floor: a
// renderer lists a resumed image track from this run's first position on, so a
// tile track that is first delivered a sheet later still has the sheet before
// written, blank, rather than listed and 404.
func TestAStageWritesFromItsRunsFirstPosition(t *testing.T) {
	t.Parallel()
	stage, sheets, _ := stageOn(2*time.Second, &greyDecoder{})
	stage.start(t.Context(), sheets, 0)
	for position := int64(20); position <= 25; position++ {
		stage.tap(timing.GridUnit{Segment: position, Unit: api.MediaUnit{
			TrackID: "v720", RandomAccess: true, Payload: []byte{byte(position)},
		}}, api.ParamSets{Codec: api.CodecAVC, Records: [][]byte{{0x67}}}, time.Time{})
	}
	for deadline := time.Now().Add(testsupport.WaitCap(t)); len(sheets.written()) < 2; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			break
		}
	}
	stage.close()

	if written := fmt.Sprint(sheets.written()); written != "[v720-thumbs@10 v720-thumbs@25]" {
		t.Errorf("a stage started at 0 and first delivered 20 wrote %v, want sheet 0 blank and sheet 1", written)
	}
}

// TestATilePositionThatDoesNotOpenOnAnIDRIsCounted is review-995 N5: a tile
// position whose first packaged unit is not a random access point is a blank
// tile counted as no_idr, once, and its sheet is still written on time. A
// position that is not a tile's is not counted, whatever opens it.
func TestATilePositionThatDoesNotOpenOnAnIDRIsCounted(t *testing.T) {
	t.Parallel()
	decoder := &greyDecoder{}
	stage, sheets, counts := stageOn(2*time.Second, decoder)
	stage.start(t.Context(), sheets, 0)
	tap := func(position int64, randomAccess bool) {
		stage.tap(timing.GridUnit{Segment: position, Unit: api.MediaUnit{
			TrackID: "v720", RandomAccess: randomAccess, Payload: []byte{byte(position)},
		}}, api.ParamSets{Codec: api.CodecAVC, Records: [][]byte{{0x67}}}, time.Time{})
	}
	for position := range int64(11) {
		tap(position, position != 5 && position != 7)
	}
	for deadline := time.Now().Add(testsupport.WaitCap(t)); len(sheets.written()) == 0; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("sheet 0 was never written")
		}
	}
	stage.close()

	if n, _ := counts.of(reasonNoIDR); n != 1 {
		t.Errorf("open_origin_thumbnail_failures_total{reason=%q} = %d, want 1, for position 5 alone", reasonNoIDR, n)
	}
	if got := decoder.positions(); fmt.Sprint(got) != "[0 10]" {
		t.Errorf("the decoder was asked for %v, want [0 10]", got)
	}
	greys := tileGreys(t, sheets.written()[0].body)
	if !near(greys[0], greyOf(0)) || !near(greys[1], 0) || !near(greys[2], greyOf(10)) {
		t.Errorf("sheet 0's tiles are %v, want position 0's, a blank, and position 10's", greys)
	}
}

// TestAThumbnailTrackIsDeclaredOnlyWhereThereIsAPictureToTile is criteria 6
// and 8 at the declaration, with V3's zeros: the image track is the smallest
// AVC or HEVC rendition's, carries its sets and no bytes; a channel without
// thumbnails declares none and reports nothing; and one whose video is AV1
// declares none, says so in one line, and still reports every reason at zero;
// so does one whose tile track's picture the decode budget refuses (#1158).
func TestAThumbnailTrackIsDeclaredOnlyWhereThereIsAPictureToTile(t *testing.T) {
	t.Parallel()
	avc := func(width, height int) api.ParamSets {
		sets, err := slate.SynthesiseAVC(width, height, api.Rational{Num: 25, Den: 1})
		if err != nil {
			t.Fatalf("synthesising %dx%d: %v", width, height, err)
		}
		return sets
	}
	ladder := map[api.TrackID]api.ParamSets{"v1080": avc(1920, 1080), "v540": avc(960, 540)}
	av1 := map[api.TrackID]api.ParamSets{
		"v1080": {Codec: api.CodecAV1, Records: [][]byte{{0x0a, 0x0b}}},
		"v540":  {Codec: api.CodecAV1, Records: [][]byte{{0x0a, 0x0b}}},
	}
	// A tile track past the budget's side bound, and a node whose pixel budget
	// is one sample short of the ladder's smallest rendition: every decode of
	// either is refused, so neither opens a sheet of blanks (#1158).
	tall := map[api.TrackID]api.ParamSets{"v1080": avc(640, 32760), "v540": avc(320, 32760)}
	decoder := func(maxPixels int) *preview.Decoder {
		o := builtinPreview(t, preview.NewCells())
		o.Budget.MaxPixels = maxPixels
		return preview.New(o)
	}

	for _, tc := range []struct {
		name       string
		thumbnails TileDecoder
		sets       map[api.TrackID]api.ParamSets
		want       api.TrackID
		zeros      bool
		said       int
	}{
		{"an AVC ladder tiles its smallest rendition", &greyDecoder{}, ladder, "v540-thumbs", true, 0},
		{"thumbnails: false declares nothing", nil, ladder, "", false, 0},
		{"an AV1 ladder declares nothing and says so once", &greyDecoder{}, av1, "", true, 1},
		{"the node's decoder tiles an AVC ladder", preview.New(builtinPreview(t, preview.NewCells())), ladder, "v540-thumbs", true, 0},
		{"a 320x32760 tile track declares nothing and says so once", preview.New(builtinPreview(t, preview.NewCells())), tall, "", true, 1},
		{"a tile track past the pixel budget declares nothing and says so once", decoder(960*540 - 1), ladder,
			"", true, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logged bytes.Buffer
			counts := &failureCounts{}
			sink := NewSink(SinkOptions{
				SegmentDuration: sinkSegment,
				Channel:         "ch-a",
				Tracks: []trackSpec{
					{id: "v1080", kind: kindOf("video")}, {id: "v540", kind: kindOf("video")},
					{id: "a-main", kind: kindOf("audio")},
				},
				Thumbnails: tc.thumbnails,
				Report:     counts,
				Logger:     slog.New(slog.NewTextHandler(&logged, nil)),
			})
			init, stage := sink.thumbnailInit(observation{
				sets: tc.sets, grid: mustGrid(t),
			})

			if init.Ref.Track != tc.want || (stage == nil) != (tc.want == "") {
				t.Fatalf("declared %q (stage %v), want %q", init.Ref.Track, stage != nil, tc.want)
			}
			if tc.want != "" {
				parent, _ := iframe.ParentOf(tc.want)
				if !sameParamSets(init.Ref.ParamSets, tc.sets[parent]) || init.Data != nil ||
					init.Ref.Bandwidth != 0 || init.Ref.Language != "" || init.Ref.Version != firstInitVersion {
					t.Errorf("the image init is %+v, want %s's sets, no bytes, no bandwidth or language", init, parent)
				}
				if stage.width != 320 || stage.height != 180 {
					t.Errorf("a 960x540 rendition's tile is %dx%d, want 320x180", stage.width, stage.height)
				}
			}
			// Named here and not read off thumbnailFailureReasons, so a reason
			// dropped from that list is a red row (review-995 N5).
			for _, reason := range []string{"budget", "panic", "decode", "unsupported", "queue", "no_idr"} {
				if n, present := counts.of(reason); present != tc.zeros || n != 0 {
					t.Errorf("reason %q present=%t at %d, want present=%t at 0", reason, present, n, tc.zeros)
				}
			}
			if said := strings.Count(logged.String(), "no image track"); said != tc.said {
				t.Errorf("logged %d lines about the image track, want %d:\n%s", said, tc.said, logged.String())
			}
		})
	}
}

// TestAnImageTrackHasNoSampleEntryToDescribe is describeTrack's answer for a
// thumbnail track (#481): refused, because an image track's init is
// thumbnailInit's and carries no CMAF bytes, where borrowing its parent would
// build a video init nobody serves.
func TestAnImageTrackHasNoSampleEntryToDescribe(t *testing.T) {
	t.Parallel()
	sets, err := slate.SynthesiseAVC(960, 540, api.Rational{Num: 25, Den: 1})
	if err != nil {
		t.Fatal(err)
	}
	sink := NewSink(SinkOptions{SegmentDuration: sinkSegment, Tracks: []trackSpec{{id: "v540", kind: kindOf("video")}}})
	if _, init, err := sink.describeTrack("v540-thumbs", sets, mustGrid(t)); err == nil {
		t.Errorf("describeTrack built %d bytes of init for an image track, want a refusal", len(init.Data))
	}
	if _, _, err := sink.describeTrack(iframe.TrackFor("v540"), sets, mustGrid(t)); err != nil {
		t.Errorf("describeTrack refused the I-frame track: %v", err)
	}
}

// heldPositions is a spilledConfigIDs whose volume holds the given positions.
type heldPositions map[api.TrackID][]int64

func (h heldPositions) HighestConfigID(api.ChannelID) (api.ConfigID, error) { return 1, nil }
func (h heldPositions) ConfigurationRecord(api.ChannelID) (api.ConfigurationOpened, bool, error) {
	return api.ConfigurationOpened{}, false, nil
}
func (h heldPositions) CommittedPositions(track api.TrackRef) ([]int64, error) {
	return h[track.Track], nil
}
func (h heldPositions) RecordConfiguration(api.ChannelID, api.ConfigurationOpened) error { return nil }

// heldStore is a store whose volume answers with heldPositions.
type heldStore struct {
	api.SegmentStore
	heldPositions
}

// mediaFrom60 is the tile track's positions on the criterion-7 volume, 60
// through through.
func mediaFrom60(through int64) []int64 {
	var positions []int64
	for position := int64(60); position <= through; position++ {
		positions = append(positions, position)
	}
	return positions
}

// resumedImage is resumedWindow over a volume holding media and sheets, on a
// 2 s grid (k = 5): the image track's watermark, whether it has one, and its
// holes.
func resumedImage(t *testing.T, media, sheets []int64, live int64) (output.Resumption, int64, bool, []output.Hole) {
	t.Helper()
	sink := NewSink(SinkOptions{SegmentDuration: sinkSegment, Channel: "ch-a", Store: heldStore{heldPositions: heldPositions{
		"v720": media, "v720-thumbs": sheets,
	}}})
	resumed, _ := sink.resumedWindow(opening{configID: 1, resumed: true}, gridOf(2*time.Second), live,
		[]packager.TrackSpec{{ID: "v720"}}, "v720-thumbs")
	var holes []output.Hole
	for _, hole := range resumed.Holes {
		if hole.Track == "v720-thumbs" {
			holes = append(holes, hole)
		}
	}
	through, ok := resumed.PackagedThrough["v720-thumbs"]
	return resumed, through, ok, holes
}

// sheetsOfAGracefulStop is what a run that stopped right after delivering the
// tile track's position 115 leaves on the volume, with that position's decode
// still holding the permit when it closed: the sheets it wrote, started at 71.
func sheetsOfAGracefulStop(t *testing.T) []int64 {
	t.Helper()
	decoder := &greyDecoder{block: make(chan struct{}), blockFrom: 115, entered: make(chan struct{})}
	defer close(decoder.block)
	stage, sheets, _ := stageOn(2*time.Second, decoder)
	stage.start(t.Context(), sheets, 71)
	for position := int64(71); position <= 115; position++ {
		stage.tap(timing.GridUnit{Segment: position, Unit: api.MediaUnit{
			TrackID: "v720", RandomAccess: true, Payload: []byte{byte(position)},
		}}, api.ParamSets{Codec: api.CodecAVC, Records: [][]byte{{0x67}}}, time.Time{})
		// One tile at a time, so the queue never drops one: this is about the
		// close, not the queue.
		for deadline := time.Now().Add(testsupport.WaitCap(t)); position%5 == 0 && position < 115 &&
			!containsPosition(decoder.positions(), position); time.Sleep(time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("position %d was never decoded", position)
			}
		}
	}
	select {
	case <-decoder.entered:
	case <-time.After(testsupport.WaitCap(t)):
		t.Fatal("the stage never started decoding position 115")
	}
	stage.close()
	var positions []int64
	for _, sheet := range sheets.written() {
		positions = append(positions, sheet.position)
	}
	return positions
}

// TestARestartResumesTheImageTracksWatermark is criterion 7 over Resumption,
// on review-995 r3's probe: a volume holding media from 60 and the sheets at
// 85 and 100, k = 5. A resume inherits the newest sheet below live as the
// image track's watermark and states one hole on it, up to just above the
// sheet at 70, the one key with media under it and no sheet. So the sheets the
// volume holds stay listed however long the restart took: a key in the
// downtime has no media under it, and the stage writes it blank
// (TestAResumedStageWritesItsDowntimeBlank). A graceful stop leaves no key
// with media and no sheet, because the close writes the sheet whose key it
// delivered. A crash that loses that sheet does, and the floor then moves
// above it: the earlier sheets go unlisted, never 404 (accepted, for #486).
// A key with no sheet below the newest held one floors the same way, since
// the stage never writes below that sheet.
func TestARestartResumesTheImageTracksWatermark(t *testing.T) {
	t.Parallel()
	graceful := sheetsOfAGracefulStop(t)
	for _, tc := range []struct {
		name          string
		media, sheets []int64
		live          int64
		through, to   int64
	}{
		{"no downtime", mediaFrom60(109), []int64{85, 100}, 110, 100, 71},
		{"8 s down, no key passed", mediaFrom60(109), []int64{85, 100}, 114, 100, 71},
		{"12 s down, the key at 115 passed", mediaFrom60(109), []int64{85, 100}, 116, 100, 71},
		{"40 s down", mediaFrom60(109), []int64{85, 100}, 130, 100, 71},
		{"a graceful stop that delivered 115", mediaFrom60(115), graceful, 118, 115, 71},
		{"a crash that lost the sheet at 115", mediaFrom60(115), []int64{85, 100}, 118, 100, 116},
		// No media at 85 and no sheet there, below the held sheet at 100: the
		// stage never goes back below 100, so 85 would be listed and 404 if
		// only media under a key made it missing (review-995 r4 N1).
		{"no media and no sheet at 85, below the sheet at 100",
			slices.DeleteFunc(mediaFrom60(109), func(p int64) bool { return p == 85 }), []int64{100}, 110, 100, 86},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, through, ok, holes := resumedImage(t, tc.media, tc.sheets, tc.live)
			if !ok || through != tc.through {
				t.Errorf("over sheets %v the image track resumes at %d (%t), want %d, its newest sheet below %d",
					tc.sheets, through, ok, tc.through, tc.live)
			}
			if want := []output.Hole{{Track: "v720-thumbs", From: 60, To: tc.to}}; !slices.Equal(holes, want) {
				t.Errorf("over sheets %v the image track's holes are %+v, want %+v", tc.sheets, holes, want)
			}
		})
	}
}

// TestAResumedStageWritesItsDowntimeBlank is the stage's half of review-995
// B3: it starts above the image track's hole and its newest inherited sheet,
// so a key in the restart's downtime, with no media under it, is written
// blank before this run's first sheet, and no sheet the volume holds or one
// over inherited media is written. After a crash that lost the sheet at 115,
// whose media is on the volume, the stage starts above it.
func TestAResumedStageWritesItsDowntimeBlank(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		media  []int64
		live   int64
		writes string
	}{
		{"no downtime", mediaFrom60(109), 110, "[v720-thumbs@115 v720-thumbs@130 v720-thumbs@145]"},
		{"12 s down, the key at 115 passed", mediaFrom60(109), 116, "[v720-thumbs@115 v720-thumbs@130 v720-thumbs@145]"},
		{"40 s down", mediaFrom60(109), 130, "[v720-thumbs@115 v720-thumbs@130 v720-thumbs@145]"},
		{"a crash that lost the sheet at 115", mediaFrom60(115), 118, "[v720-thumbs@130 v720-thumbs@145]"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resumed, _, _, _ := resumedImage(t, tc.media, []int64{85, 100}, tc.live)
			stage, sheets, _ := stageOn(2*time.Second, &greyDecoder{})
			stage.next = timing.SheetFrom(stage.grid, thumbnailStart(resumed, "v720-thumbs", 60))
			for position := tc.live; position <= 145; position++ {
				stage.handle(t.Context(), tileAt(stage, position))
			}
			if written := fmt.Sprint(sheets.written()); written != tc.writes {
				t.Fatalf("the resumed stage wrote %s, want %s", written, tc.writes)
			}
			if first := sheets.written()[0]; first.position < tc.live {
				if greys := tileGreys(t, first.body); !near(greys[0], 0) || !near(greys[1], 0) || !near(greys[2], 0) {
					t.Errorf("the downtime's sheet at %d has tiles %v, want three blanks", first.position, greys)
				}
			}
		})
	}
}

// TestAStageClosedAfterAKeyPositionWritesItsSheet is review-995 B3's second
// cause: a close right after the tile track delivered a sheet's key position,
// with the decode holding the permit, still writes that sheet, from the tiles
// decoded so far and the rest blank, without decoding anything more; and it
// writes no sheet whose key was not delivered.
func TestAStageClosedAfterAKeyPositionWritesItsSheet(t *testing.T) {
	t.Parallel()
	decoder := &greyDecoder{block: make(chan struct{}), entered: make(chan struct{})}
	defer close(decoder.block)
	stage, sheets, _ := stageOn(2*time.Second, decoder)
	stage.start(t.Context(), sheets, 0)
	for position := range int64(13) {
		stage.tap(timing.GridUnit{Segment: position, Unit: api.MediaUnit{
			TrackID: "v720", RandomAccess: true, Payload: []byte{byte(position)},
		}}, api.ParamSets{Codec: api.CodecAVC, Records: [][]byte{{0x67}}}, time.Time{})
	}
	select {
	case <-decoder.entered:
	case <-time.After(testsupport.WaitCap(t)):
		t.Fatal("the stage never started decoding position 0")
	}
	stage.close()

	written := sheets.written()
	if fmt.Sprint(written) != "[v720-thumbs@10]" {
		t.Fatalf("a close after position 12 was delivered wrote %v, want the sheet at 10 alone", written)
	}
	if greys := tileGreys(t, written[0].body); !near(greys[0], 0) || !near(greys[1], 0) || !near(greys[2], 0) {
		t.Errorf("the sheet at 10 has tiles %v, want three blanks: no tile was decoded", greys)
	}
	if asked := decoder.positions(); fmt.Sprint(asked) != "[0]" {
		t.Errorf("the decoder was asked for %v, want [0] alone: the close decodes nothing", asked)
	}
}

// TestAStageClosedMidSheetKeepsTheTilesItDecoded is #481's B3 decision (b) with
// tiles in it: a close while the decode of a sheet's last tile holds the permit
// writes that sheet from the two tiles already decoded, as pictures, and the
// third blank, so the last sheet of a Configuration is not written all black
// (#1004).
func TestAStageClosedMidSheetKeepsTheTilesItDecoded(t *testing.T) {
	t.Parallel()
	decoder := &greyDecoder{block: make(chan struct{}), blockFrom: 10, entered: make(chan struct{})}
	defer close(decoder.block)
	stage, sheets, counts := stageOn(2*time.Second, decoder)
	stage.start(t.Context(), sheets, 0)
	for position := range int64(13) {
		stage.tap(timing.GridUnit{Segment: position, Unit: api.MediaUnit{
			TrackID: "v720", RandomAccess: true, Payload: []byte{byte(position)},
		}}, api.ParamSets{Codec: api.CodecAVC, Records: [][]byte{{0x67}}}, time.Time{})
	}
	// The stage decodes in order, so position 10 holding the permit means 0
	// and 5 are decoded.
	select {
	case <-decoder.entered:
	case <-time.After(testsupport.WaitCap(t)):
		t.Fatal("the stage never started decoding position 10")
	}
	stage.close()

	written := sheets.written()
	if fmt.Sprint(written) != "[v720-thumbs@10]" {
		t.Fatalf("a close after position 12 was delivered wrote %v, want the sheet at 10 alone", written)
	}
	greys := tileGreys(t, written[0].body)
	if !near(greys[0], greyOf(0)) || !near(greys[1], greyOf(5)) || !near(greys[2], 0) {
		t.Errorf("the sheet at 10 has tiles %v, want position 0's, position 5's and a blank", greys)
	}
	for _, reason := range thumbnailFailureReasons {
		if n, _ := counts.of(reason); n != 0 {
			t.Errorf("a close counted %d under %q, want nothing: a stop is not a failure", n, reason)
		}
	}
}

// TestAResumedImageWatermarkIsTheSeedOrAHeldSheet is criterion 7's other row: a
// channel that ran without thumbnails and restarts with them resumes its
// Configuration over a volume holding media and no sheet. The window reaches
// back to the media (#119), and the image track's watermark must name the
// writer's seed, adoptedFrom − 1, or a sheet the store holds, or both renderers
// would list sheets that were never written (review-995 B1). Here the media
// ends before the downtime's key at 610, which the stage writes blank
// (review-995 B3), so the watermark is that sheet.
func TestAResumedImageWatermarkIsTheSeedOrAHeldSheet(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	segments, spill := spillingStore(t, dir)
	first := editedTrunkRun(t, segments, newEvents(t), sinkEpoch, func(*SinkOptions) {})
	sealed(t, spill)

	// 22 s on, so the resumed run's few positions reach no sheet's key of their
	// own.
	events := newEvents(t)
	restarted := sinkEpoch.Add(22 * time.Second)
	second := editedTrunkRun(t, resumedStore(t, dir), events, restarted,
		func(o *SinkOptions) { o.Thumbnails = &greyDecoder{} })
	if second.sink.ConfigID() != first.sink.ConfigID() {
		t.Fatalf("the restart opened Configuration %d, not %d; this test is about a resume",
			second.sink.ConfigID(), first.sink.ConfigID())
	}

	rows, err := events.QueryChannel("ch-a", time.Time{}, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	var grid api.GridConfig
	opensAt := int64(-1)
	for _, row := range rows {
		switch r := row.(type) {
		case api.ConfigurationOpened:
			grid = r.Grid
		case api.IntervalOpened:
			if opensAt < 0 {
				opensAt = timing.SegmentAt(grid, r.Anchor.At)
			}
		}
	}
	if live := timing.SegmentAt(grid, restarted); opensAt < 0 || opensAt >= live {
		t.Fatalf("the resumed Configuration opens at %d and this run at %d; with no window reached back "+
			"to, this test asserts nothing", opensAt, live)
	}
	watermarks := events.PackagedThrough("ch-a", second.sink.ConfigID())
	stored := second.segments.SegmentNumbers(api.TrackRef{Channel: "ch-a", ConfigID: second.sink.ConfigID(),
		Track: "v720-thumbs"})
	if got, ok := watermarks["v720-thumbs"]; !ok || (got != opensAt-1 && !slices.Contains(stored, got)) {
		t.Errorf("the image track's watermark is %d (%t), and the store holds sheets %v: want %d, the seed, "+
			"or a sheet it holds", got, ok, stored, opensAt-1)
	}
}

// TestAResumedImageTrackListsOnlyTheSheetsItHolds is review-995's B2 and B3
// through the origin: a run without thumbnails, sealed, and a restart 46 s on
// with them, run until its tiles cross a sheet's key. Every sheet a document
// addresses is then fetched: the image track lists the sheets it holds and
// none it does not (#481), on both DASH documents and the HLS image playlist.
// Where the first run's media covers a sheet's key, that sheet is under the
// resume's hole and unlisted; where only the downtime does, the stage writes
// it blank and lists it.
func TestAResumedImageTrackListsOnlyTheSheetsItHolds(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		firstAt    time.Duration
		underMedia bool
	}{
		{"the first run's media covers a sheet's key", 16 * time.Second, true},
		{"only the downtime covers a sheet's key", 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			segments, spill := spillingStore(t, dir)
			first := editedTrunkRun(t, segments, newEvents(t), sinkEpoch.Add(tc.firstAt), func(*SinkOptions) {})
			sealed(t, spill)

			const image = "v720-thumbs"
			events := newEvents(t)
			restarted := sinkEpoch.Add(46 * time.Second)
			// The input ends right after this run's sheet key: the stage writes on its
			// own goroutine, and the close writes the sheet it was still assembling
			// (review-995 B3), so nothing here waits for it.
			second := editedTrunkRun(t, resumedStore(t, dir), events, restarted,
				func(o *SinkOptions) { o.Thumbnails = &greyDecoder{} })

			rows, err := events.QueryChannel("ch-a", time.Time{}, time.Time{})
			if err != nil {
				t.Fatal(err)
			}
			var grid api.GridConfig
			for _, row := range rows {
				if opened, ok := row.(api.ConfigurationOpened); ok {
					grid = opened.Grid
				}
			}
			through, ok := events.PackagedThrough("ch-a", second.sink.ConfigID())[image]
			if live := timing.SegmentAt(grid, restarted); !ok || through < live {
				t.Fatalf("the image track's watermark is %d (%t), below this run's first position %d: no sheet "+
					"was written and this test asserts nothing", through, ok, live)
			}
			low, high := producedSpan(t, first, "v720")
			firstKey, _, _ := timing.SheetsIn(grid, timing.SegmentRun{First: low, Last: math.MaxInt64})
			if under := timing.SheetPosition(grid, firstKey) <= high; under != tc.underMedia {
				t.Fatalf("the first run held media at [%d, %d], and a sheet key under it is %t, want %t: this row "+
					"asserts nothing", low, high, under, tc.underMedia)
			}

			now := timing.InstantOfSegment(grid, through+2)
			origin, err := output.NewOrigin(output.OriginOptions{
				Store: second.segments, Timeline: events, Clock: timing.NewScriptedClock(now),
				Window: func(api.ChannelID) time.Duration { return time.Minute },
			})
			if err != nil {
				t.Fatalf("NewOrigin: %v", err)
			}
			get := func(path string) (int, []byte) {
				response := httptest.NewRecorder()
				origin.ServeHTTP(response, httptest.NewRequest(http.MethodGet, path, nil))
				return response.Code, response.Body.Bytes()
			}

			span := preview.SheetTiles * timing.ThumbnailCadence(grid)
			newest := (through - timing.SheetPosition(grid, 0)) / span
			listed := map[string][]int64{}
			for _, document := range []string{"dash/timeline.mpd", "dash/manifest.mpd"} {
				code, body := get("/channels/ch-a/" + document)
				if code != http.StatusOK {
					t.Fatalf("GET %s = %d: %s", document, code, body)
				}
				parsed, err := mpd.ReadFromString(string(body))
				if err != nil {
					t.Fatalf("parsing %s: %v", document, err)
				}
				for _, period := range parsed.Periods {
					for _, set := range period.AdaptationSets {
						if set.ContentType != "image" {
							continue
						}
						template := set.Representations[0].SegmentTemplate
						sheet := int64(*template.StartNumber)
						if template.SegmentTimeline == nil {
							// A flat @duration addresses every sheet the time-shift
							// buffer reaches, up to the clock; the newest written is as
							// far as that matters.
							depth := time.Duration(*parsed.TimeShiftBufferDepth)
							sheet = max(sheet, timing.SegmentAt(grid, now.Add(-depth))/span)
							for ; sheet <= newest; sheet++ {
								listed[document] = append(listed[document], sheet)
							}
							continue
						}
						for _, s := range template.SegmentTimeline.S {
							for range s.R + 1 {
								listed[document] = append(listed[document], sheet)
								sheet++
							}
						}
					}
				}
			}
			if code, body := get("/channels/ch-a/hls/" + image + ".m3u8"); code == http.StatusOK {
				for line := range strings.Lines(string(body)) {
					if line = strings.TrimSpace(line); strings.HasSuffix(line, ".jpg") {
						var sheet int64
						if _, err := fmt.Sscan(line[strings.LastIndex(line, "/")+1:len(line)-len(".jpg")], &sheet); err != nil {
							t.Fatalf("the image playlist lists %q, which names no sheet", line)
						}
						listed["hls image playlist"] = append(listed["hls image playlist"], sheet)
					}
				}
			}

			for _, document := range []string{"dash/timeline.mpd", "dash/manifest.mpd", "hls image playlist"} {
				numbers := listed[document]
				if !slices.Contains(numbers, newest) {
					t.Errorf("%s lists sheets %v, without %d, the one this run wrote", document, numbers, newest)
				}
				for _, sheet := range numbers {
					path := fmt.Sprintf("/channels/ch-a/%d/%s/%d.jpg", second.sink.ConfigID(), image, sheet)
					if code, _ := get(path); code != http.StatusOK {
						t.Errorf("%s lists sheets %v, and GET %s = %d: a listed sheet the node does not hold",
							document, numbers, path, code)
					}
				}
			}
		})
	}
}

// slateByPosition is the slate generator with each track's IDR payload per
// position kept, so a test can name the slate a filled position delivered.
type slateByPosition struct {
	api.SlateGenerator
	mu   sync.Mutex
	idrs map[api.TrackID]map[int64][]byte
}

func (r *slateByPosition) Generate(target api.SlateTarget, span api.SlateSpan) ([]api.MediaUnit, error) {
	units, err := r.SlateGenerator.Generate(target, span)
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.idrs[target.Track] == nil {
		r.idrs[target.Track] = map[int64][]byte{}
	}
	position := span.FirstSegment
	for _, unit := range units {
		if unit.RandomAccess {
			r.idrs[target.Track][position] = unit.Payload
			position++
		}
	}
	return units, err
}

func (r *slateByPosition) idr(track api.TrackID, position int64) []byte {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.idrs[track][position]
}

// latest is the newest position the generator filled on track.
func (r *slateByPosition) latest(track api.TrackID) int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	newest := int64(0)
	for position := range r.idrs[track] {
		newest = max(newest, position)
	}
	return newest
}

// countingDecoder is the node's real decoder, with how often each payload was
// decoded kept.
type countingDecoder struct {
	*preview.Decoder
	mu      sync.Mutex
	decoded map[string]int
}

func (c *countingDecoder) Image(ctx context.Context, channel api.ChannelID, idr *preview.IDR) (*image.NRGBA, error) {
	c.mu.Lock()
	c.decoded[string(idr.Payload)]++
	c.mu.Unlock()
	return c.Decoder.Image(ctx, channel, idr)
}

func (c *countingDecoder) times(payload []byte) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.decoded[string(payload)]
}

// TestAFilledSheetIsTheSlateItDeliveredAndIsArchived is criterion 3 and V2 and
// V4 on a running sink: a sheet whose positions were all filled is the
// composition of each position's own delivered slate IDR, each decoded once,
// and it reaches the volume's committed packs, where no filled media position
// goes (ARC-2), because the image track is never marked filler.
func TestAFilledSheetIsTheSlateItDeliveredAndIsArchived(t *testing.T) {
	t.Parallel()
	segments, spill := spillingStore(t, t.TempDir())
	generator := &slateByPosition{SlateGenerator: slate.New(slate.Options{}), idrs: map[api.TrackID]map[int64][]byte{}}
	// The decode deadline on a clock nothing steps (#1433): on the wall clock a
	// loaded race run let a tile's decode overrun the 2 s budget, and the sheet
	// was composed without it.
	options := builtinPreview(t, preview.NewCells())
	options.Clock = timing.NewScriptedClock(time.Unix(0, 0))
	decoder := &countingDecoder{Decoder: preview.New(options), decoded: map[string]int{}}

	run := startLadderWith(t, func(o *SinkOptions) {
		filled(o)
		o.Slate = generator
		o.Store = segments
		o.Thumbnails = decoder
	})
	run.feed(ladderFixture(readFixture(t)))
	run.starve(80 * time.Second)

	opened := configurations(t, run)
	var thumbs api.InitRef
	for _, ref := range opened[0].Inits {
		if _, kind := iframe.ParentOf(ref.Track); kind == iframe.KindThumbnail {
			thumbs = ref
		}
	}
	if thumbs.Track == "" {
		t.Fatalf("a ladder with thumbnails opened with inits %v and no image track", opened[0].Inits)
	}
	for _, track := range opened[0].Tracks {
		if track == thumbs.Track {
			t.Errorf("ConfigurationOpened.Tracks lists %s; an image track is not a declared track (PKG-12)", track)
		}
	}
	tile, _ := iframe.ParentOf(thumbs.Track)

	// The newest sheet all of whose tiles were filled, read off the generator
	// while the sink still runs, since the sheet is written off its goroutine.
	k := timing.ThumbnailCadence(opened[0].Grid)
	ref := api.TrackRef{Channel: "ch-a", ConfigID: opened[0].ConfigID, Track: thumbs.Track}
	sheet := int64(-1)
	for s := generator.latest(tile) / (preview.SheetTiles * k); s > 0 && sheet < 0; s-- {
		if generator.idr(tile, s*preview.SheetTiles*k) != nil &&
			generator.idr(tile, timing.SheetPosition(opened[0].Grid, s)) != nil {
			sheet = s
		}
	}
	if sheet < 0 {
		t.Fatalf("eighty seconds of fill on %s held no whole sheet", tile)
	}
	key := timing.SheetPosition(opened[0].Grid, sheet)
	for deadline := time.Now().Add(testsupport.WaitCap(t)); ; time.Sleep(time.Millisecond) {
		if _, _, err := segments.Read(ref, key); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("sheet %d of %s was never stored at %d", sheet, thumbs.Track, key)
		}
	}
	if err := run.stop(); err != nil {
		t.Fatalf("Drain: %v", err)
	}
	sealed(t, spill)

	width, height, err := paramsets.VideoDimensions(thumbs.ParamSets)
	if err != nil {
		t.Fatal(err)
	}
	sarWidth, sarHeight, err := paramsets.SampleAspectRatio(thumbs.ParamSets)
	if err != nil {
		t.Fatal(err)
	}
	width, height = preview.TileSize(width, height, sarWidth, sarHeight)
	var tiles [preview.SheetTiles]*image.NRGBA
	for i := range tiles {
		position := sheet*preview.SheetTiles*k + int64(i)*k
		payload := generator.idr(tile, position)
		if payload == nil {
			t.Fatalf("the slate generator delivered no IDR on %s at filled position %d", tile, position)
		}
		if n := decoder.times(payload); n != 1 {
			t.Errorf("position %d's slate IDR was decoded %d times, want once, for its own tile", position, n)
		}
		picture, err := decoder.Decoder.Image(t.Context(), "slate", &preview.IDR{
			Codec: thumbs.ParamSets.Codec, Records: thumbs.ParamSets.Records, Payload: payload,
		})
		if err != nil {
			t.Fatalf("decoding position %d's slate IDR: %v", position, err)
		}
		tiles[i] = preview.Tile(picture, width, height)
	}
	want, err := preview.Sheet(width, height, tiles)
	if err != nil {
		t.Fatal(err)
	}
	if got := readSegmentRef(t, segments, ref, key); !bytes.Equal(got, want) {
		t.Errorf("sheet %d is not its three positions' own slate, decoded and composed (%d bytes, want %d)",
			sheet, len(got), len(want))
	}

	committed, err := spill.CommittedPositions(ref)
	if err != nil {
		t.Fatalf("CommittedPositions(%v): %v", ref, err)
	}
	if !containsPosition(committed, key) {
		t.Errorf("the volume's packs hold %s at %v and not the filled sheet at %d; the image track must "+
			"never be marked filler, since a sheet cannot be regenerated on read (ADR-0010)", thumbs.Track, committed, key)
	}
	tileRef := api.TrackRef{Channel: "ch-a", ConfigID: opened[0].ConfigID, Track: tile}
	if media, _ := spill.CommittedPositions(tileRef); containsPosition(media, key) {
		t.Fatalf("the volume holds %s's filled position %d, so this fixture cannot tell a filler mark from none", tile, key)
	}
}

func containsPosition(positions []int64, position int64) bool {
	for _, p := range positions {
		if p == position {
			return true
		}
	}
	return false
}

// readSegmentRef reads one stored object whole.
func readSegmentRef(t *testing.T, segments *store.Memory, ref api.TrackRef, seg int64) []byte {
	t.Helper()
	reader, size, err := segments.Read(ref, seg)
	if err != nil {
		t.Fatalf("Read(%v, %d): %v", ref, seg, err)
	}
	body := make([]byte, size)
	if _, err := reader.ReadAt(body, 0); err != nil {
		t.Fatalf("ReadAt(%v, %d): %v", ref, seg, err)
	}
	return body
}
