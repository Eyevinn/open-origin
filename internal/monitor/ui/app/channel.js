// channel.js is one channel's page (operator console FR-2, SC-2), laid out as
// dev-1550's visual spec draws it: one column of the player (dev-1511), the timeline
// (dev-1509), the trends and all trends (dev-1510), then four folded sections, with
// the editor (dev-1512) as a drawer to the right. The header's part for the page
// (state pill, reason, now and next, Edit) is drawn here and placed by the
// router (app.js), which polls /api/streams for every view.
//
// The router mounts it with the view's element and the channel's id. The
// function it returns stops it, and carries three more: update(body, error),
// called on every /api/streams poll, which answers the header's part;
// drawer(open), which opens or closes the editor without remounting the
// player; and dirty(), whether the open editor holds unsaved text.
//
// Everything but mount is pure, a body in and HTML out, so channel.test.mjs
// runs it under Node with no DOM.
import { mount as timeline, list, HISTORY_LIMIT, HISTORY_MS, LANE_EXCLUDES } from './timeline.js';
import { mount as trends } from './trends.js';
import { mount as player } from './player.js';
import { mount as edit } from './edit.js';
import { clock, escape, keep, read, recall, short, stamp } from './overview.js';

// The folded sections, in their order (user decision, dev-1550), each with the
// key its open state is remembered under in console.sections.
export const SECTIONS = [
  ['programme', 'Programme and service'],
  ['inputs', 'Inputs and tracks'],
  ['recent', 'Recent events'],
  ['details', 'Details'],
];

// layout is the page: the panels' slots, the sections folded or open as this
// viewer left them, and the sentence shown instead when the node runs no such
// channel. The trends slot holds two panels, the sparklines and all trends,
// each a cell of the page's grid.
export function layout(id, open = {}) {
  return `<div class="page">` +
    '<section class="panel slot-player" data-slot="player"></section>' +
    '<section class="panel slot-timeline" data-slot="timeline"></section>' +
    '<div class="slot-trends" data-slot="trends"></div>' +
    '<div class="slot-sections">' + SECTIONS.map(([key, title]) =>
      `<details data-key="${key}"${open[key] ? ' open' : ''}><summary><h2>${title}</h2>` +
      '<span class="sum"></span><span class="flags"></span></summary><div class="body"></div></details>').join('') +
    '</div><aside class="panel drawer" data-slot="drawer" hidden></aside></div>' +
    `<div class="panel missing" hidden><p>This node runs no channel called <b>${escape(id)}</b>.</p>` +
    '<p class="muted">Pick one from the switcher, or go to <a href="#/">all channels</a>.</p></div>';
}

