// The header's Restart button (MON-3: "the console offers Restart through
// POST /api/node/restart"), pressed in app.js itself under Node: a stub of the
// few things app.js reaches for at load (document, location, timers), a fetch
// that answers /api/streams with what a test sets and records every call, a
// confirm that records its text, and the click handler app.js registered on
// #restart. A press starts serve --takeover (#2398): the confirm names the
// channels whose carrying input's sender reconnects (#2471), a 202 shows
// "Taking over" until node.pid changes and the page reloads, and a refusal
// shows its reason while the page polls on. The route wants a JSON body: it answers 415 to anything else and
// never restarts (#2222). Run by `make console-check`.
import { test, before, beforeEach } from 'node:test';
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';

const elements = new Map();
// An element that takes any read app.js makes of one: a child per selector,
// the handlers it was given, and an innerHTML to look at.
function element() {
  const children = new Map();
  const self = {
    innerHTML: '', listeners: {}, classList: { toggle() {} },
    addEventListener(type, handler) { self.listeners[type] = handler; },
    querySelector(selector) {
      if (!children.has(selector)) children.set(selector, element());
      return children.get(selector);
    },
    querySelectorAll: () => [], setAttribute() {}, focus() {}, closest: () => null,
  };
  return self;
}

let calls;     // every fetch, as { url, init }
let events;    // 'confirm' and 'fetch POST' in the order they happened
let asked;     // the confirm's texts
let confirmed;
let restartAnswer;
let streams;   // what GET /api/streams answers; null fails it
let reloads;
const intervals = [];

before(async () => {
  globalThis.document = { addEventListener() {}, getElementById: (id) => { if (!elements.has(id)) elements.set(id, element()); return elements.get(id); } };
  globalThis.location = { hash: '#/', reload() { reloads++; } };
  globalThis.history = { replaceState() {} };
  globalThis.addEventListener = () => {};
  globalThis.setInterval = (fn) => intervals.push(fn);
  // The node panel (trends.js) arms its own refresh once it is handed an answer.
  globalThis.setTimeout = () => 0;
  globalThis.clearTimeout = () => {};
  globalThis.confirm = (text) => { events.push('confirm'); asked.push(text); return confirmed; };
  globalThis.alert = () => { throw new Error('app.js alerted'); };
  globalThis.fetch = async (url, init = {}) => {
    calls.push({ url, init });
    if (init.method === undefined || init.method === 'GET') {
      if (url === '/api/streams' && streams) return new Response(JSON.stringify(streams));
      throw new TypeError('offline');
    }
    events.push(`fetch ${init.method}`);
    return new Response(restartAnswer.body, { status: restartAnswer.status });
  };
  calls = []; events = []; asked = []; reloads = 0; streams = null;
  await import('./app.js');
});

beforeEach(() => {
  calls = []; events = []; asked = []; reloads = 0;
  confirmed = true;
  restartAnswer = { status: 202, body: 'taking over\n' };
});

const click = () => elements.get('restart').listeners.click();
const writes = () => calls.filter((call) => (call.init.method ?? 'GET') !== 'GET');
const banner = () => elements.get('down').innerHTML;
// poll is the first function app.js hands setInterval: the /api/streams poll.
const poll = () => intervals[0]();
const polled = () => calls.filter((call) => call.url === '/api/streams').length;

const node = (pid, restart) => ({ at: '2026-11-26T10:00:00Z', pid, started_at: '2026-11-26T09:00:00Z', restart });
// A channel of no redundant group: every input carries it.
const channel = (id, ...transports) => ({ id, state: 'LIVE', inputs: transports.map((transport, i) => ({ name: `in${i}`, transport, carrying: true })) });
// A udp channel with an SRT standby, carried by the leg named (#2471).
const udpWithSRTStandby = (id, carrier) => ({ id, state: 'LIVE', inputs: [
  { name: 'main', transport: 'udp', carrying: carrier === 'main' },
  { name: 'backup', transport: 'srt', carrying: carrier === 'backup' },
] });

// The page's first good poll is in this test, so it goes first.
// The button's title says what a press now does (#2398): it starts serve
// --takeover, which takes the node over, and nothing drains.
test("the Restart button's title says it starts serve --takeover, which takes the node over without draining", () => {
  const html = readFileSync(new URL('./index.html', import.meta.url), 'utf8');
  const button = html.match(/<button\b[^>]*\bid="restart"[^>]*>/);
  assert.ok(button, 'index.html has no #restart button');
  assert.equal(button[0].match(/\btitle="([^"]*)"/)?.[1],
    'Start serve --takeover from the binary on disk, which takes this node over without draining');
});

test('a refusal from before the page opened is not shown', async () => {
  streams = { node: node(100, { state: 'refused', at: '2026-11-26T09:30:00Z', reason: 'this node is PID 1' }), channels: [] };
  await poll();
  assert.doesNotMatch(banner(), /Restart refused|PID 1/);
  streams = { node: node(100, { state: 'refused', at: '2026-11-26T09:31:00Z', reason: 'this node is PID 1' }), channels: [] };
  await poll();
  assert.match(banner(), /Restart refused<\/b>: this node is PID 1/, "another tab's press, after the page opened, is shown");
});

