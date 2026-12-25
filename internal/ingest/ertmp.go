package ingest

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Eyevinn/mp4ff/mp4"
	"github.com/bluenviron/gortmplib"
	"github.com/bluenviron/gortmplib/pkg/codecs"
	"github.com/bluenviron/gortmplib/pkg/message"
	"github.com/bluenviron/mediacommon/v2/pkg/codecs/ac3"
	"github.com/bluenviron/mediacommon/v2/pkg/codecs/mpeg4audio"

	"github.com/Eyevinn/open-origin/internal/demux"
	"github.com/Eyevinn/open-origin/internal/paramsets"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// Enhanced RTMP (ING-5, MEDIA-2, FR-2): the first access-unit producer behind
// the seam, and the engine behind the node's RTMP door.
//
// An Enhanced RTMP publisher delivers access units already framed, so nothing
// in this file builds or reads a transport stream: FLV tags become
// api.MediaUnits directly (m3-contribution AD-2's second producer shape) and
// the sequence header's parameter sets become an epoch's records. There is no
// demux.Session anywhere in the path, which is the structural half of what
// makes an eRTMP channel cheaper than a TS one rather than merely different.
//
// Three shapes of this transport decide the design, and none of them is what
// "run an RTMP server" suggests.
//
// **There is no server.** gortmplib v1.0.7 exports ServerConn over an
// io.ReadWriter and nothing else: no listener, no accept loop, no place to hand
// a *tls.Config. So the accept loop is ours (ertmpDoor.accept below), it is
// what #155's output.IngestDoor.Accept takes, and RTMPS is free — the loop is
// handed a listener internal/output has already wrapped in the door's own #TLS
// termination, and it cannot tell the difference.
//
// **The codec gate has two points, and each is the only one that fires for some
// real publisher.** ServerConn.Initialize fills FourCcList from the connect
// command's fourCcList, before the connection is accepted at all — that is
// where "told at connect time, not on air" is literally possible. But ffmpeg
// 9.0.1 publishing over flv sends no fourCcList whatsoever (measured for AVC,
// HEVC and AV1 against a real ServerConn; see ertmpfloor_test.go), and
// gortmplib's own client sends one only when it is playing. A publisher that
// declares nothing is caught by Track.Codec instead, which is known only after
// the sequence headers and is therefore a refusal on air. Both gates refuse
// under one reason and each log line says which gate refused, because the
// operator's next question is whether their encoder declares its codecs.
//
// **Milliseconds are the only timescale that works for both tracks.** RTMP
// counts in milliseconds and timing.StageOptions.SourceTimescale is one value
// for the whole channel, so converting video to 240000 and audio to 48000 on
// the way in would give one stage two source timescales. 1000 divides both
// exactly (×240 and ×48), so the producer keeps the publisher's milliseconds,
// SourceTimescale reports 1000 for this transport, and every later conversion
// is integer. The cost is stated rather than discovered: an AAC frame at 48 kHz
// is 21⅓ ms, so a publisher's integer-millisecond timestamps already carry a
// rounding this file cannot remove.

// TransportERTMP is the transport name, as the schema spells it.
const TransportERTMP = "ertmp"

// ERTMPIngestEdge is the open_origin_dropped_units_total edge this door counts on
// (#827): the tail of a batch a stopping branch took off a publish and never
// forwarded. The branch's own edge is ingest-demux, which A10 pages on, and a
// stop must never page. internal/monitor names it in its edge vocabulary from
// here, so the string is spelled once.
const ERTMPIngestEdge = "ertmp-ingest"

// ERTMPTimescale is the timescale an Enhanced RTMP publisher's timestamps
// arrive counted in. See the header for why it is not converted on the way in.
const ERTMPTimescale = timing.FLVTimescale

// The reasons this transport refuses, beside the limiter's three in limits.go.
// They are constants here for the reason those are constants there: the label
// on open_origin_ingest_refusals_total is a closed set the code declares and the
// wire cannot widen (MON-12).
const (
	// RefusedStreamKey is a publish whose stream key matches no declared
	// input on the app it named.
	RefusedStreamKey = "stream-key"

	// RefusedRoute is a publish whose app and key are declared by no input
	// that is currently bound — a channel that is not running, or a path with
	// no room for both halves of the routing pair.
	RefusedRoute = "route"

	// RefusedPlay is a player on a contribution door. The door takes
	// contribution and delivery is internal/output's; a play here is a
	// misconfigured client, not a viewer.
	RefusedPlay = "play"

	// The reason a second publisher on a live routing key earns is
	// RefusedRepublish, and it is declared in srt.go rather than here: SRT and
	// Enhanced RTMP refuse the same fact for the same reason, and MON-12 wants
	// one label for it and not two spellings of one. Whichever transport's file
	// it sits in, the vocabulary is the package's.
	//
	// The two codec reasons are the same arrangement with cmafingest.go, and
	// this door used to break it (#180). A codec this build does not package is
	// RefusedUnsupportedCodec at every door — this one spelled it "fourcc",
	// after the field it happens to read it off, which is a transport's word
	// for one fact and not the fact. A sequence header this build cannot turn
	// into an init segment is RefusedInitUnpackageable at every door — this one
	// spelled it RefusedUnsupportedCodec, which is the *other* fact's label. An
	// operator counting either across doors was adding two different failures
	// together; both are declared in cmafingest.go and used from here.

	// RefusedTracks is a publisher offering a track set this input cannot bind
	// — a second video or a second audio stream (see the multitrack note on
	// ertmpProducer.bind).
	RefusedTracks = "tracks"

	// RefusedIdle is a publisher this door reaped because it delivered nothing
	// for listeners.rtmp.idleTimeout: a wedged encoder rather than a rejected
	// one (#236). It is counted under the same series as every other refusal
	// because what it records is the same fact — a connection this door will
	// not go on holding — and an operator watching for sources that wedge has
	// no other number to watch: a source that freezes rather than disconnects
	// never reconnects, so the attempt bound never sees it.
	//
	// The word is no transport's, in spelling or in meaning, so a second door
	// that grows an idle clock uses this constant rather than declaring one of
	// its own: MON-12 wants one label for one fact, and "the peer stopped
	// sending and this node let go" is one fact wherever it happens.
	RefusedIdle = "idle"
)

// errERTMPIdle is what a reaped connection fails with, and it is a named error
// so that the loss the branch reports says which clock ended the publish rather
// than "i/o timeout".
//
// It replaces the deadline error rather than wrapping it. os.ErrDeadlineExceeded
// is what every read deadline in the process produces, so a caller matching on
// it would be matching on "a deadline somewhere"; what a reader of the log wants
// is the one sentence this door can say and nothing else can.
var errERTMPIdle = errors.New(
	"ingest: the publisher delivered nothing for the rtmp door's idle timeout")

// maxERTMPParamSet bounds one parameter-set record off the wire before
// internal/paramsets parses it, on internal/demux's rule: the record is
// attacker-influenced and reaches an SPS parser, a macroblock grid and the
// MPD's @width. It is paramsets.MaxRecord, the most an avcC or hvcC can carry,
// the bound a transport stream's parameter set is held to too (#2677).
const maxERTMPParamSet = paramsets.MaxRecord

// fourCCName renders a FourCC as the four-character string the connect
// command carries. The constants are integers and the wire is text, so the gate
// compares names and this is the conversion — pinned by the floor test, because
// a library that respelled one would leave the gate refusing nothing.
func fourCCName(c message.FourCC) string {
	return string([]byte{byte(c >> 24), byte(c >> 16), byte(c >> 8), byte(c)})
}

// refusedFourCCs are the four an ingest cannot advertise, by the 2026-09-09 M3
// decision and ING-5's own rule: a codec this packager cannot carry is never
// accepted, so it is never advertised either.
//
// They are named rather than derived because that is what the connect gate has:
// a list of strings a publisher sent, with no track and no bitstream behind it.
func refusedFourCCs() []string {
	return []string{
		fourCCName(message.FourCCAV1),
		fourCCName(message.FourCCVP9),
		fourCCName(message.FourCCOpus),
		fourCCName(message.FourCCFLAC),
	}
}

// refusedInDeclaredList is gate one: the FourCC a publisher declared that this
// build will not carry, or "" if the list is clear.
//
// A list that names nothing refused is admitted, and so is an absent list —
// which is every ffmpeg publish. That is not a hole, it is the division of
// labour with gate two; see the header.
func refusedInDeclaredList(declared []any) string {
	refused := refusedFourCCs()
	for _, entry := range declared {
		name, ok := entry.(string)
		if !ok {
			// A non-string in a strict array is a malformed connect object,
			// not a codec. It is ignored here and the handshake's own parsers
			// keep their own opinions about the message.
			continue
		}
		for _, no := range refused {
			if name == no {
				return name
			}
		}
	}
	return ""
}

// ertmpRouteID is what a publish is routed to: one input of one channel.
//
// It is deliberately not the routing *key*. The app and the stream key are what
// the far side presents and the key is a bearer credential, so the table a
// branch registers itself in is keyed by identity the node already knows, and
// the secret lives only in the door's own key list where one constant-time
// comparison reaches it (OPS-5).
type ertmpRouteID struct {
	channel api.ChannelID
	input   string
}

func (id ertmpRouteID) String() string { return string(id.channel) + "/" + id.input }

// ertmpRoutes is this node's rendezvous between the accept loop, which learns a
// routing pair at publish time, and the branches, which declared theirs at
// load.
//
// It is a package-level table for registry.go's reason: registration happens in
// one process, from two directions, and a table handed through a constructor
// would have to be handed through api.IngestSource's frozen signature. Tests
// build their own router and drive both sides of it.
var ertmpRoutes = newERTMPRouter()

// ertmpRouter is the table. One entry per bound input, created by the branch's
// first dial and removed when its context ends, or taken over first by a
// restarted branch's route (await).
type ertmpRouter struct {
	mu     sync.Mutex
	routes map[ertmpRouteID]*ertmpRoute

	// delivering, if set, runs at the top of deliver, before the lock, so a
	// test can install a rotated key between the door's routeForKey and the
	// handover (#1149). It is never set in this build.
	delivering func()
}

func newERTMPRouter() *ertmpRouter {
	return &ertmpRouter{routes: map[ertmpRouteID]*ertmpRoute{}}
}

