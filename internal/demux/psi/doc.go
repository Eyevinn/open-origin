// Package psi owns program-specific and DVB service information: reassembling
// one section out of the payloads of consecutive transport packets, and reading
// the program map, the PCR PID, the elementary-stream list and its descriptor
// loops out of a section once it is whole (DEMUX-1, DEMUX-2) — and, on the same
// section layer, the service names an SDT publishes and the now-and-next events
// an EIT present/following does (DEMUX-6), with the character-table decoding
// EN 300 468 Annex A puts under both.
//
// The DVB tables are here rather than in a package of their own because they are
// not a second kind of parsing. They are the same section, with the same length
// claims to disbelieve, the same CRC to close and the same descriptor loop to
// walk; the only thing that differs is which fields the bytes stand for. Sharing
// the layer is also what makes the table_id check meaningful, because the reason
// it exists is that these tables share PIDs with each other.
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
// than facts about a section. Nor does it own what a parsed service name or event
// is *for*: a parse carries the instant it happened and nothing else, and whether
// a name is stale, whether it matches the configured channel, and how it reaches
// an operator are the monitor's (MON-5, task #33). A parser that decided when its
// own output had expired would be a parser that has to remember, and a parser
// that remembers can be stale. It does not own transport either: it never sees a
// 188-byte packet, only the payload bytes one was carrying and whether that
// payload started a new section.
//
// Governed by: DEMUX-1, DEMUX-2, DEMUX-6, DEMUX-10, MON-5, ING-12, NFR-4.
//
// Vocabulary (CONTEXT.md): a PMT version change is *detected* here and
// *classified* elsewhere; what it may open is a new "Configuration" (configID),
// never a "profile" and never the operator's ChannelConfig. A section is a
// section, never a "table" — a table is the sequence of them, which is why an
// EIT present/following parse reports which of its two sections it read rather
// than pretending to be both. An EIT event is an "Event" here only in the DVB
// sense of the table's own field names; the timeline overlay CONTEXT.md calls an
// Event is a different thing, and the schedule entry this table describes is a
// "Programme" there (DEMUX-12).
package psi
