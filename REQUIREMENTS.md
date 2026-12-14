# open-origin — REQUIREMENTS.md

## Vision & Scope

open-origin is a greenfield, pure-Go live origin packager (Eyevinn) that ingests contribution feeds (MPEG-2 TS over RTP, plain UDP including multicast, SRT, enhanced RTMP, and DASH-IF CMAF-Ingest; MoQT later), demuxes elementary streams, and packages them once as chunked CMAF/fMP4 to serve **both** live DASH and HLS from a single shared segment set, with CENC/CBCS encryption and multi-DRM signaling, SCTE-35→SGAI ad insertion for DASH and HLS, teletext extraction and DVB-subtitle OCR (pluggable), hi264/hi265/hiav1-generated slate/filler for input-loss resilience, FAST/VAST channel assembly from clips, and an operational web UI (thumbnails, SDT channel info, Prometheus, slog, chi). It packages **multiple pre-encoded renditions** of one piece of content into a coherent ABR ladder with no transcode (transcode is an optional extension, not the path to ABR). The output side is built natively on the existing Eyevinn library stack (mp4ff, dash-mpd, hls-m3u8, hi264/hi265/hiav1); ingest leans on in-house/community Go libs (Eyevinn/gosrt, gortmplib, Comcast/gots for TS demux, in-house RTP); external C engines (ffmpeg, GPAC, Shaka) are used only as references/conformance oracles and optional pluggable transcode/fallback backends. The product is a single supervised multi-channel Go service, not one-process-per-input.

open-origin treats all contribution input as hostile and is operated as an always-on origin: hostile-input hardening, per-channel resilience, and packager-level observability (segment freshness, channel state, drift) are foundational requirements, not later features.

**Deployment profiles & multi-node HA.** open-origin runs as a single-node multi-channel service and — when a PostgreSQL database is configured — as a **multi-node high-availability cluster**. Multi-node HA is a **delivered goal** (`docs/adr/0003`), not merely an affordance: nodes serve live active/active behind a CDN, and one **leader** writes the shared archive while **followers** stay byte-aligned as hot standbys (leader/follower via a Postgres lease + fencing token). Cross-node **byte-identical** output is achieved by the leader establishing and publishing a per-interval **Timing lock** that followers adopt verbatim, together with deterministic segment coalescing (and, when at-rest encryption is enabled, deterministic IVs — TIME-1, TIME-8, DRM-9). Byte-identity is **conditional on a deterministic timing anchor** (`docs/adr/0002`): guaranteed for deterministically-anchored inputs (CMAF-Ingest `tfdt` / TEMI / SMPTE timecode) and otherwise via the leader-published lock; a node without a configured database runs standalone. The full system architecture (target: **Architecture B**, `docs/adr/0001`) is analysed in `docs/system-architecture.md`.

