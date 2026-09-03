package ingest

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Eyevinn/fluxpackr/internal/demux"
	"github.com/Eyevinn/fluxpackr/internal/timing"
	"github.com/Eyevinn/fluxpackr/pkg/api"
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
// The goroutine budget per channel is 3N+2: a reader and a heartbeat per branch, a
// forwarder per branch inside the merge, and two that outlive them — the merge
// itself, and the one that closes the event channel once every branch has stopped
// emitting. All of them return before Start's channels close, which is what
// internal/hub's leak check holds them to.

// InputSpec is one input: where to read it and what it contributes.
type InputSpec struct {
	// Name is the operator's key for this input, for the log and for SourceInfo.
	Name string

	Address Address

	// Tracks is the declared track set this input carries.
	Tracks []demux.TrackBinding

	// Limits bounds the demuxer's allocations for this input.
	Limits demux.Limits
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

	// Logger is where a branch's transport events go. Nil discards.
	Logger *slog.Logger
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
const redialDelay = time.Second

// Composite returns the channel's source.
//
// The signature is written out rather than named hub.Source because internal/hub
// imports this package; Go's assignability rules make the two the same function
// type at the call site.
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

		branches := make([]*branch, 0, len(o.Inputs))
		for _, input := range o.Inputs {
			branches = append(branches, newBranch(o, input, log, events))
		}

		var running sync.WaitGroup
		for _, each := range branches {
			running.Add(2)
			go func(b *branch) {
				defer running.Done()
				b.run(ctx)
			}(each)
			go func(b *branch) {
				defer running.Done()
				// Guarded here rather than inside beat because there is nothing
				// above it to catch one: run's panics become a SourceLost the
				// branch reports and retries, and this goroutine has no such
				// loop to return into (guard.go).
				if err := guarded("the heartbeat for "+b.input.Name, func() { b.beat(ctx) }); err != nil {
					b.log.Error("the heartbeat stopped", "error", err)
				}
			}(each)
		}

		// events is the parent's, so closing it is one act after every emitter
		// has stopped rather than a rule each branch has to remember. The buffer
		// is what lets a branch send without waiting; emit drops rather than
		// blocks when it fills.
		go func() {
			running.Wait()
			close(events)
		}()

		// merge owns the source's output. It is the trunk edge, where NFR-3
		// forbids dropping, so it forwards by blocking and never by discarding.
		go func() {
			defer close(units)
			// The whole merge, not only the per-branch forwarders inside it:
			// merge zeroes the trunk gauge after the last forwarder stops, and
			// that call runs here rather than in any forwarder's guard. A panic
			// on this goroutine would take the node down with close(units)
			// already deferred — the tidiest possible crash (guard.go).
			if err := guarded("the merge for "+string(o.Channel), func() {
				merge(ctx, branches, units, report{to: o.Report}, o.TrunkEdge)
			}); err != nil {
				log.Error("the merge stopped", "error", err)
			}
		}()

		return units, events, nil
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
		switch input.Address.Transport {
		case TransportUDP, TransportRTP:
		default:
			return fmt.Errorf("ingest: input %s declares transport %q, which is neither udp nor rtp",
				input.Name, input.Address.Transport)
		}
		if len(input.Tracks) == 0 {
			return fmt.Errorf("ingest: input %s declares no tracks", input.Name)
		}
	}
	return nil
}

// branch is one input's whole pipeline: a socket, a depacketizer, a reorder window
// and a demux session, with the access-unit channel it alone owns.
type branch struct {
	options CompositeOptions
	input   InputSpec
	log     *slog.Logger
	report  report

	// out is this branch's access-unit stream. The branch creates it and is the
	// only thing that closes it.
	out chan api.MediaUnit

	// events is the source's shared event channel. A branch only ever sends on it,
	// and never blocks doing so.
	events chan<- api.SourceEvent

	window                *window
	said                  map[string]bool
	rtpArrival            time.Time
	rtpTimestamp          uint32
	haveRTPTransit        bool
	rtpJitter             float64
	reportedFormatChanges map[api.TrackID]int

	// reportedService and reportedProgrammes are the instants of the last
	// service-information facts forwarded, so a table repeating every two
	// seconds is forwarded once per section rather than once per datagram. The
	// instant is the comparison and not the content: an unchanged SDT
	// re-announced is exactly the freshness evidence a staleness rule reads.
	reportedService    time.Time
	reportedProgrammes [2]time.Time

	// rate is this input's arrival meter (MON-3). It is accumulated on the read
	// loop's own goroutine and published once a window, never per datagram.
	rate rateMeter
}

