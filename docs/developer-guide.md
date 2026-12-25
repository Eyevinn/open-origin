# open-origin — Developer Guide

For contributors changing the code. Design authority stays in `REQUIREMENTS.md` and `docs/adr/`;
which document a new paragraph belongs in is [`docs/README.md`](README.md) § 3.

---

## 1. The mental model: a byte's life through the packages

One binary, one composition root: `cmd/open-origin/serve.go` loads the config, builds the monitor
surfaces, constructs the hub with the channel stage factory, and binds the two listeners. What each
package owns is the build-unit table in [`docs/architecture.md`](architecture.md), which
`make conventions` holds to the packages under `internal/`.

```mermaid
flowchart LR
  ING[ingest] --> DMX[demux] --> CH[channel] --> PKG[packager]
  SLATE[slate] -.fills.-> CH
  CH --> ST[store]
  CH --> TL[timeline]
  TL --> DASH[dash]
  TL --> HLS[hls]
  ST --> OUT[output]
  DASH --> OUT
  HLS --> OUT
  HUB[hub] -.supervises.-> CH
  MON[monitor] -.reads snapshots.-> HUB
  OUT -.regenerates through.-> SLATE
```

1. **`internal/ingest`** owns the wire: `composite.go`'s `branch` is the `api.IngestSource` for every
   transport and merges N inputs; `reorder.go` is RTP's jitter window. A door that keeps a routing
   table follows the route-takeover clauses held by `routetakeover_test.go`
   (`TestTheRouteTakeoverClausesHoldOnEveryDoor`); a new door adds an adapter there.
2. **`internal/demux`** owns what the bytes mean (`psi/`, `pes/`, `es/`). It *detects*
   discontinuities; the response lives downstream.
3. **`internal/timing`** owns the grid, the anchor and the re-anchor rule. Production time enters
   only as an injected `timing.Clock`; `DeadlineGraceSegments` is the one number the backstop, both
   renderers' frontiers and the fill's backfill bound read.
4. **`internal/channel`** composes everything per Configuration: `stages.go`, `sink.go` (grid
   placement, GOP-on-boundary), `generation.go` (the Configuration lifecycle), `loss.go` and
   `fill.go` (the second producer).
5. **`internal/slate`** owns the `api.SlateGenerator` backends, pure functions of the Configuration
   and the span, which is what lets filler be regenerated on read.
6. **`internal/packager`** produces CMAF and owns `mp4ff`'s mux half; `gop.go` is GEN-8, decided at
   segment completion, with the `Concealer` seam.
7. **`internal/paramsets`** owns `mp4ff`'s parse half for the renderers.
8. **`internal/store`**: grid-derived keys, the RAM ring, the spill tier; filler never reaches the
   tier below.
9. **`internal/timeline`**: the append-only event log manifests are regenerated from.
10. **`internal/dash` and `internal/hls`** render pure functions of `(timeline, grid, ?nowMS)`,
    registered from an `init` and blank-imported by `serve.go`.
11. **`internal/output`**: the listeners, the seven public routes (`origin.go`), drain, and filler
    regeneration from the timeline alone (`filler.go`).
12. **`internal/hub`** supervises; a stage's type is its channel-ownership contract, which makes
    NFR-4's single-owner rule a compile-time fact.
13. **`internal/monitor`** publishes `/metrics`, `/api/*` and the operator page from snapshots,
    behind a small `monitor.Reporter` interface.

`internal/config` is the only CUE importer; `internal/testgolden` and `internal/testsupport` exist
for tests. A package arrives in the milestone that has a consumer.

**A filled position:** the packager's twice-per-segment tick reaches the sink; `loss.go` decides
which tracks the generator feeds; `fill.go`'s `fillLost` runs **before** `CheckDeadlines` on the same
tick (that ordering is the no-hole property) and fills up to the clock's position; `deliverFilled`
hands generated units to the same `deliver` path, marked `MarkFiller` first; a later read rebuilds the
same span from `ConfigurationOpened` and `FillerOpened` rows and gets identical bytes. Recovery is a
re-anchor through TIME-8. `gopPolicy` is a separate path: the packager's, per segment.

**Charters are load-bearing.** Every `internal/` package has a `doc.go` stating what it owns, what
it does not, `Governed by:` (at least one requirement ID) and `Vocabulary (CONTEXT.md):`;
`make conventions` fails without them. The *does not own* lists settle where code goes.

## 2. Where the rules come from

- **`REQUIREMENTS.md`**: the numbered requirements code and charters cite. ID-like families that are
  not requirements are one `notRequirements` list, kept on one line in both
  `pkg/api/freeze_test.go` and `pkg/api/gen.go`.
- **`docs/adr/`**: 15 accepted decisions; write one when a change alters an architectural
  commitment or a frozen type's shape.
- **`CONTEXT.md`**: the vocabulary and its *avoid* lists; reviewers hold names to it.

## 3. The contract layer: `pkg/api`

`pkg/api` is the only surface an external adapter compiles against:

- **Stdlib-only imports**, checked by a unit test and `make api-deps`. Media crosses as `[]byte` plus
  a discriminator.
