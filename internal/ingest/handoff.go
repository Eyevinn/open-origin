package ingest

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"sync"
	"syscall"
	"time"

	"github.com/Eyevinn/open-origin/internal/ingest/sockbuf"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// The hand-off (ADR-0017, #2263): a running node passes its listening sockets and
// each channel's anchor to the process taking it over, over a Unix socket at
// <segdir>/.state/handoff.sock (user, 2026-11-21), the sockets as descriptors
// (SCM_RIGHTS). A passed descriptor is the same socket, so nothing is bound
// twice and no flow is split between two sockets on one port: a datagram queued
// in it is read once, by whichever process reads next. Which one reads when is
// the takeover sequence's (rule e, #2264), not this file's.
//
// SRT is not passed: gosrt binds its own socket and takes no descriptor, so the
// old process closes its SRT door when it seals and the new one binds it after
// (user, 2026-11-22). Its encoders reconnect.

// Offer is what a node passes: its listening sockets by key, and each
// channel's anchor.
type Offer struct {
	Sockets map[string]*os.File
	Anchors map[api.ChannelID]api.TimingAnchor
}

// HandoffVersion is the hand-off protocol this build speaks, in the header the
// running node sends and in the taker's 'V' frame back (#2348). A build from
// before versions sends none, read as 0: it speaks a protocol this one does not
// (#2343's 'S' body), so it differs as any other version does.
const HandoffVersion = 1

// ErrHandoffVersion is a takeover refused before the seal because the running
// node and the taker speak different hand-off protocol versions (#2348, the
// user 2026-11-24): the running node runs on and the taker exits.
var ErrHandoffVersion = errors.New("the running node and the taker speak different hand-off protocol versions")

// versionDiffers is ErrHandoffVersion naming both versions, the running node's
// first.
func versionDiffers(running, taker int) error {
	return fmt.Errorf("%w: the running node speaks version %s, the taker version %s", ErrHandoffVersion,
		versionName(running), versionName(taker))
}

func versionName(version int) string {
	if version == 0 {
		return "0 (none sent: a build from before versions)"
	}
	return fmt.Sprint(version)
}

// handoffHeader is the message ahead of the descriptors: the keys in the order
// their descriptors follow, one per one-byte message, and the anchors.
type handoffHeader struct {
	Version int                                `json:"version"`
	Sockets []string                           `json:"sockets"`
	Anchors map[api.ChannelID]api.TimingAnchor `json:"anchors"`
	// Forwarded is how many of Sockets are datagram sockets, the ones the
	// running node forwards what it reads from, which size the connection's
	// buffers on both ends (sizeHandoffBuffer).
	Forwarded int `json:"forwarded"`
}

// sizeHandoffBuffer asks for sockbuf.UDP per forwarded socket as the hand-off
// connection's send buffer on the running node's end, send, and its receive
// buffer on the taker's (#2314, the user 2026-11-24), and returns the ask and
// what the kernel reports it took, as a udp socket's buffer is read back. A
// datagram socket's own buffer holds sockbuf.UDP while its reader waits, so
// the connection holds as long a wait of the taker for each; a kernel that caps
// it takes the largest size it allows (sockbuf.SizeReceive). Nothing forwarded
// asks for nothing.
func sizeHandoffBuffer(conn *net.UnixConn, send bool, forwarded int) (asked, granted int) {
	if forwarded == 0 {
		return 0, 0
	}
	asked = sockbuf.UDP * forwarded
	raw, err := conn.SyscallConn()
	if err != nil {
		return asked, 0
	}
	if send {
		granted, _ = sockbuf.SizeSend(raw, asked)
	} else {
		granted, _ = sockbuf.SizeReceive(raw, asked)
	}
	return asked, granted
}

// ErrHandoffPathTooLong is a hand-off socket path a Unix socket address cannot
// hold (sun_path: 104 bytes on Darwin, 108 on Linux, with its NUL).
var ErrHandoffPathTooLong = errors.New("ingest: the hand-off socket's path is longer than a Unix socket address holds")

// CheckHandoffPath refuses a path a Unix socket cannot bind, naming its length
// and the limit.
func CheckHandoffPath(path string) error {
	if limit := len(syscall.RawSockaddrUnix{}.Path) - 1; len(path) > limit {
		return fmt.Errorf("%w: %s is %d bytes, the limit is %d", ErrHandoffPathTooLong, path, len(path), limit)
	}
	return nil
}

