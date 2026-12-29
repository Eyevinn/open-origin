// The configuration editor (edit.js, dev-1512, the drawer of dev-1550's visual spec
// §10) over a fake fetch: it loads a channel and its template with their
// ETags and what their expression fields evaluate to (dev-1547), saves through
// PUT with If-Match, and a refusal shows the transaction's own reason and
// keeps the operator's edit. The bodies are the shapes internal/monitor
// answers (handler.go getDeclared and writeTransaction, transaction.go
// TransactionResult, and the evaluated route of dev-1553). Run by
// `make console-check`.
import { test } from 'node:test';
import assert from 'node:assert/strict';
import { editor, evaluated, evaluations, held, load, mount, outcome, read, save, unsaved } from './edit.js';

const CHANNEL = 'template: "fast"\nwindow:   "60s"\n';
const TEMPLATE = 'heartbeatInterval: "1h"\n';

// node is a fake fetch over a table of answers by method and path, which
// records every call it is given.
function node(answers) {
  const calls = [];
  const fetch = async (url, init = {}) => {
    const method = init.method ?? 'GET';
    calls.push({ method, url, ifMatch: init.headers?.['If-Match'], body: init.body });
    const [status, body, tag] = answers[`${method} ${url}`] ?? [404, 'no such route'];
    return new Response(typeof body === 'string' ? body : JSON.stringify(body),
      { status, headers: { ...(tag ? { ETag: tag } : {}), Date: 'Fri, 14 Aug 2026 11:02:07 GMT' } });
  };
  return { fetch, calls };
}

const config = (extra = {}) => ({ generation: 1, effective: { channels: { news: { template: 'fast' }, sports: {} } }, ...extra });

// The evaluated route's answer for a window written as an expression.
const EVALUATED = { fields: [{ path: 'window', value: '"1800s"', expression: '"\\(_windowSeconds)s"' }] };

