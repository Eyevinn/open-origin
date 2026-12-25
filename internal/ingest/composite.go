package ingest

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Eyevinn/open-origin/internal/demux"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// The composite source: one ingest-and-demux branch per input, merged into the
// single access-unit stream internal/hub already supervises.
//
// The fan-in is real — an M1 channel binds N single-program transport streams, each
// with its own program information and its own parser state — but it is not the
// hub's business. api.MediaUnit is the only currency on a hub edge and it is an
// access unit; raw transport packets do not fit it, so a hub-level demux transform
// would have to smuggle transport bytes through Payload. The demux belongs on the
// source side of the merge, and internal/hub comes out of this phase unchanged.
//
// Every edge has exactly one owner, which is what the receive-only channel types in
// internal/hub exist to enforce one level up. A branch owns the access-unit channel
// it sends on and can die and redial without touching anything shared; the merge
// goroutine owns the source's output and is the only thing that closes it. Sharing
// one output across N senders was rejected because close would then belong to no
// branch.
//
// This is also where NFR-3's two policies get physical homes. The bounded reorder
// window and the dropped-unit accounting are inside a branch, where loss is
// permitted; the merge is the trunk edge, where it is not. The two edges are
// reported under two labels for that reason: on the branch edge a non-zero drop
// count is ordinary operation on a lossy network, and on the trunk edge it is an
// assertion that nothing in merge can discard a unit.
//
// The goroutine budget per channel is 4N+1, and it is the same for both producer
// shapes: per input, a producer loop and a heartbeat inside the branch, and a
// unit forwarder and an event relay inside the merge; plus one that outlives
// them all, which runs the merge, closes the trunk output, and closes the
// source's event channel once every relay has stopped.
//
// A standby input is an ordinary input, so it is +4 and the arithmetic is
// unchanged (ING-13). That is also the honest answer to what hot/standby costs:
// one socket, one reorder window, one demux session and one jitter estimator,
// paid continuously so that a failover is a decision and not a connection
// setup. The arbiter that decides between the legs adds no goroutine at all —
// it runs on the forwarders and the relays that are already there, under one
// mutex (redundancy.go).
//
// It was 3N+2 before the branch became an api.IngestSource. The frozen contract
// says Start closes both of its channels when it stops for any reason, so a
// branch owns its event channel instead of sharing the source's — which buys a
// relay per branch and gives back the single closer. That is the whole of the
// arithmetic, and it is per input rather than per channel: it is paid once by a
// single-input channel and three times by a ladder.
//
// A door-based transport (#156, #157, #158) adds nothing here. A listener's
// accept loop belongs to the node and not to a branch, so a branch that reads a
// connection somebody else accepted still costs these four.
//
// All of them return before Start's channels close, which is what internal/hub's
// leak check holds them to.

// InputSpec is one input: where to read it and what it contributes.
type InputSpec struct {
	// Name is the operator's key for this input, for the log and for SourceInfo.
	Name string

	Address Address

	// Tracks is the declared track set this input carries.
	Tracks []demux.TrackBinding

	// Standby is whether this input is the passive half of a hot/standby pair
	// (ING-13, m3-contribution AD-5). A standby is an ordinary branch — bound,
	// demuxed and metered continuously — and the only thing its role changes is
	// whether merge forwards what it produces.
	Standby bool

	// Limits bounds the demuxer's allocations for this input.
	Limits demux.Limits

	// Timescale is the timescale this input's timestamps arrive counted in,
	// which is a property of the transport and not of the stream: 90 kHz for
	// the transport-stream readers, milliseconds for an eRTMP publisher. It is
	// filled from SourceTimescale by whoever builds the spec and is never an
	// operator's field — a document that could declare it would be a document
	// able to tell the stage that a 90 kHz feed counts in milliseconds.
	//
	// internal/channel carries it to timing.StageOptions.SourceTimescale. The
	// stage holds one value for the whole channel, so a channel whose inputs
	// disagree is refused at load (see timescale.go).
	Timescale int64

	// InheritedTimeline says the channel this input feeds takes its grid
	// position from the media's own timestamps rather than estimating one from
	// arrival: the translated form of `anchorSource: cmaf-ingest-tfdt`, and the
	// same fact timing.StageOptions.InheritedTimeline carries (ING-14,
	// ADR-0002). It is what Describe answers api.SourceInfo.TimelineInherited
	// from.
	//
	// It is the channel's anchor rather than this input's transport, which is
	// the whole of #248: the two are different questions, and the transport
	// answered the wrong one on every cmaf-ingest input of a channel that
	// declared no anchor — the default one.
	//
	// It is a channel fact carried per input for Timescale's reason: the branch
	// is what reads it, the one place an InputSpec is built is the one place it
	// is derived, and a description built from the same specs as the running
	// source cannot disagree with it. It is never the operator's field either —
	// the operator declares `anchorSource`, and the loader refuses the branches
	// this build does not implement.
	InheritedTimeline bool

	// Renditions is each track's rendition substring, for an hls-pull input
	// (ING-15): a track binds to the rendition whose URI contains it.
	Renditions map[api.TrackID]string

	// PlaylistEntries is the most segments an hls-pull input's media playlist
	// may list: the channel's window over its d, plus the three of the
	// live-edge rule (the user's bound, #1248), with d the loader's 1 s floor
	// while the source's is unread. Zero bounds nothing.
	PlaylistEntries int

	// PlaylistD is the channel's d, or zero while the first read has not read
	// it, so a refusal can name the window that would admit what a playlist
	// lists (#2362).
	PlaylistD time.Duration
}