// ertmpRoute is one input's side of the rendezvous.
type ertmpRoute struct {
	id ertmpRouteID

	// router is the table this route lives in, so a session's teardown
	// releases its hold without reaching for the package-level one — which is
	// what lets a test drive both sides of its own router.
	router *ertmpRouter

	// owner is the branch context that registered this route. A redial on the
	// same context reuses it; a restarted channel's branch has a new one (#452).
	owner context.Context

	// republish is this input's policy for a second publisher on its routing
	// key: "refuse" keeps the incumbent, "replace" hands the channel over.
	republish string

	// arrivals carries the accepted publisher to the branch. It holds one,
	// because the branch takes it as soon as it dials and a second publisher
	// waiting behind the first is what the republish policy decides about
	// rather than a queue.
	arrivals chan *ertmpPublisher

	// held is the publisher this route has handed over or is about to, and it
	// is the whole of "is this input live" as the republish policy sees it. It
	// is guarded by the router's mutex and not by the route's, so that the
	// match, the policy decision and the handover are one atomic step.
	held *ertmpPublisher
}

// await returns this branch's route, registering it on the first call.
//
// The route outlives one session deliberately: a branch redials after every
// loss, and a table entry that came and went with each session would leave a
// window in which a publisher's reconnect is refused as an unknown route. The
// entry is removed when the branch's context ends, or taken over first by a
// restarted branch's route, and only the call that created it registers the
// removal — so a branch that redials a hundred times leaves one registration on
// the pipeline context rather than a hundred.
//
// The rule is every door's that keeps a routing table: this one, SRT's
// (register in srt.go) and CMAF-Ingest's. It is four clauses, written once in
// routetakeover_test.go and run on all three doors: the context that
// registered the entry reuses it, an entry whose owner has ended is taken
// over, an entry whose owner is still live is refused, and cleanup removes only
// its own entry. CMAF-Ingest is exempt from the first, because its route lives
// for one session (#232). The takeover is for a restarted channel's branch, which arrives
// with a new context and can arrive before its predecessor's withdraw has run:
// the hub cancels the old run before starting the next, but a
// context.AfterFunc runs on a goroutine of its own that nothing waits for. A
// predecessor whose context has ended can never use the entry again, so the
// new branch takes it and is waiting at once, rather than being refused,
// reporting a loss and redialling a second later; the predecessor's withdraw
// then finds itself no longer current and hangs up only its own publishers
// (#452 here, #495 on SRT). An entry whose owner is still live is two branches
// on one routing pair, which no document produces, and it is refused as SRT
// refuses it: taking it would starve the incumbent silently. The refusal is safe
// only while the hub never starts a source beside its predecessor's live run,
// which internal/hub's TestASourceNeverStartsBesideItsPredecessorsLiveRun holds
// (#791).
func (r *ertmpRouter) await(ctx context.Context, b *branch) (*ertmpRoute, error) {
	id := ertmpRouteID{channel: b.options.Channel, input: b.input.Name}

	r.mu.Lock()
	defer r.mu.Unlock()
	if held, registered := r.routes[id]; registered {
		if held.owner == ctx {
			return held, nil
		}
		if held.owner.Err() == nil {
			return nil, fmt.Errorf("ingest: the ertmp route %s is already registered", id)
		}
	}
	route := &ertmpRoute{
		id:        id,
		owner:     ctx,
		router:    r,
		republish: b.input.Address.Republish,
		arrivals:  make(chan *ertmpPublisher, 1),
	}
	r.routes[id] = route
	context.AfterFunc(ctx, func() { r.withdraw(route) })
	return route, nil
}

// withdraw removes a route and hangs up on whatever was waiting on it. A
// channel that has stopped must not leave a publisher connected to nothing.
// The table entry goes only if it is still this route: a restarted channel's
// branch may already have replaced it (await).
func (r *ertmpRouter) withdraw(route *ertmpRoute) {
	r.mu.Lock()
	if current, still := r.routes[route.id]; still && current == route {
		delete(r.routes, route.id)
	}
	held := route.held
	route.held = nil
	r.mu.Unlock()

	select {
	case waiting := <-route.arrivals:
		waiting.hangUp()
	default:
	}
	if held != nil {
		held.hangUp()
	}
}

// errNoRoute and errRepublishRefused are the two ways a delivery fails, named
// because the door answers the peer differently for each and counts them under
// different reasons.
var (
	errNoRoute          = errors.New("ingest: no bound input is waiting on this routing pair")
	errRepublishRefused = errors.New("ingest: an input already has a publisher and refuses a republish")
	errKeyRotated       = errors.New("ingest: the stream key this publish was routed by was rotated during its handover")
)

// deliver hands an accepted publisher to its input, applying the republish
// policy.
//
// Under "replace" the incumbent is hung up on here rather than left for the
// branch to notice: the branch is blocked reading a socket, and closing that
// socket is what turns the replacement into an immediate SourceLost followed by
// the redial that picks the new publisher up (MEDIA-2).
//
// keyed is whether the publish's key still routes it to id, asked under the
// router's lock: CloseRotatedERTMP sweeps under that lock and cuts only the
// publishes already held, so a key installed between the door's routeForKey and
// here would else leave this one on the old key until it next disconnects
// (#1149, #750 item 2). Under the lock, either keyed sees the new key or the
// sweep comes after and cuts the publish.
func (r *ertmpRouter) deliver(id ertmpRouteID, publisher *ertmpPublisher, keyed func() bool) error {
	if r.delivering != nil {
		r.delivering()
	}
	r.mu.Lock()
	route, registered := r.routes[id]
	if !registered {
		r.mu.Unlock()
		return errNoRoute
	}
	if !keyed() {
		r.mu.Unlock()
		return errKeyRotated
	}

	incumbent := route.held
	if incumbent != nil && route.republish != "replace" {
		r.mu.Unlock()
		return errRepublishRefused
	}

	publisher.republished = incumbent != nil
	route.held = publisher
	// The buffer holds one and the incumbent was taken out of it when the
	// branch dialled, so this send cannot block — unless the incumbent was
	// never taken, in which case it is the stale one and it goes now. It is
	// hung up after the lock is released, as the incumbent is: a TLS close can
	// wait out its write deadline, and an install's CloseRotatedERTMP must not
	// wait on it (#751, #781).
	var stale *ertmpPublisher
	select {
	case stale = <-route.arrivals:
	default:
	}
	route.arrivals <- publisher
	r.mu.Unlock()

	if stale != nil {
		stale.hangUp()
	}
	if incumbent != nil {
		incumbent.hangUp()
	}
	return nil
}

// release records that a session has ended. It is a no-op for a publisher that
// has already been replaced, which is what makes the replacement's own release
// harmless.
func (r *ertmpRouter) release(route *ertmpRoute, publisher *ertmpPublisher) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if route.held == publisher {
		route.held = nil
	}
}

// RotatedERTMP is each of keys whose route's live publish was routed by a key
// other than it: the publishes CloseRotatedERTMP ends once keys is installed
// (#781). keys is a generation's table with each Digest filled, as the
// composition root installs it.
func RotatedERTMP(keys []ERTMPKey) []ERTMPKey {
	ertmpRoutes.mu.Lock()
	defer ertmpRoutes.mu.Unlock()
	var rotated []ERTMPKey
	for _, key := range keys {
		if ertmpRoutes.rotated(key) != nil {
			rotated = append(rotated, key)
		}
	}
	return rotated
}

// CloseRotatedERTMP hangs up every live publish on the node's door whose route
// keys holds with a key other than the one it was routed by: the decision on
// #750 item 2, that a key rotated live ends the sessions using the old one. The
// encoder publishes again with the new key. A publish whose key did not change
// is untouched, and so is one whose route keys does not hold: that input was
// removed, and the reconcile ends it.
//
// It does not block, because it runs inside a generation's install, before the
// reconcile and outside its bound (#751): each route is released under the
// router's lock, so the next publish is not refused as a republish, and the
// hang-ups, a TLS close among them, run each on a goroutine of its own.
func CloseRotatedERTMP(keys []ERTMPKey) {
	var cut []*ertmpPublisher
	ertmpRoutes.mu.Lock()
	for _, key := range keys {
		if route := ertmpRoutes.rotated(key); route != nil {
			cut = append(cut, route.held)
			route.held = nil
		}
	}
	ertmpRoutes.mu.Unlock()
	// One goroutine per hang-up: a TLS close_notify to a peer that has stopped
	// reading waits out the write deadline, and it must not keep every publish
	// after it on air for as long.
	for _, publisher := range cut {
		go publisher.hangUp()
	}
}

// rotated is key's route when its live publish was routed by another key, and
// nil otherwise. The caller holds r.mu.
func (r *ertmpRouter) rotated(key ERTMPKey) *ertmpRoute {
	route := r.routes[ertmpRouteID{channel: key.Channel, input: key.Input}]
	if route == nil || route.held == nil || credentialMatches(route.held.admittedWith, key.Digest) {
		return nil
	}
	return route
}

// ertmpPublisher is one accepted publish: the connection, the handshaken
// server side of it, and the door's hold on its own limits.
//
// It carries the door's refusal hook rather than the door, so that the producer
// can count a refusal it decides on its own — the track gate is behind the
// handshake and therefore behind the door — without this file's media path
// knowing what a door is.
type ertmpPublisher struct {
	conn   net.Conn
	server *gortmplib.ServerConn

	// peer is what the door named the far side by before it trusted anything
	// the far side said: an address, never a streamid or a key.
	peer string

	// admitted is this connection's hold on the door's connection count. It is
	// released exactly once, with the connection.
	admitted *Connection

	// refused counts one refusal on the door this publisher arrived at. Never
	// nil once the door has built the publisher; nil in a test that drives the
	// producer without one.
	refused func(reason string)

	// said is the door's refusal lines (refusalLog), which a branch's refusals
	// go through too. Nil, in a test with no door, logs every line.
	said *refusalLog

	// republished records that this publisher displaced an incumbent, which is
	// what the branch turns into api.SourceRepublished.
	republished bool

	// admittedWith is the CredentialDigest of the stream key this publish was
	// routed by. A generation that installs another key for its route ends it
	// (CloseRotatedERTMP, #781). Set before the handover and read under the
	// router's mutex; it never leaves the process and is never logged.
	admittedWith [sha256.Size]byte

	// idle is the door's patience with a publisher that has stopped sending,
	// and zero is no patience *bound* rather than none at all. It is set once,
	// by armIdle, at the handover — before the send on the route's channel that
	// gives the branch this publisher, so the goroutine that reads it is
	// ordered after the one that wrote it and neither needs a lock.
	idle time.Duration

	// write is the door's per-write deadline (ERTMPDoorOptions.WriteTimeout),
	// set by armIdle beside idle and under the same ordering. Zero is no bound.
	write time.Duration

	// reaped is what the door counts and logs one reaping with. It is the
	// door's own closure, taken at the handover so that it can name the app and
	// the input the connection was routed to; nil before then and in a test
	// that drives the producer without a door.
	reaped func()

	reaping sync.Once
	closing sync.Once
}