test('it loads a channel and the template it names, each with its ETag and its evaluated fields', async () => {
  const { fetch, calls } = node({
    'GET /api/config': [200, config(), '"g1"'],
    'GET /api/config/channels/news': [200, CHANNEL, '"g1"'],
    'GET /api/config/templates/fast': [200, TEMPLATE, '"g1"'],
    'GET /api/config/channels/news/evaluated': [200, EVALUATED],
    'GET /api/config/templates/fast/evaluated': [200, { fields: [] }],
  });
  const { members } = await load(fetch, 'news');
  assert.deepEqual(members, [
    { section: 'channels', id: 'news', tag: '"g1"', text: CHANNEL, evaluated: EVALUATED },
    { section: 'templates', id: 'fast', tag: '"g1"', text: TEMPLATE, evaluated: { fields: [] } },
  ]);
  assert.deepEqual(calls.map((c) => c.url), ['/api/config', '/api/config/channels/news', '/api/config/templates/fast',
    '/api/config/channels/news/evaluated', '/api/config/templates/fast/evaluated']);
  const drawn = editor(members[0]);
  assert.match(drawn, /^<h3>channel <code>news<\/code> <span class="muted etag">ETag &#34;g1&#34;<\/span><\/h3><textarea class="channels" [^>]*>template: &#34;fast&#34;\nwindow: {3}&#34;60s&#34;\n<\/textarea>/);
  assert.match(drawn, /data-action="save">Save<\/button><button type="button" class="btn" data-action="discard">Discard changes<\/button><span class="spacer"><\/span><button type="button" class="btn danger" data-action="delete">Delete…<\/button>/);
  assert.match(drawn, /<div class="evals"><p class="muted">Evaluates to — as the node runs it now<\/p><div class="eval"><span class="path">window<\/span><span class="to">&#34;1800s&#34; <span class="muted">← &#34;\\\(_windowSeconds\)s&#34;<\/span><\/span><\/div><\/div>/);
  assert.match(editor(members[1]), /<div class="evals"><p class="muted">No field here is an expression\.<\/p><\/div>/);
});

test('a member declared whole as an expression folds the whole effective member under it', () => {
  const html = evaluations({ fields: [{ path: '', value: '{"window":"60s","segmentDuration":"2s"}', expression: '_base & {window: "60s"}' }] });
  assert.match(html, /<details class="eval whole"><summary>the whole member <span class="muted">← _base &#38; \{window: &#34;60s&#34;\}<\/span><\/summary><pre>\{\n {2}&#34;window&#34;: &#34;60s&#34;,\n {2}&#34;segmentDuration&#34;: &#34;2s&#34;\n\}<\/pre><\/details>/);
});

test('evaluated values the node will not give are a sentence, and none read draws nothing', async () => {
  const { fetch } = node({ 'GET /api/config/channels/news/evaluated': [404, { refusal: 'no such member' }] });
  const answer = await evaluated(fetch, { section: 'channels', id: 'news' });
  assert.deepEqual(answer, { error: 'no such member' });
  assert.equal(evaluations(answer), '<p class="muted">The evaluated values could not be read: no such member</p>');
  assert.equal(evaluations(undefined), '');
});

test('a channel that names no template loads alone', async () => {
  const { fetch } = node({
    'GET /api/config': [200, config(), '"g1"'],
    'GET /api/config/channels/sports': [200, 'heartbeatInterval: "1h"\n', '"g1"'],
  });
  const { members } = await load(fetch, 'sports');
  assert.deepEqual(members.map((m) => m.section), ['channels']);
});

test('save is a PUT of the typed text with the tag it was read with as If-Match', async () => {
  const { fetch, calls } = node({
    'PUT /api/config/channels/news': [200, { generation: 2, plan: [{ channel: 'news', action: 'update' }] }, '"g2"'],
  });
  const typed = 'template: "fast"\nwindow:   "120s"\n';
  const { member, outcome: answered } = await save(fetch, { section: 'channels', id: 'news', tag: '"g1"', text: CHANNEL }, typed);
  assert.deepEqual(calls, [{ method: 'PUT', url: '/api/config/channels/news', ifMatch: '"g1"', body: typed }]);
  assert.equal(member.tag, '"g2"');
  assert.equal(outcome(answered), '<p class="saved">Saved: applied as generation 2 at 11:02:07Z</p>');
});

test('a stale ETag shows the transaction\'s reason and what the node holds now, and keeps the edit', async () => {
  // transaction.go checkIfMatch's sentence for a stale tag.
  const refusal = 'the If-Match this request carried is not this node\'s current entity tag; ' +
    'it is at generation 2, whose tag is on this response — GET /api/config and retry';
  const { fetch, calls } = node({
    'PUT /api/config/channels/news': [412, { generation: 2, refusal }, '"g2"'],
    'GET /api/config/channels/news': [200, 'template: "fast"\nwindow:   "90s"\n', '"g2"'],
  });
  const typed = 'template: "fast"\nwindow:   "120s"\n';
  const { member, outcome: answered } = await save(fetch, { section: 'channels', id: 'news', tag: '"g1"', text: CHANNEL }, typed);
  assert.equal(member.text, typed, 'the refusal cost the operator their edit');
  assert.equal(member.tag, '"g2"', 'the next save is pinned to the tag the refusal carried');
  assert.deepEqual(calls.map((c) => `${c.method} ${c.url}`), ['PUT /api/config/channels/news', 'GET /api/config/channels/news']);
  const html = outcome(answered);
  assert.match(html, /<b>Refused 412:<\/b> the If-Match this request carried is not this node&#39;s current entity tag; it is at generation 2, whose tag is on this response — GET \/api\/config and retry<\/p>/);
  assert.match(html, /<details open><summary>what this node holds now<\/summary><pre>template: &#34;fast&#34;\nwindow: {3}&#34;90s&#34;\n<\/pre><\/details>/);
});

test('an invalid document shows each field the loader named, and keeps the edit', async () => {
  const errors = [{ path: 'channels.news.window', msg: 'invalid duration "soon"' }, { path: '', msg: 'expected \'}\'' }];
  const { fetch, calls } = node({ 'PUT /api/config/channels/news': [422, { generation: 1, errors }, '"g1"'] });
  const typed = 'template: "fast"\nwindow: "soon"\n';
  const { member, outcome: answered } = await save(fetch, { section: 'channels', id: 'news', tag: '"g1"', text: CHANNEL }, typed);
  assert.equal(member.text, typed);
  assert.equal(calls.length, 1, 'a document that did not validate moved nothing, so nothing is read back');
  const html = outcome(answered);
  assert.match(html, /<b>Refused 422:<\/b> <\/p><table class="errors"><thead><tr><th>field<\/th><th>error<\/th>/);
  assert.match(html, /<tr><td><code>channels\.news\.window<\/code><\/td><td>invalid duration &#34;soon&#34;<\/td><\/tr>/);
  assert.match(html, /<tr><td><code>—<\/code><\/td><td>expected &#39;}&#39;<\/td><\/tr>/);
  assert.doesNotMatch(html, /what this node holds now/);
});

test('delete is a DELETE with If-Match and no body', async () => {
  const { fetch, calls } = node({ 'DELETE /api/config/templates/fast': [200, { generation: 2 }, '"g2"'] });
  await save(fetch, { section: 'templates', id: 'fast', tag: '"g1"', text: TEMPLATE }, null);
  assert.deepEqual(calls, [{ method: 'DELETE', url: '/api/config/templates/fast', ifMatch: '"g1"', body: undefined }]);
});

test('a member there is nothing to edit is its sentence and no textarea', async () => {
  const sentence = '/etc/open-origin.cue does not declare channels.flagged, so there is nothing here to edit';
  const { fetch } = node({ 'GET /api/config/channels/flagged': [404, { generation: 1, refusal: sentence }, '"g1"'] });
  const member = await read(fetch, 'channels', 'flagged');
  const html = editor(member);
  assert.doesNotMatch(html, /<textarea|<button/);
  assert.match(html, /<p class="empty">\/etc\/open-origin\.cue does not declare channels\.flagged/);
});

test('the banner holds the running generation\'s warnings and restart-only fields, and is empty without', () => {
  const banner = held(config({
    warnings: [{ path: 'node.segdirQuota', msg: 'the quota is short of the window' }],
    takes_effect_on_restart: ['listeners.srt.passphraseRef'],
  }));
  assert.match(banner, /^<section class="banner warnings"><p class="explain"><b>The running generation was applied with warnings\.<\/b>/);
  assert.match(banner, /<tr><td><code>node\.segdirQuota<\/code><\/td><td>the quota is short of the window<\/td><\/tr>/);
  assert.match(banner, /<tr><td><code>listeners\.srt\.passphraseRef<\/code><\/td><td>takes effect on restart: /);
  assert.equal(held(config()), '');
});

test('an id and a text carrying markup render inert', () => {
  const html = editor({ section: 'channels', id: '<b>x</b>', tag: '"g1"', text: '</textarea><script>alert(1)</script>' });
  assert.doesNotMatch(html, /<script>|<b>x/);
  assert.match(html, /&#60;\/textarea&#62;&#60;script&#62;/);
});

test('a save keeps what was typed into the other member and not saved, and nothing else', () => {
  const drawn = [
    { section: 'channels', id: 'news', tag: '"g1"', text: CHANNEL },
    { section: 'templates', id: 'fast', tag: '"g1"', text: TEMPLATE },
    { section: 'channels', id: 'flagged', tag: '"g1"', refused: { status: 404 } },
  ];
  const typed = 'heartbeatInterval: "2h"\n';
  // The channel (index 0) was saved; the template was edited and not saved.
  assert.deepEqual([...unsaved(drawn, ['window: "120s"\n', typed, undefined], 0)], [['templates/fast', typed]]);
  // A member left as the node answered it is drawn from the node's new text.
  assert.equal(unsaved(drawn, [CHANNEL, TEMPLATE, undefined], 0).size, 0);
  // Nothing drawn yet (the first load) keeps nothing.
  assert.equal(unsaved([], [], undefined).size, 0);
});

// deleteChannel mounts the drawer on a fake of the one part of the DOM it
// touches (the area its members are drawn into, each with its textarea and
// buttons), answers confirm with confirmed, clicks the channel's Delete…, and
// reports what was asked and what the node was sent.
async function deleteChannel(confirmed) {
  const { fetch, calls } = node({
    'GET /api/config': [200, config(), '"g1"'],
    'GET /api/config/channels/news': [200, CHANNEL, '"g1"'],
    'GET /api/config/templates/fast': [200, TEMPLATE, '"g1"'],
    'GET /api/config/channels/news/evaluated': [200, { fields: [] }],
    'GET /api/config/templates/fast/evaluated': [200, { fields: [] }],
    'DELETE /api/config/channels/news': [200, { generation: 2 }, '"g2"'],
  });
  const buttons = [];
  const area = { children: [], set innerHTML(html) {
    this.children = html.split('<div class="member">').slice(1).map((block) => {
      const own = [...block.matchAll(/data-action="(\w+)"/g)].map(([, action]) => ({ dataset: { action }, addEventListener(_, click) { this.click = click; } }));
      buttons.push(...own);
      return { querySelector: (sel) => (sel === 'textarea' ? { value: '' } : { hidden: true }), querySelectorAll: () => own };
    });
  } };
  const element = { set innerHTML(_) {}, querySelector: (sel) => (sel === '.edit' ? area : { addEventListener() {} }) };
  const saved = { fetch: globalThis.fetch, confirm: globalThis.confirm, location: globalThis.location };
  const asked = [];
  Object.assign(globalThis, { fetch, location: { hash: '#/channel/news/edit' }, confirm: (question) => (asked.push(question), confirmed) });
  const unmount = mount(element, 'news');
  try {
    for (let i = 0; i < 50 && !buttons.length; i++) await new Promise((resolve) => setImmediate(resolve));
    await buttons.find((button) => button.dataset.action === 'delete').click();
    return { asked, hash: globalThis.location.hash, sent: calls.filter((c) => c.method === 'DELETE') };
  } finally {
    unmount();
    for (const [name, value] of Object.entries(saved)) value === undefined ? delete globalThis[name] : (globalThis[name] = value);
  }
}

test('Delete… asks first, and a refusal sends nothing', async () => {
  const refused = await deleteChannel(false);
  assert.deepEqual(refused.asked, ['Delete channel news from this node\'s configuration?']);
  assert.deepEqual(refused.sent, [], 'a misclick deleted a channel off a running node');
  assert.equal(refused.hash, '#/channel/news/edit');
  // The same click, confirmed: the DELETE goes with the tag the channel was read with, and the page leaves its editor.
  const confirmed = await deleteChannel(true);
  assert.deepEqual(confirmed.sent.map((c) => [c.url, c.ifMatch]), [['/api/config/channels/news', '"g1"']]);
  assert.equal(confirmed.hash, '#/');
});
