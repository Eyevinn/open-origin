// The viewer page's decisions that need no browser: which document a button
// plays and where it starts, and which programme rows are greyed out.
// index.html imports this module; viewer.test.mjs tests it.

// documentURL is the channel's live document, or one programme's when from is
// given. from is the programme row's `from` verbatim and is never escaped: the
// origin routes on the raw path, so `%3A` for its colons names no programme.
// mpd picks the DASH document, as test/player's page does: timeline or manifest.
// The page's engines are hlsjs, native (Safari's own, HLS only) and dash.
export function documentURL(channel, engine, from = '', mpd = 'timeline') {
  const base = from ? `/channels/${channel}/programmes/${from}` : `/channels/${channel}`;
  return engine === 'dash' ? `${base}/dash/${mpd}.mpd` : `${base}/hls/index.m3u8`;
}

// programme is what one row of GET /channels/{ch}/programmes offers, or null
// for a row the page greys out: the next programme, and one the node marks
// unplayable because its start has left the window. A recorded programme plays
// from its start to its end. The airing one plays from its start too: its
// document is still live (an EVENT playlist, a dynamic MPD), which an engine
// joins at the live edge unless told where to start. start 0 is the
// programme's start in every engine: hls.js counts from the first segment of
// the playlist it loaded, which an EVENT playlist keeps, and a programme MPD's
// availabilityStartTime is the programme's start with its first Period at 0,
// so dash.js reads 0 with no clock involved (a posix: start would add the
// client's clock error).
export function programme(channel, engine, row, mpd) {
  if (!row.playable || (row.state !== 'recorded' && row.state !== 'airing')) return null;
  const label = row.state === 'airing' ? 'From start' : 'Play';
  return { label, url: documentURL(channel, engine, row.from, mpd), start: 0 };
}

// rowButtons are the buttons a row of the page's list offers, in order: the
// airing row's Live, then the row's own offer. None greys the row out.
export function rowButtons(channel, engine, row, mpd) {
  const buttons = [];
  if (row.state === 'airing') buttons.push({ label: 'Live', hash: hashFor(channel) });
  const offer = programme(channel, engine, row, mpd);
  if (offer) buttons.push({ label: offer.label, hash: hashFor(channel, row.from) });
  return buttons;
}

// stateNote is what a channel says under its name when it is not LIVE.
export function stateNote(channel) { return channel.state === 'LIVE' ? '' : channel.state; }

