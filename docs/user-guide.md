# fluxpackr — User Guide

*Written against branch `m1-pipe` (Milestone 1), 2026-08-26. Assumes no prior knowledge of the project.*

fluxpackr is a live video **origin packager**: a single Go binary that takes a live video feed from
an encoder (MPEG-2 TS over UDP or RTP today) and serves it to players as **DASH and HLS** — the two
streaming formats browsers, phones, and TVs actually play. You point an encoder at it, and it gives
you URLs a video player can open.

On this branch, that end-to-end path works and has been validated: a real feed in, standards-clean
DASH and HLS out, playing in Chrome (hls.js and dash.js) and Safari, passing Apple's own stream
validator with zero must-fix findings, and surviving a two-hour soak with flat memory.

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
- **ABR ladders without transcoding**: you feed N pre-encoded renditions of the same program (from
  one encoder), fluxpackr verifies they are aligned and serves them as one ladder.
- **Encoder restart and resolution change mid-stream**: the stream re-anchors or starts a new
  Configuration, and both Chrome players and Safari play through it without a fatal error. This is
  the milestone's headline success criterion, and it is measured, not assumed.
- **Time-shift/DVR**: a configurable window, backed by a RAM ring that spills to local disk, with
  seek-back past the RAM ring served from the spill tier.
- Operations: config validation and live reload (SIGHUP), graceful drain (SIGTERM), health/readiness
  endpoints, and ~20 Prometheus metric families including the one that actually tells you a channel
  is alive (`fluxpackr_segment_freshness_seconds`).

**Not yet built (later milestones):**

- **No slate/filler.** If the input dies, the channel goes `DEGRADED` and playlists mark gaps; it
  does not show a "we'll be right back" slate image. That is Milestone 2.
- **No SRT, RTMP, or CMAF-Ingest input** (M3). No DRM/encryption (M4). No ad insertion (SCTE-35
  passthrough decoding exists in demux, but no SGAI). No subtitles/captions rendering. No low-latency
  modes (LL-HLS parts / LL-DASH). No FAST channels, no multi-node HA, no MoQ. The packages exist as
  documented charters (`internal/ads`, `internal/crypto`, `internal/ha`, …) but contain no code.

