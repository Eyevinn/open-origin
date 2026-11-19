// The player's thumbnail lookup over the image playlists internal/hls writes
// (internal/hls/testdata/TestTheImagePlaylistsAreAGolden), #1511's second
// criterion: the thumbnail for an instant is the right tile of the right sheet.
// Run by `make console-check`.
import { test } from 'node:test';
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { PROTOCOLS, behind, below, depth, dock, dvrOf, gone, head, hlsConfig, imageStream, live, mount, offset, programmeRange, catchUp, rendition, sheets, tileAt, windowOf } from './player.js';

const golden = (name) =>
  readFileSync(new URL(`../../../hls/testdata/TestTheImagePlaylistsAreAGolden/${name}`, import.meta.url), 'utf8');

const base = 'http://node:8080/origin/channels/ch/hls/v1080-thumbs.m3u8';
const listed = sheets(golden('v1080-thumbs.m3u8.golden'), base);
const at = (iso) => Date.parse(iso) / 1000;

test('the multivariant playlist names its image stream, and one without says none', () => {
  const multivariant = golden('index.m3u8.golden');
  assert.equal(imageStream(multivariant), 'v1080-thumbs.m3u8');
  const without = multivariant.split('\n').filter((l) => !l.startsWith('#EXT-X-IMAGE-STREAM-INF')).join('\n');
  assert.equal(imageStream(without), null);
});

test('the image playlist is its sheets, dated from its EXT-X-PROGRAM-DATE-TIME and resolved under /origin/', () => {
  assert.deepEqual(listed.map((s) => [s.start, s.end, s.url]), [
    [at('2026-08-14T11:01:00Z'), at('2026-08-14T11:01:30Z'), 'http://node:8080/origin/channels/ch/7/v1080-thumbs/59556842.jpg'],
    [at('2026-08-14T11:01:30Z'), at('2026-08-14T11:02:00Z'), 'http://node:8080/origin/channels/ch/7/v1080-thumbs/59556843.jpg'],
  ]);
  assert.deepEqual(listed.map((s) => [s.width, s.height, s.cols, s.rows, s.duration]), [[320, 180, 3, 1, 10], [320, 180, 3, 1, 10]]);
});

test('the thumbnail for an instant is the right tile of the right sheet', () => {
  const sheet = (n) => `http://node:8080/origin/channels/ch/7/v1080-thumbs/${n}.jpg`;
  for (const [instant, url, x] of [
    ['2026-08-14T11:01:00Z', sheet(59556842), 0],
    ['2026-08-14T11:01:09.9Z', sheet(59556842), 0],
    ['2026-08-14T11:01:10Z', sheet(59556842), 320],
    ['2026-08-14T11:01:29.9Z', sheet(59556842), 640],
    ['2026-08-14T11:01:30Z', sheet(59556843), 0],
    ['2026-08-14T11:01:45Z', sheet(59556843), 320],
    ['2026-08-14T11:01:59Z', sheet(59556843), 640],
  ]) {
    const tile = tileAt(listed, at(instant));
    assert.deepEqual(tile && [tile.url, tile.x, tile.y, tile.width, tile.height], [url, x, 0, 320, 180], instant);
  }
});

test('an instant no listed sheet covers has no thumbnail', () => {
  assert.equal(tileAt(listed, at('2026-08-14T11:00:59Z')), null);
  assert.equal(tileAt(listed, at('2026-08-14T11:02:00Z')), null);
  assert.equal(tileAt([], at('2026-08-14T11:01:00Z')), null);
});

// hls.js's LevelDetails as LEVEL_UPDATED hands it over: fragments with a media
// start and a duration. Five minutes into a session at d = 2 s, the media
// playlist's fifteen segments (hlsWindow unset, 15·d) start at 300 s.
test('the bar spans the media playlist hls.js last loaded, not the session', () => {
  const fragments = Array.from({ length: 15 }, (_, i) => ({ start: 300 + 2 * i, duration: 2 }));
  assert.deepEqual(windowOf({ fragments }), { start: 300, end: 330 });
  assert.equal(windowOf({ fragments: [] }), null);
  assert.equal(windowOf(null), null);
});

// dash.js's getDvrWindow, the MPD's timeShiftBufferDepth as dash.js holds it:
// media start and end, in the presentation's own time.
test('the DASH bar spans dash.js\'s DVR window, and none before it has one', () => {
  assert.deepEqual(dvrOf({ start: 1786701540, end: 1786701600, size: 60, startAsUtc: NaN, endAsUtc: NaN }), { start: 1786701540, end: 1786701600 });
  assert.equal(dvrOf({}), null);
  assert.equal(dvrOf(undefined), null);
});