// ListenHandoff opens the hand-off socket at path, mode 0600, replacing one a
// stopped node left.
func ListenHandoff(path string) (*net.UnixListener, error) {
	if err := CheckHandoffPath(path); err != nil {
		return nil, err
	}
	if info, err := os.Lstat(path); err == nil && info.Mode()&os.ModeSocket != 0 {
		_ = os.Remove(path)
	}
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return nil, fmt.Errorf("ingest: opening the hand-off socket %s: %w", path, err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		_ = listener.Close()
		return nil, fmt.Errorf("ingest: opening the hand-off socket %s: %w", path, err)
	}
	return listener, nil
}

// ServeHandoff answers every connection on listener with offer's sockets and
// anchors, then hands the connection to hand as a Handoff, which owns the
// takeover from there and returns once it has ended; a nil hand ends it at
// once. Connections are answered one at a time, so one takeover runs at a
// time. It returns once listener is closed. offer's files are closed after
// each answer.
func ServeHandoff(listener *net.UnixListener, offer func() Offer, hand func(*Handoff)) error {
	for {
		conn, err := listener.AcceptUnix()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return nil
			}
			return fmt.Errorf("ingest: accepting on the hand-off socket: %w", err)
		}
		given := offer()
		forwarded := forwardedOf(given.Sockets)
		asked, granted := sizeHandoffBuffer(conn, true, forwarded)
		err = writeHandoff(conn, given, forwarded)
		for _, file := range given.Sockets {
			_ = file.Close()
		}
		if err == nil && hand != nil {
			handoff := newHandoff(conn, asked, granted)
			hand(handoff)
			handoff.Close()
		}
		_ = conn.Close()
	}
}

func writeHandoff(conn *net.UnixConn, offer Offer, forwarded int) error {
	header := handoffHeader{Version: HandoffVersion, Anchors: offer.Anchors, Forwarded: forwarded}
	for key := range offer.Sockets {
		header.Sockets = append(header.Sockets, key)
	}
	frame, err := encodeFrame(0, header)
	if err != nil {
		return err
	}
	// The header is a frame's length and body with no kind ahead of them.
	if _, err := conn.Write(frame[1:]); err != nil {
		return fmt.Errorf("ingest: writing the hand-off: %w", err)
	}
	// One descriptor per one-byte message, so no read joins two and no
	// kernel's per-message limit on descriptors is reached.
	for _, key := range header.Sockets {
		rights, err := unixRights(offer.Sockets[key])
		if err != nil {
			return fmt.Errorf("ingest: passing %s: %w", key, err)
		}
		if _, _, err := conn.WriteMsgUnix([]byte{0}, rights, nil); err != nil {
			return fmt.Errorf("ingest: passing %s: %w", key, err)
		}
	}
	return nil
}

// Takeover connects to the running node's hand-off socket at path and returns
// what it passed, its sockets and anchors, once they have arrived; the
// datagrams it forwards from then on, and what it says, arrive on the Taking
// (takeover.go). A ctx that ends first ends the wait, and Takeover returns
// ctx's cause: a running node that never answers would otherwise hold the
// taker for good.
func Takeover(ctx context.Context, path string) (*Taking, error) {
	if err := CheckHandoffPath(path); err != nil {
		return nil, err
	}
	dialed, err := new(net.Dialer).DialContext(ctx, "unix", path)
	if err != nil && ctx.Err() != nil {
		return nil, context.Cause(ctx)
	}
	if err != nil {
		return nil, fmt.Errorf("ingest: no running node answers on the hand-off socket %s: %w", path, err)
	}
	conn := dialed.(*net.UnixConn)
	stop := context.AfterFunc(ctx, func() { _ = conn.SetReadDeadline(time.Unix(1, 0)) })
	received, err := receiveHandoff(conn)
	stop()
	if err != nil {
		_ = conn.Close()
		if ctx.Err() != nil {
			return nil, context.Cause(ctx)
		}
		return nil, err
	}
	go received.receive()
	return received, nil
}

