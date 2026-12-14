package ingest

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"runtime"
	"slices"
	"strconv"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/net/ipv4"

	"github.com/Eyevinn/open-origin/internal/demux"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// The transports, ING-1 through ING-3: plain UDP and RTP, unicast and multicast.
//
// The transport is declared and never sniffed. Guessing a framing from the first
// datagram is a decision made on adversarial input, and the operator already knows
// which one they configured — which is why internal/config's #Address makes it a
// closed disjunction rather than a string.

// Transports, as the schema spells them.
const (
	TransportUDP = "udp"
	TransportRTP = "rtp"
)

// datagramSize is 7 × 188, the standard transport-stream-over-UDP payload: seven
// packets, and small enough that the datagram stays under a 1500-byte MTU. The read
// buffer is larger so an oversized datagram is refused as one rather than silently
// truncated into a stream that resumes mid-packet — and one byte past a multiple of
// 188, because the kernel truncates to the buffer's length and a cut landing on a
// whole number of packets would parse as a transport stream that happens to end
// early. On the odd length the truncation is caught by the same check that refuses
// a stray datagram.
const (
	datagramSize   = 7 * demux.PacketSize
	readBufferSize = 4*datagramSize + 1

	// socketBuffer is the kernel receive buffer. It is large deliberately: a 6
	// Mbps feed overruns the default within a scheduling hiccup, and the loss
	// that produces looks exactly like encoder artifacts — which is the failure
	// docs/internal/ffmpeg-references.md warns about on the receive side.
	socketBuffer = 4 << 20
)

// Address is where an input is read from — structured fields, mirroring
// internal/config's #Address, because a URL is one opaque leaf nothing can
// validate.
//
// It carries no credential and never will. A #SecretRef in the document is
// resolved by the composition root and handed to the transport that needs it, so
// an SRT passphrase and an eRTMP stream key do not exist in this struct at all —
// which is what makes String() below safe to put in a log line and in
// api.SourceInfo.Endpoint without a redaction pass somebody has to remember
// (OPS-5, DRM-8).
type Address struct {
	Transport string

	// Host and Port are the udp, rtp and SRT-caller fields. A listener-mode SRT
	// input, an eRTMP publish and a CMAF-Ingest POST have neither: their
	// listener is node-level and their peer is learnt at connect.
	Host string
	Port int

	// Interface is the interface the multicast join happens on (ING-3). On a host
	// with more than one route the default is usually the wrong one.
	Interface string

	// AllowSources is an optional source allowlist. Anyone on the segment can
	// inject into a group, so a source that can be named should be — and when one
	// is, the join becomes source-specific and the kernel does the filtering.
	AllowSources []string

	// Mode is SRT's direction, "listener" or "caller" (ING-4), and StreamID is
	// the key a listener-mode connection is routed by.
	Mode     string
	StreamID string

	// Latency is SRT's TSBPD delay.
	Latency time.Duration

	// App is Enhanced RTMP's application name (ING-5) — the half of the routing
	// pair that is not a secret. The other half is a #SecretRef and is not here.
	App string

	// Republish is what a second publisher on one routing key does: "refuse"
	// keeps the incumbent, "replace" hands the channel over (MEDIA-2).
	Republish string

	// Path is the CMAF-Ingest URL path prefix this input receives on (ING-14).
	Path string

	// URL, MaxBandwidth and AllowHosts are hls-pull's (ING-15, ADR-0015): the
	// master playlist, the cap on a video rendition's BANDWIDTH in b/s (0 is
	// none), and the hosts besides the master's own a request may go to. The
	// loader refuses a URL carrying userinfo, so it holds no credential either.
	URL          string
	MaxBandwidth int
	AllowHosts   []string
}

