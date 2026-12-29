// player.js is the channel page's player (operator console FR-5, SC-4; dev-1550's
// visual spec §5): the channel's HLS through hls.js or its DASH through
// dash.js, one at a time behind a protocol toggle, played live through the
// delivery origin the control port mounts at /origin/ (origin.go), with a seek
// bar over the protocol's own window, a way back to the live edge, the unmute
// toggle and the thumbnail under the pointer.
//
// How far back HLS seeks is the HLS media window, EffectiveHLSWindow
// (hlsWindow, 15·d by default), not the channel's window: that is what the
// media playlists list, and a console-only playlist would be a second HLS
// document (lead decision on dev-1511). The range is read off the playlist and
// not off the element: with hls.js's defaults a live stream's MediaSource
// duration only grows, so video.seekable is [0, duration] and reaches back to
// the first second this page played. DASH seeks back the MPD's
// timeShiftBufferDepth, which dash.js reports as its DVR window (getDvrWindow,
// dash.js 5.2.1). Thumbnails are drawn only inside the range.
//
// hls.js 1.5.20 and dash.js 5.2.1 are vendored (vendor/, ui.go), and each is
// loaded, as the classic script it is, the first time its protocol plays, so
// the overview loads neither. hls.js reads no image stream, so this module
// reads the multivariant playlist's EXT-X-IMAGE-STREAM-INF and the image
// playlist's EXT-X-TILES itself; dash.js reads the MPD's thumbnail
// AdaptationSet (PKG-4) through provideThumbnail.
//
// A recorded or airing programme plays in catch-up mode (dev-1551): its own
// documents under /origin/channels/{id}/programmes/{from}/ (OUT-12), from its
// start, with a bar from the programme's start to its end, the time into it,
// a pause button and no LIVE button, and a way back to live above the video.
//
// Everything but mount is pure, text in and values out, so player.test.mjs runs
// it under Node with no DOM.
import { clock, escape, keep, recall, short } from './overview.js';

// imageStream is the URI of the multivariant playlist's image stream, or null
// when the channel has none (thumbnails off, channel.cue).
export function imageStream(multivariant) {
  const line = multivariant.split('\n').find((l) => l.startsWith('#EXT-X-IMAGE-STREAM-INF:'));
  return line ? attributes(line).URI ?? null : null;
}

// sheets is an image playlist's sheets in order, each with the instant its
// first tile starts at (Unix seconds, from EXT-X-PROGRAM-DATE-TIME and the
// EXTINFs since), its span, its URL resolved against base, and its EXT-X-TILES
// grid.
export function sheets(playlist, base) {
  const out = [];
  let at = null;
  let tiles = null;
  let span = null;
  for (const raw of playlist.split('\n')) {
    const line = raw.trim();
    if (line.startsWith('#EXT-X-PROGRAM-DATE-TIME:')) {
      at = Date.parse(line.slice('#EXT-X-PROGRAM-DATE-TIME:'.length)) / 1000;
    } else if (line.startsWith('#EXT-X-TILES:')) {
      const a = attributes(line);
      const [width, height] = a.RESOLUTION.split('x').map(Number);
      const [cols, rows] = a.LAYOUT.split('x').map(Number);
      tiles = { width, height, cols, rows, duration: Number(a.DURATION) };
    } else if (line.startsWith('#EXTINF:')) {
      span = parseFloat(line.slice('#EXTINF:'.length));
    } else if (line && !line.startsWith('#')) {
      if (at !== null && tiles && span !== null) {
        out.push({ start: at, end: at + span, url: new URL(line, base).href, ...tiles });
        at += span;
      }
      span = null;
    }
  }
  return out;
}

