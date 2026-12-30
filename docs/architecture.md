# Architecture: open-origin

**This document is in the past tense.** It describes the code as built, as of December 2026, in 4+1
views, and every structural claim names the file it was read from — so a reader can open the path
and check. Its sibling [`docs/system-architecture.md`](system-architecture.md) is in the future
tense: a study of the full 24/7 + events + retrieval + VOD/FAST system and which of four candidate
architectures it should take. **Nothing in that document is a statement about what runs today, and
nothing here is a statement about where the system is going.** A capability you find there and not
here has not been built.

## Scope

- **What it covers:** one open-origin node: how a contribution feed becomes DASH and HLS, how the
  node stops, restarts and is replaced, how the code is organised, and what the node needs from the
  hosts and networks around it. What is declared or planned but not built is under
  [Gaps](#gaps).
- **Who it is for:** developers joining the codebase, on-call operators, and reviewers.
- **How the views map to 4+1:** the scenarios (S1 to S7) are the "+1"; the Business view is the
  logical view; the Technical view holds the development view (Code organisation) and the process
  view (Runtime behaviour); the Deployment view is the physical one. [Traceability](#traceability)
  ties each scenario step to its owner, its module and where it runs.
- **How claims are sourced:** a path in parentheses is the file the claim was read from, with the
  symbol beside it where one name says it. A bare `*.cue` name is a file in
  `internal/config/schema/`; any other bare file name is in the directory last named beside it.
- **Names:** vocabulary is `CONTEXT.md`'s. Requirement IDs (`OUT-3`, `HA-3`, ...) refer to
  `REQUIREMENTS.md`, and the rationale is in `docs/adr/`. Alert IDs (`A1`, `A13`, ...) are the
  section anchors in `docs/runbook.md`; the rules themselves are in `deploy/alerts.yaml`, which names
  them differently — `A1` is `OpenOriginChannelWhollyOnFiller`.
- **Diagrams:** the Mermaid figures in this document are the source of the facts. The business,
  package and deployment figures are also drawn as interactive pages in `docs/diagrams/`, each linked
  from its section, with its `.architecture.json` source beside it.

## Scenarios

### S1. A live channel goes on air and is played (primary)

1. An encoder reaches the node in one of four ways, chosen per input by a declared
   `transport` and never sniffed (`internal/config/schema/input.cue`): a transport stream
   over UDP or RTP on a per-input socket (`internal/ingest/udp.go`), the same over SRT
   (`internal/ingest/srt.go`), an Enhanced RTMP publish (`internal/ingest/ertmp.go`), or a DASH-IF
   CMAF-Ingest POST (`internal/ingest/cmafingest.go`). The sixth transport reverses the
   direction: an `hls-pull` input is one the node dials. It reads an origin's master playlist,
   follows each declared track's media playlist and fetches its CMAF segments, from the master's
   own host or an `allowHosts` entry and nowhere else, and it has no door
   (`internal/ingest/hlspull.go`, ING-15, ADR-0015). A channel with one is held out as
   `awaiting_first_read` until the first playlist read has said which declared tracks it packages
   and, unless the document writes one, its segment duration (`cmd/open-origin/firstread.go`,
   `internal/hub/admission.go`).
2. Where a transport stream is in the path, the node parses it into access units, detects the
   codecs, and reads the parameter sets (`internal/demux/doc.go`). Enhanced RTMP, CMAF-Ingest and
   `hls-pull` skip this: their wire format already frames access units, so they produce
   `api.MediaUnit` directly (`internal/ingest/seam.go`); a pulled segment goes through
   CMAF-Ingest's own decode path, so it meets that door's box bounds and refusals
   (`internal/ingest/hlspull.go`).
3. The branches merge into one access-unit stream (`internal/ingest/composite.go`). The first
   complete track set opens a Configuration and pins a timing anchor onto the wall-clock grid
   (`internal/channel/sink.go`, `internal/timing/anchor.go`). A channel on the
   `hls-program-date-time` anchor, open only to a pulled input, places instead each segment by its
   own `EXT-X-PROGRAM-DATE-TIME`: a video segment at position PDT / d, refused as off the grid when
   its PDT is not within the printed resolution of a whole d, with no state carried from the
   segment before. A step of the PDT against the media's own decode times is told to the timeline
   and moves nothing (`internal/ingest/hlspull.go`, `internal/channel/sink.go`
   `recordPDT`; ADR-0015, `CONTEXT.md` **PDT anchor**). Such a channel judges when a position is
   due on the origin's live edge, `inputclock.Frontier`, and not on the wall clock
   (`internal/ingest/inputclock/frontier.go`, `CONTEXT.md` **Origin-edge clock**).
4. Access units are packaged into chunked CMAF segments, one moof plus mdat per chunk
   (`internal/packager/doc.go`).
5. Each completed chunk is written to the segment store under `channel/{configID}/{track}/$Number$`
   and boundary events are appended to the timeline (`internal/store/doc.go`,
   `internal/timeline/doc.go`).
6. A player fetches the HLS multivariant playlist or the DASH MPD on the public listener; the
   manifest is rendered from the timeline at the request's instant (`internal/output/origin.go`,
   `internal/output/doc.go`). A document that has nothing to list yet is not answered empty: the
   request is held and re-rendered until it lists a segment, and answered 404 if its bound — a
   segment and a half plus one chunk — passes first (`internal/output/origin.go`
   `holdManifest`). The HLS media and I-frame playlists list `hlsWindow` of the window,
   15 segments clamped to the window when it is unset; every other document lists the whole window,
   and a segment older than the list is still served by its URL
   (`internal/config/schema/channel.cue`, `internal/output/origin.go` `listedFor`). On a PDT-anchor
   channel a renderer lists what the timeline says is closed, the packaged-through watermark or the
   newer resolved-through checkpoint, and not what the wall clock predicts, because that channel's
   positions are ruled on its origin's live edge (`internal/timeline/doc.go`,
   `pkg/api/manifest.go`). Every
   delivery answer, a refusal included, carries `Access-Control-Allow-Origin: *`, so a player on
   another page origin reads it (`internal/output/origin.go` `anyOrigin`), and names the node's
   build in `Open-Origin` (`namesBuild`).
7. The player fetches init and media segments; a segment still being written streams as it grows
   (`internal/store/doc.go`, OUT-7).
8. On a channel declaring `thumbnails: true`, a thumbnail stage takes a tile from the first IDR of
   every k-th position of the smallest video rendition, composes three into a JPEG sheet, and
   writes it to the store without passing through the packager; the DASH image AdaptationSet and
   the HLS image playlist list the sheets, and the origin serves one as stored under `.jpg`, never
   regenerated (`internal/channel/thumbnail.go`, `internal/dash/thumbnail.go`,
   `internal/hls/image.go`, `internal/output/origin.go` `serveSheet`; ADR-0010).

### S2. An input stops, and the channel does one of two things (degraded: ingest)

1. Steps 1 to 5 of S1 are running.
2. Units stop arriving on a track. One rule decides that they have: the gap between the leading
   edge and the subject's last real unit, with a transport-close latch that satisfies the timeout
   outright (`internal/loss/detector.go`, `internal/loss/doc.go`). The same rule is reached per
   track by the channel and per input by the arbiter, which is why it lives in a leaf both import.
   On a channel fed by several inputs the latch covers only the tracks the closed input declared,
   so one input's loss is not a whole-channel fill (`internal/loss/detector.go` `Observe`,
   `internal/channel/sink.go` `lostTracks`). A pulled input reports its own loss: a track
   its origin served nothing for 3·T, T the playlists' target duration, is idle, and when every
   track is the input is reported lost as `playlist.unreachable` and found again as
   `playlist.recovered` (`internal/ingest/hlspull.go`, ADR-0015).
3. **If the channel declared a standby input** (`role: "standby"`,
   `internal/config/schema/input.cue`), the arbiter switches the group's legs
   (`internal/ingest/redundancy.go`). The standby was already connected, demuxed and metered with
   its units discarded, so a failover is a decision and not a connection setup. It switches back
   per `switchBack` — `manual` or `preferred` (`internal/config/schema/channel.cue`,
   `internal/ingest/redundancy.go`).
4. **Otherwise** the channel switches that track to generated slate on the same grid under the same
   init segment; the channel state becomes `FILLER` or `DEGRADED` (`internal/channel/fill.go`,
   `internal/channel/loss.go`, `internal/slate/doc.go`). A track presence tracker has already
   reported it missing on an earlier, deliberately shorter threshold
   (`internal/channel/presence.go`).
5. Filler segments are served like any other but are written to the ring and to nothing below it;
   a past filler position is regenerated on read (`internal/store/filler.go`,
   `internal/output/filler.go`, ARC-2).
6. Input returns. Recovery is never declared on one unit: real media must be sustained for the
   hysteresis window, measured on the same edge, and a run that breaks starts over
   (`internal/loss/doc.go`). The channel returns to `LIVE`, still on the continuous grid, and
   re-anchors only when the anchor no longer places the returning media: an outage the encoder's
   timestamps run through keeps the anchor (`internal/timing/anchor.go`,
   `internal/config/schema/channel.cue`; `CONTEXT.md` **Timing anchor**). A transport-stream
   session that rebinds after a loss flags each track's first unit, which the timing stage judges
   on the anchor, so a source that comes back late with its timestamps intact re-anchors rather
   than being placed behind its arrival (`internal/ingest/seam.go`, `internal/timing/stage.go`).

Expected behaviour: players see slate, not a stall; `open_origin_channel_state` flips and the A1/A2
alerts fire after their `for:` windows (`deploy/alerts.yaml`; `docs/runbook.md` §A1, §A2).
If `filler.maxDuration` is set and elapses, the channel is declared dead (A3,
`deploy/alerts.yaml`).

### S3. The node is asked to stop, then comes back (operational)

