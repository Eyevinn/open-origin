# fluxpackr — Developer Guide

*Written against branch `m1-pipe` (Milestone 1), 2026-08-26. For contributors. Companion to the
user guide, which covers running and operating the binary.*

This guide is an on-ramp, not a rulebook. The canonical rules live in the repository —
`docs/testing.md` (test conventions), `docs/verification-runbook.md` (lanes and the findings
ledger), `docs/m1-conformance-record.md` (evidence and tool coordinates), `REQUIREMENTS.md` and
`docs/adr/` (design authority) — and this repo treats duplicated truth as a defect, so where those
documents state something in full, this guide points and moves on. What it adds is the material no
document currently owns: a code-level walk of the pipeline and a "you will trip on this" digest of
the conventions.

---

## 1. The mental model: a byte's life through the packages

One binary, one composition root. `cmd/fluxpackr/serve.go` loads the config, builds the monitor
surfaces, constructs the hub with the channel stage factory, and binds the two listeners. Everything
else hangs off that wiring.

```mermaid
flowchart LR
  ING[ingest] --> DMX[demux] --> CH[channel] --> PKG[packager]
  CH --> ST[store]
  CH --> TL[timeline]
  TL --> DASH[dash]
  TL --> HLS[hls]
  ST --> OUT[output]
  DASH --> OUT
  HLS --> OUT
  HUB[hub] -.supervises.-> CH
  MON[monitor] -.reads snapshots.-> HUB
```

Follow one video frame:

