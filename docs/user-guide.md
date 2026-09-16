# fluxpackr — User Guide

*Written against Milestone 1, 2026-08-31; section 6 and the filler notes through the rest of the
document added for the M2 slate-resilience epic, 2026-09-02, and revised on 2026-09-06 after that
epic merged with its verification record. Assumes no prior knowledge of the project.*

fluxpackr is a live video **origin packager**: a single Go binary that takes a live video feed from
an encoder (MPEG-2 TS over UDP or RTP today) and serves it to players as **DASH and HLS** — the two
streaming formats browsers, phones, and TVs actually play. You point an encoder at it, and it gives
you URLs a video player can open.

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

Milestone 1 is the "end-to-end pipe". Inside that scope, the pipeline is real and verified.

**Works now:**

- Ingest: MPEG-2 TS over **UDP unicast, UDP multicast, and RTP**. Input parsing is fuzzed and
  hardened — a corrupted feed logs and degrades, it never crashes the process.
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
  boundary, and anything else is an ordinary Configuration boundary. Expect the boundary for video:
  matching is byte-identical parameter sets, and no ordinary encoder writes this build's.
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
  AVC channel's once a real encoder has joined — section 6.5's HEVC cold start measures it.
- **HEVC slate is frame-accurately timecoded and AVC slate is not.** Every generated HEVC picture
  carries a Time Code SEI, so a monitoring probe reads the grid position out of the bitstream
  instead of reading the burnt-in clock (GEN-6). AVC carries none, and the reason is the codec
  rather than this packager: H.264 puts the clock in `pic_timing` behind a VUI flag the live encoder
  either set or did not, and no tagged hi264 release builds one — `GeneratePicTimingSEI` is on
  untagged `main` only. On an AVC channel the `No input HH:MM:SS` overlay is still the only clock.
- **No SRT, RTMP, or CMAF-Ingest input** (M3). No DRM/encryption (M4). No ad insertion (SCTE-35
  passthrough decoding exists in demux, but no SGAI). No subtitles/captions rendering. No low-latency
  modes (LL-HLS parts / LL-DASH). No FAST channels, no multi-node HA, no MoQ. There is no code for
  any of it, and no empty package standing in for it either: each arrives in the milestone that has
  a consumer.

**Known rough edges you may hit:**

