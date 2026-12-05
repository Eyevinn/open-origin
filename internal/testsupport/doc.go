// Package testsupport holds test-only helpers that more than one internal
// package needs, and that could not live in either of them: internal/hub
// imports internal/ingest, so a shared helper declared in either package's test
// files would make the other's import of it a cycle in the test binary the
// moment it tried to reuse it. This package sits above both, and imports
// nothing from this module, so nothing it holds can ever close that cycle from
// underneath.
//
// It owns six things, and the second arrived because the first's reason is
// general. Wiring (#205) is the completeness guard over a package's own
// composition root — every field of every option struct it assembles — written
// for cmd/open-origin by #188 and moved here when internal/channel needed the
// same walk over the wires it builds one level below. It reads source text
// through go/ast and nothing else, so pointing it at a third package is four
// lines and cannot close an import cycle in that package's test binary either.
// Its own header is where its limits are argued.
//
// The other is reusable test synchronization and diagnostics for goroutine
// lifecycle — the settle-then-compare check that internal/hub,
// internal/ingest and internal/channel each bracket a scenario test with: take
// a goroutine-count baseline, run the scenario, and fail with a full stack
// dump if the count has not come back down. It does not own production
// lifecycle: nothing here decides when a stage or a branch should exit, or
// what "settled" means for the running service. The SettleWindow a caller
// configures is a bound on how long one test is willing to wait, never an
// operational SLA, and go.uber.org/goleak is deliberately not used here for
// the same reason internal/hub's original copy of this helper gave: a
// test-path dependency for what a hundred lines of stdlib already does, with
// less control over what the failure says.
//
// The third is the grid retro's d-change invariants (dchange.go, #760): one
// Checker that internal/channel's unit matrix and internal/live's reload lane
// both hold a channel's documents to, so the two cannot disagree about what a
// violation is. It reads documents through dash-mpd and imports nothing from
// this module either; its callers translate their own rows into its types. It
// counts what it read of a retired Configuration's tail (#721), so a caller can
// fail a run that never reached the case rather than pass one that checked less
// (#816).
//
// The fourth is the wait for a schedule poll loop's first read (firstread.go,
// #1434), which internal/channel, internal/monitor and internal/output each held
// a copy of. It names the schedule by its Observed method, so it too imports
// nothing from this module.
//
// The fifth is WaitCap (waitcap.go, #1433): how long a unit test's real-time wait
// for an observed fact may block, taken from the run's own -timeout deadline so
// that a slow machine makes a wait slow rather than red. The firstread wait and
// the wait helpers in internal/channel, internal/ingest, internal/monitor,
// internal/output and cmd/open-origin take their cap from it.
//
// The sixth is ShortTempDir (tempdir.go, #2386): a directory under /tmp short
// enough for a Unix socket's address, which cmd/open-origin, internal/ingest,
// internal/store and internal/live each held a copy of.
//
// Governed by: OPS-3, NFR-13, NFR-7; the M1 test-improvements proposal
// (28-proposal-test-improvements.md, Phase 9.1). OPS-3 is the soak gate this
// helper is the cheap, every-test-run stand-in for: a leak that only shows up
// after a multi-day soak is a leak nobody finds early, so every scenario test
// that starts a stage checks the same property OPS-3 checks at scale. NFR-13
// is why the check has to be careful rather than merely fast: a stage's
// graceful-drain path is exactly the moment a goroutine is still legitimately
// unwinding after its channel closed, and mistaking that for a leak would
// make this helper fail the drain behavior NFR-13 requires. NFR-7 is Wiring's:
// `make check` is the only build path and holds no knowledge a developer does
// not have, so a dependency the running node needs has to be something that
// gate can see — and before #188 and #205 it could not see any of them.
//
// Vocabulary (CONTEXT.md): this package names no domain noun of its own —
// "baseline", "settle" and "stable" describe how the checker samples
// runtime.NumGoroutine, and "wiring", "literal" and "field" describe Go source
// rather than a media concept, so no CONTEXT.md *avoid* list constrains any of
// them. Where a caller's own LeakMessage names a package's vocabulary (a
// "branch", a "stage"), that is the caller's word choice to keep consistent
// with its own charter, not this package's.
package testsupport