1. **`internal/ingest`** owns the wire. `udp.go` and `rtp.go` implement `api.IngestSource`;
   `composite.go` merges N inputs (a ladder's legs) into one stream; `reorder.go` is the jitter
   window. Every byte is treated as hostile — bounds-checked, rate-limited, fuzzed.
2. **`internal/demux`** owns what the bytes mean: PAT/PMT (`psi/`), PES reassembly (`pes/`),
   access-unit and parameter-set parsing (`es/`). It also *detects* discontinuities — detection
   lives here, the *response* lives downstream.
3. **`internal/timing`** owns the grid: the PTS→grid timing anchor, the re-anchor rule when an
   encoder restarts, and the arithmetic that turns a timestamp into a segment number. Production
   time enters the system here only, as a constructor-injected `timing.Clock`.
4. **`internal/channel`** is the trunk — the one package that composes everything per media
   Configuration. `stages.go` translates a `config.ChannelConfig` into concrete stages; `sink.go`
   places grid-mapped units, enforces the GOP-on-boundary contract, and emits boundary events;
   `generation.go` owns the Configuration lifecycle (open, flush-short, close). ConfigID, store
   session, timeline appender, and packager state are created together and torn down together —
   never held across two Configurations.
5. **`internal/packager`** produces Conditioned CMAF. This is the only place `mp4ff` lives, pinned
   and wrapped: a parsed mp4ff type never crosses the package boundary. `fragment.go`'s
   `cutsCleanlyBefore` is where the hardest M1 bug was fixed (chunks must be presentation
   intervals, never cut inside a reorder group).
6. **`internal/store`** owns where bytes live: grid-derived keys
   (`channel/{configID}/{track}/$Number$`), the RAM ring (`memory.go`), the disk spill tier
   (`spill.go`), idempotent writes, partial-readable segments for the live edge.
7. **`internal/timeline`** is the append-only event log (Configurations, Intervals, state changes)
   that manifests are regenerated from — events, never per-segment rows. `bitrate.go` measures
   what manifests must declare.
8. **`internal/dash` and `internal/hls`** render manifests as pure functions of
   `(timeline, grid, ?nowMS)`. They register themselves via `api.RegisterRenderer` from an `init`
   (`dash/number.go`, `dash/timeline.go`, `hls/multivariant.go`), and `serve.go` blank-imports
   them. This seam exists because `internal/output` may not import a renderer.
9. **`internal/output`** owns the delivery edge: the two listeners, the seven public routes
   (documented at the top of `origin.go`), timeouts, drain, and the dispatch through
   `api.RenderManifest`.
10. **`internal/hub`** supervises: a pipeline is just `Source → []Transform → Sink` function types
    (`pipeline.go`), and `supervise.go` calls `BuildPipeline` without knowing what a demuxer is.
    Admission, restart policy, and per-channel reconcile on SIGHUP live here.
11. **`internal/monitor`** reads snapshots and publishes `/metrics` and the read-only `/api/*`
    surface. Stages depend on a small `monitor.Reporter` interface, never on Prometheus; series
    are computed at scrape time from snapshots so they cannot go stale.

`internal/config` (the only package importing CUE) and `internal/media` (shared internal model)
sit beside the pipeline. `internal/ads`, `internal/crypto`, `internal/ha`, `internal/moq`,
`internal/subs`, `internal/transcode` are charter-only — a `doc.go` and nothing else, reserved for
later milestones.

**Charters are load-bearing.** Every package under `internal/` carries a `doc.go` stating what it
*owns*, what it *does not own*, `Governed by:` (which must cite at least one requirement ID, not
just ADRs), and `Vocabulary (CONTEXT.md):`. `internal/charter_test.go` fails `make check` for a
package missing any of the four. When you wonder "where does this code go?", read the charters of
the two candidate packages — the *does not own* lists usually settle it.

## 2. Where the rules come from

Three layers of authority, most-binding first:

- **`REQUIREMENTS.md`** — ~200 numbered requirements (`TIME-1`, `ING-12`, `NFR-10`…). Code and
  charters cite these IDs; several gates parse them, and the ID vocabulary itself is consistency-
  checked (`internal/requirementids_test.go` keeps three separate "looks like an ID but isn't"
  lists in agreement by AST).
- **`docs/adr/`** — 14 accepted decisions. An ADR records *why*; a requirement records *what*.
  Write a new ADR when a change alters an architectural commitment or the shape of a frozen type —
  not for implementation choices inside one package.
- **`CONTEXT.md`** — the ubiquitous language, with explicit *avoid* lists. Identifier names are
  expected to follow it ("Interval" not "period", "filler span" not "gap"). Read it once before
  your first PR; reviewers will hold names to it.

## 3. The contract layer: `pkg/api`

The sharpest edge for a newcomer. `pkg/api` is the only surface an external adapter compiles
against, and it is governed by three enforced rules:

- **Stdlib-only imports**, checked twice: a unit test on direct imports and `make api-deps` on the
  transitive graph. Media crosses this boundary as `[]byte` plus a discriminator — never a
  third-party struct — so an upstream `mp4ff` bump can never break the public surface.
- **Every exported type declares its stability** in its doc comment. Frozen types carry
  `Stability: frozen` plus `Designed against:` naming at least one requirement ID; provisional
  types carry `Stability: provisional` plus `Refactor budget:` naming the milestone that will
  settle them. `pkg/api/freeze_test.go` rejects a type that doesn't declare, and
  `docs/interface-freeze.md` is *generated* from these comments (`make generate`;
  `make api-freeze` fails when stale).
- **Frozen means frozen for breaking changes only.** Adding a field to a frozen struct is allowed
  (M1 added five); renaming or retyping is a milestone failure, countable from git history. New
  *types* have a per-milestone budget — M1's budget was one, and it used exactly one
  (`SegmentsMissing`). If your change wants a new frozen type, that is a milestone-plan
  conversation first, not a PR.

Practical consequence: if your diff touches `pkg/api`, run `make generate` before `make check`,
and expect the review to ask which requirement the shape was designed against.

## 4. The gates, and what to run when

`make check` is the only build path — CI runs it and holds no knowledge you don't have locally. It
is hermetic: build, `go test ./...`, `go vet` + pinned `golangci-lint`, the two `pkg/api` gates,
the test-inventory staleness gate, and the Python verdict-parser tests. Everything else is an
explicit lane. The decision table:

| You touched… | Run before pushing | What catches you if you don't |
|---|---|---|
| anything at all | `make check` | CI, identically |
| `pkg/api` | `make generate` then `make check` | `api-freeze` (stale table), `api-deps` (imports) |
| a golden's expected bytes | `make golden PKG=./internal/<pkg> RUN=<Test>`, review the diff | the golden diff in `make check` |
| box/fragment layout in `packager` | `make oracle-check` (needs Docker) | oracle drift vs GPAC — nightly, or a reviewer |
| the committed captures' derivation (`internal/channel/gen.go`) | `make fixtures` + `make fixtures-check` (needs ffmpeg) | `fixtures-check`, manual cadence |
| concurrency, goroutine lifecycles | `make race` | the nightly `race` job |
| added/renamed/deleted any test file or func | `make test-inventory` (or `make generate`) | `test-inventory-check` in `make check` |
| added a `Fuzz*` target | add a line to `internal/fuzz-targets.txt` | `internal/fuzztargets_test.go`, by name |
| timing, channel, store, or anything playback-visible | the relevant live lane: `make live RUN=<Test>`, `make live-player` | nothing hermetic — this is the class of defect the unit suite provably missed 27 times in M1 |
| HLS manifest shape | `make conformance` against a running ladder (macOS) | a MUST-fix finding, later and publicly |

Two traps worth stating twice: `make golden` **fails by design** (the run that rewrote
expectations proves nothing — review the diff, then run `make test`), and **never run two live
lanes in one worktree** — each lane's `build` prerequisite rebuilds `./fluxpackr` underneath the
other's running node.

## 5. Testing conventions — the subset you'd violate unknowingly

`docs/testing.md` is the full convention; these are the rules new contributors actually trip on.
All of them are machine-enforced, so the cost of not knowing is a red build, not a style comment.

- **Test names are sentences about behavior.** `TestAResolutionChangeKeepsBothProtocolsContinuous`,
  not `TestReconfigure`. The failing name in CI output must itself say what broke. (Norm going
  forward; don't rename passing tests solely for style.)
- **Every test file is mirror, concern, or helper-only**, classified mechanically by whether a
  matching production file exists. Concern and helper-only files always need a header comment;
  mirror files need one at ≥500 lines. A file sharing its basename with a `_test.go` in another
  package must name every sibling in its header (`reanchor_test.go` exists in `internal/channel`
  and `internal/timing`, and each header names the other). The scanner
  (`internal/testinventory`) prints the exact missing text.
- **Golden files go through `internal/testgolden`** — `testgolden.Assert(t, name, got)` against
  `testdata/<TestName>/<name>.golden`. Never a private `os.ReadFile`/`bytes.Equal` pair. The one
  sanctioned bypass (`internal/demux/capture_test.go`) is documented as *not a precedent*.
- **Manifest tests pin view time.** Renderers are pure functions; a golden that depends on an
  instant passes `?nowMS` explicitly (the frozen instants are recorded in
  `docs/m1-conformance-record.md`). Production code never reads a clock outside `timing.Clock`,
  and `api.ManifestInput` has no clock field — there is deliberately no way for a request to move
  a grid.
- **No blind sleeps in live scenarios.** `Harness.WaitFor` polls a product fact (a metric, a
  parsed playlist, a state) on a 100 ms cadence; a fixed sleep as evidence will be rejected in
  review because it converts "is the fact true" into "was the machine fast enough".
- **Fixtures carry claims.** Before committing a new fixture, answer `docs/testing.md`'s five
  adversity questions — the M1 lesson is that a fixture monoculture kept the suite green through
  27 real defects. An adversarial property a fixture proves gets a line in
  `internal/fixture-claims.txt` (`<id> <tier> <package> <test> <motivating-sha>`) and a
  `// Fixture claim: <id>.` marker on the proving test; `internal/fixtureclaims_test.go` checks
  both directions.

## 6. Debugging playbook

- **Is the channel alive?** `curl -s localhost:8080/api/streams | jq`, then
  `fluxpackr_segment_freshness_seconds` and `fluxpackr_channel_state` on `/metrics`. Freshness
  climbing while requests look green is the exact failure the metric exists for.
- **Encoder-side suspicion:** `fluxpackr_reanchors_total` (restarts), `fluxpackr_pts_implausible_total`
  (broken timestamps), `fluxpackr_track_missing` (a ladder leg gone).
- **A live test failed:** its evidence is already persisted under
  `/tmp/fluxpackr-live/<TestName>-<timestamp>/` — node log, feed log, probes — written *before*
  cleanup. Read that before re-running.
- **A known finding needs reproducing:** the `*-diagnose` targets (`live-diagnose`,
  `player-diagnose`, `live-player-diagnose`) run with the *expected* verdict as the success
  condition, so a known-failing scenario that silently starts passing fails loudly.
- **Byte-level doubt:** `hack/inspect/mp4.sh` dumps box trees; `docs/ffmpeg-references.md` has the
  exact probe commands and every feed recipe. For "is it us or GPAC", `make oracle` regenerates
  the independent reading.
- **Hostile-input behavior:** `hack/tsfeed/tsfeed.py` replays a capture with a seeded corruption
  plan; the channel must degrade, never restart.
- **A goroutine leak:** wrap the scenario with `internal/testsupport`'s checker — it carries
  per-package settle rules and a diagnosis sentence; don't hand-roll a count comparison.
- **Startup fails within ~10 s:** almost always the feed-first rule — the channel's start deadline
  fired before media arrived. Start the feed, confirm frames, then the node.