// String renders the address the way a log line and a SourceInfo endpoint want
// it, per transport.
//
// It renders per transport because a single rendering was already wrong for
// three of the five. branch's logger is built once, at construction, from this
// string, and emit's Detail and Describe both read it — so a listener-mode SRT
// input, an eRTMP app and a CMAF-Ingest path, none of which has a configured
// host or port, would have spent the life of the channel logging "srt://:0" and
// serving it on /api/streams as the endpoint. The peer is learnt at connect; what
// the document declared is the routing key, so the routing key is what this
// renders.
//
// No branch of it can render a credential, because Address does not carry one.
func (a Address) String() string {
	switch a.Transport {
	case TransportSRT:
		if a.Mode == "listener" {
			// The streamid is the whole of what routes a connection here, and
			// it is not a secret: the passphrase is, and it is a #SecretRef the
			// composition root resolves.
			return a.Transport + "://" + a.StreamID
		}
	case TransportERTMP:
		// The app and never the stream key (OPS-5).
		return a.Transport + "://" + a.App
	case TransportCMAFIngest:
		return a.Transport + "://" + a.Path
	case TransportHLSPull:
		// The master's host and path, and never its query, which is where an
		// origin's token would ride.
		return a.Transport + "://" + shownURL(a.URL)
	}
	return a.Transport + "://" + net.JoinHostPort(a.Host, strconv.Itoa(a.Port))
}

// listen binds the socket for one input and joins the group if there is one.
//
// The returned close function is the only way the socket is released, and closing
// it is also how a blocked read is interrupted: net.UDPConn has no way to cancel a
// read in flight, so the caller arranges for the context's cancellation to close
// the socket and lets the read fail.
func listen(ctx context.Context, address Address) (*net.UDPConn, error) {
	ip := net.ParseIP(address.Host)
	if ip == nil {
		return nil, fmt.Errorf("ingest: %q is not an IP address; an input names an address, not a host", address.Host)
	}
	// A socket the node this one took over passed is taken, never bound
	// again (ADR-0017), and its group memberships and options came with it.
	if conn, err := inheritedUDP(address); conn != nil || err != nil {
		if conn != nil {
			held(address, conn)
		}
		return conn, err
	}

	config := net.ListenConfig{Control: func(network, address string, conn syscall.RawConn) error {
		stampArrivals(conn)
		return setReusePort(network, address, conn)
	}}
	bind := net.JoinHostPort("", strconv.Itoa(address.Port))
	if !ip.IsMulticast() {
		// A unicast input binds the address it was given, so a host with several
		// interfaces receives on the one the operator named rather than on all of
		// them.
		bind = net.JoinHostPort(address.Host, strconv.Itoa(address.Port))
	}

	listener, err := config.ListenPacket(ctx, "udp4", bind)
	if err != nil {
		return nil, fmt.Errorf("ingest: binding %s: %w", address, err)
	}
	conn, ok := listener.(*net.UDPConn)
	if !ok {
		_ = listener.Close()
		return nil, fmt.Errorf("ingest: binding %s produced a %T rather than a UDP connection", address, listener)
	}
	if err := setReadBuffer(conn, socketBuffer); err != nil {
		// A kernel that refuses the size still delivers datagrams, just fewer of
		// them under load. Failing the input over it would be worse.
		_ = err
	}

	if ip.IsMulticast() {
		if err := ownGroupsOnly(conn); err != nil {
			_ = conn.Close()
			return nil, fmt.Errorf("ingest: limiting %s to its own group: %w", address, err)
		}
		if err := join(ipv4.NewPacketConn(conn), ip, address); err != nil {
			_ = conn.Close()
			return nil, err
		}
	}
	held(address, conn)
	return conn, nil
}

// setReadBuffer is listen's ask for a bound socket's receive buffer. It is a
// variable only so a test can see the size asked, and have the kernel grant
// less than socketBuffer on any host (#2787).
var setReadBuffer = (*net.UDPConn).SetReadBuffer

// groupJoiner is the half of *ipv4.PacketConn a join calls, named so a test can
// see which join was asked for and on which interface.
type groupJoiner interface {
	JoinGroup(ifi *net.Interface, group net.Addr) error
	JoinSourceSpecificGroup(ifi *net.Interface, group, source net.Addr) error
}