// tileAt is the tile showing instant (Unix seconds): its sheet's URL and the
// tile's offset and size in it, or null when no listed sheet covers it.
export function tileAt(list, instant) {
  const sheet = list.find((s) => s.start <= instant && instant < s.end);
  if (!sheet) return null;
  const index = Math.min(Math.floor((instant - sheet.start) / sheet.duration), sheet.cols * sheet.rows - 1);
  return {
    url: sheet.url,
    x: (index % sheet.cols) * sheet.width,
    y: Math.floor(index / sheet.cols) * sheet.height,
    width: sheet.width,
    height: sheet.height,
  };
}

// windowOf is the media time span a loaded media playlist lists, hls.js's
// LevelDetails: its first fragment's start to its last fragment's end, or null
// before one has loaded.
export function windowOf(details) {
  const fragments = details?.fragments ?? [];
  if (!fragments.length) return null;
  const last = fragments[fragments.length - 1];
  return { start: fragments[0].start, end: last.start + last.duration };
}

// dvrOf is the media time span dash.js's DVR window covers, getDvrWindow's
// answer, or null before it has one.
export function dvrOf(dvr) {
  return dvr && dvr.end > dvr.start ? { start: dvr.start, end: dvr.end } : null;
}

// head is the playhead's place on the bar, a percentage of the window held
// inside [0, 100]: a playhead played on from buffer while the window slides on
// is behind its start until the library resyncs, and the marker stays at the
// bar's end rather than leaving it.
export function head(time, r) {
  return Math.min(100, Math.max(0, (100 * (time - r.start)) / Math.max(r.end - r.start, 1e-3)));
}

// depth is the bar's statement of how far back it reaches, and what sets it.
export function depth(seconds, protocol = 'HLS') {
  return `seeks back ${short(seconds)}: ${protocol === 'DASH'
    ? "the MPD's timeShiftBufferDepth"
    : "the channel's HLS window, which hlsWindow sets"}`;
}

// PROTOCOLS are the toggle's choices, the first the default (lead default,
// dev-1550 §5).
export const PROTOCOLS = ['HLS', 'DASH'];

// behind is how far time is behind the point the protocol's library plays
// live at: the window's end less the library's own target latency (hls.js
// targetLatency, dash.js getTargetLiveDelay).
export function behind(r, target, time) {
  return r.end - target - time;
}

// live is the LIVE button's text for seconds behind. It reads at the edge when
// they round to no whole second, the precision the button is written in.
export function live(seconds) {
  const s = Math.round(seconds);
  return s <= 0 ? '● LIVE' : `−${s < 60 ? `${s}s` : short(s)} · LIVE`;
}

// rendition is the caption's playing rendition: its height and bit rate.
export function rendition(height, bits) {
  return height && bits ? `${height}p · ${(bits / 1e6).toFixed(1)} Mbit/s` : '';
}

// dock is the IntersectionObserver's callback on the screen's place (dev-1550
// sitting 2): while none of the place is in view the same screen, video and
// all, docks in a corner and plays on; it returns once any of it is. A browser
// may pause a muted video scrolled out of view; a docked one is in view.
export function dock(screen, entries) {
  screen.classList.toggle('docked', !entries[entries.length - 1].isIntersecting);
}

// below is the observer's rootMargin: the viewport less the sticky header's
// measured height, since a place under the header is out of view.
export function below(header) {
  return `${-(header?.offsetHeight ?? 0)}px 0px 0px 0px`;
}

// offset is a time into a programme, as the seek bar reads it: 18:04, or
// 1:02:09 past an hour.
export function offset(ms) {
  const s = Math.max(0, Math.floor(ms / 1000));
  const pad = (n) => String(n).padStart(2, '0');
  return s >= 3600 ? `${Math.floor(s / 3600)}:${pad(Math.floor(s / 60) % 60)}:${pad(s % 60)}` : `${Math.floor(s / 60)}:${pad(s % 60)}`;
}

// programmeRange is a programme's [from, to) as media time of the document
// whose currentTime 0 stands for base (ms since the epoch), so the bar spans
// the programme whatever the document's first listed segment.
export function programmeRange(programme, base) {
  return { start: (Date.parse(programme.from) - base) / 1000, end: (Date.parse(programme.to) - base) / 1000 };
}