// CompositeOptions are what a channel's source is built from.
type CompositeOptions struct {
	// Channel names the channel, for the log.
	Channel api.ChannelID

	// Inputs are the single-program transport streams to bind. An empty set is
	// legal and produces a source that carries nothing: a node whose channels have
	// no inputs yet is a node being set up, and a channel that reported otherwise
	// would be one that looked alive and carried nothing.
	Inputs []InputSpec

	// Clock stamps arrival instants and paces the heartbeat and the redial. It is
	// a Scheduler rather than a Clock because a branch waits.
	Clock timing.Scheduler

	// Heartbeat is the cadence a branch reports liveness at (ING-8, MEDIA-2).
	Heartbeat time.Duration

	// Report receives the per-edge SLIs. Nil reports nothing.
	Report Reporter

	// Refusals receives the one fact a transport-stream input shares with the
	// doors that answer a connection: a codec this build does not package
	// (#191). It is the node-level counter and not Report, because
	// open_origin_ingest_refusals_total is a door's series rather than a
	// channel's — the reason monitor.Health carries DoorRefused and
	// monitor.Reporter does not.
	//
	// Nil counts nothing, which is what a test that only cares about the
	// dropped track wants.
	Refusals DoorReporter

	// Edge is the label the ingest-to-demux edge is reported under. It is handed
	// down rather than named here so this package and internal/monitor have one
	// vocabulary instead of two.
	Edge string

	// TrunkEdge is the label the merge point is reported under — the edge below
	// the branches, where NFR-3 forbids dropping. It is a second label rather
	// than a second Reporter because the asymmetry is the whole point: the two
	// edges have opposite loss policies and one interface reports both, so a
	// dashboard compares them without joining two metric families.
	//
	// Empty reports nothing about the trunk, which is what a test that only cares
	// about a branch wants.
	TrunkEdge string

	// Redundancy is the hot/standby group's policy (ING-13). Its zero value is
	// no redundancy, and a channel that declared no standby builds no arbiter
	// whatever this says.
	Redundancy Redundancy

	// Logger is where a branch's transport events go. Nil discards.
	Logger *slog.Logger

	// SegmentDuration is the channel's grid d, and it is set only for a channel
	// whose anchor is the encoder's own timeline (ING-14, m3-contribution AD-6).
	//
	// A door that knows d can check that a fragment boundary lands on the grid,
	// and that is the one thing an inherited timeline needs of its encoder that
	// nothing downstream can check for it: the position is tfdt / d, so a
	// boundary between two positions is a fragment no anchor can place, and
	// re-fragmenting it here would be re-timing (PKG-6). The refusal therefore
	// belongs where the bytes are — named, counted, the fragment dropped and the
	// channel still running.
	//
	// Zero states no grid, which is every arrival-time channel and every
	// transport that carries no fragment boundaries at all: nothing is checked,
	// an off-grid boundary costs such a channel nothing, and its anchor is
	// snapped from an arrival instant as it always was.
	SegmentDuration time.Duration

	// Timescale is the Configuration's own timescale, which SegmentDuration is
	// restated through. d reaches a door in the timescale that door delivers in,
	// derived from the grid the stage actually builds by the same
	// timing.TrackSegmentDuration the anchor and PKG-6's check read — so a
	// boundary a door accepts is one the anchor can place, and not a second
	// reading of the operator's duration that could disagree with it.
	//
	// Zero is the same "no grid stated" a zero SegmentDuration is.
	Timescale int64

	// DeadlineBackstop is how many overdue positions the channel's packager
	// resolves at once before it fails the channel
	// (packager.DeadlineBackstop). The CMAF-Ingest door's wall-clock bound on
	// an inherited timeline is derived from it, so the door's refusal fires
	// before the packager's restart loop (wallclockPositions). Zero bounds
	// nothing, so validate refuses it beside a SegmentDuration.
	DeadlineBackstop int64

	// Resumptions is told about every unit a datagram session stamped as the
	// first of its track after a lost session (#471), so the timing stage can
	// tell that stamp from every other discontinuity. Nil tells nothing.
	Resumptions *Resumptions

	// PDT is told every transition an hls-pull input's PDT makes on the
	// hls-program-date-time anchor, for the channel's timeline (#1249). Nil
	// tells nothing.
	PDT *PDTFacts

	// ReferenceVideo is the channel's timing reference track, the timing
	// stage's: the declared reference, else the first video track declared. An
	// hls-pull input on the hls-program-date-time anchor reports each track's
	// move off its own PDT against this one's (#2356). Empty reports none.
	ReferenceVideo api.TrackID
	// moves is the channel's track moves those inputs record, one per start
	// (Composite). Nil reports none.
	moves *trackMoves

	// Frontier is the clock an hls-program-date-time channel judges its
	// positions on, read from its inputs' playlists (#1342): their followers
	// record into it, and the redundancy arbiter judges its legs' silence on it.
	// Nil, every other channel's, is the wall clock.
	Frontier *Frontier

	// Arrivals is the clock a push channel judges its positions on while
	// input waits in a socket's queue (#2265): its datagram sockets report
	// into it. Nil reads the wall clock.
	Arrivals *Arrivals
}

// gridTicks is the channel's d in the timescale an input delivers in, or zero
// when the channel stated no grid.
//
// It errors rather than rounding, for InheritTimeline's reason: a d that is not
// a whole number of a door's ticks makes tfdt / d a rounded position, and two
// nodes rounding the same way is not determinism.
func (o CompositeOptions) gridTicks(timescale int64) (int64, error) {
	if o.SegmentDuration <= 0 || o.Timescale <= 0 || timescale <= 0 {
		return 0, nil
	}
	return timing.TrackSegmentDuration(api.GridConfig{
		Timescale:       o.Timescale,
		SegmentDuration: timing.TicksIn(o.SegmentDuration, o.Timescale),
	}, timescale)
}

// eventBuffer is how many transport events the source holds before it starts
// dropping the oldest. A branch reports a handful per redial; a consumer that has
// not read them is a reason to keep reading the socket, not to stop.
const eventBuffer = 64

// redialDelay is how long a branch waits before rebinding after a failure. It
// is flat rather than exponential: a lost multicast group comes back when the
// network does, and backing off would add latency to a recovery this process
// does not control. The supervisor's exponential policy is for faults in this
// process; this is not one.
//
// It is also what holds a streaming door's source to its BytesPerSecond across
// reconnects (#793). A connection starts with a full bucket, so a source the
// door cuts on its rate earns one burst per reconnect, and the streaming doors'
// burst is one second (Limits.Burst): a redial no shorter than that keeps the
// loop at its average (1.05x on Enhanced RTMP, 1.02x on SRT, measured), and a
// 250 ms one let it deliver 4.08x and 2.45x. A test holds the two together:
// TestTheRedialDelayIsNoShorterThanAStreamingDoorsBurst.
const redialDelay = time.Second

// Describe is what one declared input says about itself: the transport it is on,
// the routing key or address it reads from, the tracks it expects, and whether
// its channel reads the grid from the media or estimates one from arrival
// (ING-14).
//
// It builds that input's source and asks it, rather than re-deriving the answer
// from the InputSpec. The derivation is the same three lines either way today,
// and that is exactly why the asking matters: api.IngestSource.Describe is the
// interface's own answer to "what are you", a transport that learns to answer it
// differently answers it once, and a surface that read the spec instead would be
// a second opinion nothing keeps in step. Nothing is started — Describe is valid
// before Start by contract, and the source built here is dropped.
//
// The error is the registry's: a transport this build has no reader for. A
// document that declared one is refused at load ("declared, not built"), so a
// caller that has a ChannelConfig in hand cannot reach it.
func Describe(o CompositeOptions, input InputSpec) (api.SourceInfo, error) {
	source, err := newSource(o, input, nil)
	if err != nil {
		return api.SourceInfo{}, err
	}
	return source.Describe(), nil
}