// join performs the IGMP join, source-specific when the operator named sources.
func join(packets groupJoiner, group net.IP, address Address) error {
	var iface *net.Interface
	if address.Interface != "" {
		found, err := net.InterfaceByName(address.Interface)
		if err != nil {
			return fmt.Errorf("ingest: joining %s on interface %q: %w", address, address.Interface, err)
		}
		iface = found
	}

	if len(address.AllowSources) == 0 {
		if err := packets.JoinGroup(iface, &net.UDPAddr{IP: group}); err != nil {
			return fmt.Errorf("ingest: joining %s: %w", address, err)
		}
		return nil
	}

	// A source allowlist becomes a source-specific join, so the filtering happens
	// in the kernel rather than in a comparison this process would have to do per
	// datagram.
	for _, source := range address.AllowSources {
		ip := net.ParseIP(source)
		if ip == nil {
			return fmt.Errorf("ingest: the source allowlist for %s names %q, which is not an IP address",
				address, source)
		}
		if err := packets.JoinSourceSpecificGroup(iface, &net.UDPAddr{IP: group}, &net.UDPAddr{IP: ip}); err != nil {
			return fmt.Errorf("ingest: joining %s for source %s: %w", address, source, err)
		}
	}
	return nil
}

// errShortDatagram reports a datagram that is not a whole number of transport
// packets. It is counted rather than fatal: on a multicast group, a stray datagram
// from something else entirely is an ordinary event.
var errShortDatagram = errors.New("ingest: the datagram is not a whole number of transport packets")

// packets splits a datagram into transport packets.
//
// The sync byte is checked on each one, not only the first. A datagram whose length
// happens to be a multiple of 188 is not a transport stream, and a receiver that
// assumed it was would route the shifted bytes to whatever PID they spell.
func packets(datagram []byte) ([][]byte, error) {
	if len(datagram) == 0 || len(datagram)%demux.PacketSize != 0 {
		return nil, fmt.Errorf("%w: %d bytes", errShortDatagram, len(datagram))
	}

	out := make([][]byte, 0, len(datagram)/demux.PacketSize)
	for off := 0; off < len(datagram); off += demux.PacketSize {
		if datagram[off] != 0x47 {
			return nil, fmt.Errorf("%w: the packet at byte %d starts with 0x%02x",
				errShortDatagram, off, datagram[off])
		}
		out = append(out, datagram[off:off+demux.PacketSize])
	}
	return out, nil
}

// datagramSocket is the UDP socket every datagram transport in this build reads
// from, with the arrival meter that belongs to whoever is reading it.
//
// It exists so that the socket, the read buffer and the *net.UDPConn live in one
// place behind the producer seam instead of in branch.read's parameter list. The
// branch above no longer knows what a UDP connection is, which is the point: the
// same branch drives an SRT socket and an RTMP publish, and neither has one.
//
// The meter is here rather than on the branch for the same reason. It counts
// what came off the wire — bytes and datagrams as the kernel handed them over,
// before an RTP header is stripped or a reorder window holds anything back — so
// it has to be read at the read and nowhere else. An access-unit producer has no
// datagrams at all and therefore no meter, which is why
// open_origin_ingest_datagrams_per_second is absent rather than zero on such a
// transport (see Reporter.IngestRate).
type datagramSocket struct {
	conn   *net.UDPConn
	buffer []byte

	// oob takes a read's kernel arrival stamp, raw asks the queue whether a
	// datagram waits, and since is the instant no datagram still queued can
	// have arrived before, in Unix nanoseconds: the later of the newest stamp
	// read and the last instant the queue was seen empty (waiting, #2265), and
	// only ever moved forward (advance). withdraw takes this socket's report
	// out of the channel's Arrivals.
	oob      []byte
	raw      syscall.RawConn
	since    atomic.Int64
	withdraw func()

	// wall is the wall clock a kernel stamp is measured against (time.Now; a
	// test steps it), last is the latest arrival receive handed out, and
	// stamp is the newest read's kernel stamp, which a takeover forwards.
	wall  func() time.Time
	last  time.Time
	stamp time.Time

	// key is the socket's hand-off key, and queue the datagrams the node this
	// one takes over reads from it and forwards, read ahead of it (#2264).
	key   string
	queue atomic.Pointer[pending]

	clock  timing.Clock
	report report
	input  string
	edge   string

	// release cancels the context.AfterFunc that closes the socket on
	// cancellation, so a branch that redials does not accumulate one
	// registration per bind on the pipeline context.
	release func() bool

	// rate is this input's arrival meter (MON-3). It is accumulated on the read
	// loop's own goroutine and published once a window, never per datagram, and
	// it is per session: a redial builds a new socket, and the window that was
	// half-open when the input went away is not a reading about the new one.
	rate rateMeter

	// allow is the input's source allowlist, parsed (#826). A datagram
	// from an address it does not name is dropped at the read and counted on
	// the door's edge, ts-ingest, under track="" since a datagram is no
	// track's, and not on edge: ingest-demux is demux faults only, and A10
	// pages on it (#827). It is dropped ahead of the meter, so a stranger's
	// datagrams are neither demuxed nor metered as this input's arrival rate.
	// Empty admits every sender.
	allow []netip.Addr
}

