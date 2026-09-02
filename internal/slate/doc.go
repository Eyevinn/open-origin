// Package slate generates the media that stands in for an input that is not
// there: an AVC video slate laid on the Configuration's own grid, carrying SMPTE
// bars or a solid colour under a "No input HH:MM:SS" clock, and the silent AAC
// frames that fill an audio track beside it.
//
// It owns the api.SlateGenerator seam's in-process backends and the frame cache
// behind them — the hi264 wrap, the parameter-set matching that makes a filled
// segment decode under the live init, the committed AAC silence frames and the
// channel count that chooses between them, the grid arithmetic that decides how
// many frames a segment holds and where each one starts, and the codec dispatch
// that answers for AVC and AAC and refuses everything else by name. It owns one
// more thing that is easy to overlook: the decision that a slate is a pure
// function. Nothing here reads a clock, opens a file, or keeps state that
// survives a restart, so the same target and the same span produce the same
// bytes in this process and in any other (AD-3) — which is what lets a filler
// span be regenerated on read rather than archived (ARC-2, ARC-3), and what
// lets a golden test hold the whole property down in one comparison.
//
// It owns one last thing, and it is the newest: the parameter sets a channel
// that has never been fed opens its Configuration on (GEN-5). They are
// synthesised from the operator's declaration alone — a rendition's coded size,
// the channel's frame rate, a track's channel count — because hi264 and mp4ff
// are wrapped here and because sets this package could not then fill would be a
// channel that went on air to serve nothing. What comes out is not special:
// the packager builds an init from them the way it builds one from an encoder's,
// and the sink compares an arriving epoch against them with the same byte
// comparison it uses everywhere else.
//
// It owns one thing that is not slate at all, and it is here because hi264 and
// mp4ff are wrapped here: the run of P_Skips that holds an *already decoded*
// picture on screen (repeat.go), which is GEN-8's `pad`. It is the opposite of a
// slate — no picture of its own, and legal only where the frame it continues
// actually is — so it takes that frame rather than a description of one, and
// continues the encoder's own frame_num and pic_order_cnt rather than restarting
// them. A repeat that restarted them is a gap_in_frame_num, which is a frame the
// decoder is entitled to reject.
//
// It does not own when to fill, which is the loss detector's decision (GEN-7),
// nor how the units reach the packager, which is the sink's (GEN-4). It does not
// own the appearance an operator authored — that arrives as Options, built from
// a ChannelConfig by internal/config, and this package never reads a
// configuration file. It does not own where a segment boundary falls: TIME-4's
// audio mapping is internal/timing's, used here rather than restated, so a
// filled audio segment and a live one at the same number carry the same sample
// count and the same tfdt by construction rather than by agreement. And it does
// not own HEVC or AV1, which are refused here with a sentence and filled in by
// M3 behind the same two methods (GEN-2, GEN-9), or the subprocess fallback that
// covers what no in-process backend can (TRANS-2).
//
// hi264 speaks mp4ff's parsed SPS and PPS, so this package is a third user of
// the mp4ff wrap internal/paramsets and internal/packager split between them —
// the parse half and the mux half. It stays on the parse side: records go in as
// bytes, a parsed type never leaves, and what crosses out is api.MediaUnits
// whose payloads are length-prefixed NAL units, framed exactly the way
// internal/demux frames a live access unit, so the sink cannot tell a filled
// unit from an ingested one (NFR-10, AD-1).
//
// Governed by: GEN-1 (hi264 IDR plus P_Skip matching the live SPS/PPS, bars or
// solid colour, "No input HH:MM:SS" overlay), GEN-3 (silent AAC on the audio
// grid, at the live track's channel count), TIME-2 and TIME-4 (audio keeps its
// own 48000 timescale, and a segment starts at the first frame at or after the
// boundary), GEN-4 (slate and live share one
// init and one numbering), GEN-5 (the sets a cold start opens on are
// synthesised here from what the operator declared, and are ordinary sets
// afterwards), GEN-7 (the detector calls this per track), MEDIA-1 (the
// one normalized media model), GEN-8 (the P_Skip run that holds the last decoded
// picture on screen), TIME-1 (the frames sit on the Configuration's grid), ARC-2 and ARC-3 (filler is regenerated, never stored), HA-4
// (byte-identical output across nodes), NFR-10 (hi264 and mp4ff stay wrapped);
// ADR-0014.
//
// Vocabulary (CONTEXT.md): what this package produces is "slate" — the content —
// and the outage it covers is a "filler span"; the two are not
// interchangeable, and neither is a "gap", because a filler span is filled. The
// parameter sets belong to a media "Configuration" (configID), never a "profile"
// or a "format". A frame's position is a "grid position" or a segment number,
// never a "sequence number".
package slate
