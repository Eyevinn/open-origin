package ingest

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Eyevinn/open-origin/internal/ingest/sockbuf"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// The takeover sequence (ADR-0017, #2264), on the hand-off connection once the
// sockets are passed.
//
// The running node keeps reading its sockets and packaging (rule b), and
// forwards every datagram it reads ('D'). The taker reads only what was
// forwarded, in order, packages it in step and holds what it would write, and
// tells the running node each position it cut ('C'). The running node compares
// those cuts with its own (the same-cut gate, #2260): a position cut
// differently refuses the takeover ('R') while the running node runs on, and
// one that matches on every track lets it seal. It seals only when every open
// pack commits (user, 2026-11-24), else it refuses; then it tells the
// taker ('S'). The taker writes from then on, skipping what the seal holds, and
// answers ('A'). The running node then stops reading, every datagram it read
// forwarded, and says so with the newest position it packaged per track ('E');
// the taker reads its sockets from then on, and accepts HTTP once it has
// packaged that far, after the running node stopped accepting. So one process
// reads each socket and one accepts on each listener at any instant.
//
// A taker refused, or whose running node went away before sealing, never reads
// a socket and exits; the running node never stopped. A taker that goes away
// after the seal and before it answers leaves the running node to take the
// writer role back and write what it held since the seal (rule f). So does one
// that has not answered within the drain timeout of the seal, which the
// running node refuses after the seal ('R') and closes (#2331). 'S' carries
// each channel's writer term the running node held, and the taker takes a term
// only while it is still that one, so a taker that resumes after the take-back
// takes nothing and exits; the 'R' is only for its log.
//
// The taker's first frame is its hand-off protocol version ('V'), answering
// the one in the header (#2348): versions that differ, or a first frame that is
// not 'V' (a taker from before versions), decide the same-cut gate against the
// takeover, so the running node refuses it before the seal and runs on; the
// taker exits on the header's alone.
//
// The running node never waits on the taker (#2314, the user 2026-11-24): it
// writes each frame without waiting, and the first the connection cannot take
// whole stops the forwarding. Before the seal is sent that takes the takeover
// back: the connection is closed, and the taker reads its end before a seal.
// Once the seal is sent this node stops reading its sockets instead and keeps
// what it read but could not send, so what arrives waits in the sockets' own
// buffers (the user, 2026-11-24): the taker's answer ends the takeover as
// before, End sending what was kept ahead of its 'E', and its going resumes
// the reads. An 'E' the connection still cannot take at once is not waited
// for: End closes the connection, the reads already stopped, which the taker
// reads after the seal as its cue to read its sockets.
const (
	frameDatagram = 'D'
	frameCut      = 'C'
	frameRefused  = 'R'
	frameSealed   = 'S'
	frameAnswered = 'A'
	frameEnded    = 'E'
	frameVersion  = 'V'
)

// ErrTakerGone is a takeover whose taker went away before it answered.
var ErrTakerGone = errors.New("the taker went away before it answered")

// ErrTakerStalled is a takeover whose taker stopped reading what this node
// sends: a frame the hand-off connection could not take at once (#2314).
var ErrTakerStalled = errors.New("the taker stopped reading what this node sends: the hand-off connection " +
	"could not take a frame at once")

// Datagram is one datagram a running node forwarded: its payload and the
// instant the kernel stamped it arriving.
type Datagram struct {
	Stamp   time.Time
	Payload []byte
}

// Cut is one position a process packaged: its track and number, and the
// digest of its bytes (Sum, empty in an 'E' frame).
type Cut struct {
	Track api.TrackRef
	Seg   int64
	Sum   string `json:",omitempty"`
}

// cutOf is the Cut of one position's bytes.
func cutOf(track api.TrackRef, seg int64, data []byte) Cut {
	sum := sha256.Sum256(data)
	return Cut{Track: track, Seg: seg, Sum: hex.EncodeToString(sum[:])}
}

type cutKey struct {
	track api.TrackRef
	seg   int64
}

// writeFrame writes one frame of kind with body as a length-prefixed JSON
// value, or bare when body is nil.
func writeFrame(conn net.Conn, kind byte, body any) error {
	frame, err := encodeFrame(kind, body)
	if err != nil {
		return err
	}
	_, err = conn.Write(frame)
	return err
}

// encodeFrame is one frame of kind with body, or with none for a nil body.
func encodeFrame(kind byte, body any) ([]byte, error) {
	frame := []byte{kind}
	if body != nil {
		value, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		frame = binary.BigEndian.AppendUint32(frame, uint32(len(value))) //nolint:gosec // a frame is far below 4 GiB
		frame = append(frame, value...)
	}
	return frame, nil
}