test('the bar states its depth and what sets it, for each protocol', () => {
  assert.equal(depth(30), "seeks back 30.0s: the channel's HLS window, which hlsWindow sets");
  assert.equal(depth(60, 'DASH'), "seeks back 1m00s: the MPD's timeShiftBufferDepth");
  assert.deepEqual(PROTOCOLS, ['HLS', 'DASH']);
});

test('LIVE reads at the edge within the library\'s target latency, and how far behind otherwise', () => {
  const r = { start: 300, end: 330 };
  // hls.js at d = 2 s targets 6 s behind the playlist's end.
  assert.equal(live(behind(r, 6, 324)), '● LIVE');
  assert.equal(live(behind(r, 6, 323.6)), '● LIVE');
  assert.equal(live(behind(r, 6, 313)), '−11s · LIVE');
  assert.equal(live(95), '−1m35s · LIVE');
});

test('the caption names the playing rendition', () => {
  assert.equal(rendition(1080, 6e6), '1080p · 6.0 Mbit/s');
  assert.equal(rendition(undefined, 6e6), '');
});

test('the playhead marker stays on the bar when the playhead is outside the window', () => {
  const r = { start: 300, end: 330 };
  assert.equal(head(315, r), 50);
  assert.equal(head(290, r), 0);
  assert.equal(head(340, r), 100);
});

// The IntersectionObserver's entries for the player's place on the page, as
// the browser hands them over (#1550 sitting 2: a browser paused the player
// scrolled out of view, so it docks in a corner and keeps playing).
test('the screen docks while none of its place is in view and returns when any of it is', () => {
  const classes = new Set();
  const screen = { classList: { toggle: (name, on) => (on ? classes.add(name) : classes.delete(name)) } };
  const out = { isIntersecting: false };
  const back = { isIntersecting: true };
  dock(screen, [back]);
  assert.equal(classes.has('docked'), false);
  dock(screen, [out]);
  assert.equal(classes.has('docked'), true);
  dock(screen, [out, back]);
  assert.equal(classes.has('docked'), false, 'the last entry of a batch is where the place is now');
  dock(screen, [back, out]);
  assert.equal(classes.has('docked'), true);
});

// The sticky header (#top) covers the viewport's top, so the observer's root
// starts below it (#1595 review nit 2), at whatever height it measures now: a
// header that wraps at phone width is taller.
test('the place counts as in view only below the header, at its measured height', () => {
  assert.equal(below({ offsetHeight: 52 }), '-52px 0px 0px 0px');
  assert.equal(below({ offsetHeight: 118 }), '-118px 0px 0px 0px');
  assert.equal(below(null), '0px 0px 0px 0px');
});

// Catch-up mode (#1551): the bar above the video, the bar's span over the
// programme's document, the time into it, and a document gone from the window.
const sportnytt = { title: 'Sportnytt', from: '2026-08-14T15:00:00Z', to: '2026-08-14T15:30:00Z' };

test('catch-up mode says what plays, with a way back to live', () => {
  assert.equal(catchUp(sportnytt),
    '● Catch-up <b>Sportnytt</b> 15:00–15:30Z<button type="button" class="btn back" data-back>Back to live</button>');
  assert.equal(catchUp({ ...sportnytt, title: '<i>x</i>' }).includes('<i>'), false);
  assert.equal(gone(sportnytt),
    '<div>Sportnytt has left the channel\'s window.<br><button type="button" class="btn" data-back>Back to live</button></div>');
});

test('the catch-up bar spans the programme, from its start to its end, whatever the document starts at', () => {
  // A document whose first segment is the programme's start.
  assert.deepEqual(programmeRange(sportnytt, Date.parse(sportnytt.from)), { start: 0, end: 1800 });
  // A programme the channel joined 18 s late: currentTime 0 is 15:00:18Z.
  const late = programmeRange(sportnytt, Date.parse('2026-08-14T15:00:18Z'));
  assert.deepEqual(late, { start: -18, end: 1782 });
  assert.equal(head(0, late), 1);
});

test('the time into a programme reads as minutes and seconds, and hours past an hour', () => {
  assert.equal(offset(1084_000), '18:04');
  assert.equal(offset(0), '0:00');
  assert.equal(offset(-500), '0:00');
  assert.equal(offset(3729_900), '1:02:09');
});

// fake is a node of the page mount draws into: what it is styled, written and
// listened on with, and the children it is asked for, made on first ask.
function fake(children = {}) {
  const listeners = {};
  return {
    style: {}, hidden: false, textContent: '', innerHTML: '', classList: { toggle() {}, remove() {} },
    setAttribute() {}, addEventListener(type, f) { listeners[type] = f; }, removeEventListener() {}, replaceWith() {},
    querySelector: (sel) => (children[sel] ??= fake()), querySelectorAll: () => [],
    getBoundingClientRect: () => ({ left: 0, width: 100 }), clientWidth: 100, listeners,
  };
}

