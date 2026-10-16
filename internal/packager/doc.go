// Package packager owns the production of Conditioned CMAF: init segments with
// their codec descriptors, chunked media segments as one moof plus mdat per
// chunk, per-sample durations and sizes and composition offsets, the grouping of
// pre-encoded renditions into one multi-track fragment, and the colour and HDR
// boxes a stream's metadata requires (PKG-1, PKG-2, PKG-7, PKG-9, PKG-11,
// PKG-13). It writes no emsg or sidx box: PKG-11 is not built. Each media
// segment opens with one prft, after its styp and before its first moof, pairing
// media_time = tfdt with NTP = availabilityStartTime + tfdt: a function of the
// grid and of no clock, so two nodes write it identically (#1064). The per-chunk
// prft PKG-9's low-latency DASH would add is not written.
//
// This is where mp4ff's mux half lives. It is pinned and wrapped: a parsed mp4ff
// type never crosses into pkg/api, which is why an upstream rename cannot become
// a breaking change to our public surface (NFR-10).
//
// The parse half is internal/paramsets, and the split is along the question
// asked rather than along the library. What an epoch's records *say* — the kind,
// the RFC 6381 codec string, the picture size, the sampling rate and channel
// count — is derivable by anyone who may not mux, and both manifest renderers
// need it; deriving it here would have bound internal/dash and internal/hls to
// this package, which is how a renderer ends up one import away from a moof
// writer. So paramsets owns the readers and this package owns the writers, they
// meet on records rather than on decoded boxes, and neither one's mp4ff types
// reach the other.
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
// It does own one decision that looks like somebody else's: what to do about a
// segment whose media does not cover it (GEN-8). A missing reference frame, a
// partial GOP, a PTS gap and ADR-0008's truncation boundary all reach this
// package as the same fact — a decode timeline that stops or steps inside a grid
// position — and the only place that fact is complete is the instant the segment
// closes, which is here. So gop.go truncates the media at the damage and applies
// the configured policy to the remainder — or, when the damage took the head, to
// the whole position (#70). What it does *not* own is the frames
// that cover it: short publishes none, and pad and splice ask the Concealer seam,
// whose one implementation is internal/channel's over the same slate generator
// the live↔filler switchover uses. This package therefore never learns that slate
// exists, which is the same one-filler-path rule AD-1 states for the sink.
//
// oraclefiles.go is the one exception to that ownership list, and it is here
// because it has nowhere else to be. oracle.go — the PKG-15 conformance lane's
// generator and checker — is `//go:build ignore`, so it can host no test of its
// own; UnexpectedOracleFiles is the part of it that decides whether the
// committed oracle directory holds a file no reader claims, which is the part
// worth testing, so it lives here as an ordinary exported symbol with an
// ordinary test beside it. It produces no Conditioned CMAF and is called by
// nothing in the product's own path.
//
// There is no slot-holder packager. This paragraph described a null.go that
// forwarded nothing and closed the channel it created, to be demoted to a test
// double when CMAF fragmentation landed in this package. Fragmentation landed —
// it is what the first paragraph above describes — and the file went with it in
// 5b41499: there is no such file in the package and no packager.Null anywhere in
// the tree, so the charter named a file a reader could not open. Nor is there a
// supervisor above it any more: internal/hub holds no reference to this package,
// because it supervises a channel rather than opening one. What enters here is
// internal/channel's write chain (generation.go) and internal/output's filler
// (filler.go), each calling New directly — a muxer a caller owns, and not a slot
// in a supervised transform chain.
//
// Governed by: PKG-1..15, TIME-2, TIME-3, TIME-9, GEN-8, OUT-7, ARC-1, DRM-2,
// DEMUX-13, NFR-1, NFR-3, NFR-10; ADR-0004, ADR-0008, ADR-0009, ADR-0014.
//
// Vocabulary (CONTEXT.md): what this package produces is "Conditioned CMAF" —
// never "the media format", never "our fMP4", and never a "mezzanine", which
// names a retranscode source. A segment's number is its position on the
// "wall-clock grid", never a "segment index" or a "sequence number". The init a
// segment refers to belongs to a media "Configuration" (configID), never a
// "profile" or a "version". A segment whose media stops before it does is
// "short" — never "truncated", which names what the *media* was, and never
// "partial", which is ADR-0008's word for the boundary rather than the segment.
package packager
