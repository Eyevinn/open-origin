# open-origin — User Guide

open-origin is a live **origin packager**: one Go binary that takes a live feed (MPEG-2 TS over UDP,
RTP or SRT, Enhanced RTMP, DASH-IF CMAF-Ingest, or HLS pull) and serves it as **DASH and HLS**. An
input that stops is replaced by generated slate on the same grid, and a channel that declares its
format goes on air before its first packet (section 6).

---

## 1. The one idea that explains everything else

open-origin replaces state with arithmetic. Time is a fixed grid of slots since the Unix epoch, and
**segment N always covers wall-clock time `[d·N, d·(N+1))`**. So restarts recompute "now" instead of
recovering a counter, a segment's number *is* its time, and manifests are pure functions: add
`?nowMS=<unix-millis>` to any manifest URL to see it as it was then.

In exchange **the encoder must put an IDR on every segment boundary**: at 25 fps with 2 s segments,
`-g 50 -keyint_min 50 -sc_threshold 0`. A feed that breaks this is refused by name, at start or
mid-run, and the channel stays failed until the encoder is fixed and the channel restarted.
`CONTEXT.md` has the vocabulary (Configuration, Interval, filler span).

## 2. What works today, and what does not

**Works now:**

- Ingest over UDP unicast and multicast, RTP, SRT (listener or caller), Enhanced RTMP v2,
  CMAF-Ingest and HLS pull, with hot/standby redundancy on any of them (section 6.9). Corrupt input
  degrades; it never crashes the process.
- Chunked CMAF packaging of H.264 and HEVC video (B-frames included) and AAC-LC, AC-3 and E-AC-3
  audio. HE-AAC is not packaged as HE-AAC: set the encoder to LC. On eRTMP, CMAF-Ingest and HLS
  pull a header naming it is refused (`init-unpackageable`). On SRT, UDP and RTP its ADTS header
  says LC, so it is packaged as LC (`mp4a.40.2` at the core rate, half the output rate) and, like
  44.1 kHz, gets no slate; a player whose decoder ignores SBR plays only that core.
- DASH (`manifest.mpd`, `$Number$`; `timeline.mpd`, SegmentTimeline by `$Time$`) and HLS from the
  same bytes. On `hls-program-date-time`, `manifest.mpd` is the SegmentTimeline document. Every
  segment carries a grid-stamped `prft`, so two nodes write identical bytes.
- Colour signalling read from the bitstream, never configured (section 5).
- The SCTE-35 cues of a transport-stream input, stated in both manifests (section 5).
- ABR ladders without transcoding, encoder restarts and format changes mid-stream, time-shift backed
  by a RAM ring and a disk spill tier.
- Validation, live reload, editing over the API or the operator console, graceful drain, health and
  readiness, and `open_origin_segment_freshness_seconds`, the metric that says a channel is alive.
- Slate for AVC, HEVC, AAC and two Dolby shapes (section 6.8), cold start on slate (6.5), and a
  `gopPolicy` for broken GOPs (6.7).

**Not yet built:** AV1 slate (an AV1 channel goes `DEGRADED` with every video position gapped
through an outage), AV1 and VP9 ingest, SMPTE 2022-1/-7 and hot/hot merging (ING-7), DRM, ad
insertion, segment boundaries at SCTE-35 splice points, subtitles, low-latency modes, FAST channel assembly and its programme metadata (AD-9),
recordings (ARC-5), multi-node HA and MoQ.

**Known rough edges:**

- **Give dash.js `timeline.mpd`.** dash.js 4.7.4 can stall for good on a 404 for a position
  `manifest.mpd` implies but no track has, and can stall once for 2 s if it loads `manifest.mpd` in
  a channel's first ~2 s. `timeline.mpd` is re-read twice a segment: one request per second per
  viewer at `d` = 2 s.
- A frame-rate change with no timestamp jump and no new parameter set is not noticed (DEMUX-10).
- A ladder with mixed frame rates declares the anchoring leg's rate on every variant.
- AAC segments hold whole frames, so they are within one frame of `d` (94, 94, 94, 93 frames at
  48 kHz and 2 s), not exactly `d`. No edit list is written, so an audio segment's `tfdt` is its
  first frame's own decode time, up to one AAC frame (21 ms at 48 kHz) after `d·N` (TIME-4's note).
- A slate-only cold-started channel advertises a measured `AVERAGE-BANDWIDTH` far below its declared
  `BANDWIDTH`.
- A hidden timestamp step opens one discontinuity. A step that lands on a keyframe and re-anchors
  there costs no position; otherwise it costs up to one segment under a frame, and up to two of
  video and one of audio at a frame or more, listed `EXT-X-GAP` (ADR-0008's correction of
  2026-10-19 and its input-contract addendum of 2026-10-28).
- A segment request past a programme's end, on its programme path after To, is held and answers
  404 at To + 3·d (6 s at `d` = 2 s), once `manifest.mpd` is static: dash.js meeting that 404 sooner
  can never end the stream. A drain answers every held request at once. At `d` ≥ 10 s a
  hold can last 30 s or more, and a CDN whose origin timeout is shorter answers 504 instead of the 404.
