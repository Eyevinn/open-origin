# fluxpackr — Developer Guide

*Written against Milestone 1, 2026-08-31. For contributors changing the code.*

This guide is the contributor's on-ramp: a code-level walk of the pipeline, where the rules come
from, the `pkg/api` contract layer, which gate to run when, the pinned tool versions, the test
conventions, and a debugging playbook. Design authority stays where it lives — `REQUIREMENTS.md`
and `docs/adr/` — and this guide does not restate it.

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
   never held across two Configurations. `loss.go` and `fill.go` are the second producer: the first
   decides which tracks the ingest has stopped feeding, the second puts generated units into the
   same `deliver` call an ingested one takes, so nothing downstream of here learns that filler
   exists. The media itself comes from **`internal/slate`**, which owns the `api.SlateGenerator`
   seam's in-process backends — AVC video and AAC silence, both pure functions of the Configuration
   and the span, which is what lets a filler span be regenerated on read instead of archived.
5. **`internal/packager`** produces Conditioned CMAF and owns `mp4ff`'s mux half, pinned and
   wrapped: a parsed mp4ff type never crosses the package boundary. `fragment.go`'s
   `cutsCleanlyBefore` is where the hardest M1 bug was fixed (chunks must be presentation
   intervals, never cut inside a reorder group).
6. **`internal/paramsets`** owns `mp4ff`'s parse half: what an epoch's records *say* — kind, RFC
   6381 codec string, picture size, sampling rate and channel count — derived from `api.ParamSets`
   at render time rather than stored, for both manifest renderers to read without importing
   `internal/packager`. The two halves share their splitters, not their decoded boxes; neither
   one's mp4ff types reach the other.
7. **`internal/store`** owns where bytes live: grid-derived keys
   (`channel/{configID}/{track}/$Number$`), the RAM ring (`memory.go`), the disk spill tier
   (`spill.go`), idempotent writes, partial-readable segments for the live edge.
8. **`internal/timeline`** is the append-only event log (Configurations, Intervals, state changes)
   that manifests are regenerated from — events, never per-segment rows. `bitrate.go` measures
   what manifests must declare.
9. **`internal/dash` and `internal/hls`** render manifests as pure functions of
   `(timeline, grid, ?nowMS)`. They register themselves via `api.RegisterRenderer` from an `init`
   (`dash/number.go`, `dash/timeline.go`, `hls/multivariant.go`), and `serve.go` blank-imports
   them. This seam exists because `internal/output` may not import a renderer.
10. **`internal/output`** owns the delivery edge: the two listeners, the seven public routes
    (documented at the top of `origin.go`), timeouts, drain, and the dispatch through
    `api.RenderManifest`.
11. **`internal/hub`** supervises: a pipeline is two function types, `Source → Sink`
    (`pipeline.go`), and `supervise.go` calls `BuildPipeline` without knowing what a demuxer is. A
    stage's *type* is its channel-ownership contract — it creates and closes exactly the channel it
    returns, and can close nothing else because it received its input as receive-only — which is
    how NFR-4's single-owner rule becomes a compile-time fact rather than a convention. Admission,
    restart policy, and per-channel reconcile on SIGHUP live here.
12. **`internal/monitor`** reads snapshots and publishes `/metrics` and the read-only `/api/*`
    surface. Stages depend on a small `monitor.Reporter` interface, never on Prometheus; series
    are computed at scrape time from snapshots so they cannot go stale.

`internal/config` (the only package importing CUE) sits beside the pipeline, and
`internal/testgolden` and `internal/testsupport` exist purely to be imported by other packages'
tests. There are no placeholder packages: the eight code-free charters reserved for later milestones
(`internal/ads`, `internal/crypto`, `internal/ha`, `internal/moq`, …) were removed at `7b3f59b`
(pre-squash history, tag `m1-pipeline-history`), and
each returns in the milestone that has a consumer — the same rule `pkg/api` holds itself to.

**Charters are load-bearing.** Every package under `internal/` carries a `doc.go` stating what it
*owns*, what it *does not own*, `Governed by:` (which must cite at least one requirement ID, not
just ADRs), and `Vocabulary (CONTEXT.md):`. `make conventions`, part of `make check`, fails for a
package whose `doc.go` is missing any of the four. When you wonder "where does this code go?",
read the charters of the two candidate packages — the *does not own* lists usually settle it.

