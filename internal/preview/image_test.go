package preview

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/jpeg"
	"testing"
	"time"

	"github.com/Eyevinn/hi264/pkg/encode"
	"github.com/Eyevinn/mp4ff/avc"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/Eyevinn/open-origin/internal/testsupport"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// The decode-to-image half (#479): Image, Tile and Sheet. What is asserted is
// that a tile decode sits behind the same boundary a `/preview.jpg` decode does,
// that the tile is the size O4 says, and that a failed tile leaves a blank and
// not a hole.
//
// internal/hls/image_test.go (same basename) renders the image playlist that
// lists the sheets made here.

// decodeAVC and decodeHEVC are `/preview.jpg`'s work for one codec — the picture,
// encoded — which the tests written before the decode was split in two call.
func decodeAVC(latest *IDR, budget Budget) ([]byte, error) {
	return encoded(pictureAVC(latest, budget))
}

func decodeHEVC(latest *IDR, budget Budget) ([]byte, error) {
	return encoded(pictureHEVC(latest, budget))
}

// TestImageTakesTheSamePermitAsJPEG is criterion 1: a decode-to-image call holds
// its channel's permit, so neither that channel's `/preview.jpg` decode nor a
// second tile decode starts beside it, while another channel's decodes run
// (#1604). Asserted by instrumentation: the JPEG work seam counts its calls, and
// a call that ran would be a decode beside the held one.
func TestImageTakesTheSamePermitAsJPEG(t *testing.T) {
	h := newHarness(t, func(*IDR, Budget) ([]byte, error) { return []byte("jpeg"), nil })

	entered, release := make(chan struct{}), make(chan struct{})
	h.picture = func(*IDR, Budget) (*image.NRGBA, error) {
		h.enter()
		defer h.inflight.Add(-1)
		entered <- struct{}{}
		<-release
		return image.NewNRGBA(image.Rect(0, 0, 2, 2)), nil
	}

	idr := &IDR{Codec: api.CodecAVC, Records: [][]byte{{0x67}}, Payload: []byte{0, 0, 0, 1, 0x65}}
	// The holder's deadline outlasts both refusals below; theirs is short, so a
	// refusal is quick. Image reads the budget once, before the permit.
	h.SetLimits(defaultCadence, Budget{Deadline: 30 * time.Second, MaxPixels: defaultMaxPixels})
	first := make(chan error, 1)
	go func() {
		_, err := h.Image(context.Background(), "ch-a", idr)
		first <- err
	}()
	<-entered
	h.SetLimits(defaultCadence, Budget{Deadline: 100 * time.Millisecond, MaxPixels: defaultMaxPixels})

	h.put("ch-a")
	if err := h.overrun(t, 100*time.Millisecond, func() error {
		_, err := h.JPEG(t.Context(), "ch-a")
		return err
	}); err == nil {
		t.Fatal("a /preview.jpg decode succeeded while a tile decode held its channel's permit")
	} else if got := reasonOf(t, err); got != ReasonBudget {
		t.Fatalf("a /preview.jpg decode behind a tile decode failed as %q, want %q", got, ReasonBudget)
	}
	if calls := h.calls.Load(); calls != 0 {
		t.Fatalf("the /preview.jpg work ran %d times while a tile decode held the permit", calls)
	}

	if err := h.overrun(t, 100*time.Millisecond, func() error {
		_, err := h.Image(t.Context(), "ch-a", idr)
		return err
	}); err == nil {
		t.Fatal("a second tile decode succeeded while the first held its channel's permit")
	} else if got := reasonOf(t, err); got != ReasonBudget {
		t.Fatalf("a second tile decode failed as %q, want %q", got, ReasonBudget)
	}

	// Another channel shares nothing with ch-a: its preview decodes beside the
	// held tile. Nothing steps the scripted clock here, so a decode queued behind
	// ch-a's permit waits until the cap and names itself.
	h.put("ch-b")
	answered := make(chan error, 1)
	go func() {
		_, err := h.JPEG(t.Context(), "ch-b")
		answered <- err
	}()
	select {
	case err := <-answered:
		if err != nil {
			t.Fatalf("ch-b's /preview.jpg decode failed while ch-a's tile held ch-a's permit: %v", err)
		}
	case <-time.After(testsupport.WaitCap(t)):
		t.Fatal("ch-b's /preview.jpg decode waited behind ch-a's tile")
	}

	close(release)
	if err := <-first; err != nil {
		t.Fatalf("the tile decode holding the permit failed: %v", err)
	}
	if peak := h.Peak(); peak != 2 {
		t.Fatalf("%d decodes ran at once, want 2: ch-a's tile and ch-b's preview, one per channel", peak)
	}
}

