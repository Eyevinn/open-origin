# hack/viewer — fluxplayr, the end-user page

A page that lists a node's channels and each channel's programmes, and plays the channel live, the
airing programme from its start, or a recorded programme from its start to its end, in hls.js,
Safari's own HLS engine or dash.js (#1504, epic #1500). A `hack/` tool: the node does not serve it.

```sh
npm ci --prefix hack/player          # once: the pinned hls.js and dash.js
./hack/viewer/serve.py --delivery http://127.0.0.1:8081
open http://127.0.0.1:8001/
```

The page's layout and words are the user's, approved from five mockups on 2026-11-02 (#1552). On
2026-11-04 the user asked for a logo, programme thumbnails on the timeline and a shelf of recordings
under it, which the page calls fluxplayr, and then for a gopher: open-origin's (`images/favico.svg`,
adapted from the Go gopher by Renée French, CC BY 4.0) with a play badge for its segment badge, the
header's mark and the favicon, in the open-origin logo's slate, sky and amber.

- **Times of day** are on the viewer's clock, in the browser's language, and 24-hour wherever the
  viewer's time zone is in Europe: a browser exposes its language but not the region set beside it,
  so an en-US browser in Europe/Stockholm writes 21:00 (user, 2026-11-04). Elsewhere the browser
  locale's own clock applies.
- **Posters**: each programme's picture, in the guide, on its card and in "More from …", is the
  schedule's image (the list's `icon`, SVT's for svt1), else a frame of its own from the image track
  30 s in (halfway to now while it is younger than a minute), else its title's first letter.
- **The guide** (the home, wider than 700 px): one row per channel, time across, a now line. Left of
  it is recorded, on it is live, right of it the one upcoming programme the node lists. A channel not
  LIVE says so under its name. Clicking the programme on now opens the channel live; clicking a
  recorded one plays it. One that has left the window is hatched and the next one dashed; neither is
  clickable, and hovering says why. The guide spans the earliest listed start to the latest end when
  the median programme gets at least 200 px that way, else 200 px per median programme (96 until
  blocks carried posters), scrolled sideways with the channel names pinned, opening with now at 70 %
  of the view; **Now** scrolls back. Ticks step 5, 10, 15, 30 min, 1, 2, 3 or 6 h, the first at
  least 70 px apart, on the viewer's clock. A block shows its poster from 150 px wide, its title,
  span and category from 40 px, and under 40 px its title on hover only, where the sub-title joins
  it.
- **Recorded**, under the guide: per channel, a card for each playable recording, newest first,
  scrolled sideways: its poster with its length, title, sub-title, span, category and two lines of
  its description. A card plays the recording.
- **The watch page**: `#{channel}` plays the channel live, `#{channel}/{from}` one programme, `from`
  as the list spells it; both reload and share. **The player has the page's own controls** over the
  video, not the browser's, which cannot show an image track (user, 2026-11-04): its bar spans the
  programme with a knob at the playhead, then play and pause, mute and volume, the playhead's
  instant and the programme's span, a pill naming what plays (a start-over's or a recording's takes
  it to live) and full screen. Full screen takes the player, controls and previews with the video;
  an iPhone, which full-screens a video only in its own player, gets that. The controls hide after
  2.5 s of a resting pointer on a playing video. Keys: space or k plays and pauses, f is full screen,
  m mutes, the arrows step 5 s. The bar under the player names what plays
  (**Live**, **Start-over**, **Recorded**) with the programme's title and one action,
  **Start over** while live and **Go live** otherwise. Under it, the programme's sub-title, category
  and description, where the schedule gives them. "More from …" lists the channel's programmes
  under **Earlier**, **On now** and **Up next**: **Live** and **From start** on the airing one,
  **Play** on a recorded one. **← Guide** goes back.
- **Scrub previews** (#1579; user, 2026-11-02; on the player's own bar since 2026-11-04, in and out
  of full screen): hovering or dragging the player's bar shows,
  above the pointer, the channel's image-track tile at that instant and the instant on the viewer's
  clock, for live, a start-over and a recorded programme, never past now. Letting go plays from
  there: a programme seeks, and live starts the airing programme over from that instant. A channel
  with thumbnails off (the default) shows the instant alone, as does an instant past the image
  track's newest complete sheet.
- **The debug tab**, on the watch page, collapsed until clicked. Events: the player library's and the
  video element's events, warnings and errors, filtered all / warn / error (a level and those above
  it), copied as JSON. The log keeps the newest 1000 events, n = 1000 being the user's choice (#1633;
  no derivation is claimed: the pane is hidden on the other tabs and while the section is closed, and
  sizes to its content); Copy JSON copies the shown lines of that list, and each new event adds one
  line. Stats: position, buffer ahead, behind the live edge, rendition, bitrate, dropped frames.
  Node: the channel's state and now/next from `/channels`, and its raw programme list.