## 2. Where the rules come from

Three layers of authority, most-binding first:

- **`REQUIREMENTS.md`** — 169 numbered requirements (`TIME-1`, `ING-12`, `NFR-10`…). Code and
  charters cite these IDs, and `pkg/api`'s two gates parse them. The families that look like
  requirement IDs without being ones (`ADR`, `SCTE`, `RFC`, …) are declared in a `notRequirements`
  list once in `pkg/api/freeze_test.go` and once in `pkg/api/gen.go`; `make conventions` compares
  the two literals as single lines of source, so keep each on one line or the check stops
  checking.
- **`docs/adr/`** — 14 accepted decisions. An ADR records *why*; a requirement records *what*.
  Write a new ADR when a change alters an architectural commitment or the shape of a frozen type —
  not for implementation choices inside one package.
- **`CONTEXT.md`** — the shared vocabulary, with explicit *avoid* lists. Identifier names are
  expected to follow it ("Interval" not "period", "filler span" not "gap"). Read it once before
  your first PR; reviewers will hold names to it.

## 3. The contract layer: `pkg/api`

The sharpest edge for a newcomer. `pkg/api` is the only surface an external adapter compiles
against, and it is governed by three enforced rules:

- **Stdlib-only imports**, checked twice: a unit test on direct imports and `make api-deps` on the
  transitive graph. Media crosses this boundary as `[]byte` plus a discriminator — never a
  third-party struct — so an upstream `mp4ff` bump can never break the public surface.
- **Every exported type declares its stability** in its doc comment: `Stability: frozen` plus
  `Designed against:` naming at least one requirement ID. `pkg/api/freeze_test.go` rejects a type
  that doesn't declare, and `docs/internal/interface-freeze.md` is *generated* from these comments
  (`make generate`; `make api-freeze` fails when stale). Types for later milestones are added in
  the milestone that has a consumer — the surface holds nothing speculative.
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
the convention greps (`conventions`), and the Python verdict-parser tests. Everything else is an
explicit lane. The decision table:

| You touched… | Run before pushing | What catches you if you don't |
|---|---|---|
| anything at all | `make check` | CI, identically |
| `pkg/api` | `make generate` then `make check` | `api-freeze` (stale table), `api-deps` (imports) |
| a golden's expected bytes | `make golden PKG=./internal/<pkg> RUN=<Test>`, review the diff | the golden diff in `make check` |
| box/fragment layout in `packager` | `make oracle-check` (needs Docker) | oracle drift vs GPAC + Shaka — nightly, or a reviewer |
| the committed captures' derivation (`internal/channel/gen.go`) | `make fixtures` + `make fixtures-check` (needs ffmpeg) | `fixtures-check`, manual cadence |
| concurrency, goroutine lifecycles | `make race` | the nightly `race` job |
| added a `Fuzz*` target | nothing — `make fuzz-targets` enumerates via `go test -list` | the nightly matrix discovers it automatically |
| timing, channel, store, or anything playback-visible | the relevant live lane: `make live RUN=<Test>`, `make live-player` | nothing hermetic — this is the class of defect the unit suite provably missed 27 times in M1 |
| HLS manifest shape | `make conformance` against a running ladder (macOS) | a MUST-fix finding, later and publicly |
| DASH manifest shape | `make dashif-check` (needs Docker) | offline DASH-IF schema/Schematron failure — nightly |

Two traps worth stating twice: `make golden` **fails by design** (the run that rewrote
expectations proves nothing — review the diff, then run `make test`), and **never run two live
lanes in one worktree** — each lane's `build` prerequisite rebuilds `./fluxpackr` underneath the
other's running node.

## 5. Tool versions

The coordinates every M1 gate and probe ran with. The Go toolchain and the Go libraries are pinned
by `go.mod`; the rest are recorded here because nothing in the build fails when they drift.

