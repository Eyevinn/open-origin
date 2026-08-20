// Package psi owns program-specific information: reassembling one PAT or PMT
// section out of the payloads of consecutive transport packets, and reading the
// program map, the PCR PID, the elementary-stream list and its descriptor loops
// out of a section once it is whole (DEMUX-1, DEMUX-2).
//
// It is a package of its own so that each step ING-12 asks to be hardened is one
// exported function over one byte slice. A crasher's seed should be the smallest
// input that reproduces it, and the smallest input that reproduces a bad
// descriptor loop is a section — not a socket, a datagram and a PMT PID.
//
// Every length field in here is treated as a claim rather than a fact. The
// section length is checked against the bytes that actually arrived before the
// section is handed to the underlying gots parser, because that parser computes
// its descriptor-loop bound in unsigned arithmetic and a section shorter than its
// own fixed fields underflows it — a two-byte input walking off the end of the
// buffer. Bounding first is what makes the reuse safe rather than merely
// convenient.
//
// It does not own what the streams mean. Mapping a stream type onto a codec,
// deciding which PID feeds which declared track, and noticing that a PMT version
// changed are internal/demux's, because they are decisions about a program rather
// than facts about a section. It does not own transport either: it never sees a
// 188-byte packet, only the payload bytes one was carrying and whether that
// payload started a new section.
//
// Governed by: DEMUX-1, DEMUX-2, DEMUX-10, ING-12, NFR-4.
//
// Vocabulary (CONTEXT.md): a PMT version change is *detected* here and
// *classified* elsewhere; what it may open is a new "Configuration" (configID),
// never a "profile" and never the operator's ChannelConfig. A section is a
// section, never a "table" — a table is the sequence of them.
package psi