// readBody reads one frame's JSON body into into. The length is not capped: the
// peer is the other end of the hand-off, a process of the same user behind a
// 0600 socket under segdir, and is trusted (ING-12).
func readBody(in io.Reader, into any) error {
	var size [4]byte
	if _, err := io.ReadFull(in, size[:]); err != nil {
		return err
	}
	body := make([]byte, binary.BigEndian.Uint32(size[:]))
	if _, err := io.ReadFull(in, body); err != nil {
		return err
	}
	return json.Unmarshal(body, into)
}

// Handoff is the running node's half of one takeover, from its sockets
// passed to the taker's answer, its refusal or its going away.
type Handoff struct {
	conn    *net.UnixConn
	write   sync.Mutex
	stalled bool   // under write: a frame the connection could not take at once, before the seal
	sealed  bool   // under write: 'S' sent
	kept    []byte // under write: what a stall after the seal left unsent, and every frame since
	asked   int
	granted int
	log     *slog.Logger // under write: where the pause of a stall after the seal is told (LogTo)

	// Under write: the datagrams' frames in kept, and the datagrams End
	// discarded and their bytes (Discarded, #2689).
	keptDatagrams  []keptDatagram
	discarded      int
	discardedBytes int

	gate     sync.Mutex
	ours     map[cutKey]string
	theirs   map[cutKey]string
	agreed   map[api.TrackRef]bool
	alike    []Alike                         // the first position per track both cut alike, in the order they agreed
	gated    map[api.ChannelID][]api.TrackID // nil gates every track (GateOn)
	newest   map[api.TrackRef]int64
	version  bool // the taker's version arrived, and is this node's
	cutsOK   bool // every gated track cut alike, the version still to arrive
	decided  chan struct{}
	gateErr  error
	answered chan struct{}
	err      error
}

// forwardingTo is the Handoff the node's readers forward to, or nil.
var forwardingTo atomic.Pointer[Handoff]

// cutJudged, when set, is told each taker's cut once the gate has judged it: a
// test's sync point on the running node's half.
var cutJudged atomic.Pointer[func(Cut)]

// stalls counts the hand-off connections that stalled in this process, before
// the seal or after it (send): a test's sync point, read through Stalls.
var stalls atomic.Int64

// Stalls is how many hand-off connections have stalled in this process (send),
// so that a test waits on the stall rather than infers it from a timed silence
// (#2386). The node itself reads it nowhere.
func Stalls() int64 { return stalls.Load() }

// reading is held for reading by each socket read with what it forwards, so
// End sends 'E' only once no read is under way.
var reading sync.RWMutex

func newHandoff(conn *net.UnixConn, asked, granted int) *Handoff {
	h := &Handoff{
		conn: conn, asked: asked, granted: granted, log: slog.New(slog.DiscardHandler),
		ours: map[cutKey]string{}, theirs: map[cutKey]string{},
		agreed: map[api.TrackRef]bool{}, newest: map[api.TrackRef]int64{},
		decided: make(chan struct{}), answered: make(chan struct{}),
	}
	forwardingTo.Store(h)
	go h.await()
	return h
}

// await reads the taker's cuts and its answer, or its end.
func (h *Handoff) await() {
	defer close(h.answered)
	in := bufio.NewReader(h.conn)
	for {
		kind, err := in.ReadByte()
		if err != nil {
			h.err = fmt.Errorf("%w: %w", ErrTakerGone, err)
			h.decide(h.err)
			return
		}
		if kind != frameVersion && !h.versioned() {
			h.theirVersion(0) // a taker from before versions
		}
		switch kind {
		case frameAnswered:
			return
		case frameVersion:
			var version int
			if err := readBody(in, &version); err != nil {
				h.err = fmt.Errorf("reading the taker's hand-off protocol version: %w", err)
				h.decide(h.err)
				return
			}
			h.theirVersion(version)
		case frameCut:
			var cut Cut
			if err := readBody(in, &cut); err != nil {
				h.err = fmt.Errorf("reading the taker's cut: %w", err)
				h.decide(h.err)
				return
			}
			h.theirCut(cut)
			if judged := cutJudged.Load(); judged != nil {
				(*judged)(cut)
			}
		default:
			h.err = fmt.Errorf("the taker sent an unknown frame %q", kind)
			h.decide(h.err)
			return
		}
	}
}

// Record is a position this node packaged while the takeover runs: the half of
// the same-cut gate that is its own, and, on a track it forwards (GateOn), the
// newest position End reports.
func (h *Handoff) Record(track api.TrackRef, seg int64, data []byte) {
	cut := cutOf(track, seg, data)
	h.gate.Lock()
	defer h.gate.Unlock()
	h.newest[track] = max(h.newest[track], seg)
	if h.isDecided() || !h.gates(track) {
		return
	}
	key := cutKey{track, seg}
	h.ours[key] = cut.Sum
	h.compare(key)
}

