package ingest

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	srt "github.com/datarhei/gosrt"
	"github.com/datarhei/gosrt/circular"
	"github.com/datarhei/gosrt/packet"

	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// SRT, ING-4: a transport stream over a connection, in both directions.
//
// This file is the whole of it — the reader, the two modes, the streamid parser,
// the node-level door and the registration — and that is the registry's promise
// made good (registry.go): nothing shared is edited to add a transport.
//
// # It is a third datagram reader and not a third branch kind
//
// SRT carries MPEG-2 transport stream, so it goes behind the same producer seam
// UDP and RTP are behind (seam.go, m3-contribution AD-2): srtReader is a
// datagramReader, b.tsSession wraps it in the demux session every datagram
// transport shares, and the branch above it does not learn that a connection
// exists. That is what makes "the same capture over SRT is byte-identical to the
// same capture over UDP" true **by construction**: there is one demuxer, one
// grid and one set of parsers, and the only thing that can differ between two
// datagram transports is which bytes arrive. The lane measures it; the structure
// is what makes the measurement worth taking.
//
// It holds no reorder window, and FR-6 makes that a property rather than an
// omission — the same statement udpReader makes for the opposite reason. UDP has
// nothing to reorder by; SRT has already done it. TSBPD delivers in sequence or
// gives up on a packet and says so in its statistics, so a window here would be
// a second one in front of a transport that has its own, adding its latency to
// the one number an SRT deployment is actually tuned by.
//
// # The two modes are opposite deployments, and only one of them binds
//
// **Caller** mode is per input and binds nothing: it dials a peer from the
// branch's existing redial loop, whose flat one-second delay (composite.go) is
// exactly right for a connection that comes back when the network does.
//
// **Listener** mode is node-level. One socket for the node (listeners.srt), and
// a connection says which channel and input it is for in its streamid — so the
// admission decision happens in the accept path, before a single payload byte is
// read, which is ING-4's own wording. Three consequences do not exist for UDP,
// where the socket and the branch have one lifetime:
//
//   - The listener outlives a channel and predates it. A connection whose
//     streamid names a channel that is not running is refused at accept with its
//     own reason, and a channel that stops has its route removed without
//     dropping any other channel's connections.
//   - The branch finds the door rather than owning it. See theSRT.
//   - A panic in the admission decision must cost one connection. The decision
//     runs on the door's own accept goroutine, which is none of the three
//     goroutines guard.go already wraps, so it is wrapped here (Serve).
//
// # It is not an internal/output door
//
// internal/output binds the listeners a node terminates TLS on, and SRT
// terminates none: its encryption is AES with a pre-shared key negotiated in the
// handshake, on a UDP socket (m3-contribution AD-4). There is no net.Listener
// for that package to hand over, so this file binds the socket and cmd/open-origin
// starts it — which is stated in ingestDoors' own doc comment rather than left
// to be noticed.

// TransportSRT is the transport as the schema spells it.
const TransportSRT = "srt"

// The two directions, as #Address.mode spells them. They are declared here and
// not taken from internal/config because this package must not import that one
// (limits.go's header): the loader validates the word and this file acts on it.
const (
	SRTModeListener = "listener"
	SRTModeCaller   = "caller"
)

// The reasons an SRT door refuses, which are open_origin_ingest_refusals_total's
// reason label beside the limiter's three (limits.go). A closed set, bounded by
// this file and never by the wire: every value below is a conclusion this
// process reached, and none of them is a string the peer supplied (MON-12).
//
// They are distinct rather than folded into one "refused" because an operator
// does a different thing about each. A streamid this node cannot parse is a
// scan; one naming a channel that is not running is a channel to start or an
// encoder started early; one naming an input that is not an SRT input is a
// document to correct; an unencrypted peer on an input with a passphrase is a
// misconfigured encoder. One label for all of them would need a log dive to tell
// them apart, and the log is what MON-12's counters exist to save.
const (
	// RefusedStreamID is a streamid that is not a routable id at all — empty,
	// longer than the protocol permits, carrying a control character, or not
	// shaped like a route.
	RefusedStreamID = "streamid"

	// RefusedChannel is a well-formed streamid naming a channel this node does
	// not route.
	RefusedChannel = "channel"

	// RefusedInput is a well-formed streamid whose channel is routed and which
	// names an input that channel does not declare.
	RefusedInput = "input"

	// RefusedTransport is a streamid naming an input that exists and is not an
	// SRT listener-mode input — a UDP input, or an SRT caller.
	RefusedTransport = "transport"

	// RefusedStopped is a streamid naming a channel and input this node's
	// document declares and which is not running: the door is node-level, so it
	// is reachable before a channel starts and after it stops.
	RefusedStopped = "stopped"

	// RefusedEncryption is a connection to an input that has a passphrase, made
	// without encryption. It is refused before any key comparison, because
	// there is no key to compare.
	RefusedEncryption = "encryption"

	// RefusedPeer is a peer the input's source allowlist does not name. On UDP
	// and RTP an allowlist filters at the read, on unicast and multicast (IPv4
	// entries; udp.go), and on a group it is also the source-specific join; at
	// the SRT door it is this comparison.
	RefusedPeer = "peer"

	// RefusedRepublish is a second connection for a route that already has one,
	// queued for its input or bound by it.
	// SRT declares no republish policy of its own (#Address), so the answer is
	// the conservative one MEDIA-2 defaults to: the incumbent keeps the input,
	// because a stolen streamid must not be able to take a live channel off
	// air.
	RefusedRepublish = "republish"

	// RefusedDraining is a new session (an SRT connection, an eRTMP publish, a
	// CMAF-Ingest source not already publishing) that arrived while the node
	// drains (NFR-13, SM3). The sessions already live are kept until the
	// channels finish; a new one is work no viewer will see, so its encoder is
	// told to go elsewhere. Declared here and answered by every door, as
	// RefusedRepublish is: the vocabulary is the package's.
	RefusedDraining = "draining"
)

// maxStreamID is the longest streamid this door will look at, in bytes.
//
// It is the protocol's own bound, taken from the library rather than written out
// so that the two cannot disagree — and enforcing it here rather than trusting
// it is the point: the handshake extension is attacker-controlled, gosrt's own
// bound is on what it will *send*, and a bound this process does not check is a
// bound this process does not have against a peer that is not gosrt. It is
// checked before the id is split, parsed or looked up, so a long id costs one
// length comparison.
//
// One consequence is worth writing down where the next person looks: an
// over-long id cannot be produced by a gosrt peer at all, so the door's
// length refusal is unreachable from a test that dials one. Its coverage is the
// parser's table and the fuzz target, which is where a defence against a
// non-gosrt peer belongs anyway.
const maxStreamID = srt.MAX_STREAMID_SIZE

// srtReceiveBuffer is the SO_RCVBUF a door asks for on its UDP socket: libsrt's
// SRTO_UDP_RCVBUF default, 8192 packets of 1500 bytes, and not gosrt's
// ReceiverBufferSize, which is SRTO_RCVBUF, the protocol's own buffer. The OS
// clamps it to its cap and the door logs both at bind (#1359, user 2026-10-26).
const srtReceiveBuffer = 8192 * 1500

// srtStreamIDPrefix is SRT's own Access Control convention: a streamid beginning
// "#!::" is a comma-separated list of key=value pairs, of which "r" is the
// resource being asked for.
//
// Both forms are accepted — "#!::r=ladder/hi" and the bare "ladder/hi" — because
// both are what encoders in the field send, and refusing the standard one would
// make the feature unusable with the software that has it. Nothing else in the
// list is read: "m=publish" is the only other key a contribution encoder sends
// and this door receives in one direction only, so honouring it would be
// honouring a request to do what it already does.
const srtStreamIDPrefix = "#!::"

// srtResourceKey is the Access Control pair that carries the route.
const srtResourceKey = "r="

// The refusals parseStreamID produces. Named rather than formatted, so the table
// test asserts which rule fired and not how it was worded, and so the door maps
// each to its label without parsing a message.
var (
	errStreamIDEmpty   = errors.New("ingest: the connection presented no streamid")
	errStreamIDTooLong = errors.New("ingest: the streamid is longer than the protocol permits")
	errStreamIDControl = errors.New("ingest: the streamid carries a control character")
	errStreamIDShape   = errors.New("ingest: the streamid does not name one channel and one input")

	// errStreamIDAmbiguous is a route this parser would accept and its own
	// renderer could not reproduce. FuzzParseStreamID found it in twelve
	// bytes — see parseStreamID's round-trip paragraph.
	errStreamIDAmbiguous = errors.New(
		"ingest: the streamid names a route whose own rendering is the access-control syntax")
)

// The refusals the route lookup and the admission checks produce.
var (
	errUnknownChannel = errors.New("ingest: the streamid names a channel this node does not route")
	errUnknownInput   = errors.New("ingest: the streamid names an input that channel does not declare")
	errNotSRTInput    = errors.New("ingest: the streamid names an input that is not an SRT listener input")
	errChannelStopped = errors.New("ingest: the streamid names a channel that is not running")
	errPeerNotAllowed = errors.New("ingest: the peer is not named by this input's source allowlist")
	errNotEncrypted   = errors.New("ingest: the input expects a passphrase and the connection is not encrypted")
	errAlreadyBound   = errors.New("ingest: this input already has a connection")
)

// errNoSRTDoor is a listener-mode input on a node that bound no srt door. The
// loader refuses a document that declares such an input and no listeners.srt,
// and a running node refuses a generation that adds one behind a door it did
// not bind (internal/config's checkRouting and InputsBehindAnUnboundDoor, #776),
// so no document reaches here. It is the floor under them, for a channel built
// some other way: a refusal at dial, named.
var errNoSRTDoor = errors.New(
	"ingest: this node binds no srt listener, so a listener-mode input can never be reached")