// Composite returns the channel's source: the merge of one api.IngestSource per
// declared input.
//
// The signature is written out rather than named hub.Source, and the reason
// stated here for two milestones was wrong — nothing in internal/hub's
// non-test code imports this package, so there is no cycle to avoid. The real
// reason is the other direction: internal/channel is what assigns this to a
// hub.Source (stages.go), Go's assignability rules make the two the same
// function type at that call site, and naming hub.Source here would make this
// package import internal/hub to describe its own return value.
//
// It stays a function and not an api.IngestSource. The hub consumes this shape
// (pipeline.go), the branches behind it are each an api.IngestSource, and
// nothing in internal/hub changes because the seam landed one level down.
func Composite(o CompositeOptions) func(context.Context) (<-chan api.MediaUnit, <-chan api.SourceEvent, error) {
	return func(ctx context.Context) (<-chan api.MediaUnit, <-chan api.SourceEvent, error) {
		if err := o.validate(); err != nil {
			return nil, nil, err
		}

		log := o.Logger
		if log == nil {
			log = slog.New(slog.DiscardHandler)
		}
		log = log.With("channel", string(o.Channel))

		units := make(chan api.MediaUnit)
		events := make(chan api.SourceEvent, eventBuffer)

		// The arbiter, once built, for the inputs' PDT views (withPDTOf).
		var arbitrating atomic.Pointer[arbiter]
		branches := o.branches(&arbitrating)
		legs := make([]leg, 0, len(o.Inputs))
		for i, input := range o.Inputs {
			// One api.IngestSource per input, from the transport's own
			// constructor. Composite consumes each one through exactly the
			// channels the interface hands out, which is what keeps the merge
			// honest: there is no privileged path a branch this package
			// happens to have written could take.
			source, err := newSource(branches[i], input, log)
			if err != nil {
				return nil, nil, err
			}
			from, err := source.Start(ctx)
			if err != nil {
				return nil, nil, err
			}
			legs = append(legs, leg{
				source: source,
				units:  from,
				events: source.Events(),
				name:   input.Name,
				log:    log.With("input", input.Name),
				door:   doorEdge(input.Address.Transport),
			})
		}

		// The arbiter is built here rather than inside merge because this is
		// where the declared roles and the source's own event channel both
		// are, and it is nil for every channel that declared no standby — see
		// newArbiter. It is driven from the merge's forwarders and the relays
		// below, which is where a unit and an event arrive.
		decide := newArbiter(o, events, log)
		arbitrating.Store(decide)

		// One goroutine owns both of the source's outputs. It runs the merge,
		// closes the trunk output when the last unit forwarder has stopped,
		// and closes the event channel when the last relay has — in that
		// order, because a consumer that has finished the units still wants
		// the SourceLost the branch emitted on its way out.
		go func() {
			defer close(events)

			var relaying sync.WaitGroup
			for _, each := range legs {
				relaying.Add(1)
				go func(l leg) {
					defer relaying.Done()
					relayEvents(l, events, decide)
				}(each)
			}

			func() {
				defer close(units)
				// The whole merge, not only the per-branch forwarders inside
				// it: merge zeroes the trunk gauge after the last forwarder
				// stops, and that call runs here rather than in any
				// forwarder's guard. A panic on this goroutine would take the
				// node down with close(units) already deferred — the tidiest
				// possible crash (guard.go).
				if err := guarded("the merge for "+string(o.Channel), func() {
					merge(ctx, legs, units, report{to: o.Report}, o.TrunkEdge, decide)
				}); err != nil {
					log.Error("the merge stopped", "error", err)
				}
			}()
			relaying.Wait()
		}()

		return units, events, nil
	}
}

// branches is o as each input's branch is built with on one start: its own
// PDT view (withPDTOf), and one track moves the start's branches all share, so a
// track reads against the reference whichever input carries each (#2356).
func (o CompositeOptions) branches(arbitrating *atomic.Pointer[arbiter]) []CompositeOptions {
	moves := &trackMoves{}
	branches := make([]CompositeOptions, len(o.Inputs))
	for i, input := range o.Inputs {
		branches[i] = o.withPDTOf(input, arbitrating)
		branches[i].moves = moves
	}
	return branches
}

// withPDTOf is o as one input's branch is built with: its PDT is the input's
// view of the channel's facts, which passes a fact on only while the input
// carries the channel, so a hot standby's PDT step or missing PDT, for media
// the channel never carried, is discarded as its units are (N3 of #1307's
// review, #1249). Before the arbiter is built, and on a channel with no
// standby, every input not declared a standby carries it.
//
// Its Frontier is the input's view of the channel's on the same terms: a
// standby's origin, which may stand at another lag, never sets the clock the
// carried media is judged on (#1342). So is its Arrivals: a standby's queue
// never holds the channel's clock back (#2265).
func (o CompositeOptions) withPDTOf(input InputSpec, arbitrating *atomic.Pointer[arbiter]) CompositeOptions {
	carrying := func() bool {
		if decide := arbitrating.Load(); decide != nil {
			return decide.carrying(input.Name)
		}
		return !input.Standby
	}
	if channel := o.PDT; channel != nil {
		o.PDT = &PDTFacts{to: channel, carrying: carrying}
	}
	if channel := o.Frontier; channel != nil {
		o.Frontier = &Frontier{to: channel, carrying: carrying}
	}
	if channel := o.Arrivals; channel != nil {
		o.Arrivals = &Arrivals{to: channel, carrying: carrying}
	}
	return o
}

// leg is one started source as the merge sees it: the two channels
// api.IngestSource handed over, and the two things a guard's message and a log
// line need. Composite holds this and not the implementation, so the merge is
// written against the frozen interface and a transport that ever provides its
// own lifetime is merged by the same code.
type leg struct {
	source api.IngestSource
	units  <-chan api.MediaUnit
	events <-chan api.SourceEvent
	name   string
	log    *slog.Logger
	// door is the edge this leg's transport counts its own drops on (doorEdge).
	door string
}

// relayEvents forwards one source's events onto the composite's channel and
// never waits for one to be taken.
//
// It ranges to completion without the context, which is the frozen ownership
// rule made physical: Start closes what it created, so this returns because the
// source stopped and not because somebody cancelled it. The offer is
// non-blocking for emit's reason — a transport event is a signal, and dropping
// one is preferable to stalling the goroutine that would report the recovery.
// The drop is said once for the reason branch.once exists: a channel being torn
// down produces this line as fast as the relay can write it.
//
// On a redundant pair a leg's Lost, Connected and Reconnected go to the arbiter
// and no further: the pair speaks to the channel with one voice, the arbiter's
// switch and its own Lost and Reconnected (arbiter.voice, #1723). Relayed, a
// standby's flap latched the channel's tracks and filled them while the active
// still carried.
func relayEvents(l leg, events chan<- api.SourceEvent, decide *arbiter) {
	said := false
	for event := range l.events {
		if decide != nil {
			decide.observed(l.name, event)
			switch event.Kind {
			case api.SourceLost, api.SourceConnected, api.SourceReconnected:
				continue
			}
		}
		select {
		case events <- event:
		default:
			if !said {
				said = true
				l.log.Warn("the source's event channel is full; dropping a transport event",
					"kind", string(event.Kind))
			}
		}
	}
}

func (o CompositeOptions) validate() error {
	if o.Clock == nil {
		return errors.New("ingest: a composite source needs a clock")
	}
	if o.Heartbeat <= 0 {
		return fmt.Errorf("ingest: a composite source needs a positive heartbeat, got %v", o.Heartbeat)
	}
	for _, input := range o.Inputs {
		// The registry and not a list of transports: this is the second gate on
		// one fact, the first being the loader's, and both read the same
		// registration so an operator who fixes the first never meets a
		// differently-worded second (registry.go).
		if !Implemented(input.Address.Transport) {
			return fmt.Errorf("ingest: input %s: %s",
				input.Name, UnimplementedTransport(input.Address.Transport))
		}
		if len(input.Tracks) == 0 {
			return fmt.Errorf("ingest: input %s declares no tracks", input.Name)
		}
		// Once, here, rather than per fragment at the door: a channel whose d is
		// not a whole number of this input's ticks can never check a boundary,
		// and the operator hears that at the start with both numbers in it.
		if _, err := o.gridTicks(input.Timescale); err != nil {
			return fmt.Errorf("ingest: input %s: %w", input.Name, err)
		}
	}
	// A zero backstop bounds no first fragment (wallclockPositions), which a
	// started channel must never mean: the channel states its grid and leaves
	// this unset only by a wiring mistake.
	if o.SegmentDuration > 0 && o.DeadlineBackstop <= 0 {
		return errors.New("ingest: a composite source with a grid needs the packager's deadline backstop")
	}
	return nil
}

