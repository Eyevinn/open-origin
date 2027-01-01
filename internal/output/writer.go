package output

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/bits"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Eyevinn/open-origin/internal/monitor"
	"github.com/Eyevinn/open-origin/internal/store"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// One writer is one Configuration. The frozen surface already draws that line:
// api.WriteScope is stated once per store session, and api.IntervalBoundary carries
// an IntervalID with no ConfigID — so an Interval boundary is expressible on a
// live writer and a Configuration boundary is not.
//
// Which makes the two boundary kinds two different operations rather than an
// interleaving. StartInterval closes one Interval and opens the next on the same
// session under the same namespace; a Configuration boundary closes this writer
// and opens another (ADR-0004). No component ever holds state for two
// Configurations at once, which is the property that lets "boundaries land exactly
// at the change" be a plain sequence — flush short, close, open.
//
// The origin is the sole render path (ARC-3, ARC-4): a writer appends events
// and publishes checkpoints, and everything a manifest needs is read back from
// the log — so the frozen Manifest verb below answers api.ErrNoRenderer rather
// than keeping a second assembly of the same document alive for nobody.

// firstInterval is the interval a Configuration opens with. Interval IDs are
// monotonic within a Configuration and start at 1, so 0 can mean "no interval
// open" in a projection (see api.TimingLock.HasInterval).
const firstInterval api.IntervalID = 1

// WriterOptions are the writer's dependencies and the Configuration it opens.
//
// Every media fact here was observed from the stream before the writer was built:
// that is what the lazily-built generation buys. An earlier placeholder wrote an
// empty grid on purpose, because "a plausible-looking 240000/2s would be a number
// nobody chose"; this writer never has to, because it is not constructed until the
// stream has said what it is.
type WriterOptions struct {
	// Channel is the channel being written.
	Channel api.ChannelID

	// ConfigID is the Configuration this writer is, and the storage namespace its
	// segments land in.
	ConfigID api.ConfigID

	// Term is the writer's fencing term; 0 is the standalone profile (HA-1).
	Term api.Term

	// Store and Timeline are the two sinks a writer owns a session on.
	Store    api.SegmentStore
	Timeline api.Timeline

	// Checkpoints is whose PublishPackaged and PublishBitrate this writer calls.
	// It is the same object as Timeline in every real composition, and it stays a
	// field of its own so a test can record what was checkpointed without standing
	// up a log to append through.
	//
	// It is required rather than optional: a nil would mean the origin — the path
	// that actually serves clients — silently falls back to predicting the live
	// edge, under an outage, which is the one condition no fixture reproduces by
	// accident. That is the defect these checkpoints exist to close, so forgetting
	// to wire them fails at construction instead.
	Checkpoints api.Timeline

	// Clock stamps the boundary events. It is a Clock rather than a Scheduler
	// because the writer never waits.
	Clock timing.Clock

	// Grid is the Configuration's wall-clock grid, as observed from the stream.
	Grid api.GridConfig

	// ChunkDuration is the chunk cadence this run packages at, stated on the
	// ConfigurationOpened row it records so a filler position is regenerated on
	// read at the cadence it was served at live (dev-499).
	ChunkDuration time.Duration

	// ReferenceVideo is the channel's declared reference video, stated on the
	// ConfigurationOpened row, or empty for a channel that declared none (dev-1664).
	ReferenceVideo api.TrackID

	// Tracks and Inits describe the track set. Inits carry the bytes as well as
	// the reference, because the writer stores them before it announces them: a
	// ConfigurationOpened naming an init a client cannot fetch would be a manifest
	// promising bytes that are not there.
	Tracks []api.TrackID
	Inits  []Init

	// Classification is ADR-0008's threshold set, published with the grid so a
	// follower classifies identically (HA-4).
	Classification api.ClassificationPolicy

	// Anchor is the opening Interval's PTS-to-grid map.
	Anchor api.TimingAnchor

	// Drift is the opening Interval's api.IntervalOpened.Drift.
	Drift *int64

	// PeriodPolicy resolves the channel's periodPolicy as each Interval opens,
	// and the writer records the answer on that Interval's api.IntervalOpened:
	// the DASH renderer reads the policy off the log (ARC-3), so an Interval
	// keeps the policy it opened under and an edit applies from the next one.
	// A resolver rather than a value because the field is live
	// (config.LiveFields). Nil records none, which renders as the default.
	PeriodPolicy func(api.ChannelID) string

	// Resolved publishes the resolved-through checkpoint beside the watermark:
	// an hls-program-date-time channel's, whose positions are ruled on the
	// origin's live edge (dev-1343). False, every other channel's, publishes none,
	// and its documents render from the wall clock as they always have.
	Resolved bool

	// Interval is the Interval this run opens the Configuration with. Zero
	// opens its first. An in-process resume over a surviving log passes one past
	// the highest the log holds for the Configuration (dev-1076).
	Interval api.IntervalID

	// Resumed is what the volume already held under this Configuration when a
	// restart resumed it rather than minting it. The zero value is a mint, and
	// is what every Configuration that opened before dev-119 was.
	Resumed Resumption

	// State is the content condition the channel opens in. Zero means
	// api.ChannelState(monitor.ChannelLive), which is what a Configuration built
	// from a complete track set is.
	//
	// It is an option rather than always LIVE because a Configuration can open
	// thinner than it was declared: under startPolicy degraded a track whose input
	// never arrived is simply not in the track set, and a log that said LIVE and
	// then DEGRADED at the same instant would record a transition that never
	// happened.
	State api.ChannelState

	// Schedule is the channel's planned schedule (DEMUX-12). The writer appends
	// the Programme on air when it opens and after each segment it completes, so
	// a row lands within one segment of its From (dev-1293). Nil appends none.
	Schedule Schedule

	// Programmes are the Programmes the channel's log already holds a row for,
	// which the writer does not append again: a generation opening inside a
	// Programme the log has recorded (a Configuration change, a channel restart,
	// a new term) adds no second row for it.
	Programmes []api.ProgrammeID

	// Replayed are Programme rows the log does not hold and the volume's
	// journal does: what the channel recorded before a node restart, read back
	// by internal/channel (store.Spill.Programmes). The writer appends them
	// once, with its opening rows, and records none of them again. Nil, on a
	// node without segdir or a log that kept them, replays none.
	Replayed []api.ProgrammeEntry

	// Journal is told each Programme row the writer appends from the
	// schedule, after the append, for internal/channel to keep it on the
	// volume (store.Spill.RecordProgramme) so a restart can replay it. A
	// replayed row is not told again. Nil journals none.
	Journal func(api.ProgrammeEntry)

	// Logger is the channel's logger, which a Programme row the writer fails to
	// append after a segment is logged on. Nil discards.
	Logger *slog.Logger
}

