// Package monitor owns what the node says about itself: /healthz, /readyz,
// /metrics, /preview.jpg, the read-only /api/* control surface, and the
// operator page over all of it, plus the Prometheus collectors behind them
// (MON-1, MON-2, MON-3, MON-4, MON-6, MON-14). Everything it serves is mounted
// on the control listener and nowhere else (SEC-1).
//
// The page and /api/streams are rendered from one snapshot() call: the body and
// the page are two encodings of one value, so a field on one and not the other
// is a template that fails to execute rather than a surface that has drifted.
// The HTML encoding lives in internal/monitor/ui; the value, and every rule
// about what it says, lives here.
//
// It does not own any state it reports. It reads the configuration store and
// the hub's channel snapshots, and it never mutates either: the control API has
// no mutating endpoint at M0, because SIGHUP applies and the file stays the
// single source of truth (ADR-0011). The one write-shaped route, POST
// /api/config/validate, is a dry run through the same config.Load the signal
// uses, so an operator's errors and the log's errors cannot disagree.
//
// What it does decide about the state it reports is how old a reading may be
// before the node stops vouching for it. A service name and a now/next readout
// arrive from a multiplex that may stop talking at any moment, and a surface
// that served the last one forever would be reporting a fact it had no evidence
// for; the staleness bound and the finished-programme rollover are stated in
// streams.go, computed against the snapshot's own instant, and are this
// package's alone (MON-5, DEMUX-6). The names themselves are bounded and
// stripped of control characters on their way into the published state, and
// never become a metric label (MON-12).
//
// It also does not own request time — it is only where request time is read.
// ?nowMS is parsed in exactly one function here, into api.ManifestInput.NowMS,
// and nothing below a handler learns request time exists (OUT-6, NFR-5). M0
// mounts no manifest route, so the reader has tests for callers and a structural
// test that no second one appears; the pipeline's own clock stays
// constructor-injected, which is what keeps a request from moving a channel's
// grid.
//
// Governed by: MON-1, MON-2, MON-3, MON-4, MON-5, MON-6, MON-7, MON-12, MON-14,
// SEC-1, NFR-13, OPS-5;
// ADR-0011, ADR-0013.
//
// Vocabulary (CONTEXT.md): what /api/streams reports per channel is a
// "ChannelConfig"-driven channel — never a "session" and never a media
// "Configuration"; "lifecycle" is supervision's axis and "health" is content's,
// and a metric or field name must not blur them.
package monitor