- **Every exported type declares** `Stability: frozen` or `provisional` and `Designed against:` a
  requirement ID; `docs/internal/interface-freeze.md` is generated from those comments
  (`make generate`; `make api-freeze` fails when stale).
- **Frozen protects the shape.** Adding a field is allowed. A rename fails
  `TestTheFrozenSignaturesArePinned`, and its golden is regenerated deliberately
  (`make golden PKG=./pkg/api RUN=TestTheFrozenSignaturesArePinned`). Retyping is argued on its
  merits. Once `pkg/api` has an outside consumer, renames are breaking too.
- **New frozen types are a milestone-plan decision**, and a new method on a frozen interface takes
  the user's decision, an ADR line and the signatures pin.

If your diff touches `pkg/api`, run `make generate` before `make check`.

**Adding a slate backend.** The seam is two methods:

```go
type SlateGenerator interface {
	Supports(target SlateTarget) bool
	Generate(target SlateTarget, span SlateSpan) ([]MediaUnit, error)
}
```

A new codec is an arm in `internal/slate/generator.go`'s `prepare` and a `backend` beside `avc.go`,
`hevc.go`, `aac.go` and `dolby.go`. It must be a pure function of its arguments, frame units the way
`internal/demux` does for that codec (the AVC parser keeps SPS/PPS in the sample, the HEVC one strips
them), and encode each distinct frame once per Configuration. Pin it with a golden like
`TestSlateIsAPureFunctionOfItsArguments`. A refusal restated from the library needs a guard like
`TestTheHEVCRefusalsAreTheOnesHi265Makes`. Appearance may degrade, capability may not. Put a real
encoder's parameter sets through the library early. AV1 waits on `hiav1`
(`docs/internal/reuse-risks.md` R-2).

## 4. The gates, and what to run when

