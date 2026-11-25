// viewer.mjs: the URLs each button plays, where it starts, and which programme
// rows are greyed out (#1504). Rows are shaped as GET /channels/{ch}/programmes
// answers them (#1503): id, title, from, to, state, playable.
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { test } from 'node:test';
import {
  attach, BADGES, block, bufferAhead, clock, counters, dashSettings, documentURL, due, dueIn, duration, EVENTS_MAX, GROUPS, lags, hashFor, hhmm,
  harnessSnapshot, hhmmss, hourCycle, imageStream, listChannels, logEvent, MIN_BLOCK, mode, NOW_AT, nowBar, poster, POSTER_MIN, POSTER_MS, posterStyle, programme,
  recordings, RETRY_MS, route, rowButtons, scrollTo, scrub, sheets, stateNote, TICK_GAP, ticks, tileAt, timeline, TITLE_MIN,
} from './viewer.mjs';

const from = '2026-11-02T10:00:00Z';
const row = (state, playable) => ({ id: 'p', title: 'News', from, to: '2026-11-02T10:30:00Z', state, playable });

test('the live documents are the channel routes', () => {
  assert.equal(documentURL('svt1', 'hlsjs'), '/channels/svt1/hls/index.m3u8');
  assert.equal(documentURL('svt1', 'native'), '/channels/svt1/hls/index.m3u8');
  assert.equal(documentURL('svt1', 'dash'), '/channels/svt1/dash/timeline.mpd');
  assert.equal(documentURL('svt1', 'dash', '', 'manifest'), '/channels/svt1/dash/manifest.mpd');
});

test('a programme document is under its from, written verbatim', () => {
  assert.equal(documentURL('svt1', 'hlsjs', from), '/channels/svt1/programmes/2026-11-02T10:00:00Z/hls/index.m3u8');
  assert.equal(documentURL('svt1', 'dash', from), '/channels/svt1/programmes/2026-11-02T10:00:00Z/dash/timeline.mpd');
  assert.equal(documentURL('svt1', 'dash', from, 'manifest'),
    '/channels/svt1/programmes/2026-11-02T10:00:00Z/dash/manifest.mpd');
  assert.doesNotMatch(documentURL('svt1', 'hlsjs', from), /%/);
});

test('a recorded programme plays from its start to its end', () => {
  assert.deepEqual(programme('svt1', 'hlsjs', row('recorded', true)),
    { label: 'Play', url: `/channels/svt1/programmes/${from}/hls/index.m3u8`, start: 0 });
  assert.equal(programme('svt1', 'native', row('recorded', true)).start, 0);
  assert.deepEqual(programme('svt1', 'dash', row('recorded', true)),
    { label: 'Play', url: `/channels/svt1/programmes/${from}/dash/timeline.mpd`, start: 0 });
});

test('the airing programme plays from its start, not its live edge', () => {
  assert.deepEqual(programme('svt1', 'hlsjs', row('airing', true)),
    { label: 'From start', url: `/channels/svt1/programmes/${from}/hls/index.m3u8`, start: 0 });
  assert.equal(programme('svt1', 'native', row('airing', true)).start, 0);
  // The programme MPD's availabilityStartTime is its start and its first Period
  // starts at 0, so dash.js gets 0, not a posix: instant it would shift by the
  // client's clock error.
  assert.deepEqual(programme('svt1', 'dash', row('airing', true)),
    { label: 'From start', url: `/channels/svt1/programmes/${from}/dash/timeline.mpd`, start: 0 });
});

test('the next programme and an unplayable one are greyed out', () => {
  for (const r of [row('next', false), row('recorded', false), row('airing', false), row('next', true), row('other', true)]) {
    for (const engine of ['hlsjs', 'native', 'dash']) {
      assert.equal(programme('svt1', engine, r), null, `${r.state} playable=${r.playable} in ${engine}`);
    }
  }
});

