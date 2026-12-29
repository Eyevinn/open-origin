// Package monitor owns what the node says about itself and, since MON-9, the
// one way an operator may change it: /healthz, /readyz, /metrics,
// /preview.jpg, the /api/* control surface — its read half and its mutating
// half — and the operator page over all of it, plus the Prometheus collectors
// behind them (MON-1, MON-2, MON-3, MON-4, MON-6, MON-9, MON-14, MON-16).
// Everything it serves is mounted on the control listener and nowhere else
// (SEC-1).
//
// The page is the operator console (internal/monitor/ui), a client of these
// routes rendered in the browser: it reads /api/streams, a channel's events,
// schedule and catch-up routes, the channel and node series routes, and
// GET /api/config with the evaluated read of a member, and, through /origin/*,
// the delivery origin's programmes route and the player's documents. It edits
// through the /api transactions with If-Match, and has no route of its own that
// changes anything (dev-1512); the value it shows, and every rule about what it
// says, lives here.
//
// Two things reach past the node's own state, and each is a seam. The series
// routes (series.go, prometheus.go) are this package's one outbound call: a
// query_range to the Prometheus server prometheus.url names, with fixed PromQL
// templates the browser picks by name and never writes. The node keeps no
// history of its own, and a Prometheus that is unreachable, slow or too young
// is a 200 whose body says why, never a 5xx, so an open console cannot raise
// A21 (MON-16). /origin/* (origin.go) mounts the delivery origin's own handler
// on the control listener, behind the same guard, for the console's player;
// its requests count in the delivery metrics like any viewer's and, being
// control requests too, in open_origin_control_requests_total.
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
// /api/config/validate, is that same load, the first reads of hls-pull channels
// applied and nothing of them kept (Options.DryRunLoad, dev-1635), and the same
// resolution of what the document names outside itself (Options.Resolve), with
// none of the rest, so an operator's errors and the log's errors cannot
// disagree. Both answers carry warnings beside errors, in the same shape, for
// what that resolution accepted but has to say: a #SecretRef the document
// leaves as the running generation declares it that cannot be read any more
// (dev-648). The dry run adds one for a channel whose segmentDuration its first
// read has not resolved yet, naming the rules only that read checks.
//
// Which file that is, this package never decides. The composition root resolves
// it at startup and re-opens it on every reload it accepts, handing back the
// document and the bytes it was opened from through the adopt ControlPlane.Reload
// gives it. The whole reload runs under the transaction's own lock, so a reload
// and a transaction never interleave (dev-451); an operator who edits the file
// behind the node's back and reloads is adopted rather than refused for the life
// of the process, and a document that can no longer be opened refuses mutations
// with config.OpenDocument's own sentence (ADR-0011, dev-143).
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
// ?nowMS is parsed in exactly one function here, ViewTime, and nothing below a
// handler learns request time exists (OUT-6, NFR-5). Its readers are the
// delivery origin's routes (internal/output, into api.ManifestInput.NowMS) and
// the console's catch-up route here, which the console pins to the node's own
// instant so the programmes it joins it with are read at the same moment. A
// structural test that no second parser appears holds the narrowness; the
// pipeline's own clock stays constructor-injected, which is what keeps a
// request from moving a channel's grid.
//
// Governed by: MON-1, MON-2, MON-3, MON-4, MON-5, MON-6, MON-7, MON-9, MON-10,
// MON-12, MON-14, MON-16, SEC-1, NFR-13, OPS-5;
// ADR-0011, ADR-0013.
//
// Vocabulary (CONTEXT.md): what /api/streams reports per channel is a
// "ChannelConfig"-driven channel — never a "session" and never a media
// "Configuration"; "lifecycle" is supervision's axis and "health" is content's,
// and a metric or field name must not blur them.
package monitor