// armIdle replaces the handshake deadline with the door's idle one, at the
// instant ertmpDoor.serve used to clear the deadline outright (#236).
//
// The handshake deadline cannot stay — a session carrying it would die
// readHeaderTimeout into a healthy publish — but clearing it left the connection
// with no clock of any kind: a publisher frozen on a full disk or a stalled
// capture card was indistinguishable from a slow one for as long as its process
// existed, and it held its connection slot the whole time. The attempt bound
// never sees such a source, because it never reconnects.
//
// The idle deadline is on reads and not on the connection, because writes here
// are the door's own status messages and a peer that is not reading them is a
// different fault from one that is not sending. That fault is write's, armed per
// write (#285).
func (p *ertmpPublisher) armIdle(idle, write time.Duration, reaped func()) {
	_ = p.conn.SetDeadline(time.Time{})
	p.idle, p.write, p.reaped = idle, write, reaped
	p.rearmIdle()
}

// rearmIdle pushes the idle deadline out by the door's bound. It is called
// before every read off the socket, which is what makes the bound an idle one
// rather than a bound on the whole publish: a publisher that keeps sending
// never reaches it, and one that stops reaches it exactly once.
//
// It is real time and not the injected clock's, for the handshake deadline's
// reason: a net.Conn deadline is an absolute wall instant the kernel enforces.
func (p *ertmpPublisher) rearmIdle() {
	if p.idle > 0 {
		_ = p.conn.SetReadDeadline(time.Now().Add(p.idle))
	}
}

// reap counts and logs one reaping, once. The connection itself is closed by
// the two owners that already close it — the error travels out through Produce,
// the branch reports SourceLost, and the session's Close releases the
// connection and the door slot.
func (p *ertmpPublisher) reap() {
	p.reaping.Do(func() {
		if p.reaped != nil {
			p.reaped()
		}
	})
}

// hangUp releases the connection and the door slot, idempotently — under
// api.IngestSource.Close's rule and for the same reason: a replacement, a
// withdrawal and a session teardown can all reach it, and a door handed back
// capacity twice is a door with capacity it does not have.
func (p *ertmpPublisher) hangUp() {
	p.closing.Do(func() {
		_ = p.conn.Close()
		if p.admitted != nil {
			p.admitted.Close()
		}
	})
}

// budget is the connection this publisher is read through: the socket with the
// door's byte bound counting every byte off it (AD-9, ING-12).
//
// **It is a reader and not a check, because the cost this bound protects is the
// cost of parsing.** A publisher sending faster than its declared bitrate spends
// this node's CPU inside gortmplib's message reader, so a bound applied after a
// message was decoded would already have paid what it exists to refuse. This
// sits between the socket and ServerConn's own reader — the same place srt.go
// puts it (before the demux and before the meter) and the same place
// cmafingest.go's budgetReader does.
//
// gortmplib never type-asserts ServerConn.RW back to a net.Conn — it wraps it in
// a byte counter of its own and reads through that (server_conn.go's Initialize)
// — so handing it a plain io.ReadWriter is safe. Its counter and this one count
// the same bytes for different purposes: theirs is a cumulative total a caller
// can read, this one is the per-second budget.
func (p *ertmpPublisher) budget() io.ReadWriter {
	return &ertmpBudget{publisher: p}
}

// ertmpBudget counts what a publisher delivers against its connection's budget,
// and is where that connection's idle deadline is re-armed.
//
// It holds the publisher rather than the socket because it is the one place
// every byte of a publish passes through, in both directions of the decision:
// bytes that arrive are spent against the byte bound, and bytes that do not
// arrive are what the idle bound is about.
type ertmpBudget struct {
	publisher *ertmpPublisher
}

// Read takes bytes off the socket and spends them.
//
// A refusal returns **no bytes at all** rather than the ones just read, which is
// deliberate: the connection is over, so there is nothing to resume with, and
// handing the library a short read plus an error would let a partially decoded
// message reach a parser the bound has already decided not to pay for. The
// refusal itself is counted by the limiter under RefusedBytes, so this path
// reports nothing of its own.
//
// The idle deadline is the one bound this path does count, under RefusedIdle,
// because nothing else in the process can tell a deadline this door set from any
// other: the error is replaced by errERTMPIdle here, at the only frame that
// knows whose deadline fired.
//
// Closing the socket is left to the two owners that already do it, because both
// paths are reached from here and hangUp is idempotent: before the handover
// ertmpDoor.serve's defer hangs up when the handshake fails, and after it the
// error travels out through Produce, the branch reports SourceLost, and the
// session's Close releases the connection and the door slot.
func (b *ertmpBudget) Read(p []byte) (int, error) {
	publisher := b.publisher
	publisher.rearmIdle()
	read, err := publisher.conn.Read(p)
	if read > 0 && publisher.admitted != nil {
		if refusal := publisher.admitted.Deliver(read); refusal != nil {
			return 0, refusal
		}
	}
	if err != nil && publisher.idle > 0 && errors.Is(err, os.ErrDeadlineExceeded) {
		publisher.reap()
		return read, errERTMPIdle
	}
	return read, err
}

// Write is the socket's, uncounted. The bound is on what the peer delivers
// (limits.go calls it "bytes per second per source, before the demux"), and
// the only thing written here is the door's own half of the handshake and the
// status messages it answers with — charging a peer for the bytes this node
// chose to send it would make a rejected publish cost the publisher its budget.
//
// Once the publish is handed over, each write is under the door's write deadline
// (#285), and a write that reaches it says so rather than "i/o timeout".
func (b *ertmpBudget) Write(p []byte) (int, error) {
	publisher := b.publisher
	if publisher.write > 0 {
		_ = publisher.conn.SetWriteDeadline(time.Now().Add(publisher.write))
	}
	written, err := publisher.conn.Write(p)
	if err != nil && publisher.write > 0 && errors.Is(err, os.ErrDeadlineExceeded) {
		return written, fmt.Errorf("ingest: the publisher read nothing for the rtmp door's writeTimeout of %s: %w",
			publisher.write, err)
	}
	return written, err
}

func (p *ertmpPublisher) refuse(reason string) {
	if p.refused != nil {
		p.refused(reason)
	}
}

// ERTMPKey is one input's resolved routing pair, as the composition root hands
// it to the door.
//
// The key is bytes and not a config.SecretRef because internal/ingest must not
// import internal/config (limits.go's header says why): the #SecretRef is
// resolved once, at the composition root, and what crosses into this package is
// the value. It is never logged, never rendered into an api.SourceInfo and
// never a map key (OPS-5).
//
// Digest is Key's CredentialDigest, and it is what the door compares: the
// composition root computes it once, when it installs a generation's table
// (ertmpKeyring.install), so a publish digests only the key it presents
// (#777). The door never reads Key; it is here for the composition root, which
// holds it for a route whose reference stops resolving (#648). A zero Digest
// matches no key.
type ERTMPKey struct {
	Channel api.ChannelID
	Input   string
	App     string
	Key     []byte
	Digest  [sha256.Size]byte
}

// ERTMPDoorOptions is what the node's RTMP door is built from.
type ERTMPDoorOptions struct {
	// Keys is every declared eRTMP input's routing pair, and it is a function
	// rather than a slice because the composition root swaps the table once per
	// applied generation (#456): a slice handed over at bind would leave a
	// channel added by SIGHUP or the control API refused as an unknown key
	// until the process restarted. The function returns the last table
	// installed and resolves nothing, so no publish reads a #SecretRef.
	//
	// It is consulted twice per publish: after the handshake and before the
	// action is accepted, to route it, and again at the handover under the
	// router's lock, where a key rotated in between refuses the publish (#1149).
	// It must therefore not block, and must not take the router's lock. Nil,
	// or a function returning nothing, is a door that accepts connections and
	// refuses every publish — the honest answer for a node that declared a
	// door with no input behind it.
	Keys func() []ERTMPKey

	// Limits are the door's bounds (AD-9). Zero on any of them is no limit.
	Limits Limits

	// IdleTimeout is how long an admitted publisher may deliver nothing before
	// this door reaps its connection (listeners.rtmp.idleTimeout, #236). Zero
	// is no bound, which is the direction every other door bound takes and
	// which restores the behaviour this door had before: a wedged publisher
	// held its slot until its process died.
	//
	// It applies only after the routing pair is known. Before that the
	// handshake deadline is the clock, and it is a shorter one.
	IdleTimeout time.Duration

	// ReadHeaderTimeout bounds the whole of connect, publish and the routing
	// decision (listeners.rtmp.readHeaderTimeout, #285). A peer that completes
	// the handshake and then says nothing holds a connection slot, and the slot
	// is the memory bound the door limiter exists to protect (AD-9). Zero is no
	// bound; the loader refuses one.
	//
	// It is real time and not the injected clock's, because a net.Conn deadline
	// is an absolute wall instant the kernel enforces and no scripted clock can
	// move it. Nothing about media time is decided here: the deadline is
	// replaced by the idle one before the connection is handed to a branch, and
	// every instant that reaches a MediaUnit comes off CompositeOptions.Clock.
	ReadHeaderTimeout time.Duration

	// WriteTimeout bounds each write once the publish is handed to its branch
	// (listeners.rtmp.writeTimeout). The door's writes are its own status
	// messages and acknowledgements, and gortmplib makes them on the goroutine
	// that reads, so a publisher that has stopped reading would otherwise hold
	// that goroutine in a write the idle deadline cannot reach. Zero is no
	// bound. Before the handover the handshake deadline covers writes too.
	WriteTimeout time.Duration

	// Clock paces the limiter. Nil is a programming error, as it is for
	// NewLimiter.
	Clock timing.Clock

	// Report counts refusals under open_origin_ingest_refusals_total. Nil counts
	// nothing.
	Report DoorReporter

	// Logger is where refusals and handshake failures go. Nil discards.
	Logger *slog.Logger

	// Routes is the rendezvous table the branches register in. Nil is the
	// node's, which is what the composition root wants; a test supplies its
	// own.
	Routes *ertmpRouter

	// Draining reports whether the node is draining, which refuses every new
	// publish as RefusedDraining and keeps the ones already handed over
	// (NFR-13, SM3). A func and not a method, because the door is a bare
	// accept loop the composition root never holds. Nil never drains.
	Draining func() bool
}