func (h *Handoff) theirCut(cut Cut) {
	h.gate.Lock()
	defer h.gate.Unlock()
	if h.isDecided() {
		return
	}
	key := cutKey{cut.Track, cut.Seg}
	h.theirs[key] = cut.Sum
	h.compare(key)
}

// compare judges one position once both processes cut it: the gate is passed
// once every track it judges has a position both cut alike (agreedOnAll), and
// fails at the first one cut differently.
func (h *Handoff) compare(key cutKey) {
	ours, cut := h.ours[key]
	theirs, cutThere := h.theirs[key]
	if !cut || !cutThere {
		return
	}
	delete(h.ours, key)
	delete(h.theirs, key)
	if ours != theirs {
		h.decideLocked(fmt.Errorf("the taker cut %v position %d differently from this node", key.track, key.seg))
		return
	}
	h.agreed[key.track] = true
	if !slices.ContainsFunc(h.alike, func(a Alike) bool { return a.Track == key.track }) {
		h.alike = append(h.alike, Alike{Track: key.track, Seg: key.seg, Ours: ours, Theirs: theirs})
	}
	if h.agreedOnAll() {
		h.agreeLocked()
	}
}

// agreedOnAll is whether every track the gate judges has a position both cut
// alike: each one GateOn names, packaged here yet or not, so a gate never
// passes on the tracks that happened to close first at a boundary (the audio
// of #2402's PDT lane, sealed on its video alone); with no GateOn, every track
// this node packaged.
func (h *Handoff) agreedOnAll() bool {
	if h.gated == nil {
		for track := range h.newest {
			if !h.agreed[track] {
				return false
			}
		}
		return true
	}
	for channel, tracks := range h.gated {
		for _, id := range tracks {
			if !slices.ContainsFunc(h.alike, func(a Alike) bool {
				return a.Track.Channel == channel && a.Track.Track == id
			}) {
				return false
			}
		}
	}
	return true
}

// agreeLocked passes the gate once the taker's version is this node's too, or
// leaves it to theirVersion.
func (h *Handoff) agreeLocked() {
	h.cutsOK = true
	if h.version {
		h.decideLocked(nil)
	}
}

// theirVersion is the taker's hand-off protocol version: one that differs
// decides the gate against the takeover, before any seal (#2348).
func (h *Handoff) theirVersion(version int) {
	h.gate.Lock()
	defer h.gate.Unlock()
	if version != HandoffVersion {
		h.decideLocked(versionDiffers(HandoffVersion, version))
		return
	}
	h.version = true
	if h.cutsOK {
		h.decideLocked(nil)
	}
}

func (h *Handoff) versioned() bool {
	h.gate.Lock()
	defer h.gate.Unlock()
	return h.version || h.isDecided()
}

// GateOn limits the same-cut gate to tracks, by channel: those the taker cuts
// from the datagrams this node forwards, so those of the input carrying each
// channel when the gate starts (#2313). A track fed over a connection (SRT,
// eRTMP, CMAF-Ingest) reaches the taker only once its sender reconnects there,
// after the answer, so the taker cuts nothing of it to compare. With no track
// left, the gate is passed at once. It is called before the first Record.
func (h *Handoff) GateOn(tracks map[api.ChannelID][]api.TrackID) {
	h.gate.Lock()
	defer h.gate.Unlock()
	h.gated = tracks
	if len(tracks) == 0 {
		h.agreeLocked()
	}
}

func (h *Handoff) gates(track api.TrackRef) bool {
	return h.gated == nil || slices.Contains(h.gated[track.Channel], track.Track)
}

func (h *Handoff) isDecided() bool {
	select {
	case <-h.decided:
		return true
	default:
		return false
	}
}

func (h *Handoff) decide(err error) {
	h.gate.Lock()
	defer h.gate.Unlock()
	h.decideLocked(err)
}

func (h *Handoff) decideLocked(err error) {
	if !h.isDecided() {
		h.gateErr = err
		close(h.decided)
	}
}

// GiveUp decides the same-cut gate against the takeover, unless it is decided
// already: what a running node does once it has waited for the taker's
// agreement as long as it waits, within, which names that bound and what it
// was derived from (#2313, #2469). A taker whose version never arrived sent
// none, version 0, which differs (#2348, the user 2026-11-24): with no track to
// cut, a taker from before versions is refused only here.
func (h *Handoff) GiveUp(within string) {
	h.gate.Lock()
	defer h.gate.Unlock()
	if !h.version {
		h.decideLocked(fmt.Errorf("%w, within %s", versionDiffers(HandoffVersion, 0), within))
		return
	}
	h.decideLocked(fmt.Errorf("the taker cut no position alike on every forwarded track within %s", within))
}