// attach gives one document to the engine that plays it: choice is {url, start}
// (start absent for the live edge), mode what the bar shows, and lib the page's
// Hls and dashjs globals, its video element, its log and status, and refused, which
// mutes the page after a play refused with sound. It returns {stats, stop, origin,
// plays}, or null, after saying so, for an engine that is not there. plays is true
// where the engine starts the element itself, and the page must not play it.
// Where the engine starts is each engine's own: hls.js takes startPosition,
// Safari is seeked to the first seekable second once its metadata is in, dash.js
// takes the start at initialize.
// origin is the instant (ms since the epoch) the loaded document's currentTime 0
// stands for, NaN until the engine has read it (#1579): hls.js's first listed
// segment's EXT-X-PROGRAM-DATE-TIME less its start, Safari's getStartDate, and
// the MPD's availabilityStartTime, which dash.js counts currentTime from. It is
// not a row's from: a document lists from the segment holding from, or from the
// store's first position on a programme the channel joined late.
// count is the load's harness counters (counters below): attach counts the
// engine's fatal errors and fragment requests and whether its first document was
// live; lib, in what it returns, is the engine's hls.js or dash.js object.
export function attach(engine, choice, mode, { Hls, dashjs, video, log, status, refused, count = counters() }) {
  if (engine === 'hlsjs') {
    if (!Hls || !Hls.isSupported()) return void status('hls.js is not available here');
    const hls = new Hls(hlsSettings(choice.start));
    let origin = NaN;
    hls.on(Hls.Events.LEVEL_LOADED, (_e, d) => {
      const f = d.details.fragments[0];
      if (f && f.programDateTime) origin = f.programDateTime - f.start * 1000;
      if (count.startedLive === null) count.startedLive = d.details.live;
    });
    hls.on(Hls.Events.FRAG_LOADING, () => fragment(count));
    hls.on(Hls.Events.ERROR, (_e, d) => {
      log('hls.js', d.fatal ? 'error' : 'warn', d.type, d.details);
      if (d.fatal) { count.fatalErrors++; status(`hls.js: ${d.details}`); }
    });
    hls.on(Hls.Events.MANIFEST_PARSED, (_e, d) => log('hls.js', 'info', 'manifestParsed', `${d.levels.length} levels`));
    hls.on(Hls.Events.LEVEL_SWITCHED, (_e, d) => log('hls.js', 'info', 'levelSwitched', `level ${d.level}`));
    hls.loadSource(choice.url);
    hls.attachMedia(video);
    return {
      stats: () => {
        const l = hls.levels[hls.currentLevel];
        return { rendition: l && `${l.width}×${l.height}`, bitrate: l && l.bitrate, behind: hls.latency };
      },
      stop: () => hls.destroy(),
      origin: () => origin,
      lib: hls,
    };
  }
  if (engine === 'native') {
    const seek = () => { if (choice.start !== undefined && video.seekable.length) video.currentTime = video.seekable.start(0); };
    video.addEventListener('loadedmetadata', seek, { once: true });
    video.src = choice.url;
    return {
      stats: () => ({
        rendition: video.videoWidth && `${video.videoWidth}×${video.videoHeight}`,
        behind: video.seekable.length ? video.seekable.end(video.seekable.length - 1) - video.currentTime : undefined,
      }),
      stop: () => { video.removeEventListener('loadedmetadata', seek); video.removeAttribute('src'); video.load(); },
      origin: () => (video.getStartDate ? video.getStartDate().getTime() : NaN),
    };
  }
  if (!dashjs) return void status('dash.js is not available here');
  const player = dashjs.MediaPlayer().create();
  const on = (name, level, detail = () => '') => player.on(dashjs.MediaPlayer.events[name], (e) => log('dash.js', level, name, detail(e)));
  player.on(dashjs.MediaPlayer.events.ERROR, (e) => status(`dash.js: ${JSON.stringify(e.error && e.error.message)}`));
  on('ERROR', 'error', (e) => JSON.stringify(e.error && (e.error.message || e.error.code)));
  on('STREAM_INITIALIZED', 'info');
  on('QUALITY_CHANGE_RENDERED', 'info', (e) => `${e.mediaType} ${e.newRepresentation && e.newRepresentation.id}`);
  on('PLAYBACK_STALLED', 'warn');
  on('PLAYBACK_NOT_ALLOWED', 'warn');
  // dash.js plays the element itself, from initialize's autoplay, and the page
  // must not: dash.js 5.2.1 refreshes a dynamic MPD only once it has seen the
  // element's play event, and a play before it listens is one it never sees, so
  // a SegmentTimeline stalls when the few segments it first listed run out
  // (#1580). A play refused with sound plays again muted, once.
  player.on(dashjs.MediaPlayer.events.PLAYBACK_NOT_ALLOWED, () => {
    if (video.muted) return;
    refused();
    player.play();
  });
  on('DYNAMIC_TO_STATIC', 'info');
  // PLAYBACK_ERROR is the element giving up: dash.js's ERROR carries no fatal flag.
  player.on(dashjs.MediaPlayer.events.PLAYBACK_ERROR, () => { count.fatalErrors++; });
  player.on(dashjs.MediaPlayer.events.FRAGMENT_LOADING_STARTED, () => fragment(count));
  player.on(dashjs.MediaPlayer.events.STREAM_INITIALIZED, () => {
    if (count.startedLive === null) count.startedLive = player.isDynamic();
  });
  let origin = NaN;
  player.on(dashjs.MediaPlayer.events.MANIFEST_LOADED, (e) => {
    const ast = e.data && e.data.availabilityStartTime;
    if (ast) origin = new Date(ast).getTime();
  });
  player.updateSettings(dashSettings(mode));
  player.initialize(video, choice.url, true, choice.start);
  // dash.js 5.2.1, the pin: its quality API is getCurrentRepresentationForType.
  return {
    stats: () => {
      const r = player.getCurrentRepresentationForType('video');
      return { rendition: r && `${r.width}×${r.height}`, bitrate: r && r.bandwidth, behind: player.getCurrentLiveLatency() };
    },
    stop: () => player.reset(),
    origin: () => origin,
    plays: true,
    lib: player,
  };
}

