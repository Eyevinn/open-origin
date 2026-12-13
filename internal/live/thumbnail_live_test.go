//go:build live

package live

import (
	"bytes"
	"context"
	"fmt"
	"image"
	_ "image/jpeg" // the sheets are JPEGs, and image.DecodeConfig reads them through this
	"io"
	"math"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Eyevinn/dash-mpd/mpd"
	"github.com/Eyevinn/mp4ff/mp4"

	"github.com/Eyevinn/open-origin/internal/config"
	"github.com/Eyevinn/open-origin/internal/preview"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// PKG-12's image track on a running node (ADR-0010, #485). The hermetic tests
// show the stage writes the sheet its tiles make; what only a live node shows is
// that the sheets the two manifests name are there, and are pictures of the
// media the channel published at those positions, through a real encoder's IDRs,
// a slate, a damaged picture and a restart.
//
// Every lane here judges a sheet the same way, and the way is the claim: the
// sheet a node serves for sheet s is byte for byte the JPEG preview.Sheet makes
// of the tiles decoded from the first sample of each of its tile positions, read
// back from the tile track's own published segments. One comparison covers the
// sheet's size, its layout, which positions its tiles are, that each tile is the
// picture at its position and not a neighbour's, and that a tile the decoder
// could not read is the blank one; a lane that only decoded the JPEG's header
// would pass a sheet of the wrong pictures.

// thumbnailTileTrack and thumbnailTrack are the thumbnails template's tile track,
// its lowest rung, and the image track taken from it (ADR-0010's -thumbs suffix).
const (
	thumbnailTileTrack = "v540"
	thumbnailTrack     = thumbnailTileTrack + "-thumbs"
)

// thumbnailSheetSize is criterion 1's sheet: the harness's feed encodes the lo
// leg at 320x180 (startFeed), which TileSize leaves as it is, three tiles wide.
const thumbnailSheetWidth, thumbnailSheetHeight = 3 * 320, 180

// sheetGeometry is what the image playlist says about the track: k grid
// positions a tile, and the tile's size.
type sheetGeometry struct {
	k                     int64
	tileWidth, tileHeight int
}

var tilesTag = regexp.MustCompile(`#EXT-X-TILES:RESOLUTION=(\d+)x(\d+),LAYOUT=(\d+)x1,DURATION=([0-9.]+)`)

// imageSheets is the image playlist's listed sheets and the geometry its
// EXT-X-TILES states, read the way a player reads it.
func imageSheets(h *Harness) ([]Position, sheetGeometry, string, error) {
	positions, body, err := mediaPositions(h, thumbnailTrack)
	if err != nil {
		return nil, sheetGeometry{}, body, err
	}
	if !strings.Contains(body, "#EXT-X-IMAGES-ONLY") {
		return nil, sheetGeometry{}, body, fmt.Errorf("%s.m3u8 does not say it is images-only", thumbnailTrack)
	}
	match := tilesTag.FindStringSubmatch(body)
	if match == nil {
		return positions, sheetGeometry{}, body, nil
	}
	if match[3] != strconv.Itoa(preview.SheetTiles) {
		return nil, sheetGeometry{}, body, fmt.Errorf("LAYOUT=%sx1, want %dx1", match[3], preview.SheetTiles)
	}
	width, _ := strconv.Atoi(match[1])
	height, _ := strconv.Atoi(match[2])
	seconds, _ := strconv.ParseFloat(match[4], 64)
	k := int64(math.Round(seconds / ladderSegmentDuration.Seconds()))
	return positions, sheetGeometry{k: k, tileWidth: width, tileHeight: height}, body, nil
}

// waitForSheets waits until the image playlist lists at least n sheets, for n
// sheets' spans and two more: a LIVE channel can be one span short of its first
// sheet's last tile, and the other is slack for the decode and the listing.
func waitForSheets(t *testing.T, h *Harness, n int) ([]Position, sheetGeometry) {
	t.Helper()
	var sheets []Position
	var geometry sheetGeometry
	h.WaitFor(time.Duration(n+2)*sheetSpan(), fmt.Sprintf("%d sheets listed in %s.m3u8", n, thumbnailTrack), func() (bool, string, error) {
		listed, g, body, err := imageSheets(h)
		if err != nil {
			return false, body, nil
		}
		sheets, geometry = listed, g
		return len(listed) >= n && g.k > 0, body, nil
	})
	return sheets, geometry
}

// tileDecoder decodes tile positions the way the node does — preview's one
// decoder over the first sample of the position and the parameter sets its
// Configuration carries — from what the origin published for the tile track.
type tileDecoder struct {
	h       *Harness
	decoder *preview.Decoder
	inits   map[string][][]byte
	tiles   map[int64]decodedTile
}

// decodedTile is one position of the tile track: its first sample decoded to a
// tile, or nil and the decode's error, and how many samples the segment holds;
// or gap, a position with no media to decode: an EXT-X-GAP, or one the channel
// never packaged. Either is a blank tile no decode was attempted for.
type decodedTile struct {
	tile    *image.NRGBA
	err     error
	samples int
	gap     bool
}

func newTileDecoder(h *Harness) *tileDecoder {
	cfg, err := config.Load()
	if err != nil {
		h.t.Fatalf("loading the built-in configuration: %v", err)
	}
	return &tileDecoder{h: h, decoder: preview.New(preview.Options{Cells: preview.NewCells(),
		Cadence: cfg.Preview.Cadence.Duration(),
		Budget:  preview.Budget{Deadline: cfg.Preview.Deadline.Duration(), MaxPixels: cfg.Preview.MaxPixels}}),
		inits: map[string][][]byte{}, tiles: map[int64]decodedTile{}}
}

// position decodes one listed position of the tile track, once.
func (d *tileDecoder) position(ctx context.Context, position Position) (decodedTile, error) {
	if done, ok := d.tiles[position.Number]; ok {
		return done, nil
	}
	if position.Gap {
		d.tiles[position.Number] = decodedTile{gap: true}
		return d.tiles[position.Number], nil
	}
	records, ok := d.inits[position.Init]
	if !ok {
		body, status, err := d.h.get(d.h.public, position.Init)
		if err != nil || status != 200 {
			return decodedTile{}, fmt.Errorf("fetching %s: status=%d err=%v", position.Init, status, err)
		}
		init, err := mp4.DecodeFile(bytes.NewReader(body))
		if err != nil || init.Init == nil {
			return decodedTile{}, fmt.Errorf("parsing %s: %v", position.Init, err)
		}
		avcx := init.Init.Moov.Trak.Mdia.Minf.Stbl.Stsd.AvcX
		if avcx == nil {
			return decodedTile{}, fmt.Errorf("%s carries no avcC", position.Init)
		}
		records = append(append([][]byte{}, avcx.AvcC.SPSnalus...), avcx.AvcC.PPSnalus...)
		d.inits[position.Init] = records
	}
	body, status, err := d.h.get(d.h.public, position.URI)
	if err != nil || status != 200 {
		return decodedTile{}, fmt.Errorf("fetching %s: status=%d err=%v", position.URI, status, err)
	}
	parsed, err := mp4.DecodeFile(bytes.NewReader(body))
	if err != nil || len(parsed.Segments) != 1 || len(parsed.Segments[0].Fragments) == 0 {
		return decodedTile{}, fmt.Errorf("parsing %s: %v", position.URI, err)
	}
	samples, err := parsed.Segments[0].Fragments[0].GetFullSamples(nil)
	if err != nil || len(samples) == 0 {
		return decodedTile{}, fmt.Errorf("reading the first sample of %s: %v", position.URI, err)
	}
	count, err := samplesInSegment(body)
	if err != nil {
		return decodedTile{}, fmt.Errorf("counting the samples of %s: %v", position.URI, err)
	}
	picture, decodeErr := d.decoder.Image(ctx, "live", &preview.IDR{Codec: api.CodecAVC, Records: records, Payload: samples[0].Data})
	result := decodedTile{err: decodeErr, samples: count}
	if decodeErr == nil {
		// The lane's feed is square-sampled, so the picture alone sizes its tile.
		bounds := picture.Bounds()
		width, height := preview.TileSize(bounds.Dx(), bounds.Dy(), 1, 1)
		result.tile = preview.Tile(picture, width, height)
	}
	d.tiles[position.Number] = result
	return result, nil
}

// expectedSheet is the JPEG sheet s has to be, and its tiles, from the tile
// track's positions as the origin lists them now.
func (d *tileDecoder) expectedSheet(ctx context.Context, s int64, g sheetGeometry) ([]byte, []decodedTile, error) {
	listed, body, err := mediaPositions(d.h, thumbnailTileTrack)
	if err != nil {
		return nil, nil, fmt.Errorf("%v\n%s", err, body)
	}
	byNumber := make(map[int64]Position, len(listed))
	for _, position := range listed {
		byNumber[position.Number] = position
	}
	var tiles [preview.SheetTiles]*image.NRGBA
	decoded := make([]decodedTile, preview.SheetTiles)
	for i := range preview.SheetTiles {
		number := s*preview.SheetTiles*g.k + int64(i)*g.k
		position, ok := byNumber[number]
		if !ok && len(listed) > 0 && number < listed[0].Number {
			// Before the first position the tile track lists: on a lane that has
			// run for less than the 120 s window, a position the channel never
			// packaged, which is a blank tile counted by nothing (#481, V5). The
			// channel's first sheet is listed once its last tile is, whatever
			// came before the channel started.
			decoded[i] = decodedTile{gap: true}
			continue
		}
		if !ok {
			return nil, nil, fmt.Errorf("tile position %d of sheet %d is not listed in %s.m3u8 (listed %v)",
				number, s, thumbnailTileTrack, positionNumbers(listed))
		}
		if decoded[i], err = d.position(ctx, position); err != nil {
			return nil, nil, err
		}
		tiles[i] = decoded[i].tile
	}
	sheet, err := preview.Sheet(g.tileWidth, g.tileHeight, tiles)
	return sheet, decoded, err
}

// fetchSheet is one sheet as a player fetches it, with its media type.
func fetchSheet(h *Harness, uri string) ([]byte, string, int, error) {
	response, err := h.public.Get(uri)
	if err != nil {
		return nil, "", 0, err
	}
	defer func() { _ = response.Body.Close() }()
	body, err := io.ReadAll(response.Body)
	return body, response.Header.Get("Content-Type"), response.StatusCode, err
}

// requireSheetIsItsTiles fetches a listed sheet and holds it to criterion 1's
// size and to the tiles its positions decode to.
func requireSheetIsItsTiles(t *testing.T, h *Harness, d *tileDecoder, sheet Position, g sheetGeometry) []decodedTile {
	t.Helper()
	served, contentType, status, err := fetchSheet(h, sheet.URI)
	if err != nil || status != 200 {
		t.Fatalf("sheet %d (%s): status=%d err=%v", sheet.Number, sheet.URI, status, err)
	}
	if contentType != "image/jpeg" {
		t.Errorf("sheet %d is served as %q, want image/jpeg", sheet.Number, contentType)
	}
	config, format, err := image.DecodeConfig(bytes.NewReader(served))
	if err != nil || format != "jpeg" {
		t.Fatalf("sheet %d does not decode as a JPEG: format=%q err=%v", sheet.Number, format, err)
	}
	if config.Width != thumbnailSheetWidth || config.Height != thumbnailSheetHeight {
		t.Errorf("sheet %d is %dx%d, want %dx%d", sheet.Number, config.Width, config.Height,
			thumbnailSheetWidth, thumbnailSheetHeight)
	}
	// The sheet is listed once its last tile is decoded, from the first sample of
	// that position, and the tile track's playlist lists the position once its
	// segment is complete: up to one segment later, and one more to publish it.
	last := sheet.Number*preview.SheetTiles*g.k + (preview.SheetTiles-1)*g.k
	h.WaitFor(2*ladderSegmentDuration, fmt.Sprintf("%s.m3u8 lists position %d, sheet %d's last tile", thumbnailTileTrack,
		last, sheet.Number), func() (bool, string, error) {
		listed, body, err := mediaPositions(h, thumbnailTileTrack)
		return err == nil && len(listed) > 0 && listed[len(listed)-1].Number >= last, body, nil
	})
	want, tiles, err := d.expectedSheet(t.Context(), sheet.Number, g)
	if err != nil {
		t.Fatalf("rebuilding sheet %d from %s's segments: %v", sheet.Number, thumbnailTileTrack, err)
	}
	if !bytes.Equal(served, want) {
		t.Errorf("sheet %d is not the sheet its tile positions decode to (%d bytes served, %d rebuilt); "+
			"tile decodes: %s", sheet.Number, len(served), len(want), describeTiles(tiles))
	}
	return tiles
}

func describeTiles(tiles []decodedTile) string {
	parts := make([]string, len(tiles))
	for i, tile := range tiles {
		switch {
		case tile.gap:
			parts[i] = "blank (nothing packaged)"
		case tile.err != nil:
			parts[i] = "blank (" + tile.err.Error() + ")"
		default:
			parts[i] = "picture"
		}
	}
	return strings.Join(parts, ", ")
}

// TestThumbnailSheetsAreServedWhereBothManifestsNameThem is criterion 1: every
// sheet the image playlist lists is the URL both DASH documents resolve its
// number to, is served as a 960x180 JPEG, and is the sheet its tile positions
// decode to.
func TestThumbnailSheetsAreServedWhereBothManifestsNameThem(t *testing.T) {
	t.Parallel()
	h := newHarness(t, "thumbnails")
	waitForLive(t, h, "v1080", "v720", "v540", "a-main")

	master, status, err := h.get(h.public, h.publicBase+"/channels/ladder/hls/index.m3u8")
	if err != nil || status != 200 {
		t.Fatalf("the multivariant playlist: status=%d err=%v", status, err)
	}
	want := fmt.Sprintf(`RESOLUTION=%dx%d,CODECS="jpeg",URI="%s.m3u8"`, thumbnailSheetWidth/preview.SheetTiles,
		thumbnailSheetHeight, thumbnailTrack)
	if !strings.Contains(string(master), "#EXT-X-IMAGE-STREAM-INF:") || !strings.Contains(string(master), want) {
		t.Fatalf("the multivariant playlist does not name the image playlist (%s):\n%s", want, master)
	}

	sheets, g := waitForSheets(t, h, 2)
	hlsURL := make(map[int64]string, len(sheets))
	for _, sheet := range sheets {
		hlsURL[sheet.Number] = sheet.URI
	}

	for _, document := range []string{"timeline.mpd", "manifest.mpd"} {
		urls := dashSheetURLs(t, h, document, g)
		shared := 0
		for number, uri := range urls {
			if listed, ok := hlsURL[number]; ok {
				shared++
				if listed != uri {
					t.Errorf("%s resolves sheet %d to %s and the image playlist lists %s", document, number, uri, listed)
				}
			}
		}
		if shared == 0 {
			t.Errorf("%s addresses none of the sheets the image playlist lists (%v)", document, positionNumbers(sheets))
		}
	}

	d := newTileDecoder(h)
	whole := 0
	for _, sheet := range sheets {
		tiles := requireSheetIsItsTiles(t, h, d, sheet, g)
		pictures := 0
		for i, tile := range tiles {
			if tile.tile == nil && !tile.gap {
				t.Errorf("tile %d of sheet %d does not decode on a clean feed: %s", i, sheet.Number, describeTiles(tiles))
			}
			if tile.tile != nil {
				pictures++
			}
		}
		if pictures == len(tiles) {
			whole++
		}
	}
	// The first sheet may begin before the channel did, so its first tiles are
	// blank by V5; a lane whose every sheet were that would have compared no
	// picture at all.
	if whole == 0 {
		t.Errorf("no listed sheet (%v) has every tile a picture", positionNumbers(sheets))
	}
	requireImagePlaylistOutlivesHLSWindow(t, h, g)
	h.persistReport("thumbnail-sheets", map[string]any{"sheets": positionNumbers(sheets), "k": g.k})
	h.Close()
}

// requireImagePlaylistOutlivesHLSWindow is #1018's exemption on a running node:
// hlsWindow caps the media playlists but not the image playlist. The template
// pins hlsWindow to the whole window to keep the lane's other assertions whole,
// so the lane ends by dropping it with a reload (a live field: no rebuild), which
// leaves the default of config.DefaultHLSWindowSegments segments. Then the tile
// track's playlist lists at most that many while the image playlist still lists
// a sheet that ends before the oldest of them (a capped listing would still
// hold one that straddles the cap's edge). One sheet span is the wait, the
// time a new sheet takes to push an older one beyond the cap.
func requireImagePlaylistOutlivesHLSWindow(t *testing.T, h *Harness, g sheetGeometry) {
	t.Helper()
	before, err := os.ReadFile(h.configPath)
	if err != nil {
		t.Fatalf("reading the scenario document: %v", err)
	}
	pinned := []byte("hlsWindow: window\n")
	if !bytes.Contains(before, pinned) {
		t.Fatalf("the thumbnails scenario no longer pins hlsWindow; this lane drops it:\n%s", before)
	}
	if err := os.WriteFile(h.configPath, bytes.Replace(before, pinned, nil, 1), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := h.node.cmd.Process.Signal(syscall.SIGHUP); err != nil {
		t.Fatalf("signalling the node: %v", err)
	}
	h.WaitFor(10*time.Second, "a reapply that applies hlsWindow in place", func() (bool, string, error) {
		log := processText(h.node)
		return strings.Contains(log, "rebuilt=0 updated=1"), tail(log), nil
	})

	capped := config.DefaultHLSWindowSegments
	h.WaitFor(sheetSpan(), fmt.Sprintf("%s.m3u8 listing at most %d segments while %s.m3u8 lists a sheet older than them",
		thumbnailTileTrack, capped, thumbnailTrack), func() (bool, string, error) {
		tiles, tileBody, err := mediaPositions(h, thumbnailTileTrack)
		if err != nil || len(tiles) == 0 {
			return false, tileBody, nil
		}
		sheets, _, imageBody, err := imageSheets(h)
		if err != nil || len(sheets) == 0 {
			return false, imageBody, nil
		}
		oldest := tiles[0].Number
		report := fmt.Sprintf("%s lists %d positions from %d, %s lists sheets %v (a sheet is %d positions)",
			thumbnailTileTrack, len(tiles), oldest, thumbnailTrack, positionNumbers(sheets), preview.SheetTiles*g.k)
		return len(tiles) <= capped && (sheets[0].Number+1)*preview.SheetTiles*g.k <= oldest, report, nil
	})
}

// dashSheetURLs is every sheet number one DASH document addresses in its newest
// Period's image AdaptationSet, resolved to the URL a player would fetch:
// timeline.mpd's S run, or manifest.mpd's flat template over the sheets the
// image playlist lists. Each number is held to the time its document says it
// begins at: S@t, or the flat @startNumber at @presentationTimeOffset.
func dashSheetURLs(t *testing.T, h *Harness, document string, g sheetGeometry) map[int64]string {
	t.Helper()
	base := h.publicBase + "/channels/ladder/dash/" + document
	body, status, err := h.get(h.public, base)
	if err != nil || status != 200 {
		t.Fatalf("%s: status=%d err=%v", document, status, err)
	}
	parsed, err := mpd.MPDFromBytes(body)
	if err != nil || len(parsed.Periods) == 0 {
		t.Fatalf("%s does not parse: %v\n%s", document, err, body)
	}
	period := parsed.Periods[len(parsed.Periods)-1]
	var representation *mpd.RepresentationType
	for _, set := range period.AdaptationSets {
		if set.ContentType == "image" && len(set.Representations) == 1 {
			representation = set.Representations[0]
		}
	}
	if representation == nil || representation.Id != thumbnailTrack || representation.SegmentTemplate == nil {
		t.Fatalf("%s's newest Period has no image AdaptationSet for %s:\n%s", document, thumbnailTrack, body)
	}
	if representation.Width != thumbnailSheetWidth || representation.Height != thumbnailSheetHeight {
		t.Errorf("%s states the sheet as %dx%d", document, representation.Width, representation.Height)
	}
	tiled := false
	for _, property := range representation.EssentialProperties {
		tiled = tiled || (property.SchemeIdUri == "http://dashif.org/thumbnail_tile" &&
			property.Value == fmt.Sprintf("%dx1", preview.SheetTiles))
	}
	if !tiled {
		t.Errorf("%s's image Representation carries no thumbnail_tile %dx1 descriptor", document, preview.SheetTiles)
	}

	template := representation.SegmentTemplate
	sheetTicks := uint64(preview.SheetTiles*g.k) * uint64(template.GetTimescale()) *
		uint64(ladderSegmentDuration/time.Second)
	// A sheet's number is its time: sheet n begins at n·3k·d on the absolute
	// grid, which is how a player turns a time into the sheet to fetch, so a
	// number off by one names the neighbour's pictures at every time.
	numbers := map[int64]bool{}
	if template.StartNumber == nil {
		t.Fatalf("%s's image SegmentTemplate states no @startNumber", document)
	}
	switch {
	case template.SegmentTimeline != nil:
		next, at := int64(*template.StartNumber), uint64(0)
		for _, s := range template.SegmentTimeline.S {
			if s.D != sheetTicks {
				t.Errorf("%s's sheet S@d is %d, want %d (3k·d)", document, s.D, sheetTicks)
			}
			if s.T != nil {
				at = *s.T
			}
			for range s.R + 1 {
				if at != uint64(next)*sheetTicks {
					t.Errorf("%s numbers the sheet at S@t %d as %d, which begins at %d (n·3k·d)",
						document, at, next, uint64(next)*sheetTicks)
				}
				numbers[next] = true
				next++
				at += s.D
			}
		}
	case template.Duration != nil:
		if uint64(*template.Duration) != sheetTicks {
			t.Errorf("%s's sheet @duration is %d, want %d (3k·d)", document, *template.Duration, sheetTicks)
		}
		var periodStart uint64
		if template.PresentationTimeOffset != nil {
			periodStart = *template.PresentationTimeOffset
		}
		if start := uint64(*template.StartNumber); start*sheetTicks != periodStart {
			t.Errorf("%s's @startNumber %d begins at %d, and its Period starts at @presentationTimeOffset %d",
				document, start, start*sheetTicks, periodStart)
		}
		listed, _, _, err := imageSheets(h)
		if err != nil {
			t.Fatal(err)
		}
		for _, sheet := range listed {
			numbers[sheet.Number] = true
		}
	default:
		t.Fatalf("%s addresses its sheets with neither a timeline nor a duration", document)
	}
	reference, _ := url.Parse(base)
	urls := make(map[int64]string, len(numbers))
	for number := range numbers {
		media, err := url.Parse(strings.ReplaceAll(template.Media, "$Number$", strconv.FormatInt(number, 10)))
		if err != nil {
			t.Fatal(err)
		}
		urls[number] = reference.ResolveReference(media).String()
	}
	return urls
}

// TestThumbnailTilesOverAFillerSpanAreTheSlate is criterion 2: with every leg
// cut, a sheet whose positions are all filled is the slate of each of its tile
// positions, decoded per tile (#481: a filled position's tile is that position's
// slate, and the default slate burns a clock into every IDR, so no one picture
// stands for the span).
func TestThumbnailTilesOverAFillerSpanAreTheSlate(t *testing.T) {
	t.Parallel()
	h := newHarness(t, "thumbnails")
	waitForLive(t, h, "v1080", "v720", "v540", "a-main")
	_, g := waitForSheets(t, h, 1)

	for _, leg := range []string{"hi", "mid", "lo"} {
		h.cutLeg(leg)
	}
	filledAt, _ := waitForFillerState(t, h)
	// The first sheet whose first tile is past the position FILLER was read in,
	// so every one of its positions is slate and none is the fill's first,
	// which may open on what the leg delivered before it went.
	span := preview.SheetTiles * g.k
	first := gridPositionAt(filledAt, ladderSegmentDuration)/span + 1

	var sheet Position
	h.WaitFor(time.Duration(2*span)*ladderSegmentDuration+20*time.Second,
		fmt.Sprintf("sheet %d, the first wholly inside the filler span", first), func() (bool, string, error) {
			listed, _, body, err := imageSheets(h)
			if err != nil {
				return false, body, nil
			}
			for _, candidate := range listed {
				if candidate.Number == first {
					sheet = candidate
					return true, body, nil
				}
			}
			return false, body, nil
		})

	d := newTileDecoder(h)
	tiles := requireSheetIsItsTiles(t, h, d, sheet, g)
	for i, tile := range tiles {
		if tile.tile == nil {
			t.Errorf("tile %d of the filled sheet %d is blank, and a filled position's slate decodes: %s",
				i, sheet.Number, describeTiles(tiles))
		}
	}
	// And the pictures are the slate's, not the last live picture held over:
	// the default slate's SMPTE bars put a saturated colour in the tile's top
	// band that the feed's testsrc2 does not, which the player pages' probe
	// (hack/player/probe.mjs) reads the same way (SLATE_BARS). Checked on the
	// decoded tile and not assumed from the segment being filled.
	if !looksLikeBars(tiles[0].tile) {
		t.Errorf("the first tile of the filled sheet %d does not carry the slate's bars", sheet.Number)
	}
	h.persistReport("thumbnail-filler", map[string]any{"sheet": sheet.Number, "filledAt": filledAt})
	h.Close()
}

// looksLikeBars says whether a tile's top band is SMPTE 75% bars: seven
// columns, each within tolerance of its bar's colour, as hack/player/probe.mjs
// reads a presented frame (SLATE_BARS, SLATE).
func looksLikeBars(tile *image.NRGBA) bool {
	if tile == nil {
		return false
	}
	bars := [7][3]int{{191, 191, 191}, {191, 191, 0}, {0, 191, 191}, {0, 191, 0}, {191, 0, 191}, {191, 0, 0}, {0, 0, 191}}
	const tolerance = 50
	bounds := tile.Bounds()
	y0, y1 := bounds.Dy()*2/100, bounds.Dy()*18/100
	matched := 0
	for c, bar := range bars {
		x0, x1 := c*bounds.Dx()/7+1, (c+1)*bounds.Dx()/7-1
		var sum [3]int
		n := 0
		for y := y0; y < y1; y++ {
			for x := x0; x < x1; x++ {
				pixel := tile.NRGBAAt(bounds.Min.X+x, bounds.Min.Y+y)
				sum[0], sum[1], sum[2] = sum[0]+int(pixel.R), sum[1]+int(pixel.G), sum[2]+int(pixel.B)
				n++
			}
		}
		ok := n > 0
		for k := range 3 {
			ok = ok && abs(sum[k]/max(n, 1)-bar[k]) <= tolerance
		}
		if ok {
			matched++
		}
	}
	return matched >= 6
}

func abs(v int) int {
	if v < 0 {
		return -v
	}
	return v
}

// TestThumbnailSheetsOutliveANodeRestartWithSegdir is criterion 4: with
// node.segdir, a sheet written before a graceful restart is still listed and
// served afterwards, the same bytes, and the stage goes on writing after it.
func TestThumbnailSheetsOutliveANodeRestartWithSegdir(t *testing.T) {
	t.Parallel()
	h := newHarness(t, "thumbnails")
	waitForLive(t, h, "v1080", "v720", "v540", "a-main")
	before, _ := waitForSheets(t, h, 2)
	held := make(map[int64][]byte, len(before))
	for _, sheet := range before {
		body, _, status, err := fetchSheet(h, sheet.URI)
		if err != nil || status != 200 {
			t.Fatalf("sheet %d before the restart: status=%d err=%v", sheet.Number, status, err)
		}
		held[sheet.Number] = body
	}
	newest := before[len(before)-1].Number

	h.stopNode(syscall.SIGINT)
	h.restartNode()
	waitForLive(t, h, "v1080", "v720", "v540", "a-main")

	var after []Position
	h.WaitFor(3*ladderSegmentDuration+20*time.Second, "the pre-restart sheets listed again", func() (bool, string, error) {
		listed, _, body, err := imageSheets(h)
		if err != nil {
			return false, body, nil
		}
		numbers := map[int64]bool{}
		for _, sheet := range listed {
			numbers[sheet.Number] = true
		}
		for number := range held {
			if !numbers[number] {
				return false, body, nil
			}
		}
		after = listed
		return true, body, nil
	})
	for _, sheet := range after {
		body, ok := held[sheet.Number]
		if !ok {
			continue
		}
		served, _, status, err := fetchSheet(h, sheet.URI)
		if err != nil || status != 200 {
			t.Errorf("sheet %d after the restart: status=%d err=%v", sheet.Number, status, err)
			continue
		}
		if !bytes.Equal(served, body) {
			t.Errorf("sheet %d is %d bytes after the restart and was %d before it", sheet.Number, len(served), len(body))
		}
	}

	// And the stage did not stop at the restart: a sheet past the newest one
	// before it is written and served.
	span := time.Duration(preview.SheetTiles*int(timing.ThumbnailCadence(ladderGrid())))*ladderSegmentDuration + 20*time.Second
	h.WaitFor(span, fmt.Sprintf("a sheet past %d after the restart", newest), func() (bool, string, error) {
		listed, _, body, err := imageSheets(h)
		if err != nil || len(listed) == 0 {
			return false, body, nil
		}
		last := listed[len(listed)-1]
		if last.Number <= newest {
			return false, body, nil
		}
		_, _, status, err := fetchSheet(h, last.URI)
		return err == nil && status == 200, fmt.Sprintf("sheet %d status=%d\n%s", last.Number, status, body), err
	})
	h.persistReport("thumbnail-restart", map[string]any{"before": positionNumbers(before), "after": positionNumbers(after)})
	h.Close()
}

// sheetSpan is one sheet's span on the ladder grid, 3k·d.
func sheetSpan() time.Duration {
	return time.Duration(timing.SheetSpan(ladderGrid())) * ladderSegmentDuration
}

// ladderGrid is the thumbnail templates' grid: d = 2 s at the video timescale.
func ladderGrid() api.GridConfig {
	const timescale = 240000
	return api.GridConfig{Timescale: timescale, SegmentDuration: int64(ladderSegmentDuration / time.Second * timescale)}
}

// damagedFirstIDR is the first IDR the damaged lane rots, in the encode's own
// order: far enough in that the channel is LIVE and its first sheet written
// before any damage arrives, so the damage is a fault in a running channel.
const damagedFirstIDR = 15

// TestACorruptedIDRCostsOneBlankTileAndNoMedia is criterion 3, and #481
// criterion 4's media half.
//
// The feed is an encode whose GOP is d, so each IDR heads one grid position,
// and hack/tsfeed's --damage-idr rots k consecutive ones: k consecutive
// positions, exactly one of which is a tile position, whatever the anchor. The
// claim is that this costs that one tile and nothing else: the sheet holding it
// is the sheet of its other tiles with that one blank, the failures counter moves
// by one, the channel never leaves LIVE, and every damaged position is still
// listed and holds as many samples as its neighbours, with nothing dropped.
//
// Fixture claim: undecodable-idr.
func TestACorruptedIDRCostsOneBlankTileAndNoMedia(t *testing.T) {
	t.Parallel()
	k := timing.ThumbnailCadence(ladderGrid())
	seconds := 180
	encode := damagedIDREncode(t, seconds)
	h := newHarnessWith(t, "thumbnails-damaged", feedChoice{coldStart: true})
	h.feed = startProcess(t, "tsfeed damaged-idr", "python3", filepath.Join("..", "..", "hack", "tsfeed", "tsfeed.py"),
		"--file", encode, "--damage-idr", fmt.Sprintf("%d:%d", damagedFirstIDR, k),
		"--host", "127.0.0.1", "--port", strconv.Itoa(h.ports.RelayHi), "--plan", fmt.Sprintf("clean:%d", seconds))
	waitForLive(t, h, thumbnailTileTrack, "a-main")
	// The media counters are read once the channel has published its own
	// media and before the first damaged IDR arrives (damagedFirstIDR·d into
	// the feed): what the anchor drops as the channel starts is the start's,
	// and the sweep accounts for it as that, not the damage's.
	waitForCompletedSegments(t, h, thumbnailTileTrack, "a-main")
	dropped := droppedUnits(t, h)
	for reason, before := range thumbnailFailures(t, h) {
		if before != 0 {
			t.Fatalf("open_origin_thumbnail_failures_total{reason=%q} is %.0f before any damage arrived", reason, before)
		}
	}

	// Every listed position of the tile track is decoded as it appears, until
	// k consecutive ones have failed and the sheet holding the tile among them
	// is listed. The channel's state is read on every poll, so a LIVE that
	// lapsed between two reads of it is still seen.
	d := newTileDecoder(h)
	var damaged []int64
	var tile int64 = -1
	var sheet Position
	var g sheetGeometry
	states := map[string]int{}
	h.WaitFor(time.Duration(damagedFirstIDR+4*k)*ladderSegmentDuration+60*time.Second,
		fmt.Sprintf("%d damaged positions and the sheet of the tile among them", k), func() (bool, string, error) {
			body, err := h.metrics()
			if err != nil {
				return false, string(body), nil
			}
			for name, value := range ParseMetrics(body) {
				if strings.HasPrefix(name, `open_origin_channel_state{channel="ladder"`) && value == 1 {
					states[name]++
				}
			}
			listed, playlist, err := mediaPositions(h, thumbnailTileTrack)
			if err != nil {
				return false, playlist, nil
			}
			damaged = damaged[:0]
			for _, position := range listed {
				decoded, err := d.position(t.Context(), position)
				if err != nil {
					return false, playlist, err
				}
				if decoded.err != nil {
					damaged = append(damaged, position.Number)
				}
			}
			if int64(len(damaged)) < k {
				return false, fmt.Sprintf("damaged so far %v", damaged), nil
			}
			for _, number := range damaged {
				if number%k == 0 {
					tile = number
				}
			}
			sheets, geometry, imageBody, err := imageSheets(h)
			if err != nil {
				return false, imageBody, nil
			}
			g = geometry
			for _, candidate := range sheets {
				if candidate.Number == tile/(preview.SheetTiles*k) {
					sheet = candidate
					return true, imageBody, nil
				}
			}
			return false, imageBody, nil
		})

	if int64(len(damaged)) != k || damaged[len(damaged)-1]-damaged[0] != k-1 {
		t.Fatalf("the positions whose first sample does not decode are %v, want %d consecutive ones", damaged, k)
	}
	if g.k != k {
		t.Fatalf("the image playlist states a %d-position cadence and the grid gives %d", g.k, k)
	}
	tiles := requireSheetIsItsTiles(t, h, d, sheet, g)
	blank := 0
	for _, decoded := range tiles {
		if decoded.tile == nil {
			blank++
		}
	}
	if blank != 1 {
		t.Errorf("sheet %d has %d blank tiles, want the one at position %d: %s", sheet.Number, blank, tile, describeTiles(tiles))
	}

	// One increment, under decode, and only once the sheet is written: the
	// counter is moved by the decode, which precedes it. The reason is the
	// claim's kind: a tile lost to budget or queue is as blank in the same
	// sheet, and the rebuilt sheet above, made by the harness's own decode,
	// cannot tell the two apart.
	for reason, after := range thumbnailFailures(t, h) {
		want := 0.0
		if reason == string(preview.ReasonDecode) {
			want = 1
		}
		if after != want {
			t.Errorf("open_origin_thumbnail_failures_total{reason=%q} moved by %.0f over %d damaged IDRs of which "+
				"one is a tile, want %.0f", reason, after, k, want)
		}
	}
	if len(states) != 1 || states[`open_origin_channel_state{channel="ladder",state="LIVE"}`] == 0 {
		t.Errorf("the channel's state across the damage was %v, want LIVE throughout", states)
	}

	// The media half: every damaged position is listed, not a gap, and holds as
	// many samples as the undamaged positions around it.
	reference := 0
	for number, decoded := range d.tiles {
		if decoded.err == nil && !decoded.gap && number > damaged[0]-k && number < damaged[len(damaged)-1]+k {
			reference = max(reference, decoded.samples)
		}
	}
	for _, number := range damaged {
		decoded := d.tiles[number]
		if decoded.gap || decoded.samples != reference {
			t.Errorf("damaged position %d: gap=%v, %d samples against its neighbours' %d", number, decoded.gap,
				decoded.samples, reference)
		}
	}
	for name, value := range droppedUnits(t, h) {
		if value != dropped[name] {
			t.Errorf("%s moved from %.0f to %.0f across the damage: it cost media", name, dropped[name], value)
		}
	}
	h.persistReport("thumbnail-damaged-idr", map[string]any{
		"damaged": damaged, "tile": tile, "sheet": sheet.Number, "samples": reference, "states": states,
	})
	h.Close()
}

// droppedUnits is every open_origin_dropped_units_total series the node exports.
func droppedUnits(t *testing.T, h *Harness) map[string]float64 {
	t.Helper()
	body, err := h.metrics()
	if err != nil {
		t.Fatal(err)
	}
	series := map[string]float64{}
	for name, value := range ParseMetrics(body) {
		if strings.HasPrefix(name, "open_origin_dropped_units_total{") {
			series[name] = value
		}
	}
	return series
}

// thumbnailFailures is open_origin_thumbnail_failures_total on the lane's
// channel, by reason.
func thumbnailFailures(t *testing.T, h *Harness) map[string]float64 {
	t.Helper()
	body, err := h.metrics()
	if err != nil {
		t.Fatal(err)
	}
	reasons := map[string]float64{}
	for name, value := range ParseMetrics(body) {
		if match := failureReason.FindStringSubmatch(name); match != nil {
			reasons[match[1]] = value
		}
	}
	if _, ok := reasons[string(preview.ReasonDecode)]; !ok {
		t.Fatalf("no open_origin_thumbnail_failures_total{reason=%q} series for the channel, and a channel that "+
			"declares thumbnails exports every reason from zero: %v", preview.ReasonDecode, reasons)
	}
	return reasons
}

// failureReason reads the reason off one of the lane channel's
// open_origin_thumbnail_failures_total series.
var failureReason = regexp.MustCompile(`^open_origin_thumbnail_failures_total\{channel="ladder",reason="([a-z_]+)"\}$`)

// damagedIDREncode is the damaged lane's feed: a 320x180 H.264 encode with a GOP
// of exactly d, on the adoption lane's recipe (adoptionEncodes) and for its
// reason — a transport stream this long is generated, not committed — muxed at
// tsfeed's pacing rate so it arrives in real time. libx264 by name, single
// slice per picture, so one IDR is one slice NAL.
func damagedIDREncode(t *testing.T, seconds int) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "damaged-idr.ts")
	gop := strconv.Itoa(int(ladderSegmentDuration / time.Second * 25))
	args := []string{"-hide_banner", "-loglevel", "error",
		"-f", "lavfi", "-i", "testsrc2=size=320x180:rate=25",
		"-f", "lavfi", "-i", "sine=frequency=1000:sample_rate=48000",
		"-t", strconv.Itoa(seconds), "-map", "0:v", "-map", "1:a",
		"-c:v", "libx264", "-pix_fmt", "yuv420p", "-preset", "veryfast",
		"-g", gop, "-keyint_min", gop, "-sc_threshold", "0",
		"-c:a", "aac", "-b:a", "96k",
		"-f", "mpegts", "-muxrate", "1500000", "-y", path}
	if out, err := exec.Command("ffmpeg", args...).CombinedOutput(); err != nil {
		t.Fatalf("generating the damaged lane's encode: %v\n%s", err, out)
	}
	return path
}
