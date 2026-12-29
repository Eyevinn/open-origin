// The overview and the header's switcher over /api/streams bodies the Go
// tests record (internal/monitor/testdata), so a change to the body's shape
// that the Go goldens take up is a change this test reads (dev-1550's visual spec
// §3, §11). Run by `make console-check`.
import { test } from 'node:test';
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { cards, clock, fleet, keep, menu, recall, render } from './overview.js';

const recorded = (path) =>
  JSON.parse(readFileSync(new URL(`../../testdata/${path}`, import.meta.url), 'utf8'));

const twoLive = recorded('TestStreamsReturnsTheChannelSnapshotAsJSON/two-channels.golden');
const failedAndRejected = recorded('TestStreamsReportsAChannelThatIsNotRunning/one-failed-one-rejected.golden');
const liveAndRejected = recorded('TestStreamsNamesEveryDeclaredInputAndWhatItIsOn/declared-inputs.golden');
const programmes = recorded('TestStreamsCarriesServiceAndProgrammeInformation/service-and-programme.golden');

const cardsOf = (html) => html.match(/<li class="card[^"]*">.*?<\/li>/g) ?? [];

test('one card per channel: thumbnail, id, state pill and now, and no last segment or restarts', () => {
  const drawn = cardsOf(render(twoLive));
  assert.equal(drawn.length, 2);
  assert.match(drawn[0], /<img src="\/preview\.jpg\?channel=ch-a&amp;at=2026-08-14T11%3A00%3A00Z"/);
  assert.match(drawn[0], /<h2>ch-a<\/h2><span class="pill sm"><b class="state">LIVE<\/b><\/span><\/div><dl><dt>Now<\/dt><dd class="programme">—<\/dd><\/dl>/);
  assert.doesNotMatch(drawn.join(''), /Last segment|Restarts|class="age"|class="restarts"/);
});

test('a refused channel names its lifecycle after its pill', () => {
  const byID = Object.fromEntries(cardsOf(render(failedAndRejected)).map((c) => [c.match(/<h2>(.*?)<\/h2>/)[1], c]));
  assert.match(byID['ch-y'], /<b class="state">STOPPED<\/b><\/span> <span class="lifecycle">failed<\/span>/);
  assert.match(byID['ch-z'], /<b class="state">STOPPED<\/b><\/span> <span class="lifecycle">rejected<\/span>/);
  assert.match(byID['ch-a'], /^<li class="card state-filler apart">.*<b class="state">FILLER<\/b><\/span><\/div>/);
});

test('the programme now is on the card', () => {
  assert.match(render(programmes), /<h2>ch-scheduled<\/h2>.*?<dd class="programme">Nyheterna<\/dd>/);
});

test('a channel that is not LIVE stands apart: first, and marked', () => {
  // /api/streams lists ch-a (LIVE) before ch-z (STOPPED, rejected).
  assert.deepEqual(liveAndRejected.channels.map((c) => c.id), ['ch-a', 'ch-z']);
  assert.deepEqual(cards(liveAndRejected).map((c) => [c.id, c.apart]), [['ch-z', true], ['ch-a', false]]);
  const drawn = cardsOf(render(liveAndRejected));
  assert.match(drawn[0], /^<li class="card state-stopped apart">/);
  assert.match(drawn[1], /^<li class="card state-live">/);
  // Among channels that are all apart, the order is by id, whatever the body's.
  const reversed = { channels: [...failedAndRejected.channels].reverse() };
  assert.deepEqual(cards(reversed).map((c) => c.id), ['ch-a', 'ch-y', 'ch-z']);
});

test('the fleet line counts every channel and every state, a zero one muted, and says the node\'s instant', () => {
  const line = fleet(failedAndRejected);
  assert.match(line, /^<b>3 channels<\/b>/);
  assert.deepEqual([...line.matchAll(/<span class="count state-(\w+)( zero)?"><span class="dot"><\/span>(\d+) (\w+)<\/span>/g)]
    .map(([, cls, zero, n, state]) => [cls, Boolean(zero), Number(n), state]),
  [['live', true, 0, 'LIVE'], ['degraded', true, 0, 'DEGRADED'], ['filler', false, 1, 'FILLER'], ['stopped', false, 2, 'STOPPED']]);
  assert.match(fleet(twoLive), /<b>2 channels<\/b><span class="count state-live"><span class="dot"><\/span>2 LIVE<\/span>/);
  assert.match(fleet(twoLive), /<span class="muted at">node 11:00:00Z · refreshed every 5s<\/span>$/);
  assert.match(fleet({ channels: [] }), /^<b>0 channels<\/b>/);
});

test('the switcher lists all channels, then each in the cards\' order with its state, the current one marked', () => {
  const html = menu(liveAndRejected, 'ch-a');
  assert.match(html, /^<div class="menu" role="listbox"><a href="#\/" role="option"><span class="muted">All channels<\/span><span class="st muted">2<\/span><\/a><hr>/);
  assert.deepEqual([...html.matchAll(/<a href="#\/channel\/([^"]+)" role="option" class="state-(\w+)"( aria-current="true")?>.*?<span class="st">(\w+)<\/span><\/a>/g)]
    .map(([, id, cls, current, state]) => [id, cls, Boolean(current), state]),
  [['ch-z', 'stopped', false, 'STOPPED'], ['ch-a', 'live', true, 'LIVE']]);
  assert.match(menu(liveAndRejected, null), /<a href="#\/" role="option" aria-current="true">/);
});

test('an id is text, never markup', () => {
  const body = { channels: [{ id: '<b>x</b>', state: 'LIVE', lifecycle: 'running', restarts: 0 }] };
  assert.doesNotMatch(render(body) + menu(body, null), /<b>x/);
  assert.match(render(body), /<h2>&#60;b&#62;x&#60;\/b&#62;<\/h2>/);
});

test('a node with no channels says so', () => {
  assert.match(render({ channels: [] }), /This node runs no channels/);
});

test('the clock is UTC with Z', () => {
  assert.equal(clock('2026-08-14T11:01:35.250Z'), '11:01:35Z');
  assert.equal(clock('2026-08-14T11:01:35Z', true), '11:01Z');
  assert.equal(clock(undefined), '—');
});

test('a preference that cannot be read is its default, and one that cannot be written is dropped', () => {
  // Node's own localStorage is replaced by property, so its getter (which
  // warns without --localstorage-file) is never read.
  const saved = Object.getOwnPropertyDescriptor(globalThis, 'localStorage');
  const use = (value) => Object.defineProperty(globalThis, 'localStorage', { value, configurable: true, writable: true });
  try {
    use({ getItem: () => { throw new Error('blocked'); }, setItem: () => { throw new Error('blocked'); } });
    assert.equal(recall('console.span', 900), 900);
    assert.doesNotThrow(() => keep('console.span', 60));
    const store = new Map();
    use({ getItem: (k) => store.get(k) ?? null, setItem: (k, v) => store.set(k, v) });
    assert.equal(recall('console.zoom', 6), 6);
    keep('console.zoom', 1);
    assert.equal(recall('console.zoom', 6), 1);
    // A stored value the allowed list does not hold is stale: the default.
    assert.equal(recall('console.zoom', 6, [1, 6]), 1);
    keep('console.zoom', 3);
    assert.equal(recall('console.zoom', 6, [1, 6]), 6);
    assert.equal(recall('console.zoom', 6), 3);
  } finally {
    if (saved) Object.defineProperty(globalThis, 'localStorage', saved);
    else delete globalThis.localStorage;
  }
});