// NewERTMPDoor builds the accept loop that serves the node's RTMP door.
//
// The returned function is what output.IngestDoor.Accept takes: it is handed a
// listener internal/output has already bound and already wrapped in the door's
// TLS termination, it owns every connection it accepts, and it returns when
// that listener closes (#155's AcceptLoop contract). The type is a bare
// func(net.Listener) error rather than output.AcceptLoop because internal/output
// imports internal/config which imports this package, so naming the type here
// would close a cycle; cmd/open-origin does the conversion, which is where the
// two halves are meant to meet.
func NewERTMPDoor(o ERTMPDoorOptions) (func(net.Listener) error, error) {
	limiter, err := NewLimiter(TransportERTMP, o.Limits, o.Clock, o.Report)
	if err != nil {
		return nil, err
	}
	logger := o.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	routes := o.Routes
	if routes == nil {
		routes = ertmpRoutes
	}
	keys := o.Keys
	if keys == nil {
		keys = func() []ERTMPKey { return nil }
	}
	draining := o.Draining
	if draining == nil {
		draining = func() bool { return false }
	}
	door := &ertmpDoor{
		keys:     keys,
		draining: draining,
		limiter:  limiter,
		report:   o.Report,
		log:      logger.With("door", "rtmp", "transport", TransportERTMP),
		routes:   routes,
		idle:     o.IdleTimeout,
		header:   o.ReadHeaderTimeout,
		write:    o.WriteTimeout,
		said:     newRefusalLog(o.Clock),
	}
	door.handle = door.serve
	return door.accept, nil
}

type ertmpDoor struct {
	keys     func() []ERTMPKey
	draining func() bool
	limiter  *Limiter
	report   DoorReporter
	log      *slog.Logger
	routes   *ertmpRouter

	// idle is this door's patience with a publisher that has stopped sending,
	// armed on every connection at the handover. Zero is no bound.
	idle time.Duration

	// header and write are the handshake deadline and the per-write one
	// (ERTMPDoorOptions). Zero is no bound.
	header, write time.Duration

	// handle is what one accepted connection is given to, and it is a field so
	// that the guard around it can be proved: a test builds a door whose
	// handler panics and asserts that the door keeps accepting. It is always
	// serve in a built door.
	handle func(net.Conn)

	// said is the door's refusal lines under refusalLog's rule (#1153).
	said *refusalLog
}

// accept is the loop. One goroutine per connection, each guarded, because a
// panic parsing an adversarial handshake must cost one connection and not the
// node (NFR-4, ING-12) — the same rule branch.run applies one layer down.
func (d *ertmpDoor) accept(listener net.Listener) error {
	for {
		conn, err := listener.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				// The deliberate stop: internal/output closed the door.
				return nil
			}
			return fmt.Errorf("ingest: accepting on the rtmp door: %w", err)
		}
		go func() {
			if err := guarded("an rtmp publish", func() { d.handle(conn) }); err != nil {
				d.log.Error("an rtmp connection failed and was dropped", "error", err)
				_ = conn.Close()
			}
		}()
	}
}

// serve takes one connection from the handshake to the branch that wanted it,
// or refuses it by name.
func (d *ertmpDoor) serve(conn net.Conn) {
	peer := peerName(conn)
	admitted, err := d.limiter.Admit(peer)
	if err != nil {
		// Counted by the limiter under its own reason.
		d.said.warn(d.log, limiterReason(err), undeclaredRoute, "the rtmp door refused a connection",
			"peer", peer, "error", err)
		_ = conn.Close()
		return
	}

	publisher := &ertmpPublisher{conn: conn, peer: peer, admitted: admitted, refused: d.refuse, said: d.said}
	handed := false
	defer func() {
		if !handed {
			publisher.hangUp()
		}
	}()

	if d.header > 0 {
		_ = conn.SetDeadline(time.Now().Add(d.header))
	}

	server := &gortmplib.ServerConn{RW: publisher.budget()}
	if err := server.Initialize(); err != nil {
		// Counted by no reason; the line's total is its count (#1153).
		d.said.warn(d.log, unrefusedHandshake, undeclaredRoute, "an rtmp handshake did not complete",
			"peer", peer, "error", withoutDump(err))
		return
	}
	publisher.server = server

	// Gate one, before the connection is accepted: what the publisher said it
	// would send. It is the only refusal that reaches a publisher before it is
	// on air.
	if name := refusedInDeclaredList(server.FourCcList); name != "" {
		d.refuse(RefusedUnsupportedCodec)
		// Without the flashVer, which is a string the peer chose (#734, OPS-5).
		// The fourCC is one of refusedFourCCs, so it is this build's.
		d.said.warn(d.log, RefusedUnsupportedCodec, undeclaredRoute,
			"the rtmp door refused a publisher that declared a codec this build cannot carry",
			"peer", peer, "gate", "connect", "fourCC", name, "carried", "avc1, hvc1, mp4a, ac-3")
		return
	}

	if err := server.AcceptConn(); err != nil {
		// A URL that did not parse is logged without its text (OPS-5, #604):
		// url.Parse quotes the tcUrl joined to the stream key, and a key with an
		// invalid % escape is exactly what fails it.
		var unparsed *url.Error
		if errors.As(err, &unparsed) {
			d.said.warn(d.log, unrefusedURL, undeclaredRoute,
				"an rtmp connection was not accepted; its publish or play URL did not parse", "peer", peer)
			return
		}
		d.said.warn(d.log, unrefusedConnect, undeclaredRoute, "an rtmp connection was not accepted",
			"peer", peer, "error", err)
		return
	}
	if !server.Publish {
		d.refuse(RefusedPlay)
		// The app and never the stream name (OPS-5): an encoder pointed at this
		// door in play mode with its publish URL presents its stream key as the
		// name, so the path's last element is a credential until proved not.
		// A path with no app half logs an empty app, not the path.
		app, _, _ := splitPublishPath(server.URL.Path)
		d.said.warn(d.log, RefusedPlay, d.declaredApp(app),
			"the rtmp door refused a play; this is a contribution door and it serves nothing",
			"peer", peer, "app", d.declaredApp(app))
		_ = server.RejectAction()
		return
	}
	if d.draining() {
		// A new publish while the node drains. One already handed over is the
		// branch's and is not read here, so it is kept until its channel stops.
		d.refuse(RefusedDraining)
		d.said.warn(d.log, RefusedDraining, undeclaredRoute,
			"the rtmp door refused a publish because the node is draining", "peer", peer)
		_ = server.RejectAction()
		return
	}

	app, key, err := splitPublishPath(server.URL.Path)
	if err != nil {
		d.refuse(RefusedRoute)
		// Without the error, which quotes the path (OPS-5, #604): an encoder with
		// no app sends its key as the only path element.
		d.said.warn(d.log, RefusedRoute, undeclaredRoute,
			"the rtmp door refused a publish whose path is not an app and a stream key",
			"peer", peer)
		_ = server.RejectAction()
		return
	}

	id, matched := d.routeForKey(app, key)
	if !matched {
		d.refuse(RefusedStreamKey)
		// The app and never the key (OPS-5). An operator reading this line
		// knows which application was addressed and that the credential did
		// not match; the credential itself is theirs to look up.
		d.said.warn(d.log, RefusedStreamKey, d.declaredApp(app),
			"the rtmp door refused a publish whose stream key matches no input on this app",
			"peer", peer, "app", d.declaredApp(app))
		_ = server.RejectAction()
		return
	}
	publisher.admittedWith = CredentialDigest(key)

	// Replaced before the handover: from here the branch owns the read loop, and
	// a session with a handshake deadline still on it would die readHeaderTimeout
	// into a healthy publish. What takes its place is the door's own idle
	// deadline, re-armed on every read, so that a publisher which freezes rather
	// than disconnects is ended by this door instead of waiting out the
	// channel's filler timeout while holding a connection slot (#236), and its
	// write deadline, re-armed on every write (#285).
	publisher.armIdle(d.idle, d.write, func() {
		d.refuse(RefusedIdle)
		d.said.warn(d.log, RefusedIdle, id.String(),
			"the rtmp door reaped a publisher that delivered nothing for the door's "+
				"idle timeout; its connection slot is released",
			"peer", peer, "app", app, "input", id.String(), "idleTimeout", d.idle)
	})

	keyed := func() bool {
		again, matched := d.routeForKey(app, key)
		return matched && again == id
	}
	if err := d.routes.deliver(id, publisher, keyed); err != nil {
		reason := RefusedRoute
		switch {
		case errors.Is(err, errRepublishRefused):
			reason = RefusedRepublish
		case errors.Is(err, errKeyRotated):
			// What the same publish a moment later would be refused under.
			reason = RefusedStreamKey
		}
		d.refuse(reason)
		d.said.warn(d.log, reason, id.String(), "the rtmp door refused a publish",
			"peer", peer, "app", app, "input", id.String(), "reason", reason, "error", err)
		_ = server.RejectAction()
		return
	}
	handed = true
	d.log.Info("an rtmp publish was routed to an input",
		"peer", peer, "app", app, "input", id.String(), "republish", publisher.republished)
}

// The reasons refusalLog keys this door's uncounted lines by (#1153): no
// counter reason backs them, so they are not open_origin_ingest_refusals_total
// labels, and a line's total is their count.
const (
	unrefusedHandshake = "handshake"
	unrefusedURL       = "url"
	unrefusedConnect   = "connect"
)

// undeclaredApp is what a log line says in place of an app no input declares.
const undeclaredApp = "(not a declared app)"

// declaredApp is the app as a log line may name it (OPS-5, #604): itself when
// an input declares it, and undeclaredApp otherwise. The app is everything
// before the path's last element, so an encoder with its key pasted into the
// URL and a stream name in the key field presents "live/KEY" as its app, and
// only a declared app is known not to hold a credential.
func (d *ertmpDoor) declaredApp(app string) string {
	for _, candidate := range d.keys() {
		if candidate.App == app {
			return app
		}
	}
	return undeclaredApp
}

// withoutDump is a handshake error as a log line may carry it (OPS-5, #604).
// gortmplib formats a connect it cannot use with %+v — "invalid connect
// command: &{...}" — which dumps the whole command, the tcUrl and any key in
// it included, so the text is cut at the first brace. Every other error it
// returns there is fixed text or I/O, and is kept whole.
func withoutDump(err error) string {
	text := err.Error()
	if i := strings.IndexByte(text, '{'); i >= 0 {
		return strings.TrimRight(text[:i], " :&")
	}
	return text
}

func (d *ertmpDoor) refuse(reason string) {
	if d.report != nil {
		d.report.DoorRefused(TransportERTMP, reason)
	}
}

