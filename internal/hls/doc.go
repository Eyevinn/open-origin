// Package hls owns the HLS rendering of a timeline: multivariant and media
// playlists over hls-m3u8, EXT-X-MAP for the CMAF init, the sliding window and
// its version auto-calculation, EXT-X-MEDIA rendition groups, I-frame and image
// playlists for trick play, the EXT-X-DISCONTINUITY and EXT-X-GAP markers a
// re-anchor, a Configuration change or a missing segment produces, and the
// EXT-X-DATERANGE tags of the input's SCTE-35 cues (PKG-5, PKG-12, AD-4).
//
// Owed, not written: nothing in this package emits LL-HLS parts, preload hints
// or blocking reload (EXT-X-PART, EXT-X-PRELOAD-HINT: PKG-10), interstitials
// (AD-6), or the older EXT-X-CUE-OUT and EXT-OATCLS-SCTE35 tags (AD-4).
//
// One structural rule is HLS-specific and easy to lose: the rendition set is
// held constant across Configurations. A player does not reload a multivariant
// playlist, so a track that comes and goes is absorbed by a stable superset with
// slot-filling — an empty subtitle track, a copied audio rendition, a missing
// video bitrate aliased to the next lower one — rather than by editing the
// ladder mid-stream (PKG-3, ADR-0006).
//
// It reaches the rest of the system through one seam: it registers with
// api.RenderManifest from an init, and a playlist is a pure function of
// api.ManifestInput. Two registrations, not one — HLS needs two documents where
// DASH needs one, so "the ladder" and "one rendition's window" are two renderings
// of the same input, told apart by Protocol. The second key is this package's own
// (ProtocolMedia), because a per-track playlist is not a protocol a client
// negotiates and the frozen surface should not grow a constant to say otherwise.
//
// It does not own when a boundary happens — internal/output's writer decides
// that and internal/timeline stores it. It does not own DASH: the two renderer
// packages never import each other. What they do share is the timeline
// projection in internal/timing — which Configuration owns which grid
// positions, and the evidence corrections on a listed run — because that is
// timeline arithmetic, not protocol policy, and one projection is what keeps
// the two documents from disagreeing about where a Configuration ends. The
// protocol rules stay here. It does not own bytes (internal/store), and it must
// not read a clock — rendering time arrives as ManifestInput.NowMS (OUT-6,
// NFR-5).
//
// Governed by: PKG-3, PKG-5, PKG-10, PKG-12, PKG-13, AD-4, AD-6, AD-12, ARC-3,
// ARC-4, OUT-6, SUB-7, SUB-9, DRM-3; ADR-0006, ADR-0012.
//
// Vocabulary (CONTEXT.md): EXT-X-GAP and EXT-X-DISCONTINUITY are normative tag
// names and are spelled as the RFC spells them — but they do not license the
// vocabulary. What the timeline holds is a "filler span", never a "gap": a
// filler span is filled, and EXT-X-GAP signals the opposite, a segment the
// origin does not have. "Interval" is never "period" (a period is a DASH
// rendering) and never "session". A "Configuration" is the media one (configID),
// never a "profile". The CLOSED-CAPTIONS cea- scheme tokens keep their legacy
// spelling; CTA-608/708 is the spelling everywhere else (SUB-9).
package hls