// Agreed is closed once the same-cut gate is decided; GateErr says how.
func (h *Handoff) Agreed() <-chan struct{} { return h.decided }

// Alike is one position the same-cut gate compared alike: its track and
// number, and the sha256 of this node's bytes and of the taker's (#2402).
type Alike struct {
	Track        api.TrackRef
	Seg          int64
	Ours, Theirs string
}

// Alike is, per track the gate judged, the first position both processes cut
// alike, in the order they agreed: what a passed gate rests on, which the
// running node logs before it seals. It is read after Agreed is closed.
func (h *Handoff) Alike() []Alike {
	h.gate.Lock()
	defer h.gate.Unlock()
	return slices.Clone(h.alike)
}

// GateErr is nil once both processes cut a position alike on every track, and
// why the takeover cannot seal otherwise: a divergent cut or a taker gone. It
// is read after Agreed is closed.
func (h *Handoff) GateErr() error {
	h.gate.Lock()
	defer h.gate.Unlock()
	return h.gateErr
}

// Answered is closed once the taker has answered or gone away; Err says which.
func (h *Handoff) Answered() <-chan struct{} { return h.answered }

// Err is nil once the taker has answered, and why it did not otherwise. It is
// read after Answered is closed.
func (h *Handoff) Err() error { return h.err }

// Buffer is the send buffer this node asked for on the hand-off connection,
// sockbuf.UDP per forwarded socket, and what the kernel reports it took, read
// back as the udp sockets read theirs; zero asked keeps the kernel's default.
func (h *Handoff) Buffer() (asked, granted int) { return h.asked, h.granted }

// ShortBuffer is whether the kernel took less send buffer than this node asked
// for, compared as a udp socket's receive buffer is (reportReceiveBuffer):
// Linux's read-back halved, and none read back never short (#2314).
func (h *Handoff) ShortBuffer() bool {
	return h.granted != 0 && sockbuf.Took(h.granted) < h.asked
}

// LogTo sets where this takeover tells of the reads a stall after the seal
// pauses: one WARN as they pause, and one as they resume or end (#2665). Until
// it is set, nothing is told.
func (h *Handoff) LogTo(log *slog.Logger) {
	h.write.Lock()
	defer h.write.Unlock()
	h.log = log
}

// send writes frame to the taker without waiting, h.write held, so no read of
// this node waits on the taker (#2314). Before the seal, a frame the connection
// cannot take whole at once stalls it for good: the forwarding ends, the
// same-cut gate is decided against the takeover, and this and every later send
// return ErrTakerStalled. After it, this node's reads pause instead, and what
// the connection did not take is kept, with every frame a read under way sends
// after it, for End. A taker that cannot be written to at all ends the
// forwarding.
func (h *Handoff) send(frame []byte) error {
	if h.kept != nil {
		h.keep(frame, 0)
		return nil
	}
	if h.stalled {
		return ErrTakerStalled
	}
	n, err := writeNow(h.conn, frame)
	if err == nil && n == len(frame) {
		return nil
	}
	if err != nil && !errors.Is(err, errWouldBlock) {
		forwardingTo.CompareAndSwap(h, nil)
		return err
	}
	if h.sealed {
		h.keep(frame, n)
		pauseReading()
		stalls.Add(1)
		h.log.Warn("the process taking this node over stopped reading what this node forwards after the seal; " +
			"this node pauses reading its udp sockets, so what arrives waits in each socket's kernel buffer " +
			"only, which drops uncounted what overflows it, until that process answers or goes away")
		return nil
	}
	forwardingTo.CompareAndSwap(h, nil)
	h.stallBeforeSeal()
	return ErrTakerStalled
}

// keptDatagram is a datagram's frame in kept: where it ends there, and the
// datagram's size.
type keptDatagram struct{ end, size int }

// keep appends what the connection did not take of frame, from on, to kept,
// h.write held, noting a datagram's frame for End's count (#2689).
func (h *Handoff) keep(frame []byte, from int) {
	h.kept = append(h.kept, frame[from:]...)
	if frame[0] == frameDatagram { // datagramFrame's
		size := len(frame) - 15 - int(binary.BigEndian.Uint16(frame[1:3]))
		h.keptDatagrams = append(h.keptDatagrams, keptDatagram{end: len(h.kept), size: size})
	}
}

// stallBeforeSeal stalls the hand-off for good, h.write held and the
// forwarding ended: the same-cut gate is decided against the takeover, and
// every later send returns ErrTakerStalled. send's and StallForwarding's.
func (h *Handoff) stallBeforeSeal() {
	h.stalled = true
	h.decide(ErrTakerStalled)
	stalls.Add(1)
}

