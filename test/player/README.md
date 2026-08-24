# The player harness

Three files for the manual verification steps that need a real player rather than `curl`:
`serve.py` puts the player page and the delivery origin on one HTTP origin, `index.html` runs
hls.js and dash.js side by side against it, and `native.html` runs Safari's own HLS engine
through the same proxy so its requests show up in the same log.

They are here rather than in a shell history for the same reason `hack/tsfeed` and
`docs/ffmpeg-references.md` are: a verification run nobody else can repeat is a verification run
that proves nothing.

Python 3 only for the server — no packages, no virtualenv. The pages load hls.js 1.5.20 and
dash.js 4.7.4 from jsDelivr, so the browser needs network access once.

## Why a proxy

`internal/output/origin.go` serves five routes and no static files, and nothing in M1 asks it for
`Access-Control-Allow-Origin`. That splits the players in two:

- **Safari's native HLS engine needs nothing.** A media element loads a media resource without a
  CORS check, so `<video src>` cross-origin — or just navigating to the `.m3u8` — works today.
- **hls.js and dash.js cannot reach it from any page.** They fetch with XHR, so the same-origin
  policy applies, and the origin serves no page they could be same-origin with.

Proxying `/channels/*` through the port that serves the page removes the question, and is better
than a browser started with its security switched off: the bytes under test are unmodified. The
proxy forwards `Range`, passes 404s straight back — a 404 at the live edge is a real answer a
player is entitled to see — and streams a body that arrives without a `Content-Length` rather than
buffering it.

Checked before first use: a segment fetched through the proxy is byte-identical to the same segment
fetched from the origin.

## Running it

```bash
./hack/player/serve.py --origin http://127.0.0.1:8081 --port 8000
open 'http://127.0.0.1:8000/?channel=ladder'          # hls.js + dash.js
open 'http://127.0.0.1:8000/native.html?channel=ladder'   # Safari's own engine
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

Two things that decide whether such a run measures anything:

- **Leave ABR on `auto`.** A player pinned to a rendition is a player told never to leave it, which
  is not what a degradation item asks about.
- **Cap the bandwidth, or the ladder never gets used.** On loopback both players sit on the top
  rendition, so killing a lower one is invisible. `Network.emulateNetworkConditions` over CDP at
  ~2.2 Mbit/s is what makes `auto` settle on 540p, and only then does killing the 540p input
  measure a player's response to a rendition it is relying on.