export function mount(view, id) {
  const open = recall('console.sections', {});
  view.innerHTML = layout(id, open);
  const $ = (selector) => view.querySelector(selector);
  const slot = (name) => $(`[data-slot="${name}"]`);
  const page = $('.page');
  let panels = null;
  let editor = null;
  let editing = false;
  let mounted = true;
  let last = null;
  let extras = {};
  let video = null;
  let bar = null;
  let charts = null;
  let playing = null;

  // Play on a programme row or on a recorded programme on the timeline plays
  // it in the player's catch-up mode; on the one playing, it goes back to
  // live. Only a row the programmes route lists as playable plays.
  // The view outlives this page, so the listener goes when the page does.
  const play = (event) => {
    const from = Date.parse(event.target.closest('[data-play]')?.dataset.play);
    if (Number.isNaN(from) || !video) return;
    if (from === Date.parse(playing)) return video.live();
    const row = (extras.recorded ?? []).find((r) => Date.parse(r.from) === from);
    if (row && playable(row)) video.play(row);
  };
  view.addEventListener('click', play);

  for (const details of view.querySelectorAll('details')) {
    details.addEventListener('toggle', () => {
      const now = recall('console.sections', {});
      now[details.dataset.key] = details.open;
      keep('console.sections', now);
    });
  }

  // Each route extrasPaths names is read once a poll.
  async function readExtras(at) {
    const paths = extrasPaths(id, Date.parse(at));
    const [past, recent, future, recorded, health] = await Promise.allSettled(
      [paths.past, paths.recent, paths.future, paths.recorded, paths.health].map(read));
    return {
      past: past.value, pastError: past.reason?.message,
      recent: recent.value, recentError: recent.reason?.message,
      future: future.value, futureError: future.reason?.message,
      recorded: recorded.value, recordedError: recorded.reason?.message,
      health: health.value, healthError: health.reason?.message,
    };
  }

  function draw() {
    if (!last?.channels?.some((c) => c.id === id)) return;
    const drawn = sections(last, id, { ...extras, playing });
    for (const [key] of SECTIONS) {
      const details = $(`details[data-key="${key}"]`);
      details.querySelector('.sum').innerHTML = drawn[key].sum;
      details.querySelector('.flags').innerHTML = drawn[key].flags ?? '';
      details.querySelector('.body').innerHTML = drawn[key].body;
    }
  }

  function setDrawer(on) {
    editing = on;
    page.classList.toggle('editing', on);
    slot('drawer').hidden = !on;
    if (on && !editor) editor = edit(slot('drawer'), id);
    if (!on && editor) {
      editor();
      editor = null;
      slot('drawer').innerHTML = '';
    }
  }

  const unmount = () => {
    mounted = false;
    view.removeEventListener('click', play);
    setDrawer(false);
    panels?.forEach((stop) => stop());
  };
  unmount.update = (body, error) => {
    if (!mounted) return '';
    if (body) last = body;
    const channel = last?.channels?.find((c) => c.id === id);
    const missing = last && !channel;
    page.hidden = !!missing;
    $('.missing').hidden = !missing;
    page.classList.toggle('stale', !!error);
    if (channel && !panels) {
      video = player(slot('player'), id, (from) => {
        playing = from;
        draw();
      });
      bar = timeline(slot('timeline'));
      charts = trends(slot('trends'), id);
      panels = [video, bar, charts];
    }
    // The page's panels take the node's instant from this one /api/streams
    // answer (NFR-5), and the timeline its reads from readExtras.
    if (channel && !error) {
      charts.update(last);
      const at = last.node.at;
      readExtras(at).then((read) => {
        if (!mounted) return;
        extras = read;
        bar.update(at, read);
        draw();
      });
    }
    draw();
    return missing ? '' : headline(last, id, editing, error);
  };
  unmount.drawer = (on) => {
    if (on !== editing) setDrawer(on);
  };
  unmount.dirty = () => editor?.dirty?.() ?? false;
  return unmount;
}

// headline is the header's part for this channel (§3): the state pill with its
// age, readiness and restarts, the reason, now and next, and the Edit button.
// While /api/streams fails, the pill is a grey UNKNOWN as of the last answer,
// with no reason, and now and next stay as that answer had them (§14).
export function headline(body, id, editing, error) {
  const channel = body?.channels?.find((c) => c.id === id);
  const at = body?.node?.at;
  const button = `<button type="button" class="btn edit" data-edit aria-pressed="${editing}">${editing ? 'Close editor' : 'Edit'}</button>`;
  if (error || !channel) {
    return `<span class="pill state-stopped"><b>UNKNOWN</b><span class="sep">·</span>` +
      `<span class="muted">as of ${clock(at)}</span></span>${channel ? nowNext(channel.programme) : '<span class="nownext"></span>'}${button}`;
  }
  const state = escape(channel.state);
  const age = channel.state_since ? short(Math.max(0, (Date.parse(at) - Date.parse(channel.state_since)) / 1000)) : '—';
  const restarts = `${channel.restarts} restart${channel.restarts === 1 ? '' : 's'}`;
  const sep = '<span class="sep">·</span>';
  return `<span class="pill state-${state.toLowerCase()}" title="content ${state} since ${stamp(channel.state_since)}">` +
    `<b>${state}</b>${sep}${age}${sep}${channel.healthy ? 'ready' : '<span class="bad">not ready</span>'}${sep}${restarts}</span>` +
    (channel.reason ? `<span class="reason state-${state.toLowerCase()}" title="${escape(channel.reason)}">${escape(channel.reason)}</span>` : '') +
    nowNext(channel.programme) + button;
}