// SRTRoute is what a streamid resolves to: one channel and one input.
//
// It is the door's routing key and it is matched **exactly**. A prefix match
// would let one input claim another's feed, which is the reason #Address's own
// streamid comment gives for the same rule.
//
// Exported because the composition root has to build one: it resolves each SRT
// input's #SecretRef and hands the values down keyed by the route they belong
// to, so the key type has to be nameable from outside this package. Nothing
// else about the routing is.
type SRTRoute struct{ Channel, Input string }

func (r SRTRoute) String() string { return r.Channel + "/" + r.Input }

// parseStreamID turns the streamid a connection presented into the route it
// names, or reports why it is not a route.
//
// It is a function of a string and nothing else — no door, no clock, no
// document — which is what makes it fuzzable (FuzzParseStreamID) and what makes
// its table test exhaustive over the shapes rather than illustrative.
//
// Every refusal here is reached **before the route is looked up and before a
// payload byte is read**, on a string that arrived in a handshake extension from
// an unauthenticated peer. So the order is cheapest first and allocation last: a
// length check, a scan for control characters, then one split.
//
// Control characters are refused rather than stripped, and that is the rule
// worth stating. A route this accepts is the routing key, and once a channel
// declares it, it reaches a log line, a SourceEvent detail and /api/streams; a
// newline in it is a forged log record and a NUL is a truncated one, and
// sanitising would mean two ids that differ only in an escape becoming one
// route. Refusing keeps the routing key and the rendered key the same string.
//
// A refusal never quotes the streamid, and neither does the door (#734,
// OPS-5). The string came from an unauthenticated peer and an encoder carries
// credentials in it — MediaMTX's documented SRT syntax is
// publish:<path>:<user>:<pass> — so a refused one is named by its declared
// parts only (SRTDoor.declaredRoute), and these errors name the rule it broke.
func parseStreamID(raw string) (SRTRoute, error) {
	if raw == "" {
		return SRTRoute{}, errStreamIDEmpty
	}
	if len(raw) > maxStreamID {
		return SRTRoute{}, fmt.Errorf("%w: %d bytes", errStreamIDTooLong, len(raw))
	}
	for i := range len(raw) {
		if raw[i] < 0x20 || raw[i] == 0x7f {
			return SRTRoute{}, fmt.Errorf("%w: 0x%02x at byte %d", errStreamIDControl, raw[i], i)
		}
	}

	resource := raw
	if after, wrapped := strings.CutPrefix(raw, srtStreamIDPrefix); wrapped {
		resource = ""
		for _, pair := range strings.Split(after, ",") {
			if value, isResource := strings.CutPrefix(pair, srtResourceKey); isResource {
				resource = value
				break
			}
		}
	}

	// A route this parser accepts has to be one its own renderer can reproduce,
	// and that is not a tidiness rule: SRTRoute.String() is what keys the
	// door's route table, what goes into a log line and into a
	// SourceEvent.Detail, and what api.SourceInfo.Endpoint renders. If a route
	// read off the wire renders to a string this parser resolves differently,
	// the routing key and the rendered key stop being the same string — which
	// is exactly the property the control-character rule above exists to keep.
	//
	// One shape breaks it, and FuzzParseStreamID found it in twelve bytes:
	// "#!::r=#!::/0" resolves its resource to "#!::/0", whose channel is the
	// access-control marker itself — and "#!::/0" re-parsed is read as a
	// wrapper with no r= pair, so it is refused. Refusing it here is refusing
	// the parser's side, which is the right side: the streamid is a wire string
	// the *encoder* types, so this function's acceptance set is the contract,
	// and a renderer that escaped instead would be inventing an encoding no
	// encoder knows how to type.
	//
	// The check is on the resource rather than on the rendering, so it costs
	// one prefix comparison rather than a second parse, and it is equivalent:
	// a resource begins with the marker exactly when the channel half does,
	// because the marker carries no separator.
	if strings.HasPrefix(resource, srtStreamIDPrefix) {
		return SRTRoute{}, errStreamIDAmbiguous
	}

	channel, input, split := strings.Cut(resource, "/")
	if !split || channel == "" || input == "" || strings.Contains(input, "/") {
		return SRTRoute{}, errStreamIDShape
	}
	return SRTRoute{Channel: channel, Input: input}, nil
}

// ParseStreamID is parseStreamID for internal/config, which refuses at load a
// listener-mode input whose streamid does not route to that input (#505). The
// loader and acceptSRTListener must read a streamid the same way, so the loader
// calls this parser rather than restating it.
func ParseStreamID(raw string) (SRTRoute, error) { return parseStreamID(raw) }

// srtReader is ING-4's producer: whole SRT messages of transport-stream payload,
// with the arrival meter that belongs to whoever is reading them.
//
// # The read buffer is sized from the library's own maximum message
//
// datagramSocket's buffer is 4·datagramSize + 1 (udp.go), and the odd byte is
// load-bearing there: a UDP read truncates to the buffer's length, so a cut
// landing on a whole number of 188-byte packets would parse as a transport
// stream that happens to end early, and the extra byte moves every truncation
// onto a length packets() already refuses.
//
// That hazard is different in kind here, so the trick is not what protects. SRT
// delivers **messages**: one ReadPacket returns one whole message, and the
// buffer is srt.MAX_PAYLOAD_SIZE — the largest message the protocol can carry
// at the maximum MSS, measured at 1456 bytes by the floor test — so no message
// the library can hand over is cut, and there is no stream that resumes
// mid-packet.
type srtReader struct {
	conn srtConn

	// peer is the far side's address, held rather than asked for per read: it
	// goes into the error a failed read returns, which is what carries the peer
	// into the SourceLost the branch emits. The passphrase is not here and
	// never was — a #SecretRef's value reaches this file as bytes the
	// composition root resolved, and no error or log line in it holds them
	// (OPS-5).
	peer   string
	buffer []byte

	clock  timing.Clock
	report report
	input  string
	edge   string

	// admitted is this connection's hold on the door's connection count and its
	// byte budget (limits.go). Nil on a caller-mode connection, which this node
	// opened itself and is therefore not admitting.
	admitted *Connection

	// release cancels the context.AfterFunc that closes the connection on
	// cancellation, so a branch that redials does not accumulate one
	// registration per bind on the pipeline context — datagramSocket's rule,
	// for datagramSocket's reason.
	release func() bool

	// statsClosed takes back the statistics read dialSRT handed the reporter
	// (MON-17), this connection's own and no newer one's. Nil once called.
	statsClosed func()

	// rate is this input's arrival meter (MON-3), accumulated on the read
	// loop's own goroutine and published once a window.
	rate rateMeter

	// next and seen are TLPKTDROP's accounting: the sequence number the next
	// message should carry, once one has been read. The protocol's receiver
	// gives up on a packet it can no longer deliver in time and delivers the
	// one after it; that is a gap at the demux edge and never a stall, so the
	// skip in sequence numbers is reported as it is read. The library counts
	// the same skipped holes in PktRecvLost, which stats exports as Dropped
	// (#2239); not in PktRecvDrop, which since gosrt v0.15.0 is libsrt's count:
	// those holes and, with them, packets that arrived and were not delivered,
	// because they could not be decrypted or did not fit the receive buffer
	// (#1352, congestion/live/receive.go).
	//
	// One hole is outside this count: one ahead of a connection's first
	// delivered packet, since the reader seeds next from that packet, while
	// PktRecvLost counts it from the handshake's initial sequence number. The
	// initial sequence number the handshake agreed would close it, and gosrt
	// v0.15.0 still keeps it private: counting it is owed until a gosrt tag
	// exposes it (#1359, user 2026-11-09).
	next circular.Number
	seen bool

	// header and read are the door's payload deadlines: how long the first
	// message may take to arrive, and each one after it (#285). They are this
	// reader's to enforce because gosrt's own SetReadDeadline was a no-op until
	// v0.14.0, and they are not the peer-idle timeout's job: that one is reset
	// by any packet, and a live peer acknowledges and keepalives whether or
	// not it has media, so an encoder whose capture has stalled never reaches
	// it. With a gosrt peer that has no media, gosrt repeats a
	// confirmed ACK and its ACKACK once a second (v0.13.0; v0.12.0 sent
	// none), so this holds for an idleTimeout above a second. Zero on both is
	// no bound.
	//
	// deadline closes the connection when a read outlasts its bound, which
	// ends a blocked Read and the session with it, and expired records that it
	// did so the loss names the clock rather than "connection closed". They are real
	// time and not the injected clock's, for the RTMP door's deadlines' reason:
	// nothing about media time is decided here.
	header, read time.Duration
	readField    string
	started      bool
	deadline     *time.Timer
	expired      atomic.Bool
}

// bound is the deadline on the next read and the field that set it: the header
// bound until a first message has arrived, and the read bound after it.
func (r *srtReader) bound() (time.Duration, string) {
	if !r.started && r.header > 0 {
		return r.header, "the srt door's readHeaderTimeout"
	}
	if r.readField != "" {
		return r.read, r.readField
	}
	return r.read, "the srt door's readTimeout"
}

// srtConn is the slice of gosrt's Conn this reader uses, declared here for the
// reason Reporter is declared in this package: it is the documentation of what
// the reader needs from a connection, and it is what lets a test script the
// sequence numbers and statistics a TLPKTDROP gap leaves without a relay that
// withholds a packet (srtdrop_test.go).
type srtConn interface {
	ReadPacket() (packet.Packet, error)
	Stats(s *srt.Statistics)
	Close() error
}

