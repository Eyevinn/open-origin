// Package timeline owns the Configuration / Interval / filler-span event log:
// the append-only history a manifest is regenerated from, the query a catch-up
// view reads, and the watch a follower or an external view service follows
// (ARC-3, ARC-4, MEDIA-4).
//
// This package implements the in-process sink; with segdir, Open backs it with
// an SQLite file a restart reads back (database.go, HA-1). The Postgres backend
// ADR-0001 budgets as a real second implementation is a future owner of this
// package, not a future package: it satisfies the same api.Timeline and stores
// three columns, and needs no knowledge of the event taxonomy because pkg/api
// owns the codec, with one exception: the Interval-row floor below.
//
// It does not own segments or bytes — those belong to internal/store, and
// nothing here has a key or a chunk. It does not own the decision that a
// boundary happened either: internal/output's writer knows a period broke and
// appends the event; this package stores what it is told, bar the one stamp the
// floor below raises, and never infers a span. The one exception is a takeover:
// a taker's Release (takeover.go) withdraws held rows for positions it serves as
// the running node cut them, and groups held segments.missing rows into spans to
// judge each span whole (dev-2489, dev-2505). And it never holds delivery keys, only KIDs and ranges (DRM-13).
//
// Three properties are load-bearing and easy to lose:
//
//   - The log is append-only. A span is closed by appending its close event, not
//     by mutating the row that opened it, which is what makes a follower's
//     adoption of a leader's timeline a replay rather than a merge (HA-4).
//   - Appends are fenced. A session carries a term and every append re-checks
//     it, so a demoted leader cannot interleave events with its successor's
//     (HA-3).
//   - An Interval row's stamp is floored (dev-1093). An IntervalOpened or
//     IntervalClosed appended after its Configuration's ConfigurationOpened is
//     stamped no earlier than the latest one for its {channel, configID}, so no
//     appender can write one, after its Configuration, that sorts ahead of it and
//     fails api.TimingLockAt. The stamp only orders the log; the Anchor is
//     untouched, and every other row keeps its stamp, which is its content. A row
//     whose Configuration is unseen passes through. A backend must read the latest
//     ConfigurationOpened in the same transaction as the append, not from a
//     process-local cache.
//
// The packaged-through watermark and the resolved-through checkpoint beside it
// (both packaged.go; the second only on an hls-program-date-time channel, dev-1343)
// are the two things here that are not rows, and they are stated plainly rather
// than left to be discovered: each is a checkpoint beside the log, updated in
// place, because it moves once per segment and ADR-0004 fixes the log at a few
// rows per channel per day. Neither weakens either property above — the log is
// still append-only and still fenced, and both checkpoints are fenced by the
// same term and never regress — but a reader who takes
// "append-only" to describe this whole package will be surprised by it, which is
// the kind of surprise a charter exists to prevent.
//
// Governed by: ARC-3, ARC-4, MEDIA-4, DRM-13, HA-1, HA-3, HA-4, AD-1, DEMUX-12;
// ADR-0001, ADR-0004, ADR-0005, ADR-0008.
//
// Vocabulary (CONTEXT.md): "Interval" — never "period" (a period is a DASH
// rendering of a Configuration and belongs to manifest code), never "session",
// never "segment". "Filler span" — never "gap" (it is filled, not a hole) and
// never "slate" (slate is the content, not the span). "Configuration" here is
// the media one (configID, ADR-0004), never the operator's ChannelConfig.
// "Programme" is the EPG schedule entry, and it is the only sense this package
// has; "program" — MPEG's multiplexed elementary-stream set — is the demux's word
// and keeps the American spelling there.
package timeline
