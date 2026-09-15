# fluxpackr — Developer Guide

*Written against Milestone 1, 2026-08-31; revised for the M2 slate-resilience epic, 2026-09-06. For
contributors changing the code.*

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

1. **`internal/ingest`** owns the wire. `udp.go` and `rtp.go` implement `api.IngestSource`;
   `composite.go` merges N inputs (a ladder's legs) into one stream; `reorder.go` is the jitter
   window. Every byte is treated as hostile — bounds-checked, rate-limited, fuzzed.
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
   seam's in-process backends — AVC video and AAC silence, both pure functions of the Configuration
   and the span, which is what lets a filler span be regenerated on read instead of archived.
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
    (`pipeline.go`), and `supervise.go` calls `BuildPipeline` without knowing what a demuxer is. A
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
is hermetic: build, `go test ./...`, `go vet` + pinned `golangci-lint`, the two `pkg/api` gates,
`internal/slate`'s silence-frame check (`silence-check`), the convention greps (`conventions`), and
the Python verdict-parser and tsfeed tests. Everything else is an explicit lane. The decision table:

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
| HLS manifest shape | `make conformance` against a running ladder (macOS) | `make macos-check`, which since #94 exits nonzero on a measured MUST — and, if nobody runs that either, the finding later and publicly |
| DASH manifest shape | `make dashif-check` (needs Docker) | offline DASH-IF schema/Schematron failure — nightly |
| the AAC silence frames under `internal/slate/silence/` | `make silence` then `make check` | `silence-check`, in `make check` |
| the AC-3/E-AC-3 silence frames beside them | `make dolby-silence` then `make dolby-silence-check` (needs ffmpeg) | `dolby-silence-check`, in the `fixtures-check` tier and **not** in `make check` — unlike the AAC frames these come out of an encoder, so the derivation is reproducible without being hermetic |
| `internal/slate`'s generated bytes | `make golden PKG=./internal/slate`, review the diff | the golden diff in `make check` — a changed slate byte is a changed regeneration, and a byte-identity gate in Milestone HA |
| a template under `hack/live/` | `make check` | `TestEveryLiveTemplateRendersToAValidConfiguration`, hermetically |
| the fill, the loss detector, the deadline backstop, or a renderer's frontier | **the whole of `make live`**, not one scenario | nothing hermetic. `make live` was red from #7 until #22 and nobody had run it, and its first full run after the fix found two more defects the unit suite could not see (#21's fourth and fifth faces) |
| filler under sustained churn | `make filler-soak FILLER_SOAK_SECONDS=1200` (7200 is the criterion) | nothing — the soak is the only lane that counts spans against cycles |
| a channel's cost, admission, or anything that scales per channel | `make scale-load` (~10 min), and `make scale-soak SCALE_SOAK_SECONDS=1800` for growth | nothing — `make check` never starts twenty channels, and the weights in `internal/hub/cost.go` are calibrated from `scale-load`'s recorded numbers |
| a listener's TLS: the `#TLS` block, `bind`'s wrap, or anything under `internal/output`'s acme path | `make tls-acme-live` (needs `pebble` on `PATH` — `go install github.com/letsencrypt/pebble/v2/cmd/pebble@latest`; the lane starts it and fails by name if it is missing) | nothing — `make check` is hermetic and never completes an ACME exchange, so the whole obtain/renew path is invisible to it. The hermetic tests in `internal/output/tlsmetrics_test.go` cover the metric wiring and the `GetCertificate` wrapper, and nothing else covers the exchange |

Three traps worth stating twice: `make golden` **fails by design** (the run that rewrote
expectations proves nothing — review the diff, then run `make test`); **never run two live
lanes in one worktree** — each lane's `build` prerequisite rebuilds `./fluxpackr` underneath the
other's running node; and **a green `make check` says nothing about `make live`** — the live suite
is deliberately outside the gate, so a change to anything in the table's live row owes a full `make
live` run before it is called done, not a `RUN=` of the scenario it was aimed at.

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

An adversarial property a fixture proves gets a `// Fixture claim: <id>.` marker on the proving
test (`# Fixture claim:` in Python) — fifteen in the tree today, enumerated by
`grep -rn 'Fixture claim:'`. The claim-to-capture-to-incident table is
`docs/internal/ffmpeg-references.md`'s fixture diversity matrix, and the gate holds the two against
each other in both directions: a marker with no row is a claim nobody reviews, a row with no marker
is a claim nobody proves, and a row naming a test that no longer exists is a claim whose owner was
renamed out from under it.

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