// catchUp is the bar above the video in catch-up mode: what plays, and
// the way back to live.
export function catchUp(programme) {
  const from = clock(programme.from, true).slice(0, -1);
  return `● Catch-up <b>${escape(programme.title || 'untitled')}</b> ${from}–${clock(programme.to, true)}` +
    '<button type="button" class="btn back" data-back>Back to live</button>';
}

// gone is what the video box says once a programme's document answers 404 in
// catch-up mode: its start has left the channel's window.
export function gone(programme) {
  return `<div>${escape(programme.title || 'This programme')} has left the channel's window.` +
    '<br><button type="button" class="btn" data-back>Back to live</button></div>';
}

function attributes(line) {
  const out = {};
  for (const [, key, quoted, bare] of line.slice(line.indexOf(':') + 1).matchAll(/([A-Z0-9-]+)=(?:"([^"]*)"|([^,]*))/g)) {
    out[key] = quoted ?? bare;
  }
  return out;
}

// The tip's width in CSS pixels; its height follows the tile's shape.
const TIP = 160;

const libraries = {};

// load is a vendored library's global, loading its script the first time.
function load(file, global) {
  libraries[file] ??= new Promise((resolve, reject) => {
    if (window[global]) return resolve(window[global]);
    const script = document.createElement('script');
    script.src = new URL(`vendor/${file}`, import.meta.url).href;
    script.onload = () => resolve(window[global]);
    script.onerror = () => {
      delete libraries[file];
      reject(new Error(`${script.src} did not load`));
    };
    document.head.append(script);
  });
  return libraries[file];
}

