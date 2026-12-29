// app.js is the console's router and its header. The view is the location's
// hash, so every view is one page load from the binary and no route on the
// server knows it:
//
//   #/              the overview: fleet line, node panel and cards (overview.js)
//   #/channel/{id}  one channel's page (channel.js)
//   #/edit/{id}     the same page with the editor's drawer open (edit.js)
//
// Moving between #/channel/{id} and #/edit/{id} only opens or closes the
// drawer: the page is not remounted, so its player keeps playing (dev-1550).
//
// The router polls /api/streams for every view and hands each answer to the
// mounted view's update, which answers its part of the header. It is the
// console's one read of /api/streams: every panel takes the node's instant
// from the answer it is handed (NFR-5). When the poll fails, the banner says
// so and the view draws what it last had, dimmed.
// Above every view is also the banner of what the running generation was
// applied with (edit.js held, dev-671, dev-775), polled from GET /api/config.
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
// The Restart in the header (user, 2026-11-25, dev-2398): a press starts serve
// --takeover, which takes this node over. pressed is null, or this page's
// press: the node.restart.at it was made over, and the route's own answer when
// that was not a 202. loaded is the node.restart.at of the page's first good
// poll: an outcome from before the page opened is not shown. pid is the serving
// process's: the page reloads when another answers, so the new process's
// console is the one shown.
let pressed = null;
let loaded;
let pid = null;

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
  // node.restart is the last press's outcome; one made before this page's
  // press, or before the page opened, is shown by neither. A node that does
  // not answer is said before a refusal: "runs on" would not be known.
  const last = body?.node?.restart;
  const outcome = last && last.at !== (pressed ? pressed.at : loaded) ? last : null;
  const refused = pressed?.refused ??
    (outcome?.state === 'refused' ? `${outcome.reason} (at ${clock(outcome.at)})` : null);
  down.innerHTML = !refused && (pressed || outcome?.state === 'taking-over')
    ? `<div class="banner"><b>Taking over</b>: serve --takeover is started and takes this node over. ` +
      `This page reloads when the new process answers.</div>`
    : error
      ? `<div class="banner err"><b>The node did not answer /api/streams</b>: ${escape(error)}. ` +
        `Showing what it said at ${clock(body?.node?.at)}; asking again every ${REFRESH_MS / 1000}s.</div>`
      : refused
        ? `<div class="banner err"><b>Restart refused</b>: ${escape(refused)}. This node runs on.</div>`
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
  if (!error && loaded === undefined) loaded = body?.node?.restart?.at ?? null;
  if (!error && body?.node?.pid) {
    if (pid !== null && body.node.pid !== pid) return location.reload();
    pid = body.node.pid;
  }
  draw();
}

// The senders that reconnect after a takeover (ADR-0017): a press is seamless
// for udp, rtp and hls-pull (user, 2026-11-25).
const RECONNECTS = new Set(['srt', 'ertmp', 'cmaf-ingest']);

// restart asks the node to start serve --takeover (POST /api/node/restart),
// naming first the channels whose carrying input's sender reconnects: a udp
// channel on its SRT standby is named, one on its udp active is not (dev-2471).
// A channel no input reads carrying for (a body rendered between a switch's two
// reports) is read as carried by every input, so that moment names too many
// channels and never too few (user, 2026-11-27). The JSON body is what the
// route insists on: no other site can send one to this port.
async function restart() {
  const named = (body?.channels ?? []).filter((c) => {
    const inputs = c.inputs ?? [];
    const none = !inputs.some((i) => i.carrying);
    return inputs.some((i) => (none || i.carrying) && RECONNECTS.has(i.transport));
  }).map((c) => c.id);
  if (!confirm('Restart the node? It starts serve --takeover from the binary on disk, which takes this ' +
    'node over without draining; this process exits once the new one answers.' +
    (named.length ? `\n\nThe SRT, RTMP and CMAF-ingest senders of these channels reconnect: ${named.join(', ')}.` : ''))) return;
  const at = body?.node?.restart?.at;
  const response = await fetch('/api/node/restart', {
    method: 'POST', headers: { 'Content-Type': 'application/json' }, body: '{}',
  });
  pressed = { at, refused: response.status === 202 ? undefined : `${response.status} ${(await response.text()).trim()}` };
  draw();
}
document.getElementById('restart').addEventListener('click', restart);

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