// Schedule is the slice of internal/schedule's Schedule the writer reads.
type Schedule interface {
	NowNext(at time.Time) (now, next *api.ProgrammeEntry)
}

// Resumption is the window a resumed Configuration inherited from the run
// before it: what the durable tier holds under this namespace, as the positions
// it holds rather than as a depth (dev-119).
//
// It is filled in by internal/channel, which is the only component that can ask
// the question — the store answers "which positions are committed under this
// {configID, track}" and the sink is where the Configuration's identity and the
// store are both in scope. The writer's part is to state it: a watermark per
// track, so a renderer knows those positions are fetchable, and a closed missing
// span per hole, so it knows which ones are not.
type Resumption struct {
	// PackagedThrough is the highest grid position each track already has on the
	// volume. A track with no entry inherited nothing and opens at the floor the
	// anchor states, which is what a mint's every track does.
	PackagedThrough map[api.TrackID]int64

	// Holes are the runs of grid positions inside the adopted window that no
	// bytes cover: [From, To), per track. They are the outage the restart
	// itself is, the previous run's last partition if it never reached the
	// volume, and — on a ladder whose legs committed different amounts — the
	// positions one rendition has and another does not.
	//
	// A resume over a log that *survived* adopts no window — its own is already
	// described by rows it can read — but it fills this in with that same
	// outage, because the run before it left the top of the window either open
	// or ruled by nobody and only a row settles either (internal/channel's
	// unsettled, dev-123 and dev-124).
	Holes []Hole
}

// Hole is one run of grid positions a resumed window does not cover, half-open
// [From, To) the way api.SegmentsMissing states a span.
//
// ConfigID is the namespace the span is in, and zero is the writer's own. One
// caller sets it: a minted Configuration stating what its predecessor left
// unruled up to this one's handover, which is the predecessor's namespace and
// whose end only the successor knows (internal/channel's retiredTail, dev-721).
type Hole struct {
	ConfigID api.ConfigID
	Track    api.TrackID
	From, To int64
}

// Init is one track's init segment: the reference the timeline records and the
// bytes the store keeps.
type Init struct {
	Ref  api.InitRef
	Data []byte
}

// Writer is the real api.OutputWriter.
type Writer struct {
	channel  api.ChannelID
	configID api.ConfigID
	clk      timing.Clock
	grid     api.GridConfig
	policy   func(api.ChannelID) string

	segments    api.SegmentWriteSession
	events      api.TimelineAppender
	checkpoints api.Timeline
	resolved    bool
	scope       api.WriteScope
	schedule    Schedule
	log         *slog.Logger // nil discards

	// staleWarned and appendWarned say a failed Programme append of each kind
	// has been logged: one by a superseded term, and any other.
	staleWarned, appendWarned atomic.Bool

	mu       sync.Mutex
	recorded map[api.ProgrammeID]bool // the Programmes the log holds a row for
	journal  func(api.ProgrammeEntry) // WriterOptions.Journal
	interval api.IntervalID
	inits    map[api.TrackID]api.InitRef
	opened   time.Time
	closed   bool

	// configuration is the ConfigurationOpened this writer appended when it
	// opened, kept so the sink can persist it verbatim (internal/store's
	// resumption record). It is the event itself and not the fields it was built
	// from: the bytes on the volume have to be the bytes in the log, or a
	// restart's comparison would run against a second, reconstructed idea of
	// what this Configuration is.
	configuration api.ConfigurationOpened

	// measured is what this writer has weighed, per track. It is the fold itself
	// and not a copy of the published numbers: the writer is where the bytes and
	// the grid are, so the arithmetic lives here and the checkpoint carries the
	// result the origin renders from.
	measured map[api.TrackID]*trackBitrate
}

// trackBitrate is one track's running measurement: the peak segment bit rate and
// enough to state the mean.
//
// The mean is kept as a sum and a count rather than as a running average because
// a running average accumulates rounding once per segment, which at the default d
// is 43,200 roundings a day. The sum is bits, so a track would have to deliver
// about 36 years at 8 Gbit/s to overflow it. The sum times time.Second is
// another matter: it passes int64 at 9.22 Gbit, 26 minutes of a 5.9 Mb/s track,
// which is why perSecond takes the product in 128 bits (dev-1058).
type trackBitrate struct {
	peak     int
	bits     int64
	segments int64
}

// observe folds one completed segment in: bits over the wall-clock duration the
// manifests state for it.
//
// The duration is the grid's d and not the media's, deliberately. HLS defines a
// segment's bit rate as its size over its EXTINF, DASH's @bandwidth is against
// the same nominal cell, and a validator divides by what the playlist says — so
// measuring against anything else would produce a number that is more accurate
// about the media and wrong about the manifest.
func (b *trackBitrate) observe(bytes int64, d time.Duration) {
	if bytes <= 0 || d <= 0 {
		return
	}
	bits := bytes * 8
	rate := perSecond(bits, 1, d)
	if rate > b.peak {
		b.peak = rate
	}
	b.bits += bits
	b.segments++
}