function nowNext(schedule) {
  if (!schedule) return '<span class="nownext"><span><i>Now</i>— <span class="muted">no schedule read</span></span></span>';
  const stale = schedule.stale ? ' <span class="muted">(stale)</span>' : '';
  const now = schedule.now;
  const next = schedule.next;
  return '<span class="nownext">' +
    `<span><i>Now</i>${now ? `${title(now)} <span class="muted">${span(now)}</span>` : '—'}${stale}</span>` +
    `<span><i>Next</i>${next ? `${title(next)} <span class="muted">${clock(next.start, true)}</span>` : '—'}</span></span>`;
}

const title = (entry) => (entry.title ? escape(entry.title) : '<span class="muted">untitled</span>');
const end = (entry) => new Date(Date.parse(entry.start) + (entry.duration_ms ?? 0)).toISOString();
const span = (entry) => `${clock(entry.start, true).slice(0, -1)}–${clock(end(entry), true)}`;

// extrasPaths is what the channel page reads besides /api/streams, at the
// node's instant to (ms): the 12 h before it twice, the timeline's past less
// the kinds it leaves out (LANE_EXCLUDES) and the recent-events list's newest
// HISTORY_LIMIT (dev-1636); the 12 h after it, for the planned programmes and the
// timeline's future; and the programmes the channel's window holds, from the
// public programmes route through /origin/ (OUT-12), with their health from
// the control port's catch-up route (dev-1551).
export function extrasPaths(id, to) {
  const iso = (ms) => encodeURIComponent(new Date(ms).toISOString());
  const base = `/api/channels/${encodeURIComponent(id)}`;
  const past = `${base}/events?from=${iso(to - HISTORY_MS)}&to=${iso(to)}`;
  return {
    past: `${past}&exclude=${LANE_EXCLUDES.join(',')}`,
    recent: `${past}&limit=${HISTORY_LIMIT}`,
    future: `${base}/schedule?from=${iso(to)}&to=${iso(to + HISTORY_MS)}`,
    // Both at the node's instant (?nowMS), so a programme starting between
    // the two reads is in both or neither.
    recorded: `/origin/channels/${encodeURIComponent(id)}/programmes?nowMS=${to}`,
    health: `${base}/catchup?nowMS=${to}`,
  };
}

// sections is each folded section's summary line, flags and body (§9), from
// /api/streams and extras: the newest events of the 12 h before the node's
// instant (recent) and the planned schedule of the 12 h after it (future), or
// the sentence each read was refused with.
export function sections(body, id, extras = {}) {
  const channel = (body.channels ?? []).find((c) => c.id === id);
  const now = body.node?.at ?? '';
  return {
    programme: programme(channel, now, extras),
    inputs: inputsAndTracks(channel, now),
    recent: recent(extras),
    details: details(channel, now),
  };
}

function programme(channel, now, extras) {
  const service = channel.service;
  const schedule = channel.programme;
  const parts = [];
  if (schedule?.now) parts.push(`Now ${title(schedule.now)} (${span(schedule.now)})`);
  if (schedule?.next) parts.push(`next ${title(schedule.next)}`);
  if (service) parts.push(`${service.name ? `${escape(service.name)}, ` : ''}service ${service.service_id}`);
  parts.push(schedule ? `schedule read ${ago(schedule.observed_at, now)}` : 'schedule not read');
  const flags = [schedule?.stale && 'schedule stale', service?.stale && 'SDT stale'].filter(Boolean)
    .map((f) => `<span class="flag">${f}</span>`).join('');
  const none = (sentence) => `<span class="never">${sentence}</span>`;
  const observed = (block) => `<dt>observed</dt><dd>${stamp(block.observed_at)} (${ago(block.observed_at, now)})</dd>` +
    `<dt>stale</dt><dd>${block.stale ? '<span class="warn">yes</span>' : 'no'}</dd>`;
  return {
    sum: parts.join(' · '),
    flags,
    body: '<div class="cols"><div><h3>Programmes <span class="muted">· the window back, 12h ahead</span></h3>' +
      programmes(extras, extras.playing ?? null) +
      (schedule
        ? `<dl class="kv"><dt>schedule read</dt><dd>${stamp(schedule.observed_at)} (${ago(schedule.observed_at, now)})</dd>` +
          `<dt>stale</dt><dd>${schedule.stale ? '<span class="warn">yes</span>' : 'no'}</dd></dl>`
        : '<p class="empty">This channel\'s schedule has not been read yet.</p>') +
      '</div><div><h3>Service (SDT)</h3>' +
      (service
        ? '<dl class="kv service">' +
          `<dt>service id</dt><dd>${service.service_id}</dd>` +
          `<dt>name</dt><dd>${service.name ? escape(service.name) : none('the multiplex published none')}</dd>` +
          `<dt>provider</dt><dd>${service.provider ? escape(service.provider) : none('the multiplex published none')}</dd>` +
          `${observed(service)}</dl>`
        : '<p class="empty">No SDT has been read on this channel\'s inputs.</p>') +
      '</div></div>',
  };
}