// dialSocket binds one session's socket and arranges for the context to close
// it.
//
// A UDP read in flight cannot be cancelled, so the context closes the socket and
// the read fails. This is the whole of the shutdown path: no read deadline to
// tune, and no polling loop that would make a drain take up to one timeout.
func dialSocket(ctx context.Context, b *branch) (*datagramSocket, error) {
	conn, err := listen(ctx, b.input.Address)
	if err != nil {
		return nil, err
	}
	raw, err := conn.SyscallConn()
	if err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("ingest: binding %s: %w", b.input.Address, err)
	}
	b.warnUnstamped(raw)
	b.reportReceiveBuffer(receiveBuffer(raw))
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	socket := &datagramSocket{
		allow:   sourceAllowlist(b.input.Address),
		conn:    conn,
		buffer:  make([]byte, readBufferSize),
		oob:     make([]byte, stampSpace),
		raw:     raw,
		clock:   b.options.Clock,
		report:  b.report,
		input:   b.input.Name,
		edge:    b.options.Edge,
		release: stop,
		wall:    time.Now,
		key:     b.input.Address.String(),
	}
	if q := queuedFor(socket.key); q != nil {
		socket.queue.Store(q)
	}
	socket.advance(time.Now())
	socket.withdraw = b.options.Arrivals.Await(socket.waiting)
	return socket, nil
}

// warnUnstamped says, once per input and never per redial, that the kernel
// refused to stamp this socket's datagrams: each read is then stamped with its
// own instant, so a pause in reading again gives up the positions whose media
// is queued (the user, 2026-11-21, on #2265; no metric).
func (b *branch) warnUnstamped(raw syscall.RawConn) {
	if !stamping(raw) {
		b.once("arrival-stamps", "the kernel refused arrival stamps (SO_TIMESTAMP) on this input; its "+
			"position deadline falls back to the read instant")
	}
}

// reportReceiveBuffer exports the receive buffer the kernel read back for this
// input's socket, bound or inherited, and says once per input and never per
// redial that it holds less than socketBuffer (the user, 2026-11-18, on
// #2266). The gauge and the line carry the raw read-back, as the SRT door's
// line does; only the comparison halves it, on Linux alone, which reports
// double what it took (socket(7)) where darwin reports what it took. Zero is a
// read-back this build does not make.
func (b *branch) reportReceiveBuffer(granted int) {
	if granted == 0 {
		return
	}
	b.report.UDPReceiveBuffer(b.input.Name, granted)
	if took(granted) < socketBuffer {
		b.once("receive-buffer", "udp receive buffer smaller than requested",
			"requested_bytes", socketBuffer, "granted_bytes", granted, "sysctl", "net.core.rmem_max")
	}
}

// took is the buffer the kernel took, from what it read back as granted: half
// of it on Linux, which reports double what it took (socket(7)), and all of it
// on darwin, which reports what it took.
func took(granted int) int {
	if runtime.GOOS == "linux" {
		return granted / 2
	}
	return granted
}

// waiting is this socket's report to the channel's Arrivals (#2265): whether a
// datagram waits in its queue, and how long the oldest one can have waited.
// The read takes one datagram at a time, so a queued datagram's own stamp is
// unknown until it is read; every one still queued arrived after the newest
// stamp read and after the queue was last seen empty, so the age is counted
// from the later of the two and is never less than the oldest datagram's: the
// clock runs at the rule or behind it, never ahead. It is on the kernel's
// clock, as the stamps are, and the channel subtracts it from its own.
func (s *datagramSocket) waiting() (time.Duration, bool) {
	now := time.Now()
	if q := s.queue.Load(); q != nil {
		oldest, ok, handed := q.front()
		if ok {
			return now.Sub(oldest.Stamp), true
		}
		if !handed {
			return 0, false
		}
	}
	if !queued(s.raw) {
		s.advance(now)
		return 0, false
	}
	return now.Sub(time.Unix(0, s.since.Load())), true
}