1. The process receives SIGTERM (`cmd/open-origin/serve.go` `supervise`). Signals are caught at
   the top of `serve` and acted on once the loop runs. The operator console's Restart,
   `POST /api/node/restart` on the control listener, does not drain: it starts `serve --takeover`
   with the node's own arguments, which takes the node over (ADR-0017), and the old process exits 0
   once the taker answers; a node that cannot be taken over answers 409 and runs on
   (`internal/monitor/restart.go`, `cmd/open-origin/takeover.go` `Restart`; MON-3, OUT-8).
   S7 is that takeover.
2. Readiness fails immediately so a load balancer stops routing.
3. The drain runs in **four** phases in a fixed order, and the order is a guarantee rather than an
   accident (`internal/output/listeners.go`): as readiness fails, the contribution doors
   refuse every new session as `draining` and keep the live ones; delivery drains; the channels
   finish the position they are writing, on the feeds the doors kept; the doors close; and the
   control listener drains last, so that all of the above can be watched on `/readyz`,
   `/metrics` and `/api/streams` (`cmd/open-origin/serve.go`; NFR-13, SM3). The
   whole thing is bounded by one `drainTimeout`, 30s by default
   (`internal/config/schema/defaults.cue`), which three of the four phases spend: delivery,
   the channels and control; closing the doors takes no context and spends none
   (`cmd/open-origin/serve.go`). That deadline starts at the signal and also cuts a
   reconcile still in flight, and the channels stop under the control plane's transaction lock, so
   no transaction or reload applies during the drain; a SIGHUP then is refused with a line
   (`cmd/open-origin/serve.go`; `internal/monitor/transaction.go` `draining`,
   `Quiesce`).
4. A door is closed rather than drained, and only after the channel phase, because a door closed
   earlier would cut the feed each channel's last position is made from. A contribution session has
   no end of its own — a CMAF-Ingest POST is one request for the life of the channel — so a door
   that waited for its sessions would spend the node's whole deadline; a channel's stop ends its
   sessions instead, the close spends none of the deadline, and a door therefore never returns
   `ErrDrainDeadline` (`internal/output/listeners.go`).
5. The process exits 0 once the drain has ended, past its deadline too, and 1 when a phase failed
   for another reason (`cmd/open-origin/serve.go` `exitFor`). On restart it recomputes the grid
   position from the wall clock and continues the numbering (`docs/user-guide.md` §8).
6. With `node.segdir` configured, the disk tier is reclaimed at startup and the DVR window resumes;
   without it, the window refills from the live edge (`cmd/open-origin/serve.go` `reclaimSegDir`,
   `internal/store/reclaim.go`). An `hls-pull` channel still awaiting its first read keeps its
   committed media, resumption record and programme journal through that sweep
   (`cmd/open-origin/serve.go`, `internal/store/reclaim.go`
   `ReclaimPreviousRunsKeeping`). The journal, `.programmes.jsonl` in the channel's
   directory, holds the Programme rows the channel appended, and a reopened channel replays the
   ones its timeline lacks (`internal/store/programmes.go` `RecordProgramme`,
   `Programmes`; DEMUX-12). The timeline log is kept on the same volume, in
   `<segdir>/.state/timeline.db`, and a restarted node reads it back before anything appends, so it
   projects the log the previous run left (`internal/timeline/database.go` `Open`,
   `internal/store/reclaim.go` `TimelineDatabase`; HA-1). It keeps the anchor of the
   Interval it stopped on when the feed's timestamps continue within the drift tolerance
   (`internal/timing/framerate.go` `adopt`; OUT-8). A resumed `hls-pull` channel first fetches
   the span the volume lacks, as far as its origin still lists it, and then goes live
   (`internal/ingest/inputclock/frontier.go` `Resume`).

Failure branch: if in-flight responses outlive `drainTimeout`, the drain returns `ErrDrainDeadline`
and is logged as such, naming the phase that spent the deadline (`internal/output/listeners.go`,
`cmd/open-origin/serve.go`).

### S4. An operator changes the configuration (control)

1. Operator reads `GET /api/config` and takes its `ETag` (`internal/monitor/handler.go`).
2. Operator sends `PUT /api/config` with `If-Match` (`internal/monitor/handler.go`). A single
   channel or template can be replaced instead (`internal/monitor/handler.go`).
3. The document is validated whole; on failure nothing is written and the errors are returned
   (`internal/monitor/transaction.go`, `internal/config/load.go`). `open-origin validate -config` runs
   the same loader on a file and exits, 0 when it would load and 1 with the refusal; it resolves no
   secret, reads no schedule and binds nothing (`cmd/open-origin/validate.go`).
4. On success the writable source file is replaced atomically and the running channels are
   reconciled: restart, update, or leave alone, per channel (`internal/config/document.go`,
   `internal/hub/reconcile.go`). Every channel the generation removes or rebuilds is drained at
   once, before any channel is built, inside the one drain deadline
   (`internal/hub/reconcile.go` `stopChannels`). A channel whose edit touches only
   `window`, `hlsWindow`, `presentationDelay`, `periodPolicy` or `schedule` is updated in place
   rather than restarted, a `periodPolicy` edit taking effect from the next Interval and a `schedule`
   edit at the channel's next poll (`internal/config/channel.go` `LiveFields`). On a channel with
   an `hls-pull` input a `window` edit is the exception: the first read depends on it, so the
   channel is stopped and stays off air until its read applies and a reapply starts it
   (`internal/config/channel.go`). The reconcile does not inherit
   the request's cancellation, so a client that goes away does not cut the drains short
   (`internal/monitor/transaction.go`).
5. The same converge runs when the operator edits the file and sends SIGHUP
   (`cmd/open-origin/serve.go` `reapply`). The reload runs under the control plane's transaction
   lock, so a reload and a transaction never swap generations beside each other
   (`internal/monitor/transaction.go` `Reload`).
6. A listener is configured when it binds, and the logger and the spill tier when the node starts,
   so an edit to a field read only then — most of `listeners`, `logging` and `node` — is not
   applied. The rest of the generation is; a transaction's answer names the skipped fields under
   `takes_effect_on_restart`, and a reload and a transaction alike log them in one WARN line
   (`internal/config/restart.go` `RestartRequired`; `internal/monitor/transaction.go`).
   `logging.level` and the preview decoder's cadence and budget are re-read for every generation
   (`cmd/open-origin/serve.go` `resolveGeneration`).
7. A changed `segmentDuration` restarts the channel, and its new pipeline opens a new Configuration
   on a new grid. The retired Configuration is bounded and swept on its own grid
   (`internal/timing/projection.go` `BoundOn`, `internal/store/partition.go`).
   An MPD keeps it as a Period for one window; an HLS playlist drops it at the handover, so the
   `EXT-X-MEDIA-SEQUENCE` jumps, backwards at an increase and forwards at a decrease, and HLS
   clients may stall until they reload (`internal/hls/configuration.go` `listable`;
   `docs/user-guide.md` §5).

Failure branch: a missing `If-Match` is a 428 and a stale one a 412 carrying the current tag
(`internal/monitor/transaction.go` `checkIfMatch`); a channel that no longer fits admission is
refused with `at_capacity` or `over_budget` and the rest of the node is untouched
(`internal/hub/admission.go`); a channel with an `hls-pull` input is held out as
`awaiting_first_read` until its first read is applied, which is the ordinary start of every such
channel and is logged at INFO, not WARN (`internal/hub/admission.go`, `internal/hub/hub.go`).
Those are reason strings on a `Rejection`, matched with `errors.As`
(`internal/hub/admission.go`, `internal/hub/hub.go`).
While a takeover is under way (S7), a transaction is refused with 503 and a SIGHUP with a WARN
line, both saying `a takeover of this node is under way`: the taker runs the document it loaded at
its start (`internal/monitor/transaction.go`, `cmd/open-origin/serve.go` `reload`).
Whichever way the document arrives, the loader also refuses an input behind a door the document does
not declare, two eRTMP inputs on one routing pair, and a `segmentDuration` no audio track can hold,
naming the nearest one that loads (`internal/config/load.go`).

The operator console, `GET /` on the control listener, is a person's client for steps 1 and 2 and
adds no configuration change of its own. It is plain ES modules embedded in the binary, rendered in
the browser from the control listener's JSON routes, and it saves through the same `PUT` and
`DELETE` routes with `If-Match` (`internal/monitor/ui/ui.go`, `internal/monitor/handler.go`,
`internal/monitor/doc.go`; MON-3). Its one other mutation is Restart, the Control API's
`POST /api/node/restart`: a request without `Content-Type: application/json` is a 415, a node
started with no way to restart answers 501, a node that cannot be taken over 409 with its reason, a
successor that could not be started 500, and otherwise the answer is 202 and `serve --takeover`
takes the node over, as in S3 step 1 (`internal/monitor/restart.go`). Its trends are the one
place the node looks outward on a viewer's behalf: a series route asks the Prometheus server
`prometheus.url` names for a fixed query, and answers 200 with the reason when it cannot be had
(`internal/monitor/series.go`, MON-16).

### S5. A channel's pipeline keeps failing (failure: pipeline)

1. A stage returns an error; the supervisor tears the chain down (`internal/hub/supervise.go`).
2. It waits `min(base * factor^(n-1), cap)` and rebuilds the chain
   (`internal/hub/restart.go`).
3. If more than `maxIn` restarts land inside `window`, the channel enters lifecycle `failed` and
   stops retrying until an operator reapplies (`internal/hub/restart.go`; alerts
   A13/A14, `deploy/alerts.yaml`).
4. A permanent defect (a GOP that does not divide the segment duration, judged again whenever the
   stage locks a different cadence, so an encoder restarted mid-run is refused as at startup:
   `internal/channel/sink.go` `checkGOP`) fails at once with the stage's own sentence,
   is counted once per track as `open_origin_units_unanchorable_total{reason="gop-off-grid"}`, which
   A26 leaves out, and is paged by A14 on the failed lifecycle (`internal/monitor/collectors.go`,
   `deploy/alerts.yaml`; TIME-9);
   a stale write term fails at once as a demotion. The sentinel is
   `hub.ErrPermanentDefect` (`internal/hub/supervise.go`); `internal/channel/defect.go`
   wraps it in an unexported type whose `Unwrap` returns it.

