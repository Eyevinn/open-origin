# fluxpackr — User Guide

*Written against Milestone 1, 2026-08-31; section 6 and the filler notes through the rest of the
document added for the M2 slate-resilience epic, 2026-09-02, and revised on 2026-09-06 after that
epic merged with its verification record. Assumes no prior knowledge of the project.*

fluxpackr is a live video **origin packager**: a single Go binary that takes a live video feed from
an encoder (MPEG-2 TS over UDP, RTP or SRT, Enhanced RTMP, or DASH-IF CMAF-Ingest; section 2) and
serves it to players as **DASH and HLS** — the two streaming formats browsers, phones, and TVs
actually play. You point an encoder at it, and it gives you URLs a video player can open.

On this branch, that end-to-end path works and has been validated: a real feed in, standards-clean
DASH and HLS out, playing in Chrome (hls.js and dash.js) and Safari, passing Apple's own stream
validator with zero must-fix findings, and surviving a two-hour soak with flat memory. Since
Milestone 2 the channel also stays on air when the feed does not: an input that stops
is replaced by generated slate on the same grid, and a channel that declares its format can go on
air before its first packet arrives (section 6).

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
that breaks this contract is refused by name at startup, not silently packaged wrong.

The full vocabulary (Configuration, Interval, filler span, timing anchor…) lives in `CONTEXT.md` at
the repository root. You do not need it for the quickstart; you will want it before reading logs.

## 2. What works today, and what does not

Milestone 1 built the "end-to-end pipe", M2 made the channel stay on air, and M3 added the ways in.
Inside that scope, the pipeline is real and verified.

**Works now:**