// The harness (#2395): window.openOriginHarness.snapshot() is test/player's
// (test/player/README.md) over this page's one player, so drive.mjs --page viewer
// judges it as it judges that page. counters is one load's: the element's
// waiting, stalled and error events and where it first played, which the page
// counts, and what attach counts.
export function counters() {
  return { waiting: 0, stalled: 0, error: 0, fatalErrors: 0, fragmentRequests: 0, lastFragmentRequestAt: 0,
    firstPlayingTime: null, startedLive: null };
}

function fragment(count) { count.fragmentRequests++; count.lastFragmentRequestAt = performance.now(); }

// harnessSnapshot is snapshot()'s players: the chosen engine's under its name in
// test/player's snapshot (hls for hlsjs, dash), the other {unsupported: true}, as
// both are for Safari's own. lib is the engine's object, null until it is
// attached; probe is the frame and audio probe's fields, none without ?harness.
export function harnessSnapshot(engine, lib, video, count, probe = {}) {
  const s = video.seekable;
  const common = {
    decodedWidth: video.videoWidth, decodedHeight: video.videoHeight, currentTime: video.currentTime,
    playbackRate: video.playbackRate, bufferAhead: bufferAhead(video.buffered, video.currentTime),
    readyState: video.readyState, networkState: video.networkState, ...count,
    seekable: s && s.length ? { start: s.start(0), end: s.end(s.length - 1) } : null,
    // A live document's duration is Infinity, which JSON cannot carry.
    ended: video.ended, duration: Number.isFinite(video.duration) ? video.duration : null, ...probe,
  };
  const none = { unsupported: true };
  if (engine === 'hlsjs') {
    const levels = lib ? lib.levels || [] : [], level = lib ? lib.currentLevel : null;
    return { hls: { level, levelHeight: levels[level] ? levels[level].height : null,
      levels: levels.map((l) => ({ height: l.height, bitrate: l.bitrate })), auto: lib ? lib.autoLevelEnabled : null, ...common }, dash: none };
  }
  if (engine !== 'dash') return { hls: none, dash: none };
  let quality = null, qualities = [], auto = null, liveLatency = null, targetLatency = null;
  try {
    const list = lib.getRepresentationsByType('video') || [], current = lib.getCurrentRepresentationForType('video');
    qualities = list.map((r) => ({ height: r.height, bitrate: r.bandwidth }));
    quality = current ? list.findIndex((r) => r.id === current.id) : null;
    auto = lib.getSettings().streaming.abr.autoSwitchBitrate.video;
    liveLatency = lib.getCurrentLiveLatency();
    targetLatency = lib.getTargetLiveDelay();
  } catch { /* none attached, or before STREAM_INITIALIZED */ }
  return { hls: none, dash: { quality, qualityHeight: qualities[quality] ? qualities[quality].height : null, qualities, auto, liveLatency, targetLatency,
    ...common } };
}

// The page's own words and measures (#1552), as the user approved them from
// five mockups on 2026-11-02.
export const GROUPS = { recorded: 'Earlier', airing: 'On now', next: 'Up next' };
export const BADGES = { live: 'Live', startover: 'Start-over', recorded: 'Recorded' };

// RETRY_MS is how soon the guide asks again when the viewer's clock says the
// airing programme has ended and the node still lists it airing, or a LIVE
// channel's list has no airing row for the programme on now, or when a
// reload failed (a list answered non-2xx, the node is out of reach, render
// threw): one second, only for as long as the two clocks disagree, the row is
// missing or the failure lasts.
export const RETRY_MS = 1000;

// The guide's timeline: the median programme gets at least MIN_BLOCK px, ticks
// are at least TICK_GAP px apart, a scrolled guide opens with now at NOW_AT of
// its view, a block narrower than TITLE_MIN px shows its title on hover only,
// and one at least POSTER_MIN px wide shows its poster beside it. MIN_BLOCK
// leaves the median programme room for both (user, 2026-11-04; it was 96).
export const MIN_BLOCK = 200;
export const TICK_GAP = 70;
export const NOW_AT = 0.7;
export const TITLE_MIN = 40;
export const POSTER_MIN = 150;

