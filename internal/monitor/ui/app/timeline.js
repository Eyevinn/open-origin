// timeline.js is the channel page's timeline (operator console FR-4, dev-1509,
// drawn as dev-1550's visual spec §6 has it) and the recent-events list its
// Recent events section shows. The bar runs zoom hours either side of the
// node's instant: the past from GET /api/channels/{id}/events, the planned
// future from GET /api/channels/{id}/schedule. channel.js reads both once a
// poll, over HISTORY_MS either side, mounts the bar into its slot and hands it
// each poll's reads; the function it returns stops it.
//
// bar, zoomed and list are pure, bodies in and HTML out, so timeline.test.mjs
// runs them under Node with no DOM over the bodies the Go test records
// (internal/monitor/testdata/TestTheEventsRouteAnswersTheWindowByDefault).
import { clock, escape, keep, recall, stamp } from './overview.js';

// The history bound (historyWindow, internal/monitor/events.go, which
// timeline.test.mjs holds it to): the Recent events section reads the 12 h
// before the node's instant, and the events route refuses a longer span.
export const HISTORY_MS = 12 * 3600 * 1000;
// The Recent events section lists the newest forty of them (dev-1509), which it
// asks the events route for (?limit=, dev-1636).
export const HISTORY_LIMIT = 40;
// The kinds the timeline's read of the events route leaves out (?exclude=,
// dev-1636): concealed is one row per position per track, 21,600 in 12 h for one
// track concealing every 2 s position, which the bar would merge into count
// glyphs. missing stays: it is one row per stall, and its glyph marks the stall.
export const LANE_EXCLUDES = ['concealed'];

// The zooms, in hours either side of now, and the default (user decision 4).
export const ZOOMS = [1, 6];
export const DEFAULT_ZOOM = 6;

const HOUR = 3600 * 1000;

// Events whose glyphs fall closer than this many pixels merge into one count.
const CLUSTER_PX = 8;

// GLYPHS is each event type's glyph class; glyphClass adds the colour where
// the type alone does not decide it. segment.concealed has none: the
// channel page's read leaves it out (LANE_EXCLUDES, dev-1636).
export const GLYPHS = {
  'configuration.opened': 'config',
  'interval.opened': 'iopen',
  'interval.closed': 'iclose',
  'state.change': 'state',
  'filler.opened': 'fopen',
  'filler.closed': 'fclose',
  'segments.missing': 'segmissing',
  'pdt.offset-changed': 'pdtstep',
  'pdt.missing': 'pdtmissing',
  'splice.cue': 'cue',
};

// mount draws the bar over [now − zoom, now + zoom), now being the node's own
// instant (/api/streams node.at, NFR-5), so a browser's clock never decides
// the span. It reads nothing itself: the function it returns carries
// update(at, reads), which channel.js calls with the instant of its poll's
// /api/streams answer and its reads of the events and schedule routes over
// HISTORY_MS either side of it, so the page reads each route once a poll.
export function mount(element) {
  let zoom = recall('console.zoom', DEFAULT_ZOOM, ZOOMS);
  let mounted = true;
  let shown = null;
  function draw() {
    if (mounted && shown) element.innerHTML = bar({ ...zoomed(shown, zoom), width: element.clientWidth || undefined });
  }
  function pick(event) {
    const picked = Number(event.target.closest('[data-zoom]')?.dataset.zoom);
    if (picked && picked !== zoom) {
      zoom = picked;
      keep('console.zoom', zoom);
      draw();
    }
  }
  element.addEventListener('click', pick);
  const stop = () => {
    mounted = false;
    element.removeEventListener('click', pick);
  };
  stop.update = (at, reads) => {
    shown = { ...reads, at: Date.parse(at) };
    draw();
  };
  return stop;
}

// zoomed is what bar draws at zoom hours, cut from reads over HISTORY_MS
// either side of at: the events route's answer as it reads over
// [at − zoom, at), and the schedule route's over [at, at + zoom). What was in
// force at at − zoom is what the longer read held there: its own in-force
// rows, then its rows before at − zoom, the newest state change, the
// programme airing then, and each Configuration's filler span still open
// (a filler.closed naming tracks leaves it open, dev-664; closesSpan,
// internal/monitor/events.go). A filler.opened inside the zoom reads as a
// join when its span opened before it, which a read over the zoom alone
// cannot see.
export function zoomed({ at, past, future, pastError, futureError }, zoom) {
  const start = at - zoom * HOUR;
  const end = at + zoom * HOUR;
  // A read that begins inside the zoom is drawn as it is.
  let cut = past;
  if (past && Date.parse(past.from) < start) {
    const held = past.in_force ?? {};
    let { state, programme, filler = [] } = held;
    const before = (past.events ?? []).filter((e) => Date.parse(e.at) < start);
    for (const e of before) {
      const config = e.event.configID;
      if (e.type === 'state.change') state = e;
      if (e.type === 'programme.entry') programme = e;
      if (e.type === 'filler.opened' && !filler.some((f) => f.event.configID === config)) filler = [...filler, e];
      if (e.type === 'filler.closed' && !(e.event.tracks?.length > 0)) filler = filler.filter((f) => f.event.configID !== config);
    }
    if (programme && !(Date.parse(programme.event.from) < start && Date.parse(programme.event.to) > start)) programme = undefined;
    const in_force = {};
    if (programme) in_force.programme = programme;
    if (state) in_force.state = state;
    if (filler.length) in_force.filler = filler;
    cut = { ...past, in_force, events: (past.events ?? []).slice(before.length) };
  }
  const ahead = future && {
    ...future, entries: (future.entries ?? []).filter((e) => Date.parse(e.from) < end && Date.parse(e.to) > at),
  };
  return { at, zoom, past: cut, future: ahead, pastError, futureError };
}