Expected behaviour: under the strict or freshness readiness policies a node with a failed channel
reports 503 on `/readyz`; the operator reads the reason in `/api/streams`
(`internal/config/schema/readiness.cue`, `internal/monitor/streams.go`).

### S6. A viewer plays a programme from its start (retrieval)

1. The channel's `schedule` names its Programmes: an XMLTV file the node re-reads when its
   modification time changes, polled every 30s, or, with none declared, a generated hourly
   schedule (`internal/config/schema/channel.cue`, `internal/schedule/schedule.go`,
   DEMUX-12). It is the only source: the multiplex's EIT is never one.
2. The channel's writer records the Programme on air in the channel's timeline when it opens and
   after each segment it completes, once per `ProgrammeID`, through its fenced appender
   (`internal/output/writer.go` `RecordProgramme`; `internal/output/doc.go`). With
   `node.segdir` it also keeps each row in the channel's programme journal on the volume, and a
   channel reopened after a restart appends the journalled rows its timeline lacks, so a
   recording's Programme outlives a node restart (`internal/output/writer.go`,
   `internal/channel/generation.go` `journalledProgrammes`, `journalProgramme`;
   DEMUX-12, ADR-0007's 2026-11-18 addendum).
3. A viewer page first lists the node's channels from `GET /channels` on the public listener: each
   one's id, content state and schedule's now and next, and nothing else, since the delivery port
   holds no control read (`internal/output/channels.go` `serveChannels`, OUT-13). A viewer
   reads `GET /channels/{channel}/programmes` on the public listener: the Programmes whose
   span ends after the window's floor, then the schedule's next, each `recorded`, `airing` or
   `next` and playable or not (`internal/output/programmes.go` `serveProgrammes`, OUT-12).
   Each carries the schedule's sub-title, description, category and icon where it gives them,
   kept on the timeline row so a recording keeps what it aired as
   (`internal/output/programmes.go`, `internal/schedule/xmltv.go`,
   `pkg/api/timeline.go`).
4. It then fetches `/channels/{channel}/programmes/{from}/…`, the channel's route tree again with
   its documents rendered over that Programme's `[From, To)` and rebased to zero, from the same
   timeline and the same stored bytes (`internal/output/origin.go`,
   `internal/output/programmes.go` `programmeWindow`).
5. Segments are the stored ones, except a Programme's last position, which is cut at the
   Programme's end: the one place the delivery edge serves a body derived from stored bytes and
   not those bytes (`internal/output/programmes.go` `programmeEnd`,
   `internal/output/origin.go` `stream`; ADR-0016).
6. The operator console reads the same list and joins it, on `From`, with what the timeline holds
   over each span: filler seconds, missing and concealed segments, re-anchors
   (`internal/monitor/catchup.go` `catchUpRoute`, `GET /api/channels/{id}/catchup`).

Expected behaviour: a Programme is playable from its start only while its `From` is no earlier than
the window's floor, so the window's depth is the depth of catch-up. An unset `window` is `4h` on a
node running with `node.segdir` and `60s` without (`internal/config/schema/channel.cue`).

### S7. A running node is replaced without a stop (operational: takeover)

1. An operator starts `open-origin serve --takeover` on the running node's config and segdir, or
   presses the console's Restart, which starts it (S3 step 1). A takeover needs `node.segdir` and
   `segdirQuota`, since the hand-off socket is under the segdir; a plain start on a segdir a running
   node holds is refused, and only `--takeover` shares it (`cmd/open-origin/takeover.go`
   `holdSegDir`, `internal/store/fence.go` `HoldSegDir`; ADR-0017, OUT-8).
2. The taker connects to the running node's hand-off socket, `<segdir>/.state/handoff.sock`, and
   takes its listening sockets as descriptors: the datagram socket of every `udp` and `rtp` input
   and the control, public and contribution TCP listeners, so no socket is bound twice. The SRT
   door's socket is not passed: the taker binds it once the running node's has closed. Each
   channel's anchor comes with them, and the taker keeps the one the shared timeline database holds
   (`internal/ingest/handoff/handoff.go` `Takeover`, `cmd/open-origin/takeover.go` `takeOver`;
   ADR-0017, "What the new process takes").
