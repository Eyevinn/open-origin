// Package pes owns the cross-packet accumulator: turning the payloads of a run of
// transport packets on one PID back into the packetized-elementary-stream packet
// they were carrying, and reading its presentation and decode timestamps out of
// the header (DEMUX-1, DEMUX-4).
//
// It exists because gots does not. gots parses a PES *header* from bytes a caller
// has already concatenated, and concatenating them is the whole of the work: a
// video PES packet routinely declares a length of zero and is delimited only by
// the next payload-unit start indicator, so the accumulator — not a length field
// — decides where an access unit ends. That gap is recorded as reuse risk R-3, and
// this package is the in-house answer to it.
//
// A payload-unit start is the only frame boundary this package trusts. It never
// believes a declared PES packet length in preference to it: a length that lies
// is the cheapest malformed input in the format, and a caller that trusted one
// would either allocate what it was told to or hand out a frame that stopped in
// the middle of an access unit. The declared length is used as a bound to check
// against, never as an instruction to allocate (ING-12).
//
// It does not own what the payload means. Splitting an access unit into NAL units,
// framing ADTS, and extracting parameter sets are internal/demux/es's; deciding
// which PID feeds which track is internal/demux's. It does not own transport
// either: it never sees a 188-byte packet, only the payload bytes one carried, the
// payload-unit start bit, and the discontinuity its caller marks: the PCR PID's
// discontinuity_indicator, latched, or a break the caller detected (dev-1124;
// random_access_indicator is not read).
//
// Governed by: DEMUX-1, DEMUX-4, DEMUX-10, ING-12, NFR-4.
//
// Vocabulary (CONTEXT.md): the timestamps this package reads are the source's own
// and are never rewritten onto the "wall-clock grid" — a "Timing anchor" maps them
// there, and it belongs to internal/timing. A discontinuity indicator is
// *detected* here and classified elsewhere.
package pes