// The recording column (dev-1551): what the programmes route (OUT-12) says of a
// row, in its own words, or planned for the schedule route's.
const RECORDING = {
  recorded: ['recorded', 'recorded'],
  airing: ['airing', 'recording now'],
  outside: ['outside', 'outside the window'],
  planned: ['planned', 'planned'],
};
const OUTSIDE = 'Its start is before now − the channel\'s window, so the origin serves no document for it.';

// playable is a programmes route row the player can play: recorded or
// airing, with its start inside the window.
export const playable = (row) => row.playable && (row.state === 'recorded' || row.state === 'airing');

// programmes is what the channel's window holds to catch up on and what is
// planned (dev-1551): every programme the programmes route lists (recorded,
// airing, or outside the window, over the channel's whole window), then the
// schedule route's entries
// of the 12 h ahead not already among them, each with its health from the
// catch-up route and Play on the playable ones. playing is the from of the
// programme the player plays, whose button reads ■ Playing.
export function programmes(extras, playing = null) {
  const rows = new Map();
  for (const row of extras.recorded ?? []) {
    if (row.state !== 'next') rows.set(Date.parse(row.from), { ...row, kind: playable(row) ? row.state : 'outside' });
  }
  for (const entry of [...(extras.future?.entries ?? []), ...(extras.recorded ?? []).filter((r) => r.state === 'next')]) {
    if (!rows.has(Date.parse(entry.from))) rows.set(Date.parse(entry.from), { ...entry, kind: 'planned' });
  }
  const healths = new Map((extras.health?.programmes ?? []).map((h) => [Date.parse(h.from), h]));
  const errors = [extras.recordedError, extras.healthError, extras.futureError].filter(Boolean)
    .map((e) => `<p class="explain">${escape(e)}</p>`).join('');
  if (rows.size === 0) return `${errors}<p class="empty">No programme is known in the channel's window or the 12 h ahead.</p>`;
  return errors + '<div class="scroll"><table class="prog-table"><thead><tr><th>title</th><th>from</th><th>to</th>' +
    '<th class="n">length</th><th>recording</th><th>health</th><th></th></tr></thead><tbody>' +
    [...rows].sort(([a], [b]) => a - b).map(([from, row]) => {
      const [cls, word] = RECORDING[row.kind];
      const live = row.kind === 'recorded' || row.kind === 'airing';
      const on = live && playing !== null && Date.parse(playing) === from;
      return `<tr class="${cls}"><td>${row.title ? escape(row.title) : '<span class="never">untitled</span>'}</td>` +
        `<td>${clock(row.from, true)}</td><td>${clock(row.to, true)}</td>` +
        `<td class="n">${length((Date.parse(row.to) - from) / 1000)}</td>` +
        `<td class="st"${row.kind === 'outside' ? ` title="${escape(OUTSIDE)}"` : ''}>${word}</td>` +
        `<td class="health">${live ? health(healths.get(from)) : '—'}</td>` +
        `<td>${live ? `<button type="button" class="btn play" data-play="${escape(row.from)}" aria-pressed="${on}">${on ? '■ Playing' : '▶ Play'}</button>` : ''}</td></tr>`;
    }).join('') + '</tbody></table></div>';
}

