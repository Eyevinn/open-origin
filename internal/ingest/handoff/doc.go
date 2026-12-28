// Package handoff owns the connection a takeover crosses, at both its ends
// (ADR-0017): the running node's half (Handoff), the taker's (Taking), the frames
// between them, and the node's table of the datagram sockets it passes. Over a
// Unix socket under segdir the running node passes its listening sockets, as
// descriptors, and each channel's anchor; forwards the datagrams it reads, which
// the taker packages in step; digests each position it packages and compares it
// with the taker's (the same-cut gate); and, once every pack it has open is
// committed, seals and hands over each channel's writer term. The sequence's
// rules are the ADR's; this package keeps them at the wire. Each end is a process
// of the same user on the same segdir, so what the other sends is trusted
// (ING-12's carve-out).
//
// It is a package of its own so that the reads it stops, pauses and resumes are
// asked of it by name. internal/ingest's udp reader brackets a read with
// StartRead and EndRead, passes on what it read with Forward and waits while
// Halted says so (reader.go); the lock and the flags behind them were once
// package variables that reader reached into.
//
// It does not own a socket's reading, binding or address: internal/ingest binds
// and reads, registers what it bound under a key this package never parses, and
// says when. It does not own when a takeover may start, seal or be given up, nor
// what the taker writes: those are cmd/open-origin's, and internal/store's and
// internal/timeline's holds (internal/held). SRT is not passed at all: gosrt
// binds its own socket and takes no descriptor.
//
// The state is the process's and not a value's, because the sockets are: a port
// belongs to the node, and a channel's readers are built far from the takeover
// that stops them. A process runs one takeover at a time.
//
// Governed by: OUT-8, ING-12, ING-16; ADR-0017.
//
// Vocabulary (CONTEXT.md): the "Hand-off" is this connection and what crosses
// it, and the "Takeover" is the whole replacement of one process by another; the
// process taking over is the "Taker", never a "standby", which is an input's
// redundancy role. The "Seal" is the running node's word that it writes no more.
package handoff
