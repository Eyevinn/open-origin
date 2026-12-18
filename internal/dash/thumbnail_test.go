package dash

import (
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/dash-mpd/mpd"

	"github.com/Eyevinn/open-origin/internal/testgolden"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// The thumbnail tests (#483). The fixtures' grid is 2 s, so k is 5 and a sheet
// is 15 positions, 30 s, 7200000 ticks of 240000; renderEpoch is grid position
// 893352600, sheet 59556840's first.
//
// internal/channel/thumbnail_test.go (same basename) is the stage that writes
// the sheets these documents address.

const (
	thumbsTrack   api.TrackID = "v1080-thumbs"
	sheetTicks                = 15 * 480000
	epochSheet                = 59556840
	epochPosition             = 893352600
)

// TestTheThumbnailSetIsAGolden pins both documents for a 1080p channel with a
// thumbnail track: an image AdaptationSet after the media ones, its one
// Representation a 960x180 sheet of 3x1 tiles, addressed by a flat @duration of
// one sheet in manifest.mpd and by an S run of the complete sheets in
// timeline.mpd.
func TestTheThumbnailSetIsAGolden(t *testing.T) {
	in := withThumbnails(renderEpoch.Add(2 * time.Minute))

	number, _, err := renderNumber(in)
	if err != nil {
		t.Fatalf("renderNumber: %v", err)
	}
	testgolden.Assert(t, "manifest.mpd", number)

	timeline, _, err := renderTimeline(in)
	if err != nil {
		t.Fatalf("renderTimeline: %v", err)
	}
	testgolden.Assert(t, "timeline.mpd", timeline)
}

// TestTheNewestSheetListedIsNeverPastTheWatermark. The thumbnail track's
// watermark is the last tile's position of its newest complete sheet (O7), so a
// sheet is listed exactly when its last tile, s·15+10, is at or under it. The
// window lists offsets 30 to 59 from renderEpoch: sheets 2 and 3.
func TestTheNewestSheetListedIsNeverPastTheWatermark(t *testing.T) {
	for offset := int64(20); offset <= 60; offset++ {
		in := withThumbnails(renderEpoch.Add(2 * time.Minute))
		in.PackagedThrough = map[api.TrackID]int64{thumbsTrack: epochPosition + offset}

		template := sheetTemplates(t, mustRenderTimeline(t, in))["cfg-7"]
		newest := (offset - 10) / 15 // the newest sheet whose last tile is at or under it
		if newest > 3 {
			newest = 3 // and whose last tile the clock has reached
		}
		if newest < 2 {
			if template != nil {
				t.Errorf("watermark +%d: no sheet in the window is complete, and the image set addresses one", offset)
			}
			continue
		}
		if template == nil {
			t.Fatalf("watermark +%d: sheet %d is complete and the image set is missing", offset, newest)
		}
		first, last := listedRange(template)
		if first != epochSheet+2 || last != epochSheet+newest {
			t.Errorf("watermark +%d: sheets %d..%d listed, want %d..%d",
				offset, first-epochSheet, last-epochSheet, 2, newest)
		}
		if key := last*15 + 10; key > epochPosition+offset {
			t.Errorf("watermark +%d: sheet %d is listed and its last tile is +%d", offset, last-epochSheet, key-epochPosition)
		}
	}
}

// TestASheetBeginsOnTheAbsoluteGridWhereAPeriodDoesNot. A Configuration handed
// over 10 positions into a sheet starts its Period there, and a flat @duration
// would put its sheets 20 s off the tiles they hold. Both documents list that
// Period's sheets at their own grid times instead, the first one beginning
// before the Period does, while the first Configuration's Period, which starts
// at the origin, keeps the flat template.
func TestASheetBeginsOnTheAbsoluteGridWhereAPeriodDoesNot(t *testing.T) {
	in := thumbnailsHandedOver(renderEpoch.Add(2*time.Minute), 20*time.Second)
	if got := timing.SegmentAt(in.Grid, renderEpoch.Add(20*time.Second)) % 15; got == 0 {
		t.Fatal("the handover is on a sheet boundary, which this test exists not to be")
	}

	// Goldened too, so the DASH-IF lane validates a $Number$ document carrying
	// both addressings.
	testgolden.Assert(t, "manifest.mpd", []byte(mustRender(t, in)))

	number := sheetTemplates(t, mustRender(t, in))
	if first := number["cfg-1"]; first == nil || first.Duration == nil ||
		*first.Duration != sheetTicks || *first.StartNumber != 0 {
		t.Errorf("the origin Period's sheets are not a flat @duration of one sheet from 0: %+v", first)
	}

	for document, body := range map[string]string{
		"manifest.mpd": mustRender(t, in),
		"timeline.mpd": mustRenderTimeline(t, in),
	} {
		template := sheetTemplates(t, body)["cfg-2"]
		if template == nil || template.SegmentTimeline == nil {
			t.Fatalf("%s: the handed-over Period's sheets are not an S run: %+v", document, template)
		}
		first, _ := listedRange(template)
		if first != epochSheet {
			t.Errorf("%s: the run starts at sheet %d, want the one the handover falls in (%d)", document, first, epochSheet)
		}
		start := *template.SegmentTimeline.S[0].T
		if start != uint64(epochSheet)*sheetTicks {
			t.Errorf("%s: sheet %d starts at %d, want its grid time %d", document, first, start, uint64(epochSheet)*sheetTicks)
		}
		if start >= *template.PresentationTimeOffset {
			t.Errorf("%s: the straddling sheet does not begin before its Period", document)
		}
	}
}

// TestASheetStatesItsMeasuredRateOverTheSheet: the writer weighs a sheet over
// d, and the Representation states it over the 30 s it stands for.
func TestASheetStatesItsMeasuredRateOverTheSheet(t *testing.T) {
	in := withThumbnails(renderEpoch.Add(2 * time.Minute))
	in.MeasuredPeak = map[api.TrackID]int{thumbsTrack: 120_000}

	for document, body := range map[string]string{
		"manifest.mpd": mustRender(t, in),
		"timeline.mpd": mustRenderTimeline(t, in),
	} {
		if block := representationBlock(t, body, string(thumbsTrack)); !strings.Contains(block, `bandwidth="8000"`) {
			t.Errorf("%s: the sheet does not state 120000/15 bit/s:\n%s", document, block)
		}
	}
}

// TestARetainedFloorTakesTheSheetsItHasLetGoOutOfTheRun. A sheet is stored
// under its last tile's position, so a floor one past sheet 2's last tile
// (+40) has let sheet 2 go, and the run starts at sheet 3 (review N1).
func TestARetainedFloorTakesTheSheetsItHasLetGoOutOfTheRun(t *testing.T) {
	in := withThumbnails(renderEpoch.Add(2 * time.Minute))
	in.RetainedFrom = map[api.TrackID]int64{thumbsTrack: epochPosition + 41}

	template := sheetTemplates(t, mustRenderTimeline(t, in))["cfg-7"]
	if template == nil {
		t.Fatal("sheet 3 is retained and the image set is missing")
	}
	if first, last := listedRange(template); first != epochSheet+3 || last != epochSheet+3 {
		t.Errorf("sheets %d..%d listed over a floor at +41, want 3..3", first-epochSheet, last-epochSheet)
	}
}

// TestAPeriodHandedOverOnASheetBoundaryNumbersItsSheetsFromItsStart. A
// handover at +15, a multiple of 3k, keeps manifest.mpd's flat template, whose
// first $Number$ is the Period's start over 3k: sheet epochSheet+1, not 0
// (review N2).
func TestAPeriodHandedOverOnASheetBoundaryNumbersItsSheetsFromItsStart(t *testing.T) {
	in := thumbnailsHandedOver(renderEpoch.Add(2*time.Minute), 30*time.Second)

	template := sheetTemplates(t, mustRender(t, in))["cfg-2"]
	if template == nil || template.Duration == nil || template.StartNumber == nil {
		t.Fatalf("a Period handed over on a sheet boundary has no flat template: %+v", template)
	}
	if got, want := *template.StartNumber, uint32(epochSheet+1); got != want {
		t.Errorf("@startNumber = %d, want the Period's start over 3k (%d)", got, want)
	}
	if got, want := *template.PresentationTimeOffset, uint64(epochPosition+15)*480000; got != want {
		t.Errorf("@presentationTimeOffset = %d, want the Period's start (%d)", got, want)
	}
}

// TestARetiredPeriodsSheetsStateTheNominalRate. The measured peak describes
// the Configuration in force, so the Period before it states the nominal
// figure, as bandwidthOf does for a media track (review N3).
func TestARetiredPeriodsSheetsStateTheNominalRate(t *testing.T) {
	in := thumbnailsHandedOver(renderEpoch.Add(2*time.Minute), 20*time.Second)
	in.MeasuredPeak = map[api.TrackID]int{thumbsTrack: 120_000}

	representations := sheetRepresentations(t, mustRender(t, in))
	for period, want := range map[string]uint32{"cfg-1": 200_000, "cfg-2": 8_000} {
		if representation := representations[period]; representation == nil || representation.Bandwidth != want {
			t.Errorf("%s: the sheet's @bandwidth is not %d: %+v", period, want, representation)
		}
	}
}

// --- fixtures -------------------------------------------------------------

// withThumbnails is a 1080p channel with the thumbnail track #481 derives from
// it, which carries its parent's parameter sets.
func withThumbnails(at time.Time) api.ManifestInput {
	in := input(at)
	in.Window = api.Window{From: at.Add(-time.Minute)}
	in.Inits = map[api.TrackID]api.InitRef{
		"v1080":     {Track: "v1080", Version: 1, ParamSets: paramSets1080, Bandwidth: 6_000_000},
		"a-main":    {Track: "a-main", Version: 1, ParamSets: audioParamSets, Bandwidth: 128_000},
		thumbsTrack: {Track: thumbsTrack, Version: 1, ParamSets: paramSets1080},
	}
	return in
}

// thumbnailsHandedOver is withThumbnails' channel reconfigured after handover,
// with the window reaching back to renderEpoch so both Periods are listed.
func thumbnailsHandedOver(at time.Time, handover time.Duration) api.ManifestInput {
	in := withThumbnails(at)
	inits := []api.InitRef{in.Inits["v1080"], in.Inits["a-main"], in.Inits[thumbsTrack]}
	tracks := []api.TrackID{"a-main", "v1080"}
	second := renderEpoch.Add(handover)
	in.Window = api.Window{From: renderEpoch}
	in.Events = []api.TimelineEvent{
		api.ConfigurationOpened{ConfigID: 1, Grid: in.Grid, Tracks: tracks, Inits: inits, Opened: renderEpoch},
		api.IntervalOpened{
			ConfigID: 1, IntervalID: 1, Anchor: api.TimingAnchor{At: renderEpoch}, Opened: renderEpoch,
		},
		api.IntervalClosed{ConfigID: 1, IntervalID: 1, Reason: api.IntervalReconfigured, Closed: second},
		api.ConfigurationOpened{ConfigID: 2, Grid: in.Grid, Tracks: tracks, Inits: inits, Opened: second},
		api.IntervalOpened{
			ConfigID: 2, IntervalID: 1, Anchor: api.TimingAnchor{At: second}, Opened: second,
		},
	}
	return in
}

// sheetRepresentations is each Period's image Representation, by Period id.
func sheetRepresentations(t *testing.T, body string) map[string]*mpd.RepresentationType {
	t.Helper()
	document, err := mpd.ReadFromString(body)
	if err != nil {
		t.Fatalf("parsing the MPD: %v", err)
	}
	out := map[string]*mpd.RepresentationType{}
	for _, period := range document.Periods {
		for _, set := range period.AdaptationSets {
			if set.ContentType == "image" {
				out[period.Id] = set.Representations[0]
			}
		}
	}
	return out
}

// sheetTemplates is each Period's image Representation's template, by Period id.
func sheetTemplates(t *testing.T, body string) map[string]*mpd.SegmentTemplateType {
	t.Helper()
	out := map[string]*mpd.SegmentTemplateType{}
	for id, representation := range sheetRepresentations(t, body) {
		out[id] = representation.SegmentTemplate
	}
	return out
}

// listedRange is the first and last sheet an S run of one S addresses.
func listedRange(template *mpd.SegmentTemplateType) (first, last int64) {
	first = int64(*template.StartNumber)
	return first, first + int64(template.SegmentTimeline.S[0].R)
}