// mount plays the channel live. The function it returns stops it, and carries
// play(programme), which plays a programme row ({title, from, to}) in
// catch-up mode, and live(), which goes back. onMode hears the programme's
// from on every change of mode, or null for live.
export function mount(element, channel, onMode = () => {}) {
  const origin = (path) => new URL(`/origin/channels/${encodeURIComponent(channel)}/${path}`, location.href).href;
  let protocol = recall('console.protocol', PROTOCOLS[0], PROTOCOLS);
  let programme = null;
  element.innerHTML = '<div class="catchupbar" hidden></div>' +
    '<div class="place"><div class="screen"><video muted autoplay playsinline></video><div class="msg"></div></div></div>' +
    '<div class="controls"><button type="button" class="icon-btn pause" aria-label="pause" hidden>❚❚</button>' +
    '<div class="seek"><div class="played"></div><div class="head"></div><div class="tip"></div></div>' +
    '<span class="elapsed" hidden></span><button type="button" class="live-btn"></button>' +
    '<button type="button" class="icon-btn sound" aria-label="unmute">🔇</button>' +
    '<div class="seg" role="group" aria-label="protocol">' +
    PROTOCOLS.map((p) => `<button type="button" data-proto="${p}">${p}</button>`).join('') + '</div></div>' +
    '<div class="caption"><span class="depth"></span><span class="rendition"></span></div>';
  const $ = (selector) => element.querySelector(selector);
  const bar = $('.seek');
  const tip = $('.tip');
  let video = $('video');
  let engine = null;
  let stopped = false;
  let mounted = 0;

  const say = (html) => { $('.msg').innerHTML = html; };

  // fail draws a library's fatal error with a Retry that remounts only the
  // player, or, with no retry, a sentence alone.
  function fail(text, retry = true) {
    say(`<div>${text}${retry ? '<br><button type="button" class="btn" data-retry>Retry</button>' : ''}</div>`);
    engine?.destroy();
    engine = null;
  }

  function start() {
    const mine = ++mounted;
    const which = protocol;
    const waiting = which === 'HLS' ? 'hls.js to load a media playlist' : 'dash.js to load the MPD';
    say(`<div>Loading ${which}…<br><span class="muted">waiting for ${waiting}</span></div>`);
    const make = which === 'HLS' ? hlsEngine : dashEngine;
    // from is the row's own spelling, never escaped: the origin routes on the
    // raw path, where %3A names no programme.
    const playing = programme;
    const doc = playing ? (path) => origin(`programmes/${playing.from}/${path}`) : origin;
    // In catch-up mode a fatal error is the programme's start having left the
    // window when its document now answers 404, and the library's own
    // sentence otherwise.
    const failed = !playing ? fail : (text, retry) => {
      fetch(doc(which === 'HLS' ? 'hls/index.m3u8' : 'dash/timeline.mpd'), { method: 'HEAD', cache: 'no-store' })
        .then((r) => r.status, () => 0)
        .then((status) => {
          if (mine !== mounted) return;
          if (status !== 404) return fail(text, retry);
          engine?.destroy();
          engine = null;
          say(gone(playing));
        });
    };
    make(video, doc, failed, playing ? 0 : undefined).then((made) => {
      if (stopped || mine !== mounted) made?.destroy();
      else engine = made;
    }, (err) => { if (mine === mounted) failed(escape(err.message)); });
  }

  // restart replaces the running library, and the video element with it so no
  // MediaSource of the last one is left attached, keeping the mute state.
  function restart() {
    engine?.destroy();
    engine = null;
    const fresh = document.createElement('video');
    Object.assign(fresh, { autoplay: true, playsInline: true, muted: video.muted });
    for (const type of WATCHED) video.removeEventListener(type, draw);
    video.replaceWith(fresh);
    video = fresh;
    for (const type of WATCHED) video.addEventListener(type, draw);
    for (const button of element.querySelectorAll('[data-proto]')) button.setAttribute('aria-pressed', String(button.dataset.proto === protocol));
    $('.catchupbar').hidden = !programme;
    $('.catchupbar').innerHTML = programme ? catchUp(programme) : '';
    $('.pause').hidden = !programme;
    $('.elapsed').hidden = !programme;
    draw();
    start();
  }

  function setMode(next) {
    programme = next;
    restart();
    onMode(programme?.from ?? null);
  }

  // range is the bar's span in media time: the programme's in catch-up mode,
  // the protocol's window live.
  function range() {
    if (!engine || !programme) return engine?.range() ?? null;
    const base = engine.origin();
    return programmeRange(programme, Number.isFinite(base) ? base : Date.parse(programme.from));
  }

  function draw() {
    const r = range();
    $('.pause').textContent = video.paused ? '▶' : '❚❚';
    $('.pause').setAttribute('aria-label', video.paused ? 'play' : 'pause');
    if (!r) {
      $('.depth').textContent = '';
      $('.live-btn').hidden = true;
      return;
    }
    if (!$('.msg').querySelector('[data-retry], [data-back]')) say('');
    const at = head(video.currentTime, r);
    $('.head').style.left = `${at}%`;
    $('.played').style.width = `${at}%`;
    $('.rendition').textContent = engine.rendition();
    if (programme) {
      $('.depth').textContent = 'the whole programme, from its start';
      $('.elapsed').textContent = `${offset((video.currentTime - r.start) * 1000)} / ${offset((r.end - r.start) * 1000)}`;
      $('.live-btn').hidden = true;
      return;
    }
    $('.depth').textContent = depth(r.end - r.start, protocol);
    const button = $('.live-btn');
    const late = behind(r, engine.target(), video.currentTime);
    button.hidden = false;
    button.textContent = live(late);
    button.classList.toggle('at-edge', Math.round(late) <= 0);
    button.title = Math.round(late) <= 0 ? 'at the live edge' : 'back to the live edge';
  }

  // at is the media time under the pointer, inside the window, and how far it
  // is behind the point the library plays live at; in catch-up mode, wall is
  // the instant it stands for.
  function at(event) {
    const r = range();
    if (!r) return null;
    const box = bar.getBoundingClientRect();
    const f = Math.min(1, Math.max(0, (event.clientX - box.left) / box.width));
    const time = r.start + f * (r.end - r.start);
    const wall = programme ? Date.parse(programme.from) + f * (Date.parse(programme.to) - Date.parse(programme.from)) : undefined;
    return { time, r, wall, behind: behind(r, engine.target(), time), x: event.clientX - box.left };
  }

  function hover(event) {
    const point = at(event);
    if (!point) return;
    const said = programme
      ? `${clock(point.wall, true)} · ${offset(point.wall - Date.parse(programme.from))}`
      : point.behind > 0 ? `−${short(point.behind)}` : 'live';
    const caption = `<div class="cap">${said}</div>`;
    tip.style.left = `${Math.min(Math.max(0, point.x - TIP / 2), bar.clientWidth - TIP)}px`;
    tip.style.display = 'block';
    engine.thumb(point, (tile, why) => {
      if (tile) {
        // The sheet is drawn at its own size with the tile in view, then
        // scaled so the tile fills the tip.
        const scale = TIP / tile.width;
        tip.innerHTML = `<div class="tile" style="height:${tile.height * scale}px"><div></div></div>${caption}`;
        Object.assign(tip.querySelector('.tile div').style, {
          width: `${tile.width}px`,
          height: `${tile.height}px`,
          transform: `scale(${scale})`,
          backgroundImage: `url(${JSON.stringify(tile.url)})`,
          backgroundPosition: `${-tile.x}px ${-tile.y}px`,
        });
      } else {
        tip.innerHTML = `<div class="none">${escape(why)}</div>${caption}`;
      }
    });
  }

  bar.addEventListener('mouseenter', () => engine?.enter?.());
  bar.addEventListener('mousemove', hover);
  bar.addEventListener('mouseleave', () => { tip.style.display = 'none'; });
  bar.addEventListener('click', (event) => {
    const point = at(event);
    if (!point) return;
    // An airing programme's bar runs to its end, past what its document
    // lists yet: a click there goes to the document's edge.
    const edge = engine.range()?.end;
    if (programme) video.currentTime = edge === undefined ? point.time : Math.min(point.time, edge);
    else engine.seek(point.time, point.r);
  });
  $('.pause').addEventListener('click', () => (video.paused ? video.play() : video.pause()));
  $('.live-btn').addEventListener('click', () => engine?.live());
  // Muted so the browser autoplays it (dev-1535); one button lets the operator hear it.
  $('.sound').addEventListener('click', (event) => {
    video.muted = !video.muted;
    event.currentTarget.textContent = video.muted ? '🔇' : '🔊';
    event.currentTarget.setAttribute('aria-label', video.muted ? 'unmute' : 'mute');
  });
  element.addEventListener('click', (event) => {
    if (event.target.closest('[data-retry]')) restart();
    if (event.target.closest('[data-back]')) setMode(null);
    const picked = event.target.closest('[data-proto]')?.dataset.proto;
    if (picked && picked !== protocol) {
      protocol = picked;
      keep('console.protocol', protocol);
      restart();
    }
  });
  restart();
  // The place keeps the screen's size while it is docked, so docking moves
  // nothing on the page that would bring the place back into view. The
  // observer starts below the header and is made again whenever the header's
  // height changes, as it does when the header wraps at phone width.
  const header = document.getElementById('top');
  let watch = null;
  const measure = new ResizeObserver(() => {
    watch?.disconnect();
    watch = new IntersectionObserver((entries) => dock($('.screen'), entries), { rootMargin: below(header) });
    watch.observe($('.place'));
  });
  measure.observe(header);

  const stop = () => {
    stopped = true;
    measure.disconnect();
    watch?.disconnect();
    $('.screen').classList.remove('docked');
    for (const type of WATCHED) video.removeEventListener(type, draw);
    engine?.destroy();
    engine = null;
  };
  stop.play = (row) => setMode(row);
  stop.live = () => setMode(null);
  return stop;
}

