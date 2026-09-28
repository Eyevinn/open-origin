# fluxpackr — Developer Guide

*Written against Milestone 1, 2026-08-31; revised for the M2 slate-resilience epic, 2026-09-06. For
contributors changing the code.*

This guide is the contributor's on-ramp: a code-level walk of the pipeline, where the rules come
from, the `pkg/api` contract layer, which gate to run when, the pinned tool versions, the test
conventions, a debugging playbook, the mechanisms the user guide points at rather than explains, and
the rule for deciding which document a paragraph belongs in. Design authority stays where it lives —
`REQUIREMENTS.md` and `docs/adr/` — and this guide does not restate it.

---

## 1. The mental model: a byte's life through the packages

One binary, one composition root. `cmd/fluxpackr/serve.go` loads the config, builds the monitor
surfaces, constructs the hub with the channel stage factory, and binds the two listeners. Everything
else hangs off that wiring.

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
   five transports, around the producer each one's own file registers — `udp.go`, `rtp.go`,
   `srt.go`, `ertmp.go`, `cmafingest.go` (`seam.go` is the seam); `composite.go` also merges N inputs
   (a ladder's legs) into one stream; `reorder.go` is the jitter window. Every byte is treated as
   hostile — bounds-checked, rate-limited, fuzzed.
2. **`internal/demux`** owns what the bytes mean: PAT/PMT (`psi/`), PES reassembly (`pes/`),
   access-unit and parameter-set parsing (`es/`). It also *detects* discontinuities — detection
   lives here, the *response* lives downstream.
3. **`internal/timing`** owns the grid: the PTS→grid timing anchor, the re-anchor rule when an
   encoder restarts, and the arithmetic that turns a timestamp into a segment number. Production
   time enters the system here only, as a constructor-injected `timing.Clock`. Since M2 it also owns
   the cadence seam: a stage that sleeps takes a `timing.Scheduler`, not a `Clock`, and
   `ticker.go`'s `ScriptedClock.NewTicker` fires only when a test advances the clock.
   `projection.go`'s `DeadlineGraceSegments` is the one number the deadline backstop, both
   renderers' frontiers and the fill's backfill bound read — #21 was four places each holding their
   own idea of it.
4. **`internal/channel`** is the trunk — the one package that composes everything per media
   Configuration. `stages.go` translates a `config.ChannelConfig` into concrete stages; `sink.go`
   places grid-mapped units, enforces the GOP-on-boundary contract, and emits boundary events;
   `generation.go` owns the Configuration lifecycle (open, flush-short, close). ConfigID, store
   session, timeline appender, and packager state are created together and torn down together —
   never held across two Configurations. `loss.go` and `fill.go` are the second producer: the first
   decides which tracks the ingest has stopped feeding, the second puts generated units into the
   same `deliver` call an ingested one takes, so nothing downstream of here learns that filler
   exists. The media itself comes from **`internal/slate`**, which owns the `api.SlateGenerator`
   seam's in-process backends — AVC and HEVC video, AAC and Dolby silence, all pure functions of
   the Configuration and the span, which is what lets a filler span be regenerated on read instead
   of archived.
   `stages.go` also holds the node's `Slates` table, one generator per channel, which the
   composition root hands to both the channel stage and the origin so that a regenerated read uses
   the very instance the channel filled with (#15).
5. **`internal/packager`** produces Conditioned CMAF and owns `mp4ff`'s mux half, pinned and
   wrapped: a parsed mp4ff type never crosses the package boundary. `fragment.go`'s
   `cutsCleanlyBefore` is where the hardest M1 bug was fixed (chunks must be presentation
   intervals, never cut inside a reorder group). `gop.go` is GEN-8: a segment's media must cover
   the segment, decided at segment completion and nowhere else, and the `Concealer` seam through
   which `pad` and `splice` ask the channel for a continuation. The packager never invents a frame
   and never consults the loss detector.
6. **`internal/paramsets`** owns `mp4ff`'s parse half: what an epoch's records *say* — kind, RFC
   6381 codec string, picture size, sampling rate and channel count — derived from `api.ParamSets`
   at render time rather than stored, for both manifest renderers to read without importing
   `internal/packager`. The two halves share their splitters, not their decoded boxes; neither
   one's mp4ff types reach the other.
7. **`internal/store`** owns where bytes live: grid-derived keys
   (`channel/{configID}/{track}/$Number$`), the RAM ring (`memory.go`), the disk spill tier
   (`spill.go`), idempotent writes, partial-readable segments for the live edge. `filler.go` is
   AD-6: a position marked as filler is written to the ring and refused by the tier below, in one
   early return at the write-through, so the durable tiers hold real content only.
8. **`internal/timeline`** is the append-only event log (Configurations, Intervals, state changes)
   that manifests are regenerated from — events, never per-segment rows. `bitrate.go` measures
   what manifests must declare.
9. **`internal/dash` and `internal/hls`** render manifests as pure functions of
   `(timeline, grid, ?nowMS)`. They register themselves via `api.RegisterRenderer` from an `init`
   (`dash/number.go`, `dash/timeline.go`, `hls/multivariant.go`), and `serve.go` blank-imports
   them. This seam exists because `internal/output` may not import a renderer.
10. **`internal/output`** owns the delivery edge: the two listeners, the seven public routes
    (documented at the top of `origin.go`), timeouts, drain, and the dispatch through
    `api.RenderManifest`. `filler.go` is the read half of the store's bargain: a position nothing
    stored is regenerated from the timeline alone — the Configuration's parameter-set records off
    `ConfigurationOpened`, the span's start off `FillerOpened` — with no clock, no store and no
    running channel, which is what lets a view-role node answer it. `writer.go`'s `PublishFiller`
    writes the two rows it reads, and the same file refuses to regenerate a position the timeline
    records as missing (#21).
11. **`internal/hub`** supervises: a pipeline is two function types, `Source → Sink`
    (`pipeline.go`), and `supervise.go` calls `buildPipeline` without knowing what a demuxer is. A
    stage's *type* is its channel-ownership contract — it creates and closes exactly the channel it
    returns, and can close nothing else because it received its input as receive-only — which is
    how NFR-4's single-owner rule becomes a compile-time fact rather than a convention. Admission,
    restart policy, and per-channel reconcile on SIGHUP live here. Since M2 a `Sink` takes the
    source's events beside its media — `func(ctx, in <-chan api.MediaUnit, events <-chan
    api.SourceEvent) error` — because what a sink serves when a track goes quiet depends on
    whether the transport said it was gone (MEDIA-2); `pipeline.go`'s tap forks the events to the
    state watcher first and the sink second.
12. **`internal/monitor`** reads snapshots and publishes `/metrics`, the `/api/*` surface — its
    reads, and since MON-9 its five transactions — and the operator page over both. Stages depend on a small `monitor.Reporter` interface, never on Prometheus; series
    are computed at scrape time from snapshots so they cannot go stale.

`internal/config` (the only package importing CUE) sits beside the pipeline, and
`internal/testgolden` and `internal/testsupport` exist purely to be imported by other packages'
tests. There are no placeholder packages: the eight code-free charters reserved for later milestones
(`internal/ads`, `internal/crypto`, `internal/ha`, `internal/moq`, …) were removed at `7b3f59b`
(pre-squash history, tag `m1-pipeline-history`), and
each returns in the milestone that has a consumer — the same rule `pkg/api` holds itself to.
`internal/slate` is the first to have returned, in M2, with the loss detector as its consumer.

Now follow one *filled* position, because the second producer is the part M1's walk did not have:

1. The packager's twice-per-segment tick reaches `internal/channel`'s sink. `loss.go`'s
   `lossDetector.evaluate` measures each track's gap — the channel's leading edge minus the track's
   last real unit — against `lossTimeout`, debounced by `hysteresis`, and returns the set of tracks
   the generator now feeds. It reads no clock the tick did not carry, which is what keeps every
   threshold testable under a `ScriptedClock`.
2. `fill.go`'s `fillLost` runs **before** `CheckDeadlines` on that same tick, and that ordering is
   the whole no-hole property: it fills every position from where the track's media stopped up to
   the one the clock is in, so the backstop never reaches a position the fill was entitled to.
3. Per position, `fillOpen` builds an `api.SlateTarget` from the live Configuration's parameter
   sets and an `api.SlateSpan` from the grid position and the elapsed outage, and calls the
   channel's `api.SlateGenerator`. `internal/slate` answers with `api.MediaUnit`s framed exactly as
   `internal/demux` frames a live access unit, from frames it encoded once per Configuration and
   caches, so a minute of slate is not a minute of encoding.
4. `deliverFilled` hands them to the same `deliver` call an ingested unit takes, under the identity
   anchor — slate already counts in grid time, so there is no encoder clock to map and no Interval
   to open. The packager, the ring and both manifest views see ordinary units.
5. Two things do learn the position was generated. `deliverFilled` marks it through the writer's
   `MarkFiller` before its first byte exists, so `internal/store/filler.go` keeps it in the ring and
   refuses it to the spill tier. And on a track's first filled position `openFillerSpan` writes
   `filler.opened` through `internal/output/writer.go`, dated at the grid boundary rather than the
   poll instant.
6. Later, a read of that position after it has left the ring reaches `internal/output/filler.go`,
   which rebuilds the same `SlateTarget` and `SlateSpan` from the timeline's `ConfigurationOpened`
   and `FillerOpened` rows and asks the same generator instance. The bytes match the live fill
   except the `mfhd` sequence number (#16), and `internal/output`'s tests excuse exactly those
   offsets and nothing else.
7. Recovery belongs to the anchoring path, not to `fill.go`: real media returns on the encoder's
   own clock, the classifier calls the jump a break, and `sink.go`'s `reanchor` opens the next
   Interval through the same TIME-8 path an encoder restart takes. `closeFillerSpan` writes
   `filler.closed` once the last filled track has survived `hysteresis`.
   A covering the generator has no position for yet (#279: the feed went away inside a position
   its old run was still writing) is still a span: `holdFillerSpan` writes `filler.opened` on the
   boundary after the position the clock is in, where the fill takes over if it does. If the feed
   comes back and wins every position, `filler.closed` lands on the same boundary, so the span
   holds no position and nothing is regenerated or elided for it.
   A feed that opens a Configuration reaches the sink a track at a time — a reordered feed's video
   leads its audio by the reorder depth — so while any track of it is flowing and the clock is still
   in the handover position, `joining` has the tick neither fill nor hold a span for the track still
   on its way (#314). From the first tick past the handover, a track that never came is filled from
   the handover.
   The same lead reaches the release: each track's `hysteresis` window runs from its own first
   unit, so the windows close a few frames apart and a tick between them read `DEGRADED` on a
   healthy feed (#319). `loss.go`'s `evaluate` reports a released track filled for up to one more
   poll while a sibling's window closes inside it, so the two releases land on one tick and the
   channel goes `FILLER` → `LIVE`. A sibling later than that, or not flowing, is not waited for.

`gopPolicy` is deliberately not on this path. `internal/packager/gop.go` decides at segment
completion, on a live channel, that a *segment* fell short; the `Concealer` it calls is the sink's
`Conceal`, which reuses the generator for `splice` and `internal/slate/repeat.go`'s P_Skip run for
`pad`. It shares no state with the loss detector and writes `segment.concealed`, never
`filler.opened`.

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
- **Frozen protects the shape, not the spelling.** Adding a field to a frozen struct is allowed
  (M1 added five). The milestone failure NFR-11 (P1) names is a frozen type that stops covering
  the downstream load its trace cites — a shape a later milestone has to work around — and that is
  a failure whatever it does to the identifier. A rename is not one: while this repo is private
  and nothing outside it compiles against `pkg/api`, renaming a frozen type costs a compile error
  in the same build and a line in the review, and M2 spent exactly that on `ProgramEntry` →
  `ProgrammeEntry` (#53). Retyping is the case to argue on its merits, because it can change what
  a shape *means* without the compiler saying so. **When `pkg/api` gets a consumer outside this
  repository, this rule tightens to the literal one** — a rename then breaks a build we cannot see
  — and the gate for it does not exist yet: `make api-freeze` regenerates
  `docs/internal/interface-freeze.md` from the doc comments, so a rename moves both sides of its
  comparison and it stays green. Catching one needs a committed snapshot of the frozen set.
- **New frozen types have a per-milestone budget** — M1's was one, and it used exactly one
  (`SegmentsMissing`). If your change wants a new frozen type, that is a milestone-plan
  conversation first, not a PR.

Practical consequence: if your diff touches `pkg/api`, run `make generate` before `make check`,
and expect the review to ask which requirement the shape was designed against.

M2 added five: `SlateGenerator`, `SlateTarget`, `SlateSpan`, `ConcealPolicy` and `SegmentConcealed`,
plus the `ErrUnsupportedCodec` sentinel — 50 frozen types now, each designed against a `GEN`
requirement and frozen at birth. It also renamed two — `ProgramEntry` and `ProgramID` became
`ProgrammeEntry` and `ProgrammeID`, on the wire as well as in Go (#53), so the JSON discriminators
`program`/`program.entry` and the `programID` field went with them. No frozen type's *shape*
changed. `api-freeze` stayed green for the whole epic, but that is not evidence either way — see
the rule above for why it cannot see a rename.

Two of the new five enforce a shape worth knowing. `SlateGenerator` returns
`[]MediaUnit`, not segments: filler enters the pipeline where live media does, so numbering, `tfdt`,
init sharing, chunking, spill and both manifest views are inherited rather than re-implemented, and
the rejected alternative — a generator of finished segments — would have doubled every conformance
surface in the packager. And `SlateSpan` carries the outage's elapsed time as a value, so the
generator reads no clock and a filled position is a pure function of two numbers, which is what
ARC-3's regenerate-on-read rests on.

**Adding a slate backend** (what M3's HEVC and Dolby slates did, and what an AV1 one would do —
AV1 was deferred past M3 because `hiav1` is still unpublished, `docs/internal/reuse-risks.md` R-2).
The seam is two methods:

```go
type SlateGenerator interface {
	Supports(target SlateTarget) bool
	Generate(target SlateTarget, span SlateSpan) ([]MediaUnit, error)
}
```

`internal/slate/generator.go`'s `prepare` is the codec dispatch — one `case` per backend and a
refusal by name for the rest — so a new codec is a new arm there and a new `backend` beside
`avc.go`, `hevc.go`, `aac.go` and `dolby.go`, with no change to the seam and none to
`internal/channel`. A reviewer will hold the new backend to the three properties the existing ones
have: it is a pure function of its arguments (no clock, no I/O, no state across calls; the
overlay's elapsed time arrives in the span), it emits units framed the way `internal/demux` frames a
live access unit so the sink cannot tell them apart, and it encodes each distinct frame once per
Configuration and hands the same read-only bytes back for every segment that repeats it. Pin the
bytes with a golden through `internal/testgolden` (`TestSlateIsAPureFunctionOfItsArguments` is the
shape), and read `internal/slate/doc.go` before naming anything. What a video backend also owes is
`internal/slate/hi265floor_test.go`, the compile-time assertion of the encoder surface the epic was
planned against, kept current as a backend starts using more of it.

M3's HEVC backend is what that path looks like walked, and four things it hit are worth knowing
before the next one is written.

**"Framed the way `internal/demux` frames a live access unit" is per codec, not per repository.**
The AVC parser leaves SPS and PPS in the sample where the encoder put them, so `avc.go` prepends
them to every IDR; the HEVC parser strips VPS, SPS and PPS out (`internal/demux/es/hevc.go`) because
`hvc1` promises them in the `hvcC`, so `hevc.go` emits none and a test walks every sample's NAL
units to prove it. Read the parser for your codec before deciding what a sample contains.

**Appearance may degrade; capability may not.** hi265's pattern encoder codes one flat colour per
16-sample coding tree unit at 8-bit 4:2:0 — what its own generator writes, and not what any
broadcast encoder writes, since x265 uses 64-sample units at every preset. So the ordinary live
HEVC stream gets a flat mid-grey IDR with no legend rather than SMPTE bars, `Supports` still answers
true, and one log line per Configuration names the field that took the bars away (AD-3). A backend
that refused instead would make the track `DEGRADED` and publish nothing through an outage, which
is the outcome #24 exists to prevent.

**A refusal has to be decided before a frame is encoded, so it is a mirror, and a mirror needs a
guard.** `Supports` must not cost an encode, and a degrade discovered by a failed encode would be a
failed fill at the moment a channel is concealing an input loss — so `supportedHEVC` and
`patternRefusal` restate hi265's own validators rather than calling them.
`TestTheHEVCRefusalsAreTheOnesHi265Makes` puts sixteen mutated parameter-set shapes through both and
fails when they disagree in either direction. Copy that shape; a restatement without one drifts at
the next bump.

**Check what the encoder refuses against a real stream, early.** hi265 v0.5.0 declines to write a
P slice for a stream with `weighted_pred_flag` set, because the slice header then owes a
`pred_weight_table` it does not write — and x265 enables weighted prediction from the `veryfast`
preset upward, so ffmpeg's own default `medium` has it set and only `ultrafast` escapes. Both of
this repository's committed HEVC captures carry it, so an HEVC channel fills only where the encoder
was configured with `weightp=0`. hi264 writes the AVC
equivalent, so this is a gap between two sister libraries rather than a fact about HEVC. Encode a
capture with the real encoder and put its parameter sets through the library before planning
against a feature list.

## 4. The gates, and what to run when

`make check` is the only build path — CI runs it and holds no knowledge you don't have locally. It
is hermetic but for one target and one first run: build, `go test ./...`, `go vet` + pinned
`golangci-lint`, the two `pkg/api` gates, `internal/slate`'s silence-frame check (`silence-check`),
the convention greps (`conventions`, which include a row in `docs/architecture.md`'s build-unit
table for every package under `internal/`), the Python PR-body, verdict-parser and tsfeed tests,
and the alert-rule evaluation (`alerts-test`: promtool, built once per user from the Prometheus
module the Makefile pins, which that first build downloads). The exception is `doc-refs`, which
fetches both remotes' refs to prove that every commit, branch and tag a Markdown file cites is still
served by one; from a `git archive` copy and under GitHub Actions it says it skipped. Everything
else is an explicit lane. The decision table:

| You touched… | Run before pushing | What catches you if you don't |
|---|---|---|
| anything at all | `make check` | CI, identically |
| `pkg/api` | `make generate` then `make check` | `api-freeze` (stale table), `api-deps` (imports) |
| added or removed a package under `internal/` | a row in `docs/architecture.md`'s build-unit table, then `make check` | `conventions` |
| a doc that cites a commit, branch or tag | `make doc-refs`; a record's dead reference gets a row in `docs/internal/README.md`'s dead-reference table, never an edit to the record | `doc-refs`, in `make check`, in a checkout and not in CI |
| a pull request's body | `python3 hack/prbody/prbody.py body.md` before `gh pr create --body-file body.md` | nothing yet: a PR does not exist when `make check` runs, and CI is off until the Actions quota resets |
| a golden's expected bytes | `make golden PKG=./internal/<pkg> RUN=<Test>`, review the diff | the golden diff in `make check` |
| box/fragment layout in `packager` | `make oracle-check` (needs Docker) | oracle drift vs GPAC + Shaka — nightly, or a reviewer |
| the committed captures' derivation (`internal/channel/gen.go`) | `make fixtures` + `make fixtures-check` (needs ffmpeg) | `fixtures-check`, manual cadence |
| concurrency, goroutine lifecycles | `make race` | the nightly `race` job |
| added a `Fuzz*` target | nothing — `make fuzz-targets` enumerates via `go test -list` | the nightly matrix discovers it automatically |
| timing, channel, store, or anything playback-visible | the relevant live lane: `make live RUN=<Test>`, `make live-player` | nothing hermetic — this is the class of defect the unit suite provably missed 27 times in M1 |
| HLS manifest shape | `make conformance` against a running ladder (macOS) | `make macos-check`, which since #94 exits nonzero on a measured MUST — and, if nobody runs that either, the finding later and publicly |
| DASH manifest shape | `make dashif-check` (needs Docker), then commit the evidence it rewrites | `make check` — a committed `*.mpd.golden` with no DASH-IF verdict for the bytes it holds now fails `conformance-verdict-check`; the validator run itself is nightly |
| the AAC silence frames under `internal/slate/silence/` | `make silence` then `make check` | `silence-check`, in `make check` |
| the AC-3/E-AC-3 silence frames beside them | `make dolby-silence` then `make dolby-silence-check` (needs ffmpeg) | `dolby-silence-check`, in the `fixtures-check` tier and **not** in `make check` — unlike the AAC frames these come out of an encoder, so the derivation is reproducible without being hermetic |
| `internal/slate`'s generated bytes | `make golden PKG=./internal/slate`, review the diff | the golden diff in `make check` — a changed slate byte is a changed regeneration, and a byte-identity gate in Milestone HA |
| a template under `hack/live/` | `make check` | `TestEveryLiveTemplateRendersToAValidConfiguration`, hermetically |
| the fill, the loss detector, the deadline backstop, or a renderer's frontier | **the whole of `make live`**, not one scenario | nothing hermetic. `make live` was red from #7 until #22 and nobody had run it, and its first full run after the fix found two more defects the unit suite could not see (#21's fourth and fifth faces) |
| an ingest reader, a door, or anything a sender's habits reach — a restart's timestamps, which track arrives first, what a connect carries | `make live-senders` (needs GStreamer and tsduck; ~2 h): the transport matrix over ffmpeg, GStreamer and tsduck, with the loss and encoder-restart cells ×`LIVE_SENDER_REPEATS` (10). `LIVE_SENDERS=ffmpeg,gstreamer` narrows it, `RUN=` picks a scenario | nothing — plain `make live` runs the matrix with ffmpeg alone, and every RTP lane but the matrix's is fed by tsfeed, which keeps counting its sequence across a loop and so could never see #294 |
| filler under sustained churn | `make filler-soak FILLER_SOAK_SECONDS=1200` (7200 is the criterion) | nothing — the soak is the only lane that counts spans against cycles |
| a channel's cost, admission, or anything that scales per channel | `make scale-load` (~10 min), and `make scale-soak SCALE_SOAK_SECONDS=1800` for growth | nothing — `make check` never starts twenty channels |
| a **transport's** per-input cost — a new door, a reader's buffering, anything that changes what one input holds | `make calibrate-weights CALIBRATE_TRANSPORT=<t> CALIBRATE_CHANNELS=<n>`, one arm at a time on an otherwise idle machine, then the slope between two channel counts | nothing — the per-input terms in `internal/hub/cost.go` are numbers from a sitting, and a transport whose cost moved reads as a budget that no longer prices what it admits |
| a listener's TLS: the `#TLS` block, `bind`'s wrap, or anything under `internal/output`'s acme path | `make tls-acme-live` (needs `pebble` on `PATH` — `go install github.com/letsencrypt/pebble/v2/cmd/pebble@latest`; the lane starts it and fails by name if it is missing) | nothing — `make check` is hermetic and never completes an ACME exchange, so the whole obtain/renew path is invisible to it. The hermetic tests in `internal/output/tlsmetrics_test.go` cover the metric wiring and the `GetCertificate` wrapper, and nothing else covers the exchange |

Four traps worth stating twice: `make golden` **fails by design** (the run that rewrote
expectations proves nothing — review the diff, then run `make test`); **never run two live
lanes in one worktree** — each lane's `build` prerequisite rebuilds `./fluxpackr` underneath the
other's running node; **a green `make check` says nothing about `make live`** — the live suite
is deliberately outside the gate, so a change to anything in the table's live row owes a full `make
live` run before it is called done, not a `RUN=` of the scenario it was aimed at; and **a `make
live` that hits its deadline leaves the machine dirty.** The suite outgrew go test's ten-minute
default in M3, so the recipe now names `-timeout $(LIVE_TIMEOUT_SECONDS)s` — and the reason that is
a knob rather than a shrug is what go test does at a deadline: it panics the test binary, which runs
no `t.Cleanup`, so every ffmpeg, tsfeed, legrelay and cmafposter the scenarios started is orphaned
onto the machine and the next run contends with the last run's feeders. A run that ends in
`panic: test timed out` needs the machine swept — `ps -Ao pid,comm` for `ffmpeg`, `fluxpackr`,
`cmafposter`, `tsfeed` and the test binary — before it is run again, and the numbers from any lane
that followed it are suspect.

## 5. Tool versions

The coordinates the gates and probes run with. The Go libraries are pinned by `go.mod` and move
only by a deliberate bump — `mp4ff` and `hi265` moved at the start of M3 (#100). The Go toolchain is
a *floor* in `go.mod` rather than a pin, so its row states both numbers. The rest are recorded here
because nothing in the build fails when they drift, and the external tools are the versions the M1
gates first ran with, re-observed whenever a lane runs again.

| Tool | Version | Used for |
|---|---|---|
| Go | floor `go1.26.6`, `go1.26.7` in fact | the toolchain; `go.mod` states a floor, not a pin — see below |
| `mediastreamvalidator` | **1.24.5 (686.23b-241115)** | the HLS gate, `make conformance` |
| GPAC MP4Box | `26.08-DEV-rev42-g2fd5a06ab-master`, image `gpac/ubuntu@sha256:1788b73c…0151a07` | the CMAF oracle, digest-pinned; the build string is what the container reports and what a bug report needs, since the digest says nothing to a person |
| Shaka Packager | v3.9.3 (`0a8ba4f`), image `google/shaka-packager@sha256:3cc287d8…de897e9` | init/decoder-config oracle, digest-pinned |
| DASH-IF Conformance | v2.4.1 (`4f818a06…d938f`), source archive SHA-256 `e59116c1…abc90` | offline MPD schema + Schematron gate |
| Docker | 24.0.2 | runs the oracle and DASH-IF lanes; never in `make check` |
| ffmpeg / ffprobe | 9.0.1 | test feeds and byte probes; commands in `docs/internal/ffmpeg-references.md` |
| Google Chrome | 141, and 151 for the last two sessions | Playwright-driven player runs |
| Playwright | 1.61.0 (node) | player automation |
| hls.js | 1.5.20 | pinned in `hack/player/index.html` |
| dash.js | 4.7.4 | pinned in `hack/player/index.html` |
| `mp4ff` | v0.56.0 | writes the boxes **and** reads them back in the manual probes; NFR-10's floor, raised from v0.55.0 by #100 for hi265 |
| `hi264` | v0.10.0 | the AVC slate: an IDR coded against the live SPS/PPS, P_Skip runs, the burnt-in text overlay (`internal/slate/avc.go`, `repeat.go`) |
| `hi265` | v0.5.0 | the HEVC slate, from M3 on. Pinned before a backend imports it (#100), so the surface it is planned against is asserted at compile time in `internal/slate/hi265floor_test.go`; it is what raises the `mp4ff` floor to v0.56.0, and it has no text overlay of its own (GEN-5 composes one from `hi264/pkg/yuv`) |
| `dash-mpd` | v0.17.0 | MPD rendering |
| `hls-m3u8` | v0.6.5 | playlist rendering |
| `gots` | v3.0.1 | TS demux |

Three of these deserve a sentence rather than a row.

**The Go row is a floor and an observation, not a pin.** `go.mod` says `toolchain go1.26.6`, and
under the default `GOTOOLCHAIN=auto` Go runs a newer *installed* toolchain as-is, downloading the
named one only when the local one is older. #100 measured that here: `go version` and
`runtime.Version()` in a binary built inside this module both report `go1.26.7`. So the toolchain a
`make check` ran under is a property of the machine unless `GOTOOLCHAIN` names one, and a green gate
is attributable to the floor rather than to an exact version — which is the opposite of what a
directive called `toolchain` reads like. Setting `GOTOOLCHAIN=go1.26.6` would close it, and that has
CI consequences, so it is recorded here as a recommendation rather than made inside a version bump.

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

**One outcome this validator cannot render, and the lane says so rather than going red.** DASH-IF
v2.4.1 reads an `xs:duration` by summing `intval()` of each field, so its resolution is one second:
`PT0.5S` is zero, `getEarliestUpdate()` then reports no live manifest, and no module's `LiveMPD`
hook runs — the document is still validated against the XSD and the Schematron in the same pass.
fluxpackr announces a quarter of the segment duration around a Configuration handover, which on a
2 s grid is exactly `PT0.5S`, so `dashif.py` drops that one outcome for documents whose
`@minimumUpdatePeriod` the validator reads as zero and records the reason against the document in
the committed evidence. Every other document must still carry all eight.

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
`internal/channel/testdata/` (that directory's README documents the two coexisting layouts). Four
captures now, and `capture-damaged.ts` is the one that is not a fresh encode: `capture.ts` with
three runs of video access units dropped by a recorded ffmpeg command under `-c copy`, so the
damage is the only difference between the two and audio is untouched by construction
(`docs/internal/ffmpeg-references.md`, "The damaged capture"). The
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

**Fixtures carry claims** (*review*, and *machine* for the bookkeeping: `internal/live`'s
`TestEveryFixtureClaimHasAMatrixRowAndAProvingTest`, in `make check`). M1's fixture monoculture kept
the hermetic suite green while live feeds, real browsers, and Apple's validator found the actual
defects. Before committing a fixture, answer six questions:

- What does each fixture make true by accident?
- Which fixture or mutator disagrees with each accidental property?
- Which property is live-only, and which explicit lane owns it?
- Which external observer could disagree with our parser/oracle?
- What named regression test and fixture claim will land with a live-found defect?
- Which fixture disagrees with "the next unit lands in the same position"? Every in-position
  damage shape owes a cross-boundary twin. #86 is the one that was missing: the damaged capture
  loses frames *inside* a position, so a hole that ran from one position into the next had no
  fixture at all, and the packager stretched a picture across it to the grid boundary.

An adversarial property a fixture proves gets a `// Fixture claim: <id>.` marker on the proving test
(`# Fixture claim:` in Python), enumerated by `grep -rn 'Fixture claim:'`. The
claim-to-capture-to-incident table is `docs/internal/ffmpeg-references.md`'s fixture diversity
matrix, and the gate holds the two against each other in both directions: a marker with no row is a
claim nobody reviews, a row with no marker is a claim nobody proves, and a row naming a test that no
longer exists is a claim whose owner was renamed out from under it. A third check,
`TestEveryCommittedCaptureCarriesAFixtureClaim`, holds each committed `testdata/*.ts` capture to a
row that names it, so a capture cannot land without its claim; the baseline
`internal/channel/testdata/capture.ts` is exempt, having no shape of its own (#428).

**Assert the kind, not the configuration** (*review*). A scenario that matches on a configured
value measures nothing the day the value's default moves, and reads its own silence as its finding
being fixed. The drain lane's concealed-row arm filtered for `"policy":"short"`; #89 moved the
default to `pad`, the arm stopped selecting any row, and it would have gone green over exactly the
defect it was written for (PR #90). Select on the kind of thing — every `segment.concealed` row,
whatever covered it — and assert the policy separately if the policy is the subject.

**A rate-limited announcer gets a scripted-clock test** (*review*). Any line, metric or alarm that
suppresses repeats owes a test that advances a `timing.ScriptedClock` across the suppression window
and counts what came out either side of it, including the folded count the later line carries.
`internal/channel/stages_test.go`'s `TestARecurringRefusalIsAnnouncedAgainWithItsCount` is the
template. #79 is the cost of not having one: one line per track for the life of the process turned
thirty refusals across four ordinary recoveries into two lines, and the two-hour soak's true count
is unrecoverable.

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
tick was *received*, so the next one will not be dropped — and `SettleTicks` the one an assertion
needs: the poll is *over*, so nothing the stage reads next belongs to a later instant. `Tickers()`
is for the one wait neither can express, that the consumer exists before the stepping starts.
`internal/channel/starvation_test.go`'s `awaitPoll` is the shape to copy. #20 is what the difference
cost: three tests green on a quiet machine and red under load, because a tick had been taken but not
acted on when the clock moved again. A green `make race` on an idle machine is not evidence against
this class; run the package beside a full suite run, or with a high `-count`.

**Live scenarios assert relations, not constants** (*review*). The switchover criterion is written
in units of the grid and the schema derives `lossTimeout` from the grid, so a scenario waits 2·d and
never `4s`: a literal would pin a constant the schema is free to stop deriving, and would pass on a
2 s template while saying nothing about a 6 s one. The same rule puts every fill assertion on the
instant the harness closed the tap, not on the channel's own `DEGRADED` edge — a timeout measured
against a number the same detector produced hides the presence threshold entirely.

**Land a timed signal off the producer, never off a playlist** (*review*). A lane that asserts on
*how far into a position* something happened is asserting on an uncontrolled variable unless it
chose where its signal landed — and a manifest cannot make that choice for it. An LL-HLS playlist
lists the position being **written**, so its live edge is an advertisement with two independent lags
in front of it: the packager opens a position 242–880 ms behind the wall clock, and the playlist
lists it a further 0.12–1.23 s after it opens (#183). A signal aimed there lands anywhere in roughly
the first three quarters of a position. `internal/live`'s `requireTheLiveEdgeJustTurned` reads that
edge, and it is still the only instrument that carries a grid **number** — use it to *name* a
position, never to land in one.

To land in one, read the producer's own event. `fluxpackr_segments_produced_total{channel,track}` is
moved by `internal/packager` in `closeSegment`, after the writer's `Complete`, so it moves at the
instant the packager closed the position it was writing and opened the next — which is the same
event a drain, a reconfigure or a stop then has to wait for again, with nothing published, listed or
rendered in between. `requireThePackagerJustClosedAPosition` (`internal/live/drain_live_test.go`) is
that wait, and the shape is the part to copy: it polls at 10 ms rather than through `WaitFor`'s
100 ms tick, and it **measures its own scrape gap and discards a completion it noticed late**, so
what a caller gets back is a landing inside a stated bound or a `t.Fatal` — never a wide landing
reported as a narrow one. Measured on the drain lane, ten consecutive runs each: off the playlist
edge the remainder was 0.46–1.06 s; off the counter it was 2.409–2.436 s, a spread of 27 ms on a
two-second grid (#192). The byte-identity lanes are the rule's second instance: `sharedPositions`
(`internal/live/srt_live_test.go`) leaves each side's newest listed entry out of the comparison,
because it is the one the packager may still be writing — measured as a fetch that blocked
429–845 ms against 1–3 ms for the entries below it (#219) — and the SRT/UDP lane reads the two
channels' anchors off their `interval.opened` rows before it fetches a byte, because a playlist
cannot say whether the same number names the same media.

**Two arms through one observer** (*review*). A scenario that asserts an absence — no gap taken
back, no flap — runs a second arm through the same observer with the opposite expectation (ten flips
against zero, one span against zero), so an observer that always sees nothing fails the second arm
and one that always sees something fails the first. That is a mutation test by construction, and it
is why the gap and flap lanes need no separate mutation. When it is a *third* arm that finds the
defect — the gap test's 3·d arm, which reproduces hermetically the span that opens and closes inside
one completion and that neither operator-shaped arm could form — the test should say so.

**A test origin carries the production seams** (*review*). `internal/channel`'s test origin was
built without a slate generator, so every scenario in the package left the regeneration path
unexercised, and a regenerated position behind an `EXT-X-GAP` was invisible to `make check` until
`make live` found it. Build a test's delivery edge through the wiring function the composition root
uses — `cmd/fluxpackr`'s `newOrigin`, which is a function for exactly this reason (#15) — and hand
it the run's own generator.

**A feeder must be able to produce the change the lane names** (*review*). Before building a lane
around a mid-stream format change, establish that the feeder can put that change on the wire *by the
carriage the lane claims to measure*. Two measured facts about `ffmpeg` and Enhanced RTMP, and both
of them look like a working lane:

- **`ffmpeg` cannot drive an eRTMP adoption lane at all.** Its RTMP output writes the sequence
  header at connect and never re-announces it mid-stream, whichever path is in use. A
  `gortmplib.ServerConn` probe fed by `hack/tsfeed`'s own splice and relayed by
  `ffmpeg -c copy -f flv` carried 148 frames across the splice and exactly **one** sequence header
  on each path — one `VideoExSequenceStart` for HEVC, one legacy `VideoTypeConfig` for AVC (#167,
  #187). There is no out-of-band announcement on the wire to observe, so the lane's subject does not
  exist.
- **And a lane fed by it would have passed anyway.** Of those 148 frames, **3** carried parameter
  sets *inside* the access unit, under two distinct SPS hashes — x265 repeats its headers at each
  IDR and the FLV muxer keeps them. The Configuration would have opened, every document assertion
  would have held, and the lane would have credited the extended sequence header for a boundary the
  **in-band** copy produced. That is #172's defect in a different transport: a lane passing for a
  reason that is not the one it names.

The lane that does measure that door is `internal/live/ertmpadoption_live_test.go`: a publisher of
this repository's own on gortmplib's client, announcing by a mid-publish `VideoExSequenceStart` and
putting a parameter set in **no** access unit — and it counts the parameter sets it emits in band, so
"there was no in-band copy" is evidence taken on the publisher's own side rather than an inference
from the wire. `hack/tsfeed/README.md`'s splice is the transport-stream half of the same question and
is not relayable here.

## 7. Debugging playbook

- **Is the channel alive?** `curl -s localhost:8080/api/streams | jq`, then
  `fluxpackr_segment_freshness_seconds` and `fluxpackr_channel_state` on `/metrics`. Freshness
  climbing while requests look green is the exact failure the metric exists for. Its clock starts
  at successful segment completion; a stricter definition (time since the last published segment's
  nominal end) is planned for a later milestone.
- **Encoder-side suspicion:** `fluxpackr_reanchors_total` (restarts), `fluxpackr_pts_implausible_total`
  (broken timestamps), `fluxpackr_track_missing` (a ladder leg gone).
- **Node-side loss:** `fluxpackr_units_unanchorable_total` — media whose timestamps corroborate each
  other and that this node dropped anyway, because the track could neither break the channel anchor
  nor be given a map of its own. It reads the opposite way from the counter above it and is kept
  apart for that reason (#233).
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
  fired before media arrived. Start the feed, confirm frames, then the node. The exception is a
  channel that declared `frameRate`, every video track's `resolution` and every audio track's
  `channels`: it opens on slate and has no start deadline. A channel that declared *some* of that
  fails at load, naming the leaf that would complete it.
- **Is the channel on slate, and since when?** `fluxpackr_channel_state{state="FILLER"}` for the
  whole channel, `fluxpackr_segments_filled_total` per track for the partial case, and the
  `filler.opened` / `filler.closed` rows for the history. The node logs every timeline row it
  appends, so `grep 'msg="timeline event"' | grep type=filler` is the record when no adapter is
  attached; `at=` on the row is the grid boundary the span starts at, earlier than the log line's
  own timestamp by up to a loss timeout, deliberately.
- **`segments_missed_deadline_total` moved by exactly one per track during an outage, then
  stopped.** That is the feature (#22), with its one sharp edge: the position the loss landed in
  holds real media up to the cut, so the fill cannot write it, and the deadline backstop completes
  it short two positions later and counts it (a `segment.concealed` row, policy `short`). Every
  position after it is filled before the backstop can reach it. The counter now means "what the
  filler could not cover", and a test or an alert that used it as the outage signal wants
  `segments_filled_total` instead.
- **An `EXT-X-GAP` over bytes the origin serves, or a gap that disappears between two polls.** The
  #21 class. The backstop's grace, both renderers' frontiers and the fill's backfill bound must be
  one number, and that number is `timing.DeadlineGraceSegments`; a fifth reader with its own copy is
  how it recurs. `internal/channel/gap_test.go` asserts all three faces at three loss timeouts, and
  `make live RUN=TestAGapIsNeverTakenBackAtAnyLossTimeout` is the lane that found the last two.
- **A regenerated filler position differs from the live one.** Only the `mfhd` sequence number is
  excused (#16, a running counter). Any other byte is either a determinism bug in `internal/slate`
  — it reads no clock and holds no state, so start with `TestSlateIsAPureFunctionOfItsArguments`'s
  golden — or a `SlateSpan` rebuilt wrongly from the timeline in `internal/output/filler.go`.
- **A filler span 404s after it left the ring.** The origin regenerates only through the
  `SlateSource` the composition root hands it, and only with the generator instance the channel
  filled with (`channel.Slates`). `cmd/fluxpackr`'s `newOrigin` is the wiring; #15 is the time it
  was missing while every piece of the path was individually correct and covered.
- **A concealed segment is not a filler span.** A `segment.concealed` row marks a position whose
  media stopped short on a live channel (GEN-8), and that position is archived whole;
  `filler.opened` marks dead air the generator served, and nothing is archived. A concealed position
  showing up as a filler row, or the reverse, is a bug in whichever writer produced it.
- **Players stall while `channel_state` never left `LIVE` and the timeline shows no span.** Read
  the `segment.concealed` rows (#70) and the `policy` on each. Under `gopPolicy: "short"` a flapping
  link conceals every position short, the media playlist lists each at the duration it holds, and
  the stall is the hole between one short segment and the next — which is why `short` is no longer
  the default (#89). Under the default `pad` the tail is covered and a stall here means a *lost
  head* instead: `pad` has no picture from that position to hold, so it publishes nothing and the
  position is `EXT-X-GAP`. `gopPolicy: "splice"` is the configuration answer to that one. A video
  segment that starts on a non-sync frame is a packager bug, since #70 — the lost-head rule in
  `internal/packager/gop.go`.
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
state is the mean of the first segment or two, kept for the rest of the session. One keyframe per
position is a noisy enough sample that Apple's validator measured that frozen mean 10.88% out over
five minutes. `BANDWIDTH` is an upper bound, so it stays honest for the session and is the number a
player scrubbing needs.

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

The measurement behind the guide's rule, from one HDR10 channel in one tab dragged between two
screens under Safari 26.6 on macOS: on the built-in display, where `(dynamic-range: high)` answers
true, playback reached `readyState` 4 with 614 frames decoded and none dropped; on an external sRGB
monitor, where the same query answers false, the element stayed at `readyState` 1, decoded nothing,
and reported `MEDIA_ERR_DECODE`. Both readings came from the same channel in the same session, which
is what makes the refusal a decision about the display rather than a fault in the stream.
`docs/internal/m3-codecs-hdr-verification.md` carries the run.

**The capability APIs cannot make this decision, and answer confidently anyway.**
`MediaCapabilities.decodingInfo` and `canPlayType` describe the decoder, which is display-independent,
so neither knows what the page is being shown on — which is why `decodingInfo` reported
`supported: true` on the display that then threw.

**Authoring 9.16 is met unconditionally** — "The VIDEO-RANGE attribute MUST be specified unless all
variants and renditions are SDR" — because the packager writes the attribute on every video variant
whatever it is fed. 1.24's "SDR streams MUST be provided" is the half that has to come from an
encoder. A mixed ladder would be a poor answer to it even if the MPD could express one, since the
viewers it is for are the ones who should never reach the HDR variant at all.

### 8.4 The fill's two thresholds, the backstop and the seam

**Why a raised `lossTimeout` opens a band of gaps.** The deadline backstop rules a position missing
once the clock is two positions past it, and the fill will not write below what the backstop has
already judged. Those two rules meeting at one number is what stops a gap ever being advertised over
bytes the origin serves — so a timeout longer than the backstop's grace hands the positions in
between to the backstop before the fill is entitled to them. At the derived default of 2·d the band
is empty. Issue #25 carries the measurements and the fix that would remove the edge.

**And why a lowered one does not.** The timeout bounded the reach as well until #176, on the reading
that the span a fill repairs is the span the channel spent deciding. It is not: a re-anchor is pinned
to the first video IDR after the break (ADR-0002) and audio needs no random-access point to resume,
so the audio arriving through that wait maps below the new anchor and is dropped, and the track is
then further behind the live edge than the outage put it. On the failover lane's one-segment timeout
that cost one audio position per switch-back, twenty of twenty. `fillBacklog` is the backstop's
frontier alone now, which is where the rule above already said it was.

A position's mark never changes once it is listed: whichever producer moves above a position nobody
has ruled on records the missing span before its own first chunk lands, so no playlist can list a
position whose fate is undecided (#27 — before it, a position whose boundary IDR the cut took was
listed unmarked for one poll and marked on the next).

**What `hysteresis` is applied to.** It is the minimum spacing between one track's transitions in
either direction, measured from the last transition rather than from the last packet. A return
shorter than the window does not end a fill and does not start a second span (#71), and a frame the
demux held across the cut cannot end one either, because it carries a pre-cut arrival stamp (#72).
The flap lane toggles the input every 500 ms for 30 s at the 5 s default and observes exactly one
transition; the 6 s off / 2 s on lane observes one span.

**Where the slate ends and the feed begins.** The tick fills up to the position the clock is in,
while returning media lands at the position its own timestamps map to — later than the clock by the
anchor's snap residual, up to one d — so on every recovery the fill has already reached the position
the feed comes back into. Media for a position the fill wrote is dropped, and the live run begins at
the first position the fill did not write. From the first returning unit on, the tick stops running
ahead of the feed: while real media is flowing on a track, the generator writes only the positions
the feed skips. Before #79 it did not, and every recovery on a healthy feed refused one or two
positions per track — tripping runbook A7's zero-tolerance ticket with no upstream cause — while
media returning into a position the fill still held *open* was appended behind the slate, a hundred
frames in a fifty-frame position, counted by nothing.

Both thresholds are evaluated on the tick the packager already runs twice per segment. There is no
timer and no separate goroutine, which is why every threshold is exercised against a scripted clock
rather than by sleeping.

**What the silence clause measures, and the lead that is not silence.** A live channel's anchoring
stage is a delay line: it holds every placed unit until the wall clock reaches the grid position it
landed on, so an encoder's opening burst is published at the rate it plays rather than the rate it
arrived (`timing.StageOptions.PaceToArrival`, bounded at thirty seconds of lead). The lead that
establishes is fixed for the Interval, and it sits between the two readings the silence clause
compares: the unit's *arrival* stamp, which is what the clause ages, and the instant the packager
accepted it, which is when the poll runs. Past a lead of one threshold the two used to ping-pong —
the poll aged a stamp past the bound and stalled the track, the paced unit already on its way
cleared it — so a channel that never dropped a frame wrote two timeline rows a second for as long
as it ran. The clause asks both halves now: nothing accepted for this track since the previous poll,
*and* the last unit that was accepted older than the threshold. An input that really stopped
delivers nothing between two polls, so the verdict is unchanged where it matters, and
`starvationThreshold`'s promise — a verdict by `d` after the last accepted unit — still holds,
because two polls is `d`. #185 has the measurements, and the lead is also why a live channel's
`segment_freshness_seconds` settles at a small non-zero value that differs from run to run rather
than at the same number every time.

**`SourceLost` is authoritative where a transport can see one.** GEN-7 and MEDIA-2 specify that it
drives the switchover directly, since a closed socket is a fact rather than an inference, and since
#14 that path is wired to the running channel: an event-bearing loss opens filler without waiting out
`lossTimeout` at all. On UDP and RTP it almost never fires — they are connectionless, so a sender
that goes away produces no read error — which is why the guide tells an operator to expect the full
timeout. What the wiring buys there is bind failures, read failures and the rebind after each.

On the three contribution transports it is the **ordinary** path, and the difference has been
measured rather than argued: six SRT readings from the instant of the disconnect to the instant
`fluxpackr_channel_state{state="FILLER"}` was observed — 33.54, 41.23, 51.19, 51.59, 66.08 and
75.54 ms — on a channel whose `lossTimeout` was 10 s. The spread is the scrape interval and not a
threshold being approached; the worst reading is 133 times inside the criterion of one segment
duration. The counterpart is an *absence*: on UDP there is no `the input went away; rebinding` line
at all, because the socket stays bound and silent, and that absence is the whole of the
difference.

### 8.5 Cold start: what "matching" means, and the HEVC measurements

**Matching is the init-defining fields agreeing, not the parameter-set bytes.** It used to be the
bytes, and that is what made adoption without a boundary reachable for audio and unreachable for
video *by construction* — a Configuration keyed on the bytes turns every re-emission into a
boundary, and no ordinary encoder writes this build's sets (`internal/channel/generation.go`). It is
keyed on the fields now (m3-contribution AD-8): the sample entry and codec string, the resolution,
the chroma format and bit depths, the colour description, and for audio the sampling rate and
channel count. So an encoder that re-emits its sets with a different bitrate in the SPS VUI is
absorbed, and the out-of-band adoption lane measured it — two libx264 encodes at 800 and 1100 kbit/s,
identical in size, rate, GOP, profile and level, SPSs of 37 and 39 bytes diverging inside the VUI's
`nal_hrd_parameters`, spliced at a PAT boundary: `format_changes_total` moves at the ingest edge and
nothing downstream does, over 383 samples of both documents. Agreeing fields are not enough on
their own: `absorbs` also requires `sameSliceShape`, every SPS field a slice is parsed or
reconstructed with and the PPS whole, for AVC when the opening sample carries no sets of its own
(#373) and for HEVC always, since the demux strips an HEVC sample's sets on every transport
stream (#377). The VUI is left out, which is where a bitrate lands.

The cold-start join is still a boundary, and the reason is the one thing a field comparison cannot
absorb: slate is coded AVC **Baseline** and x264 defaults to **High**, which is a difference in
`profile_idc`, which is a difference in the codec string, which is a field a decoder is selected by.
No comparison that got this right could absorb it.

The frame rate is compared too, and from the **grid** rather than from the records — an SPS's own
rate is optional, often absent, and behind a VUI flag nothing here reads. So a stream with identical
records but a different frame rate does not silently keep the declared grid; the contradiction is
logged once with both rates written as exact ratios, and the declaration is kept.

The HEVC join was measured on a real node with libx265 4.3+1-e9b8812 under ffmpeg 9.0.1, at
1280x720p25. The synthesised sets are hi265's — a BT.709 VUI, a fixed Level 3.0, a 16-sample coding
tree block — against x265's own colour description, a level it computes and a 64-sample block. The
channel opened `configID 1` on the synthesised sets and `configID 2` when the encoder arrived, with
the multivariant's `CODECS` moving `hvc1.1.2.L90.B0` → `hvc1.1.6.L93.90`:

| | VPS / SPS / PPS |
|---|---|
| `configID 1`, synthesised | `40010c01ffff01…5a2c09` / `42010101…5aa00280802d172d6f089a8080808040` / `4401c07180a480` |
| `configID 2`, x265 | `40010c01ffff01…5d959809` / `42010101…5da00280802d165959a4932bc05a020000030002000003003210` / `4401c172b46240` |

Two Configurations and not #77's three, because the audio half genuinely matched: the example
declares `channels: 1` against a mono feed, so the AAC record is `EYg=` in both.

**The `weightp=0` condition.** x265 enables weighted prediction from the `veryfast` preset upward, so
ffmpeg's own default `medium` has it set and only `ultrafast` escapes; a P slice in such a stream owes
a `pred_weight_table` (ISO/IEC 23008-2 7.3.6.1) that hi265 v0.5.0 does not write, so it can code no
P-skip and there is no filler run. Measured both ways from the same cold start: with `weightp=0`,
`FILLER` and no `EXT-X-GAP` before and after the feed stops; without it, `DEGRADED` and every video
position `EXT-X-GAP` after the feed stops.

**The picture after the join.** hi265's pattern encoder draws one flat colour per 16-sample coding
tree block, and x265 writes 64-sample blocks at every preset, so the bars and the overlay are
reachable only against hi265's own synthesised sets. Decoding one filler segment from each
Configuration of the same channel: 67 distinct luma values before the join, and exactly one — 128,
flat mid-grey — after it (AD-3).

**The level ceiling is advisory.** hi265 v0.5.0 writes `general_level_idc = 90` — Level 3.0 — at
every size and every rate, where hi264 computes one. Level 3.0 carries 983,040 luma samples per
picture and 33,177,600 per second (ISO/IEC 23008-2 A.4.1, Table A.6), so 1280x720p25 fits and
1920x1080 and 1280x720p50 do not.

On the timing GEN-5 asks for: the HEVC channel opened its Configuration 4.00 s after process start
and published its first filler segment 5.10 s after it, on the same `filler.lossTimeout` the AVC half
waits. The AVC cold start reached air within eleven seconds of process start (4.3 s by hand), every
advertised position answering 200 once #23 had moved the fill's first position to the Configuration's
handover — a sweep of the start phase across one whole grid position went from 8 of 20 runs failing
to 0 of 20.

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

**The lost-head rule.** The packager never opens a segment on a non-sync unit. #70 measured what
happened when it did: eleven undecodable frames published ahead of the slate's IDR, a half-second hole
at every boundary, both players stalled.

**Why the default covers the position rather than admitting the shortfall.** The grid puts position N
at `[d·N, d·(N+1))` and the next position's `tfdt` at `d·(N+1)` however little media this one holds,
so a position covered to a quarter second leaves a hole that neither manifest view can state.
Advertising the honest quarter second contradicts the timeline the segments are laid on — a player
that follows `EXTINF` seeks to `.25` and finds media at `2.0` — and advertising the nominal two
seconds lies about the media instead. Apple's validator names both as MUST failures:
`Playlist vs segment duration mismatch` for the first and `Framerate change without discontinuity tag
detected` for the second, because it reads a segment's frame rate as its sample count over its
`EXTINF`. DASH's `$Number$` template cannot express either. `"short"` remains the right answer where
an archive must hold only what arrived; it is not conformant on this grid, and choosing it is choosing
that (#89).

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
way: the same choice, made because the numbering ended rather than because a frame was lost. A
position that received nothing at all is not concealed — there is nothing to continue, and the
missing-segment backstop records it as it records any other.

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
ones a filled segment shares (GEN-4), so this packager cannot add the promise. No tagged hi264 release
builds the message either; `GeneratePicTimingSEI` is on untagged `main` only. HEVC has no such
prerequisite: every generated picture carries a Time Code SEI (payload type 136, ISO/IEC 23008-2
D.2.27), the segment's IDR and each of the skipped frames behind it.

### 8.8 The grid is arithmetic, so it comes back identical

`docs/user-guide.md` section 9 states what an operator plans a deploy around; §8.8 to §8.11 are the
mechanism under it — why the grid needs no storage, what the volume remembers, what the two
manifests can say about a hole, and which of it changes under HA.

`availabilityStartTime` is not a value the node computes at startup and remembers. It is the Unix
epoch, which is where the grid counts from (TIME-1), so every manifest this build has ever published
carries the same attribute, byte for byte:

```xml
availabilityStartTime="1970-01-01T00:00:00Z"
```

Segment numbering follows from the same origin: segment `N` covers `[d·N, d·(N+1))` measured from
that epoch, so the number a restarted node publishes is `floor(now / d)` and nothing else. Restart a
node under an untouched feed with 2-second segments and the first position it advertises is
`unix_seconds / 2` for the second it came back in — continuing the sequence the process before it
was publishing, because both processes were reading the same clock against the same grid rather than
handing a counter between them.

That is why the interesting assertion is on **bytes and not on values**. Two nodes that agree a
manifest starts "at the epoch" but render it as `1970-01-01T00:00:00.000Z` and
`1970-01-01T00:00:00Z` have not agreed on anything a CDN can cache or a byte-identity gate can pass,
and a test that parses both sides into a `time.Time` before comparing would call that agreement.
`TestANodeRestartRepublishesTheSameGrid` therefore compares the raw `availabilityStartTime="…"`
substring lifted out of the two documents.

### 8.9 The DVR window is memory, so it comes back empty

Everything a player can seek back into lives in the node's RAM ring, and a process that exits takes
it with it. With no `segdir` configured that is the whole story: **after a restart the only depth
the channel has is the depth it has rebuilt since the restart**, growing at one segment per `d`
until it reaches the configured `window` again. On a 20-second window and 2-second segments that is
twenty seconds of a channel whose advertised time-shift depth is visibly short of what the
configuration asks for.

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
one node's: point two nodes at the same `segdir` for the same channel and the second now resumes the
first's live namespace instead of taking one of its own, and writes over packs the first is still
serving (§8.11).

A restart quick enough to land inside the partition the previous run was writing used to reopen that
partition's pack and write its own segments into it, losing up to ten seconds of the old run at the
2 s default. It does not any more: the resumed run writes a second pack beside the kept one
(`{partition}.1.pack`), the kept pack is left byte for byte as it was committed, and a partition
still leaves the volume whole — every pack that holds it is unlinked together. Those positions are
advertised now, which is what makes overwriting them a real loss rather than a bookkeeping one.

What all of that buys is the bytes **and**, on a restart that resumes, the advertised window with
them. That is §8.10's distinction and the one an operator plans a deploy around.

### 8.10 What a player actually sees

**A restart is four states to a player, not one stall.** Measured by polling the media playlist
every 100 ms from the instant the node was relaunched, three consecutive runs, on a channel with no
`segdir`:

| From the relaunch | What a playlist request gets |
|---|---|
| before | connection refused — the process is genuinely down, ~0.3–1 s |
| 0–1 s | `404`, `no configuration is open for this channel at that instant` — the origin is up and answering |
| 1–3 s | the Configuration is open and its first segment is not complete. A request that reads the clock is **held** until that segment completes and then answered `200` with it listed — every document: both media playlists, the multivariant playlist and both MPDs (#338, see below). A restart without `segdir` takes the same path; the node-restart lanes read the MPD in it and are answered by the hold. Before #338 this state was `200` with **zero segments**, and `dash/timeline.mpd` `404` (#322) |
| 3 s+ | `200`, one segment, then two, then three — one per segment duration until the window is whole |

**The third state is held, not served (#338).** A player that loads in it used to get a document
with nothing in it, and none of the three reference players recovers from that: Safari's native
engine fails the zero-segment playlist with `MEDIA_ERR_DECODE` (3/3; it requests no init or
segment, and the same playlist served by hand fails the same way), hls.js 1.5.20 raises a fatal
`levelEmptyError` when the empty state outlasts its reload (2/7), and dash.js 4.7.4 on the
`$Number$` document asks for the first segment before it is complete and freezes on error 27 (2/4).
Answering `404` there instead is no better: Safari gives up on a first `404` with
`MEDIA_ERR_SRC_NOT_SUPPORTED` and hls.js does not retry one on the multivariant playlist (6/6
fatal). So the origin holds the request instead, which is LL-HLS's blocking playlist reload
applied to the one moment a document has no segment at all: `serveManifest` re-renders every
100 ms (nothing notifies it; the packaged-through watermark is read, not watched) and answers as
soon as the document lists something. On the #338 rig every player loaded in that window played:
Safari 3/3, hls.js 7/7, dash.js 3/3 on `$Number$` and 4/4 on `timeline.mpd`; a request arriving at
the open instant was held 1.1–1.9 s over eight cold starts.

The hold is bounded at **1.5·`d` + 0.5 s** (3.5 s at `d` = 2 s). One `d` because a Configuration can
open at the start of a segment; half a `d` more because a channel on slate completes a position on
its sink's deadline poll, twice a segment, and the first segment was listed up to 828 ms after its
grid end over eight cold starts; half a second for packaging. Past the bound a request gets the
`404` `nothing is complete yet that this manifest could list`, as does a request that pins `?nowMS` (its instant cannot change by waiting),
and one beyond the 1024 an origin holds at once. The bound matters twice downstream. A CDN in
front holds its origin connection for the hold, so its origin read timeout must exceed the bound:
CloudFront's default is 30 s. And a player's own first-byte timeout
must too: hls.js 1.5's is 10 s on a media playlist, which the bound stays under up to `d` = 6 s.
`fluxpackr_delivery_manifest_holds_total{outcome}` counts each hold by how it ended.

The third run shifted every boundary by a second; nothing else varied. **With `segdir` configured
and a declaration that did not change, the fourth state is different**: the first populated playlist
is not one segment growing to a window, it is the window the volume already holds — media sequence
at the oldest committed position, `EXT-X-GAP` over the seconds the restart itself cost, and the new
positions arriving on the end of it. The first two states are unchanged, because they are about a
process coming up and not about what it has to say once it has; the third does not occur, because
the first `200` already carries the inherited window — measured by hand on 2026-09-11, `404` at
+0.3 s and a thirty-position playlist with `EXT-X-GAP` at +1.6 s, never a `200` with no segments —
so a client has a conformant start position at once. **That second is a `404`, and
the channel exists.** The read side answers it because no Configuration is in force at the view
instant yet, which is the same answer a channel nobody ever configured gets — from the read side it
is the same fact, and a client already playing the channel is the case that answer does not fit. A
correct `availabilityStartTime` over an empty timeline is not a successful restart either, which is
why the tests below check that the advertised positions arrive and fetch, not only that the header is
right. Nor, on a node without `segdir` or across an edited declaration, does the fourth state end
the wait: a client is told not to start less than three target durations from the end, so against
`TARGETDURATION:2` the playlist offers no conformant start position until it holds three segments —
roughly 6 s from the origin's return. A restart that resumes skips that wait with the third state.

**Whether a player rides that out is the player's own policy, and they differ.** Safari's native HLS
engine keeps asking and resumes on its own within a few seconds, which is the useful control: the
origin is not publishing anything unplayable. The two JavaScript players at their defaults conclude
the rendition is gone and stop. hls.js 1.5.20 raises a network error and marks the level dead —
`levelEmptyError` with `fatal=true`, also seen as `levelLoadError` and `audioTrackLoadError`. dash.js
4.7.4 reports `error 25` and `error 27`, manifest and segment load failure. Seven reproductions in
all — by hand in Chrome and in Safari, and under Playwright on both HEVC and AVC, so it is not
codec-specific — and every one of them agreed: MSE players stall and stay stalled, Safari native
recovers. So a client sitting at the live edge across a restart sees one of two things, and which one
is decided entirely by its retry policy: **a stall of roughly the restart plus one segment if it
keeps asking, or a dead player that needs a page reload if it does not.**

**The retry is the client's obligation, and it is concrete.** A client must treat a `404` or a live
playlist with no segments, on a channel it was already playing, as transient and reload it: the state
to code for is "not yet", and it lasts a few seconds. For hls.js that means calling `startLoad()`
after a fatal network error rather than leaving the instance where the error left it
(`recoverMediaError()` is the media-side counterpart). `hack/player`'s page does neither, which is
why a player in that tab never comes back on its own and a hard reload brings it straight back.

**A request into the DVR window is where `segdir` decides the answer.** Without it, a URL a player
held from before the restart is a `404`: the bytes were in the ring. With it, that same URL serves
the identical bytes it served before the restart, all the way down — a restart landing inside the
previous run's last partition writes beside its pack rather than over it (§8.9), and a graceful stop
seals the partition it was filling, so a rolling deploy loses nothing but the seconds the process was
down.

**And the manifests say so.** A restart that changed nothing resumes the namespace those packs are
under (§8.9) and then reads what is in them: every committed pack carries its own index of segment
numbers, so the run knows the positions rather than a depth. It hands its Configuration's numbering
over where that media begins, states each track's produced-through at its own highest committed
position, and records the seconds it was down as a missing span. Both documents render that as one
window: the media playlist lists from the oldest surviving position with `EXT-X-GAP` over the
outage, the MPD's `timeShiftBufferDepth` reaches the same distance back and its `SegmentTimeline`
breaks either side of the same hole. "Full" after a restart therefore means the configured window,
minus the outage, minus anything the previous run never committed — a gap *behind* the live edge,
which a player skips, rather than a window growing from zero in front of it.

One document cannot mark the hole, and that is not new. `/dash/manifest.mpd` is the `$Number$`
template: a client derives every URL from `availabilityStartTime` and `d`, so there is nothing in it
to hang a gap on, and its depth spans the outage exactly as it spans any in-run outage — a client
using it gets a `404` at those positions and moves on, which is `$Number$`'s own mechanism for a
missing segment (ADR-0012). `/dash/timeline.mpd` breaks its `S` run there and the media playlist
flags it, so a client that wants to be told chooses one of those. The restart changes nothing about
this: it is the same answer the same three documents give for a track that stalled for ten seconds
while the node stayed up.

**A restart with an edited declaration is the other case, and there the older reading applies in
full.** It mints a namespace of its own, inherits nothing, and both manifests begin at the live edge
and refill at one segment per `d`. The previous Configuration's packs are still on the volume and
still fetchable by a URL somebody already holds — but the init that describes them went with the old
namespace, so only a client already holding it can decode them, and no document sends anyone there.

That asymmetry is what #39 found and what #119 answered. DASH hands a client arithmetic — an
`availabilityStartTime`, a duration and a depth — so a restarted node could keep advertising the
whole configured depth on the strength of the packs on the volume, while HLS enumerates and its
media playlist began where the new Interval took its numbering over. One segment set, two documents,
two different answers to "how far back may I seek". The fix was to clamp the MPD to the timeline
this Configuration has produced, and it still is: the clamp is read off the log rather than off the
store, so what changed is what the log says. A resumed Configuration's log says its numbering began
where the volume's media does and names every hole, which is the sentence `timeShiftBufferDepth`
could not say on its own — so the clamp follows it down and both documents agree, at the width the
bytes actually support. A minted one's log says it began at the live edge, and the clamp holds both
documents there. A node that has *not* restarted is untouched either way: its Configuration was
opened further back than any window it has been running longer than, so it advertises the depth its
operator configured.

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
projection asks what Configuration the log already holds and compares it against what the stream
revealed: the same grid, track set and parameter sets is a resumption and reuses the namespace, and
anything else mints `ConfigID + 1` and a new Interval (ADR-0004). In the standalone profile the log
is in-process, so a restarted node projects an empty log and has nothing to compare against: the
projection on its own answers ConfigID 1 every time, whatever the operator edited in between. What
corrects that is the volume rather than the log, in two parts. Every ConfigID a sink *mints* is
raised above the highest namespace `segdir` already holds for that channel, so a restart with an
**edited** `segmentDuration` or track set lands on a prefix of its own instead of writing a second
format into the first one. And the `.configuration` record beside those namespaces (§8.9) carries
the Configuration itself, so a restart that changed **nothing** is recognised as the same
Configuration continuing and resumes its namespace — which is the same answer the projection gives
in-process, reached without the log. **Do not clear `segdir` to arrange either**: clearing it is
what removes the high-water mark and puts the collision back, and it removes the record with it, so
the next restart mints a namespace nothing in the previous window is under. With a database
configured the log outlives the process, the projection has something to compare against and the
floor raises nothing, and a changed configuration across a restart lands where a changed
configuration in flight already lands: a new ConfigID, a new Interval, a new storage namespace.
`TestARestartWithAnEditedDeclarationMintsANewConfiguration` is that
negative case, and it is what makes the positive one — a restart that changed nothing reusing the
namespace — mean anything at all;
`TestAStandaloneRestartMintsAboveTheNamespacesOnTheVolume`,
`TestARestartOverASurvivingLogResumesItsConfigIDDespiteTheFloor` and
`TestAStandaloneRestartResumesItsNamespaceWhenNothingChanged`
(`internal/channel/spilledfloor_test.go`) are the three legs of the mechanism above it: an edited
declaration over an empty log mints, an unedited one over a surviving log is never raised, and an
unedited one over an empty log resumes off the record.
`TestAResumedRestartRebuildsTheAdvertisedWindowFromTheVolume` and
`TestAMintedRestartStillStartsAtTheLiveEdge` in the same file are the two sides of what a resumption
then *advertises*, and
`TestAResumedRestartLandingInTheSamePartitionWritesBesideItsOwnPack` is the one that keeps a quick
restart from overwriting the pack it lands in.

**Byte-identity between two nodes is not yet a gate this build could pass**, and the blocker is
known: issue **#16**, the `mfhd` sequence number, is a running counter per track rather than a
function of the grid position, so two nodes packaging the same segment write different bytes in that
one field. It is out of scope for the restart contract — a single node restarting recomputes the
same counter start the same way — and it is the first thing Milestone HA's two-node byte-identity
gate will have to fix.

**What a rolling deploy inherits, measured.** Measured on the spill lane: thirty positions of
advertised window before the stop, thirty after it, and an outage of one position in the ordinary
case — the old run finishes its position and stops inside the next cell, and the new process locks
onto the cell after that unless it comes up inside what is left of the first; zero is the best case,
seen once. A graceful drain seals the partition it was filling, so the previous run's last position
is committed and nothing behind that one gap is lost.

**Tests.** Live: `TestANodeRestartRepublishesTheSameGrid` (`internal/live/restart_live_test.go`) for
the byte-identical `availabilityStartTime`, the continued numbering, the internally consistent
post-restart manifest and the DVR loss without spill; `TestASpilledWindowSurvivesANodeRestart`
(`internal/live/spill_live_test.go`) for the same restart keeping its bytes *and* its advertised
window with `segdir` configured — the position it digests is one the ring had already evicted, so a
playlist that lists it is listing media only the volume can serve. Unit:
`TestTheDeclaredConfigurationIsTheSameOneAfterARestart` and
`TestARestartWithAnEditedDeclarationMintsANewConfiguration` (`internal/channel/coldstart_test.go`)
for the projection either side of the decision; `internal/channel/spilledfloor_test.go` for what a
resumption advertises and a mint does not (§8.11).

### 8.12 The tail of a retired encode, and which side of the new anchor it lands on

A re-anchor does not stop the encode it replaced from arriving. An encoder reconfigured mid-stream
is two encodes on one wire for a moment: the new one's video carries the parameter sets that open
the Configuration and pin the new anchor, and the old one's last frames are still in the mux, the
socket and the demuxer behind it. A mux leads with audio, so those frames are audio — which is why
this shows up on the audio track and not on the video ones, for the same reason §8.4's seam does.

**Nothing in a frame says which encode produced it.** A timestamp is the encoder's own, and where
two encoders' timestamps land relative to each other is an accident of when each of them started.
Mapped through the anchor it was never numbered on, the tail therefore goes one of two ways:

- **Below the new anchor**, where the anchoring stage already drops it: no Interval is open for it,
  and clamping it up would rewrite a timestamp TIME-8 forbids rewriting.
- **Above it**, where until #186 it was placed. The measurement, on the live resolution-change lane:
  the tail landed **2.56 s ahead of its own arrival**, inside the plausibility margin of one segment
  plus `DriftTolerance`, so it was accepted and it opened a position the wall clock had not reached.
  The resuming encode's real audio for the position *before* that then arrived, mapped exactly where
  it belonged, and the packager refused it — `refusing a unit for a position already settled`. Real
  media lost, the retired encode's published in its place, roughly one run in seven.

There are now two guards on that, and they act at different moments. The margin itself is no longer
symmetric (#198): ADR-0002's snap rounds an anchor *down*, so the extra segment explains a unit
sitting **behind** its own arrival and can never put one ahead — and a probe over the whole live
suite measured maximum positive drift **0** against maximum negative **−36.6 s**. Ahead of its
arrival a unit therefore gets `DriftTolerance` and no segment with it, which is inside what the tail
above measured. The one forward excursion the stage can name keeps the full margin: a clock the
estimator has measured past `maxCorrectablePPM` runs ahead of its own arrival by design, and
narrowing under it would only shorten #169's re-anchor cadence.

The second guard is the stage stating the same rule from the second side, and it is the one that
catches a tail arriving *inside* the tolerance as well. A unit that **continues the timeline the
break abandoned**, within one segment of where that timeline stopped, that the **abandoned anchor
explains better than the anchor in force**, is that Interval's tail and can no longer be placed.
Both readings are durations on the track's own clock rather than grid positions, because a position
only means something against the grid that defines it and two anchors need not share one.

Three bounds keep it from becoming the stranded track of the opposite mistake — keeping `lastPlaced`
across a break, which cost a live audio track 512 placeable units:

1. It applies only until the track places something. The first unit of the new timeline is not a
   continuation of the old one, so it goes out, and the question is closed for the Interval.
2. The abandoned anchor has to win the comparison. A break opened on accumulated drift alone (#169)
   replaces the anchor under a timeline that never stepped, so *every* unit after it continues the
   abandoned one — and the first bound alone would then drop the feed for ever.
3. The window reaches one segment forward. A break is a step past one segment plus `DriftTolerance`;
   a resumed timeline is always further from the abandoned one than the window reaches.

**What the third bound costs, stated rather than hidden.** On a channel whose video re-anchors while
its audio timeline never breaks — one encoder's video encode reconfigured, its audio still counting
— both readings stay true for the rest of the run, and the window is the only thing that ends it.
One segment of audio is dropped there that the stage would otherwise have placed. What is lost is
audio the new anchor would have published seconds from where its own arrival puts it; ADR-0002
anchors on a video IDR, so the stage cannot re-anchor on that track and cannot do better. The bound
is what keeps "cannot do better" from becoming "does nothing at all".

**Tests.** `TestTheRetiredEncodesTailIsNotPlacedThroughTheAnchorThatReplacedIt` and
`TestAudioThatNeverRestartedResumesWithinOneSegmentOfTheVideosReanchor`
(`internal/timing/stranded_test.go`) are the defect and its bound;
`TestAClockPastTheCorrectableBandReanchorsOnAccumulatedDriftAlone`
(`internal/timing/drift_test.go`) is what the second bound answers to. Live:
`TestAResolutionChangeKeepsBothProtocolsContinuous`
(`internal/live/reconfiguration_live_test.go`), which failed 3 runs in 20 before the fix and 0 in 25
after it.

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

**The rule since #315 is TIME-3 as written.** A live video position's `tfdt` is d·N, its opening
IDR decodes and presents at d·N with composition offset 0, and the reordered pictures carry signed
`trun` v1 offsets. The packager lays every decode time in the position later by the position's
**lead** (`leadOf`, `internal/packager/fragment.go`): d·N minus the opening IDR's decode time. It is
measured on each position and never assumed from the SPS, and a reading outside [0, d) is no lead.
It is 0 for a zero-latency encoder and 2 frames for libx264 `-bf 3`. (This is not §8.4's pacing
lead.) The manifests needed no change: `S@t`, `@presentationTimeOffset` and `EXTINF` come from the
grid and already said d·N.

The lead is d·N − DTS and not the IDR's PTS − DTS because of the tfdt anchor. The two agree on
every arrival anchor. On the tfdt anchor the IDR already decodes at d·N, so the lead is 0 and the
encoder's decode times stay verbatim, as TIME-3 requires of CMAF-Ingest. PTS − DTS would have moved
a positive-offset encoder's `tfdt` two frames off the grid.

**Why it changed.** The packager used to follow GPAC's CMAF writer: `tfdt` = the first sample's
decode time, with positive offsets. Slate is laid PTS = DTS with `tfdt` = d·N. So every slate↔live
seam on a B-frame feed overlapped by the reorder depth, two frames published twice: #297 at the SRT
restart's seam, #304 at cold start and on regenerated slate. #303 first shifted slate's decode
times by a measured lead, and was reverted: at cold start every slate position is laid before any
media arrives, and the log records no lead for the regenerator, so slate cannot know a lead in
time. Making slate follow live would have needed a declared reorder depth and a `pkg/api` field;
the user chose live follows TIME-3 instead, which leaves no lead at any seam. Restoring the old
convention brings every one of those seams back. `TestAReorderedSegmentsTfdtIsItsGridStart`
(`internal/packager/reorder_test.go`) asserts the rule, and its comment records the reversal.

**A lead that changes at a boundary needs no special case.** Each position is laid in its own frame,
the one where its IDR decodes at d·N, so a full position decodes over exactly [d·N, d·(N+1)) and
ends where the next IDR decodes, whether the lead grew or shrank. A restart that swaps a B-frame
encoder for a zero-latency one needs no Configuration boundary and no clamp
(`TestALeadThatChangesAtABoundaryKeepsDecodeTimeMonotonic`, leads 2 → 0 → 2 → 2).

**The tfdt anchor (#317).** Units are placed by **decode** time (`placedBy`,
`internal/timing/stage.go`), because a fragment decodes over its own position whatever offsets the
encoder chose; placed by presentation time, a positive-offset encoder's last pictures opened the
next position on a non-sync sample. Composition offsets are then **normalised** to the opening IDR's
(`normOf`): every video offset in the position is written that much smaller, so the IDR presents at
d·N and the output has the same shape as every other anchor. Decode times stay verbatim. Kept
unnormalised, every position read as a head lost by the offset, with a `SegmentConcealed` row and an
`EXTINF` 80 ms short at `-bf 3`. The switch is `packager.Options.InheritedTimeline`, from the
declaration, because a follower's `api.TimingAnchor` does not say which constructor made it (HA-4).
Only video moves, as the encoder's own `elst` would move it. An encoder with a positive IDR offset
and no `elst` therefore has its video shown that much earlier against its audio. That was accepted,
and the door logs it once per track (`undisplacedOffset`, `internal/ingest/cmafingest.go`).

**The join (#314).** A muxer interleaves by decode time, so at a join a reordered feed's first video
reaches the sink before its first audio. A tick in that window read the audio as dead air and opened
a second filler span. `joining` (`internal/channel/fill.go`) holds while any track of the feed is
flowing and the clock has not left the handover position: a lagging track is part of the join, not a
new outage. The handover bounds the wait. A feed that came back without a track has it filled from
the handover, from the first tick past it.

**Pad after a cut mid-reorder (#340, #342).** Pad continues two counters of the tail, and in a
stream that reorders they belong to two pictures. `frame_num` counts in decode order, so it
continues the picture decoded last (`Concealment.Last`). The picture order count is the output
order, so it continues the picture shown last (`Concealment.Latest`, which `addSample` keeps). After
a cut at I, P4, B2 those are B2 and P4. Continuing B2's count put the first pad frame before P4 in
the decoder's output and gave the second P4's own count. HEVC continues `Latest` alone.

On AVC two more things follow (`slate.RepeatAVC`).
- **`frame_num` continues `PrevRefFrameNum`**, the last *reference* picture's. A tail that ends on
  a non-reference B already carries `PrevRefFrameNum + 1`, so the run starts on it rather than one
  past it. One past would be a gap, and the SPS allows none.
- **The first pad frame names its reference.** A P_Skip copies `RefPicList0[0]`, and the default
  list is ordered by `frame_num`, so after I, P4, B2 it is B2. The pad held a picture two frames
  older than the one on screen. The first frame's `ref_pic_list_modification` moves `Latest` to
  index 0, which is the header libx264 itself gives the P-frame after such a mini-GOP. Every later
  frame copies the one before it, the default. hi264 cannot write the modification, so
  `pSkipReferencing` writes the header and keeps hi264's slice data. It refuses if its unmodified
  slice is not hi264's byte for byte.

The tests are `TestAPadAfterAReorderedTailOrdersAfterIt` and `TestAnAVCPadHoldsThePictureShownLast`
(`internal/channel/padorder_test.go`); the second models the decoded picture buffer to find what
each pad frame copies.

The leads per transport, the run counts before and after, the player pass and the goldens that moved
are in `docs/internal/bframe-grid-2026-09-24.md`. Still open: #328.

---

## 9. Which document takes this paragraph

Four documents answer four questions, and the reason this section exists is that a paragraph rarely
announces which one it is. A paragraph that answers two readers at once is in the wrong document for
one of them, and the reader it is wrong for pays by grepping the other three.

The inventory of what exists is [`docs/document-map.md`](document-map.md) — every document with the
question it answers, the question it **refuses**, and its audience. That page is the lookup; this
section is the rule that decides where the next paragraph goes.

### 9.1 The four corners

| Document | Its one question | The reader's next move |
|---|---|---|
| [`README.md`](../README.md) | What is this, what does it do today, and where is everything else? | decides whether to keep reading at all |
| [`docs/user-guide.md`](user-guide.md) | I am running this binary — what do I do, what will I see, what will it cost me? | **types** something |
| [`docs/developer-guide.md`](developer-guide.md) | I am changing this code — where is it, what rule governs it, which gate proves it, and why is it built this way? | **edits** something |
| [`docs/runbook.md`](runbook.md) | Something fired — what is the threshold, why that number, what do I do? | **decides whether to act now** |

Read the paragraph and ask what its reader does in the next sixty seconds. That question separates
more paragraphs than any rule about subject matter does, because two documents can be *about* the
grid and only one of them is read by somebody with their hands on a keyboard about to change it.

### 9.2 The decision, in order

Apply these in order and stop at the first that fires.

1. **Does it carry a number something should alarm at, with an argument for that number?** →
   **runbook**, whoever the reader is. It is the only document that argues a threshold, and a
   threshold stated anywhere else is a second copy that will drift from `deploy/alerts.yaml`.
   Inverted, the same rule: a paragraph with no number in it is usually not the runbook's — which is
   why the drain, an operational procedure with no threshold, got its own section there rather than
   being filed under § 1's alarms.
2. **Does it record what was measured, on what, on a date?** → **`docs/internal/`**, as a record.
   A guide cites a record for the measurement and states the current behaviour in its own words; it
   never sends a reader to a record to find out what the code does now.
3. **Does it say what was decided and what it was decided *against*?** → **`docs/adr/`**. The
   distinction that matters: this guide holds the mechanism a decision produced, an ADR holds the
   alternatives it beat. A paragraph starting "we considered X and rejected it" is an ADR's.
4. **Does it answer "why is it built this way"?** → **this guide**. This is the rule with the most
   traffic and § 8 exists to receive it.
5. **Does it answer "what do I do and what will it cost me"?** → **user guide**.
6. **Is it a claim about the project as a whole — what ships, what is deliberately not being built,
   where to start?** → **README**.

Nothing reaches the bottom of that list. A paragraph that seems to is usually two paragraphs; see
§ 9.4.

### 9.3 The worked example: PR #165

PR #165 (`1095a35`) is this rule applied across the user guide — 951 of its lines changed in one
pass — before the rule was written down. It is the reason the rule is here rather than in a commit message.

Three sections of the user guide — the I-frame ladder, colour signalling, the HDR deployment shape —
each answered two questions in one breath: what an operator sees, and why the packager is built that
way. Under § 9.2 the second answer is rule 4's, so it moved into a new developer-guide § 8: why the
trick-mode track is derived and carries no `AVERAGE-BANDWIDTH`, why colour is copied out of the VUI
and the two manifests are therefore asymmetric, and the Safari readings behind the two-channel HDR
rule. What stayed is what an operator acts on — the URL shape, the object count, the `VIDEO-RANGE`
rule, one colour volume per channel, the two channels an HDR deployment takes.

The same PR ran the other rules too, and each is worth reading as a case:

- **Rule 1.** The guide's § 6.9 listed metrics to watch. Runbook A1–A3 and A6 were the same metrics
  *with thresholds and an argument for each number*, so § 6.9 was **deleted rather than moved** — and
  the one thing it had that the runbook did not, the timeline grep answering "how much of last night
  was slate", became part of A1. Deleting is the right move when the other document already answers
  the question better; moving would have produced a third copy.
- **Rule 1, inverted.** "Watching a drain" is a procedure with no threshold, so it left runbook § 1
  for a section of its own.
- **Rule 4, at scale.** User-guide § 9 was 266 lines of mechanism wrapped around one operator
  decision. The decision stayed (what a restart costs with and without `segdir`, what a client at the
  live edge sees, size `segdirQuota` before the deploy). The mechanism — the epoch grid, the
  namespace floor, the `.configuration` record, the four states of a restart, the clamp both
  manifests answer to — moved to developer-guide § 8.8–8.11.
- **Duplication resolved by pointing, not by copying.** The guide's TLS section restated runbook
  § 10 — same three modes, same argument for reading the email from stdin. It kept the static
  example and one sentence, and points at the posture for the rest.

### 9.4 A paragraph that splits, and the pointer it owes

Most boundary paragraphs are two paragraphs wearing one. Split them, and then pay the cost the split
creates: **every pointer names where the content went.** #165 spent a whole commit on exactly that —
the guide's two references to its own deleted § 6.9 were rewritten to name the runbook rules that
replaced it, the restart and HEVC-measurement pointers were rewritten to name the developer guide,
and four Go comments citing user-guide section numbers followed the sections they cited.

That last one is the trap: **code comments cite section numbers**, and `grep -rn 'user-guide' --include='*.go'`
is part of moving a section, not an afterthought. So is the runbook's mechanical constraint — a
rule's `runbook_url` annotation points at a heading, and `internal/monitor/alerts_test.go` fails
`make check` when that heading stops existing. Renaming a runbook heading is a code change.

### 9.5 The documents this rule does not govern

- **`hack/*/README.md` and the two `testdata/README.md`** are exempt, under a rule of their own: a
  document whose subject is a directory belongs in that directory. `hack/tsfeed/README.md` documents
  three scripts, and a reader arrives by opening the directory rather than by searching a guide. The
  exemption covers how to run the thing and what its output means; it does not cover an argument
  about how the packager works, which is still rule 4's, and it does not cover what a run of it
  proved, which is still rule 2's.
- **`CONTEXT.md`** takes a paragraph only when the paragraph is a definition — what a word means
  here and which wordings to avoid. Its implementation is rule 4's and its rationale is rule 3's.
- **`REQUIREMENTS.md`** takes a paragraph only when it changes what is in scope or at what priority.
  Note that `make conventions` gates its `BEGIN UNBUILT` block against the tree in both directions
  (#260), so citing a requirement ID in a new `.go` or `.cue` file is a documentation change too.
- **`CLAUDE.md`** takes nothing. It is about thirty lines of pointers, read in full every session,
  and its value is that length. It imports `AGENTS.md`.
- **`AGENTS.md`** takes a paragraph only when it is an operating rule an agent has tripped in the
  last month and no other document states: one sentence and the harvest row that argues for it.
  A rule that needs an argument goes here in the guide, and `AGENTS.md` points at it.

### 9.6 Adding a document

A new document is a new row in [`docs/document-map.md`](document-map.md), in the same commit, and the
row is not finished until it can state what the document **refuses**. If the refusal cannot be
written — if the honest answer is "anything the others don't take" — the document does not have a
question of its own yet, and the paragraphs in it belong in one of the four above.
