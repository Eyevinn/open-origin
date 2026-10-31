# Architecture: fluxpackr

**This document is in the past tense.** It describes the code as built, at one named commit, in
4+1 views, and every structural claim names the file it was read from — so a reader can open the
path and check. Its sibling [`docs/system-architecture.md`](system-architecture.md) is in the
future tense: a study of the full 24/7 + events + retrieval + VOD/FAST system and which of four
candidate architectures it should take. **Nothing in that document is a statement about what runs
today, and nothing here is a statement about where the system is going.** A capability you find
there and not here has not been built.

<!-- Reverse-mode 4+1 write-up, refreshed in update mode. Business view = logical; Technical view = development + process merged; Deployment view = physical. Every statement cites the path it was read from. -->

## Scope

- Mode: update. The previous pass read the tree at `e9b45919` (2026-10-19), the fork's main after
  epics #477 and #1060; this pass reads it at `70b77061` (2026-10-19), the fork's main after the
  fixes the 24h trial milestone's self-review and coverage audit filed (#1138). 144 paths changed
  between them, over 44 first-parent commits. One edit to this document landed between the passes
  — the previous pass itself (#1134) — and it was re-verified with the rest.
- Tailoring: one binary, one team, but the system's substance is runtime behaviour (per-channel
  pipelines, supervision, drain) and it has a distinct operator audience with a runbook and alert
  rules, so development and process are merged into one Technical view rather than collapsed into
  a single diagram. Kept from the previous pass; nothing in the diff argues against it.
- Views produced: Scenarios, Business, Technical, Deployment. Omitted: none.
- Readers: developers joining the codebase, on-call operators, reviewers of the HA milestone.
- Sources: repo at commit `70b77061`. Vocabulary from `CONTEXT.md`. Requirement IDs (`OUT-3`,
  `HA-3`, ...) refer to `REQUIREMENTS.md`; rationale to `docs/adr/`. Alert IDs (`A1`, `A13`, ...)
  are the section anchors in `docs/runbook.md`; the rules themselves are in `deploy/alerts.yaml`,
  which names them differently — `A1` is `FluxpackrChannelWhollyOnFiller` (`deploy/alerts.yaml:83`).

### What this pass changed

No package, import edge, port or node was added or removed (`go list` of `internal/...` and `cmd/...`
at both commits gives the same 89 edges). Two views moved, in four places, each because the code
it describes did.

