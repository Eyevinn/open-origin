<img src="images/open-origin-logo.svg" alt="open-origin – live origin packager in Go" width="520">

[![ci](https://github.com/Eyevinn/open-origin/actions/workflows/ci.yml/badge.svg)](https://github.com/Eyevinn/open-origin/actions/workflows/ci.yml)
[![govulncheck](https://github.com/Eyevinn/open-origin/actions/workflows/govulncheck.yml/badge.svg)](https://github.com/Eyevinn/open-origin/actions/workflows/govulncheck.yml)
[![Go Reference](https://pkg.go.dev/badge/github.com/Eyevinn/open-origin.svg)](https://pkg.go.dev/github.com/Eyevinn/open-origin)
[![license](https://img.shields.io/github/license/Eyevinn/open-origin.svg)](https://github.com/Eyevinn/open-origin/blob/main/LICENSE)

**A pure-Go live origin packager that conditions contribution feeds *once*, onto a wall-clock grid,
and serves DASH and HLS from the same bytes.**

It takes live encoder feeds over UDP, RTP, SRT, Enhanced RTMP, CMAF-Ingest or HLS pull, packages them
as CMAF without transcoding, keeps a time-shift window, and stays on air with generated slate when an
input stops. DRM, ad insertion, subtitles, low latency, multi-node high availability and MoQ are
[planned, not built](#what-is-planned).

---

## Quickstart

Building needs the Go toolchain and nothing else. For a live channel you also want `ffmpeg`, for the
test feed.

**Start the feed first.** A channel has a start deadline of five segments (10 seconds at the
default 2-second segment), and a node started before media
arrives fails the channel by name rather than going on air with a ladder nobody knows is thin. The
exception is a channel that wrote its ladder down: declare `frameRate` plus every video track's
`resolution` and every audio track's `channels`, and the channel opens a Configuration from that
declaration and is on air on slate before its first ingest — matching media, when it arrives, is
adopted with no boundary at all. A channel that declares none of it still fails by name exactly as
above, and a half-declaration is a validation error rather than either. Only
`examples/cold-start.cue` declares a format, and it is meant to be started with no feed; the order
below is the one every other example wants:

```sh
ffmpeg -re -f lavfi -i "testsrc2=size=1280x720:rate=25" \
  -f lavfi -i "sine=frequency=1000:sample_rate=48000" \
  -c:v libx264 -g 50 -keyint_min 50 -sc_threshold 0 -c:a aac -b:a 128k \
  -f mpegts "udp://127.0.0.1:5000?pkt_size=1316"
```

Then, in a second terminal:

```sh
make build                                   # one static binary, ./open-origin
./open-origin version                          # version, commit, build date (from the build's own metadata)
./open-origin serve -config examples/single-track.cue
ffplay 'http://127.0.0.1:8081/channels/demo/hls/index.m3u8'
```

A node binds **two** listeners, and the split is structural rather than conventional (SEC-1):

| | Default bind | Serves |
|---|---|---|
| **control** | `127.0.0.1:8080` | `/healthz`, `/readyz`, `/metrics`, `/api/streams`, `/api/config`, `POST /api/config/validate`; with a bearer token configured, all but `/healthz` and `/readyz`'s status need it |
| **public delivery** | `:8081` | `/channels/{ch}/dash/manifest.mpd` · `…/dash/timeline.mpd` · `…/hls/index.m3u8` · `…/hls/{track}.m3u8` · `…/{configID}/{track}/init-{v}.mp4` · `…/{number}.m4s` · `…/time/{time}.m4s` · `…/{number}.jpg` · `/channels/{ch}/programmes` · `…/programmes/{from}/…` (one programme's documents) |

```sh
curl localhost:8080/readyz
curl -s localhost:8080/api/streams | jq
curl -s localhost:8081/channels/demo/dash/manifest.mpd
curl -i localhost:8081/metrics      # 404 — /metrics is never on the public port
```

`SIGHUP` re-reads the file, validates the whole document, and reconciles the running channels per
channel — an invalid edit changes nothing and a valid edit to one channel does not touch the others.
`SIGTERM` fails readiness first, then drains within `listeners.drainTimeout` — open responses
finish, and each channel completes the segment it was writing before it stops. The final seal of
the open packs has a bound of its own and can run past it (runbook section 13).

Every configuration in [`examples/`](examples/) is a working document with its own commentary, and all
of them are loaded by the test suite so a schema change that breaks one breaks the build:

| File | Shows |
|---|---|
| [`minimal.cue`](examples/minimal.cue) | the standalone profile — every field is also a default |
| [`single-track.cue`](examples/single-track.cue) | one channel, one input, video + audio — the quickstart above |
| [`abr-ladder.cue`](examples/abr-ladder.cue) | three pre-encoded inputs packaged into one ABR ladder |
| [`srt-abr-ladder.cue`](examples/srt-abr-ladder.cue) | the same ladder with all three renditions arriving at one SRT door |
| [`multicast.cue`](examples/multicast.cue) | the same channel contributed over UDP multicast (group address + `interface`) |
| [`contribution-doors.cue`](examples/contribution-doors.cue) | the three contribution transports side by side — SRT, Enhanced RTMP v2 and CMAF-Ingest, each on its own door with its own routing key and the shared limiter's bounds |
| [`redundant-inputs.cue`](examples/redundant-inputs.cue) | hot/standby input redundancy: two feeds, one channel, a failover that is a decision rather than a connection setup |
| [`dvr-spill.cue`](examples/dvr-spill.cue) | a ten-minute DVR window with the disk spill tier |
| [`filler.cue`](examples/filler.cue) | the always-on channel: loss timeout, hysteresis, max-filler, slate appearance, GOP policy |
| [`cold-start.cue`](examples/cold-start.cue) | a channel that declares its format and goes on air on slate before its first ingest — run it with no feed |
| [`cold-start-hevc.cue`](examples/cold-start-hevc.cue) | the same with an HEVC ladder |
| [`three-channels.cue`](examples/three-channels.cue) | supervised channels, template unification, and `SIGHUP` reconfiguring one channel in isolation |
| [`capacity-limited.cue`](examples/capacity-limited.cue) | admission refusing the excess at capacity |
| [`view-node.cue`](examples/view-node.cue) | a `view`-role node that admits no channels (ADR-0013) |
| [`ha-profile.cue`](examples/ha-profile.cue) | the HA profile: accepted, inert, and warned about (HA-1) |

[`docs/user-guide.md`](docs/user-guide.md) is the long form: configuration, the always-on channel,
watching the stream in a real browser, what to try by hand, and what a restart costs.

## The idea

Most packagers are built as a pipeline that produces *streams*. open-origin is built around a much
stronger claim: **if every segment's position in time is decided by arithmetic instead of by state,
then almost everything expensive downstream becomes free.**

Segment *N* covers presentation time `[d·N, d·(N+1))` since the Unix epoch. That single rule means

> **wall-clock time = segment number = storage key = MoQ group ID.**

They are literally the same number. So a restart recomputes the grid instead of recovering it. Two
nodes that place one feed on the same anchor write the same bytes. A programme in the schedule *is* a
segment range, so catch-up needs no per-segment database rows: the database stores the **timeline**
(a handful of events per channel per hour), never the segments. Manifests become pure functions of
`(grid, timeline, interval)`.

The second load-bearing idea: one normative internal format — **Conditioned CMAF** — chunked
CMAF/fMP4 laid on that grid, GOP/IDR/timestamp-aligned across renditions. Live ingest and slate are
*producers* of it, and DASH and HLS are *views* over it, sharing one byte buffer. What is planned
fits the same shape: VOD ingest and FAST assembly as producers, MoQ as a view. "Repackage on the fly"
therefore means manifest-level work only, never remuxing.

In the picture, dashed is planned.

```mermaid
flowchart LR
  subgraph IN["Contribution, treated as hostile input"]
    A1["MPEG-2 TS over UDP<br/>incl. multicast"]
    A2["RTP"]
    A3["SRT"]
    A4["Enhanced RTMP v2"]
    A5["DASH-IF CMAF-Ingest"]
    A6["HLS pull"]
  end

  C["<b>Condition once</b><br/>demux · anchor PTS to grid<br/>ABR ladder, no transcode<br/>slate · thumbnails"]
  S["<b>Conditioned CMAF</b><br/>one shared byte set<br/>keyed by grid position"]

  A1 --> C
  A2 --> C
  A3 --> C
  A4 --> C
  A5 --> C
  A6 --> C
  C --> S

  S --> D["DASH"]
  S --> H["HLS"]
  S -.-> M["MoQ"]
  P["encryption · captions<br/>SCTE-35 · low latency"] -.-> C

  classDef core fill:#1f6feb,color:#ffffff,stroke:#1f6feb,stroke-width:2px
  classDef store fill:#dbe9ff,color:#0b1b33,stroke:#1f6feb,stroke-width:2px
  classDef out fill:#eef4ff,color:#0b1b33,stroke:#8ab4f8
  classDef src fill:#f6f8fa,color:#0b1b33,stroke:#8c959f
  classDef later fill:#ffffff,color:#57606a,stroke:#8c959f,stroke-dasharray:4 3
  class C core
  class S store
  class D,H out
  class M,P later
  class A1,A2,A3,A4,A5,A6 src
  style IN fill:#fbfcfd,stroke:#c9d1d9,color:#57606a
```

## The grid, drawn

A channel is a sequence of **Configurations** (packaging identity: framerate, segment duration,
track set, codec, init) and, inside each, **Intervals** (a real-content span held together by one
timing anchor), with **filler spans** in between. The grid never breaks, and
`availabilityStartTime` never moves — not across encoder restarts, not across node restarts.

```
                ──── one dense, continuous grid within a Configuration ────▶

 segment N   …│ 4711 │ 4712 │ 4713 │ 4714 │ 4715 │ 4716 │ 4717 │ 4718 │…
              ├──────┴──────┴──────┼──────┴──────┼──────┴──────┴──────┤
 content      │   Interval 1       │  filler     │   Interval 2       │
              │   anchor A         │  (slate)    │   anchor B         │
              └────────────────────┴─────────────┴────────────────────┘
                 encoder running      input lost      encoder restarted

 storage key   channel/{configID}/{track}/4711 …  ← the same number as the grid position
 timeline DB   3 rows describe all of the above   ← never one row per segment
 archive       real content only — filler is a function of the Configuration, regenerated on demand
```

- **input lost** → slate on the same grid, sharing the live init segment: the player splices with
  no re-initialization, and the live timeline stays unbroken.
- **encoder restarted** → the timestamps broke, so open-origin *re-anchors* into a new Interval. Same
  Configuration, same grid, same `availabilityStartTime`; the store's strictly-monotonic segment
  numbering makes overlap structurally impossible.
- **format actually changed** → a new Configuration, a new grid, a new storage namespace — while the
  old one keeps serving for one time-shift window.

That is the whole trick, and it is why **stateless restart**, **programme-addressed catch-up and
start-over**, **idempotent segment writes** and **identical bytes from two nodes** are consequences
of the design more than features of their own.

## What works today

The [user guide](docs/user-guide.md#2-what-works-today-and-what-does-not) has the exact list, with the
known limits.

- **Ingest, assumed hostile.** MPEG-2 TS over UDP, multicast and RTP; SRT; Enhanced RTMP v2; DASH-IF
  CMAF-Ingest; and HLS pull, where the node follows another origin's playlists. Any input can have a
  hot standby. Every length field is bounds-checked, every parser has a fuzz target, and a panic in
  one channel stays in that channel. The three connection-oriented doors share one limiter with
  bounds an operator sets: connections per door, attempts per source, and bytes per connection.
- **ABR without transcoding.** N pre-encoded renditions, optionally arriving as separate inputs, are
  packaged into one ladder. Their GOP, IDR and timestamp alignment is verified, and a mismatch raises
  an alarm.
- **DASH and HLS from one segment set.** H.264 and HEVC video, B-frames included; AAC-LC, AC-3 and
  E-AC-3 audio, in several languages; HDR and colour signalling read from the bitstream; an I-frame
  playlist; and tiled-JPEG thumbnails in both protocols. An HDR channel for Apple clients needs a
  companion SDR channel, and the guide
  [says why](docs/user-guide.md#hdr-for-apple-clients-a-companion-sdr-channel).
- **Never off air.** When an input is lost the channel switches to generated slate, H.264 or HEVC
  video with AAC, AC-3 or E-AC-3 silence, that matches the live parameter sets, so a player continues
  without re-initializing. Discontinuities are classified, and each kind has one defined response:
  conceal, re-anchor into a new Interval, or open a new Configuration.
- **Programmes.** From an XMLTV file, or an hourly schedule of its own, the node says what is on now and
  next, and serves each programme in the window as start-over or catch-up, in DASH and HLS.
- **Restart without loss.** With a disk tier (`segdir`) the window and the timeline survive a restart,
  and `serve --takeover` replaces a running node with no gap on UDP, RTP or HLS pull input.
- **Operable by design.** One supervised service for many channels, with isolation per channel,
  admission control, CUE-validated configuration edited over an API or in the operator console,
  TLS, graceful drain, [alert rules](deploy/alerts.yaml) and a [runbook](docs/runbook.md). The
  metric that says a channel is alive is `open_origin_segment_freshness_seconds`, per track, because
  request histograms stay green while a channel is silently dead.
- **A viewer page.** [`viewer/`](viewer/README.md) lists the channels and programmes of a node and
  plays them in hls.js, dash.js or Safari's own engine.

## What is planned

None of this is in the build. [`REQUIREMENTS.md`](REQUIREMENTS.md) specifies each item by ID.

| Milestone | Delivers |
|---|---|
| **M4** — DRM | cbcs and cenc with keys over CPIX, fail-closed: an encrypted channel without a key stops and alarms, and never serves cleartext. Optional encryption at rest |
| **HA** — Multi-node | leader and follower nodes, a shared archive, failover backfill, and byte identity between nodes as a release gate |
| **M5** — Ads | SCTE-35 to server-guided ad insertion for DASH and HLS, and blackout enforcement |
| **M6** — Subtitles and low latency | teletext, DVB subtitles, CTA-608/708, LL-DASH and LL-HLS |
| **M7** — FAST | virtual channels assembled from a schedule |
| **M8** — Supply chain | SBOM, signed releases, container images |
| **M9** — Transcoding | an optional, supervised subprocess |
| **M10** — MoQ | input and output |

AV1 is also open: no input accepts it today, and slate for it waits on a generator that is not
published.

Deliberate non-goals: transcoding as the path to ABR, per-user private media copies, one process per
input, and per-segment database rows.

## System overview

This section is the design the project is heading for. Today one node runs every role by itself, with
its timeline in memory or, with a disk tier, in a local SQLite database, and no shared archive;
[`docs/architecture.md`](docs/architecture.md) describes the code as it is.

The target is **Architecture B** ([ADR-0001](docs/adr/0001-architecture-b-target.md)): a real-time
conditioner that writes *completed* segments through to a shared archive under grid-derived keys,
stateless views that render manifests from the externalized timeline, and retrieval as a metadata
operation over one media substrate.

```mermaid
flowchart TB
  FEED["contribution feeds<br/>TS/UDP · RTP · SRT<br/>eRTMP · CMAF-Ingest"]

  PK["<b>packager role</b><br/>real-time · per channel<br/>ingest → demux<br/>condition to the grid<br/>encrypt-on-write<br/>RAM ring · LL tail"]

  ARCH[("<b>packed archive</b><br/>grid-keyed objects<br/>coarse eviction<br/>no per-segment deletes")]
  DB[("<b>Postgres</b><br/>timeline · catalog<br/>config · leader lease<br/>events, not segments")]

  VW["<b>view role</b><br/>stateless<br/>manifest rendering<br/>origin shim<br/>transcryption<br/>scales with requests"]

  WK["<b>worker role</b><br/>async<br/>harvest → VOD<br/>asset conditioner<br/>FAST scheduler<br/>retranscode"]

  CDN["CDN"]
  PLR["players"]

  FEED --> PK
  PK -->|"write-through · idempotent"| ARCH
  PK -->|"timeline events"| DB
  PK -->|"hot tail"| VW
  ARCH --> VW
  DB --> VW
  ARCH --> WK
  DB --> WK
  VW --> CDN
  CDN --> PLR

  classDef rt fill:#1f6feb,color:#ffffff,stroke:#1f6feb,stroke-width:2px
  classDef infra fill:#ffeccc,color:#3d2a00,stroke:#d98a00,stroke-width:2px
  classDef stateless fill:#dbe9ff,color:#0b1b33,stroke:#1f6feb,stroke-width:2px
  classDef async fill:#ece6ff,color:#1e1033,stroke:#8b5cf6,stroke-width:2px
  classDef edge fill:#f6f8fa,color:#0b1b33,stroke:#8c959f
  class PK rt
  class ARCH,DB infra
  class VW stateless
  class WK async
  class FEED,CDN,PLR edge
```

**One binary, roles selected by config** ([ADR-0013](docs/adr/0013-deployment-topology-node-roles.md)).
Scaling by channel count means more `packager` nodes with channels sharded across them; scaling by
audience means more stateless `view` nodes behind the CDN. And critically:

| Profile | What you deploy | What you get |
|---|---|---|
| **Standalone / appliance** (today) | one binary, no external infra | multi-channel live origin, RAM ring + local spill, local timeline |
| **HA cluster** (planned) | same binary + Postgres + object store | per-channel leader/follower, byte-identical output, shared 24 h+ window, stateless view fleet |

The single-node profile is not a different architecture — it is Architecture B with local backends
and the archive tier simply not registered.

**High availability without split-brain** ([ADR-0003](docs/adr/0003-multi-node-ha-leader-follower.md)),
as designed: all nodes serve live active/active behind a CDN; exactly one leader writes the archive,
holding a Postgres lease with a monotonic fencing term that the archive checks on every write. The leader
publishes a per-interval **Timing lock** — framerate, grid anchor, audio-frame mapping — and
followers adopt it *verbatim* rather than estimating independently. That, plus deterministic
coalescing and deterministic IVs, makes cross-node output byte-identical by construction, and it is
to be a **release gate in CI**, not an aspiration.

## Why pure Go, and why build it

The decisive fact from the [landscape analysis](docs/landscape.md): the entire output path that
matters here — chunked CMAF, **cenc *and* cbcs**, unified DASH+HLS, multi-rendition ABR, SGAI,
low latency — is already pure Go in the Eyevinn stack (`mp4ff`, `dash-mpd`, `hls-m3u8`, `hi264`), and
cbcs on the DASH path is precisely where ffmpeg and GStreamer fall short. Ingest is covered by
importable Go libraries that MediaMTX already proves at scale. HEVC slate and HEVC thumbnails use
`hi265`, in Go too. The one missing piece is the AV1 slate generator, `hiav1`, which is not published.

So: **one static binary, no cgo in the core**, permissive licenses throughout (SRT is pure Go as
well, on `datarhei/gosrt`, with no cgo path; GStreamer and Tesseract would need cgo, are not built,
and would stay behind build tags). Shaka Packager, GPAC and ffmpeg serve as reference designs and as
test oracles, never as core runtime dependencies.

And what no external engine gives you is the list of things that actually decide whether an origin
survives production: the wall-clock timing anchor and re-anchor logic, the segment-store
concurrency model (single-writer/many-reader), hostile-input hardening, native slate, and a single
supervised multi-channel operational shell.

## The documents

Start with [`CONTEXT.md`](CONTEXT.md) for the vocabulary, the [user guide](docs/user-guide.md) to
run it, the [developer guide](docs/developer-guide.md) to change it, and the
[runbook](docs/runbook.md) to alarm on it — then [`REQUIREMENTS.md`](REQUIREMENTS.md) for the
specification, and [ADR-0001](docs/adr/0001-architecture-b-target.md) and
[ADR-0004](docs/adr/0004-channel-intervals.md) for the two decisions everything else hangs off.
What changed, release by release, is in [`CHANGELOG.md`](CHANGELOG.md).

**The index is [`docs/README.md`](docs/README.md)**: every document the repository owns, with the
question it answers, the question it **refuses**, and its audience — and the rule for placing a new
paragraph, which is the same map read backwards.

A number written `#NNNN` in a code comment is an issue or pull request in the tracker the project used
before it was public. That tracker is not open, and the comment says what matters without it.

## Contributing

See [CONTRIBUTING](CONTRIBUTING.md). `make check` is the gate CI runs; besides Go it needs Python 3 and
Node 18 or later. To report a vulnerability, see [SECURITY](SECURITY.md).

## License

This project is licensed under the MIT License, see [LICENSE](LICENSE). The binary links only code
under MIT, BSD, Apache-2.0 and CC0 licenses, with GPL and dual-licensed engines explicitly excluded
from the core. `tools/go.mod` pins the development tools, which are never linked into it, among them
golangci-lint (GPL-3.0). The Pebble ACME test server (MPL-2.0) is deliberately not pinned there: `make
tls-acme-live` needs it installed separately.

## Support

Join our [community on Slack](http://slack.osaas.io/) where you can post any questions regarding any of our open source projects. Eyevinn's consulting business can also offer you:

- Further development of this component
- Customization and integration of this component into your platform
- Support and maintenance agreement

Contact [sales@eyevinn.se](mailto:sales@eyevinn.se) if you are interested.

## About Eyevinn Technology

[Eyevinn Technology](https://www.eyevinntechnology.se) helps companies in the TV, media, and entertainment sectors optimize costs and boost profitability through enhanced media solutions.
We are independent in a way that we are not commercially tied to any platform or technology vendor. As our way to innovate and push the industry forward, we develop proof-of-concepts and tools. We share things we have learned and code as open-source.

With Eyevinn Open Source Cloud we enable to build solutions and applications based on Open Web Services and avoid being locked in with a single web service vendor. Our open-source solutions offer full flexibility with a revenue share model that supports the creators.

Read our blogs and articles here:

- [Developer blogs](https://dev.to/video)
- [Medium](https://eyevinntechnology.medium.com)
- [OSC](https://www.osaas.io)
- [LinkedIn](https://www.linkedin.com/company/eyevinn/)

Want to know more about Eyevinn, contact us at info@eyevinn.se!

---

*The gopher in the logo and favicon is adapted from the Go gopher, created by
[Renée French](https://reneefrench.blogspot.com/) and licensed under
[CC BY 4.0](https://creativecommons.org/licenses/by/4.0/).*
