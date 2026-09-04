// Package store owns where segment bytes live: the grid-derived keys
// (channel/{configID}/{track}/$Number$), idempotency and per-namespace
// monotonicity, the partial-readable hot tier, coalesce-on-complete, and the
// tier chain behind api.SegmentStore — RAM ring, local spill, write-through
// archive adapter (ARC-1, ARC-2, OUT-2, OUT-7).
//
// M0 implements the hot tier and nothing below it. M1's Phase 5 adds the
// second tier — spill.go, a local disk pack per grid-aligned partition — as an
// owner of this package rather than a new package: it attaches as the local
// half of the one WriteThrough a Memory is given, so a caller keeps addressing
// a segment rather than a tier. The eventual archive adapter attaches the same
// way and satisfies only the write-only half: WriteThrough is a Put and nothing
// else, and NewMemory reaches past the ring for a read only when the tier it was
// given is the local disk one (memory.go's durable), so a tier that cannot
// answer a read is still a tier this chain can carry. Inits are the sharper case
// and they cut the other way — api.SegmentStore.ReadInit exists precisely so a
// stateless view can render an init it did not write — which is why the argument
// is made here from WriteThrough's own shape rather than borrowed from that
// comment.
//
// It does not own protocol shape. When a segment begins, when a period breaks,
// and which segments a playlist still lists are internal/output's decisions —
// this package is told to write bytes under a key and has no opinion about what
// a manifest makes of them. It does not own the timeline either: a boundary is
// an event internal/timeline stores, and nothing here reads or writes one. And
// it never decides eviction policy per segment: eviction is coarse and
// time-partitioned, never refcounted (ARC-2) — partition.go is the janitor that
// enforces this, evicting whole grid-aligned partitions on a roll rather than
// individual segments, and it never consults a reader to decide.
//
// Two properties are load-bearing and easy to lose:
//
//   - A reader may address a segment a writer is still appending to. Readers see
//     a consistent, monotonically growing byte range and never a torn one, and a
//     read past the end blocks until the writer appends or completes rather than
//     returning short (OUT-7, OUT-3).
//   - Writes are fenced. Every session carries a term, every write re-checks it,
//     and a superseded writer is refused with api.ErrStaleTerm — which is a
//     demotion for the supervisor to act on, not a transient I/O error to retry
//     (HA-3).
//
// Governed by: ARC-1, ARC-2, OUT-2, OUT-4, OUT-7, OUT-8, HA-3, PKG-7; ADR-0001,
// ADR-0002, ADR-0004.
//
// Vocabulary (CONTEXT.md): "Archive" is the durable shared store of completed
// segments — never a "cache", a "DVR store", or a "recorder", which name
// behaviours rather than the store. The namespace element is the media
// "Configuration"'s configID (ADR-0004), never a "profile", a "format", or the
// operator's ChannelConfig. What a segment number names is a position on the
// "wall-clock grid" — never a "segment index" or a "sequence number".
package store