test('a row with no offer has no button and the page greys it out', () => {
  for (const r of [row('next', false), row('recorded', false), row('next', true)]) {
    assert.deepEqual(rowButtons('svt1', 'hlsjs', r), [], `${r.state} playable=${r.playable}`);
  }
  assert.deepEqual(rowButtons('svt1', 'hlsjs', row('recorded', true)), [{ label: 'Play', hash: `#svt1/${from}` }]);
  const page = readFileSync(new URL('./index.html', import.meta.url), 'utf8');
  assert.match(page, /if \(!buttons\.length\) \{\n\s*li\.className = 'off';/);
  assert.match(page, /#programmes li\.off \{ opacity: 0\.4; \}/);
});

test('the airing row offers Live, then its own start-over, and Live alone when its start has left the window', () => {
  assert.deepEqual(rowButtons('svt1', 'dash', row('airing', true)),
    [{ label: 'Live', hash: '#svt1' }, { label: 'From start', hash: `#svt1/${from}` }]);
  assert.deepEqual(rowButtons('svt1', 'dash', row('airing', false)), [{ label: 'Live', hash: '#svt1' }]);
});

test('a channel that is not LIVE says its state under its name', () => {
  assert.equal(stateNote({ id: 'svt1', state: 'LIVE' }), '');
  assert.equal(stateNote({ id: 'svt1', state: 'FILLER' }), 'FILLER');
  assert.equal(stateNote({ id: 'svt1', state: 'DEGRADED' }), 'DEGRADED');
});

// refresh is the page's only reload, and it ends in exactly one timer: each
// refresh arms the next only after its last await, and clears the old one
// first, so no two overlap and no load needs a ticket to know it was overtaken.
test('refresh is called only by the first await and the timers it arms', () => {
  const page = readFileSync(new URL('./index.html', import.meta.url), 'utf8');
  const uses = page.replace(/\/\/[^\n]*/g, '').match(/[^\n]*\brefresh\b[^\n]*/g).map((l) => l.trim());
  assert.deepEqual(uses, [
    'async function refresh() {',
    'if (wait !== null) reload = setTimeout(refresh, wait);',
    'await refresh();',
  ]);
});

// The page's side of attach, which no browser-less test runs: play gives
// attach the engine, the offer and the mode, and the lists use the builders.
test('the page gives each offer to attach and draws the buttons and states the builders give', () => {
  const page = readFileSync(new URL('./index.html', import.meta.url), 'utf8');
  assert.match(page, /attach\(engine, choice, what\.mode, \{ Hls: window\.Hls, dashjs: window\.dashjs, video, log, status, refused, count \}\)/);
  assert.match(page, /return play\(\{ url: documentURL\(r\.channel, engineSelect\.value, '', mpd\) \}, \{ mode: 'live' \}\);/);
  assert.match(page, /const what = \{ mode: mode\(row\), row \};\n\s*play\(offer, what\);/);
  assert.match(page, /const buttons = rowButtons\(ch, engineSelect\.value, row, mpd\);\n\s*for \(const b of buttons\) \{[\s\S]*?button\.onclick = \(\) => go\(b\.hash\);/);
  assert.match(page, /if \(stateNote\(c\)\) name\.append\(el\('small', '', stateNote\(c\)\)\);/);
  assert.match(page, /if \(stateNote\(ch\)\) tab\.append\(el\('span', 'state', ` \$\{stateNote\(ch\)\}`\)\);/);
});

// What each engine is handed, per mode: the document and where it starts.
// The stubs are the three libraries' calls the page makes and nothing else.
function stubs() {
  const calls = [];
  const handlers = {};
  class Hls {
    static isSupported() { return true; }
    static Events = { ERROR: 'e', MANIFEST_PARSED: 'm', LEVEL_SWITCHED: 'l', LEVEL_LOADED: 'll', FRAG_LOADING: 'fl' };
    constructor(config) { calls.push(['hls.new', config]); this.levels = []; }
    on(name, fn) { handlers[`hls.${name}`] = fn; }
    loadSource(url) { calls.push(['hls.loadSource', url]); }
    attachMedia(v) { calls.push(['hls.attachMedia', v === video]); }
    destroy() { calls.push(['hls.destroy']); }
  }
  const dashPlayer = {
    on(name, fn) { handlers[`dash.${name}`] = fn; },
    updateSettings: (s) => calls.push(['dash.updateSettings', s]),
    initialize: (v, url, autoplay, start) => calls.push(['dash.initialize', v === video, url, autoplay, start]),
    reset: () => calls.push(['dash.reset']),
    play: () => calls.push(['dash.play']),
    isDynamic: () => true,
  };
  const dashjs = {
    MediaPlayer: Object.assign(() => ({ create: () => dashPlayer }), { events: new Proxy({}, { get: (_t, k) => k }) }),
  };
  const listeners = [];
  const video = {
    seekable: { length: 1, start: () => 7, end: () => 30 }, currentTime: 0, muted: false,
    addEventListener: (name, fn, opts) => listeners.push([name, fn, opts]),
    removeEventListener: (name) => calls.push(['video.removeEventListener', name]),
    removeAttribute: (a) => calls.push(['video.removeAttribute', a]), load: () => calls.push(['video.load']),
    set src(url) { calls.push(['video.src', url]); },
  };
  const said = [];
  const lib = { Hls, dashjs, video, log: () => {}, status: (t) => said.push(t), refused: () => { calls.push(['page.refused']); video.muted = true; } };
  return { calls, lib, video, listeners, said, handlers };
}

const live = { url: '/channels/svt1/hls/index.m3u8' };
const dashLive = { url: '/channels/svt1/dash/timeline.mpd' };
const fromStart = (engine, state) => programme('svt1', engine, row(state, true));

// A programme's start, and no live sync to pull an open EVENT playlist's
// alternate audio to its edge (svt1's start-over, 2026-11-04).
test('hls.js is handed the document, and startPosition only for a programme', () => {
  let s = stubs();
  attach('hlsjs', live, 'live', s.lib);
  assert.deepEqual(s.calls, [['hls.new', {}], ['hls.loadSource', '/channels/svt1/hls/index.m3u8'], ['hls.attachMedia', true]]);
  for (const [state, mode] of [['airing', 'startover'], ['recorded', 'recorded']]) {
    s = stubs();
    attach('hlsjs', fromStart('hlsjs', state), mode, s.lib);
    const fromItsStart = { startPosition: 0, liveSyncDurationCount: 1e6, liveMaxLatencyDurationCount: Infinity };
    assert.deepEqual(s.calls, [['hls.new', fromItsStart], ['hls.loadSource', `/channels/svt1/programmes/${from}/hls/index.m3u8`],
      ['hls.attachMedia', true]], `${mode}`);
  }
});

test('dash.js is handed the document and the start at initialize, with the settings of the mode', () => {
  let s = stubs();
  attach('dash', dashLive, 'live', s.lib);
  assert.deepEqual(s.calls, [['dash.updateSettings', dashSettings('live')], ['dash.initialize', true, '/channels/svt1/dash/timeline.mpd', true, undefined]]);
  for (const [state, mode] of [['airing', 'startover'], ['recorded', 'recorded']]) {
    s = stubs();
    attach('dash', fromStart('dash', state), mode, s.lib);
    assert.deepEqual(s.calls, [['dash.updateSettings', dashSettings(mode)],
      ['dash.initialize', true, `/channels/svt1/programmes/${from}/dash/timeline.mpd`, true, 0]], `${mode}`);
  }
});

test('Safari plays the document, and is seeked to the first seekable second for a programme only', () => {
  let s = stubs();
  attach('native', live, 'live', s.lib);
  assert.deepEqual(s.calls, [['video.src', '/channels/svt1/hls/index.m3u8']]);
  s.listeners[0][1]();
  assert.equal(s.video.currentTime, 0, 'live stays at the live edge');
  for (const state of ['airing', 'recorded']) {
    s = stubs();
    attach('native', fromStart('native', state), 'startover', s.lib);
    assert.deepEqual(s.calls, [['video.src', `/channels/svt1/programmes/${from}/hls/index.m3u8`]]);
    assert.equal(s.listeners[0][0], 'loadedmetadata');
    s.listeners[0][1]();
    assert.equal(s.video.currentTime, 7, `${state}: its first seekable second`);
  }
});

test('stop tears each engine down, and a missing engine says so and hands back nothing', () => {
  for (const [engine, choice, end] of [['hlsjs', live, 'hls.destroy'], ['dash', dashLive, 'dash.reset'], ['native', live, 'video.load']]) {
    const s = stubs();
    attach(engine, choice, 'live', s.lib).stop();
    assert.equal(s.calls[s.calls.length - 1][0], end, engine);
  }
  for (const [engine, lib, text] of [['hlsjs', { Hls: undefined }, 'hls.js is not available here'],
    ['dash', { dashjs: undefined }, 'dash.js is not available here']]) {
    const s = stubs();
    assert.equal(attach(engine, live, 'live', { ...s.lib, ...lib }), undefined);
    assert.deepEqual(s.said, [text]);
  }
});

// #1552: the guide, its timeline and addresses, and the bar under the player.
// The words and measures are the user's, approved from five mockups on 2026-11-02.
const MIN = 60 * 1000;
const at = (iso) => Date.parse(iso);
const guide = [
  { id: 'a', title: 'Weather', from: '2026-11-02T09:30:00Z', to: '2026-11-02T10:00:00Z', state: 'recorded', playable: true },
  { id: 'b', title: 'News', from, to: '2026-11-02T10:30:00Z', state: 'airing', playable: true },
  { id: 'c', title: 'Quiz', from: '2026-11-02T10:30:00Z', to: '2026-11-02T11:00:00Z', state: 'next', playable: false },
];
// hours is a channel's list of n programmes of len minutes each, from start.
const hours = (start, n, len) => Array.from({ length: n }, (_, i) => ({
  from: new Date(at(start) + i * len * MIN).toISOString(), to: new Date(at(start) + (i + 1) * len * MIN).toISOString(),
}));

test('the page\'s words and measures are the approved ones', () => {
  assert.deepEqual(GROUPS, { recorded: 'Earlier', airing: 'On now', next: 'Up next' });
  assert.deepEqual(BADGES, { live: 'Live', startover: 'Start-over', recorded: 'Recorded' });
  // MIN_BLOCK was 96 until the guide's blocks carried a poster beside the title (user, 2026-11-04).
  assert.deepEqual([MIN_BLOCK, TICK_GAP, NOW_AT, TITLE_MIN, RETRY_MS, POSTER_MIN, POSTER_MS], [200, 70, 0.7, 40, 1000, 150, 30000]);
});

test('the timeline spans every channel when the median programme gets MIN_BLOCK px that way', () => {
  // Two channels, 09:00 to 11:00, half-hour programmes, 1200 px: 300 px each.
  const t = timeline([hours('2026-11-02T09:00:00Z', 4, 30), hours('2026-11-02T09:30:00Z', 3, 30)],
    at('2026-11-02T10:10:00Z'), 1200);
  assert.equal(t.start, at('2026-11-02T09:00:00Z'));
  assert.equal(t.end, at('2026-11-02T11:00:00Z'));
  assert.equal(t.scrolls, false);
  assert.equal(t.width, 1200);
  assert.equal(t.perMs, 1200 / (120 * MIN));
});

test('the timeline zooms to MIN_BLOCK px per median programme and scrolls when the span does not fit', () => {
  // A day of half-hour programmes in 1200 px is 25 px each: zoomed to MIN_BLOCK.
  const t = timeline([hours('2026-11-02T00:00:00Z', 48, 30)], at('2026-11-02T12:00:00Z'), 1200);
  assert.equal(t.scrolls, true);
  assert.equal(t.perMs, MIN_BLOCK / (30 * MIN));
  assert.equal(t.width, 48 * MIN_BLOCK);
});

test('the timeline\'s scale follows the median programme, not the mean or the shortest', () => {
  // 5, 30, 30, 30 and 120 min in 600 px: the 30 min median gets MIN_BLOCK px.
  const rows = [];
  let start = at('2026-11-02T08:00:00Z');
  for (const len of [5, 30, 30, 30, 120]) {
    rows.push({ from: new Date(start).toISOString(), to: new Date(start + len * MIN).toISOString() });
    start += len * MIN;
  }
  const t = timeline([rows], at('2026-11-02T09:00:00Z'), 600);
  assert.equal(t.perMs, MIN_BLOCK / (30 * MIN));
});

test('the timeline reaches now when every listed programme has ended', () => {
  const t = timeline([hours('2026-11-02T09:00:00Z', 2, 30)], at('2026-11-02T10:30:00Z'), 900);
  assert.equal(t.end, at('2026-11-02T10:30:00Z'));
  assert.equal(timeline([], at('2026-11-02T10:30:00Z'), 900), null, 'no programmes: no guide');
  assert.equal(timeline([hours('2026-11-02T09:00:00Z', 2, 30)], 0, 0), null, 'no width: no guide');
});

test('the tick is the first step that is at least TICK_GAP px apart', () => {
  // One day-long programme (its median gets MIN_BLOCK px at 4 px an hour), shown at pxPerHour px an hour.
  const step = (pxPerHour) => timeline([hours('2026-11-02T00:00:00Z', 1, 24 * 60)], 0, 24 * pxPerHour).tick / MIN;
  assert.equal(step(840), 5, '5 min is 70 px at 840 px an hour');
  assert.equal(step(839), 10, '5 min is under 70 px: the next step');
  assert.equal(step(280), 15);
  assert.equal(step(140), 30);
  assert.equal(step(70), 60);
  assert.equal(step(35), 120);
  assert.equal(step(24), 180);
  assert.equal(step(12), 360);
  assert.equal(step(4), 360, 'no step fits: the widest');
});

test('ticks fall on the viewer\'s own clock, a half-hour zone included', () => {
  const t = { start: at('2026-11-02T09:07:00Z'), end: at('2026-11-02T10:00:00Z'), tick: 15 * MIN };
  assert.deepEqual(ticks(t, 0), ['09:15', '09:30', '09:45'].map((h) => at(`2026-11-02T${h}:00Z`)), 'the end is not a tick');
  // UTC+5:30 (getTimezoneOffset -330): an hour tick is 13:00 there, which is 07:30Z.
  const hour = { start: at('2026-11-02T07:00:00Z'), end: at('2026-11-02T09:00:00Z'), tick: 60 * MIN };
  assert.deepEqual(ticks(hour, -330 * MIN), [at('2026-11-02T07:30:00Z'), at('2026-11-02T08:30:00Z')]);
});

test('a scrolled guide opens with now at NOW_AT of its view, never before its start', () => {
  const t = { start: at('2026-11-02T00:00:00Z'), perMs: 0.001 };
  assert.equal(scrollTo(t, at('2026-11-02T01:00:00Z'), 1000), 3600 - 700);
  assert.equal(scrollTo(t, at('2026-11-02T00:05:00Z'), 1000), 0);
});

test('a block opens live, its programme, or nothing', () => {
  assert.deepEqual(block('svt1', guide[1]), { kind: 'airing', hash: '#svt1' }, 'on now: the channel live');
  assert.deepEqual(block('svt1', guide[0]), { kind: 'recorded', hash: `#svt1/${guide[0].from}` });
  assert.deepEqual(block('svt1', { ...guide[0], playable: false }), { kind: 'gone', hash: null });
  assert.deepEqual(block('svt1', guide[2]), { kind: 'next', hash: null });
});

test('an address routes to the channel and the programme it names, from verbatim', () => {
  assert.deepEqual(route('#svt1'), { channel: 'svt1', from: '' });
  assert.deepEqual(route(`#svt1/${from}`), { channel: 'svt1', from });
  assert.equal(route(''), null);
  assert.equal(route('#'), null);
  assert.equal(hashFor('svt1'), '#svt1');
  assert.equal(hashFor('svt1', from), `#svt1/${from}`);
  assert.deepEqual(route(hashFor('svt1', from)), { channel: 'svt1', from });
});

test('the guide is due again when the airing programme ends, or the next one starts', () => {
  assert.equal(dueIn(guide, at('2026-11-02T10:20:00Z')), 10 * MIN);
  assert.equal(dueIn(guide.filter((r) => r.state !== 'airing'), at('2026-11-02T10:20:00Z')), 10 * MIN,
    'with none airing, the next one\'s start');
  assert.equal(dueIn([guide[0]], at('2026-11-02T10:20:00Z')), null, 'nothing airing or next: no reload');
  const other = { ...guide[1], from: '2026-11-02T10:00:00Z', to: '2026-11-02T10:25:00Z' };
  assert.equal(dueIn([...guide, other], at('2026-11-02T10:20:00Z')), 5 * MIN, 'the earliest across channels');
});

test('a programme the node still lists airing after its end is asked about again in a second', () => {
  assert.equal(dueIn(guide, at('2026-11-02T10:30:00Z')), RETRY_MS);
  assert.equal(dueIn(guide, at('2026-11-02T10:30:05Z')), RETRY_MS);
});

test('the page reloads every channel when the guide is due', () => {
  const page = readFileSync(new URL('./index.html', import.meta.url), 'utf8');
  assert.match(page, /wait = due\(channels, lists, Date\.now\(\)\);[\s\S]*?\n\s*if \(wait !== null\) reload = setTimeout\(refresh, wait\);/);
  assert.match(page, /clearTimeout\(reload\);/);
});

// review-1557-r1 B1, #1628: a reload that fails (a node restarting, serve.py's
// 502, a list answering 404 or 502, render throwing) must ask again, or the
// guide stops turning until the viewer reloads the page. This runs the page's
// own loadProgrammes and refresh against stubs and reads the delay each arms.
async function runRefresh(answer, render) {
  const page = readFileSync(new URL('./index.html', import.meta.url), 'utf8');
  const src = page.match(/async function loadProgrammes[\s\S]*?\n\}\n[\s\S]*?async function refresh\(\) \{[\s\S]*?\n\}/)[0];
  const armed = [];
  const get = async (url) => answer(url);
  const env = {
    fetch: get, listChannels: () => listChannels(get), RETRY_MS, render, status() {},
    due: (c, l, n) => dueIn(Object.values(l).flat(), n),
    setTimeout: (f, ms) => { armed.push(ms); }, clearTimeout() {}, channelSheets: async () => [],
  };
  const run = new Function(...Object.keys(env), `let channels, lists, posters, reload; ${src}
    return refresh().then(() => lists);`);
  return { lists: await run(...Object.values(env)), armed };
}
const json = (body) => ({ ok: true, json: async () => body });

// #2394: the page lists channels from the public listener's GET /channels, a
// bare list (OUT-13), and asks the control listener nothing, so a node with a
// control token lists its channels to it.
test('the channel list is the public /channels, a bare list', async () => {
  const asked = [];
  const listed = [{ id: 'svt1', state: 'LIVE', programme: { now: { title: 'News' } } }, { id: 'svt2', state: 'STOPPED' }];
  const get = async (url) => { asked.push(url); return json(listed); };
  assert.deepEqual(await listChannels(get), listed);
  assert.deepEqual(asked, ['/channels']);
  await assert.rejects(listChannels(async () => ({ ok: false, status: 404 })), /\/channels: 404/);
  const page = readFileSync(new URL('./index.html', import.meta.url), 'utf8');
  assert.match(page, /const got = await listChannels\(\);/);
  assert.doesNotMatch(page + readFileSync(new URL('./viewer.mjs', import.meta.url), 'utf8'), /\/api\//);
});

test('a list that answers 502 asks again in RETRY_MS, then lists the programme after a 200', async () => {
  let up = false;
  const answer = (url) => (url === '/channels' ? json([{ id: 'svt1' }])
    : up ? json(guide) : { ok: false, status: 502 });
  const down = await runRefresh(answer, () => {});
  assert.deepEqual(down.armed, [RETRY_MS]);
  assert.equal(down.lists, undefined, 'the last render stays');
  up = true;
  const back = await runRefresh(answer, () => {});
  assert.deepEqual(back.lists, { svt1: guide });
  assert.equal(back.armed.length, 1);
});

test('a refresh whose render throws still arms the next', async () => {
  const answer = () => json([]);
  const t = await runRefresh(answer, () => { throw new Error('boom'); });
  assert.deepEqual(t.armed, [RETRY_MS]);
});

// The node writes a programme's row at the first segment it completes after the
// programme starts; /channels names it on now at once (user, 2026-11-02).
const turned = { id: 'svt1', programme: { now: { title: 'Quiz', start: '2026-11-02T10:30:00Z', duration_ms: 1800000 } } };
const beforeRow = [{ ...guide[0] }, { ...guide[1], state: 'recorded' }, { ...guide[2], from: '2026-11-02T11:00:00Z', to: '2026-11-02T11:30:00Z' }];

test('a list that has not caught up with its schedule\'s turn is asked about again in a second', () => {
  assert.equal(lags(turned, beforeRow), true, 'Quiz on now, News recorded up to its start, Quiz not listed');
  assert.equal(due([turned], { svt1: beforeRow }, at('2026-11-02T10:30:01Z')), RETRY_MS);
  const caught = [...beforeRow.slice(0, 2), { ...guide[2], state: 'airing' }];
  assert.equal(lags(turned, caught), false, 'the row is listed airing');
  assert.equal(due([turned], { svt1: caught }, at('2026-11-02T10:30:01Z')), 29 * MIN + 59000, 'then dueIn');
});

test('the retry holds only while the channel was writing up to the turn, and never in a hole', () => {
  const stopped = [{ ...guide[0] }, { ...guide[2], from: '2026-11-02T11:00:00Z', to: '2026-11-02T11:30:00Z' }];
  assert.equal(lags(turned, stopped), false, 'the last recorded row ends before the turn: not writing');
  assert.equal(lags(turned, [guide[2]]), false, 'nothing recorded, and not LIVE');
  assert.equal(lags({ id: 'svt1', programme: { now: null } }, beforeRow), false, 'a hole in the schedule');
  assert.equal(lags({ id: 'svt1' }, beforeRow), false, 'no programme block');
  assert.equal(due([{ id: 'svt1', programme: {} }], { svt1: beforeRow }, at('2026-11-02T10:30:01Z')), 29 * MIN + 59000);
});

test('a LIVE channel with no airing row for the programme on now is asked about again, whatever is recorded (#1634)', () => {
  const live = { ...turned, state: 'LIVE' };
  const at1 = at('2026-11-02T10:30:01Z');
  const stopped = [{ ...guide[0] }, { ...guide[2], from: '2026-11-02T11:00:00Z', to: '2026-11-02T11:30:00Z' }];
  const nothing = [{ ...guide[2], from: '2026-11-02T11:00:00Z', to: '2026-11-02T11:30:00Z' }];
  for (const [name, rows] of [['nothing recorded', nothing], ['recorded behind the turn', stopped], ['recorded up to the turn', beforeRow]]) {
    assert.equal(lags(live, rows), true, name);
    assert.equal(due([live], { svt1: rows }, at1), RETRY_MS, name);
  }
  assert.equal(lags(live, [guide[2]]), true, 'nothing recorded, one upcoming row');
  const caught = [...beforeRow.slice(0, 2), { ...guide[2], state: 'airing' }];
  assert.equal(lags(live, caught), false, 'it stops by itself when the airing row appears');
  assert.equal(due([live], { svt1: caught }, at1), 29 * MIN + 59000, 'then dueIn');
  const down = { ...turned, state: 'FILLER' };
  assert.equal(lags(down, nothing), false, 'a channel that is not LIVE keeps the narrower rule');
  assert.equal(lags(down, stopped), false);
  assert.equal(lags({ ...turned, state: 'DEGRADED' }, nothing), false, 'a DEGRADED channel is not LIVE either');
  assert.equal(lags(down, beforeRow), true, 'recorded up to the turn');
  assert.equal(lags({ id: 'svt1', state: 'LIVE', programme: { now: null } }, nothing), false, 'a LIVE hole in the schedule');
  assert.equal(lags({ id: 'svt1', state: 'LIVE' }, nothing), false, 'a LIVE channel with no programme block');
  assert.equal(lags(live, undefined), false, 'a list not loaded');
});

test('dash.js catches up to the live edge on live only, as hack/player does', () => {
  const rate = { min: -0.05, max: 0.05 };
  assert.deepEqual(dashSettings('live'), { streaming: { liveCatchup: { enabled: true, playbackRate: rate } } });
  assert.deepEqual(dashSettings('startover'), { streaming: { liveCatchup: { enabled: false, playbackRate: rate } } });
  assert.deepEqual(dashSettings('recorded'), { streaming: { liveCatchup: { enabled: false, playbackRate: rate } } });
});

test('a change of player on a watch page plays again at once', () => {
  const page = readFileSync(new URL('./index.html', import.meta.url), 'utf8');
  assert.match(page, /engineSelect\.onchange = \(\) => \{ if \(route\(location\.hash\)\) \{ playingAt = ''; render\(\); \} \};/);
});

test('Copy JSON copies without navigator.clipboard too', () => {
  const page = readFileSync(new URL('./index.html', import.meta.url), 'utf8');
  assert.match(page, /if \(navigator\.clipboard\) return navigator\.clipboard\.writeText\(text\);[\s\S]*?document\.execCommand\('copy'\);/);
});

test('autoplay tries with sound, and on NotAllowedError mutes and plays again', () => {
  const page = readFileSync(new URL('./index.html', import.meta.url), 'utf8');
  const fn = page.match(/function autoplay\(\) \{[\s\S]*?\n\}/)[0];
  assert.match(fn, /^function autoplay\(\) \{\n\s*video\.play\(\)\.catch\(\(e\) => \{\n\s*if \(e\.name !== 'NotAllowedError'\) return;\n\s*refused\(\);\n\s*video\.play\(\)/);
  assert.match(page, /function refused\(\) \{\n[^\n]*\n\s*video\.muted = true;\n\s*pageMuted = true;\n\}/);
  // Sound comes back before each document, whichever engine plays it.
  assert.match(page, /loads\+\+;\n\s*if \(pageMuted\) video\.muted = false;\n\s*const engine = engineSelect\.value;/);
  // review-1557-r1 N3: the viewer's own mute stays.
  assert.doesNotMatch(fn, /^\s*video\.muted = false;/m);
  assert.match(page, /video\.addEventListener\('volumechange', \(\) => \{ if \(!video\.muted\) pageMuted = false; \}\);/);
});

// #1580: dash.js refreshes a dynamic MPD only once it has seen the element's
// play event. A page play() in the task that calls initialize comes before
// dash.js listens, so it never refreshed timeline.mpd and stalled ~4 s in.
test('dash.js starts the element itself, the page plays only the others, and a refusal plays muted once', () => {
  const page = readFileSync(new URL('./index.html', import.meta.url), 'utf8');
  const play = page.match(/function play\(choice, what\) \{[\s\S]*?\n\}/)[0];
  assert.match(play, /stop = attached\.stop;\n\s*if \(!attached\.plays\) autoplay\(\);\n\}$/);
  assert.equal((page.match(/autoplay\(\);/g) || []).length, 1, 'play is the one caller of autoplay');
  for (const [engine, choice, plays] of [['hlsjs', live, undefined], ['native', live, undefined], ['dash', dashLive, true]]) {
    assert.equal(attach(engine, choice, 'live', stubs().lib).plays, plays, engine);
  }
  const s = stubs();
  attach('dash', dashLive, 'live', s.lib);
  assert.equal(s.calls.find((c) => c[0] === 'dash.initialize')[3], true, 'initialize autoplays');
  s.calls.length = 0;
  s.handlers['dash.PLAYBACK_NOT_ALLOWED']();
  assert.deepEqual(s.calls, [['page.refused'], ['dash.play']]);
  s.handlers['dash.PLAYBACK_NOT_ALLOWED']();
  assert.deepEqual(s.calls, [['page.refused'], ['dash.play']], 'a muted play refused again is not retried');
  // review-1589-r1 nit 1: an element the viewer muted is left alone, so the page
  // never takes the viewer's own mute for one of its own (#1552).
  const own = stubs();
  attach('dash', dashLive, 'live', own.lib);
  own.video.muted = true;
  own.calls.length = 0;
  own.handlers['dash.PLAYBACK_NOT_ALLOWED']();
  assert.deepEqual(own.calls, [], 'a refusal on the viewer\'s own mute plays nothing and mutes nothing');
});

test('a row plays as start-over while airing and as recorded after', () => {
  assert.equal(mode(guide[1]), 'startover');
  assert.equal(mode(guide[0]), 'recorded');
});

test('clock reads a duration as m:ss, or h:mm:ss from an hour', () => {
  assert.equal(clock(0), '0:00');
  assert.equal(clock(65), '1:05');
  assert.equal(clock(3599.6), '1:00:00');
  assert.equal(clock(3725), '1:02:05');
  assert.equal(clock(-3), '0:00');
});

test('buffer ahead is what the range holding the position has past it', () => {
  const ranges = (...r) => ({ length: r.length, start: (i) => r[i][0], end: (i) => r[i][1] });
  assert.equal(bufferAhead(ranges([0, 4], [10, 16]), 12), 4);
  assert.equal(bufferAhead(ranges([0, 4], [10, 16]), 6), 0, 'in a hole');
  assert.equal(bufferAhead(ranges(), 0), 0);
});

test('live follows the airing programme by the clock and offers to start it over', () => {
  const bar = nowBar({ mode: 'live' }, guide, at('2026-11-02T10:15:00Z'), 1234);
  assert.equal(bar.badge, 'Live');
  assert.equal(bar.title, 'News');
  assert.equal(bar.span, `${hhmm(from)}–${hhmm('2026-11-02T10:30:00Z')}`);
  assert.equal(bar.progress, 0.5, 'by the clock, not the player position');
  assert.equal(bar.note, `Up next ${hhmm('2026-11-02T10:30:00Z')} · Quiz`);
  assert.deepEqual(bar.action, { label: 'Start over', row: guide[1] });
  assert.equal(nowBar({ mode: 'live' }, [{ ...guide[1], playable: false }], at(from), 0).action, null,
    'no start-over for an airing programme whose start has left the window');
  const gap = nowBar({ mode: 'live' }, [], at(from), 0);
  assert.equal(gap.title, '');
  assert.equal(gap.action, null);
});

test('a start-over shows its position and how far it is behind live', () => {
  const bar = nowBar({ mode: 'startover', row: guide[1] }, guide, at('2026-11-02T10:15:00Z'), 300);
  assert.equal(bar.badge, 'Start-over');
  assert.equal(bar.progress, 300 / 1800);
  assert.equal(bar.note, '10:00 behind live');
  assert.deepEqual(bar.action, { label: 'Go live' });
});

test('a recorded programme shows its position and when it aired', () => {
  const bar = nowBar({ mode: 'recorded', row: guide[0] }, guide, at('2026-11-02T10:15:00Z'), 1800);
  assert.equal(bar.badge, 'Recorded');
  assert.equal(bar.progress, 1, 'clamped at its end');
  assert.equal(bar.note, `Aired ${hhmm(guide[0].from)}–${hhmm(guide[0].to)}`);
  assert.deepEqual(bar.action, { label: 'Go live' });
});

// #1579: scrub previews from the channel's image track, read from the node's own
// bytes: internal/hls's image playlist goldens.
const golden = (name) => readFileSync(new URL(`../../internal/hls/testdata/TestTheImagePlaylistsAreAGolden/${name}`, import.meta.url), 'utf8');
const thumbsURL = '/channels/svt1/hls/v1080-thumbs.m3u8';
const sheet0 = at('2026-08-14T11:01:00Z');

test('the image playlist is the one the channel\'s multivariant playlist names, and none with thumbnails off', () => {
  assert.equal(imageStream(golden('index.m3u8.golden'), '/channels/svt1/hls/index.m3u8'), thumbsURL);
  assert.equal(imageStream('#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1\nv.m3u8\n', '/channels/svt1/hls/index.m3u8'), null);
});

test('a sheet starts at the program date-time plus the sheets before it, with its tiles\' grid', () => {
  const list = sheets(golden('v1080-thumbs.m3u8.golden'), thumbsURL);
  const tiles = { w: 320, h: 180, cols: 3, rows: 1, ms: 10000 };
  assert.deepEqual(list.slice(0, 2), [
    { url: '/channels/svt1/7/v1080-thumbs/59556842.jpg', at: sheet0, ms: 30000, tiles },
    { url: '/channels/svt1/7/v1080-thumbs/59556843.jpg', at: sheet0 + 30000, ms: 30000, tiles },
  ]);
  for (let i = 1; i < list.length; i++) assert.equal(list[i].at, list[i - 1].at + 30000, `sheet ${i} follows the one before`);
});

test('the tile at an instant is the one its sheet holds for it, and none outside the image track', () => {
  const list = sheets(golden('v1080-thumbs.m3u8.golden'), thumbsURL);
  const tile = (x) => ({ url: '/channels/svt1/7/v1080-thumbs/59556842.jpg', w: 320, h: 180, cols: 3, rows: 1, x, y: 0 });
  assert.deepEqual(tileAt(list, sheet0), tile(0));
  assert.deepEqual(tileAt(list, sheet0 + 9999), tile(0));
  assert.deepEqual(tileAt(list, sheet0 + 15000), tile(320));
  assert.deepEqual(tileAt(list, sheet0 + 29999), tile(640));
  assert.equal(tileAt(list, sheet0 + 30000).url, '/channels/svt1/7/v1080-thumbs/59556843.jpg');
  assert.equal(tileAt(list, sheet0 + 30000).x, 0);
  assert.equal(tileAt(list, sheet0 - 1), null, 'before the first sheet');
  assert.equal(tileAt(list, list[list.length - 1].at + 30000), null, 'past the newest complete sheet');
  assert.equal(tileAt([], sheet0), null);
});

// The clock follows where the viewer is, not only the browser's language: an
// en-US browser in Europe/Stockholm writes 21:00 (user, 2026-11-04).
test('times are 24-hour in a European time zone, and the browser locale\'s own elsewhere', () => {
  assert.equal(hourCycle('Europe/Stockholm'), 'h23');
  assert.equal(hourCycle('Europe/London'), 'h23');
  assert.equal(hourCycle('America/New_York'), undefined);
  assert.equal(hourCycle('Asia/Tokyo'), undefined);
  const nine = '2026-11-04T21:05:07Z';
  assert.doesNotMatch(hhmm(nine, 'h23'), /[AP]M/i);
  assert.match(hhmm(nine, 'h23'), /^\d\d[:.]\d\d$/);
  assert.match(hhmmss(nine, 'h23'), /^\d\d[:.]\d\d[:.]07$/);
});

test('a programme\'s poster is its schedule image, else its own frame POSTER_MS in, else none', () => {
  const list = sheets(golden('v1080-thumbs.m3u8.golden'), thumbsURL);
  const span = (from, to, extra = {}) => ({ from: new Date(from).toISOString(), to: new Date(to).toISOString(), ...extra });
  const sheet = (n) => `/channels/svt1/7/v1080-thumbs/${59556842 + n}.jpg`;
  const icon = 'https://www.svtstatic.se/image/custom/600/1/2';
  assert.deepEqual(poster(span(sheet0, sheet0 + 30 * MIN, { icon }), list, sheet0 + 60 * MIN), { url: icon });
  // 30 s in is the second sheet's first tile.
  assert.deepEqual(poster(span(sheet0, sheet0 + 30 * MIN), list, sheet0 + 60 * MIN),
    { url: sheet(1), cols: 3, rows: 1, col: 0, row: 0 });
  // Airing for 20 s: halfway to now, 10 s in, is the first sheet's second tile.
  assert.deepEqual(poster(span(sheet0, sheet0 + 30 * MIN), list, sheet0 + 20000),
    { url: sheet(0), cols: 3, rows: 1, col: 1, row: 0 });
  assert.equal(poster(span(sheet0 + MIN, sheet0 + 30 * MIN), list, sheet0), null, 'not started');
  assert.equal(poster(span(sheet0 - 60 * MIN, sheet0 - 30 * MIN), list, sheet0), null, 'before the image track');
});

test('a tile poster is placed by its column and row, so it fills any box of its aspect', () => {
  assert.deepEqual(posterStyle({ url: '/s.jpg', cols: 3, rows: 1, col: 1, row: 0 }),
    { backgroundImage: 'url("/s.jpg")', backgroundSize: '300% 100%', backgroundPosition: '50% 0%' });
  assert.equal(posterStyle({ url: '/s.jpg', cols: 3, rows: 1, col: 2, row: 0 }).backgroundPosition, '100% 0%');
  assert.deepEqual(posterStyle({ url: 'https://x/i.jpg' }),
    { backgroundImage: 'url("https://x/i.jpg")', backgroundSize: 'cover', backgroundPosition: 'center' });
});

test('the shelf is the channel\'s playable recordings, newest first, and a card states its length', () => {
  const rows = [
    { from: 'a', state: 'recorded', playable: false }, { from: 'b', state: 'recorded', playable: true },
    { from: 'c', state: 'recorded', playable: true }, { from: 'd', state: 'airing', playable: true }, { from: 'e', state: 'next' },
  ];
  assert.deepEqual(recordings(rows).map((r) => r.from), ['c', 'b']);
  assert.equal(rows[1].from, 'b', 'the list itself is left in its order');
  assert.equal(duration({ from: '2026-11-04T18:30:00Z', to: '2026-11-04T18:55:00Z' }), '25 min');
  assert.equal(duration({ from: '2026-11-04T18:00:00Z', to: '2026-11-04T19:05:00Z' }), '1 h 05 min');
});

test('the bar scrubs the programme it spans, never past now, in seconds from its start', () => {
  const news = guide[1]; // 10:00-10:30
  assert.deepEqual(scrub(news, 0.5, at('2026-11-02T11:00:00Z')), { at: at('2026-11-02T10:15:00Z'), offset: 900 });
  assert.deepEqual(scrub(news, 0.9, at('2026-11-02T10:20:00Z')), { at: at('2026-11-02T10:20:00Z'), offset: 1200 }, 'airing: not past now');
  assert.deepEqual(scrub(news, -0.2, at('2026-11-02T11:00:00Z')), { at: at(from), offset: 0 });
  assert.deepEqual(scrub(news, 1.3, at('2026-11-02T11:00:00Z')), { at: at('2026-11-02T10:30:00Z') - 1, offset: 1799.999 },
    'inside the programme: To and a sheet starting there are the next one\'s');
  assert.equal(nowBar({ mode: 'live' }, guide, at('2026-11-02T10:15:00Z'), 0).row, news, 'live spans the airing programme');
  assert.equal(nowBar({ mode: 'recorded', row: guide[0] }, guide, at('2026-11-02T10:15:00Z'), 0).row, guide[0]);
});

// The thumbnails belong on the player's own bar, in full screen too (user,
// 2026-11-04): the browser's controls cannot show an image track, so the page
// draws its own over the video, and full screen takes the player, controls
// and preview with it, not the bare video.
test('the player\'s own bar carries the previews, and goes full screen with the video', () => {
  const page = readFileSync(new URL('./index.html', import.meta.url), 'utf8');
  assert.doesNotMatch(page, /<video[^>]*\bcontrols\b/, 'no browser controls');
  const player = page.match(/<div id="player">[\s\S]*?\n {4}<\/div>\n/)[0];
  for (const id of ['video', 'track', 'fill', 'scrub', 'scrub-tile', 'playpause', 'mute', 'fullscreen']) {
    assert.match(player, new RegExp(`id="${id}"`), `${id} is inside the player`);
  }
  assert.match(page, /if \(player\.requestFullscreen\) return player\.requestFullscreen\(\);/);
});

// A drag moves the knob (user, 2026-11-04: dragging the bar did not seem to
// work, since the knob and fill stayed at the playhead until the release): a
// press's moves put them at the instant under the pointer, and the playhead's
// own redraw leaves them alone until the release.
test('while the bar is pressed, the knob and the fill follow the pointer, not the playhead', () => {
  const page = readFileSync(new URL('./index.html', import.meta.url), 'utf8');
  const scrubbing = page.match(/function scrubbing\(e\) \{[\s\S]*?\n\}/)[0];
  assert.match(scrubbing, /if \(pressed\) \{[\s\S]*?\$\('fill'\)\.style\.width = \$\('head'\)\.style\.left = /);
  const renderBar = page.match(/function renderBar\(\) \{[\s\S]*?\n\}/)[0];
  assert.match(renderBar, /if \(!pressed\) \$\('fill'\)\.style\.width = \$\('head'\)\.style\.left = /);
});

test('the page previews the image track on the bar, seeks a programme on release and starts live over from there', () => {
  const page = readFileSync(new URL('./index.html', import.meta.url), 'utf8');
  assert.match(page, /const url = documentURL\(ch, 'hlsjs'\);\n\s*try \{\n\s*const stream = imageStream\(/);
  assert.match(page, /const s = scrub\(barRow, \(e\.clientX - track\.left\) \/ track\.width, Date\.now\(\), engineOrigin\(\)\);\n\s*const tile = thumbs\.channel === r\.channel \? tileAt\(thumbs\.list, s\.at\) : null;/);
  assert.match(page, /nowBar\(playing, lists\[r\.channel\] \|\| \[\], Date\.now\(\), video\.currentTime \|\| 0, engineOrigin\(\)\)/);
  assert.match(page, /engineOrigin = attached\.origin;/);
  assert.match(page, /if \(playing\.mode !== 'live'\) video\.currentTime = at\.s\.offset;\n\s*else if \(at\.row\.playable\) \{ seekAt = at\.s\.at; go\(hashFor\(at\.r\.channel, at\.row\.from\)\); \}/);
  assert.match(page, /if \(loads === load && Number\.isFinite\(engineOrigin\(\)\)\) video\.currentTime = \(at - engineOrigin\(\)\) \/ 1000;/);
  // review-1585-r2 N1: the seek is for the load that armed it, which a refresh
  // render (it replaces playing with the same row fresh) does not change and
  // only play does.
  assert.match(page, /const load = loads;\n\s*video\.addEventListener\('canplay'/);
  assert.equal((page.match(/loads\+\+/g) || []).length, 1);
  assert.match(page.match(/function play\(choice, what\) \{[\s\S]*?\n\}/)[0], /loads\+\+;/);
  assert.doesNotMatch(page.match(/function render\(\) \{[\s\S]*?\n\}/)[0], /loads/);
  assert.doesNotMatch(page, /playing === what/);
  // review-1585-r1 F4: only a primary-button press that began on the bar seeks.
  assert.match(page, /onpointerdown = \(e\) => \{\n\s*if \(e\.button !== 0\) return;\n\s*pressed = true;/);
  assert.match(page, /const at = pressed && scrubbing\(e\);\n\s*pressed = false;/);
});

// #1579 criterion 1: ← Guide is the address with no route, and render tears the
// player down there exactly as play does before a new document.
test('← Guide goes to the guide, which stops what plays and tears its engine down', () => {
  const page = readFileSync(new URL('./index.html', import.meta.url), 'utf8');
  assert.match(page, /\$\('back'\)\.onclick = \(\) => \{ location\.hash = ''; \};/);
  assert.match(page, /addEventListener\('hashchange', \(\) => \{ status\(''\); render\(\); \}\);/);
  assert.equal(route(''), null);
  const render = page.match(/function render\(\) \{[\s\S]*?\n\}/)[0];
  assert.match(render, /if \(!r\) \{\n\s*stop\(\);\n\s*stop = \(\) => \{\};\n\s*playing = null;/);
  assert.match(page, /engineStats = attached\.stats;\n\s*engineOrigin = attached\.origin;\n\s*stop = attached\.stop;/, 'stop is the playing engine\'s');
  for (const [engine, choice, end] of [['hlsjs', live, 'hls.destroy'], ['dash', dashLive, 'dash.reset'], ['native', live, 'video.load']]) {
    const s = stubs();
    attach(engine, choice, 'live', s.lib).stop();
    assert.equal(s.calls[s.calls.length - 1][0], end, engine);
  }
});

// The sitting's other routes before ← Guide (#1579): each new document goes
// through play, which tears the last engine down first, and a guide reload on a
// watch page plays nothing new, so ← Guide always finds one engine to stop.
test('every route to a new document stops the engine it replaces', () => {
  const page = readFileSync(new URL('./index.html', import.meta.url), 'utf8');
  const fn = (name) => page.match(new RegExp(`function ${name}\\([^)]*\\) \\{[\\s\\S]*?\\n\\}`))[0];
  assert.match(fn('play'), /^function play\(choice, what\) \{\n\s*stop\(\);/, 'play stops the last engine first');
  assert.match(fn('render'), /else if \(playingAt !== location\.hash\) startWatching\(r\);/, 'a new address plays anew');
  assert.match(fn('render'), /else if \(playing && playing\.row\) \{/, 'a reload on the same address plays nothing new');
  assert.match(fn('go'), /if \(location\.hash === hash\) \{ playingAt = ''; render\(\); \} else location\.hash = hash;/);
  // an engine change, Start over and Go live, a row of More from …
  assert.match(page, /engineSelect\.onchange = \(\) => \{ if \(route\(location\.hash\)\) \{ playingAt = ''; render\(\); \} \};/);
  assert.match(page, /action\.onclick = \(\) => go\(bar\.action\.row \? hashFor\(r\.channel, bar\.action\.row\.from\) : hashFor\(r\.channel\)\);/);
  assert.match(page, /button\.onclick = \(\) => go\(b\.hash\);/);
  // a guide reload: refresh only renders
  assert.match(fn('refresh'), /lists = Object\.fromEntries\([^\n]*\);\n\s*render\(\);/);
});

// review-1585-r1 F1: a document's 0 is its first listed position, the segment
// holding from or, on a programme the channel joined late, the store's first
// position; never the row's from. The bar and a release both count from it.
test('the bar and a release count from the document\'s own 0, not the row\'s from', () => {
  const news = guide[1]; // 10:00-10:30
  const late = at('2026-11-02T10:01:03Z'); // the channel joined 63 s after from
  assert.deepEqual(scrub(news, 0.5, at('2026-11-02T11:00:00Z'), late), { at: at('2026-11-02T10:15:00Z'), offset: 900 - 63 });
  // An off-grid from (#1577 F3): the document's 0 is the start of from's position, here 1 s before it at d = 2 s.
  const offGrid = { ...news, from: '2026-11-02T10:00:01Z' };
  assert.deepEqual(scrub(offGrid, 0, at('2026-11-02T11:00:00Z'), at(from)), { at: at('2026-11-02T10:00:01Z'), offset: 1 });
  const bar = nowBar({ mode: 'startover', row: news }, guide, at('2026-11-02T10:20:00Z'), 837, late);
  assert.equal(bar.progress, 0.5, 'currentTime 837 is 10:15:00');
  assert.equal(bar.note, '5:00 behind live');
  assert.equal(nowBar({ mode: 'recorded', row: news }, guide, at('2026-11-02T11:00:00Z'), 900).progress, 0.5,
    'the row\'s from until the engine has read the document');
});

test('each engine says what instant its currentTime 0 stands for, once it has read the document', () => {
  let s = stubs();
  let a = attach('hlsjs', fromStart('hlsjs', 'recorded'), 'recorded', s.lib);
  assert.ok(Number.isNaN(a.origin()));
  s.handlers['hls.ll'](null, { details: { fragments: [{ programDateTime: at('2026-11-02T10:01:04Z'), start: 0 }] } });
  assert.equal(a.origin(), at('2026-11-02T10:01:04Z'));
  s.handlers['hls.ll'](null, { details: { fragments: [{ programDateTime: at('2026-11-02T10:01:06Z'), start: 2 }] } });
  assert.equal(a.origin(), at('2026-11-02T10:01:04Z'), 'a live playlist slides; its 0 does not');
  s = stubs();
  a = attach('dash', fromStart('dash', 'recorded'), 'recorded', s.lib);
  assert.ok(Number.isNaN(a.origin()));
  s.handlers['dash.MANIFEST_LOADED']({ data: { availabilityStartTime: new Date(at(from)) } });
  assert.equal(a.origin(), at(from));
  s = stubs();
  s.video.getStartDate = () => new Date(at(from));
  assert.equal(attach('native', live, 'live', s.lib).origin(), at(from));
});

// A pane stub that counts what is done to its children: the DOM operations a log costs.
function paneStub() {
  const pane = { children: [], ops: 0, append(n) { pane.ops++; n.remove = () => { pane.ops++; pane.children.splice(pane.children.indexOf(n), 1); }; pane.children.push(n); },
    get firstChild() { return pane.children[0]; } };
  return pane;
}

test('the events log keeps the newest EVENTS_MAX, and a render adds one line, not a rebuild', () => {
  assert.equal(EVENTS_MAX, 1000);
  const list = [], pane = paneStub();
  const shown = () => true, line = (e) => ({ n: e.n });
  for (let n = 0; n < 10000; n++) logEvent(list, { n }, pane, shown, line);
  assert.equal(list.length, EVENTS_MAX);
  assert.equal(list[0].n, 9000);
  assert.equal(list[EVENTS_MAX - 1].n, 9999);
  assert.deepEqual(pane.children.map((c) => c.n), list.map((e) => e.n), 'the pane holds the stored list');
  assert.equal(pane.ops, EVENTS_MAX + 2 * (10000 - EVENTS_MAX), 'one append, and past the cap one removal, per event');
});

test('a level filter hides lines, never the newest ones behind old ones', () => {
  const list = [], pane = paneStub();
  const shown = (e) => e.level !== 'info', line = (e) => ({ n: e.n });
  logEvent(list, { n: 0, level: 'warn' }, pane, shown, line, 3);
  for (let n = 1; n <= 5; n++) logEvent(list, { n, level: 'info' }, pane, shown, line, 3);
  assert.deepEqual(list.map((e) => e.n), [3, 4, 5]);
  assert.equal(pane.children.length, 0, 'the warn left the stored list, and its line left the pane');
  logEvent(list, { n: 6, level: 'warn' }, pane, shown, line, 3);
  assert.deepEqual(pane.children.map((c) => c.n), [6]);
  logEvent(list, { n: 7, level: 'info' }, null, shown, line, 3);
  assert.deepEqual(list.map((e) => e.n), [5, 6, 7], 'no pane (hidden, or closed): stored only');
  assert.equal(pane.children.length, 1);
  const stale = paneStub();
  logEvent([{ n: 0, level: 'warn' }], { n: 1, level: 'info' }, stale, shown, line, 1);
  assert.equal(stale.children.length, 0, 'a pane the toggle has not rebuilt yet may be empty: no throw');
});

// #2395: the harness drive.mjs --page viewer polls, in hack/player's snapshot shape.
test('attach counts a load\'s fatal errors, fragment requests and whether its first document was live', () => {
  let s = stubs(), count = counters();
  attach('hlsjs', live, 'live', { ...s.lib, count });
  s.handlers['hls.fl']();
  s.handlers['hls.fl']();
  s.handlers['hls.e'](null, { fatal: false, type: 't', details: 'd' });
  s.handlers['hls.e'](null, { fatal: true, type: 't', details: 'd' });
  s.handlers['hls.ll'](null, { details: { live: true, fragments: [] } });
  s.handlers['hls.ll'](null, { details: { live: false, fragments: [] } });
  assert.equal(count.fragmentRequests, 2);
  assert.ok(count.lastFragmentRequestAt > 0);
  assert.equal(count.fatalErrors, 1, 'only a fatal error');
  assert.equal(count.startedLive, true, 'the first document\'s');
  s = stubs();
  count = counters();
  attach('dash', dashLive, 'live', { ...s.lib, count });
  s.handlers['dash.FRAGMENT_LOADING_STARTED']();
  s.handlers['dash.PLAYBACK_ERROR']();
  s.handlers['dash.STREAM_INITIALIZED']();
  assert.deepEqual([count.fragmentRequests, count.fatalErrors, count.startedLive], [1, 1, true]);
});

test('the harness snapshot is the chosen engine\'s under hack/player\'s name, the other unsupported', () => {
  const ranges = (a, b) => ({ length: 1, start: () => a, end: () => b });
  const video = { videoWidth: 1280, videoHeight: 720, currentTime: 10, playbackRate: 1, buffered: ranges(0, 14), readyState: 4,
    networkState: 2, seekable: ranges(2, 14), ended: false, duration: Infinity };
  const count = { ...counters(), waiting: 1 };
  const hls = { levels: [{ height: 360, bitrate: 1e6 }, { height: 720, bitrate: 3e6 }], currentLevel: 1, autoLevelEnabled: true };
  const h = harnessSnapshot('hlsjs', hls, video, count, { slate: false });
  assert.deepEqual(h.dash, { unsupported: true });
  assert.deepEqual([h.hls.level, h.hls.levelHeight, h.hls.auto, h.hls.levels.length], [1, 720, true, 2]);
  assert.deepEqual([h.hls.currentTime, h.hls.bufferAhead, h.hls.readyState, h.hls.waiting, h.hls.slate], [10, 4, 4, 1, false]);
  assert.deepEqual([h.hls.seekable, h.hls.duration], [{ start: 2, end: 14 }, null], 'Infinity is no JSON');
  const reps = [{ id: 'a', height: 360, bandwidth: 1e6 }, { id: 'b', height: 720, bandwidth: 3e6 }];
  const dash = { getRepresentationsByType: () => reps, getCurrentRepresentationForType: () => reps[0],
    getSettings: () => ({ streaming: { abr: { autoSwitchBitrate: { video: true } } } }), getCurrentLiveLatency: () => 6, getTargetLiveDelay: () => 5 };
  const d = harnessSnapshot('dash', dash, video, count);
  assert.deepEqual(d.hls, { unsupported: true });
  assert.deepEqual([d.dash.quality, d.dash.qualityHeight, d.dash.auto, d.dash.liveLatency, d.dash.qualities[1]], [0, 360, true, 6, { height: 720, bitrate: 3e6 }]);
  // Before the engine is attached the chosen one is not ready, never unsupported:
  // drive.mjs would take unsupported for a player that did not load.
  for (const engine of ['hlsjs', 'dash']) {
    const none = harnessSnapshot(engine, null, { ...video, readyState: 0, currentTime: 0 }, counters());
    const mine = none[engine === 'hlsjs' ? 'hls' : 'dash'];
    assert.equal(mine.unsupported, undefined, engine);
    assert.equal(mine.readyState, 0, engine);
  }
  assert.deepEqual(harnessSnapshot('native', null, video, count), { hls: { unsupported: true }, dash: { unsupported: true } });
});

test('the page always defines the harness, starts its probes only on ?harness and counts each load afresh', () => {
  const page = readFileSync(new URL('./index.html', import.meta.url), 'utf8');
  assert.match(page, /\nconst probe = new URLSearchParams\(location\.search\)\.has\('harness'\) \? startProbe\(video\) : \(\) => \(\{\}\);\nwindow\.openOriginHarness = \{\n\s*snapshot: \(\) => \(\{ \.\.\.harnessSnapshot\(engineSelect\.value, engineLib, video, count, probe\(\)\)/);
  // The probe and the first-playing rule are hack/player's probe.mjs (#2420), tested there.
  assert.match(page, /\nimport \{ notePlaying, startProbe \} from '\.\/probe\.mjs';\n/);
  assert.equal((page.match(/startProbe\(/g) || []).length, 1, 'one call, no copy');
  assert.match(page, /\n {4}if \(name === 'playing'\) notePlaying\(count, video\);\n/);
  const play = page.match(/function play\(choice, what\) \{[\s\S]*?\n\}/)[0];
  assert.match(play, /count = counters\(\);\n\s*engineLib = null;/);
  assert.match(play, /engineLib = attached\.lib;/);
  assert.match(page, /if \(name === 'waiting' \|\| name === 'stalled' \|\| name === 'error'\) count\[name\]\+\+;/);
});