// average is the mean segment bit rate, or zero when nothing has been weighed.
// It divides by the segment count times d rather than by an accumulated
// duration, because every cell on a Configuration's grid is exactly d — the
// short final segment of a reconfiguration still occupies a whole cell, and its
// EXTINF says so.
func (b *trackBitrate) average(d time.Duration) int {
	if b.segments <= 0 || d <= 0 {
		return 0
	}
	return perSecond(b.bits, b.segments, d)
}

// perSecond is sum bits over n cells of d, in bits per second, rounded down
// exactly as the int64 expression sum × time.Second / (n × d) would be if the
// product could not wrap. It is rounded down rather than computed in float64 so
// that the mean of equal segments is the peak to the bit, and never one above
// it: AVERAGE-BANDWIDTH must not exceed BANDWIDTH. Div64 cannot panic here: its
// quotient is a rate, and with d at least the one second a grid takes, no int64
// of bits reaches 2^64 bits per second.
func perSecond(sum, n int64, d time.Duration) int {
	hi, lo := bits.Mul64(uint64(sum), uint64(time.Second))
	rate, _ := bits.Div64(hi, lo, uint64(n)*uint64(d))
	return int(rate)
}

var _ api.OutputWriter = (*Writer)(nil)

// NewWriter opens the fenced session pair, stores every track's init, and records
// the Configuration opening.
//
// Opening in the constructor rather than lazily is what makes a demotion visible
// before any media is written: a writer whose term is already superseded fails
// here, and ErrStaleTerm survives in the error chain so the supervisor reads it as
// a demotion rather than a fault to retry.
func NewWriter(ctx context.Context, o WriterOptions) (*Writer, error) {
	switch {
	case o.Store == nil || o.Timeline == nil || o.Clock == nil:
		return nil, errors.New("output: a writer needs a store, a timeline, and a clock")
	case o.Checkpoints == nil:
		return nil, errors.New(
			"output: a writer needs somewhere to publish its checkpoints; without them the " +
				"origin advertises positions nothing wrote and declares a bitrate nothing measured")
	case o.ConfigID == 0:
		return nil, errors.New("output: a writer needs a ConfigID; 0 reads as unset in a storage key")
	case len(o.Inits) == 0:
		return nil, errors.New("output: a Configuration opens with at least one track's init")
	}

	scope := api.WriteScope{Channel: o.Channel, ConfigID: o.ConfigID, Term: o.Term}

	segments, err := o.Store.OpenWrite(ctx, scope)
	if err != nil {
		return nil, fmt.Errorf("output: opening the write session for %s: %w", o.Channel, err)
	}
	events, err := o.Timeline.OpenAppend(ctx, scope)
	if err != nil {
		// The store session is already open; leaving it behind would hold the
		// channel's fence with nothing writing through it.
		_ = segments.Close()
		return nil, fmt.Errorf("output: opening the timeline session for %s: %w", o.Channel, err)
	}

	w := &Writer{
		channel:     o.Channel,
		configID:    o.ConfigID,
		clk:         o.Clock,
		grid:        o.Grid,
		policy:      o.PeriodPolicy,
		segments:    segments,
		events:      events,
		checkpoints: o.Checkpoints,
		resolved:    o.Resolved,
		scope:       scope,
		interval:    max(firstInterval, o.Interval),
		inits:       make(map[api.TrackID]api.InitRef, len(o.Inits)),
		measured:    make(map[api.TrackID]*trackBitrate, len(o.Inits)),
		schedule:    o.Schedule,
		log:         o.Logger,
		recorded:    make(map[api.ProgrammeID]bool, len(o.Programmes)),
		journal:     o.Journal,
	}
	for _, id := range o.Programmes {
		w.recorded[id] = true
	}

	if err := w.open(o); err != nil {
		_ = events.Close()
		_ = segments.Close()
		return nil, err
	}
	return w, nil
}

// open stores the inits and records the three events a Configuration starts with:
// the Configuration taking effect, the first Interval opening under it, and the
// state the channel entered.
//
// The inits are stored first, deliberately. The order in the log is what a
// follower replays, and an announced init that is not yet fetchable is a window in
// which a manifest is a promise the store cannot keep.
func (w *Writer) open(o WriterOptions) error {
	w.mu.Lock()
	defer w.mu.Unlock()

	refs := make([]api.InitRef, 0, len(o.Inits))
	for _, init := range o.Inits {
		if err := w.segments.PutInit(init.Ref.Track, init.Ref.Version, init.Data); err != nil {
			return fmt.Errorf("output: storing the init for %s/%s: %w", w.channel, init.Ref.Track, err)
		}
		w.inits[init.Ref.Track] = init.Ref
		refs = append(refs, init.Ref)
	}
	// Sorting is not cosmetic: ConfigurationOpened's Inits is a slice a follower
	// replays and a manifest is rendered from, so the order has to be a function
	// of the names rather than of a map walk (HA-4).
	slices.SortFunc(refs, func(a, b api.InitRef) int {
		return cmp.Compare(a.Track, b.Track)
	})

	tracks := slices.Clone(o.Tracks)
	slices.Sort(tracks)

	at := w.clk.Now()
	w.opened = at

	// Before the Configuration is announced, not after: the log's order is what a
	// follower replays, and a ConfigurationOpened whose tracks have no watermark
	// yet is a window in which the renderer predicts on a namespace that has
	// produced nothing — the same reasoning the init bytes are stored first for.
	if err := w.seedPackaged(o); err != nil {
		return err
	}

	w.configuration = api.ConfigurationOpened{
		ConfigID:       w.configID,
		Grid:           o.Grid,
		Tracks:         tracks,
		Inits:          refs,
		Classification: o.Classification,
		Opened:         at,
		ChunkDuration:  o.ChunkDuration,
		ReferenceVideo: o.ReferenceVideo,
	}

	opening := []api.TimelineEvent{
		w.configuration,
		api.IntervalOpened{
			ConfigID:     w.configID,
			IntervalID:   w.interval,
			Anchor:       o.Anchor,
			Opened:       at,
			PeriodPolicy: w.periodPolicy(),
			Drift:        o.Drift,
		},
		api.StateChange{
			ChannelID: w.channel,
			State:     openingState(o.State),
			Changed:   at,
		},
	}
	if err := w.record(append(opening, w.adoptedHoles(o, at)...)...); err != nil {
		return err
	}
	// What the channel recorded before a restart, back on the log with the
	// opening rows and marked recorded, so the Programme on air is not added
	// again when it is one of them (WriterOptions.Replayed).
	for _, entry := range o.Replayed {
		if w.recorded[entry.ProgrammeID] {
			continue
		}
		if err := w.record(entry); err != nil {
			return err
		}
		w.recorded[entry.ProgrammeID] = true
	}
	return w.recordProgramme(w.onAir(at))
}