// routeForKey is the stream-key comparison, and it is constant-time on purpose.
//
// The comparison is credentialMatches, of the presented key's SHA-256 digest
// with each configured key's, and never ==, bytes.Equal or a raw
// subtle.ConstantTimeCompare. A stream key is a bearer credential: whoever has
// it can publish to this channel, and a comparison that returned early on the
// first differing byte would let a peer on a low-latency path recover the key
// one byte at a time. No test in this
// repository can time that — constant time is a timing property and Go's
// testing cannot see a nanosecond on a loaded machine (#65) — which is why make
// conventions names this function as well as internal/monitor/auth.go, and why
// TestTheStreamKeyIsComparedOverItsDigest reads the call rather than timing it.
//
// The digests close the length oracle (#612, #777). ConstantTimeCompare
// returns at once on inputs of different lengths, so over
// the raw keys the time a refusal took told a peer the configured key's length
// to the byte. Two digests are always 32 bytes, as the CMAF-Ingest door's
// credential and the control token are compared. Each configured key's digest
// is computed once, when its generation's table is installed (ERTMPKey.Digest,
// #777), so the one hashing a publish does is of the key it presents, whose
// length the peer already knows; until #777 every configured key was hashed
// per publish, and a refusal's time said how many 64-byte blocks long they were.
//
// Every key on the door is compared, whatever its app, and the app is matched
// inside the loop, after the comparison, rather than used to skip candidates
// (#777). Comparing only the presented app's keys made a refusal on a declared
// app cost one comparison per input on it and a refusal on an undeclared app
// cost none, which told a peer without a key which apps are declared and how
// many inputs each has. And every key is compared even after one matches: a
// loop that stopped at the first match would leak the position of the matching
// input in the door's own list. What is left is the door's total key count,
// which a peer cannot vary.
func (d *ertmpDoor) routeForKey(app string, presented []byte) (ertmpRouteID, bool) {
	digest := CredentialDigest(presented)
	var found ertmpRouteID
	matched := false
	for _, candidate := range d.keys() {
		keyMatches := credentialMatches(digest, candidate.Digest)
		if keyMatches && candidate.App == app && !matched {
			found = ertmpRouteID{channel: candidate.Channel, input: candidate.Input}
			matched = true
		}
	}
	return found, matched
}

// splitPublishPath reads the routing pair off the accepted URL's path.
//
// The stream key is the last path element and the app is everything before it.
// It is read here and not off ServerConn's own app field because that field is
// unexported (server_conn.go's Initialize fills c.app): what the library gives
// a caller is joinURL(tcURL, streamKey) as ServerConn.URL, so "/live/secret" is
// the app "live" and the key "secret", and an app with a slash in it —
// "/live/eu/secret" — is the app "live/eu" and the key "secret". A path with
// room for only one element declares an app and no key, or a key and no app,
// and either way it is not a routing pair this door can act on.
func splitPublishPath(path string) (app string, key []byte, err error) {
	elements := strings.Split(strings.Trim(path, "/"), "/")
	if len(elements) < 2 || elements[len(elements)-1] == "" {
		return "", nil, fmt.Errorf("ingest: %q is not an application and a stream key", path)
	}
	app = strings.Join(elements[:len(elements)-1], "/")
	if app == "" {
		return "", nil, fmt.Errorf("ingest: %q names no application", path)
	}
	return app, []byte(elements[len(elements)-1]), nil
}

// peerName is what the limiter counts attempts against: the far side's address
// and nothing the far side chose.
func peerName(conn net.Conn) string {
	addr := conn.RemoteAddr()
	if addr == nil {
		return "unknown"
	}
	if host, _, err := net.SplitHostPort(addr.String()); err == nil {
		return host
	}
	return addr.String()
}

// dialERTMP is this transport's half of the seam: it waits for the door to
// route a publisher to this input, then turns the publish into a producer.
//
// There is nothing to dial. An eRTMP input declares a routing pair and waits,
// so a "dial" here is a rendezvous — which is why the branch's redial loop is
// exactly right for it: a publisher that goes away leaves the branch waiting
// for the next one on the same key, and the branch reports SourceLost
// immediately and SourceReconnected when it comes back.
func dialERTMP(ctx context.Context, b *branch) (session, error) {
	route, err := ertmpRoutes.await(ctx, b)
	if err != nil {
		return nil, err
	}
	return awaitERTMPPublisher(ctx, b, route)
}

// awaitERTMPPublisher is the half of dialERTMP that does not name the
// package-level table, so a test can drive a router of its own.
func awaitERTMPPublisher(ctx context.Context, b *branch, route *ertmpRoute) (session, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case publisher := <-route.arrivals:
		// A start that fails or panics has already hung up and released the
		// route (newERTMPProducer).
		producer, err := newERTMPProducer(ctx, b, route, publisher)
		if err != nil {
			return nil, err
		}
		if publisher.republished {
			// A re-anchor and not a reconfiguration (TIME-8): the new
			// publisher's clock is a different one. The event only reports it;
			// nothing in internal/channel consumes it, and the new Interval on
			// the same configID comes from the media, when the anchoring stage
			// sees the new clock's timestamps (internal/channel/republish_test.go).
			// The detail names the app and the input and never the key (OPS-5).
			b.emit(api.SourceEvent{
				Kind:   api.SourceRepublished,
				At:     b.options.Clock.Now(),
				Detail: b.input.Address.String() + " input " + b.input.Name,
			})
		}
		return &unitSession{branch: b, producer: producer}, nil
	}
}

var (
	_ unitProducer     = (*ertmpProducer)(nil)
	_ constructor      = newERTMPSource
	_ api.IngestSource = (*branch)(nil)
)

// newERTMPSource is ING-5's constructor: the shared branch lifecycle around one
// rendezvous.
var newERTMPSource = branchSource(dialERTMP)

// This file is the whole of Enhanced RTMP, registration included: nothing
// shared is edited to add or remove a transport (registry.go).
func init() { register(TransportERTMP, newERTMPSource) }

// ertmpProducer is the access-unit producer: one publisher's tracks, mapped
// into api.MediaUnits on the branch's own goroutine.
//
// gortmplib's reader calls a callback per tag, synchronously, from inside
// Read. So Produce reads until at least one callback has appended something,
// which keeps the whole of this transport on one goroutine and inside the
// branch's guard — a malformed tag panics into branch.run's recover and costs
// one publish, not the node (NFR-4).
type ertmpProducer struct {
	branch    *branch
	route     *ertmpRoute
	publisher *ertmpPublisher
	reader    *gortmplib.Reader
	clock     timing.Clock

	// video and audio are the declared track names this publish binds to, and
	// the empty string for a kind this input does not declare.
	video, audio api.TrackID

	// videoCodec is the epoch's codec identity, which decides how a NAL unit's
	// type is read.
	videoCodec api.CodecID

	// pendingVideo and pendingAudio are the epochs waiting to be stamped on
	// the next unit of their track, and nil once stamped. api.MediaUnit's rule
	// is that the sets ride on the one unit that opens the epoch, and this is
	// the only place that knows which unit that is.
	pendingVideo, pendingAudio *api.ParamSets

	// videoEpoch and audioEpoch are the sets in force, so that an in-band
	// repeat of the ones already announced opens nothing (ADR-0004).
	videoEpoch, audioEpoch *api.ParamSets

	// videoSets is the video parameter sets in force without the HDR records,
	// which is what a sequence header restates, and hdr is the HDR SEI the
	// access units carried (hdrsei.go). videoEpoch is always the two joined.
	videoSets *api.ParamSets
	hdr       hdrSEI

	// queue is what the callbacks appended since the last Produce.
	queue []api.MediaUnit

	// release cancels the context.AfterFunc that closes the connection on
	// cancellation, so a branch that redials does not accumulate one
	// registration per publish on the pipeline context.
	release func() bool
}

// newERTMPProducer accepts the publish, reads its tracks, gates them and wires
// the callbacks.
//
// The order is forced by the library and worth stating because it is the reason
// gate two is on air: a publisher sends nothing until the action is accepted,
// and its tracks are known only from what it then sends. gortmplib's
// Reader.Initialize buffers analyzePeriod (two seconds) of media before it
// returns and replays it through a rewindable connection, so nothing is lost —
// but the opening two seconds reach the branch in one burst, and an eRTMP
// channel's anchor is therefore snapped about two seconds after the publisher
// started. That is a property of this transport, not a defect, and #164's
// declared-rate check is where it matters.
func newERTMPProducer(
	ctx context.Context, b *branch, route *ertmpRoute, publisher *ertmpPublisher,
) (*ertmpProducer, error) {
	// A read in flight cannot be cancelled, so the context closes the
	// connection and the read fails — dialSocket's rule, one transport down.
	stop := context.AfterFunc(ctx, func() { publisher.hangUp() })
	// A publish that fails to start returns no producer for the caller to
	// release, so the registration, the connection and the route's hold are all
	// released here on every way out but the one that hands them over — a panic
	// included (#453, #610). The branch's guard recovers a panic further up, so
	// nothing on the caller's error path would run for one: the connection and
	// its door slot stayed open, and under republish: "refuse" the route refused
	// every reconnect as a republish of the dead publisher.
	started := false
	defer func() {
		if !started {
			stop()
			publisher.hangUp()
			route.router.release(route, publisher)
		}
	}()

	producer := &ertmpProducer{
		branch:    b,
		route:     route,
		publisher: publisher,
		clock:     b.options.Clock,
		release:   stop,
	}
	if err := publisher.server.AcceptAction(); err != nil {
		return nil, fmt.Errorf("ingest: accepting the publish on %s: %w", b.input.Name, err)
	}
	producer.reader = &gortmplib.Reader{Conn: publisher.server}
	if err := producer.reader.Initialize(); err != nil {
		return nil, fmt.Errorf("ingest: reading the tracks of the publish on %s: %w", b.input.Name, err)
	}
	if err := producer.bind(producer.reader.Tracks()); err != nil {
		return nil, err
	}
	// The extended sequence header the library's reader drops (#167), read off
	// the connection the reader reads through. It is installed after
	// Initialize because that is the call that replaces Conn with the
	// rewindable one, and after bind because the tap compares what it reads
	// against the epoch bind has just minted.
	producer.reader.Conn = &ertmpSequenceTap{
		Conn: producer.reader.Conn, on: producer.onSequenceStart, onAudio: producer.onAudioConfig,
	}
	started = true
	return producer, nil
}

