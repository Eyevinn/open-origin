// Package sockbuf owns the size of a socket's kernel buffers: the ask, the two
// ways a kernel clamps it, and what it reports it took (ING-16, dev-1359, dev-2266).
//
// It is a package of its own because two owners of sockets that share nothing
// else ask the same question: internal/ingest's SRT and UDP doors of the sockets
// they bind, and internal/ingest/handoff of the connection a takeover crosses.
//
// It does not own what a short grant means. It returns the figure as the kernel
// reports it, and each owner decides whether to log it, export it or compare it
// (Took says how). It does not own a socket either: every call takes one its
// caller holds and leaves it open.
//
// Governed by: ING-16; OUT-8 for the hand-off's connection.
//
// Vocabulary (CONTEXT.md): the buffer is the kernel's, ahead of the first read,
// and is neither the "window" nor any queue this node keeps.
package sockbuf
