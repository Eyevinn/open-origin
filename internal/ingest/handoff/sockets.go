package handoff

import (
	"fmt"
	"net"
	"os"
	"sync"
)

// sockets is the node's table of its datagram sockets: the ones its readers
// bound (Register), which a hand-off passes, and the ones a takeover received,
// which they take in place of binding (InheritedUDP). It is node-wide because
// the sockets are: a channel's branches are built in internal/channel, and a
// port belongs to the node. Each is keyed by the input's address as its document declares it
// (ingest.Address.String), so the taker finds it from its own document.
var sockets = struct {
	sync.Mutex
	bound     map[string]*net.UDPConn
	inherited map[string]*os.File
	queues    map[string]*Queue
}{bound: map[string]*net.UDPConn{}, inherited: map[string]*os.File{}, queues: map[string]*Queue{}}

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

// Inherit installs the sockets a takeover received, for InheritedUDP and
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

// InheritedUDP is the received datagram socket under key, or nil.
func InheritedUDP(key string) (*net.UDPConn, error) {
	file := TakeInherited(key)
	if file == nil {
		return nil, nil
	}
	defer func() { _ = file.Close() }()
	packets, err := net.FilePacketConn(file)
	if err != nil {
		return nil, fmt.Errorf("ingest: taking the passed socket for %s: %w", key, err)
	}
	conn, ok := packets.(*net.UDPConn)
	if !ok {
		_ = packets.Close()
		return nil, fmt.Errorf("ingest: the socket passed for %s is a %T rather than a UDP socket", key, packets)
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

// Register records the datagram socket its reader bound or took under key, for a
// later hand-off.
func Register(key string, conn *net.UDPConn) {
	sockets.Lock()
	defer sockets.Unlock()
	sockets.bound[key] = conn
}

// QueueFor returns the queue Taking.Queue installed under key, or nil.
func QueueFor(key string) *Queue {
	sockets.Lock()
	defer sockets.Unlock()
	return sockets.queues[key]
}
