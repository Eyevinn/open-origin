package output

import (
	"slices"
	"time"

	"github.com/Eyevinn/open-origin/internal/iframe"
	"github.com/Eyevinn/open-origin/internal/packager"
	"github.com/Eyevinn/open-origin/internal/paramsets"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// ARC-2 leaves the archive holding real content only (internal/store's
// filler.go is the refusal), and this file is the other half of that bargain:
// a position nothing stored is answered by generating it again rather than by a
// 404. ARC-3's regenerability invariant, applied to the one span that has no
// stored bytes.
//
// # What a read has to recover, and where each piece comes from
//
// api.SlateSpan was designed so that a filled position is a function of two
// numbers — which grid position, and how long the input had been gone — and
// api.SlateTarget so that the Configuration is a function of the parameter
// sets, the grid and the track's timescale. Every one of those comes off the
// timeline:
//
//   - ConfigurationOpened carries the grid and, on each api.InitRef, the very
//     parameter-set records the live init was built from. That is the field
//     that makes this possible at all; a log that recorded only an init's
//     {track, version} would leave a reader with bytes it cannot regenerate a
//     picture from without parsing them back out of an mp4.
//   - FillerOpened's From is a grid boundary, not a poll instant, precisely so
//     that a reader can subtract it from the position's own instant and get the
//     elapsed the overlay clock rendered live (internal/channel's
//     openFillerSpan says so in as many words).
//   - The track's timescale is the grid's for video and 48000 for audio
//     (TIME-2), which is what the Configuration itself derives it from.
//
// So the projection below reads no clock, touches no store and asks nothing of
// a running channel — the same three properties that let a view-role node serve
// a manifest for a channel it has never packaged (ADR-0013).
//
// # What it cannot recover from the log, and what that costs
//
// Two things were, both named here rather than left for someone to find by
// diffing bytes.
//
// The chunk cadence was the first: an operator knob (ChannelConfig's
// chunkDuration) outside a Configuration's identity, so a change to it resumes
// the same ConfigID and the live snapshot's cadence can be newer than a past
// position's. Since dev-499 each run states the cadence it packages at on its own
// ConfigurationOpened row, and a position is regenerated at the cadence of the
// row in force when it was packaged (chunkAt); SlateSource's cadence is only the
// fallback for a row that states none. A segment divided at the wrong one is
// still valid and decodable and carries the identical slate — the samples,
// their timestamps and their durations are the generator's — but in a different
// number of moof/mdat pairs than the live segment was.
//
// The moof sequence number is a function of where the segment sits on the grid
// and of which fragment of it this is (internal/packager's sequenceNumber, since
// dev-16), not a running counter, so a segment regenerated here carries the same
// numbers the live segment did, and filler_test.go compares every byte.
//
// # Why the origin regenerates rather than the store
//
// The store's job is where bytes live, and slate does not live anywhere. Asking
// it to synthesise a segment would put a codec, a fragmenter and a channel's
// appearance options behind api.SegmentStore.Read — a seam whose whole contract
// is "these bytes, from whichever tier holds them". Here the regeneration is
// what it actually is: the delivery edge answering a request from the log, the
// same way it answers a manifest from the log.

// SlateSource is what a read needs to materialise a past filler span: the
// generator that produced the span's slate, and the chunk cadence its segments
// were packaged at.
//
// The generator must be the very one internal/channel filled with — the same
// appearance options, the same backend — because two generators configured
// differently are two different pictures for one span, and nothing downstream
// would notice. That is why this is resolved per channel rather than
// constructed here.
type SlateSource struct {
	// Generator is the channel's api.SlateGenerator. Nil means this node
	// regenerates nothing for the channel, and a past filler span is a 404
	// like any other position the node does not hold.
	Generator api.SlateGenerator

	// Chunk is the CMAF chunk target the channel packages at now. It is the
	// fallback for a ConfigurationOpened row that records no cadence of its
	// own; zero or negative leaves such a position unanswered, because a
	// cadence guessed here would divide the segment differently from the live
	// one for no stated reason.
	Chunk time.Duration
}

// regenerate rebuilds one filled position from the log, or reports that the
// position is not one this node can answer for.
//
// Every failure is the same answer — false, and the caller's 404 — because
// every one of them means the same thing to a client: this node does not have
// that position. A channel with no generator, a Configuration the log does not
// carry, a position outside every filler span, a codec with no backend: none of
// them is a fault, and none of them is worth a 500 that would tell a CDN to
// stop asking.
func (o *Origin) regenerate(ref api.TrackRef, seg int64) ([]byte, bool) {
	if o.slate == nil {
		return nil, false
	}
	source := o.slate(ref.Channel)
	if source.Generator == nil {
		return nil, false
	}

	events, err := o.timeline.QueryChannel(ref.Channel, time.Time{}, time.Time{})
	if err != nil {
		return nil, false
	}
	// The checkpoints are used only where the channel publishes a ruling: an
	// hls-program-date-time channel's (dev-1343). Nil, every other channel's,
	// asks the wall clock as before.
	target, span, filled := filledPosition(events, ref, seg, o.clk.Now(),
		o.timeline.PackagedThrough(ref.Channel, ref.ConfigID), o.timeline.ResolvedThrough(ref.Channel, ref.ConfigID))
	if !filled {
		return nil, false
	}
	chunk := chunkAt(events, ref.ConfigID, timing.InstantOfSegment(target.Grid, seg+1))
	if chunk <= 0 {
		// A row that recorded no cadence: the live snapshot's is the only
		// statement left, and the one every regeneration made before dev-499.
		chunk = source.Chunk
	}
	if chunk <= 0 {
		return nil, false
	}

	units, err := source.Generator.Generate(target, span)
	if err != nil || len(units) == 0 {
		return nil, false
	}
	switch _, kind := iframe.ParentOf(ref.Track); kind {
	case iframe.KindNone, iframe.KindThumbnail:
		// A thumbnail track never gets here: filledPosition refused it, since a
		// sheet is never regenerated (ADR-0010).
	case iframe.KindIFrame:
		// One sample, which is what an I-frame track's segment is. The
		// generator was asked for a position and answered with one — every frame
		// of two seconds of slate — because it generates for a track and knows
		// nothing about this one being derived. Handing all of it to the
		// packager would put a full position of slate under a playlist that says
		// EXT-X-I-FRAMES-ONLY: a segment that would not 404, would not fail a
		// golden, and would be the one place in the tree where a document
		// describes bytes that are not what it says they are.
		units = units[:1]
	}
	return o.repackage(target, chunk, seg, units)
}

// chunkAt is the chunk cadence a position ending at end was packaged at: the one
// stated by the latest of its Configuration's rows opened before that end
// (dev-499).
//
// Before the end rather than the start, because a resumed run's first position
// is the one its opening instant falls inside — it begins before the row does —
// while the run before it cannot have packaged anything ending after it
// stopped. Every run writes a row, so a chunkDuration change, which resumes the
// same ConfigID, leaves the positions before it answering with the cadence they
// were served at rather than the live snapshot's.
func chunkAt(events []api.TimelineEvent, configID api.ConfigID, end time.Time) time.Duration {
	var chunk time.Duration
	for _, event := range events {
		row, is := event.(api.ConfigurationOpened)
		if !is || row.ConfigID != configID || !row.Opened.Before(end) || row.ChunkDuration <= 0 {
			continue
		}
		chunk = row.ChunkDuration
	}
	return chunk
}

// filledPosition projects one position out of a channel's events: the
// Configuration it belongs to, and the filler span it falls in.
//
// It is a plain fold over the log rather than a projection type of its own,
// because it answers a question about one position and nothing here has to
// survive between two of them. api.TimingLockAt is the projection that does
// have to, and it answers a different question — which Configuration is in
// force at an instant — that this call already knows the answer to from the
// path.
//
// A filler span is a fact about the channel and a missing span is a fact about
// one track, so the two overlap: a track whose position the packager recorded
// missing can sit inside a span another track was being filled through. Slate
// generated for such a position would be bytes behind an EXT-X-GAP a client was
// told to skip, which is the shape internal/packager's closeSegment records as
// fatal to hls.js — measured live at 3,870 regenerated bytes under a marker
// (dev-21). So the set this refuses is exactly the set both documents mark, from
// the same function and at the same instant, rather than a second opinion about
// which positions exist.
//
// It is bounded twice more, because a span that is still open says nothing
// about where it ends and a span is a fact about the channel (dev-566). In time: a
// position above the view instant's last complete segment — the last one either
// document lists — is not one the log can say was filled yet, so it is a 404
// like any other position that does not exist (ADR-0012), rather than slate a
// CDN would cache for an hour over the media that later arrives for it. And in
// track: only a track the span's rows name is regenerated, so under partial loss
// the live track's unwritten positions stay 404 instead of turning into slate in
// the middle of live picture. An I-frame track is named by its parent, which is
// the track its slate was derived from.
//
// On an hls-program-date-time channel, ruled is what its backstop ruled and
// packaged its watermark (dev-1343), and the newest position the log can say was
// filled is the newest one closed rather than the one before now. That
// anchor's positions close on the origin's live edge, a varying lag behind
// now, and a position between the two can still receive the media it is
// waiting for. Both are nil on every other channel.
func filledPosition(events []api.TimelineEvent, ref api.TrackRef, seg int64, now time.Time,
	packaged, ruled map[api.TrackID]int64,
) (api.SlateTarget, api.SlateSpan, bool) {

	grid, init, opened := configurationOf(events, ref)
	if !opened {
		return api.SlateTarget{}, api.SlateSpan{}, false
	}
	last := timing.SegmentAt(grid, now) - 1
	if seg > last {
		return api.SlateTarget{}, api.SlateSpan{}, false
	}

	// A derived track records no rows of its own and its playlist reads its
	// parent's, so the parent is what both questions are asked of (dev-663). A
	// thumbnail track is not asked at all: its sheets are stored, never
	// regenerated (ADR-0010), so an evicted one is a 404 like any position this
	// node does not hold, and slate under its key would be video where a client
	// was promised a JPEG.
	filled := ref.Track
	switch parent, kind := iframe.ParentOf(ref.Track); kind {
	case iframe.KindNone:
	case iframe.KindIFrame:
		filled = parent
	case iframe.KindThumbnail:
		return api.SlateTarget{}, api.SlateSpan{}, false
	}
	var resolved map[api.ConfigID]map[api.TrackID]int64
	if through, published := ruled[filled]; published {
		if seg > max(through, packaged[filled]) {
			return api.SlateTarget{}, api.SlateSpan{}, false
		}
		resolved = map[api.ConfigID]map[api.TrackID]int64{ref.ConfigID: ruled}
	}
	if timing.IsMissing(api.ManifestInput{
		Grid: grid, Events: events, NowMS: now.UnixMilli(), ResolvedThrough: resolved,
	}, ref.ConfigID, grid, filled, last, seg) {
		return api.SlateTarget{}, api.SlateSpan{}, false
	}

	at := timing.InstantOfSegment(grid, seg)
	from, inSpan := fillerSpanAt(events, ref.ConfigID, filled, at)
	if !inSpan {
		return api.SlateTarget{}, api.SlateSpan{}, false
	}

	timescale := grid.Timescale
	if paramsets.KindOf(init.ParamSets) == paramsets.KindAudio {
		timescale = timing.AudioTimescale
	}
	target := api.SlateTarget{
		Track:     ref.Track,
		Timescale: timescale,
		Grid:      grid,
		ParamSets: init.ParamSets,
	}
	span := api.SlateSpan{
		FirstSegment: seg,
		Segments:     1,
		Elapsed:      at.Sub(from),
	}
	return target, span, true
}

// configurationOf finds the grid and the track's opening init for one
// Configuration.
//
// The *opening* init, and only that one: a later version written inband within
// the same Configuration (TIME-6) appends no row, so the log cannot say when it
// took over. A filler span under a Configuration whose records changed midway
// therefore regenerates against the records it opened with. That is the honest
// reading of what is recorded, and it is bounded — an init-requiring change is
// a new Configuration by ADR-0004, so what can change inband is what a decoder
// was already able to follow without a new init.
func configurationOf(events []api.TimelineEvent, ref api.TrackRef) (api.GridConfig, api.InitRef, bool) {
	for _, event := range events {
		configured, is := event.(api.ConfigurationOpened)
		if !is || configured.ConfigID != ref.ConfigID {
			continue
		}
		for _, init := range configured.Inits {
			if init.Track == ref.Track {
				return configured.Grid, init, true
			}
		}
	}
	return api.GridConfig{}, api.InitRef{}, false
}

// fillerSpanAt reports which filler span an instant of one track falls in, and
// where that span began — the instant the overlay clock counts from, for every
// track it fills (dev-563). It reads FilledRuns.
func fillerSpanAt(events []api.TimelineEvent, configID api.ConfigID, track api.TrackID, at time.Time,
) (time.Time, bool) {
	for _, run := range FilledRuns(events, configID, track) {
		if !at.Before(run.From) && (run.To.IsZero() || at.Before(run.To)) {
			return run.SpanFrom, true
		}
	}
	return time.Time{}, false
}

// FilledRun is one stretch of one track's positions that a filler span covers,
// [From, To) in time, with To zero for a span still open, and SpanFrom the
// instant the span itself began.
type FilledRun struct {
	SpanFrom, From, To time.Time
}

// FilledRuns is every stretch of one track's positions a Configuration's filler
// spans cover, in log order — the reading filledPosition regenerates slate by,
// exported so that internal/channel's retiredTail leaves the same cells to the
// fill (dev-721) and the two cannot disagree.
//
// The bounds are [From, To), the same half-open convention the span itself was
// written with: FillerOpened names the first position filled and FillerClosed
// the position after the last, so a position at From is inside and a position
// at To is the live one that ended it.
//
// The track's own bound is the row that first named it. That is the opening row
// for a track filled from the start, and for a track that joined the open span
// later it is the further row its joining wrote, whose From is where it joined
// (writer.go's PublishFiller): before that its positions were the ingest's. A
// row naming no track predates the field and names every track.
//
// A FillerClosed naming the track ends its part there while the span stays open
// for the others (dev-664): from its To the track's positions are the ingest's
// again, so a store miss on one of them is a 404 and not slate. A track lost
// again later rejoins by a further FillerOpened, and its part starts over.
//
// A span with no closing row is still running as far as the log knows. It is
// treated as extending forward, up to the bound filledPosition puts on it.
func FilledRuns(events []api.TimelineEvent, configID api.ConfigID, track api.TrackID) []FilledRun {
	var runs []FilledRun
	var from, joined time.Time
	open, named := false, false
	for _, event := range events {
		switch row := event.(type) {
		case api.FillerOpened:
			if row.ConfigID != configID {
				continue
			}
			if !open {
				from, open, named = row.From, true, false
			}
			if !named && (len(row.Tracks) == 0 || slices.Contains(row.Tracks, track)) {
				joined, named = row.From, true
				if joined.Before(from) {
					joined = from
				}
			}
		case api.FillerClosed:
			if row.ConfigID != configID || !open {
				continue
			}
			left := len(row.Tracks) > 0
			if left && !slices.Contains(row.Tracks, track) {
				continue
			}
			if named {
				runs = append(runs, FilledRun{SpanFrom: from, From: joined, To: row.To})
			}
			named = false
			if !left {
				open = false
			}
		}
	}
	if open && named {
		runs = append(runs, FilledRun{SpanFrom: from, From: joined})
	}
	return runs
}

// repackage turns the generated units into the segment a client asked for,
// through internal/packager and not through a second fragmenter written here.
//
// One packager per regenerated position, built and dropped inside the call. It
// is the cost of the position being one nothing stored, and it is paid on a
// catch-up read of an evicted filler position rather than at the live edge —
// where the ring still holds the span, so this path is never reached.
func (o *Origin) repackage(target api.SlateTarget, chunk time.Duration, seg int64,
	units []api.MediaUnit) ([]byte, bool) {

	grid, err := timing.NewGrid(target.Grid, chunk)
	if err != nil {
		return nil, false
	}
	spec := packager.TrackSpec{
		ID:        target.Track,
		Kind:      paramsets.KindOf(target.ParamSets),
		Timescale: target.Timescale,
		ParamSets: target.ParamSets,
	}
	// Stated even though the parent is not in this packager, because what it
	// decides here is the sample's duration: an I-frame track's one sample lasts
	// its whole position, so a regenerated filled position weighs the same and
	// spans the same as a live one. The parameter sets are the derived track's
	// own, read from its own InitRef in the ConfigurationOpened — which is what
	// having put the derived init on the timeline buys. A thumbnail track never
	// reaches here (filledPosition refuses it), and its sheets bypass the
	// packager, so it is never stated as derived to one.
	switch parent, kind := iframe.ParentOf(target.Track); kind {
	case iframe.KindIFrame:
		spec.DerivedFrom = parent
	case iframe.KindNone, iframe.KindThumbnail:
	}

	sink := &segmentBuffer{}
	pack, err := packager.New(packager.Options{
		Writer: sink,
		Tracks: []packager.TrackSpec{spec},
		Clock:  o.clk,
	})
	if err != nil {
		return nil, false
	}

	// The identity anchor, for the reason internal/channel's fill.go gives:
	// slate is laid in grid time already, so the PTS-to-grid map a live
	// encoder's arbitrary clock needs is, for this producer, the identity.
	anchor := timing.Anchor{PTS: 0, Timescale: target.Timescale, At: target.Grid.AvailabilityStart}
	for _, unit := range units {
		gridUnit := timing.GridUnit{Unit: unit, Grid: grid, Anchor: anchor, Segment: seg}
		if pushErr := pack.Push(gridUnit); pushErr != nil {
			return nil, false
		}
	}
	if err := pack.Close(); err != nil {
		return nil, false
	}
	return sink.data, sink.opened
}

// segmentBuffer is the api.OutputWriter a regeneration writes through: one
// segment, in memory, going nowhere.
//
// It implements the frozen writer because that is what internal/packager takes,
// and it declines every verb that is about a channel rather than about these
// bytes. There is no store session behind it and no timeline: a regenerated
// position is not a write, and a regeneration that appended an Interval or
// stored an init would be a read request editing the log it was rendered from.
type segmentBuffer struct {
	data   []byte
	opened bool
}

var (
	_ api.OutputWriter  = (*segmentBuffer)(nil)
	_ api.SegmentWriter = (*segmentBuffer)(nil)
)

func (b *segmentBuffer) BeginSegment(api.TrackID, int64) (api.SegmentWriter, error) {
	b.opened = true
	return b, nil
}

func (b *segmentBuffer) Append(chunk []byte) error {
	b.data = append(b.data, chunk...)
	return nil
}

func (b *segmentBuffer) Complete() error                          { return nil }
func (b *segmentBuffer) WriteInit(api.TrackID, int, []byte) error { return nil }
func (b *segmentBuffer) StartInterval(api.IntervalBoundary) error { return nil }
func (b *segmentBuffer) RemoveSegment(api.TrackID, int64) error   { return nil }
func (b *segmentBuffer) Close() error                             { return nil }

func (b *segmentBuffer) Manifest(api.Protocol, int64) ([]byte, string, error) {
	return nil, "", api.ErrNoRenderer
}