test('the confirm names the channels carried by SRT, RTMP and CMAF ingest, and none by udp, rtp or hls-pull', async () => {
  streams = {
    node: node(100),
    channels: [
      channel('on-srt', 'srt'), channel('on-udp', 'udp'), channel('on-rtp', 'rtp'),
      channel('on-hls', 'hls-pull'), channel('on-rtmp', 'ertmp'), channel('on-cmaf', 'cmaf-ingest'),
      udpWithSRTStandby('udp-on-its-active', 'main'), udpWithSRTStandby('udp-on-its-srt-standby', 'backup'),
      channel('no-inputs'),
    ],
  };
  await poll();
  confirmed = false;
  await click();
  assert.equal(asked.length, 1);
  const names = asked[0].match(/reconnect: (.*)\.$/)[1].split(', ');
  assert.deepEqual(names, ['on-srt', 'on-rtmp', 'on-cmaf', 'udp-on-its-srt-standby'],
    'a udp channel with an SRT standby is named only while the standby carries it (#2471)');
  assert.deepEqual(writes(), [], 'a no to the confirm sends nothing');
});

test('a channel no input reads carrying for is named as if every input carried it', async () => {
  // A body rendered between a switch's two InputActive reports: both legs false.
  streams = { node: node(100), channels: [udpWithSRTStandby('mid-switch', 'neither'), udpWithSRTStandby('on-udp', 'main')] };
  await poll();
  confirmed = false;
  await click();
  assert.deepEqual(asked[0].match(/reconnect: (.*)\.$/)?.[1].split(', '), ['mid-switch'],
    'the both-false moment names too many channels, never too few (user, 2026-11-27)');
});

test('with no channel on SRT, RTMP or CMAF ingest the confirm names none', async () => {
  streams = { node: node(100), channels: [channel('on-udp', 'udp'), channel('on-hls', 'hls-pull')] };
  await poll();
  confirmed = false;
  await click();
  assert.doesNotMatch(asked[0], /reconnect/);
});

test("the route's refusal is shown with its status and reason, and the page polls the same node on", async () => {
  streams = { node: node(100), channels: [] };
  await poll();
  restartAnswer = { status: 409, body: 'the restart is refused: this node has no node.segdir\n' };
  await click();
  assert.match(banner(), /Restart refused<\/b>: 409 the restart is refused: this node has no node.segdir\. This node runs on/);
  streams = { node: node(100, { state: 'refused', at: '2026-11-26T10:00:01Z', reason: 'the restart is refused: this node has no node.segdir' }), channels: [] };
  const before = polled();
  await poll();
  assert.equal(polled(), before + 1);
  assert.match(banner(), /Restart refused/);
  assert.equal(reloads, 0);
});

test('a refusal after a 202 (node.restart.state "refused") shows its reason, and the page polls the same node on', async () => {
  // The refusal of the press before is node.restart until this press moves it.
  streams = { node: node(100, { state: 'refused', at: '2026-11-26T10:00:01Z', reason: 'an earlier one' }), channels: [] };
  await poll();
  await click();
  assert.match(banner(), /Taking over/);
  assert.doesNotMatch(banner(), /earlier/);
  streams = { node: node(100, { state: 'taking-over', at: '2026-11-26T10:00:05Z' }), channels: [] };
  await poll();
  assert.match(banner(), /Taking over/);
  streams = { node: node(100, { state: 'refused', at: '2026-11-26T10:00:09Z', reason: 'the taker exited with status 1' }), channels: [] };
  await poll();
  assert.match(banner(), /Restart refused<\/b>: the taker exited with status 1 \(at 10:00:09Z\)\. This node runs on/);
  const before = polled();
  await poll();
  assert.equal(polled(), before + 1);
  assert.match(banner(), /the taker exited with status 1/);
  assert.equal(reloads, 0);
});

test('a node that stops answering is said over a refusal', async () => {
  streams = { node: node(100, { state: 'refused', at: '2026-11-26T10:00:09Z', reason: 'the taker exited with status 1' }), channels: [] };
  await poll();
  assert.match(banner(), /Restart refused/);
  streams = null;
  await poll();
  assert.match(banner(), /The node did not answer \/api\/streams/);
  assert.doesNotMatch(banner(), /Restart refused/);
});

// app.js keeps the pid it last saw for the life of the module, so the test
// that moves it goes last.
test('Restart POSTs /api/node/restart as JSON; after the 202 the page reloads when node.pid changes, and not before', async () => {
  streams = { node: node(100), channels: [] };
  await poll();
  await click();
  assert.deepEqual(events, ['confirm', 'fetch POST']);
  assert.equal(writes().length, 1);
  const [{ url, init }] = writes();
  assert.equal(url, '/api/node/restart');
  assert.equal(init.method, 'POST');
  assert.equal(new Headers(init.headers).get('Content-Type'), 'application/json');
  assert.match(banner(), /Taking over/);
  streams = { node: node(100, { state: 'taking-over', at: '2026-11-26T10:01:00Z' }), channels: [] };
  await poll();
  streams = null; // the hand-off may miss a poll
  await poll();
  assert.equal(reloads, 0);
  assert.match(banner(), /Taking over/);
  streams = { node: node(200), channels: [] };
  await poll();
  assert.equal(reloads, 1);
});