// ReadDatagram takes one message off the connection, accounts it against the
// door's byte budget, meters it, and reports the instant it arrived.
//
// The arrival comes off the injected clock, which is the whole of NFR-5 on this
// path — it becomes api.MediaUnit.ArrivalTS, and a scripted-clock test and a
// live node have to agree about the same line.
//
// Each read is under the door's payload deadline, re-armed per message, so a
// peer that keeps sending never approaches it; one that stops is closed at it,
// and the loss names the field that ended it.
func (r *srtReader) ReadDatagram(ctx context.Context) ([]byte, time.Time, error) {
	bound, field := r.bound()
	if bound > 0 {
		if r.deadline == nil {
			r.deadline = time.AfterFunc(bound, func() {
				r.expired.Store(true)
				_ = r.conn.Close()
			})
		} else {
			r.deadline.Reset(bound)
		}
	}
	p, err := r.conn.ReadPacket()
	if r.deadline != nil {
		r.deadline.Stop()
	}
	if err != nil {
		if ctx.Err() != nil {
			// The cancelled read: the context closed the connection and there
			// is nothing to demux. tsSession reads the nil payload as exactly
			// that, and the branch's loop sees the same cancellation and
			// returns without reporting a loss.
			return nil, time.Time{}, nil
		}
		if r.expired.Load() {
			return nil, time.Time{}, fmt.Errorf("ingest: %s from %s delivered no payload for %s of %s",
				r.input, r.peer, field, bound)
		}
		return nil, time.Time{}, fmt.Errorf("ingest: reading %s from %s: %w", r.input, r.peer, err)
	}
	r.started = true
	arrival := r.clock.Now()
	read := copy(r.buffer, p.Data())
	sequence := p.Header().PacketSequenceNumber
	p.Decommission()

	// The byte bound, before the demux and before the meter, because that is
	// where ING-12 states it: the cost this bound protects is the parser's, so
	// the refusal has to come before the parse. A refusal is this connection's
	// and not the door's — the caller closes it and the door goes on admitting
	// others — which is what returning the error does: the branch reports
	// SourceLost and waits for the next connection.
	if r.admitted != nil {
		if err := r.admitted.Deliver(read); err != nil {
			return nil, time.Time{}, fmt.Errorf("ingest: %s from %s: %w", r.input, r.peer, err)
		}
	}

	if bits, packets, ready := r.rate.observe(read, arrival); ready {
		r.report.IngestRate(r.input, bits, packets, arrival)
	}
	r.countDrops(sequence)
	return r.buffer[:read], arrival, nil
}

// countDrops reports what TSBPD gave up on before this message, as a gap on
// the ingest-demux edge: the sequence numbers between the one expected and the
// one that arrived. The library hands messages over in order and ends the read
// on one behind the expected (ReadPacket), so the gap is only ever forward. A
// hole before the first delivered packet is not counted (srtReader.next).
//
// It is a counted gap and never a stall, which is the whole of this transport's
// loss story below the branch: the receiver decided a packet could no longer be
// delivered inside its latency window, delivered what it had, and the reader
// returns to reading. The count is the protocol's own, so it is a measurement
// rather than an inference — unlike plain UDP, where the same series is close to
// blind to the wire (open_origin_dropped_units_total's own description says so).
func (r *srtReader) countDrops(sequence circular.Number) {
	if r.seen && sequence.Gt(r.next) {
		r.report.Dropped(r.edge, int(r.next.Distance(sequence)))
	}
	r.next, r.seen = sequence.Inc(), true
}

// Depth is zero because this reader holds nothing back, and FR-6 makes the zero
// a statement: SRT's own receiver has already reordered, so there is no second
// window here to occupy. See datagramReader.Depth for why the zero is reported
// rather than left out.
func (r *srtReader) Depth() int { return 0 }

// Close releases the connection and the door capacity it held.
//
// Both, in that order, and idempotently under api.IngestSource.Close's rule:
// Connection.Close is what hands the door back its connection count, and a
// teardown that forgot it would leak the door's own capacity one dead encoder at
// a time.
func (r *srtReader) Close() error {
	if r.statsClosed != nil {
		r.statsClosed()
		r.statsClosed = nil
	}
	if r.release != nil {
		r.release()
		r.release = nil
	}
	err := r.conn.Close()
	if r.admitted != nil {
		r.admitted.Close()
	}
	return err
}

// SRTStats is what one SRT connection's own statistics say about its link
// (MON-17): the smoothed round-trip time, and the receiver's packets dropped
// (given up on, not received or recovered in time for its latency window) and
// lost (found missing, whether or not a retransmission recovered them), each
// since the connection opened. Dropped is gosrt's PktRecvLost, the holes TSBPD
// skipped, and not its PktRecvDrop, which adds packets that did arrive and
// were not delivered (#2239). Lost is gosrt's PktRecvLoss, libsrt's
// pktRcvLossTotal.
type SRTStats struct {
	RTT           time.Duration
	Dropped, Lost uint64
}

// stats reads the connection's statistics. gosrt's Stats takes the
// connection's own locks and reads nothing Close frees, so a read that races
// the connection's close returns its last counts rather than failing.
func (r *srtReader) stats() SRTStats {
	var s srt.Statistics
	r.conn.Stats(&s)
	return SRTStats{
		RTT:     time.Duration(s.Instantaneous.MsRTT * float64(time.Millisecond)),
		Dropped: s.Accumulated.PktRecvLost,
		Lost:    s.Accumulated.PktRecvLoss,
	}
}

// dialSRT opens one SRT session in whichever direction the input declared.
func dialSRT(ctx context.Context, b *branch) (session, error) {
	var (
		taken srtConnection
		err   error
	)
	switch b.input.Address.Mode {
	case SRTModeCaller:
		taken, err = dialSRTCaller(b)
	case SRTModeListener:
		taken, err = acceptSRTListener(ctx, b)
	default:
		// #Address makes mode a required two-value disjunction, so this is a
		// hand-built InputSpec rather than an operator's document.
		err = fmt.Errorf("ingest: input %s declares srt mode %q, which is neither %q nor %q",
			b.input.Name, b.input.Address.Mode, SRTModeListener, SRTModeCaller)
	}
	if err != nil {
		return nil, err
	}

	// The connection and its door hold are released on every way out but the
	// one that hands them to the session, a panic included (#610 on SRT): the
	// branch's guard recovers a panic further up, so nothing on the error path
	// would run for one, and the open connection would make the door refuse the
	// reconnecting encoder as a republish of a dead one.
	started := false
	var stop func() bool
	defer func() {
		if !started {
			if stop != nil {
				stop()
			}
			_ = taken.conn.Close()
			if taken.held != nil {
				taken.held.Close()
			}
		}
	}()

	// The latency the handshake settled on, which is the larger of the two
	// ends' and so not necessarily the one this node configured (#272). Read
	// once per connection because it is fixed for a connection's life.
	var stats srt.Statistics
	taken.conn.Stats(&stats)
	negotiated := time.Duration(stats.Instantaneous.MsRecvTsbPdDelay) * time.Millisecond
	b.report.SRTLatency(b.input.Name, negotiated)
	b.log.Info("the srt connection negotiated its latency", "peer", taken.peer,
		"mode", b.input.Address.Mode, "latency", negotiated, "configured", configuredSRTLatency(b))

	stop = context.AfterFunc(ctx, func() { _ = taken.conn.Close() })
	reader := &srtReader{
		conn:      taken.conn,
		peer:      taken.peer,
		buffer:    make([]byte, srt.MAX_PAYLOAD_SIZE),
		clock:     b.options.Clock,
		report:    b.report,
		input:     b.input.Name,
		edge:      b.options.Edge,
		admitted:  taken.held,
		release:   stop,
		header:    taken.header,
		read:      taken.read,
		readField: taken.readField,
	}
	// The connection's own statistics are read when they are asked for, at
	// scrape time (MON-17): handed over here and taken back in Close, which
	// tsSession's failure also runs.
	reader.statsClosed = b.report.SRTConnection(b.input.Name, reader.stats)
	sess, err := b.tsSession(reader)
	started = err == nil
	return sess, err
}

// srtConnection is one open connection as a dial hands it over: the connection,
// the peer it is with, and the door capacity it holds if a door admitted it.
type srtConnection struct {
	conn srtConn
	peer string
	held *Connection

	// header and read are the door's payload deadlines (SRTDoorOptions). Zero
	// on a caller-mode connection, which no door admitted. readField names
	// where read came from, for the loss that names it.
	header, read time.Duration
	readField    string
}

// dialSRTCaller dials the peer this input names.
//
// No rendezvous and no bonding: the library implements neither and this epic
// builds neither, so there is one direction to dial in and one connection to
// dial it with.
func dialSRTCaller(b *branch) (srtConnection, error) {
	config := srt.DefaultConfig()
	config.StreamId = b.input.Address.StreamID
	if latency := b.input.Address.Latency; latency > 0 {
		// One field and not three: gosrt reads a positive Latency as both the
		// receiver's and the peer's, which is what a document naming one number
		// means.
		config.Latency = latency
	}
	if passphrase := srtPassphrase(routeOf(b)); len(passphrase) > 0 {
		config.Passphrase = string(passphrase)
	}

	address := net.JoinHostPort(b.input.Address.Host, strconv.Itoa(b.input.Address.Port))
	conn, err := srt.Dial("srt", address, config)
	if err != nil {
		// The address and never the passphrase (OPS-5). Address.String() cannot
		// render one — it does not hold one — and neither does this line.
		if code, rejected := dialRejection(err); rejected {
			why := describeRejection(code)
			b.report.DialRejected(b.input.Name, why.reason)
			return srtConnection{}, fmt.Errorf("ingest: dialling %s: the peer rejected the connection for %s (%s, code %d: %s): %w",
				b.input.Address, why.reason, why.name, uint32(code), why.meaning, err)
		}
		return srtConnection{}, fmt.Errorf("ingest: dialling %s: %w", b.input.Address, err)
	}
	return srtConnection{conn: conn, peer: conn.RemoteAddr().String()}, nil
}