// POSTER_MS is how far into a programme its own frame is taken for its poster:
// past the cut into it, where the picture is the programme's.
export const POSTER_MS = 30_000;

const MINUTE = 60 * 1000;
const TICKS = [5, 10, 15, 30, 60, 120, 180, 360].map((m) => m * MINUTE);

// hourCycle is the clock the page writes a time of day in: 24-hour where the
// viewer's time zone is in Europe, whatever the browser's language (an en-US
// browser in Europe/Stockholm writes 21:00, user, 2026-11-04), else undefined,
// the browser locale's own. A browser exposes its language but not the
// region a viewer set beside it; the time zone is the region it does expose.
export function hourCycle(timeZone = Intl.DateTimeFormat().resolvedOptions().timeZone) {
  return timeZone && timeZone.startsWith('Europe/') ? 'h23' : undefined;
}
const CLOCK = hourCycle();

export function hhmm(at, cycle = CLOCK) {
  return new Date(at).toLocaleTimeString([], { hour: '2-digit', minute: '2-digit', hourCycle: cycle });
}

// clock is a duration in seconds as m:ss, or h:mm:ss from an hour.
export function clock(seconds) {
  const s = Math.max(0, Math.round(seconds));
  const mm = String(Math.floor(s / 60) % 60).padStart(2, '0'), ss = String(s % 60).padStart(2, '0');
  return s >= 3600 ? `${Math.floor(s / 3600)}:${mm}:${ss}` : `${Math.floor(s / 60)}:${ss}`;
}

// listChannels reads the node's channels off the public listener's GET /channels
// (OUT-13), a bare list of {id, state, programme}: the page reads no control
// route, so a node with a control token lists its channels to it (#2394). get
// is fetch, a parameter so a test can stand in for the node.
export async function listChannels(get = fetch) {
  const r = await get('/channels', { cache: 'no-store' });
  if (!r.ok) throw new Error(`/channels: ${r.status}`);
  return r.json();
}

// dueIn is how long until the guide is due again, in ms after now (ms since the
// epoch): when the earliest airing programme ends or the earliest next one
// starts, so the guide turns over with the schedule and on no timer of its own.
// rows may be every channel's. null when they name neither.
export function dueIn(rows, now) {
  const at = rows.filter((r) => r.state === 'airing' || r.state === 'next')
    .map((r) => Date.parse(r.state === 'airing' ? r.to : r.from));
  if (!at.length) return null;
  const wait = Math.min(...at) - now;
  return wait > 0 ? wait : RETRY_MS;
}

// lags says the channel's list has not caught up with its schedule's turn: the
// node writes a programme's row at the first segment it completes after the
// programme starts, while /channels names it on now at once. True while
// stream (one /channels entry) names a programme on now that rows
// do not list airing, and only while the channel is LIVE, whatever rows records
// (user, 2026-11-03: a channel that has recorded nothing yet gets its first row
// the same way), or its last recorded row ends at that programme's start, which
// says it was writing up to the turn. It stops by itself when the row appears,
// with no back-off. A hole in the schedule has no now (user, 2026-11-02).
export function lags(stream, rows) {
  const now = stream && stream.programme && stream.programme.now;
  if (!now || !now.start || !rows) return false;
  const start = Date.parse(now.start);
  if (rows.some((r) => r.state === 'airing' && Date.parse(r.from) === start)) return false;
  if (stream.state === 'LIVE') return true;
  const recorded = rows.filter((r) => r.state === 'recorded');
  return recorded.length > 0 && Date.parse(recorded[recorded.length - 1].to) === start;
}

// due is how long until the page reloads every channel, in ms after now: RETRY_MS
// while any channel's list lags its schedule's turn, else dueIn over all lists.
// streams is the /channels list, lists each channel's rows by id.
export function due(streams, lists, now) {
  if (streams.some((s) => lags(s, lists[s.id]))) return RETRY_MS;
  return dueIn(streams.flatMap((s) => lists[s.id] || []), now);
}