// branch is one input's whole lifetime: the shared lifecycle around one
// transport, and the access-unit channel it alone owns.
//
// It is the package's one api.IngestSource. Every transport this build reads is
// a branch with a different dial behind it, which is the point of the producer
// seam: the guard, the redial, the heartbeat, the connected/lost edge, the
// arrival meter, the Reporter calls and the once-log are written once.
type branch struct {
	options CompositeOptions
	input   InputSpec
	log     *slog.Logger
	report  report

	// dial opens one session of this branch's transport (seam.go).
	dial dial

	// out is this branch's access-unit stream, and events is its transport
	// events. The branch creates both and is the only thing that closes them,
	// which is the ownership rule the frozen api.IngestSource doc states.
	//
	// They are created here rather than in Start because the same doc says
	// Events is valid before Start — a consumer subscribes without racing the
	// first event, and a channel that did not exist yet could not be handed
	// out. What Start owns is the close, and it closes both on every exit path.
	out    chan api.MediaUnit
	events chan api.SourceEvent

	// starting and stopping make Start once and Close idempotent. Close has to
	// be: it is reached from more than one teardown, and a Close that released
	// a transport twice would be a second failure on the way out.
	starting sync.Once
	stopping sync.Once
	stop     func()

	// bound records that this branch has had a session, so the second one
	// reports SourceReconnected rather than SourceConnected.
	bound bool

	// endCurrent ends the session run is in (endSession).
	ending     sync.Mutex
	endCurrent context.CancelCauseFunc

	said                  map[string]bool
	reportedFormatChanges map[api.TrackID]int

	// reportedUnsupported is how many of the session's dropped codecs have
	// already reached the door counter, so a session polled once per datagram
	// counts each stream once.
	reportedUnsupported int

	// reportedContinuityDrops is how many of the session's continuity-break
	// drops have already reached the edge counter (#2279).
	reportedContinuityDrops int

	// reportedTearDrops is how many of the session's arrival-gap drops have
	// already reached the edge counter (#2286).
	reportedTearDrops int

	// reportedService is the instant of the last SDT forwarded, so a table
	// repeating every two seconds is forwarded once per section rather than once
	// per datagram. The instant is the comparison and not the content: an
	// unchanged SDT re-announced is exactly the freshness evidence a staleness
	// rule reads.
	reportedService time.Time
}

func newBranch(o CompositeOptions, input InputSpec, log *slog.Logger, open dial) *branch {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &branch{
		options:               o,
		input:                 input,
		log:                   log.With("input", input.Name, "address", input.Address.String()),
		report:                report{to: o.Report},
		dial:                  open,
		out:                   make(chan api.MediaUnit),
		events:                make(chan api.SourceEvent, eventBuffer),
		said:                  map[string]bool{},
		reportedFormatChanges: map[api.TrackID]int{},
	}
}

// Start begins producing media, and is the only thing that closes either of this
// source's channels.
//
// The context it derives from is what Close cancels, so a source stops either
// way round: a cancelled pipeline and a Close reach the same two returns.
func (b *branch) Start(ctx context.Context) (<-chan api.MediaUnit, error) {
	err := errors.New("ingest: input " + b.input.Name + " has already been started")
	b.starting.Do(func() {
		err = nil
		ctx, cancel := context.WithCancel(ctx)
		b.stop = cancel

		go func() {
			// Both channels, on every exit path, exactly once: the deferred
			// closes run whether run returned normally, panicked past its own
			// guard, or left because the context ended.
			defer close(b.events)
			defer close(b.out)
			defer cancel()

			var beating sync.WaitGroup
			beating.Add(1)
			go func() {
				defer beating.Done()
				// Guarded here rather than inside beat because there is
				// nothing above it to catch one: run's panics become a
				// SourceLost the branch reports and retries, and this
				// goroutine has no such loop to return into (guard.go).
				if err := guarded("the heartbeat for "+b.input.Name, func() { b.beat(ctx) }); err != nil {
					b.log.Error("the heartbeat stopped", "error", err)
				}
			}()

			b.run(ctx)
			// The heartbeat is still emitting on b.events until it sees the
			// same cancellation, so the closes above wait for it.
			beating.Wait()
		}()
	})
	if err != nil {
		return nil, err
	}
	return b.out, nil
}

// Events reports what happens to this input while it runs. It is valid before
// Start, and it is closed by Start when the branch stops — so a consumer ranges
// it to completion without the context.
func (b *branch) Events() <-chan api.SourceEvent { return b.events }

// Describe is what this input says about itself, for /api/streams and for logs.
//
// Endpoint is Address.endpoint(), which renders per transport and never renders
// a credential: a passphrase and a stream key are #SecretRefs the document points
// at and this struct never sees, and an hls-pull master is its host alone
// (OPS-5).
func (b *branch) Describe() api.SourceInfo {
	tracks := make([]api.TrackID, 0, len(b.input.Tracks))
	for _, track := range b.input.Tracks {
		tracks = append(tracks, track.ID)
	}
	return api.SourceInfo{
		Transport: b.input.Address.Transport,
		Endpoint:  b.input.Address.endpoint(),
		Tracks:    tracks,
		// Whether this node reads the grid or estimates it is decided by the
		// channel's anchor, not by the door the media arrives through
		// (ADR-0002). CMAF-Ingest is the one transport in this build *able* to
		// carry a timeline — its fragments state the position exactly, in the
		// encoder's own timescale — but a cmaf-ingest input on a channel that
		// declared no anchorSource is anchored from arrival like any other, and
		// its timing stage has InheritedTimeline false. Answering from the
		// transport said the opposite of the stage on every such channel, which
		// is the default one, and it cost #233 an investigation (#248).
		//
		// It is still answered from a declaration and not from anything the
		// wire said, which is the invariant the transport reading was there to
		// keep: an anchorSource is static channel configuration, fixed at
		// construction and refused at load if it is not one this build
		// implements, so this is known before the first fragment and does not
		// move while the source runs. A field that became true when a header
		// arrived would make a channel's answer depend on when it was asked;
		// this one cannot.
		//
		// The door's *capability* needs no second field: Transport is rendered
		// beside this on every surface that carries it, and "cmaf-ingest is the
		// transport that can carry a timeline" is a fact about the build that a
		// reader gets from that name alone.
		TimelineInherited: b.input.InheritedTimeline,
	}
}

// Close stops the branch and releases its transport, idempotently.
//
// Idempotence is load-bearing rather than tidy: a Close can be reached from
// more than one teardown, and a second release of a socket is a second failure
// on a path that is already stopping. merge's panic path does not close a
// branch: it ends the branch's session (endSession), because the branch's
// context is live (#1989).
//
// It returns without waiting. A Close that blocked until the read loop returned
// would deadlock against a caller that is also the receiver: the receive is
// what unblocks the branch's send.
func (b *branch) Close() error {
	b.stopping.Do(func() {
		if b.stop != nil {
			b.stop()
		}
	})
	return nil
}

// InputLost is the error a branch's SourceLost carries: the session's own
// failure, unchanged in its text and reachable through errors.Is and errors.As,
// with the declared input it belongs to beside it.
//
// It is for logs. Which input a closed socket belonged to is the event's Input
// field, which LostInput reads (#349, #510): an IngestSource outside this
// package can set a field, and it could never construct this type.
type InputLost struct {
	// Input is the declared input's name, InputSpec.Name.
	Input string

	// Err is the session's own failure.
	Err error
}