- **Scenarios, S5.4**: the IDR cadence is judged again whenever the timing stage locks a different
  one, so an encoder restarted mid-run with a cadence that no longer divides the segment duration
  is a permanent defect as it would be at startup (#1168).
- **Technical view, runtime table**: the thumbnail stage opens no image track when the decode
  budget refuses the tile track's picture, and logs one ERROR line per recovered tile-decoder
  panic (#1158, #1139); with thumbnails on, the window takes a sheet-grid minimum, which is also
  its default there (#1162); a CMAF-Ingest `readTimeout` beside `sourceIdleTimeout` is refused (#1152).
- **Business view, Timeline row**: the watermark is the packaged-through watermark, the name the
  code and `CONTEXT.md` use (`internal/timeline/doc.go:36`); "produced-through" was stale.
- The rest of the range sits below these views' level: demux and CMAF-Ingest hardening, one
  refusal-logging rule for the three doors (#1153), a tile scaled to the display aspect (#1160),
  comments, tests and runbook text.
- 51 line citations were refreshed, two of them in the build-unit table because `preview.TileSize`
  now takes the sample aspect ratio (#1160). None stopped resolving.
- Gaps: none opened, none closed.

## Scenarios

### S1. A live channel goes on air and is played (primary)

1. An encoder reaches the node through one of four doors, chosen per input by a declared
   `transport` and never sniffed (`internal/config/schema/input.cue:64-242`): a transport stream
   over UDP or RTP on a per-input socket (`internal/ingest/udp.go:137`), the same over SRT
   (`internal/ingest/srt.go`), an Enhanced RTMP publish (`internal/ingest/ertmp.go`), or a DASH-IF
   CMAF-Ingest POST (`internal/ingest/cmafingest.go`).
2. Where a transport stream is in the path, the node parses it into access units, detects the
   codecs, and reads the parameter sets (`internal/demux/doc.go`). Enhanced RTMP and CMAF-Ingest
   skip this: their wire format already frames access units, so they produce `api.MediaUnit`
   directly (`internal/ingest/seam.go`).
3. The branches merge into one access-unit stream (`internal/ingest/composite.go`). The first
   complete track set opens a Configuration and pins a timing anchor onto the wall-clock grid
   (`internal/channel/sink.go`, `internal/timing/anchor.go`).
4. Access units are packaged into chunked CMAF segments, one moof plus mdat per chunk
   (`internal/packager/doc.go`).
5. Each completed chunk is written to the segment store under `channel/{configID}/{track}/$Number$`
   and boundary events are appended to the timeline (`internal/store/doc.go`,
   `internal/timeline/doc.go`).
6. A player fetches the HLS multivariant playlist or the DASH MPD on the public listener; the
   manifest is rendered from the timeline at the request's instant (`internal/output/origin.go:300`,
   `internal/output/doc.go`). A document that has nothing to list yet is not answered empty: the
   request is held and re-rendered until it lists a segment, and answered 404 if its bound — a
   segment and a half plus 500ms — passes first (`internal/output/origin.go:492-508`, `:546`
   `holdManifest`; #338, #322). The HLS media and I-frame playlists list `hlsWindow` of the window,
   15 segments clamped to the window when it is unset; every other document lists the whole window, and a segment older
   than the list is still served by its URL (`internal/config/schema/channel.cue:126-138`,
   `internal/output/origin.go:857` `listedFor`; #1018).
7. The player fetches init and media segments; a segment still being written streams as it grows
   (`internal/store/doc.go`, OUT-7).
8. On a channel declaring `thumbnails: true`, a thumbnail stage takes a tile from the first IDR of
   every k-th position of the smallest video rendition, composes three into a JPEG sheet, and
   writes it to the store without passing through the packager; the DASH image AdaptationSet and
   the HLS image playlist list the sheets, and the origin serves one as stored under `.jpg`, never
   regenerated (`internal/channel/thumbnail.go:19-42`, `internal/dash/thumbnail.go`,
   `internal/hls/image.go`, `internal/output/origin.go:1024` `serveSheet`; epic #477, ADR-0010).

### S2. An input stops, and the channel does one of two things (degraded: ingest)

1. Steps 1 to 5 of S1 are running.
2. Units stop arriving on a track. One rule decides that they have: the gap between the leading
   edge and the subject's last real unit, with a transport-close latch that satisfies the timeout
   outright (`internal/loss/detector.go`, `internal/loss/doc.go`). The same rule is reached per
   track by the channel and per input by the arbiter, which is why it lives in a leaf both import.
   On a channel fed by several inputs the latch covers only the tracks the closed input declared,
   so one input's loss is not a whole-channel fill (`internal/loss/detector.go:245` `Observe`,
   `internal/channel/sink.go:769` `lostTracks`; #349).
3. **If the channel declared a standby input** (`role: "standby"`,
   `internal/config/schema/input.cue:33`), the arbiter switches the group's legs
   (`internal/ingest/redundancy.go`). The standby was already connected, demuxed and metered with
   its units discarded, so a failover is a decision and not a connection setup. It switches back
   per `switchBack` — `manual` or `preferred` (`internal/config/schema/channel.cue:255`,
   `internal/ingest/redundancy.go:19-21`).
4. **Otherwise** the channel switches that track to generated slate on the same grid under the same
   init segment; the channel state becomes `FILLER` or `DEGRADED` (`internal/channel/fill.go`,
   `internal/channel/loss.go`, `internal/slate/doc.go`). A track presence tracker has already
   reported it missing on an earlier, deliberately shorter threshold
   (`internal/channel/presence.go`).
5. Filler segments are served like any other but are written to the ring and to nothing below it;
   a past filler position is regenerated on read (`internal/store/filler.go`,
   `internal/output/filler.go:106`, ARC-2).
6. Input returns. Recovery is never declared on one unit: real media must be sustained for the
   hysteresis window, measured on the same edge, and a run that breaks starts over
   (`internal/loss/doc.go`). The channel returns to `LIVE`, still on the continuous grid, and
   re-anchors only when the anchor no longer places the returning media: an outage the encoder's
   timestamps run through keeps the anchor (`internal/timing/anchor.go`,
   `internal/config/schema/channel.cue:324`; `CONTEXT.md` **Timing anchor**). A transport-stream
   session that rebinds after a loss flags each track's first unit, which the timing stage judges
   on the anchor, so a source that comes back late with its timestamps intact re-anchors rather
   than being placed behind its arrival (`internal/ingest/seam.go`, `internal/timing/stage.go`;
   #471).

Expected behaviour: players see slate, not a stall; `fluxpackr_channel_state` flips and the A1/A2
alerts fire after their `for:` windows (`deploy/alerts.yaml:83`, `:96`; `docs/runbook.md` §A1, §A2).
If `filler.maxDuration` is set and elapses, the channel is declared dead (A3,
`deploy/alerts.yaml:111`).

### S3. The node is asked to stop, then comes back (operational)

1. The process receives SIGTERM (`cmd/fluxpackr/serve.go:655` `supervise`). Signals are caught at
   the top of `serve` and acted on once the loop runs (#772).
2. Readiness fails immediately so a load balancer stops routing.
3. The drain runs in **three** phases in a fixed order, and the order is a guarantee rather than an
   accident (`internal/output/listeners.go:565-623`): delivery drains and the contribution doors
   stop accepting in the same phase; then the channels finish the position they are writing; then
   the control listener drains last, so that all of the above can be watched on `/readyz`,
   `/metrics` and `/api/streams`. The whole thing is bounded by one `drainTimeout`, 30s by default
   (`internal/config/schema/defaults.cue:54`). That deadline starts at the signal and also cuts a
   reconcile still in flight, and the channels stop under the control plane's transaction lock, so
   no transaction or reload applies during the drain; a SIGHUP then is refused with a line
   (`cmd/fluxpackr/serve.go:925-954`; `internal/monitor/transaction.go:482` `draining`, `:500`
   `Quiesce`; #573, #577, #772).
4. A door is closed rather than drained. A contribution session has no end of its own — a
   CMAF-Ingest POST is one request for the life of the channel — so a door that waited for its
   sessions would spend the node's whole deadline; a door therefore never returns
   `ErrDrainDeadline` (`internal/output/listeners.go:608-615`).
5. The process exits. On restart it recomputes the grid position from the wall clock and continues
   the numbering (`docs/user-guide.md` §8).
6. With `node.segdir` configured, the disk tier is reclaimed at startup and the DVR window resumes;
   without it, the window refills from the live edge (`cmd/fluxpackr/serve.go:1517` `reclaimSegDir`,
   `internal/store/reclaim.go`).

Failure branch: if in-flight responses outlive `drainTimeout`, the drain returns `ErrDrainDeadline`
and is logged as such (`internal/output/listeners.go:22`).

### S4. An operator changes the configuration (control)

1. Operator reads `GET /api/config` and takes its `ETag` (`internal/monitor/handler.go:334`,
   `:500`).
2. Operator sends `PUT /api/config` with `If-Match` (`internal/monitor/handler.go:357`). A single
   channel or template can be replaced instead (`internal/monitor/handler.go:358`, `:360`).
3. The document is validated whole; on failure nothing is written and the errors are returned
   (`internal/monitor/transaction.go`, `internal/config/load.go`).
4. On success the writable source file is replaced atomically and the running channels are
   reconciled: restart, update, or leave alone, per channel (`internal/config/document.go`,
   `internal/hub/reconcile.go`). Every channel the generation removes or rebuilds is drained at
   once, before any channel is built, inside the one drain deadline
   (`internal/hub/reconcile.go:548-562` `stopChannels`; #493). A channel whose edit touches only
   `window`, `hlsWindow`, `presentationDelay`, `periodPolicy` or `schedule` is updated in place rather than restarted, a
   `periodPolicy` edit taking effect from the next Interval and a `schedule` edit at the channel's
   next poll (`internal/config/channel.go:706` `LiveFields`; #1018, #1063, #1423). The reconcile does not inherit
   the request's cancellation, so a client that goes away does not cut the drains short
   (`internal/monitor/transaction.go:922`; #491).
5. The same converge runs when the operator edits the file and sends SIGHUP
   (`cmd/fluxpackr/serve.go:729` `reapply`). The reload runs under the control plane's transaction
   lock, so a reload and a transaction never swap generations beside each other
   (`internal/monitor/transaction.go:410` `Reload`; #451).
6. A listener is configured when it binds, and the logger and the spill tier when the node starts,
   so an edit to a field read only then — most of `listeners`, `logging` and `node` — is not
   applied. The rest of the generation is; a transaction's answer names the skipped fields under
   `takes_effect_on_restart`, and a reload and a transaction alike log them in one WARN line
   (`internal/config/restart.go:27`, `:86` `RestartRequired`; `internal/monitor/transaction.go:216`,
   `:593`; #494, #532). `logging.level` and the preview decoder's cadence and budget are re-read
   for every generation (`cmd/fluxpackr/serve.go:2723` `resolveGeneration`; #532, #534).
7. A changed `segmentDuration` restarts the channel, and its new pipeline opens a new Configuration
   on a new grid. The retired Configuration is bounded and swept on its own grid
   (`internal/timing/projection.go:244` `BoundOn`, `internal/store/partition.go:458`; #498, #533).
   An MPD keeps it as a Period for one window; an HLS playlist drops it at the handover, so the
   `EXT-X-MEDIA-SEQUENCE` jumps, backwards at an increase and forwards at a decrease, and HLS
   clients may stall until they reload (`internal/hls/configuration.go:106` `listable`;
   `docs/user-guide.md` §5; #538).

Failure branch: a missing `If-Match` is a 428 and a stale one a 412 carrying the current tag
(`internal/monitor/transaction.go:924-951` `checkIfMatch`); a channel that no longer fits admission is refused with
`at_capacity` or `over_budget` and the rest of the node is untouched
(`internal/hub/admission.go:54`, `:62`). Those are reason strings on a `Rejection` matched with
`errors.As`; the `errors.Is` sentinels the previous pass could have described were removed by #242.
Whichever way the document arrives, the loader also refuses an input behind a door the document does
not declare, two eRTMP inputs on one routing pair, and a `segmentDuration` no audio track can hold,
naming the nearest one that loads (`internal/config/load.go:2282`, `:2415`, `:1733`; #776, #733,
#744).

### S5. A channel's pipeline keeps failing (failure: pipeline)

1. A stage returns an error; the supervisor tears the chain down (`internal/hub/supervise.go`).
2. It waits `min(base * factor^(n-1), cap)` and rebuilds the chain
   (`internal/hub/restart.go:33`, `:63-77`).
3. If more than `maxIn` restarts land inside `window`, the channel enters lifecycle `failed` and
   stops retrying until an operator reapplies (`internal/hub/restart.go:45`, `:117-119`; alerts
   A13/A14, `deploy/alerts.yaml:337`, `:348`).
4. A permanent defect (a GOP that does not divide the segment duration, judged again whenever the
   stage locks a different cadence, so an encoder restarted mid-run is refused as at startup:
   `internal/channel/sink.go:890` `checkGOP`, #1168) fails at once with the stage's own sentence;
   a stale write term fails at once as a demotion. The sentinel is
   `hub.ErrPermanentDefect` (`internal/hub/supervise.go:44`); `internal/channel/defect.go:36-39`
   wraps it in an unexported type whose `Unwrap` returns it. **The previous pass put this sentinel
   in `internal/channel`, which was wrong** — the file is there, the sentinel is not.

Expected behaviour: under the strict or freshness readiness policies a node with a failed channel
reports 503 on `/readyz`; the operator reads the reason in `/api/streams`
(`internal/config/schema/readiness.cue`, `internal/monitor/streams.go`).

## Business view

Condition a contribution feed once onto a wall-clock grid and serve DASH and HLS from the same
bytes. Terms are the ubiquitous language in `CONTEXT.md`.

> Rendered view: [**the business areas and the allowed calls between them**](diagrams/business-areas.html)
> — an interactive `archify` render of the Mermaid below, with the loss verdict, the door/input
> distinction and the two state axes written out beside it. Source:
> [`diagrams/business-areas.architecture.json`](diagrams/business-areas.architecture.json).

```mermaid
flowchart LR
  subgraph Ingest["Ingest (the wire)"]
    I1[Receive contribution feeds through four doors]
    I2[Switch between a hot/standby pair]
  end
  subgraph Loss["Loss verdict"]
    X1[Is this subject down, and may its state change yet]
  end
  subgraph Demux["Demux (what the bytes mean)"]
    D1[Reconstruct streams, detect codecs, read parameter sets]
  end
  subgraph Timing["Timing (the grid)"]
    T1[Wall-clock grid and timing anchor]
  end
  subgraph Generation["Generation (one Configuration)"]
    G1[Open and close Configurations and Intervals]
    G2[Judge content condition: LIVE, DEGRADED, FILLER]
    G3[Fill lost tracks with slate]
    G4[Derive the thumbnail track: tiles to sheets]
  end
  subgraph Packaging["Packaging"]
    P1[Produce Conditioned CMAF]
  end
  subgraph Archive["Archive (where bytes live)"]
    A1[Store segments by grid key, tiered, evicted by partition]
  end
  subgraph Timeline["Timeline (what happened)"]
    L1[Append-only log of Configurations, Intervals, filler spans]
  end
  subgraph Rendering["Rendering (views over the timeline)"]
    R1[DASH manifests, with the image AdaptationSet]
    R2[HLS playlists, I-frame and image playlists]
  end
  subgraph Delivery["Delivery edge"]
    E1[Serve manifests and segments to players and CDNs]
    E2[Bind and terminate the contribution doors]
  end
  subgraph Supervision["Supervision (the channel set)"]
    S1[Admit, run, restart, drain channels]
  end
  subgraph Control["Configuration plane"]
    C1[Validate, apply, reconcile operator documents]
  end
  subgraph Monitor["Node self-report"]
    M1[Health, readiness, metrics, preview, control surface]
  end
  E2 --> I1
  I1 --> D1 --> T1 --> G1 --> P1 --> A1
  P1 --> L1
  X1 --> I2
  X1 --> G2
  I2 --> I1
  G2 --> G3 --> P1
  G1 --> G4 --> A1
  L1 --> R1 & R2 --> E1
  A1 --> E1
  S1 --> G1
  C1 --> S1
  M1 --> S1
  M1 --> C1
```

| Area | Owns | Key entities | May call |
|---|---|---|---|
| Ingest | receiving each declared input over any of four transports, the jitter and reorder window, the per-door limiter, input redundancy and the hot/standby switch | contribution feed, input, door, redundant group | Demux, Loss (`internal/ingest/doc.go`) |
| Loss | one question about one subject: is it down, and may its state change yet — the gap measurement, the transport latch, the sustained-recovery run | subject, leading edge, hysteresis window | none (`internal/loss/doc.go`) |
| Demux | stream reconstruction, codec detection, parameter-set state, service info | access unit, program, parameter-set epoch | none (`internal/demux/doc.go`) |
| Timing | grid arithmetic, frame rates, A/V alignment, anchor and re-anchor rule — a timestamp wrap continued per track rather than ending the Interval, a small step re-anchored when the encoder signals it (`internal/timing/stage.go:2488` `unwrap`; #1061, #1062) — the clock-skew report (reported, never corrected), the shared manifest projection and the thumbnail cadence | wall-clock grid, timing anchor, timing lock | none (`internal/timing/doc.go`) |
| Generation | one Configuration's lifetime, content condition, track presence, filler policy, format adoption, defects, and the thumbnail stage: which positions are tiles, the sheet, its write | Configuration, Interval, filler span, Thumbnail track | Timing, Packaging, Loss, Slate, Ingest, Archive for sheets (`internal/channel/doc.go`) |
| Slate | the media that stands in for an absent input, as a pure function | slate, silence | none (`internal/slate/doc.go`) |
| Packaging | init and chunked media segments, per-sample tables, codec descriptors, colour and HDR boxes, one producer-reference time per segment derived from the grid alone (#1064) | Conditioned CMAF, segment, chunk | Timing (`internal/packager/doc.go`) |
| Archive | grid-derived keys, idempotent writes, tier chain, coarse eviction, fenced sessions, the refusal to durably keep generated content | Archive, partition, term | none (`internal/store/doc.go`) |
| Timeline | append-only event log, packaged-through watermark, watch for followers, an Interval row's stamp floored at its Configuration's (#1093) | event, packaged-through watermark | none (`internal/timeline/doc.go`) |
| Rendering | DASH MPD and HLS playlist views over a timeline at a stated instant, the I-frame and image playlists and the image AdaptationSet for trick play; a DASH Period per Configuration, or per Interval under the policy the Interval recorded (#1063) | period (a rendering only), playlist | Timing, and the sheet geometry from the preview decoder's package (`internal/dash/doc.go`, `internal/hls/doc.go`) |
| Delivery edge | the public and control listeners **and the contribution doors**, drain, protocol shape of a segment, filler regeneration on read | public listener, control listener, contribution door | Rendering, Archive, Timeline (`internal/output/doc.go`) |
| Supervision | admission and its cost model, restart policy, reconcile to a new generation | ChannelConfig, lifecycle, generation | Generation (`internal/hub/doc.go`) |
| Configuration plane | schema, precedence chain, validation, effective rendering, secret-reference resolution, the one writable document | document, generation, ChannelConfig, secret reference | none (`internal/config/doc.go`, `internal/config/secret.go`) |
| Node self-report | health, readiness, metrics, preview picture, read and mutating control surface, the operator page | readiness policy, SLI | Supervision, Configuration plane (`internal/monitor/doc.go`) |

Two axes are kept apart by name: a channel's **lifecycle** (running, restarting, stopped, failed)
belongs to Supervision, its **health** (LIVE, DEGRADED, FILLER) belongs to Generation
(`internal/hub/doc.go`).

A third distinction is newer and easy to miss. A **door** is where a connection arrives and is a
node-level socket; an **input** is what a channel declares, and a connection is routed to one by a
key it presents — an SRT `streamid`, an eRTMP `app` plus stream key, a CMAF-Ingest path prefix
(`internal/config/schema/listeners.cue:27-35`). A UDP or RTP input is the exception: it binds its
own socket and has no door (`internal/ingest/udp.go:137`), and SRT in caller mode binds nothing at
all (`internal/config/schema/input.cue:119`).

## Technical view

### Code organisation

Go module `github.com/Eyevinn/fluxpackr` (`go.mod`), one command, one frozen contract package,
internal packages one per business area.

> Rendered view: [**package dependencies, with `pkg/api` at the bottom**](diagrams/package-dependencies.html)
> — thirteen of the nineteen packages, laid out so every arrow points down, with the two edges that
> look backwards argued beside it. Source:
> [`diagrams/package-dependencies.architecture.json`](diagrams/package-dependencies.architecture.json).

```mermaid
flowchart TB
  cmd["cmd/fluxpackr (composition root)"]
  channel["internal/channel"]
  hub["internal/hub"]
  ingest["internal/ingest"]
  demux["internal/demux (+ es, pes, psi)"]
  loss["internal/loss"]
  packager["internal/packager"]
  output["internal/output"]
  monitor["internal/monitor"]
  store["internal/store"]
  timeline["internal/timeline"]
  dash["internal/dash"]
  hls["internal/hls"]
  slate["internal/slate"]
  preview["internal/preview"]
  config["internal/config"]
  timing["internal/timing"]
  paramsets["internal/paramsets"]
  iframe["internal/iframe"]
  api["pkg/api (frozen, stdlib only)"]
  cmd --> channel & hub & ingest & output & monitor & store & timeline & config & preview
  cmd -.blank import.-> dash & hls
  channel --> config & demux & hub & ingest & loss & monitor & output & packager & preview & slate
  config --> ingest
  ingest --> demux & loss
  monitor --> hub & config & preview & ingest & packager
  output --> monitor & packager & config & store
  hub --> config & ingest
  dash & hls & config & monitor & output --> iframe
  dash & hls --> preview
  channel & hub & ingest & dash & hls & packager & output & monitor & preview & slate & config --> timing
  dash & hls & packager & output & preview & slate & paramsets --> api
  loss & timing & store & timeline & iframe & demux --> api
```

| Build unit | Implements (business area) | Depends on (internal) | Path |
|---|---|---|---|
| `cmd/fluxpackr` | composition root: constructs the clock, stores, listeners, doors, hub; signal loop | channel, config, hub, ingest, monitor, output, preview, schedule, store, timeline, timing, api; dash and hls by blank import | `cmd/fluxpackr/main.go`, `serve.go` |
| `pkg/api` | the contract set: 50 frozen types, the only surface an external adapter compiles against | none | `pkg/api/doc.go`, `pkg/api/freeze_test.go`, `docs/internal/interface-freeze.md` |
| `internal/channel` | Generation | config, demux, hub, iframe, ingest, loss, monitor, output, packager, paramsets, preview, schedule, slate, timing, api | `internal/channel/` |
| `internal/hub` | Supervision | config, ingest, timing, api | `internal/hub/` |
| `internal/ingest` | Ingest — four transports, the producer seam, the merge, redundancy, the door limiter | demux, loss, paramsets, timing, api | `internal/ingest/udp.go`, `rtp.go`, `srt.go`, `ertmp.go`, `cmafingest.go`, `seam.go`, `composite.go`, `redundancy.go`, `limits.go`, `registry.go` |
| `internal/loss` | Loss verdict | api | `internal/loss/detector.go` |
| `internal/demux` | Demux | api, and its own `es`, `pes`, `psi` subpackages | `internal/demux/session.go`, `serviceinfo.go`, `es/`, `pes/`, `psi/` |
| `internal/paramsets` | codec facts derived from parameter sets | api | `internal/paramsets/paramsets.go` |
| `internal/timing` | Timing, plus the shared manifest projection | api | `internal/timing/anchor.go`, `grid.go`, `stage.go`, `projection.go` |
| `internal/packager` | Packaging | paramsets, timing, api | `internal/packager/` |
| `internal/slate` | Slate (AVC, HEVC video; AAC, AC-3, E-AC-3 silence) | paramsets, timing, api | `internal/slate/` |
| `internal/store` | Archive (RAM ring, disk spill, partition janitor, reclaim, the filler refusal) | api | `internal/store/memory.go`, `spill.go`, `partition.go`, `reclaim.go`, `filler.go`, `resumption.go` |
| `internal/timeline` | Timeline (in-process sink) | api | `internal/timeline/inproc.go` |
| `internal/schedule` | a channel's planned schedule: XMLTV or the hourly default, now/next (epic #1291); the XMLTV poll loop and its follower | config, timing, api | `internal/schedule/schedule.go`, `xmltv.go` |
| `internal/dash`, `internal/hls`, `internal/iframe` | Rendering | iframe, paramsets, preview (the tile and sheet size, `internal/dash/thumbnail.go:83-84`, `internal/hls/image.go:66`), timing, api | `internal/dash/`, `internal/hls/`, `internal/iframe/iframe.go` |
| `internal/output` | Delivery edge: the public and control pair, the contribution doors, TLS, drain, origin routes | config, iframe, monitor, packager, paramsets, store, timing, api | `internal/output/listeners.go`, `origin.go`, `filler.go`, `acme.go`, `writer.go` |
| `internal/monitor` | Node self-report and control surface | config, hub, iframe, ingest, packager, preview, schedule, timing, api, its own `ui` | `internal/monitor/handler.go`, `auth.go`, `transaction.go`, `streams.go`, `collectors.go`, `nodeclock.go` |
| `internal/config` | Configuration plane (CUE schema, loader, document writer, secret resolution) | iframe, ingest, timing, api | `internal/config/schema/*.cue`, `load.go`, `document.go`, `secret.go` |
| `internal/preview` | preview picture decoder, and the picture half of the Thumbnail track: a tile decoded behind the same permit, scaled, three composed into a sheet | paramsets, timing, api | `internal/preview/decoder.go`, `scale.go`, `sheet.go` |
| `internal/testgolden`, `testroutes`, `testsupport`, `live` | test harnesses only | none | `internal/testgolden/`, `internal/live/` |

Dependency rule: everything points down to `pkg/api`, which imports only the standard library and
is frozen by `pkg/api/freeze_test.go` at 50 types, none of them provisional
(`docs/internal/interface-freeze.md:33`, `:111`), each frozen type's name, fields and methods
pinned by `TestTheFrozenSignaturesArePinned` against its `signatures.golden`
(`pkg/api/freeze_test.go:113-118`);
`internal/channel` is the only package that composes the pipeline and nothing but `cmd` imports it;
no cycles exist in the import graph (derived from non-test imports across `internal/*/`). Renderers
register themselves from `init()` and are selected by the composition root's blank imports, so the
protocols a build answers for are a property of `cmd/fluxpackr/serve.go:24-30`.

Two edges are worth stating because they look backwards:

- **`internal/config` imports `internal/ingest`**, and not the other way round. The transport
  registry is populated by each transport's own `init()`, so it is only correct in a binary that
  links the registering package — a registry in a leaf both could import would be empty in
  `internal/config`'s own test binary and would refuse every transport, including the ones that
  work (`internal/ingest/registry.go:31-43`). The consequence is that `internal/ingest` may never
  import `internal/config`, which is why `config.ResolveSecret` hands the composition root raw
  bytes rather than a transport reaching for its own credential
  (`internal/config/secret.go:10-33`, `:65`).
- **`internal/loss` is a leaf on purpose.** Both `internal/channel` and `internal/ingest` need the
  down verdict, and `internal/channel` imports `internal/ingest` — so the rule could not live in
  either, and putting a gap detector in `internal/timing` would have been for the dependency graph
  and no other reason (`internal/loss/doc.go`).

Third-party direct dependencies (`go.mod`): `cuelang.org/go` (schema), `Comcast/gots` (transport
stream), `Eyevinn/mp4ff`, `hi264`, `hi265` (fMP4 and slate encoding), `Eyevinn/dash-mpd`,
`hls-m3u8` (manifests), `go-chi/chi` (routing), `prometheus/client_golang` (metrics),
`caddyserver/certmagic` (ACME, `go.mod:45`), `datarhei/gosrt` (SRT).

Build and verification: `make build` produces one static binary with `CGO_ENABLED=0` (`Makefile`);
`make check` is the per-commit gate — `Makefile` `check:` is the list, and
`docs/developer-guide.md` § 4 says what each target guards; CI runs only `make check`
(`.github/workflows/ci.yml:39`); nightly adds race, fuzz, external box oracles and DASH-IF
validation (`.github/workflows/nightly.yml`); `make vulncheck` runs govulncheck over the module in
its own workflow, on every push and pull request and on weekday mornings, because the database it
reads moves without a commit (`.github/workflows/govulncheck.yml`).

### Runtime behaviour

One OS process. Every unit below is a goroutine or goroutine group inside it; every
`chan MediaUnit` has exactly one owner that closes it (`internal/hub/doc.go`). Defaults are from
`internal/config/schema/defaults.cue`, `channel.cue` and `listeners.cue`.

| Runtime unit | Runs | Invoked by | Concurrency | Talks to | Sync/async | Timeout | On failure |
|---|---|---|---|---|---|---|---|
| signal loop | `supervise` in `cmd/fluxpackr/serve.go:655` | SIGHUP, SIGTERM, SIGINT | main goroutine; a reload holds the control plane's transaction lock, so it never runs beside a control transaction (`serve.go:724-730`, #451) | config loader, hub reconcile, listeners drain | sync | drain 30s (`defaults.cue:54`) | SIGHUP with an invalid document leaves the running generation untouched (`serve.go:719`); a changed `listeners`, `logging` or `node` field that only a restart applies is left out, the rest is applied, and one WARN names it as taking effect on restart (`internal/config/restart.go:86`, `internal/monitor/transaction.go:593`, #494, #532) |
| public delivery server | `internal/output/listeners.go`, routes in `origin.go:300` | HTTP from players and CDN on `:8081` (`defaults.cue:15-16`) | one goroutine per connection | store, timeline, renderers, slate regeneration | sync request/response, chunked body while a segment grows | readHeader 10s, read 30s, write 0s (unbounded, streaming), idle 120s (`defaults.cue:18-23`) | drained first on shutdown; 404 for unknown channel; 503 counted by A20 |
| control server | `internal/output/listeners.go`, routes in `internal/monitor/handler.go:334-362` | HTTP from operators and Prometheus on `:8080` (`defaults.cue:44-45`) | one goroutine per connection | config store, hub, health, preview, timeline | sync | readHeader 10s, read 30s, write 30s, idle 120s (`defaults.cue:49-52`) | bearer required off loopback, else startup refusal (`internal/monitor/auth.go`); `/healthz` and `/readyz`'s status answer without it, `/readyz`'s reason only with it (`internal/monitor/handler.go:278-284`, #798); drained last, outliving delivery and the channels |
| SRT contribution door | `internal/ingest/srt.go:1107`, bound before the pair (`cmd/fluxpackr/serve.go:314-321`) | an SRT caller connecting, routed by `streamid`, which on a listener input must be the input's own `<channel>/<input>` (`input.cue:150-162`, #505) | one goroutine per connection | the per-input demux session | async | peer-idle 5s (`listeners.cue:434`), 30s without a payload (`:425`), TSBPD latency 120ms (`:417`) | closed, never drained; a door that dies is logged and left dead, delivery is untouched (`cmd/fluxpackr/serve.go:334-338`); a second caller for a route already held is refused and the incumbent keeps it (`internal/ingest/srt.go:135-142`, #347) |
| eRTMP contribution door | accept loop from `internal/ingest/ertmp.go:805`; the socket is bound by `internal/output` | a publisher dialling, routed by `app` + stream key | one goroutine per connection | the per-input unit producer | async | idle 5s — a publish deadline, not an HTTP keep-alive (`listeners.cue:498`) | `republish` decides whether a second publisher is refused or replaces the incumbent (`input.cue:231`) |
| CMAF-Ingest contribution door | HTTP handler from `internal/ingest/cmafingest.go`, mounted by `internal/output` | an encoder POSTing to a path prefix | one goroutine per request, and one request per track for the life of the channel | the per-input unit producer | async | read 0s, so a chunked POST is never cut on a timer (`listeners.cue:533`, #286), and a positive one beside `sourceIdleTimeout` is refused (`internal/config/load.go:1284`, #1152); idle 120s (`listeners.cue:571`), `sourceIdleTimeout` 8s between complete fragments (`:562`) | the one transport delivering a whole segment at a time, which the liveness rules are told explicitly rather than left to infer (`internal/ingest/delivery.go`) |
| door limiter, one per door | `internal/ingest/limits.go` | every accepted connection | shared, per door | the door's accept path | sync | — | bounds connections, attempts per minute and bytes per second per source, where every request of one CMAF-Ingest source shares one budget (`internal/ingest/limits.go:31-37`, #492); all three default to 0, meaning no bound (`listeners.cue:325-361`) |
| channel supervisor, one per channel | `internal/hub/supervise.go` | `hub.Start` after listeners bind; reconcile | one goroutine per channel | builds source and sink | async | backoff base 1s, factor 2, cap 60s; stable after 5m (`defaults.cue:87-94`) | more than 5 restarts in 10m is terminal `failed` (`internal/hub/restart.go:117`); permanent defect or stale term fails at once |
| ingest branch, one per input | `internal/ingest/composite.go`, `seam.go` | socket bound or connection accepted at channel start | one goroutine per input, merged into one trunk | a demux session (datagram shape) or the merge directly (unit shape) | async over `chan MediaUnit` | heartbeat 5s (`channel.cue:38`) | above the merge a bounded window may drop with gap accounting; below it dropping is forbidden (`internal/ingest/doc.go`) |
| redundancy arbiter, one per group | `internal/ingest/redundancy.go` | a standby declared on the channel | one per redundant group, inside the merge | one `loss.Detector` per leg | async | the channel's own `lossTimeout` and `hysteresis` — deliberately not a second set | switches the carrying leg; `switchBack` decides whether a recovered active takes it back (`channel.cue:255`) |
| sink (anchor, packager, writer) | `internal/channel/sink.go` | the channel's pipeline | one goroutine per channel | store, timeline, preview cells, health reporter | async | segment 2s, chunk 500ms, hysteresis 5s, maxDuration 0s = off (`channel.cue:67`, `:101`, `:324`, `:336`) | loss switches the track to slate; a defect ends the run with `hub.ErrPermanentDefect` |
| store janitor and spill | `internal/store/partition.go`, `spill.go` | partition roll | per store | disk when `segdir` is set | async | retention = `window` 60s, never less than three target durations of whole segments plus two, (⌈3T/d⌉ + 2)·d (`channel.cue:109-116`, #523, #607, #662); with thumbnails on, never less than ⌈3T/S⌉·S plus two segments on the sheet span S = 3k·d, which is then the default too (`:118-123`, `internal/timing/window.go:53`, #1162) | a spill tier refusing packs is A11; eviction is by whole partition, never per segment; a quota is required alongside `segdir` (`node.cue:72`) |
| timeline watcher | `logTimeline` in `cmd/fluxpackr/serve.go:566` | channel start | one goroutine | logger | async | none | logs a marshal error and continues |
| preview decoder | `internal/preview/decoder.go:90` | control request for `/preview.jpg`, and a thumbnail stage's tile, which takes the same permit (`cmd/fluxpackr/serve.go:247-249`, #481) | one node-wide decode permit | preview cells | sync on request | cadence 10s, deadline 2s, maxPixels 8912896 (`defaults.cue:116-120`), applied again on every reload (`decoder.go:251`, #534) | a decoder panic is A22 |
| thumbnail stage, one per Configuration on a channel with `thumbnails: true` | `internal/channel/thumbnail.go:203` `start`, `:287` `run` | the Configuration opening, with an AVC or HEVC video track | one goroutine, fed by the sink through a queue one sheet's positions deep that it never waits on (`thumbnail.go:152`, `:217` `tap`) | the preview decoder, the store through the Configuration's writer | async | the decoder's deadline | a tile track whose picture the decode budget refuses opens no image track (`thumbnail.go:114`, #1158); a full queue or a failed decode leaves a blank tile, counted on `fluxpackr_thumbnail_failures_total` by reason; no media segment waits for it; a tile's decoder panic is A22 and one ERROR line (`deploy/alerts.yaml:532`, `thumbnail.go:347`; #481, #996, #1139); priced at admission as one unit (`internal/hub/cost.go:185`, #485) |
| schedule poll loop, one per running channel with an XMLTV `schedule`, and its follower, one per running channel | `internal/schedule/schedule.go` `Schedule.Run`, started by its follower, `Followed.Run` in the same file, which the sink stage starts in `internal/channel/stages.go` | the channel's pipeline starting; stops with it | one goroutine; the follower is one more on every running channel, the hourly default's included, since that is how an added `schedule` is seen | the XMLTV file | async | polls every 30s (`schedule.PollInterval`); the follower reads the channel's `schedule` from the live configuration at the same cadence | a failed read or parse keeps the last good read; the WARN lines it logs, and when, are the user guide's (section 5, "The programme schedule"); a `schedule` edit is live (`config.LiveFields`), so it rebuilds nothing: the follower stops the loop and starts one on the new source; a hung read stalls only the loop inside it, and the sink, `/api/streams` and `/metrics` read the last good read, which ages; a loop stopped while its read hangs returns once the read does, so until then each stop leaves one goroutine behind: an edit's new loop reads its own file under its own lock, and a restart's waits on the hung loop's lock, a growth the restart-storm limit bounds (#1294, #1402, #1423) |
| node clock sampler | `internal/monitor/nodeclock.go` | metric scrape | one per node | the wall and monotonic clocks | sync | absent until 60s of scrapes are in hand | publishes this host's own wall-versus-monotonic slew, so an operator can tell NTP here from a drifting encoder there; wired into no re-anchor decision on purpose |
| ACME manager | `internal/output/acme.go:99` | a listener with `tls.mode: acme` | certmagic's own goroutines | ACME issuer, storage dir | async | `acmeObtainTimeout` at bind | bind fails if the first certificate cannot be obtained |

### S1 at runtime

```mermaid
sequenceDiagram
  participant Enc as Encoder
  participant Door as contribution door
  participant In as ingest branch (+demux)
  participant Sink as channel sink
  participant St as store
  participant TL as timeline
  participant Pub as public server
  participant Pl as Player
  Enc->>Door: connect or publish, routed by streamid, app+key, or path
  Note over Door,In: UDP and RTP have no door: the branch binds its own socket
  Door->>In: bytes
  In->>Sink: access units (chan MediaUnit)
  Sink->>Sink: anchor first complete track set, open Configuration
  Sink->>St: Put chunk under channel/{configID}/{track}/N
  Sink->>TL: append Configuration/Interval events
  Pl->>Pub: GET /channels/{ch}/hls/index.m3u8
  Pub->>TL: read timeline at NowMS
  Note over Pub,TL: nothing listed yet: hold, re-render until a segment is listed
  Pub-->>Pl: playlist (gzip if offered)
  Pl->>Pub: GET .../{configID}/{track}/N.m4s
  Pub->>St: read, blocking past end until appended
  Pub-->>Pl: chunked segment
```

### S2 at runtime

```mermaid
sequenceDiagram
  participant Enc as Encoder
  participant In as ingest branch
  participant Det as loss.Detector
  participant Arb as redundancy arbiter
  participant Sink as channel sink
  participant Sl as slate generator
  participant St as store
  participant Mon as health/metrics
  Enc-xIn: units stop, or the socket closes
  In->>Sink: heartbeat only (5s)
  In->>Det: last real unit, leading edge, transport latch (the closed input's tracks)
  alt a standby was declared
    Det-->>Arb: Down
    Arb->>In: carry the channel on the standby leg
    Note over Arb: switchBack decides whether a recovered active takes it back
  else no standby
    Det-->>Sink: Down after lossTimeout
    Sink->>Mon: state FILLER or DEGRADED
    loop each grid position while down
      Sink->>Sl: generate slate for position N
      Sl-->>Sink: segment on the same init
      Sink->>St: Put (ring only; the durable tiers refuse it)
    end
  end
  Enc->>In: units resume
  Note over In,Sink: a rebound session flags its first unit, judged on the anchor
  Det->>Det: a run of real media sustained for the hysteresis window
  Det-->>Sink: Flowing
  Sink->>Sink: re-anchor only if the anchor no longer places it
  Sink->>Mon: state LIVE
```

### S3 at runtime

```mermaid
sequenceDiagram
  participant OS as OS signal
  participant Sup as signal loop
  participant Rd as readiness
  participant Hub as hub
  participant Door as contribution doors
  participant Pub as public server
  participant Ctl as control server
  OS->>Sup: SIGTERM
  Sup->>Rd: fail /readyz
  Sup->>Pub: DrainDelivery (phase 1)
  Pub->>Door: close, do not drain
  Sup->>Hub: graceful stop, finish the in-flight position (phase 2)
  Sup->>Ctl: DrainControl (phase 3, last)
  Sup-->>OS: exit 0, or log ErrDrainDeadline
```

## Deployment view

One static binary, `fluxpackr serve -config <file>.cue`, one process per node
(`cmd/fluxpackr/main.go:30-42`; the command set is `serve` and `version`, nothing else). No
container image, unit file, or orchestration manifest for the serving node is in the repo. The one
Dockerfile is the DASH-IF conformance validator the nightly lane runs
(`hack/conformance/dashif.Dockerfile`), and the one unit file is a macOS LaunchAgent for the weekly
verification soak, not for serving (`hack/macos/com.eyevinn.fluxpackr-verification.plist`).

> Rendered view: [**where the ports are, and what sits outside the process**](diagrams/deployment.html)
> — the one process with its boundary drawn, the doors inside it, and what a deployment must choose
> that this repository does not. Source:
> [`diagrams/deployment.architecture.json`](diagrams/deployment.architecture.json).

```mermaid
flowchart TB
  subgraph Contrib["Contribution network"]
    Encoder[Encoder or contribution feed]
  end
  subgraph Edge["Public network"]
    CDN[CDN or load balancer]
  end
  subgraph Mgmt["Management network"]
    Prom[Prometheus, 15s scrape]
    Op[Operator]
  end
  subgraph Node["fluxpackr node (one process)"]
    Doors["contribution doors: srt, rtmp, cmafIngest — port required, no default"]
    UDPIn["per-input UDP/RTP sockets"]
    Pub[":8081 public listener, plaintext by default"]
    Ctl[":8080 control listener, loopback by default"]
    RAM[(in-memory ring, sized by window)]
    Disk[(node.segdir disk tier, optional, quota required)]
    ACME[(tls.storage dir, acme mode only)]
  end
  subgraph Ext["External, configured but inert"]
    PG[(Postgres lease and timeline, HA milestone)]
  end
  Encoder -- UDP/RTP/multicast --> UDPIn
  Encoder -- SRT, Enhanced RTMP, CMAF-Ingest --> Doors
  CDN --> Pub
  Prom --> Ctl
  Op --> Ctl
  Node -.-> PG
```

| Node | Hosts (runtime units) | Count | Environment | Exposed on | Backup / recovery |
|---|---|---|---|---|---|
| fluxpackr process | all runtime units above | 1 per node; role `all-in-one` default, `packager`, `view`, `worker` accepted (`node.cue:14`, `defaults.cue:64`) | none defined in repo | `:8081` public (host `""`), `:8080` control (host `127.0.0.1`) (`defaults.cue:15-16`, `:44-45`) | grid recomputed from wall clock on restart; the process is otherwise stateless |
| contribution doors | the SRT, eRTMP and CMAF-Ingest accept paths | 0 to 3 per node, each optional (`listeners.cue:44-46`) | | an operator-declared host and port — **there is no default port**; `#Listener` constrains only the range (`listeners.cue:108`), and the loader refuses two listeners on one port and interface, the SRT door's UDP port excepted against TCP ones (`internal/config/load.go:1053`, #506). `examples/contribution-doors.cue:76-107` uses 5010, 5011 and 5012 | none; a door holds no state |
| per-input UDP/RTP sockets | one ingest branch each | one per udp or rtp input | | the input's own `host` and `port` (`input.cue:64-109`); a multicast input binds wildcard and joins the group; the loader refuses either on the SRT door's UDP port and interface (`internal/config/load.go:1100-1112`, #524); with `allowSources` set, a datagram from any other address is dropped at the read and counted (`internal/ingest/udp.go:374` `sourceAllowlist`), and on Linux a multicast socket receives only the group it joined (`internal/ingest/multicastall_linux.go:11`; #826) | none |
| in-memory ring | segment hot tier | 1 per process | | not exposed | lost on restart; refills at one segment per `d` |
| `node.segdir` volume | disk spill tier, packs per partition | 0 or 1 per process (`node.cue:59`) | | not exposed | reclaimed at startup; survives SIGKILL (`internal/store/reclaim.go`). `segdirQuota` is required alongside it (`node.cue:72`) |
| `tls.storage` directory | ACME certificates and account | 0 or 1 per listener (`internal/output/acme.go`) | | not exposed | renewed in-process by certmagic |
| Prometheus | scrapes `/metrics`, evaluates `deploy/alerts.yaml` | external | | reaches `:8080` | rules assume a 15s scrape, 1m evaluation and a 2s grid (`deploy/alerts.yaml:23-25`) |
| CDN or load balancer | fronts the public listener, terminates TLS unless the listener does | external | | | readiness on `/readyz` drives routing during drain; the probe needs no token, the reason does (#798) |
| Postgres | lease, timeline, config for multi-node HA | external | | | not connected in this build; configuration validates and warns `configured_inert` (`cmd/fluxpackr/serve.go:1301-1309`, `examples/ha-profile.cue`) |

TLS is per listener, doors included: none, `static` (a certificate path plus a key reference), or
`acme` (domains, email and storage required) (`internal/config/schema/listeners.cue:166-250`,
`internal/output/doc.go`). A `tls` block on the SRT door is a validation error, because SRT carries
its own encryption (`listeners.cue:372-374`). A door bound off loopback must be guarded: the loader
refuses a CMAF-Ingest door with auth `none` there, and an SRT door with no passphrase unless every
listener-mode input routed through it declares its own (`listeners.cue:381-387`,
`:578-582`; #364, #509). Every door secret is at least 10 bytes (`cmd/fluxpackr/serve.go:2349`,
#774). Secrets are references to an environment variable or
a file, never literals, and one function resolves them (`internal/config/secret.go:65`,
`examples/ha-profile.cue`). CI runs on GitHub-hosted `ubuntu-latest`; the nightly oracle and DASH-IF
lanes need Docker (`.github/workflows/nightly.yml`).

## Traceability

| Scenario step | Business owner | Module | Runtime hop | Deployment node |
|---|---|---|---|---|
| S1.1 | Delivery edge, Ingest | `internal/output/listeners.go`, `internal/ingest` | encoder → door, or encoder → the branch's own socket | fluxpackr process; a door port from `listeners`, a udp/rtp port from the input |
| S1.2 | Demux | `internal/demux` | ingest branch → demux (same goroutine), or no demux at all on the unit-producer shape | fluxpackr process |
| S1.3 | Generation, Timing | `internal/channel`, `internal/timing` | branches → merge → trunk → sink | fluxpackr process |
| S1.4 | Packaging | `internal/packager` | sink → packager (in the sink goroutine) | fluxpackr process |
| S1.5 | Archive, Timeline | `internal/store`, `internal/timeline` | sink → store Put, sink → timeline append | in-memory ring, `segdir` volume if set |
| S1.6 | Rendering, Delivery edge | `internal/hls`, `internal/dash`, `internal/output` | player → CDN → public server → timeline | `:8081`, CDN |
| S1.7 | Delivery edge, Archive | `internal/output`, `internal/store` | public server → store read | `:8081`, in-memory ring or `segdir` |
| S1.8 | Generation, Rendering, Archive | `internal/channel/thumbnail.go`, `internal/preview`, `internal/dash`, `internal/hls`, `internal/output/origin.go` | sink → thumbnail stage → preview decoder → store; player → public server → sheet read | fluxpackr process, `:8081`, in-memory ring or `segdir` |
| S2.2 | Loss, Generation | `internal/loss/detector.go`, `internal/channel/sink.go` | branch arrivals and heartbeats → detector; a closed input → its own tracks latched | fluxpackr process |
| S2.3 | Ingest | `internal/ingest/redundancy.go` | detector verdict → arbiter → merge | fluxpackr process; the standby's own door or socket |
| S2.4 | Generation, Slate | `internal/channel/fill.go`, `internal/slate` | sink → slate generator → packager | fluxpackr process |
| S2.5 | Delivery edge, Archive | `internal/output/filler.go`, `internal/store/filler.go` | public server → regenerate from the timeline | `:8081` |
| S2.6 | Loss, Timing | `internal/loss`, `internal/ingest/seam.go`, `internal/timing/anchor.go`, `internal/timing/stage.go` | sustained run → `LIVE`, re-anchored only if the anchor no longer places it; a rebound session's first unit → judged on the anchor | fluxpackr process |
| S3.1-2 | Node self-report | `internal/monitor` | signal loop → readiness | fluxpackr process; the CDN sees `/readyz` fail |
| S3.3-4 | Delivery edge, Supervision, Node self-report | `internal/output/listeners.go`, `internal/hub`, `internal/monitor/transaction.go` | DrainDelivery → channels stop under the transaction lock → DrainControl | fluxpackr process; doors close in phase 1 |
| S3.5-6 | Archive | `internal/store/reclaim.go` | startup → reclaim `segdir` | `segdir` volume |
| S4.1-2 | Node self-report | `internal/monitor/handler.go` | operator → control server | `:8080` |
| S4.3-4 | Configuration plane, Supervision | `internal/config`, `internal/hub/reconcile.go` | transaction → document write → reconcile | fluxpackr process, config file on local disk |
| S4.5 | Configuration plane | `cmd/fluxpackr/serve.go:729` `reapply`, `internal/monitor/transaction.go` | SIGHUP → signal loop → reload under the transaction lock | fluxpackr process |
| S4.6 | Configuration plane | `internal/config/restart.go`, `internal/monitor/transaction.go` | transaction or reload → restart-only fields named → answer and one WARN line | fluxpackr process |
| S4.7 | Supervision, Timing, Rendering, Archive | `internal/hub/reconcile.go`, `internal/timing/projection.go`, `internal/hls`, `internal/dash`, `internal/store/partition.go` | reconcile → channel restart → new Configuration on the timeline → the retired one bounded on its own grid | fluxpackr process, in-memory ring |
| S5.1-3 | Supervision | `internal/hub/supervise.go`, `restart.go` | supervisor goroutine | fluxpackr process |
| S5.4 | Supervision, Generation, Archive | `internal/hub/supervise.go:44`, `internal/channel/defect.go`, `internal/store` (`ErrStaleTerm`) | sink → supervisor | fluxpackr process |

## Gaps

- **No deployment descriptor.** No Dockerfile, systemd unit, Kubernetes manifest, or Terraform for
  the serving node is in the repo, and `deploy/` holds two files: `alerts.yaml` and the promtool
  cases `make alerts-test` evaluates it against, `alerts_test.yaml` (`Makefile:539-540`, #394).
  Environments (dev, staging, prod) are not defined anywhere. Likely lives in a separate deployment
  repository or is not yet written.
- **Node roles are declared, not exercised.** The schema accepts `packager`, `view` and `worker`
  (`node.cue:14`), and ADR-0013 defines what each runs, but this build runs every role as
  `all-in-one`; the HA profile logs `configured_inert` (`cmd/fluxpackr/serve.go:1301-1309`) and
  `go.mod` carries no Postgres driver. ADR-0003's leader election, fencing across nodes, and
  follower backfill are design, not code, except for the term-fenced write and append sessions
  already in `internal/store` and `internal/timeline`.
- **Archive adapter absent.** `internal/store/doc.go` names a write-through archive adapter as the
  eventual third tier; only the RAM ring and the local disk spill exist.
- **Low-latency and cue signalling are owed.** The renderers' and packager's charters now say what
  is not written: no LL-DASH signalling or LL-HLS parts, preload hints and blocking reload (PKG-9,
  PKG-10), no EventStream, emsg, DATERANGE or interstitial cue carriage (AD-3, AD-4, AD-6, PKG-11),
  no Alternative-MPD break (AD-5) and no per-chunk prft (`internal/dash/doc.go:7-10`,
  `internal/hls/doc.go:8-10`, `internal/packager/doc.go:5-9`; #1041). The chunked segments S1.7
  streams are the low-latency half that is built.
- **Anchor sources: two of five.** `arrival-time` and `cmaf-ingest-tfdt` are implemented
  (`internal/config/channel.go:487`). `temi`, `smpte-timecode` and `coordinated-external` are
  declarable, validated and refused by name — a channel that asked for one and silently got
  arrival-time anchoring would be a channel whose determinism claim is false.
- **A listener change costs a restart of the one process.** Every `listeners` field except
  `drainTimeout` and the RTMP door's `streamKeyRef`, every `logging` field except `level`, and
  `node.segdir` and `segdirQuota` take effect only on restart (`internal/config/restart.go:8-55`,
  #494, #532). That includes a `static` certificate: it is loaded once, at bind
  (`listeners.cue:167-168`), and the runbook's answer to a stalled renewal is to restart the node
  ([runbook A24](runbook.md#a24-certificate-close-to-expiry)). What a rotation or door edit then
  costs every channel on the node, with the HA profile inert, is stated in `docs/user-guide.md` §7,
  "TLS: three modes" (#549).
- **Physical view has no numbers of its own.** Host sizing, replica counts, and network zoning are
  absent from the repo; the runbook gives per-node capacity gates (`maxChannels` 50, `maxUnits` 700
  — `defaults.cue:70`, `:82`) but not host specs. The contribution doors have no default port at
  all, so a deployment must choose three more numbers the repo does not suggest.

### Closed since the previous pass

- **ACME is accepted by the schema and refused by the loader.** The premise did not hold: the
  loader already accepted `mode: "acme"` at `75247a6` (`checkTLS`, now
  `internal/config/load.go:1363`, which requires domains, email and storage under it), and
  `internal/live/tls_acme_live_test.go` was in the tree. What the gap read was a stale schema
  comment, and #292 dropped it (`96b2d0e`); `listeners.cue:188-191` now says the loader requires
  the three fields and `internal/output` obtains the certificate at bind.
- **No alert fires on a contribution-door refusal.** Withdrawn. The series is still in no rule —
  grep of `deploy/alerts.yaml` at `e2ba869` — but that is a decision the runbook argues, and argued
  at `75247a6` too: a door refuses as its ordinary work, a refusal that takes a channel off air
  arrives as A5 or A2, and the memory and CPU the bounds protect arrive as A23
  (`docs/runbook.md:1341`, § 7 "Watched but not alarmed").

## Handoffs

- Rendering: **the three structural views are rendered** with the `archify` skill into
  `docs/diagrams/`, each linked from the section it explains rather than collected in a gallery.
  Each passes that skill's nine artifact checks with no errors or warnings and is contained at
  1440x900, 1600x1000, 1920x1080 and 2048x1320 in both themes. Every rendered diagram keeps its
  `.architecture.json` source beside it, and the Mermaid in this document stays the source of the
  facts.
- Rendering, **not done and why**: the three `S1/S2/S3 at runtime` sequences are left as Mermaid.
  `archify`'s sequence schema has no `alt` construct — messages are a flat list ordered by `y` — so
  S2, whose entire point is that one loss verdict produces *either* a standby switch *or* a fill,
  would render as a straight run implying both happen. That is a worse diagram than the one already
  in this document, not a better one. S1 and S3 could be rendered faithfully, but three sequences of
  which one would be wrong is not a set worth having, and rendering only the other two would leave
  the reader wondering why the interesting one is missing.
- Glossary: `CONTEXT.md` already is the ubiquitous language and this document uses its terms, so no
  `/ubiquitous-language` run is needed. The one term pair worth a reader's attention is `programme`
  (an EPG entry) versus `program` (an MPEG multiplex), which `CONTEXT.md` governs deliberately.
  This pass adds a second that `CONTEXT.md` does not yet carry: **door** (a node-level socket a
  connection arrives on) versus **input** (what a channel declares and a connection is routed to).
- This pass redrew the three rendered views from their edited `.architecture.json`: the package
  dependencies gained the `internal/hub` → `internal/ingest` edge #457 added, the Deployment view's
  cards lost the ACME claim and say what `deploy/` holds, and all three titles name `e2ba869`.
  Each passed the same nine checks and the four desktop sizes again.
- Glossary, this pass: `CONTEXT.md` now carries the terms the views use that it lacked —
  **Handover**, **Retired Configuration**, **Restart-only field**, and **Door** (with input), the
  last one listed above by the previous pass. A **held** manifest request (it waits for its
  document to list a segment) stays defined here and not there: it is the origin's mechanism, not
  domain language.
- This pass (`e2ba869..d9905c2`) redrew no rendered view, and their titles still name the commit
  they were drawn at. The package-dependencies view draws a curated subset of edges among its
  thirteen packages (`cmd` → `config` and `channel` → `timing` are not drawn either), and the three
  new edges, which carry names and error sentinels, do not change the shape it argues; the
  Mermaid above is the complete graph. The business-areas and deployment views did not move.
- Glossary, this pass: no term the views use is missing from `CONTEXT.md`, which now also carries
  **Late return** and **Catch-up**; its **Timing anchor** entry no longer says the anchor follows a
  drifting clock (#974).
- The `d9905c2..e9b4591` pass redrew one rendered view. The business-areas view gained the
  Generation → Archive call the Thumbnail track's sheets take, and its title names `e9b4591`; it
  passed the same nine checks with no errors or warnings and is contained at the four desktop sizes
  in both themes. The package-dependencies view did not move: `internal/dash`, `internal/hls` and
  `internal/preview` are not among its thirteen packages, so the two new edges have nothing to land
  on. The deployment view did not move: no port, node, volume or door changed in the range.
- Glossary, the `d9905c2..e9b4591` pass: the terms the new content uses — **Thumbnail track**, its
  **sheet**, the **I-frame track** — are `CONTEXT.md`'s already. `hlsWindow` and `periodPolicy`
  are configuration keys, not domain terms, and stay in the schema.
- For the owner of `internal/dash`: its charter still says the one Period policy built is one Period
  per Configuration (`internal/dash/doc.go:10-11`), written before #1063 built the per-Interval
  policy (`internal/dash/period.go:179`). This document follows the code.
- The `e9b4591..70b7706` pass redrew no rendered view, and their titles still name the commit they
  were drawn at. The package-dependencies view did not move: the import graph is the same 89 edges
  at both commits. The business-areas view did not move: no area or call changed, and the Timeline
  row's watermark it renamed is not drawn. The deployment view did not move: no port, node, volume
  or door changed in the range.
- Glossary, the `e9b4591..70b7706` pass: no term the views use is missing from `CONTEXT.md`; the
  **packaged-through watermark** the Timeline row now names is the one its **I-frame track** entry
  uses (`CONTEXT.md:178`).
- For the owner of ADR-0004: `docs/adr/0004-channel-intervals.md:169` still says "produced-through
  watermark"; the code and `CONTEXT.md` call it the packaged-through watermark
  (`internal/timeline/doc.go:36`). This pass leaves the ADR alone.