| Tool | Version | Used for |
|---|---|---|
| Go | `go1.26.6` | toolchain; `go.mod` pins it |
| `mediastreamvalidator` | **1.24.5 (686.23b-241115)** | the HLS gate, `make conformance` |
| GPAC MP4Box | image `gpac/ubuntu@sha256:1788b73c…0151a07` | the CMAF oracle, digest-pinned |
| Shaka Packager | v3.9.3 (`0a8ba4f`), image `google/shaka-packager@sha256:3cc287d8…de897e9` | init/decoder-config oracle, digest-pinned |
| DASH-IF Conformance | v2.4.1 (`4f818a06…d938f`), source archive SHA-256 `e59116c1…abc90` | offline MPD schema + Schematron gate |
| Docker | 24.0.2 | runs the oracle and DASH-IF lanes; never in `make check` |
| ffmpeg / ffprobe | 9.0.1 | test feeds and byte probes; commands in `docs/internal/ffmpeg-references.md` |
| Google Chrome | 141, and 151 for the last two sessions | Playwright-driven player runs |
| Playwright | 1.61.0 (node) | player automation |
| hls.js | 1.5.20 | pinned in `hack/player/index.html` |
| dash.js | 4.7.4 | pinned in `hack/player/index.html` |
| `mp4ff` | v0.55.0 | writes the boxes **and** reads them back in the manual probes |
| `dash-mpd` | v0.17.0 | MPD rendering |
| `hls-m3u8` | v0.6.5 | playlist rendering |
| `gots` | v3.0.1 | TS demux |

Two of these deserve a sentence rather than a row.

**The GPAC and Shaka images are pinned by digest, not by tag.** An oracle whose coordinate can
move can agree with us for a reason neither of us chose. Shaka's v3.9.3 image is a multi-arch
manifest; the lane selects Linux amd64, whose child manifest is `sha256:ae1a708f…d93`. Tool drift
enters only through a deliberate digest bump, and the nightly lane regenerates and diffs so a
changed answer fails rather than silently rewriting the expectation.

**DASH-IF is a reproducible source build, not an unpinned local image.** The upstream v2.4.1 GHCR
package is not anonymously readable, so `hack/conformance/dashif.Dockerfile` builds commit
`4f818a06…d938f` from a checksum-verified archive. Its Temurin Java 8 base is pinned at
`sha256:d53aa781…f78436`, and every Ubuntu package comes from the immutable `20260829T000000Z`
snapshot. The build rewrites DASH-MPD.xsd's remote XLink import to the bundled `xlink.xsd`;
validation then runs with `--network=none` rather than depending on a schema fetch.

## 6. Test conventions

Each rule says whether a machine or a reviewer enforces it: a red build is cheap and immediate, a
review comment arrives after you have written the code.

**Test names are sentences about behavior** (*review*).
`TestAResolutionChangeKeepsBothProtocolsContinuous`, not `TestReconfigure` — a failing name in CI
output should itself say what broke. This is the norm going forward; don't rename passing tests
solely for style.

**Every test file is mirror, concern, or helper-only** (*review*). The tier is decided by a fact
about the tree: **mirror** — the basename matches a production file in the same package (the
ordinary case); **concern** — runnable tests, no matching production file; **helper-only** —
shared setup with no test of its own. A header — the first standalone comment block after the
imports, or the package doc comment for that one file — is required for every concern file, every
helper-only file, a mirror file at or above 500 lines, and any file sharing a `_test.go` basename
with another package. A shared-basename header must name every sibling package path; the current
groups are whatever this prints:

```sh
find . -name '*_test.go' -not -path './hack/*' | xargs -n1 basename | sort | uniq -d
```

`**/testdata/**` is out of scope, the same way it is for `go build`: a `_test.go` file under
`testdata/` is a fixture for a checker, not a test, and owes no header or tier
(`pkg/api/testdata/` is the live example).