3. The running node keeps reading, packaging and serving, and forwards every datagram it reads.
   The taker packages what was forwarded in step and holds every write to the volume and the log
   (`internal/ingest/handoff/takeover.go`, `internal/store/takeover.go` `Hold`,
   `internal/timeline/takeover.go` `Hold`, `internal/held/held.go`). An `hls-pull` channel is
   forwarded nothing: the taker pulls the origin itself (ADR-0017's 2026-11-27 addendum).
4. The same-cut gate compares each position both processes cut. Once both have cut one alike on
   every track it judges, the running node commits every pack it has open and seals, and the
   taker takes each channel's writer term in the timeline database and answers
   (`internal/ingest/handoff/takeover.go` `Seal`, `internal/store/fence.go` `TakeTerm`).
5. The running node stops reading, tells the taker the newest position it packaged per track,
   closes its doors, stops its channels, drains delivery and control and exits 0
   (`cmd/open-origin/takeover.go` `takenOver`). The taker writes what it held once the running
   node has acknowledged the answer, reads the passed sockets, and accepts on the passed TCP
   sockets once the running node has drained; a connection made in between waits in the accept
   queue (`cmd/open-origin/takeover.go` `takeOverWrites`; ADR-0017 rules (d) to (f)).

Failure branch: a position cut differently, no position cut alike within five positions of the
largest segment duration among the channels it judges, or a taker speaking another hand-off
protocol version refuses the takeover before the seal: one ERROR line, the running node runs on,
and the taker exits having written nothing (`cmd/open-origin/takeover.go` `sameCutPositions`). A
taker that goes away or stays silent for the drain timeout after the seal and before it answers
leaves the running node to take its writer terms back, write what it held and run on (ADR-0017
rule (f)). A taker that dies after it answered leaves no node: a supervisor must start one, and that
start costs what a restart costs (ADR-0017, Consequences).

Expected behaviour: on `udp` and `rtp` input no position is a gap and no Period or
`EXT-X-DISCONTINUITY` opens; an `hls-pull` channel leaves none either once the gate passes. A
sender on a connection (SRT, Enhanced RTMP, CMAF-Ingest) is not carried over: it reconnects to the
taker through its own retry (`docs/user-guide.md` §8, "Replacing a running node").

## Business view

Condition a contribution feed once onto a wall-clock grid and serve DASH and HLS from the same
bytes. Terms are the ubiquitous language in `CONTEXT.md`.

> Rendered view: [**the business areas and the allowed calls between them**](diagrams/business-areas.html)
> — an interactive render of the Mermaid below, with the loss verdict, the door/input
> distinction and the two state axes written out beside it. Source:
> [`diagrams/business-areas.architecture.json`](diagrams/business-areas.architecture.json).

```mermaid
flowchart LR
  subgraph Ingest["Ingest (the wire)"]
    I1[Receive contribution feeds on the doors and per-input sockets, or pull one from an HLS origin]
    I2[Switch between a hot/standby pair]
    I3[Hand the node's sockets, anchors and input to a process taking it over]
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
    L1[Append-only log of Configurations, Intervals, filler spans, Programmes, kept on the volume]
  end
  subgraph Schedule["Schedule (what was planned)"]
    H1[Which Programme is on now and next: an XMLTV file or the hourly default]
  end
  subgraph Rendering["Rendering (views over the timeline)"]
    R1[DASH manifests, with the image AdaptationSet]
    R2[HLS playlists, I-frame and image playlists]
  end
  subgraph Delivery["Delivery edge"]
    E1[Serve manifests and segments to players and CDNs]
    E2[Bind and terminate the contribution doors]
    E3[Serve a channel's programmes, the last position cut at the programme's end]
  end
  subgraph Supervision["Supervision (the channel set)"]
    S1[Admit, run, restart, drain channels]
  end
  subgraph Control["Configuration plane"]
    C1[Validate, apply, reconcile operator documents]
  end
  subgraph Monitor["Node self-report"]
    M1[Health, readiness, metrics, preview, control surface, the operator console]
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
  H1 --> L1
  H1 --> M1
  L1 --> E3
  S1 --> G1
  C1 --> S1
  M1 --> S1
  M1 --> C1
```

| Area | Owns | Key entities | May call |
|---|---|---|---|
| Ingest | receiving each declared input over any of five pushed transports (udp, rtp, srt, ertmp, cmaf-ingest) and pulling a sixth, `hls-pull`, from an HLS origin (ING-15, `internal/ingest/hlspull.go`); the jitter and reorder window, the per-door limiter, input redundancy and the hot/standby switch; the origin-edge clock a PDT-anchor channel judges its positions on (`Frontier`, `internal/ingest/inputclock/frontier.go`); the one-way latency from a sender's own clock stamp, an RTCP sender report on RTP or a `prft` on CMAF-Ingest (`internal/ingest/oneway.go`, MON-17); the arrival clock, the wall clock less the age of the oldest datagram still waiting in an input's socket queue (`Arrivals`, `internal/ingest/inputclock/arrivals.go`, TIME-11); the takeover's hand-off, which passes the node's listening sockets and anchors to the taker, forwards what it reads and compares both processes' cuts, the same-cut gate (`internal/ingest/handoff/`; ADR-0017) | contribution feed, input, door, redundant group, pull ingest, hand-off | Demux, Loss, Timing (`internal/ingest/doc.go`) |
| Loss | one question about one subject: is it down, and may its state change yet — the gap measurement, the transport latch, the sustained-recovery run | subject, leading edge, hysteresis window | none (`internal/loss/doc.go`) |
| Demux | stream reconstruction, codec detection, parameter-set state, service info | access unit, program, parameter-set epoch | none (`internal/demux/doc.go`) |
| Timing | grid arithmetic, frame rates, A/V alignment, anchor and re-anchor rule — a timestamp wrap continued per track rather than ending the Interval, a small step re-anchored when the encoder signals it (`internal/timing/stage.go` `unwrap`) — the clock-skew report (reported, never corrected), the judgement of a keyframe's offset as jitter, a jump or a step (`internal/timing/classify.go`, TIME-8, DEMUX-10), the input-shape report — each video frame's residual against the frame lattice, reported and never acted on (`internal/timing/residual.go`), ticketed past 2 ms as A29 (`deploy/alerts.yaml`) — the reference video, the track marked `reference: true` or else the first video track declared, read from the declaration (`internal/config/channel.go`), an invariant check of the stage's state after every unit, off unless `node.timingInvariants` turns it on (`internal/timing/invariants.go`), the shared manifest projection and the thumbnail cadence | wall-clock grid, timing anchor, timing lock | none (`internal/timing/doc.go`) |
| Generation | one Configuration's lifetime, content condition, track presence, filler policy, format adoption, defects, and the thumbnail stage: which positions are tiles, the sheet, its write | Configuration, Interval, filler span, Thumbnail track | Timing, Packaging, Loss, Slate, Ingest, Archive for sheets and the programme journal (`internal/channel/doc.go`) |
| Slate | the media that stands in for an absent input, as a pure function | slate, silence | Timing, for the grid arithmetic (`internal/slate/doc.go`) |
| Packaging | init and chunked media segments, per-sample tables, codec descriptors, colour and HDR boxes, one producer-reference time per segment derived from the grid alone, the output's two identities checked as each position completes (`internal/packager/identity.go`) | Conditioned CMAF, segment, chunk | Timing (`internal/packager/doc.go`) |
| Archive | grid-derived keys, idempotent writes, tier chain, coarse eviction, fenced sessions — each channel's writer term read back before every spill write and commit, from the Timeline's database the composition root hands it, and the pack and segdir locks that keep two processes on one volume apart (`internal/store/fence.go`) — a takeover's held writes (`internal/store/takeover.go`), the refusal to durably keep generated content, a committed pack that ends in an `mfra` any MP4 reader can seek by and that can be read by path with no node running (`internal/store/mfra.go`, `packread.go`), and each channel's programme journal on the volume, which a restart replays (`internal/store/programmes.go`, DEMUX-12) | Archive, partition, writer term | none (`internal/store/doc.go`) |
| Timeline | append-only event log, packaged-through watermark and, on a PDT-anchor channel, the resolved-through checkpoint beside it, watch for followers, an Interval row's stamp floored at its Configuration's, the Programme rows the writer records (`programme.entry`); with a volume, the log kept in a database file a restart reads back, and each channel's writer term beside it (`internal/timeline/database.go`, HA-1); a takeover's held rows (`internal/timeline/takeover.go`) | event, packaged-through watermark, writer term | none (`internal/timeline/doc.go`) |
| Rendering | DASH MPD and HLS playlist views over a timeline at a stated instant, the I-frame and image playlists and the image AdaptationSet for trick play; a DASH Period per Configuration, or per Interval under the policy the Interval recorded, the DASH `@suggestedPresentationDelay` from the channel's `presentationDelay` or else 2·d plus, on a PDT-anchor channel, the playlists' target duration, and on that channel what the timeline says is closed rather than what a clock predicts (`pkg/api/manifest.go`) | period (a rendering only), playlist | Timing, and the sheet geometry from the preview decoder's package (`internal/dash/doc.go`, `internal/hls/doc.go`) |
| Delivery edge | the public and control listeners **and the contribution doors**, drain, protocol shape of a segment, filler regeneration on read, a channel's programmes list and a Programme's documents over its own `[From, To)` with its last position cut at the end (OUT-12, ADR-0016), the channel list a viewer page reads (OUT-13), and every answer readable from any page origin (`internal/output/origin.go`) | public listener, control listener, contribution door, programme | Rendering, Archive, Timeline (`internal/output/doc.go`) |
| Schedule | which Programme is on now and next, from an XMLTV file re-read when its modification time changes or the generated hourly default; the poll loop and its follower; the `ProgrammeID` derivation | Programme, schedule, ProgrammeID | Configuration plane, Timing (`internal/schedule/doc.go`) |
| Supervision | admission and its cost model, the hold-out of a pull channel awaiting its first read, restart policy, reconcile to a new generation | ChannelConfig, lifecycle, generation | Generation (`internal/hub/doc.go`) |
| Configuration plane | schema, precedence chain, validation, effective rendering, secret-reference resolution, the one writable document, the declared-versus-evaluated read of a member (`internal/config/expressions.go`) | document, generation, ChannelConfig, secret reference | none (`internal/config/doc.go`, `internal/config/secret.go`) |
| Node self-report | health, readiness, metrics, preview picture, read and mutating control surface, the operator console (plain ES modules embedded in the binary, a client of the control routes), the events, schedule, catch-up and trend routes, and the delivery origin mounted on the control listener for the console's player, and the console's Restart, which starts the process that takes the node over, with its outcome and the serving process's pid on `/api/streams`, and a transaction refused while a takeover is under way (`internal/monitor/restart.go`; MON-3, MON-16) | readiness policy, SLI | Supervision, Configuration plane, Schedule; outward, only the Prometheus server `prometheus.url` names (`internal/monitor/doc.go`) |

Two axes are kept apart by name: a channel's **lifecycle** (admitted, rejected, running, restarting,
stopping, stopped, failed) belongs to Supervision, its **health** (LIVE, DEGRADED, FILLER) belongs
to Generation (`internal/hub/doc.go`).

A third distinction is easy to miss. A **door** is where a connection arrives and is a
node-level socket; an **input** is what a channel declares, and a connection is routed to one by a
key it presents — an SRT `streamid`, an eRTMP `app` plus stream key, a CMAF-Ingest path prefix
(`internal/config/schema/listeners.cue`). A UDP or RTP input is the exception: it binds its
own socket and has no door (`internal/ingest/udp.go`), and SRT in caller mode binds nothing at
all (`internal/config/schema/input.cue`). An `hls-pull` input binds nothing either: the node
dials the origin (`internal/config/schema/input.cue`).

## Technical view

### Code organisation

Go module `github.com/Eyevinn/open-origin` (`go.mod`), one command, one frozen contract package,
internal packages one per business area.

> Rendered view: [**package dependencies, with `pkg/api` at the bottom**](diagrams/package-dependencies.html)
> — fourteen of the twenty-three packages, laid out so every arrow points down, with the two edges
> that look backwards argued beside it. Source:
> [`diagrams/package-dependencies.architecture.json`](diagrams/package-dependencies.architecture.json).

```mermaid
flowchart TB
  cmd["cmd/open-origin (composition root)"]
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
  schedule["internal/schedule"]
  config["internal/config"]
  timing["internal/timing"]
  paramsets["internal/paramsets"]
  iframe["internal/iframe"]
  pathelem["internal/pathelem"]
  held["internal/held"]
  api["pkg/api (frozen, stdlib only)"]
  cmd --> channel & hub & ingest & output & monitor & store & timeline & config & preview & schedule & timing
  cmd -.blank import.-> dash & hls
  channel --> config & demux & hub & ingest & loss & monitor & output & packager & preview & schedule & slate
  config --> demux & ingest & pathelem
  store --> pathelem
  store & timeline --> held
  ingest --> demux & loss
  monitor --> hub & config & preview & ingest & packager & schedule
  output --> monitor & packager & config & store
  hub --> config & ingest
  channel & dash & hls & config & monitor & output --> iframe
  dash & hls --> preview
  channel & hub & ingest & dash & hls & packager & output & monitor & preview & schedule & slate & config --> timing
  schedule --> config
  channel & ingest & demux & dash & hls & packager & output & preview & slate --> paramsets
  dash & hls & packager & output & preview & schedule & slate & paramsets --> api
  loss & timing & store & timeline & iframe & demux --> api
  cmd & channel & config & hub & ingest & monitor --> api
```