function head(zoom, since) {
  const legend = ['LIVE', 'DEGRADED', 'FILLER', 'STOPPED']
    .map((s) => `<span class="state-${s.toLowerCase()}"><i class="sw"></i>${s}</span>`).join('') +
    '<span><i class="sw unknown"></i>not known</span>';
  const zooms = ZOOMS.map((z) => `<button type="button" data-zoom="${z}" aria-pressed="${z === zoom}">±${z}h</button>`).join('');
  return `<div class="panel-head"><h2>Timeline <span class="sub">· ${since || `${zoom}h back`} · ${zoom}h ahead</span></h2>` +
    `<div class="tools"><div class="legend">${legend}</div><div class="seg" role="group" aria-label="timeline zoom">${zooms}</div></div></div>`;
}

// programmeList is every programme of a past and a future read, ordered by
// start: those the events route saw, each as its event with that event as seen
// (and the one in force when its span began), then the schedule route's entries
// not already among them, each marked planned. channel.js's Programme section
// draws the same list.
export function programmeList(past, future) {
  const rows = new Map();
  for (const e of [past?.in_force?.programme, ...(past?.events ?? []).filter((e) => e.type === 'programme.entry')]) {
    if (e) rows.set(Date.parse(e.event.from), { ...e.event, seen: e });
  }
  for (const entry of future?.entries ?? []) {
    const from = Date.parse(entry.from);
    if (!rows.has(from)) rows.set(from, { ...entry, planned: true });
  }
  return [...rows].sort(([a], [b]) => a - b).map(([, row]) => row);
}

