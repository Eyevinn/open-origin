package dash

import (
	"fmt"
	"time"

	"github.com/Eyevinn/dash-mpd/mpd"

	"github.com/Eyevinn/open-origin/internal/iframe"
	"github.com/Eyevinn/open-origin/internal/paramsets"
	"github.com/Eyevinn/open-origin/internal/preview"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// A thumbnail track (ADR-0010, epic #477) is rendered as DASH-IF's tiled
// thumbnails: an image AdaptationSet whose one Representation is a sheet of
// preview.SheetTiles tiles side by side, one tile every k grid positions
// (timing.ThumbnailCadence), so one sheet stands for 3k positions. Sheet s
// covers positions s·3k to s·3k+3k−1 of the absolute grid, its last tile is
// position s·3k+2k, and that last tile is both its store key and, for the newest
// complete sheet, the track's watermark (#481, O7). The origin serves it as
// ../{configID}/{track}/{s}.jpg.
//
// Everything is derived from api.ManifestInput (ARC-3, HA-4): the tile size from
// the parent's sequence parameter set, which the thumbnail InitRef carries, and
// the sheet's length from the grid.
//
// Where a sheet sits is not this package's choice. dash.js 4.7.4 picks a tile by
// the presentation time modulo the sheet's duration on the absolute timeline
// (ThumbnailController.provide), so a sheet has to begin at a multiple of 3k·d,
// which is where the store puts it. A flat @duration template resolves sheet i to
// Period@start + i·3k·d, which lands there only in a Period that starts on a sheet
// boundary — every channel's first Configuration, whose Period starts at the grid
// origin. A Period handed over anywhere else is addressed by an S run of whole
// sheets instead, which may begin before the Period does, and so is
// timeline.mpd's in every Period, because that document lists only what exists.
//
// The run is under $Number$ rather than $Time$: the origin has no time-addressed
// route for sheets, and dash.js numbers an S run from @startNumber by index, which
// is right as long as the run is one unbroken S. It is never broken: a missing
// sheet is one 404 thumbnail, while a break would renumber every sheet after it
// for that client; a missing span the track records, which only a resume states,
// is spent by starting the run above it (timing.HeldFrom). And an image set with nothing to list is left out rather than
// rendered empty, so it never holds a Period back from timeline.mpd (#316).

// thumbnailTileScheme is DASH-IF IOP's descriptor for a tiled thumbnail
// Representation, and the one dash.js recognises an image track by.
const thumbnailTileScheme = "http://dashif.org/thumbnail_tile"

// sheetAddressing is how one document addresses a thumbnail track's sheets in a
// Period, or nil when it has none to address there.
type sheetAddressing func(span periodSpan, track api.TrackID) *mpd.SegmentTemplateType

// renderThumbnailSet renders a Period's image AdaptationSet, or nil when it has
// no thumbnail track with a sheet to address. A Configuration declares at most
// one thumbnail track (channel's thumbnailInit); the least TrackID stands for an
// input naming more, so the bytes stay one function of it (HA-4).
func renderThumbnailSet(
	in api.ManifestInput, span periodSpan, address sheetAddressing,
) (*mpd.AdaptationSetType, error) {
	if !in.Window.To.IsZero() {
		// A programme's document carries no thumbnails (epic #1500's Skipped),
		// as its HLS ladder names no image stream (#1501).
		return nil, nil
	}
	var ref *api.InitRef
	for _, candidate := range span.Inits {
		if _, kind := iframe.ParentOf(candidate.Track); kind == iframe.KindThumbnail && (ref == nil || candidate.Track < ref.Track) {
			ref = &candidate
		}
	}
	if ref == nil {
		return nil, nil
	}
	template := address(span, ref.Track)
	if template == nil {
		return nil, nil
	}
	width, height, err := paramsets.VideoDimensions(ref.ParamSets)
	if err != nil {
		return nil, fmt.Errorf("dash: describing track %s: %w", ref.Track, err)
	}
	sarWidth, sarHeight, err := paramsets.SampleAspectRatio(ref.ParamSets)
	if err != nil {
		return nil, fmt.Errorf("dash: describing track %s: %w", ref.Track, err)
	}
	tileWidth, tileHeight := preview.TileSize(width, height, sarWidth, sarHeight)
	sheetWidth := preview.SheetTiles * tileWidth

	peak := 0
	if span.Current {
		peak = in.MeasuredPeak[ref.Track]
	}
	representation := mpd.NewRepresentationWithID(string(ref.Track), "", "image/jpeg",
		timing.ImageBandwidth(peak, span.Grid, timing.SheetSpan(span.Grid), sheetWidth, tileHeight))
	representation.Width = uint32(sheetWidth)
	representation.Height = uint32(tileHeight)
	representation.EssentialProperties = []*mpd.DescriptorType{
		mpd.NewDescriptor(thumbnailTileScheme, fmt.Sprintf("%dx1", preview.SheetTiles), ""),
	}
	representation.SegmentTemplate = template
	return &mpd.AdaptationSetType{ContentType: "image", Representations: []*mpd.RepresentationType{representation}}, nil
}

// sheetTemplate is the template both addressings share: the sheet's URL, the
// grid's timescale, and the Period's start restated in it, so a sheet's
// presentation time is its absolute grid time as a segment's is.
func sheetTemplate(span periodSpan, track api.TrackID) *mpd.SegmentTemplateType {
	template := mpd.NewSegmentTemplate()
	template.Media = fmt.Sprintf("../%d/%s/$Number$.jpg", span.ConfigID, track)
	template.Timescale = mpd.Ptr(uint32(span.Grid.Timescale))
	if span.start > 0 {
		template.PresentationTimeOffset = mpd.Ptr(uint64(span.start) * uint64(span.Grid.SegmentDuration))
	}
	return template
}

// numberedSheets is manifest.mpd's addressing: a flat @duration of one sheet
// where the Period starts on a sheet boundary, and the listed run elsewhere,
// and also while the window holds a span the track has no sheets in: a flat
// template addresses the whole time-shift buffer, and a resume's media reaches
// further back than its sheets (#481, review-995 B2).
func numberedSheets(in api.ManifestInput, now time.Time) sheetAddressing {
	return func(span periodSpan, track api.TrackID) *mpd.SegmentTemplateType {
		sheet := timing.SheetSpan(span.Grid)
		run := timelineWindow(in, span, now)
		if span.start%sheet != 0 || timing.HeldFrom(in, span.ConfigSpan, track, run) > run.First {
			return listedSheets(in, span, track, run)
		}
		template := sheetTemplate(span, track)
		template.StartNumber = mpd.Ptr(uint32(span.start / sheet))
		template.Duration = mpd.Ptr(uint32(sheet * span.Grid.SegmentDuration))
		return template
	}
}

// listedSheets is the S run of the sheets complete in window, or nil when there
// are none. The window is narrowed by the track's own evidence exactly as
// segmentTimelineTemplate narrows a segment run, and a sheet is listed when its
// last tile's position is inside it, so the newest sheet listed is never past
// the watermark (O7).
func listedSheets(in api.ManifestInput, span periodSpan, track api.TrackID, window timing.SegmentRun) *mpd.SegmentTemplateType {
	if span.floored || span.Current {
		window.First = timing.RetainedFrom(in, span.ConfigSpan, track, window)
	}
	if span.Current {
		window.Last = timing.PackagedThrough(in, track, window, nil)
	}
	window.First = timing.HeldFrom(in, span.ConfigSpan, track, window)

	first, last, ok := timing.SheetsIn(span.Grid, window)
	if !ok {
		return nil
	}

	duration := uint64(timing.SheetSpan(span.Grid)) * uint64(span.Grid.SegmentDuration)
	t := uint64(first) * duration
	template := sheetTemplate(span, track)
	template.StartNumber = mpd.Ptr(uint32(first))
	template.SegmentTimeline = &mpd.SegmentTimelineType{S: []*mpd.S{{T: &t, D: duration, R: int(last - first)}}}
	return template
}