// health is a programme's chips: clean when the timeline holds nothing over
// its span, otherwise one per count that is not zero.
export function health(counts) {
  if (!counts) return '—';
  const chips = [
    counts.filler_seconds > 0 && ['filler', `${Math.ceil(counts.filler_seconds)}s filler`],
    counts.segments_missing > 0 && ['error', `${counts.segments_missing} missing`],
    counts.segments_concealed > 0 && ['degraded', `${counts.segments_concealed} concealed`],
    counts.reanchors > 0 && ['degraded', `${counts.reanchors} re-anchor${counts.reanchors === 1 ? '' : 's'}`],
  ].filter(Boolean);
  if (chips.length === 0) return '<span class="chip c-live">clean</span>';
  return chips.map(([colour, text]) => `<span class="chip c-${colour}">${text}</span>`).join('');
}

function length(seconds) {
  const minutes = Math.round(seconds / 60);
  return minutes >= 60 ? `${Math.floor(minutes / 60)}h${String(minutes % 60).padStart(2, '0')}m` : `${minutes}m`;
}

function inputsAndTracks(channel, now) {
  const inputs = channel.inputs ?? [];
  const list = channel.tracks ?? [];
  const metered = inputs.filter((i) => i.bits_per_second !== undefined);
  const receiving = metered.filter((i) => !i.stale).length;
  const unmetered = inputs.length - metered.length;
  const stale = metered.length - receiving;
  const fresh = list.filter((t) => t.producing).length;
  const plural = (n, word) => `${n} ${word}${n === 1 ? '' : 's'}`;
  const inputPart = inputs.length === 0
    ? 'no input declared'
    : receiving === inputs.length
      ? `${plural(inputs.length, 'input')} receiving`
      : `${plural(inputs.length, 'input')}, ${receiving} receiving${unmetered ? `, ${unmetered} not metered` : ''}`;
  const trackPart = list.length === 0
    ? 'no tracks yet'
    : fresh === list.length ? `${plural(list.length, 'track')} fresh` : `${fresh} of ${plural(list.length, 'track')} fresh`;
  const flags = (stale ? `<span class="flag">${plural(stale, 'input')} stale</span>` : '') +
    (list.length - fresh ? `<span class="flag bad">${plural(list.length - fresh, 'track')} not producing</span>` : '');
  return { sum: `${inputPart} · ${trackPart}`, flags, body: inputsTable(channel, now) + tracksTable(channel) };
}

function inputsTable(channel, now) {
  const list = channel.inputs ?? [];
  if (list.length === 0) return '<p class="empty">This channel declares no input.</p>';
  const row = (input) => {
    const metered = input.bits_per_second !== undefined;
    const stale = metered && input.stale;
    return `<tr${stale ? ' class="stale"' : ''}><td>${escape(input.name)}</td>` +
      `<td>${escape(input.transport ?? '')}${input.timeline_inherited ? ` <span class="badge" title="${HINT.inherited}">inherited timeline</span>` : ''}</td>` +
      `<td><code>${escape(input.endpoint ?? '')}</code></td>` +
      (metered
        ? `<td class="n">${bitrate(input.bits_per_second)}</td><td class="n">${input.datagrams_per_second.toFixed(0)}/s</td>` +
          `<td>${ago(input.observed_at, now)}${stale ? ` <span class="warn" title="${HINT.stale}">stale</span>` : ''}</td>`
        : `<td class="n">—</td><td class="n">—</td><td><span class="never" title="${HINT.unmetered}">not metered</span></td>`) +
      '</tr>';
  };
  return '<div class="scroll"><table class="inputs"><thead><tr><th>input</th><th>transport</th>' +
    `<th title="${HINT.endpoint}">endpoint</th><th class="n" title="${HINT.bitrate}">bitrate</th><th class="n">datagrams</th><th>measured</th></tr></thead>` +
    `<tbody>${list.map(row).join('')}</tbody></table></div>`;
}

function tracksTable(channel) {
  const list = channel.tracks ?? [];
  if (list.length === 0) {
    return '<p class="empty">No Configuration has opened on this channel, so it declares no tracks yet.</p>';
  }
  const row = (track) => {
    const age = channel.freshness_seconds?.[track.id];
    return `<tr><td>${escape(track.id)}</td>` +
      `<td>${track.producing ? '<span class="yes">yes</span>' : '<span class="no">no</span>'}</td>` +
      `<td class="n">${age === undefined ? '<span class="never">never</span>' : `${short(age)} ago`}</td>` +
      `<td class="n">${track.filled ?? '—'}</td></tr>`;
  };
  return '<div class="scroll"><table class="tracks"><thead><tr><th>track</th>' +
    `<th title="${HINT.producing}">producing</th><th class="n">last segment</th><th class="n" title="${HINT.filled}">filled</th></tr></thead>` +
    `<tbody>${list.map(row).join('')}</tbody></table></div>`;
}

