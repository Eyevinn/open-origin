// Package crypto owns encryption of media and the key seam in front of it: the
// api.KeyProvider implementations (CPIX/SPEKE over mutually-authenticated TLS,
// static, Clear Key), the CPIX document model, cenc and cbcs sample encryption
// over mp4ff with the per-codec protect ranges, PSSH construction, and the
// deterministic IV derivation from {KID, configID, segment number} that makes
// two nodes produce byte-identical encrypted segments (DRM-1..5, DRM-9).
//
// Two rules here are the difference between a DRM implementation and a leak,
// and both are this package's alone to keep:
//
//   - Fail closed. An encrypted channel never serves cleartext. If key material
//     cannot be fetched, this package returns an error and the channel stops or
//     serves slate marked unavailable — it never falls back to clear (DRM-10).
//   - Key material is memory-only. It is never written to the ring, the spill
//     directory, the segment store, a thumbnail, or a log, and it is zeroized on
//     channel teardown (DRM-8, DRM-10).
//
// It does not own key *history*. Which KID covered which range is timeline
// metadata — internal/timeline stores KIDs and ranges and never key bytes
// (DRM-13). It does not own when a rotation happens: a deliberate rotation opens
// a new Interval, a decision that belongs to the boundary logic in
// internal/output, and this package is told which key period it is encrypting
// under. It does not own the at-rest key's storage either (ADR-0005 puts that in
// Postgres or a vault), only its use. And it does not own manifest signalling —
// internal/dash and internal/hls render ContentProtection and EXT-X-KEY from
// what this package produces.
//
// Governed by: DRM-1..14, ARC-1, HA-7, PKG-15, SEC-1, NFR-6, OPS-5; ADR-0003,
// ADR-0005, ADR-0014.
//
// Vocabulary (CONTEXT.md): a key period is an "Interval" — never a "period",
// which in this codebase names a DASH rendering, even though DRM-6 rotates on
// what a manifest will express as one. The at-rest key and the delivery key are
// named apart every time: the at-rest key is an infrastructure key for the
// "Archive" (never a "cache" or a "DVR store"), the delivery key comes from the
// external DRM domain, and a symbol called just "the key" is a bug report
// waiting to happen. A "Configuration" is the media one (configID), which is
// also an input to the IV — never a "profile".
package crypto
