# fluxpackr — Developer Guide

For contributors changing the code.

This guide is the contributor's on-ramp: a code-level walk of the pipeline, where the rules come
from, the `pkg/api` contract layer, which gate to run when, the pinned tool versions, the test
conventions, a debugging playbook, and the mechanisms the user guide points at rather than explains.
Design authority stays where it lives — `REQUIREMENTS.md` and `docs/adr/` — and this guide does not
restate it. Which document a new paragraph belongs in is [`docs/README.md`](README.md) § 3.

---

## 1. The mental model: a byte's life through the packages

One binary, one composition root. `cmd/fluxpackr/serve.go` loads the config, builds the monitor
surfaces, constructs the hub with the channel stage factory, and binds the two listeners. Everything
else hangs off that wiring. What each package owns and depends on is the build-unit table in
[`docs/architecture.md`](architecture.md), which `make conventions` holds to the packages under
`internal/`; this walk names only what a byte meets on its way through.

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

Follow one video frame:

1. **`internal/ingest`** owns the wire. `composite.go`'s `branch` is the `api.IngestSource` for all
   five transports (`udp.go`, `rtp.go`, `srt.go`, `ertmp.go`, `cmafingest.go`), merges N inputs into
   one stream, and `reorder.go` is the jitter window. Every byte is treated as hostile. A door
   that keeps a routing table (eRTMP, SRT, CMAF-Ingest) keeps four clauses, so that a restarted
   channel's successor takes its route over: the context that registered an entry reuses it, an
   entry whose owner has ended is taken over, an entry whose owner is still live is refused, and
   cleanup removes only its own entry. CMAF-Ingest is exempt from the first, since its route lives
   for one session and the rebinding mark covers the gap (#232). The clauses are one table in
   `routetakeover_test.go`, `TestTheRouteTakeoverClausesHoldOnEveryDoor`, run on each door through
   a `routeTable` adapter; a new door with a routing table adds an adapter there. Across a
   restart the successor takes the entry over, but not the connection: the stop lets the door's
   encoder go, and `internal/live`'s
   `TestARestartedChannelAdmitsItsReconnectingEncoderOnEveryTransport` holds the return end to end
   (#792).
2. **`internal/demux`** owns what the bytes mean: PAT/PMT (`psi/`), PES reassembly (`pes/`),
   access-unit and parameter-set parsing (`es/`). It *detects* discontinuities; the *response* lives
   downstream.
3. **`internal/timing`** owns the grid: the timing anchor, the re-anchor rule, and the arithmetic
   that turns a timestamp into a segment number. Production time enters the system here only, as a
   constructor-injected `timing.Clock`; `projection.go`'s `DeadlineGraceSegments` is the one number
   the deadline backstop, both renderers' frontiers and the fill's backfill bound read.
4. **`internal/channel`** is the trunk — the one package that composes everything per media
   Configuration: `stages.go` turns a `config.ChannelConfig` into stages, `sink.go` places
   grid-mapped units and enforces the GOP-on-boundary contract, `generation.go` owns the
   Configuration lifecycle, and `loss.go` and `fill.go` are the second producer.
5. **`internal/slate`** owns the `api.SlateGenerator` seam's in-process backends — AVC and HEVC
   video, AAC and Dolby silence — all pure functions of the Configuration and the span, which is what
   lets a filler span be regenerated on read instead of archived.
6. **`internal/packager`** produces Conditioned CMAF and owns `mp4ff`'s mux half; a parsed mp4ff
   type never crosses the package boundary. `fragment.go` keeps chunks as presentation intervals,
   never cut inside a reorder group; `gop.go` is GEN-8, decided at segment completion and nowhere
   else, with the `Concealer` seam through which `pad` and `splice` ask for a continuation.
7. **`internal/paramsets`** owns `mp4ff`'s parse half: what an epoch's records *say* — kind, codec
   string, picture size, sampling rate and channel count — derived at render time for both manifest
   renderers, without importing `internal/packager`.
8. **`internal/store`** owns where bytes live: grid-derived keys
   (`channel/{configID}/{track}/$Number$`), the RAM ring (`memory.go`), the disk spill tier
   (`spill.go`), idempotent writes, partial-readable segments for the live edge. `filler.go` refuses
   a filler-marked position to the tier below, so the durable tiers hold real content only.
9. **`internal/timeline`** is the append-only event log that manifests are regenerated from —
   events, never per-segment rows. `bitrate.go` measures what manifests must declare.
10. **`internal/dash` and `internal/hls`** render manifests as pure functions of
    `(timeline, grid, ?nowMS)`, registered via `api.RegisterRenderer` from an `init` and
    blank-imported by `serve.go`, because `internal/output` may not import a renderer.
11. **`internal/output`** owns the delivery edge: the two listeners, the seven public routes
    (documented at the top of `origin.go`), timeouts, drain, and `api.RenderManifest`. `filler.go`
    regenerates a position nothing stored from the timeline alone — no clock, no store, no running
    channel — which is what lets a view-role node answer it.
12. **`internal/hub`** supervises: a pipeline is two function types, `Source → Sink`
    (`pipeline.go`), and a stage's *type* is its channel-ownership contract — it creates and closes
    exactly the channel it returns — which is how NFR-4's single-owner rule becomes a compile-time
    fact. Admission, restart policy and per-channel reconcile on SIGHUP live here.
13. **`internal/monitor`** reads snapshots and publishes `/metrics`, the `/api/*` surface and the
    operator page. Stages depend on a small `monitor.Reporter` interface, never on Prometheus; series
    are computed at scrape time from snapshots so they cannot go stale.

`internal/config` (the only package importing CUE) sits beside the pipeline, and `internal/testgolden`
and `internal/testsupport` exist purely to be imported by other packages' tests. There are no
placeholder packages: a package arrives in the milestone that has a consumer.

Now follow one *filled* position, the second producer:

1. The packager's twice-per-segment tick reaches the sink. `loss.go`'s `lossDetector.evaluate`
   measures each track's gap against `lossTimeout`, debounced by `hysteresis`, and returns the set of
   tracks the generator now feeds. It reads no clock the tick did not carry.
2. `fill.go`'s `fillLost` runs **before** `CheckDeadlines` on that same tick, and that ordering is
   the whole no-hole property: it fills every position from where the track's media stopped up to the
   one the clock is in, so the backstop never reaches a position the fill was entitled to.
3. Per position, `fillOpen` builds an `api.SlateTarget` from the live Configuration's parameter sets
   and an `api.SlateSpan` from the grid position and the elapsed outage, and the channel's
   `api.SlateGenerator` answers with `api.MediaUnit`s framed exactly as `internal/demux` frames a
   live access unit, from frames encoded once per Configuration and cached.
4. `deliverFilled` hands them to the same `deliver` call an ingested unit takes, under the identity
   anchor — slate already counts in grid time — so the packager, the ring and both manifest views
   see ordinary units. It marks the position through the writer's `MarkFiller` before its first byte
   exists, so the store refuses it to the spill tier, and a track's first filled position writes
   `filler.opened`, dated at the grid boundary rather than the poll instant.
5. A read of that position after it has left the ring reaches `internal/output/filler.go`, which
   rebuilds the same `SlateTarget` and `SlateSpan` from the timeline's `ConfigurationOpened` and
   `FillerOpened` rows and asks the same generator instance. The bytes match the live fill, the
   `mfhd` sequence number included (#16).
6. Recovery belongs to the anchoring path, not to `fill.go`: real media returns on the encoder's own
   clock, the classifier calls the jump a break, and `sink.go`'s `reanchor` opens the next Interval
   through the same TIME-8 path an encoder restart takes. `closeFillerSpan` writes `filler.closed`
   once the last filled track has survived `hysteresis`.

`gopPolicy` is deliberately not on this path. `internal/packager/gop.go` decides at segment
completion, on a live channel, that a *segment* fell short; the `Concealer` it calls reuses the
generator for `splice` and `internal/slate/repeat.go`'s P_Skip run for `pad`. It shares no state
with the loss detector and writes `segment.concealed`, never `filler.opened`.

**Charters are load-bearing.** Every package under `internal/` carries a `doc.go` stating what it
*owns*, what it *does not own*, `Governed by:` (which must cite at least one requirement ID, not
just ADRs), and `Vocabulary (CONTEXT.md):`. `make conventions`, part of `make check`, fails for a
package whose `doc.go` is missing any of the four. When you wonder "where does this code go?",
read the charters of the two candidate packages — the *does not own* lists usually settle it.

## 2. Where the rules come from

Three layers of authority, most-binding first:

- **`REQUIREMENTS.md`** — the numbered requirements (`TIME-1`, `ING-12`, `NFR-10`…). Code and
  charters cite these IDs, and `pkg/api`'s two gates parse them. The families that look like
  requirement IDs without being ones (`ADR`, `SCTE`, `RFC`, …) are declared in a `notRequirements`
  list once in `pkg/api/freeze_test.go` and once in `pkg/api/gen.go`; `make conventions` compares
  the two literals as single lines of source, so keep each on one line or the check stops
  checking.
- **`docs/adr/`** — 15 accepted decisions. An ADR records *why*; a requirement records *what*.
  Write a new ADR when a change alters an architectural commitment or the shape of a frozen type —
  not for implementation choices inside one package.
- **`CONTEXT.md`** — the shared vocabulary, with explicit *avoid* lists. Identifier names are
  expected to follow it ("Interval" not "period", "filler span" not "gap"). Read it once before
  your first PR; reviewers will hold names to it.

## 3. The contract layer: `pkg/api`

The sharpest edge for a newcomer. `pkg/api` is the only surface an external adapter compiles
against, and it is governed by four rules. Gates hold the first three; the fourth is a planning
rule:

- **Stdlib-only imports**, checked twice: a unit test on direct imports and `make api-deps` on the
  transitive graph. Media crosses this boundary as `[]byte` plus a discriminator — never a
  third-party struct — so an upstream `mp4ff` bump can never break the public surface.
- **Every exported type declares its stability** in its doc comment: `Stability: frozen` or
  `Stability: provisional`, plus `Designed against:` naming at least one requirement ID.
  `pkg/api/freeze_test.go` rejects a type that doesn't declare, and
  `docs/internal/interface-freeze.md` is *generated* from these comments (`make generate`;
  `make api-freeze` fails when stale). Provisional is NFR-11's marker for a type a later milestone
  may still reshape: it is not in the signatures pin below, so it changes or is renamed without
  regenerating anything, and `interface-freeze.md` lists it apart from the frozen count. Freezing
  it changes the marker and regenerates the pin in one commit. Types for later milestones are
  added in the milestone that has a consumer — the surface holds nothing speculative.
- **Frozen protects the shape, not the spelling.** Adding a field to a frozen struct is allowed.
  The milestone failure NFR-11 (P1) names is a frozen type that stops covering
  the downstream load its trace cites — a shape a later milestone has to work around — and that is
  a failure whatever it does to the identifier. A rename is not one: while this repo is private
  and nothing outside it compiles against `pkg/api`, renaming a frozen type costs a compile error
  in the same build and a line in the review, and M2 spent exactly that on `ProgramEntry` →
  `ProgrammeEntry` (#53). Retyping is the case to argue on its merits, because it can change what
  a shape *means* without the compiler saying so. The rename gate is
  `pkg/api/testdata/TestTheFrozenSignaturesArePinned/signatures.golden`: it pins every frozen
  type's name, fields and methods, so a rename fails `TestTheFrozenSignaturesArePinned` and the
  golden is regenerated deliberately in the same commit (`make golden PKG=./pkg/api
  RUN=TestTheFrozenSignaturesArePinned`). `make api-freeze` is not that gate: it regenerates
  `interface-freeze.md` from the doc comments, so a rename moves both sides of its comparison.
  **When `pkg/api` gets a consumer outside this repository, this rule tightens to the literal
  one** — a rename then breaks a build we cannot see.
- **New frozen types have a per-milestone budget.** If your change wants a new frozen type, that
  is a milestone-plan conversation first, not a PR. So is a new method on a frozen interface, which,
  unlike a field, breaks every implementer: it takes the user's decision, an ADR line, and the
  signatures pin regenerated in the same commit (`api.Timeline.PublishResolved`, #1343, ADR-0015).

Practical consequence: if your diff touches `pkg/api`, run `make generate` before `make check`,
and expect the review to ask which requirement the shape was designed against.

Two of the slate types enforce a shape worth knowing. `SlateGenerator` returns `[]MediaUnit`, not
segments: filler enters the pipeline where live media does, so numbering, `tfdt`, init sharing,
chunking, spill and both manifest views are inherited rather than re-implemented. And `SlateSpan`
carries the outage's elapsed time as a value, so the generator reads no clock and a filled position
is a pure function of two numbers, which is what ARC-3's regenerate-on-read rests on.

**Adding a slate backend.** The seam is two methods:

```go
type SlateGenerator interface {
	Supports(target SlateTarget) bool
	Generate(target SlateTarget, span SlateSpan) ([]MediaUnit, error)
}
```

`internal/slate/generator.go`'s `prepare` is the codec dispatch — one `case` per backend and a
refusal by name for the rest — so a new codec is a new arm there and a new `backend` beside
`avc.go`, `hevc.go`, `aac.go` and `dolby.go`, with no change to the seam and none to
`internal/channel`. A reviewer will hold it to the three properties the existing ones have: a pure
function of its arguments (no clock, no I/O, no state across calls); units framed the way
`internal/demux` frames a live access unit, so the sink cannot tell them apart; and each distinct
frame encoded once per Configuration, the same read-only bytes handed back for every segment that
repeats it. Pin the bytes with a golden through `internal/testgolden`
(`TestSlateIsAPureFunctionOfItsArguments` is the shape), read `internal/slate/doc.go` before naming
anything, and for a video backend keep `internal/slate/hi265floor_test.go` current. An AV1 backend
waits on a published `hiav1` (`docs/internal/reuse-risks.md` R-2).

Four things the HEVC backend hit, worth knowing before the next one is written:

- **"Framed the way `internal/demux` frames a live access unit" is per codec.** The AVC parser
  leaves SPS and PPS in the sample, so `avc.go` prepends them to every IDR; the HEVC parser strips
  them out because `hvc1` promises them in the `hvcC`, so `hevc.go` emits none. Read the parser for
  your codec before deciding what a sample contains.
- **Appearance may degrade; capability may not.** hi265's pattern encoder codes one flat colour per
  16-sample coding tree unit and x265 uses 64-sample units at every preset, so the ordinary live
  HEVC stream gets a flat mid-grey IDR rather than SMPTE bars, `Supports` still answers true, and one
  log line per Configuration names the field that took the bars away (AD-3). A backend that refused
  instead would publish nothing through an outage.
- **A refusal is decided before a frame is encoded, so it is a mirror, and a mirror needs a guard.**
  `supportedHEVC` and `patternRefusal` restate hi265's own validators rather than calling them, and
  `TestTheHEVCRefusalsAreTheOnesHi265Makes` fails when the two disagree in either direction. Copy
  that shape; a restatement without one drifts at the next bump.
- **Check what the encoder refuses against a real stream, early.** hi265 v0.5.0 wrote no P slice
  for a stream with `weighted_pred_flag` set, and x265 sets it from the `veryfast` preset upward, so
  until v0.6.0 wrote the `pred_weight_table` an HEVC channel filled only where the encoder was
  configured with `weightp=0` (#111). Put a real encoder's parameter sets through the library before
  planning against a feature list.

## 4. The gates, and what to run when

`make check` is the only build path — CI runs it and holds no knowledge you don't have locally. It
is hermetic but for one target and one first run: build, `go test ./...`, `go vet` + pinned
`golangci-lint`, the two `pkg/api` gates, `internal/slate`'s silence-frame check (`silence-check`),
the convention greps (`conventions`, which include a row in `docs/architecture.md`'s build-unit
table for every package under `internal/`), the Python PR-body, verdict-parser, tsfeed and
field-trial rig tests, and the alert-rule evaluation (`alerts-test`: promtool, built once per user
from the Prometheus module the Makefile pins, which that first build downloads). The exception is
`doc-refs`, which fetches both remotes' refs to prove that every commit, branch and tag a Markdown
file cites is still served by one; from a `git archive` copy and under GitHub Actions it says it
skipped. Everything else is an explicit lane. The decision table:

| You touched… | Run before pushing | What catches you if you don't |
|---|---|---|
| anything at all | `make check` | CI, identically |
| `pkg/api` | `make generate` then `make check` | `api-freeze` (stale table), `api-deps` (imports) |
| `go.mod` — a dependency bump, or a new import | `make vulncheck`: govulncheck over the module, from the `x/vuln` the tool block pins, against the live vulnerability database; it fails only on a vulnerability the module's own code reaches and reports the rest | the `govulncheck` workflow, on the push and the pull request — and on weekday mornings for the CVE disclosed after the bump, which is why it is not in `make check` |
| added or removed a package under `internal/` | a row in `docs/architecture.md`'s build-unit table, then `make check` | `conventions` |
| a doc that cites a commit, branch or tag | `make doc-refs`; a record's dead reference gets a row in `docs/internal/README.md`'s dead-reference table, never an edit to the record | `doc-refs`, in `make check`, in a checkout and not in CI |
| a pull request's body | `python3 hack/prbody/prbody.py body.md` before `gh pr create --body-file body.md` | nothing yet: a PR does not exist when `make check` runs, and CI is off until the Actions quota resets |
| a golden's expected bytes | `make golden PKG=./internal/<pkg> RUN=<Test>`, review the diff | the golden diff in `make check` |
| box/fragment layout in `packager` | `make oracle-check` (needs Docker) | oracle drift vs GPAC + Shaka — nightly, or a reviewer |
| the committed captures' derivation (`internal/channel/gen.go`) | `make fixtures` + `make fixtures-check` (needs ffmpeg) | `fixtures-check`, manual cadence |
| concurrency, goroutine lifecycles | `make race` | the nightly `race` job |
| added a `Fuzz*` target | nothing — `make fuzz-targets` enumerates via `go test -list` | the nightly matrix discovers it automatically |
| timing, channel, store, or anything playback-visible | the relevant live lane: `make live RUN=<Test>`, `make live-player` | nothing hermetic — this is the class of defect the unit suite cannot see |
| HLS manifest shape | `make conformance` against a running ladder (macOS) | `make macos-check`, which exits nonzero on a measured MUST — and, if nobody runs that either, the finding later and publicly |
| DASH manifest shape | `make dashif-check` (needs Docker), then commit the evidence it rewrites | `make check` — a committed `*.mpd.golden` with no DASH-IF verdict for the bytes it holds now fails `conformance-verdict-check`; the validator run itself is nightly |
| the AAC silence frames under `internal/slate/silence/` | `make silence` then `make check` | `silence-check`, in `make check` |
| the AC-3/E-AC-3 silence frames beside them | `make dolby-silence` then `make dolby-silence-check` (needs ffmpeg) | `dolby-silence-check`, in the `fixtures-check` tier and **not** in `make check` — unlike the AAC frames these come out of an encoder, so the derivation is reproducible without being hermetic |
| `internal/slate`'s generated bytes | `make golden PKG=./internal/slate`, review the diff | the golden diff in `make check` — a changed slate byte is a changed regeneration, and a byte-identity gate in Milestone HA |
| a template under `hack/live/` | `make check` | `TestEveryLiveTemplateRendersToAValidConfiguration`, hermetically |
| the fill, the loss detector, the deadline backstop, or a renderer's frontier | **the whole of `make live`**, not one scenario | nothing hermetic: a green `make check` says nothing about the live suite, and a full run finds what a `RUN=` of the aimed-at scenario passes over |
| an ingest reader, a door, or anything a sender's habits reach — a restart's timestamps, which track arrives first, what a connect carries | `make live-senders` (needs GStreamer and tsduck; ~2 h): the transport matrix over ffmpeg, GStreamer and tsduck, with the loss and encoder-restart cells ×`LIVE_SENDER_REPEATS` (10). `LIVE_SENDERS=ffmpeg,gstreamer` narrows it, `RUN=` picks a scenario | nothing — plain `make live` runs the matrix with ffmpeg alone, and every RTP lane but the matrix's is fed by tsfeed, which keeps counting its sequence across a loop and so cannot see what a real sender's restart does to it |
| filler under sustained churn | `make filler-soak FILLER_SOAK_SECONDS=1200` (7200 is the criterion) | nothing — the soak is the only lane that counts spans against cycles |
| two nodes' byte identity under one CMAF-Ingest encoder | `make contribution-soak CONTRIBUTION_SOAK_SECONDS=1800` (1800 is the criterion) | nothing, and it is not the release gate: it is HA-7's clear-text precursor (listed segments compared by SHA-256 on `cmaf-ingest-tfdt`); the gate itself, a frozen-time media-box diff (PKG-15) in CI plus soak, is Milestone HA's |
| a channel's cost, admission, or anything that scales per channel | `make scale-load` (~10 min), and `make scale-soak SCALE_SOAK_SECONDS=1800` for growth | nothing — `make check` never starts twenty channels |
| a **transport's** per-input cost — a new door, a reader's buffering, anything that changes what one input holds | `make calibrate-weights CALIBRATE_TRANSPORT=<t> CALIBRATE_CHANNELS=<n>`, one arm at a time on an otherwise idle machine, then the slope between two channel counts | nothing — the per-input terms in `internal/hub/cost.go` are numbers from a sitting, and a transport whose cost moved reads as a budget that no longer prices what it admits |
| a listener's TLS: the `#TLS` block, `bind`'s wrap, or anything under `internal/output`'s acme path | `make tls-acme-live` (needs `pebble` on `PATH` — `go install github.com/letsencrypt/pebble/v2/cmd/pebble@latest`; the lane starts it and fails by name if it is missing) | nothing — `make check` is hermetic and never completes an ACME exchange, so the whole obtain/renew path is invisible to it. The hermetic tests in `internal/output/tlsmetrics_test.go` cover the metric wiring and the `GetCertificate` wrapper, and nothing else covers the exchange |

Four traps worth stating twice. `make golden` **fails by design** — the run that rewrote
expectations proves nothing; review the diff, then run `make test`. **Never run two live lanes in
one worktree** — each lane's `build` prerequisite rebuilds `./fluxpackr` underneath the other's
running node. **A green `make check` says nothing about `make live`** — the live suite is
deliberately outside the gate, so a change to anything in the table's live rows owes a full
`make live` run before it is called done, not a `RUN=` of the scenario it was aimed at. And **a
`make live` that hits its deadline leaves the machine dirty**: go test panics the test binary at a
deadline, running no `t.Cleanup`, so every ffmpeg, tsfeed, legrelay and cmafposter the scenarios
started is orphaned onto the machine. A run that ends in `panic: test timed out` needs the machine
swept — `ps -Ao pid,comm` for `ffmpeg`, `fluxpackr`, `cmafposter`, `tsfeed` and the test binary —
before it is run again, and the numbers from any lane that followed it are suspect.

## 5. Tool versions

The coordinates the gates and probes run with. The Go libraries are pinned by `go.mod` and move
only by a deliberate bump. The Go toolchain is a *floor* in `go.mod` rather than a pin, so its row
states both numbers. The rest are recorded here because nothing in the build fails when they drift.

| Tool | Version | Used for |
|---|---|---|
| Go | floor `go1.26.10` (the patch that fixes the stdlib CVEs `make vulncheck` reached under `go1.26.6` and `go1.26.9`), `go1.27.3` in fact | the toolchain; `go.mod` states a floor, not a pin — see below |
| `mediastreamvalidator` | **1.24.5 (686.23b-241115)** | the HLS gate, `make conformance` |
| GPAC MP4Box | `26.08-DEV-rev42-g2fd5a06ab-master`, image `gpac/ubuntu@sha256:1788b73c…0151a07` | the CMAF oracle, digest-pinned; the build string is what the container reports and what a bug report needs, since the digest says nothing to a person |
| Shaka Packager | v3.9.3 (`0a8ba4f`), image `google/shaka-packager@sha256:3cc287d8…de897e9` | init/decoder-config oracle, digest-pinned |
| DASH-IF Conformance | v2.4.1 (`4f818a06…d938f`), source archive SHA-256 `e59116c1…abc90` | offline MPD schema + Schematron gate |
| Docker | 24.0.2 | runs the oracle and DASH-IF lanes; never in `make check` |
| ffmpeg / ffprobe | 9.0.1 | test feeds and byte probes; commands in `docs/internal/ffmpeg-references.md` |
| Google Chrome | 141, and 151 for the last two sessions | Playwright-driven player runs |
| Playwright | 1.61.0 (node) | player automation |
| hls.js | 1.5.20 | pinned in `hack/player/index.html` |
| dash.js | 4.7.4 | pinned in `hack/player/index.html`, and in `hack/fieldtrial/portal.html`, which loads it from jsDelivr with the SRI hash of the npm-locked file |
| `mp4ff` | v0.61.0 | writes the boxes **and** reads them back in the manual probes, and derives the `ftyp`/`styp` brands; NFR-10's floor |
| `hi264` | v0.12.1 | the AVC slate: an IDR coded against the live SPS/PPS, P_Skip runs, the burnt-in text overlay (`internal/slate/avc.go`, `repeat.go`) |
| `hi265` | v0.6.1 | the HEVC slate. Pinned before a backend imports it, so the surface it is planned against is asserted at compile time in `internal/slate/hi265floor_test.go`; it codes a P-skip against a weighted-prediction PPS (#111), and it has no text overlay of its own (GEN-5 composes one from `hi264/pkg/yuv`) |
| `dash-mpd` | v0.17.0 | MPD rendering |
| `hls-m3u8` | v0.6.5 | playlist rendering |
| `gots` | v3.0.1 | TS demux |
| fluxpackr workflow plugin | 1.1.0 | the `/fluxpackr:*` Claude Code skills that plan, build and review work here; a private repository, installed as its README says |

**The Go row is a floor and an observation, not a pin.** Under the default `GOTOOLCHAIN=auto` Go
runs a newer *installed* toolchain as-is, so the toolchain a `make check` ran under is a property of
the machine unless `GOTOOLCHAIN` names one; pinning it has CI consequences, so it is recorded here
as a recommendation.

**The GPAC and Shaka images are pinned by digest, not by tag.** An oracle whose coordinate can move
can agree with us for a reason neither of us chose; drift enters only through a deliberate digest
bump, and the nightly lane regenerates and diffs so a changed answer fails rather than silently
rewriting the expectation.

**DASH-IF is a reproducible source build, not an unpinned local image.** The upstream v2.4.1 GHCR
package is not anonymously readable, so `hack/conformance/dashif.Dockerfile` builds the pinned
commit from a checksum-verified archive on a digest-pinned base, and validation runs with
`--network=none`.

**One outcome this validator cannot render, and the lane says so rather than going red.** DASH-IF
v2.4.1 reads an `xs:duration` at one-second resolution, so the `PT0.5S` a 2 s grid announces around
a Configuration handover reads as zero and no `LiveMPD` module runs; `dashif.py` drops that one
outcome for such documents and records the reason against the document. Every other document must
still carry all eight.

## 6. Test conventions

Each rule says whether a machine or a reviewer enforces it: a red build is cheap and immediate, a
review comment arrives after you have written the code.

**Test names are sentences about behavior** (*review*).
`TestAResolutionChangeKeepsBothProtocolsContinuous`, not `TestReconfigure` — a failing name in CI
output should itself say what broke. This is the norm going forward; don't rename passing tests
solely for style.

**Every test file is mirror, concern, or helper-only** (*review*). **Mirror** — the basename
matches a production file in the same package; **concern** — runnable tests, no matching production
file; **helper-only** — shared setup with no test of its own. A header — the first standalone
comment block after the imports — is required for every concern file, every helper-only file, a
mirror file at or above 500 lines, and any file sharing a `_test.go` basename with another package,
whose header must name every sibling package path. `**/testdata/**` is out of scope, the same way
it is for `go build`.

**Golden files go through `internal/testgolden`** (*review*). `testgolden.Assert(t, name, got)`
compares against `testdata/<TestName>/<name>.golden` — the path follows `t.Name()`, so a renamed
test moves its own fixtures — and `testgolden.RunCases` runs table-of-fixtures layouts. Never a
private `os.ReadFile`/`bytes.Equal` pair. `make golden PKG=… RUN=…` rewrites one test's fixtures
and **fails by design** so the diff gets reviewed; `make fixtures` rederives the generator-owned
captures under `internal/channel/testdata/`. The one sanctioned bypass of the harness is
`internal/demux/capture_test.go`, for the reasons its own comment states; a second file wanting the
same bypass means the harness is missing a feature, not that a precedent exists.

**Manifest tests pin view time** (*machine*: the golden diff in `make check`). Renderers are pure
functions; a golden that depends on an instant passes `?nowMS` explicitly. Production code never
reads a clock outside `timing.Clock`, and `api.ManifestInput` has no clock field — there is
deliberately no way for a request to move a grid.

**No blind sleeps in live scenarios** (*review*). `Harness.WaitFor` polls a product fact — a
metric, a parsed playlist, a state — on a 100 ms cadence. A fixed sleep as evidence converts "is
the fact true" into "was the machine fast enough", and will be rejected in review.

**Fixtures carry claims** (*review*, and *machine* for the bookkeeping: `internal/live`'s
`TestEveryFixtureClaimHasAMatrixRowAndAProvingTest`, in `make check`). A fixture monoculture keeps
the hermetic suite green while live feeds, real browsers and Apple's validator find the actual
defects. Before committing a fixture, ask what it makes true by accident, which fixture or mutator
disagrees with each accidental property, which property is live-only and which lane owns it, which
external observer could disagree with our parser, and which fixture disagrees with "the next unit
lands in the same position" — every in-position damage shape owes a cross-boundary twin. An
adversarial property a fixture proves gets a `// Fixture claim: <id>.` marker on the proving test
(`# Fixture claim:` in Python); the claim-to-capture-to-incident table is
`docs/internal/ffmpeg-references.md`'s fixture diversity matrix, and the gate holds the two against
each other in both directions. A third check, `TestEveryCommittedCaptureCarriesAFixtureClaim`,
holds each committed `testdata/*.ts` capture to a row that names it.

**Assert the kind, not the configuration** (*review*). A scenario that matches on a configured
value measures nothing the day the value's default moves, and reads its own silence as its finding
being fixed: a lane that filtered for `"policy":"short"` stopped selecting any row when the default
moved to `pad`. Select on the kind of thing — every `segment.concealed` row, whatever covered it —
and assert the policy separately if the policy is the subject. The same holds for a quiet-counter
lane: it names which counter must move, never "any of N moved" (#223).

**A rate-limited announcer gets a scripted-clock test** (*review*). Any line, metric or alarm that
suppresses repeats owes a test that advances a `timing.ScriptedClock` across the suppression window
and counts what came out either side of it, including the folded count the later line carries.
`internal/channel/stages_test.go`'s `TestARecurringRefusalIsAnnouncedAgainWithItsCount` is the
template; without one, a line per track for the life of the process makes a soak's true count
unrecoverable.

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

**A cadence is scripted, and the barrier is the consumer's own receive** (*review*; `make race`
under load finds the violations). A stage that runs on a cadence takes a `timing.Scheduler` and asks
it for a `Ticker`; a test drives it with `ScriptedClock.Advance` in the stage's own poll step and
then waits on `ScriptedClock.SettleTicks`, never on a sleep. `PendingTicks` is the weaker fact — the
tick was *received* — and `SettleTicks` the one an assertion needs: the poll is *over*.
`internal/channel/starvation_test.go`'s `awaitPoll` is the shape to copy. The difference is a test
green on a quiet machine and red under load, because a tick had been taken but not acted on when
the clock moved again; a green `make race` on an idle machine is not evidence against this class.

**Live scenarios assert relations, not constants** (*review*). The switchover criterion is written
in units of the grid and the schema derives `lossTimeout` from the grid, so a scenario waits 2·d and
never `4s`: a literal would pin a constant the schema is free to stop deriving. The same rule puts
every fill assertion on the instant the harness closed the tap, not on the channel's own `DEGRADED`
edge — a timeout measured against a number the same detector produced hides the presence threshold
entirely.

**Land a timed signal off the producer, never off a playlist** (*review*). An LL-HLS playlist lists
the position being **written**, so its live edge is an advertisement with two independent lags in
front of it; `internal/live`'s `requireTheLiveEdgeJustTurned` reads that edge and is the only
instrument that carries a grid **number** — use it to *name* a position, never to land in one. To
land in one, read the producer's own event: `fluxpackr_segments_produced_total{channel,track}`
moves in `internal/packager`'s `closeSegment`, at the instant the packager closed the position it
was writing. `requireThePackagerJustClosedAPosition` (`internal/live/drain_live_test.go`) is that
wait, and the shape is the part to copy: it polls at 10 ms and **discards a completion it noticed
late**, so a caller gets a landing inside a stated bound or a `t.Fatal`. The byte-identity lanes are
the rule's second instance: `sharedPositions` (`internal/live/srt_live_test.go`) leaves each side's
newest listed entry out of the comparison, because it is the one the packager may still be writing.

**Two arms through one observer** (*review*). A scenario that asserts an absence — no gap taken
back, no flap — runs a second arm through the same observer with the opposite expectation (ten flips
against zero, one span against zero), so an observer that always sees nothing fails the second arm
and one that always sees something fails the first. That is a mutation test by construction, and it
is why the gap and flap lanes need no separate mutation. When it is a *third* arm that finds the
defect, the test should say so.

**A test origin carries the production seams** (*review*). A test origin built without a slate
generator leaves the regeneration path unexercised, and a regenerated position behind an
`EXT-X-GAP` is then invisible to `make check` until `make live` finds it. Build a test's delivery
edge through the wiring function the composition root uses — `cmd/fluxpackr`'s `newOrigin`, which
is a function for exactly this reason — and hand it the run's own generator.

**A feeder must be able to produce the change the lane names** (*review*). Before building a lane
around a mid-stream format change, establish that the feeder can put that change on the wire *by the
carriage the lane claims to measure*. `ffmpeg` cannot drive an eRTMP adoption lane: its RTMP output
writes the sequence header at connect and never re-announces it mid-stream — and a lane fed by it
would pass anyway, because x265 repeats its headers at each IDR and the FLV muxer keeps them, so the
Configuration would open on the **in-band** copy. The lane that does measure that door is
`internal/live/ertmpadoption_live_test.go`: a publisher of this repository's own, announcing by a
mid-publish `VideoExSequenceStart` and putting a parameter set in **no** access unit.

**A timing fix keeps its own row, and the oracle gathers it** (*machine*: `make test`). The timing
oracle (#1256) holds laws over shapes from `internal/testsupport/timingshapes`: 1b, 2, 5 and 6 and
monotonic in `internal/timing/oracle_test.go`, beside the cut rule's bound; 3 and 7 in
`internal/packager/identity_test.go`; 8 in `internal/hls/extinf_law_test.go`. Laws 1a and 4, which
count lost positions, wait on #1480: their count cannot yet see a track that stops being placed.
`make test` draws 1,000 shapes per law from a fixed seed, which the run logs; `ORACLE_SEED=<n>`
replays another draw, and `make test ORACLE_SHAPES=100000` is the switch: 100,000 shapes per law and
the bound's 122,353 shapes, with no test timeout, run before a timing behaviour change merges, its
counts in the PR body. A law's domain is read off the shape's inputs, never off the run: laws 1b, 5
and 8, which judge loss and sync, hold on what the input contract covers (the user guide's "Input
requirements"; `timingshapes.Feed.Outside`), and laws 2, 3, 6 and 7 and monotonic, which judge the
output's form, on every input (#1256, 2026-10-29). The fuzz declares the frame rate, so an
undeclared rate reaches rate detection only on #1467's named shapes. A fixer proves its fix with a
named row in its own test file, adds the row's shape to `timingshapes.Named` and lists the row in
`oracleNamedRows`, so every law whose domain holds it runs over it. The defects the oracle found
inside a domain are its expected-red list, `timingshapes.ExpectedRed`, which every law's package
reads: #1451 under law 8, #1470 under law 5, #1477 under law 7 and #1482 under law 2. Each class is
its open issue and an input predicate for its shapes, held, for a law over packaged output, under
the one policy its issue names where it names one (#1477's `splice`). For each law it records, for
the named shapes and the default seed's 1,000 and 100,000 draws, exactly what the law found broken
on them: how many were red, how many violations (each a map gap, chain break, missing Boundary or
EXTINF on one track) and a digest of them. Any move fails the law, so a fix rewrites or removes the
class's entry in the same PR, and a worse break inside a member, or one traded between members, is
a regression; another seed holds only that nothing outside every class is red.

## 7. Debugging playbook

- **Is the channel alive?** `curl -s localhost:8080/api/streams | jq`, then
  `fluxpackr_segment_freshness_seconds` and `fluxpackr_channel_state` on `/metrics`. Freshness
  climbing while requests look green is the exact failure the metric exists for.
- **Encoder-side suspicion:** `fluxpackr_reanchors_total` (restarts), `fluxpackr_pts_implausible_total`
  (broken timestamps), `fluxpackr_track_missing` (a ladder leg gone).
- **Node-side loss:** `fluxpackr_units_unanchorable_total` — media whose timestamps corroborate each
  other and that this node dropped anyway, because the track could neither break the channel anchor
  nor be given a map of its own. It reads the opposite way from the counter above it.
- **A live test failed:** its evidence is already persisted under
  `/tmp/fluxpackr-live/<TestName>-<timestamp>/` — node log, feed log, probes — written *before*
  cleanup. Read that before re-running.
- **A known finding needs reproducing:** the `*-diagnose` targets (`live-diagnose`,
  `player-diagnose`, `live-player-diagnose`) run with the *expected* verdict as the success
  condition, so a known-failing scenario that silently starts passing fails loudly.
- **Byte-level doubt:** `hack/inspect/mp4.sh` dumps box trees; `docs/internal/ffmpeg-references.md`
  has the exact probe commands and every feed recipe. For "is it us or the external readers",
  `make oracle` regenerates GPAC and Shaka readings; for MPD semantics, `make dashif-check` runs
  offline.
- **Hostile-input behavior:** `hack/tsfeed/tsfeed.py` replays a capture over UDP or RTP with a
  seeded corruption plan; the channel must degrade, never restart. `make live-corruption-soak` is
  the duration-scaled malformed-stream lane; the RTP live test covers sequence loss and reordering.
- **A goroutine leak:** wrap the scenario with `internal/testsupport`'s checker — it carries
  per-package settle rules and a diagnosis sentence; don't hand-roll a count comparison.
- **Startup fails within ~10 s:** almost always the feed-first rule — the channel's start deadline
  fired before media arrived. Start the feed, confirm frames, then the node. The exception is a
  channel that declared `frameRate`, every video track's `resolution` and every audio track's
  `channels`: it opens on slate and has no start deadline. A channel that declared *some* of that
  fails at load, naming the leaf that would complete it.
- **Is the channel on slate, and since when?** `fluxpackr_channel_state{state="FILLER"}` for the
  whole channel, `fluxpackr_segments_filled_total` per track for the partial case, and the
  `filler.opened` / `filler.closed` rows for the history — `grep 'msg="timeline event"' | grep
  type=filler` on the node log when no adapter is attached. `at=` on the row is the grid boundary
  the span starts at, earlier than the log line's own timestamp by up to a loss timeout, deliberately.
- **`segments_missed_deadline_total` moved by exactly one per track during an outage, then
  stopped.** That is the feature, with its one sharp edge: the position the loss landed in holds
  real media up to the cut, so the fill cannot write it, and the deadline backstop completes it
  short and counts it. Every position after it is filled before the backstop can reach it. The
  counter means "what the filler could not cover"; an outage signal wants `segments_filled_total`.
- **An `EXT-X-GAP` over bytes the origin serves, or a gap that disappears between two polls.** The
  backstop's grace, both renderers' frontiers and the fill's backfill bound must be one number, and
  that number is `timing.DeadlineGraceSegments`; a fifth reader with its own copy is how it recurs.
  `internal/channel/gap_test.go` asserts all three faces at three loss timeouts.
- **A regenerated filler position differs from the live one.** No byte is excused (the `mfhd`
  sequence number is a function of the grid position, #16). Any byte that differs is either a
  determinism bug in `internal/slate` — start with `TestSlateIsAPureFunctionOfItsArguments`'s golden — or a `SlateSpan` rebuilt wrongly
  from the timeline in `internal/output/filler.go`.
- **A filler span 404s after it left the ring.** The origin regenerates only through the
  `SlateSource` the composition root hands it, and only with the generator instance the channel
  filled with (`channel.Slates`). `cmd/fluxpackr`'s `newOrigin` is the wiring.
- **A concealed segment is not a filler span.** A `segment.concealed` row marks a position whose
  media stopped short on a live channel (GEN-8), and that position is archived whole;
  `filler.opened` marks dead air the generator served, and nothing is archived. One showing up as
  the other is a bug in whichever writer produced it.
- **Players stall while `channel_state` never left `LIVE` and the timeline shows no span.** Read
  the `segment.concealed` rows and the `policy` on each. Under `gopPolicy: "short"` a flapping link
  conceals every position short and the stall is the hole between one short segment and the next —
  which is why `short` is not the default. Under the default `pad` a stall here means a *lost head*:
  `pad` has no picture from that position to hold, so the position is `EXT-X-GAP`; `gopPolicy:
  "splice"` is the configuration answer. A video segment that starts on a non-sync frame is a
  packager bug — the lost-head rule in `internal/packager/gop.go`.
- **A `-race` flake in `internal/channel` whose message reads like a stall or a half-applied
  document:** the tick barrier. See the cadence convention in section 6; the fix is `SettleTicks`,
  never a longer sleep.

---

## 8. Mechanisms the user guide points at

`docs/user-guide.md` states what an operator configures and what they would see. This section is the
other half of those answers: why each mechanism has the shape it has, and what the code actually
writes. The guide links here by number, so the numbering is part of the contract.

### 8.1 Why the I-frame track is derived rather than configured

There is no field for the trick-mode track because there is no decision to make. Its segment at each
grid position holds that position's first picture — a keyframe, because the segmenter already
guarantees every segment opens on an IDR — and nothing else. Anything configurable about it would be
a way to make it disagree with the ladder it is derived from.

**It carries no `AVERAGE-BANDWIDTH`.** That attribute is the *average* segment bit rate rather than
a ceiling, and a multivariant playlist is read once at startup — so the only figure the origin could
state is the mean of the first segment or two, kept for the rest of the session, and one keyframe
per position is too noisy a sample for that frozen mean to stay honest. `BANDWIDTH` is an upper
bound, so it stays honest for the session and is the number a player scrubbing needs.

**It raises no freshness series, no filled counter and no state of its own.** A derived track is not
a track a viewer plays end to end, so a channel's health stays decided by the renditions the operator
declared. Its playlist renders from the parent's timeline rows, which is why the two documents can
never disagree about which positions exist.

**There is no DASH trick-mode AdaptationSet.** DASH's signalling for this is a different mechanism,
and publishing a rung that decodes as one picture every two seconds would be worse than publishing
nothing.

### 8.2 Why colour is read from the bitstream and never configured

An operator who could type a transfer function into a configuration file could type the wrong one,
and a player tone mapping against a declaration its own decoder disagrees with is worse off than one
told nothing. So the CICP triplet, the `colr` box and `VIDEO-RANGE` are integers copied out of the
encoder's VUI into the two places a player looks for them. Nothing here reads a pixel: this is not
tone mapping and not a colour conversion.

**The asymmetry between the two manifests is deliberate.** HLS enumerates three ranges and SDR is one
of them, so a variant can state the SDR case honestly. DASH has no "unspecified" descriptor and no
SDR default, so a stream that described no colour gets no descriptors at all rather than three saying
"unknown".

**`VIDEO-RANGE` is written even on an all-SDR ladder**, where the HLS Authoring Specification only
permits it rather than requiring it, because a variant with no `VIDEO-RANGE` leaves a player
inferring one.

### 8.3 Why an HDR deployment is two channels

Safari refuses to decode PQ on an SDR display rather than tone-mapping it, and the refusal is a
decision about the display, not a fault in the stream: the same channel plays on an HDR screen and
reports `MEDIA_ERR_DECODE` on an sRGB one. The capability APIs cannot make that decision and answer
confidently anyway — `MediaCapabilities.decodingInfo` and `canPlayType` describe the decoder, which
is display-independent. Authoring 9.16 is met unconditionally because the packager writes
`VIDEO-RANGE` on every video variant; 1.24's "SDR streams MUST be provided" is the half that has to
come from an encoder, and a mixed ladder would be a poor answer to it even if the MPD could express
one. `docs/internal/archive/m3-codecs-hdr-verification.md` carries the run.

### 8.4 The fill's two thresholds, the backstop and the seam

**Why a raised `lossTimeout` opens a band of gaps.** The deadline backstop rules a position missing
once the clock is two positions past it, and the fill will not write below what the backstop has
already judged. Those two rules meeting at one number is what stops a gap ever being advertised over
bytes the origin serves — so a timeout longer than the backstop's grace hands the positions in
between to the backstop before the fill is entitled to them. At the derived default of 2·d the band
is empty. Issue #25 carries the fix that would remove the edge.

**And why a lowered one does not.** A re-anchor is pinned to the first video IDR after the break
(ADR-0002) and audio needs no random-access point to resume, so the audio arriving through that wait
maps below the new anchor and is dropped, and the track is then further behind the live edge than
the outage put it. `fillBacklog` is therefore the backstop's frontier alone, not the timeout's reach.

A position's mark never changes once it is listed: whichever producer moves above a position nobody
has ruled on records the missing span before its own first chunk lands, so no playlist can list a
position whose fate is undecided.

**What `hysteresis` is applied to.** It is the minimum spacing between one track's transitions in
either direction, measured from the last transition rather than from the last packet. A return
shorter than the window does not end a fill and does not start a second span, and a frame the demux
held across the cut cannot end one either, because it carries a pre-cut arrival stamp.

**Where the slate ends and the feed begins.** The tick fills up to the position the clock is in,
while returning media lands at the position its own timestamps map to — later than the clock by the
anchor's snap residual, up to one d — so on every recovery the fill has already reached the position
the feed comes back into. Media for a position the fill wrote is dropped, and the live run begins at
the first position the fill did not write; from the first returning unit on, the generator writes
only the positions the feed skips.

Both thresholds are evaluated on the tick the packager already runs twice per segment. There is no
timer and no separate goroutine, which is why every threshold is exercised against a scripted clock
rather than by sleeping.

**What the silence clause measures, and the lead that is not silence.** A live channel's anchoring
stage is a delay line: it holds every placed unit until the wall clock reaches the grid position it
landed on (`timing.StageOptions.PaceToArrival`, bounded at thirty seconds of lead), so an encoder's
opening burst is published at the rate it plays. That lead is fixed for the Interval and sits
between the two readings the silence clause compares — the unit's *arrival* stamp and the instant
the packager accepted it — so the clause asks both: nothing accepted for this track since the
previous poll, *and* the last accepted unit older than the threshold. Two polls is `d`, which is
`starvationThreshold`'s promise; the lead is also why `segment_freshness_seconds` settles at a small
non-zero value on a live channel.

"Within one segment duration of a dead input" is measured from the last media the channel
*accepted*, which on a paced channel is the last arrival plus the feed's lead and the stage's own
`lostAfter`, and not from the input's last arrival. Presence's timing is unchanged. The restart lane
derives its wait from those terms (`timing.LostAfter`, `internal/timing/lostafter.go`; #1081, #1083)
instead of a constant.

**`SourceLost` is authoritative where a transport can see one.** GEN-7 and MEDIA-2 specify that it
drives the switchover directly, since a closed socket is a fact rather than an inference: an
event-bearing loss opens filler without waiting out `lossTimeout`. On UDP and RTP it almost never
fires — they are connectionless, so a sender that goes away produces no read error and no `the
input went away; rebinding` line — which is why the guide tells an operator to expect the full
timeout there; on the three contribution transports it is the ordinary path.

### 8.5 Cold start: what "matching" means, and the HEVC measurements

**Matching is the init-defining fields agreeing, not the parameter-set bytes.** A Configuration keyed
on the bytes turns every re-emission into a boundary, and no ordinary encoder writes this build's
sets, so adoption without a boundary would be unreachable for video by construction. It is keyed on
the fields (`internal/channel/generation.go`): the sample entry and codec string, the resolution, the
chroma format and bit depths, the colour description, and for audio the sampling rate and channel
count — so an encoder that re-emits its sets with a different bitrate in the SPS VUI is absorbed.
Agreeing fields are not enough on their own: `absorbs` also requires `sameSliceShape`, every SPS
field a slice is parsed or reconstructed with and the PPS whole, for AVC when the opening sample
carries no sets of its own and for HEVC always, since the demux strips an HEVC sample's sets on
every transport stream. The VUI is left out, which is where a bitrate lands.

The cold-start join is still a boundary, and the reason is the one thing a field comparison cannot
absorb: slate is coded AVC **Baseline** and x264 defaults to **High**, which is a difference in
`profile_idc`, which is a difference in the codec string, which is a field a decoder is selected by.

The frame rate is compared too, and from the **grid** rather than from the records — an SPS's own
rate is optional, often absent, and behind a VUI flag nothing here reads. A contradiction is logged
once with both rates written as exact ratios, and the declaration is kept.

**Weighted prediction, which was a condition until hi265 v0.6.0.** x265 enables weighted prediction
from the `veryfast` preset upward, so ffmpeg's own default `medium` has it set and only `ultrafast`
escapes; a P slice in such a stream owes a `pred_weight_table` (ISO/IEC 23008-2 7.3.6.1). hi265
v0.5.0 wrote none, so it coded no P-skip and there was no filler run without `weightp=0`; v0.6.0
writes it, and such a feed fills like any other (#111). The live harness now pins `weightp=1` on
libx265, so the HEVC lanes exercise exactly that P-skip.

**The picture after the join.** hi265's pattern encoder draws one flat colour per 16-sample coding
tree block, and x265 writes 64-sample blocks at every preset, so the bars and the overlay are
reachable only against hi265's own synthesised sets; after a real encoder joins, a filler segment
decodes to flat mid-grey (AD-3).

**The level ceiling is advisory.** hi265 writes `general_level_idc = 90` — Level 3.0 — at every
size and every rate, where hi264 computes one. Level 3.0 carries 983,040 luma samples per picture
and 33,177,600 per second (ISO/IEC 23008-2 A.4.1, Table A.6), so 1280x720p25 fits and 1920x1080 and
1280x720p50 do not.

The parameter sets either side of a join, and the measurements behind all of the above, are in
`docs/internal/archive/m3-codecs-hdr-verification.md`.

### 8.6 `gopPolicy`: what triggers it, and what each policy codes

**What triggers it.** A missing reference frame, a partial GOP and a PTS gap all reach the packager as
the same fact: a decode timeline that steps over a frame that never arrived. The test is one whole
frame — a step at least twice the last measured frame duration, compared against what this track has
actually been delivering rather than against a nominal rate, so ordinary drift is never mistaken for a
hole.

**What happens first, whatever the policy.** The media stops where the damage is. Everything the
ingest still has for that position is dropped, because every frame after the hole references a picture
the hole removed. That costs the rest of one position and is bounded by it: the next position opens on
its own first unit, with its own number, through the ordinary path.

**The lost-head rule.** The packager never opens a segment on a non-sync unit. Opening one publishes
undecodable frames ahead of the slate's IDR, a hole at every boundary, and a stalled player.

**Why the default covers the position rather than admitting the shortfall.** The grid puts position N
at `[d·N, d·(N+1))` and the next position's `tfdt` at `d·(N+1)` however little media this one holds,
so a position covered to a quarter second leaves a hole that neither manifest view can state.
Advertising the honest quarter second contradicts the timeline the segments are laid on — a player
that follows `EXTINF` seeks to `.25` and finds media at `2.0` — and advertising the nominal two
seconds lies about the media instead; Apple's validator names both as MUST failures, and DASH's
`$Number$` template cannot express either. `"short"` remains the right answer where an archive must
hold only what arrived; it is not conformant on this grid, and choosing it is choosing that.

**What `pad` codes.** Not a byte-for-byte repeat of the last frame, which could not work: an AVC frame
repeated verbatim is a second coded picture carrying the encoder's own frame number, which a decoder
is entitled to reject. What is coded instead is a run of P_Skip frames continuing the real stream's
numbering. AAC is simpler — a frame is independently decodable and carries no counter, so the last one
repeated is honestly "the same sound again". **What `splice` codes:** a run from the same slate
generator the switchover uses, opening on an IDR rather than resuming at whichever P_Skip happens to
sit at that offset, so the tail decodes on its own. The overlay clock reads at its start value for
every splice, because nothing is elapsing.

**The row's semantics.** `shortfall` is how much of the position the real media did not cover — the
tail it stopped before and the head it opened late on, together; under `pad` and `splice` the tail was
then covered, and the row still reports what the encoder failed to send rather than what replaced it.
The row is appended once the archive has accepted the completion, so it never describes bytes the
origin does not serve. The trailing partial segment at a Configuration boundary is recorded the same
way. A position that received nothing at all is not concealed — there is nothing to continue, and
the missing-segment backstop records it as it records any other.

### 8.7 Slate scope: why the matching is exact

**A Dolby record has to match in every field** because all of it is stated once in the init that the
live media and the slate share: a frame at a different `bit_rate_code` is a different number of bytes
at the same rate, and a frame at a different `acmod` or `lfeon` carries a different set of channels
than the init describes. Either one is a fragment the player's decoder was not told to expect. AAC is
different — a silent AAC-LC frame of the right channel count is decodable silence for any AAC-LC
stream — so the channel count is the whole question there. Adding a Dolby shape is a row in
`internal/slate/gen_dolby.go` and a committed frame beside it (`make dolby-silence` derives one from
the local ffmpeg's `ac3` / `eac3` encoders), and no change to the matching.

**Why AVC slate carries no picture-timing SEI.** H.264 puts the clock in `pic_timing`, which a decoder
may only read when the sequence parameter set's VUI promised it — and the live encoder's sets are the
ones a filled segment shares (GEN-4), so this packager cannot add the promise. hi264 v0.11.0 (tagged
2026-10-09) now builds the message, `encode.GeneratePicTimingSEI`, but the promise is still the
encoder's to make. HEVC has no such
prerequisite: every generated picture carries a Time Code SEI (payload type 136, ISO/IEC 23008-2
D.2.27), the segment's IDR and each of the skipped frames behind it.

### 8.8 The grid is arithmetic, so it comes back identical

`docs/user-guide.md`'s restart section states what an operator plans a deploy around; §8.8 to §8.11
are the mechanism under it — why the grid needs no storage, what the volume remembers, what the two
manifests can say about a hole, and which of it changes under HA.

`availabilityStartTime` is not a value the node computes at startup and remembers. It is the Unix
epoch, which is where the grid counts from (TIME-1), so every manifest this build has ever published
carries the same attribute, byte for byte:

```xml
availabilityStartTime="1970-01-01T00:00:00Z"
```

Segment numbering follows from the same origin: segment `N` covers `[d·N, d·(N+1))` measured from
that epoch, so the number a restarted node publishes is `floor(now / d)` and nothing else —
continuing the sequence the process before it was publishing, because both processes were reading
the same clock against the same grid rather than handing a counter between them. That is why the
interesting assertion is on **bytes and not on values**: `1970-01-01T00:00:00.000Z` and
`1970-01-01T00:00:00Z` have not agreed on anything a CDN can cache or a byte-identity gate can pass,
so the restart lane compares the raw `availabilityStartTime="…"` substring lifted out of the two
documents.

### 8.9 The DVR window is memory, so it comes back empty

Everything a player can seek back into lives in the node's RAM ring, and a process that exits takes
it with it. With no `segdir` configured that is the whole story: **after a restart the only depth
the channel has is the depth it has rebuilt since the restart**, growing at one segment per `d`
until it reaches the configured `window` again.

Configure `node.segdir` and the committed packs are still on the volume when the new process starts.
It does not scan them into an index — it does not need to. A startup sweep keeps every pack that
carries a commit footer and belongs to a channel this node still has configured, credits their bytes
against `segdirQuota`, and lets the ordinary window policy retire them later; it unlinks the
footer-less remains of a crash mid-partition, and it deletes packs under channels the configuration
no longer names. `internal/store/reclaim.go` argues that rule at length, and the `.fluxpackr-segdir`
marker in the directory itself states it for whoever finds the volume without this document.

**A restart that changed nothing carries on in its own namespace, and anything else gets a new
one.** The log the ConfigID is projected from is in-process (§8.11), so a restarted node reads
an empty log and cannot tell a channel that has run for a week from one that has never run. Two
records on the volume answer for it. The directory names under `segdir` say which namespaces this
channel has already spent, and every ConfigID the sink *mints* is raised above the highest of them.
Beside those names sits `.configuration`, a hidden file holding the last Configuration the channel
opened — the grid, the track set and each track's parameter sets — and a restart whose declaration
still matches it **resumes that namespace** rather than minting at all. An edited `segmentDuration`,
a changed track set or a changed codec does not match, so it lands on a prefix of its own above the
volume, and a ConfigID this channel has spent is never spent again — a ladder edited away and edited
back comes up as 3, not 1. Segment numbers are wall-clock arithmetic either way, so what a
reconfiguration changes across a restart is the namespace and never the numbering. That directory is
one node's: point two nodes at the same `segdir` for the same channel and the second resumes the
first's live namespace and writes over packs the first is still serving (§8.11).

A restart quick enough to land inside the partition the previous run was writing writes a second
pack beside the kept one (`{partition}.1.pack`); the kept pack is left byte for byte as it was
committed, and a partition still leaves the volume whole — every pack that holds it is unlinked
together. What all of that buys is the bytes **and**, on a restart that resumes, the advertised
window with them. That is §8.10's distinction and the one an operator plans a deploy around.

### 8.10 What a player actually sees

**A restart is four states to a player, not one stall**, on a channel with no `segdir`:

| From the relaunch | What a playlist request gets |
|---|---|
| before | connection refused — the process is genuinely down |
| the first second | `404`, `no configuration is open for this channel at that instant` — the origin is up and answering |
| until the first segment completes | the Configuration is open and its first segment is not complete. A request that reads the clock is **held** until that segment completes and then answered `200` with it listed — every document: both media playlists, the multivariant playlist and both MPDs |
| after | `200`, one segment, then two, then three — one per segment duration until the window is whole |

**The third state is held, not served.** A player that loads in it would otherwise get a document
with nothing in it, and none of the three reference players recovers from that: Safari's native
engine fails a zero-segment playlist with `MEDIA_ERR_DECODE`, hls.js raises a fatal
`levelEmptyError` when the empty state outlasts its reload, and dash.js on the `$Number$` document
asks for the first segment before it is complete and freezes. Answering `404` there instead is no
better: Safari gives up on a first `404` with `MEDIA_ERR_SRC_NOT_SUPPORTED` and hls.js does not retry
one on the multivariant playlist. So the origin holds the request — LL-HLS's blocking playlist
reload applied to the one moment a document has no segment at all: `serveManifest` re-renders every
100 ms and answers as soon as the document lists something.

The hold is bounded at **1.5·`d` + 0.5 s** (3.5 s at `d` = 2 s): one `d` because a Configuration can
open at the start of a segment, half a `d` more because a channel on slate completes a position on
its sink's deadline poll, twice a segment, and half a second for packaging. Past the bound a request
gets the `404` `nothing is complete yet that this manifest could list`, as does a request that pins
`?nowMS`, and one beyond the 1024 an origin holds at once. The bound matters twice downstream: a CDN
in front holds its origin connection for the hold, so its origin read timeout must exceed it
(CloudFront's default is 30 s), and so must a player's own first-byte timeout (hls.js 1.5's is 10 s
on a media playlist, which the bound stays under up to `d` = 6 s).
`fluxpackr_delivery_manifest_holds_total{outcome}` counts each hold by how it ended.

**With `segdir` configured and a declaration that did not change, the fourth state is different**:
the first populated playlist is the window the volume already holds — media sequence at the oldest
committed position, `EXT-X-GAP` over the seconds the restart itself cost, and the new positions
arriving on the end of it. The first two states are unchanged; the third does not occur, because the
first `200` already carries the inherited window, so a client has a conformant start position at
once. That second is still a `404` on an existing channel: the read side answers it because no
Configuration is in force at the view instant yet, the same answer a channel nobody ever configured
gets.

**Whether a player rides that out is the player's own policy, and they differ.** Safari's native HLS
engine keeps asking and resumes on its own within a few seconds, which is the useful control: the
origin is not publishing anything unplayable. The two JavaScript players at their defaults conclude
the rendition is gone and stop — hls.js raises a network error and marks the level dead
(`levelEmptyError` with `fatal=true`), dash.js reports `error 25` and `error 27`. So a client at the
live edge across a restart sees one of two things, decided entirely by its retry policy: **a stall of
roughly the restart plus one segment if it keeps asking, or a dead player that needs a page reload if
it does not.**

**The retry is the client's obligation, and it is concrete.** A client must treat a `404` or a live
playlist with no segments, on a channel it was already playing, as transient and reload it: the state
to code for is "not yet", and it lasts a few seconds. For hls.js that means calling `startLoad()`
after a fatal network error (`recoverMediaError()` is the media-side counterpart). `hack/player`'s
page does neither, which is why a player in that tab never comes back on its own.

**A request into the DVR window is where `segdir` decides the answer.** Without it, a URL a player
held from before the restart is a `404`: the bytes were in the ring. With it, that same URL serves
the identical bytes it served before the restart — a restart landing inside the previous run's last
partition writes beside its pack rather than over it (§8.9), and a graceful stop seals the partition
it was filling, so a rolling deploy loses nothing but the seconds the process was down.

**And the manifests say so.** A restart that changed nothing reads the committed packs' own indexes
of segment numbers, hands its Configuration's numbering over where that media begins, states each
track's packaged-through watermark at its highest committed position, and records the seconds it
was down as a missing span. The media playlist lists from the oldest surviving position with `EXT-X-GAP` over
the outage; `/dash/timeline.mpd` reaches the same distance back with its `S` run broken either side
of the same hole; `/dash/manifest.mpd` is the `$Number$` template with nothing to hang a gap on, so
a client using it gets a `404` at those positions and moves on, which is `$Number$`'s own mechanism
for a missing segment (ADR-0012). "Full" after a restart therefore means the configured window,
minus the outage, minus anything the previous run never committed — a gap *behind* the live edge.

**A restart with an edited declaration is the other case.** It mints a namespace of its own,
inherits nothing, and both manifests begin at the live edge and refill at one segment per `d`. The
previous Configuration's packs are still on the volume, but the init that describes them went with
the old namespace, and no document sends anyone there. The MPD's depth is clamped to the timeline
this Configuration has produced, read off the log rather than the store, so a resumed Configuration
advertises the width the bytes support and a minted one starts at the live edge; a node that has
*not* restarted advertises the depth its operator configured.

**A source that returns late on its own timeline is one discontinuity when its session was lost.** A
relay or gateway that buffers through an outage and then sends on, late, on a new SRT, UDP or RTP
session is re-anchored at the return (§8.14): the outage's positions, then one
`EXT-X-DISCONTINUITY` (no DASH Period: a re-anchor stays inside the Configuration's Period) at the
return, then every position full with the programme continuing from where it stopped. A return
within one session, which nothing stamps (a UDP or RTP sender that goes silent without its session
being lost, an Enhanced RTMP or arrival-anchored CMAF-Ingest session that stalls), is placed on the
anchor it had left for as long as it stays late: each 2 s position holds about 0.9 s of picture and
0.6 s of sound and is padded out with a held frame and silence, and about half of those positions
are listed `EXT-X-GAP` (which an HLS player skips and a `$Number$` DASH client fetches). Nothing
re-anchors it until the channel re-anchors for another reason or restarts (ADR-0008's 2026-10-12
addendum removed the offset bound that once did, about 36 s later).

### 8.11 Which of these are single-node facts

Sections 8.8 to 8.10 describe the **standalone** profile from HA-1: no database, a RAM ring and
optionally `segdir`. Two of the mechanisms above change under HA-1..8, and they change in opposite
directions.

**The grid does not change, and that is the point of computing it rather than storing it.** A
follower does not recompute `availabilityStartTime` and hope to match; it **adopts the leader's
published Timing lock** (HA-4) — the Configuration, its grid, its track set and its inits, read back
off the shared log. Recomputing locally and adopting a published lock happen to agree on a grid
whose origin is the epoch, but they are different contracts: the first is arithmetic each node does
for itself, the second is a fact one node published and the other is forbidden to have an opinion
about. Retention is deliberately the other way round — two nodes have two rings and two volumes, so
each advertises the depth it actually holds and nobody publishes a shared answer.

**The ConfigID does change, because it is projected from the log rather than counted.** The
projection compares what Configuration the log already holds against what the stream revealed: the
same grid, track set and parameter sets is a resumption and reuses the namespace, and anything else
mints `ConfigID + 1` and a new Interval (ADR-0004). In the standalone profile the log is in-process,
so a restarted node projects an empty log, and the volume corrects it in two parts (§8.9): the floor
above the namespaces `segdir` already holds, and the `.configuration` record that lets an unchanged
declaration resume. **Do not clear `segdir` to arrange either**: clearing it removes the high-water
mark and the record with it, so the next restart mints a namespace nothing in the previous window is
under. With a database configured the log outlives the process, the floor raises nothing, and a
changed configuration across a restart lands where one in flight already lands: a new ConfigID, a
new Interval, a new storage namespace.

**Byte-identity between two nodes is not yet a gate this build runs.** The `mfhd` sequence number is
a function of the grid position and the fragment index (#16), so two nodes packaging the same
segment write the same bytes in that field; the two-node gate itself is Milestone HA's, and out of
scope for the restart contract.

### 8.12 The tail of a retired encode, and which side of the new anchor it lands on

A re-anchor does not stop the encode it replaced from arriving. An encoder reconfigured mid-stream
is two encodes on one wire for a moment, and a mux leads with audio, so the old encode's last frames
are audio — which is why this shows up on the audio track and not on the video ones. **Nothing in a
frame says which encode produced it**, so mapped through the anchor it was never numbered on, the
tail goes one of two ways: **below the new anchor**, where the anchoring stage already drops it (no
Interval is open for it, and clamping it up would rewrite a timestamp TIME-8 forbids rewriting); or
**above it**, inside the plausibility margin, where it would open a position the wall clock had not
reached, so that the resuming encode's real audio for the position before it is refused — `refusing
a unit for a position already settled` — and the retired encode's is published in its place.

There are two guards on that, and they act at different moments. The margin itself is not
symmetric: ADR-0002's snap rounds an anchor *down*, so the extra segment explains a unit sitting
**behind** its own arrival and can never put one ahead; ahead of its arrival a unit gets
`DriftTolerance` and no segment with it.

The second guard is the stage stating the same rule from the second side, and it is the one that
catches a tail arriving *inside* the tolerance as well. A unit that **continues the timeline the
break abandoned**, within one segment of where that timeline stopped, that the **anchor in force
places ahead of its own arrival**, and that the **abandoned anchor explains better than the anchor
in force**, is that Interval's tail and can no longer be placed. Both readings are durations on the
track's own clock rather than grid positions, because a position only means something against the
grid that defines it and two anchors need not share one.

Three bounds keep it from becoming the stranded track of the opposite mistake — keeping `lastPlaced`
across a break, which strands a live audio track:

1. It applies only until the track places something. The first unit of the new timeline is not a
   continuation of the old one, so it goes out, and the question is closed for the Interval.
2. The anchor in force has to place the unit ahead of its arrival, and the abandoned anchor has to
   win the comparison. A break opened on accumulated drift alone replaces the anchor under a timeline
   that never stepped, so *every* unit after it continues the abandoned one — and the first bound
   alone would then drop the feed for ever. Such a break can come at `DriftTolerance` alone (#198),
   and then the abandoned anchor, off by the tolerance, can explain the resuming feed better than the
   new anchor's snap does: on a torn return, the audio after the video's IDR (#1102), and on a step of
   about a second at a short GOP, the IDR the new anchor was taken from (#1121). A unit the anchor in
   force places at or behind its arrival is never the tail: it opens no position the clock has not
   reached, which is the whole of what the tail costs. ADR-0002 snaps the new anchor down onto the
   resuming timeline, which puts the anchoring track's own units there; a track arriving ahead of it
   is placed ahead by its lead and is still judged on the comparison. That is why a break on a splice
   the encoder signalled inside the step tolerance (#1062), or on a misplaced IDR (#1073), sets no
   timeline aside at all: the timeline continues, and audio leading its video would otherwise lose a
   segment to the comparison. One more case is the tail whichever anchor explains it better: a unit
   placed more than `DriftTolerance` ahead of its arrival, past the lead its track held over the
   anchoring track in the closed Interval (#1137). The new encode's offset can put a retired tail
   nearer the new map than the old; the lead keeps audio that led its video all along (#1099) out of
   it. That gives `DriftTolerance` a second meaning: how far drift may go before a break, and how far
   ahead, past its track's lead, a unit continuing the abandoned timeline may be placed before the
   track places anything.
3. The window reaches one segment forward. It is a bound on how long the question stays open, not
   the test of which timeline a unit is on: a break can come at the tolerance alone, so a resumed
   timeline can land inside it, and the second bound is what places it.

**Whatever the tail rule drops, the move is announced on every track.** A re-anchor owes each track
a Boundary, and the first unit each track emits on the new anchor carries it, whichever run that
unit comes from (law 2). It used to ride only on the anchoring run's first emitted unit, so when
the tail rule dropped that unit (#1121) the anchor moved with no Boundary at all, and the other
tracks always reached the packager on a map none of their own units had opened. The sink opens one
Interval per anchor however many tracks announce it.

**What the third bound costs, stated rather than hidden.** On a channel whose video re-anchors while
its audio timeline never breaks, every audio unit continues the abandoned timeline and the second
bound holds for it for the rest of the run, and the window is
the only thing that ends it: one segment of audio is dropped there that the stage would otherwise
have placed. ADR-0002 anchors on a video IDR, so the stage cannot re-anchor on that track and cannot
do better; the bound is what keeps "cannot do better" from becoming "does nothing at all".

### 8.13 B-frames at the grid: which time d·N pins

**A closed GOP is about references, not timestamps.** No picture in it references one outside it,
and that is all. An encoder that reorders sends pictures in decode order and delays every
presentation time by the same reorder delay, the IDR's included, so that nothing presents before it
decodes. So a B-frame IDR's PTS is not its DTS. libx264 with B-pyramid declares a reorder depth of
two (`has_b_frames=2`), and a GOP opens like this, in frames f:

| decode order | I0 | P3 | B1 | B2 |
|---|---|---|---|---|
| DTS | 0 | 1f | 2f | 3f |
| PTS | 2f | 5f | 3f | 4f |

At 25 fps on the 240 kHz video timescale a frame is 9,600 ticks, so that IDR presents 19,200 ticks
after it decodes.

**What the grid pins depends on the anchor.** The arrival anchors (`SnapToGrid`: TS, SRT, RTP,
eRTMP, and CMAF-Ingest on the default anchor) pin the anchoring IDR's **presentation** time to d·N.
The `cmaf-ingest-tfdt` anchor (`InheritTimeline`) pins the fragment's **decode** time: the position
is tfdt / d, and the door refuses a video fragment off the grid.

**The rule is TIME-3 as written.** A live video position's `tfdt` is d·N, its opening IDR decodes and
presents at d·N with composition offset 0, and the reordered pictures carry signed `trun` v1
offsets. The packager lays every decode time in the position later by the position's **lead**
(`leadOf`, `internal/packager/fragment.go`): d·N minus the opening IDR's decode time, measured on
each position and never assumed from the SPS; a reading outside [0, d) is no lead. It is 0 for a
zero-latency encoder and 2 frames for libx264 `-bf 3`, and it is not §8.4's pacing lead. The
manifests needed no change: `S@t`, `@presentationTimeOffset` and `EXTINF` come from the grid and
already said d·N. The lead is d·N − DTS and not the IDR's PTS − DTS because of the tfdt anchor: the
two agree on every arrival anchor, but on the tfdt anchor the IDR already decodes at d·N, so the lead
is 0 and the encoder's decode times stay verbatim, as TIME-3 requires of CMAF-Ingest.

**Why this and not GPAC's convention.** GPAC's CMAF writer sets `tfdt` to the first sample's decode
time, with positive offsets, while slate is laid PTS = DTS with `tfdt` = d·N — so under that
convention every slate↔live seam on a B-frame feed overlaps by the reorder depth. Making slate follow
live instead would have needed a declared reorder depth and a `pkg/api` field; live follows TIME-3,
which leaves no lead at any seam, and `internal/packager/reorder_test.go` asserts the rule.

**A lead that changes at a boundary needs no special case.** Each position is laid in its own frame,
the one where its IDR decodes at d·N, so a full position decodes over exactly [d·N, d·(N+1)) and
ends where the next IDR decodes, whether the lead grew or shrank. A restart that swaps a B-frame
encoder for a zero-latency one needs no Configuration boundary and no clamp.

**The tfdt anchor.** Units are placed by **decode** time (`placedBy`, `internal/timing/stage.go`),
because a fragment decodes over its own position whatever offsets the encoder chose. Composition
offsets are then **normalised** to the opening IDR's (`normOf`), so the IDR presents at d·N and the
output has the same shape as every other anchor; the packager keeps decode times verbatim (the door
has already moved audio by its `elst`, below). The switch is
`packager.Options.InheritedTimeline`, from the declaration, because a follower's `api.TimingAnchor`
does not say which constructor made it (HA-4). Only video moves, as the encoder's own `elst` would
move it; an encoder with a positive IDR offset and no `elst` has its video shown that much earlier
against its audio, which was accepted, and the door logs it once per track (`undisplacedOffset`,
`internal/ingest/cmafingest.go`). On the arrival anchor, which snaps the IDR's PTS, the door applies
that `elst` itself: video DTS and PTS move earlier by its `media_time` (#739). An audio `elst`, which
skips an AAC encoder's priming frame, the door applies on both anchors, since nothing downstream
normalises audio (#828).

**The join.** A muxer interleaves by decode time, so at a join a reordered feed's first video
reaches the sink before its first audio, and a tick in that window would read the audio as dead air.
`joining` (`internal/channel/fill.go`) holds while any track of the feed is flowing and the clock
has not left the handover position: a lagging track is part of the join, not a new outage.

**Pad after a cut mid-reorder.** Pad continues two counters of the tail, and in a stream that
reorders they belong to two pictures: `frame_num` counts in decode order and continues the picture
decoded last (`Concealment.Last`); the picture order count is the output order and continues the
picture shown last (`Concealment.Latest`). HEVC continues `Latest` alone. On AVC (`slate.RepeatAVC`)
`frame_num` continues `PrevRefFrameNum`, the last *reference* picture's, since the SPS allows no
gap; and because a P_Skip copies `RefPicList0[0]`, which after I, P4, B2 is B2, the first pad
frame's `ref_pic_list_modification` moves `Latest` to index 0 — the header libx264 itself gives the
P-frame after such a mini-GOP. hi264 cannot write the modification, so `pSkipReferencing` writes the
header and keeps hi264's slice data, refusing if its unmodified slice is not hi264's byte for byte.
`internal/channel/padorder_test.go` models the decoded picture buffer to find what each pad frame
copies.

The leads per transport, the run counts before and after, the player pass and the goldens that moved
are in `docs/internal/archive/bframe-grid-2026-09-24.md`.

### 8.14 A return after a lost session: which discontinuity is judged to the end of its run

**The case.** On an arrival-anchored transport, a source that went away and came back with its old
timeline is placed on the anchor in force, where its timestamps say. If it came back *late*, which
is what a relay replaying from its buffer does, every unit is placed behind its own arrival by that
lateness. The step from the last unit placed is one frame, well inside `DriftTolerance`, so
`anomalous`'s step arm reads it as a continuation and never asks the anchor. Past the backstop's 2·d
each position is completed short at its deadline, and the tail that arrives after it is refused by
the store (#471, runbook A7).

**The stamp.** A datagram branch (`tsSession`, `internal/ingest/seam.go`) builds its demux session
fresh on every bind, and a session's first packet is never an arrival gap. So a session built on a
branch that has bound before stamps `Discontinuity` on each declared track's first unit, and records
that unit in the channel's `ingest.Resumptions`. `branch.run` reports `SourceLost` before every
rebind, so "has bound before" is exactly "follows a lost session". A redundancy switch changes no
session and carries no stamp. The record travels beside the media rather than in it because
`api.MediaUnit` is frozen and its one flag has several sources. It keys each track's latest stamp
by decode time and arrival, which nothing between the branch and the stage rewrites. A stamp the
merge discards on an inactive standby is overwritten by that track's next one.

**What one stamp per track costs.** Holding only the latest stamp per track bounds the record, and
it has one cost. If an active and a standby leg rebind in the same instant, or the active leg
rebinds twice before the stage reads the first stamp, the second stamp overwrites the first. The
return that lost its stamp is then judged like any other flag, which is how it was judged before
#471.

**Why this is a second channel.** `pkg/api/media.go` says `api.MediaUnit` is self-describing, "with
no second channel to correlate". `Resumptions` is exactly such a channel, and this is the one case
that earns it. Parameter sets have to reach every consumer and are a fact about the bitstream, so
they belong in the unit. The rebind stamp is a transport fact with one reader, the timing stage, in
one channel whose wiring (`internal/channel/stages.go`) builds both ends. Carrying it in the unit
would take a new field on a frozen type for a hint whose loss costs only the old behaviour. The
flag itself does ride in the unit. Only the fact that tells this source of the flag from the others
travels beside it, and a stage that never receives it judges the flag as it always did.

**The judgement.** A flagged unit already skips the step arm and is judged on the anchor. A flagged
unit that the anchor still places is placed, which is why a return whose timeline ran on through
the outage costs nothing. A stamped unit that fails the anchor opens a run, and `holdingTorn`
(`internal/timing/stage.go`) keeps the whole run off the step arm, so later units are judged the
same way. Without that, the next unit, one frame from the last one placed, released the run on the
anchor it had just failed. The run then goes wherever a corroborated run goes. On the channel's
reference video it re-anchors and opens an Interval. On any other video leg it is refused and
counted on `fluxpackr_units_unanchorable_total` until its keyframes open their positions again
(#1262). On audio,
the track is re-mapped alone (`reanchorTrack`) with no Interval. A return *ahead* of its arrival
cannot reach this path: to get ahead by more than the tolerance its step would have to exceed the
tolerance, and a step that large re-anchors on the step as it always did.

**Why only this flag.** Every other source of `Discontinuity` is judged on its own unit, because
the units after it arrive as early or as late as the delivery rather than as the timeline. A
continuity break on a burst-delivered feed fails the anchor by the burst's lead, and so does every
unit after it. Judged to the end of the run, that re-anchored a feed whose timeline never moved,
and on audio it re-mapped the track seconds off its video. The arrival gap before a receiver's
post-stall burst (#252) fails the anchor by the stall, and the first debounce of the burst
corroborates it.
Judged to the end of the run, that re-anchored twice in an input that never reconnected
(`internal/timing/rebind_test.go`).

**A return no session stamps.** A UDP or RTP sender that goes silent without its session being
lost, or an Enhanced RTMP or arrival-anchored CMAF-Ingest session that stalls, returns late on its
old timeline within one session, so nothing stamps it, and the stage does not tell it apart from a
continuing source: its one-frame step reads as a continuation and it is placed on the anchor it
left, every unit its whole lateness behind its arrival. Past the 2·`d` grace each position is
completed short at its deadline and the tail that arrives after it is refused by the store (runbook
A7), for as long as it stays late. #726 judged such a return on its arrivals and re-anchored it at
the return, and #609's offset bound re-anchored it later (measured for a 6 s silence, 42 s later,
with about 1050 units placed past the grace in between); both were removed (decided 2026-10-12,
ADR-0008's addendum of that date), so nothing re-anchors it until the channel re-anchors for another
reason or restarts, and this cost is accepted.

### 8.15 An audio timeline that restarts alone: the re-map and its residue

**The mechanism.** When a track with no GOP-start IDR (audio, always) has its own timeline move while
the channel's does not, it cannot break the channel anchor (ADR-0002), so `reanchorTrack`
(`internal/timing/stage.go`) gives it a map of its own onto the same grid, with no Interval (#233).
The map is derived from the offset this Interval established for the track and not from its new
arrivals, so the track is put back where it sat before its timeline moved. `settledDrift` takes the
track's own offset (`intervalDrift`) first; a track that has placed nothing under the anchor in
force yet takes instead the offset of the first video track, by name, that has one, which is where
ADR-0002's snap put the whole Configuration.

**The residue.** On a drifting clock that offset is no longer where the track would sit now: the
channel's clock has run on since it was recorded, and so has the video's reading. So the re-mapped
audio sits the clock's rate times the time since the anchor off its pictures, until the next channel
re-anchor puts both tracks on one map again (#653): −150 ms fifty minutes into an Interval at
+50 ppm, ∓1.5 s at ±500 ppm (`TestAPerTrackAnchorOnADriftingClockCarriesTheClocksDrift`, negative is
audio early). #653 moved the offset on by the anchoring video's measured slope; that slope came from
the clock-skew estimator, which was removed with drift correction (ADR-0008's 2026-10-12 addendum),
and the residue is accepted with it. It takes three conditions together: a channel anchored on
arrival, a restart of the audio's timeline alone, and a drifting encoder clock. A channel on
`anchorSource: cmaf-ingest-tfdt` never re-maps a track, since its positions are the encoder's own
`tfdt` over `d`. Runbook A17 states it for an operator.

### 8.16 An encoder that restarts: which way its timeline moved

**The rule.** On an arrival-anchored channel a restarted encoder is judged by where its first
units sit against the last unit its track placed, and `anomalous` (`internal/timing/stage.go`)
gives three answers. A held unit re-anchors once `Debounce` units corroborate it; the defaults are
`DriftTolerance` = `d`/2 and `Debounce` = 8 (`internal/channel/stages.go`).

- **Behind by more than the tolerance**, such as a timeline begun again at zero. Every unit decodes
  before the last one placed, so each is held, and its drift from the Interval's own offset is past
  the tolerance. The channel re-anchors and publishes one discontinuity
  (`TestAnEncoderThatRestartsBothTracksTogetherIsReanchoredAtAnyOutage`,
  `TestAnEncoderThatRestartsInsideTheSnapMarginIsReanchored`, #253).
- **Behind by less than the tolerance.** The units are still held on the backward step alone (#269).
  A run that stays behind for `Debounce` units or more, eight frames, re-anchors on that evidence
  (`TestAnEncoderRestartedInsideTheToleranceIsReanchored`). A run one to seven frames behind passes
  the last placed unit before the verdict, and is kept held while it opened on a GOP start and each
  unit is its next frame (`holdingRestart`, #755;
  `TestAnEncoderRestartedAFewFramesBehindItsRunIsReanchored`). An IDR delivered again, with the
  original timeline carrying on after it, does not meet that and opens nothing
  (`TestARepeatedIDRIsNotARestart`).
- **Ahead, with timestamps that follow the wall clock.** The step is the outage, but the anchor in
  force still places every unit where its arrival says, so nothing is held, and the outage's
  positions are any input loss's (§8.4). The run continues on the same anchor with no Interval only
  when the outage ends on a whole number of GOPs. Otherwise its IDRs land off their positions'
  boundaries, and the channel re-anchors at the first IDR that does, as it does for any run placed
  that way: a hidden step the stage conceals, or a backward step of under a frame (#1073, #1077,
  #1079, #1097; `TestAnEncoderRestartedOnTheWallClockContinuesOnItsAnchor`). It is one Interval, no
  hold, and one position lost; ADR-0008's 2026-10-16 note has what was decided against and the cost.

**The limitation.** `holdingRestart` asks each unit to be the next frame. A restart two or three
frames behind that loses its second frame breaks that chain before the verdict, so it is placed on
the anchor it abandoned and its next positions go missing. A run with a frame missing cannot be told
apart from an IDR delivered again two frames back, so this is accepted (decided 2026-10-12, #963). A restart that comes back late on its *old* timeline is §8.14's case, not this one.

**A whole GOP delivered again.** A GOP sent a second time from its IDR, with the original timeline
carrying on after it, is by its decode times an encoder restarted that far behind, and the stage
cannot tell the two apart (#269, #755). A short re-delivery re-anchors onto the boundary the
original anchor placed the IDR on, and every original unit keeps its position. A late one, from
1.4 s late at `d` = 2 s and 25 fps, snaps one segment later: the GOP plays twice and every later
position moves by one `d`. This cost is documented, not fixed (#971). Telling a retry from a restart belongs at a door that knows it retried,
such as an arrival-anchored CMAF-Ingest door taking an encoder's fragment retry (DASH-IF Interface 1
§6.2 item 5), not in the timing stage.

**Known limits and open items of the timing epic (#1060).** Each is decided; the numbers are in
ADR-0008's and ADR-0012's 2026-10-16 notes and the user guide's "Known rough edges".

- `timing.SameMap`, which both renderers use to mark an in-process resume only when its timing map
  moved, is exact. It assumes a segment duration that is a whole number of nanoseconds, and after a
  33-bit wrap a whole number of 90 kHz ticks (`d` at 240 kHz divisible by 8). `"1.042708334s"` at
  23.976 fps fails the first, and after a wrap `"1.25125s"` (75 frames at 59.94 fps) fails the second.
  Such a `d` can mark a resume that moved nothing or miss one that moved. The common ones (`"2s"`,
  `"2.002s"`, `"1.001s"`, `"6s"`) are not affected; refusing the others at load would close it and is
  a separate change (#1084).
- The issues the user deferred on 2026-10-16 (#1102, #1103, #1104, #1106) are fixed, as the
  user guide's "Known rough edges" says; #1107 is closed (ADR-0012's 2026-10-16 note). #1109 is an
  accepted known limit (user, 2026-10-28, on #1263), stated in the user guide's "Known limits"
  under Input requirements, with ADR-0012's note of 2026-10-28.