`make check` is the only build path — CI runs it and holds no knowledge you don't have locally. It
is hermetic but for one target and one first run: build, `go test ./...`, `go vet` + pinned
`golangci-lint`, the two `pkg/api` gates, `internal/slate`'s silence-frame check (`silence-check`),
the convention greps (`conventions`, which include a row in `docs/architecture.md`'s build-unit
table for every package under `internal/`), the Python PR-body, verdict-parser, tsfeed and
field-trial rig tests, the operator console's JS tests under Node 18 or later (`console-check`),
the viewer's proxy, rig and page tests and the player driver's verdict tests (`viewer-check`; no
lane plays the viewer page in a browser, so its stubbed page tests are that logic's only coverage),
the console's PromQL read by Prometheus's own parser (`promql-check`),
and the alert-rule evaluation (`alerts-test`: promtool, built once per user from the Prometheus
module the Makefile pins, which that first build downloads). The exception is `doc-refs`, which
fetches both remotes' refs to prove that every commit, branch and tag a Markdown file cites is still
served by one; from a `git archive` copy and under GitHub Actions it says it skipped. Its unittests
run first and everywhere, among them the table that holds the TIME-4 and TIME-10 prose
(`hack/docrefs/test_prose.py`). The `check` targets are independent, so `make -j8 check` runs them
side by side: on a Mac it took 90 s where one after another took 175-204 s, with the same verdicts;
under `-j` the output of the targets interleaves. Everything else is an explicit lane. How a claim is judged, what each gate cannot see, and
how the timing picture is re-run: `verification.md`. The decision table:

| You touched… | Run before pushing | What catches you if you don't |
|---|---|---|
| anything at all | `make check` | CI, identically |
| `pkg/api` | `make generate` then `make check` | `api-freeze` (stale table), `api-deps` (imports) |
| `go.mod` — a dependency bump, or a new import | `make vulncheck` (pinned govulncheck, live database; fails only on a vulnerability the module's code reaches) | the `govulncheck` workflow on push, pull request and weekday mornings — not in `make check`, since the database moves |
| added or removed a package under `internal/` | a row in `docs/architecture.md`'s build-unit table, then `make check` | `conventions` |
| a doc that cites a commit, branch or tag | `make doc-refs`; a record's dead reference gets a row in `docs/internal/README.md`'s dead-reference table, never an edit to the record | `doc-refs`, in `make check`, in a checkout and not in CI |
| a pull request's body | `python3 hack/prbody/prbody.py body.md` before `gh pr create --body-file body.md`; the body needs a `Spec:` line (below) | nothing yet: a PR does not exist when `make check` runs, and CI is off until the Actions quota resets |
| a trend's query in `internal/monitor/series.go` | `make golden PKG=./internal/monitor RUN=PromQLChecksGolden`, review the diff, then `make promql-check` | both, in `make check` |
| a golden's expected bytes | `make golden PKG=./internal/<pkg> RUN=<Test>`, review the diff | the golden diff in `make check` |
| box/fragment layout in `packager` | `make oracle-check` (needs Docker) | oracle drift vs GPAC + Shaka — nightly, or a reviewer |
| the committed captures' derivation (`internal/channel/gen.go`) | `make fixtures` + `make fixtures-check` (needs ffmpeg) | `fixtures-check`, manual cadence |
| concurrency, goroutine lifecycles | `make race`, or the part you touched: `make race PART=timing`, `channel` or `rest` | the nightly's three `race` jobs |
| added a `Fuzz*` target | nothing — `make fuzz-targets` enumerates via `go test -list` | the nightly matrix discovers it automatically |
| timing, channel, store, or anything playback-visible | the relevant live lane: `make live RUN=<Test>`, `make live-player` | nothing hermetic — this is the class of defect the unit suite cannot see |
| HLS manifest shape | `make conformance` against a running ladder (macOS) | `make macos-check`, which exits nonzero on a measured MUST — and, if nobody runs that either, the finding later and publicly |
| DASH manifest shape | `make dashif-check` (needs Docker), then commit the evidence it rewrites | `conformance-verdict-check` in `make check` fails a `*.mpd.golden` with no verdict for its bytes; the validator runs nightly |
| the AAC silence frames under `internal/slate/silence/` | `make silence` then `make check` | `silence-check`, in `make check` |
| the AC-3/E-AC-3 silence frames beside them | `make dolby-silence` then `make dolby-silence-check` (needs ffmpeg) | `dolby-silence-check`, in the `fixtures-check` tier and **not** in `make check`: these come out of an encoder, so the derivation is not hermetic |
| `internal/slate`'s generated bytes | `make golden PKG=./internal/slate`, review the diff | the golden diff in `make check` — a changed slate byte is a changed regeneration, and a byte-identity gate in Milestone HA |
| a template under `hack/live/` | `make check` | `TestEveryLiveTemplateRendersToAValidConfiguration`, hermetically |
| the fill, the loss detector, the deadline backstop, or a renderer's frontier | **the whole of `make live`**, not one scenario | nothing hermetic: a green `make check` says nothing about the live suite, and a full run finds what a `RUN=` of the aimed-at scenario passes over |
| an ingest reader, a door, or anything a sender's habits reach — a restart's timestamps, which track arrives first, what a connect carries | `make live-senders` (needs GStreamer and tsduck; ~2 h): the transport matrix over all three senders, loss and restart cells ×`LIVE_SENDER_REPEATS` (10); `LIVE_SENDERS=` narrows it | nothing — `make live` runs the matrix with ffmpeg alone, and tsfeed's RTP sequence never restarts |
| filler under sustained churn | `make filler-soak FILLER_SOAK_SECONDS=1200` (7200 is the criterion) | nothing — the soak is the only lane that counts spans against cycles |
| two nodes' byte identity under one CMAF-Ingest encoder | `make contribution-soak CONTRIBUTION_SOAK_SECONDS=1800` (1800 is the criterion) | nothing; it is HA-7's clear-text precursor (segments compared by SHA-256), not Milestone HA's release gate |
| a channel's cost, admission, or anything that scales per channel | `make scale-load` (~10 min), and `make scale-soak SCALE_SOAK_SECONDS=1800` for growth | nothing — `make check` never starts twenty channels |
| a **transport's** per-input cost — a new door, a reader's buffering, anything that changes what one input holds | `make calibrate-weights CALIBRATE_TRANSPORT=<t> CALIBRATE_CHANNELS=<n>` on an idle machine, then the slope between two channel counts | nothing — `internal/hub/cost.go`'s per-input terms are numbers from a sitting |
| a listener's TLS: the `#TLS` block, `bind`'s wrap, or anything under `internal/output`'s acme path | `make tls-acme-live` (needs `pebble` on `PATH`: `go install github.com/letsencrypt/pebble/v2/cmd/pebble@latest`) | nothing — `make check` never completes an ACME exchange; `internal/output/tlsmetrics_test.go` covers only the metric wiring and the `GetCertificate` wrapper |

**Tiers by blast radius.** Every PR body carries a `Spec:` line (`prbody.py` fails one without):
the law, invariant or shape that is red without the change, or `Spec: none — <why>` when the change
touches no judged behaviour. The tier says which gates a path owes, all of them listed above or in §6; a PR
that spans tiers owes the highest.

| Tier | Paths | Owes |
|---|---|---|
| 1 | the timing stage, the packager, `internal/testsupport/timingshapes` | a `Spec:` line naming an invariant or law; the timing oracle, `make test` and `make test ORACLE_SHAPES=10000` (§6; `100000` where §6 says); the invariant runner green with no invariant red outside the expected-red list (`go test ./internal/timing -run TestEveryInvariant`, inside both `make test` runs); three gated lane runs for a moved bound (AGENTS.md rule 9) |
| 2 | the doors, the hub, `internal/output`, the monitor, config | a mutation proof seen red then green (AGENTS.md rule 12) and the lanes the decision table above names for the paths it touches |
| 3 | docs, `hack/`, rigs | `make check` |

Three traps. `make golden` **fails by design** — the run that rewrote expectations proves nothing;
review the diff, then run `make test`. **Never run two live lanes in one worktree** — each lane's
`build` prerequisite rebuilds `./open-origin` underneath the other's running node. And **a run cut
short can leave the machine dirty**: the harness stops every process it started through
`startProcess` (the feeders and nodes) when a run hits its deadline, takes SIGINT or SIGTERM, or
loses its parent (`go test` or `make` killed), and says so on stderr (`live: <why> — stopping N
process group(s)`, then `— stopped`; `armSweeps`, #1940). A binary that dies running none of its own
code (a `kill -9` of it or of its whole process group, or a panic) is covered by a watchdog in a
process group of its own, which stops what is left once the binary's pipe to it closes (`live: test
binary ended — …`, #2155). If a lane fails after one of those lines, the sweep stopped its feeder:
the failure is the cut's effect, not the lane's own. Outside both, stopped only by their lane's own
cleanup that a run cut short never reaches: the player driver (`internal/live/player_live_test.go`),
the console lane's docker container (`internal/live/console_live_test.go`) and the Chrome soak
driver (`internal/live/macos_live_test.go`); a kill of the whole process tree takes the watchdog
with it. After either, sweep the machine — `ps -Ao pid,ppid,comm` for `ffmpeg`, `open-origin`,
`cmafposter`, `tsfeed` with PPID 1 (or your session's subreaper on Linux) — before the next run, and
the numbers from any lane that followed it are suspect.

**A Linux live host needs `net.core.rmem_max` ≥ 4194304.** Below it, every UDP/RTP lane's teardown
sweep goes red on the WARN `udp receive buffer smaller than requested` (#2266), and it is meant to:
the rig would otherwise measure loss and timing on a socket with a fraction of the buffer the lanes
assume. Read `sysctl net.core.rmem_max` before the run. A Mac's default cap grants the 4 MiB. A
takeover lane needs `net.core.wmem_max` ≥ 4194304 per forwarded input as well, or its sweep goes red
on `hand-off send buffer smaller than requested` (#2314).

**A capture through the stage.** `go run ./hack/timingreplay -vector <ts|ertmp|cmaf|cmaf-tfdt|hls-pdt|ladder>
[-rate N/D] [-d D] FILE [FILE2]` replays a real encoder's stamps (an FLV, or a TS read by the TS
door's own demuxer) through `timing.Stage` under one ingest's option vector, with the invariants on,
and prints the invariants violated, the Intervals, the positions each track lost, and the audio
positions the packager would read as short. Run it when a field or study finding names the stamps as
its cause, and before trusting a timing change on real stamps: the oracle draws synthetic shapes, and
no live lane replays a field capture's stamps. The captures stay in the evidence repository, never in the
tree (AGENTS.md rule 21); `make check` runs only the tool's own test, over a capture it writes.

**Two suites on one Mac.** Two `make live` at the default `LIVE_PARALLEL` may run at once on a Mac,
as may a `make live` beside a `make contribution-soak`, each from its own copy. Anything else that
measures runs with nothing beside it: `live-player`, the other soaks, the scale lanes,
`calibrate-weights`, a manual rig. The suite is scripted wall clock, not CPU: about 8,600
harness-seconds behind 334 s of sequential lanes. At 0d2b6bdb on an 11-core M3 Pro (2026-11-05/06),
two suites side by side took 2633 s each against 2584 s alone, with 0 of 8 red. A contribution-soak
beside a suite was green 3 of 3 on both sides. `live-player` beside a suite was red 1 of 3 on its
playback timeouts. The limit is the media engine: at `LIVE_PARALLEL=16`, VideoToolbox refused
encoder sessions in 3 of 3 runs, so suites × `LIVE_PARALLEL` stays at or under 8. None of this was
measured on Linux, where libx264 makes the cores the contended resource.

## 5. Tool versions

The coordinates the gates and probes run with. The Go libraries are pinned by `go.mod`,
and the tools the gates run by `hack/tools/go.mod`; both move only by a deliberate bump. The Go toolchain is a *floor* in `go.mod` rather than a pin, so its row
states both numbers. The rest are recorded here because nothing in the build fails when they drift.

| Tool | Version | Used for |
|---|---|---|
| Go | floor `go1.26.12` (the patch that fixes the stdlib CVEs `make vulncheck` reached under `go1.26.6`, `go1.26.9`, `go1.26.10` and `go1.26.11`), `go1.27.3` in fact | the toolchain; `go.mod` states a floor, not a pin — see below |
| `mediastreamvalidator` | **1.24.5 (686.23b-241115)** | the HLS gate, `make conformance` |
| GPAC MP4Box | `26.08-DEV-rev42-g2fd5a06ab-master`, image `gpac/ubuntu@sha256:1788b73c…0151a07` | the CMAF oracle, digest-pinned; the build string is what the container reports and what a bug report needs, since the digest says nothing to a person |
| Shaka Packager | v3.9.3 (`0a8ba4f`), image `google/shaka-packager@sha256:3cc287d8…de897e9` | init/decoder-config oracle, digest-pinned |
| DASH-IF Conformance | v2.4.1 (`4f818a06…d938f`), source archive SHA-256 `e59116c1…abc90` | offline MPD schema + Schematron gate |
| Docker | 24.0.2 | runs the oracle and DASH-IF lanes; never in `make check` |
| ffmpeg / ffprobe | 9.0.1 | test feeds and byte probes; commands in `docs/internal/ffmpeg-references.md` |
| Google Chrome | 141, and 151 for the last two sessions | Playwright-driven player runs |
| Playwright | 1.61.0 (node) | player automation |
| hls.js | 1.5.20 | pinned in `hack/player/index.html` |
| dash.js | 5.2.1 | pinned in `hack/player/index.html` (#1532). `hack/fieldtrial/portal.html` stays on 4.7.4, which it loads from jsDelivr with the SRI hash of the file the npm lock pinned before |
| `mp4ff` | v0.65.0 | writes the boxes **and** reads them back in the manual probes, and derives the `ftyp`/`styp` brands; NFR-10's floor |
| `hi264` | v0.12.3 | the AVC slate: an IDR coded against the live SPS/PPS, P_Skip runs, the burnt-in text overlay (`internal/slate/avc.go`, `repeat.go`) |
| `hi265` | v0.6.2 | the HEVC slate. Pinned before a backend imports it, so the surface it is planned against is asserted at compile time in `internal/slate/hi265floor_test.go`; it codes a P-skip against a weighted-prediction PPS (#111), and it has no text overlay of its own (GEN-5 composes one from `hi264/pkg/yuv`) |
| `dash-mpd` | v0.20.0 | MPD rendering |
| `hls-m3u8` | v0.7.0 | playlist rendering |
| `gots` | v3.0.1 | TS demux |
| open-origin workflow plugin | 1.1.0 | the `/open-origin:*` Claude Code skills that plan, build and review work here; a private repository, installed as its README says |

The Go row is a floor and an observation: under `GOTOOLCHAIN=auto` a newer installed toolchain
runs as-is. GPAC and Shaka are pinned by digest, so an oracle's answer moves only by a deliberate
bump. DASH-IF is built from the pinned commit (`hack/conformance/dashif.Dockerfile`) and runs with
`--network=none`; it reads `xs:duration` to the second, so `dashif.py` drops the one outcome a `PT0.5S`
handover document cannot render and records why.

## 6. Test conventions

Each rule says whether a machine or a reviewer enforces it.

- **Test names are sentences about behaviour** (*review*): `TestAResolutionChangeKeepsBothProtocolsContinuous`.
- **Every test file is mirror, concern or helper-only** (*review*); concern and helper-only files,
  mirrors of 500+ lines, and basenames shared across packages need a header comment.
- **Goldens go through `internal/testgolden`** (*review*): `testgolden.Assert` and `RunCases`, never a
  private compare. `make golden` fails by design. The one bypass is `internal/demux/capture_test.go`.
- **Manifest tests pin view time** (*machine*): pass `?nowMS`; production reads no clock outside
  `timing.Clock`.
- **No blind sleeps in live scenarios** (*review*): `Harness.WaitFor` polls a product fact.
- **Fixtures carry claims** (*review*; *machine* via
  `TestEveryFixtureClaimHasAMatrixRowAndAProvingTest` and
  `TestEveryCommittedCaptureCarriesAFixtureClaim`): mark the proving test `// Fixture claim: <id>.` and
  keep `docs/internal/ffmpeg-references.md`'s matrix; every in-position damage shape owes a
  cross-boundary twin.
- **Assert the kind, not the configuration** (*review*): select every `segment.concealed` row, not
  the default policy's; a quiet-counter lane names the counter that must move.
- **A rate-limited announcer gets a scripted-clock test** (*review*), as
  `TestARecurringRefusalIsAnnouncedAgainWithItsCount`.
- **Shared helpers live in `internal/testgolden` or `internal/testsupport`** (*review*) once copies
  drift or cannot travel; both carry charters.
- **Pure vs. live** (*review*): an untagged pure layer in `make check`, a `//go:build live` layer for
  real processes behind a Make target.
- **A cadence is scripted** (*review*; `make race` under load): drive a `timing.Scheduler` with
  `ScriptedClock.Advance` and wait on `SettleTicks`, not `PendingTicks` (`awaitPoll` in
  `internal/channel/starvation_test.go`).
- **A unit test's real-time wait is capped by the run's own deadline** (*review*; `make conventions` for a literal cap): a poll or select on
  an observed fact gives up at `testsupport.WaitCap(t)`, never at a constant tuned on one machine; an
  elapsed bound on real compute is dropped for the scripted deadline it stood in for (#1433).
- **Live scenarios assert relations, not constants** (*review*): wait 2·d, never `4s`, timed from the
  harness's own action.
- **Land a timed signal off the producer** (*review*): `requireThePackagerJustClosedAPosition`, never
  a playlist's live edge; byte-identity lanes skip each side's newest entry (`sharedPositions`).
- **Two arms through one observer** (*review*) for any absence assertion.
- **A test origin carries the production seams** (*review*): build it with `cmd/open-origin`'s
  `newOrigin` and the run's generator.
- **A feeder must be able to produce the change the lane names** (*review*): ffmpeg cannot announce
  an eRTMP sequence header mid-stream; `internal/live/ertmpadoption_live_test.go` uses its own
  publisher.
- **A timing fix keeps its own row, and the oracle gathers it** (*machine*: `make test`). The oracle
  draws 1,000 shapes per law from a logged seed (`ORACLE_SEED` replays); run `make test
  ORACLE_SHAPES=10000` (about 3 to 4 minutes) before a timing behaviour change merges and put the
  counts in the PR. A PR that rewrites an entry in `timingshapes.ExpectedRed` runs `ORACLE_SHAPES=100000`
  instead: those records are keyed by shape count (1,000 and 100,000), a 10k draw has none of its own and
  checks only that no shape outside a class is red, and the bound is enumerated only from
  `timingshapes.Exhaustive`. One `ORACLE_SHAPES=100000` run also goes on the final base of a wave that
  merged a timing change, before the wave closes; a record that moved there is rewritten in a fix-forward
  PR. Add a fix's shape to `timingshapes.Named` and `oracleNamedRows`. Known defects are
  `timingshapes.ExpectedRed`, held to exactly what they break, so a fix rewrites its entry in the same
  PR. Which law lives where is `internal/timing/oracle_test.go`'s header.
- **Every timing clause has a law or a named shape, and every named shape cites a clause** (*machine*:
  `make test`). The index is `timingshapes.Clauses` in `internal/testsupport/timingshapes/contract.go`:
  each TIME row and input-contract predicate (C1–C16) with the laws and invariants that judge it and the
  named shapes that carry it, or why neither can. `timingshapes.SpecReds` beside it names each wave C
  issue's spec red: its clause, its law and its shapes in `ExpectedRed`. `TestTheClauseIndexIsGathered`
  holds both, so a new named shape adds its clause row, and a fix that removes its entry removes its
  spec red.

## 7. Debugging playbook

- **Is the channel alive?** `/api/streams`, then `open_origin_segment_freshness_seconds` and
  `open_origin_channel_state`.
- **Encoder side:** `open_origin_reanchors_total`, `open_origin_pts_implausible_total`,
  `open_origin_track_missing`. **Node side:** `open_origin_units_unanchorable_total{reason="off-map"}`
  (`reason="gop-off-grid"` is the encoder's keyframe interval).
- **A live test failed:** its evidence is under `/tmp/open-origin-live/<TestName>-<timestamp>/`,
  written before cleanup.
- **Reproducing a known finding:** the `*-diagnose` targets succeed on the expected verdict.
- **Byte-level doubt:** `hack/inspect/mp4.sh`, `docs/internal/ffmpeg-references.md`, `make oracle`,
  `make dashif-check`.
- **Hostile input:** `hack/tsfeed/tsfeed.py` with a corruption plan; `make live-corruption-soak`.
- **A goroutine leak:** `internal/testsupport`'s checker.
- **Startup fails within ~10 s:** the feed-first rule, unless the channel declared its format.
- **On slate since when?** the `filler.opened` / `filler.closed` rows (`grep 'msg="timeline event"'`).
- **`segments_missed_deadline_total` moved once per track:** the landed position; the feature.
- **A gap over served bytes, or one that vanishes:** a reader with its own copy of
  `timing.DeadlineGraceSegments` (`internal/channel/gap_test.go`).
- **A regenerated filler position differs:** a determinism bug in `internal/slate`, or a `SlateSpan`
  rebuilt wrongly in `internal/output/filler.go`.
- **A filler span 404s after the ring:** the `SlateSource` wiring in `newOrigin`.
- **Players stall with no span:** read `segment.concealed` rows; under `pad` a stall is a lost head.
  A video segment starting on a non-sync frame is a packager bug.
- **A `-race` stall-like flake in `internal/channel`:** the tick barrier; use `SettleTicks`.

---

## 8. Mechanisms the user guide points at

Why each mechanism the user guide states has its shape. The guide links here by number.

### 8.1 Why the I-frame track is derived rather than configured

Its segment is each position's first picture, so any setting would only let it disagree with its
ladder. It has no `AVERAGE-BANDWIDTH` (a frozen mean of one keyframe per position would be dishonest)
and no health series of its own, and DASH gets no trick-mode set.

### 8.2 Why colour is read from the bitstream and never configured

A typed transfer function could be wrong, so the CICP triplet, `colr` and `VIDEO-RANGE` are copied
from the VUI. HLS can state SDR; DASH has no "unspecified", so an undescribed stream gets no
descriptors. `VIDEO-RANGE` is written even on SDR ladders.

### 8.3 Why an HDR deployment is two channels

Safari refuses PQ on an SDR display, and the capability APIs describe the decoder, not the display.
HLS Authoring 1.24 requires SDR streams, which only an encoder can supply
(`docs/internal/archive/m3-codecs-hdr-verification.md`).

### 8.4 The fill's two thresholds, the backstop and the seam

The backstop rules a position missing at 2·d, and the fill never writes below what the backstop has
judged, so a `lossTimeout` above 2·d hands the positions between to the backstop as gaps; at the
default the band is empty. A lower timeout gains nothing, since audio arriving before the next IDR
maps below the new anchor and is dropped; `fillBacklog` is the backstop's frontier alone. A
position's mark never changes once listed.

`hysteresis` is the minimum spacing between one track's transitions, from the last transition. The
fill reaches the clock's position while returning media lands later by the snap residual, so media
for a filled position is dropped and the live run starts at the first unfilled one. Both thresholds
run on the packager's tick, never a timer, so tests script the clock.

The silence clause asks both "nothing accepted since the last poll" and "the last unit older than the
threshold", because the anchoring stage paces units to their grid position (up to 30 s of lead), so
"a dead input" is measured from the last *accepted* media (`timing.LostAfter`). `SourceLost` drives
the switch directly on transports that report it (GEN-7, MEDIA-2); UDP and RTP almost never do.

### 8.5 Cold start: what "matching" means, and the HEVC measurements

Matching is the init-defining fields agreeing (`internal/channel/generation.go`: sample entry and
codec string, resolution, chroma and bit depth, colour, and for audio rate and channels), plus
`sameSliceShape` for HEVC and for AVC samples without their own sets. The VUI, where a bitrate lands,
is left out. The frame rate is compared from the grid. The join is still a boundary because slate is
AVC Baseline and x264 High, a codec-string difference.

x265 enables weighted prediction from `veryfast` up; hi265 writes `pred_weight_table`, and the live
harness pins `weightp=1`. hi265's pattern uses 16-sample blocks and x265 64, so after a join HEVC
slate is flat grey (AD-3). hi265 writes Level 3.0 always, which 1080p and 720p50 exceed. The
measurements are `docs/internal/archive/m3-codecs-hdr-verification.md`.

### 8.6 `gopPolicy`: what triggers it, and what each policy codes

A step of at least twice the measured frame duration is a missing frame; the rest of that position's
media is dropped, and the next position opens normally. A segment never opens on a non-sync unit.
The default covers the position because the grid fixes the next `tfdt` at d·(N+1): an honest short
`EXTINF` contradicts the timeline and a nominal one lies about the media, and both fail Apple's
validator. `pad` codes P_Skip frames continuing the stream's numbering (AAC repeats its last frame);
`splice` codes slate from an IDR. The row's `shortfall` is what the encoder failed to send, appended
after the archive accepted the completion. A position that received nothing is the backstop's, not
this.

### 8.7 Slate scope: why the matching is exact

A Dolby frame's fields are stated once in the shared init, so any difference is a fragment the
decoder was not told to expect; AAC needs only the channel count. A new shape is a row in
`internal/slate/gen_dolby.go` and a frame from `make dolby-silence`. AVC slate has no picture timing
because only the encoder's VUI can promise it; HEVC slate carries a Time Code SEI (payload 136) on
every picture.

### 8.8 The grid is arithmetic, so it comes back identical

`availabilityStartTime` is the Unix epoch (TIME-1), byte for byte `1970-01-01T00:00:00Z`, and a
restarted node publishes `floor(now / d)`, so the restart lane compares the raw attribute bytes.

### 8.9 The DVR window is memory, so it comes back empty

Without `segdir` the depth after a restart is what was rebuilt since. With it, a startup sweep keeps
footered packs of configured channels, credits `segdirQuota`, commits the whole segments of a crash's
footerless packs after cutting their torn tails, and drops unconfigured channels' packs
(`internal/store/reclaim.go`, and the `.open-origin-segdir` marker).

The ConfigID log is the database at `<segdir>/.state/timeline.db` (HA-1) where one opens, and a
restart projects it. Where none does (a segdir written before it, or a file that would not open) the
volume answers for the log: every ConfigID minted is above the namespaces `segdir` already holds, and
`.configuration` holds the last Configuration, so a restart whose declaration matches **resumes** that
namespace. Anything else mints; a spent ConfigID is never reused. Two processes on one `segdir` are
fenced two ways (`internal/store/fence.go`): the channel's writer term, a row in that database that
every `Put` and commit reads back before a byte reaches the file while the database takes rows (after
a failed write or open the term is held in memory and fences nothing), and a lock on each open pack and on
the segdir (`flock`), so a plain start is refused where a node runs and only `serve --takeover`
(ADR-0017) shares the segdir. **The lock holds on unix only**: where `flock` does not exist
(`internal/store/packlock_other.go`) it is a no-op, and the term check is all that fences two
processes. A restart inside the previous partition writes `{partition}.1.pack` beside the kept one.

### 8.10 What a player actually sees

A restart without `segdir` is four states: connection refused; `404` for about a second; the
Configuration open with nothing complete, where every document request is **held** until the first
segment lists (a zero-segment answer kills Safari, hls.js and dash.js, and so does a 404); then one
segment more per `d`. The hold is at most **1.5·`d` + `chunkDuration`**, past which, with `?nowMS`,
or beyond 1024 holds, it answers 404; a CDN's origin read timeout and a player's first-byte timeout
must exceed it. `open_origin_delivery_manifest_holds_total{outcome}` counts holds.

With `segdir` and the same stream back (the grid, reference video, track set and inits, as OUT-8 states) the first `200` already lists the inherited window, the
restart's seconds as `EXT-X-GAP` (a `timeline.mpd` break; a 404 on `manifest.mpd`), and old URLs serve
identical bytes. A restart that differs in any of those mints and refills from the live edge. Whether a player rides a
restart out is its own retry policy: Safari does; hls.js and dash.js at their defaults do not, and a
client must treat a 404 or an empty live playlist on a channel it was playing as "not yet" (hls.js:
`startLoad()`). A late return on the source's own timeline: §8.14.

### 8.11 Which of these are single-node facts

The grid does not change under HA: a follower adopts the leader's published Timing lock (HA-4)
rather than recomputing. Retention stays per node. The ConfigID is projected from the log (ADR-0004),
so with a database the log outlives the process and the volume's floor raises nothing; standalone, do
not clear `segdir`, which loses the floor and the record. Two-node byte identity is Milestone HA's
gate.

### 8.12 The tail of a retired encode, and which side of the new anchor it lands on

An encoder reconfigured mid-stream sends the old encode's last audio after the re-anchor, and nothing
in a frame says which encode made it. Below the new anchor it is dropped; above it, it would take a
position from the resuming audio. The stage drops, as the closed Interval's tail, a unit that
continues the abandoned timeline within a segment, that the new anchor places ahead of its arrival,
and that the abandoned anchor explains better. Three bounds keep that from stranding a live track:
it applies only until the track places something; only to units placed ahead of arrival (plus a unit
more than `DriftTolerance` past its track's lead); and only one segment forward. Every track is
announced the move with a Boundary on its first unit on the new anchor (law 2). The third bound costs
one segment of audio on a channel whose video re-anchors while its audio never breaks.

### 8.13 B-frames at the grid: which time d·N pins

A closed GOP is about references; a reordering encoder delays every presentation time (libx264
B-pyramid: IDR DTS 0, PTS 2 frames). The arrival anchors pin the IDR's presentation to d·N;
`cmaf-ingest-tfdt` pins the fragment's decode time. Per TIME-3 a live position's `tfdt` is d·N, its
IDR decodes and presents there with offset 0, and later decode times move by the position's lead
(`leadOf`, `internal/packager/fragment.go`), measured per position. GPAC's convention (`tfdt` = first
DTS) would overlap every slate seam by the reorder depth; `internal/packager/reorder_test.go` asserts
the rule. On the tfdt anchor units are placed by decode time and composition offsets normalised to
the IDR's; the door applies a video `elst` on the arrival anchor and an audio `elst` on both.
`joining` (`internal/channel/fill.go`) keeps a reordered join from reading as dead air. Pad after a
mid-reorder cut continues `frame_num` from the last reference and the picture order from the last
shown, with a `ref_pic_list_modification` on AVC (`internal/channel/padorder_test.go`). The leads
and goldens are `docs/internal/archive/bframe-grid-2026-09-24.md`.

### 8.14 A return after a lost session: which discontinuity is judged to the end of its run

A source that returns late on its old timeline steps one frame from its last unit, so the step arm
reads a continuation and places it late. A datagram branch builds its demux session fresh on every
bind, so a session after a lost one stamps `Discontinuity` on each track's first unit and records it
in `ingest.Resumptions`, a side channel because `api.MediaUnit` is frozen and the stamp has one
reader. A stamped unit that fails the anchor opens a run that `holdingTorn` keeps judged to its end:
reference video re-anchors, another video leg is refused until its keyframes realign, audio is
re-mapped. Only this flag is judged to the end of its run; others would re-anchor a burst-delivered
feed whose timeline never moved. One stamp per track is kept, so a double rebind can lose one. A
late return within one session is not stamped and costs short positions until another re-anchor
(runbook A7; ADR-0008's addendum of 2026-10-12). A run too short to judge waits for its track's next
unit however long the input is quiet, a lost session included: only that unit tells a lost session
from a gap that carries on (`TestAnUndecidedRunWaitsForItsTracksNextUnitAcrossAGap`, #2033).

### 8.15 An audio timeline that restarts alone: the re-map and its residue

A track with no GOP-start IDR whose own timeline moves gets its own map onto the grid with no
Interval (`reanchorTrack`), set from the offset this Interval established for it (or the first video
track's). On a drifting clock that offset is stale, so the audio sits the drift since the anchor off
its video until the next channel re-anchor (`TestAPerTrackAnchorOnADriftingClockCarriesTheClocksDrift`;
accepted with ADR-0008's 2026-10-12 addendum). `cmaf-ingest-tfdt` never re-maps.

### 8.16 An encoder that restarts: which way its timeline moved

`anomalous` (`internal/timing/evidence.go`) judges a restart against the track's last placed unit, with
`DriftTolerance` = `d`/2 and `Debounce` = 8:

- **Behind by more than the tolerance:** held, and the channel re-anchors with one discontinuity.
- **Behind by less:** held on the backward step; eight frames behind re-anchors on that evidence,
  and one to seven frames is held by `holdingRestart` while each unit is the next frame. A repeated
  IDR with the original timeline continuing opens nothing.
- **Ahead, following the wall clock:** placed as its arrival says; it keeps its anchor only if the
  outage ends on a whole number of GOPs, and otherwise re-anchors at the first IDR on a boundary,
  losing one position (ADR-0008's note of 2026-10-16).

A restart two or three frames behind that loses its second frame cannot be told from a re-delivered
IDR and is placed on the old anchor; accepted. A GOP delivered again from 1.4 s late at 2 s and 25 fps
snaps one segment later and plays twice; telling a retry from a restart belongs at a door that knows
it retried.

**`timing.SameMap` assumes a whole-nanosecond `d`** (and after a 33-bit wrap a whole number of
90 kHz ticks). `"1.042708334s"` and, after a wrap, `"1.25125s"` can mark a resume wrongly; the common
durations are unaffected, and refusing the others at load would close it (#1084).