// seedPackaged states, for every track, that this Configuration has produced
// nothing yet: the position before the first one its opening anchor could have
// placed a unit in.
//
// It is not a formality, and it is not fabricated evidence — it is the true
// statement a fresh Configuration can make, and the case it covers is the one
// that was actually reproduced. A reconfiguration mints a new ConfigID whose
// grid positions run from its anchor, and the predictive window starts listing
// them the instant their nominal ends pass. If the encoder dies across that
// boundary, every one of those positions is advertised before anything has
// written a byte into the new namespace and long before any deadline can fire —
// which is exactly how a resolution change froze hls.js on a bare 404.
//
// Without this, an absent watermark would read as "no evidence" and the renderer
// would fall back to predicting, so the newest Configuration — the one at the
// live edge, where the race is — would be the one least protected.
//
// The caller must hold w.mu.
func (w *Writer) seedPackaged(o WriterOptions) error {
	floor := timing.SegmentAt(o.Grid, o.Anchor.At) - 1
	for _, init := range o.Inits {
		if w.checkpoints == nil {
			continue
		}
		through := floor
		if adopted, inherited := o.Resumed.PackagedThrough[init.Ref.Track]; inherited {
			// A resumed Configuration has produced something: the positions the
			// previous run left on the volume are under this namespace, fetchable
			// now, and the watermark is where they stop (dev-119). Seeding the floor
			// instead would tell the renderer that a window it is listing has
			// produced nothing, and it would list nothing.
			through = adopted
		}
		if err := w.checkpoints.PublishPackaged(w.scope, init.Ref.Track, through); err != nil {
			return fmt.Errorf("output: seeding %s/%s's watermark: %w", w.channel, init.Ref.Track, err)
		}
		// Ruled through the same position, for the same reason: nothing below
		// it is owed a ruling by this run.
		if !w.resolved {
			continue
		}
		if err := w.checkpoints.PublishResolved(w.scope, init.Ref.Track, through); err != nil {
			return fmt.Errorf("output: seeding %s/%s's resolved checkpoint: %w", w.channel, init.Ref.Track, err)
		}
	}
	return nil
}

// adoptedHoles is the api.SegmentsMissing rows a resumed Configuration opens
// with: one span per run of positions the inherited window does not cover.
//
// **Two rows per span, which is what a closed span is on this log.**
// internal/packager records a span once when it opens and once more, with the
// true extent, when it closes — so timing.MissingSegments reads a span carried
// by a single row as one still open and extends it to the backstop's frontier.
// A seeded span is closed the instant it is written: its extent came off the
// volume, and extending it would put EXT-X-GAP over every position this run is
// about to produce. Stating it the way the backstop states a closed span is how
// it is read as one, with no second representation for the renderers to learn.
// Which makes a constraint of it: the two rows a seeded span is stated with are
// byte-identical, so the timeline must not de-duplicate identical events — a log
// that collapsed them to one would reopen every seeded span and extend it over
// the positions this run goes on to produce.
//
// **Detected is the instant the Configuration opened**, and that is the honest
// reading rather than a convenient one. Nothing here fired a deadline: this
// process was not running when these positions went missing, and the one thing
// it can truthfully say is when it found out. api.SegmentsMissing's own doc
// comment calls Detected "an honest reading of a timer"; this is the reading
// this caller has.
func (w *Writer) adoptedHoles(o WriterOptions, at time.Time) []api.TimelineEvent {
	rows := make([]api.TimelineEvent, 0, 2*len(o.Resumed.Holes))
	for _, hole := range o.Resumed.Holes {
		if hole.To <= hole.From {
			continue
		}
		configID := w.configID
		if hole.ConfigID != 0 {
			configID = hole.ConfigID
		}
		span := api.SegmentsMissing{
			ConfigID: configID,
			Track:    hole.Track,
			From:     hole.From,
			To:       hole.To,
			Detected: at,
		}
		rows = append(rows, span, span)
	}
	return rows
}

// advancePackaged records that a grid position is complete in the store,
// wherever the watermark is published.
//
// A publish failure is deliberately not returned to the packager. The bytes are
// already in the store and already fetchable (OUT-7), so failing the completion
// would take back a segment that exists — and the failure this whole mechanism
// exists to prevent is a manifest promising bytes that are not there, never the
// reverse. A stale term is the realistic cause, and the writer's next append
// surfaces it as the demotion it is.
func (w *Writer) advancePackaged(track api.TrackID, seg int64) {
	if w.checkpoints != nil {
		_ = w.checkpoints.PublishPackaged(w.scope, track, seg)
	}
}