// configuredSRTLatency is the TSBPD delay this node asked for on one input's
// connections: the caller's own, or the door's for a listener, and the
// protocol's default where neither was set.
func configuredSRTLatency(b *branch) time.Duration {
	configured := b.input.Address.Latency
	if b.input.Address.Mode == SRTModeListener {
		configured = 0
		if door := srtDoor(); door != nil {
			configured = door.Latency()
		}
	}
	if configured <= 0 {
		configured = srt.DefaultConfig().ReceiverLatency
	}
	return configured
}

// The reasons a peer rejects this node's dial, which are
// open_origin_ingest_dial_rejections_total's reason label (#272). A closed set
// this file maps the protocol's reject codes onto, so the peer's own number
// never becomes a label (MON-12); the exact code goes in the log line.
//
// They are not the Refused* vocabulary, because the direction is the other
// one: a refusal is this node's door turning a peer away, and a rejection is a
// peer turning this node away. The two words that mean the same fix at both
// ends are spelled the same.
const (
	// RejectedEncryption is SRT_REJ_UNSECURE: one end has a passphrase and the
	// other has none.
	RejectedEncryption = "encryption"

	// RejectedPassphrase is SRT_REJ_BADSECRET: both ends have a passphrase and
	// they differ.
	RejectedPassphrase = "passphrase"

	// RejectedRefused is the peer's application saying no without saying why:
	// SRT_REJ_PEER, and access control's unauthorized and forbidden.
	RejectedRefused = "refused"

	// RejectedHandshake is SRT_REJ_ROGUE and access control's bad request: the
	// peer did not accept something this node sent in the handshake. A
	// open-origin door answers it for a streamid it does not route.
	RejectedHandshake = "handshake"

	// RejectedResource is access control saying the streamid names nothing the
	// peer will serve in that mode or format.
	RejectedResource = "resource"

	// RejectedBusy is a peer that cannot take this connection now: a full
	// backlog, no resources, an overload, or a resource already being
	// published.
	RejectedBusy = "busy"

	// RejectedIncompatible is a peer this node cannot talk to at all: version,
	// message API, congestion control, packet filter or group.
	RejectedIncompatible = "incompatible"

	// RejectedPeerError is a fault the peer reported about itself.
	RejectedPeerError = "peer-error"

	// RejectedOther is a code this build does not name, including the
	// application-defined range.
	RejectedOther = "other"
)

// srtRejection is what one reject code means, in the three forms an operator
// reads it in: the protocol's own name, the label, and a sentence.
type srtRejection struct{ name, reason, meaning string }

// srtRejections names every reject code gosrt declares. SRT_REJX_* are the
// access-control codes (1400 and up) a listener answers a streamid with.
var srtRejections = map[srt.RejectionReason]srtRejection{
	srt.REJ_UNKNOWN:    {"SRT_REJ_UNKNOWN", RejectedPeerError, "the peer gave no reason"},
	srt.REJ_SYSTEM:     {"SRT_REJ_SYSTEM", RejectedPeerError, "a system call failed on the peer"},
	srt.REJ_PEER:       {"SRT_REJ_PEER", RejectedRefused, "the peer refused the connection"},
	srt.REJ_RESOURCE:   {"SRT_REJ_RESOURCE", RejectedBusy, "the peer could not allocate resources"},
	srt.REJ_ROGUE:      {"SRT_REJ_ROGUE", RejectedHandshake, "the peer did not accept the handshake, often the streamid"},
	srt.REJ_BACKLOG:    {"SRT_REJ_BACKLOG", RejectedBusy, "the peer's listen backlog is full"},
	srt.REJ_IPE:        {"SRT_REJ_IPE", RejectedPeerError, "an internal error on the peer"},
	srt.REJ_CLOSE:      {"SRT_REJ_CLOSE", RejectedPeerError, "the peer's socket is closing"},
	srt.REJ_VERSION:    {"SRT_REJ_VERSION", RejectedIncompatible, "the peer requires a newer SRT version"},
	srt.REJ_RDVCOOKIE:  {"SRT_REJ_RDVCOOKIE", RejectedIncompatible, "a rendezvous cookie collision"},
	srt.REJ_BADSECRET:  {"SRT_REJ_BADSECRET", RejectedPassphrase, "the passphrases differ"},
	srt.REJ_UNSECURE:   {"SRT_REJ_UNSECURE", RejectedEncryption, "one end has a passphrase and the other has none"},
	srt.REJ_MESSAGEAPI: {"SRT_REJ_MESSAGEAPI", RejectedIncompatible, "the ends disagree on message mode"},
	srt.REJ_CONGESTION: {"SRT_REJ_CONGESTION", RejectedIncompatible, "the ends disagree on congestion control"},
	srt.REJ_FILTER:     {"SRT_REJ_FILTER", RejectedIncompatible, "the ends disagree on the packet filter"},
	srt.REJ_GROUP:      {"SRT_REJ_GROUP", RejectedIncompatible, "the ends disagree on socket groups"},

	srt.REJX_BAD_REQUEST:   {"SRT_REJX_BAD_REQUEST", RejectedHandshake, "the peer could not parse the streamid"},
	srt.REJX_UNAUTHORIZED:  {"SRT_REJX_UNAUTHORIZED", RejectedRefused, "the peer did not authenticate this node"},
	srt.REJX_OVERLOAD:      {"SRT_REJX_OVERLOAD", RejectedBusy, "the peer is overloaded"},
	srt.REJX_FORBIDDEN:     {"SRT_REJX_FORBIDDEN", RejectedRefused, "the peer forbids this streamid"},
	srt.REJX_NOTFOUND:      {"SRT_REJX_NOTFOUND", RejectedResource, "the peer has no resource by this streamid"},
	srt.REJX_BAD_MODE:      {"SRT_REJX_BAD_MODE", RejectedResource, "the peer does not support the streamid's mode"},
	srt.REJX_UNACCEPTABLE:  {"SRT_REJX_UNACCEPTABLE", RejectedResource, "the peer cannot satisfy the streamid's parameters"},
	srt.REJX_CONFLICT:      {"SRT_REJX_CONFLICT", RejectedBusy, "the resource is already locked for publishing"},
	srt.REJX_NOTSUP_MEDIA:  {"SRT_REJX_NOTSUP_MEDIA", RejectedResource, "the peer does not support the media type"},
	srt.REJX_LOCKED:        {"SRT_REJX_LOCKED", RejectedBusy, "the resource is locked"},
	srt.REJX_FAILED_DEPEND: {"SRT_REJX_FAILED_DEPEND", RejectedPeerError, "a session this one depends on is gone"},
	srt.REJX_ISE:           {"SRT_REJX_ISE", RejectedPeerError, "an internal error on the peer"},
}

// describeRejection is what one reject code means, RejectedOther for a code
// this build does not name.
func describeRejection(code srt.RejectionReason) srtRejection {
	if known, named := srtRejections[code]; named {
		return known
	}
	return srtRejection{"an unnamed code", RejectedOther, "a code this build does not name"}
}

// srtRejectPrefix is how gosrt v0.15.0 renders a rejected dial: an unwrapped
// fmt.Errorf of the handshake type, whose String() writes a reject code in base
// 32 ("REJECT (vj)" is 1011). The library exposes no typed reason on Dial, so
// the code is read back out of that text — and a gosrt that changed the text
// would make every rejection an ordinary dial error again, which
// TestACallersRejectedDialIsCountedUnderItsReadableReason pins against the
// library itself.
const srtRejectPrefix = "connection rejected: REJECT ("

// dialRejection reports the reject code a failed dial carries, or false for a
// dial that failed some other way.
func dialRejection(err error) (srt.RejectionReason, bool) {
	_, rest, found := strings.Cut(err.Error(), srtRejectPrefix)
	if !found {
		return 0, false
	}
	digits, _, closed := strings.Cut(rest, ")")
	if !closed {
		return 0, false
	}
	code, parseErr := strconv.ParseUint(digits, 32, 32)
	if parseErr != nil {
		return 0, false
	}
	return srt.RejectionReason(code), true
}

// acceptSRTListener registers this input's route with the node's door and waits
// for a connection to arrive on it.
//
// It blocks, and the blocking is the design rather than a cost. A listener-mode
// input has no peer until one dials, so there is nothing to fail and nothing to
// retry: a branch waiting here is an input that is bound and silent, which is
// exactly the state the freshness SLI and the filler exist to cover — and it
// produces no SourceLost of its own, so a channel waiting for its first encoder
// does not log one a second.
//
// The route is registered once per branch and removed when the branch's context
// ends, not per dial. A route that came and went with each session would be
// missing for the second between a connection dropping and the branch coming
// back round the redial loop, and a reconnecting encoder would be refused as a
// stopped channel for exactly as long as it takes to reconnect.
func acceptSRTListener(ctx context.Context, b *branch) (srtConnection, error) {
	door := srtDoor()
	if door == nil {
		return srtConnection{}, errNoSRTDoor
	}
	route := routeOf(b)
	if declared, err := parseStreamID(b.input.Address.StreamID); err != nil {
		// checkRouting requires a streamid on a listener input, so this is a
		// document whose streamid is not a route: refused here rather than
		// registered as a route nothing can ever present.
		return srtConnection{}, fmt.Errorf("ingest: input %s: %w", b.input.Name, err)
	} else if declared != route {
		// The streamid an encoder presents is parsed into a route and the route
		// is what the table is keyed by, so a document whose streamid names
		// some other channel or input would register a route no connection to
		// this input could ever reach.
		return srtConnection{}, fmt.Errorf(
			"ingest: input %s declares the streamid %q, which routes to %s and not to %s",
			b.input.Name, b.input.Address.StreamID, declared, route)
	}

	// The channel's lossTimeout is its loss policy's, which internal/channel
	// hands every channel's composite whether or not it declares a standby.
	arriving, err := door.register(ctx, route, b.input.Address.AllowSources, b.options.Redundancy.Loss.LossTimeout, b.log)
	if err != nil {
		return srtConnection{}, err
	}
	select {
	case <-ctx.Done():
		return srtConnection{}, ctx.Err()
	case taken := <-arriving:
		return taken, nil
	}
}