// forward sends one datagram read under key to the taker, never waiting on it
// (send).
func forward(key string, stamp time.Time, payload []byte) {
	h := forwardingTo.Load()
	if h == nil {
		return
	}
	frame := datagramFrame(key, stamp, payload)
	h.write.Lock()
	defer h.write.Unlock()
	if forwardingTo.Load() != h {
		return
	}
	_ = h.send(frame)
}

// datagramFrame is the frame forward sends for one datagram read under key:
// kind, key size, key, stamp, size, datagram.
func datagramFrame(key string, stamp time.Time, payload []byte) []byte {
	frame := append([]byte{frameDatagram}, binary.BigEndian.AppendUint16(nil, uint16(len(key)))...) //nolint:gosec // an address
	frame = append(frame, key...)
	frame = binary.BigEndian.AppendUint64(frame, uint64(stamp.UnixNano())) //nolint:gosec // after 1970
	frame = binary.BigEndian.AppendUint32(frame, uint32(len(payload)))     //nolint:gosec // a datagram
	return append(frame, payload...)
}

// Seal tells the taker this node has sealed: every pack it opened is
// committed, and the taker writes from here on, taking each channel's writer
// term only while it is still the one in terms, which this node held (#2331).
func (h *Handoff) Seal(terms map[api.ChannelID]api.Term) error {
	h.write.Lock()
	defer h.write.Unlock()
	frame, err := encodeFrame(frameSealed, terms)
	if err != nil {
		return fmt.Errorf("ingest: telling the taker the node has sealed: %w", err)
	}
	if err := h.send(frame); err != nil {
		return fmt.Errorf("ingest: telling the taker the node has sealed: %w", err)
	}
	h.sealed = true
	return nil
}

// Refuse ends the takeover, telling the taker why: this node runs on and
// forwards nothing more. Before the seal it is the takeover's outcome; after
// it, a taker that resumes reads it only if it arrives, so the guard is the
// writer term the seal carries, and this is for the taker's log (#2331).
func (h *Handoff) Refuse(reason error) {
	h.StopForwarding()
	h.write.Lock()
	defer h.write.Unlock()
	if frame, err := encodeFrame(frameRefused, reason.Error()); err == nil {
		_ = h.send(frame) // a taker not told reads the connection's end before a seal
	}
}

// StopForwarding ends the forwarding: this node runs on alone.
func (h *Handoff) StopForwarding() {
	h.write.Lock()
	defer h.write.Unlock()
	forwardingTo.CompareAndSwap(h, nil)
}

// Newest is the newest position this node packaged since the takeover began
// per track it forwards (GateOn), as of the call: a lower bound, since a
// position is cut after the reads that complete it, so a later one may be cut
// from reads already made (#2689). The taker catches up on those only. A track
// fed over a connection reaches the taker only through its doors, which serve
// once it has caught up, so it has nothing there to catch up on (#2337, the
// user 2026-11-24).
func (h *Handoff) Newest() []Cut {
	h.gate.Lock()
	defer h.gate.Unlock()
	newest := make([]Cut, 0, len(h.newest))
	for track, seg := range h.newest {
		if h.gates(track) {
			newest = append(newest, Cut{Track: track, Seg: seg})
		}
	}
	return newest
}

// End stops this node reading its sockets, once every read under way is
// forwarded, and tells the taker with newest, a lower bound: the newest
// position it packaged per track it forwards when End was called (Newest), so
// the taker reads the sockets from here on. This node's channels may cut a
// later position from reads already made until they stop, and its delivery
// serves it until it drains (#2689).
// A read blocked on an empty socket is woken by a read deadline already past.
// What a stall after the seal kept is sent ahead of 'E'. A taker that cannot
// take it at once is not waited for (#2314): the connection is closed instead,
// once the reads have stopped, which the taker reads as the end after a seal,
// and the datagrams whose frames it did not take whole are discarded
// (Discarded).
func (h *Handoff) End(newest []Cut) error {
	ceasedReading.Store(true)
	wakeReads()
	reading.Lock()
	defer reading.Unlock()
	h.write.Lock()
	defer h.write.Unlock()
	forwardingTo.CompareAndSwap(h, nil)
	if h.kept != nil {
		h.log.Warn("this node's udp socket reads, paused since a stall after the seal, end here: it stops " +
			"reading for good, and the process taking it over reads the sockets from here on")
	}
	frame, err := encodeFrame(frameEnded, newest)
	if err == nil && h.stalled {
		err = ErrTakerStalled
	}
	var n int
	if err == nil {
		frame = append(h.kept, frame...)
		h.kept = nil
		n, err = writeNow(h.conn, frame)
		if errors.Is(err, errWouldBlock) || err == nil && n < len(frame) {
			err = ErrTakerStalled
		}
	}
	h.discard(n)
	if err != nil {
		_ = h.conn.Close()
		return fmt.Errorf("ingest: telling the taker the node has stopped reading: %w", err)
	}
	return nil
}

