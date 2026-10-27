// Package monitor owns what the node says about itself and, since MON-9, the
// one way an operator may change it: /healthz, /readyz, /metrics,
// /preview.jpg, the /api/* control surface — its read half and its mutating
// half — and the operator page over all of it, plus the Prometheus collectors
// behind them (MON-1, MON-2, MON-3, MON-4, MON-6, MON-9, MON-14). Everything
// it serves is mounted on the control listener and nowhere else (SEC-1).
//
// The page and /api/streams are rendered from one snapshot() call: the body and
// the page are two encodings of one value, so a field on one and not the other
// is a template that fails to execute rather than a surface that has drifted.
// The HTML encoding lives in internal/monitor/ui; the value, and every rule
// about what it says, lives here.
//
// The page edits too, as of #144: two POST routes on its own prefix, each a form
// decode in front of the same transaction the /api routes call (form.go, AD-5).
// They are on the page's prefix and not under /api so the two surfaces are
// legible apart in a log, and they are POSTs because an HTML form has no other
// verb — a method override would have put a dispatch in front of what the route
// walk can see.
//
// It does not own any state it reports, and it owns no state it changes. It
// reads the hub's channel snapshots and never writes them; the configuration it
// does write, it writes as ADR-0011's transaction and nowhere else. The file
// stays the single source of truth — a mutating route stages the operator's
// partial into the document config.OpenDocument resolved, validates the whole
// precedence chain through the same config.Load SIGHUP runs, writes the file,
// and only then swaps the store and converges the channels through the hook the
// composition root wires to the signal path's own converge (transaction.go,
// MON-9, OPS-5). A rejected document reaches neither disk nor memory, which is
// an ordering property rather than rollback machinery. The dry run, POST
// /api/config/validate, is that same config.Load and the same resolution of
// what the document names outside itself (Options.Resolve), with none of the
// rest, so an operator's errors and the log's errors cannot disagree. Both
// answers carry warnings beside errors, in the same shape, for what that
// resolution accepted but has to say: a #SecretRef the document leaves as the
// running generation declares it that cannot be read any more (#648).
//
// Which file that is, this package never decides. The composition root resolves
// it at startup and re-opens it on every reload it accepts, handing back the
// document and the bytes it was opened from through the adopt ControlPlane.Reload
// gives it. The whole reload runs under the transaction's own lock, so a reload
// and a transaction never interleave (#451); an operator who edits the file
// behind the node's back and reloads is adopted rather than refused for the life
// of the process, and a document that can no longer be opened refuses mutations
// with config.OpenDocument's own sentence (ADR-0011, #143).
//
// What it does decide about the state it reports is how old a reading may be
// before the node stops vouching for it. A service name arrives from a
// multiplex that may stop talking at any moment, and a now/next from a schedule
// file its converter may stop rewriting, and a surface that served the last one
// forever would be reporting a fact it had no evidence for; both staleness
// bounds are stated in streams.go, computed against the snapshot's own instant,
// and are this package's alone (MON-5, DEMUX-6). Now/next itself is the
// channel's planned schedule's (internal/schedule), never its inputs' EIT. The
// names themselves are bounded and stripped of control characters on their way
// into the published state, and never become a metric label (MON-12).
//
// It also does not own request time — it is only where request time is read.
// ?nowMS is parsed in exactly one function here, into api.ManifestInput.NowMS,
// and nothing below a handler learns request time exists (OUT-6, NFR-5). M0
// mounts no manifest route, so the reader has tests for callers and a structural
// test that no second one appears; the pipeline's own clock stays
// constructor-injected, which is what keeps a request from moving a channel's
// grid.
//
// Governed by: MON-1, MON-2, MON-3, MON-4, MON-5, MON-6, MON-7, MON-9, MON-10,
// MON-12, MON-14, SEC-1, NFR-13, OPS-5;
// ADR-0011, ADR-0013.
//
// Vocabulary (CONTEXT.md): what /api/streams reports per channel is a
// "ChannelConfig"-driven channel — never a "session" and never a media
// "Configuration"; "lifecycle" is supervision's axis and "health" is content's,
// and a metric or field name must not blur them.
package monitor