// routeOf is the route one branch's input is reached at: its channel's name and
// its own.
//
// The channel comes off CompositeOptions and the input off the InputSpec, which
// is why nothing has to be plumbed through internal/channel for a door to know
// which input a connection is for.
func routeOf(b *branch) SRTRoute {
	return SRTRoute{Channel: string(b.options.Channel), Input: b.input.Name}
}

var (
	_ datagramReader   = (*srtReader)(nil)
	_ constructor      = newSRTSource
	_ srtConn          = (srt.Conn)(nil)
	_ api.IngestSource = (*branch)(nil)
)

// newSRTSource is ING-4's constructor: the same branch lifecycle every datagram
// transport shares, around one SRT dial.
var newSRTSource = branchSource(dialSRT)

// This file is the whole of SRT, registration included: nothing shared is
// edited to add or remove a transport (registry.go).
func init() { register(TransportSRT, newSRTSource) }

// theSRT is what the composition root resolved for SRT, or nil on a node that
// declares no SRT at all.
//
// A package-level handle, and it is the shape of the problem rather than a
// convenience. Both things in it are **node-level**: the door is bound by the
// composition root and outlives and predates every channel routed through it,
// and each input's passphrase is a #SecretRef resolved by the one component
// that may read the filesystem and the environment. CompositeOptions is per
// channel and is built by internal/channel, which would have to grow two fields
// and carry them for a transport it otherwise knows nothing about — so a branch
// finds these the same way it finds its transport constructor: through a table
// this package owns.
//
// The composition root installs it at bind, and around every generation it
// applies: before that generation's reconcile with the running inputs' keys
// and the next generation's together, and after it with the next's alone. The
// door, and the door's own key, are fixed at bind; only each input's passphrase
// is re-resolved.
//
// An atomic pointer rather than a variable with a mutex because it is written
// by the composition root and read by every SRT branch and by the door from
// their own goroutines. Each write swaps in a whole new value, so a reader sees
// one whole value or the next and never a mix. There is no operation that reads
// and writes it together.
var theSRT atomic.Pointer[SRTSettings]

// SRTSettings is everything the composition root resolves for SRT.
type SRTSettings struct {
	// Door is the node's SRT listener, or nil on a node whose document declares
	// no listeners.srt. A listener-mode input on such a node is refused at dial
	// and named, because nothing else in the process would ever say so.
	Door *SRTDoor

	// Passphrases is each declared SRT input's own pre-shared key, resolved
	// from its #Address.passphraseRef and keyed by the route it is reached at.
	//
	// Bytes and not a config.SecretRef, because internal/ingest must not import
	// internal/config (limits.go's header) — and the direction is the right one
	// anyway: the composition root resolves the reference and hands the value
	// down, so a credential exists in this package as a []byte with no idea
	// where it came from, and no log line here can name a reference it does not
	// hold (OPS-5).
	Passphrases map[SRTRoute][]byte
}

// InstallSRT makes the node's SRT settings reachable by the branches that need
// them, and returns what was installed before — so a caller can put it back,
// which is what a test that installs one needs.
//
// Called by the composition root; theSRT says when.
func InstallSRT(settings *SRTSettings) *SRTSettings { return theSRT.Swap(settings) }

func srtDoor() *SRTDoor {
	if settings := theSRT.Load(); settings != nil {
		return settings.Door
	}
	return nil
}

func srtPassphrase(route SRTRoute) []byte {
	if settings := theSRT.Load(); settings != nil {
		return settings.Passphrases[route]
	}
	return nil
}

// SRTDoorOptions is what a door is bound from.
type SRTDoorOptions struct {
	// Host and Port are where the door binds. An empty host binds every
	// interface, which is what a contribution door reachable from outside the
	// node wants and what #IngestDoor defaults to.
	Host string
	Port int

	// Limits are this door's bounds (ING-12, m3-contribution AD-9). Zero on any
	// of them is no limit.
	Limits Limits

	// Passphrase is the door's own pre-shared key, resolved from
	// listeners.srt.passphraseRef. It is the key every connection must present
	// unless the input it routes to declares one of its own; absent admits
	// unencrypted connections, which is what a closed contribution network on
	// its own VLAN wants and what no door reachable from the internet should
	// have.
	Passphrase []byte

	// Latency is the door's TSBPD delay, the one number an SRT deployment is
	// tuned by. Zero takes the protocol's own 120 ms default.
	Latency time.Duration

	// ReadHeaderTimeout, ReadTimeout and IdleTimeout are the door's connection
	// deadlines (listeners.srt, #285). ReadHeaderTimeout bounds the wait for an
	// admitted connection's first payload and ReadTimeout each one after it —
	// zero on the first takes the second, and zero on the second is no bound,
	// which is net/http's reading of the same pair. IdleTimeout is gosrt's
	// peer-idle timeout, reset by any packet at all; zero takes gosrt's own
	// five seconds.
	//
	// ReadTimeout is the door-wide override, and nil leaves each connection
	// the read bound its route registered: the lossTimeout of the channel it is
	// admitted to, so a live stack with no payload is ended when its channel
	// declares the input lost and not some unrelated time later (#2677 row 11).
	ReadHeaderTimeout time.Duration
	ReadTimeout       *time.Duration
	IdleTimeout       time.Duration

	// Clock paces the limiter. It is required, for NewLimiter's reason: a bound
	// nobody can test is a comment.
	Clock timing.Clock

	// Report receives the refusals. Nil reports nothing, which is what a test
	// that only cares about the decision wants.
	Report DoorReporter

	// Logger is where refusals are named, under refusalLog's rule. Nil
	// discards.
	Logger *slog.Logger

	// Declares is what the node's *document* says about a route the door has no
	// registration for, which is the question a node-level listener has to
	// answer and a per-input socket never does: a connection can arrive for a
	// channel that never existed, for one that exists and declares no such
	// input, for an input that is not an SRT input at all, and for one that is
	// all three and simply is not running yet. An operator does a different
	// thing about each, so each earns its own reason (MON-12's vocabulary is
	// closed, not small).
	//
	// It is a function and not a table because the answer follows the live
	// configuration: a SIGHUP that adds a channel must not leave this door
	// refusing its encoder as an unknown channel until the process restarts. It
	// reads the document and nothing else — no channel state, no hub snapshot —
	// because whether a channel is *running* is exactly what the registration
	// already says.
	//
	// Nil is honest rather than fatal: a door built without it reports every
	// unregistered route as a stopped one, which is what a test that only cares
	// about the routing wants.
	Declares func(channel, input string) RouteDeclaration

	// BindLater builds the door without binding its socket, which Bind does:
	// serve --takeover's door, whose port the running node's door holds until
	// it stops reading (#2264). gosrt owns its socket, so the door cannot be
	// passed as the datagram sockets are. Until Bind, Addr is the configured
	// address and Serve waits.
	BindLater bool
}

// RouteDeclaration is what the node's document says about a route, and it is the
// closed vocabulary behind four of this file's refusal reasons.
type RouteDeclaration int

const (
	// RouteUnknownChannel is a channel this node's document does not declare.
	RouteUnknownChannel RouteDeclaration = iota

	// RouteUnknownInput is a declared channel that declares no such input.
	RouteUnknownInput

	// RouteNotSRT is a declared input that is not an SRT listener-mode input —
	// a UDP or RTP input, or an SRT caller, which dials out and is never
	// reached through this door.
	RouteNotSRT

	// RouteDeclaredSRT is a declared SRT listener-mode input, which means the
	// only thing wrong is that its channel is not running.
	RouteDeclaredSRT
)

// SRTDoor is the node's SRT listener: one UDP socket, and every connection on it
// routed by its streamid.
//
// It is node-level and therefore has a lifetime of its own, which is the whole
// difference from a UDP input's socket. It binds before any channel is admitted
// and closes after the last one has stopped, and in between channels register
// and deregister routes on it — so a connection can arrive for a channel that
// has not started, for one that has stopped, or for one that never existed, and
// each of those is a refusal with its own reason rather than an accepted
// connection nothing reads.
type SRTDoor struct {
	// listen binds the socket, and is nil once it has or the door has closed;
	// ready is closed then. bindMu guards both and listener.
	bindMu   sync.Mutex
	listen   func() (srt.Listener, error)
	ready    chan struct{}
	listener srt.Listener
	address  string
	options  SRTDoorOptions
	limiter  *Limiter
	log      *slog.Logger

	// parse is parseStreamID, held as a field so that the containment the
	// accept loop promises can actually be asserted. A parser that panics is a
	// bug, and a bug cannot be scheduled — so the only way to show that a panic
	// in the admission decision costs one connection rather than the node's
	// whole SRT door is to substitute one that does (NFR-4, guard.go). It is
	// never set to anything else in this build.
	parse func(string) (SRTRoute, error)

	// handover, if set, runs in admit between Accept and the locked handover,
	// so a test can install a rotated key inside that gap (#1149). It is never
	// set in this build.
	handover func()

	mu     sync.Mutex
	routes map[SRTRoute]*srtRegistration

	// said is the door's refusal lines under refusalLog's rule (#1153).
	said *refusalLog

	// draining refuses every new connection. See SRTDoor.Drain.
	draining atomic.Bool
}