// The scrub's hover over hls.js (#1643): mount reads the multivariant playlist
// and the image playlist it names from the origin, and the pointer over the
// bar draws the tile of the sheet covering the instant under it. hls.js is a
// stub handing over a 60 s window whose currentTime 30 plays 11:01:30.
test('the hover draws the right tile of the right sheet, read from the origin', async () => {
  const root = 'http://node:8080/origin/channels/ch/hls/';
  const answers = { [`${root}index.m3u8`]: golden('index.m3u8.golden'), [`${root}v1080-thumbs.m3u8`]: golden('v1080-thumbs.m3u8.golden') };
  const fetched = [];
  let hls = null;
  class Hls {
    static Events = { LEVEL_LOADED: 'loaded', LEVEL_UPDATED: 'updated', ERROR: 'error' };
    static ErrorTypes = {};
    static isSupported() { return true; }
    constructor() { hls = this; this.handlers = {}; this.targetLatency = 0; }
    on(event, f) { this.handlers[event] = f; }
    loadSource(url) { this.source = url; }
    attachMedia() {}
    destroy() {}
  }
  class Observer { observe() {} disconnect() {} }
  const video = fake();
  const element = fake({ '.msg': { innerHTML: '', querySelector: () => null } });
  const saved = Object.fromEntries(['window', 'document', 'location', 'fetch', 'ResizeObserver', 'IntersectionObserver'].map((n) => [n, globalThis[n]]));
  Object.assign(globalThis, {
    window: { Hls }, location: { href: 'http://node:8080/' }, ResizeObserver: Observer, IntersectionObserver: Observer,
    document: { createElement: () => video, getElementById: () => fake() },
    fetch: async (url) => (fetched.push(url), answers[url] === undefined ? new Response('', { status: 404 }) : new Response(answers[url])),
  });
  const stop = mount(element, 'ch');
  try {
    for (let i = 0; i < 50 && !hls?.handlers.updated; i++) await new Promise((resolve) => setImmediate(resolve));
    for (let i = 0; i < 50 && fetched.length < 2; i++) await new Promise((resolve) => setImmediate(resolve));
    await new Promise((resolve) => setImmediate(resolve));
    assert.equal(hls.source, `${root}index.m3u8`);
    assert.deepEqual(fetched, [`${root}index.m3u8`, `${root}v1080-thumbs.m3u8`]);
    hls.handlers.updated(null, { details: { fragments: Array.from({ length: 30 }, (_, i) => ({ start: 2 * i, duration: 2 })) } });
    hls.playingDate = new Date('2026-08-14T11:01:30Z');
    video.currentTime = 30;
    const tip = element.querySelector('.tip');
    const tile = tip.querySelector('.tile div');
    const sheet = (n) => `url("http://node:8080/origin/channels/ch/7/v1080-thumbs/${n}.jpg")`;
    for (const [x, image, position] of [
      [25, sheet(59556842), '-320px 0px'], // 11:01:15, the second tile of the first sheet
      [50, sheet(59556843), '0px 0px'], // 11:01:30, the first tile of the second
      [99, sheet(59556843), '-640px 0px'], // 11:01:59.4, its third
    ]) {
      element.querySelector('.seek').listeners.mousemove({ clientX: x });
      assert.equal(tip.style.display, 'block');
      assert.match(tip.innerHTML, /^<div class="tile" style="height:90px">/, `at ${x}`);
      assert.deepEqual([tile.style.backgroundImage, tile.style.backgroundPosition, tile.style.width, tile.style.height, tile.style.transform],
        [image, position, '320px', '180px', 'scale(0.5)'], `at ${x}`);
    }
  } finally {
    stop();
    for (const [name, value] of Object.entries(saved)) value === undefined ? delete globalThis[name] : (globalThis[name] = value);
  }
});

// hls.js 1.5.20 starts an open EVENT playlist's alternate-audio rendition at
// its live-sync position whatever startPosition says, so a catch-up of a long
// airing programme buffered video from 0 and audio from the edge and never
// played (svt1, 2026-11-04). A programme gets its start and no live sync; live
// gets hls.js's own defaults.
test('hls.js plays a programme from its start with no live sync, and live with its defaults', () => {
  assert.deepEqual(hlsConfig(undefined), {});
  assert.deepEqual(hlsConfig(0), { startPosition: 0, liveSyncDurationCount: 1e6, liveMaxLatencyDurationCount: Infinity });
});
