package channel

import (
	"context"
	"errors"
	"image"
	"log/slog"
	"time"

	"github.com/Eyevinn/open-origin/internal/iframe"
	"github.com/Eyevinn/open-origin/internal/monitor"
	"github.com/Eyevinn/open-origin/internal/output"
	"github.com/Eyevinn/open-origin/internal/paramsets"
	"github.com/Eyevinn/open-origin/internal/preview"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// The thumbnail stage is PKG-12's image track (ADR-0010, epic #477): on a
// channel that declares thumbnails: true, the first sample of every k-th grid
// position of the tile track (timing.ThumbnailCadence) is decoded to a tile,
// three tiles make a sheet (preview.SheetTiles), and each sheet is written once
// under its last tile's position (timing.SheetPosition), which is also what
// moves the image track's watermark (O7).
//
// The tile track is the one /preview.jpg is taken from (previewTrack, O8), and
// the decode is the node's one preview.Decoder, so a channel's tile and its
// preview take the same permit (MON-4). Everything after the tap runs on the stage's own
// goroutine: deliver hands it one message per position of the tile track,
// through a bounded queue it never waits on, so no media segment waits for a
// thumbnail. A tile the queue had no room for, or whose decode failed, is blank
// and counted by reason on open_origin_thumbnail_failures_total; a position that
// was never packaged is blank and counted by nothing, since nothing failed
// (decided on #481).
//
// Filler needs no path of its own: a filled position's slate units reach
// deliver like any other (AD-1), so its tile is that position's slate IDR,
// decoded once per tile. The default slate burns a clock into every segment's
// IDR, so one decode per Configuration would show a stale one (#481, V2). And
// the image track is never marked filler (ADR-0010, #481 V4): a sheet mixes
// live and slate tiles and cannot be regenerated on read, so the fill's mark
// (generation.derived) does not reach it.

// TileDecoder decodes one access unit to a picture under MON-4's boundary:
// *preview.Decoder's Image, and Admits, its budget's refusal of a picture size.
// It is an interface so that a test can hold the permit, as a decoder stuck on
// a hostile IDR would.
type TileDecoder interface {
	Image(ctx context.Context, channel api.ChannelID, idr *preview.IDR) (*image.NRGBA, error)
	Admits(width, height int) error
}

// sheetWriter is the half of output.Writer a sheet is written through.
type sheetWriter interface {
	BeginSegment(track api.TrackID, seg int64) (api.SegmentWriter, error)
}

// reasonQueue is the failure a full queue gives a tile, and reasonNoIDR the
// one a tile position gets when its first packaged unit is not a random access
// point, beside preview's own reasons. A position opens on an IDR on every
// healthy path: a live feed's GOP divides d (checkGOP, checkSegmentStart), and
// the slate opens each position it fills with one. So a tile position that
// does not is an anomaly, its head lost or its encoder misaligned, and not an
// absence like a position never packaged (#481, review-995 N5).
const (
	reasonQueue = "queue"
	reasonNoIDR = "no_idr"
)

// thumbnailFailureReasons is every reason the counter is exported under, each
// from zero on a channel that declares thumbnails (#481, V3).
var thumbnailFailureReasons = []string{
	string(preview.ReasonBudget), string(preview.ReasonPanic), string(preview.ReasonDecode),
	string(preview.ReasonUnsupported), reasonQueue, reasonNoIDR,
}

// thumbnailInit is the init of the image track a Configuration opening on
// observed declares, and its stage, not yet started; or a nil stage when it
// declares none. The init carries the tile track's parameter sets, from which
// both renderers read the tile size, and no bytes: a sheet is a JPEG, and the
// origin answers no init route for an image track (#482). It states no
// Bandwidth and no Language, for describeTracks' reasons for the I-frame track.
//
// A channel whose tile track is not one the decoder reads (AV1 has no
// in-process decoder, ADR-0014) opens with no image track and stays LIVE; that
// is said once per Configuration, here (#480, #481). So does one whose tile
// track's picture the decode budget refuses, since every tile would be blank
// and the sheet is sized by that picture alone (#1158).
func (s *Sink) thumbnailInit(observed observation) (output.Init, *thumbnails) {
	if s.options.Thumbnails == nil {
		return output.Init{}, nil
	}
	if s.options.Report != nil {
		for _, reason := range thumbnailFailureReasons {
			s.options.Report.ThumbnailFailed(reason, 0)
		}
	}
	// The tile track is one smallestVideo could measure, and VideoDimensions
	// measures AVC and HEVC alone: the codecs the decoder reads.
	tile := s.smallestVideo(observed.sets)
	sets := observed.sets[tile]
	width, height, err := paramsets.VideoDimensions(sets)
	var sarWidth, sarHeight int
	if err == nil {
		sarWidth, sarHeight, err = paramsets.SampleAspectRatio(sets)
	}
	if tile == "" || err != nil {
		if log := s.channelLog(); log != nil {
			log.Warn("thumbnails are declared, but no AVC or HEVC video track opened to take tiles from, " +
				"so this Configuration has no image track")
		}
		return output.Init{}, nil
	}
	if err := s.options.Thumbnails.Admits(width, height); err != nil {
		if log := s.channelLog(); log != nil {
			log.Warn("thumbnails are declared, but the decode budget refuses the tile track's picture, "+
				"so this Configuration has no image track", "track", tile, "width", width, "height", height,
				"error", err)
		}
		return output.Init{}, nil
	}
	tileWidth, tileHeight := preview.TileSize(width, height, sarWidth, sarHeight)
	t := newThumbnails(tile, observed.grid.Config(), tileWidth, tileHeight, s.options.Thumbnails,
		s.options.Report, s.channelLog())
	d := timing.SegmentDuration(t.grid)
	built, live, channel := s.options.Window, s.options.LiveWindow, s.options.Channel
	t.channel = channel
	t.window = func() int64 {
		window := built
		if live != nil {
			// A channel the snapshot no longer holds reads 0: it is being
			// removed, lists nothing, and keeps the window it was built with.
			if w := live(channel); w > 0 {
				window = w
			}
		}
		return int64((window + d - 1) / d)
	}
	return output.Init{Ref: api.InitRef{Track: t.track, Version: firstInitVersion, ParamSets: sets}}, t
}

// newThumbnails is the stage for tile's image track, not yet started; its tiles
// are width x height, the TileSize of the tile track's picture.
func newThumbnails(tile api.TrackID, grid api.GridConfig, width, height int, decoder TileDecoder,
	report monitor.Reporter, log *slog.Logger) *thumbnails {

	t := &thumbnails{
		track: tile + api.TrackID(iframe.KindThumbnail.Suffix()), tile: tile, grid: grid,
		decoder: decoder, report: report, log: log,
		// One sheet's positions: a decoder further behind than the sheet being
		// made is losing tiles anyway, and loses them now rather than holding
		// older pictures (O2 sets the sheet).
		queue: make(chan tileJob, timing.SheetSpan(grid)),
		last:  -1,
		done:  make(chan struct{}),
		width: width, height: height,
	}
	return t
}

// thumbnails is one Configuration's thumbnail stage.
type thumbnails struct {
	track, tile   api.TrackID
	grid          api.GridConfig
	width, height int

	// window is the live window in grid positions, below which no sheet is
	// written, or 0 for none declared. It is read per use, since window is a
	// live field the renderers read per request (#1142); nil declares none.
	window func() int64

	// channel is whose decode permit the tiles take (#1604).
	channel api.ChannelID
	decoder TileDecoder
	writer  sheetWriter
	report  monitor.Reporter
	log     *slog.Logger

	queue chan tileJob

	// last is the newest position deliver queued, -1 before the first (grid
	// positions are never negative), and is the sink goroutine's alone.
	last int64

	// next is the sheet being assembled, and tiles are its pictures so far,
	// nil for a blank one. Both are run's alone once start has set next.
	next  int64
	tiles [preview.SheetTiles]*image.NRGBA

	cancel context.CancelFunc
	done   chan struct{}
}

// tileJob is one position of the tile track, and its first sample when that
// is a tile to take.
type tileJob struct {
	position int64
	idr      *preview.IDR
}

// start runs the stage, writing through the Configuration's writer, once the
// generation it belongs to has opened. Its first sheet is the first whose last
// tile is at or past from (thumbnailStart): a renderer lists the track's sheets
// from there, so one in a restart's downtime, or one the tile track reaches
// late, is written blank rather than listed and 404 (#481, review-995 B2, B3).
func (t *thumbnails) start(ctx context.Context, writer sheetWriter, from int64) {
	if t == nil {
		return
	}
	ctx, t.cancel = context.WithCancel(ctx)
	t.writer = writer
	t.next = timing.SheetFrom(t.grid, from)
	go t.run(ctx)
}

// tap queues a delivered unit's position, once per position of the tile track,
// with its first sample when that position is a tile's. It never waits: a full
// queue costs that tile, counted, and so does a tile position whose first
// sample is not an IDR.
func (t *thumbnails) tap(placed timing.GridUnit, sets api.ParamSets, seenAt time.Time) {
	if t == nil || placed.Unit.TrackID != t.tile || placed.Segment <= t.last {
		return
	}
	t.last = placed.Segment
	job := tileJob{position: placed.Segment}
	switch {
	case placed.Segment%timing.ThumbnailCadence(t.grid) != 0:
	case !placed.Unit.RandomAccess:
		t.failed(reasonNoIDR)
	case len(sets.Records) > 0:
		// The payload is handed over with the unit and only ever read
		// (api.MediaUnit.Payload), so it is queued as it is. A unit with no
		// sets is unreachable: push observes before it delivers.
		job.idr = &preview.IDR{Codec: sets.Codec, Records: sets.Records, Payload: placed.Unit.Payload, At: seenAt}
	}
	select {
	case t.queue <- job:
	default:
		if job.idr != nil {
			t.failed(reasonQueue)
		}
	}
}

// close stops the stage and waits for it, so nothing is written through a
// writer being closed. A sheet whose last tile's position the tile track
// delivered is then written with the tiles already decoded and the rest
// blank: one encode and one store write, with no decode and no wait on the
// permit. A stop or a reconfigure therefore never leaves a key with media
// under it and no sheet, which the next resume would floor above, unlisting
// every sheet before it (review-995 B3). A sheet whose last tile was not
// delivered is not written: its tiles past the Configuration's end are not
// this Configuration's (ADR-0004).
func (t *thumbnails) close() {
	if t == nil {
		return
	}
	t.cancel()
	<-t.done
	// The stage's goroutine has returned and close runs where tap does, so
	// next, tiles and last are this goroutine's now.
	if t.last < 0 {
		return
	}
	t.raiseToWindow(t.last)
	for t.key(t.next) <= t.last {
		t.flush()
	}
}

// raiseToWindow moves the sheet being assembled up to the first one the live
// window still holds at position, dropping its tiles, when the window has
// passed it: no document lists a sheet below the window (review-995 N4).
func (t *thumbnails) raiseToWindow(position int64) {
	if t.window == nil {
		return
	}
	window := t.window()
	if floor := timing.SheetFrom(t.grid, position-window); window > 0 && floor > t.next {
		t.next, t.tiles = floor, [preview.SheetTiles]*image.NRGBA{}
	}
}

// run assembles sheets from the queued positions in order. A sheet is written
// once the tile track has delivered its last tile's position or any later one,
// so a position never packaged, or whose message the queue dropped, leaves a
// blank tile and holds nothing up (#481, V5). A select with a stop and a queued
// position both ready picks either, so a stopped stage handles nothing more:
// close owns the rest, and decodes none of it (#1074).
func (t *thumbnails) run(ctx context.Context) {
	defer close(t.done)
	for {
		select {
		case <-ctx.Done():
			return
		case job := <-t.queue:
			if ctx.Err() != nil {
				return
			}
			t.handle(ctx, job)
		}
	}
}

// handle is one queued position: it writes every sheet whose last tile is
// behind it, decodes its tile, and writes its sheet when it is that sheet's
// last tile. Nothing is written once ctx is done.
func (t *thumbnails) handle(ctx context.Context, job tileJob) {
	k, span := timing.ThumbnailCadence(t.grid), timing.SheetSpan(t.grid)
	// Every sheet whose last tile is behind this position is written now,
	// including one lying wholly inside a span the tile track never packaged:
	// V5 applied per tile makes it three blank tiles, written at the first
	// later packaged position. The renderers list an image track's sheets by
	// its watermark alone, so a sheet skipped here would be listed and 404.
	// One the window has already passed is listed by nobody, so a jump of
	// hours starts at the window's floor rather than writing them all
	// (review-995 N4).
	t.raiseToWindow(job.position)
	for t.key(t.next) < job.position && ctx.Err() == nil {
		t.flush()
	}
	if job.idr != nil && job.position/span == t.next {
		t.tiles[job.position%span/k] = t.decode(ctx, job)
	}
	if t.key(t.next) == job.position && ctx.Err() == nil {
		t.flush()
	}
}

// key is the grid position sheet s is stored under.
func (t *thumbnails) key(sheet int64) int64 {
	return timing.SheetPosition(t.grid, sheet)
}

// decode is job's tile, or nil for a blank one, counted by the failure's reason.
// A recovered panic is also logged, once: the stage asks once per position and
// Image caches nothing (#1139). A stop is not a failure.
func (t *thumbnails) decode(ctx context.Context, job tileJob) *image.NRGBA {
	picture, err := t.decoder.Image(ctx, t.channel, job.idr)
	if err == nil {
		return preview.Tile(picture, t.width, t.height)
	}
	if ctx.Err() == nil {
		reason := preview.ReasonDecode
		var failure *preview.Failure
		if errors.As(err, &failure) {
			reason = failure.Reason
		}
		if reason == preview.ReasonPanic && t.log != nil {
			t.log.Error("the thumbnail decoder panicked", "codec", string(job.idr.Codec),
				"position", job.position, "error", failure.Detail)
		}
		t.failed(string(reason))
	}
	return nil
}

// flush writes the sheet being assembled and starts the next.
func (t *thumbnails) flush() {
	t.write(t.next, t.tiles)
	t.next, t.tiles = t.next+1, [preview.SheetTiles]*image.NRGBA{}
}

// write stores one sheet under its key.
func (t *thumbnails) write(sheet int64, tiles [preview.SheetTiles]*image.NRGBA) {
	err := func() error {
		body, err := preview.Sheet(t.width, t.height, tiles)
		if err != nil {
			return err
		}
		segment, err := t.writer.BeginSegment(t.track, t.key(sheet))
		if err != nil {
			return err
		}
		if err := segment.Append(body); err != nil {
			return err
		}
		return segment.Complete()
	}()
	if err != nil && t.log != nil {
		t.log.Warn("a thumbnail sheet was not stored", "track", string(t.track), "sheet", sheet, "error", err)
	}
}

func (t *thumbnails) failed(reason string) {
	if t.report != nil {
		t.report.ThumbnailFailed(reason, 1)
	}
}
