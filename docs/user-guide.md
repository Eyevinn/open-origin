# fluxpackr — User Guide

fluxpackr is a live video **origin packager**: a single Go binary that takes a live video feed from
an encoder (MPEG-2 TS over UDP, RTP or SRT, Enhanced RTMP, or DASH-IF CMAF-Ingest; section 2) and
serves it to players as **DASH and HLS** — the two streaming formats browsers, phones, and TVs
actually play. You point an encoder at it, and it gives you URLs a video player can open.

The channel also stays on air when the feed does not: an input that stops is replaced by generated
slate on the same grid, and a channel that declares its format can go on air before its first
packet arrives (section 6).

---

## 1. The one idea that explains everything else

Most packagers keep state: "the current segment number is 4711, the stream started at 09:32:11…".
fluxpackr replaces that state with arithmetic. Time is divided into a fixed grid of, say, 2-second
slots since the Unix epoch, and **segment N always covers wall-clock time `[2s·N, 2s·(N+1))`**.

That single rule has consequences you will notice as a user:

- **Restarts are free.** If the process dies and comes back, it recomputes where "now" falls on the
  grid instead of recovering a counter. Players keep playing.
- **Segment URLs are predictable.** The number in a segment URL *is* the wall-clock time.
- **Manifests are pure functions.** Ask "what did the playlist look like ten minutes ago?" by adding
  `?nowMS=<unix-millis>` to any manifest URL, and you get exactly that document.

There is one demand in exchange: **the encoder must cooperate with the grid.** Every rendition must
put an IDR frame (a point where a decoder can start) exactly on every segment boundary. In ffmpeg
terms, at 25 fps with 2-second segments that means `-g 50 -keyint_min 50 -sc_threshold 0`. A feed
that breaks this contract is refused by name at startup, not silently packaged wrong. The same
holds mid-run: an encoder restarted with an IDR cadence that no longer divides the segment duration
fails the whole channel with the same reason, for good, until the encoder is fixed and the channel
restarted.

The full vocabulary (Configuration, Interval, filler span, timing anchor…) lives in `CONTEXT.md` at
the repository root. You do not need it for the quickstart; you will want it before reading logs.

## 2. What works today, and what does not

**Works now:**

- Ingest, six ways in. **MPEG-2 TS over UDP unicast, UDP multicast and RTP**, where the channel
  owns the port; and **SRT, Enhanced RTMP v2 and DASH-IF CMAF-Ingest**, where the *node* owns one
  door and the channel is chosen by what the connection presents — a `streamid`, an app plus stream
  key, a URL path. SRT runs in either direction, listener or caller, and its passphrase is the
  admission rule the protocol actually has; Enhanced RTMP routes by app and stream key and counts
  in milliseconds; CMAF-Ingest is the one transport that carries its own timeline. Section 5 has
  every door's fields and clocks. Input parsing is fuzzed and hardened on every path — a corrupted
  feed logs and degrades, it never crashes the process.
- **Hot/standby input redundancy** on any transport: two inputs on one channel, the standby
  connected and metered continuously, so a failover is a decision rather than a connection setup.
  Section 6.9, and `examples/redundant-inputs.cue`.