// observeBitrate folds one completed segment's weight into the track's running
// measurement and publishes the result.
//
// It is called on Complete and never on Append, which is the opposite of the
// watermark beside it and is right for the opposite reason. A watermark answers
// "can a client fetch this position", so it must move on the first chunk — a
// segment being written is readable. A bitrate is a statement about a whole
// segment, and a chunk-by-chunk figure would state a fraction of one as if it
// were the whole, publishing a peak a third of the real one and dragging the
// mean down with it for the life of the Configuration.
//
// A publish failure is not returned, for the reason advancePackaged states: the
// bytes are already in the store and already fetchable, and failing a completion
// over a manifest attribute would take back a segment that exists. A stale term
// is the realistic cause and the next append surfaces it as the demotion it is.
func (w *Writer) observeBitrate(track api.TrackID, bytes int64) {
	segment := segmentDuration(w.grid)

	w.mu.Lock()
	running := w.measured[track]
	if running == nil {
		running = &trackBitrate{}
		w.measured[track] = running
	}
	running.observe(bytes, segment)
	peak, average := running.peak, running.average(segment)
	publisher, scope := w.checkpoints, w.scope
	w.mu.Unlock()

	if publisher != nil && peak > 0 {
		_ = publisher.PublishBitrate(scope, track, peak, average)
	}
}

// segmentDuration is the grid's d as a wall-clock duration: what a manifest
// states as EXTINF and as @duration, and therefore what a bit rate is measured
// against.
func segmentDuration(grid api.GridConfig) time.Duration {
	if grid.Timescale <= 0 || grid.SegmentDuration <= 0 {
		return 0
	}
	return timing.SegmentDuration(grid)
}

// openingState is the state a Configuration opens in, defaulting to LIVE.
func openingState(state api.ChannelState) api.ChannelState {
	if state == "" {
		return monitor.ChannelLive
	}
	return state
}

// PublishState records the channel's content condition changing.
//
// It is here rather than on the packager or the sink because this writer is what
// appends the rows a channel's history is regenerated from, and the opening
// StateChange is already one of them. A state a metric knew and the log did not
// would leave a view service reading the archive unable to say a channel was ever
// degraded — which is exactly the span someone reading the log afterwards is
// looking for.
//
// It is not part of api.OutputWriter. The frozen surface has no state verb, and it
// does not need one: a state change is a channel-level fact rather than a
// protocol-shape decision, so nothing on the read side has to know it happened to
// render a manifest.
func (w *Writer) PublishState(state api.ChannelState) error {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.closed {
		return nil
	}
	return w.record(api.StateChange{
		ChannelID: w.channel,
		State:     state,
		Changed:   w.clk.Now(),
	})
}

// PublishFiller records the channel switching between its two producers: the
// generator taking a track over (GEN-4) and the ingest taking it back.
//
// The instant is the caller's rather than a clock reading, because both rows
// name a *grid boundary* — the first position slate filled, and the position
// after the last one it filled. A follower replaying the log regenerates the
// span from those two numbers (ARC-3), and a clock reading would put the span's
// edges a fraction of a segment away from any position it could regenerate.
//
// The ConfigID is this writer's, which is what makes a filler span belong to one
// Configuration: a reconfiguration that interrupts a fill closes the span here
// and the next Configuration opens its own, so no row ever spans two grids.
//
// Opening, tracks names the tracks the generator takes over, which is what
// bounds a read's regeneration to them (dev-566). A call made while the span is
// already open is a track joining it, and is recorded the same way: a further
// FillerOpened naming the joining tracks, which a reader adds to the open span
// without moving its start (api.FillerOpened's Tracks says so). Closing with
// no tracks closes the span for every track at once; closing with tracks is
// those tracks leaving a span that stays open for the others, which ends their
// part of it for a read (api.FillerClosed's Tracks, dev-664).
//
// It is not part of api.OutputWriter, for the reason PublishState is not: which
// producer is on air is a channel-level fact rather than a protocol-shape
// decision, and nothing on the read side has to know it to render a manifest.
func (w *Writer) PublishFiller(filling bool, at time.Time, tracks ...api.TrackID) error {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.closed {
		return nil
	}
	if filling {
		return w.record(api.FillerOpened{ConfigID: w.configID, From: at, Tracks: tracks})
	}
	return w.record(api.FillerClosed{ConfigID: w.configID, To: at, Tracks: tracks})
}

// fillerMarker is the store's half of keeping slate out of the durable tiers,
// declared here rather than imported: the frozen api.SegmentWriteSession has no
// filler verb and must not grow one, so the concrete hot tier carries the
// method and this package names the slice of it that it calls. internal/store's
// filler.go argues why the mark is a position rather than a scope, and
// origin_test asserts that the real store still answers to this name.
//
// A store that does not implement it keeps every position, which is the honest
// behaviour for a tier that was never told which ones were generated — a
// write-only archive adapter, or a test double.
type fillerMarker interface {
	MarkFiller(track api.TrackID, seg int64)
}

// MarkFiller declares that a grid position about to be written carries
// generated slate, so the durable tiers refuse it (ARC-2) and a read of
// the span regenerates it from the Configuration instead (ARC-3).
//
// It returns nothing, for the reason internal/store's MarkFiller does: the mark
// describes a segment that does not exist yet, and a channel whose input has
// just died is not helped by a fill that fails because a store declined to be
// told something.
func (w *Writer) MarkFiller(track api.TrackID, seg int64) {
	if marker, marks := w.segments.(fillerMarker); marks {
		marker.MarkFiller(track, seg)
	}
}

// RecordMissing appends a span the packager's deadline backstop could not
// produce.
//
// It is not part of api.OutputWriter, for the same reason PublishState is not:
// the frozen writer interface decides protocol shape, and a missing span is a
// channel-level fact about the packaging rather than a decision any protocol
// makes. internal/packager depends on this structurally, through the narrow
// MissingRecorder interface it declares for itself.
func (w *Writer) RecordMissing(event api.SegmentsMissing) error {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.closed {
		return nil
	}
	return w.record(event)
}

// unwrittenSource is a store session that hands over the positions its ring let
// go of that no lower tier holds (internal/store's session, dev-2523).
type unwrittenSource interface {
	Unwritten() []store.Unwritten
}

