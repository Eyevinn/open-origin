// Package es owns the elementary-stream layer: turning one reassembled PES
// payload into the access units a packager can put in an mdat, and reporting the
// parameter-set epoch each track opens (DEMUX-3, DEMUX-5).
//
// One parser per codec, each behind the same one-method shape, which is what makes
// DEMUX-2's detect-but-don't-support posture free rather than a separate check: a
// recognized stream type with no parser registered for it alarms by construction.
//
// The parsers are in-house because nothing published does them (reuse risk
// R-3). The AVC and HEVC parsers do their own annex-B splitting and
// length-prefixing — the framing an avcC or hvcC with lengthSizeMinusOne=3
// declares, which is what the packager writes verbatim — and read the
// parameter sets (SPS/PPS, plus HEVC's VPS) out of the bitstream rather than
// out of a container that already parsed them. They also lift a copy of two SEI
// payload types into the epoch — the mastering display colour volume and the
// content light level (DEMUX-13) — because those describe the init and the
// parameter sets do not carry them; the SEI NAL unit itself still travels in
// the sample, so that is a copy and not a move. The audio framers are likewise
// this package's own: ADTS by sync word, protection bit and a bounded frame
// length, with the AudioSpecificConfig derived from the first header; AC-3 and
// E-AC-3 by syncframe, with the dac3/dec3 record derived from the first bit
// stream information — in both cases because the elementary stream is where an
// MPEG-2 TS actually states the configuration.
//
// Every length in here is a claim. A NAL that runs past the access unit and an
// ADTS frame length that overruns the payload are both refused against a bound
// rather than allocated for (ING-12), and a parser never returns a partially
// framed unit: a unit that made it out is one the bitstream described completely.
//
// It does not own timing beyond restating what the PES header said. Presentation
// and decode timestamps stay the source's own on the 90 kHz clock, and the
// per-frame arithmetic for a run of audio frames sharing one header timestamp is
// exact integer arithmetic on the sample rate rather than a duration in wall time
// (TIME-8). It does not own track identity, PID routing, or discontinuity
// classification (internal/demux, internal/timing), and it does not own the init
// segment the parameter sets end up in (internal/packager).
//
// Governed by: DEMUX-2, DEMUX-3, DEMUX-5, DEMUX-13, ING-12, MEDIA-1, TIME-8,
// NFR-4.
//
// Vocabulary (CONTEXT.md): a parameter-set change is what may open a new
// "Configuration" (configID) — never a "profile", never a "format" unqualified,
// and never the operator's ChannelConfig. An access unit is an access unit, never
// a "frame" when precision matters: an audio PES payload carries several.
package es