// srtRegistration is one listener-mode input's claim on a route: who holds it,
// where to hand a connection, and what the input will admit.
type srtRegistration struct {
	// owner is the branch's context, and it is what makes register idempotent
	// for the branch that already holds this route while still refusing a
	// second branch that wants it. A branch registers on every dial — the seam
	// gives it no other hook — and its context is the same one across every
	// session of its life, so the same branch coming back round its redial loop
	// is recognised and a different input asking for a taken route is not.
	owner context.Context

	// arriving carries the connection to the branch waiting in
	// acceptSRTListener. Buffered by one so the door never blocks on a branch
	// that has not come back round its redial loop yet — the input is between
	// connections then, and the one waiting is the next one, not a republish.
	arriving chan srtConnection

	// live is the door's hold on the connection this route last handed over,
	// and it is the whole of "is this input live" as the republish refusal
	// sees it — ertmpRoute.held's job on the RTMP door. The slot cannot answer
	// that: a running branch empties it the moment it binds, so a full slot
	// was the *third* caller and the second was queued behind a live encoder
	// to take the channel over when it dropped (#347). The hold is released
	// when the session ends (srtReader.Close), so a live one is an incumbent,
	// queued or bound. Guarded by the door's mutex.
	live *Connection

	// session is the connection live holds, and admittedWith the
	// CredentialDigest of the key it was admitted with: the input's own or the
	// door's, or none. A generation that installs another key for the route
	// ends it (CloseRotated, #781). The digest never leaves the process and is
	// never logged. Guarded by the door's mutex, as live is.
	session      srt.Conn
	admittedWith [sha256.Size]byte

	// allow is the input's source allowlist, as peer addresses. Empty admits
	// any peer.
	//
	// On UDP and RTP the same field filters at the read, on unicast and
	// multicast alike (udp.go, #826), and on a multicast group it is also the
	// source-specific join. Here it is a comparison this process makes on the
	// connection's peer address.
	allow []string

	// read is the payload clock this route's connections take when the door
	// sets none of its own (SRTDoorOptions.ReadTimeout): its channel's
	// lossTimeout, which the branch registered with.
	read time.Duration
}

// NewSRTDoor binds the node's SRT listener.
//
// It binds and does not serve: Serve is a separate call, so a composition root
// fails a start on a port it cannot take before it has started anything else —
// the rule internal/output's Bind is on, for the same reason.
func NewSRTDoor(options SRTDoorOptions) (*SRTDoor, error) {
	if options.Clock == nil {
		return nil, errors.New("ingest: an srt door needs a clock")
	}
	limiter, err := NewLimiter(TransportSRT, options.Limits, options.Clock, options.Report)
	if err != nil {
		return nil, err
	}

	config := srt.DefaultConfig()
	if options.Latency > 0 {
		config.Latency = options.Latency
	}
	if options.IdleTimeout > 0 {
		config.PeerIdleTimeout = options.IdleTimeout
	}
	// The door's key is not set on the listener's own config. A listener-mode
	// connection's passphrase is per connection — the input it routes to may
	// declare one of its own — so it is set in the accept path, on the request,
	// after the streamid has said which input this is for.

	// Every connection the door admits shares this one UDP socket. gosrt asks
	// for the same size itself since v0.15.0 and never shrinks what it finds,
	// but only this ask says what the OS granted (#1359).
	var granted int
	config.ListenerControl = func(_, _ string, conn syscall.RawConn) (err error) {
		granted, err = sizeReceiveBuffer(conn, srtReceiveBuffer)
		return err
	}

	address := net.JoinHostPort(options.Host, strconv.Itoa(options.Port))
	log := options.Logger
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	listen := func() (srt.Listener, error) {
		listener, err := srt.Listen("srt", address, config)
		if err != nil {
			return nil, fmt.Errorf("ingest: binding the srt door on %s: %w", address, err)
		}
		// INFO and not WARN although the OS usually grants less than asked:
		// darwin does on every bind, and the grant is a reading, not a fault.
		log.Info("the srt door bound its socket", "door", TransportSRT, "address", listener.Addr().String(),
			"receive_buffer_asked_bytes", srtReceiveBuffer, "receive_buffer_granted_bytes", granted)
		return listener, nil
	}
	door := &SRTDoor{
		listen:  listen,
		ready:   make(chan struct{}),
		address: address,
		options: options,
		limiter: limiter,
		parse:   parseStreamID,
		routes:  map[SRTRoute]*srtRegistration{},
		said:    newRefusalLog(options.Clock),
	}
	if !options.BindLater {
		if err := door.Bind(); err != nil {
			return nil, err
		}
	}
	door.log = log.With("door", TransportSRT, "address", door.Addr())
	return door, nil
}

// Bind binds the door's socket, once: NewSRTDoor does unless BindLater. A door
// closed first binds nothing.
func (d *SRTDoor) Bind() error {
	d.bindMu.Lock()
	defer d.bindMu.Unlock()
	if d.listen == nil {
		return nil
	}
	listener, err := d.listen()
	d.listen, d.listener = nil, listener
	close(d.ready)
	return err
}

// Addr reports the address the door actually took, which is not always the
// configured one: port 0 asks the kernel to choose. Before Bind it is the
// configured one.
func (d *SRTDoor) Addr() string {
	d.bindMu.Lock()
	defer d.bindMu.Unlock()
	if d.listener == nil {
		return d.address
	}
	return d.listener.Addr().String()
}

// Latency is the TSBPD delay this door negotiates every arriving connection
// with, zero for a door left on the protocol's own default.
//
// It exists for the reason Addr does: the composition root builds this from a
// document and nothing else could say afterwards what it built. #201 was
// precisely that — a field NewSRTDoor read, that no document could set and no
// test could see.
func (d *SRTDoor) Latency() time.Duration { return d.options.Latency }

// Drain refuses every connection from now on, as RefusedDraining, and keeps
// the ones already handed to a route (NFR-13, SM3): those end when their
// channels stop, and the listener at Close, after the channel phase. It is
// idempotent and never blocks.
func (d *SRTDoor) Drain() { d.draining.Store(true) }

// Close stops the door. It is what ends Serve.
func (d *SRTDoor) Close() error {
	d.bindMu.Lock()
	defer d.bindMu.Unlock()
	if d.listen != nil {
		d.listen = nil
		close(d.ready)
	}
	if d.listener != nil {
		d.listener.Close()
	}
	return nil
}

// Serve accepts until the door is closed.
//
// Every admission decision runs inside guarded, and that is not decoration.
// guard.go's three call sites wrap the branch's session, the heartbeat and each
// trunk forwarder, and NFR-4's rule is that a panic costs one connection on one
// leg of one channel. This goroutine is none of those three: a streamid parser
// panicking here would take the node's whole SRT door down and with it every
// channel fed through it, which is a blast radius two orders of magnitude wider
// than the rule allows. So the decision is guarded, the connection is refused,
// and the door goes on accepting — asserted by a test that panics in the parser
// and then connects again.
func (d *SRTDoor) Serve() error {
	<-d.ready
	d.bindMu.Lock()
	listener := d.listener
	d.bindMu.Unlock()
	if listener == nil { // closed before it bound, or its bind failed
		return nil
	}
	for {
		request, err := listener.Accept2()
		if err != nil {
			if errors.Is(err, srt.ErrListenerClosed) {
				// A deliberate stop, read the way internal/output's AcceptLoop
				// contract reads net.ErrClosed: not a failure, and not
				// reported.
				return nil
			}
			return fmt.Errorf("ingest: accepting on the srt door: %w", err)
		}
		d.serveOne(request)
	}
}

// serveOne makes one admission decision, contained.
//
// answered is set by admit immediately before it accepts or rejects, so a panic
// leaves it false and this can refuse a request that was never answered — and
// cannot re-answer one that was.
func (d *SRTDoor) serveOne(request srt.ConnRequest) {
	answered := false
	peer := request.RemoteAddr().String()
	if err := guarded("the srt door's admission of "+peer, func() { d.admit(request, &answered) }); err != nil {
		d.log.Error("the srt door's admission decision panicked; the connection is refused "+
			"and the door goes on accepting", "peer", peer, "error", err)
		if !answered {
			request.Reject(srt.REJ_IPE)
		}
	}
}