// recordUnwritten logs each run the store's ring let go of unwritten as a
// closed missing span the volume did not keep, two rows as adoptedHoles states
// one: nothing serves those positions now (dev-2523). The store hands a run over
// once, so a span whose rows do not append is lost: it is logged, and a later
// process lists those positions with no gap mark.
func (w *Writer) recordUnwritten() {
	source, hands := w.segments.(unwrittenSource)
	if !hands {
		return
	}
	runs := source.Unwritten()
	if len(runs) == 0 {
		return
	}
	at := w.clk.Now()
	for _, run := range runs {
		span := unkept(run, at)
		if err := w.recordClosed(span); err != nil && w.log != nil {
			w.log.Warn("a missing span for positions the volume did not keep could not be appended to the "+
				"timeline; it is not tried again, so a later process lists them with no gap mark",
				"configID", span.ConfigID, "track", span.Track, "from", span.From, "to", span.To, "error", err)
		}
	}
}

// unkept is run as a missing span the volume did not keep, detected at.
func unkept(run store.Unwritten, at time.Time) api.SegmentsMissing {
	return api.SegmentsMissing{ConfigID: run.Track.ConfigID, Track: run.Track.Track, From: run.From, To: run.To,
		Detected: at, Unkept: true}
}

// MarkUnwritten logs each run as recordUnwritten does, two rows of a closed
// span the volume did not keep, through an append session of its own per run:
// the runs a process's last commit leaves, the drain's seal or a takeover's,
// which no writer of its own is left to record (dev-2576). Its scope's term is a
// writer's, unset (internal/channel's stoppedBetweenConfigurations says why).
// A run whose rows do not append is named in the error; nothing tries it
// again.
func MarkUnwritten(events api.Timeline, runs []store.Unwritten, at time.Time) error {
	var errs []error
	for _, run := range runs {
		session, err := events.OpenAppend(context.Background(),
			api.WriteScope{Channel: run.Track.Channel, ConfigID: run.Track.ConfigID})
		if err == nil {
			span := unkept(run, at)
			err = errors.Join(session.Append(span), session.Append(span), session.Close())
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("%s/%d/%s/%d-%d: %w", run.Track.Channel, run.Track.ConfigID,
				run.Track.Track, run.From, run.To, err))
		}
	}
	return errors.Join(errs...)
}

// recordClosed appends a span's two rows under one hold of the writer's lock.
func (w *Writer) recordClosed(span api.SegmentsMissing) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return nil
	}
	return w.record(span, span)
}

// RecordResolved publishes that the packager's backstop has ruled track's
// positions missing through through (dev-1343); the ones produced are the
// watermark's. It publishes nothing on
// a channel whose writer was not opened Resolved. A failure is not returned,
// for advancePackaged's reason: the ruling stands, and the next append surfaces
// a stale term.
func (w *Writer) RecordResolved(track api.TrackID, through int64) {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.closed || !w.resolved || w.checkpoints == nil {
		return
	}
	_ = w.checkpoints.PublishResolved(w.scope, track, through)
}

// RecordConcealed appends a position the packager completed short of its
// boundary, whatever covered the remainder (GEN-8).
//
// It is here for RecordMissing's reason and shares its posture exactly: the
// frozen writer interface decides protocol shape, and a concealed position is a
// channel-level fact about the packaging rather than a protocol's. No marker
// renders from these rows — a short position is legal in both manifest views —
// but internal/hls does read one number from them: a position concealed short
// is listed at nominal minus the row's shortfall, because EXTINF is the
// segment's duration and the grid's figure advertised a quarter second as 2 s
// (dev-70). It reads the row through timing.Shortfalls and never the bytes, which
// is what keeps the playlist a pure function of the log (ARC-3). This is where
// the fact stops being only a counter.
func (w *Writer) RecordConcealed(event api.SegmentConcealed) error {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.closed {
		return nil
	}
	return w.record(event)
}

// RecordPDT appends a pulled input's PDT transition, an api.PDTOffsetChanged
// or an api.PDTMissing (dev-1249), for RecordMissing's reason: it is a
// channel-level fact the frozen writer interface has no verb for.
func (w *Writer) RecordPDT(event api.TimelineEvent) error {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.closed {
		return nil
	}
	return w.record(event)
}

// RecordCue appends an SCTE-35 cue of the input, for RecordMissing's reason.
func (w *Writer) RecordCue(event api.SpliceCue) error {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.closed {
		return nil
	}
	return w.record(event)
}

// RecordDrift appends an open Interval's drift read again, an
// api.IntervalDriftMeasured (dev-2260), for RecordMissing's reason.
func (w *Writer) RecordDrift(event api.IntervalDriftMeasured) error {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.closed {
		return nil
	}
	return w.record(event)
}

// RecordProgramme appends the Programme on air now, unless the log already
// holds a row for it (DEMUX-12, dev-1293). Only the Programme on air: one that
// started and ended while the channel was not writing gets no row, since no
// media covers it, and one not yet started is never appended ahead of its From
// (dev-1291, dev-1293). The row is stamped at its From, through this generation's
// fenced appender, so a superseded term's append is refused with
// api.ErrStaleTerm (HA-3).
//
// The schedule answers from its last good read and never reads its file here
// or in open, whatever lock the caller holds: its file is read by its poll loop
// alone, so no segment completion waits on a read (dev-1402).
func (w *Writer) RecordProgramme() error {
	now := w.onAir(w.clk.Now())

	w.mu.Lock()
	defer w.mu.Unlock()

	if w.closed {
		return nil
	}
	return w.recordProgramme(now)
}

// onAir is the Programme the schedule has on air at at, or nil.
func (w *Writer) onAir(at time.Time) *api.ProgrammeEntry {
	if w.schedule == nil {
		return nil
	}
	now, _ := w.schedule.NowNext(at)
	return now
}

// recordProgramme appends now unless it is nil or already recorded. The
// caller must hold w.mu.
func (w *Writer) recordProgramme(now *api.ProgrammeEntry) error {
	if now == nil || w.recorded[now.ProgrammeID] {
		return nil
	}
	if err := w.record(*now); err != nil {
		return err
	}
	w.recorded[now.ProgrammeID] = true
	if w.journal != nil {
		w.journal(*now)
	}
	return nil
}