- Ingest, six ways in. **MPEG-2 TS over UDP unicast, UDP multicast and RTP**, where the channel
  owns the port; and **SRT, Enhanced RTMP v2 and DASH-IF CMAF-Ingest**, where the *node* owns one
  door and the channel is chosen by what the connection presents — a `streamid`, an app plus stream
  key, a URL path. What that changes for an operator, per transport:
  - **SRT** runs in either direction. `mode: "listener"` binds `listeners.srt` and routes by
    `streamid`, matched exactly; `mode: "caller"` dials a peer from this node. Its passphrase is the
    admission rule the protocol actually has — refusing a connection and encrypting it are the same
    act — so a door with none admits unencrypted connections. A disconnect is a *fact* here rather
    than an inference, so an outage opens filler in tens of milliseconds instead of a full
    `lossTimeout`; section 6.1 has the measurement. Its TSBPD delay — the one number an SRT
    deployment is actually tuned by — is `latency`, and it is the same word on both directions:
    `listeners.srt.latency` for everything arriving at the door, and the input's own
    `address.latency` for a caller dialling out. A listener-mode input has no latency of its own —
    every connection arriving at the door negotiates the door's — so the loader refuses one written
    there. Both default to the protocol's own `120ms`, about four times a typical contribution RTT;
    raise it for a long or lossy path and pay that much more latency to air. The handshake uses the
    larger of the two ends' values, so check the value it agreed on rather than the one you set. It
    is logged once per connection, shown as `srt_latency_ms` on the input in `/api/streams`, and
    exported as `fluxpackr_ingest_srt_latency_seconds`. A caller whose peer rejects it logs the
    reason by name and counts it. The runbook's § 7 says how to read both. A listener input's
    `allowSources` is compared against the peer's address before the connection is admitted; a
    caller accepts nothing, so the loader refuses `allowSources` on one. A second caller on a
    `streamid` whose input already has a connection is refused and counted under
    `reason="republish"`: SRT has no `republish` choice, so the incumbent keeps the input until its
    connection ends, and an encoder restarted without closing its old connection is refused until
    `idleTimeout` below ends that one. **The door ends a
    connection on three clocks.** `listeners.srt.idleTimeout` (`5s`, must be positive) is the
    protocol's peer-idle timeout, reset by *any* packet, keepalives included, so it ends a peer that
    froze or whose path went. `readHeaderTimeout` (`10s`) bounds the wait for an admitted
    connection's first payload, and `readTimeout` (`30s`, `"0s"` switches it off) the gap between
    payloads after that. The last one is what ends an encoder whose capture has stalled while its
    SRT stack keeps sending control packets: peer-idle never fires on that one. `writeTimeout` must
    stay `"0s"`, because the door writes nothing to a peer, and any other value is refused.
  - **Enhanced RTMP v2** routes by (`app`, stream key) and counts in **milliseconds**, which is the
    one thing to know before pointing a 29.97 fps encoder at it: a 30000/1001 source steps 33 and 34
    ms alternately, so the grid rate is fitted over a window rather than read off two steps. An
    input may leave out its own `streamKeyRef` when `listeners.rtmp.streamKeyRef` sets one key for
    the whole door; an input with neither is refused at load. AV1 and VP9 are refused by name at
    this door, as `unsupported-codec`: at connect when the publisher lists its codecs in
    `fourCcList`, and otherwise on air once its sequence headers arrive — ffmpeg publishing over
    flv declares none, so its publish is refused on air. **E-AC-3 cannot arrive here at all**: the
    RTMP library this build uses carries AC-3 and no E-AC-3, so contribute E-AC-3 over SRT, UDP, RTP
    or CMAF-Ingest. **One video and one audio stream per publish**: Enhanced RTMP multitrack is not
    built, and a publish offering a second stream of either kind is dropped and counted under
    `reason="tracks"`. A second publisher with
    the same key is refused by default (`republish: "refuse"` on the input), so a stolen key cannot
    take a live channel off air; `republish: "replace"` hands the channel to the newcomer, for
    switching encoders by hand. A publisher that stops sending without disconnecting — an encoder
    wedged on a full disk, a stalled capture card — is let go after `listeners.rtmp.idleTimeout`,
    `5s` by default and re-armed on every message the node reads; that is what turns a frozen
    encoder into a reported loss instead of a silence the channel has to starve through, and it is
    what gives the connection slot back. Set it to `0s` to switch the clock off, and raise it on an
    uplink that stalls for seconds at a time. `idleTimeout` is this door's read deadline, so
    `readTimeout` must stay `"0s"` and any other value is refused. `readHeaderTimeout` (`10s`)
    bounds connect, publish and the routing decision together, and `writeTimeout` (`"0s"`, off)
    bounds each write once the publish is on air — the door's acknowledgements, which a publisher
    that has stopped reading never takes.
  - **DASH-IF CMAF-Ingest** Interface 1 receives CMAF fragments as chunked POSTs on a URL path,
    matched as a prefix. It is the one transport that carries its own timeline, so
    `anchorSource: "cmaf-ingest-tfdt"` builds the grid from the fragments' `tfdt` — which is what
    lets two nodes fed the same bytes produce the same segment boundaries. That anchor costs a
    declaration — the whole media format, or the loader refuses the channel — and it costs one more
    thing that is easy to miss: **`segmentDuration` has to be a whole multiple of the encoder's
    fragment duration.** A fragment's position *is* its `tfdt` over `d`, so a boundary that is not a
    multiple of `d` is not on the grid, and the door refuses it `off-grid` with a 400 and the
    arithmetic in the log line. Two-second fragments into a four-second grid means every second
    fragment refused. On this anchor each video segment's first picture is presented at its grid
    start, so an encoder that gives its IDR a positive composition offset (B-frames) without an
    edit list has its video shown that much earlier against its audio. The door logs one warning
    naming the offset in milliseconds; turn on the encoder's edit list (`elst`) to keep its A/V sync.
    **The anchor also bounds how late the encoder may deliver: about 2·`d`.** The arrival anchors
    absorb an encoder's delivery delay, and this one cannot, because the position *is* the `tfdt`.
    The packager gives a position up 2·`d` after it ends, so an encoder whose fragments arrive more
    than 2·`d` after their `tfdt` loses every audio position for as long as it runs. That encoder
    has heavy lookahead or a clock a few seconds off. Each audio position is closed short at the
    deadline, and its real frames are then refused (runbook A7). Every video position gets a
    `missing` row. The door logs one warning per input naming the lag and the bound in
    milliseconds, and the fix is on the encoder: its clock or its latency must come within the bound.
    **A track label (`labl`) is read and logged, never applied.** The track's `name` in your document
    is in every segment URL and store key, so a label off the wire cannot rename it, and no manifest
    carries the label either.
    **Video samples must carry 4-byte NAL unit lengths** (`lengthSizeMinusOne` 3 in the `avcC` or
    `hvcC`), which is what every encoder measured here writes: ffmpeg, GPAC and cmafposter. The door
    passes samples through as they arrive and the packager declares 4-byte lengths, so a CMAF header
    declaring 1 or 2 bytes — conformant to ISO/IEC 14496-15, but not packageable here — is refused
    with a 415 under `reason="init-unpackageable"`, and the log line names the box and the size.
    The fix is on the encoder: set it to write 4-byte NAL unit lengths.
    **The door's admission rule is `listeners.cmafIngest.auth`, in one of three modes.** `"bearer"`
    compares each request's `Authorization: Bearer` token, and `"basic"` its `user:password`, with
    the value `credentialRef` points at: `{env: "VARIABLE"}` or `{file: "/path/to/secret"}`, read
    once when the door binds. A request without the credential is answered 401 and counted under
    `reason="unauthorized"`. `"none"`, the default, admits every request, so the loader accepts it
    only on a door whose `host` is a loopback address or `localhost`, the rule the control listener
    starts under. An empty host binds every interface and any other name is not resolved, so a door
    on either with `"none"` is refused at load, naming `listeners.cmafIngest.auth.mode`.
  All three doors are behind one shared limiter — connections per door, connection attempts per
  source per minute, bytes per second per connection — every bound off until you set it and every
  refusal counted. **A door counts every attempt, your own encoder's included, and refuses a source
  that reconnects too often**: the handshake is what `attemptsPerMinute` protects and a friendly one
  costs this node exactly what a hostile one does, so an encoder flapping its connection is refused
  like anything else — the intended outcome, not a defect. On CMAF-Ingest an attempt is a source
  *turning up* and not each request it then makes, because that door takes one request per track
  and, on the normative shape, one per fragment; a peer already publishing into a publishing point
  is not charged again for the rest of what it sends there (#249). That exemption is as narrow as
  it sounds: it needs the same peer address **and** the same publishing point **and** an accepted
  credential, so a second client behind the same NAT gets nothing from it unless it is already
  being served on that publishing point itself (#250). Size the bound above what your own
  encoders do when they are having a bad day; a source that is being refused stays refused until its
  oldest admitted attempt is a minute old. `examples/contribution-doors.cue` is the three of them
  side by side. **An SRT input in `mode: "caller"` is outside the limiter**: the node dials that
  connection rather than admitting it at the door, so no connection count and no byte bound applies
  to it.
  **A UDP or RTP input has no door, so it has no limiter either**, and on a unicast address it has
  no source filter: `allowSources` and `interface` are the two arguments of a multicast join, and
  the loader refuses both on a unicast `host`. Anyone who can reach a unicast port can feed it, so
  protect it with the network's ACL.
  Input parsing is fuzzed and hardened on every path — a corrupted feed logs and degrades, it never
  crashes the process.
- **Hot/standby input redundancy** on any transport: two inputs on one channel, the standby
  connected and metered continuously, so a failover is a decision rather than a connection setup.
  Section 6.9, and `examples/redundant-inputs.cue`.
- Packaging: chunked CMAF/fMP4 (H.264 video + AAC audio), byte-validated against GPAC as an
  independent oracle, including B-frame/reordered content.
- Delivery: **DASH** (both `$Number$`-template and SegmentTimeline manifests) and **HLS**
  (multivariant + media playlists) from the same segment bytes, on one public HTTP port.
- **Colour signalling.** Every HLS variant states `VIDEO-RANGE`; a video AdaptationSet whose
  bitstream described its colour carries the CICP triplet as `SupplementalProperty` descriptors;
  every video init carries a `colr` box, and an HDR stream's `mdcv` and `clli` beside it. All of it
  is read from the encoder's VUI and none of it is configurable — section 5 says why, and what one
  colour volume per channel means for a ladder.
- **ABR ladders without transcoding**: you feed N pre-encoded renditions of the same piece of content (from
  one encoder), fluxpackr verifies they are aligned and serves them as one ladder.
- **Encoder restart and resolution change mid-stream**: the stream re-anchors or starts a new
  Configuration, and both Chrome players and Safari play through it without a fatal error. This is
  the milestone's headline success criterion, and it is measured, not assumed.
- **Time-shift/DVR**: a configurable window, backed by a RAM ring that spills to local disk, with
  seek-back past the RAM ring served from the spill tier.
- Operations: config validation, live reload (SIGHUP) and **editing the configuration over the API or
  the operator page**, graceful drain (SIGTERM), health/readiness
  endpoints, and ~20 Prometheus metric families including the one that actually tells you a channel
  is alive (`fluxpackr_segment_freshness_seconds`).
- **Slate/filler.** An input that stops is stood in for by generated slate on the same grid, under
  the same init segment, so the channel keeps publishing and the player does not re-initialise.
  **AVC or HEVC video, and AAC or Dolby audio.** AV1 is not filled at all. Dolby is filled only at
  the two shapes a silence frame is committed for; section 6.8 has the matrix and says what a
  refusal looks like. HEVC carries a condition AVC does not: the encoder must have weighted
  prediction off (`weightp=0` on x265, which is **not** ffmpeg's default), or hi265 can code no
  P-skip and the video track is unfillable — section 6.5. Section 6 is the long form.
- **Cold start on slate.** A channel that declares `frameRate`, each video track's `resolution` and
  each audio track's `channels` opens a Configuration from the declaration and serves slate before
  any media arrives; media whose parameter sets match the synthesised ones is then adopted with no
  boundary, and anything else is an ordinary Configuration boundary. Matching means the
  **init-defining fields** agree, not that the parameter-set bytes do — so an encoder that re-emits
  its sets with a different bitrate in the SPS VUI is absorbed. Expect the boundary for video all
  the same, and for a reason a bitrate is not: slate is coded AVC Baseline and x264 defaults to
  High, which is a different codec string, which is init-defining. Section 6.5 has the measurement.
  `examples/cold-start.cue` is the one example meant to be run with no feed at all, and
  `examples/cold-start-hevc.cue` is its HEVC sibling — with one caveat that belongs on this page
  rather than in section 6.5 alone: an HEVC channel joined by an encoder at ffmpeg's default
  settings is **unfillable from that moment on**, and the feed command needs `weightp=0`.
  Section 6.5.
- **A broken GOP publishes something valid.** A segment whose media stopped short is published
  short, padded with the last picture, or spliced with slate, as `filler.gopPolicy` says, and the
  choice is recorded on the timeline as `segment.concealed`. Section 6.7.

**Not yet built (later milestones):**

- **No AV1 slate.** A channel whose Configuration is AV1 is not filled at all — it reports
  `DEGRADED` through the outage and every video position is marked `EXT-X-GAP`. The generator
  refuses the codec by name rather than producing something the live init cannot decode, and it
  waits on an encoder with a tagged release (GEN-9): `hiav1` was re-verified unpublished on
  2026-09-09, so AV1 slate was deferred past M3 and the ffmpeg-subprocess fallback that was to
  stand in for it was deferred with it. There is no other path — do not plan an AV1 channel on the
  assumption that something will fill it. HEVC slate is built, and shows a plainer picture than an
  AVC channel's once a real encoder has joined — section 6.5, with the measurement in
  `docs/developer-guide.md` §8.5.
- **HEVC slate is frame-accurately timecoded and AVC slate is not.** Every generated HEVC picture
  carries a Time Code SEI, so a monitoring probe reads the grid position out of the bitstream
  instead of reading the burnt-in clock (GEN-6). AVC carries none, and the reason is the codec
  rather than this packager: H.264 puts the clock in `pic_timing` behind a VUI flag the live encoder
  either set or did not, and no tagged hi264 release builds one — `GeneratePicTimingSEI` is on
  untagged `main` only. On an AVC channel the `No input HH:MM:SS` overlay is still the only clock.
- **No AV1 or VP9 ingest.** Both are refused by name at the eRTMP door rather than admitted into a
  pipeline that cannot package them, by the same 2026-09-09 decision that deferred AV1 slate: at
  connect for a publisher that declares them in `fourCcList`, and on air at its sequence headers for
  one that declares nothing, as ffmpeg over flv does.
- **No SMPTE 2022-1/-7 FEC and no hot/hot hitless merge** (ING-7). Input redundancy is
  hot/**standby** only: the standby is connected and metered, and a failover is a switch rather than
  a merge of two streams into one. No DRM/encryption (M4). No ad insertion (SCTE-35
  passthrough decoding exists in demux, but no SGAI). No subtitles/captions rendering. No low-latency
  modes (LL-HLS parts / LL-DASH). No FAST channels, no multi-node HA, no MoQ. There is no code for
  any of it, and no empty package standing in for it either: each arrives in the milestone that has
  a consumer.

**Known rough edges you may hit:**

- **A channel whose segment duration is not a whole number of frames is refused, and 29.97 fps on a
  2 s grid is exactly that case.** The rule and the arithmetic are in section 5, with the rest of
  what you edit; what belongs here is that the constraint is real rather than cosmetic and that such
  a channel now does not run at all. It used to run unfillable — no slate through an outage,
  `DEGRADED` and `EXT-X-GAP` the way an AV1 channel still does — until it was measured that the same
  arithmetic leaves the live media nowhere to land either: an IDR is a frame, so no encoder's IDR
  cadence divides such a segment, and the missing filler was the symptom rather than the fault. A
  document that declares `frameRate` is refused at load, naming the `segmentDuration` to type
  instead. One that discovers its rate from the stream builds no grid when the rate locks, so it
  never opens a Configuration and is stopped instead of going on air — but the reason it prints
  names the anchor rather than the grid, so on a channel that stops without ever reaching LIVE,
  check `segmentDuration` against the stream's frame rate first. This matters most on Enhanced RTMP,
  where 29.97 fps is the common case. The fix is arithmetic and belongs in the document rather than
  in the code.
- A player pinned to a rendition whose input died stalls on dash.js and does not recover; the origin
  marks the gap correctly throughout. hls.js cannot be held there — it drops the pin and leaves the
  dead rendition — so what hls.js does when it *cannot* leave is not something this build can
  measure. Both are player-side behaviours.
- **A dash.js player that loads `manifest.mpd` in a channel's first ~2 s can start 2 s behind the
  live edge instead of 4, and can then stall once for about 2 s.** In that window the document
  advertises one segment of time-shift depth, because a deeper one would name positions from before
  the channel existed (#39), and dash.js takes the shorter of that depth and the suggested
  four-second delay as its live delay, once, at load. Measured on dash.js 4.7.4 in Chrome: 4 of 6
  such early loads chose the 2 s delay and 2 of 6 stalled once; 5 of 5 later loads played at 4 s
  with no stall (#360). `timeline.mpd` does not have this window: it raises its depth to the delay
  (#359). Give dash.js `timeline.mpd` if a channel's first seconds matter to you.
- `timeline.mpd` asks a player to re-read it **twice a segment** (`minimumUpdatePeriod` is `d`/2,
  one second at `d` = 2 s), and `manifest.mpd` once a segment. The timeline document lists a
  segment only once it is complete, so a player refreshing once a segment ran out of buffer at
  segment boundaries, and dash.js in Chrome stalled for about 2 s in 2 of 7 sessions; at `d`/2 it
  stalled in 0 of 7, with no underflow at all (#360). Budget for it at a CDN: one `timeline.mpd`
  request per second per dash.js viewer at `d` = 2 s. Around a Configuration boundary both documents
  announce `d`/4 for a few refreshes.
- A ladder whose legs have different frame rates is served, but every variant *declares* the
  anchoring leg's rate.
- Apple's stricter authoring-spec report (`hlsreport`) is down to findings that belong to the test
  ladder rather than to the packager. The multivariant playlist carries `EXT-X-INDEPENDENT-SEGMENTS`,
  which states what the segmenter already guarantees — every segment opens on an IDR — `LANGUAGE`
  appears on `EXT-X-MEDIA` whenever you declare one in config, and every video rendition is named by
  an `EXT-X-I-FRAME-STREAM-INF` (see below). A track you declared no language for
  still carries none, and that is deliberate: the placeholder `"und"` is what Apple's validator
  refuses. Gzip on playlists is no longer among the advisories either — the origin negotiates it,
  section 8. Also, for about three seconds after a channel opens, the multivariant playlist has no
  `AVERAGE-BANDWIDTH` yet — the first segments have to be measured before the
  attribute can appear, so a client that reads the playlist in that window and never again will
  not see it.
- **hls.js has frozen on a live→filler→live transit, 2 of 9 runs**, with no fatal error reported,
  on the same lane and the same mutation as its M1 encoder-restart finding. dash.js, Safari and
  ffplay played through every transit measured. The playlists those runs served carried no
  `EXT-X-GAP` at all, so whatever it is, it is not a gap the origin advertised. It is the one M2
  criterion still unverified; `docs/internal/m2-verification.md` has the numbers.
- `fluxpackr_channel_state` reaches `FILLER` at the loss timeout **plus up to half a segment**,
  because the detector runs on the packager's twice-per-segment tick. Nothing is lost by it: the
  fill backfills from where the media stopped, and the timeline dates the span at the loss instant.
- A cold-started channel that has only ever served slate advertises its declared `BANDWIDTH`
  beside a measured `AVERAGE-BANDWIDTH` three orders of magnitude lower, because slate is a run of
  skipped frames. `hlsreport` flags the difference. It is honest, and it is also the number an ABR
  player picks its first rendition with.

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
track's `resolution` and every audio track's `channels` has said what ladder it would be serving, so
it opens a Configuration from that declaration and goes on air on slate before its first ingest —
the deadline never applies to it. A channel that declares none of that keeps the contract in the
paragraph above exactly: it fails by name at ten seconds. Half a declaration is neither, and the
loader refuses it. Section 6.5 has the details. `examples/cold-start.cue` is the one example that
declares its format and is meant to be started with no feed; every other file in `examples/`
declares nothing, so the order above is the one the quickstart wants.

**That failure is permanent, and it is quiet.** Missing the deadline is not retried: the channel
does not restart, `fluxpackr_channel_restarts_total` stays at 0, and it will *not* recover if the
feed shows up a moment later — media can arrive for a minute into a channel that stays `STOPPED`
and says nothing further. The strictness is deliberate (at start, a silent input is far more likely
a wrong port than an outage, and going on air with a rendition nobody knows is missing is worse),
but the only place it announces itself is the node's log at the ten-second mark and the `reason`
field here:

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
| `filler.cue` | the filler block in full, every field away from its default (section 6) |
| `cold-start.cue` | a channel that declares its format and goes on air on slate with no feed (section 6.5) |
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
  segmentDuration: "2s"      // the grid's step — a whole number of frames, and the IDR cadence must divide it
  chunkDuration:   "500ms"   // sub-segment chunks readable at the live edge
  window:          "60s"     // how far back players can seek; sizes the RAM ring
}
```

Four rules worth knowing before they surprise you:

- **`segmentDuration` has to be a whole number of frames**, which at the 1001-denominator rates is
  not the same as a whole number of seconds. At the grid's 240000 units a second a 30000/1001 frame
  is 8008 units and a two-second segment is 480000 — 59.94 frames, not 60 — so **29.97, 59.94,
  23.976 and 47.952 fps want `"2.002s"`**, or `"4.004s"`, or `"6.006s"`. The reverse trips too: at
  25 or 30 fps a `"2.002s"` grid is the one that does not fit, and 25 fps does not fit `"1.5s"` or
  `"2.5s"` either. A segment that is not a whole number of frames has no boundary an encoder's IDR
  cadence can ever land on and no frame positions for the slate generator to lay a frame on, so such
  a channel could carry neither the programme nor the slate standing in for it — which is why the
  grid is refused rather than served. If you declare `frameRate`, the loader refuses the document and
  names the duration to use. If you do not, the rate is locked from the stream and no grid is built
  at that `segmentDuration`, so the channel opens no Configuration and never goes on air.
- **Track names are storage keys.** They appear in every segment URL. Two inputs may not declare the
  same track name — that would be two byte streams competing for one key, and the channel refuses it.
  For the same reason a name ending in `-iframe` is refused outright: that is how the node names the
  I-frame track it derives from each video rendition, below.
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
edit to one channel reconciles only that channel, and an invalid edit changes nothing. You can also
pre-flight a document without applying it:

```sh
curl -X POST --data-binary @mychannels.cue localhost:8080/api/config/validate
```

**Editing without touching the file** is the third move, and it is the one the operator page uses.
Five `/api/config` routes replace the document, or one channel, or one template — each a transaction
pinned with `If-Match`, each validating the whole resulting document before anything is written,
each answering with the per-channel plan. Section 8 has the routes, the `ETag` handshake and the
rule about which file a transaction writes.

### Fields the examples leave at their defaults

Everything below has a default, so a document that never names it still runs. The per-channel
fields go on a channel or a template; the rest are node-level. `internal/config/schema/` has the
argument for each default.

| Field | Default | What it decides |
|---|---|---|
| `chunkDuration` | `"500ms"` | the CMAF chunk target; each chunk is readable at the live edge as soon as it is appended. It may not exceed `segmentDuration` |
| `window` | `"60s"` | how far back a player can seek — DASH's `timeShiftBufferDepth` and the HLS sliding window — and the size of the RAM ring |
| `heartbeatInterval` | `"5s"` | how often each input reports it is alive, which is the cadence of `heartbeat_age_ms` in `/api/streams` and of `fluxpackr_channel_heartbeat_age_seconds` |
| `anchorSource` | `"arrival-time"` | how the grid is anchored. `"cmaf-ingest-tfdt"` is the other value this build implements, and its encoder must deliver within about 2·`d` of each fragment's `tfdt` (section 2); `"temi"`, `"smpte-timecode"` and `"coordinated-external"` pass the schema and are refused at load as not implemented |
| `inputs.<name>.tracks[].pid` | none | which of two streams of one kind on a transport-stream input a track is. Without it, such an input is reported as a mismatch rather than guessed at |
| `node.role` | `"all-in-one"` | `"all-in-one"` and `"packager"` run channels and behave the same in this build. `"view"` and `"worker"` run none — every channel is refused `role_does_not_run_channels` — and `"worker"` behaves exactly as `"view"` does, because no off-real-time job exists yet |
| `node.restart` | `base: "1s"`, `factor: 2`, `cap: "60s"`, `stableFor: "5m"`, `maxIn: 5`, `window: "10m"` | how a failed channel comes back: after `base`, multiplied by `factor` per attempt up to `cap`, with the count reset once it has run for `stableFor`. More than `maxIn` restarts inside `window` and it stops retrying and reports `failed` until a SIGHUP re-admits it (runbook A13, A14) |
| `readiness.policy` | `"node"` | what `/readyz` answers. `"node"`: some channel is `LIVE` and fresh. `"strict"`: every admitted channel is. `"freshness"`: every admitted channel is publishing segments, slate included |
| `readiness.freshnessBound` | `"10s"` | how long a track may go without completing a segment before readiness stops counting its channel. It must be longer than every channel's `segmentDuration` |
| `preview.cadence` | `"10s"` | at most one `/preview.jpg` decode per channel in this long; a request inside it gets the cached picture |
| `preview.deadline` | `"2s"` | the bound on one preview decode, end to end. An overrun is counted under `reason="budget"` |
| `preview.maxPixels` | `8912896` (4096×2176) | the largest coded picture a preview decodes, in luma samples, from 64² to 16384² |
| `logging.handler` | `"text"` | `"json"` is for a log shipper |
| `logging.level` | `"info"` | `"debug"`, `"info"`, `"warn"` or `"error"`. `-log-level` on `fluxpackr serve` overrides it |
| `logging.utc` | `true` | `false` puts timestamps in local time, which is for a local run: two nodes' logs can no longer be lined up |

### Scrubbing: the I-frame playlist you did not configure

Every video rendition you declare is published beside a second, derived track, and there is no field
for it because there is no decision to make: its segment at each grid position holds that position's
first picture and nothing else. The HLS ladder names it with an `EXT-X-I-FRAME-STREAM-INF`, and a
player uses it to paint the frames a viewer sees while dragging the scrub bar. Apple's authoring
specification asks for it; without it `hlsreport` records a Must Fix.

What you can see of it:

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
  `EXT-X-GAP` and `EXT-X-DISCONTINUITY` markers its parent's does, from the same rows, so the two
  documents never disagree about which positions exist.

`docs/developer-guide.md` §8.1 argues each of those.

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

**`mdcv` and `clli` come from the in-band SEI, on every transport.** The mastering-display (SEI 137)
and content-light-level (SEI 144) messages are read out of the access units, where an HDR10 encoder
puts them on every IRAP: over a transport stream, and since #381 over Enhanced RTMP and CMAF-Ingest
too, where they are not in the decoder configuration the door otherwise reads. Two other places an
encoder may describe them are not read. An Enhanced RTMP v2 `colorInfo` metadata packet's `hdrMdcv`
and `hdrCll` are dropped before the door sees them, and an `mdcv` or `clli` box in a CMAF-Ingest
encoder's own init is not copied. An encoder that described HDR only there gets an init with `colr`
and no `mdcv` or `clli`, and nothing reports it. No encoder measured here does: ffmpeg writes the
SEI in band and sends `colorInfo` with the colour triplet alone (#389).

**One colour volume per channel is the assumption.** A ladder mixing a PQ rendition with an SDR one
is not a supported configuration, is not tested, and is refused by name with both track names in the
message — one AdaptationSet carries one set of descriptors and there is no honest way to write two.
The refusal comes from the stream rather than from configuration validation, because the colour is
not in the configuration to check. Feed one ladder from one encoder at one set of colour parameters,
which is what every real ABR ladder already is.

`docs/developer-guide.md` §8.2 has why none of it is configurable and why the two manifests differ.

### HDR for Apple clients: a companion SDR channel

**A client that cannot show PQ may refuse it rather than tone-map it, and Safari does.** The same
HDR10 channel, in one tab dragged between two screens under Safari 26.6 on macOS, played on the
built-in display and reported `MEDIA_ERR_DECODE` with nothing decoded on an external sRGB monitor.
The refusal is a decision about the display, not a fault in the stream
(`docs/internal/m3-codecs-hdr-verification.md` has both readings). One display and one Safari version
were measured, so take it as the behaviour to design against.

**So an HDR deployment here is two channels, one HDR and one SDR, from two encodes.** Both are
ordinary channels in the same document, each fed its own ladder at its own colour parameters. Which
of the two a viewer gets is the client's decision or the page's, never the packager's: this node
publishes what it is fed and knows nothing about the screen at the other end. `(dynamic-range: high)`
is the query to decide it on — the `video-dynamic-range` form is not usable for it, having answered
false for both `high` and `standard` on both screens.

**Do not decide it with `MediaCapabilities.decodingInfo` or `canPlayType`.** Both describe the
decoder, which is display-independent, and `decodingInfo` reported `supported: true` for the PQ
stream on the very display that then threw `MEDIA_ERR_DECODE`.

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
whole, so every channel already has the behaviour a broadcast channel wants and no example needed
editing. The question the configuration answers is never *whether* to fill, only what the fill looks
like and how long the channel waits first. An operator who wants no slate configures a long
`lossTimeout`; an operator who wants the channel to give up configures `maxDuration`.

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
missed segment is a late arrival; two is an input that is not coming, and that judgement is only
meaningful in units of the grid.

**Raising it above the default costs the head of the span.** A timeout longer than two segment
durations leaves a band of positions — `lossTimeout` minus 2·d, so three positions on a 2 s grid at
`"10s"` — marked `EXT-X-GAP` and answering 404 rather than carrying slate, at the front of exactly
the outage the longer timeout was set to ride out. The marking is honest and is never withdrawn, so a
player skips the band or falls back to another rendition (ADR-0012); nothing is served that the
manifest denies, and nothing is denied that the manifest offers. But the skip is not silent. Measured
with hls.js: one non-fatal `fragGap` per marked position, preceded by a `bufferStalledError` as the
buffer drains into the band, and a visible stall the length of the hole. At the derived default the
band is empty, which is why every example in `examples/` is unaffected. Issue #25 carries the fix
that would remove the edge rather than document it; `docs/developer-guide.md` §8.4 has why the band
exists at all.

**Lowering it costs nothing.** How far back a fill reaches is the backstop's grace and not the
timeout, so a channel configured to decide inside one segment still fills every position the backstop
has not ruled on. It did not until #176, and a track can be further behind the live edge than the
outage alone put it — a re-anchor leaves the audio track behind by up to a GOP, which is section 6.9.

**`hysteresis` debounces in both directions.** The fill does not end until real media has been
sustained for a full window, and it is also the minimum spacing between one track's transitions, so
one outage is one span and one pair of transitions however the input flaps inside it. The cost is
paid on the way out and it is real: the channel stays on slate for the whole window after the feed is
genuinely healthy again. Zero is legal and means no debounce; it is a test-shaped value rather than
an operational one. A feed's tracks come back a few frames apart and each track's window runs from
its own first unit, so a release that another track's follows within the same poll waits for it: a
healthy return goes `FILLER` → `LIVE` with no poll of `DEGRADED` between (#319).

**The picture comes back before the state does.** The fill writes whole positions, and a position it
wrote is its own, so the live run begins at the first position the fill did not write — at most two
positions after the return. The picture is therefore back within a position or two even though
`fluxpackr_channel_state` stays `FILLER` until the hysteresis window closes, and a recovery moves
neither `fluxpackr_segments_refused_total` nor the span count.

**On UDP and RTP an outage always costs a full `lossTimeout`.** A transport that can report a closed
socket opens filler without waiting one out, and since #14 that path is wired to the running channel
— but UDP and RTP are connectionless, so a sender that goes away produces no read error, the socket
stays bound and silent, and there is nothing to report. A killed encoder and a wedged one are
detected the same way, by the silence itself. What the wiring buys today is bind failures, read
failures and the rebind after each.

**On SRT, Enhanced RTMP and CMAF-Ingest it is the ordinary path, and the difference is measurable.**
A closed connection is a fact the transport reports, so the channel opens filler on the report
rather than waiting the timeout out. Six readings on the SRT lane, taken from the instant of the
disconnect to the instant `fluxpackr_channel_state{state="FILLER"}` was observed: **33.54, 41.23,
51.19, 51.59, 66.08 and 75.54 ms**, against a `lossTimeout` of 10 s on the same channel. The spread
is the scrape interval rather than a threshold being approached. Plan the `lossTimeout` on these
transports as the backstop it now is, not as the detector.

**And on SRT that backstop has a ceiling you did not set.** The one outage a closed connection
cannot report is a caller that holds its connection open and goes silent — but SRT has a patience of
its own: the listening side drops a peer it has heard nothing at all from for **5 s**, and any
packet resets that, keepalives included. A *frozen* encoder sends no keepalives either, so it is
dropped at that timeout and arrives as an ordinary reported disconnect. Measured by freezing an SRT
caller with SIGSTOP, three runs each: on `lossTimeout: "10s"` the channel filled **5.01, 4.99 and
5.00 s** after the freeze, each of them within milliseconds of the transport's own report and none
of them anywhere near the ten seconds the document asked for; on `"3s"` on the same channel it
filled **3.19, 3.30 and 3.30 s** after the freeze with nothing reported at all. So a `lossTimeout`
below 5 s governs a silent SRT caller and one above it never does. One subtlety if you are choosing
a number near that line: a starvation fill is decided on the channel's own tick, which runs twice
per segment, so it lands anywhere between `lossTimeout` and `lossTimeout` plus half a segment — the
derived `2·d` on a 2 s grid therefore fills between 4 and 5 s (measured 4.19, 4.30, 4.19, 4.80) and
which of the two clocks ended the outage is a coin toss. The outage is the same length either way;
it is only the reason in the log that changes.

**An encoder that is alive and sending no media is the door's payload clock's, not peer-idle's.** A
running SRT stack keeps sending control packets whether or not its capture is producing, so
peer-idle never fires on it. Until #285 such a connection held its door slot for as long as the
process lived; now it is ended `listeners.srt.readTimeout` (`30s`) after its last payload, or
`readHeaderTimeout` (`10s`) after admission if it never sent one, and the loss names the field that
ended it. On the derived `lossTimeout` a stalled encoder's channel is on slate long before
`readTimeout` fires; what the door clock buys is the connection slot back.

**On CMAF-Ingest the door has a clock of its own, and it is the field an operator should reach
for.** `listeners.cmafIngest.sourceIdleTimeout` — **8 s** unless you write something else — is how
long a bound input may deliver nothing before the door reports it gone, and it is the only bound on
this door that covers *both* shapes an encoder can publish in. A chunked encoder goes quiet inside
an open POST; a per-fragment encoder — one object per request, which is what DASH-IF Interface 1
§6.2 item 3 describes and what ffmpeg's dash muxer sends — goes quiet between two of them, with no
open request to time out at all. Until #235 only the first of those was ever noticed, so the
normative shape's outage ran the whole written-down `lossTimeout` out: measured 10.5 s against a
10 s timeout, which to the millisecond is what connectionless UDP produced on the same run.

Choose the number against your encoder's fragment duration and not against your `lossTimeout`. The
floor is the longest gap a *healthy* encoder leaves between fragments — the CMAF-Ingest
specification puts a fragment between about one and six seconds, which is where the 8 s default
comes from — and a value under that cuts a conforming encoder on its own cadence. `"0s"` leaves the
door with no clock and the channel's `lossTimeout` as the only one, which is what this door had
before the field existed. On an ordinary 2 s grid the derived 4 s `lossTimeout` decides first and
the door's bound changes nothing; it is the channels with a long written-down timeout that get
something out of it.

**Three of this door's timeouts sound alike and none of them is the other.** `readTimeout` bounds
one request, measured from the instant it starts. `idleTimeout` bounds the gap between two requests
on a kept-alive connection — which is what a per-fragment encoder has between its objects — and
closes a connection nobody is using; it says nothing about whether the input is delivering.
`sourceIdleTimeout` bounds the gap between two *fragments* of one track, wherever that gap falls,
and it is the only one of the three that reports an input gone.

**`readTimeout` on this door is not that clock, and defaults to `"0s"`.** It is `http.Server`'s,
measured from the instant a request *starts*, so on a door where a healthy chunked POST lasts as
long as the programme any positive value cuts a healthy encoder on a timer — measured 5.002 s after
the request began and 3.5 s after the encoder actually froze. It is still honoured, and since #237 it
has a reason of its own: a request it ends is answered 408 under `reason="request-deadline"` instead
of being counted as `fragment-malformed` and blamed on the encoder. What it is *not* is a reported
loss — a request getting old says nothing about whether the source is still sending, and reporting it
would give a healthy chunked encoder a branch rebind every `readTimeout` seconds for ever. Only
`sourceIdleTimeout` expiring reports an input gone, under `reason="idle"`.

**Under that door clock a wedged CMAF-Ingest encoder is found by the silence itself, and that is
slower than the others on purpose.** A CMAF-Ingest publisher holding its POST open and sending
nothing for less than `sourceIdleTimeout` is the one case neither the report above nor the door's
own bound covers — and on this transport the silence threshold is
`2·d` longer than elsewhere. The reason is the delivery shape: a CMAF-Ingest object is a whole CMAF
segment, so a *healthy* encoder is silent between fragments, and the threshold every other transport
runs on (below `d`, because a TS feed delivers a frame every 40 ms) called such a channel `DEGRADED`
for about half of every fragment interval. On a two-second grid the number is 5 s rather than 1 s,
which is also the floor a `lossTimeout` shorter than it cannot get under — the same rule that has
always applied to `lossTimeout` against the datagram figure. Nothing about it is configurable and
nothing about the reported path changes: a CMAF-Ingest encoder that closes its connection, or dies,
still opens filler on the report in tens of milliseconds.

### 6.2 What the slate looks like

Slate is not a rendition of anything. Resolution, frame rate and codec all come from the live
Configuration, so slate and live share **one init segment** and the switchover needs no player
re-initialisation — that is what makes it seamless, and it is a property of where the generator was
put rather than a feature held down by tests.

- `filler.appearance.pattern` — `"bars"` (default), the SMPTE colour-bar pattern, which is the
  broadcast convention for "this is the equipment talking, not the programme"; or `"color"`, a flat
  fill, which is what a channel that would rather look off-air than faulty asks for.
- `filler.appearance.color` — the fill as a six-digit RGB hex triple, default `"#000000"`. Read only
  when the pattern is `"color"`, and validated either way.
- `filler.appearance.overlay` — the burnt-in `No input HH:MM:SS` text and clock, **on by default**.
  The single most useful fact on a slate is how long it has been up. Set it to `false` for a channel
  whose slate a viewer sees: an internal diagnostic burnt over the picture is a channel publishing
  its own incident report.

Audio is 48 kHz silent AAC on the audio grid, at the live track's own channel count — mono and
stereo are the layouts this build fills. A filled audio segment carries the same sample count and
the same `tfdt` a live one at that number would, because both go through the same first-frame rule
rather than through two agreeing formulas.

The picture changes once per second of outage (the overlay clock), so a segment's frames are cached
and reused; a 1280×720 IDR costs roughly 13 ms once per second of outage.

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
again. A unit arriving is not enough, because a unit is not always published: a link that flaps
across a boundary IDR loses the head of each video position, and every unit of such a position is
dropped. On a 500 ms UDP flap that is one `DEGRADED` for the run of lost positions. It used to be
`DEGRADED` and `LIVE` by turns at every other poll, which also flipped `/readyz` (#372).
Note that `DEGRADED` did not change meaning here: a filled track still counts as missing, because
the fill is precisely the admission that its input is not producing. What is new is that `DEGRADED`
now has two causes worth telling apart, and `fluxpackr_segments_filled_total` is what tells them
apart — a track that is missing and *filled* climbs it, a track that is missing and unfillable does
not.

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
  reconfiguration through the path a mid-stream format change already takes.
  "Matching" no longer means byte-identical parameter sets. It means the **init-defining fields**
  agree — the sample entry and codec string, the resolution, the chroma format and bit depths, the
  colour description, and for audio the sampling rate and channel count — so an encoder that
  re-emits its parameter sets with a different bitrate in the SPS VUI is adopted with no boundary
  (m3-contribution AD-8). The frame rate is compared too, and from the **grid** rather than from the
  records: an SPS's own rate is optional, often absent, and behind a VUI flag nothing here reads.
- A declared `frameRate` is also **what the grid is built with**, so a declared channel locks its
  rate on its first frame rather than after sixty of them. It is checked as well as taken: a stream
  whose own inter-frame steps contradict the declaration by more than a timestamp quantum is logged
  once, with both rates written as exact ratios, and the declaration is kept.
- Only `avc` and `hevc` video and `aac` audio can be synthesised. A channel that declares another
  codec is refused at load rather than discovered at three in the morning. An HEVC declaration
  carries one extra rule: both halves of `resolution` must be multiples of 8, because an HEVC picture
  is a whole number of minimum coding blocks, so `1366x768` is refused at load with `1368x768` named
  as the size to type instead. AVC has no such rule.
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

Then start the quickstart's ffmpeg command in another terminal. **Expect a Configuration boundary at
the join** — `EXT-X-DISCONTINUITY` and a new `EXT-X-MAP` on both tracks — and a visible stall in
hls.js and dash.js as they re-initialise. Measured on a real node, a cold-started channel is on air
within eleven seconds of process start, and Apple's validator is clean over a stream that was slate
from its first byte. Expect the boundary under `carriage: "inband"` as well, which is the part worth
understanding. Slate is coded AVC **Baseline** and x264 defaults to **High**: that is a difference in `profile_idc`, which is a difference in the
sample entry's codec string, which is a field a decoder is selected by. It is init-defining, so it
opens a boundary under either carriage, and no comparison that got this right could absorb it.

What has changed is why. A Configuration used to be keyed on the parameter-set **bytes**, so every
difference was a boundary and the no-boundary path was unreachable for video by construction. It is
keyed on init-defining fields now, so the path is reachable and has been measured: the out-of-band
adoption lane (`internal/live/adoption_live_test.go`, run 2026-09-16) splices one libx264 encode
into another at 800 and 1100 kbit/s, identical in size, rate, GOP, profile and level, whose SPSs are
37 and 39 bytes and byte-identical through `6764001facd940a02ff97011` before diverging inside the
VUI's `nal_hrd_parameters`. The node sees the change at the ingest edge — `format_changes_total`
moves — and absorbs it: no new `configID`, no new init, no Period, no discontinuity, over 383
samples of both documents. And the cold-start join is still a boundary, because a profile is not a
bitrate. Audio can match at the join outright: declare `channels: 1` against a mono feed and both
the records and the fields are identical, so a two-track feed typically opens one boundary for the
video half alone.

One thing about that measurement is worth knowing before you reach for `carriage`. The comparison is
the same under both values, so **the absorption is not what `inband` buys** — the same splice is
absorbed on the default channel, byte for byte in the documents. What `carriage` decides is what the
init *says*: `out-of-band` writes `avc1` and keeps the records in the sample entry's `avcC`, and
`inband` writes `avc3` with none required there and the sets riding in every sync sample instead.
That difference matters when the records the init froze are no longer the encoder's: under `avc3` the
decoder takes its sets from the samples and is never handed a stale pair, which is why `inband` is
the resilient-contribution path — and why `out-of-band` remains the encrypted/FairPlay/Safari one
(PKG-1).

Agreeing fields are necessary for an absorption and not sufficient: the two epochs must also code
their slices the same way, because an absorbed epoch's frames are decoded against sets the player
already holds. An AVC encoder is held to that only where its samples carry no SPS and PPS of their
own — over eRTMP, or CMAF-Ingest with `avc1` (#373). An HEVC encoder is held to it on every
transport, because the demux strips the sets out of every HEVC sample a transport stream carries
(#377). So libx265 restarted with `sao=1`, a different `log2-max-poc-lsb`, `ctu` or `slices` is a
Configuration boundary even though its codec string, size and colour are unchanged, and a restart
at another VBV bitrate is still absorbed. Before this, those restarts were absorbed: the `sao=1`
one broke every position after it on all four transports, and the `ctu=64` one decoded every
frame to the wrong picture without a single decoder error.

**An HEVC cold start carries one more condition, and it costs something after the join.**
`examples/cold-start-hevc.cue` is the same channel with `codec: "hevc"` on the video track.
Everything above holds, and three things differ:

- **The feed command needs `weightp=0`.** x265 enables weighted prediction from the `veryfast` preset
  upward, so ffmpeg's own default has it set, and a P slice in such a stream owes a
  `pred_weight_table` the slate encoder does not write. Join an HEVC channel with an encoder at
  ffmpeg's defaults and the video track is **unfillable from that moment on**: the channel reports
  `DEGRADED` through any later outage and every video position is marked `EXT-X-GAP`. Audio fills
  either way.
- **The bars survive only until the first encoder joins.** After the join the slate is flat mid-grey
  with no overlay at all, because the pattern is drawn per coding tree block and a real encoder's
  blocks are four times the size. The position is still filled, the grid is still whole and the init
  is still shared; only the picture changes.
- **There is no way to declare 10-bit or HDR**, and the synthesised level is Level 3.0 at every size
  and rate. `1280x720p25` fits inside it; `1920x1080` and `1280x720p50` do not, and they still
  synthesise and still serve, advertising a level below what their own pictures need. Watch one on a
  real decoder before relying on it.

`docs/developer-guide.md` §8.5 has the parameter sets either side of the join, why matching is
byte-identical, and the measurements behind all three.

### 6.6 Filler is never archived

A filler span is a deterministic function of the Configuration, so storing it would be storing
something the origin can recompute. Filled positions are readable at the live edge and counted in
the RAM ring like any other, and they are **never offered to a durable tier** — the `node.segdir`
spill holds real content only. A catch-up or `?nowMS=` read of a past filler span is answered by
regenerating it from the timeline and the Configuration.

Both halves can be watched from outside the process. Run a channel with `segdir` configured and a
short `window`, kill the feed, and compare the spill directory before and after. Measured on
2026-09-02 with a 20 s window: 25 s of live media left 18 MiB in seven pack files, and seventy
seconds of slate after it left 4 KiB in one, with `fluxpackr_spill_resident_bytes` at zero on both
tracks. Then fetch a position from inside the span, well below the window:

```sh
N=$(( $(date +%s) / 2 - 35 ))                       # 70 s ago on a 2 s grid
curl -s -o /dev/null -w '%{http_code} %{size_download}\n' \
  "localhost:8081/channels/demo/1/v720/$N.m4s"      # 200, and the same bytes on every fetch
```

(`1` is the configID; read it off the playlist if the channel has reconfigured.) Neither the ring
nor the spill holds that position. The origin reads the Configuration's parameter sets and the
span's start off the timeline and generates it again, which is why two reads are byte-identical and
why a view-role node could answer the same request for a channel it never packaged.

Two consequences worth expecting. `fluxpackr_segments_filled_total` is the archive's expected
shortfall for that track, not a fault. And eviction stays coarse: the partition holding a filler span
evicts as a whole, exactly as it would with real content in it — nothing deletes per position.

One qualification on "regenerated identically": the regenerated bytes match a captured live filler
span everywhere except the `mfhd` sequence number, which is currently a running counter rather than a
function of the grid position. That is a pre-existing defect with its own open issue (#16), not a
property of the slate generator.

### 6.7 A GOP that arrived broken: the `gopPolicy` answers

`filler.gopPolicy` looks like a filler setting and lives in the filler block, but it is a different
feature from everything above and shares no state with it. The loss detector decides that a **track**
has stopped, over seconds, on a clock. This decides that a **segment** fell short, at the instant it
closes, on arithmetic — on a channel whose input is live and whose tracks are all present. It never
consults the loss detector, and no `filler.opened` row is written for it: a concealed position
holds real media and is archived, so a filler row over it would tell a catch-up view to regenerate as
slate a segment the archive already has.

**Then the policy decides what covers the remainder:**

| `filler.gopPolicy` | What is published |
|---|---|
| `"pad"` *(default)* | the last decodable picture, held to the boundary |
| `"splice"` | the remainder filled from the same slate generator the switchover uses |
| `"short"` | what decodes, and the position is under its nominal duration. The only one of the three that publishes nothing the encoder did not send, and the only one that does not render on a wall-clock grid |

**A position whose head was lost** — the boundary IDR fell to datagram loss, so nothing in the
position decodes — is the policy's from its start rather than from the damage: `splice` covers the
whole position with slate, while `short` and `pad` have no picture to hold and publish nothing for
it, so it is recorded missing, marked `EXT-X-GAP` and answered 404. Under no policy does a published
segment start on a non-sync frame.

`pad` covers AVC, HEVC and AAC, and `splice` covers every track the slate generator fills — those
three and the Dolby shapes section 6.8 lists. HEVC needs an encoder that left weighted prediction off
under either one, for section 6.5's reason (#111). Any position neither can cover gets `short`,
Dolby under `pad` included. Holding back a segment that contains real media over a *concealment*
failure would trade a short segment for no segment at all.

**What the timeline says.** Every position that falls short of its boundary is appended as a
`segment.concealed` row carrying `{configID, track, position, policy, shortfall}` — its own event
kind, not `filler` and not `missing`, because a concealed position holds real media and **is**
archived. The `policy` it names is the one that was *applied*, so a channel configured for `pad` on a
codec nothing can pad records `short`, which is what actually happened. One thing renders from these
rows: the HLS media playlist lists a position concealed `short` at the duration it actually holds, so
`EXTINF` never advertises two seconds over a quarter second of media. DASH's `$Number$` template
carries no per-segment duration and stays nominal, which is legal for a short segment.

`docs/developer-guide.md` §8.6 has why the default covers the position rather than admitting the
shortfall, what each policy actually codes, and the rule that keeps a segment from opening on a
non-sync frame.

### 6.8 Scope: what is filled and what is not

- **Filled:** AVC video; HEVC video from an encoder that left weighted prediction off (section 6.5);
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
  `a transport packet on this input could not be demuxed` WARN (#148).

  A refused track behaves as any unfillable track does: the channel is `DEGRADED` rather than
  `FILLER` if its other tracks are live, the position is marked `EXT-X-GAP`, and
  `fluxpackr_segments_missed_deadline_total` counts it.
- **Not filled:** AV1. The generator refuses the codec by name rather than producing something the
  live init cannot decode, and the channel behaves as it did before this feature — degraded, with
  gaps marked. It waits on an encoder with a tagged release (GEN-9).
- **Timecode: HEVC slate carries one in the bitstream, AVC slate does not.** Every generated HEVC
  picture opens with a Time Code SEI carrying the frame's position on the grid, so a monitoring probe
  reads a frame-accurate timecode off a filled position instead of reading the burnt-in clock —
  `ffprobe -show_entries frame_tags=timecode` is enough to see it. The clock is a frame count from
  the Configuration's `availabilityStartTime`, and it is drop-frame at 30000/1001 and 60000/1001, so
  two nodes filling the same position agree without agreeing about a wall clock. That origin is the
  Unix epoch, so at a whole-number frame rate the timecode reads the UTC time of day. At the ×1001
  rates it does not, and do not read it as one: drop-frame labels gain about 86 ms a day on UTC,
  which since 1970 puts them about half an hour ahead, and 24000/1001 and 48000/1001 are counted
  without drops and lose about 86 seconds a day. Those figures are hi265's label arithmetic worked
  forward, not a measurement. AVC carries no such message and cannot be made to; on an AVC channel
  the `No input HH:MM:SS` overlay is the only clock. Point a probe at an HEVC channel with that in
  mind: once a real encoder has joined, the slate is flat grey with no overlay at all, and the SEI is
  the only clock such a picture carries.

`docs/developer-guide.md` §8.7 has why a Dolby record has to match exactly, why AVC cannot carry the
message, and how to add a committed shape. The verification behind all of it — GPAC over every
emitted segment shape, `mediastreamvalidator` over the transits, and the one hls.js freeze still open
— is in `docs/internal/m2-verification.md`.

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
draws. On a datagram transport the switch costs a short filler span — nothing reports the active's
departure, so the channel waits out the silence first. On SRT, Enhanced RTMP or CMAF-Ingest the
closed connection is reported and the switch is made on the report, so there is usually no filler
span at all.

**A failover is decided on the whole leg, not per track.** A leg is down when its transport reports
it gone or when nothing at all arrives on it, judged on the channel's own filler thresholds. A leg
that loses its video while its audio keeps arriving, or that goes on delivering corrupt media, is
still delivering, so the channel stays on it: that track fills or degrades exactly as on a channel
with no standby.

**Two things worth planning for.**

- **A re-anchor leaves the audio track behind, and slate covers it.** The anchor is established on a
  video IDR and audio needs no such point to resume, so the audio that arrives while the anchor is
  waiting for the next IDR belongs below the new anchor and is dropped — up to a GOP of it. Video's
  first position after the switch always holds the anchoring IDR; audio's holds whatever arrived
  after it, which on a leg that is cut again straight away is nothing. The filler writes those
  positions, and the twenty-cycle lane measures forty re-anchors with **no gapped position on either
  track**. It cost one gapped audio position per switch-back until #176, on this scenario's
  `lossTimeout` of one segment: the fill reached back as far as the timeout rather than as far as the
  deadline backstop had left unjudged, so a position neither producer wrote was advertised
  `EXT-X-GAP` with a `segments.missing` row behind it. A channel on the derived default was never
  affected. What the audio does **not** do is come back on the next leg's clock: until #184 a track
  whose whole burst went that way had nothing left to measure its next unit against, and that unit —
  and every unit after it — went out unchecked, seconds above the live edge, holding the rest of the
  channel's output behind it in the pacer. Such a track is now given a map of its own onto the same
  grid — restored to the offset its own interval established for it — so it keeps its media, opens no
  boundary and disturbs no other track, whether or not the channel's video half is still running
  (#233).
- **A channel that fails over often will cross A18.** The re-anchor alarm counts exactly this, and
  it is meant to: a pair flapping between its legs is a fault upstream, not a feature.

**Two feeds, not one fanned out to two ports.** If both legs carry the same bytes from one encoder,
they return the same PTS, so a switch continues the anchor already in force and opens **no Interval
at all**. That is a perfectly good deployment — a redundant network path to one encoder — and it is
not redundancy against an encoder failing. Two encoders have two clocks, so a switch is a genuine
re-anchor.

**`switchBack` decides whether the channel returns.** Under `"preferred"` it returns to the active
once that leg has delivered for the filler hysteresis window; under `"manual"`, the default, it
stays on the standby until an operator says otherwise. A standby that itself dies returns the
channel to a healthy active under either policy.

## 7. Scenario cookbook

A live origin proves itself in the awkward moments, not on the happy path. This section covers the
sixteen situations this build is measured against — the eight Milestone 1 set out to survive, the RTP
lane beside them, and the always-on set Milestone 2 added:

1. serving an **ABR ladder** (several quality levels of one piece of content),
2. an **encoder restart** mid-stream,
3. a **packager restart** under a running feed,
4. a **resolution change** mid-stream,
5. **seeking back** through the time-shift window (DVR),
6. **losing an input** and getting it back,
7. **corrupted input**,
8. **RTP loss and reordering**,
9. **multicast input**,
10. **a minute on slate**,
11. **a flapping input**,
12. **audio-only loss**,
13. **the dead-channel deadline**,
14. **a cold start with no feed**,
15. **a written-down loss timeout**,
16. **two hours of periodic loss**.

Each scenario is tested two ways:

- **By hand.** Start a feed and a node as in section 3, watch through the player page from
  section 4, and do the thing: kill ffmpeg, change the resolution, drag the scrubber back. Each
  scenario below says what to do and what you should see.
- **By behaviour tests.** Automated versions of the same scenarios, judged by measured facts.
  **Live tests** (`make live`; needs ffmpeg) start a real feed and a real node, then assert on
  what the running system serves and reports; run one by name with `make live RUN=<TestName>`.
  **Player tests** (`make live-player`; needs Node and Chrome too) add a real Chrome running
  hls.js and dash.js, and judge success by the players' own counters — stalls, errors, network
  requests — never by a screenshot.

All behaviour tests live in `internal/live/`. The outcomes below are what the automated runs
measured.

**Six of these scenarios run over every transport.** Input loss, a flapping source, a wedged
source, a cold start, an encoder restart and a node restart are one test body each, run as a table
over UDP — with the transport stream in plain datagrams and behind RTP — SRT, Enhanced RTMP and
CMAF-Ingest (`internal/live/matrix_live_test.go`). The claim is
one sentence for every transport; the mechanism that satisfies it is not, and each scenario carries
a per-transport row saying which. Three differences are worth knowing before you read the outcomes
below:

- **A loss is reported on some transports and starved into on others.** A closed SRT or RTMP
  connection, and a chunked CMAF POST that ends, reach the channel's fill decision in 15–30 ms; a
  UDP sender that goes away is indistinguishable from silence, and the channel waits the whole
  written-down `lossTimeout` out (measured 2026-09-21: 10.53 s against a 10 s timeout). A
  *per-fragment* CMAF encoder — the shape DASH-IF Interface 1 §6.2 item 3 describes — used to be in
  the second group for the same reason, since it has no open request to end; since #235 the door's
  own `sourceIdleTimeout` reports it instead, so it is reported at that bound rather than at the
  channel's.
- **An "attempt" is a different unit per door.** A TCP connection on Enhanced RTMP (the limiter is
  asked after `accept`, before the handshake), a handshake on SRT, and on CMAF-Ingest a *source
  turning up*: a request that does not reach a session an encoder is already publishing into. It
  was one HTTP request until #249, which made the same `attemptsPerMinute` that is generous to a
  chunked encoder refuse a per-fragment one within seconds — and, worse, made a two-track encoder
  spend its budget on itself and run with one track live and one refused. One case survives #249:
  tracks whose *first* requests arrive together are each charged, since neither has a session to
  be exempted by yet, so on CMAF-Ingest set `attemptsPerMinute` to at least 2 (the default, 0, is
  unbounded). Closing it would mean routing before the limiter, which is what keeps an
  unauthenticated peer from learning which publishing points exist (#251). UDP has no door and
  counts nothing.
- **Three of the four end a wedged source early, and each on its own clock.** A frozen encoder that
  holds its connection open is dropped by SRT's 5 s peer-idle timeout (one whose SRT stack is still
  sending control packets with no media behind it, by `listeners.srt.readTimeout`), on Enhanced RTMP
  by `listeners.rtmp.idleTimeout` (#236), which defaults to the same 5 s and is re-armed on every
  message the node reads, and on CMAF-Ingest by the door's own `sourceIdleTimeout` (#237), the one
  of the three an operator configures per door. Only on UDP is the channel's own `lossTimeout`
  still the sole clock — it has no door to hold a deadline. See section 6.1 and "A written-down
  loss timeout" below.

**Each of those cells also runs with every encoder that can send on its transport** (#273):
ffmpeg, GStreamer 1.28 and tsduck. They take different paths through the node — GStreamer's audio
reaches it before its video on every return, ffmpeg's never does, and each restarts on its own
first timestamps — so a behaviour measured with one encoder is not assumed of the others. Where an
encoder cannot carry a cell the table says so rather than leaving it out: tsduck sends no RTMP,
neither GStreamer nor tsduck is a CMAF-Ingest client, and the restart cells that need the
restarted timeline placed a chosen distance back run on ffmpeg alone — GStreamer's transport stream
begins at the same timestamp on every run, and tsduck, pacing a file, can only begin part-way into
it mid-GOP. Two consequences are limits of what has been
measured rather than of the node, and worth knowing if your encoder is not ffmpeg:

- **HEVC over Enhanced RTMP has been measured with ffmpeg alone.** GStreamer's FLV muxer writes
  HEVC without the Enhanced RTMP extended header, so it cannot send it; the door's FourCC connect
  gate has no evidence from any other real encoder either.
- **CMAF-Ingest has been measured with ffmpeg alone**, and ffmpeg's dash muxer begins its `tfdt` at
  zero, which the door refuses on a channel anchored with `anchorSource: "cmaf-ingest-tfdt"`
  (`tfdt-not-wallclock`). That anchor is therefore proven only with the repository's own test
  poster, which stamps wall-clock `tfdt`; an encoder that does the same is the missing evidence.

### ABR ladder

**Scenario.** Streaming at scale means serving several quality levels of one piece of content so a player
can switch with the viewer's bandwidth. fluxpackr does not transcode: the encoder produces the
renditions (three UDP streams in `examples/abr-ladder.cue`), and fluxpackr packages them into one
coherent ladder — verifying they are genuinely aligned rather than trusting it. By hand: run the
three-leg ffmpeg command from the example's header and force switches with the player page's
rendition buttons.

**Outcome.** Three transport streams come out as one DASH manifest and one HLS multivariant
playlist. Forced rendition switches passed 6 of 6 attempts on both hls.js and dash.js with no stall.
The advertised bandwidth per rendition matched what Apple's validator independently measured, to
the byte. One caveat: if the legs run at different frame rates, every variant declares the
anchoring leg's rate — the fix is scheduled for a later milestone.

**Tests.** Live: `TestALiveLadderServesConsistentPlaylists` (`internal/live/smoke_live_test.go`).
Player: `TestPlayersSettleAndSwitchWithoutNewStalls` (`internal/live/player_live_test.go`).

### Encoder restart

**Scenario.** Encoders crash and come back, and their timestamps come back broken. A viewer should
not notice. fluxpackr *re-anchors*: it maps the new timestamps onto the same unmoved time grid and
publishes exactly one discontinuity to both protocols. By hand: kill ffmpeg mid-play and start it
again with the same command; watch `fluxpackr_reanchors_total` increment.

**Outcome.** Both players played through 9 of 9 restarts with no stall and no fatal error, and the
stream's advertised start time never moved.

**Tests.** Live: `TestAnEncoderRestartReanchorsAndPublishesOneDiscontinuity`
(`internal/live/restart_live_test.go`) and, over all four transports,
`TestAnEncoderThatRestartsIsAbsorbedWithoutRestartingTheChannel`
(`internal/live/matrix_live_test.go`). Player:
`TestPlayersSurviveEncoderRestartAndReconfiguration` (`internal/live/player_live_test.go`).

### Packager restart

**Scenario.** The architecture's core claim is that restarts are free: segment positions are
arithmetic on the wall clock, not recovered state, so restarting the node under an untouched feed
must change nothing about the output. By hand: Ctrl-C the node while ffmpeg keeps running, then
start it again.

**Outcome.** Twelve consecutive restarts of the node under one continuous feed declared a
byte-identical frame rate every time. (The test restarts the node twelve times because an earlier
build declared three different frame rates across twelve restarts of one unchanged 25 fps feed —
while every unit test stayed green.)

What "changes nothing" covers, and what it does not, is section 9: the grid and
`availabilityStartTime` come back identical because they were never stored, while the DVR window
comes back empty unless `node.segdir` gave it somewhere to live. Read that section before a rolling
deploy. What a *viewer* sees while the node is coming back is there too — four states rather than
one stall, and a retry obligation the client has to honour, measured in `docs/developer-guide.md`
§8.10.

**Tests.** Live: `TestTwelveStartsDeclareOneFrameRate` (`internal/live/repeat_live_test.go`) and
`TestANodeRestartRepublishesTheSameGrid` (`internal/live/restart_live_test.go`), and over all four
transports `TestANodeRestartRepublishesTheSameGridOnEveryTransport`
(`internal/live/matrix_live_test.go`) — which asks more of a door than of UDP, because on a door
the node *is* the peer and the encoder has to reconnect into a listener that has only just bound.

### Resolution change

**Scenario.** A production changes format mid-stream — a new event, a new encoder profile. That
cannot be absorbed silently, so fluxpackr starts a new Configuration: new init segments, a new
DASH Period appended to the manifest, and an HLS playlist that bridges the boundary with a
discontinuity marker and a second init-segment reference. What matters is that players ride
through it instead of failing at the boundary. By hand: restart the feed with a different `-s:v`.

**Outcome.** dash.js played through 5 of 5 resolution changes, and 6 of 6 when the change came
with a six-second outage; hls.js crossed the boundary with zero fatal errors in 6 runs. Caveat:
the HLS multivariant playlist's `RESOLUTION`/`CODECS` attributes describe only the current
Configuration, so a validator run *across* a change flags them; the designed fix belongs to a
later milestone.

One thing at the boundary to expect rather than be surprised by. The retired encode's last frames
are still on the wire when the new encode re-anchors the channel, and a mux leads with audio, so it
is the audio track they arrive on. They are **dropped rather than published**: they were numbered on
a timeline the channel has just abandoned, and nothing in a frame says which encode produced it. So
the audio position the boundary falls in can be short — a `segment.concealed` row with a `pad`
policy, on the audio track and not on the video ones — and that is the channel working. Publishing
them instead put them seconds ahead of where they belonged and cost the resuming feed a whole
position of real audio; `docs/developer-guide.md` §8.12 has the mechanism and the measurement.

**Tests.** Live: `TestAResolutionChangeKeepsBothProtocolsContinuous`
(`internal/live/reconfiguration_live_test.go`). Player:
`TestPlayersSurviveEncoderRestartAndReconfiguration` (`internal/live/player_live_test.go`).

### Time-shift and DVR seek

**Scenario.** Live viewers pause and rewind. The `window` setting says how far back a player may
seek; recent segments live in RAM, older ones spill into packs on disk, and a crash must not
corrupt them. By hand: set `window: "10m"` and drag the player's scrubber back — or add
`?nowMS=<unix-millis>` to any manifest URL to see the document exactly as it was at that instant.

**Outcome.** Segments read back from disk byte-identical to what was written. After a SIGKILL
mid-write, fully written packs survived the restart and half-written ones were cleaned up. DVR
seeks passed 3 of 3 runs on both players, with success judged by actual segment requests going out
on the network, not by the video element's word.

**Tests.** Live: `TestSpillReadThroughRestoresIdenticalBytes` and
`TestSIGKILLMidRollDiscardsFooterlessBytesAndKeepsCommittedPacks`
(`internal/live/spill_live_test.go`). Player: `TestPlayersDvrSeekRetiresInconclusiveHarness`
(`internal/live/player_live_test.go`).

### Input loss and recovery

**Scenario.** Feeds die — a cable, a network path, an encoder. Slate now stands in (section 6), so
the behaviour has two halves: say so fast, and keep publishing while it lasts. The signals that
matter are `fluxpackr_channel_state`, `fluxpackr_segments_filled_total` and
`fluxpackr_segment_freshness_seconds` — request counts stay green on a dead channel and are exactly
the wrong thing to watch. By hand: kill one ffmpeg leg (or the whole feed), watch those metrics, then
restore the feed.

**Outcome, before slate existed.** With 2-second segments, the channel reported `DEGRADED` within one
to two segment durations of the input dying — measured at t+2 s for a whole-channel kill and t+4 s
for a single-rendition kill — and freshness climbed from that instant; restoring the input returned
it to `LIVE` without a channel restart. Killing one rendition of a ladder degrades only that track
while the rest keep serving. HLS marked every missed position with `EXT-X-GAP`. One item remains open
and it is player-side: a player pinned to a dead rendition stalls on dash.js and does not recover,
while hls.js will not stay pinned to be asked.

**What changed with filler.** The presence verdict above is unchanged and still arrives first — it
is the early SLI, and the loss timeout deliberately sits behind it. What is new is what happens
next: after `filler.lossTimeout` (4 s on this grid) the missing tracks are generated instead of left
empty, the channel reaches `FILLER` rather than staying `DEGRADED`, freshness stays under a segment
duration throughout, and **no `EXT-X-GAP` is written** — there is no gap to mark. Recovery
re-anchors into a new Interval when the timestamps came back broken, which killing and restarting
ffmpeg does, through the same path the encoder-restart scenario above takes; an encoder that stayed
alive across a brief gap needs no re-anchor and the span sits inside one Interval. Measured live
against a real feed: `filler.opened` landed within 2·d of the tap closing and was dated at the loss
instant, the metric followed up to half a segment later, recovery closed the span and re-anchored
into a new Interval with no overlapping segment number, and the published bytes of twelve positions
on each side were unchanged across two reads. The player and validator half is in the always-on
entries at the end of this section.

**Tests.** Live: `TestKillingOneRenditionDegradesAndRecoversWithoutRestart`
(`internal/live/degradation_live_test.go`),
`TestALostInputFillsAndComesBackWithoutOverlappingANumber` (`internal/live/filler_live_test.go`)
and, over all four transports and both CMAF-Ingest POST shapes,
`TestAnInputThatGoesAwayFillsAndComesBackOnEveryTransport` (`internal/live/matrix_live_test.go`).
Player:
`TestPlayersKillRenditionAgainstTheKnownFinding` (`internal/live/player_live_test.go`, run via
`make live-player-diagnose`) — a diagnostic that reproduces the open pinned-player question rather
than asserting a pass. The gap-marking behavior has its own reproducer,
`TestReproducesOpenEveryPositionMarkedFinding` (`make live-diagnose`).

### Corrupted input

**Scenario.** A contribution feed is treated as hostile: bit flips, truncations, and continuity
breaks arrive eventually, whether from a flaky link or an attacker. The contract is that the
channel logs, conceals, or degrades — it never panics and never restarts, because a restart would
"survive" the corruption while silently dropping the DVR window. By hand: replay the committed
capture through `hack/tsfeed/tsfeed.py` with one of the seeded corruption plans.

**Outcome.** Across the committed corruption plan the channel's restart count stayed at zero. The
packet parsers are also fuzzed continuously (eight targets covering the TS, PES, PSI, and
elementary-stream layers, plus RTP depacketization), with no crasher currently outstanding.

Two things the contract permits that are worth expecting rather than being surprised by. `DEGRADED`
is a normal reading here — "logs, conceals, or degrades" is the promise, and a plan that corrupts
30 % of packets for thirty seconds will stop production for most of them. And **corruption can open
a new Configuration.** A bit flip inside a parameter set is indistinguishable from an encoder
legitimately changing one, so the channel accepts it, closes the current Interval `reason:
"reconfigured"`, and opens a new one — a new DASH Period and a new HLS discontinuity, from nothing
but a damaged SPS. That is neither a panic nor a restart nor a lost window, so the contract holds,
but it is the path by which corrupt input reaches the *manifest* rather than only the counters.

**Tests.** Live: `TestACommittedCorruptionPlanNeverRestartsTheChannel`
(`internal/live/corruption_live_test.go`). The ordinary lane uses the 52-second committed shape;
`make live-corruption-soak LIVE_CORRUPTION_SOAK_SECONDS=7200` proportionally stretches that same
shape, including both clean recovery phases, and gives `go test` the matching deadline. No player
test — this scenario is about the origin staying up, not about playback.

### RTP loss and reordering

**Scenario.** RTP contributes the same MPEG-TS payloads with PT=33 sequence numbers. A bounded
reorder window must put adjacent swaps back in order, declare sequence holes as loss, and keep
publishing rather than restarting the channel.

RTP is the only input with a reorder window, sixteen datagrams deep, because it is the only one
that numbers its datagrams. Plain UDP has nothing to reorder by, SRT puts its packets back in order
itself inside `latency`, and Enhanced RTMP and CMAF-Ingest arrive over TCP, which delivers in order.

**Test.** `TestRTPFeedReordersAndAccountsForLoss` uses `hack/live/rtp.cue.tmpl` and the real
`hack/tsfeed/tsfeed.py --transport rtp` sender. It requires sender evidence for both impairments,
non-zero ingest loss accounting, advancing production, a fetchable advertised position, and zero
channel restarts.

### A source clock that drifts

**Scenario.** A contribution encoder's clock is not this node's. A free-running one at a few tens of
parts per million produces media a fraction of a second longer or shorter than the wall time it
took to deliver, every hour, forever — and that is not a fault, it is what an encoder without a
locked reference does. Nothing about it should reach a player.

**Outcome.** Inside ±1000 ppm the channel absorbs the drift in *content*: it drops one frame when
the source clock is fast and pads one when it is slow, per track, one frame per frame of
accumulated drift. The grid never moves (TIME-1), no Interval opens, no DASH Period and no
`EXT-X-DISCONTINUITY` appear, and no position is concealed. At 50 ppm on a 25 fps channel that is
about four and a half corrections an hour — four frames of the ninety thousand an hour holds.

Two readings say which is happening. `fluxpackr_ingest_clock_skew_seconds` is the distance media
time currently sits from arrival time — an instantaneous one, off the last unit placed, so two
scrapes of it are not a rate. `fluxpackr_ingest_clock_skew_ppm` beside it is the *rate*, measured
over a bounded window of 16384 inter-frame steps — 655 s at 25 fps — and signed, positive for a fast
source clock; video tracks only, and absent until a track's first window closes 696 s in. A steady
ppm with a climbing seconds gauge is a drifting clock; a large flat seconds gauge with ppm near zero
is a one-off offset, which is a different thing entirely. Read a reading of a few tens of ppm with
the node's own clock in mind: the rate is measured against this host's wall clock, which NTP slews
by that much on its own — and `fluxpackr_node_clock_slew_ppm` is the series that says how much. It
is how fast this host's wall clock is running against its own monotonic clock, in ppm, signed
positive for a wall clock gaining, node-level and unlabelled. **Add it to
`fluxpackr_ingest_clock_skew_ppm`: if the sum comes out near zero, the encoder's clock is fine and
it is this node's own `chronyd`/`ntpd` you are watching — fix it here and leave the feed alone; if
the sum stays at what the skew series reads while the slew sits near zero, the encoder's clock is
drifting and NTP at the encoder is the fix.** The two are opposite actions, which is why this node
exports both. The corrections
themselves are `fluxpackr_drift_corrections_total{track,direction}`, `direction` being `drop` or
`pad`. Runbook [A16](runbook.md#a16-ingest-clock-skew) holds the alarm rules and the
arithmetic for reading the three together.

What the correction does *not* do is stop the skew: it changes the content, not the encoder's
timestamps, so a clock that keeps drifting still walks the seconds gauge steadily away from zero and
eventually into the 60 s plausibility clamp. A16 is where that ends up, and NTP on the encoder is
the fix. Past ±1000 ppm nothing is corrected at all, because one correction pays for one frame and
an order of magnitude past that bound the drift outruns the frames available to pay with. A live
channel whose clock is that far out **re-anchors** instead, once the accumulated drift passes a
segment plus the drift tolerance: a steady skew never *steps*, so the step is not what says so —
the measured slope is, and past the band where a correction could pay for it a slope is evidence
in its own right. The boundary is a real one, `EXT-X-DISCONTINUITY` and DASH Period and all, and
it repeats about every 700 s of media at 25 fps, which is how often that estimator publishes a
fresh reading. That is the channel staying on air with a periodic seam rather than drifting for
ninety minutes into the clamp, which is what it did before (#169). It is still A16's business, and
the fix is still NTP on the encoder.

**Tests.** Live: `TestAFastSourceClockIsAbsorbedInContentAndNeverMovesTheGrid` and
`TestASlowSourceClockIsAbsorbedInContentAndNeverMovesTheGrid`
(`internal/live/drift_live_test.go`), on `hack/live/drift.cue.tmpl`, fed by
`hack/tsfeed/tsfeed.py --ppm`. Pacing is the only way to reproduce a clock skew against this
packager: drift is measured against arrival, so a fast source clock is the same timestamps
delivered sooner and never a rewritten PTS. The lanes compute the corrections they expect from the
ppm the run *realised* — the feeder's own datagram count over its own elapsed time — rather than
from the number they asked for. `TestAOnePercentSourceClockReanchorsOncePerEstimatorWindow` beside
them is the out-of-band case, and it runs a window of its own (`LIVE_DRIFT_PERCENT_SECONDS`,
twenty-five minutes by default) because what it measures is a cadence: two estimator windows is the
shortest run that tells one re-anchor apart from a periodic one. All three are `make drift-soak`
rather than `make live`.

### Multicast input

**Scenario.** Broadcast facilities deliver contribution feeds as UDP multicast — one sender, many
receivers on the network. The configuration is the unicast one with a multicast group address
(`239.x.x.x`) in the input block **and an `interface` field beside it**, naming the interface to
join the group on. That field is what makes multicast different from unicast here: a group address
is not reachable through a routing-table lookup the way a unicast address is, so the interface is
stated rather than inferred. `examples/multicast.cue` is a runnable version of exactly that.

**Outcome.** On a machine that routes multicast the lane passes; whether this machine does has
changed at least once, which is why the probe re-measures every run instead of trusting a recorded
answer. Measured 2026-08-26 it reported `blocked-not-failed` — a kernel reject route for
`224.0.0/4`, so a feed could not even be sent, an environment constraint recorded as exactly that
rather than as a pass or a failure. Measured again 2026-08-27, on a different network, the same
probe sends cleanly and the lane passes.

**What a pass here does and does not cover.** The harness runs the sender and the node as local
processes on one host, so multicast datagrams reach the channel through `IP_MULTICAST_LOOP` — the
kernel's own loopback of a joined group — without necessarily crossing the wire. Turning that flag
off drops delivery to zero on the same group and interface. So a green run verifies the *product*
path (the group address and interface in the input block, the ingest joining the group, demux, and
playlists consistent across tracks) and does **not** verify the "many receivers on the network"
half of the scenario above. That is a property of a single-host lane on any machine. Verifying the
network path needs a second machine, and nothing in this repository does it.

**Tests.** Live: `TestDarwinMulticastServesConsistentPlaylists`
(`internal/live/multicast_live_test.go`, macOS-only, opt-in via `LIVE_MULTICAST_LOCALADDR`). No
player test. The opt-in is deliberate: the test never reports a pass off Darwin or without an
operator-supplied local address, because a silently skipped multicast claim would be
indistinguishable from a verified one in a green `make live` run.

```sh
LIVE_MULTICAST_LOCALADDR=$(ipconfig getifaddr en0) \
  make live RUN=TestDarwinMulticastServesConsistentPlaylists
```

### A minute on slate

**Scenario.** The feed is gone for longer than a hiccup — a minute, an hour — and the channel has to
keep publishing on the same grid, under the same init, with nothing for a player to re-initialise
on. By hand: kill ffmpeg under a playing `ffplay` and leave it dead. The picture goes to bars with
the outage clock counting, the player never stalls, and `fluxpackr_segment_freshness_seconds` stays
under a segment duration on every track, because a slate channel is producing.

**Outcome.** Across a span of more than sixty seconds: unbroken segment numbering, a byte-identical
init on both sides, no `EXT-X-GAP`, freshness held on every track. ffplay's own clock advanced
through a 96-second span with zero backward jumps over 4,923 samples, and its log carried 92 lines
of "duplicated MOOV atom, skipped": the HLS demuxer re-fetching the init on every refresh and
finding it unchanged across the switchover, which is the shared init measured by a reader with no
reason to be kind. Safari's native player and dash.js played through every transit measured; hls.js
froze on 2 of 9 (section 2).

**Tests.** Live: `TestAMinuteOfFillerIsContinuous` and
`TestALostInputFillsAndComesBackWithoutOverlappingANumber` (`internal/live/filler_live_test.go`).
Player: `TestPlayersStayContinuousAcrossAFillerSpan` (`internal/live/player_live_test.go`, via
`make live-player`).

### A flapping input

**Scenario.** A source that drops one segment in three would, without debounce, take the audience
between live and slate at the rate of the fault, and every transition is a timeline row, a metric
edge and, for some players, a visible resynchronisation. `filler.hysteresis` is the rule that a
recovery has to survive a full window before it is believed, applied in both directions from a
track's last transition. By hand: pass the feed through a UDP relay toggled 500 ms open, 500 ms
closed for 30 s — the shape `TestAFlappingInputDoesNotFlapTheChannel` drives — count `filler.opened`
rows in the log, and then watch a player.

**Outcome, the channel.** Toggling the input every 500 ms for 30 s at the 5 s default: a healthy
input saw zero transitions and zero spans; an input that was already filling saw two transitions
and one span. The criterion allowed six. That is still true, and it is the wrong place to look
(#70).

**Outcome, the audience.** A link closed half the time delivers half the frames, and no packager
publishes smooth video from that. Under `gopPolicy: "short"` — the default when this was measured,
see #89 — every position on both
tracks was completed short and recorded as `segment.concealed` — 32 rows in 30 s — and the origin
published exactly what decoded: six frames, 0.24 s, of a 2 s position. Since #70 the media playlist
lists such a position at its real duration (`#EXTINF:0.240`) rather than the grid's `2.000`; EXTINF
is the segment's duration, and a player told 2 s over a quarter second buffers the quarter second
and starves. The honest figure does not make the picture smooth: players still stall on the hole
between one short segment and the next, because nothing was published for it. `pad` holds the last
picture to the boundary and `splice` fills the remainder with slate; both keep every position full
length. A position whose *head* was lost — the boundary IDR fell in a closed window — has nothing
decodable to open on and is treated as damage from the position's start (section 6.7): `splice`
covers the whole position with slate from `.00`; `short` and `pad` have no picture to hold and
publish nothing, so the position is `EXT-X-GAP` and a 404 rather than a segment opening on a
non-sync frame. A contribution path known to flap should therefore configure `gopPolicy: "splice"`:
it is the one answer that keeps every position full length *and* gives a lost head a decodable one,
at the price of slate over the lost fraction. The default `pad` keeps the tail case full length but
still publishes nothing for a lost head. Measured under `short` and `splice` in #70.

**Outcome, a slower flap.** Six seconds off and two on, three times, then on: one span and one pair
of transitions, closed no sooner than the window after the last return. Before #71 a 2 s return
followed by silence satisfied the window while the input was still dead, and the run recorded two
overlapping spans; before #72 a frame the demux held across the cut could end the fill within a
tick of the restore.

**Outcome, an encoder that keeps reconnecting.** On SRT, eRTMP and CMAF-Ingest a closed connection
is reported at once, so the first cut fills without waiting for the loss timeout. After that, a
source that reconnects every three to five seconds and delivers two seconds of media per connection
never reaches the 5 s window: the channel stays on the one span the first cut opened, while each
reconnect's media still reaches it. With `attemptsPerMinute: 8` (sixteen on CMAF-Ingest, which
counts one request per track) the door admits eight connections a minute, the first connect
included, refuses the rest, and admits the source again once the minute has passed. Measured in #362
on all three doors. With the hysteresis forced to zero, the same flap produced fifteen transitions
and seven or eight spans.

**Tests.** Live: `TestAFlappingInputDoesNotFlapTheChannel` (`internal/live/filler_live_test.go`),
which since #70 also fetches every short-concealed position still in the window and holds its media
duration to its EXTINF within one frame, and every video segment's first sample to a sync sample;
`TestAReturnShorterThanTheWindowDoesNotEndTheFill` (`internal/live/hysteresis_live_test.go`); and,
over all four transports with the three doors' attempt bounds,
`TestAFlappingSourceDoesNotFlapTheChannelAndIsRefusedByABoundDoor`
(`internal/live/matrix_live_test.go`).

### Audio-only loss

**Scenario.** The audio encoder dies and the video keeps arriving. Every fill decision is per track,
so the channel should fill audio after the loss timeout, leave the picture alone, and say `DEGRADED`
rather than `FILLER`. The one thing this scenario needs from the topology is that video and audio
arrive on separate inputs, which is why `hack/live/filler.cue.tmpl` puts them there: on a template
where audio rides the video leg, cutting one cuts both and the state is unreachable. By hand: run
the quickstart feed as two ffmpeg processes on two ports, one track each, and kill the audio one.

**Outcome.** Audio filled, video live, `DEGRADED` throughout, no `EXT-X-GAP` on either track, and no
max-filler alarm however long it lasts. Ten of ten runs since #21 closed; before it, one run in five
advertised a gap over an audio position the origin served, which is the finding that gave the
deadline backstop, both renderers and the fill one shared frontier.

**Tests.** Live: `TestKillingTheAudioStreamAloneFillsAudioAndLeavesThePictureLive`
(`internal/live/filler_live_test.go`).

### The dead-channel deadline

**Scenario.** An operator with someone on call wants to be paged when correct behaviour has gone on
long enough to be a dead channel. `filler.maxDuration` is that number; reaching it raises
`fluxpackr_filler_max_duration_exceeded` and changes nothing else. Slate keeps flowing and the state
stays `FILLER`. By hand: set `maxDuration: "30s"`, kill the feed, and watch the gauge.

**Outcome.** At a 30 s deadline the alarm rose at 31.0 s and 31.1 s **after the channel went wholly
on filler**, inside one evaluation tick, with slate still being published past it and no fifth
channel state appearing. That instant is the one the deadline measures from, and it is not the
instant the feed died: the wall-clock delay from the loss is this plus `lossTimeout` and the
switchover, both of which the channel document sets. Measured by hand on a two-input channel at the
defaults, the page landed 35.0 s after the input was cut — 5.0 s to reach `FILLER`, then the 30 s.
The alarm line says which it means, in its own words: `elapsed=30.000001s since=<the FILLER change>`.
The second arm is the decision worth knowing about: 45 s of filled audio beside live video on the
same channel raised nothing, because the deadline measures the *wholly*-on-filler span (section
6.4).

**Tests.** Live: `TestAChannelWhollyOnFillerAlarmsAtItsDeadline`
(`internal/live/filler_live_test.go`), on `hack/live/filler-deadline.cue.tmpl`.

### Cold start with no feed

**Scenario.** A channel is declared before its contribution exists — a new event, a feed that will
be patched through in an hour — and the operator wants it on air on slate now, adopting the real
feed when it arrives. By hand: start `examples/cold-start.cue` with no ffmpeg at all (section 6.5).

**Outcome.** On a real node the channel reached `FILLER` within eleven seconds of process start with
`LIVE` never having been 1, and the multivariant playlist advertised `RESOLUTION`, `FRAME-RATE`,
`CODECS` and `CHANNELS` from the declaration alone. Apple's validator was clean over a stream that
was slate from its first byte, three runs. The first measurement found a position advertised before
the fill had written it (#23, one cold start in eight). With the fill now starting at the
Configuration's handover rather than at the clock, a sweep of the channel's start phase across one
whole grid position went from 8 of 20 runs failing to 0 of 20.

**Tests.** In-process: `internal/channel/coldstart_test.go`. Live:
`TestAColdStartedChannelServesSlateAndAdoptsItsEncoder` (`internal/live/matrix_live_test.go`) over
all four transports, and `TestAColdStartedHEVCChannelServesSlateAndAdoptsTheEncoderThatJoinsIt`
(`internal/live/coldstart_live_test.go`) for the HEVC slate. Each measures slate published within
GEN-5's ten seconds, the channel held past the strict start deadline with its route still offered,
and the encoder adopted with one discontinuity and no restart.

### A written-down loss timeout

**Scenario.** `examples/filler.cue` raises `lossTimeout` to `10s` for a feed known to hiccup. Above
the derived default the deadline backstop reaches the first positions of the outage before the fill
is entitled to them, and section 6.1 says what that costs: a marked hole at the head of the span.
What must never happen is the gap being taken back, a position advertised `EXT-X-GAP` and later
advertised without it, which Apple's validator calls CRITICAL and hls.js treats as fatal.

**Outcome.** At `10s` on a 2 s grid: the positions in that band were marked (six across the two
tracks), all answered 404, none was ever unmarked, and `mediastreamvalidator` was clean through a
live→filler→live transit (107 and 108 of 110 segments, the rest the hole it is told to skip). At the
derived 4 s: zero positions marked, 110 of 110 segments, zero messages. The first measurement,
before
#21, was four CRITICAL MUST-fix findings at `10s`.

**What a player does with the hole, which is the part a clean validator does not tell you.** Measured
by hand at `10s` with hls.js: one `bufferStalledError` as the buffer drained into the band, then
exactly one non-fatal `fragGap` per marked position — five errors for five marked positions — and
playback continued. **Every one of them is correct behaviour**: `fragGap` is hls.js recognising an
`EXT-X-GAP` and skipping it, which is what the marking is for. But the viewer sees a stall the length
of the hole, and an operator reading a player log for the first time sees six errors on a channel that
is working as designed. A run at the derived timeout produces none of them, because the band is empty.
The playlist history was also checked rather than sampled — 9540 revisions across 150 positions, with
no position's marking ever changing in either direction.

**Tests.** Live: `TestAGapIsNeverTakenBackAtAnyLossTimeout` (`internal/live/filler_live_test.go`),
on `hack/live/filler-slow.cue.tmpl`, and `TestAWedgedSourceIsEndedByWhicheverClockIsShortest`
(`internal/live/matrix_live_test.go`), which freezes the encoder with SIGSTOP on each transport and
measures which clock ends the silence: SRT's 5 s peer-idle timeout, the Enhanced RTMP door's own
`idleTimeout` (also 5 s by default), the CMAF-Ingest door's own `sourceIdleTimeout`, or the
channel's `lossTimeout` on UDP, the one transport with no door-side clock. The CMAF arm is run
twice, once with the bound switched off, so that "this door has a clock" and "this knob is what
provides it" are separate measurements. `readTimeout` is no longer part of that answer: it is a
deadline on the whole request rather than on an idle read, and until #237 it was also recorded as
`fragment-malformed` and bought the outage nothing. Hermetic:
`TestNoGapIsAdvertisedOverAPositionTheOriginServes` (`internal/channel/gap_test.go`), at three loss
timeouts.

### Two hours of periodic loss

**Scenario.** The soak the milestone owes: an input that goes away and comes back on a cycle for two
hours, with memory and goroutines sampled once a second, and the span count checked against the
cycle count so the run cannot pass by measuring a healthy channel.

**Outcome.** 102 cycles produced exactly 102 spans opened and 102 closed. Resident memory settled at
46.8 MB once the ring had filled and finished the run at 38.4 MB; goroutines went from 29 to 27. A
leak of one generator cursor or one timeline span per cycle would have been arithmetic in 102 and
was not there.

**Tests.** `make filler-soak FILLER_SOAK_SECONDS=7200` runs
`TestAFillerChannelSoaksThroughPeriodicLoss` (`internal/live/filler_live_test.go`); the target
refuses a window too short to hold two cycles.

## 8. Operating it

| Port | Purpose | Endpoints |
|---|---|---|
| `:8080` (control) | operators only | `/healthz`, `/readyz`, `/metrics`, `/api/streams`, `/api/config`, `POST /api/config/validate`, `PUT /api/config`, `PUT\|DELETE /api/config/channels/{id}`, `PUT\|DELETE /api/config/templates/{id}`, `/` (the UI), `/ui.css`, `/preview.jpg`, `POST /config/channels/{id}`, `POST /config/templates/{id}` (the UI's own forms) |
| `:8081` (public) | players/CDN only | `/channels/{ch}/hls/index.m3u8`, `/channels/{ch}/hls/{track}.m3u8`, `/channels/{ch}/dash/manifest.mpd`, `/channels/{ch}/dash/timeline.mpd`, `/channels/{ch}/{configID}/{track}/init-{v}.mp4`, `…/{number}.m4s`, `…/time/{time}.m4s` |

**Compression on the public port is negotiated, and only for the documents.** A player or CDN that
sends `Accept-Encoding: gzip` gets the MPD, the timeline MPD, the multivariant playlist and every
media playlist back `Content-Encoding: gzip`; one that sends nothing, or `gzip;q=0`, gets the same
bytes uncompressed. All four documents carry `Vary: Accept-Encoding` either way, so a cache in front
cannot hand a compressed body to a client that did not ask for one.

Init and media segments are **never** compressed, even when the same client offers gzip on the same
connection. They are already compressed, so the CPU would be spent per request for nothing — and an
encoded segment is no longer byte-addressable, which would break range requests and defeat CDN range
caching. If you put a reverse proxy or a CDN in front of the origin, configure it the same way:
compress by content type, never by listener.

```sh
curl -sD- -o /dev/null -H 'Accept-Encoding: gzip' \
  localhost:8081/channels/demo/hls/index.m3u8          # Content-Encoding: gzip
curl -sD- -o /dev/null -H 'Accept-Encoding: gzip' \
  localhost:8081/channels/demo/1/v720/init-1.mp4       # no Content-Encoding, by design
```

**Every delivery URL answers `HEAD` as well as `GET`**, which is what a CDN and Apple's validator use
for freshness checks, cache revalidation and content-type probes. The headers are the ones the `GET`
would send, including the compressed `Content-Length` when gzip was negotiated, so a cache that stores
the answer to one and serves it for the other stays correct.

One asymmetry is worth knowing, because it is not a defect: a `HEAD` on a media segment carries no
`Content-Length`, exactly as its `GET` does not. A segment is streamed while it is still being
written, so its length is not known until it is complete — and a `HEAD` states what the `GET` would,
rather than waiting for the segment to finish in order to have a number to print. Init segments and
all four manifests do carry a length.

**The five mutating API routes are transactions**, and every one of them requires `If-Match`. Take
the `ETag` off `GET /api/config`, send it back, and the node either applies the whole document or
refuses it entirely: a document that does not validate reaches neither the file nor the running
channels, and the response body is the per-channel plan — which channels restart, which update, and
which were not touched. A stale `If-Match` is a 412 carrying the current tag, so an operator who
lost a race retries rather than overwrites.

**Which file gets written.** A node's configuration is a precedence chain — built-in defaults, then
whatever files and flags you gave it — and a transaction has to write exactly one of them. The rule
is: if the chain holds **one** file, that file is the writable one; if it holds several, exactly one
must be marked writable. None marked, or two, and the node refuses to write at all and names the
files — `this node has no configuration document it may write`, with the reason. A source that is
not a file cannot be the writable one whatever it is marked.

Two consequences worth knowing. The document that is written back is **your own CUE**, not the
effective rendering — your comments, your templates and your field order survive an edit made through
the API or the page. And the write is atomic: a temp file in the same directory, then a rename, so a
reader sees one document or the other and never a mixture.

**The UI edits too**, through the same transaction. Open a channel, follow *edit*, and what is in
the textarea is the operator's own CUE — the channel's declaration as the file holds it, not the
effective rendering, so a channel built from a template still says so and the template is editable
in its own right. The save is refused whole exactly as the API's is, and the form is redrawn with
the errors beside it and nothing written. The delete is a button and never a link, because a link
preloader would delete a channel.

**Opening the UI.** Everything on `:8080` except `/healthz` needs the bearer token when one is
configured, and that includes the UI page, its stylesheet, its thumbnails and its forms. A browser cannot supply
a bearer token on its own — there is no login page and no `?token=` — so either bind the control
listener to loopback with no token and reach it directly or over a port-forward, which is the
default, or put a proxy in front that authenticates you and sets the `Authorization` header. The 401
you get otherwise says so, and the page's forms post back through whichever of the two delivered the
page. `docs/runbook.md` section 10 is the full posture.

The proxy is not the only way to get TLS on this listener any more: the control listener can
terminate its own, in either of the two modes below. That answers confidentiality; it does not
answer authentication, and a browser still cannot send a bearer token on its own.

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
  at, and it is the answer to "which of these two channels is that publisher reaching". It **never
  carries a credential**: an SRT passphrase and an eRTMP stream key are secret references the node
  resolves for the door, and no input rendering can contain one.
- **`timeline_inherited`** is the **channel's anchor** and not the input's transport. It is true
  exactly when the channel declares `anchorSource: "cmaf-ingest-tfdt"`, and it then says the grid is
  built from the fragments' `tfdt` rather than estimated from when bytes arrived. A CMAF-Ingest
  input on a channel that declares no `anchorSource` reads **false**: such a channel is on the
  default arrival-time anchor and estimates its grid like any other, whichever door the bytes came
  through. The two behave differently under a restarted encoder — the 60 s plausibility clamp is off
  entirely on the inherited anchor (runbook, [A16](runbook.md#a16-ingest-clock-skew)) — so this is
  the field to read before deciding whether a timestamp problem is yours or your encoder's.
- **`srt_latency_ms`** is the TSBPD delay the input's most recent SRT connection **negotiated**,
  in either mode (#272). SRT uses the larger of the two ends' values, so it can be higher than the
  `latency` you configured, and it is the number that adds to latency to air. It is absent on every
  other transport and before an SRT input's first connection, and it keeps its value across a
  disconnect until the next connection replaces it. `fluxpackr_ingest_srt_latency_seconds` is the
  same number as a metric.
- **The four arrival fields are absent on eRTMP and CMAF-Ingest**, and that absence is the honest
  answer rather than a gap: those two doors deliver access units rather than datagrams, so there is
  nothing to count. A live input on one of them is a description with no rate, and its liveness is
  read from the channel's `freshness_seconds` and `state`. A rate of zero would mean the opposite —
  a metered input that has stopped delivering — and that case is flagged by `stale`.

The block is there before the first byte and after the last one, because it is built from the
declaration: a channel that is `failed` because its encoder never arrived still names the address it
was waiting on, and so does one that was `rejected` at admission. The detail page on `/` renders the
same three columns beside the rates.

### TLS: three modes, and the first one is no TLS

**Four of the node's five listeners can terminate TLS, and they choose independently** — a `tls`
block hangs off the listener, not off the node. The control and public listeners, and the Enhanced
RTMP and CMAF-Ingest doors. The fifth, the SRT door, is the exception and it is refused at load
rather than accepted and ignored: SRT carries its own encryption, negotiated in the handshake from
`passphraseRef`, and terminates no TLS, so a `tls` block there would be a setting the node took and
did nothing with. The absence of the block is the first mode, plaintext, which for a
delivery origin behind a CDN is usually the right answer. `mode: "static"` loads a `cert` path and a
`keyRef` for a certificate the deployment already manages. `mode: "acme"` obtains and renews its own,
and needs `domains`, `email` and `storage` — the loader refuses a document missing any of them.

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

The certificate path is a path because a certificate is not a secret — it is the half of the pair
handed to every client that connects. The key is a `#SecretRef`, the same shape as the bearer token,
so it is never a literal in the document. **And TLS does not make the token optional:** the two
settings answer different questions — TLS says who may *see* the traffic, `auth` says who may *send*
it — so the startup refusal for a non-loopback bind with no token is unchanged by a `tls` block.

`docs/runbook.md` [section 10](runbook.md#10-security-posture) is the full posture: what each mode is
for, why `email` and `storage` are refused rather than defaulted, the ACME fields for a node behind a
port forward or a private CA, and the two certificate metrics to alert on.

### How many channels a node takes

Two numbers, both on `node`, and a channel has to pass both:

```cue
node: {
    maxChannels: 50   // the default
    maxUnits:    700  // the default
}
```

`maxChannels` counts. `maxUnits` prices, because channels are not uniform — a four-rung HDR ladder
behind three inputs is one channel exactly as a single-track SD channel is, and the difference
between them is the difference between a node that is comfortable and one that is thrashing. Each
channel is weighed from its declaration alone: a floor per channel, a term per track bucketed by the
bandwidth it declares, a term per input bucketed by transport. The weight table is in
`docs/runbook.md` section 9 and is generated from the constants, so it cannot drift from them.

A channel that does not fit is **refused, not admitted and left to degrade**, and the refusal says
which gate it hit — `at_capacity` when the slots are full, `over_budget` when there is a slot free
and not enough budget. `over_budget` carries its arithmetic: what this channel weighs, what is
already used, and the ceiling. The rest of the node keeps serving; nothing running is disturbed.

The defaults are sized so that a node of **reference channels** — one HD video rendition, one audio
track, one UDP input, fourteen units — reaches both gates at the same channel. A node of heavier
channels reaches the budget first, which is the point. Watch `fluxpackr_node_units_used` against
`fluxpackr_node_units_budget` — the budget gauge is read from the live configuration at scrape time,
so it follows a SIGHUP — and the runbook argues when to raise which gate.

**How long a node has been shown to run.** `make scale-soak` runs twenty channels for three hours by
default, not the multi-day window OPS-3 asks for: a decision of 2026-09-12, and the requirement is
carried as not met rather than redefined. `make scale-soak SCALE_SOAK_SECONDS=259200` is the 72-hour
run, and none is recorded. The three-hour run is clean — goroutines and file descriptors flat, RSS
within 0.15% across its second half (`docs/internal/m3-node-at-scale-verification.md`, criterion 7).

The metrics to alert on, in order of usefulness:

- `fluxpackr_segment_freshness_seconds` — seconds since each track completed a segment. **This is
  the liveness signal**; request histograms stay green while a channel is silently dead. (A
  stricter definition — time since the last published segment's nominal end — is planned for a
  later milestone.)
- `fluxpackr_channel_state` — the per-channel content state (`LIVE`/`FILLER`/`DEGRADED`/`STOPPED`),
  plus `fluxpackr_channel_state_time_seconds` for time-in-state.
- `fluxpackr_segments_filled_total`, `fluxpackr_filler_max_duration_exceeded` — the filler pair:
  which track is on slate, and whether the channel has been on slate long enough to call it dead.
  `docs/runbook.md` A1 to A3 are the rules for both.
- `fluxpackr_segments_missed_deadline_total` — now only the positions the filler could not cover.
  Through an ordinary outage on an AVC/AAC channel it moves by one per track — the position the
  loss landed in, completed short by the backstop — and then stays flat, so it is no longer an
  outage signal on its own; `docs/runbook.md` [A6](runbook.md#a6-unfillable-deadline-misses) says
  what to read instead.
- `fluxpackr_track_missing` — per-track input presence; the ladder's early warning.
- `fluxpackr_reanchors_total`, `fluxpackr_pts_implausible_total` — upstream encoder health.
- `fluxpackr_units_unanchorable_total` — media this node could not anchor although the timestamps
  were sound; it says to look here, not upstream.
- `fluxpackr_spill_resident_bytes`, `fluxpackr_time_shift_depth_seconds` — the DVR tier.

## 9. Restarting a node: what survives, what does not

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
  holds with the seconds the process was down marked as a gap behind the live edge. Measured on the
  spill lane: thirty positions of advertised window before the stop, thirty after it, and an outage
  of one position in the ordinary case.
- **Edit the declaration across the deploy** — `segmentDuration`, the track set, a codec — and the
  channel mints a namespace of its own instead: a window that refills from the live edge, and the
  previous run's bytes playable only by a client already holding the old init.
- **A client at the live edge sees one of two things**, decided entirely by its own retry policy: a
  stall of roughly the restart plus one segment if it keeps asking, or a dead player needing a page
  reload if it does not. Safari's native HLS engine retries and resumes; hls.js and dash.js at their
  defaults conclude the rendition is gone. The retry is the client's obligation, and `hack/player`'s
  page does not meet it. A manifest requested after the new Configuration opens but before its first
  segment completes is held open until that segment exists, at most one and a half segments plus
  half a second, and then answered with the segment listed, so a player that loads in that second or
  two starts normally instead of failing on an empty document (#338). A CDN in front needs an origin
  read timeout longer than that hold. A client that already treats the `404` as transient needs
  nothing more.

So if viewers seek — a DVR product, a catch-up product, anything where the scrubber is part of the
offer — configure `node.segdir` with a `segdirQuota` the volume can actually hold **before** the
deploy, not during it, because the window that survives a restart is the window the previous run
already committed. Drain one node at a time either way, and drain it rather than killing it:
`docs/runbook.md` [section 13](runbook.md#13-draining-a-node) is what a drain does, what it seals and
how to size `drainTimeout` for it. `docs/developer-guide.md` §8.8 to §8.11 are the mechanism — the
namespace floor on the volume, the `.configuration` record, what each manifest can say about the
hole, and which of it changes under HA.