// hlsSettings is hls.js's config for what plays: its defaults for live, and
// for a programme its start and no live sync. hls.js 1.5.20 starts an open
// EVENT playlist's alternate-audio rendition at its live-sync position whatever
// startPosition says, so a start-over of a long airing programme buffered video
// from 0 and audio from the live edge and never played (svt1, 2026-11-04). A
// sync distance longer than any programme puts that position at the playlist's
// start, and an unbounded latency keeps hls.js from jumping to the edge, as
// dashSettings keeps dash.js's catch-up off.
export function hlsSettings(start) {
  if (start === undefined) return {};
  return { startPosition: start, liveSyncDurationCount: 1e6, liveMaxLatencyDurationCount: Infinity };
}

// dashSettings is the dash.js settings for what plays, test/player's (user,
// 2026-11-02): live catch-up on at ±0.05 for live, off for a start-over and a
// recorded programme, whose start must not drift toward a live edge.
export function dashSettings(mode) {
  return { streaming: { liveCatchup: { enabled: mode === 'live', playbackRate: { min: -0.05, max: 0.05 } } } };
}

// mode is what a programme's own address plays: the airing programme from its
// start, or a recorded one. The channel's address plays it 'live'.
export function mode(row) { return row.state === 'airing' ? 'startover' : 'recorded'; }

// The page's addresses: #{channel} plays the channel live, #{channel}/{from} a
// programme, from as the list spells it. route reads one back, null for none.
export function hashFor(channel, from = '') { return from ? `#${channel}/${from}` : `#${channel}`; }