func (e *InputLost) Error() string {
	if e.Err == nil {
		return "ingest: input " + e.Input + " went away"
	}
	return e.Err.Error()
}

func (e *InputLost) Unwrap() error { return e.Err }

// LostInput names the declared input a SourceLost came from, which is its
// Input field. It reports false for any other event, and for a SourceLost that
// names no input — a loss of the whole source.
func LostInput(event api.SourceEvent) (string, bool) {
	if event.Kind != api.SourceLost || event.Input == "" {
		return "", false
	}
	return event.Input, true
}

// run binds, reads, and rebinds until the context ends.
//
// A failure here never reaches internal/hub. A lost multicast group is a
// branch-level event: the branch reconnects, the track is missing while it does,
// and the channel continues degraded on its remaining tracks — ADR-0012's
// mid-stream posture, which is not configurable. Had a branch been a hub-visible
// stage, one dropped input would have restarted the whole channel, which is the
// wrong blast radius.
func (b *branch) run(ctx context.Context) {
	for ctx.Err() == nil {
		// Everything downstream of the transport runs inside this call — the
		// producer loop, any reorder window it keeps, and the whole demuxer. It
		// is the surface ING-12 calls adversarial, and it is on the far side of
		// the boundary internal/hub can reach, so the recover that keeps one
		// malformed datagram from taking down every channel on the node is this
		// one (guard.go).
		//
		// A contained panic leaves by the same door a dead socket does: a
		// SourceLost carrying the cause, then a rebind. That is deliberate. The
		// session builds a fresh producer and a fresh demuxer every time, so the
		// state a poison datagram corrupted does not survive into the retry, and
		// a defect that is not input-shaped becomes a once-a-second SourceLost
		// with a stack in the log rather than a silent stop — visible to the
		// heartbeat, the channel state, and the restart policy that already
		// watch this edge.
		current, end := context.WithCancelCause(ctx)
		b.ending.Lock()
		b.endCurrent = end
		b.ending.Unlock()
		err := guard("the "+b.input.Name+" input", func() error { return b.session(ctx, current) })
		// Cleared before the cause is read, so an endSession either lands
		// first and its cause replaces the session's own error, even one the
		// session had already returned (a hang-up racing the panic), or finds no
		// session and says so: its panic is never swallowed by a session already
		// over.
		b.ending.Lock()
		b.endCurrent = nil
		b.ending.Unlock()
		if cause := context.Cause(current); cause != nil && ctx.Err() == nil {
			// endSession ended it, and its cause is what the SourceLost carries.
			err = cause
		}
		end(nil)
		if ctx.Err() != nil {
			return
		}

		b.emit(api.SourceEvent{
			Kind:   api.SourceLost,
			At:     b.options.Clock.Now(),
			Detail: eventDetail(b.input.Address, api.SourceLost),
			Input:  b.input.Name,
			Err:    &InputLost{Input: b.input.Name, Err: err},
		})
		b.log.Warn("the input went away; rebinding", "error", err)

		if !b.wait(ctx, redialDelay) {
			return
		}
		// Everything the far side of a reconnect invalidates is per session and
		// goes away with the producer this one is about to drop: an RTP reorder
		// window whose sequence numbers are a different sender's, the jitter
		// estimator's transit, and the arrival meter's half-open window. What is
		// reset here is what the branch itself keeps — the per-track format
		// change counts and the continuity and arrival-gap drops already
		// counted, which are counts on a demuxer that no longer exists.
		b.reportedFormatChanges = map[api.TrackID]int{}
		b.reportedContinuityDrops = 0
		b.reportedTearDrops = 0
	}
}

// beat reports liveness on the injected scheduler.
//
// It is a goroutine of its own rather than a case in the producer loop because
// that loop is blocked in the kernel: an input that is bound and silent is
// exactly the case the freshness SLI exists to catch, and a heartbeat that only
// fired when a datagram arrived would report nothing at all about it.
func (b *branch) beat(ctx context.Context) {
	ticker := b.options.Clock.NewTicker(b.options.Heartbeat)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.Ticks():
			b.emit(api.SourceEvent{
				Kind:   api.SourceHeartbeat,
				At:     b.options.Clock.Now(),
				Detail: b.input.Address.String(),
			})
		}
	}
}

// wait sleeps on the injected scheduler, so a test scripts the redial rather than
// waiting for it. It reports false when the context ended first.
func (b *branch) wait(ctx context.Context, d time.Duration) bool {
	ticker := b.options.Clock.NewTicker(d)
	defer ticker.Stop()

	select {
	case <-ctx.Done():
		return false
	case <-ticker.Ticks():
		return true
	}
}

// endSession ends the session run is in, so that run reports cause as a
// SourceLost and rebinds, as it does for a session that failed. It is merge's
// door for a panic contained on this branch's trunk-edge forwarder (#1989): the
// branch's context is live, so the chain must not end (SH2), and the session that
// fed the unit is the one thing that is over. A rebind builds a fresh producer
// and demuxer, so the parameter-set epoch the lost unit carried is announced
// again. A call between sessions ends nothing and returns false, so the caller
// still logs the cause: the session that fed the unit had already ended and its
// SourceLost said something else.
func (b *branch) endSession(cause error) bool {
	b.ending.Lock()
	defer b.ending.Unlock()
	if b.endCurrent == nil {
		return false
	}
	b.endCurrent(cause)
	return true
}

// session opens the transport once and produces until it fails, current ends,
// or the context does.
//
// The dial takes the branch's context and not current: a door's routing entry
// is owned by the context that registered it and outlives one session by design
// (ertmpRouter.await), and the session's own close releases what is per session.
func (b *branch) session(ctx, current context.Context) error {
	open, err := b.dial(ctx, b)
	if err != nil {
		return err
	}
	defer func() { _ = open.close() }()

	kind := api.SourceConnected
	if b.bound {
		kind = api.SourceReconnected
	}
	b.bound = true
	b.emit(api.SourceEvent{
		Kind: kind, At: b.options.Clock.Now(), Detail: eventDetail(b.input.Address, kind), Input: b.input.Name,
	})
	b.log.Info("bound the input")

	return b.produce(current, open)
}

// produce is the branch's hot loop: whatever the transport has, out as access
// units.
//
// Producing and forwarding in one goroutine is deliberate. Splitting them would
// buy a queue between two steps that are both cheap, and the parallelism that
// matters is already there: N branches are N goroutines, so one input's parser
// work never delays another's.
func (b *branch) produce(ctx context.Context, open session) error {
	var units []api.MediaUnit
	for {
		if ctx.Err() != nil {
			// A cancelled producer reports no error: the supervisor cancelled
			// the pipeline to stop the channel, and run must not turn that into
			// a SourceLost with a rebind behind it.
			return nil
		}
		units = units[:0]
		if err := open.produce(ctx, &units); err != nil {
			return err
		}
		b.report.QueueDepth(b.options.Edge, open.depth())

		for i, unit := range units {
			select {
			case <-ctx.Done():
				abandon(open, units[i:])
				return nil
			case b.out <- unit:
			}
		}
	}
}

// tailCounter is the optional half of a session or producer that counts the
// tail of a batch a cancelled forward abandoned (#766).
//
// The batch has already left the transport's buffer, so its Close cannot see
// it, and the branch cannot count it either: its own edge is ingest-demux,
// which A10 pages on, and a stop must never page. The transport that buffered
// the units counts them on its own edge; one without the method is unchanged.
type tailCounter interface {
	abandoned(units []api.MediaUnit)
}

