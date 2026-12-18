package hls

import (
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/dash-mpd/mpd"

	"github.com/Eyevinn/open-origin/internal/dash"
	"github.com/Eyevinn/open-origin/internal/testgolden"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// The thumbnail tests (#484). The ladder's grid is 2 s, so k is 5 and a sheet is
// 15 positions, 30 s; firstSegment is sheet epochSheet's first position, and
// sheet s's last tile is position s·15+10.
//
// internal/preview/image_test.go (same basename) tests the sheet's pixels: the
// tile size and the JPEG a sheet is encoded as. This file tests how the sheets
// are listed.

const thumbsTrack api.TrackID = "v1080-thumbs"

var epochSheet = firstSegment / 15

// TestTheImagePlaylistsAreAGolden pins both documents for the ladder with a
// thumbnail track beside its 1080p rendition: one EXT-X-IMAGE-STREAM-INF naming
// 320x180 tiles, and an image playlist of the two sheets whose last tile the
// window holds, each a 3x1 grid of 10 s tiles (criterion 1).
func TestTheImagePlaylistsAreAGolden(t *testing.T) {
	at := renderEpoch.Add(2 * time.Minute)

	multivariant := mustRender(t, withThumbnails(at))
	testgolden.Assert(t, "index.m3u8", []byte(multivariant))
	if got := strings.Count(multivariant, "#EXT-X-IMAGE-STREAM-INF:"); got != 1 {
		t.Errorf("the ladder carries %d EXT-X-IMAGE-STREAM-INF, want 1:\n%s", got, multivariant)
	}
	if want := `#EXT-X-IMAGE-STREAM-INF:BANDWIDTH=200000,RESOLUTION=320x180,CODECS="jpeg",URI="v1080-thumbs.m3u8"`; !strings.Contains(multivariant, want+"\n") {
		t.Errorf("the ladder does not carry\n  %s\nin\n%s", want, multivariant)
	}

	image := mustRender(t, thumbnailsOnly(withThumbnails(at)))
	testgolden.Assert(t, "v1080-thumbs.m3u8", []byte(image))
	for _, want := range []string{
		"#EXT-X-IMAGES-ONLY\n",
		"#EXT-X-TARGETDURATION:30\n",
		fmt.Sprintf("#EXT-X-MEDIA-SEQUENCE:%d\n", epochSheet+2),
		"#EXT-X-TILES:RESOLUTION=320x180,LAYOUT=3x1,DURATION=10.000\n#EXTINF:30.000,\n",
	} {
		if !strings.Contains(image, want) {
			t.Errorf("the image playlist does not carry %q:\n%s", want, image)
		}
	}
	if strings.Contains(image, "EXT-X-MAP") || strings.Contains(image, ".m4s") {
		t.Errorf("the image playlist names a CMAF init or segment:\n%s", image)
	}
}

// paramSetsPAL169 is libx264's parameter sets for one 720x576 frame at 16:11
// samples (ffmpeg -vf setsar=16/11), the PAL 16:9 shape: aspect_ratio_idc 4.
var paramSetsPAL169 = api.ParamSets{Codec: api.CodecAVC, Records: [][]byte{{
	0x67, 0x64, 0x00, 0x1e, 0xac, 0xd9, 0x40, 0xb4, 0x12, 0x6c, 0x10, 0x40, 0x00, 0x00, 0x03, 0x00,
	0x40, 0x00, 0x00, 0x0c, 0x83, 0xc5, 0x8b, 0x65, 0x80,
}, {0x68, 0xeb, 0xe3, 0xcb, 0x22, 0xc0}}}

// TestAnAnamorphicTileIsOneSizeInBothManifests is #1160 at the renderers: a
// thumbnail track whose parent is PAL 16:9 advertises a 320x176 tile, the
// display aspect and not the 320x256 its pixel grid would give, in the
// multivariant playlist's RESOLUTION, in the image playlist's EXT-X-TILES, and
// in DASH's @width (three tiles) and @height — the TileSize the stage composes
// its sheets at.
func TestAnAnamorphicTileIsOneSizeInBothManifests(t *testing.T) {
	in := withThumbnails(renderEpoch.Add(2 * time.Minute))
	in.Inits[thumbsTrack] = api.InitRef{Track: thumbsTrack, Version: 1, ParamSets: paramSetsPAL169}

	if multivariant, want := mustRender(t, in), "RESOLUTION=320x176,"; !strings.Contains(multivariant, want) {
		t.Errorf("the image stream does not state %q:\n%s", want, multivariant)
	}
	if image, want := mustRender(t, thumbnailsOnly(in)), "#EXT-X-TILES:RESOLUTION=320x176,"; !strings.Contains(image, want) {
		t.Errorf("the image playlist does not state %q:\n%s", want, image)
	}
	in.Protocol = api.ProtocolDASH
	representation := sheetRepresentation(t, in, "cfg-7")
	if representation == nil {
		t.Fatal("DASH lists no image Representation")
	}
	if representation.Width != 960 || representation.Height != 176 {
		t.Errorf("DASH's image Representation is %dx%d, want a 960x176 sheet",
			representation.Width, representation.Height)
	}
}

// TestTheImageStreamStatesTheDASHRate: BANDWIDTH is timing.ImageBandwidth, the
// call internal/dash makes for @bandwidth, so one track has one rate in both.
func TestTheImageStreamStatesTheDASHRate(t *testing.T) {
	in := withThumbnails(renderEpoch.Add(2 * time.Minute))
	in.MeasuredPeak = map[api.TrackID]int{thumbsTrack: 120_000}

	stated := attribute(t, mustRender(t, in), "#EXT-X-IMAGE-STREAM-INF:BANDWIDTH=")
	in.Protocol = api.ProtocolDASH
	representation := sheetRepresentation(t, in, "cfg-7")
	if representation == nil || int(representation.Bandwidth) != stated {
		t.Fatalf("BANDWIDTH=%d, DASH's image Representation = %+v", stated, representation)
	}
	if stated != 8000 {
		t.Errorf("BANDWIDTH=%d, want the measured peak over the sheet's 15 positions, 8000", stated)
	}
}

// TestAnImageSegmentIsDASHsSheet (criterion 3). For every watermark from before
// the first complete sheet to past the live edge, the image playlist lists
// exactly the URLs timeline.mpd's image set addresses, its segment N is sheet N,
// and the newest one is never past the watermark (O7).
func TestAnImageSegmentIsDASHsSheet(t *testing.T) {
	for offset := int64(20); offset <= 60; offset++ {
		in := withThumbnails(renderEpoch.Add(2 * time.Minute))
		in.PackagedThrough = map[api.TrackID]int64{thumbsTrack: firstSegment + offset}

		hls, err := listedSheets(thumbnailsOnly(in))
		in.Protocol = dash.ProtocolTimeline
		dashed := dashSheets(t, in)
		if len(dashed) == 0 {
			if !errors.Is(err, api.ErrNothingListed) {
				t.Errorf("watermark +%d: DASH addresses no sheet and the image playlist answers %v, %v", offset, hls, err)
			}
			continue
		}
		if err != nil {
			t.Fatalf("watermark +%d: %v", offset, err)
		}
		if fmt.Sprint(hls) != fmt.Sprint(dashed) {
			t.Errorf("watermark +%d: HLS lists %v, DASH addresses %v", offset, hls, dashed)
		}
		for number, uri := range hls {
			if !strings.HasSuffix(uri, fmt.Sprintf("/%d.jpg", number)) {
				t.Errorf("watermark +%d: segment %d is %s", offset, number, uri)
			}
			if key := number*15 + 10; key > firstSegment+offset {
				t.Errorf("watermark +%d: sheet %d is listed and its last tile is +%d", offset, number-epochSheet,
					key-firstSegment)
			}
		}
	}
}

// TestAnImagePlaylistCrossesAHandoverAsDASHDoes. A Configuration handed over 5
// positions into a sheet: the image playlist lists the first Configuration's
// sheets and then the second's, one contiguous media sequence whose URLs are the
// ones each DASH Period addresses, with the boundary stated as a discontinuity on
// the first sheet of the second Configuration.
func TestAnImagePlaylistCrossesAHandoverAsDASHDoes(t *testing.T) {
	in := thumbnailsHandedOver(renderEpoch.Add(2*time.Minute), 40*time.Second)

	image := mustRender(t, thumbnailsOnly(in))
	hls, err := listedSheets(thumbnailsOnly(in))
	if err != nil {
		t.Fatal(err)
	}
	in.Protocol = dash.ProtocolTimeline
	dashed := dashSheets(t, in)
	if fmt.Sprint(hls) != fmt.Sprint(dashed) {
		t.Errorf("HLS lists %v, DASH addresses %v", hls, dashed)
	}
	// The handover is position +20: sheet 0's last tile, +10, is the first
	// Configuration's, and sheet 1's, +25, the second's.
	if !strings.HasPrefix(hls[epochSheet], "../1/") || !strings.HasPrefix(hls[epochSheet+1], "../2/") {
		t.Fatalf("the sheets are not split at the handover: %v", hls)
	}
	boundary := "#EXT-X-DISCONTINUITY\n#EXT-X-TILES:RESOLUTION=320x180,LAYOUT=3x1,DURATION=10.000\n#EXTINF:30.000,\n" +
		hls[epochSheet+1] + "\n"
	if !strings.Contains(image, boundary) || strings.Count(image, "#EXT-X-DISCONTINUITY\n") != 1 {
		t.Errorf("the boundary is not one discontinuity on sheet %d:\n%s", epochSheet+1, image)
	}
}

// TestTwoBreaksInOneSheetAreTwoImageDiscontinuities (#994). Re-anchors at +20
// and +23 both fall inside sheet 1 (positions 15 to 29, last tile +25). The
// sheet is listed once, under its own number, with two EXT-X-DISCONTINUITY tags,
// so for every view from before it is listed to after it has left the window,
// each listed sheet's Discontinuity Sequence Number is the one the video
// playlist gives the segment of the sheet's last tile (RFC 8216bis 6.2.4), and
// once the sheet has left, both playlists state EXT-X-DISCONTINUITY-SEQUENCE 2.
func TestTwoBreaksInOneSheetAreTwoImageDiscontinuities(t *testing.T) {
	sheet := epochSheet + 1
	held, past := 0, 0
	for at := 50 * time.Second; at <= 3*time.Minute; at += 2 * time.Second {
		in := withThumbnails(renderEpoch.Add(at))
		for i, anchor := range []time.Duration{40 * time.Second, 46 * time.Second} {
			reanchorAt := renderEpoch.Add(anchor)
			in.Events = append(in.Events, api.IntervalOpened{ConfigID: 7, IntervalID: api.IntervalID(i + 2),
				Anchor: api.TimingAnchor{At: reanchorAt}, Opened: reanchorAt})
		}
		body, _, err := api.RenderManifest(thumbnailsOnly(in))
		if errors.Is(err, api.ErrNothingListed) {
			continue
		}
		if err != nil {
			t.Fatalf("+%v: %v", at, err)
		}
		image := string(body)
		in.Protocol = ProtocolMedia
		in.Inits = map[api.TrackID]api.InitRef{"v1080": in.Inits["v1080"]}
		video := mustRender(t, in)

		videoNumbers, imageNumbers := discontinuityNumbers(video), discontinuityNumbers(image)
		for s, number := range imageNumbers {
			want, listed := videoNumbers[s*15+10]
			if !listed {
				continue
			}
			if s == sheet {
				held++
			}
			if number != want {
				t.Errorf("+%v: sheet %d's discontinuity sequence number is %d, the video segment of its last tile's %d:\n%s\n%s",
					at, s-epochSheet, number, want, image, video)
			}
		}
		if first := slices.Min(slices.Collect(maps.Keys(imageNumbers))); first > sheet {
			past++
			if got, want := discontinuitySequenceOf(image), discontinuitySequenceOf(video); got != 2 || want != 2 {
				t.Errorf("+%v: EXT-X-DISCONTINUITY-SEQUENCE is %d in the image playlist and %d in video, want 2:\n%s\n%s",
					at, got, want, image, video)
			}
		}
	}
	if held == 0 || past == 0 {
		t.Fatalf("vacuous: sheet 1 compared in %d views, %d views past it", held, past)
	}
}

// TestAnImagePlaylistWithNoCompleteSheetIsNotYetListed: the ladder names the
// image stream from the start, and its playlist answers api.ErrNothingListed,
// as any media playlist with nothing to list does (#338), until a sheet is
// complete.
func TestAnImagePlaylistWithNoCompleteSheetIsNotYetListed(t *testing.T) {
	in := withThumbnails(renderEpoch.Add(20 * time.Second))
	if body := mustRender(t, in); !strings.Contains(body, "#EXT-X-IMAGE-STREAM-INF:") {
		t.Errorf("the ladder does not name the image stream:\n%s", body)
	}
	if _, _, err := api.RenderManifest(thumbnailsOnly(in)); !errors.Is(err, api.ErrNothingListed) {
		t.Errorf("the image playlist before its first sheet = %v, want %v", err, api.ErrNothingListed)
	}
}

// TestAnImagePlaylistSpansThreeTargetDurationsAtEveryPhase is RFC 8216 §6.2.2
// held on the image playlist (#1162), as
// TestAMediaPlaylistSpansThreeTargetDurationsAtEveryPhase holds it on a media
// playlist: at timing.MinimumThumbnailWindow, at every phase across a whole
// sheet and with the image track's watermark at the position that just ended
// and up to timing.DeadlineGraceSegments behind it, the playlist lists at least
// three target durations. One segment less lists fewer at some phase, so the
// bound is the least that holds and no further sheet of trail is owed. The
// image playlist lists the whole window (#1018), so the window is the run.
func TestAnImagePlaylistSpansThreeTargetDurationsAtEveryPhase(t *testing.T) {
	for _, each := range []struct {
		name string
		grid api.GridConfig
	}{
		{"d 2s", gridOf(480000, pal)},
		{"d 3.2s", gridOf(768000, pal)},
	} {
		t.Run(each.name, func(t *testing.T) {
			d := timing.SegmentDuration(each.grid)
			window := timing.MinimumThumbnailWindow(d)
			if least, target, body := shortestImagePlaylist(t, each.grid, window); least < 3*target {
				t.Fatalf("window %s: an image playlist lists %s, less than three target durations (3 × %s):\n%s",
					window, least, target, body)
			}
			if least, target, _ := shortestImagePlaylist(t, each.grid, window-d); least >= 3*target {
				t.Errorf("window %s, one segment below the minimum, lists at least %s at every phase "+
					"against 3 × %s: the minimum is not the least window that holds", window-d, least, target)
			}
		})
	}
}

// shortestImagePlaylist sweeps the image playlist of a window on grid over a
// whole sheet's phases, a quarter segment apart, and every watermark lag the
// backstop allows, and returns the least it lists, its target duration, and
// that playlist.
func shortestImagePlaylist(t *testing.T, grid api.GridConfig, window time.Duration) (time.Duration, time.Duration, string) {
	t.Helper()
	d := timing.SegmentDuration(grid)
	sheet := time.Duration(timing.SheetSpan(grid)) * d
	least, target, worst := time.Duration(math.MaxInt64), time.Duration(0), ""
	for lag := range timing.DeadlineGraceSegments + 1 {
		for phase := time.Duration(0); phase < sheet; phase += d / 4 {
			// Well past the Configuration's opening, so the window and not the
			// handover is what bounds the list.
			at := renderEpoch.Add(window + 2*sheet + phase)
			in := thumbnailsOnly(onGrid(withThumbnails(at), grid))
			in.Window = api.Window{From: at.Add(-window)}
			through := timing.SegmentAt(grid, at) - 1 - lag
			in.PackagedThrough = map[api.TrackID]int64{"v1080": through, thumbsTrack: through}
			body := mustRender(t, in)
			target = time.Duration(attribute(t, body, "#EXT-X-TARGETDURATION:")) * time.Second
			var listed time.Duration
			for _, line := range strings.Split(body, "\n") {
				if value, ok := strings.CutPrefix(line, "#EXTINF:"); ok {
					seconds, err := strconv.ParseFloat(strings.TrimSuffix(value, ","), 64)
					if err != nil {
						t.Fatalf("EXTINF %q: %v", line, err)
					}
					listed += time.Duration(math.Round(seconds*1000)) * time.Millisecond
				}
			}
			if listed < least {
				least, worst = listed, body
			}
		}
	}
	return least, target, worst
}

// --- fixtures -------------------------------------------------------------

// withThumbnails is the ladder with the thumbnail track #481 derives from its
// 1080p rendition, which carries its parent's parameter sets.
func withThumbnails(at time.Time) api.ManifestInput {
	in := ladder(at)
	in.Inits[thumbsTrack] = api.InitRef{Track: thumbsTrack, Version: 1, ParamSets: paramSets1080}
	return in
}

// thumbnailsOnly is in narrowed to the thumbnail track's media playlist.
func thumbnailsOnly(in api.ManifestInput) api.ManifestInput {
	in.Protocol = ProtocolMedia
	in.Inits = map[api.TrackID]api.InitRef{thumbsTrack: in.Inits[thumbsTrack]}
	return in
}

// thumbnailsHandedOver is withThumbnails reconfigured at handover, with the
// window reaching back to renderEpoch so both Configurations are listed.
func thumbnailsHandedOver(at time.Time, handover time.Duration) api.ManifestInput {
	in := withThumbnails(at)
	inits := []api.InitRef{in.Inits["v1080"], in.Inits["a-main"], in.Inits[thumbsTrack]}
	in.Inits = map[api.TrackID]api.InitRef{"v1080": inits[0], "a-main": inits[1], thumbsTrack: inits[2]}
	tracks := []api.TrackID{"a-main", "v1080"}
	second := renderEpoch.Add(handover)
	in.Window = api.Window{From: renderEpoch}
	in.Events = []api.TimelineEvent{
		api.ConfigurationOpened{ConfigID: 1, Grid: in.Grid, Tracks: tracks, Inits: inits, Opened: renderEpoch},
		api.IntervalOpened{ConfigID: 1, IntervalID: 1, Anchor: api.TimingAnchor{At: renderEpoch}, Opened: renderEpoch},
		api.IntervalClosed{ConfigID: 1, IntervalID: 1, Reason: api.IntervalReconfigured, Closed: second},
		api.ConfigurationOpened{ConfigID: 2, Grid: in.Grid, Tracks: tracks, Inits: inits, Opened: second},
		api.IntervalOpened{ConfigID: 2, IntervalID: 1, Anchor: api.TimingAnchor{At: second}, Opened: second},
	}
	return in
}

// listedSheets is the image playlist's URIs by media sequence number.
func listedSheets(in api.ManifestInput) (map[int64]string, error) {
	body, _, err := api.RenderManifest(in)
	if err != nil {
		return nil, err
	}
	out := map[int64]string{}
	number := int64(-1)
	for _, line := range strings.Split(string(body), "\n") {
		if rest, found := strings.CutPrefix(line, "#EXT-X-MEDIA-SEQUENCE:"); found {
			_, _ = fmt.Sscan(rest, &number)
		}
		if line != "" && !strings.HasPrefix(line, "#") {
			out[number] = line
			number++
		}
	}
	return out, nil
}

// discontinuityNumbers is each listed segment's Discontinuity Sequence Number
// by media sequence number: EXT-X-DISCONTINUITY-SEQUENCE plus the
// EXT-X-DISCONTINUITY tags before its URI (RFC 8216bis 6.2.1).
func discontinuityNumbers(playlist string) map[int64]int {
	out := map[int64]int{}
	number, sequence := int64(0), discontinuitySequenceOf(playlist)
	for _, line := range strings.Split(playlist, "\n") {
		if rest, found := strings.CutPrefix(line, "#EXT-X-MEDIA-SEQUENCE:"); found {
			_, _ = fmt.Sscan(rest, &number)
		}
		if line == "#EXT-X-DISCONTINUITY" {
			sequence++
		}
		if line != "" && !strings.HasPrefix(line, "#") {
			out[number] = sequence
			number++
		}
	}
	return out
}

// dashSheets is every sheet URL the MPD's image sets address, by sheet number,
// resolved from each listed run's $Number$ template.
func dashSheets(t *testing.T, in api.ManifestInput) map[int64]string {
	t.Helper()
	out := map[int64]string{}
	for _, period := range mustParseMPD(t, in).Periods {
		for _, set := range period.AdaptationSets {
			if set.ContentType != "image" {
				continue
			}
			template := set.Representations[0].SegmentTemplate
			first := int64(*template.StartNumber)
			for number := first; number <= first+int64(template.SegmentTimeline.S[0].R); number++ {
				out[number] = strings.ReplaceAll(template.Media, "$Number$", fmt.Sprint(number))
			}
		}
	}
	return out
}

// sheetRepresentation is the image Representation in the MPD's Period id.
func sheetRepresentation(t *testing.T, in api.ManifestInput, id string) *mpd.RepresentationType {
	t.Helper()
	for _, period := range mustParseMPD(t, in).Periods {
		for _, set := range period.AdaptationSets {
			if period.Id == id && set.ContentType == "image" {
				return set.Representations[0]
			}
		}
	}
	return nil
}

func mustParseMPD(t *testing.T, in api.ManifestInput) *mpd.MPD {
	t.Helper()
	body, _, err := api.RenderManifest(in)
	if err != nil {
		t.Fatalf("rendering %s: %v", in.Protocol, err)
	}
	document, err := mpd.ReadFromString(string(body))
	if err != nil {
		t.Fatalf("parsing the MPD: %v", err)
	}
	return document
}