// TestImageKeepsTheSPSPixelBudget is MON-4's fourth property at the new entry
// point: Image reads the budget SetLimits stored, and a picture whose sequence
// parameter set declares more samples than it allows is refused as `budget`
// before any slice is decoded — for both codecs, over real decoders.
func TestImageKeepsTheSPSPixelBudget(t *testing.T) {
	avcRecords, avcPayload := generatedIDR(t, 640, 368)
	hevcRecords, hevcPayload := generatedHEVCIDR(t, 640, 368)

	d := New(Options{Cells: NewCells(), Cadence: defaultCadence, Budget: defaultBudget()})
	d.SetLimits(defaultCadence, Budget{Deadline: time.Minute, MaxPixels: 64 * 64})
	for _, idr := range []*IDR{
		{Codec: api.CodecAVC, Records: avcRecords, Payload: avcPayload},
		{Codec: api.CodecHEVC, Records: hevcRecords, Payload: hevcPayload},
	} {
		picture, err := d.Image(t.Context(), "ch-a", idr)
		if err == nil {
			t.Fatalf("a 640x368 %s tile decoded under a %d-sample budget", idr.Codec, 64*64)
		}
		if got := reasonOf(t, err); got != ReasonBudget {
			t.Errorf("a 640x368 %s tile over the budget was refused as %q, want %q", idr.Codec, got, ReasonBudget)
		}
		if picture != nil {
			t.Errorf("a refused %s tile still produced a picture", idr.Codec)
		}
	}
}

// TestImageMovesNoPreviewSeries is #479's decision: a tile decode, a failed one
// and a panicking one take the permit, deadline and recover, and move none of
// the open_origin_preview_* series, which keep meaning `/preview.jpg`.
func TestImageMovesNoPreviewSeries(t *testing.T) {
	h := newHarness(t, func(*IDR, Budget) ([]byte, error) { return nil, nil })
	h.picture = func(idr *IDR, _ Budget) (*image.NRGBA, error) {
		switch idr.Payload[0] {
		case 1:
			return nil, failed(ReasonDecode, "no")
		case 2:
			panic("no")
		default:
			return image.NewNRGBA(image.Rect(0, 0, 2, 2)), nil
		}
	}

	for marker, want := range map[byte]Reason{0: "", 1: ReasonDecode, 2: ReasonPanic} {
		_, err := h.Image(t.Context(), "ch-a", &IDR{Codec: api.CodecAVC, Payload: []byte{marker}})
		switch {
		case want == "" && err != nil:
			t.Errorf("a tile decode failed: %v", err)
		case want != "" && err == nil:
			t.Errorf("a tile decode that should fail as %q succeeded", want)
		case want != "" && reasonOf(t, err) != want:
			t.Errorf("a tile decode failed as %q, want %q", reasonOf(t, err), want)
		}
	}
	if _, err := h.Image(t.Context(), "ch-a", &IDR{Codec: api.CodecAV1, Payload: []byte{0}}); !UnsupportedCodec(err) {
		t.Errorf("an AV1 tile decode answered %v, want the unsupported-codec refusal", err)
	}

	if moved := movedSeries(t, h.Decoder); len(moved) != 0 {
		t.Fatalf("tile decodes moved %v; those series are /preview.jpg's", moved)
	}

	// And the same machinery still counts a /preview.jpg decode, so the
	// assertion above is about Image and not a registry that never moves.
	h.put("ch-a")
	_, _ = h.JPEG(t.Context(), "ch-a")
	if moved := movedSeries(t, h.Decoder); len(moved) == 0 {
		t.Fatal("a /preview.jpg decode moved no preview series, so the check above proves nothing")
	}
}

// movedSeries names every preview series that has left zero, read through a
// registry as a scrape would.
func movedSeries(t *testing.T, d *Decoder) []string {
	t.Helper()

	registry := prometheus.NewRegistry()
	registry.MustRegister(d.Collectors()...)
	families, err := registry.Gather()
	if err != nil {
		t.Fatalf("gathering: %v", err)
	}
	var moved []string
	for _, family := range families {
		for _, metric := range family.GetMetric() {
			if metric.GetCounter().GetValue() != 0 || metric.GetHistogram().GetSampleCount() != 0 {
				moved = append(moved, family.GetName())
			}
		}
	}
	return moved
}

