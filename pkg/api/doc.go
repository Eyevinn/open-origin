// Package api is fluxpackr's contract set: the types that cross component
// boundaries, and the only surface an external adapter — an archive backend, a
// view service, a transcode worker — compiles against.
//
// # The package imports the standard library and nothing else
//
// This is a hard rule, enforced by a test in this package and by a `go list
// -deps` check in `make check`. It makes NFR-10's "volatile APIs get wrapped
// behind internal adapters" structural rather than aspirational: the adapter
// boundary *is* the package boundary.
//
// The reason is upstream release cadence rather than our own design churn.
// mp4ff moved v0.52.0 to v0.55.0 in three months and shipped a hard rename
// (sei.CEA608* to sei.CTA608*, old names removed) plus a changed
// EncryptFragment signature. If those types appeared in a frozen signature here,
// an upstream bump would be a breaking change to our public surface. So media
// bytes cross this boundary as []byte plus an explicit discriminator, never as a
// parsed third-party struct, and where a contract needs codec identity it names
// it in our own vocabulary (see CodecID).
//
// The corollary an adapter author cares about: `go get
// github.com/Eyevinn/fluxpackr/pkg/api` pulls no transitive dependency.
//
// # Every exported type declares its stability
//
// NFR-11's interface-freeze discipline is a doc-comment convention that
// freeze_test.go enforces at build time, so no interface is frozen implicitly
// and none is frozen by accident.
//
// A frozen type carries:
//
//	Stability: frozen
//
//	Designed against: OUT-4 (chunk-append + segment-complete), OUT-3 (LL
//	chunked transfer), ...
//
// The "Designed against:" paragraph must name at least one requirement ID —
// ADR references alone do not satisfy it, because the point is to record which
// downstream *load* the shape was tested against, not which decision produced
// it. A breaking change to a frozen type is a milestone failure, countable
// straight from the git history of this package.
//
// A provisional type carries:
//
//	Stability: provisional
//
//	Refactor budget: TRANS milestone — the byte/raw-frame boundary for
//	subprocess backends is unresolved until a real backend exists (TRANS-1).
//
// Provisional means visible, compilable, and honestly marked: downstream code
// may reference it, and changing it later is planned work rather than a broken
// promise. The "Refactor budget:" paragraph must name the milestone that will
// settle it.
//
// Governed by: NFR-11, NFR-10, MEDIA-1, ING-8, OUT-4, ARC-1, ARC-3; ADR-0001,
// ADR-0004.
//
// Vocabulary (CONTEXT.md): "Configuration" here is the *media* Configuration of
// ADR-0004 — the packaging identity carried by ConfigID — never the operator's
// document, which is a "ChannelConfig" and lives in internal/config. "Interval"
// is never "period" (a period is a DASH rendering of a Configuration), never
// "session", never "segment". "Wall-clock grid" is never "segment index" or
// "sequence number" when the grid position is meant. CTA-608/708 is the spelling
// throughout, except the normative cea- manifest scheme tokens, which must not
// be modernized (DEMUX-9, SUB-9).
package api

// The published half of the freeze convention: gen.go renders
// docs/internal/interface-freeze.md from the doc comments above every exported type, and
// `make check` fails when the committed page no longer matches them. The
// generator is behind a build tag so that nothing it needs can become an import
// of this package.
//
//go:generate go run gen.go