// discard counts the datagrams kept that End's write of n bytes did not take
// whole, h.write held. A short write delivers its head: a frame ending at or
// before n reached the taker whole.
func (h *Handoff) discard(n int) {
	for _, d := range h.keptDatagrams {
		if d.end > n {
			h.discarded++
			h.discardedBytes += d.size
		}
	}
	h.keptDatagrams = nil
}

// Discarded is what End could not send of what a stall after the seal kept:
// the datagrams whose frames the taker was not sent whole, and their bytes.
func (h *Handoff) Discarded() (datagrams, bytes int) {
	h.write.Lock()
	defer h.write.Unlock()
	return h.discarded, h.discardedBytes
}

// paused, while set, is closed once this node's socket reads, paused for a
// taker that stopped reading after the seal, may go on (#2314).
var paused atomic.Pointer[chan struct{}]

// pauseReading stops this node's socket reads until resumeReading: each read
// under way finishes, and one blocked on an empty socket is woken. sockets is
// held across both, so a resumeReading between them cannot leave the
// deadlines past with the reads not paused.
func pauseReading() {
	wait := make(chan struct{})
	sockets.Lock()
	defer sockets.Unlock()
	if paused.CompareAndSwap(nil, &wait) {
		pastDeadlines()
	}
}

// resumeReading lets the reads pauseReading stopped go on, and says whether
// they were paused.
func resumeReading() bool {
	wait := paused.Swap(nil)
	if wait == nil {
		return false
	}
	sockets.Lock()
	for _, conn := range sockets.bound {
		_ = conn.SetReadDeadline(time.Time{})
	}
	sockets.Unlock()
	close(*wait)
	return true
}

// wakeReads wakes every read blocked on an empty socket, by a read deadline
// already past.
func wakeReads() {
	sockets.Lock()
	defer sockets.Unlock()
	pastDeadlines()
}

// pastDeadlines sets every bound socket's read deadline in the past, sockets
// held.
func pastDeadlines() {
	for _, conn := range sockets.bound {
		_ = conn.SetReadDeadline(time.Unix(1, 0))
	}
}

// never is a wait that never ends: the reads' once this node has stopped
// reading for its taker.
var never = make(chan struct{})

// halted is nil while this node reads its sockets, and what a read waits on
// otherwise: never once End stopped the reads, and the resumption while a
// stall after the seal paused them.
func halted() <-chan struct{} {
	if ceasedReading.Load() {
		return never
	}
	if wait := paused.Load(); wait != nil {
		return *wait
	}
	return nil
}

// ceasedReading is whether End has stopped this process's socket reads: for
// good, since the sockets are the taker's from then on.
var ceasedReading atomic.Bool

// Close ends the forwarding and the connection, and resumes the reads a stall
// after the seal paused: the taker went away, or this node stops.
func (h *Handoff) Close() {
	forwardingTo.CompareAndSwap(h, nil)
	_ = h.conn.Close()
	h.write.Lock()
	log := h.log
	h.write.Unlock()
	if resumeReading() && !ceasedReading.Load() {
		log.Warn("this node resumes reading its udp sockets, paused since a stall after the seal: the " +
			"process taking it over went away or did not answer within the drain timeout, or this node " +
			"stops; what overflowed a socket's kernel buffer meanwhile is lost")
	}
}

// Taking is the taker's half: what the running node passed, then forwarded,
// and what it said.
type Taking struct {
	Offer
	conn    *net.UnixConn
	write   sync.Mutex
	asked   int
	granted int

	queues map[string]*pending

	sealed  chan struct{}
	outcome error
	ended   chan struct{}
	end     func()
	gone    chan struct{}
	terms   map[api.ChannelID]api.Term // what 'S' carried, set before sealed closes

	mu       sync.Mutex
	cutOnce  map[api.TrackRef]bool
	answered bool
	unhanded bool  // the connection ended after the seal with no 'E', the queues still open
	refused  error // a refusal after the seal (Refused)
	ours     map[api.TrackRef]int64
	theirs   map[api.TrackRef]int64
	caught   chan struct{}
}

func newTaking(offer Offer, conn *net.UnixConn) *Taking {
	t := &Taking{
		Offer: offer, conn: conn, queues: map[string]*pending{},
		sealed: make(chan struct{}), ended: make(chan struct{}), caught: make(chan struct{}),
		gone: make(chan struct{}), cutOnce: map[api.TrackRef]bool{}, ours: map[api.TrackRef]int64{},
	}
	t.end = sync.OnceFunc(func() { close(t.ended) })
	for key := range offer.Sockets {
		t.queues[key] = newPending()
	}
	return t
}