**Known rough edges you may hit** (all tracked in `docs/verification-runbook.md`'s ledger):

- A player pinned to a rendition whose input died stalls on dash.js and does not recover; the origin
  marks the gap correctly throughout. hls.js cannot be held there — it drops the pin and leaves the
  dead rendition — so what hls.js does when it *cannot* leave is not something this build can
  measure. Both are player-side behaviours.
- A ladder whose legs have different frame rates is served, but every variant *declares* the
  anchoring leg's rate.
- Apple's stricter authoring-spec report (`hlsreport`) still lists four advisories: no I-frame
  playlist, no gzip on playlists, no `EXT-X-INDEPENDENT-SEGMENTS`, and no `LANGUAGE` unless you
  declare one in config. `AVERAGE-BANDWIDTH` was a fifth until it was root-caused as a measurement
  artifact rather than a gap: the attribute appears about three seconds after a channel opens, once
  the first segments have been measured, and a client that reads the multivariant playlist before
  then and never again will not see it.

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

**That failure is terminal, and it is quiet.** Missing the deadline is a permanent defect, not a
retry: the channel does not restart, `fluxpackr_channel_restarts_total` stays at 0, and it will
*not* recover if the feed shows up a moment later — media can arrive for a minute into a channel
that stays `STOPPED` and says nothing further. The strictness is deliberate (at start, a silent
input is far more likely a wrong port than an outage, and going on air with a rendition nobody knows
is missing is worse), but the only place it announces itself is the node's log at the ten-second
mark and the `reason` field here:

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

**Stop it** with Ctrl-C / `SIGTERM`: the node fails readiness first, then drains open requests
within `listeners.drainTimeout` before exiting.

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

This same setup is what `make player-check` and `make safari-check` drive (section 8); they start
none of it for you.

## 5. Configuring channels

Configuration is a **CUE** file (a typed, validated superset of JSON), applied transactionally:
an invalid document changes nothing. Every file in `examples/` is a working, commented document,
and the test suite loads all of them, so they cannot rot:

| Example | What it demonstrates |
|---|---|
| `minimal.cue` | the smallest valid document; every field shown is also a default |
| `single-track.cue` | one channel, one input, video+audio — the quickstart above |
| `abr-ladder.cue` | three inputs packaged into one ABR ladder |
| `two-channels.cue` / `three-channels.cue` | multiple supervised channels, config templates, per-channel reload |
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

## 6. Scenario cookbook

A live origin earns its keep in the awkward moments, not on the happy path. This section covers the
eight situations Milestone 1 set out to survive:

1. serving an **ABR ladder** (several quality levels of one program),
2. an **encoder restart** mid-stream,
3. a **packager restart** under a running feed,
4. a **resolution change** mid-stream,
5. **seeking back** through the time-shift window (DVR),
6. **losing an input** and getting it back,
7. **corrupted input**,
8. **multicast input**.

Each scenario is tested two ways:

- **By hand.** Start a feed and a node as in section 3, watch through the player page from
  section 4, and do the thing: kill ffmpeg, change the resolution, drag the scrubber back. Each
  scenario below says what to do and what you should see.
- **By behaviour tests.** Automated versions of the same scenarios, judged by measured facts.
  **Live tests** (`make live`) start a real ffmpeg feed and a real fluxpackr node, then assert on
  what the running system serves and reports; run one by name with `make live RUN=<TestName>`.
  **Player tests** (`make live-player`) add a real Chrome running hls.js and dash.js, and judge
  success by the players' own counters — stalls, errors, network requests — never by a screenshot.

All behaviour tests live in `internal/live/`. The outcomes below are what the automated runs
measured; `docs/verification-runbook.md` keeps the evidence behind every number.

### ABR ladder

**Scenario.** Streaming at scale means serving several quality levels of one program so a player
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
start it again. The output is unchanged, which is the claim the twelve-restart test below pins.

**Outcome.** Twelve consecutive restarts of the node under one continuous feed declared a
byte-identical frame rate every time. (The test restarts the node twelve times because an earlier
build declared three different frame rates across twelve restarts of one unchanged 25 fps feed —
while every unit test stayed green.)

**Tests.** Live: `TestTwelveStartsDeclareOneFrameRate` (`internal/live/repeat_live_test.go`).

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

**Scenario.** Feeds die — a cable, a network path, an encoder. There is no slate yet (that is
Milestone 2), so the honest behavior today is: say so fast, and recover cleanly. The signals that
matter are `fluxpackr_channel_state` and `fluxpackr_segment_freshness_seconds` — request counts
stay green on a dead channel and are exactly the wrong thing to watch. By hand: kill one ffmpeg
leg (or the whole feed), watch those two metrics, then restore the feed.

**Outcome.** With 2-second segments, the channel reported `DEGRADED` within one to two segment
durations of the input dying — measured at t+2 s for a whole-channel kill and t+4 s for a
single-rendition kill — and freshness climbed from that instant; restoring the input returned it to
`LIVE` without a channel restart. Killing one rendition of a ladder degrades only that track while the
rest keep serving. One item remains open, and it is player-side: a player pinned to a dead
rendition stalls on dash.js and does not recover, while hls.js will not stay pinned to be asked.
HLS marks every missed position with `EXT-X-GAP` — the reproducer that appeared to say otherwise
was sampling an uninterrupted feed — and both facts are tracked in the runbook's ledger rather than
papered over.

**Tests.** Live: `TestKillingOneRenditionDegradesAndRecoversWithoutRestart`
(`internal/live/degradation_live_test.go`). Player:
`TestPlayersKillRenditionAgainstTheKnownFinding` (`internal/live/player_live_test.go`, run via
`make live-player-diagnose`) — a diagnostic that reproduces the open pinned-player question rather
than asserting a pass. The gap-marking finding has its own reproducer,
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
is a normal reading here — "logs, conceals, or degrades" is the promise, and a plan that corrupts 30
% of packets for thirty seconds will stop production for most of them. And **corruption can open a
new Configuration.** A bit flip inside a parameter set is indistinguishable from an encoder
legitimately changing one, so the channel accepts it, closes the current Interval `reason:
"reconfigured"`, and opens a new one — a new DASH Period and a new HLS discontinuity, from nothing
but a damaged SPS. That is neither a panic nor a restart nor a lost window, so the contract holds,
but it is the path by which corrupt input reaches the *manifest* rather than only the counters.

**Tests.** Live: `TestACommittedCorruptionPlanNeverRestartsTheChannel`
(`internal/live/corruption_live_test.go`). No player test — this scenario is about the origin
staying up, not about playback.

### Multicast input

**Scenario.** Broadcast facilities deliver contribution feeds as UDP multicast — one sender, many
receivers on the network. The configuration is the unicast one with a multicast group address
(`239.x.x.x`) in the input block **and an `interface` field beside it**, naming the interface to join
the group on. That field is what makes multicast different from unicast here: a group address is not
reachable through a routing-table lookup the way a unicast address is, so the interface is stated
rather than inferred. `examples/multicast.cue` is a runnable version of exactly that.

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
playlists consistent across tracks) and does **not** verify the "many receivers on the network" half
of the scenario above. That is a property of a single-host lane on any machine. Verifying the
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