// record appends events to the timeline in the caller's order.
//
// The caller must hold w.mu, so the appended order is the recorded order.
func (w *Writer) record(events ...api.TimelineEvent) error {
	for _, event := range events {
		if err := w.events.Append(event); err != nil {
			return err
		}
	}
	return nil
}

// Configuration is the api.ConfigurationOpened this writer recorded when it
// opened: the ConfigID, the grid, the sorted track set, the sorted init refs
// with their parameter sets, the classification policy, and the instant.
//
// It exists for one caller — internal/channel persisting it as the resumption
// record beside segdir, so a restarted node can tell its own declaration
// continuing from a declaration it has no history of (dev-116). Handing back the
// event rather than the parts is what makes that record and the log the same
// statement: api.TimingLockAt over the decoded record yields exactly the lock
// the in-process projection yields over this row, so the restart runs the
// comparison itself rather than a copy of it.
//
// The event is complete before NewWriter returns, so a caller holding a writer
// holds an answer; the zero value would mean open() never ran, which is a
// writer that does not exist.
func (w *Writer) Configuration() api.ConfigurationOpened {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.configuration
}

// WriteInit stores a later init version for a track within this Configuration
// (TIME-6). The version is the caller's: an init that changes in a way that needs
// a new grid is a new Configuration and therefore a new writer.
func (w *Writer) WriteInit(track api.TrackID, version int, data []byte) error {
	if err := w.segments.PutInit(track, version, data); err != nil {
		return fmt.Errorf("output: storing init v%d for %s/%s: %w", version, w.channel, track, err)
	}

	w.mu.Lock()
	defer w.mu.Unlock()
	existing := w.inits[track]
	existing.Track, existing.Version = track, version
	w.inits[track] = existing
	return nil
}

// BeginSegment opens a segment for appending.
//
// It does not advance the watermark, and finding out why cost a live run. This
// call creates nothing: the store's segment comes into existence on the first
// AppendChunk, so between the two the position is a 404. Advertising it in
// between put a bare 404 in the playlist in *healthy* operation — the failure the
// watermark exists to prevent, introduced by the watermark itself. See
// segmentWriter.Append, which is where a position genuinely becomes fetchable.
func (w *Writer) BeginSegment(track api.TrackID, seg int64) (api.SegmentWriter, error) {
	return &segmentWriter{session: w.segments, writer: w, track: track, seg: seg}, nil
}

// StartInterval closes the open Interval and opens the boundary's. Both are appends:
// the span that ended keeps its opening row, which is what makes the log replayable
// (HA-4).
func (w *Writer) StartInterval(boundary api.IntervalBoundary) error {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.closed {
		return errors.New("output: the writer is closed")
	}

	// The boundary's instant is the grid boundary its anchor snapped to, and a
	// re-anchor inside the first cell after this writer opened snaps to a
	// boundary *before* the ConfigurationOpened that owns it was stamped — the
	// Configuration is stamped at the clock reading it was recorded at, which
	// is somewhere inside that cell, and the snapped instant is the cell's
	// start. Every projection orders the log by instant (api.TimingLockAt over
	// eventsBefore, the timeline's QueryChannel), so left as it was that row
	// sorted ahead of its own Configuration and the projection read an Interval
	// opening under a Configuration not yet in force: every manifest for the
	// channel answered 500 for the life of the process while the channel
	// reported healthy (dev-222).
	//
	// So the stamp is floored at the instant this namespace opened. It is the
	// *stamp* and nothing else: the Anchor still says where the content changed,
	// and the Anchor is the field every renderer reads (timing.AnchoredAt,
	// internal/hls's discontinuities) — the stamp only orders the log. Floored
	// rows tie with the opening rows, and a tie keeps append order, which is
	// what the stable sorts at both ends are for.
	at := boundary.At
	if at.Before(w.opened) {
		at = w.opened
	}

	err := w.record(
		api.IntervalClosed{
			ConfigID:   w.configID,
			IntervalID: w.interval,
			Reason:     boundary.Reason,
			Closed:     at,
		},
		api.IntervalOpened{
			ConfigID:     w.configID,
			IntervalID:   boundary.IntervalID,
			Anchor:       boundary.Anchor,
			Opened:       at,
			PeriodPolicy: w.periodPolicy(),
			Drift:        boundary.Drift,
		},
	)
	if err != nil {
		return err
	}

	w.interval = boundary.IntervalID
	return nil
}

// periodPolicy is the policy the Interval opening now records. The default is
// recorded as empty, which every reader takes as api.PeriodPerConfiguration,
// so a channel on the default writes the rows it wrote before the field
// existed, byte for byte.
func (w *Writer) periodPolicy() string {
	if w.policy != nil {
		if policy := w.policy(w.channel); policy != api.PeriodPerConfiguration {
			return policy
		}
	}
	return ""
}

// RemoveSegment drops a segment from the store. The $Number$ manifest lists no
// segments, so there is nothing to remove it from as well: a client that asks for
// an evicted number gets a 404 and falls back, which is ADR-0012's mechanism.
func (w *Writer) RemoveSegment(track api.TrackID, seg int64) error {
	return w.segments.RemoveSegment(track, seg)
}

// Manifest is the frozen api.OutputWriter verb, and this writer declines it:
// the origin is the sole production render path — "serving live channels from
// the writer and archived ones from a projection was rejected outright" (this
// package's charter) — so a second, writer-side assembly of the same document
// would be one more copy of the events and watermarks kept only to disagree.
func (w *Writer) Manifest(api.Protocol, int64) ([]byte, string, error) {
	return nil, "", api.ErrNoRenderer
}