function recent(extras) {
  if (!extras.recent) {
    return { sum: '', body: extras.recentError ? `<p class="explain">${escape(extras.recentError)}</p>` : '' };
  }
  const events = extras.recent.events ?? [];
  const newest = events[events.length - 1];
  // The route answered the newest HISTORY_LIMIT and said there were more.
  const more = extras.recent.truncated ? '+' : '';
  return {
    sum: newest
      ? `${events.length}${more} in the last 12h · newest ${clock(newest.at)} ${escape(newest.text)}`
      : 'nothing in the last 12h',
    body: list(extras.recent),
  };
}

function details(channel, now) {
  const since = (instant) => `since ${stamp(instant)} (${ago(instant, now)})`;
  const heartbeat = channel.heartbeat_age_ms === undefined
    ? '<span class="never">the source has never reported</span>'
    : `${short(channel.heartbeat_age_ms / 1000)} ago`;
  const state = escape(channel.state);
  return {
    sum: `${escape(channel.lifecycle)} since ${clock(channel.since)} · config <code>${escape(String(channel.config_hash).slice(0, 8))}</code> · heartbeat ${heartbeat}`,
    body: '<dl class="kv">' +
      `<dt>lifecycle</dt><dd class="lifecycle"><b>${escape(channel.lifecycle)}</b> ${since(channel.since)}</dd>` +
      `<dt>content</dt><dd class="content"><b class="state state-${state.toLowerCase()}">${state}</b> ` +
      `${channel.state_since ? since(channel.state_since) : '<span class="never">no stage has reported on this channel</span>'}</dd>` +
      `<dt>readiness</dt><dd class="readiness">${channel.healthy ? '<span class="yes">ready</span>' : '<span class="no">not ready</span>'}</dd>` +
      `<dt>restarts</dt><dd class="restarts">${channel.restarts}</dd>` +
      `<dt>config hash</dt><dd class="hash"><code>${escape(channel.config_hash)}</code></dd>` +
      `<dt>heartbeat</dt><dd class="heartbeat">${heartbeat}</dd>` +
      (channel.reason ? `<dt>reason</dt><dd class="reason state-${state.toLowerCase()}">${escape(channel.reason)}</dd>` : '') +
      '</dl>',
  };
}

// The server-rendered page's notes, shortened to a hover hint each.
const HINT = Object.fromEntries(Object.entries({
  endpoint: 'Where this input is read from: the routing key on SRT, Enhanced RTMP and CMAF-Ingest, the socket address on UDP and RTP. It never carries a credential.',
  bitrate: 'What arrives on the socket, null packets included, so it reads above the encoder\'s configured rate. It answers "is anything arriving".',
  unmetered: 'This transport counts access units, not packets; its liveness is the tracks\' last segment.',
  stale: 'The input stopped delivering: the meter publishes only when a window closes, so this is its last reading.',
  inherited: 'This channel reads the grid position from the media\'s own timestamps (ING-14).',
  producing: 'The declared track set against what is landing: a track that has never produced a segment is a no, with no last segment.',
  filled: 'Segments the slate generator produced instead of the ingest (GEN-4). They are never archived, so the archive is short by this much.',
}).map(([key, text]) => [key, escape(text)]));

// How the console reads an age, as the server-rendered page did.
export function ago(instant, now) {
  const elapsed = (Date.parse(now) - Date.parse(instant)) / 1000;
  if (Number.isNaN(elapsed)) return '—';
  return elapsed < 0 ? `in ${short(-elapsed)}` : `${short(elapsed)} ago`;
}

function bitrate(bits) {
  if (bits >= 1e6) return `${(bits / 1e6).toFixed(2)} Mbit/s`;
  if (bits >= 1e3) return `${(bits / 1e3).toFixed(0)} kbit/s`;
  return `${bits.toFixed(0)} bit/s`;
}