// abandon hands a cancelled batch's unforwarded tail back to whichever of the
// session or the producer under it counts one.
func abandon(open session, units []api.MediaUnit) {
	var holder any = open
	if units, ok := open.(*unitSession); ok {
		holder = units.producer
	}
	if counter, ok := holder.(tailCounter); ok {
		counter.abandoned(units)
	}
}

// doorEdge is the edge a transport's door counts its abandoned units on.
func doorEdge(transport string) string {
	switch transport {
	case TransportCMAFIngest:
		return CMAFIngestEdge
	case TransportERTMP:
		return ERTMPIngestEdge
	case TransportHLSPull:
		return HLSPullEdge
	default:
		return TSIngestEdge
	}
}

// TSIngestEdge is the open_origin_dropped_units_total edge the transport-stream
// doors (UDP, RTP and SRT, which share tsSession) count on (#827): the tail of a
// batch a stopping branch demuxed and never forwarded, counted per track, and,
// under track="", a UDP or RTP datagram from an address the input's
// allowSources does not name (#826). It is not ingest-demux, which A10 pages
// on, because a stop must never page and ingest-demux is demux faults only.
// internal/monitor names it in its edge vocabulary from here, so the string is
// spelled once.
const TSIngestEdge = "ts-ingest"

// tsSession wraps one datagram reader in the transport-stream half every
// datagram transport shares: the demux session, built fresh per bind so the
// state a poison datagram corrupted does not survive a redial.
//
// A branch that has bound before is dialling because that session was lost
// (run emits SourceLost before every rebind), so this one owes each declared
// track a discontinuity on its first unit (#471).
func (b *branch) tsSession(reader datagramReader) (session, error) {
	demuxer, err := demux.New(demux.Options{
		Input:  b.input.Name,
		Tracks: b.input.Tracks,
		Limits: b.input.Limits,
		Logger: b.log,
	})
	if err != nil {
		_ = reader.Close()
		return nil, err
	}
	var torn map[api.TrackID]bool
	if b.bound {
		torn = make(map[api.TrackID]bool, len(b.input.Tracks))
		for _, track := range b.input.Tracks {
			torn[track.ID] = true
		}
	}
	return &tsSession{branch: b, reader: reader, demux: demuxer, torn: torn}, nil
}

// abandoned counts on TSIngestEdge the tail of a batch one datagram demuxed
// into and a stopping branch never forwarded (#827). The batch is the branch's
// alone: the reader and the demuxer have let it go, so close counts nothing
// and each unit is counted once.
func (s *tsSession) abandoned(units []api.MediaUnit) {
	s.branch.report.droppedUnits(TSIngestEdge, units)
}

// demuxDatagram feeds one datagram's packets, counting what it could not use.
//
// It is the branch's and not a reader's, because it is what every datagram
// transport does with a payload once it has one: the readers differ in how a
// datagram is obtained and agree completely about what it contains.
func (b *branch) demuxDatagram(
	session *demux.Session, datagram []byte, arrival time.Time, units *[]api.MediaUnit,
) {
	transport, err := packets(datagram)
	if err != nil {
		b.report.Dropped(b.options.Edge, 1)
		b.once("not-transport", "a datagram on this input is not a transport stream", "error", err)
		return
	}
	for _, pkt := range transport {
		if err := session.Feed(pkt, arrival, units); err != nil {
			// One bad packet is one bad packet. A corrupt feed degrades a channel
			// and never kills it (ING-12, NFR-4), so this is counted and named
			// once rather than returned.
			b.report.Dropped(b.options.Edge, 1)
			b.once("demux-error", "a transport packet on this input could not be demuxed", "error", err)
		}
	}
	b.reportFormatChanges(session)
	b.reportServiceInformation(session)
	b.reportUnsupportedCodecs(session)
	b.reportDrops(session.ContinuityDrops(), &b.reportedContinuityDrops,
		"a continuity-counter break on this input dropped the frame in progress")
	b.reportDrops(session.TearDrops(), &b.reportedTearDrops,
		"an arrival gap on this input dropped the frame in progress")
	b.reportMuxDelays(session)
}

// reportDrops counts, on this branch's edge, the frames the demux dropped
// since the last call, and says so in one WARN per datagram that dropped any.
// It reports two causes: a continuity break (#2279), where a lost
// transport packet is loss on this edge whether or not a sequence number above
// it saw the gap, and an arrival gap (#2286), where this input went silent for
// longer than a healthy one can. The demux drops the frame it tore rather than
// package it corrupt, so that frame is the unit.
//
// A WARN per datagram rather than once per branch, because a log line is owed
// beside each loss: a branch's first line says nothing about its tenth.
// Every packet of a datagram shares its arrival, so a tear is at most one per
// datagram and a WARN per datagram is a WARN per tear.
func (b *branch) reportDrops(dropped int, reported *int, msg string) {
	if dropped <= *reported {
		return
	}
	frames := dropped - *reported
	*reported = dropped
	b.report.Dropped(b.options.Edge, frames)
	b.log.Warn(msg, "frames", frames, "total", dropped)
}

// reportMuxDelays forwards each mux delay the session sampled at a video PES
// start (MON-17). It is the same pull as reportFormatChanges, for the same
// reason: the demux takes no reporter, and what it measured reaches monitoring
// once per datagram.
//
// Seven, because a sender's datagram is seven 188-byte TS packets (1316 bytes)
// and each packet opens at most one PES, so such a datagram samples at most
// seven and the array keeps the drain off the heap. A larger datagram is still
// drained whole: past seven the append moves to the heap.
func (b *branch) reportMuxDelays(session *demux.Session) {
	var drained [7]time.Duration
	for _, delay := range session.MuxDelays(drained[:0]) {
		b.report.MuxDelay(b.input.Name, delay)
	}
}

type unsupportedCodecCounter interface {
	UnsupportedCodecs() int
}

// reportUnsupportedCodecs counts, on this input's transport, every elementary
// stream the demux dropped for a codec this build does not package (#191).
//
// It is the same pull off the session reportFormatChanges is, and it is where
// the translation from a track-level fact to a door-level one happens: the
// demux knows it dropped a track, this package knows the track arrived on a
// door, and #180's vocabulary already has the word for what was dropped —
// RefusedUnsupportedCodec means "a codec this build does not package" at every
// door that counts. Before this, it meant that at two of the four and was a log
// line at the other two, so a flat counter could not be told apart from a route
// that does not count.
//
// The event is not a refused connection, and the runbook says so where an
// operator reads the reason: on a transport-stream door the stream is named,
// dropped, and the input carries on with every other track. What makes it the
// same series anyway is that it is the same question — "did something arrive
// here this build cannot package" — and the same fix, a word with whoever runs
// the encoder.
func (b *branch) reportUnsupportedCodecs(source unsupportedCodecCounter) {
	dropped := source.UnsupportedCodecs()
	if dropped <= b.reportedUnsupported || b.options.Refusals == nil {
		b.reportedUnsupported = max(b.reportedUnsupported, dropped)
		return
	}
	for range dropped - b.reportedUnsupported {
		b.options.Refusals.DoorRefused(b.input.Address.Transport, RefusedUnsupportedCodec)
	}
	b.reportedUnsupported = dropped
}