func newBranch(o CompositeOptions, input InputSpec, log *slog.Logger, events chan<- api.SourceEvent) *branch {
	return &branch{
		options:               o,
		input:                 input,
		log:                   log.With("input", input.Name, "address", input.Address.String()),
		report:                report{to: o.Report},
		out:                   make(chan api.MediaUnit),
		events:                events,
		window:                newWindow(defaultWindow),
		said:                  map[string]bool{},
		reportedFormatChanges: map[api.TrackID]int{},
	}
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
	defer close(b.out)

	bound := false
	for ctx.Err() == nil {
		// Everything downstream of the socket runs inside this call — the read
		// loop, the reorder window, and the whole demuxer. It is the surface
		// ING-12 calls adversarial, and it is on the far side of the boundary
		// internal/hub can reach, so the recover that keeps one malformed
		// datagram from taking down every channel on the node is this one
		// (guard.go).
		//
		// A contained panic leaves by the same door a dead socket does: a
		// SourceLost carrying the cause, then a rebind. That is deliberate. The
		// session builds a fresh demuxer every time, so the state a poison
		// datagram corrupted does not survive into the retry, and a defect that
		// is not input-shaped becomes a once-a-second SourceLost with a stack in
		// the log rather than a silent stop — visible to the heartbeat, the
		// channel state, and the restart policy that already watch this edge.
		err := guard("the "+b.input.Name+" input", func() error { return b.session(ctx, &bound) })
		if ctx.Err() != nil {
			return
		}

		b.emit(api.SourceEvent{
			Kind:   api.SourceLost,
			At:     b.options.Clock.Now(),
			Detail: b.input.Address.String(),
			Err:    err,
		})
		b.log.Warn("the input went away; rebinding", "error", err)

		if !b.wait(ctx, redialDelay) {
			return
		}
		// The sequence numbers on the far side of a reconnect are a different
		// sender's. Comparing them to the old ones would report a window's worth
		// of loss that never happened.
		b.window.reset()
		b.haveRTPTransit = false
		b.rtpJitter = 0
		b.rate = rateMeter{}
		b.reportedFormatChanges = map[api.TrackID]int{}
	}
}

// beat reports liveness on the injected scheduler.
//
// It is a goroutine of its own rather than a case in the read loop because the read
// loop is blocked in the kernel: an input that is bound and silent is exactly the
// case the freshness SLI exists to catch, and a heartbeat that only fired when a
// datagram arrived would report nothing at all about it.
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

// session binds the socket once and reads until it fails or the context ends.
func (b *branch) session(ctx context.Context, bound *bool) error {
	conn, err := listen(ctx, b.input.Address)
	if err != nil {
		return err
	}
	// A UDP read in flight cannot be cancelled, so the context closes the socket
	// and the read fails. This is the whole of the shutdown path: no read deadline
	// to tune, and no polling loop that would make a drain take up to one timeout.
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	defer func() { _ = conn.Close() }()

	session, err := demux.New(demux.Options{
		Input:  b.input.Name,
		Tracks: b.input.Tracks,
		Limits: b.input.Limits,
		Logger: b.log,
	})
	if err != nil {
		return err
	}

	kind := api.SourceConnected
	if *bound {
		kind = api.SourceReconnected
	}
	*bound = true
	b.emit(api.SourceEvent{Kind: kind, At: b.options.Clock.Now(), Detail: b.input.Address.String()})
	b.log.Info("bound the input")

	return b.read(ctx, conn, session)
}

// read is the branch's hot loop: one datagram in, access units out.
//
// Reading and demuxing in one goroutine is deliberate. Splitting them would buy a
// queue between two steps that are both cheap, and the parallelism that matters is
// already there: N branches are N goroutines, so one input's parser work never
// delays another's.
func (b *branch) read(ctx context.Context, conn *net.UDPConn, session *demux.Session) error {
	buffer := make([]byte, readBufferSize)

	var units []api.MediaUnit
	for {
		read, _, err := conn.ReadFromUDP(buffer)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return fmt.Errorf("ingest: reading %s: %w", b.input.Address, err)
		}
		arrival := b.options.Clock.Now()
		if bits, packets, ready := b.rate.observe(read, arrival); ready {
			b.report.IngestRate(b.input.Name, bits, packets, arrival)
		}

		units = units[:0]
		for _, datagram := range b.depacketize(buffer[:read], arrival) {
			b.demux(session, datagram, arrival, &units)
		}
		b.report.QueueDepth(b.options.Edge, b.window.depth()+session.Buffered())

		for _, unit := range units {
			select {
			case <-ctx.Done():
				return nil
			case b.out <- unit:
			}
		}
	}
}

// depacketize turns one datagram into the transport-stream payloads it carried,
// which for RTP means stripping the header and passing the result through the
// bounded reorder window.
func (b *branch) depacketize(datagram []byte, arrival time.Time) [][]byte {
	if b.input.Address.Transport != TransportRTP {
		// Plain UDP carries no sequence number, so there is nothing to reorder by
		// and nothing to count here: the demuxer's continuity counters are the
		// only evidence of loss, and they are one layer down.
		return [][]byte{datagram}
	}

	packet, err := Depacketize(datagram)
	if err != nil {
		b.report.Dropped(b.options.Edge, 1)
		b.once("not-rtp", "a datagram on this input is not an RTP packet", "error", err)
		return nil
	}
	if packet.PayloadType != RTPPayloadTypeMP2T {
		b.report.Dropped(b.options.Edge, 1)
		b.once("payload-type", "this input's RTP payload type is not MPEG-2 transport stream",
			"type", packet.PayloadType, "want", RTPPayloadTypeMP2T)
		return nil
	}
	b.observeRTPJitter(packet.Timestamp, arrival)

	released, lost, recovered := b.window.add(packet.Sequence, packet.Payload)
	b.report.Dropped(b.options.Edge, lost)
	b.report.Reordered(b.input.Name, recovered)
	return released
}

