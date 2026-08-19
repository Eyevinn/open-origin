// Package ha owns cluster membership: per-channel leader election over a
// Postgres lease with a monotonic fencing term, acquisition by atomic CAS,
// renewal inside the TTL and self-fencing when it lapses, the follower's
// promotion path including the archive backfill that closes the gap between a
// leader's death and its successor's first write, and the rolling
// content-fingerprint beacon a follower verifies itself against (HA-2, HA-5,
// HA-6, HA-8).
//
// It produces exactly one thing the rest of the system consumes: a term. Writes
// are already fenced by api.WriteScope.Term, which standalone sets to zero and a
// leader sets from its lease, so the same code path runs in both deployment
// profiles and nothing below this package learns that an election exists (HA-1,
// HA-3).
//
// It does not own the Timing lock, and this is the design decision most likely
// to be undone by accident. The lock is a projection of the timeline —
// api.TimingLockAt over the events a leader already appended — so publishing is
// appending and adopting is replaying. There is no publisher, no adopter, and no
// second channel whose ordering against the event log would have to be
// arbitrated (HA-4). It does not own the timeline or the archive either: it
// appends and writes through the same api.Timeline and api.SegmentStore every
// node uses. And it does not own configuration — Postgres being configured is
// what selects the profile, and internal/config validates that block whether or
// not this package ever reads it.
//
// Governed by: HA-1..9, ARC-1, ARC-3, OUT-8, DRM-9, MON-14, OPS-3; ADR-0002,
// ADR-0003, ADR-0013.
//
// Vocabulary (CONTEXT.md): "Timing lock" — never "timing config" or "sync
// params". It is the complete deterministic parameter set a node needs for
// byte-identical output, and it is distinct from a "Timing anchor", which is one
// Interval's map from inbound PTS onto the grid — never a "sync point" or a
// "start offset". The store a leader writes is the "Archive", never a "cache" or
// a "DVR store". A node's role (packager, view, worker) is ADR-0013's; leader
// and follower are per channel, not per node, and the two axes must not be
// collapsed into one word.
package ha