// bar lays out [start, at + zoom) as rows (§6): programmes, the state band up
// to the now line, the filler strip, one glyph per event with near ones merged
// into a count, and the axis. at is the node's instant (ms); past is the events
// route's answer over [at − zoom, at), future the schedule route's over
// [at, at + zoom), or each read's refusal; width is the bar's width in pixels,
// which decides which glyphs merge.
//
// start is at − zoom, except on a young channel: one with nothing in force at
// the window's start, whose bar starts at its first event, so now sits left of
// centre.
export function bar({ at, zoom, past, future, pastError, futureError, width = 1100 }) {
  const held = past?.in_force ?? {};
  const events = past?.events ?? [];
  const young = past && !held.state && !held.programme && events.length > 0;
  const start = young ? Date.parse(events[0].at) : at - zoom * HOUR;
  const end = at + zoom * HOUR;
  const x = (instant) => Math.min(Math.max(((typeof instant === 'number' ? instant : Date.parse(instant)) - start) / (end - start), 0), 1) * 100;
  const place = (from, to) => `left:${x(from).toFixed(2)}%;width:${(x(to) - x(from)).toFixed(2)}%`;
  const tip = (e) => `${clock(e.at)}  ${e.type}\n${e.text}`;

  const ordered = programmeList(past, future);
  // One starting before an earlier one ends overlaps it, nested or not, the
  // schedule route answering both (dev-1559): drawn after it, so on top, and marked
  // nested. One that aired or airs plays in the player when clicked (dev-1551).
  let reach = -Infinity;
  const programmeRow = ordered.map((p) => {
    const nested = Date.parse(p.from) < reach;
    reach = Math.max(reach, Date.parse(p.to));
    return `<span class="${p.planned ? 'planned' : 'aired'}${nested ? ' nested' : ''}" style="${place(p.from, p.to)}" title="${escape(p.seen ? tip(p.seen) : `${p.title}, planned from ${clock(p.from, true)}`)}"${p.planned ? '' : ` data-play="${escape(p.from)}"`}>${escape(p.title ?? '')}</span>`;
  }).join('');

  // The state band, drawn only up to now; a stretch with no known state is hatched.
  const changes = events.filter((e) => e.type === 'state.change');
  const band = (e, from, until) =>
    `<span class="state-${escape(e.event.state.toLowerCase())}" style="${place(from, until)}" title="${escape(e.text)}"></span>`;
  const first = changes[0]?.at ?? at;
  const states = [held.state
    ? band(held.state, start, first)
    : `<span class="unknown" style="${place(start, first)}" title="the state when this window began is not known"></span>`,
  ...changes.map((e, i) => band(e, e.at, changes[i + 1]?.at ?? at))];
  const ticks = ordered.filter((p) => Date.parse(p.from) > start && Date.parse(p.from) < at)
    .map((p) => `<i class="tick" style="left:${x(p.from).toFixed(2)}%"></i>`);

  // The filler spans, as the filler lane drew them (dev-1509): one in force runs
  // from the start, as does one that closes with no opening the route saw. A
  // filler.closed naming tracks leaves the span open (dev-664), closesSpan's rule
  // in internal/monitor/events.go.
  const fillers = [];
  const open = new Map((held.filler ?? []).map((e) => [e.event.configID, { ...e, at: start }]));
  for (const e of events.filter((e) => e.kind === 'filler')) {
    const config = e.event.configID;
    if (e.type === 'filler.opened' && !open.has(config)) open.set(config, e);
    if (e.type === 'filler.closed' && !(e.event.tracks?.length > 0)) {
      const opened = open.get(config);
      fillers.push([opened?.at ?? start, e.at, opened ? `${opened.text}; ${e.text}` : `open when the window began; ${e.text}`]);
      open.delete(config);
    }
  }
  for (const opened of open.values()) fillers.push([opened.at, at, opened.text]);
  const fillerRow = fillers.map(([from, to, text]) =>
    `<span class="filler" style="${place(from, to)}" title="${escape(text)}"></span>`).join('');

  // One glyph per event but programme entries, merged where they crowd.
  const groups = [];
  for (const e of events.filter((e) => e.type !== 'programme.entry')) {
    const px = (x(e.at) / 100) * width;
    const last = groups[groups.length - 1];
    if (last && px - last.px < CLUSTER_PX) {
      last.items.push(e);
      last.px = px;
    } else {
      groups.push({ px, left: x(e.at), items: [e] });
    }
  }
  const glyphs = groups.map((g) => {
    const text = escape(g.items.map(tip).join('\n\n'));
    const many = g.items.length > 1;
    return `<span class="g ${many ? 'cluster' : glyphClass(g.items[0])}" tabindex="0" style="left:${g.left.toFixed(2)}%" data-text="${text}" aria-label="${text}">${many ? g.items.length : ''}</span>`;
  }).join('');

  // The axis: a tick every 15 min at ±1h and every hour at ±6h, none crowding now.
  const step = zoom <= 1 ? HOUR / 4 : HOUR;
  const axis = [];
  for (let t = Math.ceil(start / step) * step; t <= end; t += step) {
    if (Math.abs(t - at) > 0.7 * step) axis.push(`<span style="left:${x(t).toFixed(2)}%">${clock(t, true)}</span>`);
  }
  axis.push(`<span class="now" style="left:${x(at).toFixed(2)}%">now ${clock(at, true)}</span>`);

  const nowAt = x(at).toFixed(2);
  const note = (sentence, left, w) =>
    `<p class="explain tl-error" style="left:${left}%;width:${w}%">${escape(sentence)}</p>`;
  return head(zoom, young ? `since ${clock(start, true)}` : '') +
    `<div class="tl"><i class="nowline" style="left:${nowAt}%"></i>` +
    `<div class="prog" data-lane="programme">${programmeRow}</div>` +
    `<div class="band" data-lane="state">${past ? states.join('') + ticks.join('') : ''}</div>` +
    `<div class="fill" data-lane="filler">${fillerRow}</div>` +
    `<div class="marks" data-lane="events">${glyphs}</div>` +
    `<div class="axis">${axis.join('')}</div>` +
    (pastError ? note(pastError, 0, nowAt) : '') +
    (futureError ? note(futureError, nowAt, (100 - x(at)).toFixed(2)) : '') +
    '</div>';
}

function glyphClass(e) {
  const cls = GLYPHS[e.type] ?? 'other';
  if (e.type === 'state.change') return `state state-${escape(e.event.state.toLowerCase())}`;
  if (e.type === 'interval.closed') {
    const colour = { 'anchor-broken': 'degraded', 'channel-stopped': 'stopped' }[e.event.reason];
    return colour ? `${cls} c-${colour}` : cls;
  }
  return cls;
}

// list is the recent-events list: the newest HISTORY_LIMIT, newest first, each
// with its instant, kind and the events route's sentence.
export function list(body) {
  const rows = (body.events ?? []).slice(-HISTORY_LIMIT).reverse();
  if (rows.length === 0) {
    return '<p class="empty">Nothing has happened on this channel in the last 12h.</p>';
  }
  return '<div class="scroll"><table class="recent"><tbody>' +
    rows.map((e) => `<tr><td>${stamp(e.at)}</td><td class="kind">${escape(e.kind)}</td><td>${escape(e.text)}</td></tr>`).join('') +
    '</tbody></table></div>';
}