export function route(hash) {
  const s = hash.replace(/^#/, '');
  if (!s) return null;
  const at = s.indexOf('/');
  return at < 0 ? { channel: s, from: '' } : { channel: s.slice(0, at), from: s.slice(at + 1) };
}

// block is how the guide draws one programme and where clicking it goes: the
// airing one to the channel live, a playable recorded one to its own address,
// and a next one or one that has left the window ('gone') nowhere.
export function block(channel, row) {
  if (row.state === 'airing') return { kind: 'airing', hash: hashFor(channel) };
  if (row.state === 'recorded') {
    return row.playable ? { kind: 'recorded', hash: hashFor(channel, row.from) } : { kind: 'gone', hash: null };
  }
  return { kind: row.state, hash: null };
}

// timeline is the guide's scale for every channel's programme list (lists),
// now, and the width the lanes have in px: the earliest listed start to the
// latest end, in px per ms. The whole span when the median programme is at
// least MIN_BLOCK px wide that way; else MIN_BLOCK px per median programme and
// the guide scrolls. tick is the first step at least TICK_GAP px apart.
export function timeline(lists, now, width) {
  const spans = lists.flat().map((r) => [Date.parse(r.from), Date.parse(r.to)]);
  if (!spans.length || width <= 0) return null;
  const start = Math.min(...spans.map((s) => s[0]));
  const end = Math.max(now, ...spans.map((s) => s[1]));
  const lengths = spans.map(([a, b]) => b - a).sort((a, b) => a - b);
  const median = lengths[Math.floor(lengths.length / 2)];
  const fit = width / (end - start), readable = MIN_BLOCK / median;
  const perMs = Math.max(fit, readable);
  return {
    start, end, perMs, width: (end - start) * perMs, scrolls: readable > fit,
    tick: TICKS.find((t) => t * perMs >= TICK_GAP) || TICKS[TICKS.length - 1],
  };
}

// ticks are the instants the guide labels: multiples of the tick on the
// viewer's own clock (offset is Date's getTimezoneOffset in ms), so an hour
// tick reads 13:00 and not 13:30 in a half-hour zone.
export function ticks(t, offset = new Date(t.start).getTimezoneOffset() * MINUTE) {
  const out = [];
  for (let at = Math.ceil((t.start - offset) / t.tick) * t.tick + offset; at < t.end; at += t.tick) out.push(at);
  return out;
}

// scrollTo is where a scrolled guide opens: now at NOW_AT of a view px wide.
export function scrollTo(t, now, view) { return Math.max(0, (now - t.start) * t.perMs - view * NOW_AT); }

// bufferAhead is the debug tab's buffer ahead: seconds buffered past position t
// in the range that holds it, of a TimeRanges (video.buffered); 0 outside one.
export function bufferAhead(ranges, t) {
  for (let i = 0; i < ranges.length; i++) {
    if (ranges.start(i) <= t && t <= ranges.end(i)) return ranges.end(i) - t;
  }
  return 0;
}

// EVENTS_MAX is how many events the debug tab's log keeps, the newest. It is the user's
// choice (#1633, 2026-11-11): the pane is hidden on the other tabs and while the debug section
// is closed, and sizes to its content, so no height of its gives a number.
export const EVENTS_MAX = 1000;

// logEvent stores e as the newest of list, which keeps at most max. pane, when the debug tab
// shows list's lines of the events shown(e) accepts, one child each, in order, takes the one
// new line, line(e), and loses its oldest when that was the dropped event's; no render
// rebuilds it. The cap is on the stored list, not the filtered one, so a level filter never
// hides the newest lines behind old ones.
export function logEvent(list, e, pane, shown, line, max = EVENTS_MAX) {
  list.push(e);
  const dropped = list.length > max ? list.shift() : null;
  if (!pane) return;
  if (shown(e)) pane.append(line(e));
  if (dropped && shown(dropped)) pane.firstChild?.remove(); // a pane the toggle has not rebuilt yet may be empty
}

const clamp = (x) => Math.min(1, Math.max(0, x));

// nowBar is what the bar under the player says. playing is {mode, row}: row is
// the programme playing, or for live none, in which case the bar follows the
// channel's airing row. rows is the channel's latest list, now is ms since the
// epoch, position the player's currentTime in seconds and origin the instant its
// 0 stands for (attach's origin; the row's from while that is NaN). Live shows the airing
// programme's progress by the clock and what is next; a programme its playback
// position over its length, and for a start-over how far it is behind live.
// action is the one button the bar offers: Start over while live, Go live else.
// row is the programme the bar spans, which scrubbing it (scrub) reads.
export function nowBar(playing, rows, now, position, origin = NaN) {
  const live = playing.mode === 'live';
  const row = live ? rows.find((r) => r.state === 'airing') : playing.row;
  const bar = { mode: playing.mode, badge: BADGES[playing.mode], title: '', span: '', progress: 0, note: '', action: null, row };
  if (live) {
    const next = rows.find((r) => r.state === 'next');
    if (next) bar.note = `Up next ${hhmm(next.from)} · ${next.title}`;
    if (row && row.playable) bar.action = { label: 'Start over', row };
  } else {
    bar.action = { label: 'Go live' };
  }
  if (!row) return bar;
  const from = Date.parse(row.from), to = Date.parse(row.to);
  bar.title = row.title;
  bar.span = `${hhmm(row.from)}–${hhmm(row.to)}`;
  if (live) {
    bar.progress = clamp((now - from) / (to - from));
  } else {
    const at = base(row, origin) + position * 1000;
    bar.progress = clamp((at - from) / (to - from));
    bar.note = playing.mode === 'startover' ? `${clock((now - at) / 1000)} behind live` : `Aired ${bar.span}`;
  }
  return bar;
}

// Scrub previews (#1579; user, 2026-11-02): hovering or dragging the bar under
// the player shows the channel's image track at the instant under the pointer.
// The page reads the HLS image playlist for every engine: internal/dash's image
// AdaptationSet addresses the same sheets under the same numbers (OUT-1). A
// programme's own documents carry no image track (epic #1500's Skipped), so a
// recorded programme and a start-over read the channel's, whose window holds
// every playable programme.

const resolve = (uri, base) => { const u = new URL(uri, `http://x${base}`); return u.pathname + u.search; };

// imageStream is the image playlist a multivariant playlist names
// (EXT-X-IMAGE-STREAM-INF), resolved against url, the multivariant's own; null
// for a channel with thumbnails off.
export function imageStream(text, url) {
  const m = text.match(/^#EXT-X-IMAGE-STREAM-INF:.*URI="([^"]+)"/m);
  return m ? resolve(m[1], url) : null;
}

// sheets is an image playlist's sheets, resolved against url: each one's URL,
// the instant it starts (ms since the epoch: EXT-X-PROGRAM-DATE-TIME, then each
// EXTINF after it), its length, and its EXT-X-TILES grid: a tile's size in px,
// the columns and rows, and how long one tile stands for.
export function sheets(text, url) {
  const out = [];
  let at = NaN, ms = 0, tiles = null;
  for (const line of text.split('\n').map((l) => l.trim())) {
    if (line.startsWith('#EXT-X-PROGRAM-DATE-TIME:')) at = Date.parse(line.slice(25));
    else if (line.startsWith('#EXTINF:')) ms = parseFloat(line.slice(8)) * 1000;
    else if (line.startsWith('#EXT-X-TILES:')) {
      const a = Object.fromEntries(line.slice(13).split(',').map((kv) => kv.split('=')));
      const [w, h] = a.RESOLUTION.split('x').map(Number), [cols, rows] = a.LAYOUT.split('x').map(Number);
      tiles = { w, h, cols, rows, ms: parseFloat(a.DURATION) * 1000 };
    } else if (line && !line.startsWith('#')) {
      if (tiles && Number.isFinite(at)) out.push({ url: resolve(line, url), at, ms, tiles });
      at += ms;
      tiles = null;
    }
  }
  return out;
}

// tileAt is the tile that stands for instant at (ms since the epoch): its
// sheet's URL, the sheet's grid and the tile's place on it in px; null where the
// image track has none (before its first sheet, past its newest complete one).
export function tileAt(list, at) {
  const s = list.find((x) => x.at <= at && at < x.at + x.ms);
  if (!s) return null;
  const { w, h, cols, rows } = s.tiles;
  const i = Math.min(Math.floor((at - s.at) / s.tiles.ms), cols * rows - 1);
  return { url: s.url, w, h, cols, rows, x: (i % cols) * w, y: Math.floor(i / cols) * h };
}

// poster is the picture a programme shows in the guide, on its card and in the
// list: the schedule's image (the row's icon), else the image track's tile
// POSTER_MS into it, or halfway to now while it is younger than twice that. A
// programme not yet started, or whose instant no listed sheet holds, has none.
// A tile is named by its column and row on the sheet, so it fills any box of
// its aspect.
export function poster(row, list, now) {
  if (row.icon) return { url: row.icon };
  const from = Date.parse(row.from), end = Math.min(Date.parse(row.to), now);
  if (!(end > from)) return null;
  const tile = tileAt(list, from + Math.min(POSTER_MS, (end - from) / 2));
  return tile && { url: tile.url, cols: tile.cols, rows: tile.rows, col: tile.x / tile.w, row: tile.y / tile.h };
}

// posterStyle is the CSS that shows a poster: a schedule image covering its
// box, a tile as its place on the sheet scaled to the box.
export function posterStyle(p) {
  const backgroundImage = `url("${p.url}")`;
  if (!p.cols) return { backgroundImage, backgroundSize: 'cover', backgroundPosition: 'center' };
  const at = (i, n) => (n > 1 ? (i / (n - 1)) * 100 : 0);
  return {
    backgroundImage, backgroundSize: `${p.cols * 100}% ${p.rows * 100}%`,
    backgroundPosition: `${at(p.col, p.cols)}% ${at(p.row, p.rows)}%`,
  };
}

// recordings is the shelf under the guide: a channel's playable recorded
// programmes, newest first.
export function recordings(rows) { return rows.filter((r) => r.state === 'recorded' && r.playable).reverse(); }

// duration is a programme's length as its card states it.
export function duration(row) {
  const min = Math.round((Date.parse(row.to) - Date.parse(row.from)) / 60000);
  return min < 60 ? `${min} min` : `${Math.floor(min / 60)} h ${String(min % 60).padStart(2, '0')} min`;
}

// base is the instant a document's currentTime 0 stands for: origin once the
// engine has read it, else the row's from.
const base = (row, origin) => (Number.isFinite(origin) ? origin : Date.parse(row.from));

// scrub is the bar at fraction f of its width: the instant in the programme it
// spans (row), inside [from, to) and never past now, and that instant as a
// currentTime of the document whose 0 is origin, so where a release there seeks
// to. To itself is the next programme's, as is a sheet that starts there.
export function scrub(row, f, now, origin = NaN) {
  const from = Date.parse(row.from), to = Date.parse(row.to);
  const at = Math.min(from + clamp(f) * (to - from), to - 1, now);
  return { at, offset: (at - base(row, origin)) / 1000 };
}

export function hhmmss(at, cycle = CLOCK) {
  return new Date(at).toLocaleTimeString([], { hour: '2-digit', minute: '2-digit', second: '2-digit', hourCycle: cycle });
}