**Explicit affordance (documented seams, not delivered features):** open-origin is designed to be the conditioning core of a larger archive-and-retrieval system (durable 24 h+ window, EPG-driven catch-up/start-over, live-to-VOD harvest, common-copy nPVR, FAST virtual channels, MoQ FETCH), analyzed in `docs/system-architecture.md`. The seams that make that possible without rework ARE requirements (ARC-1..4, DRM-12/13): a tiered `SegmentStore` with idempotent grid-keyed writes and coarse time-based eviction, externalized timeline events (the channel's **configurations, intervals, filler spans, and per-interval key periods** — `docs/adr/0004`, `docs/adr/0005`) sufficient to regenerate any manifest over any stored interval, stateless view generation, and (optional) at-rest encryption — transcryption-ready, under a per-interval key kept in the Postgres database initially and a vault such as OpenBao later. The retrieval model is **common-copy**: media bytes are stored once and shared; per-recording/per-user key separation is done by on-the-fly transcryption at delivery; per-user private copies are explicitly out of scope. The retrieval services themselves (archive backends, view services over a durable archive, harvester, transcryptor, scheduler) are separate components, not open-origin features; the origin itself serves programme views over its own window, in-process (ARC-4, OUT-12).

## Glossary (project-specific only)

> The **canonical** ubiquitous-language glossary is `CONTEXT.md`; architecture rationale is in
> `docs/adr/`. The entries below are kept in sync with it.

- **Channel**: a logical live stream identity. One channel = one or more ingest bindings (a primary feed plus optional redundant feeds and/or multiple pre-encoded renditions) → N renditions → DASH+HLS+future-MoQ outputs, all on one shared wall-clock grid.
- **Rendition**: one encoded quality/variant of one piece of content (e.g. 1080p60 @ 6 Mbps). A channel's renditions form one ABR ladder; they MUST be GOP/IDR/timestamp aligned (PKG-6).
- **Slate/Filler**: synthetic CMAF content (hi264/hi265/hiav1 video + silent AAC) emitted on the same segment grid when live input is absent or degraded, produced by the pluggable `SlateGenerator` (ADR-0014).
- **Seamless switchover**: live and filler share the same init segment, timescale, and segment numbering, so a player splices without re-initialization (dash24_7 model).
- **Wall-clock grid**: segment N covers presentation time `[d·N, d·(N+1))` from the Unix epoch; a constant `$Number$` SegmentTemplate with immutable `availabilityStartTime`. The grid is **per-Configuration** — `d`/framerate come from the active Configuration, numbering is continuous within a Configuration (incl. across filler), and a Configuration change starts a new grid. Wall-clock time = segment number = storage key = MoQ group ID. Enables stateless restart and byte-identical multi-node (ADR-0002/0004).
- **Timing anchor**: the map from an **Interval's** inbound media PTS onto the wall-clock grid, established when the interval starts and re-established after each outage/encoder-restart, without changing `availabilityStartTime`. Derived by snapping a GOP-start IDR's NTP-wall-clock arrival to the grid (ADR-0002), never by counting IDRs (TIME-8).
- **SGAI**: Server-Guided Ad Insertion — origin signals a break + a resolution URL; the player fetches/stitches. DASH: Alternative-MPD Replace (`urn:mpeg:dash:event:alternativeMPD:replace:2025`). HLS: `EXT-X-DATERANGE CLASS="com.apple.hls.interstitial"` + `X-ASSET-LIST`.
- **Fail-closed (DRM)**: an encrypted channel never serves cleartext; if key material is unavailable it stops/serves marked-unavailable slate and alarms (DRM-10).
- **Segment freshness**: `now − end-time of last published segment` for a channel; the primary liveness SLI (MON-11).
- **MSF/CMSF**: MoQ media mapping (Catalog + object format). MSF = JSON catalog + MoQ publish/subscribe; CMSF = CMAF chunks carried in MoQ objects. They are a Catalog+ObjectFormat pair, not two separate shipping formats.
- **LOCMAF**: Low-Overhead CMAF (v0.2, IETF draft-einarsson-moq-locmaf) — delta-encoded moof for MoQ; carried as an alternate track alongside CMAF.
- **Format adoption**: accepting a *clean, announced* mid-stream configuration change (codec/parameter-set) by minting a new **Configuration** (`configID` namespace, subsuming the old `v{n}/`) while the prior one keeps serving for one time-shift window. Distinct from an *un-announced discontinuity* (DEMUX-10).
- **Timeline event**: a typed, timestamped per-channel record (**Configuration** open, **Interval** open/close + anchor, **filler span**, per-interval key period, discontinuity/re-anchor, SCTE-35 break/program/blackout, channel state) sufficient — together with grid config and init segments — to regenerate any manifest over any stored interval (ARC-3). The timeline stores these, never per-segment rows.
- **Transcryption**: decrypting a segment with its archived key and re-encrypting with a target key (new KID, or cbcs→cenc) reusing the existing subsample/protect-range layout — crypto payload swap only, no re-packaging or bitstream parsing (DRM-12).
- **Harvest-by-copy**: retention beyond the sliding window is a copy-out to an asset store; the window itself is evicted purely by time — never refcounted or pinned (ARC-2). Harvest **elides filler spans** so a VOD asset is real content with dead air removed.
- **Configuration** (`configID`): the packaging identity of a channel — framerate, GOP/segment duration, track set, codec, init — and the per-config grid it defines. A new Configuration begins on any change that cannot be absorbed inband (framerate/duration, track add/remove, init-requiring codec change). `configID` is the versioned storage namespace. See `CONTEXT.md`, `docs/adr/0004`.
- **Interval** (`intervalID`): a contiguous span under one Configuration held together by a single timing anchor and at-rest key; a new interval begins on a timestamp discontinuity (encoder restart), a Configuration change, or an at-rest key rotation. Carries start/stop times; timeline metadata, not part of the storage key (ADR-0004/0005).
- **Filler span**: a span of a channel served by the slate generator rather than by an ingest — typically the outage between two Intervals of one Configuration, but **not only that**: a span also **precedes the first Interval** of a channel that opened before its first ingest (GEN-5), and an outage that outlives the Configuration it began under is recorded as **one span per Configuration**, because a span carries the `configID` it is regenerable from (GEN-8). A span is open while **any** declared track is filled, so it covers partial loss (`DEGRADED`) as well as whole loss (`FILLER`) — materialised as slate (hi264/hi265/hiav1 + silent AAC) on the continuous grid in live, elided when harvested to VOD. Distinct from a sub-segment glitch (concealed in-segment, GEN-8): a concealed position holds real media and is archived, a filler span holds none and is regenerated from the Configuration (ARC-2).
- **AnchorSource**: how an Interval's timing anchor is derived — `CMAFIngestTfdt | HlsProgramDateTime | Temi | SmpteTimecode(+refDate) | CoordinatedExternal | ArrivalTime`. Deterministic sources give byte-identical multi-node output; `ArrivalTime` does not (ADR-0002).

---

## Functional Requirements

### Ingest (ING)

| ID | Pri | Requirement | Maps to |
|----|-----|-------------|---------|
| ING-1 | P0 | Ingest MPEG-2 TS over **plain UDP** (unicast). Read datagrams (7×188 B), expose a byte stream to the demuxer. All length fields bounds-checked; no panic on malformed input (see ING-12). | Comcast/gots; in-house RTP |
| ING-2 | P0 | Ingest MPEG-2 TS over **RTP** (PT=33 MP2T, 90 kHz clock per **RFC 3551**; RFC 2250 historical). Strip the 12-byte fixed RTP header **in-house** (RTP is simple — no pion dependency), use RTP sequence numbers for loss/reorder detection before TS demux. | in-house RTP + Comcast/gots |
| ING-3 | P0 | **Multicast** UDP/RTP: IGMP join on a configurable interface (`golang.org/x/net/ipv4`), SO_REUSEPORT (go-reuseport). Optional source allowlist (SSM / ACL) — anyone on the segment can inject (see ING-12). | x/net/ipv4 |
| ING-4 | P1 | **SRT** listener (and caller) ingest: configurable latency, AES passphrase, `streamid` routing, TSBPD/TLPKTDROP; live-CC profile. `streamid` validated; connection rate-limit + optional allowlist. | **Eyevinn/gosrt** (default, pure-Go); haivision/srtgo behind build tag |
| ING-5 | P1 | **Enhanced RTMP (E-RTMP v2)** ingest: multitrack, FourCC signaling. Video HEVC/AV1/VP9/AVC. Audio: AAC always; the **extended audio codec set (Opus/FLAC/AC-3/E-AC-3) is gated on what the chosen library actually demuxes AND what PKG can package** — do not advertise an ingest codec open-origin cannot carry into a CMAF audio track (settled 2026-09-09; see the ING-5 note under this table). | **bluenviron/gortmplib + mediacommon** (legacy yutopp/go-rtmp only as reference) |
| ING-6 | P1 | Per-source **jitter buffer / reorder window** with bounded latency; surface arrival timestamps separately from media decode times (carried in `MediaUnit`, MEDIA-1). | new (dash24_7 RTMP unwrap pattern) |
| ING-7 | P2 | RTP loss handling beyond reorder: gap reporting metrics; optional **SMPTE 2022-1/-7 FEC** module (no Go lib exists — build in-house above the in-house RTP layer). SMPTE 2022-7 hitless merge is also the recommended **input-redundancy** mechanism (see ING-13). | new |
| ING-8 | P1 | Pluggable **IngestSource interface** so all transports normalize into one internal media model (publisher → bounded per-consumer queues, MediaMTX fan-out pattern). Must expose an **Events/error channel** (connection loss/reconnect/republish/discontinuity), not only a startup error (MEDIA-2). | new (MediaMTX architecture) |
| ING-9 | P3 | **MoQT input** (subscribe from a MoQ relay; reverse of moqlivemock publisher). | moqlivemock/moqtransport |
| ING-10 | P2 | RTSP ingest (optional) via gortsplib if a deployment requires it. | bluenviron/gortsplib |
| ING-11 | P0 | **Backpressure & loss policy, ingest→demux edge**: bounded reorder/jitter window; on overflow, **drop-with-gap-accounting is permitted** (this edge is loss-tolerant) and increments a dropped-unit counter. Never blocks ingest read indefinitely. | new (keystone of NFR-3) |
| ING-12 | P0 | **Hostile-input hardening**: all ingest/demux paths treat input as adversarial — bounded allocations on every length field (PMT `section_length`, PES lengths, descriptor loops), guard against CC-counter bombs / PID floods / PES-length lies; per-source packet/connection rate limits; SRT `streamid` and RTP/multicast source validation. A malformed packet MUST NOT panic the process (per-channel recover boundary, NFR-4) and MUST NOT amplify memory. CI fuzzes PMT/PES/RTP/SRT/eRTMP depacketizers (continuous, native Go fuzzing). The local takeover hand-off peer is trusted (a 0600 socket under `-segdir`, the same user), so its length-prefixed reads are not capped. | new |
| ING-13 | P1 | **Input redundancy**: a channel MAY bind ≥2 sources (hot/standby or hot/hot) for one piece of content with automatic failover on loss/degradation, no segment-grid disruption. SMPTE 2022-7 seamless hitless merge (ING-7) is the preferred hot/hot mode; hot/standby uses the input-loss detector (GEN-7). | new |
| ING-14 | P1 | **DASH-IF CMAF-Ingest** source (Interface 1: POST of fragmented CMAF): accept an already-segmented, already-timelined feed. The encoder owns the timeline, so `tfdt` is inherited verbatim → a **deterministic (Tier-1) timing anchor** with no framerate estimation and no IDR-alignment work; the cleanest path to byte-identical multi-node (ADR-0002). All boxes bounds-checked as hostile input (ING-12). | new (DASH-IF Live Media Ingest) |
| ING-15 | P1 | **HLS pull** (`hls-pull`): the node fetches an origin's HLS media playlists and CMAF segments (RFC 8216) on the input's behalf, the one input it pulls rather than is pushed. It binds each declared track to a rendition by URI substring, and takes every declared video track whose rendition is at or under an optional `maxBandwidth` and every declared audio track in their `AUDIO` group, and feeds the decode path the CMAF-Ingest door uses (ING-14). Requests go only to the master playlist's host or a host or leading-dot domain in `allowHosts`, and a redirected master's renditions resolve against the URL it was read from (#2357). On the `hls-program-date-time` anchor a segment's position is its `tfdt` shifted by the playlist's `EXT-X-PROGRAM-DATE-TIME`, or for a segment listed with none by the nearest stamped segment's before it in the same read plus the `EXTINF`s between (#2360), a **deterministic (Tier-1) timing anchor** (ADR-0002, ADR-0015). Playlists and segments are hostile input (ING-12). | Eyevinn/hls-m3u8 v0.6.5; Eyevinn/mp4ff v0.59.0 |
| ING-16 | P1 | **UDP receive-buffer read-back**: a `udp` or `rtp` input asks for a 4 MiB receive buffer at bind and reads back what the kernel granted, on a socket it bound and on one it inherited from a takeover. A grant below the ask is logged once per input, `udp receive buffer smaller than requested`, with `requested_bytes`, `granted_bytes` and `sysctl=net.core.rmem_max`, and the granted bytes are exported as `open_origin_ingest_udp_receive_buffer_bytes{channel,input}`. Both carry the figure as the kernel reports it, which on Linux is double what it took, so the comparison halves it there; a full grant logs nothing. The node reports what the host refused and does not raise it (user, 2026-11-18). Built (#2266). | new (restart-without-loss) |

#### Where the build departs from an ING row

Nine rows above read as supported where the build deliberately does something
else. None of them is a defect: each is a design choice or a library fact the
row does not reflect, and until #291 each was recorded only in code comments and
in `docs/internal/`, which records deviations and does not legislate them. A
note says what the row says, what is built, and where that is decided. The row
itself is left as written. The ING-15 note is of another kind: that row is built
(the input and its first read, #1248; the per-segment PDT placement and its
refusals, #1249 as #1314 made it stateless), and its note says what the row's
design decided that the row does not say, and where.

**ING-3.** The row names go-reuseport for SO_REUSEPORT. The build sets
SO_REUSEADDR and SO_REUSEPORT itself, with two `setsockopt` calls through
`golang.org/x/sys/unix`; the IGMP join, its interface and the SSM allowlist are
as the row says. Decided in `setReusePort` (`internal/ingest/reuseport_unix.go`):
a module whose whole content is one function is a larger supply chain than its
code.

**ING-4.** The row names Eyevinn/gosrt, with haivision/srtgo behind a build
tag, and lists TSBPD, TLPKTDROP and the live-CC profile among what the ingest
sets. The build uses `datarhei/gosrt` v0.13.0, and has no srtgo path and no
build tag. TSBPD, TLPKTDROP and live congestion control are not settings either:
gosrt's `Config.Validate` forces them on every `Listen` and `Dial`, so `latency`
is the only SRT timing number an operator sets. Decided in `go.mod`, with the
library surface pinned by `internal/ingest/srtfloor_test.go` and the name
corrected in `docs/internal/reuse-risks.md` R-4. The Reuse Matrix's SRT row and
NFR-9's srtgo clause describe the same unbuilt path.

**ING-5.** The row asks for multitrack, AV1 and VP9 video, and an extended
audio set gated on what the library demuxes and PKG packages. The build binds
one video and one audio track per publish: a second track of a kind is refused
as `tracks`, and of a multitrack sequence start only track 0 is read. Video is
AVC or HEVC and audio is AAC or AC-3. AV1, VP9, Opus and FLAC are refused by
name as `unsupported-codec` on air, at the track gate. Only a publisher that
declares its FourCCs in the connect command's `fourCcList` is refused earlier,
at connect: ffmpeg 9.0.1 publishing over flv declares none, so its publishes are
refused on air. E-AC-3 cannot arrive, because gortmplib v1.0.2 has no codec for
it. Decided in
`refusedFourCCs` and `ertmpProducer.bind` (`internal/ingest/ertmp.go`), under
the 2026-09-09 M3 decision recorded in
`docs/internal/archive/m3-contribution-verification.md` ("Deviations from
`REQUIREMENTS.md`"). That decision is where the row's codec question is settled.

**ING-6.** The row asks for a per-source jitter buffer with bounded latency. The
build has one reorder window, on RTP only: 16 datagrams per session, released
when the gap closes or the window fills, with no timer, so its bound is a packet
count and not a time. Plain UDP has no sequence number and no window. SRT's
reordering is gosrt's TSBPD, bounded by the input's `latency`. Enhanced RTMP and
CMAF-Ingest rely on TCP's ordering and hold none. Arrival time is carried apart
from media time as `MediaUnit.ArrivalTS`, as the row asks. Decided on
`rtpReader` (`internal/ingest/rtp.go`) and `defaultWindow`
(`internal/ingest/reorder.go`), with the no-window posture stated on `udpReader`
(`udp.go`) and in the header of `srt.go`.

**ING-8.** The row asks for bounded per-consumer queues on the MediaMTX fan-out
pattern, and an Events channel that reports discontinuity. The build has one
consumer and no fan-out: each input's branch forwards to the composite over an
unbuffered channel, and the composite forwards to the channel over another. The
`api.IngestSource` seam and its `Events()` channel are as the row says, but a
discontinuity travels on the media as `MediaUnit.Discontinuity` and is not an
event kind. Decided in `Composite` and `newBranch`
(`internal/ingest/composite.go`) and in the frozen `SourceEventKind` set
(`pkg/api/ingest.go`).

**ING-11.** The row says the ingest read never blocks indefinitely. The
drop-with-gap-accounting half is built: the RTP window, and SRT's TLPKTDROP
counted from gosrt's statistics. The never-blocks half is not. A branch reads,
demuxes and forwards in one goroutine and blocks on the forward, because NFR-3
makes demux→packager must-not-drop; a stalled packager therefore stalls the
socket read, and on a datagram transport what the kernel then drops is not
counted. Decided in `branch.produce` and `merge`
(`internal/ingest/composite.go`).

**ING-12.** The row asks for per-source packet and connection rate limits, RTP
and multicast source validation, fuzzing of the SRT depacketizer, and a guard
against CC-counter bombs. Rate limits exist only at the three doors (SRT,
Enhanced RTMP, CMAF-Ingest), through the shared `Limiter`; a UDP or RTP input
has none. Source validation is `allowSources`, checked on every datagram of a
UDP or RTP input, unicast or multicast, and on a multicast group also the SSM
join (#826); it stops a mistaken or scanning sender, not a spoofing one. The
SRT depacketizer is gosrt's, and the SRT fuzz target covers only the `streamid`
parser. There is no dedicated CC-bomb guard; continuity state is one entry per
PID, so the 13-bit PID space bounds it. Decided in `internal/ingest/limits.go`,
`checkAddresses` (`internal/config/load.go`), `sourceAllowlist`
(`internal/ingest/udp.go`) and `FuzzParseStreamID`
(`internal/ingest/srt_test.go`); the continuity state is `Session.continuity`
(`internal/demux/session.go`).

**ING-13.** The row asks for failover on loss or degradation, and allows
hot/hot. The build fails over when a leg is without input, because the
transport reports it lost or its gap outlives the channel's loss timeout, and on
nothing that degrades a leg while it still delivers. Redundancy is hot/standby
only: `role` is `active` or `standby`, and neither hot/hot nor the SMPTE 2022-7
merge (ING-7) is built. Decided in `arbiter.reassess`
(`internal/ingest/redundancy.go`) and `Detector.Down`
(`internal/loss/detector.go`); the hot/standby scope is recorded in
`docs/internal/archive/m3-contribution-verification.md` ("What this epic leaves open").

**ING-14.** The row has `tfdt` inherited verbatim and no IDR-alignment work. The
build inherits the anchor only on a channel that declares `anchorSource:
"cmaf-ingest-tfdt"`; the default, `arrival-time`, anchors a CMAF-Ingest channel
on arrival like any other. On the inherited anchor the door does alignment work
the row says is not needed: it refuses a video fragment whose boundary is not a
multiple of the segment duration (`off-grid`) or whose first sample is not a
sync sample (`not-sync-start`), because on that path nothing downstream checks
either. Decided in the `anchorSource` default
(`internal/config/schema/channel.cue`) and in the header of
`internal/ingest/cmafingest.go`. ADR-0002's 2026-10-23 addendum adds a second
condition on byte identity, a track whose sample step is not constant in its own
timescale; it is documented and not fixed.

**ING-15.** The row has a pulled input on a deterministic anchor. Its design
(ADR-0015) adds what the row does not say. The `hls-program-date-time` anchor
is valid only on a channel whose inputs are all `hls-pull` (PRD F5), and it
requires a declared media format, as `cmaf-ingest-tfdt` does; an `hls-pull`
input is refused under `cmaf-ingest-tfdt` and admitted under `arrival-time`,
which gives up determinism (#1247) and leaves an unwritten `segmentDuration` to the source's
`EXTINF` at the first read, refusing unequal ones (`extinf-unequal`, #2362). On
`hls-program-date-time` the source sets the segment
length: `segmentDuration` defaults to the source's, read at the first playlist
read and written into the resolved configuration before the digest is taken, and
a declared value that does not divide it is refused then (PRD F6a, the "Known
constraint"; #1246). Media follows PDT and nothing re-anchors; each segment is
placed by its own PDT, with no offset carried between segments but the one
audio takes from its video (an audio segment is moved by its session's latest
video move, #2354), and a PDT off
the grid and a PDT missing with no stamp before it in the read are refused (PRD F6–F8, #1314,
#2360). `allowHosts` reaches every
request and every redirect hop (#1246); an entry with one leading dot, `.example.com`, admits
that domain's subdomains and not the domain itself, and a master's renditions resolve against the
URL it was read from after its redirects (RFC 3986 §5.1.3, #2357). The live edge is joined at the newest
listed segment, but an audio track's first join in a session is at its video's first placed
position, or the earliest one it can still fetch before its deadline, so both start together (#2354, #2536), and reloads follow the bridge's pacing, not RFC 8216's whole
target duration (PRD F9, #1265). Idle is per track, bounded at three target
durations, and the input is lost only when every track is idle (#1246, #1271).
`hls-pull` carries no programme data (#1246); its now/next and Programmes are the
channel's planned schedule's, as on every ingest (DEMUX-12, MON-5; #1294, #1295). Not in
scope: DASH pull, `EXT-X-KEY`, LL-HLS parts, the source's I-frame playlists, and
ING-13 failover across two `hls-pull` inputs (PRD, Out of Scope), so a channel
takes at most one (user, 2026-10-26, #1379). Decided in
ADR-0015 and ADR-0002's 2026-10-21 addendum, from PRD `hls-cmaf-bridge` (epic
#1242), its Constraints and F4–F11, and the decisions on #1246 and #1247.

### Demux & Elementary Streams (DEMUX)

| ID | Pri | Requirement | Maps to |
|----|-----|-------------|---------|
| DEMUX-1 | P0 | Parse **PAT/PMT/PES**; reconstruct elementary streams; validate continuity counters; capture RAI/random-access flags; honor **PCR `discontinuity_indicator`** in the adaptation field (feeds DEMUX-10). | mp2ts-tools `ElStream`/`PESData`; go-astits |
| DEMUX-2 | P0 | **Codec detection** by stream_type refined by descriptors: AVC 0x1b, HEVC 0x24, AAC 0x0f, MP2 0x03 (MPEG-1)/0x04 (MPEG-2), AC-3 (DVB desc 0x6a), **E-AC-3 (stream_type 0x87 / DVB desc 0x7a)**, SCTE-35 0x86, teletext (desc 0x56), DVB-sub (desc 0x59), SMPTE-2038 (desc 0xc4). **AC-4** detection added (in scope, PKG-1). **AV1 over TS is P2/best-effort** (ADR-0014): the AOM TS mapping (stream_type 0x06 + `AV01` registration descriptor) is rare in real contribution and its exact descriptor layout MUST be re-verified at coding time — eRTMP (ING-5) and CMAF-Ingest (ING-14) are the realistic AV1 ingest paths. | mp2ts-tools `codec.go` |
| DEMUX-3 | P0 | **Parameter-set extraction & tracking** (SPS/PPS for AVC; VPS/SPS/PPS/SEI for HEVC; the **sequence header OBU** for AV1) via hex-digest state machines; feed CMAF init descriptors; flag a paramset change in `MediaUnit` (MEDIA-1) so PKG/TIME can choose inband (avc3/hev1) carriage or trigger format adoption (TIME-6). **AV1 (ADR-0014):** the sequence header is normally repeated inband before each key frame — so the inband/out-of-band *choice* does not exist; only a change in the `av1C` **numeric** fields (profile/level/tier/bit depth/chroma) is init-defining and starts a new Configuration. | mp2ts-tools `AvcPS`/`HevcPS` + mp4ff `avc`/`hevc`/`av1.ParseSequenceHeader` |
| DEMUX-4 | P0 | **PCR/PTS/DTS** handling in 90 kHz (33-bit wrap) and 27 MHz (PCR) domains; wrap-aware diff math; PCR-derived bitrate. Wrap handling MUST be consistent with the long-running 64-bit `tfdt.baseMediaDecodeTime` on the 240000 grid (TIME-3) and with wrap-aware SCTE-35 splice PTS (AD-2). | mp2ts-tools `SignedPTSDiff`/`PCRBitrate` |
| DEMUX-5 | P0 | **Audio frame parsing** (ADTS/AAC, MP2, AC-3/E-AC-3 sync detection) for frame-exact A/V alignment and drift-free segmentation. | mp2ts-tools `AudioFramer` |
| DEMUX-6 | P1 | **SDT** service-information extraction (service ID, service name, provider) for the monitoring UI. | go-astits `SDTData` |
| DEMUX-7 | P0 | **SCTE-35 section extraction** from the cue PID (registration `CUEI`); deliver raw `splice_info_section` to the ad subsystem. | mp2ts-tools / Comcast scte35-go |
| DEMUX-8 | P1 | Detect & route **teletext PES** (EN 300 472) and **DVB-sub PES** (EN 300 743) to the subtitle subsystem. | mp2ts-tools descriptors |
| DEMUX-9 | P1 | **CTA-608/708 caption extraction from the video ES** (formerly written **CEA**-608/708 — the CEA renamed itself CTA in 2015; identical specs. This document uses the CTA spelling throughout, the two exceptions being legacy library API names and the normative `cea-` manifest tokens of SUB-9). Payload is `user_data_registered_itu_t_t35` — in AVC/HEVC an **SEI**, in AV1 an **ITU-T T.35 metadata OBU** — the common live-caption path; carry into the cue model (SUB-2) and CMAF, and signal (SUB-9). The `cc_data()` payload is **identical across the three codecs** — only the envelope differs — so AV1 is an envelope switch, not a second decoder (ADR-0014). Distinct from VANC passthrough (DEMUX-11). | mp4ff `sei.CTA608*` (renamed from `CEA608*` in v0.55.0) / `av1.ExtractCTA608`; mp2ts-tools SEI hooks |
| DEMUX-10 | P0 | **Discontinuity detection & classification** (ADR-0008): detect PCR `discontinuity_indicator`, PMT version change / PID remap, resolution/framerate/codec change, and **PTS discontinuity (distinct from 33-bit wrap)**, and **classify** into exactly one response — **conceal in-segment** (glitch/partial-GOP, GEN-8) · **re-anchor → new Interval, same `configID`** (timing broke, incl. a timestamp-step discrepancy too big for drift) · **new Configuration** (init/framerate/track-set change) · **inband-absorbed** (avc3/hev1 paramset). **Frame-rate is detected from the inter-frame timestamp step** (small fluctuation → constant rate/drift TIME-5; big discrepancy same rate → re-anchor; step settles at a new rate → new Configuration). **Confirm before you boundary** (corroborate + sustain N frames; never boundary a lone anomaly). Boundaries **truncate at the change** (the trailing segment takes GEN-8's `gopPolicy` answer: concealed to the grid boundary under `pad` and `splice`, short under `short`, dropped when nothing was laid in it; ADR-0008's 2026-11-18 note), except a **track added** to a Configuration with video, whose boundary opens at the video's next random-access point that opens a position (ADR-0008, #1878). In practice a format change is **interruption-wrapped** (loss → FILLER in old-config slate → new Configuration on resume); a clean announced switch (TIME-6 / CMAF-Ingest) is the exception. Signal: HLS `EXT-X-DISCONTINUITY` (+ bump sequence); DASH new Period / `presentationTimeOffset`. Thresholds live in the Timing lock (HA-deterministic). | new |
| DEMUX-11 | P2 | **SMPTE-2038 / VANC passthrough** (OP-47 teletext DID/SDID 0x43/0x02; CTA-608/708 in VANC) for SDI-over-IP cases. | mp2ts-tools `smpte2038.go` |
| DEMUX-12 | P2 | **Programme schedule (now/next)** for programme-level EPG (titles, start/duration), read from a channel's external XMLTV file or, without one, generated hourly; surfaced in UI/API (MON-5), mapped to FAST programme metadata (AD-9), and recorded on the timeline (ARC-3) as **EPG Programmes**, one row per Programme, stamped with its start (the row's instant) and appended when the channel first has it on air or, with `-segdir`, replayed from the channel's programme journal when the channel reopens after a restart — the unit recording rules target (ARC-5/ADR-0007). In-band EIT is not an EPG source (decision, user, 2026-10-22; epic #1291). | internal/schedule (XMLTV) |
| DEMUX-13 | P2 | **HDR / colour signaling carriage**: parse VUI colour primaries/transfer/matrix and HDR static metadata — **SEI** for AVC/HEVC (mastering-display `mdcv`, content-light `clli`), **`MetadataTypeHDRMDCV`/`HDRCLL` metadata OBUs** for AV1 (AV1 has no SEI; ADR-0014); produce CMAF `colr`/`mdcv`/`clli` boxes and feed manifest signaling (PKG-13). Mandatory correctness path for HEVC/AV1 channels. | mp4ff colr/mdcv/clli, `av1.MetadataOBU`; new SEI parse |
| DEMUX-14 | P2 | **Loudness & AFD passthrough** (EBU R128 / ITU-R BS.1770 metadata passthrough or measurement; Active-Format-Description / aspect-ratio) for broadcast correctness. | new |

#### Where the build departs from a DEMUX row

The same rule as the ING and TIME notes: a note says what the row says, what is
built, and where that is decided, and the row is left as written.

**DEMUX-10 (confirm before you boundary).** The row asks for a boundary to be
corroborated and sustained for N frames, and ADR-0008's Debounce section asks the
same of a reconfiguration. The build does so for a timestamp break and not for a
parameter-set change. Under out-of-band carriage the sets are in the init, so a
parameter-set epoch is definitive the instant it is seen and is a boundary at
once, whatever the debounce (`classify`, `internal/timing/classify.go:54-57`;
`TestAParamsetEpochShortCircuitsDebounce`, `internal/timing/classify_test.go:231`).
The cost is that a corrupted SPS costs two boundaries when the damaged set still
builds an init: the damaged set, then the intact one returning
(`docs/user-guide.md` section 3, "Trying the awkward moments by hand", the
"Corrupted input" row). A set that cannot be used costs none. An SPS that does not
parse is refused by the demuxer before the stage sees it (`errMalformedSPS`,
`internal/demux/es/sps.go:61`). A set that parses but cannot be packaged is refused by the
sink: the Configuration in force stays and the track is quarantined until an epoch that
can be packaged arrives; the test's set is an AAC configuration
(`TestAnUnpackageableFormatEpochDoesNotRestartOrReplaceTheConfiguration`,
`internal/channel/reconfigure_test.go:271`). `internal/demux/doc.go` states the
departure. Accepted by decision on 2026-10-15 in #1065, and dated in ADR-0008.

**DEMUX-10 (the classification policy).** ADR-0008 says the thresholds are
published in the Timing lock "so followers match". They are published, as
`ConfigurationOpened.Classification` (`pkg/api/timeline.go:489`), and no follower
adopts them: each node builds its policy from its own channel config
(`classificationPolicy`, `internal/channel/stages.go:781`). Two nodes with
different thresholds classify the same input differently. Left until HA, recorded
in #982.

**DEMUX-10 (a frame-rate change with no step).** The row asks for a frame-rate
change to be detected. The build detects one that arrives as a jump past the drift
tolerance whose resumed run steps at another broadcast rate (`VerdictRerated`,
`internal/timing/classify.go`; `TestARunThatSettledAtANewRateOpensAConfiguration`,
`internal/timing/rate_test.go:130`), and one that arrives as a parameter-set epoch. A
change with neither is not detected: the declared rate wins. Deferred by decision on
2026-10-16 in epic #1060 (row 14); add it when a feed is seen changing rate that way.

**DEMUX-10 (a track-set change).** The row makes a track-set change a new
Configuration. The track set is the declared set. A declared track that was absent
at a degraded start and arrives later is adopted as one new Configuration
(`reconfigureIfChanged`, `internal/channel/sink.go:1586-1630`;
`TestADeclaredTrackThatArrivesAfterADegradedStartOpensOneConfiguration`,
`internal/channel/timingpins_test.go:114`). A declared rendition that stops
mid-stream leaves the set alone and the channel DEGRADED
(`TestARenditionLostMidStreamDegradesAndRecovers`,
`internal/channel/ladder_test.go:531`). Structural slot-filling is ADR-0006's, and
missing data is ADR-0012's, and both stand. Accepted by decision on 2026-10-15 in
#1065. The adopting Configuration opens at the video's next random-access point that
opens a position, not at the added track's first unit; that track's units before it are dropped and counted on
the sink edge (ADR-0008's #1878 amendment, decided on 2026-11-12;
`TestATrackAddedByAnAudioUnitOpensAtTheVideosNextRandomAccessPoint`,
`internal/channel/trackadd_test.go`).

**DEMUX-10 (the step thresholds).** The row's "big discrepancy" is, on
`arrival-time`: a frame more than half a frame of the grid's rate off
the lattice is a step, early or late (`Grid.WithinHalfFrame`,
`internal/timing/grid.go:169`; epic #1254, decisions 10, 19 and 20); an offset under
half a frame that persists into the one frame judged is a jump (decisions 11, 13 and
25); frames missing while the next sits on the lattice are a gap, never a step
(decision 19). Every other threshold the stage judges a timestamp break by, and its
source, is ADR-0008's input-contract addendum (2026-10-28, #1260).

### Internal Media Model (MEDIA)

| ID | Pri | Requirement | Maps to |
|----|-----|-------------|---------|
| MEDIA-1 | P1 | Define **`MediaUnit`** (in `pkg/api`) as the single normalized type shared by IngestSource, demux, packager, gen, and Transcoder: `{TrackID, Payload (PES/frame), PTS, DTS, ArrivalTS, RAI/random-access flag, Discontinuity flag, ParamSetChange flag}`. Five interfaces depend on it; freeze its shape in M0/M1. | new |
| MEDIA-2 | P1 | **Runtime event channel** on IngestSource (`Events()` or an error channel alongside the `MediaUnit` stream) reporting connection loss / reconnect / republish / source-switch / discontinuity, so GEN-7 filler switchover, ING-13 redundancy failover, and metrics (MON-11) are driven by real signals, not just `Start()` returning an error. | new |
| MEDIA-3 | P1 | **Multi-rendition / multi-track / multi-input binding model**: a channel groups N video renditions + M audio tracks + K subtitle tracks under one wall-clock grid, with per-track language/role/codec/bandwidth metadata feeding DASH AdaptationSets and HLS rendition groups. Inputs may be **multiple separate streams** — e.g. one TS stream per video bitrate — each bound (in the ChannelConfig) to its rendition(s)/track(s), distinct from redundant feeds (ING-13); separate inputs must be cross-aligned (PKG-6, ADR-0012). | new |
| MEDIA-4 | P0 | **Configuration & Interval model** (ADR-0004): a channel is a sequence of **Configurations** (`configID` = framerate, GOP/`d`, track set, codec, init — the per-config grid + storage namespace) and, within each, **Intervals** (`intervalID` = a real-content span with one timing anchor + at-rest key) plus **filler spans**. Every produced segment is tagged with its `{configID, intervalID}`; configuration/interval/filler boundaries are `TimelineEvent`s (ARC-3). New Configuration on a framerate/track-set/codec-init change; new Interval on a timestamp discontinuity (encoder restart) or an at-rest key rotation. | new (ADR-0004/0005) |

### Timing Model (TIME)

| ID | Pri | Requirement | Maps to |
|----|-----|-------------|---------|
| TIME-1 | P0 | **Wall-clock segment grid (per Configuration)**: within a Configuration, segment N covers presentation time `[d·N, d·(N+1))`; constant `$Number$` SegmentTemplate; **immutable `availabilityStartTime`** (never changes across re-anchors, restarts, key rotation, or new configurations). `d`/framerate belong to the Configuration; numbering is continuous within a Configuration (incl. across filler) and a **new Configuration starts a new grid** (ADR-0004). Grid position = storage key `channel/{configID}/{track}/$Number$` = MoQ group ID. | **dash24_7 `internal/segmenter/timing.go`** (lift + extend) |
| TIME-2 | P0 | **Video timescale = 240000** giving integer frame durations for 24/25/30/50/60 and the ×1001 fractional rates. **Clarification:** 240000 is the *video* timescale only. **Audio keeps its own 48000 timescale** in the init segment; one AAC frame (1024 samples @48k) = 5120 video ticks (240000/48000=5), which is integer, but audio segment boundaries still do not divide evenly onto the video grid — hence the documented per-segment audio-duration variance in TIME-4. 240000 buys integer *video* frame durations, not exact audio-grid alignment. | dash24_7 Timing |
| TIME-3 | P0 | **Exact rational framerate + framerate lock**: exact rational math (e.g. 60000/1001), no float accumulation. **Estimate and lock the framerate** when input timing is unreliable (RTMP's ms timescale can't represent fractional rates or 48 kHz audio without drift); regenerate exact timestamps from the locked rate; operator config overrides. **`tfdt.baseMediaDecodeTime` = the segment's grid presentation start `d·N`** (not a decode-time sum); signed v1 composition offsets — or a constant edit-list displacement — land the first picture at `d·N`, no per-frame edit list. Sample-duration accumulation stays 64-bit, monotonic, never wraps. CMAF-Ingest timing is inherited verbatim (incl. a constant elst); for TS/RTMP open-origin authors it. | dash24_7; mp4ff tfdt |
| TIME-4 | P0 | **Audio/video alignment policy (deterministic)**: audio segment N starts at the first audio frame ≥ the video segment start; per-segment audio-duration variance documented (AAC 1024 samples = 21.333 ms @48k). Because audio codecs have **no natural segment boundaries**, the mapping MUST be **deterministic** so all HA nodes pick the same frame: first-frame-≥-boundary under the locked audio sample clock, with a **constant edit-list displacement** absorbing the sub-frame offset so the stored audio `tfdt` is a deterministic function of the grid. Formula in the **audio (48000) timescale**. **HE-AAC/SBR out of MVP scope** (SBR → 2048 samples/frame); if added later, account for the doubled frame. | dash24_7 `AudioSegmentStartSample` |
| TIME-5 | P1 | **Drift / VFR handling**: detect fast/slow input clock from the **inter-frame timestamp step**; **small fluctuations → treat as constant frame-rate**: the encoder's clock is let lead or lag at any rate, no content is dropped or padded for drift (#560), and the skew is reported (runbook A16); a **too-large discrepancy → re-anchor (new Interval, same `configID`)** is **refused**: a clock past ±1000 ppm (#169) and a clock whose accumulated offset passes one segment duration `d` (#609) are no longer re-anchored, and a fast clock is not stopped at the pacer's 30 s lead cap but re-anchored there, on the gap its refused media leaves (`cause="timeline"`), after half a segment of refusals, skipping about 30 s of the programme every 30 s of lead, a defect tracked as #1045, while a slow one loses positions' tails past the `2·d` deadline grace (ADR-0008's 2026-10-12 addendum, runbook A16); and a **step settling at a new rate → new Configuration** (ADR-0008). Warn on GOP-length change. | dash24_7 GoPTracker |
| TIME-6 | P1 | **Format adoption / new Configuration** for clean announced changes: a new **`configID`** namespace (subsuming `v{n}/`) + `minimumUpdatePeriod`; the old Configuration served one time-shift window. Pairs with inband paramset carriage (PKG-1) so SPS/PPS changes that *can* be absorbed inband do NOT start a new Configuration — only init-requiring changes (or a track add/remove) do (ADR-0004). | dash24_7 `-adopt` |
| TIME-7 | P2 | Support a separate **MoQ media-time model** (UTC-modulo group IDs, integer ms) reusing the same grid formula. | moqlivemock `moqgroup.go` |
| TIME-8 | P0 | **Timing anchor & re-anchor**: at interval start establish the inbound-PTS → wall-clock-grid map by **snapping a GOP-start IDR's NTP-wall-clock arrival to the grid** (ADR-0002), never by counting IDRs. After anchoring, a keyframe takes the nearest lattice slot: one within half a frame of a boundary opens that boundary's position, and an offset that persists into the frame after it is a jump that opens a new Interval on that keyframe (epic #1254, decisions 10–13); "never by counting IDRs" is about the anchor. Such a judged jump's map pins its keyframe to the position the cut rule placed it in, its nearest slot, so the published anchor instant moves by at most half a frame; every other Interval's map snaps arrival (decision 29). On PCR discontinuity / PTS wrap / **encoder restart**, re-anchor via DEMUX-10 **without changing `availabilityStartTime`** and — because the timestamp sequence cannot be continued — **open a new Interval** (even within the same Configuration). The store enforces strictly-monotonic segment numbers per `{configID, track}` so a re-anchored interval **cannot overlap** the previous one (ADR-0004). Crux of mapping a real drifting/wrapping feed onto the grid; P0 for M1. | new (pairs with TIME-5) |
| TIME-9 | P0 | **Segment/chunk duration policy** (separate from GOP): define target **segment duration**, target **chunk/LL-part duration** (≤333 ms part target, PKG-9), and their relation to GOP length; define behavior when **GOP does not evenly divide** the wall-clock segment (split / pad / re-anchor). GPAC's strict segment-vs-chunk separation is the design reference. | new (GPAC lesson) |
| TIME-10 | P0 | **Production clock model**: grid anchoring and `prft`/ProducerReferenceTime use the **wall clock** (host assumed **NTP-synced**; document the assumption and the failure mode if not); durations/timeouts use **monotonic** time. Tests inject the clock via `?nowMS` (formalize the wall-vs-monotonic split). | new (formalizes NFR-5) |
| TIME-11 | P1 | **The position deadline's instant**: the packager's deadline backstop (`DeadlineGraceSegments`, PKG-5) counts a position's lateness from the wall clock, except on a push channel's `udp` or `rtp` input while datagrams wait unread in a socket's queue: then from the wall clock less the age of the oldest waiting datagram, read from the kernel's arrival stamp (`SO_TIMESTAMP`, Linux and macOS; where the kernel refuses it, from the read instant, with one WARN per input) and never more than `window` − 2·`d` behind the wall clock, so a reader paused for seconds does not give up positions whose media is queued. Once nothing waits it is the wall clock, so a silent sender's positions fall due when they did. It decides when a position is due and when an input has gone silent (the fill, the loss detector, presence's starvation), and nothing else: a push channel's documents are still rendered on the view instant (user, 2026-11-21), and an `hls-program-date-time` channel counts from the origin's live edge (#1342). A resumed arrival-time `hls-pull` channel holds the instant back by its catch-up's lag, with no limit, until its catch-up ends (#2520). Built (#2265). | new (restart-without-loss, option E's clock fix) |

#### Where the build departs from a TIME row

The same rule as the ING notes above: a note says what the row says, what is
built, and where that is decided, and the row is left as written.

**TIME-3.** The row has CMAF-Ingest timing inherited verbatim, a constant elst
included. On the inherited anchor (`anchorSource: "cmaf-ingest-tfdt"`) the
output `tfdt` is the input's, which is `d·N`, but the rest is not carried
through: since #317 units are placed by decode time, the composition offsets
are normalised so each video segment's first picture is presented at its grid
start, and the input's edit list is read and not written into the output init.
An audio track's edit list moves its decode and presentation times earlier by
its `media_time` at the door, on this anchor too (#828).
An encoder whose IDR has a positive offset and no edit list is shown that much
earlier against its audio, with one WARN per track. Decided on 2026-09-24 in
`docs/internal/archive/bframe-grid-2026-09-24.md` (decisions 2 and 3), and stated for an
operator in `docs/user-guide.md` section 5.

The row also has RTMP timestamps regenerated exactly from the locked rate. They
are not regenerated: the eRTMP door keeps the publisher's milliseconds
(`SourceTimescale` 1000) and nothing rewrites them, so a sample's duration is
the measured step between two of them, and a 29.97 fps publish reaches the
`trun` as 33 and 34 ms steps (7920 and 8160 ticks at 240000) rather than 8008.
The cost is stated in `internal/ingest/ertmp.go` ("Milliseconds are the only
timescale that works for both tracks"). Recorded here, not changed, by decision
on 2026-10-14 in #982, from
`docs/internal/archive/audit/requirements-time-demux10-2026-10-13.md` §4.

**TIME-4.** The row has a constant edit-list displacement absorb the sub-frame
offset, so the stored audio `tfdt` is a deterministic function of the grid. No
edit list is written (`InitSegment`, `internal/packager/init.go:112`). Audio
segment N starts at the first frame at or after the video segment start, as the
row says, and its `tfdt` is that frame's own decode time, up to one AAC frame
(1023 ticks, 21 ms at 48 kHz) after `d·N`. It is still a function of the grid and
the locked audio sample clock, so two nodes write the same bytes. A constant edit
list cannot absorb it: the offset is different in every segment (94, 94, 94 and 93
frames over four), and declaring `d·N` flat would break the identity DASH-IF
cross-checks, `tfdt(N+1)` equal to `tfdt(N)` plus the durations between them
(`openSegment`, `internal/packager/fragment.go:1882-1896`;
`TestTheAudioTfdtIsTheFirstSamplesDecodeTime`,
`internal/packager/fragment_test.go:564`; the live identity lane asserts `d·N` on
video only, `internal/live/anchor_live_test.go:57-60`). This reverses nothing: the
2026-09-24 "no `elst`" stands (`docs/internal/archive/bframe-grid-2026-09-24.md`,
decision 2). Trigger: add one when a validator or a player needs the audio `tfdt`
on `d·N`. Decided on 2026-10-15 and recorded here in #1065.

The row also puts audio in the 48000 timescale, and a 44.1 kHz AAC track is
accepted, not refused. It is not resampled: its samples stay at 44100, which its
sample entry and DASH's `audioSamplingRate` state, and its decode times are counted
in 48000, the `mdhd` timescale every audio track is written in and DASH's audio
`@timescale` (`timescaleOn`, `internal/channel/generation.go:520-528`;
`TestA441kHzTrackIsDeclaredInThePackagersTimescale`,
`internal/dash/number_test.go:129`). One of its frames is about 1114.6 such ticks, not a
whole number. It gets no slate: the AAC slate refuses a rate that is not the
track's timescale (`internal/slate/aac.go:99-102`), so on input loss the track is
not filled. The node says so once per track when a Configuration opens, not at the
loss (`slate: no filler for this track`, `Supports`,
`internal/slate/generator.go:208-223`). Decided on #738
(option (b′)) and declared in the A/V-sync lane
(`internal/live/avsync_live_test.go:73`, `:98`). Recorded, not changed, by decision on
2026-11-18 in #2174.

**TIME-5.** The row asks for a fast or slow clock to be detected from the
inter-frame timestamp step. The detection is the skew gauge:
`open_origin_ingest_clock_skew_seconds`, the grid time of each placed unit minus its
arrival (`internal/timing/stage.go:3429-3450`), alarmed by runbook A16. No
estimator returns; the bound and its estimator were removed on 2026-10-12 in #955
(ADR-0008's 2026-10-12 addendum), and `internal/timing/clockskew_test.go` holds the
behaviour as it is. Decided on 2026-10-15 in #1065.

The row's re-anchor is also not built for a fast clock, and what happens in its
place is known and accepted for now: past the pacer's 30 s lead cap the refused
media opens a gap, the stage re-anchors on it (`cause="timeline"`) and skips about
30 s of the programme, every 30 s of lead (`TestAFastClockIsRefusedAtTheLeadBoundAndThenReanchored`,
`internal/timing/skewahead_test.go:65`; `TestTheDefaultLeadBoundRefusesAUnitPastThirtySecondsAndHoldsOneInsideIt`,
`internal/timing/defaultlead_test.go:19`; ADR-0008's 2026-10-14 correction). It is
not a defect to fix now and it is noted as to be solved later (#1045, decided on
2026-10-15). Trigger: A16's ticket, `open_origin_ingest_clock_skew_seconds` past +5 s,
fires on the ahead side for a real source.

The row's "small fluctuations" are, under epic #1254's cut rule, keyframe jitter up to
half a frame, less the jitter a previous jump was anchored on (decisions 12 and 18);
frames missing while the next still sits on the lattice are a gap at any length, and a
frame more than half a frame off it is a step (decision 7 as decision 19 rewords it).
The build departs from the row's "treat as constant frame-rate" for a source whose
timestamps run steadily at a rate off the declared one: each keyframe sits a little
further from its slot than the last, the frame after it as far, and that persisting
offset is a jump (decision 11), so the source opens an Interval at every keyframe and
loses no position. Measured: a capture camera declared 30 fps opens 299 Intervals in 10 minutes and loses
no position (`docs/internal/timing-replay-2026-10-26.md`), and 29.97 fed into a channel
declared 30 opens 299 too (`docs/internal/input-shape-replay-2026-10-27.md`).
Accepted until rate tracking exists, by decision 22 (2026-10-26), the per-keyframe count
by decisions 27 and 35; such a feed stays on air (#1392, 2026-10-26). An encoder clock
drifting against NTP is not this: its timestamps stay on their own lattice and the skew
gauge above reports it (decision 20). The whole input contract is `docs/user-guide.md`
section 5, "Input requirements".

**TIME-6.** The row, and DEMUX-10's "track-set change", start a new Configuration
for a track add or remove. The track set is the declared set, so only a declared
track that was absent at a degraded start does, when it arrives; a rendition lost
mid-stream is DEGRADED and the set stays. See the DEMUX-10 note on a track-set
change. Decided on 2026-10-15 and recorded here in #1065.

**TIME-8.** The row lists a PTS wrap among the causes that re-anchor, while
DEMUX-10 asks for a PTS discontinuity told apart from a 33-bit wrap. The build
does what DEMUX-10 asks: the demuxer reads PTS and DTS on their 33-bit modulus
(`internal/demux/doc.go`), and the timing stage keeps a wrap counter per track,
the one that puts each unit within half a wrap of the newest unit any track
placed: a step that continues the timeline modulo 2^33 is a continuation and
the Interval goes on; a step that does not is still a discontinuity and
re-anchors (`unwrap`, `internal/timing/stage.go`). Decided on 2026-10-14 in #982 and built in #1061.

**TIME-8 (a PCR discontinuity).** The row re-anchors on a PCR discontinuity. The
build re-anchors on one only when the timestamps moved with it. The demuxer
carries the PCR PID's `discontinuity_indicator` on the next unit each declared
track opens (`api.MediaUnit.SignalledDiscontinuity`, `internal/demux/doc.go`).
A signalled unit whose step from its track's last placed unit is one frame
(within half the track's previous step either way, so a step of 1.4 frames is
one) is concealed where it lands, as any flagged unit is, and opens no
Interval; if its offset persists, the Interval opens at the next IDR off its
boundary, the row's jump, not at the step. A signalled step past that is held
and, corroborated, re-anchors (`signalled`, `internal/timing/evidence.go`;
`TestASignalledNextFrameIsConcealedAndADetectedStepIsJudgedByItsIDRs`,
`internal/timing/reanchor_test.go`). Built in #1062; recorded here in #2246.

**TIME-8 (which keyframe re-anchors, and the alignment promised).** The row's jump that
opens a new Interval is read per channel, not per track: only `ReferenceVideo`, the
first video track the channel declares with its inputs in name order (epic #1254,
decision 31), moves the map, on every node and across restarts. Another rendition's
step is judged against the band and, outside it for one segment, refused as missing
data (#1262, decisions of 2026-10-28; ADR-0012's note of that date). The alignment
between renditions is promised per anchor source (decision 4): on `arrival-time` the
band, no more than half a frame early and less than one of the rendition's own frames
late; on `cmaf-ingest-tfdt` and `hls-program-date-time` the encoders' own timestamps,
within twice the NTP error between two encoders and exact from one. Two nodes write the
same bytes for one encoder, and for a ladder from several encoders on the reference
rendition only (the user's decision of 2026-10-28 on #1260; #1452). Stated for an
operator in `docs/user-guide.md` section 5, "Input requirements". A channel may mark one
video track `reference: true` instead, so renaming an input no longer moves the reference;
the loader refuses a second marked track and a marked audio track, the Configuration's row
states the marked one (`ConfigurationOpened.ReferenceVideo`), and marking, moving or
clearing it opens a new Configuration. Unmarked, every row and pick is the first-declared
rule's (the user's decisions of 2026-11-12 on #1664). What reads the row today is a
restart: `api.TimingLock` carries the reference, and a resume under another one is
refused (`Sink.matches`, `internal/channel/generation.go`). The running stage takes its
reference from the channel's config, not from the row (`internal/channel/stages.go`), and
no follower drives a stage from it, since none is built (#2246).

**TIME-9.** The row asks for a defined behaviour when a GOP does not divide the
segment duration, and names split, pad or re-anchor. The build does none of the
three: the grid never bends to the GOP (TIME-1), so such a feed is refused as a
permanent defect, and the channel fails with both numbers in its reason ("GOP
1.92s does not divide segmentDuration 2s") rather than restarting into the same
defect. Decided in `GOPDividesSegment` (`internal/timing/align.go`) and
`internal/channel/defect.go`, stated for an operator in `docs/user-guide.md`
section 1, and recorded here by decision on 2026-10-14 in #982. Kept on
2026-10-27 in #1258 (decision, user, on that issue): a 3 s GOP into a 2 s grid
is refused, on its third keyframe of an unbroken feed (a transport break or a
frame lost between keyframes restarts the measurement, `observeGOP`'s `torn` in
`internal/timing/cadence.go`), and runbook A14 pages, held by
`internal/channel/gopoffgrid_test.go` and the live lane
`TestANonDividingGOPIsRefused` (`internal/live/gop_live_test.go`).

**TIME-10.** The row puts grid anchoring and `prft` on the wall clock. The build stamps
`prft` from the grid: each segment's `prft` pairs the NTP form of `availabilityStartTime`
plus the segment's `tfdt` with that `tfdt` (`producerReference` in
`internal/packager/fragment.go`), never `Clock.Now`, so two nodes that publish
the same segment write the same bytes however far their clocks differ. Grid
anchoring still reads the wall clock (TIME-8), and durations and timeouts
still use monotonic time. Decided on 2026-10-15 in #1064 and recorded here in
#1066.
MON-17's one-way latency (#1663) is a wall-clock reading on two hosts: arrival
less the sender's NTP stamp, so it is only as true as the two clocks agree.

### Packaging — CMAF/fMP4, DASH, HLS (PKG)

| ID | Pri | Requirement | Maps to |
|----|-----|-------------|---------|
| PKG-1 | P0 | **CMAF init segment** per track (ftyp+moov, mvex/trex), codec descriptors `avc1/avc3`, `hvc1/hev1`, **`av01`** (+`av1C`), AAC/AC-3/E-AC-3/**AC-4**, `stpp`/`wvtt`. **Codec-choice policy (reconciled with TIME-6/DEMUX-3):** use `avc1`/`hvc1` (out-of-band paramsets) for the **encrypted/FairPlay/Safari path** where players require it; use `avc3`/`hev1` (inband paramsets) for **resilient live** where mid-stream paramset changes occur. Not a blanket "prefer avc1/hvc1" rule. **AV1 has no such choice** (ADR-0014): `av01` is the only sample entry and `av1C` is always present, while the sequence header repeated inband per key frame provides the resilience `avc3`/`hev1` buys for AVC/HEVC. | **mp4ff** `CreateEmptyInit`/`AddEmptyTrack`/`SetHEVCDescriptor`/`SetAV1Descriptor` |
| PKG-2 | P0 | **Chunked CMAF media segments**: styp + **one moof+mdat per chunk** (never one big moof/segment); per-sample dur/size/flags/cto. | mp4ff `MediaSegment`/`CreateFragment`/`AddFullSamples` |
| PKG-3 | P0 | **Unified output**: emit DASH MPD and HLS multivariant over the **same** CMAF files; identical fixed GOP and timescale across both; the three views (DASH/HLS/MoQ) share one byte buffer in the segment store (OUT-2), never copies. **Cross-protocol track-set (ADR-0006):** HLS keeps a **constant rendition set** — track/ladder variation across configurations is absorbed by a stable **rendition superset** with slot-filling (empty subtitle track / copied audio / missing video bitrate → alias next-lower rendition); DASH multi-period expresses the true set per Period. | mp4ff + dash-mpd + hls-m3u8 |
| PKG-4 | P0 | **DASH dynamic MPD**: `SegmentTemplate $Number$` (P0); `SegmentTimeline $Time$`/`$Number$` (P1); periodic publish, `MinimumUpdatePeriod`, `Profiles` incl. cmaf. A **missing segment** is omitted/gapped in `SegmentTimeline` — the client 404s and falls back to another rendition (ADR-0012). | **dash-mpd** `NewMPD(DYNAMIC_TYPE)`/`SegmentTemplate` |
| PKG-5 | P0 | **HLS**: MediaPlaylist (sliding window of `hlsWindow`, default 15 × `segmentDuration` and at most the channel's `window`, which is the depth the node keeps and the most any manifest may advertise; the image playlist lists the whole `window`, #1018) + MasterPlaylist; `EXT-X-MAP` (CMAF init), `EXT-X-PROGRAM-DATE-TIME`, version auto-calc; audio/subtitle `EXT-X-MEDIA` renditions; **`EXT-X-GAP`** to signal a missing segment so the client falls back to another rendition (ADR-0012) — since GEN-4 the positions it marks are the set `segments_missed_deadline_total` counts, less at most one per track per outage: the position the loss landed in holds real media, and when the backstop completes it short it counts it, and nothing marks it (MON-11). So an outage the filler covered produces no marker and at most one miss per track per outage, often none. | **hls-m3u8** `NewMediaPlaylist`/`SetMap` |
| PKG-6 | P0 | **GOP/IDR alignment across all renditions and across A/V** — including across **separate input streams** (multi-input ABR, ADR-0012): same media-sequence ↔ same wall-clock instant in every variant. At ingest, **verify cross-rendition/cross-input GOP/IDR/timestamp alignment** for pre-encoded ladders (PKG-7) and **alarm/reject on mismatch** (no re-timing — no transcode). | new (encoder/ingest contract) |
| PKG-7 | P0 | **Multi-rendition ABR channel (no transcode)**: package N pre-encoded renditions of one piece of content into **one DASH AdaptationSet** and **one HLS `EXT-X-STREAM-INF` ladder** with `BANDWIDTH`/`AVERAGE-BANDWIDTH`/`CODECS`/`RESOLUTION`/`FRAME-RATE`/`VIDEO-RANGE` (full `av01.…` codec strings for AV1 via mp4ff `av1.CodecString`). ABR is core MVP, not a transcoding extension (TRANS-4 only adds *transcode-generated* ladders). | mp4ff `CreateMultiTrackFragment`; dash-mpd/hls-m3u8 |
| PKG-8 | P1 | **Multi-audio / multi-language**: multiple audio tracks per channel with DASH AdaptationSet `@lang` + `Role` (main/alternate/commentary/dub/description) and HLS `EXT-X-MEDIA TYPE=AUDIO` with `GROUP-ID`/`DEFAULT`/`AUTOSELECT`/`CHANNELS`/`CHARACTERISTICS`; audio-description and dialogue-enhancement signaling. | dash-mpd; hls-m3u8 EXT-X-MEDIA |
| PKG-9 | P1 | **LL-DASH**: `availabilityTimeOffset`, `ServiceDescription` latency target/min/max, `Resync`, `prft` per chunk, HTTP chunked delivery of in-progress segments. | mp4ff `prft`/sidx; dash-mpd ATO/ServiceDescription |
| PKG-10 | P1 | **LL-HLS**: `EXT-X-PART` (≤333 ms, sum to EXTINF to µs), `EXT-X-PRELOAD-HINT`, blocking reload (`_HLS_msn`/`_HLS_part`), `EXT-X-RENDITION-REPORT`, delta updates (`CAN-SKIP-UNTIL`/`EXT-X-SKIP`), ≥1 INDEPENDENT part/sec. Blocking-reload concurrency is bounded by OUT-9. | hls-m3u8 partial-segment + ServerControl |
| PKG-11 | P1 | **sidx** for on-demand/range; **emsg** carriage for inband SCTE-35/events. The same **`sidx`/`mfra`** boxes index a **pack** (a self-describing indexed fMP4) so the archive's packed objects are unpackaged by byte-range with standard boxes and reused as DASH-on-demand / HLS-byterange sources (ADR-0009). **As built (2026-10-30):** of this, only the pack index is built, and only as an `mfra`. A spill pack ends in an `mfra` listing each track fragment's first sync sample: every chunk of audio, the IDR chunks of video. Its `moof_offset` counts from the pack's first byte, since a pack holds no init. A pack carries no `sidx`, because one has to precede fragments that were already served live. Segments carry neither `sidx` nor `emsg` (ADR-0009's 2026-10-30 addendum). | mp4ff `CreateSidx`/`EmsgBox`/`MfraBox` |
| PKG-12 | P2 | **Trick-play** — two distinct mechanisms (ADR-0010): (1) **tiled-JPEG thumbnails** for scrub-bar preview — low-res JPEGs decoded from one video variant's IDRs at a **configurable cadence** (~10 s), **tiled** (configurable grid) into a derived **image track**, published as a DASH-IF tiled-thumbnail AdaptationSet (`EssentialProperty …thumbnail_tile`) and an **HLS image playlist** (`EXT-X-IMAGE-STREAM-INF`); **archived** like any track; generated by a pluggable **`ThumbnailGenerator`** (hi264/hi265 default, external avcodec subprocess optional/supervised OPS-2, hardened per MON-4); leader-generated, not byte-identical. **AV1 has no in-process path** — hiav1 is generator-only, so an AV1 channel's thumbnails require the avcodec subprocess and degrade (channel does not) when it is unavailable (ADR-0014). **Mechanism (1) as built (epic #477, #1007):** narrower than the above, with a fixed 3×1 layout at about 10 s, no `ThumbnailGenerator` seam, no avcodec subprocess, and no AV1 image track (the channel stays `LIVE`); on a resume floor the image track does raise one `SegmentsMissing` row. ADR-0010's 2026-10-14 addendum is the record. (2) **I-frame playlist** — HLS `EXT-X-I-FRAME-STREAM-INF` / DASH equivalent, for I-frame-rate *video* scrubbing (no preview images). Needs no decode and no new encode — every segment already opens on an IDR (PKG-6) — but it does need a **per-segment byte range**, which ARC-3's manifest contract (a pure function of timeline *events*, never per-segment rows) does not carry. Three ways out were named and **the second is the one taken** (#145, M3): the I-frame track is a **derived track with its own keys** — per video rendition, a sibling whose segment at position *n* holds that segment's first sample, with its own `TrackID`, its own `InitRef` in the Configuration's inits, its own storage keys and its own packaged-through watermark. The playlist is then an ordinary media playlist plus `EXT-X-I-FRAMES-ONLY`, so **no `EXT-X-BYTERANGE`, no `Range` support on the origin and no per-segment byte fact in `pkg/api`**, and a filled position's I-frame segment regenerates on read exactly as its parent's does. The first way out is not possible (a first sample's size is derivable from neither the init nor the grid) and the third stays argued-against: it would make a manifest a function of the store as well as the timeline, and a view-role node with no channels would stop rendering the same bytes (HA-4). The cost is stated rather than discovered: one extra track's writes, storage, init and watermark per video rendition, and double the video segment *count*. The derived track is deliberately **not** in `ConfigurationOpened.Tracks` and **not** in MON-11 — it raises no freshness row, no production count and no missing span, because a sibling that stalls must not decide readiness for a channel whose real tracks are fine. DASH gets no rendering at all: trick mode there would be an `EssentialProperty` and an AdaptationSet of its own, which this design does not make free. Mechanism (2) was scheduled a milestone group ahead of (1) because it closes an M1 `hlsreport` Must Fix (OUT-10). | hi264/hi265 intra-decode; ext avcodec |
| PKG-13 | P1 | **HDR/colour manifest signaling**: emit DASH SupplementalProperty for colour and HLS `VIDEO-RANGE=SDR|HLG|PQ` from DEMUX-13; carry `colr`/`mdcv`/`clli` in init/segments (and, for AV1, the HDR metadata OBUs inband). | dash-mpd / hls-m3u8 |
| PKG-14 | P0 | **Single-period vs multi-period policy** (reconciles TIME-1 with AD-3/AD-10): **default = continuous single-period `$Number$` grid + EventStream/`emsg` + SGAI** for ad breaks (no period split on the main timeline). **Multi-period DASH is used only as the SSAI-stitch fallback** (AD-10) for players lacking Alternative-MPD/Interstitials, and for genuine program boundaries (AD-12). When SGAI replacement is active you do NOT also split the main timeline into periods for the same break. | new (resolves AD-3/AD-10 contradiction) |
| PKG-15 | P0 | **Conformance for a live origin**: diff **init+media fMP4 boxes** (not whole live manifests) against Shaka/GPAC oracles with **frozen `?nowMS`**; validate manifests with DASH-IF conformance + Apple `mediastreamvalidator`. Manifest equivalence is **semantic, not byte-exact** (time-dependent fields differ); media-box equivalence is byte-exact with time frozen. | external oracle |

#### Where the build departs from a PKG row

The same rule as the TIME and DEMUX notes above: a note says what the row says, what is
built, and where that is decided, and the row is left as written.

**PKG-4.** The row has `Profiles` include cmaf and offers `SegmentTimeline` by
`$Time$` or `$Number$`. The MPD declares one profile,
`urn:mpeg:dash:profile:isoff-live:2011` (`liveProfile`, `internal/dash/number.go:31`),
and not the CMAF one; no decision stands behind that departure, and it is recorded here from the #1060 coverage audit. The `SegmentTimeline` document addresses by `$Time$` only: dash.js
4.7.4 reads no `S@n`, so `$Number$` under a timeline made it ask for segment 28 where the
real numbers were around 893788121, and a `$Time$` URL is addressed by the `S@t` every
client reads (`segmentTimelineTemplate`, `internal/dash/timeline.go:259-277`). The
`$Number$`-template MPD is unaffected, and is the default. Stated for an operator in
`docs/user-guide.md` section 2.

**PKG-6.** The row has a mismatch in alignment between renditions alarmed or refused, with no
re-timing. On `arrival-time` the build places a rendition other than the reference video while
its keyframes sit inside the band, no more than half a frame early and less than one of its own
frames late, and refuses it only once it stays outside the band for one segment (#1262, the
user's decisions of 2026-10-28; ADR-0012's note of that date). A rendition whose keyframes miss
the grid from its first segment is never judged by the band: the row's reject stops the channel
(`checkSegmentStart`, `internal/channel/sink.go:1090`). And the packager starts each
position's picture at d·N by moving that position's presentation by its keyframe's offset, up to
half a frame (`normOf`, `internal/packager/fragment.go:1529`): no decode time or frame duration is
rewritten, but the video's presentation moves against the audio, inside the lip-sync bound of
max(20 ms, half a frame).
Decided as decision 28 on #1257 (user, 2026-10-26; ADR-0012's note of that date). Stated for an
operator in `docs/user-guide.md` section 5, "Input requirements".

### Subtitles & Captions (SUB)

| ID | Pri | Requirement | Maps to |
|----|-----|-------------|---------|
| SUB-1 | P1 | **Teletext extraction** (EBU ETS 300 706): Hamming/parity deparity, magazine/page assembly, G0/G2 + national subsets, page filter → internal cue model. | **go-astisub** `ReadFromTeletext` (adapt to live shared demux) |
| SUB-2 | P0 | **Canonical internal cue model** `{StartPTS, EndPTS, []Line(text+style), Region, Lang, Forced bool, Accessibility role}` feeding all outputs and fed by teletext, DVB-sub+OCR, and CTA-608/708 SEI (DEMUX-9). | new |
| SUB-3 | P1 | **stpp/IMSC1 CMAF sparse track** (one TTML doc per sample/segment) — single text codec usable for both DASH and HLS. | mp4ff `SetStppDescriptor`; livesim2 `timesubs.go` templates |
| SUB-4 | P1 | **wvtt/WebVTT CMAF sparse track** with `vttc`/`payl`/`sttg` cue samples and **`vtte` empty samples** for gaps. | mp4ff `VttcBox`/`vtte`; livesim2 `timesubs_wvtt.go` |
| SUB-5 | P1 | **DVB-sub bitmap decode** (EN 300 743: page/region/CLUT/object segments → RGBA). No complete Go decoder exists locally — finish one or bridge ffmpeg `avcodec_decode_subtitle2`. | new / ffmpeg bridge |
| SUB-6 | P1 | **Pluggable external OCR**: `OCREngine` interface (Tesseract via subprocess/gosseract, cloud, future ML) behind a process boundary; preprocessing (crop-to-text, invert to black-on-white, color reduction); cache by bitmap hash. Subprocess is **supervised** (OPS-2): on OCR-down, emit an empty/last cue and alarm rather than dropping the subtitle track or crashing. | new (Zattoo pattern) |
| SUB-7 | P1 | **Manifest wiring**: DASH text AdaptationSet (`contentType=text`, `mimeType=application/mp4`, `codecs=stpp|wvtt`, `Role=subtitle`, per-language, timeline derived from video); HLS `EXT-X-MEDIA TYPE=SUBTITLES`. | dash-mpd / hls-m3u8; livesim2 `addTimeSubs` |
| SUB-8 | P2 | Sidecar WebVTT/SRT export for debug. | go-astisub writers |
| SUB-9 | P1 | **CTA-608/708 accessibility signaling**: from DEMUX-9, carry caption data in CMAF (in-band `cdat`/SEI passthrough as appropriate) and signal **DASH `Accessibility` descriptor (`cea-608`/`cea-708` — the normative scheme tokens keep the legacy `cea-` spelling, e.g. `urn:scte:dash:cc:cea-608:2015`; do not "modernize" these to `cta-`)** and **HLS `EXT-X-MEDIA TYPE=CLOSED-CAPTIONS`** (and `CLOSED-CAPTIONS=NONE` where absent). Include accessibility roles (`Role=caption/description`, hard-of-hearing) and **forced-subtitle / `FORCED=YES`** handling (from SUB-2). | mp4ff; dash-mpd/hls-m3u8 |

### Ad Signaling & Insertion (AD)

| ID | Pri | Requirement | Maps to |
|----|-----|-------------|---------|
| AD-1 | P0 | **SCTE-35 decode** (binary, base64/hex), distinguish `splice_insert` vs `time_signal`+`segmentation_descriptor`. **Correct segmentation_type_id taxonomy (SCTE-35 2023r1):** `0x10/0x11` Program Start/End; `0x22/0x23` Break Start/End; `0x30/0x31` Provider Advertisement Start/End; `0x32/0x33` Distributor Advertisement Start/End; `0x34/0x35` **Provider Placement Opportunity Start/End**; `0x36/0x37` **Distributor Placement Opportunity Start/End**. Placement Opportunity (0x34–0x37) is the dominant ad-insertion signal and is semantically distinct from Advertisement (0x30–0x33). Read UPID, restrictions, `web_delivery_allowed`. | **Comcast/scte35-go** |
| AD-2 | P0 | **Cue-point snapping**: map SCTE-35 splice PTS (`pts_time`, 33-bit, **wrap-aware** relative to the running media clock per DEMUX-4) to GOP/segment-aligned splice points (fixed-GOP assumption simplifies). | new |
| AD-3 | P1 | **DASH SCTE-35 signaling**: MPD `EventStream` (`urn:scte:scte35:2014:xml+bin`) and/or inband `emsg`. Per PKG-14, **events on the single-period grid are the default**; period boundaries are NOT created for SGAI-replaced breaks. | dash-mpd `scte35.go`; mp4ff emsg |
| AD-4 | P1 | **HLS SCTE-35 signaling**: `EXT-X-DATERANGE` `SCTE35-OUT/IN/CMD` (+ optional legacy CUE-OUT/IN, OATCLS). | hls-m3u8 `DateRange` |
| AD-5 | P1 | **DASH SGAI**: Alternative-MPD Replace events with `InsertPresentation` URI, `earliestResolutionTimeOffset`, `returnOffset`, `maxDuration`; per-session interest-steered pod selection; impression beacons + session API. Session data subject to NFR-12 (retention/PII). | **livesim2 `sgai.go`/`sgai_ads.go`** (copy near-verbatim) |
| AD-6 | P1 | **HLS Interstitials**: `EXT-X-DATERANGE CLASS=com.apple.hls.interstitial` + `X-ASSET-LIST` JSON, `X-RESUME-OFFSET`, `X-PLAYOUT-LIMIT`, `X-SNAP`, `X-RESTRICT`, `CUE`. | hls-m3u8 DateRange XAttrs; sgai-ad-proxy shapes |
| AD-7 | P1 | **VAST/VMAP ad-server connection**: VAST 2.0–4.2 parse (haxqer/vast structs) + thin in-house VMAP/4.3 layer; ad request proxy with normalization, caching, metrics; trace-context/request-ID propagated across the call boundary (OPS-3). | nc-vastdeco patterns (use slog, not zerolog) |
| AD-8 | P2 | **Ad-creative normalization**: transcode/condition creatives to channel's fixed GOP/framerate/codec/timescale before splicing; cache normalized HLS/CMAF assets. | ad-normalizer (Go) design template |
| AD-9 | P2 | **FAST / virtual-channel assembly** (ADR-0006): a `Scheduler` writes the channel's **future timeline** (programmes = pre-conditioned assets + ad pods) as Configurations/Intervals; stateless views serve it **as live** (dynamic manifests, live edge, wall-clock-gated availability), reusing the live view (ARC-4/OUT-6). Uniform segment duration is advantageous; the timeline may mix **asset and live intervals** (V2L↔LIVE↔VOD — e.g. VOD pre-roll → live event → VOD post-roll). Programme boundaries → HLS discontinuity / DASH Period (PKG-14); the HLS rendition set is held constant via a superset + slot-filling (PKG-3). `Scheduler`/`AdResolver` adapter seams; programme-level EPG from DEMUX-12. | channel-engine model (emulate in Go) |
| AD-10 | P2 | **Multi-period SSAI fallback** for players lacking Alternative-MPD/Interstitials (the only place the main timeline is split into periods for ads, per PKG-14). | dash-mpd multi-period |
| AD-11 | P1 | **Wall-clock periodic break scheduling** (`p60:20` style) so all sessions share the schedule. | livesim2 |
| AD-12 | P1 | **Blackout / restriction enforcement & program boundaries**: act on SCTE-35 `delivery_not_restricted` / `web_delivery_allowed` / `no_regional_blackout_flag` / `archive_allowed` / `device_restrictions` (regional/content-replacement blackout), and handle Program Start/End (0x10/0x11) to bound DASH periods / HLS discontinuities **independently of ad breaks** (distinct from AD-1 ad signals; uses PKG-14 multi-period only for true boundaries). | scte35-go; dash-mpd/hls-m3u8 |

### Encryption / DRM (DRM)

| ID | Pri | Requirement | Maps to |
|----|-----|-------------|---------|
| DRM-1 | P1 | **cbcs** (AES-128-CBC, 1:9 pattern) as converged default (FairPlay+Widevine+PlayReady from one key); **cenc** (AES-CTR) as secondary/legacy per-channel. **Hard constraint:** cbcs is **mandatory for FairPlay-on-HLS** (cenc/CTR will not play on Apple) — DRM-3's FairPlay HLS path requires cbcs. | **mp4ff** `EncryptSampleCbcs`/`CryptSampleCenc` |
| DRM-2 | P1 | **Per-fragment encryption**: senc (per-sample IV + subsample ranges), saiz/saio, sinf/schm/schi/tenc in encrypted init; AVC/HEVC/**AV1** protect-range computation (slice header in clear for AVC/HEVC; OBU headers in clear with tile data encrypted for AV1 — **verified present** in mp4ff v0.54.0+, so encrypted AV1 needs no new work, ADR-0014). | mp4ff `InitProtect`/`EncryptFragment`/`GetAVC/HEVC/AV1ProtectRanges` |
| DRM-3 | P1 | **PSSH** build (Widevine, PlayReady; **FairPlay uses no PSSH box**) in moov, and **MPD/HLS signaling**: DASH `ContentProtection` cenc:pssh / DefaultKID; HLS `EXT-X-KEY`/`SESSION-KEY` per KEYFORMAT — **FairPlay HLS requires `EXT-X-KEY KEYFORMAT="com.apple.streamingkeydelivery"` + SAMPLE-AES (cbcs)** (ties to DRM-1). | mp4ff `NewPsshBox`; dash-mpd ContentProtection; hls-m3u8 Key |
| DRM-4 | P1 | **CPIX key exchange** (DASH-IF 2.3 / SPEKE v2): `KeyProvider` interface with a `CPIXProvider` (EZDRM) impl; build a Go CPIX `encoding/xml` model (none exists locally). **CPIX/SPEKE transport over mutually-authenticated TLS.** | new + ezdrm-tmp glue (port; drop IV=KID single-key) |
| DRM-5 | P0 | **Clear Key** provider (W3C systemID `e2719d58-…`) for local/CI testing of the full encrypt path; in-process verify via mp4ff decrypt. | mp4ff `DecryptFragmentWithKeys` |
| DRM-6 | P2 | **Key rotation** aligned to GOP/segment boundaries: per-period KID/key, per-period PSSH, MPD periods / HLS session-key emission; KID-keyed decrypt for tests. | mp4ff (orchestration on top) |
| DRM-7 | P1 | Subtitle/text tracks left in clear; CENC path must skip text AdaptationSets. | new |
| DRM-8 | P1 | Secrets (laURL tokens, EZDRM u/p, FairPlay cert) referenced **indirectly** (env/file-ref/secret-manager, never literal in channel JSON — see OPS-5), slog-redacted; Prometheus counters for key-fetch failures / rotation events. | new |
| DRM-9 | P0 | **Deterministic encryption IVs** derived from `{KID, configID, segment number}` so independent nodes produce **byte-identical encrypted segments** — required for HA byte-identical output (ADR-0003), active/active (OUT-8), and **idempotent writes to a shared encrypted archive** (ARC-1). Raised to P0 by the multi-node HA goal. | mp4ff (IV derivation on top) |
| DRM-10 | P0 | **Fail-closed**: an encrypted channel MUST NEVER serve cleartext. If key material is unavailable (CPIX/SPEKE fetch fail, rotation key missing), the channel stops serving or serves slate **marked unavailable**, and alarms. Key material is **memory-only**, never persisted to ring/disk/segment store/thumbnails, and **zeroized on channel teardown**. (Gating requirement for the DRM milestone.) | new |
| DRM-11 | P2 | **Clear-lead**: configurable initial unencrypted-segment window for fast startup (Shaka `--clear_lead` semantics), interacting with LL latency targets; must not violate DRM-10 beyond the configured lead. | mp4ff (orchestration) |
| DRM-12 | P1 | **Transcryption-ready encryption**: encrypted segments MUST carry complete, self-contained sample-encryption metadata (senc per-sample IVs + subsample ranges, saiz/saio, slice-headers-in-clear protect ranges) so a downstream **transcryptor** can decrypt→re-encrypt to a new key — or cbcs→cenc reusing the same clear/protected ranges — **without re-packaging or bitstream parsing**. mp4ff output already has this shape; the requirement is to never regress it, verified by an encrypt→transcrypt→decrypt round-trip in CI. Serves asset re-keying, retroactive rotation, cross-scheme delivery, and per-recording nPVR keys on common-copy storage (`docs/system-architecture.md` §8). | mp4ff; new CI round-trip |
| DRM-13 | P1 | **Key-period history = per-Interval KID** (ADR-0005): the at-rest key period *is* the Interval — each records `{intervalID, KID, scheme, range}` in the timeline (ARC-3). When at-rest encryption is enabled this history is **as durability-critical as the media** (losing it bricks the archive): retained for the lifetime of the longest-lived derived asset, snapshotted with the timeline. **Delivery** content keys stay in the KMS/CPIX domain (DRM-8/DRM-10); the **at-rest** infra key is stored in Postgres (step 1) or a vault such as OpenBao (step 2). The timeline stores KIDs and ranges, never delivery keys. | new |
| DRM-14 | P1 | **Optional at-rest encryption** (ADR-0005): the archive MAY be stored encrypted (encrypt-on-write, Common Encryption, per-channel key) — **not mandatory**; a channel/deployment may store clear and apply DRM only at delivery. The **at-rest key** is an infrastructure key (per-channel, normally stable), persisted in Postgres (step 1) / OpenBao (step 2) — an explicit DRM-10 exemption for this key class, distinct from delivery keys. Rotating it opens a new **Interval** (contiguous). The at-rest key is **never delivered**: delivery is either **clear** or **re-encrypted with a delivery key** from the external DRM/license server (SPEKE/CPIX, DRM-12) — which is why Postgres-first storage is acceptable. **Exception:** if the at-rest key is itself sourced from the DRM server, use a secure vault (OpenBao), not Postgres. The init is assembled as a **clear template (Configuration) + per-Interval encryption boxes** so a key change is a new interval, not a new configuration. | new (ADR-0005) |

### Content Generation & Resilience (GEN)

| ID | Pri | Requirement | Maps to |
|----|-----|-------------|---------|
| GEN-1 | P0 | **hi264 slate/filler**: generate IDR + P_Skip frames matching live SPS/PPS; SMPTE bars or solid color; "No input HH:MM:SS" text/clock overlay. Behind the pluggable **`SlateGenerator`** seam (ADR-0014) shared with GEN-2/GEN-9 and the ffmpeg-subprocess fallback (TRANS-2); the implementation is selected by the active Configuration's codec. | **hi264** `GenerateIDR`/`AppendPSkipFrames`/`OverlayText` |
| GEN-2 | P1 | **hi265 slate/filler** for HEVC channels. **`Eyevinn/hi265` is published and pinnable at v0.5.0** (tagged 2026-08-25, verified 2026-08-31 against the public tag and the module proxy: MIT, pure Go, `go 1.24`). It was carried as a tracked risk from 2026-08-14, when no public repository existed; that risk is closed (`docs/internal/reuse-risks.md` R-2). APIs verified in the v0.5.0 module: `encode.GenerateVPSSPSPPS`, `encode.GenerateIDR`, `encode.GeneratePSkip`, `encode.AppendEmptyFrames`, `encode.FillerNALU`. Two things it does **not** bring: it has no exported text-overlay call (hi264 has `OverlayText`; hi265's own CLI composes text from hi264's `pkg/yuv` glyphs — see GEN-5), and it requires **mp4ff v0.56.0**, which became NFR-10's floor — raised on 2026-09-09 ahead of any code that uses hi265, so the floor move carries its own evidence rather than GEN-2's. **Pinned at v0.6.2 since 2026-12-14**, which refuses a slice QP outside 0 to 51 where v0.6.1 panicked, so no bitstream is known to reach the preview decoder's recover any more and its tests inject the panic; v0.6.1 (2026-10-27) required mp4ff v0.61.0, and v0.6.0 (2026-10-13) codes a P-skip against a weighted-prediction PPS, so x265's default streams are filled (#111). GEN-1's `SlateGenerator` seam still routes an unsupported codec to the ffmpeg-subprocess fallback (TRANS-2). | **hi265 v0.6.2** |
| GEN-3 | P0 | **Silent AAC filler**: repeat a pre-generated 48k stereo silence frame on the audio grid. | dash24_7 `assets.AACSilence48kStereo` |
| GEN-4 | P0 | **Seamless live↔filler switchover**: shared init segment + segment numbering; live ring preferred over filler cache; bounded ring (time-shift window) with FIFO eviction. | dash24_7 `live/ring.go` + server preference |
| GEN-5 | P1 | **Default-format synthesis** when no input yet (hi264-generated SPS/PPS; the hi265 / hiav1 equivalents per configured codec) so a channel serves slate before first ingest. | dash24_7 `DefaultStreamFormat` |
| GEN-6 | P2 | Frame-accurate monitoring timecode on generated frames — **Picture Timing SEI** for AVC/HEVC, a **`MetadataTypeTimecode` metadata OBU** for AV1 (mp4ff v0.55.0 can build these even though hiav1 lists them as planned, ADR-0014); custom branding/logo assets in slate. **`hi264.GeneratePicTimingSEI` existed in no hi264 release** when this was written (verified 2026-08-14: it was on untagged `main` only, added past the v0.10.0 tag); **it is tagged in hi264 v0.11.0** (2026-10-09), and in v0.12.1, the pinned version, with `encode.BuildPicTimingSEINALU`, so **for AVC** the call is now pinnable. This packager does not use it: H.264's `pic_timing` is read only where the SPS VUI promised it, and the live sets are the encoder's (`docs/developer-guide.md` §8.7). GEN-1's cited hi264 APIs (`GenerateIDR`, `AppendPSkipFrames`, `OverlayText`) **are** in v0.10.0. **For HEVC it is now satisfiable from a tag**: hi265 v0.5.0 ships `encode.GenerateTimeCodeSEI` / `encode.BuildTimeCodeSEINALU` (verified 2026-08-31), emitting the HEVC **Time Code SEI, payload type 136** (ISO/IEC 23008-2 D.2.27) — a different SEI from H.264's `pic_timing`, and notably one with no SPS VUI prerequisite, so it attaches to any picture of any stream. | hi264 v0.11.0 `GeneratePicTimingSEI` (not used); **hi265 v0.5.0 `encode.GenerateTimeCodeSEI`**; mp4ff `av1.MetadataOBU` |
| GEN-7 | P0 | **Input-loss detection & switchover logic** (trigger for GEN-4): a configurable **loss timeout** to declare input down, **debounce/hysteresis** to prevent live↔filler flapping, defined behavior for **partial loss** (e.g. video present / audio gone → fill only the missing track), a **max-filler duration** after which the channel is declared dead and alarms (MON-11). Driven by MEDIA-2 events. | new |
| GEN-8 | P1 | **Partial/corrupt-GOP policy** (demux→packager, distinct from full loss): on irrecoverable loss within an otherwise-live segment (missing reference frame, partial GOP, PTS gap), the packager MUST take a defined action — short segment / pad-with-last-frame / splice to filler mid-segment — never emit a segment corrupt in **structure or timeline** (the fMP4 boxes and sample table, the tfdt and sample durations; the coded bytes inside a picture are not checked, so a damaged IDR's bytes pass through as received) and never block the grid. At a **truncation boundary** (ADR-0008) the trailing partial segment takes the same `gopPolicy` answer: **concealed to the grid boundary** under `pad` (the default) and `splice`, **emitted short** under `short`, and **dropped** when nothing was laid in it — a departure from ADR-0008's "short or dropped", recorded in its 2026-11-18 note (#2172). **Filler may sit at a Configuration boundary** (old-config slate during a reconfiguration interruption), not only between same-config intervals (GEN-7). | new |
| GEN-9 | P2 | **hiav1 AV1 slate/filler** (ADR-0014) for AV1 channels: flat-colour intra key frames — SMPTE 75% bars, solid colour, grids, and readable "No input HH:MM:SS" text/clock via an 8×8-granularity partition quadtree, reusing hi264's `pkg/yuv` glyphs. Fastest of the three generators (~0.8 ms vs ~9 ms hi264 / ~35 ms hi265 for a 1280×720 timecode frame). **Seamless switchover (GEN-4) holds** — slate and live share one init when the `av1C` **numeric** fields match (profile 0, 8-bit, 4:2:0, same resolution), because each slate temporal unit carries its own inband sequence header. **Three constraints:** (a) **no inter frames** — hiav1 has no `P_Skip` analogue, so a filler span is all key frames at ~0.6 Mbit/s @720p50 (~30× the AVC IDR+P_Skip cost; accepted — the framerate cannot be lowered as mitigation since it belongs to the Configuration (TIME-1), and upstream `show_existing_frame` is the fix); (b) **8-bit 4:2:0 only** — a 10-bit HDR AV1 channel cannot share an init with 8-bit slate, so its filler comes from the ffmpeg-subprocess backend (TRANS-2) or holds the last frame; (c) **unreleased** — hiav1 has no tagged release, so pin by pseudo-version behind `SlateGenerator` (NFR-10) and keep this P2 until a tag exists. | **hiav1** `pkg/encode` (`SolidColorKeyFrame`/`FlatGridKeyFrame`/`FlatCellsKeyFrame`/`GrayKeyFrame`) + mp4ff `SetAV1Descriptor` |

#### Where the build departs from a GEN row

**GEN-6.** The row asks for a frame-accurate monitoring timecode on generated
frames, and the M3 codecs epic read that as the frame's grid wall-clock. What
is built is HEVC only — the Time Code SEI, payload type 136, on every generated
HEVC picture — and its value is a frame count from the Configuration's
`availabilityStartTime`, which is the Unix epoch, labelled at the rounded rate.
At a whole-number frame rate that is the UTC time of day. At the ×1001 rates it
is not: 30000/1001 and 60000/1001 count drop-frame and gain about 86 ms a day on
UTC, and 24000/1001 and 48000/1001 count without drops and lose about 86 s a
day. Both figures are hi265's label arithmetic worked forward, not a
measurement. AVC slate carries no timecode and AV1 has no slate (GEN-9).
Decided in `timecodeFor` (`internal/slate/timecode.go`) and stated for an
operator in `docs/user-guide.md` section 6.8.

### Output / Delivery (OUT)

| ID | Pri | Requirement | Maps to |
|----|-----|-------------|---------|
| OUT-1 | P0 | **HTTP delivery origin** (chi): serve MPD (`application/dash+xml`), master/media playlists, init & media segments by extension; correct Content-Type/Content-Length. Binds to a **public listener separate from the control/UI/metrics listener** (SEC-1). | dash24_7/livesim2 server |
| OUT-2 | P0 | **In-memory segment store** (bounded ring per channel) as default; optional disk spill (`-segdir`, quota-enforced per OPS-7). Holds full + in-progress segments; the DASH/HLS/MoQ views share one byte buffer (PKG-3). Ring and spill are the first two tiers of the `SegmentStore` seam (ARC-1); spill eviction is coarse per ARC-2. | dash24_7 segCache |
| OUT-3 | P1 | **Chunked transfer** of in-progress segments for LL-DASH/LL-HLS; blocking-request/long-poll support (concurrency bounded by OUT-9). | new (livesim2 writeChunkedSegment) |
| OUT-4 | P0 | **OutputWriter interface** abstracting DASH/HLS (and later MoQ). Designed up front against the **full** downstream set so M0 does not freeze a happy-path interface: `WriteInit`; **chunk-append + segment-complete signal + partial-readable** (LL, OUT-3/PKG-9/10); **period/discontinuity boundary** (AD-3/AD-10/AD-12/DEMUX-10); **key-rotation period change** (DRM-6); **segment removal on ring eviction**; **multi-track grouping within one segment** (PKG-7); `Manifest()`. | new |
| OUT-5 | P2 | Optional HTTP PUT push to a downstream origin/CDN; CMAF-Ingest receiver consideration. Defined behavior on push-target failure (retry/backoff/drop+alarm), per OPS-7. | new |
| OUT-6 | P1 | **Stateless URL config** (path/query) where practical; `?nowMS` determinism for reproducible tests. | livesim2 pattern |
| OUT-7 | P0 | **Segment-store concurrency model**: single-writer/many-reader per segment; **partial-segment visibility** for LL (readers see consistent, monotonically-growing byte ranges, never torn writes); **long-poll wake** via cond/broadcast for `_HLS_msn`/`_HLS_part` and DASH blocking. On segment complete, **coalesce the LL chunks into one stored fragment per segment** (two if an extra IDR splits it) for durable tiers — LL chunking is delivery-only (ADR-0004). Enforce **strictly-monotonic segment numbers per `{configID, track}`** — reject writes ≤ the highest already written — as the structural no-overlap guard (ADR-0004). State the synchronization primitives explicitly (per-segment cond + RWMutex/atomic length). Underpins OUT-2/OUT-3/PKG-9/PKG-10; **design in M1** so the store is not rebuilt. | new |
| OUT-8 | P1 | **Crash/restart contract**: segment numbering and `availabilityStartTime` are **recomputable from epoch+config** so the grid survives restart; in-memory DVR is **lost on restart unless `-segdir` spill is enabled**. What spill preserves depends on whether the restart **resumes** the Configuration or **mints** one (ADR-0004). A restart that resumes — `segdir` present and the resumption record matched, that is the same stream back: the grid (segment duration, timescale, frame rate, availability start), the declared reference video, the set of tracks, and each track's init as its parameter sets describe it, with the slice shape; the bytes are not compared, and nothing else in the declaration is (a track's `bandwidth` or `language`, or the `window`, can change across a restart) — preserves the **bytes *and* the advertised window**: the run reads the committed positions off the packs' own indexes, hands its numbering over where that media begins, seeds each track's watermark at its highest committed position, and records every hole as a closed `SegmentsMissing` span, so both manifests list the surviving window with the outage marked (`EXT-X-GAP` / a SegmentTimeline break) rather than restarting at the live edge. A position a track holds in a committed or recovered pack is never written again: the restarted run's media for it is dropped, counted on `open_origin_dropped_units_total{edge="sink"}`, and the URL keeps the bytes it was served with (user, 2026-11-22 and 2026-11-23 on #2271). Without the timeline database, a restart that **mints** — any of those differs, or the volume holds no record that can be resumed — inherits nothing: both manifests restart at the live edge and refill from there, and the previous Configuration's spilled segments stay fetchable by direct URL without being listed, because the advertised depth is clamped to the timeline **this Configuration** has produced. With `-segdir` the timeline itself survives the restart in `<segdir>/.state/timeline.db` (HA-1), and the restarted node **projects the log it left** (user, 2026-11-21): the Configuration is matched against the log's own latest one, and the resumption record and the pack rebuild above apply only when the log holds no Configuration for the channel (a segdir written before the database, a database that would not open, or one a failed write or a failed open marked untrusted, which the next start that can open it sets aside as `timeline.db.broken-<time>`; HA-10 states the marker, which binds every version). A resume then keeps the previous run's Interval rows, opens a new Interval of the same Configuration and records the outage — from the newest position each track holds in a committed pack to where this run begins — as a closed `SegmentsMissing` span. That Interval keeps the anchor of the newest Interval the log holds for the Configuration, still open after a crash or closed by the stop, when the feed's timestamps continue it (#2260; user, 2026-11-18): exactly when a live gap of the same length would keep it (user, 2026-11-23), that is its anchoring IDR within `DriftTolerance` of the drift in force when the node stopped, which the log records: the drift the Interval opened with (`IntervalOpened.Drift`), or the reading a late return on the same map took again since (#1421, an `IntervalDriftMeasured` row), and opening a position within half a frame. A takeover (below) keeps it on the half-frame rule alone while the running node still runs, skipping the drift test: the drift is not read again on a gapless flow, so a test the running node never applied would derive a new anchor with no gap to show for it (user, 2026-11-24, #2333), and a feed that reconnects after that node stopped is judged as any restart is. An Interval that keeps the anchor records the drift the anchor opened with, not its own reading, and judges the anchoring track's live gaps against it, so a chain of restarts and the gaps between them are judged against one drift. A log row with no recorded drift (written before the field existed) derives a new anchor. Numbering is recomputed as before, and a feed that does not continue derives a new anchor, as a live break would; a mint lists the retired Configuration before it in the window, its tail past its newest committed position marked missing, as a live reconfiguration does. A mint under the same grid and reference video takes the same anchor by the same rule (user, 2026-11-23 on #2260), so the minted Configuration's Period starts on the retired one's map. Beside resume and mint, a **takeover** (`serve --takeover`, #2264, ADR-0017) replaces a running node without a stop: the running node forwards what it reads to the taker, which packages beside it with its writes held, until both have cut a position alike on every track it forwards when the gate starts, the tracks of the `udp`, `rtp` or `hls-pull` input that carries each channel it runs then (a channel refused admission or failed packages nothing and is not judged; every judged track must agree, packaged yet or not) (an `hls-pull` one once its first playlist read is applied, though it is forwarded nothing: the taker pulls the origin itself, making its own first read and starting the channel with its writes held while it waits for the seal, and joins at its live edge, so a taker that cuts a position differently from the running node, or none of it, is refused naming the track or the bound and the running node runs on, and one that passes leaves no hole; identical bytes are the goal in steady state only, and outside it the press is refused, #2402; user, 2026-11-27), the redundancy arbiter's choice for a standby group (a connection's sender stays with the running node until the answer, so the taker cuts nothing of its tracks to compare); a carrying input that has fallen silent still counts, so a channel on filler from it never agrees; a position cut differently, or no agreement within five positions of the largest segment duration among the channels it forwards (#2469; among all its channels when it forwards none, and then only the taker's protocol version is waited for; with no segment duration at all, no channel or only hls-pull channels before their first read, the version is waited for within `listeners.drainTimeout` and no cut is compared, user on PR #2472), refuses the takeover before the seal with an ERROR line, and the running node runs on (#2313; user, 2026-11-24). It then seals, and sends the seal only once every pack it had open is committed, refusing the takeover otherwise (user, 2026-11-24); it goes on reading, forwarding and packaging until the taker answers. Forwarding never waits on the taker: the hand-off connection asks for the udp receive buffer per forwarded socket on both ends, and the first write it cannot take at once stops the forwarding; before the seal is sent that takes the takeover back and the running node runs on; after it, the running node stops reading its sockets and keeps the connection open, so what arrives waits in the sockets' buffers until the taker answers and reads, or the running node reads on once the taker goes; and an end the answered taker cannot take at once closes the connection with an ERROR line (#2314; user, 2026-11-24). A send buffer granted short of the ask is one WARN naming `net.core.wmem_max`. The taker answers first and writes nothing to the volume or the log until the running node acknowledges the answer, by its end ('E') or by its connection ending with every writer term still the taker's (#2516, D-2516-1): on the answer the running node stops reading and closes its doors, sending its 'E' once every datagram it read is forwarded, and on the acknowledgement the taker writes what it held past the newest committed position on the same Interval, so no position is a gap and no Period or `EXT-X-DISCONTINUITY` opens, and reads the inherited sockets once the forwarding has ended. That seamless hand-over (no gap, no new anchor) holds for `udp` and `rtp` input, and for `hls-pull` input through the gate, only: a connection a sender holds (SRT, eRTMP, CMAF-ingest) does not move, its sender staying with the running node until the answer and reconnecting to the taker through its own retry, so those encoders see the restart (ADR-0017). The running node accepts HTTP until the taker answers that its channels run, and after the answer, once its channels have stopped, on its delivery listener until its delivery drain begins and on its control listener until that drain ends: milliseconds, up to `listeners.drainTimeout` while a viewer holds a response (NFR-13). The taker holds the running node's TCP sockets from its start and accepts on none of them, delivery, control, eRTMP or CMAF-ingest, until the running node has drained and closed the hand-off connection, or `listeners.drainTimeout` after the end of its write of what it held, which follows the acknowledgement (D-2516-6); a connection made meanwhile waits in the socket's accept queue. So in that window the console reads the old node's `/api/streams` (its `pid`, a press's `taking-over`, its stopped channels), a control transaction (`PUT /api/config` among them) is refused with 503 and a SIGHUP with a WARN, both saying `a takeover of this node is under way`, from the moment a taker reaches the hand-off socket until the takeover is taken back or the node exits (#2684; the old node never fails readiness on a takeover: once its channels have stopped, and until it exits, its `/readyz` may answer 503 naming its content reason (MON-14; under policy `node`, no admitted channel on the grid), and never `draining`, user, 2026-12-14, #2794), a public request accepted while its channels stop may land on a stopping channel, which abandons the position it was writing, so a reader of it gets an aborted read and retries against the taker (#2770), and a held viewer response delays every new viewer, eRTMP and CMAF-ingest connection by up to `listeners.drainTimeout`. The SRT door is not delayed: the running node closes it before it stops reading, and the taker binds it as soon as it is told. That is the behaviour and a known limit (#2487). A taker gone before answering, alive or not, leaves the running node to take its writer terms back and run on. The console's Restart (MON-3) is a takeover the running node starts itself, with its own arguments (#2397). Document expected player behavior on origin restart and the active/active capability (DRM-9; HA-1..8). | new |
| OUT-9 | P1 | **Public-origin abuse protection**: connection limits, **per-client blocking-reload caps** (LL-HLS/LL-DASH long-poll is a known goroutine/connection-exhaustion DoS surface), and request timeouts. | new |
| OUT-10 | P1 | **HLS Authoring Specification conformance**: `hlsreport -R all` over a running channel reports **zero Must Fix** for reasons the packager owns. Covers `EXT-X-INDEPENDENT-SEGMENTS` on the multivariant playlist (every segment starts with an IDR by PKG-6, so the tag states a property the grid already guarantees), `LANGUAGE` on `EXT-X-MEDIA` wherever the Channel config declares one, and — since #145 — `EXT-X-I-FRAME-STREAM-INF` per video rendition, which is PKG-12 mechanism (2) and was the last finding this gate stood red on. Findings that are artifacts of a *test* ladder (mono audio, no ≤192 kb/s rung) are configuration, not defects, and are excluded by naming them — never by softening the gate. **The names live in `ladderArtifacts` (`internal/live/macos_gate_test.go`, untagged so `make check` compiles and tests them, #95).** Each entry carries the exact text hlsreport renders and why it is configuration; an excluded finding is still parsed, still printed in the step's detail and still in its evidence, and only the verdict ignores it. Matching drops hlsreport's own item number, which moves as items above it are fixed, and is whole-finding rather than substring, so a real finding that quotes one of these texts cannot vanish. A named exclusion that matches nothing is reported so it gets deleted. Raised from M1's `measured-not-passed` finding. | new (M1 hlsreport gaps) |
| OUT-11 | P1 | **Response compression on the delivery origin**: text documents (MPD, playlists) are served `Content-Encoding: gzip` when the client offers it; **media segments and init segments never are** — they are already compressed, and encoding them burns CPU per request, breaks byte-range requests (OUT-3, PKG-12's I-frame ranges) and defeats CDN range caching. Compression is negotiated, never unconditional. **Delivered in M3, owed from M2** (#88): the negotiation sits on `serveManifest` in `internal/output/origin.go` and covers all four documents (`dash/manifest.mpd`, `dash/timeline.mpd`, `hls/index.m3u8`, `hls/{track}.m3u8`), which also carry `Vary: Accept-Encoding` whether or not the response ends up compressed. It is deliberately not a middleware on the public listener: the init and media handlers share none of that code, and `internal/output/compression_test.go` asserts a segment offered gzip comes back plain, so a later blanket middleware fails a test rather than a player. | new (M1 hlsreport gaps) |
| OUT-12 | P1 | **Programme views over the origin's own window** (ARC-4): on the public listener, `GET /channels/{ch}/programmes` is a JSON list (`id`, `title`, `from`, `to`, `state` of `recorded`/`airing`/`next`, `playable`; `Cache-Control: no-cache`) of the channel's `ProgrammeEntry` rows, the last row per `ProgrammeID`, whose span ends after the window's floor, `now − window`, then the schedule's next; and `/channels/{ch}/programmes/{from}/…`, `{from}` the programme's start as in its ID (RFC 3339 UTC), is the channel's route tree again, its documents rendered over the programme's `[From, To)` rebased to zero, with the timing lock taken at the view instant and `?nowMS` pinning it as for live (OUT-6). A programme unknown, not yet started, or started before the floor is a 404 on its documents; in the list one started before the floor is `playable: false`, and one not yet started is left out but for the schedule's next, listed `playable: false`. `playable` means in the window (HA-4: the floor is the window, not the store's first position), not that the documents answer 200. A programme in the window is still `playable: true` while nothing in its span is complete: its first segment, or a programme wholly between the floor and the store's first position. Its documents then answer as the live route does: an unpinned request is held up to 1.5·d + chunkDuration (#338, #2677) and answers once a position is listed, else 404 "nothing is complete yet". The list is counted as `kind="programmes"` on the delivery metrics; a programme's documents keep their manifest kind and protocol, with no programme label (MON-12). Held in `internal/output/programmes.go`. | new (viewer-page epic) |
| OUT-13 | P1 | **The channel list on the public listener**: `GET /channels` (and `HEAD`) is a JSON list (`Cache-Control: no-cache`) of every channel the node holds, in `/api/streams`' order, rejected ones included, each with `id`, `state` (the content state `/api/streams` reports, `STOPPED` before a stage reports) and `programme`: `now` and `next` from the channel's planned schedule as `/api/streams` gives them, each with `title`, `start` and `duration_ms`, without the schedule's age (`observed_at`, `stale`), the block absent until the schedule is read good. Nothing else: a viewer page reads it with no credential, so a node with a control token serves it without one (SEC-1 holds: the list is a func the composition root hands the origin, and the control listener's handler is not on this port). The list is the node's own state, so `?nowMS` is not honoured. It is not yet counted in the delivery metrics (#2393). Held in `internal/output/channels.go`. | new (public-access epic) |

#### Where the build departs from an OUT row

**OUT-13 (rejected ones included).** While a reapply's leftover pipeline still runs under a rejected channel's id, the channel is absent from the list, as from `/api/streams`, until that pipeline ends, which nothing bounds: the user's decision of 2026-12-10 on #2663, held in `hub.Hub.Snapshot`.

### Archive & Retrieval Seams (ARC) — system affordance

Context: `docs/system-architecture.md` analyzes the full 24/7 + retrieval system (durable window, EPG catch-up, live-to-VOD harvest, common-copy nPVR, FAST virtual channels, MoQ FETCH). open-origin does **not** deliver those services; these requirements cut the seams so the packager slots in as its conditioning core without rework. They are design constraints on M0/M1 code, not new features.

| ID | Pri | Requirement | Maps to |
|----|-----|-------------|---------|
| ARC-1 | P1 | **Tiered `SegmentStore` seam**: the segment store (OUT-2) is specified behind one interface with tiers — RAM ring (always) → local spill (`-segdir`) → **write-through archive adapter** (interface only; object-store/packed-object backends are external components). Reads resolve across tiers through one API. Writes are keyed **`channel/{configID}/{track}/$Number$`** (ADR-0004), **idempotent**, and **strictly monotonic per `{configID, track}`** (no overlap). In HA a single **leader** writes (ADR-0003); durable tiers hold the coalesced one-fragment-per-segment form (OUT-7). **Tiers & packing (ADR-0009):** RAM ring → node ring-files (zero namespace ops; single-node/spill) → **packed objects** (shared HA archive; concatenate segments per pack, `sidx`/`mfra` index, drop whole packs — never per-segment deletes) → asset store. **Pack granularity is configurable per track class** (video/audio/subtitles), trading object count against the **crash-loss window** (audio must not use a long pack). | new (sys-arch §3, §4.B; TAMS adapter/facade at pack granularity for retrieval/interop only, sys-arch §5.1, ADR-0009) |
| ARC-2 | P1 | **Coarse eviction + harvest contract**: every durable tier evicts by whole time-partitioned units (ring-file wrap, dir-per-hour, packed objects) — **never per-segment deletes, never refcounting/pinning**. Retention beyond the window is **harvest-by-copy** by an external consumer via the read API; harvest **elides filler spans** and may **regroup** the fine grid segments into coarser VOD segments purely by manifest + `sidx`/byte-range (no re-fragmentation, ADR-0004). **Filler is not archived** — it is regenerated on demand from the Configuration by the deterministic slate generator (GEN-1/3), so the archive holds real content only; catch-up regenerates it, harvest picks a filler policy (**gapless** default / **collapsed "data missing" marker** / **as-run**). Applies to `-segdir` spill from day one (OPS-7 quota enforcement = whole-unit drops). | new (sys-arch §5; ADR-0004) |
| ARC-3 | P1 | **Externalized timeline events**: every occurrence manifest regeneration depends on — discontinuity/re-anchor (DEMUX-10/TIME-8), format-adoption version switch (TIME-6), key-period change (DRM-6/DRM-13), SCTE-35 break/program/blackout (AD-1/AD-12), channel state change (GEN-7/MON-11) — is emitted as a typed, timestamped **`TimelineEvent`** to a `Timeline` sink (in-process default; external DB adapter later). **Regenerability invariant:** any manifest over any stored interval MUST be a pure function of (grid config, init segments, timeline events, interval). | new (sys-arch §3, §6) |
| ARC-4 | P1 | **Stateless view generation**: DASH/HLS manifest code is callable as a pure function `(mediaRef, window, protocol, now) → manifest` with no hidden mutable state beyond ARC-3 inputs (formalizes OUT-6/`?nowMS`), so the same code serves in-process (OUT-1) or lifts into external view services (catch-up/start-over/virtual channels). Supports **trim-to-programme** and **reset-to-zero** (`presentationTimeOffset`/edit-list) for recordings/VOD, and wall-clock-gated availability for FAST — all as pure manifest operations, no media rewrite, with one exception (`docs/adr/0016`): a programme path serves its last position cut at the programme's end. | new (sys-arch §3, §4.B) |
| ARC-5 | P2 | **Recording seams** (ADR-0007): EPG **Programmes** on the timeline (DEMUX-12) drive **rule-based recordings** (by programme/series/keyword/time/channel); anything unmatched stays transient time-shift. A recording is a programme-scoped, **common-copy** entitlement — **no private copies** — trimmed to the programme and usually rebased to zero by the view (ARC-4), realized as **retain-in-place** (durable tier) or **export/harvest** (tight ring, ARC-2); creatable **retroactively** over still-buffered content; removable (entitlement-driven retention). Per-recording key isolation via a per-recording delivery key at transcryption (DRM-12). The recording *service* is a separate component; these are its seams. | new (ADR-0007; sys-arch §6) |

### High Availability & Clustering (HA) — multi-node

Multi-node HA is a **delivered goal** (`docs/adr/0003`) when a PostgreSQL database is configured;
without one, open-origin runs standalone on a single node. All nodes serve live active/active behind a
CDN; exactly one node (the leader) writes the shared archive.

| ID | Pri | Requirement | Maps to |
|----|-----|-------------|---------|
| HA-1 | P1 | **Deployment profiles**: **standalone** (no database server — RAM ring + `-segdir`, ADR-0002 semantics; with `-segdir` the timeline is kept in an embedded database file, `<segdir>/.state/timeline.db`, so a restart projects the log the previous run left) vs **HA cluster** (Postgres configured). Same binary; cluster mode is enabled purely by configuring the database. On one node a `postgres` block is accepted and inert, the profile reporting `configured_inert`, and the cluster profile stays the target (ADR-0017). | new (ADR-0003) |
| HA-2 | P1 | **Leader election**: per-channel leadership via a Postgres **lease + monotonic fencing `term`**; acquire an expired lease by atomic CAS; the leader renews within the TTL and **self-fences** when the lease expires without renewal. Failover ≈ lease TTL (default ~10–15 s, tunable). Bare advisory locks are insufficient (no fencing). On one node the term is a row in `<segdir>/.state/timeline.db`, taken with no lease (so no TTL, renewal or self-fence), and the Postgres lease above stays the target (ADR-0017). | new (ADR-0003) |
| HA-3 | P0 | **Write fencing**: every archive write carries the leader's `term`; the archive **rejects stale-term writes**, so a partitioned ex-leader cannot corrupt the archive. On one node, while the database takes rows, a spill write and commit read the term back from that file and refuse a stale one before a byte reaches the pack — a check before the write and not a term carried in it, and a commit by a process holding none is not checked — and the archive-side rejection above stays the target (ADR-0017). | new (ADR-0003) |
| HA-4 | P0 | **Leader-publishes / followers-adopt Timing lock**: the leader establishes and publishes the per-interval **Timing lock** (framerate, grid anchor, audio mapping) plus configurations/intervals to the Postgres timeline; **followers adopt verbatim** (no independent estimation). CMAF-Ingest channels under `anchorSource: "cmaf-ingest-tfdt"` inherit the lock from the encoder; under the default `arrival-time` they anchor on arrival (ING-14). Makes cross-node output **byte-identical by construction** (no ±1). On one node across a restart, two packagers given one anchor and one input cut the same positions byte for byte (the same-cut gate, `internal/channel/samecut_test.go`, #2260). On one node there is no follower and nothing is published to Postgres, and the leader-publishes / followers-adopt lock above stays the target (ADR-0017). | new (ADR-0002/0003) |
| HA-5 | P1 | **Content-fingerprint verification**: an anchor/numbering-independent per-segment fingerprint (rolling O(1)-row beacon) lets a follower **verify** its received content matches the adopted lock; doubles as a MON conformance signal. | new (ADR-0003) |
| HA-6 | P1 | **Failover backfill**: a follower buffers ≥ the max failover window so that on promotion it **backfills the archive gap** between leader death and its promotion — **no archive data loss**; live delivery has **zero** failover gap. | new (ADR-0003) |
| HA-7 | P0 | **Byte-identity release gate**: two nodes fed the same contribution MUST produce byte-identical media (frozen-time media-box diff, extends PKG-15) in CI + soak. Prerequisites: deterministic coalescing (OUT-7), IVs (DRM-9), and grid-aligned coordinated key rotation (DRM-13). | new (ADR-0003; PKG-15) |
| HA-8 | P1 | **Coordination substrate = the configured Postgres**; its own availability is the operator's responsibility (documented, cf. MON-8). A node cannot become leader without winning the lease, so a coordination outage stalls *failover* but never causes split-brain. | new (ADR-0003) |
| HA-9 | P1 | **Node roles & channel placement** (ADR-0013): one binary runs configurable roles (`packager` \| `view` \| `worker`, or all-in-one). Scaling by channel count = **more packager nodes**; channels are **sharded/placed across them** (config-driven or orchestrated), a channel's leader + follower(s) on **different** nodes. Stateless `view` nodes scale by request load behind the CDN; `worker` nodes by job load. | new (ADR-0013) |
| HA-10 | P1 | **Stored-format versioning**: what a node keeps under `-segdir` carries its format version — a pack its `FLXPACK` magic, the timeline database a `schema_version` on every row of every table — and a binary reads every version up to its own, so the previous version's segdir and database open unchanged (a checked-in fixture of each database version proves it). A database carrying a newer version is not opened: the run keeps its timeline in memory and marks the file untrusted with a sibling `timeline.db.untrusted`, leaving its bytes as they are. Every binary that finds that marker sets the file, with its `-wal` and `-shm`, aside as `timeline.db.broken-<time>` before reading it, whatever version wrote it, so no start replays a log older than what an earlier run served. Rollback is out of scope. | new (#2259) |

### MoQ I/O — MSF/CMSF (MOQ) — future

| ID | Pri | Requirement | Maps to |
|----|-----|-------------|---------|
| MOQ-1 | P3 | **MoQT output**: publish CMSF (CMAF chunks in MoQ objects) + MSF JSON catalog (draft-ietf-moq-msf/cmsf), one object = one chunk, UTC-modulo group IDs. | moqlivemock `pub`/`catalog`/`moqgroup` |
| MOQ-2 | P3 | **LOCMAF v0.2 alternate tracks** (delta moof) with init dedup (CMAF+LOCMAF share initDataList). | moqlivemock `locmafv02` |
| MOQ-3 | P3 | DRM (cenc/cbcs) survives CMAF→LOCMAF round-trip; MoQ subtitle tracks reuse the same CMAF sparse samples. | moqlivemock |
| MOQ-4 | P3 | **quic-go v0.61.0 + the untagged Eyevinn `webtransport-go` fork** (verified 2026-08-14 against upstream moqlivemock v0.13.0's go.mod; this document previously said quic-go v0.59.0 and webtransport-go "v0.10.0", neither of which matches — the fork carries **no tags** and is pinned by the replace directive at a commit, while upstream `quic-go/webtransport-go` is at v0.12.0). quic-go v0.59→0.60→0.61 is **breaking**: `ParseCapsule` became `CapsuleParser`, `StreamID.Type`/`.InitiatedBy` were removed, and the HTTP/3 WebTransport API was reworked — budget the port. Config: `EnableStreamResetPartialDelivery: true` on **all** QUIC configs (listeners/dialers/`http3.Server.QUICConfig`), call `webtransport.ConfigureHTTP3Server` (sets `ENABLE_WEBTRANSPORT`), `webtransport.Server.H3` is `*http3.Server`; uses the Eyevinn `webtransport-go` replace. ALPN **`moqt-16`** (confirmed in moqlivemock, alongside the older `moq-00` — tracks the targeted MoQ transport draft revision; re-verify when the draft bumps). | moqlivemock v0.13.0 go.mod |
| MOQ-5 | P3 | **MoQT input** subscribe path (reverse of publisher). | new (see ING-9) |

### Monitoring & Ops (MON)

| ID | Pri | Requirement | Maps to |
|----|-----|-------------|---------|
| MON-1 | P0 | **slog** structured logging (TextHandler, UTC, injectable); **chi** routing; **Prometheus** metrics. | dash24_7/livesim2 conventions |
| MON-2 | P0 | **Request-centric Prometheus set**: requests by `{kind, code}` (mpd/init/segment/preview/control), duration histograms; live-vs-filler labels; source-type (rtp/udp/srt/ertmp) and output-type (dash/hls/moq) labels; ingest jitter / frame-drop / format-change counters. (Necessary but **not sufficient** — see MON-11.) | livesim2/dash24_7 |
| MON-3 | P1 | **Web UI**, the operator console: a client page embedded in the binary, with no build step, over the control listener's own JSON routes and, for the player and the programme list, the delivery origin it serves under `/origin/` — stream list, input rates, format changes, error history, per-channel health, and a player that seeks over the delivered playlist, not a span of its own: HLS back `hlsWindow`, DASH back the MPD's `timeShiftBufferDepth` (#1647); **editing of Channel configs and templates** as the operator's own CUE, emitting **transactional CUE-validated updates** via the Control API's `PUT`/`DELETE` with `If-Match` (ADR-0011), and a **Restart** of the node through the Control API's `POST /api/node/restart` (behind MON-10's auth), which must carry `Content-Type: application/json` so a page on another site cannot send it, starts `serve --takeover` with the node's own arguments in a session of its own and answers 202, and the node is then taken over as OUT-8's takeover states, the old process exiting 0 once its channels have stopped and its delivery and control listeners have drained after the taker answers (OUT-8 states the window and its limit, #2487). A node that cannot be taken over (no `node.segdir` and `segdirQuota`, no hand-off socket, a takeover under way, or the node is PID 1) answers 409 with its reason as text and runs on, and a binary that cannot be started answers 500 with the error. `/api/streams` carries the serving process's `pid` and `started_at`, and, from the first press, the last press's outcome as `node.restart: {state: "taking-over" | "refused", at, reason}`; a press whose takeover ends with the old node running on is `refused`, its reason the line the node logged or the taker's exit status (#2397; user, 2026-11-25). Each of a channel's inputs states `carrying`: whether it carries the channel now, every input of a channel with no standby, and of an active/standby group the leg the redundancy arbiter last chose; the console's Restart confirm names the channels whose carrying input is SRT, eRTMP or CMAF-Ingest (#2471). The console changes nothing except through these Control API routes, and has no route of its own that changes anything (#1512). Behind auth + on the control listener (SEC-1) — and because MON-10's credential is a bearer token, which no browser prompts for, "behind auth" means **behind a proxy that authenticates the operator and sets the header**, or on a control listener bound to a management interface with no token. The node ships no login page and no session (#68; docs/runbook.md §10, Security posture). | dash24_7 landing page (extend) |
| MON-4 | P1 | **Thumbnails** via the shared **`ThumbnailGenerator`** (PKG-12 / ADR-0010; hi264/hi265 default, avcodec optional — and **required** for AV1, which has no in-process decoder, ADR-0014) — **intra-decode** of the latest IDR, throttled refresh; `/preview.jpg`. **Hardened:** decode runs over attacker-controlled bitstreams under a **hard CPU/time/memory budget**, a **panic-recovery boundary**, **at most one decode per channel concurrently** (one permit per channel, which its `/preview.jpg` and its thumbnail tiles share and no other channel does; amended, decision, user, 2026-11-16; #1604), and **skip-on-error** (no retry-loop) so a malformed IDR cannot OOM/spin the monitor or the service. **As built there is no seam and no subprocess: `internal/preview`'s in-process hi264/hi265 decoder serves `/preview.jpg` and the thumbnail tiles behind the channel's permit, and an AV1 channel gets neither (ADR-0010's 2026-10-14 addendum).** | hi264/hi265 decoder; dash24_7 preview |
| MON-5 | P1 | **Channel info**: service/provider name from the SDT, and now/next programme from the channel's planned schedule (DEMUX-12), surfaced in UI and `/api/streams`; the schedule's age is `open_origin_schedule_age_seconds`, and its now/next is served stale past twice an XMLTV file's `refresh`. In-band EIT is not read (amended, decision, user, 2026-10-22; #1294). | go-astits SDT; internal/schedule |
| MON-6 | P0 | `/healthz` (**liveness**, process up), `/metrics`, `/api/streams`; graceful shutdown (SIGINT/SIGTERM, see NFR-13). | dash24_7 |
| MON-7 | P0 | **Config**: the whole config surface (global, per-channel **Channel configs**, per-output, DRM, ad, templates, node/cluster) has a **CUE (cuelang) schema** — types, constraints, defaults, cross-field rules — validated by the **embedded cuelang Go evaluator at apply time** (ADR-0011); precedence built-in < file/DB < CLI flag still applies (expressed in CUE). **Templates are CUE definitions** (a Channel config = a template unified with overrides). Secrets referenced indirectly (OPS-5). | cuelang.org/go; dash24_7 `applyConfigFile` |
| MON-8 | P1 | **TLS modes** (pick per deployment, not "TLS everywhere"): (a) **terminated-TLS / plaintext-behind-LB** for CDN-fronted origins (common, often correct), (b) **static `-cert/-key`**, (c) **ACME/Let's Encrypt** via certmagic for directly-internet-facing origins. ACME mode must define HTTP-01 vs DNS-01, cert persistence across restarts/replicas, and LE rate-limit handling. Minimum TLS version / cipher policy defined. | livesim2 certmagic |
| MON-9 | P1 | **Multi-channel hub**: concurrent channels with per-channel isolation/failure domains; **atomic, CUE-validated, transactional hot config reload** — validate the full resulting config → commit-or-rollback (MON-7/OPS-5/ADR-0011); Control API. | dash24_7 hub; MediaMTX control API |
| MON-10 | P1 | **Auth on UI/control/ingest** (raised from P2): UI and Control API require auth; ingest endpoints authenticated; DRM key-delivery hardening. | new |
| MON-11 | P0 | **Packager-health SLI metrics** (independent of HTTP request metrics): `segment_freshness_seconds` **per track** (now − last-published-segment-end) **[primary liveness SLI]**; **missing-segment / missing-track** counters (ADR-0012); `channel_state` enum gauge `{LIVE, FILLER, DEGRADED, STOPPED}` + time-in-state; `segments_filled_total` **per track**; `segments_missed_deadline_total` — **the positions the deadline backstop gave up on**, which since GEN-4 is only the set the filler could not cover: an unfillable codec, a refused generator, or a position older than the fill's backfill bound. It moves by one per track through an ordinary whole-channel input loss on a fillable channel — the position the loss landed in, which holds real media and is completed short by the backstop — and is otherwise flat, because the fill writes every later position before the backstop can reach it — **so the ordinary case is watched on `segments_filled_total` climbing per track, beside `channel_state` = FILLER and `filler_max_duration_exceeded` (GEN-7); a rule that alerts on missed deadlines alone sees only the position an outage landed in on an AVC/AAC channel, so a ten-second outage and a ten-hour one read the same** (MON-15); `segment_production_rate` vs expected; `ring_fill` / `eviction` / `time_shift_depth` gauges (OUT-2); `ingest_clock_skew_seconds` (PTS/PCR-vs-walltime, ties to TIME-5/TIME-8); per-edge `queue_depth` + `dropped_units_total` (NFR-3/ING-11); A/V drift / re-anchor counters; goroutine-count-per-channel / leak indicator. Request histograms alone show "green" while a channel is silently dead on filler — these prevent that. | new |
| MON-12 | P1 | **Metric cardinality control**: cap label cardinality; **no high-cardinality labels** (session ID / UPID / client IP) on counters; documented metric/label naming contract. Channel IDs (operator free-text) bounded/validated. | new |
| MON-13 | P1 | **Tracing / request-ID propagation** across the control plane and external-call boundaries (ad server AD-7, OCR subprocess SUB-6, CPIX/EZDRM DRM-4) — a correlation ID / OpenTelemetry span so per-session ad/DRM failures are debuggable in prod. | new |
| MON-14 | P1 | **Readiness vs liveness**: `/readyz` reflects **actual on-grid segment production** (node has ≥1 channel producing), separate from `/healthz`. Per-channel health in `/api/streams` suitable for LB steering. A node all-on-filler with dead inputs must not report ready. | new |
| MON-15 | P1 | **Alerting & runbook**: define the alarmable condition set (input loss > N s; stuck-on-filler > N s; segment-deadline misses; key-fetch / DRM-rotation / cert-renewal failure; ring saturation; OCR/transcode subprocess crash-loop) **as first-class metrics designed for alerting**, with documented thresholds and an operator runbook. Define **SLOs**: availability, segment-availability latency, time-to-recover-to-slate. | new |
| MON-16 | P2 | **Trends from Prometheus**: the operator console charts a channel over a span of 1 m, 15 m (the default), 1 h or 12 h (the route answers up to 24 h), at 240 points and no finer than the scrape interval. It charts a channel's series in five groups: output (segment freshness and missing tracks by track; produced, missed, filled and refused segments as a rate by track), input (bitrate, datagrams, jitter, SRT latency, the mux delay's 95th percentile, the SRT round trip and the one-way latency (MON-17) and the active input by input; reordered packets as a rate by input; pull fetch failures by reason and pull hedges by outcome), timing (re-anchors per minute by cause, A/V drift, each track's offset against the timing reference track by track, clock skew by track, unanchorable units and implausible PTS as a rate by track), pipeline (dropped units as a rate by edge, queue depth by edge) and storage and retention (resident segments, evictions, spill read failures and spill bytes by track, spill packs and refused spill packs per minute by track, time-shift depth). Beside them it charts the node's own series, one line per scraped instance, since the node cannot tell which target is itself: units used against the budget, delivery and control requests by code and their 95th-percentile latency, manifest holds, ingest refusals, previews and their failures and latency, TLS expiry and renewal failures, clock slew, and the CPU, memory and goroutines of open-origin nodes only. It queries the Prometheus server named in `prometheus.url` (`query_range`, fixed PromQL templates filled with the quoted channel; the browser names a series and never writes a query). The node keeps no history of its own. A chart is the channel **as Prometheus sees it**, across every node it scrapes that runs the channel: each line is the highest node's, never a sum across nodes, because the node cannot tell which scrape target is itself. The console says why there is no chart, where the chart would be, in each of these cases: no `prometheus.url`, which the route answers with a 404 whose body names the missing key; a Prometheus that is unreachable, slow (5 s) or refuses a query; or one holding fewer than two samples of the channel in the last 5 m, which it would need to learn the scrape interval. A Prometheus that cannot be asked is a 200 whose body names the reason, never a 5xx, so it raises no A21. | Prometheus HTTP API |
| MON-17 | P2 | **Ingest timing telemetry**: what an input's own timestamps say about how it is sent, exported per input and never acted on (no alert, no threshold). **Mux delay**: on a transport-stream input (UDP, RTP, SRT), at each video PES start, the frame's PTS less the PCR last read on the program's PCR PID, as the histogram `open_origin_ingest_mux_delay_seconds{channel,input}` on buckets 0.05 s apart from 0.1 s to 2 s; the console charts its 95th percentile by input (MON-16). The difference is taken modulo the 33-bit wrap, so a wrap is not seen. At a PCR discontinuity (signalled, or a continuity break on the PCR PID), an arrival gap or a new PCR PID the reference is dropped and measuring continues from the next PCR, so no sample spans the break. **Transport latency** (#1663): on an SRT input, the connection's smoothed round trip as `open_origin_ingest_srt_rtt_seconds{channel,input}` while it is connected, and its receiver's drops and losses (libsrt's `pktRcvDropTotal` and `pktRcvLossTotal`) as the counters `open_origin_ingest_srt_recv_dropped_total` and `open_origin_ingest_srt_recv_lost_total`, all read from the connection at each scrape and the counters carried across a reconnect. Where the sender stamps its wall clock, the one-way latency `open_origin_ingest_oneway_latency_seconds{channel,input,source}`, the last reading held: arrival less the NTP time of an RTCP sender report on an RTP input's media port (`rtcp-sr`), or of the `prft` with flags 24 (stamped as it is written) before a CMAF-Ingest fragment (`prft`). It assumes both hosts NTP-synced (TIME-10); a zero stamp or one ahead of its arrival is not exported, and an input with neither stamp exports none, as UDP and eRTMP never do. The console charts the round trip and the one-way latency by input (MON-16). | new |

### Operability, Security & Deployment (OPS / SEC) — cross-cutting

| ID | Pri | Requirement | Maps to |
|----|-----|-------------|---------|
| SEC-1 | P1 | **Control-plane isolation**: monitoring UI, Control API, and `/metrics` bind to a **separate listener/interface** from the public delivery origin (OUT-1); `/metrics` is NOT exposed on the public origin port. | new |
| OPS-1 | P1 | **Admission control & per-channel resource accounting**: documented cost model (passthrough vs encrypt vs transcode vs LL), enforced max-channel / CPU / memory budgets, and **rejection (not silent degradation)** of channel creation when the node is saturated. A "channel" is not uniform — a transcode+LL+encrypt channel costs far more than passthrough. **Missing configured track at startup (ADR-0012): configurable policy — reject (don't start) or start degraded with alarms (`channel_state = DEGRADED`).** | new |
| OPS-2 | P1 | **Subprocess supervision** for OCR (SUB-6), ffmpeg/gst transcode (TRANS-2/3): supervised restart with backoff, crash-loop detection, zombie/orphan reaping, child resource limits (rlimit/cgroup), and **graceful degradation** when the subprocess is unavailable (defined fallback, not crash). | new |
| OPS-3 | P1 | **Soak / longevity test**: multi-day soak at target channel count exercising live↔filler churn, format adoption, key rotation, and LL blocking reloads; **gate releases on zero fd/memory/goroutine growth**. Plus a load test at the "tens of channels" target. | new |
| OPS-4 | P1 | **Supply-chain integrity**: `govulncheck` + container image scan in CI; SBOM per release; pinned/vendored deps (ties to NFR-10); signed release artifacts. The **OCR (gosseract→Tesseract/Leptonica, cgo)** and **go-gst (cgo)** paths are flagged for their license + cgo footprint like any build-tagged C dependency. | new |
| OPS-5 | P1 | **Config safety**: hot reload (MON-9) is **atomic, CUE-validated, and transactional** — the full resulting config is validated (cuelang) then **committed-or-rolled-back**, so invalid config is rejected and the running config retained (a typo cannot take down running channels); **secrets referenced indirectly** (env / file-ref / secret-manager), never literal (consistent with DRM-10 "keys never on disk"); **source-of-truth reconciliation resolved (ADR-0011): the CUE-validated document is authoritative and UI/Control-API mutations are transactions against it** (file for single-node, Postgres for HA). | new |
| OPS-6 | P2 | **Deployment image**: minimal/distroless multi-arch (amd64+arm64) image, **non-root**, read-only rootfs; documented Dockerfile + Helm/compose example; image-scan gate. | new |
| OPS-7 | P2 | **Disk-quota & spill behavior**: `-segdir` spill (OUT-2) and any local caches enforce a quota with eviction; defined behavior on **ENOSPC** (stop spilling / drop to memory-only / alarm) — never crash. Defined behavior for OUT-5 push-target failure. **Pack-flush durability (ADR-0009):** a pack is durable in the shared archive only once flushed, so the **crash-loss window** = pack granularity; bound it via per-track-class granularity + multipart upload, with HA follower-backfill (HA-6) as the multi-node backstop (single-node has none). | new |

#### Where the build departs from an OPS row

**OPS-3.** The row asks for a multi-day soak. `make scale-soak` defaults to
three hours (`SCALE_SOAK_SECONDS=10800`), by the user's decision of
2026-09-12, and a multi-day run is `make scale-soak SCALE_SOAK_SECONDS=259200`;
none is recorded. The requirement is not amended: the gap is carried, and the
three-hour run is clean on every gate but the window. Decided in the Makefile's
`SCALE_SOAK_SECONDS` comment; the run is criterion 7 of
`docs/internal/archive/m3-node-at-scale-verification.md`.

### Transcoding Plugin Interface (TRANS) — extension

| ID | Pri | Requirement | Maps to |
|----|-----|-------------|---------|
| TRANS-1 | P2 | Define a Go **`Transcoder`/`Engine` interface**; native passthrough is the default (no transcode). **Note the impedance mismatch:** passthrough operates on the demuxed `MediaUnit` model (MEDIA-1) while subprocess backends consume/produce encoded byte streams or raw frames — the interface must explicitly own the serialization / format-negotiation surface (pixel format, GOP-alignment contract with PKG-6, paramset re-extraction) at the process boundary rather than pretend a subprocess fits a `chan MediaUnit` signature unchanged. | new |
| TRANS-2 | P2 | **ffmpeg subprocess** backend (no cgo, isolated failure domain, supervised per OPS-2) for transcode/ABR-ladder/slate fallback; require LGPL/user-supplied binary (avoid GPL/nonfree/fdk-aac in any redistributed build). | ext:ffmpeg |
| TRANS-3 | P3 | Optional **go-gst** backend behind a build tag, isolated in a worker process (cgo build weight, crash blast-radius). | ext:gstreamer |
| TRANS-4 | P3 | **Transcode-generated** multi-bitrate ABR ladder; GOP/IDR aligned across the ladder (PKG-6). (Packager-side ABR from pre-encoded renditions is PKG-7, already MVP.) | TRANS-1 + PKG-6/PKG-7 |

---

## Non-Functional Requirements (NFR)

- **NFR-1 (Performance)** P0: mp4ff `SliceReader`/`SliceWriter` hot paths, lazy-mdat where seekable, zero-copy where possible; single-core packaging of 1080p60 well under real-time.
- **NFR-2 (Throughput/Scale)** P1: One supervised service hosts many channels (target ≥ tens of HD channels per node); bounded per-channel memory (rings); no unbounded disk writes. **Quantify**: ring depth = f(time-shift window, segment duration); the DASH/HLS/MoQ views share one byte buffer (PKG-3); include a worked per-HD-channel memory estimate (renditions × window × (full+partial segments)). "Bounded" must be a number, not an aspiration. Enforced by OPS-1. **Multi-node:** many channels → shard across multiple **packager** nodes (ADR-0013), each hosting a subset; a channel's leader/follower live on different nodes (ADR-0003).
- **NFR-3 (Backpressure & loss, per edge)** P0: Specify per pipeline edge the queue bound + overflow action + whether loss is allowed: **ingest→demux** = bounded reorder window, **drop-with-gap-accounting allowed** (ING-11); **demux→packager** = **MUST NOT drop** (block or switch to filler GEN-8); **packager→HTTP reader** = drop/disconnect slow clients freely. Measured by MON-11. This is the missing keystone of "slow consumer never stalls ingest".
- **NFR-4 (Reliability & isolation)** P0: Per-channel failure isolation via an explicit concurrency/ownership model — **context propagation** through the per-channel stage chain, defined **goroutine ownership/close discipline** (who closes each `chan MediaUnit`), a **`recover()` panic boundary per channel**, and **supervised restart** on stage failure. Seamless filler on input loss; re-anchor on GOP/format change without crashing; deterministic recovery. "Tens of HD channels" ⇒ hundreds–thousands of goroutines — cleanup discipline is written down, not implicit.
- **NFR-5 (Determinism/Testability)** P0: Injectable clock & logger throughout; `?nowMS`; golden-file tests for TS-in→CMAF-out; conformance + diff-vs-oracle in CI with the **live-origin diff strategy of PKG-15** (frozen time, media-box byte-diff, semantic manifest equivalence).
- **NFR-6 (Security)** P1: Hostile-input hardening (ING-12) as a first-class P0 requirement in M1; secrets redacted (DRM-8) and indirectly referenced (OPS-5); fail-closed DRM (DRM-10); control-plane isolation + auth (SEC-1/MON-10); no IV=KID; CPIX-driven keys; TLS per deployment mode (MON-8).
- **NFR-7 (Deployment)** P0: Single static pure-Go binary (no cgo in core; SRT-cgo, go-gst, gosseract strictly behind build tags); version stamping via ldflags; container-friendly (OPS-6); graceful shutdown (NFR-13). **One binary, roles selected by config** (`packager` | `view` | `worker`, or all-in-one for single-node; ADR-0013).
- **NFR-8 (Go toolchain)** P0: Target a **specific pinned minor (current floor: Go 1.26, dash24_7 is 1.26.3)** with a toolchain-directive policy, not an open-ended `>=` — pre-1.0 deps (NFR-10) frequently bump their `go` directive and can silently raise the floor; pin for reproducible builds. (Per-library version/date assertions throughout are point-in-time and MUST be re-verified at coding time.)
- **NFR-9 (Licensing)** P0: Core deps MIT/BSD/Apache-2.0 (mp4ff MIT, dash-mpd MIT, hls-m3u8 BSD-3, gosrt MIT, hi264/hi265/hiav1 MIT, go-astits/gortmplib/mediacommon MIT, **Comcast/gots MIT** — verified 2026-08-14 against the LICENSE file, README, and pkg.go.dev; this document previously said Apache-2.0 — x/net BSD, scte35-go Apache-2.0, cuelang.org/go Apache-2.0). **Comcast/gots' module path is `github.com/Comcast/gots/v3`** since v3.0.0 (2026-05-26); import the `/v3` path, not the unversioned one. **Do not embed GPAC** (LGPL-2.1 **with a Motion Spell commercial dual-license**) or a GPL/nonfree ffmpeg. Precise risks to avoid: (a) cgo/static-linking GPAC; (b) shipping or auto-pulling a GPL+nonfree+libfdk-aac (**non-redistributable**) ffmpeg in any image. **libsrt is MPL-2.0** (file-level copyleft with source-availability obligations for modified files) — relevant because srtgo (cgo, build-tag, ING-4) links it; state it explicitly. **gosseract** is MIT but links Tesseract/Leptonica (Apache-2.0/BSD) and pulls cgo + the Tesseract C lib — flag like go-gst. go-gst + gst-plugins-rs (MPL-2.0) only behind a build tag.
- **NFR-10 (API stability)** P1: Pin mp4ff/gortmplib (both warn pre-1.0/unstable); vendor or version-lock; wrap volatile APIs behind internal adapters. **mp4ff floor is v0.65.0** since 2026-12-14, taken with hi265 v0.6.2 and hi264 v0.12.2; it decodes the whole AudioSpecificConfig, so the AAC bounds are read off its leading fields first, and its AVC SPS offsets are signed. Every golden came back byte-identical and the oracle and fixture lanes were green. It was v0.61.0 from 2026-10-27, which hi264 v0.12.1 and hi265 v0.6.1 required, and whose HEVC SPS parse refuses a coding tree block outside 16 to 64 (#1226). It was v0.59.0 from 2026-10-13, for the `ftyp`/`styp` brands derived from the boxes (v0.57.0) and the AVC parameter-set range checks (v0.58.0), and hi264 v0.11.0's own `go.mod` required it. It was v0.56.0 from 2026-09-09, raised by adopting hi265 v0.5.0, whose own `go.mod` requires it (AV1 `av01`/`av1C` + protect-ranges in v0.54.0; AV1 metadata OBUs, AV1 CTA-608 and the breaking `sei.CEA608*`→`sei.CTA608*` rename in v0.55.0 — ADR-0014; four unbounded-allocation fixes in malformed AVC and HEVC parameter sets, and the `hevc.ParseSliceHeader` absent-field inferences, in v0.56.0). The bump was taken as an event of its own rather than inside GEN-2: every one of the 69 golden fixtures was rewritten from the new floor's output and came back byte-identical, and the oracle and fixture lanes were green — `docs/internal/archive/m3-codecs-hdr-verification.md`. **hiav1 still has no tagged release**: pin by pseudo-version and keep it behind `SlateGenerator` so an upstream API change cannot reach the packager. **A local checkout is not evidence of a version** (verified 2026-08-14): the working copies these requirements were written against lag the floors they assert — mp4ff v0.52.0 locally against the v0.55.0 floor (so no `av1` bitstream package, no `GetAV1ProtectRanges`, no `SetAV1Descriptor`, no `ivf`, and `sei.CEA608*` not yet renamed), moqlivemock v0.3.0 against the v0.13.0 that MOQ-4's claims actually come from, and hi264 v0.9.0 against v0.10.0. Resolve every version claim against the public tag, never against a local checkout.
- **NFR-11 (Interface-freeze discipline)** P1: `OutputWriter` (OUT-4), `IngestSource`+`MediaUnit` (ING-8/MEDIA-1/2), and `SegmentStore`+`Timeline` (ARC-1/ARC-3) are designed in M0/M1 against the **full** downstream requirement set (LL, multi-period, multi-track, removal, events, archive tiers, timeline regenerability) — OR explicitly marked provisional with a budgeted refactor. M0's "freeze + golden-test harness" must not calcify a happy-path interface that M5/M6/M7 then break.
- **NFR-12 (Privacy/retention)** P1: Ad session/beacon data (AD-5/AD-7) and access logs define retention + PII handling (GDPR; EU context). Session identifiers are NOT emitted as Prometheus labels (MON-12).
- **NFR-13 (Graceful drain / zero-downtime deploy)** P0: On SIGTERM, **fail readiness** (MON-14), stop accepting new sessions, **continue serving in-window segments and complete in-flight LL chunks** for a configurable drain deadline before exit — so rolling deploys don't break live players. Bare exit-on-SIGTERM is insufficient.

#### Where the build departs from an NFR

**NFR-5.** The m3-node-at-scale PRD holds the soak sampler to this
requirement: certificate expiry, the graceful-stop bound "and the soak sampler
read injected clocks where they live in-process". The sampler does not live in
the process. It is `hack/tsfeed/sample.py`, a Python script that scrapes the
node's `/metrics` from outside, and it times its run and every row with the OS
monotonic clock (`time.monotonic()`, `hack/tsfeed/sample.py:71,85`). Nothing
injects that clock, so a soak's `t` column is the host's time and a test cannot
script it. Decided in `sample.py`. This note is gap 7 of the M3 re-grade's
triage (`docs/internal/archive/audit/requirements-m3-regrade-2026-09-28.md` section 8,
2026-09-28), which recorded the deviation and left the sampler as it is.

**NFR-10.** The requirement asks for volatile APIs wrapped behind internal
adapters. mp4ff is pinned and version-locked by go.mod rather than vendored, and
it is not behind one adapter: seven internal packages import it directly —
`packager` for the mux half, `paramsets` for the parse half, and `demux/es`,
`ingest` (the CMAF-Ingest and Enhanced RTMP doors), `slate`, `preview` and
`channel`. The rule that holds is narrower: no mp4ff type crosses a package
boundary, so each importer is its own adapter and an mp4ff bump reaches no
exported signature. Stated in `docs/developer-guide.md` section 1 (the
`internal/packager` and `internal/paramsets` entries).

#### Where the build departs from an M3 PRD clause with no ID

Two clauses in the M3 PRDs' non-functional lists name no requirement ID, so no
row above is where a reader looks for them. The notes take the same shape: what
the clause says, what is built, and where that is decided. The clause is left
as written. Both come from the same triage as the NFR-5 note.

**m3-node-at-scale, "Conventions".** The clause says a red `make conventions`
still hides later targets, "so the #65 gate is a separate check that names its
file". The gate is not a separate check. Its constant-time rules, on
`ertmpDoor.routeForKey` in `internal/ingest/ertmp.go` and on `Auth.Verify` in
`internal/monitor/auth.go`, are part of the `conventions` target
(`Makefile:420-447`). Each rule names its file when it fails. But `make check`
stops at the first red target, so a red target before `conventions` means
these rules never run. Decided in the Makefile's `conventions` target.

**m3-codecs-hdr, "Gate coverage".** The clause says `make check` stays
hermetic. Two of its targets use the network. `doc-refs` fetches both remotes'
refs to prove that every commit, branch and tag a Markdown file cites is still
served, and says it skipped in a `git archive` copy and under GitHub Actions.
`alerts-test` builds promtool once per user from the pinned Prometheus module,
and that first build downloads the module. Stated for a contributor in
`docs/developer-guide.md` section 4, its opening paragraph. Decided in the Makefile's
`doc-refs` and `alerts-test` targets.

---

## Architecture Sketch

### Proposed module / package layout (`github.com/Eyevinn/open-origin`)

```
cmd/open-origin/            main, subcommands (serve/record), config precedence, slog, version
internal/ingest/         IngestSource impls: udp, rtp, srt, ertmp, (moq) + jitter/reorder + redundancy + hardening
internal/demux/          PAT/PMT/PES, codec detect, paramset SM, SCTE-35/SDT/EIT/sub/SEI routing, discontinuity detect
internal/media/          internal media model: MediaUnit, Track, Sample, ParamSets, cue model, descriptors
internal/timing/         wall-clock grid, 240000 video timescale, rational fps, A/V align, anchor/re-anchor, clock
internal/packager/       CMAF init/segment/fragment (mp4ff), emsg, sidx, prft, chunking, ABR ladder grouping, HDR boxes
internal/dash/           dash-mpd gen, SegmentTemplate/Timeline, single/multi-period policy, LL-DASH
internal/hls/            hls-m3u8 master/media, EXT-X-MAP, LL-HLS parts, interstitials, discontinuity
internal/crypto/         KeyProvider, CPIX model, cenc/cbcs (mp4ff), PSSH, deterministic IV, rotation, clearkey, fail-closed
internal/subs/           teletext (go-astisub), dvbsub decode, OCREngine, CTA-608/708 SEI, stpp/wvtt carriage
internal/ads/            SCTE-35 model (scte35-go), blackout/program-boundary, SGAI (dash+hls), VAST/VMAP, FAST, beacons
internal/gen/            SlateGenerator (hi264/hi265/hiav1 + ffmpeg fallback), AAC silence, default format, seamless ring, input-loss detector
internal/store/          tiered SegmentStore (ARC-1): ring, single-writer/many-reader, partial visibility, long-poll wake, configID-keyed + monotonic-per-track, coalesce-on-complete, spill + coarse eviction, archive-adapter seam
internal/timeline/       Configuration/Interval/filler + TimelineEvent model + Timeline sinks (ARC-3): in-process default, Postgres adapter for HA
internal/ha/             leader election (Postgres lease + fencing), Timing-lock publish/adopt, failover backfill, content-fingerprint beacon
internal/output/         OutputWriter, HTTP delivery origin (chi), chunked transfer, abuse protection
internal/moq/            (P3) MSF/CMSF publish, LOCMAF, catalog (moqlivemock-derived)
internal/hub/            multi-channel orchestration, per-channel lifecycle/supervision, admission, control API
internal/monitor/        web UI, hardened thumbnails, SDT info and schedule now/next, Prometheus (SLI), tracing, healthz/readyz
internal/transcode/      Transcoder interface + ffmpeg-subprocess (build-tag go-gst), subprocess supervision
pkg/api/                 stable types: MediaUnit, OutputWriter, OCREngine, KeyProvider, AdProvider, Transcoder, ThumbnailGenerator, SlateGenerator, SegmentStore, TimelineEvent
```

### Concurrency, store, and timing — the load-bearing contracts (read before coding M1)

- **Per-channel pipeline**: a supervised set of goroutines (ingest → demux → [transcode] → packager → store), context-cancelled together; each `chan MediaUnit` has a single owner that closes it; a `recover()` boundary per channel turns a stage panic into a supervised restart, not a process crash (NFR-4).
- **Backpressure per edge** (NFR-3/ING-11/GEN-8): ingest→demux may drop with gap accounting; demux→packager must not drop (block/filler); packager→reader may drop/disconnect.
- **Segment store** (OUT-7): single-writer/many-reader per segment, partial-readable with a length-broadcast cond for LL long-poll; **configID-keyed, monotonic per `{configID,track}`, coalesce-on-complete**; designed in M1 even though LL manifest features ship later.
- **Timing anchor** (TIME-8/TIME-10): a GOP-start IDR's NTP-wall-clock arrival snapped to the grid; re-anchored on discontinuity/encoder-restart (opening a new Interval) without moving `availabilityStartTime`; wall clock (NTP) for the grid anchor, the grid itself (`availabilityStartTime` + `tfdt`) for prft, monotonic for durations.
- **Configurations, intervals & HA** (ADR-0003/0004/0005): a channel is a sequence of Configurations (per-config grid; `configID` storage namespace) and Intervals (one timing anchor + at-rest key). In an HA cluster the leader opens and publishes these to the Postgres timeline and followers adopt them → byte-identical output; the store enforces monotonic per-`{configID,track}` numbering (no overlap).

### Key pluggable interfaces

```go
// Ingest: every transport normalizes into the internal media model and reports runtime events.
type IngestSource interface {
    Start(ctx context.Context) (<-chan MediaUnit, error) // primary media stream
    Events() <-chan SourceEvent                          // connection loss/reconnect/republish/discontinuity (MEDIA-2)
    Describe() SourceInfo
    Close() error
}

// MediaUnit: shared by ingest/demux/packager/gen/transcode (MEDIA-1).
type MediaUnit struct {
    TrackID        TrackID
    Payload        []byte // PES/frame
    PTS, DTS       int64
    ArrivalTS      time.Time
    RandomAccess   bool
    Discontinuity  bool
    ParamSetChange bool
}

// OCR: out-of-process, supervised; Tesseract/cloud/ML swappable.
type OCREngine interface {
    Name() string
    Recognize(ctx context.Context, b SubBitmap, hintLang string) (OCRResult, error)
}

// DRM/keys: CPIX(EZDRM/SPEKE) | Static | ClearKey. Fail-closed; deterministic IVs.
type KeyProvider interface {
    Keys(ctx context.Context, channelID string, period int) (KeyMaterial, error) // {KID,Key,IVSeed,[]PSSH,Scheme}
}

// Ads: VAST/VMAP/SGAI resolution per session, with trace context.
type AdProvider interface {
    Resolve(ctx context.Context, req AdRequest) (AdResponse, error)
}

// Transcode: default passthrough (MediaUnit in/out); subprocess backends own the byte/raw-frame boundary.
type Transcoder interface {
    Process(ctx context.Context, in <-chan MediaUnit) (<-chan MediaUnit, error)
    Capabilities() TranscodeCaps
}

// Slate: per-codec filler generation matching the Configuration's paramsets so live and slate share one init (GEN-1/2/9, ADR-0014).
type SlateGenerator interface {
    // Frames for n grid positions from `from`; hi264/hi265 emit IDR+P_Skip, hiav1 all key frames.
    Frames(cfg Configuration, content SlateContent, from int64, n int) ([]MediaUnit, error)
    Supports(cfg Configuration) bool // codec + bit depth + chroma; false → ffmpeg-subprocess fallback (TRANS-2)
}

// Output: DASH | HLS | MoQ writers share the segment store; designed for LL + multi-period + multi-track + removal.
type OutputWriter interface {
    WriteInit(track TrackID, init []byte) error
    BeginSegment(track TrackID, num int64) (SegmentWriter, error) // chunk-append + Complete()
    StartInterval(boundary IntervalBoundary) error                   // discontinuity / key-rotation / blackout
    RemoveSegment(track TrackID, num int64) error                // ring eviction
    Manifest() ([]byte, string /*contentType*/, error)
}

// Store: tiered (RAM ring → spill → archive adapter); keys channel/{configID}/{track}/$Number$; idempotent + monotonic-per-track writes; coarse eviction (ARC-1/2).
type SegmentStore interface {
    PutInit(track TrackRef, version int, data []byte) error
    AppendChunk(track TrackRef, seg int64, chunk []byte) error // hot tier; partial-readable (OUT-7)
    CompleteSegment(track TrackRef, seg int64) error           // triggers write-through to lower tiers
    Read(track TrackRef, seg int64) (io.ReaderAt, int64, error)
}

// Timeline: typed events all manifest regeneration derives from (ARC-3); KIDs and ranges, never keys (DRM-13).
type Timeline interface {
    Append(ev TimelineEvent) error // Configuration | Interval | Filler | KeyPeriod | Discontinuity | Scte35 | Programme | State
    Query(from, to time.Time) ([]TimelineEvent, error)
}
```

---

## Reuse Matrix

> **Two cited sources are unpublished and one set of cited type names does not exist.** `dash24_7`
> and `Eyevinn/hiav1` are not public repositories, and mp2ts-tools' `ElStream` / `PESData` /
> `AudioFramer` / `PCRBitrate` / `codec.go` are in no release or branch (verified 2026-08-14,
> re-verified 2026-08-31). Each is an owned risk with an impact, a gated milestone, and a closing
> condition in [`docs/internal/reuse-risks.md`](docs/internal/reuse-risks.md); the rows below say so where they cite
> them. **`Eyevinn/hi265` was the third and is now published** — v0.5.0, tagged 2026-08-25, verified
> 2026-08-31 — so its rows cite a pinnable version. Every other row in this table was re-verified
> against public tags on 2026-08-14.

| Subsystem | Decision | How / Justification |
|-----------|----------|---------------------|
| fMP4/CMAF boxes, init/segment/fragment, emsg, sidx, prft, **cenc+cbcs**, PSSH, colr/mdcv/clli | **REUSE — mp4ff** | Pure-Go, MIT, covers every box + Common Encryption incl. cbcs (verified: `mp4/crypto.go` has cbcs/cenc); ffmpeg/GStreamer cannot do cbcs on the DASH path; already the engine in dash24_7/moqlivemock. |
| DASH MPD generation | **REUSE — dash-mpd** | Full 6th-Ed schema incl. SCTE-35, ContentProtection, SGAI Alternative-MPD, LL-DASH; production-proven in livesim2/dash24_7. |
| HLS playlists | **REUSE — hls-m3u8** | RFC 8216bis-aligned, DateRange/Interstitials/LL-HLS/SAMPLE-AES; Eyevinn-maintained replacement for grafov/m3u8. |
| Wall-clock timing, rational fps, A/V alignment, anchor | **BUILD NEW** — lift from dash24_7 **if it is ever published** | `internal/segmenter/timing.go` is exact for all standard rates and would be extended with explicit anchor/re-anchor (TIME-8) — but **dash24_7 is unpublished** (verified 2026-08-14; `docs/internal/reuse-risks.md`), so the lift is unavailable and the mechanism is specified numerically in-corpus instead: TIME-1's grid, TIME-2's timescales, TIME-3's exact rational fps and `tfdt`, TIME-4's first-frame-≥-boundary rule. This is the **only** dash24_7 row that touches M1. |
| TS demux, codec detect, paramset SM, PCR/PTS, SCTE-35/SDT/EIT, audio framing, caption SEI | **REUSE (adapt) — Comcast/gots (primary)** | Prefer **Comcast/gots** over asticode/go-astits for finer control; adapt/fork the gots layer of mp2ts-tools. **Of the names cited here and in DEMUX-1/2/4/5, only `AvcPS`/`HevcPS` and `SignedPTSDiff` exist** — `ElStream`, `PESData`, `AudioFramer`, `PCRBitrate`, and `codec.go` are in no tagged release and not on `main` (verified 2026-08-14; `docs/internal/reuse-risks.md`), so treat them as names for work to do, not code to lift. Add E-AC-3/AC-4 detect, CTA-608/708 SEI extract, discontinuity hooks; built on mp4ff. Note gots is **MIT** and imported as `github.com/Comcast/gots/v3` (NFR-9). |
| SGAI (DASH alt-MPD + HLS interstitial), SCTE-35 emsg, session/beacon | **REUSE (copy) — livesim2** | Reference impl of Ed.6 Alternative-MPD, periodic break scheduling, pod steering, beacons, Prometheus middleware. |
| SCTE-35 binary decode | **WRAP external — Comcast/scte35-go** | Apache-2.0, maintained; clean splice_insert/time_signal/segmentation API. Verify current revision (2023r1 taxonomy) at coding time. |
| Slate/filler video | **REUSE — hi264 + hi265** (behind `SlateGenerator`); **hiav1 unpublished** | Pure-Go IDR+P_Skip matching live SPS/PPS. hi264 APIs verified at **v0.10.0**: `GenerateIDR`/`AppendPSkipFrames`/`OverlayText` — and `GeneratePicTimingSEI` (GEN-6), on untagged `main` then, is tagged in **v0.11.0** (2026-10-09); hi264 is pinned at **v0.12.1**. **`Eyevinn/hi265` is published at v0.5.0** (tagged 2026-08-25, verified 2026-08-31: MIT, pure Go, requires mp4ff **v0.56.0** and hi264 v0.10.0) and pinned at **v0.6.1**; v0.6.0 codes a P-skip against a weighted-prediction PPS (#111), with `encode.GenerateVPSSPSPPS`/`GenerateIDR`/`GeneratePSkip`/`AppendEmptyFrames`/`FillerNALU` plus `GenerateTimeCodeSEI`, and a `pkg/decoder` intra decoder that also closes the HEVC half of ADR-0010 — it has **no** exported text-overlay call, so GEN-5's text/clock is composed here from hi264's `pkg/yuv` glyphs. **`Eyevinn/hiav1` remains unpublished** (verified 2026-08-14, re-verified 2026-08-31: GitHub unreachable, absent from the org's public repos, never cached by proxy.golang.org, no local checkout; this row once said both were "verified present"). hiav1 is a tracked risk in `docs/internal/reuse-risks.md`, scheduled for **M3**, and `Supports(cfg)` returning false routes to the ffmpeg fallback (TRANS-2) — the capability degrades, it does not disappear. What hiav1 *would* contribute for AV1 (ADR-0014) — flat-colour intra key frames, SMPTE bars, text/clock, fastest of the three; but **generator-only (no decoder), no inter frames, 8-bit 4:2:0, and untagged** — hence GEN-9 at P2 and the ffmpeg fallback for 10-bit HDR. |
| AAC silence, seamless switchover, format versioning, preview, ring | **BUILD NEW** — lift from dash24_7 **if it is ever published** | What it would carry: `assets.AACSilence48kStereo`, `internal/live/ring.go`, `/preview.jpg` intra-decode, `-adopt` versioning, config precedence. **dash24_7 is unpublished** (verified 2026-08-14; `docs/internal/reuse-risks.md`), so these mechanisms stand on this document's word alone. All of them land in **M2** except the ring, which ARC-1's tier model specifies independently. |
| Teletext decode | **REUSE — go-astisub** | Complete EBU teletext decoder + WebVTT/TTML writers; adapt batch reader to live shared demux. |
| stpp/wvtt CMAF subtitle carriage | **REUSE (template) — mp4ff + livesim2** | mp4ff has stpp/wvtt/vttc/vtte; livesim2 `timesubs*.go` is a working sparse-track generator. |
| DVB-sub bitmap decode | **BUILD NEW (or ffmpeg bridge)** | No complete Go EN 300 743 decoder exists locally (stubs/constants only). |
| OCR | **WRAP external (plugin, supervised)** | Tesseract/cloud behind `OCREngine` process boundary; gosseract path is cgo+Tesseract/Leptonica — keep behind a build tag, flag license/footprint (OPS-4). |
| SRT ingest | **REUSE — Eyevinn/gosrt** | Pure-Go MIT fork in-house; srtgo (cgo, links libsrt MPL-2.0) optional behind build tag. |
| eRTMP ingest | **WRAP — bluenviron/gortmplib + mediacommon** | Purpose-built for E-RTMP v2 multitrack/HEVC/AV1/Opus; the user's existing rtmp2mp4 uses legacy yutopp/go-rtmp (no eRTMP), so this is a **net-new dependency** — verify the actual demuxable audio FourCC set before advertising ING-5 codecs. |
| RTP framing | **BUILD NEW (in-house)** | RTP for MP2T is trivial — strip the 12-byte fixed header + track sequence numbers for loss/reorder (RFC 3551, PT=33). Not worth the pion/rtp dependency; build it in-house. |
| Ingest architecture (fan-out, control API) | **STUDY — MediaMTX** | Blueprint for protocol-agnostic publisher/reader with bounded queues. **Caveat:** MediaMTX drops the slow *reader*, correct for a router but WRONG demux→packager — adopt its fan-out but apply per-edge loss policy (NFR-3). Import its libraries, not the server. |
| VAST/VMAP + ad-server proxy | **WRAP + emulate — haxqer/vast, nc-vastdeco, ad-normalizer** | haxqer for VAST≤4.2 structs; nc-vastdeco for proxy/caching pattern (use slog); ad-normalizer (Go) for creative-normalization design. |
| DRM key exchange (CPIX/SPEKE) | **BUILD NEW + port ezdrm-tmp** | No Go CPIX lib locally (verified ezdrm-tmp vendors mp4ff + has video/audio encrypt glue); port EZDRM glue but **replace IV=KID/single-key** with CPIX-driven keys + deterministic IVs (DRM-9), mTLS transport. |
| MoQ output (MSF/CMSF/LOCMAF) | **REUSE (P3) — moqlivemock** | Catalog/track binding, LOCMAF v0.2 (moved out to the standalone `Eyevinn/locmaf` module at moqlivemock v0.12.0), wall-clock groups; **quic-go v0.61.0 + the untagged Eyevinn webtransport-go replace, ALPN moqt-16** (verified 2026-08-14 in **upstream v0.13.0's** go.mod — not the older local checkout, see MOQ-4); publisher-only (build subscriber for input). |
| Transcode/ABR | **WRAP external (optional) — ffmpeg / go-gst** | Behind `Transcoder`; subprocess ffmpeg default; never cgo in core; avoid GPL/nonfree builds. **Note:** packager-side ABR (PKG-7) does NOT use this — it is for transcode-generated ladders only. |
| Packaging conformance | **WRAP external (oracle) — Shaka / GPAC / mediastreamvalidator** | Diff media boxes (frozen time) + validate manifests semantically (PKG-15); never embed (C/LGPL/non-Go). |

---

## Roadmap

**Milestone 0 — Skeleton & conventions (P0 infra)**
ING-8, MEDIA-1, MEDIA-2, MEDIA-4, OUT-4, ARC-1, ARC-3, ARC-4, HA-1..HA-4 (interface design), MON-1, MON-6, MON-7, NFR-1, NFR-4, NFR-5, NFR-7, NFR-8, NFR-11: module layout, chi+slog+Prometheus, config precedence, injectable clock/logger, version stamping, golden-test harness, **interfaces designed against the full downstream set (OutputWriter LL/multi-period/multi-track/removal; IngestSource events; MediaUnit shape; configID-keyed monotonic SegmentStore; TimelineEvent taxonomy incl. Configuration/Interval/filler; leader-election + Timing-lock publish/adopt seams; stateless view signature) — not happy-path frozen**, per-channel supervision/recover skeleton.

**Milestone 1 — Simplest end-to-end pipe + foundations (UDP/RTP TS → CMAF → DASH+HLS, multi-rendition, hardened)**
ING-1, ING-2, ING-3, ING-11, ING-12, DEMUX-1..5, DEMUX-10, TIME-1..4, TIME-8, TIME-9, TIME-10, PKG-1..7, PKG-14, PKG-15, OUT-1, OUT-2, OUT-7, MEDIA-4, ARC-1, ARC-2, ARC-3 (initial emission: discontinuity/re-anchor, version switch, state), MON-2, MON-11, NFR-3. Deliverable: a UDP/RTP TS channel served as conformant unified DASH+HLS on the wall-clock grid with a **pre-encoded ABR ladder**, correct PTS→grid anchoring + discontinuity re-anchor, **hostile-input fuzzing of the demux as it's built**, the segment-freshness/channel-state SLIs, the single-vs-multi-period policy fixed, and the LL-capable store concurrency model in place (LL manifests later) — built as the first two `SegmentStore` tiers with coarse eviction and timeline-event emission from day one. The **Configuration/Interval model**, per-config grid, `tfdt` = grid-presentation-start (signed CTO / constant elst), framerate lock, deterministic audio→segment mapping, the monotonic no-overlap store, and the `AnchorSource` hierarchy are established here. Diffed against Shaka/GPAC with frozen time.

**Milestone 2 — Resilience, slate & operability (always-on channel)**
GEN-1, GEN-3, GEN-4, GEN-5, GEN-7, GEN-8, DRM-5, MON-3, MON-4, MON-5, MON-14, MON-15, SEC-1, MON-10 (UI/control auth), DEMUX-6, NFR-13, OUT-8, OUT-10, OUT-11. Deliverable: seamless live↔filler with a real input-loss detector (timeout/hysteresis/partial-loss/max-filler), partial-GOP policy, hi264 slate, AAC silence, Clear Key (CI), **hardened** thumbnails, SDT info, basic web UI behind auth on an isolated control listener, readiness vs liveness, alert/runbook surface, graceful drain, and the HLS Authoring Specification gate closed (OUT-10/OUT-11 — M1 measured four Must Fix findings and deferred them without an owner; three were scheduled here and **none of the three closed in M2**: the renderer's half of `LANGUAGE` was already there, but the finding stood until a test ladder declared one, and `EXT-X-INDEPENDENT-SEGMENTS` was not emitted at all. All three landed in M3, as #87 (OUT-10) and #88 (OUT-11). The fourth is PKG-12's I-frame playlist in M3).

**Milestone 3 — More ingest, redundancy, HDR (SRT, eRTMP)**
ING-4, ING-5, ING-6, ING-13, ING-14, GEN-2, GEN-9, TIME-5, TIME-6, DEMUX-13, PKG-13, MON-9, MON-8, OPS-1, OPS-2, OPS-3, OPS-5, PKG-12 (mechanism 2, I-frame playlist, only), OUT-10 and OUT-11 (both owed from M2). Deliverable: SRT, eRTMP, and **DASH-IF CMAF-Ingest** (the clean deterministic Tier-1 anchor) contribution with jitter buffer, input redundancy/failover, HEVC slate (hi265) and **AV1 slate (hiav1, GEN-9)** behind the `SlateGenerator` seam, HDR colour signaling (rides with HEVC; AV1 metadata OBUs), drift/format-adoption, codec-coverage expansion (E-AC-3/AC-4/**AV1 `av01` detect+package**, ADR-0014 — paired with eRTMP so ingest/package claims stay consistent), multi-channel hub with admission control, atomic config reload, subprocess supervision, soak test, TLS modes.

**Milestone 4 — Encryption/DRM (production, fail-closed)**
DRM-1, DRM-2, DRM-3, DRM-4, DRM-5 (owed from M2), DRM-7, DRM-8, DRM-9, DRM-10, DRM-12, DRM-13, NFR-6. Deliverable: cbcs (+cenc) multi-DRM via CPIX/EZDRM with PSSH + MPD/HLS signaling; FairPlay-cbcs-on-HLS constraint enforced; **DRM-10 fail-closed is a gating requirement**; deterministic IVs; mTLS CPIX; secrets handling; encrypt→transcrypt→decrypt round-trip in CI; key periods recorded as timeline events.

**Milestone HA — Multi-node high availability** (seams cut in M0/M1; mechanism delivered here, after M4's deterministic IVs land for the encrypted-channel byte-identity gate)
HA-1..HA-8. Deliverable: Postgres-backed per-channel leader/follower — lease + fencing `term`; the leader establishes and publishes the per-interval **Timing lock** (framerate / anchor / audio mapping) + configurations/intervals to the timeline and **followers adopt verbatim**; content-fingerprint verification beacon; failover backfill (no archive data loss, zero live-delivery gap); and the **two-node byte-identical media** release gate in CI + soak (extends PKG-15). Standalone (no database) remains the default single-node profile.

**Milestone 5 — Ad signaling & SGAI**
AD-1..7, AD-11, AD-12, PKG-11 (its pack `mfra` landed early, with the spill tier, on 2026-10-30; `sidx` and `emsg` remain). Prereq: PKG-14 single-vs-multi-period policy already decided in M1. Deliverable: SCTE-35→SGAI for DASH (Alternative-MPD) and HLS (Interstitials) with VAST connection, correct PO/Ad segmentation taxonomy, blackout/program-boundary enforcement, GOP-snapped wrap-aware splices, session/beacon tracking with trace IDs (MON-13) and retention/PII (NFR-12).

**Milestone 6 — Subtitles, captions & low-latency**
SUB-1..7, SUB-9, DEMUX-9, PKG-9, PKG-10, OUT-3, OUT-9, PKG-12 (mechanism 1, tiled thumbnails, landed in part by epic #477, narrower than this clause as ADR-0010's 2026-10-14 addendum records; mechanism 2 landed in M3). Deliverable: teletext→stpp/wvtt, DVB-sub+OCR plugin, **CTA-608/708 SEI extraction (the common live-caption path, P1)** + accessibility/forced signaling, LL-DASH/LL-HLS chunked delivery on the M1 store, blocking-reload abuse protection, trick-play thumbnails.

**Milestone 7 — FAST/VAST channels & advanced ads**
AD-8, AD-9, AD-10, DEMUX-12, DRM-6, DRM-11, SUB-8. Deliverable: VOD2Live FAST channels from clips with creative normalization + EPG, multi-period SSAI fallback, key rotation, clear-lead.

**Milestone 8 — Hardening & supply chain (cross-cutting closeout)**
OPS-4, OPS-6, OPS-7, MON-12, MON-13 (where not yet landed). Deliverable: govulncheck/SBOM/signed releases, distroless multi-arch non-root image, disk quota/ENOSPC behavior, cardinality control. (Most security/observability lands earlier in M1–M3; this milestone closes the productization gaps.)

**Milestone 9 — Transcoding extension**
TRANS-1, TRANS-2, TRANS-4 (then TRANS-3). Deliverable: Transcoder interface (with explicit byte/frame boundary) + ffmpeg-subprocess backend + transcode-generated ABR ladder.

**Milestone 10 — MoQ I/O**
MOQ-1..5, ING-9, TIME-7. Deliverable: MSF/CMSF + LOCMAF MoQT output (and subscribe input) reusing moqlivemock with verified quic-go v0.59 config.

---

## Requirement IDs with no code anchor

The IDs below are declared above and appear in no `.go` or `.cue` file in this
tree. Most are unbuilt roadmap — `SUB-*`, `DRM-*`, `MOQ-*` and `HA-5..9` are
waiting on the milestones they are listed under — and the list exists so that a
reader who meets one of them elsewhere can tell that case from a shipped one.
The ID namespace is cited as authority throughout the source, and a `Governed
by:` line states the scope a package owns rather than what it has delivered:
`internal/ingest` cites `ING-1..16`, and ING-9 (MoQT input) and ING-10 (RTSP)
are on this list.

It is a mechanical fact and not a verdict. An ID leaves the list the moment it
is first *named* in Go or CUE, which is not the moment the requirement is met;
and a requirement carried by something other than Go — NFR-9's licence policy
lives in `make conventions` and in review — stays on it while being honoured.
Read a line here as "nothing in the code claims this", which is the claim a
citation would otherwise make on its own.

`make conventions` fails while this list and the tree disagree, in either
direction, so it cannot go stale: naming one of these in code fails the gate
until the ID is struck, and declaring a new requirement fails it until the ID is
added.

<!-- BEGIN UNBUILT: checked by make conventions -->
```
AD-11
DEMUX-7, DEMUX-8, DEMUX-11, DEMUX-14
DRM-1, DRM-4, DRM-5, DRM-7, DRM-9, DRM-10, DRM-11, DRM-12, DRM-14
HA-5, HA-6, HA-7, HA-9
ING-9, ING-10
MON-13
MOQ-2, MOQ-3, MOQ-4, MOQ-5
NFR-8, NFR-9, NFR-12
OPS-4
OUT-5, OUT-9
PKG-8
SUB-1, SUB-2, SUB-3, SUB-4, SUB-5, SUB-6, SUB-8
TIME-7
TRANS-1, TRANS-3, TRANS-4
```
<!-- END UNBUILT -->
