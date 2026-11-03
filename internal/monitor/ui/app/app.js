// app.js is the console's router and its header. The view is the location's
// hash, so every view is one page load from the binary and no route on the
// server knows it:
//
//   #/              the overview: fleet line, node panel and cards (overview.js)
//   #/channel/{id}  one channel's page (channel.js)
//   #/edit/{id}     the same page with the editor's drawer open (edit.js)
//
// Moving between #/channel/{id} and #/edit/{id} only opens or closes the
// drawer: the page is not remounted, so its player keeps playing (#1550).
//
// The router polls /api/streams for every view and hands each answer to the
// mounted view's update, which answers its part of the header. It is the
// console's one read of /api/streams: every panel takes the node's instant
// from the answer it is handed (NFR-5). When the poll fails, the banner says
// so and the view draws what it last had, dimmed.
// Above every view is also the banner of what the running generation was
// applied with (edit.js held, #671, #775), polled from GET /api/config.
import { fleet, render, menu, clock, escape, REFRESH_MS } from './overview.js';
import { mount as channel } from './channel.js';
import { held } from './edit.js';
import { mountNode } from './trends.js';

const top = document.getElementById('top');
const view = document.getElementById('view');
const down = document.getElementById('down');
const banner = document.getElementById('held');

let body = null;
let error = null;
let current = null;
let shown = location.hash;
let menuOpen = false;

function overview(element) {
  element.innerHTML = '<div class="fleet"></div><div class="ov"><section class="panel node" data-slot="node"></section></div>' +
    '<div class="cards-slot"></div>';
  const node = mountNode(element.querySelector('[data-slot="node"]'));
  const unmount = () => node();
  unmount.update = (answer, failed) => {
    if (answer) {
      node.update(answer);
      element.querySelector('.fleet').innerHTML = fleet(answer);
      element.querySelector('.cards-slot').innerHTML = render(answer);
    }
    element.querySelector('.cards-slot').classList.toggle('stale', !!failed);
    return `<span class="spacer"></span><span class="muted at">node ${clock(answer?.node?.at)}</span>`;
  };
  return unmount;
}

function parse(hash) {
  const match = hash.match(/^#\/(channel|edit)\/(.+)$/);
  return match ? { id: decodeURIComponent(match[2]), drawer: match[1] === 'edit' } : { id: null, drawer: false };
}

function route() {
  const next = parse(location.hash);
  // Leaving the open drawer with text not saved asks first; a no puts the
  // address back without moving.
  if (current?.drawer && !(next.drawer && next.id === current.id) && current.unmount.dirty() &&
    !confirm(`Discard unsaved changes to ${current.id}?`)) {
    history.replaceState(null, '', shown);
    return;
  }
  shown = location.hash;
  menuOpen = false;
  if (!current || next.id === null || next.id !== current.id) {
    current?.unmount();
    current = { id: next.id, drawer: false, unmount: next.id === null ? overview(view) : channel(view, next.id) };
  }
  if (next.id !== null && next.drawer !== current.drawer) {
    current.unmount.drawer(next.drawer);
    current.drawer = next.drawer;
  }
  draw();
}

// draw is the header: the wordmark, the switcher (left alone while its list
// is open, so a poll does not move the operator's focus), and the view's part.
function draw() {
  const head = current.unmount.update(body, error);
  const channel = body?.channels?.find((c) => c.id === current.id);
  if (!menuOpen) {
    const button = current.id === null
      ? 'All channels'
      : `<span class="dot"></span>${escape(current.id)}`;
    top.querySelector('.switcher').innerHTML =
      `<button type="button" class="state-${escape((channel?.state ?? 'stopped').toLowerCase())}" aria-haspopup="listbox" aria-expanded="false">${button}</button>` +
      menu(body ?? {}, current.id);
  }
  top.querySelector('.head').innerHTML = head;
  down.innerHTML = error
    ? `<div class="banner err"><b>The node did not answer /api/streams</b>: ${escape(error)}. ` +
      `Showing what it said at ${clock(body?.node?.at)}; asking again every ${REFRESH_MS / 1000}s.</div>`
    : '';
}

async function poll() {
  try {
    const response = await fetch('/api/streams', { cache: 'no-store' });
    if (!response.ok) throw new Error(`/api/streams answered ${response.status}`);
    body = await response.json();
    error = null;
  } catch (err) {
    error = err.message;
  }
  draw();
}

// The switcher (§3): Enter, Space or ArrowDown opens it, the arrows move,
// Enter goes, Esc or a click outside closes it.
function openMenu(on) {
  menuOpen = on;
  const switcher = top.querySelector('.switcher');
  switcher.classList.toggle('open', on);
  switcher.querySelector('button').setAttribute('aria-expanded', String(on));
  if (on) (switcher.querySelector('.menu [aria-current]') ?? switcher.querySelector('.menu a')).focus();
}

top.addEventListener('click', (event) => {
  if (event.target.closest('.switcher > button')) openMenu(!menuOpen);
  else if (event.target.closest('.menu a')) openMenu(false);
  if (event.target.closest('[data-edit]')) {
    location.hash = `#/${current.drawer ? 'channel' : 'edit'}/${encodeURIComponent(current.id)}`;
  }
});
document.addEventListener('click', (event) => {
  if (menuOpen && !event.target.closest('.switcher')) openMenu(false);
});
document.addEventListener('keydown', (event) => {
  const options = [...top.querySelectorAll('.menu a')];
  if (!menuOpen && event.target.closest?.('.switcher > button') && ['Enter', ' ', 'ArrowDown'].includes(event.key)) {
    event.preventDefault();
    openMenu(true);
  } else if (menuOpen && ['ArrowDown', 'ArrowUp'].includes(event.key)) {
    event.preventDefault();
    const at = options.indexOf(document.activeElement);
    options[(at + (event.key === 'ArrowDown' ? 1 : options.length - 1)) % options.length].focus();
  } else if (event.key === 'Escape' && menuOpen) {
    openMenu(false);
    top.querySelector('.switcher > button').focus();
  } else if (event.key === 'Escape' && current?.drawer) {
    location.hash = `#/channel/${encodeURIComponent(current.id)}`;
  }
});

addEventListener('hashchange', route);
route();
poll();
setInterval(poll, REFRESH_MS);

async function warnings() {
  try {
    const response = await fetch('/api/config', { cache: 'no-store' });
    if (response.ok) banner.innerHTML = held(await response.json());
  } catch {
    // The views say what could not be read; the banner keeps its last.
  }
}
warnings();
setInterval(warnings, REFRESH_MS);
