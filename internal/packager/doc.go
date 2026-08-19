// Package packager owns the production of Conditioned CMAF: init segments with
// their codec descriptors, chunked media segments as one moof plus mdat per
// chunk, per-sample durations and sizes and composition offsets, emsg, sidx and
// prft boxes, the grouping of pre-encoded renditions into one multi-track
// fragment, and the colour and HDR boxes a stream's metadata requires (PKG-1,
// PKG-2, PKG-7, PKG-9, PKG-11, PKG-13).
//
// This is where mp4ff lives. It is pinned and wrapped: a parsed mp4ff type never
// crosses into pkg/api, which is why an upstream rename cannot become a breaking
// change to our public surface (NFR-10).
//
// It does not own the grid. Which segment a sample belongs to, and what tfdt a
// segment starts at, are computed by internal/timing from the Configuration's
// grid; this package writes what it is told and never counts its way to a
// segment number (TIME-1, TIME-3). It does not own where bytes go — it hands
// them to internal/output's writer, which decides protocol shape, which hands
// them to internal/store, which decides keys and tiers. It does not own
// manifests (internal/dash, internal/hls) and it does not own the ABR ladder's
// *existence*: renditions arrive pre-encoded and cross-aligned, and a mismatch
// is alarmed rather than re-timed, because transcoding is never the path to ABR
// (PKG-6, PKG-7).
//
// null.go is a slot-holder, not a packager: it forwards nothing and closes the
// channel it created when its input closes. M1 demotes it to a test double when
// CMAF fragmentation lands in this package, and the supervisor above it never
// learns the difference.
//
// Governed by: PKG-1..15, TIME-2, TIME-3, TIME-9, OUT-7, ARC-1, DRM-2, DEMUX-13,
// NFR-1, NFR-3, NFR-10; ADR-0004, ADR-0009, ADR-0014.
//
// Vocabulary (CONTEXT.md): what this package produces is "Conditioned CMAF" —
// never "the media format", never "our fMP4", and never a "mezzanine", which
// names a retranscode source. A segment's number is its position on the
// "wall-clock grid", never a "segment index" or a "sequence number". The init a
// segment refers to belongs to a media "Configuration" (configID), never a
// "profile" or a "version".
package packager