// admit is the whole decision, in the order the costs argue for.
//
// The limiter comes first, before the streamid is even looked at, and that is
// deliberate: its attempt bound exists for a source that reconnects in a loop,
// and a peer sending a fresh hostile streamid every time is exactly that source.
// A parse that came first would be a parse a flood could make this node do
// unboundedly.
//
// Everything after it is a refusal **at accept**, which is ING-4's own wording:
// no payload byte is read to reach any of these conclusions, so a connection
// that is not going to be routed never costs a demux session.
func (d *SRTDoor) admit(request srt.ConnRequest, answered *bool) {
	peer := request.RemoteAddr().String()

	// The peer's IP and not its streamid, because Admit's own doc says so: a
	// source named by something the peer chose would let one attacker be a
	// thousand sources. The port is dropped for the same reason — a reconnect
	// loop draws a fresh source port every time.
	held, err := d.limiter.Admit(peerHost(peer))
	if err != nil {
		// The limiter counted this itself, under its own reason.
		d.refuse(request, answered, srt.REJ_BACKLOG, peer, "", err)
		return
	}

	// Released on every way out but the hand-over to a route, a panic included
	// (#453 on SRT): serveOne's guard answers an unanswered request, but the
	// slot and, once Accept has run, the connection are only this function's to
	// release. A door of N connections would else be closed by N panics.
	var conn srt.Conn
	handedOver := false
	defer func() {
		if !handedOver {
			if conn != nil {
				_ = conn.Close()
			}
			held.Close()
		}
	}()

	if d.draining.Load() {
		held.Close()
		d.refuseCounted(request, answered, rejectionFor(RefusedDraining), peer, "", RefusedDraining,
			errors.New("the node is draining"))
		return
	}

	route, err := d.parse(request.StreamId())
	if err != nil {
		held.Close()
		d.refuseCounted(request, answered, srt.REJ_ROGUE, peer, "", RefusedStreamID, err)
		return
	}

	registration, reason, err := d.lookup(route, peer, request.IsEncrypted())
	if err != nil {
		held.Close()
		d.refuseCounted(request, answered, rejectionFor(reason), peer, d.declaredRoute(route, reason), reason, err)
		return
	}

	// The passphrase, for this connection and from the input's own key if it
	// declared one. It is set after the streamid has said which input this is
	// for, which is why it cannot be a field of the listener's config.
	passphrase := d.keyFor(route)
	if len(passphrase) > 0 {
		if err := request.SetPassphrase(string(passphrase)); err != nil {
			held.Close()
			// The error is the library's report that the key did not work. It
			// is logged as a refusal and never with the key: the reference was
			// resolved by the composition root and this process holds bytes it
			// cannot name.
			d.refuseCounted(request, answered, srt.REJ_BADSECRET, peer, route.String(),
				RefusedEncryption, err)
			return
		}
	}

	*answered = true
	accepted, err := request.Accept()
	if err != nil {
		held.Close()
		d.log.Warn("an srt connection this door admitted could not be established",
			"peer", peer, "route", route.String(), "error", err)
		return
	}
	conn = accepted

	// The registration lookup returned may have been dropped since: the lock was
	// released for Accept, and a channel stopping in between deletes its route
	// and drains a slot that is still empty (register's AfterFunc). A send after
	// that lands in a slot nobody will ever read, and leaks the connection and
	// its hold for good (#454). So the "still current" check and the send are
	// made under the lock that deregistration takes before it drains: either the
	// send is first and the drain closes it, or the route is gone and this does.
	// The send never blocks, so holding the lock across it costs nothing.
	//
	// The key is read again under the same lock, because CloseRotated sweeps
	// under it and cuts only sessions already registered: a key installed
	// between the read above and here would else leave this one on the old key
	// until the encoder next disconnects (#1149, #750 item 2). Under the lock,
	// either this read sees the new key or the sweep comes after and cuts it.
	if d.handover != nil {
		d.handover()
	}
	d.mu.Lock()
	current := d.routes[route] == registration
	rotated := current && !credentialMatches(CredentialDigest(passphrase), CredentialDigest(d.keyFor(route)))
	routed := false
	var cause error
	if current && !rotated {
		registration.live, registration.session = held, conn
		registration.admittedWith = CredentialDigest(passphrase)
		read, readField := registration.read, "its channel's lossTimeout (the srt door writes no readTimeout)"
		if d.options.ReadTimeout != nil {
			read, readField = *d.options.ReadTimeout, ""
		}
		select {
		case registration.arriving <- srtConnection{conn: conn, peer: peer, held: held,
			header: d.options.ReadHeaderTimeout, read: read, readField: readField}:
			routed = true
			handedOver = true
		default:
		}
	} else if !current {
		// The straddle (#730 D7, accepted): an Accept that spans a takeover
		// lands here, closed under `stopped` although a successor already
		// waits. The window is about 2 ms, the length of Accept, and the cost
		// is one redialDelay: the encoder redials onto the successor.
		// What lookup would have said a moment later, asked under the same
		// lock lookup asks it under: a channel that stopped is `stopped`, and
		// one a reload removed is `channel`, `input` or `transport`.
		reason, cause = d.undeclared(route)
	}
	d.mu.Unlock()

	switch {
	case routed:
		d.log.Info("an srt connection was routed to an input",
			"peer", peer, "route", route.String(), "encrypted", request.IsEncrypted())
	case !current:
		// Refused under lookup's own reason. It is closed rather than
		// rejected, because the handshake was already answered.
		_ = conn.Close()
		held.Close()
		d.count(reason)
		d.said.warn(d.log, reason, d.declaredRoute(route, reason),
			"an srt connection was refused: its route went away while it was being admitted",
			"peer", peer, "route", route.String(), "reason", reason, "error", cause)
	case rotated:
		// Refused as the same peer's next dial on the old key would be, and
		// closed for the same reason as the arm above.
		_ = conn.Close()
		held.Close()
		d.count(RefusedEncryption)
		d.said.warn(d.log, RefusedEncryption, route.String(),
			"an srt connection was refused: its input's key was rotated while it "+
				"was being admitted", "peer", peer, "route", route.String(), "reason", RefusedEncryption)
	default:
		// A connection already queued for this input. lookup refuses while
		// the queued one holds the route, so this is the non-blocking send's
		// other arm rather than a path a caller is expected to reach — and it
		// answers the same way: the incumbent keeps the input.
		_ = conn.Close()
		held.Close()
		d.count(RefusedRepublish)
		d.said.warn(d.log, RefusedRepublish, route.String(),
			"an srt connection was refused: a connection for this input is "+
				"already waiting", "peer", peer, "route", route.String(), "error", errAlreadyBound)
	}
}

// lookup resolves a parsed route to the registration that may have it, and says
// which reason a refusal is under.
//
// The four route refusals are separate because an operator does a different
// thing about each, and the order is the order the facts become available: this
// node's document, then the channel's inputs, then that input's transport, then
// whether the channel is running at all.
//
// It holds the door's lock for the lookup and nothing else. The allowlist
// comparison and the encryption check are inside it because both read the
// registration, and a registration read under the lock and used after it is a
// registration a stopping channel could have removed in between.
func (d *SRTDoor) lookup(route SRTRoute, peer string, encrypted bool) (*srtRegistration, string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()

	registration, running := d.routes[route]
	if !running {
		// The door is node-level, so "not registered" covers four different
		// facts and only the document can tell them apart.
		reason, cause := d.undeclared(route)
		return nil, reason, cause
	}

	if len(registration.allow) > 0 && !allowsPeer(registration.allow, peer) {
		return nil, RefusedPeer, fmt.Errorf("%w: %s", errPeerNotAllowed, peer)
	}
	if len(d.keyFor(route)) > 0 && !encrypted {
		// Refused before any key comparison, because there is no key to
		// compare: an unencrypted connection negotiated no keying material at
		// all, so SetPassphrase would have nothing to apply.
		return nil, RefusedEncryption, fmt.Errorf("%w: %s", errNotEncrypted, route)
	}
	if registration.live != nil && registration.live.open() {
		// Last, so a peer the input would not have admitted anyway is refused
		// for that and not reported as a contender. SRT declares no republish
		// policy, so the conservative default holds: the incumbent keeps the
		// input, because a stolen streamid must not be able to take a live
		// channel off air (MEDIA-2) — nor wait behind it to take it over.
		return nil, RefusedRepublish, fmt.Errorf("%w: %s", errAlreadyBound, route)
	}
	return registration, "", nil
}

// undeclared says why a route with no registration has none, by asking the
// document.
//
// The order is the order the facts become available — this node's channels, then
// that channel's inputs, then that input's transport — so one mistake earns one
// message, which is the rule the loader's own checks are under.
func (d *SRTDoor) undeclared(route SRTRoute) (string, error) {
	// A route the document does not declare is the peer's string and not the
	// operator's, so its error names the rule and not the route (#734, OPS-5).
	if d.options.Declares == nil {
		// A door that cannot read the document says the one thing it knows for
		// certain: nothing is listening for this route now.
		return RefusedStopped, errChannelStopped
	}
	switch d.options.Declares(route.Channel, route.Input) {
	case RouteUnknownChannel:
		return RefusedChannel, errUnknownChannel
	case RouteUnknownInput:
		return RefusedInput, errUnknownInput
	case RouteNotSRT:
		return RefusedTransport, fmt.Errorf("%w: %s", errNotSRTInput, route)
	case RouteDeclaredSRT:
		return RefusedStopped, fmt.Errorf("%w: %s", errChannelStopped, route)
	}
	// An unnamed RouteDeclaration is a programming error in the composition
	// root, and refusing is the only safe answer: the alternative is admitting
	// a connection on a verdict nothing in this file understands.
	return RefusedStopped, errChannelStopped
}

// The placeholders a log line names an undeclared route by (#734, OPS-5).
const (
	undeclaredRoute = "(not a declared route)"
	undeclaredInput = "(not a declared input)"
)

// declaredRoute is a refused route as a log line may name it: by the parts the
// document declares and by nothing else the peer chose (#734, OPS-5). The
// route itself when it is declared, "<channel>/(not a declared input)" under a
// declared channel, and "(not a declared route)" otherwise. reason is the one
// lookup refused it under, which already says which of the three it is; a
// stopped route is asked of the document again, because a door that cannot
// read the document refuses an undeclared route under that reason too.
func (d *SRTDoor) declaredRoute(route SRTRoute, reason string) string {
	switch reason {
	case RefusedChannel:
		return undeclaredRoute
	case RefusedInput:
		return route.Channel + "/" + undeclaredInput
	case RefusedStopped:
		if d.options.Declares == nil || d.options.Declares(route.Channel, route.Input) != RouteDeclaredSRT {
			return undeclaredRoute
		}
	}
	return route.String()
}

