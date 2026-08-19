// Package subs owns text: every path from a subtitle or caption on the wire to
// a cue the rest of the system can carry. That is teletext decoding over
// go-astisub, DVB-sub bitmap decoding to RGBA, the api.OCREngine seam and the
// preprocessing and bitmap-hash cache in front of it, CTA-608/708 extraction
// from the video elementary stream, and the stpp/IMSC1 and wvtt sparse-track
// carriage those cues are written into (SUB-1, SUB-3..6, SUB-9, DEMUX-9).
//
// It does not own the cue model. The canonical cue type lives in internal/media
// because manifests, packaging, and this package all need it and none of them
// should import the others to get it; this package fills that model and reads it
// back, but does not define it (SUB-2).
//
// It does not own the OCR process either. api.OCREngine is a boundary on
// purpose: the engine runs out of process, supervised, and when it is down this
// package emits an empty or last cue and alarms rather than dropping the track
// or taking the channel with it (OPS-2). It does not own manifest signalling —
// internal/dash and internal/hls decide how an Accessibility descriptor or an
// EXT-X-MEDIA rendition is written — and it does not own encryption, because
// text tracks are left in clear and the CENC path skips them (DRM-7).
//
// Governed by: SUB-1..9, DEMUX-8, DEMUX-9, DEMUX-11, DRM-7, OPS-2, ING-12,
// MEDIA-3; ADR-0012.
//
// Vocabulary (CONTEXT.md): CTA-608/708 is the spelling throughout — the CEA
// renamed itself CTA in 2015 and the specs are identical. The two exceptions are
// legacy library API names (mp4ff's sei.CTA608* is already renamed; older
// releases are not) and the normative cea- manifest scheme tokens
// (urn:scte:dash:cc:cea-608:2015), which must not be modernized (DEMUX-9,
// SUB-9). A subtitle track is carried on the same "wall-clock grid" as every
// other track — never a "sequence number" when the grid position is meant — and
// a sparse track's empty sample is not a "gap" in the sense a "filler span"
// is.
package subs
