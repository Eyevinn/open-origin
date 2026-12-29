// Package ui holds the operator console (App, under app/): plain ES modules and
// one stylesheet, embedded in the binary with no build step, that render the
// control listener's own JSON routes in the browser. It is MON-3's page since
// dev-1512 removed the server-rendered one. Its logic is tested under Node by
// `make console-check`.
//
// It owns the page and does not own a route, a handler or a transaction. internal/monitor serves
// App's files and every route the console reads; the console edits a channel
// or a template through MON-9's PUT and DELETE routes with If-Match (edit.js),
// and every decision about what a save does belongs to internal/monitor and,
// under it, to MON-9's one transaction. internal/monitor's route walk holds the
// line that the console adds no route of its own that changes anything.
//
// It reads no clock on the server: every relative age the console prints is
// measured from the snapshot's own instant, so two fields of one view cannot
// disagree about when it was read (NFR-5).
//
// Its trends (trends.js) draw what the series routes answer from the Prometheus
// server prometheus.url names (MON-16): the page names a series and holds no
// query.
//
// Governed by: MON-3, MON-5, MON-14, MON-16, SEC-1, NFR-5; ADR-0011.
//
// Vocabulary (CONTEXT.md): "Configuration" here is always the media one and
// reaches this package only as a config hash; the operator-authored document is
// a ChannelConfig, and the one place this package shows one is the editor's
// textarea, which carries the operator's own CUE and never the effective
// rendering. "Filler span" is what a filled segment count is counting — never
// "gap". "Programme" is the channel's planned schedule's now/next as
// /api/streams spells it, never its inputs' EIT.
package ui
