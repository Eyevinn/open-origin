// overview.js is the console's first view: a fleet line and one card per
// channel of an /api/streams body (operator console FR-1, SC-1; dev-1550's visual
// spec §11), and the header's channel switcher, which lists the channels in the
// cards' order (§3). It is pure, a body in and HTML out, so overview.test.mjs
// runs it under Node with no DOM. It also holds the helpers every module
// shares: short, escape, stamp, read, REFRESH_MS and the per-viewer
// preferences.

const LIVE = 'LIVE';

// REFRESH_MS is the console's cadence, the router's /api/streams poll (app.js),
// the server-rendered page's before it. /preview.jpg serves a request inside
// preview.cadence from its cache, so the thumbnails refetched on each poll
// cost no decode.
export const REFRESH_MS = 5000;

// The four content states, in the order the fleet line counts them.
export const STATES = ['LIVE', 'DEGRADED', 'FILLER', 'STOPPED'];

// cards is what each card shows, in the order they are drawn: a channel that
// is not LIVE first, then by id (lead decision, dev-1507). The switcher lists the
// channels in the same order.
export function cards(body) {
  return (body.channels ?? [])
    .map((channel) => ({
      id: channel.id,
      state: channel.state,
      lifecycle: channel.lifecycle,
      apart: channel.state !== LIVE,
      programme: channel.programme?.now?.title ?? null,
    }))
    .sort((a, b) => (b.apart - a.apart) || (a.id < b.id ? -1 : a.id > b.id ? 1 : 0));
}

// fleet is the line over the cards: how many channels, then every state's
// count, a zero one muted, and the node's own instant on the right.
export function fleet(body) {
  const list = body.channels ?? [];
  const count = (state) => list.filter((c) => c.state === state).length;
  return `<b>${list.length} channel${list.length === 1 ? '' : 's'}</b>` +
    STATES.map((state) => {
      const n = count(state);
      return `<span class="count state-${state.toLowerCase()}${n ? '' : ' zero'}"><span class="dot"></span>${n} ${state}</span>`;
    }).join('') +
    `<span class="muted at">node ${clock(body.node?.at)} · refreshed every ${REFRESH_MS / 1000}s</span>`;
}

// render is the cards. at, the snapshot's instant, is on each thumbnail's URL
// so a poll refetches it rather than reusing the browser's copy.
export function render(body) {
  const list = cards(body);
  if (list.length === 0) {
    return '<p class="note">This node runs no channels.</p>';
  }
  const at = encodeURIComponent(body.node?.at ?? '');
  return `<ul class="cards">${list.map((card) => cardHTML(card, at)).join('')}</ul>`;
}

function cardHTML(card, at) {
  const id = encodeURIComponent(card.id);
  const state = escape(card.state);
  const lifecycle = card.lifecycle === 'running' ? '' : ` <span class="lifecycle">${escape(card.lifecycle)}</span>`;
  return `<li class="card state-${state.toLowerCase()}${card.apart ? ' apart' : ''}">` +
    `<a href="#/channel/${id}">` +
    `<img src="/preview.jpg?channel=${id}&amp;at=${at}" alt="" loading="lazy">` +
    `<div class="cb"><div class="row"><h2>${escape(card.id)}</h2>` +
    `<span class="pill sm"><b class="state">${state}</b></span>${lifecycle}</div>` +
    `<dl><dt>Now</dt><dd class="programme">${card.programme === null ? '—' : escape(card.programme)}</dd></dl>` +
    '</div></a></li>';
}

// menu is the switcher's listbox: "All channels" with the count, then every
// channel in the cards' order with its state, the one shown marked current.
export function menu(body, current) {
  const list = cards(body);
  return '<div class="menu" role="listbox">' +
    `<a href="#/" role="option"${current ? '' : ' aria-current="true"'}><span class="muted">All channels</span><span class="st muted">${list.length}</span></a><hr>` +
    list.map((c) => `<a href="#/channel/${encodeURIComponent(c.id)}" role="option" class="state-${escape(c.state.toLowerCase())}"` +
      `${c.id === current ? ' aria-current="true"' : ''}><span class="dot"></span>${escape(c.id)}<span class="st">${escape(c.state)}</span></a>`).join('') +
    '</div>';
}

// short renders seconds in the shortest useful form, as the server-rendered
// page did before dev-1512.
export function short(seconds) {
  const s = Math.floor(seconds);
  const pad = (n) => String(n).padStart(2, '0');
  if (seconds < 1) return `${Math.floor(seconds * 1000)}ms`;
  if (seconds < 60) return `${seconds.toFixed(1)}s`;
  if (seconds < 3600) return `${Math.floor(s / 60)}m${pad(s % 60)}s`;
  if (seconds < 86400) return `${Math.floor(s / 3600)}h${pad(Math.floor(s / 60) % 60)}m`;
  return `${Math.floor(s / 86400)}d${pad(Math.floor(s / 3600) % 24)}h`;
}

// clock is an instant's time of day in UTC, HH:MM:SSZ, or HH:MMZ with
// minutes, the console's one clock (user decision 16).
export function clock(instant, minutes = false) {
  const at = new Date(instant);
  if (Number.isNaN(at.getTime())) return '—';
  return `${at.toISOString().slice(11, minutes ? 16 : 19)}Z`;
}

// stamp is an instant as the server-rendered page wrote it, to the second.
export function stamp(instant) {
  const at = new Date(instant);
  return Number.isNaN(at.getTime()) ? '—' : at.toISOString().replace('T', ' ').replace(/\.\d+Z$/, 'Z');
}

// read is a GET of a JSON route, whose refusal is an error naming the route.
export async function read(url) {
  const response = await fetch(url, { cache: 'no-store' });
  if (!response.ok) throw new Error(`${url} answered ${response.status}: ${(await response.text()).trim()}`);
  return response.json();
}

export function escape(text) {
  return String(text).replace(/[&<>"']/g, (c) => `&#${c.charCodeAt(0)};`);
}

// recall and keep are the per-viewer preferences (console.protocol,
// console.span, console.zoom, console.sections, console.allTrends,
// console.nodeTrends): localStorage, where a read that throws or finds
// nothing is the default and a write that throws is dropped. With allowed, a
// stored value it does not hold, a stale choice, is the default too.
export function recall(key, fallback, allowed) {
  try {
    const value = JSON.parse(globalThis.localStorage?.getItem(key) ?? 'null') ?? fallback;
    return allowed && !allowed.includes(value) ? fallback : value;
  } catch {
    return fallback;
  }
}

export function keep(key, value) {
  try {
    globalThis.localStorage?.setItem(key, JSON.stringify(value));
  } catch {
    // A private window or blocked storage: the choice lasts this page.
  }
}