// Rotated is each route keys declares whose live session was admitted with a
// key other than the one keys holds for it, sorted: the sessions CloseRotated
// ends once keys is installed (#781). keys is a generation's per-input keys, as
// the composition root resolved them; a route with none in it is admitted with
// the door's key, which only a restart changes, and is not named.
func (d *SRTDoor) Rotated(keys map[SRTRoute][]byte) []SRTRoute {
	d.mu.Lock()
	defer d.mu.Unlock()
	var rotated []SRTRoute
	for route, key := range keys {
		if registration, held := d.routes[route]; held && len(key) > 0 && registration.rotated(key) {
			rotated = append(rotated, route)
		}
	}
	slices.SortFunc(rotated, func(a, b SRTRoute) int { return strings.Compare(a.String(), b.String()) })
	return rotated
}

// CloseRotated ends every live session admitted with a key other than the one
// its route is admitted with now (keyFor): the decision on #750 item 2, that a
// key rotated live ends the sessions using the old one. The encoder reconnects
// with the new key at its next dial. A session whose key did not change is
// untouched.
//
// It does not block, because it runs inside a generation's install, before the
// reconcile and outside its bound (#751): the routes are released under the
// door's lock, so the next dial is not refused as a republish, and each
// connection is closed on a goroutine of its own. Each session's reader then
// fails its read and the branch redials, as for any lost connection.
//
// A cut session the branch has not taken yet, because it is waiting out its
// redial delay, is drained from the route's queue as well: the queue holds one,
// and the new key's dial would be refused behind it as a republish.
func (d *SRTDoor) CloseRotated() {
	var cut []srtConnection
	d.mu.Lock()
	for route, registration := range d.routes {
		if registration.rotated(d.keyFor(route)) {
			cut = append(cut, srtConnection{conn: registration.session, held: registration.live})
			registration.live, registration.session = nil, nil
			select {
			case queued := <-registration.arriving:
				cut = append(cut, queued)
			default:
			}
		}
	}
	d.mu.Unlock()
	for _, session := range cut {
		go func() {
			_ = session.conn.Close()
			if session.held != nil {
				session.held.Close()
			}
		}()
	}
}

// rotated is whether this registration's live session was admitted with a key
// other than key. The caller holds the door's mutex.
func (r *srtRegistration) rotated(key []byte) bool {
	return r.live != nil && r.live.open() && !credentialMatches(r.admittedWith, CredentialDigest(key))
}

// keyFor is the passphrase one route's connections must present: the input's
// own if it declared one, and the door's otherwise.
//
// The input wins, which is what #Address.passphraseRef's own comment describes
// — "a listener input that wants a key of its own rather than the door's" — and
// it is the direction that makes a per-tenant key possible on a shared door.
func (d *SRTDoor) keyFor(route SRTRoute) []byte {
	if key := srtPassphrase(route); len(key) > 0 {
		return key
	}
	return d.options.Passphrase
}

// register claims a route for one input and returns the channel its connections
// will arrive on.
//
// The deregistration is a context.AfterFunc on the branch's context, which is
// dialSocket's idiom and has the property this needs: a channel stopping cancels
// its branches' contexts, so the route goes away with the channel and **no other
// channel's connections are touched** — the door's lock is held for one map
// delete and nothing else.
func (d *SRTDoor) register(
	ctx context.Context, route SRTRoute, allow []string, read time.Duration, log *slog.Logger,
) (<-chan srtConnection, error) {
	d.mu.Lock()
	defer d.mu.Unlock()

	if held, taken := d.routes[route]; taken {
		if held.owner == ctx {
			// The same branch, back round its redial loop. The registration
			// outlives a session deliberately: a route that came and went with
			// each connection would be missing for the second it takes a branch
			// to rebind, and a reconnecting encoder would be refused as a
			// stopped channel for exactly as long as it takes to reconnect.
			return held.arriving, nil
		}
		if held.owner.Err() == nil {
			// Two inputs on one route. checkTrackNames refuses two inputs on one
			// track name for the same shape of reason; this one the loader
			// cannot see, because the route is derived from the channel's name
			// and a second channel of the same name is not a document. It is
			// never a restarted channel's predecessor: the hub never starts a
			// source beside its predecessor's live run, which internal/hub's
			// TestASourceNeverStartsBesideItsPredecessorsLiveRun holds (#791).
			return nil, fmt.Errorf("ingest: the srt route %s is already registered", route)
		}
		// An owner that has ended is a restarted channel's predecessor on its
		// way out: the hub cancels the old run before starting the next, but
		// the deregistration below is a context.AfterFunc on a goroutine
		// nothing waits for, so the new branch can arrive first. Refusing it
		// would cost a spurious SourceLost and a redial a second later, with
		// the encoder's connection drained in between. The predecessor can
		// never use the entry again, so the new branch takes it; its late
		// deregistration then finds itself no longer current and drains only
		// its own queue (#495, the eRTMP door's #452).
	}
	registration := &srtRegistration{owner: ctx, arriving: make(chan srtConnection, 1), allow: allow, read: read}
	d.routes[route] = registration

	context.AfterFunc(ctx, func() {
		d.mu.Lock()
		if current, still := d.routes[route]; still && current == registration {
			delete(d.routes, route)
		}
		d.mu.Unlock()

		// Whatever was queued and never taken is a connection nobody will read.
		// Closing it releases the door capacity it held, which is the one thing
		// a dropped registration must not leak.
		for {
			select {
			case orphan := <-registration.arriving:
				_ = orphan.conn.Close()
				if orphan.held != nil {
					orphan.held.Close()
				}
			default:
				return
			}
		}
	})
	log.Info("this input is reachable on the node's srt door", "route", route.String(), "door", d.Addr())
	return registration.arriving, nil
}

// refuse rejects a connection the limiter already counted.
func (d *SRTDoor) refuse(
	request srt.ConnRequest, answered *bool, rejection srt.RejectionReason, peer, route string, cause error,
) {
	*answered = true
	request.Reject(rejection)
	d.said.warn(d.log, limiterReason(cause), undeclaredRoute, "an srt connection was refused by this door's limits",
		"peer", peer, "route", route, "error", cause)
}

// refuseCounted rejects a connection and counts it under this file's own
// reason.
func (d *SRTDoor) refuseCounted(
	request srt.ConnRequest, answered *bool, rejection srt.RejectionReason,
	peer, route, reason string, cause error,
) {
	d.count(reason)
	*answered = true
	request.Reject(rejection)
	declared := route
	if declared == "" {
		declared = undeclaredRoute
	}
	d.said.warn(d.log, reason, declared, "an srt connection was refused",
		"peer", peer, "route", route, "reason", reason, "error", cause)
}

func (d *SRTDoor) count(reason string) {
	if d.options.Report != nil {
		d.options.Report.DoorRefused(TransportSRT, reason)
	}
}

// rejectionFor is the protocol-level reason a refused peer is told, which is not
// the same vocabulary as the counter's: SRT has a fixed set an encoder's UI
// renders, and this is the closest member of it to each of ours.
//
// Nothing more specific is sent deliberately. A peer that could tell "this
// channel is not running" from "this input is not an SRT input" would have been
// handed a map of the node's configuration by a refused handshake.
func rejectionFor(reason string) srt.RejectionReason {
	switch reason {
	case RefusedEncryption:
		return srt.REJ_UNSECURE
	case RefusedPeer:
		return srt.REJ_PEER
	case RefusedDraining:
		return srt.REJ_CLOSE
	default:
		return srt.REJ_ROGUE
	}
}

// allowsPeer reports whether an allowlist names this peer.
//
// The comparison is on the address and not on the port, because a port is the
// peer's ephemeral choice: an allowlist naming one would admit an encoder until
// it reconnected. An entry may be written with or without a port, so an operator
// who wrote "10.0.0.4:9000" is matched on the address half of it rather than
// silently never matched.
//
// It compares parsed addresses and not strings (#513): "2001:DB8::1" and the
// "[2001:db8::1]:5000" a peer arrives as are one address, and so are
// "::ffff:10.0.0.1" and "10.0.0.1". An entry that does not parse matches
// nothing, and the loader refuses one before it could get here.
func allowsPeer(allow []string, peer string) bool {
	addr, err := PeerAddr(peer)
	if err != nil {
		return false
	}
	for _, entry := range allow {
		if want, err := PeerAddr(entry); err == nil && want == addr {
			return true
		}
	}
	return false
}

// PeerAddr is the address an SRT allowSources entry or a peer names: an exact
// IP address, with an optional port dropped, IPv6 bracketed or not, and
// IPv4-in-IPv6 unmapped so the two spellings of one IPv4 peer are one value.
// Anything else — a CIDR prefix, a host name — is an error: the allowlist names
// exact addresses and resolves nothing (#513).
//
// Exported because internal/config refuses an entry this does not parse, and
// the loader and the accept path must read an entry the same way.
func PeerAddr(entry string) (netip.Addr, error) {
	host := entry
	if h, _, err := net.SplitHostPort(entry); err == nil {
		host = h
	} else if inner, bracketed := strings.CutPrefix(entry, "["); bracketed {
		if h, closed := strings.CutSuffix(inner, "]"); closed {
			host = h
		}
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return netip.Addr{}, err
	}
	return addr.Unmap(), nil
}

// peerHost is the address half of a peer, with the ephemeral port dropped.
func peerHost(peer string) string {
	if host, _, err := net.SplitHostPort(peer); err == nil {
		return host
	}
	return peer
}
