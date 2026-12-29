package hls

import (
	"bytes"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/Eyevinn/hls-m3u8/m3u8"

	"github.com/Eyevinn/open-origin/internal/paramsets"
	"github.com/Eyevinn/open-origin/internal/preview"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// A thumbnail track (ADR-0010, dev-477) is rendered as an Image Media Playlist (the
// HLS image playlist specification, v0.4): one EXT-X-IMAGE-STREAM-INF in the
// multivariant playlist, and a media playlist marked EXT-X-IMAGES-ONLY whose
// segments are the sheets, each described by EXT-X-TILES.
//
// The sheets are the bytes internal/dash addresses, under the same numbers (OUT-1).
// Sheet s holds preview.SheetTiles tiles, one every k grid positions
// (timing.ThumbnailCadence), so it covers positions s·3k to s·3k+3k−1 of the
// absolute grid; its last tile, s·3k+2k, is its store key, and the newest
// complete sheet's last tile is the track's watermark (dev-481, O7). It is listed
// exactly when that last tile is inside the window the track's own evidence
// narrows the document to, which is internal/dash's rule too: the playlist never
// lists a sheet past the watermark. A media sequence number is a sheet number,
// as it is a grid position for a segment, and the runs of a document stay
// contiguous across a Configuration boundary on one grid: the last sheet whose
// last tile precedes the handover is followed by the first one whose last tile
// does not.
//
// Its EXT-X-TARGETDURATION is a sheet's span rounded to the second, 30 at
// d = 2s, and it lists the whole window, not hlsWindow (dev-1018), so RFC 8216
// §6.2.2's three target durations are the window's to hold: internal/config
// refuses a thumbnails channel's window below timing.MinimumThumbnailWindow, 94s
// at d = 2s, and an unset one is that minimum (dev-1162).
//
// hls-m3u8 has no image tags, so they are written as custom tags. A custom tag
// map is iterated in random order, so each map holds one tag: the multivariant
// playlist's image stream is one tag, the media playlist's one playlist tag is
// EXT-X-IMAGES-ONLY, and each segment's is EXT-X-TILES (HA-4).

// rawTag is a tag the library has no type for, written as given.
type rawTag struct{ name, text string }

func (t rawTag) TagName() string       { return t.name }
func (t rawTag) Encode() *bytes.Buffer { return bytes.NewBufferString(t.text) }
func (t rawTag) String() string        { return t.text }

// tileSize is a thumbnail track's tile, from its parent's sequence parameter set,
// which the thumbnail InitRef carries: its cropped size and its sample aspect
// ratio, as the stage reads them.
func tileSize(ref api.InitRef) (width, height int, err error) {
	width, height, err = paramsets.VideoDimensions(ref.ParamSets)
	if err != nil {
		return 0, 0, fmt.Errorf("hls: describing track %s: %w", ref.Track, err)
	}
	sarWidth, sarHeight, err := paramsets.SampleAspectRatio(ref.ParamSets)
	if err != nil {
		return 0, 0, fmt.Errorf("hls: describing track %s: %w", ref.Track, err)
	}
	width, height = preview.TileSize(width, height, sarWidth, sarHeight)
	return width, height, nil
}

// setImageStreams adds the thumbnail track's EXT-X-IMAGE-STREAM-INF, if there is
// one, as the playlist's one image-stream tag.
//
// RESOLUTION is the tile's: with EXT-X-TILES in the image playlist, the target
// resolution is "the size of individual Image Tiles in the Grid". BANDWIDTH is
// timing.ImageBandwidth over the whole sheet, the same call internal/dash makes
// for @bandwidth, so the two documents state one number for one track. Nothing
// here holds the ladder back (dev-338): no player starts on an image stream, and the
// image playlist answers api.ErrNothingListed on its own until its first sheet is
// complete.
func setImageStreams(playlist *m3u8.MasterPlaylist, in api.ManifestInput, ref *api.InitRef) error {
	if ref == nil {
		return nil
	}
	width, height, err := tileSize(*ref)
	if err != nil {
		return err
	}
	bandwidth := timing.ImageBandwidth(in.MeasuredPeak[ref.Track], in.Grid, timing.SheetSpan(in.Grid),
		preview.SheetTiles*width, height)
	playlist.SetCustomTag(rawTag{name: "#EXT-X-IMAGE-STREAM-INF:", text: fmt.Sprintf(
		`#EXT-X-IMAGE-STREAM-INF:BANDWIDTH=%d,RESOLUTION=%dx%d,CODECS="jpeg",URI="%s"`,
		bandwidth, width, height, mediaPlaylistURI(ref.Track))})
	return nil
}

// sheetRun is one Configuration's sheets.
type sheetRun struct {
	span        timing.ConfigSpan
	first, last int64
}

// sheetsOf is the sheets whose last tile is inside each media run, which carries
// the window, the handover, the bound, the retention floor and the watermark
// exactly as a segment run does. timing.SheetsIn is the key the stage writes by
// (timing.SheetPosition) read back (dev-481). A run starts above a missing span
// of the track's own, which is a resume's floor (timing.HeldFrom).
func sheetsOf(in api.ManifestInput, runs []mediaRun, track api.TrackID) []sheetRun {
	var out []sheetRun
	for _, run := range runs {
		listed := run.listed
		listed.First = timing.HeldFrom(in, run.span, track, listed)
		if first, last, ok := timing.SheetsIn(run.span.Grid, listed); ok {
			out = append(out, sheetRun{span: run.span, first: first, last: last})
		}
	}
	return out
}

// sheetURI is sheet s's URL, the one internal/dash's $Number$ template resolves.
func sheetURI(configID api.ConfigID, track api.TrackID, sheet int64) string {
	return fmt.Sprintf("../%d/%s/%d.jpg", configID, track, sheet)
}

// renderImage renders a thumbnail track's image media playlist.
//
// A discontinuity is stated on the first sheet whose last tile is at or after
// it, the first sheet whose pictures are from the far side. A sheet cannot be
// split, so n boundaries inside one sheet's 3k positions are n
// EXT-X-DISCONTINUITY tags before its one URI (dev-994): a segment's Discontinuity
// Sequence Number counts the tags before it (RFC 8216bis 6.2.1), so each sheet's
// is the one the video playlists give its last tile's segment, as matching
// content's must be (6.2.4), and EXT-X-DISCONTINUITY-SEQUENCE counts boundaries,
// not sheets. The library writes one tag per segment; the others go in that
// sheet's one custom tag, ahead of EXT-X-TILES (HA-4). The RFC allows the
// doubled tag only by silence, and readers differ: Shaka 4.12 counts at most one
// tag per segment, so it trails video by one while such a sheet is listed, and
// Apple's mediastreamvalidator flags a doubled tag but never reads image
// playlists.
//
// A sheet the store failed to keep is listed and 404s, as it does in DASH, and
// one missing thumbnail is a blank tile: the only missing span the track
// records is a resume's floor, which sheetsOf starts above.
//
// Until its first sheet is complete the playlist answers api.ErrNothingListed,
// which the origin holds (holdManifest) and then answers 404, for up to 3k·d
// after a start.
func renderImage(in api.ManifestInput, lock api.TimingLock, ref api.InitRef) ([]byte, string, error) {
	width, height, err := tileSize(ref)
	if err != nil {
		return nil, "", err
	}

	chain := configurations(in, lock, viewInstant(in))
	media, _ := mediaRuns(in, listable(chain, ref.Track, true), ref.Track, ref.Track)
	runs := sheetsOf(in, media, ref.Track)
	if len(runs) == 0 {
		return nil, "", fmt.Errorf("hls: %s has no complete sheet to list yet: %w", ref.Track, api.ErrNothingListed)
	}

	count := uint(0)
	for _, run := range runs {
		count += uint(run.last - run.first + 1)
	}
	playlist, err := m3u8.NewMediaPlaylist(count, count)
	if err != nil {
		return nil, "", fmt.Errorf("hls: sizing %s's playlist to %d sheets: %w", ref.Track, count, err)
	}
	playlist.SeqNo = uint64(runs[0].first)

	grid := runs[0].span.Grid
	sheet := timing.SheetSpan(grid)
	sheetDuration := time.Duration(sheet) * timing.SegmentDuration(grid)
	tile := float64(timing.ThumbnailCadence(grid)) * timing.SegmentDuration(grid).Seconds()
	playlist.SetTargetDuration(uint(timing.TargetDuration(sheetDuration) / time.Second))
	playlist.SetCustomTag(rawTag{name: "#EXT-X-IMAGES-ONLY", text: "#EXT-X-IMAGES-ONLY"})
	tiles := rawTag{name: "#EXT-X-TILES:", text: fmt.Sprintf("#EXT-X-TILES:RESOLUTION=%dx%d,LAYOUT=%dx1,DURATION=%s",
		width, height, preview.SheetTiles, strconv.FormatFloat(tile, 'f', playlist.WritePrecision(), 64))}

	breaks := map[int64]int{}
	for position := range discontinuities(in, chain) {
		// The first sheet whose key is at or past the break: the one it lands in.
		breaks[timing.SheetFrom(grid, position)]++
	}
	for s, n := range breaks {
		if s < runs[0].first {
			playlist.DiscontinuitySeq += uint64(n)
		}
	}

	for i, run := range runs {
		for s := run.first; s <= run.last; s++ {
			if err := playlist.Append(sheetURI(run.span.ConfigID, ref.Track, s), sheetDuration.Seconds(), ""); err != nil {
				return nil, "", fmt.Errorf("hls: listing sheet %d of %s: %w", s, ref.Track, err)
			}
			described := tiles
			if n := breaks[s]; n > 0 {
				described.text = strings.Repeat("#EXT-X-DISCONTINUITY\n", n-1) + tiles.text
				if err := playlist.SetDiscontinuity(); err != nil {
					return nil, "", fmt.Errorf("hls: marking sheet %d of %s discontinuous: %w", s, ref.Track, err)
				}
			}
			if i == 0 && s == run.first {
				if err := playlist.SetProgramDateTime(timing.InstantOfSegment(grid, s*sheet)); err != nil {
					return nil, "", fmt.Errorf("hls: dating sheet %d of %s: %w", s, ref.Track, err)
				}
			}
			if err := playlist.SetCustomSegmentTag(described); err != nil {
				return nil, "", fmt.Errorf("hls: describing sheet %d of %s: %w", s, ref.Track, err)
			}
		}
	}

	playlist.SetVersion(max(minVersion(playlist), mediaPlaylistVersion))
	return []byte(playlist.String()), contentType, nil
}