| Build unit | Implements (business area) | Depends on (internal) | Path |
|---|---|---|---|
| `cmd/open-origin` | composition root: constructs the clock, stores, listeners, doors, hub; signal loop; the takeover's sequence on both ends and the hand-off socket it serves; `validate` | channel, config, hub, ingest, monitor, output, preview, schedule, store, timeline, timing, api; dash and hls by blank import | `cmd/open-origin/main.go`, `serve.go`, `takeover.go`, `firstread.go`, `validate.go`, `memory.go` |
| `pkg/api` | the contract set: 54 frozen types, the only surface an external adapter compiles against | none | `pkg/api/doc.go`, `pkg/api/freeze_test.go` |
| `internal/channel` | Generation | ads, config, demux, hub, iframe, ingest, loss, monitor, output, packager, paramsets, preview, schedule, slate, timing, api | `internal/channel/` |
| `internal/hub` | Supervision | config, ingest, timing, api | `internal/hub/` |
| `internal/ingest` | Ingest — five pushed transports and the pulled one, the producer seam, the merge, redundancy, the door limiter, the origin-edge and arrival clocks, the takeover hand-off | demux, loss, paramsets, timing, api, and its own `handoff`, `inputclock`, `sockbuf` subpackages | `internal/ingest/udp.go`, `rtp.go`, `srt.go`, `ertmp.go`, `cmafingest.go`, `hlspull.go`, `cmafread.go`, `seam.go`, `composite.go`, `redundancy.go`, `address.go`, `credential.go`, `limits.go`, `refusals.go`, `registry.go`, `handoff/`, `inputclock/`, `sockbuf/` |
| `internal/loss` | Loss verdict | api | `internal/loss/detector.go` |
| `internal/demux` | Demux | paramsets, api, and its own `es`, `pes`, `psi` subpackages | `internal/demux/session.go`, `serviceinfo.go`, `es/`, `pes/`, `psi/` |
| `internal/ads` | SCTE-35: what a section says, and the breaks a channel's cues make | api | `internal/ads/section.go`, `breaks.go` |
| `internal/paramsets` | codec facts derived from parameter sets | api | `internal/paramsets/paramsets.go` |
| `internal/held` | the one state machine a takeover's hold runs (off, held, dropped) and the items it keeps, shared by the store's and the timeline's holds | none | `internal/held/held.go` |
| `internal/pathelem` | the one fold from a channel id or track name to a path element, asked by the store and by the loader's refusal of two ids that fold together | none | `internal/pathelem/pathelem.go` |
| `internal/timing` | Timing, plus the shared manifest projection | api | `internal/timing/anchor.go`, `grid.go`, `stage.go`, `reanchor.go`, `projection.go`, `classify.go`, `residual.go`, `invariants.go` |
| `internal/packager` | Packaging | paramsets, timing, api | `internal/packager/` |
| `internal/slate` | Slate (AVC, HEVC video; AAC, AC-3, E-AC-3 silence) | paramsets, timing, api | `internal/slate/` |
| `internal/store` | Archive (RAM ring, disk spill, partition janitor, reclaim, the filler refusal, the writer-term fence and the segdir lock, a takeover's hold) | held, pathelem, api | `internal/store/memory.go`, `spill.go`, `mfra.go`, `packread.go`, `partition.go`, `reclaim.go`, `filler.go`, `resumption.go`, `programmes.go`, `fence.go`, `takeover.go` |
| `internal/timeline` | Timeline (in-process sink, backed by an SQLite file under `segdir`, a takeover's hold) | held, api | `internal/timeline/inproc.go`, `database.go`, `takeover.go` |
| `internal/schedule` | a channel's planned schedule: XMLTV or the hourly default, now/next; the XMLTV poll loop and its follower | config, timing, api | `internal/schedule/schedule.go`, `xmltv.go` |
| `internal/dash`, `internal/hls`, `internal/iframe` | Rendering | ads (`internal/dash`, `internal/hls`), iframe, paramsets, preview (the tile and sheet size, `internal/dash/thumbnail.go`, `internal/hls/image.go`), timing, api | `internal/dash/`, `internal/hls/`, `internal/iframe/iframe.go` |
| `internal/output` | Delivery edge: the public and control pair, the contribution doors, TLS, drain, origin routes | config, iframe, monitor, packager, paramsets, store, timing, api | `internal/output/listeners.go`, `origin.go`, `programmes.go`, `channels.go`, `filler.go`, `acme.go`, `writer.go` |
| `internal/monitor` | Node self-report and control surface | config, hub, iframe, ingest, packager, preview, schedule, timing, api, its own `ui` | `internal/monitor/handler.go`, `auth.go`, `transaction.go`, `streams.go`, `collectors.go`, `nodeclock.go`, `console.go`, `events.go`, `catchup.go`, `schedule.go`, `series.go`, `origin.go`, `restart.go`, `ui/app/` |
| `internal/config` | Configuration plane (CUE schema, loader, document writer, secret resolution) | demux, iframe, ingest, pathelem, timing, api | `internal/config/schema/*.cue`, `load.go`, `document.go`, `secret.go` |
| `internal/preview` | preview picture decoder, and the picture half of the Thumbnail track: a tile decoded behind the same permit, scaled, three composed into a sheet | paramsets, timing, api | `internal/preview/decoder.go`, `scale.go`, `sheet.go` |
| `internal/testgolden`, `testroutes`, `testsupport`, `live` | test harnesses only | api, from `testsupport/timingshapes` | `internal/testgolden/`, `internal/testroutes/`, `internal/testsupport/`, `internal/live/` |

Dependency rule: everything points down to `pkg/api`, which imports only the standard library and
is frozen by `pkg/api/freeze_test.go` at 53 types, none of them provisional, each frozen type's
name, fields and methods pinned by `TestTheFrozenSignaturesArePinned` against its
`signatures.golden` (`pkg/api/freeze_test.go`);
`internal/channel` is the only package that composes the pipeline and nothing but `cmd` imports it;
no cycles exist in the import graph (derived from non-test imports across `internal/*/`). Renderers
register themselves from `init()` and are selected by the composition root's blank imports, so the
protocols a build answers for are a property of `cmd/open-origin/serve.go`.

Two edges are worth stating because they look backwards:

- **`internal/config` imports `internal/ingest`**, and not the other way round. The transport
  registry is populated by each transport's own `init()`, so it is only correct in a binary that
  links the registering package — a registry in a leaf both could import would be empty in
  `internal/config`'s own test binary and would refuse every transport, including the ones that
  work (`internal/ingest/registry.go`). The consequence is that `internal/ingest` may never
  import `internal/config`, which is why `config.ResolveSecret` hands the composition root raw
  bytes rather than a transport reaching for its own credential
  (`internal/config/secret.go`).
- **`internal/loss` is a leaf on purpose.** Both `internal/channel` and `internal/ingest` need the
  down verdict, and `internal/channel` imports `internal/ingest` — so the rule could not live in
  either, and putting a gap detector in `internal/timing` would have been for the dependency graph
  and no other reason (`internal/loss/doc.go`).

Third-party direct dependencies (`go.mod`): `cuelang.org/go` (schema), `Comcast/gots` (transport
stream), `Eyevinn/mp4ff`, `hi264`, `hi265` (fMP4 and slate encoding), `Eyevinn/dash-mpd`,
`hls-m3u8` (manifests), `go-chi/chi` (routing), `prometheus/client_golang` (metrics),
`caddyserver/certmagic` (ACME), `datarhei/gosrt` (SRT), `bluenviron/gortmplib` and `mediacommon`
(Enhanced RTMP, `internal/ingest/ertmp.go`), `golang.org/x/net` and `x/sys` (multicast and socket
options), and `modernc.org/sqlite` (the timeline's database; pure Go, so the build keeps
`CGO_ENABLED=0`, `internal/timeline/database.go`). The tools the gates run, and the PromQL parser
one of them reads the console's queries with, are pinned in a module of their own, `tools/go.mod`.

Build and verification: `make build` produces one static binary with `CGO_ENABLED=0` (`Makefile`);
`make check` is the per-commit gate — `Makefile` `check:` is the list, and
`docs/developer-guide.md` § 4 says what each target guards; CI runs only `make check`
(`.github/workflows/ci.yml`); nightly adds race, the fixture check, fuzz, external box oracles and
DASH-IF validation (`.github/workflows/nightly.yml`); `make vulncheck` runs govulncheck over the
module in its own workflow, on every pull request, every push to `main` and on weekday mornings,
because the database it reads moves without a commit (`.github/workflows/govulncheck.yml`).

### Runtime behaviour

One OS process. Every unit below is a goroutine or goroutine group inside it; every
`chan MediaUnit` has exactly one owner that closes it (`internal/hub/doc.go`). Defaults are from
`internal/config/schema/defaults.cue`, `channel.cue` and `listeners.cue`.

| Runtime unit | Runs | Invoked by | Concurrency | Talks to | Sync/async | Timeout | On failure |
|---|---|---|---|---|---|---|---|
| signal loop | `supervise` in `cmd/open-origin/serve.go` | SIGHUP, SIGTERM, SIGINT, and a takeover's answer, which stops the node (`serve.go`) | main goroutine; a reload holds the control plane's transaction lock, so it never runs beside a control transaction (`serve.go`) | config loader, hub reconcile, listeners drain | sync | drain 30s (`defaults.cue`) | SIGHUP with an invalid document leaves the running generation untouched (`serve.go`); a changed `listeners`, `logging` or `node` field that only a restart applies is left out, the rest is applied, and one WARN names it as taking effect on restart (`internal/config/restart.go`, `internal/monitor/transaction.go`); a SIGHUP while a takeover is under way is refused with a WARN (`serve.go`) |
| public delivery server | `internal/output/listeners.go`, routes in `origin.go` | HTTP from players and CDN on `:8081` (`defaults.cue`) | one goroutine per connection | store, timeline, renderers, slate regeneration | sync request/response, chunked body while a segment grows | readHeader 10s, read 30s, write 0s (unbounded, streaming), idle 120s (`defaults.cue`) | drained first on shutdown; 404 for unknown channel; 503 counted by A20 |
| control server | `internal/output/listeners.go`, routes in `internal/monitor/handler.go` | HTTP from operators and Prometheus on `:8080` (`defaults.cue`) | one goroutine per connection | config store, hub, health, preview, timeline, schedules; the delivery origin's own handler under `/origin/*` for the console's player; Prometheus, for the series routes | sync | readHeader 10s, read 30s, write 30s, idle 120s (`defaults.cue`) | serves the operator console at `/` and its embedded files (`internal/monitor/handler.go`); bearer required off loopback, else startup refusal (`internal/monitor/auth.go`); `/healthz` and `/readyz`'s status answer without it, `/readyz`'s reason only with it (`internal/monitor/handler.go`); a configuration write is a 503 while a takeover is under way (`internal/monitor/transaction.go`); drained last, outliving delivery and the channels |
| SRT contribution door | `internal/ingest/srt.go` `NewSRTDoor`, bound before the pair (`cmd/open-origin/serve.go`); on a takeover, whose hand-off does not pass its socket, bound once the running node's door has closed (`srt.go` `Bind`, ADR-0017) | an SRT caller connecting, routed by `streamid`, which on a listener input must be the input's own `<channel>/<input>` (`input.cue`) | one goroutine per connection | the per-input demux session | async | peer-idle 5s (`listeners.cue`), without a payload for the `lossTimeout` of the channel it routes to unless `readTimeout` overrides it for the door, TSBPD latency 120ms (`listeners.cue`) | refuses a new caller as `draining` from the drain's start and is closed after the channel phase, never drained (`internal/ingest/refusals.go`); a door that dies is logged and left dead, delivery is untouched (`cmd/open-origin/serve.go`); a second caller for a route already held is refused and the incumbent keeps it (`internal/ingest/refusals.go`) |
| eRTMP contribution door | accept loop from `internal/ingest/ertmp.go`; the socket is bound by `internal/output` | a publisher dialling, routed by `app` + stream key | one goroutine per connection | the per-input unit producer | async | idle 5s — a publish deadline, not an HTTP keep-alive (`listeners.cue`) | `republish` decides whether a second publisher is refused or replaces the incumbent (`input.cue`); a new publish during a drain is refused as `draining` (`internal/ingest/ertmp.go`) |
| CMAF-Ingest contribution door | HTTP handler from `internal/ingest/cmafingest.go`, mounted by `internal/output` | an encoder POSTing to a path prefix | one goroutine per request, and one request per track for the life of the channel | the per-input unit producer | async | read 0s, so a chunked POST is never cut on a timer (`listeners.cue`), and a positive one beside `sourceIdleTimeout` is refused (`internal/config/load.go`); idle 120s (`listeners.cue`), `sourceIdleTimeout` 8s between complete fragments of a track, the input reported gone once every track is past it and one idle track under a live one left to `lossTimeout` (`listeners.cue`) | the one transport delivering a whole segment at a time, which the liveness rules are told explicitly rather than left to infer (`internal/ingest/delivery.go`); a source not already publishing is refused as `draining` during a drain (`internal/ingest/cmafingest.go`) |
| door limiter, one per door | `internal/ingest/limits.go` | every accepted connection | shared, per door | the door's accept path | sync | — | bounds connections, attempts per minute and bytes per second per source, where every request of one CMAF-Ingest source shares one budget (`internal/ingest/limits.go`); all three default to 0, meaning no bound (`listeners.cue`) |
| channel supervisor, one per channel | `internal/hub/supervise.go` | `hub.Start` after listeners bind; reconcile | one goroutine per channel | builds source and sink | async | backoff base 1s, factor 2, cap 60s; stable after 5m (`defaults.cue`) | more than 5 restarts in 10m is terminal `failed` (`internal/hub/restart.go`); permanent defect or stale term fails at once |
| ingest branch, one per input | `internal/ingest/composite.go`, `seam.go` | socket bound or connection accepted at channel start | one goroutine per input, merged into one trunk | a demux session (datagram shape) or the merge directly (unit shape) | async over `chan MediaUnit` | heartbeat 5s (`channel.cue`) | above the merge a bounded window may drop with gap accounting; below it dropping is forbidden (`internal/ingest/doc.go`) |
| hls-pull ingest branch, one per `hls-pull` input, with a follower per bound track | `internal/ingest/hlspull.go` `dialHLSPull`, `follower`; the first read, `ReadFirst`, is the composition root's (`cmd/open-origin/firstread.go`) | the channel's admission, once its first read is applied | one goroutine per bound track beside the session's | the origin's master and media playlists and segments, then CMAF-Ingest's decode path, and `inputclock.Frontier` | async | a playlist request has T whole; a segment still in time has its position's deadline; a request with no headers after T/2 is sent again beside the first (`hlspull.go`) | a segment completing after its deadline is decoded and counted on `open_origin_dropped_units_total{edge="hls-pull"}` and never offered; one the origin never served costs its position, which the filler covers; a track idle for 3·T is counted, and every track idle reports the input lost (`hlspull.go`) |
| redundancy arbiter, one per group | `internal/ingest/redundancy.go` | a standby declared on the channel | one per redundant group, inside the merge | one `loss.Detector` per leg | async | the channel's own `lossTimeout` and `hysteresis` — deliberately not a second set | switches the carrying leg; `switchBack` decides whether a recovered active takes it back (`channel.cue`) |
| sink (anchor, packager, writer) | `internal/channel/sink.go` | the channel's pipeline | one goroutine per channel | store, timeline, preview cells, health reporter | async | segment 2s, chunk 500ms, hysteresis 5s, maxDuration 0s = off (`channel.cue`) | loss switches the track to slate; a defect ends the run with `hub.ErrPermanentDefect` |
| store janitor and spill | `internal/store/partition.go`, `spill.go` | partition roll | per store | disk when `segdir` is set | async | retention = `window` 60s, or 4h when unset on a node with a disk tier (`channel.cue`), never less than three target durations of whole segments plus two, (⌈3T/d⌉ + 2)·d (`channel.cue`); with thumbnails on, never less than ⌈3T/S⌉·S plus two segments on the sheet span S = 3k·d, which is then the default too (`channel.cue`, `internal/timing/window.go`) | a spill tier refusing packs is A11; eviction is by whole partition, never per segment; a quota is required alongside `segdir` (`node.cue`) |
| timeline watcher | `logTimeline` in `cmd/open-origin/serve.go` | channel start | one goroutine | logger | async | none | logs a marshal error and continues |
| preview decoder | `internal/preview/decoder.go` | control request for `/preview.jpg`, and a thumbnail stage's tile, which takes its channel's permit (`cmd/open-origin/serve.go`) | one decode permit per channel, shared by its `/preview.jpg` and its tiles | preview cells | sync on request | cadence 10s, deadline 2s, maxPixels 8912896 (`defaults.cue`), applied again on every reload (`decoder.go`) | a decoder panic is A22 |
| thumbnail stage, one per Configuration on a channel with `thumbnails: true` | `internal/channel/thumbnail.go` `start`, `run` | the Configuration opening, with an AVC or HEVC video track | one goroutine, fed by the sink through a queue one sheet's positions deep that it never waits on (`thumbnail.go` `tap`) | the preview decoder, the store through the Configuration's writer | async | the decoder's deadline | a tile track whose picture the decode budget refuses opens no image track (`thumbnail.go`); a full queue or a failed decode leaves a blank tile, counted on `open_origin_thumbnail_failures_total` by reason; no media segment waits for it; a tile's decoder panic is A22 and one ERROR line (`deploy/alerts.yaml`, `thumbnail.go`); priced at admission as one unit (`internal/hub/cost.go`) |
| schedule poll loop, one per running channel with an XMLTV `schedule`, and its follower, one per running channel | `internal/schedule/schedule.go` `Schedule.Run`, started by its follower, `Followed.Run` in the same file, which the sink stage starts in `internal/channel/stages.go` | the channel's pipeline starting; stops with it | one goroutine; the follower is one more on every running channel, the hourly default's included, since that is how an added `schedule` is seen | the XMLTV file | async | polls every 30s (`schedule.PollInterval`); the follower reads the channel's `schedule` from the live configuration at the same cadence | a failed read or parse keeps the last good read; the WARN lines it logs, and when, are the user guide's (section 5, "The programme schedule"); a `schedule` edit is live (`config.LiveFields`), so it rebuilds nothing: the follower stops the loop and starts one on the new source; a hung read stalls only the loop inside it, and the sink, `/api/streams` and `/metrics` read the last good read, which ages; a loop stopped while its read hangs returns once the read does, so until then each stop leaves one goroutine behind: an edit's new loop reads its own file under its own lock, and a restart's waits on the hung loop's lock, a growth the restart-storm limit bounds |
| console series routes | `internal/monitor/series.go` `seriesRoute`, `nodeSeriesRoute` | the console asking for a channel's or the node's trend | one goroutine per request | the Prometheus server `prometheus.url` names: a `query_range` of a PromQL template the page picks by name and never writes | sync | 5s for every query of one request (`series.go`) | an unreachable, slow or too young Prometheus is a 200 whose body says why, never a 5xx, so an open console cannot raise A21; `prometheus` is read per request off the current generation, so repointing it restarts nothing (`internal/monitor/doc.go`, `internal/config/restart.go`; MON-16) |
| hand-off server, one per node with a `segdir` | `cmd/open-origin/takeover.go` `serveHandoff`, on `<segdir>/.state/handoff.sock`, mode 0600 (`internal/ingest/handoff/handoff.go` `Listen`) | a `serve --takeover` connecting | one taker at a time: a second start is refused by the segdir lock (`cmd/open-origin/takeover.go`) | the taker: the passed sockets and anchors, then every datagram read, both sides' cuts, the seal, the answer and the end | async; it never waits on the taker, and the first frame the connection cannot take whole stops the forwarding (`internal/ingest/handoff/takeover.go`) | the same-cut bound, five positions of the largest d among the channels it judges (`cmd/open-origin/takeover.go`); the drain timeout for an answer after the seal | a cut that differs, the bound, or another protocol version refuses before the seal and the node runs on; a taker gone or silent after the seal leaves the node to take its writer terms back; a node that cannot open the socket starts without it and cannot be taken over (`takeover.go`) |
| taker, during a takeover only | `serve --takeover`: `cmd/open-origin/takeover.go` `takeOver`, `takeOverWrites` | an operator, or the console's Restart (`restarter`) | a second process on the same host, config and segdir | the running node's hand-off socket, the shared timeline database, the volume | async | no limit on the running node's end once it answered: past one drain timeout it says so once at WARN (ADR-0017, Consequences) | writes nothing before the running node acknowledges its answer; refused, it exits with status 1 and the running node runs on |
| node clock sampler | `internal/monitor/nodeclock.go` | metric scrape | one per node | the wall and monotonic clocks | sync | absent until 60s of scrapes are in hand | publishes this host's own wall-versus-monotonic slew, so an operator can tell NTP here from a drifting encoder there; wired into no re-anchor decision on purpose |
| ACME manager | `internal/output/acme.go` | a listener with `tls.mode: acme` | certmagic's own goroutines | ACME issuer, storage dir | async | `acmeObtainTimeout` at bind | bind fails if the first certificate cannot be obtained |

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
  Sup->>Door: refuse new sessions as draining, keep the live ones
  Sup->>Pub: DrainDelivery
  Sup->>Hub: graceful stop, finish the in-flight position on the kept feeds
  Sup->>Door: CloseIngest, close, do not drain
  Sup->>Ctl: DrainControl (last)
  Sup-->>OS: exit 0; an overrun logs ErrDrainDeadline and its phase
```

### S7 at runtime

```mermaid
sequenceDiagram
  participant Tk as taker (serve --takeover)
  participant HS as hand-off socket
  participant Run as running node
  participant Vol as segdir volume and timeline.db
  Tk->>HS: connect
  HS-->>Tk: listening sockets as descriptors, each channel's anchor
  loop until both cut a position alike on every judged track
    Run->>Tk: every datagram it reads (forwarded)
    Note over Tk: packages in step, holds its writes
    Tk->>Run: each position it cut
  end
  Run->>Vol: commit every open pack, hold later writes
  Run->>Tk: seal, with each channel's writer term
  Tk->>Vol: take each writer term
  Tk->>Run: answer
  Run->>Tk: end: the newest position per track
  Tk->>Vol: write what it held
  Note over Tk: reads the passed sockets from here on
  Run->>Run: close doors, stop channels, drain delivery and control
  Run-->>Tk: exit 0, the hand-off closes
  Note over Tk: binds the SRT door, accepts on the passed listeners
```

## Deployment view

One static binary, `open-origin serve -config <file>.cue`, one process per node
(`cmd/open-origin/main.go`; the command set is `serve`, `validate` and `version`, nothing else,
and `validate` runs `serve`'s loader on a file and exits, `cmd/open-origin/validate.go`). No
container image, unit file, or orchestration manifest for the serving node is in the repo. The one
Dockerfile is the DASH-IF conformance validator the nightly lane runs
(`test/conformance/dashif.Dockerfile`).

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
    Op[Operator, in a browser: the console]
  end
  subgraph Up["Origin network"]
    Origin[HLS origin, pulled by an hls-pull input]
  end
  subgraph Node["open-origin node (one process)"]
    Doors["contribution doors: srt, rtmp, cmafIngest — port required, no default"]
    UDPIn["per-input UDP/RTP sockets"]
    Pub[":8081 public listener, plaintext by default"]
    Ctl[":8080 control listener, loopback by default; the console and /origin/*"]
    RAM[(in-memory ring, sized by window)]
    Disk[(node.segdir disk tier, optional, quota required; .state holds timeline.db and handoff.sock)]
    ACME[(tls.storage dir, acme mode only)]
  end
  subgraph Host["Same host, during a takeover only"]
    Taker["serve --takeover: a second process on the same config and segdir"]
  end
  subgraph Ext["External, configured but inert"]
    PG[(Postgres lease and timeline, HA milestone)]
  end
  Encoder -- UDP/RTP/multicast --> UDPIn
  Encoder -- SRT, Enhanced RTMP, CMAF-Ingest --> Doors
  CDN --> Pub
  Prom --> Ctl
  Op --> Ctl
  Ctl -- "query_range, only if prometheus.url is set" --> Prom
  Node -- "hls-pull: playlists and segments, the master's host and allowHosts only" --> Origin
  Node -.-> PG
  Taker -- "handoff.sock: sockets as descriptors, anchors, forwarded reads" --> Node
```

| Node | Hosts (runtime units) | Count | Environment | Exposed on | Backup / recovery |
|---|---|---|---|---|---|
| open-origin process | all runtime units above | 1 per node; role `all-in-one` default, `packager`, `view`, `worker` accepted (`node.cue`, `defaults.cue`) | none defined in repo | `:8081` public (host `""`), `:8080` control (host `127.0.0.1`) (`defaults.cue`) | grid recomputed from wall clock on restart; with `segdir`, the timeline, the writer terms, the programme journals and the packs are on the volume and a restart reads them back, and without it the process is otherwise stateless. The console's Restart starts `serve --takeover` beside it, in a session of its own, which takes it over; under a systemd service unit's default `KillMode=control-group` the old process's exit stops that successor too (`cmd/open-origin/takeover.go` `restarter`, ADR-0017) |
| taker process | the runtime units above, beside the running node until that node exits | 0 or 1, during a takeover only | | the running node's passed sockets; it accepts on none until the running node has drained | a taker that dies after it answered leaves no node: a supervisor must start one, at a restart's cost (ADR-0017, Consequences) |
| contribution doors | the SRT, eRTMP and CMAF-Ingest accept paths | 0 to 3 per node, each optional (`listeners.cue`) | | an operator-declared host and port — **there is no default port**; `#Listener` constrains only the range (`listeners.cue`), and the loader refuses two listeners on one port and interface, the SRT door's UDP port excepted against TCP ones (`internal/config/load.go`). `examples/contribution-doors.cue` uses 5010, 5011 and 5012 | none; a door holds no state |
| per-input UDP/RTP sockets | one ingest branch each | one per udp or rtp input | | the input's own `host` and `port` (`input.cue`); a multicast input binds wildcard and joins the group; the loader refuses either on the SRT door's UDP port and interface (`internal/config/load.go`); with `allowSources` set, a datagram from any other address is dropped at the read and counted (`internal/ingest/udp.go` `sourceAllowlist`); each asks for a 4 MiB receive buffer and logs a smaller grant once (`internal/ingest/sockbuf/sockbuf.go`, ING-16); a takeover passes each to the taker rather than binding it twice (S7); and on Linux a multicast socket receives only the group it joined (`internal/ingest/multicastall_linux.go`) | none |
| in-memory ring | segment hot tier | 1 per process | | not exposed | lost on restart; refills at one segment per `d`. A node without `segdir` warns at start when its channels' windows outgrow the memory it can see, a cgroup's `memory.max` or else physical memory (`cmd/open-origin/memory.go`, `cmd/open-origin/serve.go`) |
| `node.segdir` volume | disk spill tier, packs per partition, each channel's programme journal (`internal/store/programmes.go`), and under `.state` the timeline's database and the hand-off socket (`internal/store/reclaim.go`) | 0 or 1 per process (`node.cue`); a running node holds it by a lock, and only a `--takeover` start shares it (`internal/store/fence.go`) | | not exposed | reclaimed at startup; survives SIGKILL (`internal/store/reclaim.go`); a timeline database that stopped taking rows is set aside at the next start as `timeline.db.broken-<time>` (`internal/store/reclaim.go`). `segdirQuota` is required alongside it (`node.cue`) |
| `tls.storage` directory | ACME certificates and account | 0 or 1 per listener (`internal/output/acme.go`) | | not exposed | renewed in-process by certmagic |
| Prometheus | scrapes `/metrics`, evaluates `deploy/alerts.yaml`; and, when `prometheus.url` is set, answers the console's trend queries | external | | reaches `:8080`; the node reaches it at `prometheus.url`, an http or https URL with no credential in it (`internal/config/schema/config.cue`) | rules assume a 15s scrape, 1m evaluation and a 2s grid (`deploy/alerts.yaml`) |
| HLS origin | the source of an `hls-pull` input: master and media playlists and CMAF segments | external, one per `hls-pull` input, and a channel takes at most one | | reached by the node, never reaching it: only the master's own host, at any port, and the hosts the input's `allowHosts` names, and a redirect hop is held to the same rule; the environment's proxy is never read (`internal/ingest/hlspull.go`, ADR-0015) | none; a restart reads the origin again |
| CDN or load balancer | fronts the public listener, terminates TLS unless the listener does | external | | | readiness on `/readyz` drives routing during drain; the probe needs no token, the reason does |
| Postgres | lease, timeline, config for multi-node HA | external | | | not connected in this build, and one node's timeline and writer terms are the SQLite file on its `segdir` volume instead (`internal/timeline/database.go`); configuration validates and warns `configured_inert` (`cmd/open-origin/serve.go`, `examples/ha-profile.cue`) |

TLS is per listener, doors included: none, `static` (a certificate path plus a key reference), or
`acme` (domains, email and storage required) (`internal/config/schema/listeners.cue`,
`internal/output/doc.go`). A `tls` block on the SRT door is a validation error, because SRT carries
its own encryption (`listeners.cue`). A door bound off loopback must be guarded: the loader
refuses a CMAF-Ingest door with auth `none` there, and an SRT door with no passphrase unless every
listener-mode input routed through it declares its own (`listeners.cue`). Every door secret is at
least 10 bytes (`cmd/open-origin/serve.go` `doorSecretFloor`). Secrets are references to an
environment variable or a file, never literals, and one function resolves them
(`internal/config/secret.go`, `examples/ha-profile.cue`). CI runs on GitHub-hosted `ubuntu-latest`;
the nightly oracle and DASH-IF lanes need Docker (`.github/workflows/nightly.yml`).

## Traceability

| Scenario step | Business owner | Module | Runtime hop | Deployment node |
|---|---|---|---|---|
| S1.1 | Delivery edge, Ingest | `internal/output/listeners.go`, `internal/ingest` | encoder → door, or encoder → the branch's own socket, or the pull branch → origin | open-origin process; a door port from `listeners`, a udp/rtp port from the input, or an outbound connection to the HLS origin |
| S1.2 | Demux | `internal/demux` | ingest branch → demux (same goroutine), or no demux at all on the unit-producer shape | open-origin process |
| S1.3 | Generation, Timing, Ingest | `internal/channel`, `internal/timing`, `internal/ingest/inputclock` | branches → merge → trunk → sink; on a PDT-anchor channel the origin-edge clock beside it | open-origin process |
| S1.4 | Packaging | `internal/packager` | sink → packager (in the sink goroutine) | open-origin process |
| S1.5 | Archive, Timeline | `internal/store`, `internal/timeline` | sink → store Put, sink → timeline append | in-memory ring, `segdir` volume if set |
| S1.6 | Rendering, Delivery edge | `internal/hls`, `internal/dash`, `internal/output` | player → CDN → public server → timeline | `:8081`, CDN |
| S1.7 | Delivery edge, Archive | `internal/output`, `internal/store` | public server → store read | `:8081`, in-memory ring or `segdir` |
| S1.8 | Generation, Rendering, Archive | `internal/channel/thumbnail.go`, `internal/preview`, `internal/dash`, `internal/hls`, `internal/output/origin.go` | sink → thumbnail stage → preview decoder → store; player → public server → sheet read | open-origin process, `:8081`, in-memory ring or `segdir` |
| S2.2 | Loss, Generation | `internal/loss/detector.go`, `internal/channel/sink.go` | branch arrivals and heartbeats → detector; a closed input → its own tracks latched | open-origin process |
| S2.2 (pulled input) | Ingest, Loss | `internal/ingest/hlspull.go` | pull branch → idle track → input lost, `playlist.unreachable` | open-origin process |
| S2.3 | Ingest | `internal/ingest/redundancy.go` | detector verdict → arbiter → merge | open-origin process; the standby's own door or socket |
| S2.4 | Generation, Slate | `internal/channel/fill.go`, `internal/slate` | sink → slate generator → packager | open-origin process |
| S2.5 | Delivery edge, Archive | `internal/output/filler.go`, `internal/store/filler.go` | public server → regenerate from the timeline | `:8081` |
| S2.6 | Loss, Timing | `internal/loss`, `internal/ingest/seam.go`, `internal/timing/anchor.go`, `internal/timing/stage.go` | sustained run → `LIVE`, re-anchored only if the anchor no longer places it; a rebound session's first unit → judged on the anchor | open-origin process |
| S3.1-2 | Node self-report | `internal/monitor`, `internal/monitor/restart.go` | signal → signal loop → readiness; Restart → `serve --takeover` | open-origin process; the CDN sees `/readyz` fail |
| S3.3-4 | Ingest, Delivery edge, Supervision, Node self-report | `internal/ingest` (`RefusedDraining`), `internal/output/listeners.go`, `internal/hub`, `internal/monitor/transaction.go` | doors refuse new sessions → DrainDelivery → channels stop under the transaction lock → CloseIngest → DrainControl | open-origin process; doors close after the channel phase |
| S3.5-6 | Archive, Timeline, Ingest | `internal/store/reclaim.go`, `internal/store/programmes.go`, `internal/timeline/database.go`, `internal/ingest/inputclock` | exit 0 → startup → reclaim `segdir`, read the timeline database back, replay the programme journal; a resumed pull channel → fetch the span the volume lacks | `segdir` volume; the HLS origin |
| S4.1-2 | Node self-report | `internal/monitor/handler.go` | operator → control server | `:8080` |
| S4.3-4 | Configuration plane, Supervision | `internal/config`, `internal/hub/reconcile.go`, `cmd/open-origin/validate.go` | transaction → document write → reconcile; `open-origin validate` → the loader alone, in a process of its own | open-origin process, config file on local disk |
| S4.5 | Configuration plane | `cmd/open-origin/serve.go` `reapply`, `internal/monitor/transaction.go` | SIGHUP → signal loop → reload under the transaction lock | open-origin process |
| S4.6 | Configuration plane | `internal/config/restart.go`, `internal/monitor/transaction.go` | transaction or reload → restart-only fields named → answer and one WARN line | open-origin process |
| S4.7 | Supervision, Timing, Rendering, Archive | `internal/hub/reconcile.go`, `internal/timing/projection.go`, `internal/hls`, `internal/dash`, `internal/store/partition.go` | reconcile → channel restart → new Configuration on the timeline → the retired one bounded on its own grid | open-origin process, in-memory ring |
| S4 (console) | Node self-report | `internal/monitor/ui/ui.go`, `internal/monitor/series.go` | browser → control server → the same transaction as S4.2; a trend: control server → Prometheus | `:8080`, and the Prometheus at `prometheus.url` |
| S5.1-3 | Supervision | `internal/hub/supervise.go`, `restart.go` | supervisor goroutine | open-origin process |
| S5.4 | Supervision, Generation, Archive | `internal/hub/supervise.go`, `internal/channel/defect.go`, `internal/store` (`ErrStaleTerm`) | sink → supervisor | open-origin process |
| S6.1-2 | Schedule, Timeline | `internal/schedule`, `internal/output/writer.go` | schedule poll loop → the writer → timeline append of the Programme on air | open-origin process; the XMLTV file on local disk |
| S6.3-5 | Delivery edge, Rendering, Archive | `internal/output/channels.go`, `internal/output/programmes.go`, `internal/output/origin.go` | player → public server → timeline read, store read, the last position cut | `:8081`, in-memory ring or `segdir` |
| S6.6 | Node self-report | `internal/monitor/catchup.go` | console → control server → the programmes list and the timeline | `:8080` |
| S7.1 | Node self-report, Archive | `internal/monitor/restart.go`, `cmd/open-origin/takeover.go`, `internal/store/fence.go` | operator or Restart → `serve --takeover` → the segdir lock | the same host; `segdir` volume |
| S7.2 | Ingest, Timeline | `internal/ingest/handoff/handoff.go`, `internal/timeline/database.go` | taker → hand-off socket → sockets and anchors; the anchor kept from the timeline database | `<segdir>/.state/handoff.sock`, `timeline.db` |
| S7.3-4 | Ingest, Archive, Timeline | `internal/ingest/handoff/takeover.go`, `internal/store/takeover.go`, `internal/timeline/takeover.go`, `internal/held` | forwarded reads → the taker's pipeline, its writes held; cuts compared → seal → writer terms taken | both processes; `segdir` volume |
| S7.5 | Delivery edge, Ingest, Archive | `cmd/open-origin/takeover.go` (`takenOver`, `takeOverWrites`), `internal/output/listeners.go` | answer → the running node drains and exits → the taker writes what it held, reads the sockets, accepts | the passed sockets; `segdir` volume |

## Gaps

- **No deployment descriptor.** No Dockerfile, systemd unit, Kubernetes manifest, or Terraform for
  the serving node is in the repo, and `deploy/` holds two files: `alerts.yaml` and the promtool
  cases `make alerts-test` evaluates it against, `alerts_test.yaml` (`Makefile`).
  Environments (dev, staging, prod) are not defined anywhere. A deployment brings its own.
- **Node roles are declared, not exercised.** The schema accepts `packager`, `view` and `worker`
  (`node.cue`), and ADR-0013 defines what each runs, but this build runs every role as
  `all-in-one`; the HA profile logs `configured_inert` (`cmd/open-origin/serve.go`) and
  `go.mod` carries no Postgres driver. ADR-0003's leader election, fencing across nodes, and
  follower backfill are design, not code, except for the term-fenced write and append sessions
  already in `internal/store` and `internal/timeline`. The writer term that fences two processes
  on one volume is a row in that node's SQLite timeline database, with no lease, no expiry and no
  self-fence, so HA-2 and HA-3 hold on one node only (`internal/store/fence.go`, ADR-0017,
  Consequences).
- **A takeover carries datagram and pulled input only, and no service manager knows of it.** A
  sender on a connection (SRT, Enhanced RTMP, CMAF-Ingest) reconnects to the taker through its own
  retry, so those encoders see the restart. The taker runs in a session of its own but not a
  cgroup of its own: under a systemd unit's default `KillMode=control-group` the old process's
  exit stops it too, and nothing tells systemd the main process moved. With no deployment
  descriptor in the repo, nothing starts a node again whose taker died after it answered. Each is
  a limit the ADR records as decided (ADR-0017, Consequences and the 2026-11-25 addendum), not an
  owed fix.
- **Archive adapter absent.** `internal/store/doc.go` names a write-through archive adapter as the
  eventual third tier; only the RAM ring and the local disk spill exist.
- **Low latency and guided ad insertion are owed.** An input's SCTE-35 cues are stated in both
  manifests (AD-3, AD-4, `internal/ads`), and no segment boundary moves for one (AD-2). The
  renderers' and packager's charters say what is not written: no LL-DASH signalling or LL-HLS parts,
  preload hints and blocking reload (PKG-9, PKG-10), no `emsg` (AD-3, and PKG-11 but for the `mfra`
  a spill pack ends in), no interstitial (AD-6) or Alternative-MPD break (AD-5) and no per-chunk
  prft (`internal/dash/doc.go`, `internal/hls/doc.go`, `internal/packager/doc.go`,
  `internal/store/mfra.go`). The chunked segments S1.7 streams are the low-latency half that is built.
- **Anchor sources: three of six.** `arrival-time`, `cmaf-ingest-tfdt` and `hls-program-date-time`,
  the last open only to a pulled input, are implemented (`internal/config/channel.go`,
  ADR-0015). `temi`, `smpte-timecode` and `coordinated-external` are
  declarable, validated and refused by name — a channel that asked for one and silently got
  arrival-time anchoring would be a channel whose determinism claim is false.
- **A listener change costs a restart of the one process.** Every `listeners` field except
  `drainTimeout` and the RTMP door's `streamKeyRef`, every `logging` field except `level`, and
  `node.segdir`, `segdirQuota` and `timingInvariants` take effect only on restart
  (`internal/config/restart.go`). That includes a `static` certificate: it is loaded once, at bind
  (`listeners.cue`), and the runbook's answer to a stalled renewal is to restart the node
  ([runbook A24](runbook.md#a24-certificate-close-to-expiry)). What a rotation or door edit then
  costs every channel on the node, with the HA profile inert, is stated in `docs/user-guide.md` §7,
  "TLS: three modes".
- **Physical view has no numbers of its own.** Host sizing, replica counts, and network zoning are
  absent from the repo; the runbook gives per-node capacity gates (`maxChannels` 50, `maxUnits` 700
  — `defaults.cue`) but not host specs. The contribution doors have no default port at
  all, so a deployment must choose three more numbers the repo does not suggest.