// WATCHED are the video's events the controls are drawn again on.
const WATCHED = ['timeupdate', 'play', 'pause'];

// hlsConfig is hls.js's config: its defaults for live, and for a programme its
// start and no live sync. hls.js 1.5.20 starts an open EVENT playlist's
// alternate-audio rendition at its live-sync position whatever startPosition
// says, so a catch-up of a long airing programme buffered video from 0 and
// audio from the live edge and never played (svt1, 2026-11-04; viewer's
// hlsSettings is the same). A sync distance longer than any programme puts that
// position at the playlist's start, and an unbounded latency keeps hls.js from
// jumping to the edge.
export function hlsConfig(start) {
  if (start === undefined) return {};
  return { startPosition: start, liveSyncDurationCount: 1e6, liveMaxLatencyDurationCount: Infinity };
}

// hlsEngine plays the multivariant playlist through hls.js, from start when it
// is given (a programme's 0 is its first listed segment) and at the live edge
// otherwise.
async function hlsEngine(video, origin, fail, start) {
  const Hls = await load('hls.min.js', 'Hls');
  if (!Hls.isSupported()) {
    fail('This browser has no Media Source Extensions, which hls.js plays through.', false);
    return null;
  }
  const root = origin('hls/index.m3u8');
  const hls = new Hls(hlsConfig(start));
  let details = null;
  // The instant currentTime 0 stands for: the first listed segment's
  // EXT-X-PROGRAM-DATE-TIME less its start (viewer's, dev-1579).
  let zero = NaN;
  hls.on(Hls.Events.LEVEL_LOADED, (_, data) => {
    const first = data.details.fragments[0];
    if (first?.programDateTime) zero = first.programDateTime - first.start * 1000;
  });
  let recovered = false;
  let image = null;
  let thumbs = [];
  let note = 'thumbnails: reading the multivariant playlist';

  // LEVEL_UPDATED alone: hls.js fires it with the details aligned to the
  // previous playlist, after its own LEVEL_LOADED handler (dev-1535 review).
  hls.on(Hls.Events.LEVEL_UPDATED, (_, data) => { details = data.details; });
  hls.on(Hls.Events.ERROR, (_, data) => {
    if (!data.fatal) return;
    // A media error is recovered once, as hls.js advises; a second one is a
    // stream this browser will not decode, and the page says so.
    if (data.type === Hls.ErrorTypes.MEDIA_ERROR && !recovered) {
      recovered = true;
      hls.recoverMediaError();
      return;
    }
    fail(`<b>hls.js stopped:</b> ${escape(data.details)}${data.response?.code ? `, the origin answered ${data.response.code}` : ''}.`);
  });
  hls.loadSource(root);
  hls.attachMedia(video);

  async function readThumbs() {
    try {
      if (image === null) {
        const response = await fetch(root, { cache: 'no-store' });
        if (!response.ok) throw new Error(`the multivariant playlist answered ${response.status}`);
        const uri = imageStream(await response.text());
        if (!uri) {
          note = 'thumbnails off: this channel has no thumbnail track';
          image = false;
          return;
        }
        image = new URL(uri, root).href;
      }
      if (image === false) return;
      const response = await fetch(image, { cache: 'no-store' });
      if (!response.ok) throw new Error(`the image playlist answered ${response.status}: ${(await response.text()).trim()}`);
      thumbs = sheets(await response.text(), image);
      note = '';
    } catch (err) {
      note = `thumbnails: ${err.message}`;
    }
  }
  readThumbs();

  return {
    range: () => windowOf(details),
    origin: () => zero,
    target: () => hls.targetLatency ?? 0,
    enter: readThumbs,
    // The playhead's wall clock is the media playlists' EXT-X-PROGRAM-DATE-TIME,
    // which the image playlist's is on, so the instant under the pointer is the
    // playhead's moved by the pointer's distance from it, or the catch-up bar's
    // own instant (wall).
    thumb: (point, draw) => {
      const date = hls.playingDate;
      const instant = point.wall !== undefined ? point.wall / 1000 : date && date.getTime() / 1000 + point.time - video.currentTime;
      const tile = instant ? tileAt(thumbs, instant) : null;
      draw(tile, note || (date ? 'no thumbnail sheet covers this instant yet' : 'the playhead has no EXT-X-PROGRAM-DATE-TIME yet'));
    },
    seek: (time) => { video.currentTime = time; },
    live: () => {
      const edge = hls.liveSyncPosition ?? windowOf(details)?.end;
      if (edge != null) video.currentTime = edge;
    },
    rendition: () => {
      const level = hls.levels?.[hls.currentLevel];
      return level ? rendition(level.height, level.bitrate) : '';
    },
    destroy: () => hls.destroy(),
  };
}

