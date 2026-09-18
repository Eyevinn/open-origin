# fluxpackr

**A pure-Go live origin packager that conditions contribution feeds *once* — onto a wall-clock
grid — and serves DASH, HLS and (later) MoQ from the same bytes.**

> **Status: Milestone 3 — more ways in, and the node carries many channels.**
> M1's pipe underneath: an MPEG-TS feed goes in — over UDP unicast, UDP multicast or RTP in M1, and
> over SRT, Enhanced RTMP v2 or DASH-IF CMAF-Ingest since M3 — and standards-clean DASH and HLS come
> out of one shared segment set — pre-encoded ABR ladders with no transcode, encoder restarts and resolution
> changes survived mid-stream by real players, a DVR window that spills to disk and survives
> `SIGKILL`, fuzzed hostile-input demux, and packager-level SLIs — validated against GPAC, Apple's
> `mediastreamvalidator`, hls.js, dash.js and Safari, and a two-hour soak.
>
> **M2 adds the always-on channel:** a real input-loss detector (loss timeout, hysteresis, per-track
> partial loss, max-filler), seamless live↔filler switchover on the same grid under one shared init
> segment, cold start on slate for a channel that declares its format, a partial-GOP policy applied at
> every segment completion, and filler that is never archived and is regenerated on read — **AVC video
> plus AAC silence only**. HEVC slate and Dolby silence arrived in M3; AV1 slate was deferred past
> it (`docs/internal/reuse-risks.md` R-2). **And it makes the node legible:** `/readyz`
> that follows the channels' state, a bearer-guarded control listener that refuses to bind wide
> without a token, an operator page with a hardened preview decoder, service and programme
> information from SDT/EIT, a tested alert-rules file with the runbook that argues every threshold, a
> restart that reproduces the grid, and a graceful drain.
>
> **M3 adds the ways in.** SRT in both directions (listener and caller, routed by `streamid`, its
> passphrase the admission rule the protocol actually has), Enhanced RTMP v2 (routed by app and
> stream key, with a republish policy that defaults to keeping the incumbent), and DASH-IF
> CMAF-Ingest Interface 1 — the one transport that carries its own timeline, so `cmaf-ingest-tfdt`
> is an anchor a second node fed the same bytes reproduces exactly. All three are node-level
> **doors** rather than per-channel ports, and all three are behind one shared limiter with three
> bounds an operator sets. The two that carry a declared codec refuse one they cannot package at the
> door rather than mid-channel: AV1 and VP9 by name over Enhanced RTMP, an init segment with no
> packageable track over CMAF-Ingest. SRT carries a transport stream, so its codecs are the demux's
> business and not the door's.
> Beside them: hot/standby input redundancy on any transport, a frame rate fitted over a window
> rather than read off two steps (which is what a 29.97 fps millisecond-timestamped publisher needs),
> a clock-skew correction with a drift alarm argued from its own slope, HDR signalling, and
> cost-priced admission for a node carrying many channels.
>
> Verified twice over. The two epic records —
> [`docs/internal/m2-verification.md`](docs/internal/m2-verification.md) and
> [`docs/internal/m2-operability-verification.md`](docs/internal/m2-operability-verification.md) —
> hold every success criterion with its verdict: GPAC over all three GOP policies,
> `mediastreamvalidator` clean over live→filler→live transits and over a channel that has only ever
> served slate, the gates green at each epic tip. The seven always-on scenarios were then run **by
> hand**, with a person watching hls.js, dash.js and Safari, which found the defects the green suite
> could not see (#70–#73, #75) and the two the closing pass then read out of its own logs (#79,
> #27); all are fixed. The one row still open in the record is the automated browser lane, where
> hls.js froze on 2 of 9 live→filler→live transits before #70 and has not been re-measured since.
> **Listed on the M2 roadmap line and not shipped:** Clear Key (DRM-5), deferred to M4 to land
> beside CPIX and cbcs. Config editing in the operator page — MON-3's second half — was on that
> list too and landed in M3, over MON-9's transaction (#143, #144). The HLS
> authoring-spec items OUT-10 (`EXT-X-INDEPENDENT-SEGMENTS`, `LANGUAGE`) and OUT-11 (negotiated gzip
> on manifests) were owed from M2 and landed in M3, as #87 and #88. What M2 leaves open is on the M3
> milestone.
> Not yet built: AV1 slate (deferred past M3 — `hiav1` is still unpublished, re-verified 2026-09-09),
> AV1 and VP9 *ingest* (refused by name at the eRTMP door, for the same reason), SMPTE 2022-1/-7 FEC
> and hot/hot hitless merge (ING-7), DRM (M4), ads, subtitles, low latency, FAST, multi-node HA, MoQ. **HEVC slate arrived in M3, and every generated HEVC picture carries a
> Time Code SEI** stating its grid position, so a monitoring probe reads a frame-accurate timecode
> off a filled position rather than off the burnt-in clock (GEN-6). **AVC slate carries no
> picture-timing SEI**: H.264 keeps the clock in `pic_timing` behind a VUI flag the live encoder
> either promised or did not — and a filled segment shares the encoder's own parameter sets, so the
> promise cannot be added here — while no tagged hi264 release builds the message either.
> [`docs/user-guide.md`](docs/user-guide.md) states the exact scope, including the known rough edges.
>
> The design that governs it: [`REQUIREMENTS.md`](REQUIREMENTS.md) (the specification),
> [`CONTEXT.md`](CONTEXT.md) (the ubiquitous language),
> [`docs/system-architecture.md`](docs/system-architecture.md) (the architecture study) and 14 accepted
> ADRs ([`docs/adr/`](docs/adr/)). The full document map is [at the end of this page](#the-documents).

---

## Quickstart

A clean clone needs the Go toolchain and nothing else — linters and the CUE binary are pinned as tool
dependencies in `go.mod`, and `make check` is the only build path (so a release build is reproducible
locally by definition). For a live channel you also want `ffmpeg` for the test feed.

**Start the feed first.** A channel has a 10-second start deadline, and a node started before media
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
make check                                   # build · test · lint · the pkg/api gates
./fluxpackr version                          # version, commit, build date (from the build's own metadata)
./fluxpackr serve -config examples/single-track.cue
ffplay 'http://127.0.0.1:8081/channels/demo/hls/index.m3u8'
```

A node binds **two** listeners, and the split is structural rather than conventional (SEC-1):

| | Default bind | Serves |
|---|---|---|
| **control** | `127.0.0.1:8080` | `/healthz`, `/readyz`, `/metrics`, `/api/streams`, `/api/config`, `POST /api/config/validate` |
| **public delivery** | `:8081` | `/channels/{ch}/dash/manifest.mpd` · `…/dash/timeline.mpd` · `…/hls/index.m3u8` · `…/hls/{track}.m3u8` · `…/{configID}/{track}/init-{v}.mp4` · `…/{number}.m4s` · `…/time/{time}.m4s` |

```sh
curl localhost:8080/readyz
curl -s localhost:8080/api/streams | jq
curl -s localhost:8081/channels/demo/dash/manifest.mpd
curl -i localhost:8081/metrics      # 404 — /metrics is never on the public port
```

`SIGHUP` re-reads the file, validates the whole document, and reconciles the running channels per
channel — an invalid edit changes nothing and a valid edit to one channel does not touch the others.
`SIGTERM` fails readiness first, then drains within `listeners.drainTimeout` — open responses
finish, and each channel completes the segment it was writing before it stops.

Every configuration in [`examples/`](examples/) is a working document with its own commentary, and all
of them are loaded by the test suite so a schema change that breaks one breaks the build:

| File | Shows |
|---|---|
| [`minimal.cue`](examples/minimal.cue) | the standalone profile — every field is also a default |
| [`single-track.cue`](examples/single-track.cue) | one channel, one input, video + audio — the quickstart above |
| [`abr-ladder.cue`](examples/abr-ladder.cue) | three pre-encoded inputs packaged into one ABR ladder |
| [`multicast.cue`](examples/multicast.cue) | the same channel contributed over UDP multicast (group address + `interface`) |
| [`contribution-doors.cue`](examples/contribution-doors.cue) | the three contribution transports side by side — SRT, Enhanced RTMP v2 and CMAF-Ingest, each on its own door with its own routing key and the shared limiter's bounds |
| [`redundant-inputs.cue`](examples/redundant-inputs.cue) | hot/standby input redundancy: two feeds, one channel, a failover that is a decision rather than a connection setup |
| [`dvr-spill.cue`](examples/dvr-spill.cue) | a ten-minute DVR window with the disk spill tier |
| [`filler.cue`](examples/filler.cue) | the always-on channel: loss timeout, hysteresis, max-filler, slate appearance, GOP policy |
| [`cold-start.cue`](examples/cold-start.cue) | a channel that declares its format and goes on air on slate before its first ingest — run it with no feed |
| [`three-channels.cue`](examples/three-channels.cue) | supervised channels, template unification, and `SIGHUP` reconfiguring one channel in isolation |
| [`capacity-limited.cue`](examples/capacity-limited.cue) | admission refusing the excess at capacity |
| [`view-node.cue`](examples/view-node.cue) | a `view`-role node that admits no channels (ADR-0013) |
| [`ha-profile.cue`](examples/ha-profile.cue) | the HA profile: accepted, inert, and warned about (HA-1) |

[`docs/user-guide.md`](docs/user-guide.md) is the long form: configuration, watching the stream in a
real browser, and the eight-scenario cookbook (ABR, restarts, resolution change, DVR seek, input
loss, corruption, multicast) with what each scenario should look like by hand.

## The idea

Most packagers are built as a pipeline that produces *streams*. fluxpackr is built around a much
stronger claim: **if every segment's position in time is decided by arithmetic instead of by state,
then almost everything expensive downstream becomes free.**

Segment *N* covers presentation time `[d·N, d·(N+1))` since the Unix epoch. That single rule means

> **wall-clock time = segment number = storage key = MoQ group ID.**

They are literally the same number. So a restart recomputes the grid instead of recovering it. Two
nodes fed the same feed produce byte-identical output with no coordination. An EPG entry *is* a
segment range, so catch-up needs no per-segment database rows — the database stores the **timeline**
(a handful of events per channel per hour), never the segments. Manifests become pure functions of
`(grid, timeline, interval)`.

The second load-bearing idea: one normative internal format — **Conditioned CMAF** — chunked
CMAF/fMP4 laid on that grid, GOP/IDR/timestamp-aligned across renditions, optionally encrypted at
rest. Live ingest, VOD ingest and FAST assembly are all *producers* of it. DASH, HLS and MoQ are
*views* over it, sharing one byte buffer. "Repackage on the fly" therefore means manifest-level work
only — never remuxing.

```mermaid
flowchart LR
  subgraph IN["Contribution — treated as hostile input"]
    A1["MPEG-2 TS over UDP<br/>incl. multicast"]
    A2["RTP"]
    A3["SRT"]
    A4["Enhanced RTMP v2"]
    A5["DASH-IF CMAF-Ingest"]
  end

  C["<b>Condition once</b><br/>demux · anchor PTS to grid<br/>ABR ladder, no transcode<br/>slate · captions · SCTE-35<br/>encrypt-on-write"]
  S["<b>Conditioned CMAF</b><br/>one shared byte set<br/>keyed by grid position"]

  A1 --> C
  A2 --> C
  A3 --> C
  A4 --> C
  A5 --> C
  C --> S

  S --> D["DASH<br/>MPD · LL-DASH · SGAI"]
  S --> H["HLS<br/>LL-HLS · Interstitials"]
  S --> M["MoQ<br/>MSF/CMSF · LOCMAF"]

  classDef core fill:#1f6feb,color:#ffffff,stroke:#1f6feb,stroke-width:2px
  classDef store fill:#dbe9ff,color:#0b1b33,stroke:#1f6feb,stroke-width:2px
  classDef out fill:#eef4ff,color:#0b1b33,stroke:#8ab4f8
  classDef src fill:#f6f8fa,color:#0b1b33,stroke:#8c959f
  class C core
  class S store
  class D,H,M out
  class A1,A2,A3,A4,A5 src
  style IN fill:#fbfcfd,stroke:#c9d1d9,color:#57606a
```

## The grid, drawn

A channel is a sequence of **Configurations** (packaging identity: framerate, segment duration,
track set, codec, init) and, inside each, **Intervals** (a real-content span held together by one
timing anchor and one at-rest key), with **filler spans** in between. The grid never breaks, and
`availabilityStartTime` never moves — not across encoder restarts, not across node restarts, not
across key rotation.

```
                ──── one dense, continuous grid within a Configuration ────▶

 segment N   …│ 4711 │ 4712 │ 4713 │ 4714 │ 4715 │ 4716 │ 4717 │ 4718 │…
              ├──────┴──────┴──────┼──────┴──────┼──────┴──────┴──────┤
 content      │   Interval 1       │  filler     │   Interval 2       │
              │   anchor A, KID k1 │  (slate)    │   anchor B, KID k1 │
              └────────────────────┴─────────────┴────────────────────┘
                 encoder running      input lost      encoder restarted

 storage key   channel/{configID}/{track}/4711 …  ← the same number as the grid position
 timeline DB   3 rows describe all of the above   ← never one row per segment
 archive       real content only — filler is a function of the Configuration, regenerated on demand
```

- **input lost** → slate on the same grid, sharing the live init segment: the player splices with
  no re-initialization, and the live timeline stays unbroken.
- **encoder restarted** → the timestamps broke, so fluxpackr *re-anchors* into a new Interval. Same
  Configuration, same grid, same `availabilityStartTime`; the store's strictly-monotonic segment
  numbering makes overlap structurally impossible.
- **format actually changed** → a new Configuration, a new grid, a new storage namespace — while the
  old one keeps serving for one time-shift window.

That is the whole trick, and it is why the following stop being features and start being
consequences: **stateless restart**, **byte-identical multi-node output**, **idempotent archive
writes**, **EPG-addressed catch-up and start-over**, **live-to-VOD harvest**, **common-copy nPVR**,
and **FAST channels that consume zero media-plane resources**.

## What it's built to do

The capability set the architecture is designed around, across all milestones — the
[user guide](docs/user-guide.md) states exactly what is delivered today, and the
[roadmap below](#where-its-going) says when the rest lands.

**Ingest, assumed hostile.** MPEG-2 TS over UDP/multicast and RTP, SRT, Enhanced RTMP v2,
DASH-IF CMAF-Ingest; MoQT later. Every length field bounds-checked, a fuzz target per parser —
**discovered** by `make fuzz-targets` rather than listed, so a new one joins the matrix by existing —
and a `recover()` boundary per channel. A malformed packet must not panic the
process and must not amplify memory. The three **connection-oriented** doors are additionally behind
one shared limiter with three bounds an operator sets — connections per door, connection attempts per
source per minute, and bytes per second per connection before the demux — each refusal counted under
a named reason, and each bound off until it is set, because declaring a door must not be a way to
break it. The connectionless transports have no such door to bound: on UDP and RTP there is no
handshake to refuse and no connection to hold.

**ABR without transcoding.** N pre-encoded renditions of one piece of content — optionally arriving as
*separate* input streams — are packaged into one coherent ladder. Cross-rendition GOP/IDR/timestamp
alignment is *verified* at ingest and alarmed on mismatch. Transcoding exists only as an optional,
supervised subprocess plugin, never as the path to ABR.

**Unified DASH + HLS from one segment set**, including LL-DASH and LL-HLS parts, multi-audio and
multi-language, HDR/colour signaling, tiled-JPEG thumbnails and trick-play, teletext and DVB-sub
(OCR behind a plugin), and CTA-608/708 captions from AVC/HEVC SEI or AV1 metadata OBUs.
The colour signalling in that list is shipped: every HLS variant states `VIDEO-RANGE`, a video
AdaptationSet whose bitstream described its colour carries the CICP triplet, and every video init
carries a `colr` box beside the `mdcv` and `clli` an HDR stream declares. The
[user guide](docs/user-guide.md#colour-in-the-manifests-and-what-you-cannot-configure) says where
each value comes from and why one colour volume per channel is the assumption. An HDR channel meant
for Apple clients needs a companion SDR *channel*: on the SDR display measured, Safari refused to
decode PQ rather than tone-mapping it, so an HDR-only channel shows those viewers a decode error
instead of a picture. That is two channels from two encodes, routed client-side, and not a mixed
ladder; the guide's
[HDR for Apple clients](docs/user-guide.md#hdr-for-apple-clients-a-companion-sdr-channel) has the
measurement.

**Never off air.** A real input-loss detector (timeout, hysteresis, partial-loss handling,
max-filler) switches seamlessly to generated slate — hi264 or hi265 video plus AAC, AC-3 or E-AC-3
silence, matching the live parameter sets so the player splices without re-initialization. (`hiav1`
is the AV1 generator in that design and is not published, so an AV1 channel is not filled at all; see
the note under "Why pure Go".) Discontinuities
are *classified*, not merely detected: conceal in-segment, re-anchor into a new Interval, start a
new Configuration, or absorb inband — each with one defined response.

**DRM that fails closed.** cenc and cbcs with CPIX/SPEKE key exchange, PSSH and multi-DRM
signaling, deterministic IVs, key rotation and clear-lead. An encrypted channel never serves
cleartext; if key material is unavailable it stops and alarms. Optional encryption at rest, with
on-the-fly **transcryption** at delivery — a crypto-payload swap that reuses the existing subsample
layout, so per-tenant, per-recording and cross-scheme keys never cost a second copy of the media.

**Ads, properly.** SCTE-35 decode with the correct 2023r1 taxonomy (Placement Opportunity is not
Advertisement), wrap-aware GOP-snapped cue points, SGAI for **both** DASH (Alternative-MPD Replace)
and HLS (Interstitials), VAST/VMAP, plus blackout and program-boundary enforcement.

**Operable by design.** One supervised multi-channel service — not one process per input — with
per-channel isolation, admission control, CUE-validated transactional config, control-plane
isolation and auth, graceful drain, and packager-level SLIs. The primary liveness signal is
`segment_freshness_seconds` per track, because request histograms show green while a channel is
silently dead on slate.

## System overview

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
| **Standalone / appliance** | one binary, no external infra | multi-channel live origin, RAM ring + local spill, in-process timeline |
| **HA cluster** | same binary + Postgres + object store | per-channel leader/follower, byte-identical output, shared 24 h+ window, stateless view fleet |

The single-node profile is not a different architecture — it is Architecture B with local backends
and the archive tier simply not registered.

**High availability without split-brain** ([ADR-0003](docs/adr/0003-multi-node-ha-leader-follower.md)).
All nodes serve live active/active behind a CDN; exactly one leader writes the archive, holding a
Postgres lease with a monotonic fencing term that the archive checks on every write. The leader
publishes a per-interval **Timing lock** — framerate, grid anchor, audio-frame mapping — and
followers adopt it *verbatim* rather than estimating independently. That, plus deterministic
coalescing and deterministic IVs, makes cross-node output byte-identical by construction, and it is
a **release gate in CI**, not an aspiration.

## Why pure Go, and why build it

The decisive fact from the [landscape analysis](docs/landscape.md): the entire output path that
matters here — chunked CMAF, **cenc *and* cbcs**, unified DASH+HLS, multi-rendition ABR, SGAI,
low latency — is already pure Go in the Eyevinn stack (`mp4ff`, `dash-mpd`, `hls-m3u8`, `hi264`), and
cbcs on the DASH path is precisely where ffmpeg and GStreamer fall short. Ingest is covered by
importable Go libraries that MediaMTX already proves at scale. (`hi265` published as **v0.5.0** on
2026-08-25, so HEVC slate and HEVC thumbnail intra-decode are pure Go too. The AV1 slate generator
`hiav1` is still **not** published — re-verified 2026-09-09 — so AV1 slate was deferred past M3, and
the supervised ffmpeg subprocess that was to stand in for it (TRANS-2/OPS-2) was deferred with it:
an AV1 channel today is `DEGRADED` during an outage rather than filled by any path. See
[`docs/internal/reuse-risks.md`](docs/internal/reuse-risks.md) R-2.)

So: **one static binary, no cgo in the core**, permissive licenses throughout (cgo paths for SRT,
GStreamer and Tesseract stay behind build tags). Shaka Packager, GPAC and ffmpeg are used in exactly
three roles — reference designs, CI conformance oracles, and optional supervised plugin backends —
never as core runtime dependencies.

And what no external engine gives you is the list of things that actually decide whether an origin
survives production: the wall-clock timing anchor and re-anchor logic, the segment-store
concurrency model (single-writer/many-reader, partial-readable for LL), hostile-input hardening,
fail-closed CPIX DRM, native slate, DASH SGAI with SCTE-35→break mapping and blackout enforcement,
and a single supervised multi-channel operational shell.

## Where it's going

| | Milestone | Delivers |
|---|---|---|
| ✅ | **M0** — Skeleton & contracts | interfaces designed against the *full* downstream set, not happy-path frozen |
| ✅ | **M1** — End-to-end pipe | UDP/RTP TS → conformant unified DASH+HLS on the grid, pre-encoded ABR ladder, anchor/re-anchor, fuzzed demux, SLIs — validated per [`docs/internal/m1-verification.md`](docs/internal/m1-verification.md) |
| ✅ | **M2** — Resilience & operability | seamless live↔filler, input-loss detection, partial-GOP policy, hardened thumbnails, read-only UI behind auth, readiness, alerting and runbook, graceful drain — validated per [`docs/internal/m2-verification.md`](docs/internal/m2-verification.md) and [`docs/internal/m2-operability-verification.md`](docs/internal/m2-operability-verification.md); Clear Key (DRM-5) and OUT-10/OUT-11 carried forward |
| | **M3** — More ingest & HDR | SRT, eRTMP, CMAF-Ingest, input redundancy, HEVC slate (AV1 deferred past M3, R-2), HDR signaling, multi-channel hub — the codecs/HDR epic is validated per [`docs/internal/m3-codecs-hdr-verification.md`](docs/internal/m3-codecs-hdr-verification.md), the node-at-scale epic (cost-priced admission, config editing over a transaction, TLS on the control listener) per [`docs/internal/m3-node-at-scale-verification.md`](docs/internal/m3-node-at-scale-verification.md), and the contribution epic (the three doors, hot/standby redundancy, the fitted frame rate, the clock-skew correction) per [`docs/internal/m3-contribution-verification.md`](docs/internal/m3-contribution-verification.md) |
| | **M4** — DRM | cbcs+cenc via CPIX, fail-closed as a *gating* requirement, deterministic IVs, transcryption round-trip in CI |
| | **HA** — Multi-node | leader/follower, Timing lock, failover backfill, **byte-identity release gate** |
| | **M5–M7** — Ads, subtitles, LL, FAST | SGAI for DASH+HLS, teletext/DVB-sub/CTA-608, LL-DASH/LL-HLS, FAST virtual channels |
| | **M8–M10** — Closeout & future | supply chain & SBOM, transcoding plugin, MoQ I/O |

Deliberate non-goals: transcoding as the path to ABR, per-user private media copies, one process per
input, and per-segment database rows.

## The documents

Start with [`CONTEXT.md`](CONTEXT.md) for the vocabulary, the [user guide](docs/user-guide.md) to
run it, and the [developer guide](docs/developer-guide.md) to change it — then
[ADR-0001](docs/adr/0001-architecture-b-target.md) and
[ADR-0004](docs/adr/0004-channel-intervals.md) for the two decisions everything else hangs off.

**Guides**

| File | What it is |
|---|---|
| [`docs/user-guide.md`](docs/user-guide.md) | running and operating the binary: quickstart, configuration, the always-on channel, the sixteen-scenario cookbook, the metrics to alert on, what a restart costs a deploy, the test lanes |
| [`docs/developer-guide.md`](docs/developer-guide.md) | contributing: a code-level walk of the pipeline, where the rules come from, the `pkg/api` contract layer, which gate to run when, the pinned tool versions, the test conventions, a debugging playbook, and the mechanisms the user guide points at |
| [`docs/runbook.md`](docs/runbook.md) | alerting: every alarmable condition with its expression, its threshold and the argument for that number; the three traps that make a naively written rule silently wrong; the SLOs with their windows and error budgets; and the conditions this milestone cannot yet fire. The rules themselves are [`deploy/alerts.yaml`](deploy/alerts.yaml) |

**Design authority**

| File | What it is |
|---|---|
| [`REQUIREMENTS.md`](REQUIREMENTS.md) | the full specification — ~200 numbered, prioritized requirements with reuse mapping, NFRs, module layout and roadmap |
| [`CONTEXT.md`](CONTEXT.md) | the ubiquitous language: Conditioned CMAF, wall-clock grid, Configuration, Interval, filler span, timing anchor/lock |
| [`docs/system-architecture.md`](docs/system-architecture.md) | the four-architecture study — 24/7 + events + retrieval + VOD/FAST, storage that does not choke on deletion, DRM placement, what MoQ changes |
| [`docs/adr/`](docs/adr/) | 14 accepted decisions — target architecture, anchoring & active/active, HA, Configurations/Intervals, at-rest keys, FAST, recordings, discontinuities, storage tiers, thumbnails, config management, multi-input, topology, AV1 |
| [`docs/landscape.md`](docs/landscape.md) | build-vs-reuse: Shaka, GPAC, ffmpeg, GStreamer, MediaMTX, the Eyevinn stack |
| [`docs/internal/reuse-risks.md`](docs/internal/reuse-risks.md) | the cited sources that cannot be obtained, what each costs, and what would close it (`hi265` closed on 2026-08-25; `dash24_7`'s M2 rows closed on 2026-09-02 by having been built) |
| [`docs/internal/efp-ingest-study.md`](docs/internal/efp-ingest-study.md) | a study, not a decision: what Eyevinn/strom's EFP egress puts on the wire, which fluxpackr seams already fit it, and the two questions strom has to answer before an M3 EFP input is costed |

**Contracts — generated, never hand-edited**

| File | What it is |
|---|---|
| [`docs/internal/interface-freeze.md`](docs/internal/interface-freeze.md) | every `pkg/api` type, its stability posture, and the requirements it was designed against (`make generate`; `make api-freeze` fails when stale) |

**Testing & verification**

| File | What it is |
|---|---|
| [`docs/internal/m1-verification.md`](docs/internal/m1-verification.md) | the verification document every later record builds on: the fifteen verification methods, how to run every lane, the M1 status and open findings, and the protocol for reviewing the M1 pull request |
| [`docs/internal/m2-verification.md`](docs/internal/m2-verification.md) | the always-on channel's record: M2's success criteria one row each with their verdicts, the mutations run, the open findings, the by-hand verification of 2026-09-06 and 07, and the pass that closed the milestone |
| [`docs/internal/m2-operability-verification.md`](docs/internal/m2-operability-verification.md) | the operability epic's record in two parts: NFR-13 and SEC-1 closed by assertion, then the epic-wide pass — the eleven criteria, the mutation-discipline register, the MON-3/MON-10 conflict, and what is open at the close of M2 |
| [`docs/internal/ffmpeg-references.md`](docs/internal/ffmpeg-references.md) | every feed command, the committed captures' derivations, and the fixture diversity matrix |
| [`docs/internal/scenario-walkthrough-record.md`](docs/internal/scenario-walkthrough-record.md) | the by-hand walkthrough of the eight-scenario cookbook, with measured outcomes, findings, and coverage gaps |

**Tool docs** live beside the tools: [`hack/tsfeed/`](hack/tsfeed/README.md) (the corruption
feeder), [`hack/player/`](hack/player/README.md) (the browser player harness),
[`hack/macos/`](hack/macos/README.md) (the composed macOS verification lane),
[`hack/live/`](hack/live/README.md) (live-scenario templates),
[`hack/inspect/`](hack/inspect/README.md) (MP4 box dumps), and
[`internal/channel/testdata/`](internal/channel/testdata/README.md) (the committed captures' two
layouts).

---

*An [Eyevinn](https://www.eyevinntechnology.se/) project. License: TBD — the intended dependency
stack is MIT/BSD/Apache-2.0 throughout, with GPL and dual-licensed engines explicitly excluded from
the core.*
