package ingest

import "golang.org/x/sys/unix"

// inQueue asks a UDP socket for the size of the datagram at the head of its
// queue, zero when none waits (queued).
const inQueue = unix.SIOCINQ