// receiveHandoff reads one hand-off from conn: its header and each socket.
// Reading what the running node sends next is receive's.
func receiveHandoff(conn *net.UnixConn) (*Taking, error) {
	var header handoffHeader
	if err := readBody(conn, &header); err != nil {
		return nil, fmt.Errorf("ingest: reading the hand-off: %w", err)
	}
	offer := Offer{Sockets: map[string]*os.File{}, Anchors: header.Anchors}
	oob := make([]byte, 64)
	for _, key := range header.Sockets {
		file, err := readRights(conn, oob, key)
		if err != nil {
			for _, f := range offer.Sockets {
				_ = f.Close()
			}
			return nil, fmt.Errorf("ingest: receiving %s: %w", key, err)
		}
		offer.Sockets[key] = file
	}
	// Every descriptor is read first, so the running node has written its whole
	// hand-off and reads this version whatever it is.
	err := writeFrame(conn, frameVersion, HandoffVersion)
	if header.Version != HandoffVersion {
		err = fmt.Errorf("ingest: %w", versionDiffers(header.Version, HandoffVersion))
	} else if err != nil {
		err = fmt.Errorf("ingest: answering the hand-off with this node's version: %w", err)
	}
	if err != nil {
		for _, f := range offer.Sockets {
			_ = f.Close()
		}
		return nil, err
	}
	received := newTaking(offer, conn)
	received.asked, received.granted = sizeHandoffBuffer(conn, false, header.Forwarded)
	return received, nil
}

func readRights(conn *net.UnixConn, oob []byte, key string) (*os.File, error) {
	_, oobn, _, _, err := conn.ReadMsgUnix(make([]byte, 1), oob)
	if err != nil {
		return nil, err
	}
	fds, err := parseRights(oob[:oobn])
	if err != nil {
		return nil, err
	}
	if len(fds) != 1 {
		return nil, fmt.Errorf("%d descriptors arrived where one was sent", len(fds))
	}
	return os.NewFile(uintptr(fds[0]), key), nil
}

// sockets is the node's table of its datagram sockets: the ones listen bound,
// which a hand-off passes, and the ones a takeover received, which listen takes
// in place of binding. It is node-wide because the sockets are: a channel's
// branches are built in internal/channel, and a port belongs to the node.
// Each is keyed by the input's address as its document declares it
// (Address.String), so the taker finds it from its own document.
var sockets = struct {
	sync.Mutex
	bound     map[string]*net.UDPConn
	inherited map[string]*os.File
	queues    map[string]*pending
}{bound: map[string]*net.UDPConn{}, inherited: map[string]*os.File{}, queues: map[string]*pending{}}

// DatagramSockets is the datagram sockets this node holds, each a duplicate
// the caller closes, for an Offer.
func DatagramSockets() map[string]*os.File {
	sockets.Lock()
	defer sockets.Unlock()
	files := map[string]*os.File{}
	for key, conn := range sockets.bound {
		file, err := conn.File()
		if err != nil {
			delete(sockets.bound, key) // closed since it was bound
			continue
		}
		files[key] = file
	}
	return files
}

// Inherit installs the sockets a takeover received, for listen and
// TakeInherited to take in place of binding. Each is taken at most once.
func Inherit(files map[string]*os.File) {
	sockets.Lock()
	defer sockets.Unlock()
	for key, file := range files {
		sockets.inherited[key] = file
	}
}

// TakeInherited returns the received socket under key, or nil, and forgets it.
func TakeInherited(key string) *os.File {
	sockets.Lock()
	defer sockets.Unlock()
	file := sockets.inherited[key]
	delete(sockets.inherited, key)
	return file
}

// inheritedUDP is the received datagram socket for address, or nil.
func inheritedUDP(address Address) (*net.UDPConn, error) {
	file := TakeInherited(address.String())
	if file == nil {
		return nil, nil
	}
	defer func() { _ = file.Close() }()
	packets, err := net.FilePacketConn(file)
	if err != nil {
		return nil, fmt.Errorf("ingest: taking the passed socket for %s: %w", address, err)
	}
	conn, ok := packets.(*net.UDPConn)
	if !ok {
		_ = packets.Close()
		return nil, fmt.Errorf("ingest: the socket passed for %s is a %T rather than a UDP socket", address, packets)
	}
	return conn, nil
}

// forwardedOf is how many of files are this node's datagram sockets: those a
// takeover forwards what it reads from.
func forwardedOf(files map[string]*os.File) int {
	sockets.Lock()
	defer sockets.Unlock()
	n := 0
	for key := range files {
		if sockets.bound[key] != nil {
			n++
		}
	}
	return n
}

// held records a socket listen bound or took, for a later hand-off.
func held(address Address, conn *net.UDPConn) {
	sockets.Lock()
	defer sockets.Unlock()
	sockets.bound[address.String()] = conn
}