// ertmpSequenceTap is the local reader over the Enhanced RTMP extended video
// tag, and it exists because gortmplib v1.0.7 does not dispatch one (#167).
//
// Reader.Read's switch names *message.Video, VideoExCodedFrames and
// VideoExFramesX and nothing else, so a VideoExSequenceStart falls off the end
// of it and Read returns nil — and OnDataH264/OnDataH265 carry no case for one
// either. The FourCC path's sequence header is therefore invisible: every HEVC
// publisher's, and every AVC publisher's that declared a FourCC. An OBS-class
// encoder that changes its parameter sets mid-stream would go on air under the
// old init until the next publish, which is exactly the half of MEDIA-2 the
// legacy in-band header already has.
//
// It is a tap on the reader's own connection rather than a second reader
// because a message is delivered exactly once. gortmplib.Conn is an exported
// interface and Reader.Conn an exported field, so the message is read here,
// observed, and handed on unchanged: the reader still drops it, the epoch opens
// through the same internal/paramsets path the in-band header uses, and nothing
// in the dependency is vendored or patched.
//
// Wrapping the rewindable connection replays the *opening* sequence start
// through this tap too, which is why the comparison against the epoch in force
// is not an optimisation here: bind has already minted that epoch off the
// track, and without the comparison one announcement would open two.
//
// The same holds for audio (#1144): OnDataMPEG4Audio calls back for access units
// only, so an AAC config, legacy or extended, is read here as well.
type ertmpSequenceTap struct {
	gortmplib.Conn
	on      func(*message.VideoExSequenceStart)
	onAudio func(*mpeg4audio.AudioSpecificConfig)
}

func (t *ertmpSequenceTap) Read() (message.Message, error) {
	msg, err := t.Conn.Read()
	if err != nil {
		return nil, err
	}
	switch tag := msg.(type) {
	case *message.Audio:
		if tag.Codec == message.CodecMPEG4Audio && tag.AACType == message.AudioAACTypeConfig {
			t.onAudio(tag.AACConfig)
		}
	case *message.AudioExSequenceStart:
		if tag.FourCC == message.FourCCMP4A {
			t.onAudio(tag.AACConfig)
		}
	case *message.AudioExMultitrack:
		if wrapped, ok := tag.Wrapped.(*message.AudioExSequenceStart); ok && tag.TrackID == 0 && wrapped.FourCC == message.FourCCMP4A {
			t.onAudio(wrapped.AACConfig)
		}
	case *message.VideoExSequenceStart:
		t.on(tag)
	case *message.VideoExMultitrack:
		// One video track is all this door binds (claim), so track zero is the
		// only one an epoch here can belong to.
		if wrapped, ok := tag.Wrapped.(*message.VideoExSequenceStart); ok && tag.TrackID == 0 {
			t.on(wrapped)
		}
	}
	return msg, nil
}

// bind is gate two and the track binding in one pass, because they are one
// decision: which of this publisher's tracks this input carries, and whether it
// can carry them at all.
//
// **The switch is exhaustive over the library's codec set and its default
// refuses.** That is the whole of why it is written out rather than as a pair of
// positive cases: a gortmplib bump that adds a codec must not widen this door
// silently, and a codec this packager has never carried must not arrive as a
// track with no parameter sets and a sample nothing can describe.
//
// **One video and one audio track, and a second of a kind is refused by name.**
// A demuxed input disambiguates two streams of one kind with the operator's own
// pid selector (internal/config's #Address), and an eRTMP publish has no PIDs to
// select on — so matching by arrival order would be this file guessing which of
// two video tracks is the ladder's. Enhanced RTMP multitrack needs a wider
// selector in the schema and it is not built here; internal/demux takes the
// same posture for the same reason (its unsupportedOnce).
func (p *ertmpProducer) bind(tracks []*gortmplib.Track) error {
	for _, declared := range p.branch.input.Tracks {
		switch declared.Kind {
		case demux.KindVideo:
			p.video = declared.ID
		case demux.KindAudio:
			p.audio = declared.ID
		}
	}

	var video, audio *gortmplib.Track
	for _, track := range tracks {
		switch codec := track.Codec.(type) {
		// The admitted four. Each one's parameter sets come off the track and
		// not off the bitstream, which is what an out-of-band sequence header
		// is for.
		case *codecs.H264:
			if second, err := p.claim(&video, track, "avc1"); second {
				return err
			}
			p.videoCodec = api.CodecAVC
			sets, err := ertmpVideoEpoch(api.CodecAVC, [][]byte{codec.SPS, codec.PPS})
			if err != nil {
				return p.refuseSequenceHeader("avc1", "AVC", true, err)
			}
			p.openVideo(sets)
		case *codecs.H265:
			if second, err := p.claim(&video, track, "hvc1"); second {
				return err
			}
			p.videoCodec = api.CodecHEVC
			sets, err := ertmpVideoEpoch(api.CodecHEVC, [][]byte{codec.VPS, codec.SPS, codec.PPS})
			if err != nil {
				return p.refuseSequenceHeader("hvc1", "HEVC", true, err)
			}
			p.openVideo(sets)
		case *codecs.MPEG4Audio:
			if second, err := p.claim(&audio, track, "mp4a"); second {
				return err
			}
			sets, err := ertmpAACEpoch(codec)
			if err != nil {
				return p.refuseSequenceHeader("mp4a", "AAC", false, err)
			}
			p.pendingAudio, p.audioEpoch = sets, sets
		case *codecs.AC3:
			if second, err := p.claim(&audio, track, "ac-3"); second {
				return err
			}
			// AC-3's epoch record is a dac3 box and gortmplib's track carries
			// only a sample rate and a channel count, so the record is built
			// from the first syncframe instead — in the callback, which is the
			// first place the bytes exist.

		// The four refused by name. This is gate two: on air, because a
		// publisher's tracks cannot be known any earlier, and counted under the
		// same reason as gate one so that an operator watching
		// open_origin_ingest_refusals_total sees one number for "a codec I
		// cannot carry" however it was declared.
		case *codecs.AV1:
			return p.refuseCodec("av01", codec.IsVideo())
		case *codecs.VP9:
			return p.refuseCodec("vp09", codec.IsVideo())
		case *codecs.Opus:
			return p.refuseCodec("Opus", codec.IsVideo())
		case *codecs.FLAC:
			return p.refuseCodec("fLaC", codec.IsVideo())

		// The rest of the library's set, refused for the same reason and named
		// individually so the log line says what arrived rather than "%T".
		case *codecs.MPEG1Audio:
			return p.refuseCodec(".mp3", codec.IsVideo())
		case *codecs.G711:
			return p.refuseCodec("g711", codec.IsVideo())
		case *codecs.LPCM:
			return p.refuseCodec("lpcm", codec.IsVideo())

		default:
			// The fail-closed default. A gortmplib bump that adds a codec
			// reaches here, and reaching here is a refusal.
			return p.refuseCodec(fmt.Sprintf("%T", track.Codec), false)
		}
	}

	if video != nil && p.video == "" {
		return fmt.Errorf("ingest: the publish on %s carries video and the input declares no video track",
			p.branch.input.Name)
	}
	if audio != nil && p.audio == "" {
		return fmt.Errorf("ingest: the publish on %s carries audio and the input declares no audio track",
			p.branch.input.Name)
	}
	if video == nil && audio == nil {
		return fmt.Errorf("ingest: the publish on %s offered no track this build can carry",
			p.branch.input.Name)
	}

	if p.reader == nil {
		// The gate on its own, which is what a test that drives it without a
		// publisher has: the callbacks belong to a reader and the decision
		// above does not.
		return nil
	}
	if video != nil {
		switch p.videoCodec {
		case api.CodecHEVC:
			p.reader.OnDataH265(video, p.onVideo)
		default:
			p.reader.OnDataH264(video, p.onVideo)
		}
	}
	if audio != nil {
		switch audio.Codec.(type) {
		case *codecs.AC3:
			p.reader.OnDataAC3(audio, p.onAC3)
		default:
			p.reader.OnDataMPEG4Audio(audio, p.onAAC)
		}
	}
	return nil
}

// claim records the one track of a kind this publish may have, and refuses a
// second by name.
func (p *ertmpProducer) claim(held **gortmplib.Track, track *gortmplib.Track, name string) (bool, error) {
	if *held == nil {
		*held = track
		return false, nil
	}
	p.publisher.refuse(RefusedTracks)
	kind := "audio"
	if track.Codec.IsVideo() {
		kind = "video"
	}
	p.publisher.said.warn(p.branch.log, RefusedTracks, p.declared(),
		"this publish offers more than one stream of a kind and one of them is refused; "+
			"Enhanced RTMP multitrack needs a track selector this schema does not have yet",
		"kind", kind, "fourCC", name, "peer", p.publisher.peer)
	return true, fmt.Errorf("ingest: the publish on %s offers a second %s stream (%s)",
		p.branch.input.Name, kind, name)
}

// refuseSequenceHeader is the refusal a sequence header internal/paramsets
// cannot use earns (#178).
//
// It is a refusal of the *parameters* and not of the codec, which is why it is
// counted under a different reason from the unpackaged-codec gate's and why its
// message says so: the codec is one this door admits, so an operator who read
// "cannot carry avc1" would go looking for the wrong thing. What they need is
// the reader's own words, so the cause travels into the line unwrapped.
//
// The reason is RefusedInitUnpackageable, which is the CMAF-Ingest door's label
// for this same fact, and it was RefusedUnsupportedCodec until #180 — a label
// that door spends on a codec it has no packager for at all. One fact, one
// label, whichever door met it (MON-12).
//
// Before this existed the three call sites below returned the error and nothing
// else. The connection was dropped correctly — the error travels bind →
// newERTMPProducer, which hangs up and releases the route
// — but publisher.refuse is the only path that moves
// open_origin_ingest_refusals_total, so an operator whose encoder sent an
// AudioSpecificConfig with no channel configuration saw the publish drop with no
// counter and no line saying why. #177 made that refusal reachable by teaching
// internal/paramsets to bound the config; #163's table found the accounting.
func (p *ertmpProducer) refuseSequenceHeader(fourCC, codec string, video bool, cause error) error {
	p.publisher.refuse(RefusedInitUnpackageable)
	kind := "audio"
	if video {
		kind = "video"
	}
	p.publisher.said.warn(p.branch.log, RefusedInitUnpackageable, p.declared(),
		"this publish sends a sequence header this build cannot carry and is refused; "+
			"the codec itself is one this door admits, so it is the parameters that no reader here can use",
		"gate", "track", "kind", kind, "fourCC", fourCC, "peer", p.publisher.peer, "reason", cause)
	return fmt.Errorf("ingest: the %s sequence header on %s: %w", codec, p.branch.input.Name, cause)
}

// declared is the declared route this producer's refusals are logged under.
func (p *ertmpProducer) declared() string {
	return ertmpRouteID{channel: p.branch.options.Channel, input: p.branch.input.Name}.String()
}

// refuseCodec is gate two's refusal: counted, named in the log with the gate
// that caught it, and returned so the branch drops the publish.
func (p *ertmpProducer) refuseCodec(name string, video bool) error {
	p.publisher.refuse(RefusedUnsupportedCodec)
	kind := "audio"
	if video {
		kind = "video"
	}
	p.publisher.said.warn(p.branch.log, RefusedUnsupportedCodec, p.declared(),
		"this publish sends a codec this build cannot carry and is refused; "+
			"the encoder declared no codec list at connect, so the refusal is on air",
		"gate", "track", "kind", kind, "fourCC", name, "peer", p.publisher.peer,
		"carried", "avc1, hvc1, mp4a, ac-3")
	return fmt.Errorf("ingest: the publish on %s sends %s, which this build cannot carry",
		p.branch.input.Name, name)
}