// dashEngine plays the MPD through dash.js, from start when it is given (a
// programme MPD's availabilityStartTime is its start, with its first Period at
// 0) and at the live edge otherwise.
async function dashEngine(video, origin, fail, start) {
  const dashjs = await load('dash.all.min.js', 'dashjs');
  if (!dashjs.supportsMediaSource()) {
    fail('This browser has no Media Source Extensions, which dash.js plays through.', false);
    return null;
  }
  const player = dashjs.MediaPlayer().create();
  const stopped = (what) => fail(`<b>dash.js stopped:</b> ${escape(what)}.`);
  player.on(dashjs.MediaPlayer.events.ERROR, (e) => stopped(e.error?.message ?? String(e.error?.code ?? 'an error')));
  player.on(dashjs.MediaPlayer.events.PLAYBACK_ERROR, (e) => stopped(e.error?.message ?? 'the media element refused the stream'));
  // timeline.mpd, as the user guide tells a dash.js viewer: manifest.mpd's
  // $Number$ implies positions a track may not have, which dash.js can stall on.
  let zero = NaN;
  player.on(dashjs.MediaPlayer.events.MANIFEST_LOADED, (e) => {
    const ast = e.data?.availabilityStartTime;
    if (ast) zero = new Date(ast).getTime();
  });
  // A programme plays where the operator puts it: no playback-rate catch-up
  // (dash.js liveCatchup) toward the edge of an airing one's document
  // (viewer's dashSettings).
  if (start !== undefined) player.updateSettings({ streaming: { liveCatchup: { enabled: false } } });
  player.initialize(video, origin('dash/timeline.mpd'), true, start);
  // Every MediaPlayer read but the DVR window throws until playback is
  // initialised; null is "not yet".
  const quiet = (read, otherwise) => {
    try {
      return read();
    } catch {
      return otherwise;
    }
  };
  return {
    range: () => quiet(() => dvrOf(player.getDvrWindow()), null),
    origin: () => zero,
    target: () => quiet(() => player.getTargetLiveDelay(), 0) || 0,
    // provideThumbnail takes the time from the DVR window's start.
    thumb: (point, draw) => {
      const waited = setTimeout(() => draw(null, 'no thumbnail for this instant'), 1000);
      const dvr = quiet(() => player.getDvrWindow()?.start, 0) ?? 0;
      quiet(() => player.provideThumbnail(point.time - dvr, (tile) => {
        clearTimeout(waited);
        draw(tile, 'this channel\'s MPD has no thumbnail for this instant');
      }));
    },
    seek: (time, r) => player.seek(time - r.start),
    live: () => player.seekToOriginalLive(),
    rendition: () => {
      const r = quiet(() => player.getCurrentRepresentationForType('video'), null);
      return r ? rendition(r.height, r.bandwidth) : '';
    },
    // destroy, not reset: reset keeps the context's singletons in dash.js's
    // module-level registry, one more on every mount.
    destroy: () => player.destroy(),
  };
}