// TestA1080pAVCAndA2160pHEVCIDRGiveA320x180Tile is criterion 2, over real hi264
// and hi265 through Image.
//
// The AVC access unit is generatedIDR's, with the sequence parameter set a real
// 1080p encoder sends in place of its own. generatedIDR codes whole macroblocks
// and declares no crop, so on its own it is a 1920x1088 picture; hi264's own
// generator at 1920x1080 writes the same macroblock grid with an 8-row bottom
// crop, which is what makes the picture 1080 rows. 2160 is 135 coding blocks, so
// the HEVC access unit needs no such help.
func TestA1080pAVCAndA2160pHEVCIDRGiveA320x180Tile(t *testing.T) {
	d := New(Options{Cells: NewCells(), Cadence: defaultCadence, Budget: Budget{Deadline: time.Minute, MaxPixels: defaultMaxPixels}})

	for _, idr := range []*IDR{cropped1080pIDR(t), hevc2160pIDR(t)} {
		picture, err := d.Image(t.Context(), "ch-a", idr)
		if err != nil {
			t.Fatalf("decoding the %s access unit: %v", idr.Codec, err)
		}
		width, height := TileSize(picture.Bounds().Dx(), picture.Bounds().Dy(), 1, 1)
		tile := Tile(picture, width, height)
		if got := tile.Bounds(); got.Dx() != 320 || got.Dy() != 180 {
			t.Errorf("a %v %s picture gave a %dx%d tile, want 320x180",
				picture.Bounds().Size(), idr.Codec, got.Dx(), got.Dy())
		}
	}
}

func cropped1080pIDR(t *testing.T) *IDR {
	t.Helper()
	records, payload := generatedIDR(t, 1920, 1080)
	sps, err := encode.GenerateSPS(encode.EncodeParams{Width: 1920, Height: 1080, QP: 26})
	if err != nil {
		t.Fatalf("generating a 1080p SPS: %v", err)
	}
	records[0] = avc.ExtractNalusFromByteStream(sps)[0]
	return &IDR{Codec: api.CodecAVC, Records: records, Payload: payload}
}

func hevc2160pIDR(t *testing.T) *IDR {
	t.Helper()
	records, payload := generatedHEVCIDR(t, 3840, 2160)
	return &IDR{Codec: api.CodecHEVC, Records: records, Payload: payload}
}

// TestASheetWithItsSecondTileFailedIsBlankThere is criterion 3: three positions,
// the middle one a malformed access unit, and a 960x180 sheet with the first and
// third tiles as decoded and the second black.
func TestASheetWithItsSecondTileFailedIsBlankThere(t *testing.T) {
	d := New(Options{Cells: NewCells(), Cadence: defaultCadence, Budget: Budget{Deadline: time.Minute, MaxPixels: defaultMaxPixels}})

	good := cropped1080pIDR(t)
	corrupt := *good
	corrupt.Payload = bytes.Clone(good.Payload)
	for i := len(corrupt.Payload) / 2; i < len(corrupt.Payload); i++ {
		corrupt.Payload[i] ^= 0xFF
	}

	var tiles [SheetTiles]*image.NRGBA
	for i, idr := range []*IDR{good, &corrupt, good} {
		picture, err := d.Image(t.Context(), "ch-a", idr)
		if err != nil {
			if i != 1 {
				t.Fatalf("decoding tile %d: %v", i+1, err)
			}
			continue
		}
		tiles[i] = Tile(picture, 320, 180)
	}
	if tiles[0] == nil || tiles[1] != nil || tiles[2] == nil {
		t.Fatalf("decoded tiles %v, want the first and third only", [3]bool{tiles[0] != nil, tiles[1] != nil, tiles[2] != nil})
	}

	width, height := TileSize(1920, 1080, 1, 1)
	sheet := compose(width, height, tiles)
	if got := sheet.Bounds(); got.Dx() != 960 || got.Dy() != 180 {
		t.Fatalf("the sheet is %dx%d, want 960x180", got.Dx(), got.Dy())
	}
	for _, slot := range []int{0, 2} {
		for y := range height {
			for x := range width {
				if got, want := sheet.NRGBAAt(slot*width+x, y), tiles[slot].NRGBAAt(x, y); got != want {
					t.Fatalf("tile %d at (%d,%d) is %v in the sheet, want the decoded %v", slot+1, x, y, got, want)
				}
			}
		}
	}
	black := color.NRGBA{A: 0xff}
	for y := range height {
		for x := range width {
			if got := sheet.NRGBAAt(width+x, y); got != black {
				t.Fatalf("the failed tile at (%d,%d) is %v, want opaque black", x, y, got)
			}
		}
	}

	encoded, err := Sheet(width, height, tiles)
	if err != nil {
		t.Fatalf("encoding the sheet: %v", err)
	}
	decoded, err := jpeg.Decode(bytes.NewReader(encoded))
	if err != nil {
		t.Fatalf("the sheet is not a JPEG: %v", err)
	}
	if got := decoded.Bounds(); got.Dx() != 960 || got.Dy() != 180 {
		t.Errorf("the encoded sheet is %dx%d, want 960x180", got.Dx(), got.Dy())
	}
}

