// Package timeline owns the Configuration / Interval / filler-span event log:
// the append-only history a manifest is regenerated from, the query a catch-up
// view reads, and the watch a follower or an external view service follows
// (ARC-3, ARC-4, MEDIA-4).
//
// M0 implements the in-process sink. The Postgres backend ADR-0001 budgets as a
// real second implementation is a future owner of this package, not a future
// package: it satisfies the same api.Timeline, stores three columns, and needs
// no knowledge of the event taxonomy because pkg/api owns the codec.
//
// It does not own segments or bytes — those belong to internal/store, and
// nothing here has a key or a chunk. It does not own the decision that a
// boundary happened either: internal/output's writer knows a period broke and
// appends the event; this package stores what it is told and never infers a
// span. And it never holds delivery keys, only KIDs and ranges (DRM-13).
//
// Two properties are load-bearing and easy to lose:
//
//   - The log is append-only. A span is closed by appending its close event, not
//     by mutating the row that opened it, which is what makes a follower's
//     adoption of a leader's timeline a replay rather than a merge (HA-4).
//   - Appends are fenced. A session carries a term and every append re-checks
//     it, so a demoted leader cannot interleave events with its successor's
//     (HA-3).
//
// Governed by: ARC-3, ARC-4, MEDIA-4, DRM-13, HA-3, HA-4, AD-1, DEMUX-12;
// ADR-0001, ADR-0004, ADR-0005, ADR-0008.
//
// Vocabulary (CONTEXT.md): "Interval" — never "period" (a period is a DASH
// rendering of a Configuration and belongs to manifest code), never "session",
// never "segment". "Filler span" — never "gap" (it is filled, not a hole) and
// never "slate" (slate is the content, not the span). "Configuration" here is
// the media one (configID, ADR-0004), never the operator's ChannelConfig.
// "Program" is an EPG entry only.
package timeline