// serviceInformationSource is the demux's half of DEMUX-6, declared here for the
// reason Reporter is declared in this package: it is the documentation of what a
// branch reads off a session, and it is what lets the test drive one without a
// transport stream.
//
// The demux's EIT present/following readout (Session.Programmes) is not read:
// a channel's now/next comes from its planned schedule (internal/schedule,
// MON-5 as amended for epic #1291).
type serviceInformationSource interface {
	ServiceInfo() (demux.ServiceInfo, bool)
}

// reportServiceInformation forwards what the multiplex last published about this
// input's service, once per section rather than once per datagram.
//
// It is a pull off the session, exactly like reportFormatChanges above, and not a
// channel or a callback the demux would have to be handed. A second edge from
// the demux to monitoring would need its own lifetime, its own back-pressure
// answer and its own test harness, and it would let a service name and the
// channel state it describes be read at two different instants (AD-7).
func (b *branch) reportServiceInformation(source serviceInformationSource) {
	if service, known := source.ServiceInfo(); known && service.At.After(b.reportedService) {
		b.reportedService = service.At
		b.report.ServiceObserved(service.ID, service.Name, service.Provider, service.At)
	}
}

type formatChangeCounter interface {
	FormatChanges(track api.TrackID) int
}

func (b *branch) reportFormatChanges(source formatChangeCounter) {
	for _, track := range b.input.Tracks {
		changes := source.FormatChanges(track.ID)
		if reported := b.reportedFormatChanges[track.ID]; changes > reported {
			b.report.FormatChanged(track.ID, changes-reported)
			b.reportedFormatChanges[track.ID] = changes
		}
	}
}

// once names something the first time it happens on this branch. A corrupt feed
// produces the same message thousands of times a second, and the line that matters
// is the first one.
func (b *branch) once(key, message string, args ...any) {
	if b.said[key] {
		return
	}
	b.said[key] = true
	b.log.Warn(message, args...)
}

// emit offers a transport event and never waits for it to be taken.
//
// api.SourceEvent is a signal, and this is a signal channel: dropping one is
// preferable to stalling the socket read that would report the recovery. A buffer
// this deep only fills when nothing is consuming at all, which is a channel being
// torn down rather than a channel falling behind.
func (b *branch) emit(event api.SourceEvent) {
	select {
	case b.events <- event:
	default:
		b.once("events-full", "the source's event channel is full; dropping a transport event",
			"kind", string(event.Kind))
	}
}

// merge forwards every claimed access unit onto the source's output.
//
// This is the trunk edge, and NFR-3's two policies meet here: a branch above it
// may drop with gap accounting, and this may not. So it blocks on the forward,
// and no unit the channel claimed can be lost below this point — which is
// what makes dropped_units_total on this edge an assertion rather than a
// measurement. The series exists and is expected to stay at zero forever; a
// non-zero reading is a bug in this function and nothing else.
//
// One claimed unit is not forwarded, and it is a duplicate rather than a loss:
// a leg that has just taken the channel over on the trunk's clock skips its
// units that carry a DTS the trunk already carried on that track, until its
// first that does not (continuity, #763). That instant's media is on the trunk
// already, from the other leg, so nothing downstream is short of it and the
// timeline has no hole for it. It is counted on no series — on this one it would
// read as a forbidden drop for the redundancy working, for the reason the next
// section gives.
//
// # Claimed, which is the word ING-13 made load-bearing
//
// An inactive standby's units are discarded here, and the distinction that
// keeps the paragraph above true is that they were never claimed. NFR-3's rule
// is about the channel's own media: a unit the trunk accepted from a leg that
// is carrying the channel may not then be thrown away, because something
// downstream is entitled to it and a hole in the timeline is the result. A
// standby exists precisely so that its media is *not* the channel's while the
// active leg is healthy — two legs carrying one piece of content, one of them
// ignored by construction (m3-contribution AD-5) — so declining to forward it
// is the arbiter working, not the trunk losing anything.
//
// The consequence is a rule and not a preference: a discarded standby unit is
// counted on a series of its own or on none, and **never** on
// open_origin_dropped_units_total{edge="demux-trunk"}. NFR-3 forbids dropping on
// that edge, so a non-zero reading there is a defect by definition, and
// counting a healthy failover there would report the redundancy working as one.
// It is counted on none: the fact worth reporting is which leg is live, and
// open_origin_input_active says that in one series per input with nothing per
// unit and nothing per switch (MON-12). The trunk's zero is asserted after a
// switch by TestAStandbysDiscardedUnitsAreNeverCountedOnTheTrunk. The one
// exception is media and not the redundancy working: what a leg held that the
// trunk carried nothing for, and its takeover does not forward, is counted on
// the leg's door edge (continuity, #920).
//
// Queue depth is a measurement, and on an unbuffered handoff it is the number of
// forwarders currently blocked waiting for the sink to take a unit. That is the
// honest reading of "what is this edge holding": one per branch is the trunk
// keeping up, and N sustained is the write chain being the bottleneck rather than
// the network.
func merge(
	ctx context.Context, legs []leg, out chan<- api.MediaUnit, to report, edge string, decide *arbiter,
) {
	var (
		forwarding sync.WaitGroup
		waiting    atomic.Int64
		cont       *continuity
	)
	if decide != nil {
		cont = newContinuity(decide.window())
	}
	for _, each := range legs {
		forwarding.Add(1)
		go func(l leg) {
			defer forwarding.Done()
			// The trunk edge forwards values it does not parse, so the defect
			// this contains is not an input one: it is the injected Reporter,
			// somebody else's code called on the media path. A monitoring bug
			// must cost metrics, never the node (guard.go).
			for {
				err := guarded("the trunk edge for "+l.name, func() {
					forwardLeg(ctx, l, out, to, edge, &waiting, decide, cont)
				})
				if err == nil {
					return
				}
				// A branch's context is still live, so its chain must not end
				// (SH2): the leg ends the session that fed the unit and goes on
				// forwarding, and the branch reports the panic as a SourceLost,
				// logs it with its stack and rebinds, the door a panic in its own
				// session leaves by (run). That costs a redialDelay of media
				// per panic, and a reporter that panics on every unit becomes
				// a once-a-second SourceLost (#1989).
				// A unit can reach the forwarder just before its session ends of
				// itself, so the panic can find no session to end: it is logged
				// here, because no SourceLost will carry it.
				if s, ok := l.source.(interface{ endSession(error) bool }); ok {
					if !s.endSession(err) {
						l.log.Error("the trunk edge panicked between sessions", "error", err)
					}
					continue
				}
				// Any other source has no session to end, so this leg is over.
				l.log.Error("the trunk edge stopped", "error", err)
				// The source owns the channel it is still sending into, so the
				// receive has to continue even though the forwarding has
				// stopped. Abandoning it would leave the source blocked on a
				// send nobody takes, which is the one way to turn a contained
				// panic back into the wedged channel it was contained to avoid.
				//
				// The source is closed too, because this leg is over and a
				// transport nobody is reading is a socket nobody is reading.
				// api.IngestSource.Close is idempotent for exactly this path:
				// the ordinary teardown will reach it again.
				_ = l.source.Close()
				for range l.units {
				}
				return
			}
		}(each)
	}
	forwarding.Wait()
	if edge != "" {
		to.QueueDepth(edge, 0)
	}
}