**Golden files go through `internal/testgolden`** (*review*). `testgolden.Assert(t, name, got)`
compares against `testdata/<TestName>/<name>.golden` — the path follows `t.Name()`, so a renamed
test moves its own fixtures — and `testgolden.RunCases` runs table-of-fixtures layouts. Never a
private `os.ReadFile`/`bytes.Equal` pair. Two targets change goldens at two scopes:
`make golden PKG=… RUN=…` rewrites one test's fixtures and **fails by design** so the diff gets
reviewed; `make fixtures` rederives the generator-owned captures under
`internal/channel/testdata/` (that directory's README documents the two coexisting layouts). The
one sanctioned bypass of the harness is `internal/demux/capture_test.go`, for the reasons its own
comment states; a second file wanting the same bypass means the harness is missing a feature, not
that a precedent exists.

**Manifest tests pin view time** (*machine*: the golden diff in `make check`). Renderers are pure
functions; a golden that depends on an instant passes `?nowMS` explicitly. Production code never
reads a clock outside `timing.Clock`, and `api.ManifestInput` has no clock field — there is
deliberately no way for a request to move a grid.

**No blind sleeps in live scenarios** (*review*). `Harness.WaitFor` polls a product fact — a
metric, a parsed playlist, a state — on a 100 ms cadence. A fixed sleep as evidence converts "is
the fact true" into "was the machine fast enough", and will be rejected in review.

**Fixtures carry claims** (*review*). M1's fixture monoculture kept the hermetic suite green while
live feeds, real browsers, and Apple's validator found the actual defects. Before committing a
fixture, answer five questions:

- What does each fixture make true by accident?
- Which fixture or mutator disagrees with each accidental property?
- Which property is live-only, and which explicit lane owns it?
- Which external observer could disagree with our parser/oracle?
- What named regression test and fixture claim will land with a live-found defect?

An adversarial property a fixture proves gets a `// Fixture claim: <id>.` marker on the proving
test (`# Fixture claim:` in Python) — eleven in the tree today, enumerated by
`grep -rn 'Fixture claim:'`. The claim-to-capture-to-incident table is
`docs/internal/ffmpeg-references.md`'s fixture diversity matrix.

**Shared test helpers live in `internal/testgolden` or `internal/testsupport`** (*review*), and
the admission rule is not "more than one user" — it is whether the copies have already drifted or
cannot travel (an import cycle in the test binary). A behavioral difference between consolidated
copies is preserved as an option (`GoroutineOptions`), never quietly erased. Both packages carry
full `doc.go` charters; being test-only is not an exemption from `make conventions`.

**Pure vs. live** (*review*). Every external lane keeps the same boundary `internal/live`
demonstrates: an untagged pure layer that runs in `make check` with no external tool, and a
`//go:build live` tagged layer that owns real processes, sockets, and wall-clock time and runs
only through an explicit Make target. `internal/live` has no production `.go` file at all,
deliberately, so it never owes a package charter.

## 7. Debugging playbook

- **Is the channel alive?** `curl -s localhost:8080/api/streams | jq`, then
  `fluxpackr_segment_freshness_seconds` and `fluxpackr_channel_state` on `/metrics`. Freshness
  climbing while requests look green is the exact failure the metric exists for. Its clock starts
  at successful segment completion; a stricter definition (time since the last published segment's
  nominal end) is planned for a later milestone.
- **Encoder-side suspicion:** `fluxpackr_reanchors_total` (restarts), `fluxpackr_pts_implausible_total`
  (broken timestamps), `fluxpackr_track_missing` (a ladder leg gone).
- **A live test failed:** its evidence is already persisted under
  `/tmp/fluxpackr-live/<TestName>-<timestamp>/` — node log, feed log, probes — written *before*
  cleanup. Read that before re-running.
- **A known finding needs reproducing:** the `*-diagnose` targets (`live-diagnose`,
  `player-diagnose`, `live-player-diagnose`) run with the *expected* verdict as the success
  condition, so a known-failing scenario that silently starts passing fails loudly.
- **Byte-level doubt:** `hack/inspect/mp4.sh` dumps box trees; `docs/internal/ffmpeg-references.md` has the
  exact probe commands and every feed recipe. For "is it us or the external readers", `make oracle`
  regenerates GPAC and Shaka readings; for MPD semantics, `make dashif-check` runs offline.
- **Hostile-input behavior:** `hack/tsfeed/tsfeed.py` replays a capture over UDP or RTP with a
  seeded corruption plan; the channel must degrade, never restart. Use `make live-corruption-soak`
  for the duration-scaled malformed-stream lane and the RTP live test for sequence loss/reordering.
- **A goroutine leak:** wrap the scenario with `internal/testsupport`'s checker — it carries
  per-package settle rules and a diagnosis sentence; don't hand-roll a count comparison.
- **Startup fails within ~10 s:** almost always the feed-first rule — the channel's start deadline
  fired before media arrived. Start the feed, confirm frames, then the node.
