// Package output owns the delivery edge: the node's bound listeners, their
// timeouts, their TLS termination and graceful drain, and the OutputWriter
// implementations that decide protocol shape. It is where chunked transfer, LL
// availability, abuse protection and the handshake live (OUT-3, OUT-4, MON-8,
// NFR-13, SEC-1).
//
// The listeners are the public delivery and control pair plus the contribution
// doors a document declares (m3-contribution AD-4), and the doors are here for
// the same reason the pair is: the socket, its termination and its place in the
// drain are this package's. What answers on a contribution door is not — the
// protocol behind listeners.rtmp and listeners.cmafIngest is internal/ingest's,
// this package takes one handler or one accept loop, and the composition root
// connects the two. A door for a transport nothing has registered for is bound
// and serves nothing, which is a state only this package can produce.
//
// The handshake is this package's because the socket is. MON-8's three modes are
// a per-listener choice an operator writes in the configuration and bind
// honours, and they are one code path: no tls block is plaintext behind a CDN
// or a load balancer that terminates, a static block loads a certificate once
// at bind, and an acme block obtains and renews one through certmagic — after
// which all three wrap the same net.Listen in the same tls.NewListener. No other
// package terminates: certmagic is imported here and nowhere else in the tree,
// and crypto/tls here and in one live lane's test client. That is what makes
// "where does this node terminate TLS" a question with one answer, and what
// keeps an ACME library out of the configuration plane and out of pkg/api
// (NFR-10).
//
// It is also where a renderer registers itself. api.RenderManifest is a
// dispatcher in a package that may not import internal/dash or internal/hls, so
// a renderer package names it from an init instead, and this package holds the
// routes that dispatch through it. Which renderers a build answers for is
// therefore a property of the composition root's imports rather than of this
// package, and cmd/open-origin goldens the list for that reason.
//
// It does not own where bytes live. The writer decides when a segment begins and
// what a boundary means; internal/store decides keys, tiers, and eviction. The
// one position it materialises rather than fetches is a past filler span, which
// nothing stored (ARC-2) and which filler.go regenerates from the log the same
// way a manifest is rendered from it. The one position it serves other than as
// stored or regenerated is a programme path's last, cut at the programme's end
// (ADR-0016, origin.go's stream); a stored one stays
// whole in the store.
//
// The writer is also the Programme producer (DEMUX-12, #1293). It records the
// Programme its channel's schedule has on air in the channel's timeline log, as
// a row stamped at the Programme's From and appended through its generation's
// fenced appender, when it opens and after each segment it completes, once per
// ProgrammeID (RecordProgramme). It is here because the writer holds the fenced
// appender and the segment completions. The schedule is not: it is
// internal/schedule's, read through WriterOptions.Schedule and never as a file,
// and the rows a log already holds are read back by internal/channel and handed
// in as WriterOptions.Programmes.
//
// Nor does it own the control surface: /healthz, /readyz, /metrics and /api/*
// belong to internal/monitor, and this package's contribution to SEC-1 is
// structural — it hands each server its own handler, so a control route cannot
// reach the public port by being registered in the wrong place.
//
// Nor does it own view time. A manifest is rendered at an instant the caller
// states — api.ManifestInput.NowMS — and a renderer here reads no clock, which
// is what makes the live tail and a catch-up window over the same Interval
// byte-identical by construction (ARC-3, OUT-6, NFR-5).
//
// Governed by: OUT-1..9, SEC-1, MON-2, MON-8, NFR-13, ARC-4; ADR-0004, ADR-0009.
//
// Vocabulary (CONTEXT.md): a DASH "period" is a *rendering* of a media
// Configuration and belongs only to manifest code — the underlying span is an
// "Interval", never a "period", "session", or "segment". "Filler span" — never
// "gap" (it is filled, not a hole) and never "slate" (slate is the content).
// The two of the pair are "public delivery" and "control"; neither is "the
// server". An ingest listener is a "contribution door", never an "ingest
// endpoint" (an endpoint is a URL) and never "the ingest listener" when a node
// may bind more than one.
package output