- **A phone** (700 px and below) has no guide: the watch page with channel tabs under the player,
  each with its now title, and the debug tab at its foot. It opens on the first channel live.

Playback tries to start with sound; a browser that refuses (a link opened with no click behind it)
gets it muted. A mute of the viewer's own stays across programmes. dash.js starts the element
itself, from `initialize`: it refreshes a live MPD only once it has seen the element's `play` event,
so a page that plays first leaves `timeline.mpd` stalled seconds in (#1580). The player menu at the top right
picks the engine; on a watch page a change plays what it plays again in the new engine. Leaving
dash.js for another engine can log `Cannot set properties of null (setting 'playbackRate')` from
`dash.all.min.js`: rate listeners dash.js 5.2.1's `reset()` leaves on the element, dash.js's own and
harmless (seen on #1557; not reported upstream). dash.js
runs with `hack/player`'s settings: live catch-up on at ±0.05 for live, off for a start-over and a
recorded programme (user, 2026-11-02). hls.js plays a programme from its start with no live sync:
hls.js 1.5.20 starts an open EVENT playlist's alternate audio at its live-sync position whatever
`startPosition` says, so a start-over of a long airing programme (svt1) buffered video from 0, audio
from the live edge, and never played (2026-11-04). `?mpd=manifest` hands dash.js `dash/manifest.mpd` in place
of `dash/timeline.mpd`, as `hack/player`'s page does.

The guide and the tabs reload when the earliest airing programme of any channel ends, or with none
airing when the next starts, by the viewer's clock: the schedule sets the pace, not a timer. If the
node still lists the programme airing then, the page asks again each second until it turns. It
also asks each second while `/channels` names a programme on now that the channel's list does not
yet list airing, and only while the channel is `LIVE` whatever its list records (user, 2026-11-03),
or the list's last recorded programme ends at that one's start: the node writes a programme's row at
the first segment it completes after the start (user, 2026-11-02). It stops when the row appears. A
reload that fails asks again a second later.

## The laptop rig

`rig.py` brings up what the page and the console need on one laptop, from a tree with `./open-origin`
built (`make build`) and `hack/player`'s modules installed (#1601):

```sh
./hack/viewer/rig.py             # Ctrl-C stops every process and the container it started
open http://127.0.0.1:18592/     # the viewer page; the console is http://127.0.0.1:18591/
```

- `test`: a local ffmpeg feed in three renditions (720p, 540p, 360p), with the UTC wall clock to the
  millisecond and the airing programme's title drawn in the middle of the picture, on an XMLTV
  schedule of 5 min programmes on the wall clock's grid. ffmpeg needs `drawtext` (Homebrew's
  `ffmpeg-full` has it). The clock is the wall clock when the frame is drawn (`RTCTIME`), and the
  title turns on the programme's boundary by that clock, so it reads the same in a recording as live.
- `svt1`: SVT1 pulled by the node, its 360p and 720p renditions and Swedish audio, on SVT's own
  schedule through `hack/fieldtrial/svt-eit.py`. `--no-svt1` leaves it out.
- `--window N` keeps N hours on each channel instead of 2, and sizes `segdirQuota` for them.
- **Restart** in the console's header starts a new build without stopping the rig: the node starts
  `./open-origin serve --takeover` as it is on disk, which takes it over, and the old node exits. The
  rig follows the taker by the pid `/api/streams` names, says so, and runs it beside the same
  feed, page and Prometheus, so `make build` then Restart runs the new build. Ctrl-C stops the
  taker too. A refused Restart leaves the old node running. Any other exit of the node stops the rig.
- Both keep a 2 h window on disk, 8,482 MiB at most (`segdirQuota`, the declared bandwidths times
  the window; 18,031 MiB with `--svt1-all`), under `--out` (default `$TMPDIR/open-origin-laptop-rig`).
- With Docker and the console lane's pinned Prometheus image pulled, a Prometheus scrapes the
  control port every 5 s and the console draws trends; without, the rig says so and runs on.
- Every listener is on 127.0.0.1: ports 18590 (delivery), 18591 (control, the console), 18592 (the
  page), 18593 (Prometheus) and UDP 18571 to 18573 (the feed). A port already held is refused before
  anything starts.
- `--svt1-all` gives `svt1` all of `hack/fieldtrial/svt1-pull.cue`'s renditions, for a live demo
  from a box (#1599). The listeners stay on 127.0.0.1 there too, and a laptop reaches the page and
  the console over `ssh -L 18591:127.0.0.1:18591 -L 18592:127.0.0.1:18592 <box>`. The node refuses
  a control listener off loopback with no token (MON-10).
- The rig's pid is in `<out>/rig.pid` while it runs. A rig started under `setsid` on another box is
  stopped with `kill $(cat <out>/rig.pid)`, which tears down everything, as Ctrl-C does.

## What it reads

| Page | From | Route |
|---|---|---|
| the channel list | delivery listener | `GET /channels` (OUT-13): `id`, `state`, `programme` |
| a channel's programmes | delivery listener | `GET /channels/{ch}/programmes` (OUT-12) |
| live | delivery listener | `/channels/{ch}/hls/index.m3u8`, `/channels/{ch}/dash/timeline.mpd` |
| a programme | delivery listener | `/channels/{ch}/programmes/{from}/hls/index.m3u8`, `…/dash/timeline.mpd` |
| scrub previews | delivery listener | the image playlist `/channels/{ch}/hls/index.m3u8`'s `EXT-X-IMAGE-STREAM-INF` names, and its sheets |

The scrub previews read the channel's HLS image playlist whatever the engine: the DASH image
AdaptationSet addresses the same sheets under the same numbers (OUT-1). A programme's own documents
carry no image track (epic #1500), so a recorded programme and a start-over read the channel's,
whose window holds every playable programme. A sheet starts at the playlist's
`EXT-X-PROGRAM-DATE-TIME` plus the `EXTINF`s before it, and `EXT-X-TILES` says which tile of it
stands for which instant. The bar's progress and a release count from the instant the playing
document's 0 stands for, as its engine reads it (hls.js the first segment's
`EXT-X-PROGRAM-DATE-TIME`, dash.js the MPD's `availabilityStartTime`, Safari `getStartDate()`), not
from the programme's `from`. A document lists from the start of `from`'s segment, or, on a
programme the channel joined late, from the store's first position.

A programme's URL is built from the row's `from` exactly as the list spells it. It is not escaped:
the origin routes on the raw path, so `%3A` for a colon names no programme and answers 404.

A row is greyed out, with no button, when it is the schedule's next programme or the node lists it
`playable: false`, which a programme whose start has left the channel's window is (a decision of
2026-10-30: no partial asset). A recorded programme's documents are closed (HLS `ENDLIST`, a static
MPD) and play from their start. The airing programme's are still live, so the page tells each
engine to start at the programme's start: hls.js `startPosition: 0` (the first segment of the EVENT
playlist), Safari a seek to the start of `seekable`, dash.js a start of 0 (the programme MPD's
`availabilityStartTime` is the programme's start and its first Period starts at 0; a `posix:` start
would add the client's clock error).

## The harness

The page defines `window.openOriginHarness`, `hack/player`'s surface (`hack/player/README.md`) over
its one player, so `hack/player/drive.mjs --page viewer` judges this page as it judges that one
(#2395): `snapshot()` answers the chosen engine's fields under `hls` (hls.js) or `dash` (dash.js),
the other `{unsupported: true}`, and both for Safari's own engine. The counters are each load's.
Its probes, a 64x36 canvas readback and an audio tap each second (`framesPresented`, `frameHash`,
`hashUnchangedFor`, `slate`, `audioLevel`), start only when the address carries `?harness`, which
the driver sets: a viewer's device pays for neither (user, 2026-11-25). The switch and seek calls
of `hack/player`'s harness are not here: no scenario run on this page uses them.

## The proxy

`serve.py` serves the page and proxies the delivery listener from one origin, for the reason
`hack/player/README.md` gives ("Why a proxy"): the delivery listener sends no `Access-Control-*`
headers, so the JS players can only reach it from the page's own origin. It reuses
`hack/player/serve.py`'s proxy, as the field-trial portal does. It holds no credential and forwards
none: only `range`, `accept`, `accept-encoding` and `user-agent` reach the listener. It knows no
control listener: the page reads the public listener only (MON-10, #2394), so a node with a control
bearer token lists its channels to it as one without does.

It serves the page, `viewer.mjs`, the two player bundles from `hack/player/node_modules`,
`hack/player`'s `/probe.mjs` (#2420), `/channels` and `/channels/*`. Every other path, `/api/streams` among them, is 404 and reaches no
listener.

## Tests

- `make viewer-check` (in `make check`; needs Node 18 or later, no npm): `test_serve.py`, what the
  proxy serves, forwards and refuses; `test_rig.py`, the rig's schedule, title, cue, feed graph and
  port refusal; and `viewer.test.mjs` (also run by `make player-driver-check`): the URL each button plays, where it
  starts, which rows are greyed out, the guide's scale, ticks and targets, the addresses, when the
  guide is due again (a list behind its schedule included), the dash.js settings per mode, what
  the bar under the player says, the tile a scrub shows, read from `internal/hls`'s image
  playlist goldens, and the harness's snapshot and counters.
- No lane plays this page in a browser: `viewer.test.mjs` calls stubs of hls.js, dash.js and the
  video element, so it is the page logic's only coverage (#1630). The live-player lane (#1505)
  plays `hack/player`'s page, not this one. `drive.mjs --page viewer` ("The harness") plays it in
  Chrome by hand, against a node you started; Safari's engine here is a human sitting's.