// receive reads what the running node sends until it has ended, refused or
// gone away, and after an end until it has gone.
func (t *Taking) receive() {
	defer close(t.gone)
	defer t.end()
	in := bufio.NewReader(t.conn)
	for {
		kind, err := in.ReadByte()
		if err != nil {
			t.lost(fmt.Errorf("the running node went away: %w", err))
			return
		}
		switch kind {
		case frameDatagram:
			key, d, err := readDatagram(in)
			if err != nil {
				t.lost(fmt.Errorf("reading what the running node forwarded: %w", err))
				return
			}
			if q := t.queues[key]; q != nil {
				q.push(d)
			}
		case frameSealed:
			if err := readBody(in, &t.terms); err != nil {
				t.stop(fmt.Errorf("reading the running node's seal: %w", err), false)
				return
			}
			close(t.sealed)
		case frameRefused:
			var reason string
			if err := readBody(in, &reason); err != nil {
				reason = err.Error()
			}
			refused := fmt.Errorf("the running node refused the takeover: %s", reason)
			t.mu.Lock()
			t.refused = refused
			t.mu.Unlock()
			t.stop(refused, false)
			return
		case frameEnded:
			var newest []Cut
			err := readBody(in, &newest)
			t.mu.Lock()
			t.theirs = map[api.TrackRef]int64{}
			for _, cut := range newest {
				t.theirs[cut.Track] = cut.Seg
			}
			t.catchUpLocked()
			t.mu.Unlock()
			if err != nil {
				err = fmt.Errorf("reading the running node's end: %w", err)
			}
			t.stop(err, true)
			t.end()
			_, _ = io.Copy(io.Discard, in) // until the running node exits
			return
		default:
			t.lost(fmt.Errorf("the running node sent an unknown frame %q", kind))
			return
		}
	}
}

func (t *Taking) isSealed() bool {
	select {
	case <-t.sealed:
		return true
	default:
		return false
	}
}

// stop ends every queue: handed, the readers go on to the sockets; not, they
// read nothing more. Before the seal it is the takeover's outcome.
func (t *Taking) stop(err error, handed bool) {
	for _, q := range t.queues {
		q.end(handed)
	}
	if !t.isSealed() {
		t.outcome = err
		close(t.sealed)
	}
}

// lost is the connection's end with no 'E'. Before the seal it is the
// takeover's outcome. After it the running node may have taken its terms back
// first, and its refusal may never have been sent, so the queues stay open
// until this process hands them (Hand) (#2347).
func (t *Taking) lost(err error) {
	if !t.isSealed() {
		t.stop(err, false)
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.unhanded = true
}

// Hand is this process's word, once it has answered and found every writer
// term still its own, that the sockets are its to read when the running node's
// connection ends with no 'E': the running node takes its terms back before it
// closes, and never after a hand-over (#2347). It is said once Ended is closed,
// so the connection's end, if any, has been read by then (#2666).
func (t *Taking) Hand() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.unhanded {
		t.stop(nil, true)
	}
}

func readDatagram(in io.Reader) (string, Datagram, error) {
	var head [2]byte
	if _, err := io.ReadFull(in, head[:]); err != nil {
		return "", Datagram{}, err
	}
	key := make([]byte, binary.BigEndian.Uint16(head[:]))
	if _, err := io.ReadFull(in, key); err != nil {
		return "", Datagram{}, err
	}
	var fixed [12]byte
	if _, err := io.ReadFull(in, fixed[:]); err != nil {
		return "", Datagram{}, err
	}
	payload := make([]byte, binary.BigEndian.Uint32(fixed[8:]))
	if _, err := io.ReadFull(in, payload); err != nil {
		return "", Datagram{}, err
	}
	stamp := time.Unix(0, int64(binary.BigEndian.Uint64(fixed[:8]))) //nolint:gosec // written from a time
	return string(key), Datagram{Stamp: stamp, Payload: payload}, nil
}

// SealedTerm is channel's writer term the running node held as it sealed,
// once Sealed is closed with no Outcome: the taker takes the term only from it.
func (t *Taking) SealedTerm(channel api.ChannelID) api.Term { return t.terms[channel] }

// Refused is why the running node refused the takeover, once its refusal has
// arrived, or nil. After the seal it is a running node that gave up on the
// answer (#2331).
func (t *Taking) Refused() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.refused
}

// SentEnd says whether the running node sent its end ('E'); read once Ended is
// closed. With none its connection ended, and it never said what it had (D-2516-9).
func (t *Taking) SentEnd() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.theirs != nil
}

// Sealed is closed once the running node has sealed, refused or gone away;
// Outcome says which.
func (t *Taking) Sealed() <-chan struct{} { return t.sealed }