- What an input must do, and the open limits: [Input requirements](#input-requirements).

## 3. Quickstart: your first live channel

**Prerequisites:** the Go toolchain `go.mod` names, Python 3 and Node 18 or later for the full check,
and `ffmpeg` for a feed.

```sh
make check        # the one command CI runs
make build        # produces ./open-origin
```

**Start the feed first.** A channel has a start deadline of five segments (10 seconds at the
default 2-second segment), and missing it is permanent:
the channel does not restart and will not recover when the feed shows up. Only the log and
`/api/streams` say so (`"lifecycle": "failed"`, `no input at udp://…`); restart the node once the
feed runs. A channel that declares its whole format (section 6.5, `examples/cold-start.cue`) goes on
air on slate instead and has no deadline.

```sh
ffmpeg -re -f lavfi -i "testsrc2=size=1280x720:rate=25" \
  -f lavfi -i "sine=frequency=1000:sample_rate=48000" \
  -c:v libx264 -g 50 -keyint_min 50 -sc_threshold 0 -c:a aac -b:a 128k \
  -f mpegts "udp://127.0.0.1:5000?pkt_size=1316"
./open-origin serve -config examples/single-track.cue          # in a second terminal
```

The control port (8080) and the public port (8081) are separate by design:

```sh
curl localhost:8080/readyz
curl -s localhost:8080/api/streams | jq
curl -s localhost:8080/metrics | grep -E 'segment_freshness|channel_state'
curl -s localhost:8081/channels/demo/hls/index.m3u8
curl -s localhost:8081/channels/demo/dash/manifest.mpd
ffplay 'http://127.0.0.1:8081/channels/demo/hls/index.m3u8'
```

`SIGTERM` fails readiness, drains, and lets each channel finish its segment within
`listeners.drainTimeout`, so a stop takes up to one segment duration; the seal of the open packs
that follows has a bound of its own and can run past `listeners.drainTimeout` (runbook section 13).
Meanwhile every door refuses a new session as `draining` and keeps the live ones until their channel
stops. The console's **Restart** (`POST /api/node/restart`, with a JSON body) does not drain: it
starts `serve --takeover` with the node's own arguments, which takes the node over as in section 8,
and the old process then exits with status 0. A node that cannot be taken over refuses the press
with its reason and runs on (section 8, "Restart from the console").

### Trying the awkward moments by hand

Watch each through the player page (section 4). The always-on cases are in section 6.

| Scenario | Do this | You should see |
|---|---|---|
| **ABR ladder** | Run the three-leg command in `examples/abr-ladder.cue`'s header; force switches | one DASH and one HLS ladder; switches without a stall |
| **Encoder restart** | Kill ffmpeg and start it again | `open_origin_reanchors_total` +1, one discontinuity, the start time unmoved (developer guide §8.16) |
| **Packager restart** | Restart the node, ffmpeg running | the same grid; the DVR window empty unless `node.segdir` is set (section 8) |
| **Resolution change** | Restart the feed with another `-s:v` | a new Configuration: new inits, a new Period, `EXT-X-DISCONTINUITY` and a second `EXT-X-MAP` |
| **Time-shift** | `window: "10m"` and scrub back, or add `?nowMS=` | older segments read back from disk byte-identical; after a `SIGKILL` whole packs survive |
| **Input loss** | Kill a leg or the feed, then restore it | `DEGRADED`, then `FILLER` after `lossTimeout`, freshness under `d`, no `EXT-X-GAP` |
| **Late return** | Drop and restore a buffering relay before SRT | a new session re-anchors once; a return within one session costs short positions (runbook [A7](runbook.md#a7-spans-the-archive-refused)) |
| **Corrupted input** | `test/tsfeed/tsfeed.py` with a corruption plan | logs, concealment, `DEGRADED`, never a restart; a damaged SPS can cost two Configuration boundaries |
| **RTP loss and reordering** | `tsfeed.py --transport rtp` with loss and reordering | swaps reordered in a 16-datagram window, holes counted as ingest loss |
| **Drifting clock** | `tsfeed.py --ppm` | nothing corrected; `open_origin_ingest_clock_skew_seconds` grows (runbook [A16](runbook.md#a16-ingest-clock-skew)) |
| **Multicast** | `examples/multicast.cue` (a group address and an `interface`) | consistent playlists; one host does not prove the network half |

## 4. Watching it in a real browser

The origin serves media and no HTML. Every answer carries `Access-Control-Allow-Origin: *` and
`Access-Control-Expose-Headers: Date, Open-Origin`, so a JS player on any page reads it and those two
headers. `Open-Origin` names the build that made the answer, as `v0.3.0, date: 2027-01-01` with the
date of its commit; a front that should not show it strips it. To get a page, the repo ships a small
server for one; the page's `origin=` points its players at the origin:

```sh
npm ci --prefix test/player                     # one-time: pins hls.js 1.5.20 + dash.js 5.2.1 locally
./test/player/serve.py --port 8000
open 'http://127.0.0.1:8000/?channel=demo&origin=http://127.0.0.1:8081'          # hls.js and dash.js side by side
open 'http://127.0.0.1:8000/native.html?channel=demo&origin=http://127.0.0.1:8081'   # Safari's built-in HLS engine
```

The page gives each player a rendition-switch button row and a live counter of `waiting`/`stalled`/
`error` events — the numbers the automated verification also uses to decide pass/fail.

This same setup is what `make player-check` and `make safari-check` drive against a channel you
started; they start none of it for you.

To list a node's programmes and play one live, from its start or recorded, run
`./viewer/serve.py --delivery http://127.0.0.1:8081` (its README has the rest). The page
reads the public listener only, its channel list included (`GET /channels`), and its proxy holds
no credential, so a page served from it never carries a secret.

## 5. Configuring channels

Configuration is a **CUE** file, applied transactionally: an invalid document changes nothing. Every
file in `examples/` is a working, commented document the tests load: `minimal`, `single-track`,
`abr-ladder`, `srt-abr-ladder`, `contribution-doors`, `redundant-inputs`, `filler`, `cold-start`,
`cold-start-hevc`, `dvr-spill`, `multicast`, `three-channels`, `capacity-limited`, `view-node` and
`ha-profile`.

```cue
channels: demo: {
  inputs: main: {
    address: {transport: "udp", host: "127.0.0.1", port: 5000}   // or "rtp"; never sniffed
    tracks: [
      {name: "v720",   kind: "video", bandwidth: 4_000_000},
      {name: "a-main", kind: "audio", bandwidth: 128_000},
    ]
  }
  segmentDuration: "2s"      // a whole number of frames; the IDR cadence must divide it
  chunkDuration:   "500ms"   // sub-segment chunks readable at the live edge
  window:          "60s"     // the depth the node keeps and DASH advertises; sizes the RAM ring (unset: 4h with node.segdir)
}
```

- **`segmentDuration` must be a whole number of frames** and at least `"1s"`, written exactly. 29.97,
  59.94, 23.976 and 47.952 fps want `"2.002s"` (or 4.004, 6.006); 25 and 30 fps do not fit
  `"2.002s"`. With `frameRate` declared the loader refuses a misfit; without it the channel never
  goes on air, and its reason offers a duration that fits.
- **Changing `segmentDuration` is a stream restart for HLS**: the media sequence jumps and the
  playlist restarts at one segment. DASH keeps the old Configuration as its own Period; give dash.js
  `timeline.mpd`. Do it in a maintenance window.
- **Channel ids are storage keys too**: the store folds each id to one path element, writing every
  character outside `A-Z a-z 0-9 . _ -` as `_`. Two ids that fold to the same element (`news 1` and
  `news_1`) would share one configuration record and one pack directory, so the loader refuses the
  configuration, at start and at reload, naming both ids and the shared element.
  The fold keeps case, so `News` and `news` both load; on a case-insensitive volume (macOS's
  default) they are one directory and write over each other. Keep ids apart by more than case.
- **Track names are storage keys**: unique per channel, and never ending in `-iframe` or `-thumbs`.
  The same fold applies: `v 1` and `v_1` on one channel are refused.
- **Bandwidths are floors**: manifests state the larger of the declared and the measured peak.
- **`startPolicy: "strict"`** (default) fails the channel at start if a declared track never
  arrives; `"degraded"` goes on air without it. Either fails if no track arrives.

**Live reload:** edit the file, then `kill -HUP <pid>`. An invalid edit changes nothing; a valid one
reconciles only the channels it touches. Listener fields (except `drainTimeout` and
`listeners.rtmp.streamKeyRef`), `logging.handler`, `logging.utc`, `node.segdir`, `node.segdirQuota`
and `node.timingInvariants` apply only on restart: the node lists them under
`takes_effect_on_restart` and logs a WARN. An edit is refused when it adds or changes an unreadable
secret reference, puts a udp or rtp input on the SRT door's running port, or adds an input behind a
door the node did not bind. Secret rules: runbook [section 10](runbook.md#10-security-posture).
Pre-flight a document two ways, each writing nothing.

```sh
open-origin validate -config mychannels.cue
curl -X POST --data-binary @mychannels.cue localhost:8080/api/config/validate
```

`open-origin validate` is the loader alone: "Load -config with serve's loader and exit: 0 if accepted,
1 with the refusal". It resolves no secret, reads no schedule, binds nothing and touches no segdir,
and needs no running node, so it says what a start would refuse on the document and nothing about
the machine; a config repository can gate its CI on it. `POST /api/config/validate` asks a running
node, which loads the document as a `SIGHUP` would: it also resolves what the document names outside
itself, such as a secret reference the node can no longer read, and answers field by field.

The route applies a channel's first playlist read the node holds, as a `SIGHUP` would. An `hls-pull`
channel that leaves `segmentDuration` to its source and has no read yet is
valid with one warning at its `segmentDuration`, naming the fields whose rules wait for that read
(`window`, `hlsWindow`, `presentationDelay`, `chunkDuration`, `segmentDuration` itself, the node's
`readiness.freshnessBound`, and `filler.maxDuration` while `filler.lossTimeout` is left at its default
of twice `segmentDuration`): a read they refuse holds the channel out as `awaiting_first_read` and is
made again.

The five `/api/config` routes edit the document, one channel or one template as `If-Match`
transactions (section 7).

### Fields the examples leave at their defaults

Per-channel fields go on a channel or a template; the rest are node-level. `internal/config/schema/`
argues each default.

| Field | Default | What it decides |
|---|---|---|
| `chunkDuration` | `"500ms"` | the CMAF chunk target, readable at the live edge; at most `segmentDuration` |
| `window` | `"60s"`; `"4h"` on a node running with `node.segdir` | the depth the node keeps and DASH advertises (`timeShiftBufferDepth`). The 4h default follows the disk tier the node started with, not the document: a reload that adds `node.segdir` keeps `"60s"` until the restart. At least ⌈3 × target ÷ `segmentDuration`⌉ + 2 segments (RFC 8216 §6.2.2): `"10s"` at `"2s"`. With `thumbnails: true` the floor and default are higher, in whole image sheets: `"94s"` at `"2s"`, `"121.6s"` at `"3.2s"`. A shorter one is refused, naming the figure |
| `hlsWindow` | 15 × `segmentDuration`, at most `window` | how much of `window` the HLS playlists list; older segments in `window` still serve by URL. A reload applies it. **Raise it in a maintenance window**: the media sequence moves back, which RFC 8216 forbids. Lowering is safe |
| `presentationDelay` | 2 × `segmentDuration`, plus the playlists' target duration on an `hls-program-date-time` channel | the DASH documents' `suggestedPresentationDelay`: how far behind the live edge a player sits. At least 2 × `segmentDuration`, at most `window` less one `segmentDuration`. A reload applies it to the next manifest; a player picks it up when it next loads |
| `heartbeatInterval` | `"5s"` | the cadence of `heartbeat_age_ms` and `open_origin_channel_heartbeat_age_seconds` |
| `anchorSource` | `"arrival-time"` | how the grid is anchored: also `"cmaf-ingest-tfdt"` (fragments within 2·`d` of their position) and `"hls-program-date-time"` (all inputs `hls-pull`); the other schema values are refused as not implemented |
| `carriage` | `"out-of-band"` | `"out-of-band"` writes `avc1` with the sets in the sample entry (encrypted, Safari); `"inband"` writes `avc3` with sets in every sync sample (resilient contribution) |
| `thumbnails` | `false` | scrub-bar thumbnails (below). Adds one unit of weight, raises `window` and so the RAM ring (36.8 MB rather than 23.5 MB for a 3 Mbit/s ladder at 2 s). Editing it restarts the channel |
| `periodPolicy` | `"configuration"` | one DASH Period per Configuration, or under `"interval"` also one per re-anchor that moved the map (`cfg-<C>-i<I>`). A reload applies it from the next Interval. HLS is the same either way |
| DASH `minimumUpdatePeriod` | `d` on `manifest.mpd`, `d`/2 on `timeline.mpd` | not a field: both are `d`/4 for two segments either side of a Configuration's handover or, under `periodPolicy: "interval"`, a re-anchor's Period, so a client learns of the boundary before it lands |
| `inputs.<name>.tracks[].language` | none | an RFC 5646 tag. Left out, audio `EXT-X-MEDIA` has no `LANGUAGE`, which Apple's `hlsreport` grades Must Fix |
| `inputs.<name>.tracks[].pid` | none | which of two same-kind streams on a TS input a track is |
| `inputs.<name>.tracks[].reference` | `false` | marks the channel's reference video, the rendition whose keyframes alone move the map; left out, the first video track declared, inputs in name order. One video track only: a second marked track or a marked audio track is refused. A standby redeclaring it marks the same track. Marking, moving or clearing it opens a new Configuration |
| `node.role` | `"all-in-one"` | `"packager"` is the same; `"view"` and `"worker"` run no channels |
| `node.restart` | `base: "1s"`, `factor: 2`, `cap: "60s"`, `stableFor: "5m"`, `maxIn: 5`, `window: "10m"` | a failed channel's backoff; past `maxIn` in `window` it stays `failed` until a SIGHUP (runbook A13, A14) |
| `node.timingInvariants` | `false` | judges the timing stage's state invariants after every unit on every channel, and once when the channel stops, and counts each that breaks on `open_origin_timing_invariant_violations_total`, with one WARN per invariant, not logged again while this anchor is in force; nothing else changes. On in the live test suite, off by default; restart |
| `node.postgres.leaseTTL` | `"15s"` | the leader lease's time to live; failover takes about this long. The `postgres` block is accepted and unused until HA, so this has no effect yet |
| `readiness.policy` | `"node"` | `/readyz`: some channel `LIVE` and fresh (`node`), every channel (`strict`), or every channel publishing, slate included (`freshness`) |
| `readiness.freshnessBound` | `"10s"` | how stale a track may be and still count; longer than every `segmentDuration` |
| `preview.cadence` | `"10s"` | at most one `/preview.jpg` decode per channel per period |
| `preview.deadline` | `"2s"` | one preview or tile decode, permit wait included; overruns count as `budget`. It bounds the answer, not the decode: an overrun decode runs on and keeps its channel's permit until it returns, so that channel's previews and tiles wait behind it (MON-4's "hard" budget, as built) |
| `preview.maxPixels` | `8912896` (4096×2176) | the largest picture a preview or tile decodes |
| `prometheus.url` | none | the Prometheus server the operator console's trends query (MON-16): an absolute http or https URL with no credential, query or fragment in it; a path prefix is kept (`http://proxy/prometheus/`). Unset, the console says it draws no trends; reload |
| `logging.handler` | `"text"` | `"json"` for a log shipper; restart |
| `logging.level` | `"info"` | overridden by `-log-level`; reload |
| `logging.utc` | `true` | local time breaks lining up two nodes' logs; restart |

### Inputs and doors

A UDP or RTP input owns its port and nothing is sniffed. SRT, Enhanced RTMP and CMAF-Ingest are
**doors** the node owns (`listeners.srt`, `listeners.rtmp`, `listeners.cmafIngest`), and the channel
is chosen by what the connection presents; `examples/contribution-doors.cue` shows all three. Each
door's `host` defaults to every interface (`""`), as the delivery listener's does. A
refused route is logged by its declared parts only, since encoders carry credentials in routes.

A parameter set (an SPS, PPS or VPS) is taken up to 65,535 bytes, the most an `avcC` or `hvcC` can
carry (ISO/IEC 14496-15), on every input. A longer one in a transport stream drops the access unit
that carries it; in an Enhanced RTMP message it is ignored and the picture is still delivered.
Either way it is counted on `open_origin_dropped_units_total{edge="ingest-demux"}`, the input's
first such error (of any cause) is named in one WARN, and the parameter sets in force stay.
CMAF-Ingest and HLS pull carry them in an `avcC` or `hvcC` already.

**SRT** runs as listener or caller. A disconnect is a fact, so an outage opens filler in tens of
milliseconds (section 6.1). The SRT loss count (`edge="ingest-demux"`) starts at a connection's first
delivered packet: loss before it is not counted until gosrt exposes the initial sequence number
(runbook [A10](runbook.md#a10-sustained-ingest-loss)).

The SRT stack is `datarhei/gosrt` v0.17.0 (`go.mod`), in pure Go; there is no srtgo (libsrt) build
and no build tag that selects one. TSBPD, too-late packet drop and live congestion control are
always on and have no field: gosrt's `Config.Validate` forces all three on every listen and dial,
so the TSBPD delay, `latency` below, is the only part of them an operator sets (pinned by
`internal/ingest/srtfloor_test.go`).

| Field | Default | What it decides |
|---|---|---|
| `mode` | — | `"listener"` routes by `streamid` at the door; `"caller"` dials a peer |
| `streamid` | — | on a listener, exactly `<channel>/<input>` (or `#!::r=<channel>/<input>`), so names may not contain `/`; on a caller, whatever the peer expects |
| `passphraseRef` | none | the admission rule and the encryption; 10 to 79 bytes. A door without one off loopback is refused unless every listener input has its own |
| `listeners.srt.latency`, `address.latency` | `120ms` | the TSBPD delay: the door's for listeners, the input's for a caller, at most 65.535 s. The larger end wins; see `srt_latency_ms` in `/api/streams` |
| `allowSources` | none | exact IP addresses (no CIDR, no names), checked before admission; not on a caller |
| a second caller on a `streamid` | — | refused as `republish`; the incumbent keeps the input |
| `listeners.srt.idleTimeout` | `5s` | the peer-idle timeout, reset by any packet |
| `listeners.srt.readHeaderTimeout` | `10s` | the wait for the first payload |
| `listeners.srt.readTimeout` | none: each connection takes its channel's `lossTimeout` | the gap between payloads; ends a stalled capture whose SRT stack stays alive. Written, it overrides every channel's; `"0s"` switches it off |
| `listeners.srt.writeTimeout` | `"0s"` | must stay `"0s"` |

**Enhanced RTMP v2** routes by (`app`, stream key) and stamps in whole milliseconds, so a 29.97 fps
source steps 33 and 34 ms and the rate is fitted over a window. Two inputs sharing an app and a key
value are refused: give each its own app or `streamKeyRef`.

| Field | Default | What it decides |
|---|---|---|
| `streamKeyRef` | — | the input's key, or the door-wide `listeners.rtmp.streamKeyRef`; at least 10 random bytes (`openssl rand -hex 16`, runbook § 10) |
| `republish` | `"refuse"` | a second publisher is refused; `"replace"` hands the channel over |
| `listeners.rtmp.idleTimeout` | `5s` | lets go of a publisher that stops sending without hanging up; `0s` is off |
| `listeners.rtmp.readHeaderTimeout` | `10s` | connect, publish and routing together |
| `listeners.rtmp.writeTimeout` | `"0s"` | a publisher that stops reading the door's acknowledgements |
| codecs | — | AV1 and VP9 refused as `unsupported-codec`; E-AC-3 cannot arrive (send it over another transport) |
| streams per publish | — | one video and one audio; more is refused as `tracks` |
| tracks per channel | — | a channel with no declared format (§6.5) may carry any rate but 25 and 50 fps, which a millisecond clock names only after 60 frames while the start holds every unit, at most 512. It is judged at 23.976 fps, the slowest such rate: three renditions and three AAC tracks hold 532 and are refused at load as `rate-naming-past-held`; two AAC tracks hold 415. An audio track is counted as AAC unless it declares `codec: "ac3"`, whose longer frame holds fewer: three renditions and four AC-3 tracks hold 493. The declaration is taken at its word: four tracks declared ac3 that carry AAC load and still stop at start, holding 650. Declare the format, which names the rate at once, declare an AC-3 track's codec, or carry fewer tracks |

**DASH-IF CMAF-Ingest** (Interface 1) takes chunked POSTs on a path prefix and carries its own
timeline. Its one credential is door-wide, so the door is single-tenant: run a node per tenant.

| Field or rule | Default | What it decides |
|---|---|---|
| `anchorSource: "cmaf-ingest-tfdt"` | `"arrival-time"` | builds the grid from `tfdt`, so two nodes fed the same bytes agree. Needs the whole format declared, and `segmentDuration` a whole multiple of the encoder's segment duration, or fragments are refused `off-grid`. A segment may be sent as several fragments or chunks |
| keyframe interval, `arrival-time`, any door | — | a cadence that does not divide `segmentDuration` fails the channel on the third keyframe ("GOP 3s does not divide segmentDuration 2s"; runbook A14). Fix `-g` or `segmentDuration` |
| delivery lateness on `cmaf-ingest-tfdt` | 2·`d` after the position | later loses every audio position (runbook A7); fix the encoder's clock or latency |
| B-frames on `cmaf-ingest-tfdt` | — | a positive IDR composition offset without an `elst` shifts video earlier; turn on the encoder's edit list |
| the input's edit list (`elst`) | — | read, never written to the output init: each video segment's first picture is presented at its grid start, and an audio track's `media_time` moves its times earlier at the door, on either anchor |
| ffmpeg's dash muxer | — | writes `tfdt` from 0, refused `tfdt-not-wallclock` on `cmaf-ingest-tfdt`; pass its timescale as `-format_options video_track_timescale=N`; send chunks with `-streaming 1` |
| 44.1 kHz AAC | — | packaged, not resampled: its times are counted in 48000 (`mdhd` and DASH `@timescale`), its sample rate stays 44100. It gets no slate (the AAC slate refuses a rate that is not its 48000 timescale), so on input loss the track is not filled; the node says so once per track when the channel opens or reconfigures: `slate: no filler for this track` (TIME-4's note). Send 48 kHz for filler |
| `labl` | — | logged, never applied |
| NAL unit lengths | 4 bytes | 1 or 2 is refused 415, `init-unpackageable` |
| `listeners.cmafIngest.auth.mode` | `"none"` | `"bearer"` or `"basic"` against `credentialRef` (at least 10 bytes); `"none"` only on loopback |
| fragment size | 16 MiB | per fragment, not per request; one-fragment segments hit it at about 67 Mbit/s on a 2 s grid. One refused fragment ends an ffmpeg sender |
| `listeners.cmafIngest.sourceIdleTimeout` | `8s` | a track silent this long is idle; all tracks idle reports the input gone |
| `listeners.cmafIngest.idleTimeout` | `120s` | the gap between two requests on a kept-alive connection (net/http's `IdleTimeout`), not the silence of a source: that is `sourceIdleTimeout` |
| `tfdt` range | up to 2^52 ticks | a fragment's `baseMediaDecodeTime`, converted to 90 kHz ticks (about 1585 years), is taken up to 2^52; a larger one is refused `fragment-malformed`, on either anchor |

**HLS pull** (`transport: "hls-pull"`, ADR-0015) reads an origin's master playlist and fetches the
CMAF segments behind it. The channel waits as `rejected`, `awaiting_first_read`, until the first
read selects its tracks (and, with no `segmentDuration` written, takes the source's `EXTINF` as it); an
edit of `window`, `anchorSource`, `segmentDuration` or the pulled input reads again. While the read
fails, `/api/streams`' `reason`, which the console's card and header show, is
`awaiting_first_read: ` and the last failure's sentence, cut at 64 characters, which can cut off a
failed fetch's URL: the node's WARN log has the whole sentence. In any `reason`, as in `endpoint`,
the master is its host alone (`https://origin.example`, `hls-pull://origin.example`); the logs keep
its path. Each playlist is joined at its newest segment, and a segment never served costs only its
position. A master that redirects has its renditions read under the URL it was redirected to, so
configure the stable URL and list the redirect's host, or its domain with a leading dot
(`.cdn.example`) when the host changes per request, in `allowHosts`. Logs and fetch details name a
request by its URI relative to the redirected master, then the configured master, so a token in the
redirected path is not logged. Known limit: a URI a playlist prints as absolute on another host is
logged whole, as printed, and shown whole in a first-read `reason` (cut at 64 characters), so a
token in that host's path is logged and can be shown there (its query never is).

| Field or rule | Default | What it decides |
|---|---|---|
| `url` | — | an absolute `http` or `https` master URL, with no user or password |
| `maxBandwidth` | no cap | video renditions above it are not pulled |
| `allowHosts` | none | bare hosts, besides the master's, that playlists and redirects may send requests to (IPv6 bracketed); `.example.com` admits its subdomains, not `example.com`; no wildcard |
| `tracks[].rendition` | — | required: the substring of the rendition URI each track binds to |
| `anchorSource: "hls-program-date-time"` | `"arrival-time"` | places segments by `EXT-X-PROGRAM-DATE-TIME`, so nodes agree; all inputs `hls-pull`, format declared |
| a second `hls-pull` input | — | refused: no pulled standby |
| `segmentDuration` | the source's `EXTINF`, on either anchor | a written one wins; on `hls-program-date-time` it must divide the source's. Video `EXTINF`s that differ are refused `extinf-unequal`, on `arrival-time` only while it is left to the source: write it. Upgrading: an `arrival-time` channel that relied on the old 2 s default writes `segmentDuration: "2s"` (and its `window`) to keep its grid and window |
| media playlist length | `window` ÷ `segmentDuration` + 3 segments | a longer playlist is refused `playlist-too-large`, naming the `window` that admits it at the channel's `segmentDuration`; before the first read the bound counts an unread one as 1 s, and the `window` named is at the source's `EXTINF`, so it holds once the read takes it |

**The shared limiter** covers all three doors: connections per door, attempts per source per minute
(`attemptsPerMinute`) and bytes per second per source, each off until set and every refusal counted.
Your own flapping encoder is refused like a stranger, so size the bounds for a bad day. On
CMAF-Ingest an attempt is a source turning up, so `attemptsPerMinute` is at least 2; off loopback a 0
is a startup warning (the examples set 60). Size `bytesPerSecond` as k × the encoder's peak: k ≥ 1 +
the longest pause in seconds on eRTMP, k ≥ the pause ÷ `segmentDuration` on CMAF-Ingest, about 1.1 on
SRT. A source over it is cut, and a cut encoder usually exits, so the channel stays on slate until
it is restarted. An SRT caller and UDP/RTP inputs are outside the limiter.

**UDP and RTP `allowSources`** is a list of exact IPv4 addresses checked on every datagram (and the
source-specific join on a multicast group); others are dropped and counted on
`open_origin_dropped_units_total{edge="ts-ingest", track=""}`. Without it anyone reaching a unicast port
feeds the channel, and off loopback that is a startup warning. It stops a mistaken sender, not a
spoofing or flooding one: protect the port with the network's ACL too. `interface` names a multicast
join's interface. An RTP sender's RTCP goes to port + 1, so keep that port free of plain-UDP inputs;
the node reads only RTCP sent to the media port itself, which gives the one-way latency
([How late an input arrives](#how-late-an-input-arrives)).

### Input requirements

What your encoder's timestamps must do for the channel to lose nothing. No standard gives these
numbers, so the node states its own; "contract" in a Source cell means ADR-0008's input-contract
addendum of 2026-10-28.

- **Jitter: half a frame.** Keyframe jitter up to half a frame is absorbed; beyond it is a step, and
  an offset that persists opens an Interval on its keyframe.
- **Renditions:** on `arrival-time` the reference video (the video track marked `reference: true`,
  or with none marked the first declared video track, inputs in name order) sets the map, and every
  other rendition must keep its keyframes no more than half a frame early and less than one frame
  late against it. One that starts with its units arriving less than two segments behind or ahead of
  the instants they map to is placed on the map from its first unit; further off, it is refused as
  one outside the band is, and a strict start fails on it. On the encoder-timed anchors renditions
  agree as closely as their encoders' clocks.
- **Video and audio share one timestamp alignment** (ADR-0012). Audio stepped apart from its video is
  outside the contract.
- **A video segment opens on a sync sample** (PKG-6), on every anchor. At a Configuration's start,
  three consecutive segments of a track that open off one fail the channel, not retried (6 s at the
  default `d`); once one has opened on a sync sample, the track is not judged again in that
  Configuration, and nothing is judged while the keyframe interval is unknown or does not divide
  `segmentDuration` (that is the keyframe-interval clause below).

On `arrival-time` (TS over UDP, RTP or SRT; Enhanced RTMP):

| Clause | Value | Source | Enforcement |
|---|---|---|---|
| Jitter | half a frame | contract | absorbed; a jump opens an Interval |
| Millisecond stamps | 1 ms | FLV v10.1 | inside the jitter clause |
| Clock drift | ±30 ppm | H.222.0 §2.4.2.2 | not corrected; runbook [A16](runbook.md#a16-ingest-clock-skew) |
| Rate off the declared one | accepted | contract; TIME-5 | an Interval per keyframe |
| Step | over half a frame | contract | an Interval on the reference; the band on other legs |
| Legal gap | any length, back on the lattice | contract | a gap, never a re-anchor |
| Keyframe interval | divides `segmentDuration` | contract; TIME-9 | the channel fails (runbook A14) |
| Rendition alignment | the band; on a millisecond clock the stamped frame | contract | outside it for a segment: refused, `DEGRADED`, runbook [A26](runbook.md#a26-media-this-node-could-not-anchor) |
| Epoch alignment | none | TIME-8 | NTP places the anchoring keyframe |

On `cmaf-ingest-tfdt` and `hls-program-date-time`:

| Clause | Value | Source | Enforcement |
|---|---|---|---|
| Jitter, steps, gaps | the encoder's timestamps are the positions | contract; ING-14 | not judged |
| Drift | never corrected | ADR-0008's 2026-10-12 addendum | the skew gauge reads delivery latency |
| Segment boundaries | a video segment on d·N, its later fragments inside it | ING-14 | refused `off-grid` / `pdt-off-grid` |
| Epoch alignment | timestamps on the Unix epoch | DASH-IF Live Media Ingest; TIME-1 | refused `tfdt-not-wallclock` / `pdt-missing` |

The noise band is measured, not enforced: runbook
[Reading the input's shape](runbook.md#reading-the-inputs-shape).

**Known limits** (accepted):

- A jittered leg at another frame rate than the grid's can lock its GOP a millisecond off and stop
  the channel.
- Audio re-mapped after an encoder restart can miss the lip-sync bound until the next re-anchor.
- Audio up to a segment and a half ahead of its video starts on the channel's map, on its picture,
  and waits its lead out in the pacer: a re-anchor in that time loses up to its lead of it.
- Audio more than half a segment behind its video, more than a segment and a half ahead of it at
  start, or more than half a segment ahead of it after a re-anchor, can get a map of its own and sit
  that far off its picture until a re-anchor after the lead is gone.
- Two nodes write identical bytes from one encoder, but from several only on the reference rendition.
- A rendition arriving later than the gap between two reference re-anchors loses its units from
  before the first of them that arrive after the second, on
  `open_origin_dropped_units_total{edge="timing-reanchor"}`: only the latest replaced map carries a
  late leg. The threshold is that gap, as short as one GOP, not the drift tolerance; so a lag the
  start band above admits (under two segments) can still lose units when the reference re-anchors
  twice within it.
- A rendition that alone steps back mid-stream, from later than the reference to up to half a frame
  earlier than it, with no re-anchor, can lose up to 256 of its own units after its step: 4.5–10 s,
  about 5 positions at d = 2 s and 5–9 at d ≤ 1 s.
- A sibling that the reference's step leaves outside the band, which is input outside the contract,
  returns on the new anchor without a Boundary.
- At a second or later encoder break, re-mapped audio stays off its video by the mux's arrival skew
  (at most 0.3 s under ±300 ms), never further: the skew is corrected at the first break only. The
  last two cases of the next entry are not held to that bound.
- An audio run that is not held when the reference re-anchors is not judged against its video on the
  new map, so it stays off by the step; so is an audio track with no history from before the
  restart. So is a held run whose skew was read less than a segment before the first break, and
  audio that a later reference break takes off the first break's re-map: either sits its whole
  lead off its video, not within the bound above.
- Video and audio stepped back together inside a GOP, with the audio arriving ahead of its video by
  more than its debounce (eight AAC frames, about 171 ms at 48 kHz; the contract admits up to half a
  segment), sit the step apart: the audio takes a map of its own and the video stays on the old one
  until an IDR moves it. An IDR in the step's first frames is concealed with the step, so for a step
  of 292 ms from frame 147, at 25 fps and GOP 50, the map moves at frame 200.
- A step at a keyframe off the GOP lattice whose new map would place it behind media already placed
  is concealed on the map in force, and the map moves at the next keyframe on the lattice, by under
  half a frame: no frame is lost. An encoder restart looks the same at that keyframe, so until the
  next position's first unit arrives the stage holds the reference's video from the keyframe, the
  other tracks' units it parks behind it, and every unit the pacer queues, on the arrivals and on
  the wall clock alike, before it decides. A restart then places the units it would place without
  the wait, at the same cost, but releases them later: up to one position on a steady replay or a
  pause. With a stall inside the wait, it is released at the stall's end, so a unit's release minus
  its arrival is the stall plus up to about one position, and more units pass their deadline than
  without the wait. If the input is lost inside the wait, what arrived in it is held until the next
  arrival or until the input closes, so it is released at least the gap late, all of it past its
  deadline at a gap of 10 s. On such a restart or step whose audio did not step with its video, a
  lost stretch after it moves a few of the audio units the break leaves behind from
  `open_origin_dropped_units_total{edge="timing-reanchor"}` to `edge="packager"`, and the same audio
  is lost.
- Audio that resumes behind its video across a reference re-anchor keeps the offset the encoder
  stamped, about 1.5 s in the cases measured, with or without audio history. The ahead direction is
  corrected; this one is not.
- Video stepped without its audio, outside the contract above, is repaired only in the shapes
  measured for it, and only where the audio's own units continue across the step: a step off the GOP
  lattice, then a stall; a step mid-GOP whose run a stall conceals; and a step back within the drift
  tolerance with no gap. Audio lost for the same stretch as its video, its arrival paused for that
  stretch within half the video's step, counts as continued: arrival jitter and a PES of frames
  under one arrival stay within it. There the audio follows the step after its debounce. On the last
  two, and on a step back across a lost stretch, the audio the follow overlaps is dropped, about the
  step (up to twice it on a half-second step at an IDR), and the next break keeps the follow,
  decided or still inside its debounce. The packager drops that audio on
  `open_origin_dropped_units_total{edge="packager"}`: from about 20 to 90 units in the cases
  measured, more on a longer step. When the follow reaches back into a position already settled, the
  packager also logs at most one `packager: refusing a unit for a position already settled` WARN per
  audio track for the break; most follows drop silently, and the video's own concealed run can log
  one too. A WARN of this kind is expected, not a fault. A step forward within the drift tolerance
  with no gap is repaired at the video's next IDR: the audio sits the step behind its video until
  then and follows it there, with no step back; one whose stall ends after that IDR catches up at
  the video's break, and the stall's late audio is dropped at the stage, up to about 140 units in
  the measured rows. Across a lost gap the audio follows at the break and steps back with the video
  at its next lattice IDR, where the packager drops about 30 audio units as overlap and no audio is
  lost net. A step forward past the tolerance with a stall of a few seconds also catches up at the
  video's break, the stall's late audio dropped at the stage. A step back with a long lost gap can
  also log one such WARN, from the realign break moving the audio back into a settled position, and
  drops more audio than it would if the break did not keep the follow. Outside the shapes above the
  channel's map follows the reference video alone (ADR-0012), so the audio can sit the step off its
  picture.
- A per-fragment CMAF-Ingest encoder restarted on the timestamps it began on sends its audio ahead of
  its video, and the audio takes a map of its own on the offset its first run had. Its first
  unit lands as far after the first run's as its first fragment arrived after the first run's. When
  that puts it in a position before the one the first run reached (with 2 s positions and a first
  run past 2 s, a return under 2 s), the restarted audio's head belongs to a position already
  settled. The packager then drops it on
  `open_origin_dropped_units_total{edge="packager"}` and logs one `packager: refusing a unit for a
  position already settled` WARN. That audio repeats time the first run already covered. A WARN of
  this kind is expected, not a fault. It was seen in 2 of about 190 test runs, both on a loaded
  machine: first runs of about 2.2 s whose audio came back 1.97 s after. When the audio instead
  returns past d, two frames or more past the first run's last frame in the position that run left
  open, that is a hole inside a position: the packager ends the position's media at the hole (GEN-8;
  ADR-0008's correction of 2026-10-19), so the restarted audio loses up to the rest of that
  one position. Every unit is counted on `open_origin_dropped_units_total{edge="packager"}` and the
  hole is logged once as a `packager: a hole inside a position; its media ends at the hole` WARN.
- A 90 kHz channel with no declared `frameRate` whose tracks hold 512 units (the held-unit bound)
  before the stage names the rate never starts, for example three renditions and three AAC tracks,
  or one rendition and four AAC tracks, at 23.976 fps. It covers every 90 kHz transport, CMAF-Ingest
  and HLS-pull included; the load-time refusal above judges eRTMP only. Declare the channel's
  `frameRate`, or carry fewer tracks.
- The first start faults when the audio held before the first video keyframe plus the start's own
  hold reach the same 512 units, with or without a declared `frameRate`, on every clock: one AAC
  track at 48 kHz leading its video by L s holds 46.9·L. The loader cannot see arrival order, so
  nothing refuses it at load.
- A ladder leg's media is refused after the reference re-anchors when media arrives faster than real
  time across that re-anchor (the feed causes in [runbook §7](runbook.md#7-watched-but-not-alarmed)
  name it). A burst that crosses the reference's re-anchor is refused from about 5 s when it starts at
  the feed's start, and the count depends on where the burst sits; one that ends before the reference's
  first keyframe refuses none, and neither does paced delivery (runbook A26).
- With no `frameRate` declared, the node names a 90 kHz source's rate from steps within 10 ticks
  (about 0.1 ms) of a broadcast rate's whole-millisecond steps. So a CMAF-Ingest or HLS-pull track
  that carries whole-millisecond stamps in an `mdhd` of about 10 kHz or finer (15360 or 12800 Hz),
  or in a 6400 or 9600 Hz `mdhd`, which the door rescales to 90 kHz, locks its own broadcast rate at
  every one of the eight rates; the door logs its `cmaf-timescale-residue` warning, once per
  input, for the rescale. Through an `mdhd` that counts whole ticks per millisecond (1000, 2000 …
  9000 Hz) such a track locks all eight. Through a coarser `mdhd` that does not (2400,
  4800 or 7680 Hz), some rates are refused: the 1001 rates, and 24, 30 and 60 fps unless the
  stamps were rounded into a 4800 or 7680 Hz `mdhd`. An exact 90 kHz source inside a
  narrow band beside a broadcast rate locks that rate with no warning:
  23.75–23.80 fps locks 23.976, 24.40–24.45 locks 24, 24.94–25.06 locks 25, 29.32–29.40 locks 29.97,
  30.32–30.40 locks 30, 49.73–50.27 locks 50, 58.45–58.78 locks 59.94 and 62.55–62.93 locks 60.
  Declare `frameRate` for such a source.
- eRTMP takes a declared `codec` at its word and raises no `codec-mismatch` alarm. A track declared
  ac3 that carries AAC is counted low by the load-time bound above, loads, and can stop at 512 held
  units at start.
- The start's wait for the reference rendition's keyframe is capped by the held-unit bound, not
  only by a segment: on a 90 kHz clock, about 5.2 s for two renditions and AAC at 25 fps, 4.1 s
  for three. A millisecond-stamped ×1001 feed names its rate later, so at 29.97 fps the
  cap is about 2.8 s for two renditions and AAC. A channel whose tracks would hold more units than
  the bound before the rate is named is refused at load (the eRTMP table's `tracks per channel`
  row).
  On a longer segment a reference keyframe later than the cap is not waited for; the channel
  starts on another rendition's and re-anchors once on the reference's.

### Scrubbing: the I-frame playlist you did not configure

Every video rendition gets a derived I-frame track (`v1080-iframe`) holding each position's first
picture, listed by `EXT-X-I-FRAME-STREAM-INF` for scrubbing. It adds an init, a key namespace and
twice the video segment objects (about 7 % of the bytes), carries no `AVERAGE-BANDWIDTH`, and is in
no DASH document, metric or readiness verdict. Developer guide §8.1 argues it.

### Scrub-bar thumbnails: `thumbnails: true`

`thumbnails: true` publishes an image track of JPEG sheets, decoded in-process like `/preview.jpg`
(ADR-0010), from the AVC or HEVC rendition with the fewest pixels (`v360` gets `v360-thumbs`).
Admission prices it (section 7).

- A tile is 320 px wide (narrower if the rendition is), display-aspect correct; three make a sheet.
  A tile stands for k = max(1, round(10 s ÷ `segmentDuration`)) positions, so a sheet covers about
  30 s. Nothing is configurable.
- Sheet s is `…/{configID}/v360-thumbs/{s}.jpg`, written once and never rewritten. DASH carries a
  `thumbnail_tile` AdaptationSet; HLS an `EXT-X-IMAGE-STREAM-INF` and an `EXT-X-IMAGES-ONLY` playlist
  over the whole `window`, which therefore has a higher floor (the `window` row).
- The image track is in no readiness verdict or channel state (MON-11). With no AVC or HEVC video,
  or a picture over `preview.maxPixels`, there is no image track and one WARN.
- A black tile is a position with no picture; failures are counted on
  `open_origin_thumbnail_failures_total`. Filler shows as slate. Sheets are spilled to `node.segdir`
  and survive a restart.
- dash.js 4.7.4 shows no thumbnails for a Period after a reconfiguration or within ~30 s of a
  channel's start until reloaded, none for an earlier Period, and requests `NaN.jpg` (answered 400)
  for the newest sheet until its span ends. The HLS image playlist answers 404 for up to one sheet's
  span after a start. These are accepted limits.

### The programme schedule: `schedule`

A channel's Programmes come from its `schedule` alone, never the in-band EIT.
`schedule: xmltv: {file: "/var/lib/open-origin/epg/news.xml", channel: "news.example", refresh: "5m"}`
reads that XMLTV channel's `<programme>` entries from an absolute path. `refresh` (required) is how
often your converter rewrites the file. The node polls it every 30 s and keeps the last good read on
failure, logging `the channel's schedule file could not be read` (or `… holds no programme for its
XMLTV channel`) once per rewrite. Times are `YYYYMMDDhhmmss` with an optional UTC offset; one bad
time fails the file. A programme without `stop` ends at the next start. Its first `<title>`,
`<sub-title>`, `<desc>` and `<category>`, and its first `<icon>`'s `src`, are recorded with it, and
the programme list serves them as `title`, `subTitle`, `description`, `category` and `icon`.
Without a `schedule` the channel has an hourly one (`news 14:00` on channel `news`).

A reload applies a schedule change in place within one poll. Each Programme on air is recorded once
as a `programme.entry` row at its start; rows are never changed or retracted. `/api/streams` and the
channel page serve now and next as `programme`, with `observed_at` and `stale` (older than twice
`refresh`). `open_origin_schedule_age_seconds` is the same age. The file is read only while the channel
runs.

### SCTE-35 cues: `EXT-X-DATERANGE` and `EventStream`

An input whose PMT lists an SCTE-35 PID (stream type 0x86) has its cues stated in the manifests.
There is nothing to configure, and no way to add a cue that is not in the input.

| Cue | HLS, in every media and I-frame playlist | DASH, in both MPDs |
|---|---|---|
| a break starts | `EXT-X-DATERANGE` with `SCTE35-OUT` and, where the cue has a duration, `PLANNED-DURATION` | an `Event` with the planned `@duration`, or none |
| the break ends | a second tag with the same `ID`, with `SCTE35-IN` and the actual `DURATION` | an `Event` with `@duration="0"` |
| any other cue | `SCTE35-CMD` | an `Event` |
| the cue is cancelled | the tag is removed | the same `Event`, `@status="update"`, with the cancellation |

A break starts at a `splice_insert` out of the network, or at the start of a break, advertisement,
placement opportunity or ad block in a `time_signal`. The whole section is in each: hexadecimal in
HLS, base64 in the `<Signal><Binary>` of a `urn:scte:scte35:2014:xml+bin` `EventStream` in DASH.

- The time is the splice time of the cue, on the same clock as `EXT-X-PROGRAM-DATE-TIME`. **A segment
  boundary does not move for it.** Have the encoder place a keyframe on the segment grid at the splice
  point if your ad inserter switches on segments.
- A cue is stated from when it arrives. Send it at least two segment durations ahead, so that players
  have reloaded the manifest before the splice point.
- A repeated cue is stated once. The same event ID after its splice point is a new break.
- A break with neither a duration nor an end is stated until the next break of its kind starts.
- An encrypted cue is not read; the log says so once.

### Colour in the manifests, and what you cannot configure

There is no colour field: both manifests state what the encoder's VUI says.

| Document | What it carries | When |
|---|---|---|
| HLS `EXT-X-STREAM-INF` | `VIDEO-RANGE=SDR`, `HLG` or `PQ` | always |
| MPD video `AdaptationSet` | CICP `SupplementalProperty` descriptors for primaries, transfer and matrix | when the bitstream described its colour |
| video init | `colr`; `mdcv` and `clli` from the HDR SEI | `colr` always |

`VIDEO-RANGE` follows the transfer characteristics alone (16 is PQ, 18 is HLG, the rest SDR). `mdcv`
and `clli` come only from in-band SEI 137 and 144, never from eRTMP `colorInfo` or a CMAF-Ingest
init, and a PQ-to-HLG switch keeps the PQ metadata. A ladder mixing PQ and SDR renditions is refused
by name: feed one ladder at one set of colour parameters. Developer guide §8.2.

### HDR for Apple clients: a companion SDR channel

Safari refuses PQ on an SDR display rather than tone-mapping it, and the HLS Authoring Specification
1.24 says "SDR streams MUST be provided". So an HDR deployment is two channels from two encodes, one HDR
and one SDR, and the page chooses on the `(dynamic-range: high)` media query, not
`MediaCapabilities.decodingInfo` or `canPlayType`, which describe the decoder, not the display.

## 6. The always-on channel: input loss, slate, and dead channels

A channel whose input stops publishes generated slate on the same grid under the same init, so the
manifest keeps advancing and no player stalls. There is no off switch: the `filler` block is
defaulted whole. A long `lossTimeout` means less slate, and `maxDuration` means a channel that gives
up. `examples/filler.cue` writes every field out; runbook A1 to A3 and A6 are the alarms.

### 6.1 How long the channel waits, and how it decides recovery

| Field | Default | What it decides |
|---|---|---|
| `filler.lossTimeout` | two segment durations (`"4s"` at 2 s) | how long a track may deliver nothing before slate stands in. Over `1s` on a channel with a UDP, RTP or SRT input: the demux marks a tear only after 1 s of silence |
| `filler.hysteresis` | `"5s"` | how long real media must be sustained before the fill ends, and the minimum spacing between one track's transitions |
| `filler.maxDuration` | `"0s"` (never) | how long the channel may be wholly on slate before it is declared dead |

- **Raising `lossTimeout` above 2·`d`** leaves a band of `lossTimeout − 2·d` at the head of each
  outage marked `EXT-X-GAP` instead of slate (developer guide §8.4). Lowering it costs nothing.
- **`hysteresis` debounces both ways**: one outage is one span however the input flaps, and the
  channel stays on slate a full window after the feed is healthy. The picture returns within two
  positions; the state lags.
- A fill lands between `lossTimeout` and `lossTimeout` plus half a segment (the tick is twice a
  segment).

**What ends a silent source, by transport:**

| Transport | What ends it | Default |
|---|---|---|
| UDP, RTP | the silence alone, at `lossTimeout` | 2·`d` |
| SRT | a reported close at once; a frozen peer at `idleTimeout` (about 5 s for a caller); a live stack with no media at `readTimeout` or `readHeaderTimeout` | 5 s; `lossTimeout`; 10 s |
| Enhanced RTMP | a reported close; a wedged publisher at `idleTimeout` | 5 s |
| CMAF-Ingest | a reported close; every track silent past `sourceIdleTimeout` | 8 s |

On CMAF-Ingest a healthy encoder is silent between whole-segment fragments, so its silence threshold
is `d`/2 + 2·`d` (5 s on a 2 s grid), against `d`/2 on a packet transport. Choose
`sourceIdleTimeout` above the encoder's longest healthy gap between fragments. Keep `readTimeout` at
`"0s"`: it cuts a healthy chunked POST on a timer.
An hls-pull input's threshold is `d`/2 + 2·k·`d`, k = ceil(EXTINF / `d`) from the first read
(ADR-0015): 9 s for a 3.2 s source on a 2 s grid. A channel pairing pull and push uses the pull's.

### 6.2 What the slate looks like

Slate takes resolution, rate and codec from the live Configuration and shares its init, so the
switchover needs no re-initialisation.

- `filler.appearance.pattern`: `"bars"` (default, SMPTE) or `"color"`, a flat fill.
- `filler.appearance.color`: the fill, default `"#000000"`.
- `filler.appearance.overlay`: the burnt-in `No input HH:MM:SS`, on by default; turn it off for a
  slate viewers see. It counts from this Configuration's span, so it resets on a format change or a
  node restart.

A change re-renders past filler too (6.6). Audio is 48 kHz silent AAC at the track's channel count
(mono or stereo). Each filled segment costs one IDR encode per track (11.6 ms for AVC 720p, 27 ms for
1080p); a joined HEVC feed's slate is flat grey and costs microseconds.

### 6.3 Partial loss

Every decision is per track.

| `open_origin_channel_state` | Means |
|---|---|
| `LIVE` | every declared track is producing from its own ingest |
| `DEGRADED` | at least one track is missing (silent, behind its siblings except on `hls-program-date-time`, past its deadline or filled), and not all |
| `FILLER` | every declared track is fed by the generator |

A filled track counts as missing; `open_origin_segments_filled_total` tells a filled track from an
unfillable one.

### 6.4 The dead-channel declaration

`filler.maxDuration` (default never; at least `lossTimeout`) bounds the **wholly**-on-filler span.
Reaching it raises `open_origin_filler_max_duration_exceeded` and nothing else: slate keeps going out
and the state stays `FILLER`. A channel with live video and filled audio is `DEGRADED` and never
reaches it (GEN-7).

### 6.5 Cold start: on air before the first ingest

A channel that declares its whole media format opens a Configuration from the declaration and goes
on air on slate before any media arrives:

```cue
channels: demo: {
  frameRate: "25"                  // the channel's grid rate — required for cold start
  inputs: main: tracks: [
    {name: "v720",   kind: "video", bandwidth: 4_000_000, resolution: "1280x720"},
    {name: "a-main", kind: "audio", bandwidth: 128_000,   channels: 2},
  ]
}
```

- **All or nothing**: `frameRate`, every video `resolution` and every audio `channels`; half a
  declaration is refused, and none keeps the start deadline.
- No 10-second deadline: the channel waits `lossTimeout` and fills. Synthesis is identical across
  restarts.
- Arriving media whose **init-defining fields** match (developer guide §8.5) is adopted with no
  boundary; anything else is an ordinary Configuration boundary. Slate is AVC Baseline and x264
  defaults to High, so expect one boundary, and a re-initialising stall, at the join for video.
- The declared `frameRate` builds the grid at once; a contradicting stream is logged, not obeyed.
- **`frameRate` is at least 20 fps**; a lower one is refused at load as
  `channels.<id>.frameRate: must be at least 20 fps, got <rate>`; one whose numbers do not fit an
  int64 is refused as `channels.<id>.frameRate: must be a ratio of whole numbers that each fit in a
  signed 64-bit integer, got <rate>`. Only a declared rate is checked: a channel that declares none on
  a feed below about 3.12 fps (a slideshow) still reads wrong residual gauges and may log a false
  half-frame noise WARN.
- Only `avc`, `hevc` and `aac` synthesise; HEVC sizes must be multiples of 8 (`1366x768` is refused
  with `1368x768` offered).
- A declaration does not cover some tracks arriving and one never: that is still `startPolicy`.

`examples/cold-start.cue` and `examples/cold-start-hevc.cue` are meant to start with no feed. After
an HEVC join the slate is flat grey with no overlay. HEVC is synthesised at Level 3.0 whatever the
size, so 1080p and 720p50 advertise a level below their pictures: test on a real decoder.

### 6.6 Filler is never archived

A filler span is a function of the Configuration, so it is never offered to `node.segdir`; a past
filler position is regenerated on read, byte-identical while `filler.appearance` is unchanged, and
in the appearance the channel has now once it changes (a CDN may hold the old bytes for up to the
hour `max-age=3600` allows). A restart that projects the timeline database keeps the filler rows, so
past filler is regenerated as before; one that rebuilds from the packs (a segdir written before the
database, or a database that would not open or was set aside) keeps none, so past filler becomes
`EXT-X-GAP`. Thumbnail sheets holding slate are stored like any sheet.
`open_origin_segments_filled_total` is the archive's expected shortfall, not a fault.

### 6.7 A GOP that arrived broken: the `gopPolicy` answers

`filler.gopPolicy` is a different feature from the fill: it decides, as a segment closes on a live
channel, what covers a position whose media stopped short.

| `filler.gopPolicy` | What is published |
|---|---|
| `"pad"` *(default)* | the last decodable picture, held to the boundary |
| `"splice"` | the remainder filled from the slate generator |
| `"short"` | what decodes, under its nominal duration; the only policy off the wall-clock grid |

A position whose head IDR was lost is `splice`d whole, or recorded missing (`EXT-X-GAP`) under `pad`
and `short`; no segment ever starts on a non-sync frame. A path known to flap wants `"splice"`.
`pad` covers AVC, HEVC and AAC; `splice` everything the generator fills; the rest gets `short`. Each
short position is a `segment.concealed` row naming the policy applied and the `shortfall`; HLS lists
a `short` one at its real `EXTINF`. Developer guide §8.6.

### 6.8 Scope: what is filled and what is not

- **Filled:** AVC; HEVC, weighted prediction on or off; mono or stereo AAC; and two Dolby shapes:

  | Codec | Rate | Channels | Encoder generation | Bit rate the record states | Committed frame |
  |---|---|---|---|---|---|
  | AC-3 | 48 kHz (`fscod` 0) | stereo (`acmod` 2, `lfeon` 0) | `bsid` 8 | `bit_rate_code` 10, which is 192 kbps | `ac3-silence-2.0-192k.ac3`, 768 bytes |
  | E-AC-3 | 48 kHz (`fscod` 0) | 5.1 (`acmod` 7, `lfeon` 1) | `bsid` 16 | `data_rate` 384 kbps | `eac3-silence-5.1-384k.ec3`, 1536 bytes |

  A Dolby record differing in any field is refused by name, the message listing the committed rows.
  A refused track is unfillable: `DEGRADED`, `EXT-X-GAP`, and
  `open_origin_segments_missed_deadline_total`.
- **Not filled:** AV1.
- **An unfillable track's outage** keeps one DASH Period: `timeline.mpd` stops the track's run,
  `manifest.mpd` implies its numbers and answers 404, HLS marks `EXT-X-GAP` (ADR-0012). dash.js 4.7.4
  freezes on such a one-track outage and does not recover: a known player limit. Once the outage is a
  whole `window` long, both DASH documents answer 404 until the track returns, deliberately (an empty
  live `SegmentTimeline` breaks dash.js for good), while HLS plays on.
- **Timecode:** every HEVC slate picture carries a Time Code SEI (frames since
  `availabilityStartTime`, drop-frame at the ×1001 rates; `ffprobe -show_entries
  frame_tags=timecode`). AVC slate carries none; its overlay is the only clock.

Developer guide §8.7 has why the Dolby match is exact and how to add a shape.

### 6.9 Input redundancy: what a failover looks like

Two inputs, one `role: "active"` and one `role: "standby"`, with the same track names, each declared
alike on both: a name the standby redeclares with another kind, bandwidth, language, codec,
resolution or channels, or declares one of these on one side only, is refused at load, since one
name is one track and whichever input sorts first supplies its declaration: the bandwidth and
language the manifests state, the kind the timing stage reads, and the codec, resolution and
channels a cold start's slate is coded with. A language is compared as written, case included, so
`en` on one and `EN` on the other is refused. The standby is connected and metered the whole time,
so a failover is a decision, not a connection setup (`examples/redundant-inputs.cue`).

**What you see:** one `SourceSwitched` log line, `open_origin_input_active` moving on both legs, and,
when the legs are two encoders, one `interval.opened` with `open_origin_reanchors_total` +1. A failover
is decided on the whole leg: a leg losing only its video, or delivering corrupt media, is still up.
On UDP and RTP the switch waits out the silence first (usually a short filler span); on SRT, eRTMP
and CMAF-Ingest it happens on the reported close.

**What a switch costs, by the shape of the pair:**

| Pair | A switch |
|---|---|
| one encoder fanned to two paths | continued by DTS: the unit at the switch neither lost nor repeated. A failing active can step the timeline back once; a switch-back can miss the video the standby had not sent and replay audio |
| two encoders whose timestamps never meet | a re-anchor, one Interval; the audio below the new anchor is covered by filler |
| two encoders on one timeline (genlocked, or frame-count stamped and started within the window), same parameter sets | continued, but until the new leg's next IDR the decoder predicts from the other encoder's pictures: invisible to visibly broken blocks, recorded nowhere |
| the same, different parameter sets | a new Configuration; the position at a failover can be lost (`EXT-X-GAP`) |

The redundancy window is max(`lossTimeout`, silence threshold) + the threshold: 10 s with a
CMAF-Ingest input and 5 s otherwise on a 2 s grid. A pair that fails over often trips runbook A18.

**`switchBack`**: under `"manual"` (default) the channel stays on the standby until restarted (an
API `DELETE` then `PUT`, an edit to any field but `window`, `hlsWindow`, `presentationDelay`,
`periodPolicy` and `schedule`, or a node restart), which also disconnects door encoders. Under
`"preferred"` it returns once the active has delivered for the hysteresis window, on the active's
next video IDR, so the first picture back decodes. A failover never waits.

**At start the active gets one `lossTimeout`**: a standby that has never delivered is never switched
to, and a channel started with its active down comes up on the standby once the standby has
delivered for one `lossTimeout`.

## 7. Operating it

| Port | Purpose | Endpoints |
|---|---|---|
| `:8080` (control) | operators only; `/healthz` and `/readyz`'s status to anyone (the `/readyz` reason needs the token) | `/healthz`, `/readyz`, `/metrics`, `/api/streams`, `/api/channels/{id}/events?from=&to=&exclude=&limit=` (one channel's timeline events in `[from, to)`, RFC 3339, and what was in force at `from`; by default the channel's `window` ending now; a span over 12 h is a 400; the span bounds the time, not the count: a channel concealing every position of a track writes one `concealed` event per position; `exclude` leaves out the event kinds it names, comma-separated or repeated (`configuration`, `interval`, `filler`, `programme`, `state`, `missing`, `concealed`, `pdt`; another name is a 400), and `limit`, given once, keeps the newest that many and adds `"truncated": true` when it left older ones out; with neither, every event of the span; the console's timeline asks with `exclude=concealed`, its recent-events list with `limit=40`), `/api/channels/{id}/series?name=&name=…&from=&to=` (the console's trends, any of 32 series in five groups: `freshness`, `produced`, `missed`, `filled`, `refused`, `missing`; `bitrate`, `datagrams`, `jitter`, `muxdelayp95`, `reordered`, `srtlatency`, `srtrtt`, `oneway`, `pullfailures`, `pullhedges`, `active`; `reanchors`, `avdrift`, `trackoffset`, `unanchorable`, `implausible`, `clockskew`; `dropped`, `queue`; `resident`, `evictions`, `spillpacks`, `spillrefused`, `spillreadfailures`, `spillbytes`, `timeshift`; queried from `prometheus.url` across every node it scrapes that runs the channel, each line the highest node's; by default the hour ending now, at 240 points and no finer than the scrape interval; another name, or a span over 24 h, is a 400; with no `prometheus.url` it is a 404; a Prometheus that is unreachable, slower than 5 s or holding fewer than two samples of the channel in the last 5 m is a 200 whose `error` says why, with no series and no `step`, never a 5xx, so an open console raises no [A21](runbook.md#a21-control-listener-errors)), `/api/channels/{id}/schedule?from=&to=` (every entry of the channel's planned schedule that overlaps `[from, to)`, as the feed plans them, of two with the same start the first in the file, one that overlaps another listed beside it, each whole, with its title, from and to; by default the 12 h from now; a span over 12 h is a 400; a schedule file not read yet answers no entries), `/api/channels/{id}/catchup` (each programme `/channels/{id}/programmes` lists as recorded or airing, with the timeline's counts over its span, the airing one's to now: `filler_seconds`, `segments_missing`, `segments_concealed` and `reanchors`; the console's health column), `/api/node/series?name=&name=…&from=&to=` (the overview's node trends, any of `units`, `delivery`, `deliveryp95`, `deliveryp95all`, `holds`, `control`, `controlp95`, `refusals`, `previews`, `previewfailures`, `previewp95`, `tlsexpiry`, `tlsrenewals`, `slew`, `cpu`, `rss` and `goroutines`, from `prometheus.url` with one line per scraped instance, since the node cannot tell which target is itself; otherwise on the channel series route's terms), `/api/config`, `POST /api/config/validate`, `PUT /api/config`, `PUT\|DELETE /api/config/channels/{id}`, `PUT\|DELETE /api/config/templates/{id}`, `POST /api/node/restart` (start `serve --takeover`, which takes this node over; section 8), `GET /api/config/channels/{id}` and `/templates/{id}` (one member's own CUE text and the `ETag` to save it against), `GET /api/config/channels/{id}/evaluated` and `/templates/{id}/evaluated` (each field of the member declared as an expression, the value the node runs for it, and the text declared, under the member read's `ETag`), `/` (the operator console) and `/app/*` (its modules), `/origin/*` (GET and HEAD: the delivery origin's routes, for the console's player; counted in the delivery metrics like any viewer (`/origin/channels` not yet, OUT-13), and also in `open_origin_control_requests_total`, so an origin 5xx served there counts toward [A20](runbook.md#a20-delivery-server-errors) and also fires [A21](runbook.md#a21-control-listener-errors)), `/preview.jpg` |
| `:8081` (public) | players, CDNs and viewer pages; no credential | `/channels` (every channel's `id`, `state` and `programme` now/next, OUT-13; a rejected channel whose reapply left its old pipeline running is absent until that pipeline ends, with no bound), `/channels/{ch}/hls/index.m3u8`, `/channels/{ch}/hls/{track}.m3u8`, `/channels/{ch}/dash/manifest.mpd`, `/channels/{ch}/dash/timeline.mpd`, `/channels/{ch}/{configID}/{track}/init-{v}.mp4`, `…/{number}.m4s`, `…/time/{time}.m4s`, `…/{number}.jpg`, `/channels/{ch}/programmes`, `/channels/{ch}/programmes/{from}/…` (one programme's documents) |

- **Gzip is negotiated for the four documents only** (`Vary: Accept-Encoding`); segments are never
  compressed, to keep them range-addressable. Configure a CDN the same way: by content type.
- **Every delivery URL answers `HEAD`**; a media segment has no `Content-Length`, because it streams
  while written.
- **No public error may be cached**: every 4xx and 5xx carries `Cache-Control: no-store`. Media
  segments are `public, max-age=3600`; inits and manifests `no-cache`.

**The five mutating API routes are `If-Match` transactions**: take the `ETag` from `GET /api/config`;
the node applies the whole document or nothing and answers with the per-channel plan. A stale tag is
a 412 with the current one. An answer may carry `warnings` (path and message, never a value: a
reference the next start will refuse, a rotated key closing a session, a window the tier cannot hold)
and `takes_effect_on_restart`; `GET /api/config` and the console's banner hold both. The console's
editor (a channel page's **Edit** button, or `#/edit/{id}`) opens as a drawer beside the page, and the
player keeps playing under it. It reads the channel's and its template's own text from
`GET /api/config/channels/{id}` and `/templates/{id}`, never the effective rendering, which would
copy the template into the channel on save; under each, a field written as an expression shows the
value the node runs for it. Save is the `PUT` and validates: a refusal shows its reason and each
field and keeps your edit.

**The console opens on the overview**, which refreshes every 5 s. A line over the cards counts the
channels and how many are `LIVE`, `DEGRADED`, `FILLER` and `STOPPED` (a zero is muted), beside the
node's own time. The Node panel draws four sparklines over the trends' span, one line per scraped
node: units used against the budget, delivery 5xx, delivery p95 and CPU; **all node trends** opens
the rest. A card shows a channel's thumbnail, its state, its lifecycle unless it is `running`, and
its programme on now. A channel that is not `LIVE` comes first, then the rest by id; a click opens
it. The header's switcher lists the channels in the cards' order with each one's state, and **All
channels** returns to the overview; Enter, Space or the down arrow opens it.

**A channel's page reads top to bottom.** The header holds the state, its reason, now and next, and
**Edit**. Below it come the player, the timeline, the trends, and four folded sections that stay
open or shut as you left them in this browser: **Programme and service**, **Inputs and tracks**,
**Recent events** (the newest 40 of the last 12 h; its summary says `40+` when there were more)
and **Details** (lifecycle, content state, readiness, restarts, config hash, heartbeat, reason).
Each section's summary line says what is in it and flags a stale schedule or input, or a track not
producing. The timeline runs 6 h either side of now, or 1 h either side with its **±1h** button
(kept per browser). It draws the programmes, the content state up to now, the filler spans, one
mark per event (near ones merge into a count) but a concealed position, and the planned schedule
ahead. On a channel with a programme schedule, the programme rows count concealed positions within
each programme's span; on one without, only **Recent events** lists them, among its newest 40.
A channel with nothing in force when the window opens starts at
its first event.

**The console's player plays HLS or DASH**, one at a time behind a toggle. HLS seeks back the
channel's `hlsWindow`; DASH, through dash.js 5.2.1 on `timeline.mpd`, seeks back the MPD's
`timeShiftBufferDepth`. Both start muted so the browser autoplays them. Scrolled out of view, the
picture docks in the bottom-right corner (bottom-left while the editor is open) and plays on; it
returns when its place scrolls back. Out of view means no part of the picture's place shows below
the console's header. The trends' span is 1 m,
15 m (the default), 1 h or 12 h, kept per browser. The timeline's event marks show only while the
pointer is over the timeline. A sparkline with no point over the span is not drawn: an hls-pull
input is not metered, so its channel has no bitrate sparkline. Missed deadlines and delivery 5xx
are the exception. Their counters exist only after the first missed deadline or 5xx, so until then
each is drawn as a flat zero line. The segdir sparkline is one line, every track's bytes summed.
A Prometheus that is unreachable, slow or too young to chart the channel is named where the chart
would be, with the reason, and raises no alert; without `prometheus.url` the console says it draws
no trends, because the node keeps no history of its own: a trend is a query to Prometheus.

**The console plays a channel's past programmes back as catch-up.** The Programme and service
section's table holds every programme `GET /channels/{id}/programmes` lists over the channel's
`window`, then the planned ones of the next 12 h. A programme reads `recorded`, `recording now`,
`outside the window` (its start is before now − `window`, so no document is served for it) or
`planned`. Health counts what the timeline holds over the programme's span: seconds of filler,
missing segments, concealed segments and re-anchors, or `clean`. **▶ Play**, on a recorded or airing
programme or on one on the timeline, plays it in the player's catch-up mode from its start, over its
own HLS or DASH documents; **Back to live** returns. Catch-up keeps nothing: `recorded` says a
programme aired inside the window, and one whose start leaves the window while it plays says so once
its document answers 404.

**A restart disconnects a door's encoder.** Any channel restart (a plan's, a `DELETE`/`PUT`, a
supervisor's, a manual switch-back) closes eRTMP, SRT-listener and CMAF-Ingest connections; the
successor admits the reconnect. UDP and RTP are unaffected. With an immediate reconnect a viewer sees
a held picture for about 0.3 to 2.8 s (2.5 to 6.9 s on CMAF-Ingest, with one or two `EXT-X-GAP`), and
a discontinuity only if the timing map moved. ffmpeg, `gst-launch-1.0` and `tsp` do not reconnect:
run them under a supervisor.

**Which file gets written.** With one file in the chain, that one; with several, exactly one must be
marked writable, or the node refuses (`this node has no configuration document it may write`). It
writes back your own CUE, comments and templates intact, atomically. The dry run replaces that same
file, or the one `?source=<path>` names, and writes nothing. **The UI edits too**, through the same
transaction; delete is a button, never a link.

**Opening the UI** needs the bearer token whenever one is configured: use the tokenless loopback
default, or a proxy that authenticates you and sets `Authorization` (runbook § 10). `/metrics` also
carries the shape of each input's timestamps: runbook
[Reading the input's shape](runbook.md#reading-the-inputs-shape).

### The programme routes on the public listener

`GET /channels/{ch}/programmes` lists the channel's Programmes overlapping its window and the
schedule's next; a Programme not yet started is left out, but for the schedule's next;
`/channels/{ch}/programmes/{from}/…` serves the channel's routes over one Programme, from its start
(`from` as the list spells it; `?nowMS` pins the instant, as for live). Eight behaviours differ from
what a player, a CDN or a script expects, each a decision and not an accident:

- **A programme's last position is cut at To, and nothing past To is served.** On a programme path a
  GET of a track's last position is cut at To: always on audio, whose last frame can run over To,
  and on video and I-frame tracks when To is off the segment grid, where the position holding To is
  the last. It waits for the position to complete and is answered whole, with a `Content-Length` and
  `public, max-age=3600`, so its bytes and length can differ from the stored object's. The live
  route, and a programme that runs on past it, serve the same position as stored. A HEAD of it is
  not cut and answers at once with no length, as a stored segment's HEAD does (one regenerated from
  a past filler span states its whole length). A position at or past the end is 404 `no such segment
  in this programme` on GET and HEAD, and a thumbnail sheet starting at or past To is 404 `no such
  sheet in this programme`; the sheet holding To is served whole. The path alone decides this,
  whatever the clock, once the Programme's row exists and has started. The start is not cut: a
  `From` off the grid starts the documents at the position holding it, up to d before `From`, and
  the durations count from that position's start. The prefix is a second URL for the same media
  where one position's bytes can differ: a CDN rule keyed on the whole path keeps the two apart
  ([ADR-0016](adr/0016-programme-last-position-trim.md)).
- **A closed programme's HLS playlist is `EVENT` + `ENDLIST`, never `VOD`.** RFC 8216 §6.2.1 lets a
  server add `ENDLIST` between reloads and never retype the playlist, so a player already playing
  the airing programme's playlist is never handed a retyped one. Expect `EVENT` from a playlist that
  ends; do not key a CDN rule or a check on `VOD`.
- **A programme's DASH documents keep `@minimumUpdatePeriod` until they turn static.** DASH-IF's
  timing model (§13.6.4) asks a closing MPD to drop it, and this node does not meet that. dash.js
  never ends a one-Period dynamic SegmentTimeline MPD that has none, so the node keeps it. The cost:
  a dash.js older than 5.2.1 keeps polling, meets the static switch, ignores it and ends at the last
  position it had requested, cutting a viewer who started behind the live edge (dash.js #4591; PR
  #5077, released in 5.2.1, applies the final static MPD). Use dash.js 5.2.1 or later for
  start-over.
- **They turn static at To + 2·d, not at To** (`d` the segment duration). The last position completes
  at To, and dash.js before 5.2.1 ends on what its last dynamic document listed, so the document stays
  dynamic for a player to refresh once onto the end and one more segment to ask for the last
  position. The switch also waits for the last position to be packaged, so To + 2·d is the earliest.
  Between To and then an ended programme's MPD is `dynamic` and refreshes like every manifest
  (`no-cache`).
- **`manifest.mpd` does not signal a programme's end before it turns static.** DASH-IF IOP 4.3
  §4.6.4 has a dynamic MPD signal its end with `@mediaPresentationDuration`. `timeline.mpd` does from
  the moment the programme closes; `manifest.mpd` states it only in the static document at To + 2·d,
  so a player learns the end up to 2·d later there. The reason is dash.js 5.2.1 on a `$Number$` MPD:
  an update stating the end while a last position is still being fetched ends the stream early, and
  `ended` may then never fire. It is a race: it hit 3 of 21 measured start-overs behind the live
  edge.
- **The list keeps the last row per ProgrammeID.** The node writes one row per Programme, so should a
  second row for an ID ever appear, the last replaces the first rather than listing the Programme
  twice, and its documents render over the last row.
- **`playable: true` means the programme is inside the window, not that its documents answer 200.**
  The window's floor is `now − window`, not the segment store's first position, so two nodes with
  different retention agree on what is playable (HA-4). While nothing in a Programme's span is
  complete, its documents answer as the live route does. In its first segment, a request without
  `?nowMS` is held up to 1.5·d + `chunkDuration` (3.5 s at d = 2 s and the default 500 ms) and
  answers once that segment is complete; with `?nowMS` it is 404 `nothing is complete yet that this
  manifest could list` at once. A
  Programme lying wholly between `now − window` and the store's first position (a store younger than
  its timeline, or an HA peer) answers that 404 for as long as it is playable: retrying does not help,
  and another node's store may hold it.
- **Apple's `mediastreamvalidator` reports the multivariant's peak bitrate on a closed programme.**
  With msv 1.24.5, a closed programme's multivariant gets three level-1 errors, "Measured peak
  bitrate compared to multivariant playlist declared value exceeds error tolerance": each rendition,
  with its audio, measured 22 to 35 % under its declared `BANDWIDTH`. A variant's `BANDWIDTH` is the
  larger of the operator's declared `bandwidth` (a nominal when none is declared) and the measured
  peak, on a programme as on live, so a declaration above what the feed delivers stays in it, as on
  the measured node, which declares more than its feed sends. msv compares the measured peak with
  the declared value on a closed playlist only, and drew nothing on the live multivariant of the
  same node. A node whose declared `bandwidth` is within msv's tolerance of its delivered peak
  should not get the message. The node accepts this: closed documents are meant to pass what live ones
  pass, and this is the one msv finding they do not.

OUT-12 holds the rules, `internal/output/programmes.go` the list, `internal/hls/programme_test.go` and
`internal/dash/programme_test.go` the documents.

### What `/api/streams` says about each input

Every channel lists every **declared** input, before its first byte and after its last:

```json
{ "name": "main", "transport": "srt", "endpoint": "srt://srt-in/main", "timeline_inherited": false,
  "carrying": true, "srt_latency_ms": 120, "bits_per_second": 3090947.6, "datagrams_per_second": 310.9,
  "observed_at": "2026-09-17T14:39:29Z", "stale": false }
```

- `endpoint`: the routing key on a door, the socket on UDP/RTP, the master's host on HLS pull
  (`hls-pull://origin.example`, so a token in its path or query is not shown); never a credential.
- `timeline_inherited`: true exactly when the channel declares `anchorSource: "cmaf-ingest-tfdt"`.
- `carrying`: whether this input carries the channel now. Every input of a channel with no standby
  is `true`; of an active/standby group, the leg the redundancy arbiter last chose, from before the
  first unit, and in filler still the leg it last took media from.
- `srt_latency_ms`: the negotiated TSBPD delay, kept across a disconnect.
- The arrival fields are absent on eRTMP and CMAF-Ingest; on a metered input a silent one is `stale`.

### How late an input arrives

Three transports can say how long the network took, exported per input and never alerted on (MON-17).
SRT measures its own round trip; RTP and CMAF-Ingest carry the sender's wall clock, if the sender
stamps it:

| Transport | What it exports | What the sender must do |
|---|---|---|
| SRT | `open_origin_ingest_srt_rtt_seconds` (the round trip), `open_origin_ingest_srt_recv_dropped_total`, `open_origin_ingest_srt_recv_lost_total` | nothing |
| RTP | `open_origin_ingest_oneway_latency_seconds{source="rtcp-sr"}` | send its RTCP to the media port: ffmpeg `rtp://host:port?rtcpport=port` |
| CMAF-Ingest | `open_origin_ingest_oneway_latency_seconds{source="prft"}` | write a `prft` with flags 24 (stamped as it is written) per fragment: ffmpeg's mp4 muxer with `-write_prft wallclock`, or its dash muxer with `-streaming 1 -write_prft 1 -utc_timing_url <url>`, which writes the same |
| UDP, eRTMP | nothing | measure glass to glass outside the node |

The one-way latency is the arrival less the sender's own wall clock, so it is only as true as the
two clocks agree: **both hosts must be NTP-synced**. A sender that stamps nothing exports nothing, and
a stamp ahead of the arrival is dropped rather than shown as a negative. A `prft` with any flags
but 24 exports nothing, since its time is not the send: open-origin's own CMAF output writes flags 0,
the grid position. ffmpeg's `-write_prft pts` writes flags 24 too but stamps the stream's
timestamps, so name `wallclock`. `open_origin_ingest_oneway_latency_seconds` holds its last reading
until the input is removed, as `open_origin_ingest_srt_latency_seconds` does: a sender that
disconnects, stops stamping, or whose stamps fall ahead of the arrival keeps showing its last good
value. The console's input group charts the round trip and the one-way latency by input.

### TLS: three modes, and the first one is no TLS

The control and public listeners and the eRTMP and CMAF-Ingest doors each choose: no `tls` block
(plaintext, right behind a CDN), `mode: "static"` (`cert` and a `keyRef`), or `mode: "acme"`
(`domains`, `email`, `storage`): a node whose stored certificate is missing or expired waits at most
2 min for the CA at bind, and one that cannot get a certificate in that time does not come up. The
SRT door refuses one. A `static` certificate is loaded at bind,
so rotating it is a node restart that drains every channel, accepted until Milestone HA. TLS does not
make the token optional.

```cue
listeners: control: {
    host: "0.0.0.0"
    port: 8080
    auth: {mode: "bearer", tokenRef: {env: "OPEN_ORIGIN_CONTROL_TOKEN"}}
    tls: {
        mode:    "static"
        cert:    "/etc/open-origin/tls/fullchain.pem"
        keyRef: {file: "/etc/open-origin/tls/privkey.pem"}
    }
}
```

Runbook [section 10](runbook.md#10-security-posture) has the rest.

### How many channels a node takes

```cue
node: {
    maxChannels: 50   // the default
    maxUnits:    700  // the default
}
```

`maxChannels` counts; `maxUnits` prices each channel from its declaration (a base, per-track terms by
declared bandwidth, per-input terms by transport, one unit for `thumbnails: true`; the table is
runbook section 9). A channel that does not fit is refused `at_capacity` or `over_budget`, never
admitted to degrade. Fifty reference channels (one HD video, one audio, one UDP input, 14 units)
reach both gates together. Watch `open_origin_node_units_used` against `open_origin_node_units_budget`.

The budget does not price memory. A redundant pair holds what the standby sent, at most
max(`lossTimeout`, silence) + silence; two encoders whose timestamps never meet hold the whole
window, about 50 MB at 6 Mbit/s on a 10 s CMAF-Ingest grid (extrapolated).

The metrics to alert on, in order:

- `open_origin_segment_freshness_seconds`: **the liveness signal** (runbook A5).
- `open_origin_channel_state`, `open_origin_channel_state_time_seconds` (A1, A4).
- `open_origin_segments_filled_total`, `open_origin_filler_max_duration_exceeded` (A1 to A3).
- `open_origin_segments_missed_deadline_total`: not an outage signal (runbook
  [A6](runbook.md#a6-unfillable-deadline-misses)).
- `open_origin_track_missing` (A2).
- `open_origin_reanchors_total`, `open_origin_pts_implausible_total` (A18, A8).
- `open_origin_units_unanchorable_total` (A26 for `reason="off-map"`; `reason="gop-off-grid"` counts a
  channel failed on its keyframe interval, A14).
- `open_origin_spill_resident_bytes`, `open_origin_time_shift_depth_seconds` (A11, A12).

## 8. Restarting a node: what survives, what does not

**The grid survives a restart because it was never stored. The DVR window does not, unless
`node.segdir` gave it somewhere to live.**

- **Without `segdir`** the manifests restart at the live edge and refill over a window; old URLs 404.
- **With `segdir` and the same stream back** the channel resumes its namespace: the same URLs serve
  the same bytes, and the downtime is a gap behind the live edge: all of it on a pushed channel, and
  on a pulled one only what the catch-up below does not reach. "The same stream" is what the node
  compares against the last Configuration it recorded: the grid (segment duration, timescale,
  **frame rate**, availability start), the declared reference video, the set of tracks, and each
  track's init as its parameter sets describe it (codec, profile and level, resolution, sampling) and
  how they code slices. The bytes are not compared, so an encoder back with only a new bitrate
  resumes. Nothing else in the declaration is: a track's `bandwidth` or `language` or the `window`
  can change across a restart without a mint.
- **With `segdir`, packs are created with mode 0644 in directories of 0755** (before the umask), so
  an operator can inspect one without `sudo`.
- **With `segdir`, the recorded programmes survive too**: each is kept as a JSON line in
  `segdir/{channel}/.programmes.jsonl` when it starts, with its title, sub-title, description,
  category and icon, and a restart lists the ones still in the window again.
- **With `segdir`, the timeline survives too**: Configurations, Intervals with their anchor, filler
  spans and programmes are kept in `segdir/.state/timeline.db` (below), and the restarted node
  projects the log it left. It keeps the anchor of the Interval it stopped on when the feed's
  timestamps continue across the restart, so a position keeps its time. A pushed channel lists the
  seconds it was down as a gap. A pulled (`hls-pull`) channel first catches up: it fetches from the
  first position the volume lacks, its clock held back until it reaches the origin's listed edge or
  falls a window behind it, and both manifests list the catch-up as it is written. What the catch-up
  does not reach is the gap: what the origin no longer lists, its oldest 2·d, and anything more than
  the channel's window behind its edge. One INFO, `the resumed channel's catch-up ended`, says when
  and why, in `reason`: `caught-up`, `outrun` (a window behind), `track-never-joined` (a configured
  track that did not join within its `lossTimeout`), or `disarmed` (the channel opened on something
  else first, so the catch-up never began). A `$Number$` DASH player is refused the edge it asks for
  until the catch-up reaches it, as over any gap. An encoder that began its timeline again, or came
  back later than the drift tolerance, gets a new anchor, as a break with no restart would give it
  (OUT-8).
- **An edit to the segment duration, the reference video or the track set, or an encoder back at
  another frame rate, resolution or codec, or coding its slices differently,** mints a new namespace
  that refills from the live edge: the advertised window restarts there, and the DVR before the
  restart is no longer listed. Its segments stay on the volume, for as long as the window keeps them,
  and fetchable by direct URL (OUT-8).
- **A client at the live edge** stalls through the restart if it retries (Safari does) or dies
  (hls.js and dash.js at defaults). A manifest requested before the new Configuration's first segment
  is held up to 1.5·`d` + `chunkDuration`, so a CDN needs a longer origin read timeout.

If viewers seek, configure `node.segdir` and a `segdirQuota` the volume holds **before** the deploy.
On a node with `node.segdir`, a channel that leaves `window` unset keeps 4 h: size `segdirQuota` for
4 h of every such channel's ladder, or write `window`. A quota too small is a warning and refused
packs, never a refused start.
Drain one node at a time, never kill: runbook [section 13](runbook.md#13-draining-a-node). Developer
guide §8.8 to §8.11 are the mechanism.

### Replacing a running node: `serve --takeover`

A restart costs the seconds a node is down. A planned upgrade can cost none: start the new binary
beside the running node, and it takes the node's sockets and its writer, packages the same input
until both have cut a position alike, and answers; only then does the old process exit
([ADR-0017](adr/0017-takeover.md); OUT-8).

```sh
open-origin serve --config node.cue --takeover   # the same config and segdir as the running node
```

The config needs `node.segdir` and `node.segdirQuota`, since the hand-off socket is under the
segdir; without them the takeover is refused. Give the new process the running node's config: one
that cuts a position differently is refused (below). On `udp` and `rtp` input no position is a gap
and no `EXT-X-DISCONTINUITY` or new Period opens. On `hls-pull` input the new process pulls the
origin itself from the playlist's live edge, forwarded nothing: it makes its first playlist read,
and starts the channel with its writes held, while it waits for the seal. The gate below judges the
channel's tracks once the running node's first playlist read is applied, so a takeover it passes
leaves no gap. Outside steady state (the origin stalled or reconfigured, or the new pull resolving
another segment duration or rendition) the two pulls do not cut a position alike: the takeover is
refused naming the track or the same-cut bound, the new process exits, and the running node runs on,
so press again once the origin is steady. A sender on a connection (SRT, RTMP, CMAF ingest) is not
carried over: the running node closes its doors when the new process answers, and the sender
reconnects through its own retry, which is a restart for that encoder.

At or below the running node's last committed position the new process serves the running node's
bytes, not its own cut: before it answers it drops each such position it cut differently from
memory, and once the running node has acknowledged its answer it withdraws the `concealed` event it
held for each position it then serves as the running node cut it, so such a position is listed as
the running node listed it. It withdraws too the `missing` events it held over spans the volume
holds whole: a position the running node had not begun when the new process started, and completed
after, is not listed as a gap. A span the volume holds only in part stays listed as a gap whole, and
so does one the new process withdrew and then found, on a later row, to reach past what the volume
holds. Its log printed each such event as a `timeline event` line when it was cut, so the new
process then logs one INFO line naming them, a `concealed` event as channel/configID/track/position
under `withdrawn` and a `missing` span as channel/configID/track/from-to under `missing_withdrawn`,
and none when it withdrew none:
`msg="withdrew the segment.concealed and segments.missing events for positions this node serves as the running node cut them" withdrawn=[news/1/a-main/4] missing_withdrawn=[news/1/v720/5-6]`.
Such a position is mostly the new process's first position per track, which it opened inside, or, on a
PDT-anchored `hls-pull`, the one just below it; its audio may be concealed there. A position the running node never committed keeps the new process's own cut
and event. A known limit: the new process reads the timeline once, when it starts, so a `concealed`
event the running node writes after that is not in its `/api/channels/{id}/events` or catch-up
counts, and a position the running node concealed then, which the new process cut differently, is
served as the running node cut it and listed as whole.

A plain `serve` on a segdir a running node holds still refuses (one ERROR, `a running node holds
this segdir, so this start is refused; serve --takeover takes a running node over`, exit status 1),
because starting would take the running node's writer role and stop its channels.

**What the logs say.** Every refusal leaves the running node running, unless a SIGTERM or SIGINT
stopped the running node itself before the new process answered (its WARN below), and the new
process exits with status 1. It has written nothing, whether it ends before the seal or after: it
writes only once the running node has acknowledged its answer.

| Where | Line | What it means, and what to do |
|---|---|---|
| running node, INFO | `passed this node's listening sockets and anchors to the process taking it over` | the takeover has begun; it is forwarding what it reads until both cut a position alike on every track |
| running node, WARN | `hand-off send buffer smaller than requested` | the host capped the hand-off connection's send buffer; raise `net.core.wmem_max` ([runbook](runbook.md)) |
| running node, ERROR | `the takeover is refused before the seal; this node runs on`, with `the taker cut <track> position N differently from this node` | the two processes cut one position differently (a different binary or config); nothing was written |
| the same line | `the taker cut no position alike on every forwarded track within the same-cut bound of … (5 positions of d …, the largest segment duration among the channels it forwards)` | no agreement within five positions of the largest `segmentDuration` among the forwarded channels, not `listeners.drainTimeout`; a resolved `hls-pull` channel counts among them though it is forwarded nothing (its tracks are judged and its d enters the bound), and only channels the node runs do: one refused admission or failed is not judged. A forwarded input that is silent, or a channel on filler from it, never agrees. A node that forwards nothing names `among all its channels` and waits only for the taker's version; a node with no channel, or whose channels have no `segmentDuration` yet (hls-pull before its first read), waits for the version within `listeners.drainTimeout` and names it: `within the drain timeout of … (this node has no channel, …)` or `(no channel has a segment duration yet, …)`; one whose forwarded channels have none yet (an arrival-time channel with an hls-pull and a udp input) waits as long for the taker's cuts on them and its version, and names `(no channel it forwards has a segment duration yet, …)` |
| the same line | `the running node speaks version 1, the taker version …` | the two builds speak different hand-off protocol versions; a taker built before versions counts as version 0. The new process logs `the takeover is refused before the seal; the running node runs on and this process exits` |
| running node, ERROR | `the takeover is refused: this node could not commit every pack it had open` | the seal failed: a pack's footer failed, or the seal's deadline cut it short; the node writes again, and a pack it was committing may be swept by the next start. A full volume does not refuse a press: a pack the tier had already refused (`node.segdirQuota` full, a failed open or write) is passed over, and its positions are marked missing at this node's last commit |
| running node, INFO | `the same-cut gate passed on this track: the taker cut a position as this node did`, with `channel`, `track`, `position`, `sha256` and `taker_sha256` | one line per track the gate judged, before the seal line: the position both processes cut alike and the sha256 of each one's bytes. A takeover whose gate judged no track (every channel fed over a connection) logs none |
| running node, INFO | `sealed for the process taking this node over; running on until it answers` | the writer is about to switch; the node still reads, packages and serves |
| running node, WARN | `the process taking this node over went away before it sealed`, or `stopped reading what this node forwards before it sealed; this node takes the takeover back and runs on` | the new process died or stalled before the seal; nothing was written, and the node runs on |
| running node, WARN or ERROR | `… stopped reading what this node forwards before it was told the seal; …` | the new process stalled at the seal. The WARN says the node took the takeover back, wrote what it held and runs on; the ERROR (`and this node could not write what it held; it runs on`) says the held writes were not released |
| running node, WARN | `the process taking this node over stopped reading what this node forwards after the seal; this node pauses reading its udp sockets, …` | the new process stopped reading after the seal. The node keeps what it could not send and stops reading its udp sockets, so what arrives waits in each socket's kernel buffer, which drops uncounted what overflows it. One more WARN ends the pause: `… end here: it stops reading for good, …` once the new process answered, or `this node resumes reading its udp sockets, …` once it went away or did not answer within the drain timeout, or this node stops |
| running node, WARN | `the process taking this node over went away before it answered; this node takes its writer terms back and runs on` | the new process died after the seal and before it answered; the node takes its writer terms back and runs on |
| running node, ERROR | `… did not answer within the drain timeout after the seal; this node ends the takeover, takes its writer terms back and runs on` | the new process is alive but wedged; the same take-back |
| running node, ERROR | `the process taking this node over went away or did not answer, and this node could not take its writer terms back; it runs on` | the take-back failed: the node runs on, but its writer terms or held writes were not secured, so check that no other process still writes this segdir |
| running node, WARN | `this node was stopped before the process taking it over answered; it ends the takeover, takes its writer terms back, writes what it held and exits` | a SIGTERM or SIGINT reached the running node after its seal (or during it) and before the new process answered. It refuses the takeover, takes its writer terms back, writes what it held since the seal and exits; the new process exits too, so nothing serves this segdir until a node is started |
| running node, ERROR | `this node was stopped before the process taking it over answered, and could not take its writer terms back or write what it held; it exits` | the same stop, but the take-back or the write of what it held failed, and its `error` says which: the media and rows since the seal may be on no volume. Nothing serves until a node is started |
| running node, ERROR | `the process taking this node over answered but had not read what this node forwarded` | the running node's last reads, and its newest position, never reached the new process; `datagrams` and `bytes` say how much it read and discarded: look for a gap at the switch |
| running node, INFO | `handed over to the process taking this node over; exiting` | done; the old process exits with status 0. A drain that overran or failed adds `phase` (`delivery`, `channels` or `control`, the first that did) and its `error`, as `drain deadline expired` does on an ordinary stop |
| running node, ERROR | `the hand-off socket stopped accepting` | the socket failed while the node ran; no takeover can reach it until the node restarts |
| new process, INFO | `took the running node's listening sockets and anchors over its hand-off socket` | the sockets arrived. `anchors` counts what was passed; the new process keeps each anchor from the timeline database |
| new process, ERROR | `the takeover ended before this node answered; it exits, and the running node runs on` | the takeover ended before the new process answered, and its `error` says why: the running node refused (its own line says which), went away before the seal, or a SIGTERM or SIGINT arrived; after the seal, a writer term the running node had taken back, or a failed read of the volume while it dropped the positions it cut differently from the running node. The running node runs on, unless the `error` says `this node was stopped before the taker answered`: then the running node was stopped, wrote what it held and exits, and nothing serves until a node is started |
| new process, WARN | `the running node has not confirmed the takeover within the drain timeout of this node's answer; this node writes and serves nothing until it does. Ending the running node's process (SIGKILL if a SIGTERM does not end it) lets this node write what it holds and serve; stopping this node loses the channels' media since the seal` | the new process answered and waits, with no time limit, for the old one's end ('E') or for its connection to end, and writes nothing until then; logged once, when the wait passes the drain timeout. A frozen or wedged old process is the usual cause: end it as the line says. The new process holds a copy of every pack it cuts in memory from its own start, not from its answer or this WARN, until that end, with no bound: its memory grows at the channels' summed bitrate (10 channels of 10 Mbit/s: about 45 GB an hour; runbook [section 9](runbook.md#9-capacity-the-two-gates-a-node-refuses-on)) |
| new process, ERROR | `serve --takeover was stopped, and the running node did not confirm the takeover within the drain timeout of the stop; this node exits having written nothing, so if the running node read its answer, every channel's media since the seal is on no volume and nothing serves until a node is started`, with `signal` | a SIGTERM or SIGINT arrived during that wait, and neither an 'E' nor the end of the old process's connection came within the drain timeout of it. The old process still holds the segdir, so a plain start is refused: end it first, as the WARN above says, then start a node. A pushed channel's media since the seal is lost, and a pulled channel's restart catches up what its origin still lists (§8) |
| new process, ERROR | `the running node took the takeover back before this node's answer reached it; it exits, and the running node runs on` | the running node gave up on the answer first (it wrote again under a higher term); the new process exits. If the `error` says `this node was stopped before the taker answered`, the running node was stopped instead: it wrote what it held and exits too, and nothing serves until a node is started |
| new process, ERROR | `this node could not write every position it held since the seal; it serves on, and each is marked missing once memory lets it go`, with `unwritten` | after the old process's end, the positions `unwritten` names, held since the seal, were not written to the volume; an `error`, when present, says why, and names any record that failed to write too (the record line below is then not logged). The new process serves on and serves them from memory; as memory lets each go it is marked missing, and the events name the volume as not having kept it |
| new process, ERROR | `this node could not write every record it held since the seal; it serves on` | every position held since the seal was written, but a record held beside them (a programme or resumption record) failed to write, and its `error` says why |
| new process, ERROR | `this node could not read which positions the volume holds for a track it held since the seal, so it wrote each one it held for it; it serves on` | reading the volume's committed positions failed, and its `error` says why; the new process wrote every position it held for that track rather than skip the ones the old process had written |
| new process, ERROR | `this node could not write the events it held since the seal; it serves on` | after the old process's end, writing the timeline rows held since the seal failed, and its `error` says why. The new process serves on |
| either process, WARN | `another process sharing the timeline database during the takeover marked it untrusted, so nothing more is written to it this run and the timeline goes on in memory; the next start sets the file aside and resumes each channel from its packs and .configuration`, with `path` | while both held the timeline database, the other process could not write a row to it or the new process could not open it, and marked it (`timeline.db.untrusted`, below). Logged once, by the new process as it writes the events it held since the seal, or by the running node as it writes what it held since its seal, when the takeover fails or is taken back after it, or by the running node as it takes the takeover back before the seal; neither process logs it when the other could not write the marker: a failed write then renames the file aside at once, so the survivor writes on into `timeline.db.broken-<time>` and the next start begins an empty database, and a failed Open leaves no marker at all. The node serves on (a running node stopped before the answer exits instead, as its WARN says); the next start sets the file aside and resumes each channel from its packs and `.configuration` |
| new process, INFO | `the running node sealed and this node answered: it writes from here on` | the switch is done; the old process now drains and exits |
| new process, ERROR | `the srt door could not take the running node's port; this node serves on with no srt door, and does not retry the bind` | the SRT door did not bind after the old node's closed, and is not tried again, so SRT senders cannot connect to this node |
| new process, WARN | `the running node stopped reading, but had not been caught up with and exited within the drain timeout after that; serving on` | the old process sent its end ('E'), but the new one had not packaged up to the newest position the old one said it had, or the old one had not exited, within the drain timeout from the end of the new one's write of what it held; the new one serves on regardless |
| new process, ERROR | `serve --takeover was stopped before the running node handed its sockets over; nothing was taken, exiting` | a SIGTERM or SIGINT ended it while it waited |
| new process, ERROR | `another start is taking this segdir, so this takeover is refused; retry once that start has finished` | two takeovers at once; the first one finishes |
| stderr | `open-origin: --takeover: ingest: no running node answers on the hand-off socket …` | nothing runs on this segdir, or its node has no hand-off socket (it logged `starts without its hand-off socket` when it started); start the node as usual |
| running node, WARN | `reload refused: a takeover of this node is under way`, with `generation` | a SIGHUP arrived while a new process was on the hand-off socket, and nothing was applied: the new process runs the configuration it loaded at its start, so the change would be undone at the hand-over. Send SIGHUP again once the takeover has ended, to whichever process then serves. A control-API change in that span is refused the same way, with 503 and `a takeover of this node is under way; send the change again once it has ended`, and its `control transaction` line says `outcome=refused status=503`. A change written to the file after the new process started and before it reached the socket is not in the configuration the new process runs: send SIGHUP to it once the takeover has ended |
| running node, INFO | `a restart was asked for on the control listener; serve --takeover is started and takes this node over`, with `successor_pid` | the console's Restart started the new process (below); `successor_pid` is its pid |
| running node, ERROR | `the serve --takeover this node started exited before it took this node over: <status>; this node runs on` | the process a Restart started exited before it reached the hand-off socket; its own lines on the node's stderr say why. The node runs on |

### Restart from the console

The console's **Restart** (`POST /api/node/restart`, with a JSON body) is the takeover above,
started by the node itself: it starts the binary at the path it was started from as `serve
--takeover` with its own arguments, in a session of its own and writing to the node's stdout and
stderr, and answers 202. Nothing drains; the old process exits with status 0 once the new one
answers. A node that cannot be taken over refuses with 409 and its reason as text, logs it as an
ERROR (`a restart was asked for on the control listener and is refused; this node runs on`), and
runs on: one with no `node.segdir` and `node.segdirQuota`, one that started without its hand-off
socket, one a takeover is already under way on, and one that is PID 1, whose exit would end the
container and the successor with it. A binary that cannot be started is a 500 with the error.
The console asks first, and names the channels whose carrying input (`carrying` in `/api/streams`)
is SRT, eRTMP or CMAF-Ingest, since those senders reconnect; a udp channel on its SRT standby is
named, and the same channel on its udp active is not. A channel no input reads as carrying, which
a body read mid-switchover can show, is named as if every input carried it.

`/api/streams` says which process serves and what the last press did: `node.pid`,
`node.started_at`, and, after the first press, `node.restart` with `state` (`taking-over`, or
`refused`), `at` and, for a refusal, `reason`. A press whose takeover then ends with the old node
running on is `refused`, its reason the line the node logged in the table above, or the new
process's exit status when it exited before reaching the hand-off socket. A new process that
neither exits nor reaches the hand-off socket leaves the press `taking-over`, and every further
press answers 409 as under way, until that process ends: how long `serve --takeover` waits for
the socket has no bound of its own, so stop it with a SIGTERM to its `successor_pid`.
No alert fires on a press's outcome, and no metric counts it: a press that ends refused shows only
in `node.restart` and in the line the node logged.

Under a systemd service unit the default `KillMode=control-group` stops every process of the unit,
the successor included, once the old process exits: a session of its own does not leave the unit's
cgroup. Run the node in a scope (`systemd-run --scope open-origin serve …`) to use Restart there, or
replace a service's node from outside it.

### What `<segdir>/.state/` holds

`.state/` is the node's state, as the channel directories are its media. Its files, by name:

- `timeline.db`, the timeline's database (SQLite), with the `timeline.db-wal` and `timeline.db-shm`
  files SQLite keeps beside it while it is open. A segdir written before the database has none and
  resumes each channel from its packs and `.configuration`.
- `handoff.sock`, mode 0600, the socket a running node answers a takeover on. A stopped node's is
  replaced by the next start.
- `timeline.db.untrusted`, a marker: a row could not be written, the file would not open, or a newer
  build's file was found, so the file no longer holds what the run served. The run goes on with its
  timeline in memory. During a takeover the other process may have left it; the one that serves on
  then says so once, in the cases the takeover table's line names, and goes on in memory too.
- `timeline.db.broken-<time>`, the file the next start set aside because of that marker, with its
  `-wal` and `-shm`, and a `-1`, `-2` suffix after the time where the name was taken. It is never
  overwritten; look into it or delete it. The start then begins an empty database.

The folder's name is `.state`, with the dot. Packs and the per-channel records stay in the channel
directories.
