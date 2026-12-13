# The player harness

Files for the manual and driven verification steps that need a real player rather than `curl`:
`serve.py` serves the player page and the pinned players, `index.html` runs hls.js and dash.js side
by side against the delivery origin its `origin=` names, and `native.html` runs Safari's own HLS
engine against the same. `package.json` and
`package-lock.json` pin the two JS libraries (and Playwright, for driving Chrome — see below).

They are here rather than in a shell history for the same reason `hack/tsfeed` and
`docs/internal/ffmpeg-references.md` are: a verification run nobody else can repeat is a verification run
that proves nothing.

Python 3 only for the server — no packages, no virtualenv.

## Pinned dependencies, served locally

```bash
npm ci --prefix hack/player
```

installs exactly `hls.js@1.5.20`, `dashjs@5.2.1`, and `playwright@1.61.0` from
`package-lock.json`. `serve.py` serves the first two out of `node_modules` under `/vendor/...`
(`/vendor/hls.js/dist/hls.min.js`, `/vendor/dashjs/dist/modern/umd/dash.all.min.js`), and `index.html` loads
them from there rather than jsDelivr — a player run no longer needs network access beyond the
origin under test, and the exact bytes under test are the ones the lockfile names, not whatever a
CDN is currently serving.

If `node_modules` is missing, `serve.py` refuses `/vendor/*` with a `503` naming this command
rather than a bare `404` — a missing pinned library should never look like a player or product
failure.

**Playwright is pinned but its bundled browsers are never installed.** The only browser this
harness drives is `{channel: 'chrome'}` — the system-installed Google Chrome — never Playwright's
bundled Chromium, so downloading it would be pure weight. `hack/player/.npmrc` sets
`playwright_skip_browser_download=true`, which `npm` forwards to Playwright's own installer as
`npm_config_playwright_skip_browser_download` (Playwright also honors
`PLAYWRIGHT_SKIP_BROWSER_DOWNLOAD=1` in the environment directly, if the `.npmrc` setting is ever
overridden). Either way, `npm ci --prefix hack/player` installs in well under the time a ~200 MB
Chromium download would take, and `node_modules` holds only `playwright`/`playwright-core` and
their own small dependencies.

## Why no proxy

`internal/output/origin.go` serves media routes and no static files, so the page is served from
somewhere else: `serve.py` serves it and `/vendor/`, and nothing of a channel. Since #2690 every
answer carries `Access-Control-Allow-Origin: *` and `Access-Control-Expose-Headers: Date`, so
hls.js and dash.js fetch the origin straight from a page on another origin, and read the `Date` of
dash.js's UTCTiming HEAD. The page's `origin=` names the origin (the node's default public
listener, `http://127.0.0.1:8081`, when absent); `drive.mjs --origin`, `drive-safari.py --origin`
and `make`'s `PLAYER_ORIGIN` pass it on. Until #2750 `serve.py` proxied `/channels/*` so the players
saw one origin; the bytes under test are the origin's own either way.

With no proxy there is no request log. A lane that needs what the page asked for runs
`drive.mjs --log-requests`, which puts every request the page made, `METHOD path status`, in the
report's `requests`. `Handler.proxy` stays in `serve.py` for `hack/viewer/serve.py` and the
field-trial portal, which subclass `Handler` and proxy for reasons of their own; this server routes
nothing to it.

## Running it

```bash
./hack/player/serve.py --port 8000
open 'http://127.0.0.1:8000/?channel=ladder&origin=http://127.0.0.1:8081'          # hls.js + dash.js
open 'http://127.0.0.1:8000/native.html?channel=ladder&origin=http://127.0.0.1:8081'   # Safari's own engine
```

Each page gives every player a video element, one button per rendition plus `auto`, and a log that
counts what the ladder items actually measure: `waiting`, `stalled` and `error` events, and every
level switch.

**The buttons use `nextLevel`, not `currentLevel`.** `hls.nextLevel = i` switches at the next
segment boundary without flushing the buffer; `currentLevel` flushes and *will* rebuffer by design,
so it would fail a "without a stall" claim for a reason that has nothing to do with the ladder.
dash.js gets the equivalent: ABR off, then `setQualityFor('video', i)`.

Because the switch does not flush, it becomes visible only after the already-buffered segments
drain. Expect a forced switch to render within the buffer depth — two to three segments at the
default — rather than within one segment duration.

