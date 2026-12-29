package preview

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"image"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/demux"
	"github.com/Eyevinn/open-origin/internal/testgolden"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// The byte pins (dev-1006): what `/preview.jpg` and a thumbnail sheet encode to for
// real encoders' IDRs, held as sha256 digests in a testgolden fixture, so a change
// anywhere in the decode, conversion, scaling or encode moves a digest and fails
// here rather than reaching every node's previews and sheets unseen (SC6).
//
// internal/testgolden/golden_test.go (same basename) tests the harness these
// pins are asserted through.

// The committed captures the byte pins are decoded from. They are read in place,
// as internal/ingest and internal/demux read them, rather than copied: what is
// pinned is this package's encode of a real encoder's IDR, and the capture is
// the input, not the expectation.
const (
	avcCapturePath  = "../channel/testdata/capture.ts"
	hevcCapturePath = "../demux/testdata/capture-hevc.ts"
)

// TestThePreviewAndASheetKeepTheirBytes pins SC6 and the sheet beside it: the
// sha256 of `/preview.jpg` for the first IDR of each committed capture, through
// Decoder.JPEG as the handler calls it, and of one sheet tiled from the AVC
// capture's first three IDRs through Image, Tile and Sheet as the thumbnail
// stage calls them.
//
// A change to the conversion, the scaler, the quality or the encoder moves a
// digest here, which is the point: every preview and every sheet a node serves
// moves with it, and until this test the claim that one did not rested on a PR
// body (dev-479, dev-1006). A move that is meant is re-recorded with
// `make golden PKG=./internal/preview RUN='^TestThePreviewAndASheetKeepTheirBytes$$'`
// in a git checkout (make golden guards with git diff, so a `git archive` copy
// needs `git init -q && git add -A && git commit -qm base` first), and the diff
// says which picture moved.
func TestThePreviewAndASheetKeepTheirBytes(t *testing.T) {
	var out strings.Builder

	for _, capture := range []struct {
		path  string
		codec api.CodecID
	}{
		{avcCapturePath, api.CodecAVC},
		{hevcCapturePath, api.CodecHEVC},
	} {
		idrs := captureIDRs(t, capture.path, capture.codec)
		cells := NewCells()
		cells.For("golden").Put(idrs[0].Codec, idrs[0].Records, idrs[0].Payload, time.Unix(0, 0))
		d := New(Options{Cells: cells, Cadence: defaultCadence, Budget: Budget{Deadline: time.Minute, MaxPixels: defaultMaxPixels}})
		picture, err := d.JPEG(t.Context(), "golden")
		if err != nil {
			t.Fatalf("/preview.jpg of %s's first IDR: %v", capture.path, err)
		}
		fmt.Fprintf(&out, "preview.jpg  %-5s  %s  first IDR  %6d B  %s\n",
			capture.codec, capture.path, len(picture.Bytes), digest(picture.Bytes))
	}

	idrs := captureIDRs(t, avcCapturePath, api.CodecAVC)
	if len(idrs) < SheetTiles {
		t.Fatalf("%s holds %d IDRs, want %d for one sheet", avcCapturePath, len(idrs), SheetTiles)
	}
	d := New(Options{Cells: NewCells(), Cadence: defaultCadence, Budget: Budget{Deadline: time.Minute, MaxPixels: defaultMaxPixels}})
	var tiles [SheetTiles]*image.NRGBA
	for i := range tiles {
		picture, err := d.Image(t.Context(), "golden", idrs[i])
		if err != nil {
			t.Fatalf("decoding IDR %d of %s: %v", i, avcCapturePath, err)
		}
		width, height := TileSize(picture.Bounds().Dx(), picture.Bounds().Dy(), 1, 1)
		tiles[i] = Tile(picture, width, height)
	}
	width, height := tiles[0].Bounds().Dx(), tiles[0].Bounds().Dy()
	sheet, err := Sheet(width, height, tiles)
	if err != nil {
		t.Fatalf("composing the sheet: %v", err)
	}
	fmt.Fprintf(&out, "sheet        %-5s  %s  IDRs 0-2  %dx%d tiles  %6d B  %s\n",
		api.CodecAVC, avcCapturePath, width, height, len(sheet), digest(sheet))

	testgolden.Assert(t, "jpeg-sha256", []byte(out.String()))
}

// captureIDRs demuxes a committed capture's video and returns each random-access
// unit as the IDR the media path puts in a preview cell: the epoch's parameter
// sets as records and the sample as its payload.
func captureIDRs(t *testing.T, path string, codec api.CodecID) []*IDR {
	t.Helper()

	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	session, err := demux.New(demux.Options{
		Input: "golden", Tracks: []demux.TrackBinding{{ID: "v", Kind: demux.KindVideo}},
	})
	if err != nil {
		t.Fatal(err)
	}
	var units []api.MediaUnit
	for offset := 0; offset+demux.PacketSize <= len(body); offset += demux.PacketSize {
		if err := session.Feed(body[offset:offset+demux.PacketSize], time.Unix(0, 0), &units); err != nil {
			t.Fatalf("demuxing %s at byte %d: %v", path, offset, err)
		}
	}
	if err := session.Flush(&units); err != nil {
		t.Fatal(err)
	}

	var sets *api.ParamSets
	var idrs []*IDR
	for _, unit := range units {
		if unit.ParamSets != nil {
			sets = unit.ParamSets
		}
		if !unit.RandomAccess || sets == nil {
			continue
		}
		if sets.Codec != codec {
			t.Fatalf("%s's video is %s, want %s", path, sets.Codec, codec)
		}
		idrs = append(idrs, &IDR{Codec: sets.Codec, Records: sets.Records, Payload: unit.Payload})
	}
	if len(idrs) == 0 {
		t.Fatalf("%s demuxed into %d units and no IDR", path, len(units))
	}
	return idrs
}

func digest(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}