// Produce reads until the publisher has delivered at least one access unit.
func (p *ertmpProducer) Produce(ctx context.Context, units *[]api.MediaUnit) error {
	for len(p.queue) == 0 {
		if ctx.Err() != nil {
			// The cancelled read: the pipeline is stopping, and there is
			// nothing to hand over. The branch's loop sees the same
			// cancellation and returns without reporting a loss.
			return nil
		}
		if err := p.reader.Read(); err != nil {
			if ctx.Err() != nil {
				return nil
			}
			// A TCP close is observed synchronously, which is what makes a
			// disconnect an immediate SourceLost rather than one that waits
			// for a heartbeat boundary.
			return fmt.Errorf("ingest: reading the publish on %s: %w", p.branch.input.Name, err)
		}
	}
	*units = append(*units, p.queue...)
	p.queue = p.queue[:0]
	return nil
}

// Close releases the publish and the door slot it held.
func (p *ertmpProducer) Close() error {
	if p.release != nil {
		p.release()
		p.release = nil
	}
	p.publisher.hangUp()
	p.route.router.release(p.route, p.publisher)
	return nil
}

// abandoned counts on ERTMPIngestEdge the tail of a batch Produce handed over
// and a stopping branch never forwarded (#827). Produce empties the queue into
// the batch, so Close has nothing left to count and each unit is counted once.
func (p *ertmpProducer) abandoned(units []api.MediaUnit) {
	p.branch.report.droppedUnits(ERTMPIngestEdge, units)
}

// onVideo maps one video access unit.
//
// An access unit carrying no coded picture is not a sample: the legacy FLV
// video path delivers the sequence header through this same callback as an
// access unit of nothing but parameter sets (gortmplib's OnDataH264 on a
// VideoTypeConfig message), and a sample holding only an SPS and a PPS would
// reach the packager with a duration and no picture in it. So such an access
// unit is read for its parameter sets and dropped, which is also how a
// mid-stream sequence-header change opens a Configuration: the sets differ, the
// epoch becomes pending, and the next real picture carries it (ADR-0004).
//
// The Enhanced RTMP path announces the same change in a message of its own,
// which gortmplib's Reader.Read drops; onSequenceStart below is where that one
// arrives, and it opens the epoch on the same terms.
//
// The HDR SEI is read here too, because an access unit is the only place it
// travels (hdrsei.go). The epoch bind minted off the sequence header is only
// pending until the first coded picture, and an HDR publisher's first coded
// picture is the IRAP that carries the SEI. So the SEI joins that epoch before
// it is stamped: the channel sees one epoch with the HDR records in it, not one
// without them and a second with them.
func (p *ertmpProducer) onVideo(pts, dts time.Duration, au [][]byte) {
	unit, coded := ertmpVideoUnit(p.videoCodec, p.video, pts, dts, au)
	sets, err := ertmpSequenceHeader(p.videoCodec, au)
	if err != nil {
		p.branch.report.Dropped(p.branch.options.Edge, 1)
		p.branch.once("ertmp-paramsets",
			"a sequence header on this publish could not be read and the epoch it would have opened is ignored",
			"error", err)
	}
	// A new non-HDR SPS ends the HDR SEI in force before this unit's own SEI
	// is read, so what the unit carries still joins the epoch (#557).
	p.hdr.renew(sets, p.videoSets)
	if p.hdr.observe(p.videoCodec, au) || sets != nil {
		p.openVideo(sets)
	}
	if !coded {
		return
	}
	unit.ArrivalTS = p.clock.Now()
	if p.pendingVideo != nil {
		unit.ParamSets = p.pendingVideo
		p.pendingVideo = nil
	}
	p.queue = append(p.queue, unit)
}

// onSequenceStart reads one extended sequence header and opens the epoch it
// announces, on exactly the terms the in-band one gets: a repeat of the sets in
// force opens nothing, a change becomes pending, and the next coded picture
// carries it (ADR-0004). A header no reader can use is dropped and said once,
// the same answer onVideo gives — this is mid-publish, where the door's refusal
// is no longer available and dropping the announcement is what keeps the
// channel on air under the init it already has.
func (p *ertmpProducer) onSequenceStart(tag *message.VideoExSequenceStart) {
	sets, err := ertmpExtendedSequenceHeader(p.videoCodec, tag)
	if err != nil {
		p.branch.report.Dropped(p.branch.options.Edge, 1)
		p.branch.once("ertmp-paramsets",
			"a sequence header on this publish could not be read and the epoch it would have opened is ignored",
			"error", err)
		return
	}
	p.hdr.renew(sets, p.videoSets)
	p.openVideo(sets)
}

// openVideo makes an epoch pending unless it is the one in force: sets, or the
// parameter sets in force when sets is nil, joined with the HDR records in
// force. The comparison is made after the join. So a sequence header that
// restates the sets in force opens nothing, although it carries no SEI, and
// neither does an IRAP whose SEI the epoch already has.
func (p *ertmpProducer) openVideo(sets *api.ParamSets) {
	if sets != nil {
		p.videoSets = sets
	}
	if p.videoSets == nil {
		return
	}
	if next := p.hdr.epoch(p.videoSets); !sameParamSets(next, p.videoEpoch) {
		p.pendingVideo, p.videoEpoch = next, next
	}
}

// onAudioConfig opens the epoch an AAC config announces mid-publish, on the
// terms onSequenceStart gives video: the config in force opens nothing (the
// rewindable connection replays the opening one through the tap), a change
// becomes pending and the next access unit carries it, and one that cannot be
// read is dropped, counted and said once. Only an AAC track has one to open.
func (p *ertmpProducer) onAudioConfig(config *mpeg4audio.AudioSpecificConfig) {
	if p.audioEpoch == nil || p.audioEpoch.Codec != api.CodecAAC {
		return
	}
	sets, err := ertmpAACEpoch(&codecs.MPEG4Audio{Config: config})
	if err != nil {
		p.branch.report.Dropped(p.branch.options.Edge, 1)
		p.branch.once("ertmp-aac",
			"an AAC config on this publish could not be read and the epoch it would have opened is ignored",
			"error", err)
		return
	}
	if !sameParamSets(sets, p.audioEpoch) {
		p.pendingAudio, p.audioEpoch = sets, sets
	}
}

// onAAC maps one AAC access unit. The payload is the raw access unit with no
// ADTS header, which is what internal/demux's ADTS parser also emits, and DTS
// is PTS because an audio frame has no reordering to describe.
func (p *ertmpProducer) onAAC(pts time.Duration, au []byte) {
	p.audioUnit(pts, au, nil)
}

// onAC3 maps one AC-3 syncframe, and opens an epoch off the first one and off
// every one whose record differs from the one in force.
//
// The record is a dac3 box and gortmplib's *codecs.AC3 carries only a sample
// rate and a channel count, so it is built here from the syncframe's own
// bit-stream information — the same box internal/demux/es/ac3.go encodes from a
// transport stream, so an AC-3 track reaches the packager identically whichever
// door it came in by.
func (p *ertmpProducer) onAC3(pts time.Duration, frame []byte) {
	record, err := ac3Record(frame)
	if err != nil {
		p.branch.report.Dropped(p.branch.options.Edge, 1)
		p.branch.once("ertmp-ac3",
			"an AC-3 syncframe on this publish could not be read and is dropped",
			"error", err)
		return
	}
	// Every frame is compared, as the transport-stream parser does
	// (es/ac3.go): a publisher that goes from 2.0 to 5.1 mid-publish changes
	// the dac3 and so opens an epoch (#1144).
	sets := &api.ParamSets{Codec: api.CodecAC3, Records: [][]byte{record}}
	if sameParamSets(sets, p.audioEpoch) {
		sets = nil
	}
	p.audioUnit(pts, frame, sets)
}

// audioUnit is the shared tail of both audio callbacks.
func (p *ertmpProducer) audioUnit(pts time.Duration, payload []byte, opened *api.ParamSets) {
	if len(payload) == 0 {
		return
	}
	if opened != nil {
		p.pendingAudio, p.audioEpoch = opened, opened
	}
	unit := api.MediaUnit{
		TrackID:   p.audio,
		Payload:   bytes.Clone(payload),
		PTS:       durationToMillis(pts),
		ArrivalTS: p.clock.Now(),
		// An audio frame is a random-access point by construction: there is no
		// prediction across frames to resume from, which is the same answer
		// internal/demux's ADTS and AC-3 parsers give.
		RandomAccess: true,
	}
	unit.DTS = unit.PTS
	if p.pendingAudio != nil {
		unit.ParamSets = p.pendingAudio
		p.pendingAudio = nil
	}
	p.queue = append(p.queue, unit)
}

// durationToMillis is the whole of the timescale conversion, and it is a
// division rather than a rescale because the producer keeps the publisher's own
// resolution: gortmplib carries an FLV timestamp as a time.Duration built from
// integer milliseconds, so this recovers exactly the integer the wire had.
func durationToMillis(d time.Duration) int64 { return int64(d / time.Millisecond) }

// ertmpVideoUnit maps one video access unit's NAL units into a MediaUnit,
// reporting whether the access unit carried a coded picture at all.
//
// Three things happen here and each is a decision:
//
//   - The payload is re-framed as length-prefixed records with a four-byte
//     prefix, which is the shape internal/demux/es emits and internal/packager
//     writes into an mdat. gortmplib hands over the NAL units already split.
//   - Every NAL unit travels, parameter sets included. That is the AVC
//     parser's own posture — the bytes this packager writes are the bytes it
//     was given — and under Enhanced RTMP it costs nothing in the ordinary
//     case, because a sequence header is a message of its own and a picture
//     access unit does not normally carry one.
//   - RandomAccess is read off the bitstream and never off a container hint:
//     an IDR slice for AVC, any unit in the IRAP range for HEVC, which is the
//     same rule and the same range internal/demux/es uses (an open-GOP CRA is
//     a boundary a player can start at, and marking only IDR would refuse a
//     legal ladder a segment start).
func ertmpVideoUnit(
	codec api.CodecID, track api.TrackID, pts, dts time.Duration, au [][]byte,
) (api.MediaUnit, bool) {
	var (
		coded  bool
		random bool
		size   int
	)
	for _, nalu := range au {
		if len(nalu) == 0 {
			continue
		}
		vcl, irap := ertmpNALKind(codec, nalu)
		coded = coded || vcl
		random = random || irap
		size += 4 + len(nalu)
	}
	if !coded {
		return api.MediaUnit{}, false
	}

	payload := make([]byte, 0, size)
	for _, nalu := range au {
		if len(nalu) == 0 {
			continue
		}
		payload = binary.BigEndian.AppendUint32(payload, uint32(len(nalu)))
		payload = append(payload, nalu...)
	}
	return api.MediaUnit{
		TrackID:      track,
		Payload:      payload,
		PTS:          durationToMillis(pts),
		DTS:          durationToMillis(dts),
		RandomAccess: random,
	}, true
}