// Buffer is the receive buffer this process asked for on the hand-off
// connection, sockbuf.UDP per socket the running node forwards, and what the
// kernel reports it took; zero asked keeps the kernel's default.
func (t *Taking) Buffer() (asked, granted int) { return t.asked, t.granted }

// Outcome is nil once the running node has sealed, and why the takeover ended
// otherwise. It is read after Sealed is closed.
func (t *Taking) Outcome() error { return t.outcome }

// Ended is closed once the running node has stopped reading its sockets, or
// has gone away.
func (t *Taking) Ended() <-chan struct{} { return t.ended }

// Gone is closed once the running node's connection has closed: after an end,
// it has stopped accepting and exits.
func (t *Taking) Gone() <-chan struct{} { return t.gone }

// CaughtUp is closed once this process has packaged, on every track the
// running node forwards, the newest position it said it had when it ended.
func (t *Taking) CaughtUp() <-chan struct{} { return t.caught }

// Cut is a position this process packaged. Until it answers, each one but the
// first per track, which began before the forwarding did, is told to the
// running node for the same-cut gate.
func (t *Taking) Cut(track api.TrackRef, seg int64, data []byte) {
	t.mu.Lock()
	t.ours[track] = max(t.ours[track], seg)
	t.catchUpLocked()
	first := !t.cutOnce[track]
	t.cutOnce[track] = true
	answered := t.answered
	t.mu.Unlock()
	if first || answered {
		return
	}
	cut := cutOf(track, seg, data)
	t.write.Lock()
	defer t.write.Unlock()
	_ = writeFrame(t.conn, frameCut, cut)
}

func (t *Taking) catchUpLocked() {
	if t.theirs == nil {
		return
	}
	select {
	case <-t.caught:
		return
	default:
	}
	for track, seg := range t.theirs {
		if t.ours[track] < seg {
			return
		}
	}
	close(t.caught)
}

// Answer tells the running node this process writes, so it stops reading and
// accepting. A nil Taking, a start that took nothing over, has no one to tell.
func (t *Taking) Answer() {
	if t == nil {
		return
	}
	t.mu.Lock()
	t.answered = true
	t.mu.Unlock()
	t.write.Lock()
	defer t.write.Unlock()
	_ = writeFrame(t.conn, frameAnswered, nil)
}

// Close closes the connection and every socket not yet taken.
func (t *Taking) Close() {
	if t == nil {
		return
	}
	_ = t.conn.Close()
	t.closeSockets()
}

func (t *Taking) closeSockets() {
	for key := range t.Sockets {
		if file := TakeInherited(key); file != nil {
			_ = file.Close()
		}
	}
}

// Queue installs the taker's queues, by socket key, for the socket listen
// takes under that key to read ahead of its kernel queue.
func (t *Taking) Queue() {
	sockets.Lock()
	defer sockets.Unlock()
	for key, q := range t.queues {
		sockets.queues[key] = q
	}
}

// queuedFor returns the queue Queue installed under key, or nil.
func queuedFor(key string) *pending {
	sockets.Lock()
	defer sockets.Unlock()
	return sockets.queues[key]
}

// pending is a socket's forwarded datagrams, read ahead of the socket: open
// while the running node forwards, then ended, handed when the socket is this
// process's to read and not when it never will be.
type pending struct {
	mu     sync.Mutex
	items  []Datagram
	done   bool
	handed bool
	more   chan struct{}
}

func newPending() *pending { return &pending{more: make(chan struct{})} }

func (p *pending) push(d Datagram) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.done {
		return
	}
	p.items = append(p.items, d)
	close(p.more)
	p.more = make(chan struct{})
}

func (p *pending) end(handed bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.done {
		return
	}
	p.done, p.handed = true, handed
	close(p.more)
}

// queueState is what pending.next found.
type queueState int

const (
	queueGot     queueState = iota // a datagram
	queueHanded                    // empty and ended: read the socket
	queueStopped                   // ended unhanded, or ctx done: read nothing
)

// next takes the oldest datagram, waiting for one while the queue is open.
func (p *pending) next(ctx context.Context) (Datagram, queueState) {
	for {
		p.mu.Lock()
		if len(p.items) > 0 {
			d := p.items[0]
			p.items = p.items[1:]
			p.mu.Unlock()
			return d, queueGot
		}
		if p.done {
			handed := p.handed
			p.mu.Unlock()
			if handed {
				return Datagram{}, queueHanded
			}
			return Datagram{}, queueStopped
		}
		more := p.more
		p.mu.Unlock()
		select {
		case <-more:
		case <-ctx.Done():
			return Datagram{}, queueStopped
		}
	}
}

// front is the oldest datagram queued, and whether the socket is the reader's
// to read once the queue is empty.
func (p *pending) front() (Datagram, bool, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.items) > 0 {
		return p.items[0], true, false
	}
	return Datagram{}, false, p.done && p.handed
}