**Read `decoded`, not `manifest`, for what is on screen.** Each stat line carries two sizes. The
rung label (`manifest 1080p`) is the ladder as the player read it at load — hls.js never reloads the
multivariant playlist during live playback and dash.js's representation list is read once — so after
a reconfiguration it goes on naming a rung that no longer exists. `decoded 1280x720` is
`videoWidth × videoHeight`, what the decoder is producing now, and the log gets a `decoded size ->`
line at the instant it changes (#224). The same two fields are on
`window.openOriginHarness.snapshot()` as `decodedWidth`/`decodedHeight`, and `drive.mjs`'s
reconfiguration verdict reads them for the same reason (below).

**After a packager restart, hard-reload the page before the next scenario.** The origin comes back
with an empty live playlist for a moment, hls.js and dash.js both treat that as fatal and never
retry (#115 — reproduced, unchanged by decision; user guide §8), so both MSE players on this page
are dead until reloaded. Safari's native engine on `native.html` recovers on its own.

## The precondition all three driven lanes share

`make conformance`, `make player-check`/`make player-diagnose` and `make safari-check` measure an
origin somebody already started, and start none of it themselves. That is deliberate — a lane that
brings up its own subject cannot also be the lane that reports honestly on a subject somebody else
configured; `make live`, `make live-player` and `make macos-check` are the lanes that own their own
feed and node. It also makes "nothing is serving it" an ordinary way to run all three, so all three
answer it the same way:

| Lane | Checks | Tool not launched |
|---|---|---|
| `make conformance` | `$ORIGIN/channels/$CHANNEL/hls/index.m3u8` | `mediastreamvalidator` |
| `make player-check`, `make player-diagnose` | `$BASE_URL/?channel=$CHANNEL` | Chrome |
| `make safari-check` | `$BASE_URL/native.html?channel=$CHANNEL` | Safari |

Each prints one named line — `the channel is not loadable: …` / `the player page is not loadable: …`,
carrying the URL and the actual reason (unreachable, an HTTP status, a timeout, or a page that does
not define the harness surface it needs) — then `hack/origin-down.txt`, then exits non-zero. Nothing
is launched.

**The hint is one committed file, not three copies.** `hack/origin-down.txt` is read at run time by
`drive-safari.py` (`origin_down_hint`) and `drive.mjs` (`originDownHint`), and `cat`'d by the
Makefile's `conformance` guard. Three copies of an operator instruction in three languages is the
shape that drifts until they disagree about which port `serve.py` listens on; `test_drive_safari.py`
asserts its side prints the committed file rather than a copy of its words.

Both browser lanes also check the page for the surface their driver depends on —
`window.openOriginHarness` for `index.html`, `window.openOriginNative` for `native.html` — so a
different server answering `200` on the same port is named as what it is rather than failing later
inside the driver. Each driver builds that check and its own script from one constant, and a test
asserts the committed page satisfies it: rename the surface in only one of the two files and a test
fails here, rather than a browser run failing later.

What this replaces, measured before the change:

```
# make safari-check
Safari WebDriver session failed: WebDriver error (status 500): {"value":{"error":"javascript error",
"message":"A JavaScript exception occured: undefined is not an object
(evaluating 'window.openOriginNative.snapshot')"}}

# make player-check   (after launching Chrome for nothing)
page.goto: net::ERR_CONNECTION_REFUSED at http://127.0.0.1:8000/?channel=demo
    at runOneAttempt (.../hack/player/drive.mjs:936:14)
```

Both name this repository's own source for a condition that has nothing to do with it.
`make conformance` already had a `curl` guard and is the shape the other two were brought to.

## Driving it without a human

The stat and log lines are DOM text on purpose, so the same pages answer the same questions under
automation. With Playwright and a Chrome that has H.264 and AAC:

```js
const browser = await chromium.launch({ channel: 'chrome',
  args: ['--autoplay-policy=no-user-gesture-required', '--mute-audio'] });
const page = await browser.newPage();
await page.goto('http://127.0.0.1:8000/?channel=ladder');
// #stat-hls / #stat-dash carry level, buffer and the three stall counters;
// #log-hls / #log-dash carry every switch and every error.
```

`index.html` also exposes `window.openOriginHarness`, a structured surface next to those DOM
lines — not instead of them, both read the same counters so a driven run and a hand-read screen
cannot disagree:

```js
await page.evaluate(() => window.openOriginHarness.snapshot());
// { hls: { level, levelHeight, levels, auto, currentTime, playbackRate, bufferAhead,
//          readyState, networkState, waiting, stalled, error, fatalErrors,
//          fragmentRequests, lastFragmentRequestAt, seekable,
//          ended, duration, firstPlayingTime, startedLive,
//          framesPresented, frameHash, hashUnchangedFor, slate, audioLevel },
//   dash: { quality, qualityHeight, qualities, auto, currentTime, playbackRate, bufferAhead,
//           readyState, networkState, waiting, stalled, error, fatalErrors,
//           fragmentRequests, lastFragmentRequestAt, seekable,
//           ended, duration, firstPlayingTime, startedLive,
//           framesPresented, frameHash, hashUnchangedFor, slate, audioLevel },
//   at, visibilityState }
```

The last five per-player fields are the player pass's probe (#275, #348), now `probe.mjs`, which
the page loads so every `drive.mjs` sample records them. They see what the players' own counters cannot: in the pass,
every encoder-restart verdict said `passed` while a 2–4 s NO INPUT slate was on screen. Only
`node-restart` judges them (`framesPresented` rising, no `slate`); everywhere else they are
measurements only.

- `framesPresented` is `requestVideoFrameCallback`'s `metadata.presentedFrames`, the browser's own
  count of frames put on screen. A count of callbacks would undercount, because Chrome coalesces
  them (16–20 callbacks/s against 25/s decoded, 0 dropped). A picture that stops while
  `currentTime` advances shows up here first.
- `frameHash` is FNV-1a over the picture scaled to 64×36, refreshed each second, and
  `hashUnchangedFor` is the seconds since it last changed. The slate's clock changes it every
  second, so a frozen slate is also visible.
- `slate` is true when the band at 2–18 % of the picture's height (above the NO INPUT overlay)
  splits into seven column means that are each within ±50 of SMPTE 75 % bars (191/0) in at least 6 of
  7 columns. That calibration was measured in #331. 100 % bars (GStreamer `pattern=smpte`) and
  `testsrc2` read 0/7.
- `audioLevel` is the RMS level in dBFS of the element's audio, tapped through `captureStream()`
  into an `AnalyserNode` that feeds a zero-gain node, so the element stays muted and the page stays
  silent. It is `null` until the audio track exists and while the `AudioContext` is suspended. A
  hand-opened page without `--autoplay-policy=no-user-gesture-required` needs one click on the
  page to resume it. Slate silence reads −120; the senders' 1 kHz sine reads −21.1. The first
  reading after the tap can be −120 before any audio has flowed.

`visibilityState` and a `visibility -> hidden` line in both logs mark a hidden page. Such a page
goes on decoding without compositing, so its frame counts stop describing a screen.

`fragmentRequests`/`lastFragmentRequestAt` exist to answer one question a stat line cannot: after
calling `dash.seek()`, did the player actually ask the network for a segment, or did the harness
merely ask the player to? A snapshot taken right after startup is also the baseline a scenario
diffs against — dash.js fires its own `waiting` once during initial buffering, and reading that as
a switch stall would misjudge a healthy player.

`window.openOriginHarness.hls`/`.dash` switch and seek through the players' own APIs, never the
video element:

```js
openOriginHarness.hls.nextLevel(1);   // switches at the next segment boundary, no flush
openOriginHarness.hls.auto();         // hls.nextLevel = -1
openOriginHarness.dash.quality(1);    // ABR must be off first, or the ABR rule fights it
openOriginHarness.dash.auto(true);
openOriginHarness.dash.seek(120);     // player.seek(), not video.currentTime — resolves against
                                      // the manifest's timeline, not the element's own seekable
```

`native.html` exposes the equivalent for Safari's native engine:

```js
window.openOriginNative.snapshot();
// { currentTime, playbackRate, paused, bufferAhead, readyState, networkState,
//   waiting, stalled, error, mediaError, mediaErrorMessage, at }
```

`mediaError` is the named `MEDIA_ERR_*` constant (or `null`), not the bare numeric code — Safari's
native engine tells a page nothing else about a playback failure, and a WebDriver client with no
console access needs the name spelled out rather than decoding it itself.

Two things that decide whether such a run measures anything:

- **Leave ABR on `auto`.** A player pinned to a rendition is a player told never to leave it, which
  is not what a degradation item asks about.
- **Cap the bandwidth to the *specific rung being tested*, or the cut measures nothing.** On
  loopback both players sit on the top rendition, so killing a lower one is invisible.
  `Network.emulateNetworkConditions` over CDP at a cap strictly between the target rung's bitrate
  and the next one up is what makes `auto` settle there — and *only* once it has actually settled
  there does killing that rendition measure a player's response to a rendition it is relying on
  rather than to one it was never using (`drive.mjs`'s `kill-rendition` scenario enforces this as an
  explicit precondition; see below).

  **The figure is config-specific, not a universal constant.** An earlier revision of this
  document recorded "~2.2 Mbit/s" as *the* cap, tuned to `examples/abr-ladder.cue`'s declared
  bitrates (`540p@1412k 720p@3274k 1080p@6310k`), where it happens to sit between the bottom two
  rungs. Measured directly: against `hack/live/ladder.cue.tmpl`'s declared bandwidths
  (`v1080=3000000 v720=1800000 v540=900000`), that same 2.2 Mbit/s sits between *mid* and *hi*
  instead, so `auto` settles on the *mid* leg and cutting *lo* under that cap measures the control
  case, not the scenario — exactly the class of vacuous gate this driver exists to avoid. `2200000`
  (`DEFAULT_CAP_BPS` in `drive.mjs`) remains `abr-settle`'s default only, because that scenario just
  needs *some* rendition below the top and a too-high cap for it fails loudly (never settles below
  top) rather than silently. `kill-rendition` never uses that constant: it derives a cap from the
  ladder actually being served (`deriveCapBps` in `assertions.mjs`).

## `drive.mjs` — a pinned Chrome driver with twelve committed scenarios

```bash
node hack/player/drive.mjs --base-url http://127.0.0.1:8000 [--origin http://127.0.0.1:8081] --channel ladder \
  --scenario abr-settle [--repeat 3] [--player hls|dash|both] \
  [--dash-mpd timeline|manifest] [--control http://127.0.0.1:9100] \
  [--expect-verdict measured-not-passed] [--soak-seconds 7200] [--page player|viewer]

# kill-rendition: resolves the lo leg's encoded height from the control
# endpoint's GET /leg-map, then derives the cap that puts it in play.
node hack/player/drive.mjs --base-url http://127.0.0.1:8000 --channel ladder \
  --scenario kill-rendition --control http://127.0.0.1:9100

node hack/player/drive.mjs --help
```

Launches `{channel: 'chrome'}` — the system-installed Google Chrome, never Playwright's bundled
Chromium (see "Pinned dependencies" above) — with `--autoplay-policy=no-user-gesture-required
--mute-audio`, navigates to the page, and drives one of twelve scenarios:
`abr-settle`, `forced-switch`, `kill-rendition`, `encoder-restart`, `reconfiguration`, `dvr-seek`,
`thumbnails`, `pdt-step`, `play-programme`, `start-over`, `start-over-behind`, `node-restart`. An
unknown `--scenario` fails immediately, printing that exact list rather
than a stack trace.

dash.js loads `dash/timeline.mpd` unless `--dash-mpd manifest` (the page's `mpd=manifest`) hands it
`dash/manifest.mpd`, which an `hls-program-date-time` channel serves as its SegmentTimeline (#1343).

`--page viewer` (#2395) drives `hack/viewer`'s page instead, with `--base-url` at its `serve.py`:
the scenarios that only read `snapshot()` (`abr-settle`, the viewer's "live" scenario; `start-over`;
`play-programme`; `node-restart`) run there with the same verdicts, so "no viewer stall" is measured on the page a
viewer uses (epic #2391). That page plays one engine at a time, the one its `<select>` names, so
`--player both` is one load per player, each picking its own programme: an attempt reports each
load under `loads.hls` and `loads.dash`, and the combined `outcome` as here. The driver opens
`/?harness`, which starts the page's probes, chooses the engine in the `<select>`, then sets the
page's address, `#{channel}` or `#{channel}/{from}` (`hack/viewer/README.md`, "The harness").
There `abr-settle` takes no `DEFAULT_CAP_BPS`: the one engine would have the page's whole cap, above
the test channel's top rung, where hack/player splits it between two. Once the baseline has read the
ladder, the driver caps the page with `deriveCapBps` aimed at the bottom rung, between the bottom two
rungs (user, 2026-11-25), and reports it as the load's `capBps`.
Any other scenario with `--page viewer` is refused by name, exit 2, before a browser starts.

`play-programme` and `start-over` (#1505) play one programme from its start through the page's
`programme=<from>`, which loads `/channels/{channel}/programmes/{from}/…` instead of the live
documents and starts both players at 0 (hls.js `startPosition: 0`, dash.js a start time of 0). Each
attempt reads `GET /channels/{channel}/programmes` and picks its programme there (`pickProgramme`):
`play-programme` the newest recorded one closed two segments, `start-over` the airing one once two
of its segments are packaged and at least one is left. Both hold each player to `ended` with
`currentTime` within half a segment of the programme's length, first played within a segment of 0, in
no less wall-clock time than that takes (`evaluateProgrammeEnded`). The page's `startedLive` says
whether the first document a player loaded was open: a start-over that found it closed is
`blocked-not-failed`, a recorded programme still open is `measured-not-passed`
(`TestPlayersPlayAProgramme`, `TestPlayersStartOverAProgramme`). A player whose `seekable` range
starts more than a segment past 0 loaded a programme whose start the channel does not hold: one it
joined late, or one whose start has already aged out of the channel's retention (`window`):
`blocked-not-failed` (#2400). `pickProgramme` cannot avoid either: the programme list does
not say which positions the channel holds. hls.js counts 0 from its first listed segment, so its
start check passes on such a programme too.

`node-restart` (#2400) presses the console's Restart mid-playback: `POST /api/node/restart` with
`Content-Type: application/json` on `--node-control`, the node's own control listener, which a
local node answers with no token (user, 2026-11-25); `--control` is a rig's `/actions/*` and is not
used. It presses once each player has played a segment past the start-up baseline, then reads
`GET /api/streams` at every sample: a new `node.pid` is the press handed over, `node.restart`
`refused` with a newer `at` is the press refused. The outcome is waited for as long as the node's
own bounds allow, 5·d + 2·`drainTimeout` + 10 s (the same-cut gate's five positions, the seal at
its floor and the successor's answer at the drain timeout each, and the successor's start;
`pressOutcomeBoundSeconds`, with `drainTimeout` from `GET /api/config`), as `internal/live`'s press
lanes wait; past that the press is undecided. d is the channel's own, read off its first variant
playlist through `--base-url` (the median `EXTINF`, `segmentSecondsOf`): an hls-pull channel takes
the source's (svt1's 3.2 s) and states it in no other document. The play-through, the press's bound
and `--programme`'s pick and end are all on that d; a node whose largest d is another channel's
longer one decides within a bound this d does not cover. Each player is held to #2400's rule, with no threshold: from the
baseline on, no new `waiting`, `stalled` or `error` event and no fatal error, `framesPresented`
rising from each of the driver's samples to the next, judged from the second sample on and never
against the baseline, which the first sample follows within a frame (so a load decided on its
first sample has no frames judged, and is `blocked-not-failed`, "fewer than two samples, frames not
judged", where it would have passed: user, 2026-12-01), and no `slate`; a handed-over press passes once the player has played past
everything it had buffered when the hand-over was read and two positions more, so the successor's
own media is on screen (`evaluateNodeRestart`). A refused press is `blocked-not-failed`, an
undecided one `measured-not-passed`. `--programme start-over|play-programme` plays that
scenario's programme across the press instead of the live edge, and holds it to its end as those
scenarios do. `--observe` presses nothing and watches a press something else makes (`rig.py
press`, #2401), seen on `/api/streams` the same way; an attempt that saw no press, the programme
played to its end or, on the live edge, the `--soak-seconds` window over, passes on the same rule
and says no press fell within it; a load whose first sample falls after the window reads that on
it, so it is `blocked-not-failed`, fewer than two samples. The run passes only if at least one attempt saw a press handed
over and every load that ran passed, so no press was refused and nothing stalled: a run whose decided
presses were all refused is `blocked-not-failed`, as each refused attempt is, and one in which no
attempt saw a press decided is `blocked-not-failed`, "no press seen"; both exit non-zero
(`runVerdict`, `observedRunVerdict`; user, 2026-11-27, #2486). A run with one press handed over and
another refused is `blocked-not-failed` too: a refused press keeps its attempt blocked-not-failed; a
run passes only when every decided press was handed over and nothing stalled (user, 2026-11-30). On
the live edge `--observe` needs `--soak-seconds`, and starts no load once that window is over
(user, 2026-12-01, #2486): an attempt `--repeat` still owes, or `--page viewer`'s dash load, lists
its player under the attempt's `notStarted`, "not started, window over", and on stderr; it is never
a pass and never counted, and the run is graded on the loads that ran (`loadNotStarted`,
`attemptOfLoads`). A pressing run and a `--programme` one have no window and start every load. So
a `--page viewer` `--observe` run does not watch dash across a press it saw on hls: dash's load
starts once hls's has finished, after the window when no press fell or once hls has played
through a hand-over. A run that must watch both players across one press drives them in one load,
`--page player` (the default, `--base-url` at hack/player's `serve.py`), with `--soak-seconds`
covering the press. A load that started inside the window but whose start-up straddles the
deadline reads its first sample after it, and is still `blocked-not-failed`, fewer than two
samples. `--cap-bps N` caps the page's throughput at N bit/s before it loads, by the same
`Network.emulateNetworkConditions` as `abr-settle`'s cap, and each load reports it as
`preNavCapBps`: the field trial's viewers pass the cap they derive from the link they share
(`hack/fieldtrial/viewers.py`, #2506). They take the highest rung where players × BANDWIDTH fits
that link and cap midway to the next rung up, `deriveCapBps`'s convention, since a player capped
exactly at a rung settles one rung lower (the user's D-2508-2); on the top rung they pass no cap.
Every viewers run is capped, the default six-viewer one too (the user's D-2508-1), so a default run
on a slow link may start nothing. The flags
are `node-restart`'s alone, and every other combination is refused before a browser starts:

```bash
node hack/player/drive.mjs --base-url http://127.0.0.1:18592 --page viewer --channel svt1 \
  --scenario node-restart --node-control http://127.0.0.1:18591 [--programme start-over] \
  [--observe --soak-seconds 86400] [--cap-bps 4628000]
```

`pdt-step` (#1356) plays an hls-pull channel whose origin was started to step its PDT back: once the
player plays stably it calls `await-pdt-step`, then holds the player to the recovery evaluator and
to unchanged stall counters (`evaluatePDTStepRecovery`). The origin steps once, so it runs with
`--repeat 1` (`TestPlayersRideABackwardPDTStepOnTheSegmentTimeline`).

`thumbnails` (#485) asks dash.js 5.2.1's `provideThumbnail(time, cb)` — through the page's
`openOriginHarness.dash.thumbnailAt(presentationTime)`, which hands dash.js the DVR-relative offset
it takes — at three points across the Period being played, and holds each answer to the tile the point's
presentation time owes on the node's absolute sheet grid, within one cadence, with the sheet served
as `image/jpeg`. With `--control` it then reconfigures the encoder and measures, before and after a
reload, the share of the new Period's listed sheets dash.js answers for: dash.js builds a Period's
thumbnail controller once, so a Period whose image set did not exist when the player first saw it
gets none until a reload (#992, an accepted limit). The share before the reload is recorded, not
graded; after it, every sample is owed. Two more places dash.js has no answer, both measured and
kept out of the graded samples: a Period it has not activated (its thumbnail controller is built in
`Stream.activate`), so earlier Periods of a player that joined at the live edge — recorded as
`earlierPeriods`; and the newest listed sheet, which the node lists at its last tile, a cadence
before its span ends and dash.js counts it available, so a time in it resolves to `NaN.jpg`.
hls.js has no thumbnail API and is reported
blocked-not-failed here; that it plays beside an `EXT-X-IMAGE-STREAM-INF` is `abr-settle`'s and
`forced-switch`'s to show, on the same channel (`TestPlayersAnswerThumbnailsBesideTheLadder`).

All switch/seek control goes through `window.openOriginHarness`'s own APIs, exactly as documented
above — `drive.mjs` never sets `video.currentTime` to force a rendition, and its DVR-seek scenario
uses `dash.seek()` for dash.js. (hls.js has no separate seek call of its own: the native element's
`currentTime` *is* its seek mechanism, resolved against hls.js's own `seekable` range — the
"never mutate the video element" rule is about switching renditions, which is what has dedicated
player APIs; ordinary seeking does not.)

**A baseline snapshot is taken once, right after playback visibly starts** (`readyState >= 2` and
`currentTime > 0` for whichever players loaded), before any scenario mutates anything. Every later
"did a stall/fatal counter change" check diffs against that one baseline, on purpose: dash.js fires
exactly one `waiting` event while it buffers its first segment, and diffing against a baseline that
already contains it is what keeps that startup wait from being misread as a switch stall on the
first scenario that runs. `assertions.mjs` carries this rule as `stallsUnchangedSinceBaseline` /
`newStallSinceBaseline`, tested directly in `assertions.test.mjs`.

**A forced switch does not flush the buffer**, so the level actually rendered lags the call by
however much was already buffered — two to three segments at the default. `drive.mjs` polls for up
to `SWITCH_SETTLE_TIMEOUT_SECONDS` (`assertions.mjs`, currently 10s: three segments at 2s plus a
4s margin) before calling a still-old level a failure rather than merely draining.

**Race-shaped scenarios repeat.** `--repeat` (default 3) runs the whole scenario that many times,
each on a fresh page/context with a fresh baseline, and the reported verdict is the *worst* one seen
across every player and every repeat (`combineVerdicts` in `assertions.mjs`) — an intermittent
failure on one of three runs is real evidence and is not averaged away by the other two passing.
Every attempt's structured snapshots are included in the JSON result printed on stdout, not just the
final verdict.

`--soak-seconds` adds a minimum wall-clock window for long-running evidence. The driver keeps
starting fresh attempts until both the repeat count and the soak window are satisfied; it does not
stretch one browser context for hours. This is the player-side primitive a later composed macOS
lane can use, not that lane itself. The report includes the requested window, actual attempt count,
start/end timestamps and elapsed duration beside the retained per-attempt snapshots, so a long run
is both machine-readable and attributable. A player-only attempt that raises is retained as
`inconclusive-harness` and the soak continues with a fresh context. A control scenario stops after
retaining such an attempt because its origin may be between opposite mutations; continuing against
unknown origin state would create evidence, not recover it. A `--programme` run has no soak and is
retained the same way; any other run without one ends at the raise, with no report. A
`--programme` run's raised `node-restart` attempt keeps the samples each player took and the press
as last read, and one that raised after the run was sent `SIGTERM` (`hack/fieldtrial/viewers.py`
stopping its viewers, on which Playwright closes the browser) is `blocked-not-failed` instead
(#2552). A soak's raised attempt keeps neither. Such an attempt has no baseline, so the trial
grader's start-up gate does not apply to it. Once Chrome has exited, a `SIGTERM` ends the run.

**`--expect-verdict` makes that verdict the success condition, not a label.** Without it, `drive.mjs`
exits 0 only when the combined verdict is `passed`. With `--expect-verdict measured-not-passed`, it
exits 0 only when the combined verdict *is* `measured-not-passed` — so a known-failing scenario that
starts passing again fails the invocation loudly (a superseded finding is news, and must not be
silently swallowed by a green run), and a scenario that produces a *different* failure than the one
expected also fails loudly rather than being treated as an equivalent "still red".

### Driving an origin mutation: the `--control` protocol

`kill-rendition`, `encoder-restart` and `reconfiguration` need something only the origin side can do
— cut a leg, stop/restart ffmpeg, restart the feed at new sizes — which `drive.mjs` cannot do itself.
It calls a small HTTP control endpoint instead, supplied with `--control <url>`. This section is the
exact, complete specification; the composed live-player test (`internal/live/player_live_test.go`)
implements the server side of it against `internal/live/harness_live_test.go`'s
`cutLeg`/`restoreLeg`, `stopFeed`/`restartFeed`, and `startFeedWithSizes(hi, mid, lo)`.

Transport: HTTP/1.1, JSON request and response bodies, `Content-Type: application/json` on both
sides. Every action is `POST <control>/actions/<action>`.

**Every one of these three scenarios establishes a precondition before it mutates anything, and
records the precondition in the JSON result.** `kill-rendition` waits for `auto` to settle exactly
on the target rung (`evaluateAbrSettle` with `expectedHeight`, reused rather than a sleep) before
cutting it; a player that never gets there is `blocked-not-failed` and is never handed to the
recovery evaluator, so it cannot come out `passed` by accident
(`killRenditionPreconditionVerdict`). `encoder-restart` and `reconfiguration` mutate the whole feed.
`encoder-restart`'s precondition is lighter — only that the player was genuinely playing, not still
mid-startup (`evaluateStablePlayback`). `reconfiguration` asks for more: the rung itself, not just
`currentTime`, must have held steady (`evaluateRungStable`, reusing `evaluateAbrSettle`'s own
settle-window computation) — not to predict a post-mutation rank (that model was tried and retired;
see `evaluateReconfigurationRecovery`'s doc comment in `assertions.mjs` for the 8.1s measurement that
retired it), but so the "was this player already stable before the boundary" evidence recorded per
attempt is honest rather than caught mid-startup. Either way the precondition is checked and recorded,
never assumed.

**`reconfiguration` asks for a ladder whose heights are all different from the starting one** —
`534x300 / 426x240 / 256x144` against the harness's `640x360 / 480x270 / 320x180`. Until 2026-09-21 it
asked for the starting sizes themselves, so the mutation was an encoder restart at the same format and
"decoding a rendition from the new ladder" was true of any height. The recovery verdict reads the
**decoded** height (`renderedHeightOf`), not the manifest's rung label, because the label is stale
across exactly this boundary: the first attempt of a run records hls.js decoding 300 lines while its
label still reads 360p (#224). Later attempts load a fresh page and the two agree again.

| Action | Method + path | Request body | Success response | Maps to |
|---|---|---|---|---|
| `cut-rendition` | `POST /actions/cut-rendition` | `{"rendition": "lo"}` | `200 {"ok": true, "action": "cut-rendition", "rendition": "lo"}` | `h.cutLeg("lo")` |
| `restore-rendition` | `POST /actions/restore-rendition` | `{"rendition": "lo"}` | `200 {"ok": true, "action": "restore-rendition", "rendition": "lo"}` | `h.restoreLeg("lo")` |
| `stop-encoder` | `POST /actions/stop-encoder` | `{}` | `200 {"ok": true, "action": "stop-encoder"}` | `h.stopFeed()` |
| `restart-encoder` | `POST /actions/restart-encoder` | `{}` | `200 {"ok": true, "action": "restart-encoder"}` | `h.restartFeed()` |
| `reconfigure-encoder` | `POST /actions/reconfigure-encoder` | `{"sizes": {"hi": "534x300", "mid": "426x240", "lo": "256x144"}}` | `200 {"ok": true, "action": "reconfigure-encoder", "sizes": {...}}` | `h.startFeedWithSizes(hi, mid, lo)` |
| `await-pdt-step` | `POST /actions/await-pdt-step` | `{}` | `200 {"ok": true, "action": "await-pdt-step"}` once every track told its step; `409` if one was told before the call | waits for the step the origin was started with (`internal/live/pdtplayer_live_test.go`) |
| `leg-map` | `GET /leg-map` | — | `200 {"hi": 1080, "mid": 720, "lo": 540}` | reports the *encoded height* each leg name actually feeds |

`kill-rendition` always cuts the `lo` leg — the one leg the composed control server implements.
`reconfigure-encoder`'s `sizes` are three `WxH` strings, one per leg, in `startFeedWithSizes`'s own
argument order.

**`GET /leg-map` exists because a leg name is nominal and the encoded height is not, and that
mapping is config-specific.** `examples/abr-ladder.cue` names `hi`/`mid`/`lo` `v1080`/`v720`/`v540`
and genuinely encodes them at those sizes. `hack/live/ladder.cue.tmpl` names the same three legs the
same way but feeds them through `internal/live/harness_live_test.go`'s
`startFeedWithSizes("640x360", "480x270", "320x180")` — so under that template `lo` is actually
**180p**, not 540p, and its declared bandwidth is `900000`, not `1412000`. `kill-rendition` needs to
know which rung the `lo` leg actually feeds before it can derive a cap or wait for a settle, and
the control endpoint — which started the encoder — is the authority on that mapping: it started the
encoder. A control server that does not serve `GET /leg-map` makes `kill-rendition` report
`blocked-not-failed`, by name, rather than guess a height.

**Refusal, defined once and read the same way everywhere.** Any action the driver cannot get a `2xx`
response for — a non-2xx status with `{"ok": false, "action": "...", "error": "<reason>"}` (e.g.
`422` for a malformed/unknown rendition or size, `409` for a conflicting in-flight mutation, `501`
for an action a given control-server build does not implement yet), a connection refused or timed
out, or `--control` never having been supplied at all — is read identically: the driver cannot
perform this scenario's mutation, so **the scenario's verdict is `blocked-not-failed`, never
`passed`**, and the refusal's reason (the JSON body's `error` field, or the network error text when
the endpoint is unreachable/absent) is carried into the JSON result as evidence. This is what
`assertions.mjs`'s `blockedNotFailedVerdict` encodes, and it is why running any control-dependent
scenario without `--control` is safe to do by accident — it can only ever report blocked, never a
false pass.

**Ordering.** The driver calls exactly the sequence a scenario names — `cut-rendition` then, once the
outcome is decided, `restore-rendition`; `stop-encoder` then, after a short pause to let the outage
register, `restart-encoder`; one `reconfigure-encoder` — and never calls an action twice without an
intervening opposite action. A control server is not required to reject a duplicate or out-of-order
call specially; refusing it in the general shape above is enough.

**`GET /leg-map` is metadata, not a mutation, and is read differently.** A non-2xx status or an
unreachable endpoint means the mapping is unresolved; `kill-rendition` then reports
`blocked-not-failed` naming the missing mapping, never a scenario-level refusal or a guessed height.

## Known library defect: dash.js startup null-dereference

dash.js 4.7.4 (the version `package-lock.json` pinned before #1532) can throw an uncaught exception during its own
startup, before it has parsed a manifest or fetched a single segment:

```
TypeError: Cannot read properties of null (reading 'range')
    at de (dash.all.min.js:2:222954)
```

Traced against the shipped, unmodified `node_modules/dashjs/dist/dash.all.min.js` (source-mapped by hand
against `dash.all.debug.js`, since this file is served exactly as npm installs it — never patched): the
throwing line is

```js
function de(e,n,r){try{Ae();var i=h.getCurrentDVRInfo().range;if(i.end<i.start){...
```

`h.getCurrentDVRInfo()` returns `null`, and `.range` is read off it unconditionally. `de` is dash.js's
own "is the stream's `availabilityStartTime` still in the future?" check — the same function that would
otherwise log `"Waiting for … ms before playback can start"` and schedule a retry via
`AST_IN_FUTURE` — so this is a genuine dash.js robustness gap: `getCurrentDVRInfo()` can legitimately be
unpopulated the first few times `de` runs (before dash.js has processed enough of the manifest/UTCTiming
sequence to compute it), and `de` does not guard for that case. It is external to this repository —
dash.js's own code, pinned exactly, never modified — not a open-origin defect and not a driver bug in the
sense of something this repository's own logic got wrong.

**Contention conditions it was observed under.** It did not reproduce against a lightly loaded standalone
origin (`open-origin serve` + `ffmpeg` + `serve.py`, nothing else) across eight consecutive attempts. It
reproduced repeatedly against `internal/live/player_live_test.go`'s composed harness — the same origin
plus three additional UDP PTS-tap relay goroutines (`Harness.startTaps`) and the `--control` server, all
running concurrently with headless Chrome on the same machine. The working theory is real resource
contention slowing dash.js's own startup sequence (manifest fetch, UTCTiming resolution, internal state
population) enough to widen the window in which `de` can run before `getCurrentDVRInfo()` is ready — not
a deterministic reproduction, an intermittent one that got measurably more frequent under load.

**How this driver handles it.** A `pageerror` listener installed before navigation
(`runOneAttempt` in `drive.mjs`) captures every uncaught exception on the page for the whole attempt.
`classifyPageError` (`assertions.mjs`) attributes each one to the player library whose own bundle URL the
stack trace names — `dash.all` for this defect — and `waitForPlaybackStarted` waits for each player
*independently* rather than requiring both `hls` and `dash` ready together: a player whose library has
already thrown is marked blocked the moment that happens, rather than the whole attempt waiting out a
20 s timeout and then throwing itself. `startupBlockCheck` (`assertions.mjs`) is what every scenario
runner asks first, and it turns this into `blocked-not-failed` naming the library and the exact error —
never `measured-not-passed`, since an already-crashed library produces no evidence about the scenario
under test — and, the property this exists for, it never withholds the *other* player's own result: `hls`
proceeds and is evaluated on its own merits in the same attempt. Before this, an uncaught exception here
crashed the whole attempt with no JSON printed at all, which could not distinguish "dash.js broke" from
"hls.js broke" from "the harness itself broke" — the JSON is now emitted either way.

If a future dash.js release fixes `de`'s own null check, this defect stops reproducing and
`startupBlockCheck` simply never fires for it again — nothing here needs to change for that day to
arrive; `classifyPageError`/`startupBlockCheck` are general-purpose, not specific to this one error
string.

## `drive-safari.py` — Safari's native engine, via Apple's own WebDriver

```bash
./hack/player/drive-safari.py --base-url http://127.0.0.1:8000 [--origin http://127.0.0.1:8081] --channel ladder
```

Python stdlib only — no Selenium, no third-party HTTP client, no virtualenv, matching
`hack/conformance/msvverdict.py`'s convention. It resolves `safaridriver` (checking `PATH` first,
then the two locations verified on this machine — `/System/Cryptexes/App/usr/bin/safaridriver`, of
which `/usr/bin/safaridriver` is a symlink — since a minimal PATH, such as a launchd job's, will not
reliably carry either), starts it on an allocated loopback port, creates a Safari session over the
W3C WebDriver protocol, navigates to `native.html`, polls
`window.openOriginNative.snapshot()` until playback actually starts, samples again after a settle
wait, and requires playback at 1.0×, advancing, unpaused, with no named `MEDIA_ERR_*`.

**Safari has no rendition-switch API**, so this script's claim is deliberately narrow: native HLS
starts and keeps playing through whatever origin scenario is already running. It says nothing about
ABR switch behavior — that evidence is `drive.mjs` against hls.js/dash.js, not this. Do not read a
Safari pass here as a ladder pass.

Every session is torn down on every exit path — a clean run, a WebDriver error, or a `SIGTERM`/
`SIGINT` (a custom `SIGTERM` handler exists specifically because Python's default action for it skips
`finally` blocks entirely) — because a leaked Safari Automation session leaves a Safari window owning
the machine. If the one-time system permission has not been granted, both the "process never opens
its port" and the "session creation is refused" shapes are recognized and answered with the same
direct instruction: run `safaridriver --enable` once.

`preflight_reason` checks the page before `safaridriver` is started — see "The precondition all three
driven lanes share" above. Because that check runs before the browser exists, it cannot see a
redirect or `native.html`'s own script throwing, so `run_check` additionally asks the loaded page
once, through `PROBE_SCRIPT` (which cannot itself throw, since `window.x` is a plain property read),
and reports a missing `window.openOriginNative` as a named verdict carrying where Safari actually
ended up.

**This side bypasses the system proxy for a loopback `--base-url`.** Measured on a machine with a
macOS system proxy configured: Python routes even `127.0.0.1` through it —
`urllib.request.proxy_bypass('127.0.0.1:8000')` is `False` — so a preflight made the ordinary way
answers with what the proxy thinks of the origin rather than whether the origin is up, and a machine
whose proxy is down would fail a run whose player page is fine. A false negative is worse than the
vague error being removed here, so loopback goes direct; a non-loopback `--base-url` keeps the
system's proxy settings, the way the browser being driven would. `drive.mjs` needs no equivalent:
Node's `fetch` (undici) ignores the system proxy unless a dispatcher is set explicitly.

## `console.mjs` — the operator console, driven

```bash
make live-player RUN='^TestPlayersDriveTheOperatorConsole$$'
```

`internal/live`'s `TestPlayersDriveTheOperatorConsole` starts a node of two channels
(`hack/live/console.cue.tmpl`), Prometheus in Docker scraping its control port every 5 s, and cuts one channel to filler; then
`console.mjs` drives Chrome through the console on the control port and prints one JSON object of
checks: the overview's fleet line, node panel and two cards with the cut one apart; the channel
page's layout, its folded sections and their summaries, and an open section kept over a reload; the
sparklines and all trends drawn from Prometheus; the player over HLS and then DASH, each playing,
each bar spanning its own window to within one segment (the HLS window after watching longer than it, the
`timeShiftBufferDepth` read off the channel's `timeline.mpd` before and after the bar, which grows on a channel younger than its window), the `live` caption at the bar's end, a
seek back (landing within one segment of the time its caption promised), the LIVE button back to the edge, the HLS bar's hover tile (a tile past its sheet's first, hovered at its middle and
held to the sheet URL and offset the image playlist under `/origin/` gives, #1860), and the mute state kept across the switch; unmute; the
timeline's filler span; and the edit drawer opened by `#/edit/{id}` with the player playing on under
it unremounted, the evaluated value of the cut channel's `window` (an expression of a hidden
`_windowSeconds`), an edit applied, one refused as stale (412, showing what the node holds now) and one refused with its field errors. It is a file of its own and not a `drive.mjs`
scenario because the console has no `window.openOriginHarness`: only the Chrome launch is shared.

The lane skips, with the command that fixes it, when Docker is missing, its daemon is down, or the
pinned image (`consolePrometheusImage` in `console_live_test.go`) is not pulled. On Docker Desktop
the container reaches the node's loopback control port through `host.docker.internal`; elsewhere it
runs on the host's network. The container is named `open-origin-live-prometheus-<pid>-<port>` and
removed at teardown. `--out` keeps a screenshot of each view, which the lane copies into its report.

## Testing the drivers without a browser

```bash
node --test 'hack/player/*.test.mjs'
python3 -m unittest discover -s hack/player -p 'test_*.py'
```

`assertions.mjs` holds every pass/fail decision `drive.mjs` makes, as pure functions over
`window.openOriginHarness.snapshot()` shapes — no import from `playwright`, so
`assertions.test.mjs` proves the state machine with `node --test` and no browser launched at all.
`probe.mjs` is the probe, which this page and `hack/viewer`'s both import (#2420);
`probe.test.mjs` checks its slate signature against the calibration measured in #331, its frame
hash, its band and its first-playing rule, and `index.test.mjs` the page's wiring of it.
`make viewer-check`, in `make check`, runs these Node files, which need no npm;
`make player-driver-check` runs them and the Python tests below.
The Node glob stays quoted so `node` expands it: `node --test <dir>`
treats its argument as a module to run, not a directory to search.
`test_drive_safari.py` proves `drive-safari.py`'s snapshot verdict logic,
session-teardown-on-error, the not-enabled error path, and every branch of the
preflight and missing-surface reporting above — including that the committed `native.html` satisfies
the check, so renaming `window.openOriginNative` in only one of the two files fails a test here
rather than a Safari run later. Against fabricated responses via `unittest.mock`: no Safari, no
`safaridriver`, no network beyond one loopback server the proxy-bypass regression starts for itself.

`hack/` has no `__init__.py` anywhere, so a dotted `python3 -m unittest hack.player.test_drive_safari`
does not import; `python3 -m unittest discover -s hack/player -p 'test_*.py'` is the form that
actually works, matching `conformance-verdict-check`'s own convention
(`hack/conformance`'s target in the `Makefile`) rather than a second one.
