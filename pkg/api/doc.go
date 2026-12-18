// Package api is open-origin's contract set: the types that cross component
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
// github.com/Eyevinn/open-origin/pkg/api` pulls no transitive dependency.
//
// # Every exported type declares its stability
//
// NFR-11's interface-freeze discipline is a doc-comment convention that
// freeze_test.go enforces at build time, so no interface is frozen implicitly
// and none is frozen by accident.
//
// It declares one of two values. A frozen type carries:
//
//	Stability: frozen
//
//	Designed against: OUT-4 (chunk-append + segment-complete), OUT-3 (LL
//	chunked transfer), ...
//
// The "Designed against:" paragraph must name at least one requirement ID —
// ADR references alone do not satisfy it, because the point is to record which
// downstream *load* the shape was tested against, not which decision produced
// it.
//
// What "frozen" protects is the shape, not the spelling. NFR-11's fear is a
// happy-path interface calcified in M0 that M5 through M7 are then forced to
// break, so the discipline it asks for is designing against the full
// downstream load — not never touching a declaration again. The milestone
// failure it names is a frozen type that stops covering the load its trace
// cites: a field that no longer expresses what a downstream milestone needs, a
// shape a later consumer has to work around. That is a failure whatever it
// does to the identifier, and a rename is not one whatever it does to git.
//
// The marker does not hold the shape by itself, so the shape is pinned too:
// every frozen type's name, its fields with their types, its interface methods
// and the methods declared on it are compared with
// testdata/TestTheFrozenSignaturesArePinned/signatures.golden, and a deliberate
// change regenerates that file in the same commit (`make golden PKG=./pkg/api
// RUN=TestTheFrozenSignaturesArePinned`). That pin is also the gate a rename
// meets: renaming a frozen type fails TestTheFrozenSignaturesArePinned, and the
// golden is regenerated deliberately with it. interface-freeze.md is not that
// gate, because it is regenerated from these very comments and a renamed type
// moves both sides of that comparison together.
//
// While this repository is private and nothing outside it compiles against
// pkg/api, a rename costs a compile error the build reports in the run that
// introduced it, that regenerated golden, and a reviewer's attention, and
// nothing else. That changes the day pkg/api has a consumer outside this
// repository — which is what the stdlib-only promise above exists to invite.
// From then on a rename breaks a build this repository cannot see or fix, and
// the freeze becomes a compatibility promise rather than a design discipline.
//
// A provisional type carries:
//
//	Stability: provisional
//
//	Designed against: ARC-1 (tiered store), ...
//
// under the same "Designed against:" rule as a frozen one. It is the posture
// NFR-11 allows for a type a later milestone may still reshape, and it sits
// outside the pin by construction: signatures.golden holds frozen types only,
// so a provisional type changes, or is renamed, without regenerating it, and
// interface-freeze.md lists it in a section of its own, outside the frozen
// total. Freezing it changes the marker and regenerates the pin in the same
// commit. freeze_test.go refuses any value but these two.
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