- Packaging: chunked CMAF/fMP4 (H.264 video + AAC audio), including B-frame/reordered content.
  AAC is packaged as AAC-LC only: an Enhanced RTMP or CMAF-Ingest encoder that declares HE-AAC (SBR) is
  refused under `reason="init-unpackageable"` (runbook,
  [Reading a door's refusal reasons](runbook.md#reading-a-doors-refusal-reasons)). Set the
  encoder's AAC profile to LC.
- Delivery: **DASH** (both `$Number$`-template and SegmentTimeline manifests) and **HLS**
  (multivariant + media playlists) from the same segment bytes, on one public HTTP port.
  The MPD declares one profile, `urn:mpeg:dash:profile:isoff-live:2011`, not the CMAF profile, and
  its SegmentTimeline manifest addresses segments by `$Time$` only, never `$Number$` (dash.js reads
  no `S@n`); the default `$Number$`-template manifest is unaffected. On an `hls-program-date-time`
  channel `manifest.mpd` is the SegmentTimeline document itself, and its
  `@suggestedPresentationDelay` is 2·`d` plus the cap the channel's origin-edge clock may run behind
  the wall clock: min(3·T, `window` − 2·`d`), T the largest `EXT-X-TARGETDURATION` its playlists
  list (18.4 s on SVT1's 3.2 s segments). Until a playlist is listed it is 2·`d`.
- Segment timing a validator or a player may check. Every media segment carries one `prft`, stamped
  from the grid (the NTP form of `availabilityStartTime` plus the segment's `tfdt`), never from the
  wall clock, so two nodes write identical bytes. No audio edit list is written, so an audio
  segment's `tfdt` is its first frame's own decode time, up to one AAC frame (21 ms at 48 kHz) after
  `d·N`; video's is `d·N`.
- **Colour signalling.** Every HLS variant states `VIDEO-RANGE`; a video AdaptationSet whose
  bitstream described its colour carries the CICP triplet as `SupplementalProperty` descriptors;
  every video init carries a `colr` box, and an HDR stream's `mdcv` and `clli` beside it. All of it
  is read from the encoder's VUI and none of it is configurable — section 5 says where each value
  comes from, and what one colour volume per channel means for a ladder.
- **ABR ladders without transcoding**: you feed N pre-encoded renditions of the same piece of content (from
  one encoder), fluxpackr verifies they are aligned and serves them as one ladder.
- **Encoder restart and resolution change mid-stream**: the stream re-anchors or starts a new
  Configuration, and players play through it without a fatal error.
- **Time-shift/DVR**: a configurable window, backed by a RAM ring that spills to local disk, with
  seek-back past the RAM ring served from the spill tier.
- Operations: config validation, live reload (SIGHUP) and **editing the configuration over the API or
  the operator page**, graceful drain (SIGTERM), health/readiness
  endpoints, and ~20 Prometheus metric families including the one that actually tells you a channel
  is alive (`fluxpackr_segment_freshness_seconds`).
- **Slate/filler.** An input that stops is stood in for by generated slate on the same grid, under
  the same init segment, so the channel keeps publishing and the player does not re-initialise.
  **AVC or HEVC video, and AAC or Dolby audio.** AV1 is not filled at all. Dolby is filled only at
  the two shapes a silence frame is committed for; section 6.8 has the matrix. HEVC is filled with
  weighted prediction on or off, so x265 at ffmpeg's defaults fills (#111). Section 6 is the long
  form.
- **Cold start on slate.** A channel that declares `frameRate`, each video track's `resolution` and
  each audio track's `channels` opens a Configuration from the declaration and serves slate before
  any media arrives; media whose init-defining fields match the synthesised ones is then adopted
  with no boundary, and anything else is an ordinary Configuration boundary. Section 6.5.
- **A broken GOP publishes something valid.** A segment whose media stopped short is published
  short, padded with the last picture, or spliced with slate, as `filler.gopPolicy` says, and the
  choice is recorded on the timeline as `segment.concealed`. Section 6.7.

**Not yet built (later milestones):**

- **No AV1 slate.** A channel whose Configuration is AV1 is not filled at all — it reports
  `DEGRADED` through the outage and every video position is marked `EXT-X-GAP`. There is no other
  path — do not plan an AV1 channel on the assumption that something will fill it.
- **No AV1 or VP9 ingest.** Both are refused by name at the Enhanced RTMP door (section 5).
- **No SMPTE 2022-1/-7 FEC and no hot/hot hitless merge** (ING-7). Input redundancy is
  hot/**standby** only: a failover is a switch rather than a merge of two streams into one.
- No DRM/encryption (M4). No ad insertion (SCTE-35 passthrough decoding exists in demux, but no
  SGAI). No subtitles/captions rendering. No low-latency modes (LL-HLS parts / LL-DASH). No FAST
  channels, no multi-node HA, no MoQ. There is no code for any of it, and no empty package standing
  in for it either: each arrives in the milestone that has a consumer.

**Known rough edges you may hit:**

- **A frame-rate change nothing else marks is not noticed.** A source that changes its frame rate
  is detected when it arrives as a timestamp jump whose resumed run steps at another broadcast rate,
  or as a parameter-set change. One with neither (the timestamps run on unbroken and no new
  parameter set arrives) is not detected, and the channel keeps the rate the input declared
  (DEMUX-10; deferred until a feed is seen doing it).
- **Give dash.js `timeline.mpd`.** `manifest.mpd` implies every number by its `$Number$` template,
  including a position no track has (on an `hls-program-date-time` channel it is the SegmentTimeline
  document already). Every slow source clock's re-anchor leaves one (about every
  11 h at 50 ppm with 2 s segments). dash.js 4.7.4 asks for that number as soon as the clock makes
  it due, is answered 404 and can stall for good. The node cannot end the Period early enough to
  help: the position is recorded missing at the instant it falls due (#788, #745). `timeline.mpd`
  leaves the position out of its S run, and dash.js plays across it. A dash.js player that loads
  `manifest.mpd` in a channel's first ~2 s can start 2 s behind the live edge instead of 4,
  and can then stall once for about 2 s, because in that window the document advertises one
  segment of time-shift depth. `timeline.mpd` does not have this window, and it asks a player to
  re-read it **twice a segment** (`minimumUpdatePeriod` is `d`/2) where `manifest.mpd` asks once a
  segment. Budget for it at a CDN: one `timeline.mpd` request per second per dash.js viewer at
  `d` = 2 s. Around a Configuration boundary both documents announce `d`/4 for a few refreshes, and
  under `periodPolicy: "interval"` they do the same around every re-anchor's Period.
- A ladder whose legs have different frame rates is served, but every variant *declares* the
  anchoring leg's rate.
- **Audio segments are not all `d` long.** An AAC frame is 1024 samples and a segment holds the
  frames that start inside its position, so its first frame can start up to one frame (21 ms at
  48 kHz) after the position does. At 48 kHz a 2 s position is 93.75 frames, and the audio segments
  carry 94, 94, 94 and 93 frames in turn: each within one frame of `d`, and every four of them
  exactly 8 s. It is not drift, and nothing accumulates.
- `fluxpackr_channel_state` reaches `FILLER` at the loss timeout **plus up to half a segment**,
  because the detector runs on the packager's twice-per-segment tick. Nothing is lost by it: the
  fill backfills from where the media stopped, and the timeline dates the span at the loss instant.
- A cold-started channel that has only ever served slate advertises its declared `BANDWIDTH`
  beside a measured `AVERAGE-BANDWIDTH` three orders of magnitude lower, because slate is a run of
  skipped frames. It is honest, and it is also the number an ABR player picks its first rendition with.
- **A hidden timestamp step costs one segment or more.** A step in the encoder's timestamps that
  nothing on the wire flags, or an encoder that restarts after an outage longer than half a segment on a different
  phase of the grid, leaves every later key frame off its position's boundary. The channel re-anchors
  at the next key frame that lands off its boundary: one `EXT-X-DISCONTINUITY` and one Period if
  `periodPolicy` is `"interval"`, no hold, and the channel stays `LIVE`. The cost is the
  misplaced key frame's position, listed as `EXT-X-GAP`. A step of one frame or more that stays inside
  the open position also costs the rest of that position: up to two segments of video, and up to one of
  audio on a forward step (a backward step loses a step's worth of audio). A step that lands in the
  previous position, or a step under one frame, costs the one position (measured: +100 ms one frame
  after a position's start loses two segments of video and one of audio; -100 ms at 12.04 s loses one). A step of a whole number of
  GOPs within the drift tolerance (half a segment) heals with no re-anchor; a longer one, such as one
  GOP when the GOP is a whole segment, is a jump and re-anchors at its next key frame. A loss burst of k >= 2 frames across a boundary that takes its head key frame, plus a scene cut exactly k
  frames after the boundary, costs two segments. On a millisecond clock (Enhanced RTMP) more re-anchors happen
  under jitter than before, on positions that were being lost anyway (#1101). A ladder leg that steps
  alone no longer re-anchors the channel: that leg loses its own positions and its siblings keep
  theirs, at a cost on legs stamped independently (#1105, ADR-0012). ADR-0008's and ADR-0012's
  2026-10-16 notes have the numbers.
- **A restart marks only a moved timeline.** After an in-process restart (a configuration edit) the
  DASH Period under `periodPolicy: "interval"` and the HLS `EXT-X-DISCONTINUITY` appear only when the
  timing map moved, not when the feed ran straight on. The comparison is exact and assumes a segment
  duration that is a whole number of nanoseconds (after a 33-bit wrap, of 90 kHz ticks), which the
  common durations (2 s, 2.002 s, 1.001 s, 6 s) are, and 1.25125 s is not after a wrap (#1084).
- **Open, left for later.** What an input must do, and the limits still open, are section 5's
  [Input requirements](#input-requirements); #1102, #1103, #1104 and #1106 are fixed, and audio
  arriving well ahead of its video is a known limit there (#1109). No per-rendition map is
  built for a video leg: lip-sync comes first (#1107, decided).

## 3. Quickstart: your first live channel

**Prerequisites.** The Go toolchain (version pinned in `go.mod`; currently Go 1.26) and Python 3 for
the full check. For an actual live feed you also want `ffmpeg`. Nothing else — linters and the CUE
tool are pinned as Go tool dependencies.

**Build:**

```sh
make check        # build + full test suite + lint + API gates (the one command CI runs)
# or just:
make build        # produces ./fluxpackr
./fluxpackr version
```

**Start the feed first.** This order matters: a channel has a 10-second start deadline, and a node
started with no media arriving will fail the channel by name. Start ffmpeg, see frames flowing,
*then* start the node.

**Unless the channel wrote its format down.** A channel that declares `frameRate`, every video
track's `resolution` and every audio track's `channels` opens a Configuration from that declaration
and goes on air on slate before its first ingest — the deadline never applies to it. Half a
declaration is neither, and the loader refuses it. Section 6.5 has the details;
`examples/cold-start.cue` is the one example that declares its format and is meant to be started
with no feed.

**That failure is permanent, and it is quiet.** Missing the deadline is not retried: the channel
does not restart, `fluxpackr_channel_restarts_total` stays at 0, and it will *not* recover if the
feed shows up a moment later. The strictness is deliberate (at start, a silent input is far more
likely a wrong port than an outage), but the only place it announces itself is the node's log at
the ten-second mark and the `reason` field here:

```sh
curl -s localhost:8080/api/streams | grep -E 'lifecycle|reason'
```

If that reads `"lifecycle": "failed"` with `no input at udp://…`, restart the node after the feed is
running. Nothing else will clear it.

This command generates a 720p test pattern with a 1 kHz tone, matching what
`examples/single-track.cue` declares:

```sh
ffmpeg -re -f lavfi -i "testsrc2=size=1280x720:rate=25" \
  -f lavfi -i "sine=frequency=1000:sample_rate=48000" \
  -c:v libx264 -g 50 -keyint_min 50 -sc_threshold 0 -c:a aac -b:a 128k \
  -f mpegts "udp://127.0.0.1:5000?pkt_size=1316"
```

**Start the node** (in a second terminal):

```sh
./fluxpackr serve -config examples/single-track.cue
```

**Check it is alive.** The node binds two ports, and the split is deliberate — operational endpoints
never appear on the public port:

```sh
curl localhost:8080/readyz                     # control port: readiness
curl -s localhost:8080/api/streams | jq        # what channels/tracks are running
curl -s localhost:8080/metrics | grep -E 'segment_freshness|channel_state'
```

**Fetch the stream** (public port):

```sh
curl -s localhost:8081/channels/demo/hls/index.m3u8      # HLS multivariant playlist
curl -s localhost:8081/channels/demo/dash/manifest.mpd   # DASH manifest
```

**Play it.** The fastest check needs no browser:

```sh
ffplay 'http://127.0.0.1:8081/channels/demo/hls/index.m3u8'
```

**Stop it** with Ctrl-C / `SIGTERM`: the node fails readiness first, then drains open requests and
lets each channel finish the segment it is writing — so the last position a player fetches is a whole
one — within `listeners.drainTimeout` before exiting. Expect the stop to take up to one segment
duration for that reason; a deadline shorter than that is honoured, and the position is cut short
instead.

### Trying the awkward moments by hand

A live origin proves itself in the awkward moments, not on the happy path. Each row is a thing to
do with the feed and the node from above, watched through the player page from section 4, and what
you should see. The always-on cases — a minute on slate, a flapping input, audio-only loss, the
dead-channel deadline, a cold start with no feed, a written-down loss timeout — are section 6's,
each with its own by-hand line.

| Scenario | Do this | You should see |
|---|---|---|
| **ABR ladder** | Run the three-leg ffmpeg command from `examples/abr-ladder.cue`'s header and force switches with the player page's rendition buttons. | Three transport streams come out as one DASH manifest and one HLS multivariant playlist, and forced switches play without a stall. fluxpackr does not transcode: it verifies the legs are genuinely aligned rather than trusting it. |
| **Encoder restart** | Kill ffmpeg mid-play and start it again with the same command. | `fluxpackr_reanchors_total` increments; the new timestamps are mapped onto the same unmoved grid, exactly one discontinuity is published to both protocols, and the stream's advertised start time never moves. An encoder whose timestamps follow the wall clock comes back ahead by the outage instead: it continues on the same anchor with no discontinuity only when the outage ends on a whole number of GOPs, and the outage's positions are treated as any input loss. Otherwise its key frames land off their positions' boundaries and the channel re-anchors at the first one that does: one `EXT-X-DISCONTINUITY`, `fluxpackr_reanchors_total{cause="timeline"}` moves, and at least one segment is lost, listed as `EXT-X-GAP` (see "Known rough edges" in section 2 for the full cost). `docs/developer-guide.md` §8.16 has the rules. |
| **Packager restart** | Ctrl-C the node while ffmpeg keeps running, then start it again. | The same grid and `availabilityStartTime` come back, because they were never stored. The DVR window comes back empty unless `node.segdir` gave it somewhere to live — section 8, before a rolling deploy. |
| **Resolution change** | Restart the feed with a different `-s:v`. | A new Configuration: new init segments, a new DASH Period, and an HLS playlist that bridges the boundary with `EXT-X-DISCONTINUITY` and a second `EXT-X-MAP`. The audio position the boundary falls in can be short — a `segment.concealed` row with a `pad` policy on the audio track — because the retired encode's last frames are dropped rather than published (`docs/developer-guide.md` §8.12). The multivariant playlist's `RESOLUTION`/`CODECS` describe only the current Configuration. |
| **Time-shift and DVR seek** | Set `window: "10m"` and drag the player's scrubber back — or add `?nowMS=<unix-millis>` to any manifest URL to see the document exactly as it was at that instant. | Recent segments live in RAM, older ones spill into packs on disk and read back byte-identical. After a `SIGKILL` mid-write, fully written packs survive the restart and half-written ones are cleaned up. |
| **Input loss and recovery** | Kill one ffmpeg leg (or the whole feed); watch `fluxpackr_channel_state`, `fluxpackr_segments_filled_total` and `fluxpackr_segment_freshness_seconds`; then restore the feed. | `DEGRADED` within one to two segment durations, then `FILLER` after `filler.lossTimeout` with the missing tracks generated, freshness under a segment duration throughout and no `EXT-X-GAP`. Killing one rendition of a ladder degrades only that track. Recovery re-anchors into a new Interval when the timestamps came back broken, or when a feed whose SRT, UDP or RTP session was lost came back on a new session with its old timeline, seconds later than those timestamps say (a relay replaying a buffer; runbook [A7](runbook.md#a7-spans-the-archive-refused)); a feed whose timestamps ran on through the outage keeps its anchor. Request counts stay green on a dead channel and are exactly the wrong thing to watch. |
| **A source that returns late on its own timeline** | Put a relay that buffers between the encoder and an SRT input, drop its connection for a few segments and then let it reconnect and send on, late, from where it stopped. | Where the return comes on a new session of a door that stamps it (SRT, or UDP or RTP whose session was lost and bound again) the channel re-anchors at the return: one `EXT-X-DISCONTINUITY` (one Period still in DASH under the default `periodPolicy`, and a new Period under `"interval"`), then every position full, with the programme carrying on from where it stopped. A return within one session is not stamped (a UDP or RTP sender that goes silent without its session being lost, an Enhanced RTMP or arrival-anchored CMAF-Ingest session that stalls), and it costs: the channel places it on the anchor it left, so a return more than 2·`d` late, counting how far into its position the anchor fell, has its positions completed short, about half of them listed `EXT-X-GAP`, and their late tails refused by the archive (runbook [A7](runbook.md#a7-spans-the-archive-refused)), for as long as it stays late: nothing re-anchors it until the channel re-anchors for another reason or restarts. OBS and ffmpeg restart their timelines when they reconnect (OBS's `init_connect` resets its timestamp offset and drops what it buffered), so they re-anchor on the step at once and are not this case. `docs/developer-guide.md` §8.14 has the mechanism. |
| **Corrupted input** | Replay the committed capture through `hack/tsfeed/tsfeed.py` with one of the seeded corruption plans. | The channel logs, conceals or degrades — it never panics and never restarts, because a restart would silently drop the DVR window. `DEGRADED` is a normal reading here, and **corruption can open a new Configuration**: a bit flip inside a parameter set is indistinguishable from an encoder legitimately changing one, so the channel closes the Interval `reason: "reconfigured"` and opens a new DASH Period and HLS discontinuity from nothing but a damaged SPS, and a second when the intact set returns (a parameter-set change is a boundary at once, and a corrupted SPS that still builds an init costs two; one that does not parse, or a parameter set that cannot be packaged, costs none (the demuxer or the sink refuses it, and a track the sink refused stays quarantined until a clean set returns); ADR-0008's 2026-10-16 note and its 2026-10-16 correction). |
| **RTP loss and reordering** | Feed with `hack/tsfeed/tsfeed.py --transport rtp` and its loss and reordering options. | Adjacent swaps put back in order by a reorder window sixteen datagrams deep, sequence holes declared as ingest loss, production advancing, zero channel restarts. RTP is the only input with a reorder window, because it is the only one that numbers its datagrams; SRT reorders inside `latency`, and Enhanced RTMP and CMAF-Ingest arrive over TCP. |
| **A source clock that drifts** | Feed with `hack/tsfeed/tsfeed.py --ppm`. | The channel lets the encoder's clock lead or lag and corrects nothing: no frame is dropped or padded for it, the grid never moves and nothing re-anchors to correct it, short of the 30 s lead cap below (ADR-0008's 2026-10-12 addendum). What grows is the distance between the encoder's timestamps and this node's clock, at the clock's own rate, shown by `fluxpackr_ingest_clock_skew_seconds`. A fast clock's media waits that much longer in the pacer, so the channel's latency grows, and once the lead passes 30 s the pacer refuses units and, after half a segment of that, the channel re-anchors (`cause="timeline"`), skipping about 30 s of the programme and starting again near zero lead, every 30 s of lead (accepted for now and to be solved later, #1045; it is revisited when A16's ticket fires on the ahead side for a real source): about 8 h after the anchor at +1000 ppm, 50 minutes at +1 %. A slow clock's positions complete that much later, and once that passes the 2·`d` deadline grace their late tails are refused: at 2 s segments after 11 to 22 h at 50 ppm. Runbook [A16](runbook.md#a16-ingest-clock-skew) tickets the distance at 5 s and pages when it passes 30 s behind (a fast clock's distance is not reported much past 30 s ahead). The fix is the encoder's clock (NTP), then a channel restart to re-anchor; `fluxpackr_node_clock_slew_ppm` says whether it is the encoder's clock or this node's own NTP ([Reading the clock series](runbook.md#reading-the-clock-series)). |
| **Multicast input** | Run `examples/multicast.cue`: the unicast configuration with a group address (`239.x.x.x`) **and an `interface` field beside it**, naming the interface to join the group on. | Playlists consistent across tracks on a machine that routes multicast. A single-host run reaches the channel through the kernel's own loopback of a joined group and does not verify the "many receivers on the network" half; that needs a second machine. |

## 4. Watching it in a real browser

The origin serves media and nothing else — no HTML, no CORS headers — so browser JS players cannot
fetch from it directly. The repo ships a small proxy that puts a player page and the origin on one
HTTP origin:

```sh
npm ci --prefix hack/player                     # one-time: pins hls.js 1.5.20 + dash.js 4.7.4 locally
./hack/player/serve.py --origin http://127.0.0.1:8081 --port 8000
open 'http://127.0.0.1:8000/?channel=demo'          # hls.js and dash.js side by side
open 'http://127.0.0.1:8000/native.html?channel=demo'   # Safari's built-in HLS engine
```

The page gives each player a rendition-switch button row and a live counter of `waiting`/`stalled`/
`error` events — the numbers the automated verification also uses to decide pass/fail.

This same setup is what `make player-check` and `make safari-check` drive against a channel you
started; they start none of it for you.

## 5. Configuring channels

Configuration is a **CUE** file (a typed, validated superset of JSON), applied transactionally:
an invalid document changes nothing. Every file in `examples/` is a working, commented document,
and the test suite loads all of them, so they cannot rot:

| Example | What it demonstrates |
|---|---|
| `minimal.cue` | the smallest valid document; every field shown is also a default |
| `single-track.cue` | one channel, one input, video+audio — the quickstart above |
| `abr-ladder.cue` | three inputs packaged into one ABR ladder |
| `srt-abr-ladder.cue` | the ABR ladder contributed over SRT |
| `contribution-doors.cue` | the three contribution doors side by side — SRT, Enhanced RTMP v2 and CMAF-Ingest |
| `redundant-inputs.cue` | hot/standby input redundancy: two inputs on one channel, with a commentary on every field (section 6.9) |
| `filler.cue` | the filler block in full, every field away from its default (section 6) |
| `cold-start.cue` | a channel that declares its format and goes on air on slate with no feed (section 6.5) |
| `cold-start-hevc.cue` | the same channel with `codec: "hevc"` on the video track (section 6.5) |
| `dvr-spill.cue` | a ten-minute DVR window with the disk spill tier |
| `multicast.cue` | the same channel contributed over UDP multicast |
| `three-channels.cue` | multiple supervised channels, config templates, per-channel reload |
| `capacity-limited.cue` | admission control refusing channels beyond declared capacity |
| `view-node.cue` | a node role that admits no channels (future multi-node topology) |
| `ha-profile.cue` | the HA profile: accepted, validated, and inert at this milestone |

The parts of a channel you will actually edit:

```cue
channels: demo: {
  inputs: main: {
    address: {transport: "udp", host: "127.0.0.1", port: 5000}   // or "rtp"; never sniffed
    tracks: [
      {name: "v720",   kind: "video", bandwidth: 4_000_000},
      {name: "a-main", kind: "audio", bandwidth: 128_000},
    ]
  }
  segmentDuration: "2s"      // the grid's step — a whole number of frames, and the IDR cadence must divide it, mid-run too
  chunkDuration:   "500ms"   // sub-segment chunks readable at the live edge
  window:          "60s"     // the depth the node keeps and DASH advertises; sizes the RAM ring
}
```

Five rules worth knowing before they surprise you:

- **`segmentDuration` has to be a whole number of frames**, which at the 1001-denominator rates is
  not the same as a whole number of seconds. At the grid's 240000 units a second a 30000/1001 frame
  is 8008 units and a two-second segment is 480000 — 59.94 frames, not 60 — so **29.97, 59.94,
  23.976 and 47.952 fps want `"2.002s"`**, or `"4.004s"`, or `"6.006s"`. The reverse trips too: at
  25 or 30 fps a `"2.002s"` grid is the one that does not fit, and 25 fps does not fit `"1.5s"` or
  `"2.5s"` either. If you declare `frameRate`, the loader refuses the document and names the
  duration to use. If you do not, the rate is locked from the stream and no grid is built at that
  `segmentDuration`, so the channel opens no Configuration and never goes on air. Its reason names
  `segmentDuration` and offers a duration whole in both frames and 48 kHz audio ticks, even on a
  channel with no audio: at 30000/1001 a `"2.1s"` grid is offered `"2.002s"`, not the 63-frame
  `"2.1021s"` an audio track would refuse (#971). So on a channel that stops without ever reaching
  LIVE, check `segmentDuration` against the stream's frame rate first. This matters most on Enhanced
  RTMP, where 29.97 fps is the common case. It also has to be at least `"1s"`, and the loader
  refuses less: a DASH `$Number$` is the grid position since 1970 and `@startNumber` is 32 bits,
  which at 1 s lasts until 2106 and below about 0.42 s has already run out. Write it exactly, too:
  50 frames at 24 fps is 2.0833… s, and a rounded `"2.083334s"` is refused the same way, at load
  with `frameRate` declared and when the rate locks without it, with an offer of `"2.125s"`
  (#1239). Every three of the grid's units are 12.5 µs, and a segment that does not
  start on one is read back as the one before it, which used to take the channel off air on two
  starts in three.
- **Changing `segmentDuration` on a live channel is a stream restart for an HLS client.** A new `d`
  is a new Configuration on a new grid, and an HLS segment's media sequence number is its grid
  position, whole `d`s since 1970, which is what keeps every variant on one number per instant
  (PKG-6). So at the handover `EXT-X-MEDIA-SEQUENCE` jumps by *t* (1/new `d` − 1/old `d`), with *t*
  the seconds since 1970: negative at an increase, positive at a decrease, while the playlist drops
  the old Configuration's segments whole. For 2 s ↔ 4 s that is arithmetic, about 447 million today
  and 7.9 million more each year, not a measurement. RFC 8216 §6.2.2 allows neither direction: the
  sequence may not decrease, and it grows by one for each segment removed. A change that moves
  `segmentDuration` rounded to the nearest second, in either direction, also changes
  `EXT-X-TARGETDURATION` at the handover, which §6.2.1 does not allow within a playlist either. And
  the playlist restarts at one segment: it stays below §6.2.2's three target durations for about two
  new segments (about 8 s at 2 s → 4 s, about 4 s at 4 s → 2 s), and its timeshift depth builds back
  up over one window. An HLS client may stall, refuse the playlist or skip until it reloads. The
  timings were measured live, once each way, and are in
  [`internal/dchange-hls-2026-10-05.md`](internal/dchange-hls-2026-10-05.md) (#720
  item 5, #717 item 4).
  DASH keeps the old Configuration as a Period of its own, in both `manifest.mpd` and
  `timeline.mpd`, for one window on its own `d` and inside the advertised `timeShiftBufferDepth`
  (#722), and every segment `timeline.mpd` lists in it is fetchable by `$Number$` and by `$Time$`
  (#564), on a node whose spill quota is below the window too (#723). The positions between the old
  Configuration's last segment and the handover are a gap, and the DASH documents say so their own
  way: `timeline.mpd` leaves them out of its S run, and `manifest.mpd`, which cannot state a hole,
  still implies them by `$Number$`. There they answer 404 and wedge dash.js (#788, #745), so give
  dash.js `timeline.mpd`. Make the change in a maintenance window (#538).
- **Track names are storage keys.** They appear in every segment URL. Two inputs may not declare the
  same track name — that would be two byte streams competing for one key, and the channel refuses it.
  For the same reason a name ending in `-iframe` is refused outright: that is how the node names the
  I-frame track it derives from each video rendition, below. A name ending in `-thumbs` is refused
  likewise, for the thumbnail track (ADR-0010).
- **Bandwidths are floors, not truth.** HLS requires the declared `BANDWIDTH` to be the real peak,
  so manifests state `max(what you declared, what the segments actually weighed)`.
- **`startPolicy: "strict"`** (the default): at startup, a declared track whose input never arrives
  fails the channel and names the track — the likely cause is a wrong port, and going on air with a
  silently thinner ladder would hide it. Once running, the rule flips: a rendition lost mid-stream
  degrades and the rest keep serving. `startPolicy: "degraded"` goes on air without the missing
  tracks instead, reporting `DEGRADED` from the first scrape. It covers a ladder that is *partly*
  there and nothing else: a channel on which **no** declared track arrived fails at the deadline
  under either policy. For an encoder that connects late, declare the channel's format (section
  6.5) so that it does not wait on the deadline at all.

**Live reload:** edit the file, then `kill -HUP <pid>`. The whole document is re-validated; a valid
edit to one channel reconciles only that channel, and an invalid edit changes nothing. Some fields
apply only on restart. A listener reads its settings when it binds, so a changed `listeners.*` field
— a door's `limits`, the SRT door's `passphraseRef` and `latency`, the CMAF-Ingest door's
credential, a listener's address, timeouts or `tls` — waits for the next start while the rest of the
edit applies. `drainTimeout` and `listeners.rtmp.streamKeyRef` are the two that apply on reload. The
logger and the spill tier are built once, at start, so `logging.handler`, `logging.utc`,
`node.segdir` and `node.segdirQuota` wait for a restart too. The node logs a WARN naming each such
field as "takes effect on restart", and a transaction's answer, the dry run's, `GET /api/config` and
the operator page's banner list them under `takes_effect_on_restart` until a restart, or a generation that sets them back (#775). Three things refuse the edit instead, so the node keeps what it runs.
The first is a secret reference the edit adds or changes that a start would refuse: an SRT
`passphraseRef`, the door's or an input's, that cannot be read or is outside 10 to 79 bytes; an
eRTMP stream key or a CMAF-Ingest `credentialRef` that cannot be read or is shorter than 10 bytes
(#774); the control `tokenRef` that cannot be read or is empty; or a static TLS pair whose `tls.cert` or `tls.keyRef` cannot be read or that does not match
(#608, #641). A reference the edit leaves as the running generation declares it does not refuse the
edit even when it has gone bad on disk since: the edit is applied, and the node logs a WARN and
answers with a warning that the next start will refuse it, keeping the SRT input or eRTMP key it
last read (#648). An SRT input key or an eRTMP stream key rotated behind an unchanged reference
applies on reload, and ends the session admitted with the old key: every encoder on a rotated input
reconnects once, with the new key, and the node names the input with the warning `key rotated,
session closed` (#781). A restart-only secret rotated behind an unchanged reference (the SRT door's
`passphraseRef`, the CMAF-Ingest `credentialRef`, the control `tokenRef`, a static TLS pair) keeps
the value it was bound with until a restart; the node names that reference under
`takes_effect_on_restart` and in the WARN line (#669). The second refusal is a udp or rtp input on
the port the running SRT door is still bound to after an edit moved `listeners.srt.port` (#615).
The third is an SRT listener-mode, eRTMP or CMAF-Ingest input behind a door the running node did
not bind: a door block the edit adds opens only on restart, so an input added behind it is refused
until the node restarts with the door declared (#776). Every document, at start and on reload,
must declare the door block such an input arrives through (`listeners.srt`, `listeners.rtmp` or
`listeners.cmafIngest`), or it does not load, so an edit that drops a door removes that door's
inputs in the same edit. `logging.level` applies on reload, and so do
`node.role`, `node.maxChannels` and `node.maxUnits`, against which every reload re-admits the
channels.
`preview.cadence`, `preview.deadline` and `preview.maxPixels` apply on reload too, from the next
`/preview.jpg` decode or thumbnail tile; one already running finishes under the bounds it started with.
`node.restart` reaches each channel a reload starts or restarts, and not one it leaves running
unchanged. You can also pre-flight a document without applying it. The dry run loads it the way a
`SIGHUP` would: the node's own chain, its other files and flag overrides included, with your document
in one file's place. That holds on a node that may write nothing, such as a Kubernetes ConfigMap
mount, so a config repository can gate its CI on it (#778). The answer's `replaced` names the file
your document stood in for:

```sh
curl -X POST --data-binary @mychannels.cue localhost:8080/api/config/validate
```

**Editing without touching the file** is the third move, and it is the one the operator page uses.
Five `/api/config` routes replace the document, or one channel, or one template — each a transaction
pinned with `If-Match`, each validating the whole resulting document before anything is written,
each answering with the per-channel plan. Section 7 has the routes, the `ETag` handshake and the
rule about which file a transaction writes.

### Fields the examples leave at their defaults

Everything below has a default, so a document that never names it still runs. The per-channel
fields go on a channel or a template; the rest are node-level. `internal/config/schema/` has the
argument for each default.

| Field | Default | What it decides |
|---|---|---|
| `chunkDuration` | `"500ms"` | the CMAF chunk target; each chunk is readable at the live edge as soon as it is appended. It may not exceed `segmentDuration` |
| `window` | `"60s"` | the depth the node keeps (the RAM ring alone, or the segdir with a hot tail), and the most any manifest may advertise: how far back a DASH player can seek, as `timeShiftBufferDepth`. The HLS media playlists list `hlsWindow` of it (next row). It must be at least three target durations plus two segments: RFC 8216 §6.2.2 forbids a live playlist shorter than three target durations, and the loader refuses a shorter window. The target duration is `EXT-X-TARGETDURATION`, `segmentDuration` rounded to the nearest second. The playlist lists whole segments, and its newest is the last one packaged, which trails the clock by up to two segments while the packager waits for it, so the window must hold ⌈3 × target ÷ `segmentDuration`⌉ + 2 whole segments: `"2s"` needs `"10s"`, `"1.6s"` needs `"9.6s"`, `"2.002s"` needs `"10.01s"` and `"6.006s"` needs `"30.03s"`. **A window below that loaded before #662 and is refused now**, `"6s"` at `"2s"` for one; the refusal names the figure. **With `thumbnails: true` the floor is higher and so is the default** (#1162): the image playlist lists whole sheets of the whole `window`, and its target duration is a sheet's span (3k × `segmentDuration`) rounded to the second, so the window must hold ⌈3 × target ÷ span⌉ whole sheets plus two segments: `"94s"` at `"2s"` (three 30 s sheets) and `"121.6s"` at `"3.2s"` (four 28.8 s sheets against 3 × 29 s). Unset on such a channel, `window` is that minimum and `/api/config` shows it; a written smaller one is refused, naming the figure |
| `hlsWindow` | 15 × `segmentDuration`, at most `window` | how much of `window` the HLS media and I-frame playlists list, and so how far back an HLS player can seek: `"30s"` at `"2s"`, `"48s"` at `"3.2s"`, `"20s"` under a 20 s window. It is the segments in the playlist where `window` is the segments kept, so a segment older than it but inside `window` still serves by its URL. A thumbnail track's image playlist is not capped and lists the whole `window`, since one sheet spans about 30 s. Unset, it is absent from `/api/config`, which shows only what was written. A written value is refused below `window`'s own floor, ⌈3 × target ÷ `segmentDuration`⌉ + 2 segments, and above `window`. It takes effect on reload with no restart, as `window` does. **Raise it in a maintenance window** (#1161): the playlist then lists up to (new − old) ÷ `segmentDuration` older segments at once, those still in the store (the new value counts as at most `window`), and `EXT-X-MEDIA-SEQUENCE` moves back by as many, which RFC 8216 §6.2.2 does not allow, so a player may stall or reload. Lowering it is safe: the sequence only advances. With `hlsWindow` unset the listed span is the smaller of 15 × `segmentDuration` and `window`, so raising `window` while it is below that has the same effect. A Configuration that hands over to another of the same `d` keeps the sequence continuous and stays in the HLS playlist for one `hlsWindow`, where DASH keeps it as a Period for one `window`; a different `d` drops it at the handover (the `segmentDuration` bullet above) |
| `heartbeatInterval` | `"5s"` | how often each input reports it is alive, which is the cadence of `heartbeat_age_ms` in `/api/streams` and of `fluxpackr_channel_heartbeat_age_seconds` |
| `anchorSource` | `"arrival-time"` | how the grid is anchored. `"cmaf-ingest-tfdt"` is the other value this build implements, and its encoder must deliver each fragment within 2·`d` of the end of the position it starts in (the CMAF-Ingest door, below); `"hls-program-date-time"` is the third, for a channel whose inputs are all `hls-pull` (HLS pull, below); `"temi"`, `"smpte-timecode"` and `"coordinated-external"` pass the schema and are refused at load as not implemented |
| `carriage` | see `internal/config/schema/` | what the init *says* about the parameter sets. `"out-of-band"` writes `avc1` and keeps the records in the sample entry's `avcC`; `"inband"` writes `avc3` with the sets riding in every sync sample instead, so a decoder is never handed a stale pair. `inband` is the resilient-contribution path; `out-of-band` is the encrypted/FairPlay/Safari one |
| `thumbnails` | `false` | whether the channel publishes scrub-bar thumbnails: an image track of 3×1 JPEG sheets beside its renditions, in both DASH documents and the HLS ladder ("Scrub-bar thumbnails", below). `true` adds one unit to the channel's weight at admission (section 7), measured by #485 and priced like an input term, which under-prices its memory (`docs/runbook.md` section 9). It also raises the channel's least and default `window` (row above), and with it the RAM ring, which holds declared bandwidth × `window`: for one 3 Mbit/s video and one 128 kbit/s audio track (391 kB/s), 36.8 MB at 94 s rather than 23.5 MB at 60 s on a 2 s grid, and 47.3 MB at 121.6 s on a 3.2 s grid. Editing it restarts the channel |
| `periodPolicy` | `"configuration"` | where a DASH MPD starts a Period. `"configuration"` gives one Period per Configuration, so a re-anchor stays inside it. `"interval"` also starts a Period at each later Interval that moved the timing map: every re-anchor (an encoder restart, a source returning on a new session, a channel restart whose feed came back off the map it left), and an at-rest key rotation, which begins an Interval too (this build has no at-rest encryption yet). Such a Period is `cfg-<C>-i<I>`, after the Configuration's own `cfg-<C>`. Its `Period@start`, `@startNumber` and `@presentationTimeOffset` all name its first segment. HLS is the same under both values: a re-anchor is one `EXT-X-DISCONTINUITY`. Any other value is refused at load. The node records the policy on each Interval as it opens, so an edit takes effect on reload with no restart, from the next Interval, and a Period already published is never split or merged. A restarted node starts with an empty timeline, so no earlier Period survives a restart under either value (the existing limit, the same one that drops earlier Configurations' Periods) |
| `inputs.<name>.tracks[].language` | none | the track's language, an RFC 5646 tag such as `"sv"` or `"en-US"`; a value that is provably not a tag is refused, and one the build cannot check against the registry (`"zz"`) is passed on. Left out, the audio `EXT-X-MEDIA` is written without `LANGUAGE` rather than with `und`, and `hlsreport` grades that missing attribute Must Fix: declare it on every audio track of a ladder you send to Apple's tools |
| `inputs.<name>.tracks[].pid` | none | which of two streams of one kind on a transport-stream input a track is. Without it, such an input is reported as a mismatch rather than guessed at. A `cmaf-ingest` or `hls-pull` input binds its tracks by name and needs none |
| `node.role` | `"all-in-one"` | `"all-in-one"` and `"packager"` run channels and behave the same in this build. `"view"` and `"worker"` run none — every channel is refused `role_does_not_run_channels` — and `"worker"` behaves exactly as `"view"` does, because no off-real-time job exists yet |
| `node.restart` | `base: "1s"`, `factor: 2`, `cap: "60s"`, `stableFor: "5m"`, `maxIn: 5`, `window: "10m"` | how a failed channel comes back: after `base`, multiplied by `factor` per attempt up to `cap`, with the count reset once it has run for `stableFor`. More than `maxIn` restarts inside `window` and it stops retrying and reports `failed` until a SIGHUP re-admits it (runbook A13, A14) |
| `readiness.policy` | `"node"` | what `/readyz` answers. `"node"`: some channel is `LIVE` and fresh. `"strict"`: every admitted channel is. `"freshness"`: every admitted channel is publishing segments, slate included |
| `readiness.freshnessBound` | `"10s"` | how long a track may go without completing a segment before readiness stops counting its channel. It must be longer than every channel's `segmentDuration` |
| `preview.cadence` | `"10s"` | at most one `/preview.jpg` decode per channel in this long; a request inside it gets the cached picture. A reload applies it |
| `preview.deadline` | `"2s"` | the bound on one preview decode, end to end, the wait for the node's one decode permit included; it bounds each thumbnail tile's decode the same way (`thumbnails`, below). An overrun is counted under `reason="budget"`. A reload applies it |
| `preview.maxPixels` | `8912896` (4096×2176) | the largest coded picture a preview decodes, in luma samples, from 64² to 16384². It also bounds every thumbnail tile: a tile track above it gets no image track. A reload applies it |
| `logging.handler` | `"text"` | `"json"` is for a log shipper. Takes effect on restart |
| `logging.level` | `"info"` | `"debug"`, `"info"`, `"warn"` or `"error"`. `-log-level` on `fluxpackr serve` overrides it. A reload applies it |
| `logging.utc` | `true` | `false` puts timestamps in local time, which is for a local run: two nodes' logs can no longer be lined up. Takes effect on restart |

### Inputs and doors

A UDP or RTP input owns its port: the channel's `address` names the transport, host and port, and
nothing is sniffed. The three contribution transports are **doors** the node owns —
`listeners.srt`, `listeners.rtmp` and `listeners.cmafIngest` — and the channel is chosen by what
the connection presents. `examples/contribution-doors.cue` is the three of them side by side.

**SRT.** Runs in either direction. A disconnect is a *fact* here rather than an inference, so an
outage opens filler in tens of milliseconds instead of a full `lossTimeout` (section 6.1). A caller
whose peer rejects it logs the reason by name and counts it; the runbook's § 7 says how to read it.
A refused `streamid` is logged by its declared parts only, because an encoder can carry a credential
in it: the route when your document declares it, `<channel>/(not a declared input)` under a declared
channel, and `(not a declared route)` otherwise. The refusal's reason says which rule it broke.

| Field | Default | What it decides |
|---|---|---|
| `mode` on the input | — | `"listener"` binds `listeners.srt` and routes by `streamid`, matched exactly; `"caller"` dials a peer from this node |
| `streamid` | — | on a listener input, the input's own `<channel>/<input>` (or the same route as the access-control resource, `#!::r=<channel>/<input>`), because that is what the door routes by: the loader refuses any other value and names the one expected. The door splits the route at its one `/`, so a listener input whose name, or whose channel's, contains a `/` is refused for its name. On a caller it is whatever the peer it dials expects, free text |
| `passphraseRef` | none | the admission rule the protocol actually has — refusing a connection and encrypting it are the same act — so a door with none admits unencrypted connections. The loader accepts a door with none only where its `host` is a loopback address or `localhost`, or where every listener-mode input declares a `passphraseRef` of its own; any other door without one is refused at load, naming `listeners.srt.passphraseRef` — the CMAF-Ingest door's rule for `"none"`, on the same loopback test. A declared one must resolve to 10 to 79 bytes, the SRT spec's range: an empty or out-of-range value fails the start, and refuses a reload or transaction that adds or changes it; one an edit leaves as it was is a warning (#648) |
| `listeners.srt.latency`, `address.latency` | `120ms` | the TSBPD delay, the one number an SRT deployment is actually tuned by: `listeners.srt.latency` for everything arriving at the door, the input's own `address.latency` for a caller dialling out. A listener-mode input has no latency of its own, so the loader refuses one written there. The default is about four times a typical contribution RTT; raise it for a long or lossy path and pay that much more latency to air. The handshake uses the larger of the two ends' values, so check the value it agreed on: it is logged once per connection, shown as `srt_latency_ms` on the input in `/api/streams`, and exported as `fluxpackr_ingest_srt_latency_seconds` |
| `allowSources` on a listener input | none | exact addresses; no prefixes. Each entry is an IP address, with or without a port (IPv6 bracketed or not), and a CIDR prefix or a host name is refused at load, naming the entry. Compared as a parsed address against the peer's before the connection is admitted, so `2001:DB8::1` matches a peer at `[2001:db8::1]:5000` and `::ffff:10.0.0.1` one at `10.0.0.1`. A caller accepts nothing, so the loader refuses `allowSources` on one. On a multicast UDP or RTP group the same field is a source-specific join, and each entry there is an address with no port |
| a second caller on a `streamid` | — | refused and counted under `reason="republish"`: SRT has no `republish` choice, so the incumbent keeps the input until its connection ends, and an encoder restarted without closing its old connection is refused until `idleTimeout` ends that one |
| `listeners.srt.idleTimeout` | `5s` (must be positive) | the protocol's peer-idle timeout, reset by *any* packet, keepalives included, so it ends a peer that froze or whose path went |
| `listeners.srt.readHeaderTimeout` | `10s` | bounds the wait for an admitted connection's first payload |
| `listeners.srt.readTimeout` | `30s` (`"0s"` switches it off) | the gap between payloads after that — what ends an encoder whose capture has stalled while its SRT stack keeps sending control packets, on which peer-idle never fires |
| `listeners.srt.writeTimeout` | `"0s"` | must stay `"0s"`, because the door writes nothing to a peer, and any other value is refused |

**Enhanced RTMP v2.** Routes by (`app`, stream key) and counts in **milliseconds**, which is the
one thing to know before pointing a 29.97 fps encoder at it: a 30000/1001 source steps 33 and 34
ms alternately, so the grid rate is fitted over a window rather than read off two steps. Nothing
rewrites those steps: the door keeps the publisher's milliseconds, so the same publish reaches the
`trun` as sample durations of 7920 and 8160 ticks at 240000, not an even 8008.

**One routing pair reaches one input.** The door sends a publish to the first input that holds its
(`app`, stream key), so two inputs that share an app and a key value cannot both be fed. Such a
document is refused: two inputs on the door-wide `listeners.rtmp.streamKeyRef`, a channel's active
and standby inputs among them, or one `#SecretRef` written twice, at load; two references that hold
one value, at start, and by a reload, a transaction or a dry run whose edit makes the pair. When the
pair comes from a key rotated behind unchanged references, the generation is applied with a warning
that the next start will refuse it (#733). Give each input its own app or its own `streamKeyRef`.

| Field | Default | What it decides |
|---|---|---|
| `streamKeyRef` | — | an input may leave out its own when `listeners.rtmp.streamKeyRef` sets one key for the whole door; an input with neither is refused at load. A key, the input's or the door's, must be at least 10 bytes, because the door answers a wrong guess as fast as one is sent: make each with `openssl rand -hex 16`, which is safe in a URL where base64's `+` and `/` may need percent-encoding, never a channel name or a word, since length is not randomness (runbook § 10). A key that resolves empty or shorter than 10 bytes is reported as an unreadable one is: it fails the start, and a reload, a transaction or a dry run that adds or changes it is refused with the field and the reference named (#608); one the edit leaves as it was is a warning, and the node keeps the key it last read (#648) |
| `republish` on the input | `"refuse"` | a second publisher with the same key is refused, so a stolen key cannot take a live channel off air; `"replace"` hands the channel to the newcomer, for switching encoders by hand |
| `listeners.rtmp.idleTimeout` | `5s` | a publisher that stops sending without disconnecting — an encoder wedged on a full disk, a stalled capture card — is let go after this, re-armed on every message the node reads; that is what turns a frozen encoder into a reported loss and gives the connection slot back. Set it to `0s` to switch the clock off, and raise it on an uplink that stalls for seconds at a time. It is this door's read deadline, so `readTimeout` must stay `"0s"` and any other value is refused |
| `listeners.rtmp.readHeaderTimeout` | `10s` | bounds connect, publish and the routing decision together |
| `listeners.rtmp.writeTimeout` | `"0s"` (off) | bounds each write once the publish is on air — the door's acknowledgements, which a publisher that has stopped reading never takes |
| codecs | — | AV1 and VP9 are refused by name as `unsupported-codec`: at connect when the publisher lists its codecs in `fourCcList`, and otherwise on air once its sequence headers arrive — ffmpeg publishing over flv declares none, so its publish is refused on air. **E-AC-3 cannot arrive here at all**: the RTMP library this build uses carries AC-3 and no E-AC-3, so contribute E-AC-3 over SRT, UDP, RTP or CMAF-Ingest |
| streams per publish | — | **one video and one audio**: Enhanced RTMP multitrack is not built, and a publish offering a second stream of either kind is dropped and counted under `reason="tracks"` |

**DASH-IF CMAF-Ingest** Interface 1 receives CMAF fragments as chunked POSTs on a URL path, matched
as a prefix. It is the one transport that carries its own timeline. **The door is single-tenant**:
it has one credential, and no input declares its own, so any encoder holding it may POST to every
channel's publishing point on the door. A node has one such door, so a deployment that must keep
one customer's encoder out of another's channel runs one node per tenant (runbook § 10). A refused
request's path is logged by its declared parts only, for every reason: the publishing point, with
the track when it is a declared one, `<prefix>/(not a declared track)` under a declared publishing
point, and `(not a declared path)` otherwise. The query and the object name are never logged.

| Field or rule | Default | What it decides |
|---|---|---|
| `anchorSource: "cmaf-ingest-tfdt"` on the channel | `"arrival-time"` | builds the grid from the fragments' `tfdt`, which is what lets two nodes fed the same bytes produce the same segment boundaries. It costs a declaration — the whole media format, or the loader refuses the channel — and **`segmentDuration` has to be a whole multiple of the encoder's fragment duration**: a fragment's position *is* its `tfdt` over `d`, so a boundary that is not a multiple of `d` is not on the grid, and the door refuses it `off-grid` with a 400 and the arithmetic in the log line. Two-second fragments into a four-second grid means every second fragment refused |
| the encoder's keyframe interval on `anchorSource: "arrival-time"`, on any door | — | `off-grid`'s counterpart for a feed the node anchors itself: it measures the encoder's IDR cadence, which is known once two consecutive keyframe intervals agree (on the third keyframe of an unbroken feed; a transport break restarts the count), and a cadence that does not divide `segmentDuration` fails the channel at once with both numbers in its reason ("GOP 3s does not divide segmentDuration 2s"), no restart, and runbook A14 pages. A scene-cut keyframe at an irregular place changes nothing, but any two consecutive keyframe intervals of equal length are a cadence: scene cuts that make two such intervals shorter than the GOP are judged like a `-g`, and refused if that interval does not divide `segmentDuration`. Fix the encoder's `-g`, or `segmentDuration`, and restart the channel (section 1) |
| how late the encoder may deliver on that anchor | 2·`d` after the position's end | the packager gives a position up 2·`d` after it ends, and completes it on the sample whose `trun` duration reaches the next position, so a fragment that carries a whole segment has 2·`d` after its own end (#1266). This anchor cannot absorb a delivery delay because the position *is* the `tfdt`. An encoder whose fragments arrive later than that loses every audio position for as long as it runs — each closed short at the deadline, its real frames then refused (runbook A7) — and every video position gets a `missing` row. The door logs one warning per input naming the lag and the bound in milliseconds; the fix is on the encoder: its clock or its latency |
| B-frames on that anchor | — | each video segment's first picture is presented at its grid start, so an encoder that gives its IDR a positive composition offset without an edit list has its video shown that much earlier against its audio. The door logs one warning naming the offset in milliseconds; turn on the encoder's edit list (`elst`) to keep its A/V sync |
| ffmpeg's dash muxer on that anchor | — | stock ffmpeg's dash muxer always writes `tfdt` from 0, so it cannot feed `anchorSource: "cmaf-ingest-tfdt"` without a re-timer in front of it that puts its timeline on the wall clock: its first fragment is refused under `reason="tfdt-not-wallclock"` (#795) |
| an encoder's track timescale | the encoder's | ffmpeg's dash muxer ignores `-video_track_timescale` given on its own; pass it as `-format_options video_track_timescale=N` (#795) |
| a 44.1 kHz AAC track | — | has no slate: the generated silence is 48 kHz AAC (section 6.2), so a loss on a 44.1 kHz track gets no filler. Have the encoder send 48 kHz (#795) |
| a track label (`labl`) | — | read and logged, never applied. The track's `name` in your document is in every segment URL and store key, so a label off the wire cannot rename it, and no manifest carries the label either |
| NAL unit lengths | 4 bytes | video samples must carry 4-byte NAL unit lengths (`lengthSizeMinusOne` 3 in the `avcC` or `hvcC`), which is what ffmpeg, GPAC and cmafposter write. A CMAF header declaring 1 or 2 bytes — conformant to ISO/IEC 14496-15, but not packageable here — is refused with a 415 under `reason="init-unpackageable"`, and the log line names the box and the size |
| `listeners.cmafIngest.auth.mode` | `"none"` | the door's admission rule. `"bearer"` compares each request's `Authorization: Bearer` token, and `"basic"` its `user:password`, with the value `credentialRef` points at — `{env: "VARIABLE"}` or `{file: "/path/to/secret"}`, read once when the door binds; a request without the credential is answered 401 and counted under `reason="unauthorized"`. The credential, in `"basic"` mode the whole `user:password`, must be at least 10 bytes, or the start fails and an edit that adds or changes it is refused (#774); make it with `openssl rand -hex 16` (runbook § 10). The credential is door-wide: it admits a publisher to every channel's publishing point on this door, whatever path the request names. `"none"` admits every request, so the loader accepts it only on a door whose `host` is a loopback address or `localhost`; an empty host binds every interface and any other name is not resolved, so a door on either with `"none"` is refused at load, naming `listeners.cmafIngest.auth.mode` |
| fragment size | 16 MiB, no field | the bound is per CMAF fragment (a `moof` and its `mdat`), not per request. A fragment over it is refused with a 400 under `reason="fragment-too-large"`, the log line names the budget, and the rest of that request is not read. A request has no size bound of its own, whatever its `Content-Length` says: a POST carrying a whole segment as several chunks is taken as long as each chunk is inside 16 MiB. A segment sent as **one** fragment reaches the bound at about 67 Mbps on a 2 s grid, 33 Mbps on 4 s and 22 Mbps on 6 s; above that, have the encoder send CMAF chunks. The budget is a fixed 16 MiB, whatever bandwidth the document declares. ffmpeg's dash muxer sends one fragment per segment unless it is given `-streaming 1`, which makes it send chunks. **One refused fragment ends an ffmpeg sender**, which exits about 3 s later, so a channel not yet live fails to start, and one on air goes to slate until the encoder is restarted (#829) |
| `listeners.cmafIngest.sourceIdleTimeout` | `8s` | how long a track of a bound input may deliver nothing, on an open POST or between two of them, before the door counts it idle. The door reports the input gone when every track is idle; one idle track under a live one fills alone after the channel's `lossTimeout` (section 6.1) |

**HLS pull.** `transport: "hls-pull"` is the one input the node pulls: it reads an origin's HLS
master playlist and fetches the CMAF segments behind it (ADR-0015). A channel with such an input
waits in `/api/streams` as `rejected` with the reason `awaiting_first_read` until the node's first
read of the origin: that read selects the declared tracks `maxBandwidth` and the `AUDIO` groups take
(a declared track it leaves out is not built), and, on `hls-program-date-time` with no
`segmentDuration` written, takes the source's. The node then applies the read to the configuration
it is running, held in memory (the file is not read again, so an edit you have not applied does not
land with it), and starts the channel. It keeps that read for every later reload. An edit of the
channel's `window`, `anchorSource` or `segmentDuration`, or of its `hls-pull` inputs, reads the
origin again and stops the channel until that read is applied. Each media playlist is joined at
its newest listed segment; a segment the origin does not serve is retried every half target
duration until its position's deadline and then costs only its position, counted on
`fluxpackr_pull_fetch_failures_total` (`docs/runbook.md`, "Reading an hls-pull input's refusals
and failed requests"). What the loader checks:

| Field or rule | Default | What it decides |
|---|---|---|
| `url` | — | the master playlist, an absolute `http` or `https` URL; anything else is refused, and so is one carrying a user or password, since the URL is part of the config hash and may be logged |
| `maxBandwidth` | no cap | a video rendition whose `BANDWIDTH` is over it, in b/s, is not pulled. Positive |
| `allowHosts` | none | the hosts besides the master's own that a playlist may send a request to, each a bare host name matched on the master's scheme at any port. An IPv6 literal is written in brackets, `"[::1]"`, and matched against the URL's host without them. An entry with a scheme, a port, a path or a wildcard is refused, and so is an unbracketed IPv6 literal such as `"::1"` |
| `tracks[].rendition` | — | required on every track of an `hls-pull` input, and refused on any other: the substring of the rendition URI the track binds to. One that matches no rendition, or two, is refused at the first playlist read |
| `anchorSource: "hls-program-date-time"` | `"arrival-time"` | places each segment by its `tfdt` shifted by the playlist's `EXT-X-PROGRAM-DATE-TIME`, so two nodes pulling one playlist agree. Every input of the channel must be `hls-pull`, and the whole media format declared, as on `"cmaf-ingest-tfdt"`. An `hls-pull` input is refused under `"cmaf-ingest-tfdt"` and admitted under `"arrival-time"` |
| a second `hls-pull` input | — | refused at load: a channel takes at most one `hls-pull` input, so a pulled origin has no pulled standby (ING-13 failover across two pulled origins is out of scope, ADR-0015) |
| `segmentDuration` on that anchor | the source's | the source sets the segment length, so unset it is read from the playlist at the first read and written into the configuration before the config hash is taken; until then the checks that read it wait for it. A value you write must divide the source's, and is checked at load like any other |

**The shared limiter.** All three doors are behind one limiter — connections per door, connection
attempts per source per minute (`attemptsPerMinute`), bytes per second per source — every bound
off until you set it and every refusal counted. **A door counts every attempt, your own encoder's
included, and refuses a source that reconnects too often**: the handshake is what
`attemptsPerMinute` protects and a friendly one costs this node exactly what a hostile one does, so
an encoder flapping its connection is refused like anything else — the intended outcome, not a
defect. Size the bound above what your own encoders do when they are having a bad day; a source
that is being refused stays refused until its oldest admitted attempt is a minute old. On
CMAF-Ingest an attempt is a source *turning up* and not each request it then makes, because that
door takes one request per track and, on the normative shape, one per fragment; the exemption
needs the same peer address **and** the same publishing point **and** an accepted credential, so a
second client behind the same NAT gets nothing from it, and tracks whose *first* requests arrive
together are each charged — so `attemptsPerMinute` is at least 2 on that door, and the loader
refuses 1 (the default, 0, is unbounded). With no bound one address may try stream keys,
passphrases or credentials as fast as the door answers, so a door bound off loopback with
`attemptsPerMinute` at 0 is a startup warning naming `listeners.<door>.limits.attemptsPerMinute`
(#774); the examples set 60.
`bytesPerSecond` is a source's average: on SRT and eRTMP a source is its connection,
and on CMAF-Ingest it is the same peer address, publishing point and accepted credential as the
exemption above, so its requests, every track's together, share one budget. On CMAF-Ingest a
source may deliver as much at once as the rate earns in the longest `segmentDuration` any channel
declares, and never less than one second's worth, so an encoder that POSTs a whole segment at line
rate is not refused by the limiter (nor by the fragment size above while each of its fragments is
inside 16 MiB); the node sizes that from the document and re-sizes it on every reload, and
there is no field for it. The streaming doors, SRT and eRTMP, allow one second's worth at once.
**Size `bytesPerSecond` per door, as a multiple k of the encoder's peak rate, not its nominal
one.** A source over its bucket is cut, not slowed: the door closes its connection, and on
CMAF-Ingest refuses its request with a 429. A TCP door, eRTMP or CMAF-Ingest, receives a network
pause's backlog at once when the path clears, so the bound has to hold the pause as well as the
stream. On eRTMP k ≥ 1 + the longest pause to ride out, in seconds; on CMAF-Ingest k ≥ the pause ÷
`segmentDuration`; on SRT about 1.1 is enough, because SRT drops what is older than its latency and
never bursts (#731 item 2). **A cut encoder usually exits rather than reconnecting**, as ffmpeg
and GStreamer did when measured, so an undersized bound costs the encoder, not a moment: the
channel goes to slate and stays there until the encoder is restarted (`docs/runbook.md`, "Reading
a door's refusal reasons"). (#794)
**An SRT input in
`mode: "caller"` is outside the limiter**: the node dials that connection rather than admitting it
at the door. **A UDP or RTP input has no door, so it has no
limiter either**. `allowSources` is a filter the node applies to every datagram, on a unicast `host`
and on a multicast group alike: one from an address the list does not name is dropped and counted
on `fluxpackr_dropped_units_total` at the `ts-ingest` edge, under `track=""`, before the demuxer or the arrival
meter sees it. On a multicast group the list is also the source-specific join, so the kernel filters
the group's senders; the read's filter still matters there, because the group's port is bound on
every interface and a unicast datagram sent to the host on that port arrives past the join. Entries
are exact IPv4 addresses, since the input's socket is IPv4: on a unicast `host` with or without a
port the comparison ignores, on a group with none. An IPv6 address, a CIDR prefix or a host name is
refused at load. Without the list, anyone
who can reach a unicast port feeds the channel: a second sender puts it on slate, or puts its own
picture on it, and an interleaved one can leave it down (#737). The demuxer keeps the program it follows while that program's PMT keeps arriving, and follows another program once the followed PMT has been silent for 1 s. Beneath that, a track is not moved off an elementary PID that delivered within the last 1 s (#846), whatever PMT PID announces the move, so two senders on the same PMT PID with different elementary PIDs are held apart too. A PMT announcing other streams is weighed even when its version matches the one in force, so an encoder restarted onto new PIDs is followed. The cost is that an encoder announcing new PIDs while still sending the old ones is followed only once the old ones go quiet. Because the tracks follow media arrivals, how slowly either sender repeats its PSI does not matter to the picture. A sender whose PSI repeats slower than every 1 s (TR 101 290 asks 0.5 s) can still move the program the demuxer follows to the other sender. When the two announce different program numbers, the input's `service` block in `/api/streams` can then name the other sender's service while the picture is still the first sender's.
The node warns, once per such input
at startup and again on each reload, when the port is off loopback and no `allowSources` names its
senders. The filter stops a mistaken or scanning sender, not a spoofing one: a
datagram's source address is whatever its sender wrote, so a sender who knows the encoder's address
passes. Nor does it stop a flood: the node filters a datagram only after the kernel has queued it
in the input's one receive buffer, so a sender that floods the port can fill that buffer and starve
the encoder's datagrams. Only the flood's datagrams are dropped and counted on `ts-ingest`; the
encoder's lost ones are dropped by the kernel, uncounted. Protect the port with the network's ACL as
well. `interface` is the join's other argument,
and the loader refuses it on a unicast `host`.

**An RTP sender's RTCP goes to the input's port + 1**, every 5 s or so (RFC 3550 §11), unless the
sender multiplexes it onto the media port. The node ignores RTCP on an RTP input, whichever port
it arrives on: it is not counted, logged or metered. So leave port + 1 free of other inputs. An
RTP input there ignores the reports too, but a plain-UDP input there counts each one as a stray
datagram on `ingest-demux` ("not a whole number of transport packets: 28 bytes"), on a channel
whose own encoder is healthy.

### Input requirements

What your encoder's timestamps must do for the channel to lose nothing, and what each departure
costs. No standard gives the two numbers that matter most (H.222.0's Annex D leaves a decoder's
jitter budget out of scope, and RFC 8216 asks renditions for matching timestamps with no
tolerance), so the node states its own. Decision numbers are epic #1254's.

- **Jitter: half a frame.** Keyframe jitter up to half a frame of the channel's frame rate is
  absorbed, less the jitter a previous jump was anchored on; anything beyond it is a step
  (decision 12 in decision 18's words; "step" is decision 19's word). Inside that: an offset
  under half a frame that persists past the frames judged is a jump, and opens an Interval on its
  own keyframe (decisions 11 and 13). The frames judged are 1, so such a keyframe is held one frame while the frame after it
  decides. That number is a field of the channel's classification policy, not a setting you write
  (decisions 13 and 25).
- **Renditions: per anchor source.** On `arrival-time`, the reference video sets the map and every
  other video rendition must keep its keyframes inside the band against it: no more than half a frame
  early, and less than one of that rendition's own frames late (#1262). On `cmaf-ingest-tfdt` and
  `hls-program-date-time` the encoders' own timestamps place each segment, so renditions agree as
  closely as their encoders' clocks do: within twice the NTP error between two encoders, and
  frame-exact only from one encoder (decision 4).
- **Video and audio: one timestamp alignment.** A step moves the video's and the audio's timestamps
  together, as one encoder's would: a channel's inputs share a clock, GOP and timestamp alignment
  (ADR-0012's amendment of 2026-10-04). Audio stepped apart from its video is outside the contract,
  and its lip sync is not held to the bound below.

The **reference video** is the channel's first declared video track, its inputs taken in name order
(decision 31). It alone moves the channel's map, on every node and across restarts (ADR-0012's note of
2026-10-28). At start the node waits for its keyframe for one `segmentDuration` or 256 held units,
whichever ends first (about 2.6 s at 25 fps for two renditions and AAC), and otherwise anchors on
the first keyframe it holds (#1390). The packager starts each position's picture at d·N by moving
the position's presentation, so a keyframe placed off its boundary moves the video against the audio
by up to half a frame, inside the lip-sync bound of max(20 ms, half a frame) (decision 28, ADR-0012's
note of 2026-10-26).

On `arrival-time` (MPEG-TS over UDP, RTP or SRT; Enhanced RTMP):

| Clause | Value | Source | Enforcement |
|---|---|---|---|
| Jitter | half a frame, as above | decisions 10, 12, 18 | a keyframe within it opens its boundary's position. No decode time or frame duration is rewritten; the position's presentation moves by the keyframe's offset (above). A jump opens an Interval: one `EXT-X-DISCONTINUITY`, and a Period under `periodPolicy: "interval"` |
| Millisecond stamps | up to 1 ms per stamp | FLV v10.1 stamps in whole milliseconds | inside the jitter clause at every broadcast rate (the runbook's [Reading the input's shape](runbook.md#reading-the-inputs-shape)) |
| Drift of the encoder's clock against NTP | ±30 ppm | H.222.0 §2.4.2.2 | none: nothing is corrected for it (ADR-0008's 2026-10-12 addendum). `fluxpackr_ingest_clock_skew_seconds` reports it and runbook [A16](runbook.md#a16-ingest-clock-skew) tickets at 5 s. A fast clock skips about 30 s of programme every 30 s of lead (#1045, accepted); a slow one loses positions' tails past the packager's 2·d grace, 11–22 h in at 50 ppm (runbook A16) |
| A steady timestamp rate off the declared one | accepted, at one Interval per keyframe | decisions 22, 27, 35; REQUIREMENTS.md's TIME-5 note | the channel stays on air (#1392). Each keyframe sits a little further from its slot than the last, a persisting offset, so each is a jump |
| Step | a frame more than half a frame off the lattice, early or late | decisions 19, 20 | on the reference video, its keyframe opens a new Interval; on another rendition, the alignment row. An early step past half a frame and under a frame costs at most one position; a step of a frame or more can cost up to two segments of video (ADR-0008's input-contract addendum) |
| Legal gap | any length, while the frame after it sits on the lattice | decision 19 (H.222.0 §2.7.4's PTS at least every 0.7 s is not required) | a gap, never a re-anchor. A gap long enough to be an outage is section 6's |
| Keyframe interval | must divide `segmentDuration` | decision 2; TIME-9 | refused on the third keyframe of an unbroken feed: the channel fails and runbook A14 pages (the keyframe row in the CMAF-Ingest table above). A scene cut at an irregular place changes nothing |
| Alignment between renditions | the band: no more than half a frame early, less than one of the rendition's own frames late; on a millisecond clock, the frame as the clock stamps it (33 ms at 29.97 fps) | #1262 (the user's decisions of 2026-10-28); the early edge is decision 28's; the millisecond reading is the user's of 2026-10-29 (#1476) | a rendition placed inside the band that stays outside it for one segment is refused until a keyframe opens its position again: one WARN out and one INFO back, its units on runbook [A26](runbook.md#a26-media-this-node-could-not-anchor), the channel `DEGRADED`, filler for its positions, no hysteresis. A rendition whose keyframes miss the grid from its first segment stops the channel (PKG-6) |
| Epoch alignment | none asked of the encoder: the node maps the reference video's keyframe arrival, on its NTP clock, onto the grid | TIME-8 | NTP settles the position the anchoring keyframe opens; where each frame sits in it is the encoder's timestamps (runbook A16, "NTP gives the position, not the frame") |

On `cmaf-ingest-tfdt` (CMAF-Ingest) and `hls-program-date-time` (HLS pull):

| Clause | Value | Source | Enforcement |
|---|---|---|---|
| Jitter, steps, legal gaps | the encoder's timestamps are the positions | decision 16; ING-14 | the cut rule does not judge them |
| Drift | as above, never corrected | ADR-0008's 2026-10-12 addendum | `fluxpackr_ingest_clock_skew_seconds` reads the delivery latency here, not the clock (runbook A16) |
| Segment boundaries | a video segment on d·N | ING-14; #1249, #1314 | CMAF-Ingest refuses a fragment off it, `off-grid`; HLS pull refuses one off it by more than the PDT's printed resolution plus one tick, `pdt-off-grid` |
| Alignment between renditions | twice the NTP error between two encoders; exact from one | decision 4 | the boundary refusals above; disagreement inside them is not measured |
| Epoch alignment | timestamps on the Unix epoch | DASH-IF Live Media Ingest; TIME-1 | a first fragment off the wall clock is refused, `tfdt-not-wallclock` (#795); a segment with no PDT is refused, `pdt-missing` |

**What real senders did** (captures of 2026-10-22, replayed through the stage:
`docs/internal/timing-replay-2026-10-26.md`). OBS over RTMP at 59.94 fps truncates to the
millisecond, so every other keyframe is 0.5 ms early: absorbed, 0 positions lost and no Interval,
where the build before the cut rule lost 200 of 400. A capture camera declared 30 fps runs steadily
off that rate: 0 lost, and an Interval at every keyframe, 299 per 10 minutes. No real source sampled
showed random per-frame jitter; a synthetic ±1 ms on every frame loses 0 and opens 119 Intervals in
300 positions.

**The noise band is measured, not enforced** (decision 15). Section 7's "What the input looks like
before it costs a position" names the series, and the runbook's
[Reading the input's shape](runbook.md#reading-the-inputs-shape) the line to read each at. When three
times a track's frame-to-frame noise reaches half a frame the node logs a WARN, and no alert rule
ships for it (#1259). A jump inside a source's noise still opens its Interval today.

**Known limits** (each the user's decision, with the issue that carries it):

- A jittered rendition at a frame rate other than the grid's (a 50 fps leg on a 25 fps grid) measures
  its keyframe interval in ticks, not frames, so whole-millisecond jitter can lock its GOP a
  millisecond off and stop the channel as a GOP that does not divide `segmentDuration` (#1393;
  reasoned from the code, not measured).
- Audio re-mapped after an encoder restart can miss the lip-sync bound above until the next
  re-anchor. A retired tail unit placed ahead of its video's offset leaves the resumed audio ahead of
  its video, as before the epic (#1446). A retired tail unit placed inside the drift tolerance
  becomes the re-map's reference, and leaves the resumed audio off its video (#1439, #1261's accepted
  trade). How far, and how often, is measured in
  `docs/internal/archive/timing-contract-limits-2026-10-29.md`.
- Audio that arrives well ahead of its video can be given a map of its own, at start and again at
  any re-anchor while the lead lasts. Each time, a lead of more than half a segment to one and a half
  segments, by where that anchor snapped, takes the map: the audio loses about its lead there, and
  then sits that far behind its video on the grid, so a viewer hears it that much before its
  picture. Each re-anchor while the lead lasts can keep, clear or begin the offset; it ends for
  good only at a re-anchor after the lead has gone (#1109, accepted on #1263; the frames lost are
  measured in the same record, ADR-0012's note of 2026-10-28 has the candidates measured, and #1465
  carries the next one). The mirror is accepted with it: audio that arrives more
  than half a segment behind its video can be given a map of its own the same way, and a viewer then
  hears it that much after its picture (user, 2026-10-28 on #1256; #1465).
- Two nodes fed the same input write the same bytes with one encoder. Fed a ladder from several
  encoders, they do so on the reference video's rendition only: another rendition can depend on the
  order its units arrive in, and then differs by whole positions (measured in the same record);
  ladders on independent clocks differed already before the epic (#1452 adds the lane).
- Open in epic #1461: a rendition stamped 1–2 ms early against the reference at start loses its
  first GOP, inside the band, and again at each reference re-anchor (#1451). That is the cost of the
  reference alone moving the map (O1, #1262): before the epic (main at 8ea3583f) the anchor went to
  whichever rendition arrived first, and some such shapes lost nothing (the timing oracle's counts
  are in the same record); a rendition inside the band that arrives more than half a segment behind
  its map loses units at each reference re-anchor (#1458, counted in the same record); a rendition
  that starts about 3 s or more behind its map is held until the reference re-anchors, which fails a
  `startPolicy: "strict"` start (#1459); the reference wait above is shorter than a segment on a
  long-segment ladder (#1416).

### Scrubbing: the I-frame playlist you did not configure

Every video rendition you declare is published beside a second, derived track, and there is no field
for it because there is no decision to make: its segment at each grid position holds that position's
first picture and nothing else. The HLS ladder names it with an `EXT-X-I-FRAME-STREAM-INF`, and a
player uses it to paint the frames a viewer sees while dragging the scrub bar.

- **One more track name per video rendition**, spelled `v1080-iframe` beside `v1080`, in the delivery
  URL space exactly as any track is — `…/hls/v1080-iframe.m3u8`,
  `…/{configID}/v1080-iframe/{number}.m4s`. A CDN needs no new rule and the origin has no new route.
- **One more init and one more key namespace per rendition**, and twice as many video segment
  *objects*. The bytes are small — about 7% of the parent's segment on a 2 s grid — but if you size
  storage by object count rather than by bytes, count it.
- **No `AVERAGE-BANDWIDTH` on its `EXT-X-I-FRAME-STREAM-INF`**, where every ordinary variant carries
  one. `BANDWIDTH` is there, and being an upper bound it is the number a player scrubbing needs.
- **Nothing in `/api/streams`, nothing in the metrics, nothing in readiness, and nothing in DASH.**
  A channel's health is decided by the renditions you declared. The derived playlist carries the same
  `EXT-X-GAP` and `EXT-X-DISCONTINUITY` markers its parent's does, from the same rows.

`docs/developer-guide.md` §8.1 argues each of those.

### Scrub-bar thumbnails: `thumbnails: true`

The I-frame playlist scrubs *video*. A scrub bar that shows a small picture under the pointer wants
images, and `thumbnails: true` on a channel publishes them: a derived image track of JPEG sheets,
decoded on the node that runs the channel by the same in-process decoder `/preview.jpg` uses
(ADR-0010). It is off by default because every tile is a decode, which admission prices per channel
(section 7).

- **One image track, from the smallest rendition.** The tiles come from the AVC or HEVC video track
  with the fewest luma samples in its sequence parameter set, ties going to the first declared: the
  rendition `/preview.jpg` shows. The track is named like the I-frame track, with `-thumbs`, so a
  ladder whose smallest rendition is `v360` gets `v360-thumbs`.
- **A fixed layout.** A tile is 320 px wide and as tall as the picture's display aspect makes it,
  rounded to an even number of rows: 320×180 from a 16:9 rendition. The display aspect is the
  cropped picture's, with the sample aspect ratio its SPS declares applied, so an anamorphic source
  is not squashed: 1440×1080 at 4:3 gives 320×180, and PAL 720×576 at 16:11 or NTSC 720×480 at
  40:33 gives 320×176. A tile is never wider than the rendition: below 320 px its width is the
  rendition's (or the display width, if that is narrower) and its height follows the display aspect,
  so 240×180 at 4:3 gives 240×135. A change of SAR alone keeps the first SAR's tiles until the
  channel's next Configuration. Three tiles side by side make a sheet (3×1, so 960×180). A tile stands for
  k = max(1, round(10 s ÷ `segmentDuration`)) grid positions and is the first picture of the first
  one: k is 5 on a 2 s grid (10 s), 3 at 3.2 s (9.6 s) and 2 at 6 s (12 s). A sheet covers 3k
  positions, about 30 s. Nothing in the layout is configurable in this build.
- **URLs number the sheets, not the positions.** Sheet s is `…/{configID}/v360-thumbs/{s}.jpg`,
  served as `image/jpeg`, and holds the tiles of positions 3k·s, 3k·s + k and 3k·s + 2k. It is
  written once its last tile is decoded: when the first sample of that tile's position, the picture
  the tile is taken from, has been handed to the packager and decoded, which is before that position
  itself is packaged. It is listed once that position has ended and the sheet is written, so a sheet is listed
  about when the video playlist lists its last tile's position. It is never rewritten.
- **In the documents.** Both `manifest.mpd` and `timeline.mpd` carry an image AdaptationSet with
  DASH-IF's `thumbnail_tile` property (`3x1`). The HLS multivariant playlist carries an
  `EXT-X-IMAGE-STREAM-INF` whose `RESOLUTION` is one tile's size, pointing at `v360-thumbs.m3u8`,
  an `EXT-X-IMAGES-ONLY` playlist with `EXT-X-TILES` on its sheets. Its `EXT-X-DISCONTINUITY`
  tags match the video playlists', one per break: a sheet whose span holds two breaks carries two
  before its one URI. DASH's `@bandwidth` and HLS's
  `BANDWIDTH` are one number: the heaviest sheet's bits over the span it stands for, and 200 kbit/s
  before a sheet has been measured, and in DASH for every Period before the current one. No player
  switches on it.
- **A longer window.** The image playlist lists the whole `window`, not `hlsWindow`, in whole
  sheets, and its `EXT-X-TARGETDURATION` is a sheet's span, so three target durations (RFC 8216
  §6.2.2) need a longer window than video does: at least ⌈3 × target ÷ span⌉ sheets plus two
  segments, `"94s"` at `"2s"` and `"121.6s"` at `"3.2s"` (#1162). Unset, `window` is that minimum on
  a thumbnails channel; a smaller written one is refused at load. The RAM ring grows with it
  (the `window` and `thumbnails` rows above).
- **Not part of the channel's health.** The image track is in no readiness verdict and no channel
  state (MON-11): a stalled thumbnail never takes a channel out of `LIVE` or fails `/readyz`.
- **No AVC or HEVC video, no image track.** AV1 has no in-process decoder (ADR-0014), so a channel
  whose Configuration opens with no AVC or HEVC video track has no image track. The node says so
  once, in a WARN for that Configuration, and the channel stays `LIVE`. Nothing refuses the field at
  load, because the loader cannot see a codec.
- **A tile track the decode budget refuses, no image track.** The tile track's picture is held to
  the same `preview.maxPixels` ceiling as `/preview.jpg`. A track above it, or past 16384 in one
  dimension, gets no image track for that Configuration: one WARN, and the channel stays `LIVE`.
  A raised `preview.maxPixels` reaches it only at the channel's next Configuration. Each tile
  decode that does run is bound by `preview.deadline`, the wait for the node's decode permit
  included, and an overrun is a black tile counted on `fluxpackr_thumbnail_failures_total` under `reason="budget"`.

What a sheet holds when the channel is not simply live:

- **A black tile** is a position with no picture. Black is deliberate and is not the slate's
  background (SMPTE bars on the default slate): a failed tile cannot be mistaken for a picture of
  anything, slate included. A position that was never packaged, such as a
  stretch the channel was down, is black and counted by nothing, since nothing failed; a sheet lying
  wholly inside such a gap is written all black and listed, so the gap leaves no hole. A
  tile whose decode failed, that the decoder was too far behind to take, or whose position did not
  open on an IDR is black too, and counted on `fluxpackr_thumbnail_failures_total{channel,reason}`
  (runbook section 7). Its sheet is still written, and no media changes.
- **Filler shows as slate.** A filled position's tile is decoded from that position's own slate
  IDR, so the default slate's clock moves from tile to tile. Unlike filler segments (6.6), sheets
  holding slate tiles are stored and spilled to `node.segdir` like any sheet: a JPEG cannot be
  regenerated on read.
- **Across a restart with `node.segdir`,** the sheets the previous run wrote stay listed. A sheet
  whose span falls in the downtime is written black. A stop writes any sheet whose last tile's
  position had already been delivered, from the tiles decoded so far; the sheet in progress at the stop is
  not written, and after a restart it is written black. An accepted residual: after a crash that
  lost the last sheet, the earlier sheets of that Configuration are no longer listed. Nothing the
  gap and resume rules list answers 404. The exception is a sheet the store failed to keep, which
  is logged (`a thumbnail sheet was not stored`) and still listed once a later sheet is written, and
  answers 404.
- **A restart whose volume lacks a sheet leaves a row in the history.** When a run resumes with
  media inherited under a sheet the volume does not hold, and the stage will not write it, the image
  track lists no sheet below the first one it holds. The timeline records this as a
  `SegmentsMissing` event for the image track, and the channel detail page's "recent events"
  section (the last 12 hours) words it "image track `v360-thumbs` of configuration N lists no sheet
  below position P". It is the only span an image track records.
- **`manifest.mpd` offers sheets by the clock.** In steady state its image set is a flat template,
  so the sheet numbers it offers follow the clock and not the image track's watermark. A stage that
  falls behind the clock, by more than about k·`segmentDuration` (the lead at which a sheet is written
  ahead of its span ending), is
  offered sheets it has not written yet: each answers 404 until it is written. `timeline.mpd` and the
  HLS image playlist list by the watermark.

Four player-facing limits to know before you rely on it:

- **dash.js 4.7.4 shows no thumbnails for a whole Period after a reconfiguration**, and none after a
  load within up to 3k·`segmentDuration` (about 30 s) of a channel's start, until the page is
  reloaded. The image AdaptationSet is left out of a Period until that Period's first sheet is
  complete, and dash.js sets up a Period's thumbnails only when it first initialises the Period
  (#992, an accepted limit). HLS players are not affected.
- **dash.js 4.7.4 shows no thumbnails for a Period earlier than the one it started playing.** A
  player that loads when the DVR window holds more than one Period (after a reconfiguration)
  builds a Period's thumbnails when it activates the Period, which it does when it plays it. For
  times in an earlier Period `timeline.mpd` lists the image set and the sheets are served, and
  the player still answers none (#999, an accepted limit). Whether seeking into the earlier Period
  makes its thumbnails appear is not yet measured: #475's human check records it. HLS players are
  not affected.
- **dash.js 4.7.4 shows no thumbnail, and requests a `NaN.jpg` URL, for the newest listed sheet
  until its span ends.** A sheet is listed once its last tile is complete, up to
  (k−1)·`segmentDuration` before its span ends (8 s on a 2 s grid, none at k = 1), and dash.js holds
  a segment unavailable until its span ends. For that long after each listing, a hover on any time
  in the newest listed sheet (3k·`segmentDuration`, about 30 s), just short of the live edge, shows
  no thumbnail, and so does a time past that sheet, which no sheet covers yet. The player requests
  `NaN.jpg`, which the origin answers 400 and counts on
  `fluxpackr_delivery_requests_total{kind="image",code="400"}`; no alert watches it. Reloading does
  not help, and the sheet answers once its span ends (#998, an accepted limit; ADR-0010's
  addendum records why). HLS players are not affected.
- **The HLS image playlist has nothing to list for a while after a channel starts.** For up to
  one sheet's span, 3k·`segmentDuration` (about 30 s on the common grids), after a channel starts,
  each request for it is held for 1.5·`segmentDuration` +
  0.5 s, the bound section 8 describes, then answers 404 and counts as an `expired` hold (runbook
  section 7).

### The programme schedule: `schedule`

A channel's planned Programmes come from one source, its `schedule`, and from no other: the in-band
TS EIT is not one, so a channel fed over CMAF-Ingest or RTMP has the same schedule as one fed over
TS.
`schedule: xmltv: {file: "/var/lib/fluxpackr/epg/svt1.xml", channel: "svt1.svt.se", refresh: "5m"}`
reads the `<programme>` entries of XMLTV channel `channel` from `file`, which must be an absolute
path. `refresh` is how often your converter rewrites the file; it has no default and must be
positive, and the schedule's age is judged against it. The node checks the file's modification time
every 30 s and re-reads it when it changed. A read that fails or does not parse keeps the schedule
it last read and logs one WARN line, `the channel's schedule file could not be read`, naming the
channel, the file and the error, once per rewrite of the file however many polls find it broken. A
file that does not exist, or cannot be looked at, logs that line once for as long as it stays so,
and again if it goes missing after a good read; it keeps the schedule last read (none before the
first) and is read at the first poll after it appears. A file that parses but holds no programme for
`channel` (a typo in the id, say, or a lone one with no `stop`) is read as an empty schedule and
logs one WARN line, `the channel's schedule file holds no programme for its XMLTV channel`, naming
`xmltvChannel`, once per rewrite. Times are `YYYYMMDDhhmmss`, read with their UTC offset
(`20261025020000 +0100`), and one with none is UTC; the DTD's shorter forms (no seconds, a date
alone) are not read. A fraction after the seconds (`20261022140000.5 +0000`) is accepted and kept in
the start, but the Programme's id carries the whole second, the id a start on that second has. One
`start` or `stop` of the channel's programmes that the node cannot read, or a `stop` not after its
`start`, fails the whole file, which then counts as a read that does not parse; other channels'
programmes are not read. A programme with no `stop` ends where the next one starts, and the last one
with none is dropped; of two with the same start the first in the file is kept; of several
`<title>`s (one per language) the first is used. Past the file's last entry the channel has no
current or next Programme. With no `schedule`, the channel has an hourly one: a Programme per UTC
hour titled `<channel> HH:00` (`svt1 14:00`). Each Programme's id is the channel and its start in
UTC, `svt1/2026-10-22T14:00:00Z`. Adding, editing or removing `schedule` restarts nothing: a reload
applies it in place, and the running channel reads the new source within one 30 s poll. Until it
does, for up to one poll after a `schedule` is added or changed, `/api/streams` has no `programme`
block for the channel and `fluxpackr_schedule_age_seconds` has no series for it, and the timeline
still records from the old source. Once a `schedule` is removed, `/api/streams` shows the hourly
default at once, while the timeline can still record a row from the old XMLTV file for up to one
poll. Within one segment of its start, each Programme on air while the
channel writes is recorded once on the channel's timeline as a `programme.entry` row stamped at its
start, and the node logs it as a `timeline event` line with `type=programme.entry`. A row the
timeline refuses is tried again after every segment, and logged as one WARN line,
`a Programme row could not be appended to the timeline`, once per kind of failure (a superseded
term, or any other) until the channel next opens its output. A Programme that starts and ends while
the channel is not writing is not recorded. A row is never changed or taken back: a rewrite of the
file that renames the Programme on air adds no row and leaves the recorded title, but one that moves
its start gives it a new id, so the same air time is recorded a second time. A channel restart
records no second row for the Programme on air, since it reads the rows back from the timeline; the
timeline is in-process in this build, so a node restart records the Programme on air again.
`/api/streams` and the channel's page serve the schedule's now and next as the channel's `programme`
block: `observed_at` is when the file was last read good (the response's own instant for the hourly
default), and `stale` turns true once that read is older than twice `refresh`. The hourly default is
never stale, and a file not yet read good has no block. The file is read only while the channel
runs, so a channel that has not run has no block, and a stopped, failed or restarting channel's
block ages and goes stale with it. The same age is `fluxpackr_schedule_age_seconds` (runbook section
7). On the channel's page a Programme with no title reads `untitled`, no current one
`nothing the schedule holds is on air`, no next one `nothing scheduled`, a stale block is marked
`stale`, and a channel with no block reads `This channel's schedule has not been read yet.`

### Colour in the manifests, and what you cannot configure

There is no colour field in a channel document, and there is not going to be one. Everything both
manifests say about colour is read out of the bitstream's own sequence parameter set — the VUI's
`colour_primaries`, `transfer_characteristics`, `matrix_coeffs` and `video_full_range_flag` — so the
only way to change what a manifest states is to change what the encoder sends.

| Document | What it carries | When |
|---|---|---|
| HLS `EXT-X-STREAM-INF` | `VIDEO-RANGE=SDR`, `HLG` or `PQ` | **always**, on every video variant |
| MPD video `AdaptationSet` | three `SupplementalProperty` descriptors — `urn:mpeg:mpegB:cicp:ColourPrimaries`, `…:TransferCharacteristics`, `…:MatrixCoefficients` — each carrying the code point as its `@value` | only when the bitstream described its colour |
| every video init segment | a `colr` box, and `mdcv` and `clli` when the stream carried the HDR SEI messages | `colr` always; the other two only when declared |

`VIDEO-RANGE` is derived from the transfer characteristics alone: 16 is SMPTE ST 2084 and renders
`PQ`, 18 is ARIB STD-B67 and renders `HLG`, and every other code point renders `SDR`. The primaries
do not enter into it — a BT.2020 stream on a BT.709 transfer is a wide-gamut SDR stream, and it is
`SDR` here. A missing CICP triplet in the MPD is not "this content is Rec. 709"; read it as "the
encoder did not say".

**`mdcv` and `clli` come from the in-band SEI, on every transport.** An Enhanced RTMP v2 `colorInfo`
packet's `hdrMdcv` and `hdrCll`, and an `mdcv` or `clli` box in a CMAF-Ingest encoder's own init,
are not read, so an encoder that described HDR only there gets an init with `colr` and no `mdcv` or
`clli`, and nothing reports it.

**A switch from PQ to HLG keeps the PQ metadata, and CMAF-Ingest reads HDR10 metadata from the
samples only.** An encoder that switches mid-publish from HDR10 (PQ) to HLG withdraws nothing, by
#557's decision: the HLG Configuration's init keeps the PQ stream's mastering display (`mdcv`) and
content light level (`clli`) unless the HLG stream sends SEI of its own, while both manifests
signal HLG, from the transfer characteristics. A CMAF-Ingest encoder must carry HDR10 metadata as
SEI messages 137 (mastering display) and 144 (content light level) in its samples, as ffmpeg with
x265 does; `mdcv` and `clli` boxes in its init are not read. (#802)

**One colour volume per channel is the assumption.** A ladder mixing a PQ rendition with an SDR one
is not a supported configuration, is not tested, and is refused by name with both track names in the
message — one AdaptationSet carries one set of descriptors and there is no honest way to write two.
The refusal comes from the stream rather than from configuration validation, because the colour is
not in the configuration to check. Feed one ladder from one encoder at one set of colour parameters,
which is what every real ABR ladder already is.

`docs/developer-guide.md` §8.2 has why none of it is configurable and why the two manifests differ.

### HDR for Apple clients: a companion SDR channel

**A client that cannot show PQ may refuse it rather than tone-map it, and Safari does**: the same
HDR10 channel played on a built-in display and reported `MEDIA_ERR_DECODE` with nothing decoded on
an external sRGB monitor, a decision about the display rather than a fault in the stream
(`docs/internal/archive/m3-codecs-hdr-verification.md`). Take it as the behaviour to design against.

**So an HDR deployment here is two channels, one HDR and one SDR, from two encodes.** Both are
ordinary channels in the same document, each fed its own ladder at its own colour parameters. Which
of the two a viewer gets is the client's decision or the page's, never the packager's: this node
publishes what it is fed and knows nothing about the screen at the other end. `(dynamic-range: high)`
is the query to decide it on — the `video-dynamic-range` form is not usable for it.

**Do not decide it with `MediaCapabilities.decodingInfo` or `canPlayType`.** Both describe the
decoder, which is display-independent, and `decodingInfo` answers `supported: true` for a PQ stream
on a display that then refuses it.

**A lone HDR channel is also not a conformant presentation for Apple devices.** The HLS Authoring
Specification is explicit at 1.24: "For backward compatibility, SDR streams MUST be provided." The
SDR streams are the half configuration cannot supply on your behalf: they come out of an encoder, so
they come from a channel. The shortcut this invites — one channel carrying an SDR rendition beside
the PQ one — is the configuration refused above, and 1.24 does not weaken that refusal: the
requirement is that SDR streams be provided, not that they share a ladder with the HDR ones.

## 6. The always-on channel: input loss, slate, and dead channels

A channel whose input stops has to publish *something* on the next grid boundary. The alternative is
a manifest that stops advancing, which every player treats as a stall rather than as a signal. So
fluxpackr fills: generated slate takes the missing track's place on the same grid, under the same
init segment, and the channel keeps producing.

**There is no on/off switch, and its absence is the decision.** The `filler` block is defaulted
whole, so every channel already has the behaviour a broadcast channel wants. The question the
configuration answers is never *whether* to fill, only what the fill looks like and how long the
channel waits first. An operator who wants no slate configures a long `lossTimeout`; an operator who
wants the channel to give up configures `maxDuration`.

`examples/filler.cue` is the whole block written out with every field away from its default and an
argument for each; the reference commentary lives in `internal/config/schema/channel.cue`. When a
channel is actually on slate, `docs/runbook.md` A1 to A3 and A6 are the operator surface — the
expression, the threshold and the response for each.

### 6.1 How long the channel waits, and how it decides recovery

| Field | Default | What it decides |
|---|---|---|
| `filler.lossTimeout` | **two segment durations** (`"4s"` on the default 2 s grid) | how long a track may deliver nothing before slate stands in for it |
| `filler.hysteresis` | `"5s"` | how long real media must be sustained before the fill ends — and the minimum spacing between one track's transitions, in either direction |
| `filler.maxDuration` | `"0s"` (never) | how long the channel may be wholly on slate before it is declared dead and alarms |

The loss timeout's default is derived from *this channel's* grid rather than written down as a number
of seconds, so a channel on a 6 s grid waits 12 s instead of inheriting a 2 s channel's 4 s. One
missed segment is a late arrival; two is an input that is not coming.

**Raising it above the default costs the head of the span.** A timeout longer than two segment
durations leaves a band of positions — `lossTimeout` minus 2·d — marked `EXT-X-GAP` and answering
404 rather than carrying slate, at the front of exactly the outage the longer timeout was set to
ride out. The marking is honest and is never withdrawn, so a player skips the band or falls back to
another rendition, with a visible stall the length of the hole. At the derived default the band is
empty. `docs/developer-guide.md` §8.4 has why the band exists at all.

**Lowering it costs nothing.** How far back a fill reaches is the backstop's grace and not the
timeout, so a channel configured to decide inside one segment still fills every position the
backstop has not ruled on.

**`hysteresis` debounces in both directions.** The fill does not end until real media has been
sustained for a full window, and it is also the minimum spacing between one track's transitions, so
one outage is one span and one pair of transitions however the input flaps inside it. The cost is
paid on the way out and it is real: the channel stays on slate for the whole window after the feed is
genuinely healthy again. Zero is legal and means no debounce; it is a test-shaped value rather than
an operational one. A feed's tracks come back a few frames apart, and a healthy return goes
`FILLER` → `LIVE` with no poll of `DEGRADED` between. By hand: pass the feed through a UDP relay
toggled 500 ms open, 500 ms closed for 30 s and count `filler.opened` rows in the log — one span,
one pair of transitions.

**The picture comes back before the state does.** The live run begins at the first position the fill
did not write — at most two positions after the return — while `fluxpackr_channel_state` stays
`FILLER` until the hysteresis window closes.

**Which clock ends a silent source depends on the transport.**

| Transport | What ends a dead or silent source | Default | What an outage costs |
|---|---|---|---|
| UDP, RTP | the channel's `lossTimeout` alone. A sender that goes away produces no read error — the socket stays bound and silent — so a killed encoder and a wedged one are detected the same way, by the silence itself | `lossTimeout` = 2·`d` | a full `lossTimeout`, always |
| SRT | a closed connection is a fact the transport reports, and the channel opens filler on the report. A *frozen* peer sends no keepalives, so the door drops it at the protocol's peer-idle timeout, which any packet resets. A stack still sending control packets with no media behind it is ended by `readTimeout` after its last payload, or `readHeaderTimeout` if it never sent one | `idleTimeout` 5 s; `readTimeout` 30 s; `readHeaderTimeout` 10 s | tens of milliseconds on a report; on a frozen peer, the door's `idleTimeout` for a listener input, and about 5 s for a caller, whose dial sets none and takes the protocol's own — so **a `lossTimeout` below 5 s governs a silent SRT caller and one above it never does** |
| Enhanced RTMP | a closed connection is reported; a publisher that stops sending without disconnecting is reaped by `listeners.rtmp.idleTimeout`, re-armed on every message the node reads | `idleTimeout` 5 s | tens of milliseconds on a report; `idleTimeout` on a wedged encoder |
| CMAF-Ingest | a closed connection or a chunked POST that ends is reported; a bound input whose every track delivers nothing — inside an open POST, or between two per-fragment requests — is reported gone by `listeners.cmafIngest.sourceIdleTimeout`, the only bound on this door that covers both shapes an encoder can publish in. One silent track under a live one is not a loss: it fills alone after `lossTimeout`, as a stalled PID does on UDP, SRT and RTMP | `sourceIdleTimeout` 8 s | tens of milliseconds on a report; `sourceIdleTimeout` on a wedged encoder |

Plan the `lossTimeout` on the reported transports as the backstop it is, not as the detector. A
starvation fill is decided on the channel's own tick, which runs twice per segment, so it lands
anywhere between `lossTimeout` and `lossTimeout` plus half a segment.

Choose `sourceIdleTimeout` against your encoder's fragment duration and not against your
`lossTimeout`. The floor is the longest gap a *healthy* encoder leaves between fragments — the
CMAF-Ingest specification puts a fragment between about one and six seconds, which is where the 8 s
default comes from — and a value under that cuts a conforming encoder on its own cadence. `"0s"`
leaves the door with no clock and the channel's `lossTimeout` as the only one. On an ordinary 2 s
grid the derived 4 s `lossTimeout` decides first and the door's bound changes nothing; it is the
channels with a long written-down timeout that get something out of it.

**Three of that door's timeouts sound alike and none of them is the other.** `readTimeout` bounds
one request, measured from the instant it starts; it defaults to `"0s"` because a healthy chunked
POST lasts as long as the programme, and a request it ends is answered 408 under
`reason="request-deadline"` and reports no loss. While `sourceIdleTimeout` is set (its default
is `8s`) the door's read deadline is that one, re-armed on every read, so a non-zero `readTimeout`
beside it is refused and must stay `"0s"`; it bounds a request only with `sourceIdleTimeout: "0s"`.
`idleTimeout` bounds the gap between two requests
on a kept-alive connection and says nothing about whether the input is delivering.
`sourceIdleTimeout` bounds the gap between two *fragments* of one track, wherever that gap falls,
and it is the only one of the three that reports an input gone, under `reason="idle"`, once every
track of the input is past it.

**A wedged CMAF-Ingest encoder holding its POST open is found by the silence itself, and that is
slower than the others on purpose.** A CMAF-Ingest object is a whole CMAF segment, so a *healthy*
encoder is silent between fragments, and the silence threshold on this transport is 2·`d` longer
than elsewhere: on a two-second grid 5 s rather than 1 s, which is also the floor a `lossTimeout`
shorter than it cannot get under.

**An hls-pull input is silent for one source segment between deliveries**, and that segment is the
source's EXTINF, which can be several of the channel's `d`. The threshold is `d`/2 + 2·k·`d` with
k = ceil(EXTINF / `d`) (ADR-0015): 2.5·`d` when `d` is the source's, 9 s for a 3.2 s source on
arrival-time's 2 s `d`, 13 s for a 6 s source. A channel that pairs an hls-pull input with a pushed
one uses the pull's threshold for both. k is taken from the longest EXTINF the first playlist read
lists and is kept until the pulled inputs are edited, the channel is declared again or the node
restarts. On the way out of a fill the same number holds: a returning track's `hysteresis` window
restarts on a gap of this threshold, and `lossTimeout` does not restart it, so a source whose
EXTINF is longer than `lossTimeout` still leaves the fill on deliveries that arrive on time. The
cost is that a second loss during the window is noticed only at the threshold: 13 s for a 6 s
source on a 2 s `d`. When `hysteresis` is shorter than one delivery, as the 5 s default is there,
a single returning delivery ends the fill.

By hand, for a written-down timeout: `examples/filler.cue` raises `lossTimeout` to `10s` for a feed
known to hiccup. Kill the feed and watch the positions in the band marked `EXT-X-GAP` and answering
404 — never unmarked, because a gap taken back is what Apple's validator calls CRITICAL and hls.js
treats as fatal. At the derived timeout no position is marked.

### 6.2 What the slate looks like

Slate is not a rendition of anything. Resolution, frame rate and codec all come from the live
Configuration, so slate and live share **one init segment** and the switchover needs no player
re-initialisation — that is what makes it seamless.

- `filler.appearance.pattern` — `"bars"` (default), the SMPTE colour-bar pattern, which is the
  broadcast convention for "this is the equipment talking, not the programme"; or `"color"`, a flat
  fill, which is what a channel that would rather look off-air than faulty asks for.
- `filler.appearance.color` — the fill as a six-digit RGB hex triple, default `"#000000"`. Read only
  when the pattern is `"color"`, and validated either way.
- `filler.appearance.overlay` — the burnt-in `No input HH:MM:SS` text and clock, **on by default**.
  The single most useful fact on a slate is how long it has been up. Set it to `false` for a channel
  whose slate a viewer sees: an internal diagnostic burnt over the picture is a channel publishing
  its own incident report.

  The clock counts time on slate since **this Configuration's** filler span opened, not since the
  input was last seen. When the encoder comes back in a new format and dies again, the new span
  starts at `00:00:00` though the channel has been dark far longer. A node restart is the same:
  the restarted node starts from an empty timeline, so a channel that declares its format puts up
  a fresh slate and counts from `00:00:00`. A channel that does not declare one puts up no slate
  after a restart mid-outage, because it fails at its start deadline (section 3). Within one run
  of the node the timeline, and the `timeline event` lines in its log, keep the full history.
  Across a restart only the log lines do: a filler position from before the restart answers 404
  (section 6.6).

A change to any of the three re-renders past filler too, not only the next outage: a past filler
span is regenerated on read in the appearance the channel has now (section 6.6).

Audio is 48 kHz silent AAC on the audio grid, at the live track's own channel count — mono and
stereo are the layouts this build fills. A filled audio segment carries the same sample count and
the same `tfdt` a live one at that number would.

The picture changes once per second of outage (the overlay clock), so a segment's frames are cached
and reused; each filled segment pays one IDR encode, 11.6 ms for AVC 1280×720 (Apple M3 Pro) and
27 ms for 1080p (measured live), per track. A real HEVC feed is degraded to flat grey with no clock
and costs about 9 µs; a cold-started HEVC channel (§6.5) draws the clock and costs about 113 ms per
segment at 1080p and 442 ms at 2160p. The P-skip frames are encoded once.

By hand: kill ffmpeg under a playing `ffplay` and leave it dead. The picture goes to bars with the
outage clock counting, the player never stalls, and `fluxpackr_segment_freshness_seconds` stays
under a segment duration on every track, because a slate channel is producing — unbroken segment
numbering, a byte-identical init on both sides, no `EXT-X-GAP`.

### 6.3 Partial loss

Every decision here is **per track**, not per channel. A feed whose audio encoder dies while video
keeps arriving fills audio after the loss timeout and leaves the picture alone. The channel-level
word follows from the counts:

| `fluxpackr_channel_state` | Means |
|---|---|
| `LIVE` | every declared track is producing from its own ingest |
| `DEGRADED` | at least one declared track is missing — silent, behind its neighbours, past its deadline, or filled — and not all of them are |
| `FILLER` | every declared track is being fed by the generator |

`FILLER` outranks `DEGRADED` because it is the more specific true statement about the same channel.
A track that is past its deadline stays missing until the packager completes a segment for it
again. A filled track still counts as missing, because the fill is precisely the admission that its
input is not producing — so `DEGRADED` has two causes worth telling apart, and
`fluxpackr_segments_filled_total` is what tells them apart: a track that is missing and *filled*
climbs it, a track that is missing and unfillable does not.

By hand: run the quickstart feed as two ffmpeg processes on two ports, one track each, and kill the
audio one. Audio filled, video live, `DEGRADED` throughout, no `EXT-X-GAP` on either track, and no
max-filler alarm however long it lasts.

### 6.4 The dead-channel declaration

`filler.maxDuration` bounds how long the channel may serve slate before it is declared dead. Zero —
the default — means never, which is what a 24/7 FAST channel wants: an unattended slate is better
than dead air, and a channel on slate for a week is a channel that is still on air. A positive value
must be at least `lossTimeout`, which the loader checks: a deadline shorter than the wait in front of
it would declare the channel dead before its first filler segment was ever published.

**Reaching it alarms and does nothing else.** The state stays `FILLER`, because slate is still what
is going out, and a channel does not stop serving media because a threshold elapsed. There is no
fifth channel state: the two sides of dead-versus-not-dead page the same operator with the same
response, and the alarm is what pages.

It measures the **wholly**-on-filler span. A channel with live video and filled audio is contributing
real media and is `DEGRADED`, and no max-filler alarm fires on it however long that lasts. That is a
deliberate reading of GEN-7 and it is the one worth disagreeing with if your channels are audio-led.

By hand: set `maxDuration: "30s"`, kill the feed, and watch `fluxpackr_filler_max_duration_exceeded`
rise about 30 s **after the channel went wholly on filler** — that instant, not the instant the feed
died, is the one the deadline measures from — with slate still being published past it. The alarm
line says which it means: `elapsed=30.000001s since=<the FILLER change>`.

### 6.5 Cold start: on air before the first ingest

A channel that declares the whole of its media format opens a Configuration from the declaration
alone and goes on air on slate before any media arrives:

```cue
channels: demo: {
  frameRate: "25"                  // the channel's grid rate — required for cold start
  inputs: main: tracks: [
    {name: "v720",   kind: "video", bandwidth: 4_000_000, resolution: "1280x720"},
    {name: "a-main", kind: "audio", bandwidth: 128_000,   channels: 2},
  ]
}
```

**Declaring the format is all or nothing.** `frameRate`, every video track's `resolution` and every
audio track's `channels` — a channel that states some of that has described most of a format, which
is not something to go on air with, and the loader refuses it by name rather than guessing. A channel
that declares none of it keeps the start deadline exactly as section 3 describes.

What follows from a declaration:

- The channel does not wait the 10-second start grace. It waits its own `filler.lossTimeout` and then
  fills, like any other outage.
- Synthesis is stable across restarts — same `configID`, byte-identical init — because the parameter
  sets are a pure function of what was declared and the grid's origin is the epoch.
- When real media finally arrives, **matching media is adopted with no boundary at all**: no new
  Configuration, no new init, and the fill ends on the ordinary hysteresis. Media that differs is a
  reconfiguration through the path a mid-stream format change already takes. "Matching" means the
  **init-defining fields** agree — the sample entry and codec string, the resolution, the chroma
  format and bit depths, the colour description, and for audio the sampling rate and channel count —
  not that the parameter-set bytes do, so an encoder that re-emits its parameter sets with a
  different bitrate in the SPS VUI is adopted with no boundary. The frame rate is compared too, and
  from the **grid** rather than from the records. Agreeing fields are necessary and not sufficient:
  an HEVC encoder restarted with different slice coding tools (`sao`, `ctu`, `slices`,
  `log2-max-poc-lsb`) opens a Configuration boundary even though its codec string, size and colour
  are unchanged, while a restart at another VBV bitrate is absorbed.
- A declared `frameRate` is also **what the grid is built with**, so a declared channel locks its
  rate on its first frame rather than after sixty of them. A stream whose own inter-frame steps
  contradict the declaration by more than a timestamp quantum is logged once, with both rates
  written as exact ratios, and the declaration is kept.
- Only `avc` and `hevc` video and `aac` audio can be synthesised. A channel that declares another
  codec is refused at load rather than discovered at three in the morning. An HEVC declaration
  carries one extra rule: both halves of `resolution` must be multiples of 8, so `1366x768` is
  refused at load with `1368x768` named as the size to type instead. AVC has no such rule.
- **One case a declaration does not cover:** if some declared tracks arrive and one never does, the
  channel still hits `startPolicy: "strict"` rejection at the ten-second grace. Cold start answers
  "nothing has arrived yet", not "most of it arrived".

**Try it.** `examples/cold-start.cue` is exactly this declaration, with a commentary on every field.
Start the node and, deliberately, no feed:

```sh
./fluxpackr serve -config examples/cold-start.cue
curl -s localhost:8080/metrics | grep channel_state      # FILLER is 1, and LIVE never has been
curl -s localhost:8081/channels/demo/hls/index.m3u8      # every attribute from the declaration
ffplay 'http://127.0.0.1:8081/channels/demo/hls/index.m3u8'   # bars, with the outage clock burnt in
```

The channel reaches `FILLER` within seconds of process start with `LIVE` never having been 1, and
the multivariant playlist advertises `RESOLUTION`, `FRAME-RATE`, `CODECS` and `CHANNELS` from the
declaration alone. Then start the quickstart's ffmpeg command in another terminal. **Expect a
Configuration boundary at the join** — `EXT-X-DISCONTINUITY` and a new `EXT-X-MAP` on both tracks —
and a visible stall in hls.js and dash.js as they re-initialise. Slate is coded AVC **Baseline** and
x264 defaults to **High**: that is a difference in `profile_idc`, which is a difference in the sample
entry's codec string, which is a field a decoder is selected by. It is init-defining, so it opens a
boundary under either `carriage`. Audio can match at the join outright: declare `channels: 1`
against a mono feed and the AAC records are identical, so a two-track feed typically opens one
boundary for the video half alone.

**An HEVC cold start costs something after the join.**
`examples/cold-start-hevc.cue` is the same channel with `codec: "hevc"` on the video track.
Everything above holds, an encoder at ffmpeg's defaults included (until hi265 v0.6.0 it needed
`weightp=0`, #111), and two things differ:

- **The bars survive only until the first encoder joins.** After the join the slate is flat mid-grey
  with no overlay at all, because the pattern is drawn per coding tree block and a real encoder's
  blocks are four times the size. The position is still filled, the grid is still whole and the init
  is still shared; only the picture changes.
- **There is no way to declare 10-bit or HDR**, and the synthesised level is Level 3.0 at every size
  and rate. `1280x720p25` fits inside it; `1920x1080` and `1280x720p50` do not, and they still
  synthesise and still serve, advertising a level below what their own pictures need. Watch one on a
  real decoder before relying on it.

`docs/developer-guide.md` §8.5 has the parameter sets either side of the join and why matching is
defined the way it is.

### 6.6 Filler is never archived

A filler span is a deterministic function of the Configuration, so storing it would be storing
something the origin can recompute. Filled positions are readable at the live edge and counted in
the RAM ring like any other, and they are **never offered to a durable tier** — the `node.segdir`
spill holds real content only. A catch-up or `?nowMS=` read of a past filler span is answered by
regenerating it from the timeline and the Configuration, which is why two reads are byte-identical
and why a future view-role node could answer the same request for a channel it never packaged. In
this build a `view` node runs no channels and holds no timeline rows, so it answers 404 for every
channel (section 5's `node.role`).

Byte-identical holds **while the channel's `filler.appearance` is unchanged**. The appearance is not
part of a Configuration, and regeneration renders the one the channel has now. So after you change
`pattern`, `color` or `overlay`, every past filler position the origin regenerates comes back in the
new appearance: any position that has left the RAM ring. The timeline is in-process in this build,
so a node restart keeps no filler row: the resumed window lists a past filler position as a gap
(`EXT-X-GAP` in HLS), and it is never regenerated. A viewer seeking into an
outage that went out as bars with a clock may get a flat colour with no clock. Copies cached before
the change — by a CDN or a player, for up to the hour that `Cache-Control: public, max-age=3600`
allows — keep the old bytes, so for that hour two caches can serve different segments under one URL.

One exception: a thumbnail sheet holding slate tiles is stored like any sheet ("Scrub-bar
thumbnails", section 5), because a JPEG sheet cannot be regenerated on read.

Two consequences worth expecting. `fluxpackr_segments_filled_total` is the archive's expected
shortfall for that track, not a fault. And eviction stays coarse: the partition holding a filler span
evicts as a whole, exactly as it would with real content in it — nothing deletes per position.

### 6.7 A GOP that arrived broken: the `gopPolicy` answers

`filler.gopPolicy` looks like a filler setting and lives in the filler block, but it is a different
feature from everything above and shares no state with it. The loss detector decides that a **track**
has stopped, over seconds, on a clock. This decides that a **segment** fell short, at the instant it
closes, on arithmetic — on a channel whose input is live and whose tracks are all present. No
`filler.opened` row is written for it: a concealed position holds real media and is archived.

**The policy decides what covers the remainder:**

| `filler.gopPolicy` | What is published |
|---|---|
| `"pad"` *(default)* | the last decodable picture, held to the boundary |
| `"splice"` | the remainder filled from the same slate generator the switchover uses |
| `"short"` | what decodes, and the position is under its nominal duration. The only one of the three that publishes nothing the encoder did not send, and the only one that does not render on a wall-clock grid |

**A position whose head was lost** — the boundary IDR fell to datagram loss, so nothing in the
position decodes — is the policy's from its start rather than from the damage: `splice` covers the
whole position with slate, while `short` and `pad` have no picture to hold and publish nothing for
it, so it is recorded missing, marked `EXT-X-GAP` and answered 404. Under no policy does a published
segment start on a non-sync frame. A contribution path known to flap should therefore configure
`gopPolicy: "splice"`: it is the one answer that keeps every position full length *and* gives a lost
head a decodable one, at the price of slate over the lost fraction.

`pad` covers AVC, HEVC and AAC, and `splice` covers every track the slate generator fills — those
three and the Dolby shapes section 6.8 lists. Any position neither can cover gets `short`, Dolby
under `pad` included.

**What the timeline says.** Every position that falls short of its boundary is appended as a
`segment.concealed` row carrying `{configID, track, position, policy, shortfall}` — its own event
kind, not `filler` and not `missing`, because a concealed position holds real media and **is**
archived. The `policy` it names is the one that was *applied*, so a channel configured for `pad` on a
codec nothing can pad records `short`. One thing renders from these rows: the HLS media playlist
lists a position concealed `short` at the duration it actually holds, so `EXTINF` never advertises
two seconds over a quarter second of media. DASH's `$Number$` template carries no per-segment
duration and stays nominal, which is legal for a short segment.

`docs/developer-guide.md` §8.6 has why the default covers the position rather than admitting the
shortfall, and what each policy actually codes.

### 6.8 Scope: what is filled and what is not

- **Filled:** AVC video; HEVC video, with weighted prediction on or off;
  AAC audio at mono or stereo; and AC-3 / E-AC-3 audio — the Dolby pair only at the exact shapes a
  silence frame is committed for:

  | Codec | Rate | Channels | Encoder generation | Bit rate the record states | Committed frame |
  |---|---|---|---|---|---|
  | AC-3 | 48 kHz (`fscod` 0) | stereo (`acmod` 2, `lfeon` 0) | `bsid` 8 | `bit_rate_code` 10, which is 192 kbps | `ac3-silence-2.0-192k.ac3`, 768 bytes |
  | E-AC-3 | 48 kHz (`fscod` 0) | 5.1 (`acmod` 7, `lfeon` 1) | `bsid` 16 | `data_rate` 384 kbps | `eac3-silence-5.1-384k.ec3`, 1536 bytes |

  A Dolby track whose `dac3` or `dec3` record differs in **any** of those fields is refused by name
  rather than filled, and the refusal names the live record's own values and the committed rows
  beside them, so you can see whether the stream is one field away from something we hold or a layout
  nothing here covers:

  ```
  slate: no ac3 silence frame is committed for fscod 0 (48000 Hz), acmod 2, lfeon 0 (2 channels),
  bsid 8, bit_rate_code 14; the committed ac3 rows are ac3-silence-2.0-192k.ac3 (fscod 0, acmod 2,
  lfeon 0, bsid 8, bit_rate_code 10). ...
  ```

  AAC asks only about the channel count, and only mono or stereo can reach the generator: an ADTS
  header declaring anything else is refused at the demux, costing one dropped unit and a
  `a transport packet on this input could not be demuxed` WARN.

  A refused track behaves as any unfillable track does: the channel is `DEGRADED` rather than
  `FILLER` if its other tracks are live, the position is marked `EXT-X-GAP`, and
  `fluxpackr_segments_missed_deadline_total` counts it.

  **DASH keeps one Period through such an outage, and the track's positions are a gap (ADR-0012).**
  Any track recorded missing while the others play on gets this treatment: an unfillable Dolby
  shape, or any track on a channel whose `lossTimeout` is longer than the outage. The Period does
  not end and the track stays in it: `timeline.mpd` stops the track's S run at the first missing
  position, `manifest.mpd` still implies those numbers by `$Number$` and answers them 404, and HLS
  marks them `EXT-X-GAP`. A player is expected to fall back to another track or rendition. dash.js
  4.7.4 does not: on `timeline.mpd` it froze about 2 s into a one-track outage and did not recover
  once the track returned (3 of 3 runs against `hack/player`). That is a known player limit, not a
  fault of the stream (#788).

  **One window into such an outage, DASH goes off the air and HLS does not.** Any track recorded
  missing for a whole `window` does it: an unfillable Dolby shape (AC-3 at anything but 2.0 and
  192 kbps, say) or any track on a channel whose `lossTimeout` is longer than its `window`. Once the
  window has passed the start of the outage, that track's `SegmentTimeline` has nothing left to
  list. Both `manifest.mpd` and `timeline.mpd` then answer the nothing-listed 404 until the track
  delivers again. HLS keeps playing throughout, with the hole marked `EXT-X-GAP`. This is
  deliberate (#565, decided 2026-10-02). The alternative is a document whose live Period has a
  Representation with an empty `SegmentTimeline`. dash.js 4.7.4 throws on that in a Period it is
  already playing, and then stops fetching segments and the manifest. It did so in 3 of 3 runs
  against `hack/player`, and it did not recover once the timeline listed again. A 404 at least
  leaves a player that reloads something to come back to.
- **Not filled:** AV1. The generator refuses the codec by name rather than producing something the
  live init cannot decode, and the channel behaves as it did before this feature — degraded, with
  gaps marked.
- **Timecode: HEVC slate carries one in the bitstream, AVC slate does not.** Every generated HEVC
  picture opens with a Time Code SEI carrying the frame's position on the grid, so a monitoring probe
  reads a frame-accurate timecode off a filled position instead of reading the burnt-in clock —
  `ffprobe -show_entries frame_tags=timecode` is enough to see it. The clock is a frame count from
  the Configuration's `availabilityStartTime`, drop-frame at 30000/1001 and 60000/1001, so two nodes
  filling the same position agree without agreeing about a wall clock; at a whole-number frame rate
  it reads the UTC time of day, and at the ×1001 rates it does not, so do not read it as one. AVC
  carries no such message and cannot be made to; on an AVC channel the `No input HH:MM:SS` overlay
  is the only clock. Once a real encoder has joined an HEVC channel, the slate is flat grey with no
  overlay at all, and the SEI is the only clock such a picture carries.

`docs/developer-guide.md` §8.7 has why a Dolby record has to match exactly, why AVC cannot carry the
message, and how to add a committed shape.

### 6.9 Input redundancy: what a failover looks like

Two inputs on one channel, one `role: "active"` and one `role: "standby"`, declaring the same track
names. The standby is **connected and metered for the whole run** rather than dialled when the
active dies, which is the point: a failover is then a decision the node makes in a tick, not a
connection setup an audience waits through. `examples/redundant-inputs.cue` is the configuration with
a commentary on every field.

**What you see when one happens.** One `SourceSwitched` in the log, naming both inputs;
`fluxpackr_input_active` moving two series — the leg taking over to 1, the leg that went away to 0 —
and one `interval.opened` on the timeline, with `fluxpackr_reanchors_total` up by one. The closing
row of the Interval that ended carries `IntervalAnchorBroken`, which is the same reason an encoder
restart gives, because from the grid's point of view it is the same event: a new clock.

Whether the audience sees slate depends on the transport, and it is the same distinction section 6.1
draws. On a datagram transport nothing reports the active's departure, so the switch waits out the
silence first, and usually costs a short filler span. Not always: the switch and the channel's fill
judge the same `lossTimeout` on different clocks, the switch on each unit the standby delivers and
the fill on the channel's own tick, so a failover can switch before any filler opens (#964). On SRT, Enhanced RTMP or CMAF-Ingest the
closed connection is reported and the switch is made on the report, so there is usually no filler
span at all.

**A failover is decided on the whole leg, not per track.** A leg is down when its transport reports
it gone or when nothing at all arrives on it, judged on the channel's own filler thresholds. A leg
that loses its video while its audio keeps arriving, or that goes on delivering corrupt media, is
still delivering, so the channel stays on it: that track fills or degrades exactly as on a channel
with no standby.

**Two things worth planning for.**

- **A re-anchor drops up to a GOP of audio below the new anchor, and slate covers it.** The anchor is
  established on a video IDR and audio needs no such point to resume, so the audio that arrives while
  the anchor is waiting for the next IDR belongs below the new anchor and is dropped. The filler
  writes those positions, so neither track shows a gapped position.
- **A channel that fails over often will cross A18.** The re-anchor alarm counts exactly this, and
  it is meant to: a pair flapping between its legs is a fault upstream, not a feature.

**Two feeds, not one fanned out to two ports.** If both legs carry the same bytes from one encoder,
they return the same timestamps, so a switch continues the anchor already in force and opens **no
Interval at all**. That is a perfectly good deployment — a redundant network path to one encoder —
and it is not redundancy against an encoder failing. Two encoders have two clocks, so a switch is a
genuine re-anchor.

**A switch between legs on one clock is continued by DTS, so a failover on one is seamless.** The
two paths are never in step: a standby a frame ahead has already sent the unit after the active's
last, and one a frame behind sends again a unit the channel already has. The node keeps what the
standby sent while it was not on air for the redundancy window (below). When the standby takes over,
the node forwards what it kept after its own copy of the last unit the channel carried. It then
skips the standby's units that repeat a decode timestamp the channel already carried, up to the
first one that does not. So the unit at the switch is neither lost nor repeated, except in the cases
the next paragraphs and the list below name. A failing active that drops a unit while the standby is
behind can step the timeline back once. A timeline that restarts or wraps across the switch is
forwarded whole, because only an exact repeat is skipped.

Legs count as on one clock when the standby's decode timestamps match the ones the channel carried
exactly, within the redundancy window: the longer of `lossTimeout` and the silence threshold
(section 6.1), plus that threshold. That is 10 s on a channel with a CMAF-Ingest input and 5 s on
any other, on a 2 s grid at the defaults (#920). At the default `lossTimeout` (2·`d`, below
the threshold), a channel with an hls-pull input holds twice its silence threshold, 2·(`d`/2 + 2·k·`d`):
10 s at k = 1, 26 s for a 6 s source on a 2 s grid (section 6.1). `hysteresis` is not a term, so a switch it delays
past the window re-anchors. A pair of encoders genlocked to one timeline
matches. So does a pair that stamps decode times by frame count from the same start and was started
within the redundancy window of each other. Both are continued like a single encoder rather than
re-anchored: until the new leg's next IDR, a player decodes its pictures against the old leg's. If
such a pair describes its video with different parameter sets, a switch opens a new Configuration.
Then nothing the leg taking over sent before the switch is forwarded. Its repeats are skipped, but
never a video IDR, because the new Configuration starts on it. So the switch can lose the units
between the two legs' positions, as before #763. Encoders whose timestamps never meet are
re-anchored, as before.

A switch-back starts at the active's IDR (below), and nothing the active sent on its video tracks
before the IDR goes on air. When both legs carry the same parameter sets, its audio is continued
like a failover's. Units that repeat what is already on air are still skipped. That includes the
IDR when the channel already has its instant and the active carries the same parameter sets. So
with the standby behind, a switch-back can still miss the video the standby had not yet sent when
the active's IDR arrived: at most the units between the two legs' positions. On a datagram
transport, a failover still waits out the silence first, as above.

**What a switch costs, by the shape of the pair.** The node tells the shapes apart by two tests:
do the legs' decode timestamps match exactly, within the redundancy window, and do they carry equal
parameter sets? Timestamps that match are continued; timestamps that never meet are re-anchored.

- **One encoder, its bytes carried to both legs over two paths** (#763). The guarantee above holds:
  the unit at the switch is neither lost nor repeated, and the pictures are the same ones, so there
  is no drift. It has exceptions. On a datagram transport a failover waits out the silence first. A
  failing active that drops a unit while the standby is behind can step the timeline back once. With
  the standby behind, a switch-back misses the video units before the returning leg's IDR that it
  had not sent, and replays the audio (#825, #763).
- **Two encoders whose timestamps do not meet**, such as free-running encoders: a re-anchor, one
  Interval, at the switch.
- **Two encoders whose timestamps match** (genlocked to one timeline, or stamping by frame count
  from one start and started within the redundancy window of each other), **with identical parameter
  sets**: continued, not re-anchored (#763). Their pictures differ, so a failover publishes frames
  predicted from the other encoder's pictures until the new leg's next IDR. How visible that is
  depends on how far apart the two encoders' pictures are: from not at all for two encoders on one
  capture, to plainly broken blocks for two whose captures are a frame apart (measured in
  [`internal/midgop-switch-2026-10-05.md`](internal/midgop-switch-2026-10-05.md), #718). The
  decoder stays silent and nothing is recorded, so the node cannot see it. As above, a datagram
  failover waits out the silence first. A switch-back opens on the active's IDR (#825), so it does
  not show this.
- **The same two encoders with differing parameter sets**: the switch opens a new Configuration
  (#763), and the position at the switch can be lost on a failover (a switch-back opens on the IDR).
  As above, a datagram failover waits out the silence first. A reconfiguring track whose first video
  unit is not a sync sample has that lost position recorded missing, so `EXT-X-GAP` in HLS and
  absent from DASH (#719). So does a track whose first unit under a new Configuration lands past the
  Configuration's handover: the positions before it are recorded missing (`EXT-X-GAP` in HLS, absent
  from `timeline.mpd`), not listed bare (#859). On a resume, positions the store already holds for
  the track are never marked. On a takeover that reconfigures, audio can start up to the lag between
  the two legs after video (one frame, 40 ms, in the review's rig).

**`switchBack` decides whether the channel returns.** Under `"preferred"` it returns to the active
once that leg has delivered for the filler hysteresis window; under `"manual"`, the default, it
stays on the standby until an operator restarts the channel. No endpoint or field moves a running
channel back. A restart builds the group again and starts it on the active, and any of three things
restarts a channel: `DELETE` then `PUT` of it through the API, an edit to any of its fields other
than the live ones, `window`, `hlsWindow`, `periodPolicy` and `schedule` (which a reload applies in place), or a
node restart. Restart it once the active's encoder is delivering again. On the eRTMP, SRT and CMAF-Ingest doors the restart also
disconnects the encoders, which have to reconnect (section 7, "A restart disconnects a door's
encoder"). A standby that itself dies returns the channel to a healthy
active under either policy.

**A switch-back is made on the active's next IDR; a failover is made at once.** Once the active has
delivered for the hysteresis window, the standby keeps carrying the channel until the active
delivers a video random-access unit (an IDR) on any of its video tracks, and the channel switches on
that unit. So the returning leg's first published picture is one a player can decode, and it carries
the leg's parameter sets. For an encoder that sends IDRs normally, the wait is about one of the
active's GOPs, with the standby on air throughout. While a switch-back waits, the active's input
reads as up and the channel stays on the standby: `fluxpackr_input_active` names the standby. A
channel that stays on its standby while its active is up is waiting for the active's video IDR,
which an active whose video has stalled while its audio flows never sends. `SourceSwitched` and
`fluxpackr_input_active` move once, at that unit, not when the active was first believed back. If
the active drops its connection or goes quiet before its IDR arrives, nothing switches: the standby
keeps the channel, and the active has to deliver for the whole window again. A pair with no video
track switches back as soon as the active is believed. A CMAF-Ingest active's fragments each start
on an IDR, so its return lands on the fragment it is believed on, or the next one to arrive. A
failover — the active lost, or a standby lost while the active is healthy — does not wait: the leg
being left has stopped, so there is nothing to keep on air.

**At a channel's start, the active gets one loss timeout.** A standby that has never delivered is
never switched to. Until the active has delivered once since the channel started, a standby takes
the channel only after it has delivered for a full `lossTimeout` with the active silent. That span
starts at the later of the channel's start and the standby's first unit, and it is not shortened by
anything the active's transport reports in between. So a standby whose encoder comes up first does
not take the channel while the active's is still starting, even when both encoders reach the node
late and the standby is a moment ahead. An active whose first connection fails does not move the
channel early. And a channel started or restarted while its active is down comes up on its standby
about one `lossTimeout` after the standby's first unit. Once the active has delivered, a failover
follows the rules above.

## 7. Operating it

| Port | Purpose | Endpoints |
|---|---|---|
| `:8080` (control) | operators only; `/healthz` and `/readyz`'s status to anyone (the `/readyz` reason needs the token) | `/healthz`, `/readyz`, `/metrics`, `/api/streams`, `/api/config`, `POST /api/config/validate`, `PUT /api/config`, `PUT\|DELETE /api/config/channels/{id}`, `PUT\|DELETE /api/config/templates/{id}`, `/` (the UI), `/ui.css`, `/preview.jpg`, `POST /config/channels/{id}`, `POST /config/templates/{id}` (the UI's own forms) |
| `:8081` (public) | players/CDN only | `/channels/{ch}/hls/index.m3u8`, `/channels/{ch}/hls/{track}.m3u8`, `/channels/{ch}/dash/manifest.mpd`, `/channels/{ch}/dash/timeline.mpd`, `/channels/{ch}/{configID}/{track}/init-{v}.mp4`, `…/{number}.m4s`, `…/time/{time}.m4s`, `…/{number}.jpg` |

**Compression on the public port is negotiated, and only for the documents.** A player or CDN that
sends `Accept-Encoding: gzip` gets the MPD, the timeline MPD, the multivariant playlist and every
media playlist back `Content-Encoding: gzip`; one that sends nothing, or `gzip;q=0`, gets the same
bytes uncompressed. All four documents carry `Vary: Accept-Encoding` either way. Init and media
segments are **never** compressed: they are already compressed, and an encoded segment is no longer
byte-addressable, which would break range requests and defeat CDN range caching. If you put a
reverse proxy or a CDN in front of the origin, configure it the same way: compress by content type,
never by listener.

```sh
curl -sD- -o /dev/null -H 'Accept-Encoding: gzip' \
  localhost:8081/channels/demo/hls/index.m3u8          # Content-Encoding: gzip
curl -sD- -o /dev/null -H 'Accept-Encoding: gzip' \
  localhost:8081/channels/demo/1/v720/init-1.mp4       # no Content-Encoding, by design
```

**Every delivery URL answers `HEAD` as well as `GET`**, which is what a CDN and Apple's validator use
for freshness checks, cache revalidation and content-type probes. The headers are the ones the `GET`
would send, including the compressed `Content-Length` when gzip was negotiated. One asymmetry is not
a defect: a `HEAD` on a media segment carries no `Content-Length`, exactly as its `GET` does not,
because a segment is streamed while it is still being written. Init segments and all four manifests
do carry a length.

**No error from the public port may be cached.** Every 400, 404, 405 and 500 the origin answers,
an unmatched path included, carries `Cache-Control: no-store`, because every one of them is transient:
a segment not complete yet, a manifest with nothing to list yet, a Configuration not opened yet. A
CDN that applies its own negative-caching default to an answer without the header (CloudFront keeps
a 404 for 10 s) would otherwise serve that answer to every viewer behind it after the resource
exists. Successful answers are unchanged: media segments `public, max-age=3600`, init segments and
manifests `no-cache` (#571).

**The five mutating API routes are transactions**, and every one of them requires `If-Match`. Take
the `ETag` off `GET /api/config`, send it back, and the node either applies the whole document or
refuses it entirely: a document that does not validate reaches neither the file nor the running
channels, and the response body is the per-channel plan — which channels restart, which update, and
which were not touched. A stale `If-Match` is a 412 carrying the current tag, so an operator who
lost a race retries rather than overwrites. An applied answer, and the dry run's, may also carry
`warnings`, in the same shape as a refusal's `errors` — a field's path and a message, never a value.
Each names something the edit left as the running generation had it that the next start will
refuse: a secret reference that cannot be read any more (#648), or two eRTMP inputs on one app whose
keys were rotated into one value (#733). One more names an input whose live session the generation
ends because its key was rotated, `key rotated, session closed`; the dry run, which closes nothing,
says `key rotated: applying this would close the session` (#781). A window the node's tier cannot
hold is a warning too, judged against the tier the node started with: a window a RAM-only node has to
hold in RAM (`channels.<id>.window`), or windows the spill quota is smaller than (`node.segdirQuota`).
Beside the warnings, `takes_effect_on_restart` names each field the edit sets differently from what
the node started with that only a restart applies. `GET /api/config` returns the running
generation's `warnings` and `takes_effect_on_restart`, however the generation arrived — a
transaction, a form save or a `SIGHUP` — and the operator page shows both in a banner, until a
generation applied without any replaces them (#671, #775). The dry run answers both for its
candidate, and no plan.

**A restart disconnects a door's encoder.** A channel the plan restarts is stopped and its successor
started in the same reapply, within milliseconds, and so is a channel restarted any other way: a
`DELETE` then `PUT`, its supervisor restarting it after a failure, or the restart that puts a
`switchBack: "manual"` channel back on its active. (A node restart ends every connection with the
process; the fields only it applies are the ones `takes_effect_on_restart` names.) The successor
takes the channel's route over, so the encoder's return is admitted with nothing refused, but not
its connection: on the eRTMP door the stop hangs up the publisher, on the SRT door (listener mode)
it closes the connection, and on the CMAF-Ingest door it answers the POST in flight with
`Connection: close`. The encoder has to reconnect, and on CMAF-Ingest send its header again. UDP and
RTP senders are not affected: the successor binds beside the closing socket and the sender never
notices. An input key rotated on reload ends the session the same way, on that input alone, whether
or not the channel restarts (#781, section 5 above). With an encoder that reconnects at once, a
viewer sees one held picture until the new Interval opens, 2.2 to 2.8 s after the restart on eRTMP
and 0.5 to 2.4 s on SRT, against 0.3 to 2.2 s on UDP and RTP. That Interval is published as a
re-anchor (one `EXT-X-DISCONTINUITY`, and a Period under `periodPolicy: "interval"`) only when its
timing map moved. An encoder that reconnects with a restarted timeline moves it. A UDP or RTP sender
that ran on through the restart, across a 33-bit PTS rollover included, keeps the map, and is not
marked, unless its first keyframe after it lands off that map (#1076). On CMAF-Ingest the held picture is
followed by one or two `EXT-X-GAP` positions, and the new Interval opens 2.5 to 6.9 s after the
restart. These are a sample, five runs of each door and sender: #730's probe and four runs of #792's
lane. ffmpeg, `gst-launch-1.0` and `tsp` do not reconnect by themselves: run them under something
that restarts them. Without a reconnect the channel does not recover by itself: one that declares
its format serves slate until the encoder is back, and one that does not fails at its start deadline
(section 3), five segments after the restart (`docs/runbook.md` A1, A14). An SRT input in caller
mode, where the node dials the encoder, is not measured (#919). (#792)

**Which file gets written.** A node's configuration is a precedence chain — built-in defaults, then
whatever files and flags you gave it — and a transaction has to write exactly one of them. The rule
is: if the chain holds **one** file, that file is the writable one; if it holds several, exactly one
must be marked writable. None marked, or two, and the node refuses to write at all and names the
files — `this node has no configuration document it may write`, with the reason. The document that
is written back is **your own CUE**, not the effective rendering — your comments, your templates and
your field order survive an edit made through the API or the page — and the write is atomic: a temp
file in the same directory, then a rename.

**Which file the dry run replaces.** `POST /api/config/validate` writes nothing, so it does not need
a writable file: it loads the chain a `SIGHUP` loads with the posted document in one file's place, and
answers with that file under `replaced`, then `valid`, the `errors` the reload would log, or the
`warnings`. Without a parameter the document takes the file a transaction would write by the rule
above, whether or not the node may write it: the one file, which on a ConfigMap node is the symlink
`-config` names, or the one marked. `?source=<path>` names the file
instead, spelled as the chain names it, and a path the chain does not load is 400. `fluxpackr serve`
loads at most one file, its `-config`, so a chain of several files with none marked arises only for
a node built in code; on one, a dry run without `?source=` is 400 listing the files to choose from
(#778).

**The UI edits too**, through the same transaction. Open a channel, follow *edit*, and what is in
the textarea is the operator's own CUE — the channel's declaration as the file holds it, so a channel
built from a template still says so and the template is editable in its own right. The save is
refused whole exactly as the API's is, and the form is redrawn with the errors beside it and nothing
written. The delete is a button and never a link, because a link preloader would delete a channel.

**Opening the UI.** Everything on `:8080` except `/healthz`, and `/readyz`'s status, needs the
bearer token when one is configured, and that includes the UI page, its stylesheet, its thumbnails and its forms. A browser
cannot supply a bearer token on its own — there is no login page and no `?token=` — so either bind
the control listener to loopback with no token and reach it directly or over a port-forward, which
is the default, or put a proxy in front that authenticates you and sets the `Authorization` header.
The 401 you get otherwise says so. `docs/runbook.md` section 10 is the full posture.

**What the input looks like before it costs a position.** `/metrics` carries the shape of each video
track's timestamps, measured and never acted on. `fluxpackr_ingest_pts_residual_seconds{track,side}`
is a histogram of how far each frame sits from the nearest slot on the frame lattice, early or late,
with bucket edges at 0.5, 1, 2, 5, 10, 20 and 40 ms. A clean feed fills the first bucket of `side="late"`, and a
feed stamped on a millisecond clock fills the 1 ms one. `fluxpackr_ingest_frame_noise_seconds{track}`
is the noise σ of those distances from frame to frame. When three times it reaches half a frame, the
node logs a WARN that it can no longer tell jitter on that track from a jump, and another when it
falls back. `fluxpackr_ingest_jumps_within_noise_total{track}` counts the jumps the node judged that
this noise would have explained. `fluxpackr_output_identity_violations_total{track,identity}` counts
positions written with a tfdt or an EXTINF that does not add up and no timeline row saying why; it
stays at zero. The runbook's [Reading the input's shape](runbook.md#reading-the-inputs-shape)
gives the line to read each one at, per frame rate.

### What `/api/streams` says about each input

Every channel's entry carries an `inputs` block, one entry per input the channel **declares** — not
one per input that happens to be delivering. Each entry says what the input is, and, on the
transports that meter arrival, what is arriving on it:

```json
{ "name": "main", "transport": "srt", "endpoint": "srt://srt-in/main", "timeline_inherited": false,
  "srt_latency_ms": 120, "bits_per_second": 3090947.6, "datagrams_per_second": 310.9,
  "observed_at": "2026-09-17T14:39:29Z", "stale": false }
```

- **`endpoint`** is where the input is read from: the **routing key** on the three transports whose
  listener belongs to the node — an SRT `streamid`, an eRTMP `app`, a CMAF-Ingest path — and the
  socket address on UDP and RTP. It is the string to compare against what your encoder is pointed
  at, and it **never carries a credential**: an SRT passphrase and an eRTMP stream key are secret
  references the node resolves for the door.
- **`timeline_inherited`** is the **channel's anchor** and not the input's transport. It is true
  exactly when the channel declares `anchorSource: "cmaf-ingest-tfdt"`; a CMAF-Ingest input on a
  channel that declares no `anchorSource` reads **false** and estimates its grid like any other. The
  two behave differently under a restarted encoder — the 60 s plausibility clamp is off entirely on
  the inherited anchor (runbook [A16](runbook.md#a16-ingest-clock-skew)) — so this is the field to
  read before deciding whether a timestamp problem is yours or your encoder's.
- **`srt_latency_ms`** is the TSBPD delay the input's most recent SRT connection **negotiated**, in
  either mode. It can be higher than the `latency` you configured, and it is the number that adds to
  latency to air. It is absent on every other transport and before an SRT input's first connection,
  and it keeps its value across a disconnect until the next connection replaces it.
- **The four arrival fields are absent on eRTMP and CMAF-Ingest**: those two doors deliver access
  units rather than datagrams, so there is nothing to count, and a live input on one of them has its
  liveness read from the channel's `freshness_seconds` and `state`. A rate of zero means the
  opposite — a metered input that has stopped delivering — and that case is flagged by `stale`.

The block is there before the first byte and after the last one, because it is built from the
declaration: a channel that is `failed` because its encoder never arrived still names the address it
was waiting on, and so does one that was `rejected` at admission. The detail page on `/` renders the
same three columns beside the rates.

### TLS: three modes, and the first one is no TLS

**Four of the node's five listeners can terminate TLS, and they choose independently** — a `tls`
block hangs off the listener, not off the node: the control and public listeners, and the Enhanced
RTMP and CMAF-Ingest doors. The SRT door is the exception and is refused at load: SRT carries its
own encryption, negotiated in the handshake from `passphraseRef`. The absence of the block is the
first mode, plaintext, which for a delivery origin behind a CDN is usually the right answer.
`mode: "static"` loads a `cert` path and a `keyRef` for a certificate the deployment already manages.
`mode: "acme"` obtains and renews its own, and needs `domains`, `email` and `storage` — the loader
refuses a document missing any of them. **What a rotation costs:** a `static` certificate is loaded
once, at bind, so rotating it is a restart, and so is any other listener edit that only a restart
applies. Each one drains every channel on the node and starts it again with an empty ring. That is
accepted until Milestone HA provides a second node to drain onto (#549); when to rotate is
[runbook A24](runbook.md#a24-certificate-close-to-expiry).

```cue
listeners: control: {
    host: "0.0.0.0"
    port: 8080
    auth: {mode: "bearer", tokenRef: {env: "FLUXPACKR_CONTROL_TOKEN"}}
    tls: {
        mode:    "static"
        cert:    "/etc/fluxpackr/tls/fullchain.pem"
        keyRef: {file: "/etc/fluxpackr/tls/privkey.pem"}
    }
}
```

The certificate path is a path because a certificate is not a secret; the key is a `#SecretRef`, the
same shape as the bearer token, so it is never a literal in the document. **And TLS does not make the
token optional:** TLS says who may *see* the traffic, `auth` says who may *send* it, so the startup
refusal for a non-loopback bind with no token is unchanged by a `tls` block. `docs/runbook.md`
[section 10](runbook.md#10-security-posture) is the full posture: what each mode is for, why `email`
and `storage` are refused rather than defaulted, the ACME fields for a node behind a port forward or
a private CA, and the two certificate metrics to alert on.

### How many channels a node takes

Two numbers, both on `node`, and a channel has to pass both:

```cue
node: {
    maxChannels: 50   // the default
    maxUnits:    700  // the default
}
```

`maxChannels` counts. `maxUnits` prices, because channels are not uniform — a four-rung HDR ladder
behind three inputs is one channel exactly as a single-track SD channel is. Each channel is weighed
from its declaration alone: a floor per channel, a term per track bucketed by the bandwidth it
declares, a term per input bucketed by transport, and one unit for `thumbnails: true`,
measured by #485 and priced like an input term. The weight table is in `docs/runbook.md` section
9 and is generated from the constants, so it cannot drift from them.

A channel that does not fit is **refused, not admitted and left to degrade**, and the refusal says
which gate it hit — `at_capacity` when the slots are full, `over_budget` when there is a slot free
and not enough budget. `over_budget` carries its arithmetic: what this channel weighs, what is
already used, and the ceiling. The rest of the node keeps serving; nothing running is disturbed.

The defaults are sized so that a node of **reference channels** — one HD video rendition, one audio
track, one UDP input, fourteen units — reaches both gates at the same channel. A node of heavier
channels reaches the budget first, which is the point. Watch `fluxpackr_node_units_used` against
`fluxpackr_node_units_budget` — the budget gauge is read from the live configuration at scrape time,
so it follows a SIGHUP — and the runbook argues when to raise which gate.

The budget does not price memory, and one cost it misses is a redundant pair's (§6.9). While both
legs are healthy, the arbiter keeps what the standby sent from its copy of the channel's last unit
on, which is one or two of the standby's fragments, and never longer than max(`lossTimeout`,
silence) + silence: at the defaults 5·`segmentDuration` on a CMAF-Ingest pair, whose door is
segment-granular, and 2.5·`segmentDuration` on a TS, SRT or RTMP pair. On CMAF-Ingest its copies
keep their whole fragment buffers alive. A CMAF-Ingest pair at 1.2 Mbps on a 10 s grid, fed 2 s
fragments, held 18.5 to 21.4 MB in use against 17.2 to 22.9 MB for the same channel with no
standby, and 26.6 to 28.4 MB before this bound (heap profile, three samples each): within the
control's spread. An encoder that sends one fragment per segment holds up to two segments of the
standby's bitrate (derived, not measured). A pair whose legs' timestamps never match, two encoders
on two clocks, still holds the whole window. On CMAF-Ingest that is roughly the standby's bitrate
× 5·d ÷ 8 plus about a third for read slack, about 50 MB at 6 Mbps on a 10 s grid (extrapolated);
a TS, SRT or RTMP pair holds about half of it. Allow for it before putting many high-bitrate
two-encoder pairs on a long grid (#969).

The metrics to alert on, in order of usefulness:

- `fluxpackr_segment_freshness_seconds` — seconds since each track completed a segment. **This is
  the liveness signal**; request histograms stay green while a channel is silently dead (runbook A5).
- `fluxpackr_channel_state` — the per-channel content state (`LIVE`/`FILLER`/`DEGRADED`/`STOPPED`),
  plus `fluxpackr_channel_state_time_seconds` for time-in-state (runbook A1, A4).
- `fluxpackr_segments_filled_total`, `fluxpackr_filler_max_duration_exceeded` — the filler pair:
  which track is on slate, and whether the channel has been on slate long enough to call it dead
  (runbook A1 to A3).
- `fluxpackr_segments_missed_deadline_total` — only the positions the filler could not cover; through
  an ordinary outage it moves by one per track and then stays flat, so it is not an outage signal on
  its own (runbook [A6](runbook.md#a6-unfillable-deadline-misses)).
- `fluxpackr_track_missing` — per-track input presence; the ladder's early warning (runbook A2).
- `fluxpackr_reanchors_total`, `fluxpackr_pts_implausible_total` — upstream encoder health (runbook
  A18, A8).
- `fluxpackr_units_unanchorable_total` — media this node could not anchor although the timestamps
  agree with each other: on a video track, a ladder leg off the reference video's clock, so look at
  that encoder; on audio, a defect here (runbook A26).
- `fluxpackr_spill_resident_bytes`, `fluxpackr_time_shift_depth_seconds` — the DVR tier (runbook
  A11, A12).

## 8. Restarting a node: what survives, what does not

Section 1 claims restarts are free. That claim is true and it is also narrower than it sounds. **The
grid survives a restart because it was never stored** — `availabilityStartTime` is the Unix epoch and
segment `N` covers `[d·N, d·(N+1))`, so a restarted node recomputes the number it should be
publishing and continues the sequence the process before it was serving. **The DVR window does not,
unless `node.segdir` gave it somewhere to live.** Those are two independent facts, and configuring
`segdir` changes the second and not the first.

What that leaves an operator to decide:

- **Without `segdir`**, both manifests come back at the live edge and refill at one segment per `d`,
  so the advertised depth is thin for one window's worth of time, and a URL a player held from before
  the restart answers 404 — the bytes were in the ring.
- **With `segdir`, on a deploy that did not edit the declaration**, the channel resumes its namespace:
  the same URLs serve the identical bytes, and the manifests come back listing the window the volume
  holds with the seconds the process was down marked as a gap behind the live edge.
- **Edit the declaration across the deploy** — `segmentDuration`, the track set, a codec — and the
  channel mints a namespace of its own instead: a window that refills from the live edge, and the
  previous run's bytes playable only by a client already holding the old init.
- **A client at the live edge sees one of two things**, decided entirely by its own retry policy: a
  stall of roughly the restart plus one segment if it keeps asking, or a dead player needing a page
  reload if it does not. Safari's native HLS engine retries and resumes; hls.js and dash.js at their
  defaults conclude the rendition is gone. The retry is the client's obligation, and `hack/player`'s
  page does not meet it. A manifest requested after the new Configuration opens but before its first
  segment completes is held until that segment exists — at most 1.5·`d` + 0.5 s — so a player that
  loads in that window starts normally instead of failing on an empty document; a CDN in front needs
  an origin read timeout longer than that hold.

A filesystem that checksums its data (ZFS, btrfs) turns silent damage to a spill pack into a read
error. The node counts that read in `fluxpackr_spill_read_failures_total` and names the pack in a
WARN (`docs/runbook.md` section 7 says what the counter does not see).

So if viewers seek — a DVR product, a catch-up product, anything where the scrubber is part of the
offer — configure `node.segdir` with a `segdirQuota` the volume can actually hold **before** the
deploy, not during it, because the window that survives a restart is the window the previous run
already committed. Drain one node at a time either way, and drain it rather than killing it:
`docs/runbook.md` [section 13](runbook.md#13-draining-a-node) is what a drain does, what it seals and
how to size `drainTimeout` for it. `docs/developer-guide.md` §8.8 to §8.11 are the mechanism — the
namespace floor on the volume, the `.configuration` record, what each manifest can say about the
hole, and which of it changes under HA.