// advance moves since to at if at is later. The reader and the channel's tick
// both move it, and a plain store let the reader's older stamp overwrite the
// tick's newer empty-queue instant, holding the clock back further than either
// says.
func (s *datagramSocket) advance(at time.Time) {
	for next := at.UnixNano(); ; {
		held := s.since.Load()
		if held >= next || s.since.CompareAndSwap(held, next) {
			return
		}
	}
}

// next takes one datagram off the queue and records its kernel stamp, or the
// instant it was read where the kernel stamps nothing (waiting). It returns how
// long the datagram sat in the queue before this read: zero where the kernel
// stamps nothing, and never less than zero, since a datagram cannot arrive
// after it is read.
func (s *datagramSocket) next() (int, netip.AddrPort, time.Duration, error) {
	read, oob, _, from, err := s.conn.ReadMsgUDPAddrPort(s.buffer, s.oob)
	var residency time.Duration
	if err == nil {
		now := s.wall()
		stamp, ok := receiveStamp(s.oob[:oob])
		if !ok {
			stamp = now
		}
		s.advance(stamp)
		s.stamp = stamp
		residency = max(now.Sub(stamp), 0)
	}
	return read, from, residency, err
}

// read takes one datagram off the wire, meters it, and reports the instant it
// arrived.
func (s *datagramSocket) read(ctx context.Context) ([]byte, time.Time, error) {
	datagram, arrival, err := s.receive(ctx)
	if datagram != nil {
		s.meter(len(datagram), arrival)
	}
	return datagram, arrival, err
}

// meter counts one datagram of size bytes into the arrival meter, and publishes
// the window when it closes.
func (s *datagramSocket) meter(size int, arrival time.Time) {
	if bits, packets, ready := s.rate.observe(size, arrival); ready {
		s.report.IngestRate(s.input, bits, packets, arrival)
	}
}

// receive is read without the meter, for a reader that meters only what it has
// classified as the input's own: the RTP reader leaves its sender's RTCP out
// (#797).
//
// The arrival comes off the injected clock, which is the whole of NFR-5 on this
// path: it becomes api.MediaUnit.ArrivalTS, and a scripted-clock test and a live
// node have to agree about the same line. It is the clock's reading less the
// datagram's residency in the queue (next), the kernel stamp carried onto the
// injected clock (the user, 2026-11-23, on #2290): identity with the kernel
// stamp on a live node, so a reader that stalls with datagrams queued is not
// read as an input gone silent, and a demux arrival-gap tear is not taken on
// a frame the queue still holds.
//
// The residency is a wall-clock difference, the kernel's stamp having no
// monotonic reading, so a wall clock stepped forward while a datagram waits
// would put its arrival that far early. The queue is first in, first out: no
// datagram arrived before the one read ahead of it, so no arrival is handed out
// before the last one. That bounds a step's error by the datagram's true gap to
// the one before it instead of by the step, and keeps ArrivalTS from stepping
// back where two datagrams share a kernel microsecond (#2290 review).
//
// A datagram from a source the allowlist does not name is counted on ts-ingest
// and the read takes the next one: the filter sits here, ahead of the meter and
// of any classification, so what is metered is what the input was fed.
//
// A taker reads what the node it takes over forwards, with the arrival its
// kernel stamp gives it, and the socket only once that node has stopped
// reading it; a refused taker never reads it. Each datagram read is forwarded
// in turn while a takeover of this node runs, and once this node has stopped
// reading for its taker it reads nothing more (#2264); while a taker that
// stopped reading after the seal pauses it, it waits (#2314).
func (s *datagramSocket) receive(ctx context.Context) ([]byte, time.Time, error) {
	if q := s.queue.Load(); q != nil {
		d, state := q.next(ctx)
		switch state {
		case queueGot:
			s.advance(d.Stamp)
			return s.deliver(copy(s.buffer, d.Payload), d.Stamp, max(s.wall().Sub(d.Stamp), 0))
		case queueStopped:
			<-ctx.Done()
			return nil, time.Time{}, nil
		}
		s.queue.Store(nil)
	}
	for {
		datagram, arrival, wait, err := s.readSocket(ctx)
		if wait == nil {
			return datagram, arrival, err
		}
		select {
		case <-wait:
		case <-ctx.Done():
			return nil, time.Time{}, nil
		}
	}
}