// The NAL unit types this file has an opinion about, restated from
// internal/demux/es rather than imported: this path shares no code with the
// demuxer by design (AD-2), and the two numbers are the standards' and not the
// tree's.
const (
	avcNALSliceIDR    = 5
	avcNALSliceNonIDR = 1
	avcNALSPS         = 7
	avcNALPPS         = 8

	// The IRAP range, BLA_W_LP (16) through RSV_IRAP_VCL23 (23), and the VCL
	// range below it: an HEVC VCL unit is type 0..31.
	hevcNALVCLLast   = 31
	hevcNALIRAPBegin = 16
	hevcNALIRAPEnd   = 23

	// The parameter sets, named individually because the extended sequence
	// header keeps one array per type and the records' order is part of the
	// epoch's value.
	hevcNALVPS = 32
	hevcNALSPS = 33
	hevcNALPPS = 34
)

// ertmpNALKind classifies one NAL unit: whether it codes a picture, and
// whether a decoder can start at it.
func ertmpNALKind(codec api.CodecID, nalu []byte) (vcl, irap bool) {
	switch codec {
	case api.CodecHEVC:
		kind := nalu[0] >> 1 & 0x3F
		return kind <= hevcNALVCLLast, kind >= hevcNALIRAPBegin && kind <= hevcNALIRAPEnd
	default:
		kind := nalu[0] & 0x1F
		return kind >= avcNALSliceNonIDR && kind <= avcNALSliceIDR, kind == avcNALSliceIDR
	}
}

// ertmpSequenceHeader extracts a parameter-set epoch from an access unit's NAL
// units, or nil when it carries none.
//
// It is the same function the sequence header and an in-band repeat go through,
// which is the point: a sequence header under Enhanced RTMP is a message of its
// own, under legacy FLV it is an access unit of parameter sets, and an encoder
// that re-sends its SPS on a bitrate change puts them in a picture access unit.
// Three shapes, one reading, one comparison against the epoch in force.
func ertmpSequenceHeader(codec api.CodecID, au [][]byte) (*api.ParamSets, error) {
	var records [][]byte
	for _, nalu := range au {
		if len(nalu) == 0 {
			continue
		}
		switch codec {
		case api.CodecHEVC:
			if kind := nalu[0] >> 1 & 0x3F; kind >= hevcNALVPS && kind <= hevcNALPPS {
				records = append(records, nalu)
			}
		default:
			if kind := nalu[0] & 0x1F; kind == avcNALSPS || kind == avcNALPPS {
				records = append(records, nalu)
			}
		}
	}
	if len(records) == 0 {
		return nil, nil
	}
	return ertmpVideoEpoch(codec, records)
}

// ertmpExtendedSequenceHeader is the same reading over the shape the legacy
// path does not have: the extended sequence start, whose parameter sets arrive
// as a decoder configuration out of band rather than as NAL units in an access
// unit. The epoch it returns goes through ertmpVideoEpoch, so a header this
// packager cannot use is refused here on the same terms.
//
// **The records are gathered by type and emitted in the bitstream's order.**
// A decoder configuration keeps one array per NAL type and says nothing about
// the order of the arrays, while two epochs are the same epoch only when their
// records are equal as an ordered sequence — so an announcement that listed its
// arrays the other way round would otherwise mint a Configuration on a stream
// that had not changed. VPS, SPS, PPS is the order bind minted the opening
// epoch in, and it is the order every comparison is against.
//
// **The FourCC is checked against the codec the track bound**, because the
// callbacks, the NAL reading and the epoch's records were all chosen when the
// track was bound: a publisher that changed codec mid-publish is a
// Configuration this door cannot mint, and saying so beats building an hvcC out
// of AVC parameter sets. AV1 and VP9 reach here only on a publish the FourCC
// gate already refused, and they are refused again rather than passed through.
func ertmpExtendedSequenceHeader(
	codec api.CodecID, tag *message.VideoExSequenceStart,
) (*api.ParamSets, error) {
	switch tag.FourCC {
	case message.FourCCHEVC:
		if codec != api.CodecHEVC || tag.HEVCConfig == nil {
			return nil, fmt.Errorf("an hvc1 sequence header arrived on a %q track", codec)
		}
		var vps, sps, pps [][]byte
		for _, array := range tag.HEVCConfig.NaluArrays {
			for _, nalu := range array.Nalus {
				switch array.NaluType {
				case hevcNALVPS:
					vps = append(vps, nalu.NALUnit)
				case hevcNALSPS:
					sps = append(sps, nalu.NALUnit)
				case hevcNALPPS:
					pps = append(pps, nalu.NALUnit)
				}
			}
		}
		return ertmpVideoEpoch(api.CodecHEVC, slices.Concat(vps, sps, pps))

	case message.FourCCAVC:
		if codec != api.CodecAVC || tag.AVCConfig == nil {
			return nil, fmt.Errorf("an avc1 sequence header arrived on a %q track", codec)
		}
		records := make([][]byte, 0,
			len(tag.AVCConfig.SequenceParameterSets)+len(tag.AVCConfig.PictureParameterSets))
		for _, set := range tag.AVCConfig.SequenceParameterSets {
			records = append(records, set.NALUnit)
		}
		for _, set := range tag.AVCConfig.PictureParameterSets {
			records = append(records, set.NALUnit)
		}
		return ertmpVideoEpoch(api.CodecAVC, records)

	default:
		return nil, fmt.Errorf("a sequence header arrived with fourCC %q, which this build cannot carry",
			[]byte{byte(tag.FourCC >> 24), byte(tag.FourCC >> 16), byte(tag.FourCC >> 8), byte(tag.FourCC)})
	}
}

// ertmpVideoEpoch validates a video epoch's records and packs them.
//
// It validates rather than merely packing, and the validation is
// internal/paramsets' own: a record set the packager cannot split into an avcC
// or an hvcC, or whose SPS no reader can size a picture from, is a publish this
// door must refuse — and finding that out here, where the failure names the
// sequence header, beats finding it out three stages later where it names an
// init segment. VideoDimensions and VideoCodecString are the two readers that
// decide whether a manifest can be written at all, so both are asked.
//
// The order of the records is part of the value (api.ParamSets), and it is the
// bitstream's: VPS, SPS, PPS as an HEVC sequence header carries them, SPS then
// PPS for AVC. Two epochs are the same epoch only when their records are equal
// as an ordered sequence, so a producer that reordered them would mint a
// Configuration on a stream that had not changed.
func ertmpVideoEpoch(codec api.CodecID, records [][]byte) (*api.ParamSets, error) {
	kept := make([][]byte, 0, len(records))
	for _, record := range records {
		if len(record) == 0 {
			continue
		}
		if len(record) > maxERTMPParamSet {
			return nil, fmt.Errorf("a parameter-set record of %d bytes exceeds the %d-byte bound",
				len(record), maxERTMPParamSet)
		}
		kept = append(kept, bytes.Clone(record))
	}
	if len(kept) == 0 {
		return nil, errors.New("a video sequence header carries no parameter set")
	}

	sets := &api.ParamSets{Codec: codec, Records: kept}
	switch codec {
	case api.CodecHEVC:
		if _, _, _, err := paramsets.SplitHEVC(kept); err != nil {
			return nil, err
		}
	default:
		if _, _, err := paramsets.SplitAVC(kept); err != nil {
			return nil, err
		}
	}
	if _, _, err := paramsets.VideoDimensions(*sets); err != nil {
		return nil, err
	}
	if _, err := paramsets.VideoCodecString(*sets); err != nil {
		return nil, err
	}
	return sets, nil
}

// ertmpAACEpoch turns the track's AudioSpecificConfig back into the record
// api.ParamSets carries.
//
// It re-encodes rather than keeping the bytes the wire carried, because
// gortmplib hands over a parsed struct and not the record — and the re-encoded
// form is what internal/demux's ADTS parser produces too, so an AAC track's
// epoch is the same value whichever door it came in by. That is what makes the
// slate's shared init (GEN-4) and the Configuration comparison work across a
// transport change.
func ertmpAACEpoch(codec *codecs.MPEG4Audio) (*api.ParamSets, error) {
	if codec == nil || codec.Config == nil {
		return nil, errors.New("the AAC track carries no AudioSpecificConfig")
	}
	record, err := codec.Config.Marshal()
	if err != nil {
		return nil, fmt.Errorf("re-encoding the AudioSpecificConfig: %w", err)
	}
	sets := &api.ParamSets{Codec: api.CodecAAC, Records: [][]byte{record}}
	if _, _, _, err := paramsets.AudioCodecString(*sets); err != nil {
		return nil, err
	}
	return sets, nil
}

// ac3Record encodes the dac3 box one AC-3 syncframe declares.
//
// The two parses are mediacommon's, which gortmplib already brings, and the box
// is mp4ff's, which this repository already has: the record is the encoded box
// because that is the raw-bytes shape api.ParamSets carries and the shape
// internal/packager decodes back.
func ac3Record(frame []byte) ([]byte, error) {
	var info ac3.SyncInfo
	if err := info.Unmarshal(frame); err != nil {
		return nil, fmt.Errorf("reading the AC-3 sync information: %w", err)
	}
	var bsi ac3.BSI
	if err := bsi.Unmarshal(frame[5:]); err != nil {
		return nil, fmt.Errorf("reading the AC-3 bit-stream information: %w", err)
	}
	lfe := byte(0)
	if bsi.LfeOn {
		lfe = 1
	}
	box := &mp4.Dac3Box{
		FSCod: info.Fscod, BSID: bsi.Bsid, BSMod: bsi.Bsmod,
		ACMod: bsi.Acmod, LFEOn: lfe,
		// The bit-rate code is the frame-size code without its padding bit,
		// which is the one field of the box the syncframe does not carry
		// directly (ETSI TS 102 366 F.4).
		BitRateCode: info.Frmsizecod >> 1,
	}
	var encoded bytes.Buffer
	if err := box.Encode(&encoded); err != nil {
		return nil, fmt.Errorf("encoding the dac3 record: %w", err)
	}
	return encoded.Bytes(), nil
}