- A player pinned to a rendition whose input died stalls on dash.js and does not recover; the origin
  marks the gap correctly throughout. hls.js cannot be held there — it drops the pin and leaves the
  dead rendition — so what hls.js does when it *cannot* leave is not something this build can
  measure. Both are player-side behaviours.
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
  segmentDuration: "2s"      // the grid's step — the encoder's IDR cadence must match it
  chunkDuration:   "500ms"   // sub-segment chunks readable at the live edge
  window:          "60s"     // how far back players can seek; sizes the RAM ring
}
```

Three rules worth knowing before they surprise you:

- **Track names are storage keys.** They appear in every segment URL. Two inputs may not declare the
  same track name — that would be two byte streams competing for one key, and the channel refuses it.
  For the same reason a name ending in `-iframe` is refused outright: that is how the node names the
  I-frame track it derives from each video rendition, below.
- **Bandwidths are floors, not truth.** HLS requires the declared `BANDWIDTH` to be the real peak,
  so manifests state `max(what you declared, what the segments actually weighed)`.
- **`startPolicy: "strict"`** (the default): at startup, a declared track whose input never arrives
  fails the channel and names the track — the likely cause is a wrong port, and going on air with a
  silently thinner ladder would hide it. Once running, the rule flips: a rendition lost mid-stream
  degrades and the rest keep serving.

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

### Scrubbing: the I-frame playlist you did not configure

Every video rendition you declare is published beside a second, derived track, and there is no field
for it because there is no decision to make: its segment at each grid position holds that position's
first picture — a keyframe, because every segment opens on one — and nothing else. The HLS ladder
names it with an `EXT-X-I-FRAME-STREAM-INF`, and a player uses it to paint the frames a viewer sees
while dragging the scrub bar. It is what Apple's authoring specification asks for, and without it
`hlsreport` records a Must Fix.

What you can see of it:

- **One more track name per video rendition**, spelled `v1080-iframe` beside `v1080`. It appears in
  the delivery URL space exactly as any track does — `…/hls/v1080-iframe.m3u8`,
  `…/{configID}/v1080-iframe/{number}.m4s` — so a CDN needs no new rule and the origin has no new
  route.
- **One more init and one more key namespace per rendition**, and twice as many video segment
  *objects*. The bytes are small — one picture rather than a position, measured at about 7% of the
  parent's segment on a 2 s grid — but if you size storage by object count rather than by bytes,
  count it.
- **No `AVERAGE-BANDWIDTH` on its `EXT-X-I-FRAME-STREAM-INF`**, where every ordinary variant carries
  one. That attribute is the *average* segment bit rate rather than a ceiling, and a multivariant
  playlist is read once at startup — so the only figure the origin could state is the mean of the
  first segment or two, kept for the rest of the session. One keyframe per position is a noisy
  enough sample that Apple's validator measured that frozen mean 10.88% out over five minutes.
  `BANDWIDTH` is there, and being an upper bound it is the number a player scrubbing needs.
- **Nothing in `/api/streams`, nothing in the metrics, and nothing in readiness.** A derived track
  is not a track a viewer plays end to end, so it raises no freshness series, no filled counter and
  no state of its own: a channel's health is decided by the renditions you declared. Its playlist
  carries the same `EXT-X-GAP` and `EXT-X-DISCONTINUITY` markers its parent's does, from the same
  rows, so the two documents never disagree about which positions exist.
- **Nothing in DASH.** There is no trick-mode AdaptationSet: DASH's signalling for this is a
  different mechanism, and publishing a rung that decodes as one picture every two seconds would be
  worse than publishing nothing.

### Colour in the manifests, and what you cannot configure

There is no colour field in a channel document, and there is not going to be one. Everything both
manifests say about colour is read out of the bitstream's own sequence parameter set — the VUI's
`colour_primaries`, `transfer_characteristics`, `matrix_coeffs` and `video_full_range_flag` — so the
only way to change what a manifest states is to change what the encoder sends. An operator who could
type a transfer function into a configuration file could type the wrong one, and a player tone
mapping against a declaration its own decoder disagrees with is worse off than one told nothing.

What appears where:

| Document | What it carries | When |
|---|---|---|
| HLS `EXT-X-STREAM-INF` | `VIDEO-RANGE=SDR`, `HLG` or `PQ` | **always**, on every video variant |
| MPD video `AdaptationSet` | three `SupplementalProperty` descriptors — `urn:mpeg:mpegB:cicp:ColourPrimaries`, `…:TransferCharacteristics`, `…:MatrixCoefficients` — each carrying the code point as its `@value` | only when the bitstream described its colour |
| every video init segment | a `colr` box, and `mdcv` and `clli` when the stream carried the HDR SEI messages | `colr` always; the other two only when declared |

`VIDEO-RANGE` is derived from the transfer characteristics alone: 16 is SMPTE ST 2084 and renders
`PQ`, 18 is ARIB STD-B67 and renders `HLG`, and every other code point — BT.709's 1, BT.601's 6, and
the 2 the standard says to infer for a stream that described nothing — renders `SDR`. The primaries
do not enter into it, which surprises people: a BT.2020 stream on a BT.709 transfer is a wide-gamut
SDR stream, and it is `SDR` here. The attribute is written even on an all-SDR ladder, where the HLS
Authoring Specification only permits it rather than requiring it, because a variant with no
`VIDEO-RANGE` leaves a player inferring one.

The asymmetry in that table is deliberate. HLS enumerates three ranges and SDR is one of them, so a
variant can state the SDR case honestly; DASH has no "unspecified" descriptor and no SDR default, so
a stream that described no colour gets no descriptors at all rather than three saying "unknown". Do
not read a missing CICP triplet as "this content is Rec. 709" — read it as "the encoder did not say".

**One colour volume per channel is the assumption.** A ladder mixing a PQ rendition with an SDR one
is not a supported configuration and is not tested. HLS would render two different `VIDEO-RANGE`
values without complaint, which is a ladder no client can switch within sensibly; the MPD is where
it stops, because one AdaptationSet carries one set of descriptors and there is no honest way to
write two, so such a channel is refused by name with both track names in the message. The rule is
not enforced where you would want it caught, which is configuration validation, and it is not
enforced there because the colour is not in the configuration to check. Feed one ladder from one
encoder at one set of colour parameters, which is what every real ABR ladder already is.

This is not tone mapping and not a colour conversion. Nothing here reads a pixel: these are integers
copied out of the encoder's VUI into the two places a player looks for them.

### HDR for Apple clients: a companion SDR channel

**A client that cannot show PQ may refuse it rather than tone-map it, and Safari does.** One HDR10
channel, one tab, the same bytes, dragged between two screens under Safari 26.6 on macOS: on the
built-in display, where the `(dynamic-range: high)` media query answers true, playback reached
`readyState` 4 with 614 frames decoded and none dropped; on an external sRGB monitor, where the same
query answers false, the element stayed at `readyState` 1, decoded nothing, and reported
`MEDIA_ERR_DECODE`. Both readings came from the same channel in the same session, which is what
makes the refusal a decision about the display rather than a fault in the stream. One display and
one Safari version were measured, so take it as the behaviour to design against and not as a rule
that must hold on every SDR screen.

**So an HDR deployment here is two channels, one HDR and one SDR, from two encodes.** Both are
ordinary channels in the same document, each fed its own ladder at its own colour parameters, and
each publishing its own manifests. Which of the two a viewer gets is the client's decision or the
page's, never the packager's: this node publishes what it is fed and knows nothing about the screen
at the other end. `(dynamic-range: high)` is the query to decide it on. The `video-dynamic-range`
form is not usable for it: in Safari 26.6 it answered false for both `high` and `standard` on both
screens, which cannot be true of either.

**The capability APIs cannot make this decision, and will answer confidently anyway.**
`MediaCapabilities.decodingInfo` reported `supported: true` for the PQ stream on the very display
that then threw `MEDIA_ERR_DECODE`. It and `canPlayType` both describe the decoder, which is
display-independent, so neither knows what the page is being shown on. A client-side selection built
on `decodingInfo` sends exactly the viewers who cannot play the HDR stream to it.

**A lone HDR channel is also not a conformant presentation for Apple devices.** The HLS Authoring
Specification is explicit at 1.24: "For backward compatibility, SDR streams MUST be provided." Its
counterpart is 9.16 — "The VIDEO-RANGE attribute MUST be specified unless all variants and
renditions are SDR." — which this packager meets whatever you feed it, because it writes
`VIDEO-RANGE` on every video variant unconditionally. The SDR streams are the half configuration
cannot supply on your behalf: they come out of an encoder, so they come from a channel.

The shortcut this invites — one channel carrying an SDR rendition beside the PQ one — is the
configuration refused above, and **One colour volume per channel is the assumption** says why that
refusal stays. Authoring 1.24 does not weaken it: the requirement is that SDR streams be provided,
not that they share a ladder with the HDR ones. A mixed ladder would also be a poor answer to this
problem, since the viewers it is for are the ones who should never reach the HDR variant at all.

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
argument for each; the reference commentary lives in `internal/config/schema/channel.cue`.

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

**Raising it above the default costs the head of the span, and this is the one sharp edge in the
block.** A timeout longer than two segment durations leaves a band of positions — `lossTimeout` minus
2·d, so three positions on a 2 s grid at `"10s"` — that are marked `EXT-X-GAP` and answer 404 rather
than carrying slate. They are marked honestly and the marking is never withdrawn, so a player skips
them or falls back to another rendition (ADR-0012); nothing is served that the manifest denies, and
nothing is denied that the manifest offers. But they are a hole, at the front of exactly the outage
the longer timeout was set to ride out — and the skip is not silent. Measured with hls.js: one
non-fatal `fragGap` per marked position, preceded by a `bufferStalledError` as the buffer drains into
the band, and a visible stall the length of the hole. That is the marking working, not failing, but
it is what the channel's viewers and its player logs will show.

The reason is the deadline backstop. It rules a position missing once the clock is two positions past
it, and the fill will not write below what the backstop has already judged — those two rules meeting
at one number is what stops a gap ever being advertised over bytes the origin serves. A timeout
longer than the backstop's grace hands the positions in between to the backstop before the fill is
entitled to them. At the derived default the band is empty, which is why every example in
`examples/` is unaffected. Issue #25 carries the measurements and the fix that would remove the edge
rather than document it. A position's mark never changes once it is listed: whichever producer moves
above a position nobody has ruled on records the missing span before its own first chunk lands, so
no playlist can list a position whose fate is undecided (#27 — before it, a position whose boundary
IDR the cut took was listed unmarked for one poll and marked on the next).

Hysteresis is what keeps a flaky source from taking the audience between two sources at the rate of
the fault. It is applied in both directions from a track's last transition, so "at most one
transition per window per track" is a property of the machine rather than a hope about the input.
A recovery is believed when real media has flowed for the whole window with no silence that
presence's own threshold (d minus the poll interval) would have reported on a live track; a return
that stops short of the window, however far short of `lossTimeout` the silence after it stays,
starts the next attempt from scratch (#71). The run is counted from the first unit stamped after
it last broke: a frame the demux was holding when the input died is flushed at the resume with its
pre-cut arrival stamp, and cannot start it (#72). So one outage is one span and one
pair of transitions, and `filler.closed` is never logged sooner than `hysteresis` after the input's
last return — the flap test toggles the input every 500 ms for 30 s at the 5 s default and observes
exactly one transition, and the 6 s off / 2 s on test observes one span. Zero is legal and means no
debounce; it is a test-shaped value rather than an operational one. The cost is paid in the other
direction and it is real: the channel stays on slate for the whole window after the feed is
genuinely healthy again.

**Where the slate ends and the feed begins.** The fill writes whole positions, and a position it
wrote is its own. The tick fills up to the position the clock is in, while the returning media lands
at the position its own timestamps map to — later than the clock by the anchor's snap residual, up to
one d — so on every recovery the fill has already reached the position the feed comes back into.
Media for a position the fill wrote is dropped, and the live run begins at the first position the
fill did not write: at most two positions after the return. From the first returning unit on, the
tick stops running ahead of the feed — while real media is flowing on a track the generator writes
only the positions the feed skips — so the picture is back within a position or two even though
`channel_state` stays `FILLER` for the window, and `fluxpackr_segments_refused_total` does not move
on a recovery. It did before #79: every recovery on a healthy feed refused one or two positions per
track, because the fill had completed them, and tripped runbook A7's zero-tolerance ticket with no
upstream cause; media returning into the position the fill still held *open* was appended behind
the slate — a hundred frames in a fifty-frame position — and nothing counted that at all.

Both thresholds are evaluated on the tick the packager already runs twice per segment. There is no
timer and no separate goroutine, which is why every threshold is exercised against a scripted clock
rather than by sleeping.

**A transport-level loss is authoritative — where the transport can see one.** GEN-7 and MEDIA-2
specify that `SourceLost` drives the switchover directly, since a closed socket is a fact rather than
an inference, and since #14 that path is wired to the running channel: an event-bearing loss opens
filler without waiting out `lossTimeout` at all.

On UDP and RTP it almost never fires, and that is the transport rather than the wiring. They are
connectionless: a sender that goes away produces no read error, the socket stays bound and silent,
and there is nothing for the source to report. So on this milestone's transports the ordinary outage
still travels the silence clause and still costs a full `lossTimeout` — a killed encoder and a wedged
one are detected the same way, by the silence itself, and reach the same state. What the wiring buys
today is bind failures, read failures and the rebind after each; it becomes the ordinary path with
SRT and enhanced RTMP in M3.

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
  "Matching" means byte-identical parameter sets, so a stream with identical records but a different
  frame rate would keep the declared grid — unreachable in practice, and stated rather than enforced.
- A declared `frameRate` is also **what the grid is built with**, so a declared channel locks its
  rate on its first frame rather than after sixty of them. It is checked as well as taken: a stream
  whose own inter-frame steps contradict the declaration by more than a timestamp quantum is logged
  once, with both rates written as exact ratios, and the declaration is kept.
- Only `avc` and `hevc` video and `aac` audio can be synthesised. A channel that declares another
  codec is refused at load rather than discovered at three in the morning. An HEVC declaration
  carries one extra rule: both halves of `resolution` must be multiples of 8, because an HEVC
  picture is a whole number of minimum coding blocks and the smallest legal one is 8 samples
  (ISO/IEC 23008-2 7.4.3.2.1). `1366x768` is therefore refused at load with `1368x768` named as the
  size to type instead. AVC has no such rule.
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
the join** — `EXT-X-DISCONTINUITY` and a new `EXT-X-MAP` on both tracks — because the parameter sets
that command produces are not the ones the channel synthesised. Slate is coded AVC Baseline and
x264 defaults to High, so the SPS bytes differ, and a Configuration is keyed on those bytes. The
adoption path that opens no boundary at all is real and is described below, but for video it is
unreachable in practice: matching means byte-identical parameter sets, and the synthesised ones are
this build's own encoder's (`internal/channel/generation.go`). Audio can match — declare
`channels: 1` against a mono feed and the records are identical — so a two-track feed typically
opens one boundary for the video half alone.

Measured on a real node in the M2 verification: on air within eleven seconds of process start (4.3 s
by hand), every advertised position answering 200 once #23 had moved the fill's first position to the
Configuration's handover, and Apple's validator clean over a stream that was slate from its first
byte. The join itself was measured by hand in the M2 scenario pass: three Configurations, one
discontinuity reaching the playlist, and a visible stall in hls.js and dash.js as they re-initialised.

#### An HEVC cold start

`examples/cold-start-hevc.cue` is the same channel with `codec: "hevc"` on the video track. Everything
above holds — the all-or-nothing rule, the stability across restarts, the boundary at the join — and
three things are different enough that they change what an operator should plan for. All three were
measured on a real node, with libx265 4.3+1-e9b8812 under ffmpeg 9.0.1, at 1280x720p25.

**The join is a boundary, for more reasons than AVC's.** The synthesised sets are hi265's: a BT.709
VUI, a fixed Level 3.0, and a 16-sample coding tree block, against x265's own colour description, a
level it computes and a 64-sample block. Measured with the example's own feed command, the channel
opened `configID 1` on the synthesised sets and `configID 2` when the encoder arrived —
`EXT-X-DISCONTINUITY` and a new `EXT-X-MAP` (`../1/` → `../2/`) on both tracks, and the multivariant's
`CODECS` moving `hvc1.1.2.L90.B0` → `hvc1.1.6.L93.90`:

| | VPS / SPS / PPS |
|---|---|
| `configID 1`, synthesised | `40010c01ffff01…5a2c09` / `42010101…5aa00280802d172d6f089a8080808040` / `4401c07180a480` |
| `configID 2`, x265 | `40010c01ffff01…5d959809` / `42010101…5da00280802d165959a4932bc05a020000030002000003003210` / `4401c172b46240` |

Two Configurations and not #77's three, because the audio half genuinely matched: the example declares
`channels: 1` against a mono feed, so the AAC record is `EYg=` in both and only the video track's
change minted the boundary. A player still sees one discontinuity and one new init on each track,
because the tracks share a Configuration.

**Leave `weightp=0` out of the feed command and the channel loses its video filler at the join.** This
is the one that costs something after the boundary rather than at it. x265 enables weighted prediction
from the `veryfast` preset upward, so ffmpeg's own default `medium` has it set and only
`ultrafast` escapes; a P slice in such a stream owes a
`pred_weight_table` (ISO/IEC 23008-2 7.3.6.1) that hi265 v0.5.0 does not write, so it can code no
P-skip and there is no filler run. Measured both ways from the same cold start:

| Feed | State before the join | State after the feed stops |
|---|---|---|
| `-x265-params weightp=0:…` | `FILLER`, no `EXT-X-GAP` | `FILLER`, no `EXT-X-GAP` |
| the same without `weightp=0` | `FILLER`, no `EXT-X-GAP` | `DEGRADED`, every video position `EXT-X-GAP` |

So a cold-started HEVC channel goes on air fillable whatever the encoder will be, and stays fillable
only if the encoder that joins it was configured `weightp=0`. Audio fills either way, which is why the
second row is `DEGRADED` and not `FILLER`.

**The bars survive only until the first encoder joins.** hi265's pattern encoder draws one flat colour
per 16-sample coding tree block, and x265 writes 64-sample blocks at every preset, so the SMPTE bars
and the "No input HH:MM:SS" clock are reachable only against hi265's own synthesised sets. Measured by
decoding one filler segment from each Configuration of the same channel: 67 distinct luma values
before the join, and exactly one — 128, flat mid-grey — after it. The position is still filled, the
grid is still whole and the init is still shared; only the picture changes (AD-3).

Two more facts worth knowing before scaling an HEVC cold start up:

- **There is no way to declare 10-bit or HDR.** The schema's track fields are a kind, a codec, a coded
  size, a channel count, a bandwidth, a language and a PID — no bit depth, no profile, no transfer
  characteristic. A channel declaring `codec: hevc` synthesises 8-bit 4:2:0 BT.709 and nothing else,
  and no field was added to refuse a 10-bit declaration that cannot be written. A Main 10 HDR encoder
  joining such a channel is the ordinary boundary above, after which the channel carries the encoder's
  colour volume correctly and its slate is the grey degrade.
- **A size ceiling that is advisory rather than enforced.** hi265 v0.5.0 writes
  `general_level_idc = 90` — Level 3.0 — at every size and every rate, where hi264 computes one from
  the size and the frame rate. Level 3.0 carries 983,040 luma samples per picture and 33,177,600 per
  second (ISO/IEC 23008-2 A.4.1, Table A.6), so 1280x720p25 fits and 1920x1080 and 1280x720p50 do not.
  Those declarations still synthesise and still serve; what they advertise until the real encoder
  joins is `hvc1.1.6.L90.90`, a level below what their own pictures need. Watch one on a real decoder
  before relying on it.

On the bound the section opens with: this channel opened its Configuration 4.00 s after process start
and published its first filler segment 5.10 s after it, on the same `filler.lossTimeout` the AVC half
waits, so the second slate backend costs nothing against the ten seconds GEN-5 asks for.

### 6.6 Filler is never archived

A filler span is a deterministic function of the Configuration, so storing it would be storing
something the origin can recompute. Filled positions are readable at the live edge and counted in the
RAM ring like any other, and they are **never offered to a durable tier** — `-segdir` spill holds real
content only. A catch-up or `?nowMS=` read of a past filler span is answered by regenerating it from
the timeline and the Configuration.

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

**What triggers it.** A missing reference frame, a partial GOP and a PTS gap all reach the packager
as the same fact: a decode timeline that steps over a frame that never arrived. The test is one whole
frame — a step at least twice the last measured frame duration, compared against what this track has
actually been delivering rather than against a nominal rate, so ordinary drift is never mistaken for
a hole.

**What happens first, whatever the policy.** The media stops where the damage is. Everything the
ingest still has for that position is dropped, because every frame after the hole references a
picture the hole removed — publishing them would be publishing pictures that do not decode. That
costs the rest of one position and is bounded by it: the next position opens on its own first unit,
with its own number, through the ordinary path.

**A position whose head was lost.** A boundary IDR that fell to datagram loss leaves a position whose
first unit is not a sync sample, and nothing in it decodes until the next IDR — which, with a GOP
that is the segment, is the next position. The packager never opens a segment on such a unit (#70
measured what happened when it did: eleven undecodable frames published ahead of the slate's IDR, a
half-second hole at every boundary, both players stalled). The whole position is the policy's, from
its start: `splice` publishes it as slate from `.00`, one `segment.concealed` row with a shortfall of
the full duration; `short` and `pad` — which has no picture *from this position* to hold — publish
nothing for it, so it is recorded missing, marked `EXT-X-GAP`, and answered 404, and the next
position opens on its own IDR as usual. Under no policy does a published segment start on a non-sync
frame.

**Then the policy decides what covers the remainder:**

| `filler.gopPolicy` | What is published |
|---|---|
| `"pad"` *(default)* | the last decodable picture, held to the boundary |
| `"splice"` | the remainder filled from the same slate generator the switchover uses |
| `"short"` | what decodes, and the position is under its nominal duration. The only one of the three that publishes nothing the encoder did not send — and the only one that does not render on a wall-clock grid (see below) |

**Why the default covers the position rather than admitting the shortfall.** The grid puts position
N at `[d·N, d·(N+1))` and the next position's `tfdt` at `d·(N+1)` however little media this one
holds, so a position covered to a quarter second leaves a hole of the rest of the position that
neither manifest view can state. Advertising the honest quarter second contradicts the timeline the
segments are laid on — a player that follows `EXTINF` seeks to `.25` and finds media at `2.0` —
and advertising the nominal two seconds lies about the media instead. Apple's validator names both
as MUST failures: `Playlist vs segment duration mismatch` for the first and `Framerate change
without discontinuity tag detected` for the second, because it reads a segment's frame rate as its
sample count over its `EXTINF`. DASH's `$Number$` template cannot express either. So the hole is
covered, and `pad` covers it with the picture already on screen.

`"short"` remains available, and remains the right answer where an archive must hold only what
arrived. It is not conformant on this grid, and choosing it is choosing that (#89).

`pad` is not a byte-for-byte repeat of the last frame, and could not be: an AVC frame repeated
verbatim is a second coded picture carrying the encoder's own frame number, which a decoder is
entitled to reject. What is coded instead is a run of P_Skip frames continuing the real stream's
numbering. AAC is simpler — a frame is independently decodable and carries no counter, so the last
one repeated is honestly "the same sound again".

`splice` is what a channel with a fixed-duration downstream contract wants: an ad server or an
affiliate splicer counting segments does not want a short one, and slate is the only content
guaranteed to match the live init. The spliced run opens on an IDR rather than resuming at whichever
P_Skip happens to sit at that offset, so the tail decodes on its own. The overlay clock reads at its
start value for every splice, because nothing is elapsing — this is one damaged position, not an
outage being counted.

**Everything that cannot be covered publishes short.** A codec with no generator, parameter sets not
stated yet, an SPS this build cannot code a P_Skip against — each of them falls back to `short`
rather than failing, because holding back a segment that contains real media over a *concealment*
failure would trade a short segment for no segment at all. In practice that also means `pad` and
`splice` are AVC and AAC only, like the rest of this section: an HEVC channel that configures either
one gets `short`.

**What the timeline says.** Every position that falls short of its boundary is appended as a
`segment.concealed` row carrying `{configID, track, position, policy, shortfall}`, in its own event
kind — `concealed`, not `filler` and not `missing`, for the reason above and because a
`segments.missing` row would put `EXT-X-GAP` over bytes the origin answers 200 for. The `policy` it
names is the one that was **applied**, so a channel configured for `pad` on a codec nothing can pad
records `short`, which is what actually happened. The `shortfall` is how much of the position the
real media did not cover, stated as a duration — the tail it stopped before and the head it opened
late on, together; under `pad` and `splice` the tail was then covered, and the row still reports what
the encoder failed to send rather than what replaced it. The row is appended once the archive has
accepted the completion, so it never describes bytes the origin does not serve.

One thing renders from these rows, since #70: the HLS media playlist lists a position concealed
`short` at the duration it actually holds — `EXTINF` is the segment's duration, and a quarter second
advertised as `2.000` is a player buffering a quarter second and starving — read from the row's
`shortfall` and nothing else, so the playlist stays a pure function of the timeline. DASH's
`$Number$` template carries no per-segment duration and stays nominal, which is legal for a short
segment. Otherwise they are the operator's record of a choice that would exist only as a counter,
which a monitoring window that has since rolled over cannot answer for. The trailing partial segment at a
Configuration boundary is recorded the same way: it is the same choice, made because the numbering
ended rather than because a frame was lost.

Two boundaries worth knowing. A position that received nothing at all is not concealed — there is
nothing to continue, an invented position is not a position, and the missing-segment backstop
records it as it records any other; a position that received only frames it cannot decode, its head
lost, is the lost-head case above, concealed whole under `splice` and missing under the other two. And a concealed segment **is** archived, unlike a filler
span: it holds real media up to the damage, so only its tail could ever be regenerated, and the
segment is stored whole the way every other segment carrying real content is.

### 6.8 Scope: what is filled and what is not

- **Filled:** AVC video, AAC audio at mono or stereo, and AC-3 / E-AC-3 audio — the Dolby pair only
  at the exact shapes a silence frame is committed for:

  | Codec | Rate | Channels | Encoder generation | Bit rate the record states | Committed frame |
  |---|---|---|---|---|---|
  | AC-3 | 48 kHz (`fscod` 0) | stereo (`acmod` 2, `lfeon` 0) | `bsid` 8 | `bit_rate_code` 10, which is 192 kbps | `ac3-silence-2.0-192k.ac3`, 768 bytes |
  | E-AC-3 | 48 kHz (`fscod` 0) | 5.1 (`acmod` 7, `lfeon` 1) | `bsid` 16 | `data_rate` 384 kbps | `eac3-silence-5.1-384k.ec3`, 1536 bytes |

  A Dolby track whose `dac3` or `dec3` record differs in **any** of those fields is refused by name
  rather than filled, and that is deliberate rather than a gap. AAC is different: a silent AAC-LC
  frame of the right channel count is decodable silence for any AAC-LC stream, so the channel count
  is the whole question there — and it is the only form the question takes, because an ADTS header
  declaring anything but mono or stereo (0, which defers the layout to a `program_config_element` and
  so states no count at all, and 3 through 7, the multichannel layouts no silence frame is committed
  for) is refused at the demux, costing one dropped unit and the `a transport packet on this input
  could not be demuxed` WARN and opening no Configuration, so a channel count reaches the generator
  only as 1 or 2 (#148). A Dolby record says much more, and all of it is stated once in the
  init that the live media and the slate share — so a frame at a different `bit_rate_code` is a
  different number of bytes at the same rate, and a frame at a different `acmod` or `lfeon` carries
  a different set of channels than the init describes. Either one is a fragment the player's decoder
  was not told to expect.

  The refusal names the live record's own values and the committed rows beside them, so you can see
  whether the stream is one field away from something we hold or a layout nothing here covers:

  ```
  slate: no ac3 silence frame is committed for fscod 0 (48000 Hz), acmod 2, lfeon 0 (2 channels),
  bsid 8, bit_rate_code 14; the committed ac3 rows are ac3-silence-2.0-192k.ac3 (fscod 0, acmod 2,
  lfeon 0, bsid 8, bit_rate_code 10). ...
  ```

  A refused Dolby track behaves as any unfillable track does: the channel is `DEGRADED` rather than
  `FILLER` if its other tracks are live, the position is marked `EXT-X-GAP`, and
  `fluxpackr_segments_missed_deadline_total` counts it. Adding a shape is a row in
  `internal/slate/gen_dolby.go` and a committed frame beside it — `make dolby-silence` derives one
  from the local ffmpeg's `ac3` / `eac3` encoders — and no change to the matching.
- **Not filled:** AV1. The generator refuses the codec by name rather than producing something the
  live init cannot decode, and the channel behaves as it did before this feature — degraded, with
  gaps marked. It waits on an encoder with a tagged release (GEN-9).
- **Timecode: HEVC slate carries one in the bitstream, AVC slate does not.** Every generated HEVC
  picture — the segment's IDR and each of the skipped frames behind it — opens with a Time Code SEI
  (payload type 136, ISO/IEC 23008-2 D.2.27) carrying the frame's position on the grid, so a
  monitoring probe reads a frame-accurate timecode off a filled position instead of reading the
  burnt-in clock (GEN-6). `ffprobe -show_entries frame_tags=timecode` is enough to see it. The clock
  counts from the Configuration's own `availabilityStartTime` rather than from a time of day, and
  it is drop-frame at 30000/1001 and 60000/1001, so two nodes filling the same position agree
  without agreeing about a wall clock.

  **AVC slate carries no picture-timing SEI**, and the reason is the codec rather than this
  packager: H.264 puts the clock in `pic_timing`, which a decoder may only read when the sequence
  parameter set's VUI promised it — and the live encoder's sets are the ones a filled segment shares
  (GEN-4), so this packager cannot add the promise. No tagged hi264 release builds the message
  either; `GeneratePicTimingSEI` is on untagged `main` only. HEVC has no such prerequisite, which is
  why the two differ. On an AVC channel the `No input HH:MM:SS` overlay is a human-readable clock in
  the picture and there is no machine-readable one in the bitstream.

  One thing to know before pointing a probe at an HEVC channel: on a stream from a real encoder the
  slate is flat grey with **no overlay at all** — section 6.5's HEVC cold start measures the
  change — so the SEI is the only clock such a picture carries. That is the case it was built for.
- **What the verification record says.** GPAC has read every emitted segment shape, including all
  three GOP policies (30 readings). Apple's `mediastreamvalidator` is clean over a live→filler→live
  transit at the derived loss timeout and at the `10s` one `examples/filler.cue` writes down, and
  over a cold-started channel that has only ever served slate. ffplay, Safari and dash.js played
  through every transit measured. **hls.js did not**: it froze on 2 of 9 transits, and that row is
  the one criterion still open. `docs/internal/m2-verification.md` carries every measurement, the
  five findings that were `measured-not-passed` on 2026-09-02, and what each became.

### 6.9 Runbook: the channel is on slate

*This is the filler half of the operator surface only. Full alerting rules, thresholds and SLOs are
MON-15 in the `m2-operability` epic and are not written here.*

**Which metric says what:**

| Signal | Reading | Means |
|---|---|---|
| `fluxpackr_channel_state{state="FILLER"}` | `1` | every declared track is on slate — the input is wholly gone |
| `fluxpackr_channel_state{state="DEGRADED"}` | `1` | some tracks are on slate or missing, some are live — partial loss |
| `fluxpackr_segments_filled_total{track=…}` | climbing | *this* track is being generated. Read beside `fluxpackr_segments_produced_total` it is the share of the channel's output that was filler. Absent until the track's first filled segment |
| `fluxpackr_filler_max_duration_exceeded` | `1` | the channel has been **wholly** on slate longer than its configured `maxDuration` — the dead-channel declaration. Always present, so a healthy channel reads `0` rather than nothing |
| `fluxpackr_segment_freshness_seconds` | **under one segment duration** | still the liveness signal, and it stays healthy on a filled channel — a slate channel is fresh because it is producing. Freshness climbing *while* the channel is on slate is a fault in the packager, not upstream |
| `fluxpackr_segments_missed_deadline_total` | **+1 per track** at the derived timeout, more if `lossTimeout` was raised | expected on an AVC/AAC channel. The one count is the position the loss landed in: it holds real media up to the cut, so the fill cannot write it, and the deadline backstop completes it short two positions later (a `segment.concealed` row, policy `short`) and counts it. Every position after it is filled before the backstop can reach it, so the counter now otherwise counts only what the filler could not cover: an unfillable codec, a refused generator, a position older than the fill's backfill bound. **A rule that alerts on missed deadlines alone sees a handful of counts per outage, not the outage**; alert on `segments_filled_total` and `channel_state` instead. A `lossTimeout` above the backstop's grace of two positions adds the band in between — section 6.1's `lossTimeout` minus 2·d — so the count per outage is that many more per track: measured 4 and 3 at `lossTimeout: 10s` on a 2 s grid, against 1 each at the derived 4 s |

**On slate (`FILLER` = 1, `max_duration_exceeded` = 0).** The channel is behaving correctly and the
audience is seeing slate. The fault is upstream: check the encoder and the contribution path.
Nothing in the origin needs restarting, and restarting it would drop the DVR window. If the feed
comes back and the channel does not, `hysteresis` is the number to look at — the fill ends a full
window after real media resumes, by design.

**Partially on slate (`DEGRADED` = 1).** Use `fluxpackr_segments_filled_total` and
`fluxpackr_track_missing` to name the rendition, then fix that leg's encoder. The other renditions are
serving normally and the ladder is thinner, not broken. Note that `maxDuration` never fires here,
however long it lasts.

**Declared dead (`max_duration_exceeded` = 1).** The operator asked to be told when correct behaviour
had gone on long enough to be a dead channel, and it has. Slate does not stop — the channel keeps
publishing until someone stops it. This is the page-a-human signal; the response is the upstream
investigation above, escalated.

**Timeline.** Every switchover writes `filler.opened` and `filler.closed` rows carrying the
`configID` and a grid-boundary instant, so "how much of last night was slate" is answerable from the
timeline rather than from a metric's history. The node logs every timeline row as it appends it, so
with no timeline adapter attached the node's log is that record:

```sh
grep 'msg="timeline event"' node.log | grep -E 'type=(filler\.|segment\.concealed)'
```

Each line carries `at=`, the grid boundary the row is about, beside the log's own timestamp, which
is when the channel decided. For a filler span the two are up to a loss timeout apart by design: the
fill backdates the span to where the media stopped. A `segment.concealed` row beside them names one
damaged position on a channel whose input was live; it is a different event, not a shorter outage
(section 6.7).

## 7. Scenario cookbook

A live origin proves itself in the awkward moments, not on the happy path. This section covers the
eight situations Milestone 1 set out to survive:

1. serving an **ABR ladder** (several quality levels of one piece of content),
2. an **encoder restart** mid-stream,
3. a **packager restart** under a running feed,
4. a **resolution change** mid-stream,
5. **seeking back** through the time-shift window (DVR),
6. **losing an input** and getting it back,
7. **corrupted input**,
8. **multicast input**.

Milestone 2 added the always-on channel's own set, which closes this section: a minute on slate, a
flapping input, audio-only loss, the dead-channel deadline, a cold start with no feed, a
written-down loss timeout, and two hours of churn.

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
(`internal/live/restart_live_test.go`). Player:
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
deploy. What a *viewer* sees while the node is coming back is §9.3: four states rather than one
stall, and a retry obligation the client has to honour.

**Tests.** Live: `TestTwelveStartsDeclareOneFrameRate` (`internal/live/repeat_live_test.go`) and
`TestANodeRestartRepublishesTheSameGrid` (`internal/live/restart_live_test.go`).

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
(`internal/live/degradation_live_test.go`) and
`TestALostInputFillsAndComesBackWithoutOverlappingANumber` (`internal/live/filler_live_test.go`).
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
(`internal/live/corruption_live_test.go`). The ordinary lane uses the 48-second committed shape;
`make live-corruption-soak LIVE_CORRUPTION_SOAK_SECONDS=7200` proportionally stretches that same
shape, including both clean recovery phases, and gives `go test` the matching deadline. No player
test — this scenario is about the origin staying up, not about playback.

### RTP loss and reordering

**Scenario.** RTP contributes the same MPEG-TS payloads with PT=33 sequence numbers. A bounded
reorder window must put adjacent swaps back in order, declare sequence holes as loss, and keep
publishing rather than restarting the channel.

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
time currently sits from arrival time; `fluxpackr_ingest_clock_skew_ppm` beside it is the *rate* it
is moving at, measured over a bounded window of inter-frame steps and signed, positive for a fast
source clock — video tracks only, and with a noise floor of a few hundred ppm, so read it as a
trend and not against a threshold. A steady ppm with a climbing seconds gauge is a drifting clock;
a large flat seconds gauge with ppm inside that floor is a one-off offset, which is a different
thing entirely. The corrections
themselves are `fluxpackr_drift_corrections_total{track,direction}`, `direction` being `drop` or
`pad`. Runbook [A16](runbook.md#a16-ingest-clock-skew) holds the alarm rules and the
arithmetic for reading the three together.

What the correction does *not* do is stop the skew: it changes the content, not the encoder's
timestamps, so a clock that keeps drifting still walks the seconds gauge steadily away from zero and
eventually into the 60 s plausibility clamp. A16 is where that ends up, and NTP on the encoder is
the fix. Past ±1000 ppm nothing is corrected at all, because one correction pays for one frame and
an order of magnitude past that bound the drift outruns the frames available to pay with. It does
not open a boundary either, at any magnitude: a steady skew never *steps*, so it is never the break
a new Interval is for (TIME-8) — it walks into the clamp instead, which is A16's business.

**Tests.** Live: `TestAFastSourceClockIsAbsorbedInContentAndNeverMovesTheGrid` and
`TestASlowSourceClockIsAbsorbedInContentAndNeverMovesTheGrid`
(`internal/live/drift_live_test.go`), on `hack/live/drift.cue.tmpl`, fed by
`hack/tsfeed/tsfeed.py --ppm`. Pacing is the only way to reproduce a clock skew against this
packager: drift is measured against arrival, so a fast source clock is the same timestamps
delivered sooner and never a rewritten PTS. The lanes compute the corrections they expect from the
ppm the run *realised* — the feeder's own datagram count over its own elapsed time — rather than
from the number they asked for.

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

**Tests.** Live: `TestAFlappingInputDoesNotFlapTheChannel` (`internal/live/filler_live_test.go`),
which since #70 also fetches every short-concealed position still in the window and holds its media
duration to its EXTINF within one frame, and every video segment's first sample to a sync sample;
and `TestAReturnShorterThanTheWindowDoesNotEndTheFill` (`internal/live/hysteresis_live_test.go`).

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

**Tests.** In-process: `internal/channel/coldstart_test.go`. Live: the manual phases in
`docs/internal/m2-verification.md`; there is no automated live lane for it yet.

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
on `hack/live/filler-slow.cue.tmpl`. Hermetic:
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

### TLS: three modes, and the first one is no TLS

Either listener can terminate TLS, and they choose independently — a `tls` block hangs off the
listener, not off the node. There are three modes and the first is the absence of the block:

| Mode | What you write | When it is right |
|---|---|---|
| **(a) plaintext** | no `tls` block at all | a delivery origin behind a CDN that terminates TLS, and a control listener on loopback or behind a management proxy. This is the default and for the public port it is usually the correct answer. |
| **(b) static** | `mode: "static"`, a `cert` path and a `keyRef` | the certificate is already managed — by the platform, by cert-manager, by whatever writes secrets into the container |
| **(c) acme** | `mode: "acme"`, `domains`, `email`, `storage` | the node faces the internet directly and should obtain and renew its own certificate |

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
so it is never a literal in the document.

ACME asks for four fields and refuses without three of them:

```cue
listeners: public: {
    host: "0.0.0.0"
    port: 443
    tls: {
        mode:    "acme"
        domains: ["origin.example.com"]
        email:   "ops@example.com"
        storage: "/var/lib/fluxpackr/acme"
    }
}
```

- **`email` is required**, and the reason is not politeness. The ACME client prompts on **stdin** for
  a contact address it does not have, so a node started under a supervisor with a terminal attached
  would hang at startup instead of binding — a refusal at load is the only safe answer. The address
  is also where the CA sends expiry warnings.
- **`storage` must survive restarts** and be absolute. It holds the account key and the issued
  certificates; a node that loses it asks a rate-limited CA for a new certificate on every deploy.
  A node that still has a valid certificate there serves it without talking to the CA at all.
- **`domains` must be resolvable to this node**, and the challenge is HTTP-01 only. The CA dials
  port 80. If something in front forwards 80 to a port an unprivileged process can take, name that
  port in `challengePort`.
- `directory` points the node at a different ACME directory — a staging endpoint while you work out
  a rate-limit budget, or a private CA.

**The metrics**, labelled by listener and by nothing else.
`fluxpackr_tls_certificate_expiry_seconds` comes with both (b) and (c) — alert on it; the runbook
argues the threshold. `fluxpackr_tls_renewal_failures_total` comes with **(c) only**: it counts
certificates this node could not obtain or renew, and a static listener never tries, so the family
has no child on a node that terminates only with (b). A plaintext node exports neither.

**TLS does not make the token optional.** A listener that terminates TLS and has no bearer token is
still a control plane anyone who can route to it may read. The two settings answer different
questions — TLS says who may *see* the traffic, `auth` says who may *send* it — and the node's
startup refusal for a non-loopback bind with no token is unchanged by a `tls` block.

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

The metrics to alert on, in order of usefulness:

- `fluxpackr_segment_freshness_seconds` — seconds since each track completed a segment. **This is
  the liveness signal**; request histograms stay green while a channel is silently dead. (A
  stricter definition — time since the last published segment's nominal end — is planned for a
  later milestone.)
- `fluxpackr_channel_state` — the per-channel content state (`LIVE`/`FILLER`/`DEGRADED`/`STOPPED`),
  plus `fluxpackr_channel_state_time_seconds` for time-in-state.
- `fluxpackr_segments_filled_total`, `fluxpackr_filler_max_duration_exceeded` — the filler pair:
  which track is on slate, and whether the channel has been on slate long enough to call it dead.
  Section 6.9 is the runbook for both.
- `fluxpackr_segments_missed_deadline_total` — now only the positions the filler could not cover.
  Through an ordinary outage on an AVC/AAC channel it moves by one per track — the position the
  loss landed in, completed short by the backstop — and then stays flat, so it is no longer an
  outage signal on its own; section 6.9 says what to read instead.
- `fluxpackr_track_missing` — per-track input presence; the ladder's early warning.
- `fluxpackr_reanchors_total`, `fluxpackr_pts_implausible_total` — upstream encoder health.
- `fluxpackr_spill_resident_bytes`, `fluxpackr_time_shift_depth_seconds` — the DVR tier.

## 9. Restarting a node: what survives, what does not

Section 1 claims restarts are free. That claim is true and it is also narrower than it sounds, and
the difference is exactly what an operator planning a rolling deploy needs to know before draining
the first node. **The grid survives a restart because it was never stored. The window does not,
unless you gave it somewhere to live.** Those are two independent facts about two different things,
and configuring `segdir` changes the second one and not the first.

### 9.1 The grid is arithmetic, so it comes back identical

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

### 9.2 The DVR window is memory, so it comes back empty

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
one.** The log the ConfigID is projected from is in-process (section 9.4), so a restarted node reads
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
serving (§9.4).

A restart quick enough to land inside the partition the previous run was writing used to reopen that
partition's pack and write its own segments into it, losing up to ten seconds of the old run at the
2 s default. It does not any more: the resumed run writes a second pack beside the kept one
(`{partition}.1.pack`), the kept pack is left byte for byte as it was committed, and a partition
still leaves the volume whole — every pack that holds it is unlinked together. Those positions are
advertised now, which is what makes overwriting them a real loss rather than a bookkeeping one.

What all of that buys is the bytes **and**, on a restart that resumes, the advertised window with
them. That is §9.3's distinction and the one an operator plans a deploy around.

### 9.3 What a player actually sees

**A restart is four states to a player, not one stall.** Measured by polling the media playlist
every 100 ms from the instant the node was relaunched, three consecutive runs, on a channel with no
`segdir`:

| From the relaunch | What a playlist request gets |
|---|---|
| before | connection refused — the process is genuinely down, ~0.3–1 s |
| 0–1 s | `404`, `no configuration is open for this channel at that instant` — the origin is up and answering |
| 1–3 s | `200`, correct header, `EXT-X-MEDIA-SEQUENCE` at the recomputed live-edge number, **zero segments** |
| 3 s+ | `200`, one segment, then two, then three — one per segment duration until the window is whole |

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
previous run's last partition writes beside its pack rather than over it (§9.2), and a graceful stop
seals the partition it was filling, so a rolling deploy loses nothing but the seconds the process was
down.

**And the manifests say so.** A restart that changed nothing resumes the namespace those packs are
under (§9.2) and then reads what is in them: every committed pack carries its own index of segment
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

### 9.4 Which of these are single-node facts

Sections 9.1 to 9.3 describe the **standalone** profile from HA-1: no database, a RAM ring and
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
format into the first one. And the `.configuration` record beside those namespaces (§9.2) carries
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

### 9.5 The rolling-deploy decision, in one paragraph

Without `segdir` the advertised depth is thin for one window's worth of time: the ring left with the
process, so both manifests restart at the live edge and refill from it at one segment per `d`. With
`segdir`, and a deploy that did not edit the declaration, neither the bytes nor the window goes: a
player mid-seek, a CDN holding objects and anything else addressing a pre-restart position keeps
getting the identical bytes, and the manifests come back listing the window the volume holds, with
the seconds the process was down marked as a gap rather than served as 404s. Measured on the spill
lane: thirty positions of advertised window before the stop, thirty after it, and an outage of one
position in the ordinary case — the old run finishes its position and stops inside the next cell,
and the new process locks onto the cell after that unless it comes up inside what is left of the
first; zero is the best case, seen once. A graceful drain seals the partition it was filling, so the
previous run's last position is committed and nothing behind that one gap is lost. Edit the
declaration across the deploy and the older reading applies in full (§9.3): a new namespace, a
window that refills from the live edge, and the previous run's bytes playable only by a client
already holding the old init.

So if viewers seek — a DVR product, a catch-up product, anything where the scrubber is part of the
offer — configure `node.segdir` with a `segdirQuota` the volume can actually hold **before** the
deploy, not during it, because the window that survives a restart is the window the previous run
already committed. Drain one node at a time either way, and drain it rather than killing it: the
grid guarantees the two processes agree about segment numbers, which is what makes a CDN in front of
them coherent, and it guarantees nothing about their depths. Give the drain room while you are at
it: a `drainTimeout` too short for the channels phase skips the pack seal, so the run's last
partition comes back footerless, the next start's sweep reclaims it, and its positions come back as
gaps inside the window the resumed node advertises — a drain that overruns keeps less than one that
finishes.

**Tests.** Live: `TestANodeRestartRepublishesTheSameGrid` (`internal/live/restart_live_test.go`) for
the byte-identical `availabilityStartTime`, the continued numbering, the internally consistent
post-restart manifest and the DVR loss without spill; `TestASpilledWindowSurvivesANodeRestart`
(`internal/live/spill_live_test.go`) for the same restart keeping its bytes *and* its advertised
window with `segdir` configured — the position it digests is one the ring had already evicted, so a
playlist that lists it is listing media only the volume can serve. Unit:
`TestTheDeclaredConfigurationIsTheSameOneAfterARestart` and
`TestARestartWithAnEditedDeclarationMintsANewConfiguration` (`internal/channel/coldstart_test.go`)
for the projection either side of the decision; `internal/channel/spilledfloor_test.go` for what a
resumption advertises and a mint does not (§9.4).