// Close records the Configuration ending and releases both sessions.
//
// A demotion on the way out is not reported: a writer that has been fenced cannot
// append its own closing rows, and surfacing that as a close failure would make
// every demotion look like two faults instead of one.
func (w *Writer) Close() error {
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return nil
	}
	w.closed = true

	at := w.clk.Now()
	appendErr := w.record(
		api.IntervalClosed{
			ConfigID:   w.configID,
			IntervalID: w.interval,
			Reason:     api.IntervalChannelStopped,
			Closed:     at,
		},
		api.StateChange{
			ChannelID: w.channel,
			State:     monitor.ChannelStopped,
			Changed:   at,
		},
	)
	w.mu.Unlock()

	if errors.Is(appendErr, api.ErrStaleTerm) {
		appendErr = nil
	}
	return errors.Join(appendErr, w.events.Close(), w.segments.Close())
}

// Abandon releases both sessions and records nothing, which is what a SIGKILL
// leaves: the open Interval stays open and the segments still open are
// abandoned, so none of them reaches a pack. A drain that ran out of time ends a
// channel this way (dev-2318), so the next process holds the position it was
// building as missing (internal/channel's killedBuilding) rather than serving it
// half-built (dev-2315).
func (w *Writer) Abandon() error {
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return nil
	}
	w.closed = true
	w.mu.Unlock()
	return errors.Join(w.events.Close(), w.segments.Close())
}

// CloseForReconfigure ends this writer's Configuration the way ADR-0004 says a
// reconfiguration ends one: the open Interval closes with Reason
// IntervalReconfigured rather than IntervalChannelStopped, and no StateChange
// is appended at all — the channel is not stopping, it is continuing under a
// new ConfigID the caller is about to open, and a StateChange to STOPPED
// followed immediately by one back to LIVE would record a transition that
// never happened.
//
// It is not part of api.OutputWriter, for the same reason PublishState and
// RecordMissing are not: the frozen writer interface has no verb for "this
// Configuration is ending because a new one is starting", and internal/channel
// — the one caller that can tell a reconfiguration apart from a channel
// stopping — depends on this concrete method rather than on the interface.
func (w *Writer) CloseForReconfigure() error {
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return nil
	}
	w.closed = true

	appendErr := w.record(api.IntervalClosed{
		ConfigID:   w.configID,
		IntervalID: w.interval,
		Reason:     api.IntervalReconfigured,
		Closed:     w.clk.Now(),
	})
	w.mu.Unlock()

	if errors.Is(appendErr, api.ErrStaleTerm) {
		appendErr = nil
	}
	return errors.Join(appendErr, w.events.Close(), w.segments.Close())
}

// segmentWriter is one segment being written through the store session.
type segmentWriter struct {
	session api.SegmentWriteSession
	writer  *Writer
	track   api.TrackID
	seg     int64

	// bytes is what this segment has weighed so far. It is counted here because
	// this is the one place the whole segment passes through as bytes: the store
	// concatenates the chunks, so this sum is the size a client will fetch and
	// the size a validator will divide by. Nothing else on the write path knows
	// it — the packager knows samples, and the store knows a growing buffer it
	// never reports the length of.
	bytes int64
}

var _ api.SegmentWriter = (*segmentWriter)(nil)

// Append writes a chunk and, once the store has taken one, advances the track's
// packaged-through watermark to this position.
//
// This is the instant a grid position becomes fetchable: the segment now exists,
// and a reader at the live edge gets its bytes and blocks for the rest rather than
// a 404 (OUT-7, OUT-3). Advancing here rather than on Complete is what keeps the
// watermark from costing live latency, and the reason is ADR-0002's snap residual
// — the anchor is snapped down to a grid boundary, so a segment's units finish
// arriving up to a whole d after its nominal wall-clock end, measured live at
// 1.02 s into each 2 s cell on the baseline feed. A watermark counting only
// completions sits one position behind the predictive edge for that fraction of
// every cell, which is the "drop the upper bound by one d" cost this design exists
// to avoid, arriving indirectly and varying with wherever the anchor snapped.
//
// The advance is monotonic, so every chunk after the first is a no-op.
func (s *segmentWriter) Append(chunk []byte) error {
	err := s.session.AppendChunk(s.track, s.seg, chunk)
	s.writer.recordUnwritten()
	if err != nil {
		return err
	}
	s.bytes += int64(len(chunk))
	s.writer.advancePackaged(s.track, s.seg)
	return nil
}

// Complete hands the segment to the store and restates the watermark.
//
// Append has already advanced it to this position for any segment that carried
// bytes, so this is ordinarily a no-op. It is here for the one segment that does
// not: a position the deadline backstop completes having never flushed a chunk.
func (s *segmentWriter) Complete() error {
	if err := s.session.CompleteSegment(s.track, s.seg); err != nil {
		return err
	}
	s.writer.advancePackaged(s.track, s.seg)
	// After the store has taken it, and only here: a segment's bit rate is a
	// statement about the whole segment, so a refused completion must not weigh
	// one and a chunk must not weigh a fraction of one. A segment that carried no
	// bytes — the deadline backstop completing a position that never flushed — is
	// no measurement at all, which observe() drops rather than counts as a zero.
	s.writer.observeBitrate(s.track, s.bytes)
	// The segment is stored whatever the schedule's row does, so a failed
	// append fails nothing here: the Programme stays unrecorded and the next
	// segment tries again, and a stale term surfaces on the next append that
	// reports one. The failure is logged once per kind (dev-1422).
	if err := s.writer.RecordProgramme(); err != nil {
		s.writer.warnProgramme(err)
	}
	return nil
}

// warnProgramme logs a failed Programme append once per kind of failure for the
// writer's life, a superseded term or any other: the append is tried again after
// every segment, so a line per try would be one per segment (dev-1422).
func (w *Writer) warnProgramme(err error) {
	warned := &w.appendWarned
	if errors.Is(err, api.ErrStaleTerm) {
		warned = &w.staleWarned
	}
	if warned.CompareAndSwap(false, true) && w.log != nil {
		w.log.Warn("a Programme row could not be appended to the timeline; it is tried again after each segment",
			"error", err)
	}
}