// forwardLeg is one source's half of the trunk edge, lifted out of merge so
// the guard there has a named function to call rather than a closure spanning
// the whole loop body.
func forwardLeg(
	ctx context.Context, l leg, out chan<- api.MediaUnit, to report, edge string, waiting *atomic.Int64,
	decide *arbiter, cont *continuity,
) {
	f := &legForwarder{
		ctx: ctx, name: l.name, out: out, to: to, edge: edge, waiting: waiting, decide: decide, cont: cont,
		door: l.door,
	}
	for unit := range l.units {
		f.take(unit)
	}
}

// legForwarder is forwardLeg's state across one leg's units.
type legForwarder struct {
	ctx     context.Context
	name    string
	out     chan<- api.MediaUnit
	to      report
	edge    string
	waiting *atomic.Int64
	// decide and cont are a pair's arbiter and its record of the trunk: both
	// nil on a trunk of one leg, and never one without the other (merge).
	decide *arbiter
	cont   *continuity
	// door is the edge a unit this leg drops on cancellation is counted on.
	door string

	// announced is the parameter-set epoch each track of this leg last
	// announced, forwarded or not, and owed is every track whose epoch the
	// channel has to hear again because this leg has lost the channel since.
	// A demuxer announces an epoch once, on the unit where it begins, so the
	// channel would otherwise never hear it again: a standby's sets are
	// discarded with the unit that carried them, and a channel that came up on
	// its standby (#554's cold start) could not open a Configuration; a leg
	// that stalled with its socket up resumes on the same session, so after a
	// switch back its media would go on being described by the other leg's
	// sets (#605). Every time the leg regains the channel, the first unit it
	// forwards per track carries the track's epoch, the way the timing stage
	// carries the epoch of a unit it drops; a restated epoch the channel
	// already holds is absorbed.
	announced map[api.TrackID]*api.ParamSets
	owed      map[api.TrackID]bool

	// carrying is whether this leg's last unit was claimed, and repeats is, per
	// track it continues on the trunk's clock since it took the channel over,
	// the DTS the trunk already carried: the leg's units carrying one are
	// skipped until the first that does not (continuity, #763). reconfigures
	// is whether that takeover changes the Configuration, which then opens on
	// a video track's random-access unit whatever its DTS, so skipping that
	// track ends there.
	carrying     bool
	repeats      map[api.TrackID]map[int64]bool
	reconfigures bool
}

// take is one unit of the leg.
//
// Claiming a unit and recording it as the trunk's is one step (claim), and
// sending it is the next. An active's socket can close while its last unit is
// on its way to a busy sink, and the standby takes over from what the record
// says the trunk carries: a unit claimed and not yet recorded is one the
// standby sends again.
func (f *legForwarder) take(unit api.MediaUnit) {
	if f.decide == nil {
		f.send(unit)
		return
	}
	replay, dropped, recurred, forwards := f.claim(&unit)
	if len(dropped) > 0 {
		f.to.droppedUnits(f.door, dropped)
	}
	for _, track := range recurred {
		f.to.DTSRecurred(f.name, track)
	}
	for _, held := range replay {
		f.send(held)
	}
	if forwards {
		f.send(unit)
	}
}

// claim asks the arbiter for the unit and records what the trunk carries of
// this leg, all under continuity's lock, so no other leg's takeover falls
// between the two. It returns the held units to send ahead of the unit, the
// held units the trunk goes without, to be counted, the track of each DTS
// recurrence, and whether the unit itself is sent.
func (f *legForwarder) claim(unit *api.MediaUnit) (
	replay, dropped []api.MediaUnit, recurred []api.TrackID, forwards bool,
) {
	f.cont.mu.Lock()
	defer f.cont.mu.Unlock()
	if unit.ParamSets != nil {
		if f.announced == nil {
			f.announced = map[api.TrackID]*api.ParamSets{}
		}
		f.announced[unit.TrackID] = unit.ParamSets
	}
	// The one place a standby's units can be dropped, and the only
	// thing its role changes: the leg's branch is bound, demuxed and
	// metered exactly like the active's, so a switch is a decision and
	// not a connection setup. Nothing is counted here — see merge's doc
	// comment. The sets are owed both ways the channel can have stopped
	// hearing this leg: a discarded unit, and a switch away from it
	// with no unit in between (#651). The whole unit and not its arrival
	// alone, because a switch-back is made on the returning leg's video
	// random-access unit (reassess's opener, #825).
	claimed, regained, back := f.decide.saw(f.name, *unit)
	if !claimed || regained {
		if f.owed == nil {
			f.owed = map[api.TrackID]bool{}
		}
		for track := range f.announced {
			f.owed[track] = true
		}
	}
	if !claimed {
		// Held rather than counted: still a discard (#763).
		f.cont.held(f.name, *unit)
		f.carrying = false
		return nil, nil, nil, false
	}
	if !f.carrying {
		// The leg has just taken the channel over, and on the trunk's
		// clock it continues by DTS: what it held past the trunk goes
		// first, and its repeats are skipped below. What it held that
		// the trunk carried nothing for and does not go is counted on
		// the leg's door, as send counts its drop (#920, #887).
		replay, dropped, f.repeats, f.reconfigures, recurred = f.cont.takeOver(
			f.name, *unit, back, f.decide.video[f.name], f.announced)
		for i := range replay {
			if f.record(&replay[i], false) {
				recurred = append(recurred, replay[i].TrackID)
			}
		}
	}
	f.carrying = true
	opens := false
	if carried, continuing := f.repeats[unit.TrackID]; continuing {
		opens = f.reconfigures && unit.RandomAccess && f.decide.video[f.name][unit.TrackID]
		if carried[unit.DTS] && !opens {
			return replay, dropped, recurred, false
		}
		delete(f.repeats, unit.TrackID)
	}
	if f.record(unit, opens) {
		recurred = append(recurred, unit.TrackID)
	}
	return replay, dropped, recurred, true
}

// record gives a claimed unit the epoch its track is owed and notes it as the
// trunk's, and reports whether its DTS recurred. opens is the unit a takeover
// that changes the Configuration opens it on, whose DTS is not a recurrence
// (continuity).
func (f *legForwarder) record(unit *api.MediaUnit, opens bool) (recurred bool) {
	if f.owed[unit.TrackID] {
		if unit.ParamSets == nil {
			unit.ParamSets = f.announced[unit.TrackID]
		}
		delete(f.owed, unit.TrackID)
	}
	return f.cont.forwarded(*unit, opens)
}

// send forwards one claimed unit onto the trunk.
func (f *legForwarder) send(unit api.MediaUnit) {
	if f.edge != "" {
		depth := int(f.waiting.Add(1))
		// Deferred, so a Reporter that panics on this depth leaves the count as
		// it found it: the leg forwards again after a contained panic (merge).
		defer func() { f.to.QueueDepth(f.edge, int(f.waiting.Add(-1))) }()
		f.to.QueueDepth(f.edge, depth)
	}
	select {
	case <-f.ctx.Done():
		// Drain rather than return: the source owns its channel and closes
		// it, and abandoning the receive would leave it blocked on a send
		// nobody takes. The unit held here is dropped, so the leg's door
		// counts it, as it counts a cancelled batch's tail (#766, #827, #887);
		// what claim recorded is left as is, as the merge it serves ends with
		// this context.
		f.to.droppedUnits(f.door, []api.MediaUnit{unit})
	case f.out <- unit:
	}
}