// TestATileIs320WideAtThePicturesAspectAndNeverUpscaled is O4 over the shapes
// that matter: the two in criterion 2, a coded picture with no crop, a 4:3
// picture, and a picture already narrower than a tile, which is never upscaled
// (SVT's lowest rendition is 448x252, so a smaller one is the case to pin).
func TestATileIs320WideAtThePicturesAspectAndNeverUpscaled(t *testing.T) {
	for _, c := range []struct{ width, height, wantW, wantH int }{
		{1920, 1080, 320, 180},
		{3840, 2160, 320, 180},
		{1920, 1088, 320, 182},
		{448, 252, 320, 180},
		{720, 576, 320, 256},
		{320, 180, 320, 180},
		{256, 144, 256, 144},
		{16384, 16, 320, 2},
	} {
		if w, h := TileSize(c.width, c.height, 1, 1); w != c.wantW || h != c.wantH {
			t.Errorf("TileSize(%d, %d, 1:1) = %dx%d, want %dx%d", c.width, c.height, w, h, c.wantW, c.wantH)
		}
	}
}

// TestATileFollowsTheDisplayAspectNotThePixelGrid is #1160: a tile is drawn at
// the size the manifests advertise, so an anamorphic source's tile takes its
// height from the display width, width·sarWidth/sarHeight. The two SD shapes
// display 1047.3 and 872.7 samples wide over their full 720-sample width, and
// both come to 176 rows; 1440x1080 at 4:3 is 1920x1080. Below a tile's width a
// tile is never wider than the coded picture (decision on #1160, 2026-10-19):
// wide samples shorten it instead, and tall ones narrow it to the display width.
// A 1:1 picture is unchanged.
func TestATileFollowsTheDisplayAspectNotThePixelGrid(t *testing.T) {
	for _, c := range []struct{ width, height, sarWidth, sarHeight, wantW, wantH int }{
		{720, 576, 16, 11, 320, 176},    // PAL 16:9
		{720, 480, 40, 33, 320, 176},    // NTSC 16:9
		{720, 576, 12, 11, 320, 234},    // PAL 4:3
		{1440, 1080, 4, 3, 320, 180},    // HDV
		{1920, 1080, 1, 1, 320, 180},    // square
		{240, 180, 4, 3, 240, 135},      // wide samples below a tile: shortened, not widened
		{176, 144, 12, 11, 176, 132},    // QCIF at 12:11, the same
		{320, 180, 4, 3, 320, 136},      // exactly a tile wide: even rows, as above it
		{320, 176, 16, 11, 320, 122},    // the same at 16:11
		{256, 144, 1, 2, 128, 144},      // tall samples, within a tile
		{1920, 1080, 65535, 1, 320, 2},  // the widest Extended_SAR
		{1920, 1080, 1, 65535, 1, 1080}, // and the narrowest
	} {
		w, h := TileSize(c.width, c.height, c.sarWidth, c.sarHeight)
		if w != c.wantW || h != c.wantH {
			t.Errorf("TileSize(%d, %d, %d:%d) = %dx%d, want %dx%d",
				c.width, c.height, c.sarWidth, c.sarHeight, w, h, c.wantW, c.wantH)
		}
	}
}

// TestTheBoxFilterAveragesWhatEachPixelCovers is O3's filter on a picture whose
// answer is known: each 2x2 block of a 4x2 picture becomes one pixel, the
// rounded mean of the four.
func TestTheBoxFilterAveragesWhatEachPixelCovers(t *testing.T) {
	src := image.NewNRGBA(image.Rect(0, 0, 4, 2))
	values := []uint8{0, 10, 100, 101, 20, 31, 102, 103}
	for i, v := range values {
		src.SetNRGBA(i%4, i/4, color.NRGBA{R: v, G: 255 - v, B: v / 2, A: 0xff})
	}
	got := scale(src, 2, 1)
	for x, want := range []uint8{(0 + 10 + 20 + 31 + 2) / 4, (100 + 101 + 102 + 103 + 2) / 4} {
		if pixel := got.NRGBAAt(x, 0); pixel.R != want || pixel.A != 0xff {
			t.Errorf("output pixel %d is %v, want red %d and opaque", x, pixel, want)
		}
	}
}