// readSocket is receive's read of the socket itself, held against a takeover's
// End so what it reads is forwarded first; wait is what a read a takeover
// halted (halted) waits on before it reads again.
func (s *datagramSocket) readSocket(ctx context.Context) ([]byte, time.Time, <-chan struct{}, error) {
	reading.RLock()
	defer reading.RUnlock()
	if wait := halted(); wait != nil {
		return nil, time.Time{}, wait, nil
	}
	read, from, residency, err := s.next()
	for err == nil && len(s.allow) > 0 && !slices.Contains(s.allow, from.Addr().Unmap()) {
		s.report.Dropped(TSIngestEdge, 1)
		read, from, residency, err = s.next()
	}
	if err != nil {
		if wait := halted(); wait != nil {
			return nil, time.Time{}, wait, nil
		}
		if ctx.Err() != nil {
			return nil, time.Time{}, nil, nil
		}
		return nil, time.Time{}, nil, fmt.Errorf("ingest: reading %s: %w", s.input, err)
	}
	datagram, arrival, err := s.deliver(read, s.stamp, residency)
	return datagram, arrival, nil, err
}

// deliver hands out the read datagram's first read bytes, forwarded first if
// a takeover runs, with its arrival.
func (s *datagramSocket) deliver(read int, stamp time.Time, residency time.Duration) ([]byte, time.Time, error) {
	forward(s.key, stamp, s.buffer[:read])
	s.last = latest(s.last, s.clock.Now().Add(-residency))
	return s.buffer[:read], s.last, nil
}

// latest is the later of a and b.
func latest(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

// sourceAllowlist is address's allowSources as the read compares them:
// through PeerAddr, the parser SRT's accept path uses, so an entry means one
// thing to the loader that refuses it and to the socket that applies it (#513,
// #826). The comparison is on the address and never the port, which is the
// sender's ephemeral choice. An entry that does not parse is left out; the
// loader refuses one before a socket is bound with it.
//
// On a multicast group the list is also the source-specific join (join), and
// the read applies it as well: the group's port is bound on every interface
// before the join, so a unicast datagram to any of the host's addresses on it
// arrives past the kernel's filter.
//
// It stops a mistaken or scanning sender, not a spoofing one: a datagram's
// source address is whatever its sender wrote.
func sourceAllowlist(address Address) []netip.Addr {
	var allow []netip.Addr
	for _, entry := range address.AllowSources {
		if addr, err := PeerAddr(entry); err == nil {
			allow = append(allow, addr)
		}
	}
	return allow
}

func (s *datagramSocket) Close() error {
	if s.withdraw != nil {
		s.withdraw()
		s.withdraw = nil
	}
	if s.release != nil {
		s.release()
		s.release = nil
	}
	return s.conn.Close()
}

// udpReader is ING-1's producer: plain UDP, unicast or multicast, and nothing
// between the socket and the demuxer.
//
// It holds no reorder window, and FR-6 makes that a property rather than an
// omission: plain UDP carries no sequence number, so there is nothing to reorder
// by and nothing to count — the demuxer's continuity counters are the only
// evidence of loss and they are one layer down. A window here would be a
// map, a clone per datagram and a recovery latency bought for a transport that
// cannot tell an out-of-order datagram from an in-order one.
type udpReader struct{ *datagramSocket }

func (r udpReader) ReadDatagram(ctx context.Context) ([]byte, time.Time, error) {
	return r.read(ctx)
}

// Depth is zero because a UDP reader holds nothing back. See
// datagramReader.Depth for why the zero is reported rather than left out.
func (r udpReader) Depth() int { return 0 }

// dialUDP opens one plain-UDP session.
func dialUDP(ctx context.Context, b *branch) (session, error) {
	socket, err := dialSocket(ctx, b)
	if err != nil {
		return nil, err
	}
	return b.tsSession(udpReader{socket})
}

var (
	_ datagramReader   = udpReader{}
	_ constructor      = newUDPSource
	_ api.IngestSource = (*branch)(nil)
)

// newUDPSource is ING-1's constructor.
var newUDPSource = branchSource(dialUDP)

// This file is the whole of plain UDP, registration included: nothing shared is
// edited to add or remove a transport (registry.go).
func init() { register(TransportUDP, newUDPSource) }