// observeRTPJitter is RFC 3550's smoothed interarrival-jitter estimator. Transit
// is measured in the RTP clock domain so sender pacing and receiver arrival are
// compared without treating the RTP timestamp as media presentation time.
func (b *branch) observeRTPJitter(timestamp uint32, arrival time.Time) {
	if b.haveRTPTransit {
		// Relative deltas are equivalent to subtracting two transit values and
		// avoid converting an epoch-sized Unix timestamp into 90 kHz ticks. The
		// int32 subtraction is the RTP timestamp's wrap-aware distance.
		arrivalDelta := float64(arrival.Sub(b.rtpArrival)) * float64(RTPClockRate) / float64(time.Second)
		timestampDelta := float64(int32(timestamp - b.rtpTimestamp))
		delta := arrivalDelta - timestampDelta
		if delta < 0 {
			delta = -delta
		}
		b.rtpJitter += (delta - b.rtpJitter) / 16
		b.report.IngestJitter(b.input.Name,
			time.Duration(b.rtpJitter*float64(time.Second)/float64(RTPClockRate)))
	}
	b.rtpArrival = arrival
	b.rtpTimestamp = timestamp
	b.haveRTPTransit = true
}

// demux feeds one datagram's packets, counting what it could not use.
func (b *branch) demux(session *demux.Session, datagram []byte, arrival time.Time, units *[]api.MediaUnit) {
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
}

// serviceInformationSource is the demux's half of DEMUX-6, declared here for the
// reason Reporter is declared in this package: it is the documentation of what a
// branch reads off a session, and it is what lets the test drive one without a
// transport stream.
type serviceInformationSource interface {
	ServiceInfo() (demux.ServiceInfo, bool)
	Programmes() []demux.ProgrammeInfo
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
	for _, programme := range source.Programmes() {
		slot := 0
		if programme.Following {
			slot = 1
		}
		if !programme.At.After(b.reportedProgrammes[slot]) {
			continue
		}
		b.reportedProgrammes[slot] = programme.At
		b.report.ProgrammeObserved(
			programme.Following, programme.Title, programme.Start, programme.Duration, programme.At)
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

// merge forwards every branch's access units onto the source's output.
//
// This is the trunk edge, and NFR-3's two policies meet here: a branch above it
// may drop with gap accounting, and this may not. So it blocks, and there is no
// code path in it that could discard a unit — which is what makes
// dropped_units_total on this edge an assertion rather than a measurement. The
// series exists and is expected to stay at zero forever; a non-zero reading is a
// bug in this function and nothing else.
//
// Queue depth is a measurement, and on an unbuffered handoff it is the number of
// forwarders currently blocked waiting for the sink to take a unit. That is the
// honest reading of "what is this edge holding": one per branch is the trunk
// keeping up, and N sustained is the write chain being the bottleneck rather than
// the network.
func merge(ctx context.Context, branches []*branch, out chan<- api.MediaUnit, to report, edge string) {
	var (
		forwarding sync.WaitGroup
		waiting    atomic.Int64
	)
	for _, each := range branches {
		forwarding.Add(1)
		go func(b *branch) {
			defer forwarding.Done()
			// The trunk edge forwards values it does not parse, so the defect
			// this contains is not an input one: it is the injected Reporter,
			// somebody else's code called on the media path. A monitoring bug
			// must cost metrics, never the node (guard.go).
			if err := guarded("the trunk edge for "+b.input.Name, func() {
				forwardBranch(ctx, b, out, to, edge, &waiting)
			}); err != nil {
				b.log.Error("the trunk edge stopped", "error", err)
				// The branch owns b.out and is still sending into it, so the
				// receive has to continue even though the forwarding has
				// stopped. Abandoning it would leave the branch blocked on a
				// send nobody takes, which is the one way to turn a contained
				// panic back into the wedged channel it was contained to avoid.
				for range b.out {
				}
			}
		}(each)
	}
	forwarding.Wait()
	if edge != "" {
		to.QueueDepth(edge, 0)
	}
}

// forwardBranch is one branch's half of the trunk edge, lifted out of merge so
// the guard there has a named function to call rather than a closure spanning
// the whole loop body.
func forwardBranch(
	ctx context.Context, b *branch, out chan<- api.MediaUnit, to report, edge string, waiting *atomic.Int64,
) {
	for unit := range b.out {
		if edge != "" {
			to.QueueDepth(edge, int(waiting.Add(1)))
		}
		select {
		case <-ctx.Done():
			// Drain rather than return: the branch owns its channel and closes
			// it, and abandoning the receive would leave it blocked on a send
			// nobody takes.
		case out <- unit:
		}
		if edge != "" {
			to.QueueDepth(edge, int(waiting.Add(-1)))
		}
	}
}