## 7. Operating it

| Port | Purpose | Endpoints |
|---|---|---|
| `:8080` (control) | operators only | `/healthz`, `/readyz`, `/metrics`, `/api/streams`, `/api/config`, `POST /api/config/validate` |
| `:8081` (public) | players/CDN only | `/channels/{ch}/hls/index.m3u8`, `/channels/{ch}/hls/{track}.m3u8`, `/channels/{ch}/dash/manifest.mpd`, `/channels/{ch}/dash/timeline.mpd`, `/channels/{ch}/{configID}/{track}/init-{v}.mp4`, `…/{number}.m4s`, `…/time/{time}.m4s` |

The metrics to alert on, in order of usefulness:

- `fluxpackr_segment_freshness_seconds` — seconds since each track produced a segment. **This is the
  liveness signal**; request histograms stay green while a channel is silently dead.
- `fluxpackr_channel_state` — the per-channel state machine (`LIVE`/`DEGRADED`/…).
- `fluxpackr_track_missing` — per-track input presence; the ladder's early warning.
- `fluxpackr_reanchors_total`, `fluxpackr_pts_implausible_total` — upstream encoder health.
- `fluxpackr_spill_resident_bytes`, `fluxpackr_time_shift_depth_seconds` — the DVR tier.

## 8. For developers: the test system

`make check` is the only gate CI runs and is fully hermetic — build, ~120 test files across every
package, lint, and four self-consistency gates (the `pkg/api` freeze table, its stdlib-only import
rule, a generated test inventory, and the conformance verdict parsers). Everything beyond it is an
explicit opt-in lane with real external dependencies:

| Lane | Command | Tools | You start first |
|---|---|---|---|
| Whole suite under race detector | `make race` | nothing extra | — |
| Golden-file update (reviewed, never silent) | `make golden PKG=… RUN=…` | nothing extra | — |
| CMAF boxes diffed against GPAC | `make oracle-check` | Docker | — |
| Regenerate committed captures | `make fixtures-check` | ffmpeg | — |
| Live end-to-end scenarios (real ffmpeg + real node) | `make live` | ffmpeg, Python 3 | starts its own |
| Real Chrome driving hls.js/dash.js | `make live-player` | ffmpeg, Python 3, Node, Chrome | starts its own |
| Apple HLS validation | `make conformance` | macOS, `mediastreamvalidator`, Python 3 | feed + node |
| Chrome against a channel you started | `make player-check` | Node, Chrome | feed + node + `serve.py` |
| Safari's native engine via WebDriver | `make safari-check` | macOS, Python 3 | feed + node + `serve.py` |
| The composed macOS report / 2-hour soak | `make macos-check` / `make macos-soak` | all of the above | starts its own |
| One fuzz target, extended | `make fuzz FUZZ=FuzzParsePAT FUZZTIME=10m` | nothing extra | — |

**Three lanes measure something you started.** `make conformance`, `make player-check` and
`make safari-check` deliberately start nothing themselves — a lane that starts its own subject cannot
also be the lane that reports honestly on a subject you configured. (`make live`, `make live-player`
and `make macos-check` are the opposite: each brings up whatever it needs, down to the proxy for the
browser ones, and tears it all down again.) So bring up the feed and node as in section 3, plus
`serve.py` as in section 4 for the two browser lanes, before running those three. If you forget, each
one tells you: it checks the exact URL it is about to drive, then prints that URL, why it could not be
loaded, and the commands that start what is missing — and exits without launching Chrome, Safari or
the validator.

Two documents are the map: `docs/verification-runbook.md` (how to run every lane, plus the ledger of
every open and closed finding with evidence paths) and `docs/m1-conformance-record.md` (what M1 was
validated against, at which tool versions). The design record is `REQUIREMENTS.md` (the spec),
`docs/system-architecture.md`, and 14 ADRs under `docs/adr/`.

A convention worth internalizing before contributing: test names are sentences
(`TestAResolutionChangeKeepsBothProtocolsContinuous`), fixtures carry named adversarial claims
checked by the build, live scenarios never use sleeps as evidence, and a "pass" is only ever read
from a measured fact. `docs/testing.md` states the full convention.
