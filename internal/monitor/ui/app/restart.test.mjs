// The header's Restart button (MON-3: "the console offers Restart through
// POST /api/node/restart"), pressed in app.js itself under Node: a stub of the
// few things app.js reaches for at load (document, location, timers), a fetch
// and confirm that record, and the click handler app.js registered on #restart.
// What the node needs from it is the route, POST, and a JSON body: it answers
// 415 to anything else and never restarts (#2222). Run by `make console-check`.
import { test, before, beforeEach } from 'node:test';
import assert from 'node:assert/strict';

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
let alerts;
let confirmed;
let restartAnswer;

before(async () => {
  globalThis.document = { addEventListener() {}, getElementById: (id) => { if (!elements.has(id)) elements.set(id, element()); return elements.get(id); } };
  globalThis.location = { hash: '#/', reload() {} };
  globalThis.history = { replaceState() {} };
  globalThis.addEventListener = () => {};
  globalThis.setInterval = () => 0;
  globalThis.confirm = () => { events.push('confirm'); return confirmed; };
  globalThis.alert = (message) => alerts.push(message);
  globalThis.fetch = async (url, init = {}) => {
    calls.push({ url, init });
    if (init.method === undefined || init.method === 'GET') throw new TypeError('offline');
    events.push(`fetch ${init.method}`);
    return new Response(restartAnswer.body, { status: restartAnswer.status });
  };
  calls = []; events = [];
  await import('./app.js');
});

beforeEach(() => {
  calls = []; events = []; alerts = [];
  confirmed = true;
  restartAnswer = { status: 202, body: '{}' };
});

const click = () => elements.get('restart').listeners.click();
const writes = () => calls.filter((call) => (call.init.method ?? 'GET') !== 'GET');

test('an answer other than 202 is shown with its status and text, and the banner does not change', async () => {
  restartAnswer = { status: 415, body: 'wrong media type' };
  const banner = elements.get('down').innerHTML;
  await click();
  assert.equal(alerts.length, 1);
  assert.match(alerts[0], /415 wrong media type/);
  assert.equal(elements.get('down').innerHTML, banner);
});

test('a no to the confirm sends nothing', async () => {
  confirmed = false;
  await click();
  assert.deepEqual(events, ['confirm']);
  assert.deepEqual(writes(), []);
});

// app.js keeps `restarting` for the life of the module, so the test that leaves the
// banner up goes last: the ones before it can see it was not raised.
test('Restart asks to confirm, then POSTs /api/node/restart as application/json', async () => {
  await click();
  assert.deepEqual(events, ['confirm', 'fetch POST']);
  assert.equal(writes().length, 1);
  const [{ url, init }] = writes();
  assert.equal(url, '/api/node/restart');
  assert.equal(init.method, 'POST');
  assert.equal(new Headers(init.headers).get('Content-Type'), 'application/json');
  assert.match(elements.get('down').innerHTML, /Restarting/);
  assert.deepEqual(alerts, []);
});
