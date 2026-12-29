// The channel page (dev-1550's visual spec §3, §4, §9) over /api/streams and
// events bodies the Go tests record (internal/monitor/testdata) and a schedule
// answer in the shape internal/monitor's schedule route writes (dev-1553): the
// layout, the header's part, and each folded section's summary, flags and
// body, with the facts the server-rendered detail page showed until dev-1512.
// Run by `make console-check`.
import { test } from 'node:test';
import assert from 'node:assert/strict';
import { readFileSync } from 'node:fs';
import { SECTIONS, extrasPaths, headline, layout, programmes, sections, health as chips } from './channel.js';

const read = (path) => readFileSync(new URL(`../../testdata/${path}`, import.meta.url), 'utf8');
const recorded = (path) => JSON.parse(read(path));

// ch-a as /api/streams writes it, snapshot at 11:01:35Z: DEGRADED since
// 11:00:00Z, not ready, two restarts, Rapport now (10:55, 30 min) and
// Sportnytt next (11:25).
const one = recorded('TestStreamsCarriesEveryFactTheChannelPageShows/one-channel.golden');
const notRunning = recorded('TestStreamsReportsAChannelThatIsNotRunning/one-failed-one-rejected.golden');
// The events of [10:59:00Z, 11:00:00Z): Rapport in force, Sportnytt from 10:59:20Z.
const past = recorded('TestTheEventsRouteAnswersTheWindowByDefault/window.golden');
// The schedule route's answer over the 12 h after now: Sportnytt again (the
// events route saw it), then Kulturnyheterna.
const future = {
  from: '2026-08-14T11:00:00Z', to: '2026-08-14T23:00:00Z',
  entries: [
    { title: 'Sportnytt', from: '2026-08-14T10:59:20Z', to: '2026-08-14T11:20:00Z' },
    { title: 'Kulturnyheterna', from: '2026-08-14T11:20:00Z', to: '2026-08-14T12:30:00Z' },
  ],
};
const at = (body, instant) => ({ ...body, node: { ...body.node, at: instant } });

const row = (html, first) => html.match(new RegExp(`<tr[^>]*><td>${first}</td>.*?</tr>`))?.[0] ?? '';

test('the layout: player, timeline, trends, then the four sections folded in order, and the drawer\'s slot', () => {
  const html = layout('ch-a');
  assert.deepEqual([...html.matchAll(/data-slot="(\w+)"/g)].map((m) => m[1]), ['player', 'timeline', 'trends', 'drawer']);
  assert.deepEqual(SECTIONS.map(([key]) => key), ['programme', 'inputs', 'recent', 'details']);
  assert.deepEqual([...html.matchAll(/<details data-key="(\w+)"( open)?><summary><h2>([^<]+)<\/h2>/g)].map((m) => [m[1], Boolean(m[2]), m[3]]),
    [['programme', false, 'Programme and service'], ['inputs', false, 'Inputs and tracks'],
      ['recent', false, 'Recent events'], ['details', false, 'Details']]);
  // No health block and no picture panel (dev-1550).
  assert.doesNotMatch(html, /status|picture/);
  // The open state this viewer left is kept.
  assert.match(layout('ch-a', { recent: true }), /<details data-key="recent" open>/);
  assert.match(layout('ch-a'), /<aside class="panel drawer" data-slot="drawer" hidden><\/aside>/);
});

test('the header: the state pill with its age, readiness and restarts, now and next, and Edit', () => {
  const html = headline(one, 'ch-a', false);
  assert.match(html, /^<span class="pill state-degraded" title="content DEGRADED since 2026-08-14 11:00:00Z"><b>DEGRADED<\/b><span class="sep">·<\/span>1m35s<span class="sep">·<\/span><span class="bad">not ready<\/span><span class="sep">·<\/span>2 restarts<\/span>/);
  assert.match(html, /<span class="nownext"><span><i>Now<\/i>Rapport <span class="muted">10:55–11:25Z<\/span><\/span><span><i>Next<\/i>Sportnytt <span class="muted">11:25Z<\/span><\/span><\/span>/);
  assert.match(html, /<button type="button" class="btn edit" data-edit aria-pressed="false">Edit<\/button>$/);
  assert.match(headline(one, 'ch-a', true), /aria-pressed="true">Close editor<\/button>$/);
  assert.doesNotMatch(html, /class="reason/);

  const failed = headline(notRunning, 'ch-y', false);
  assert.match(failed, /<b>STOPPED<\/b>.*5 restarts<\/span><span class="reason state-stopped" title="hub: pipeline stage panicked in the sink: nil map">/);
  assert.match(failed, /<i>Now<\/i>— <span class="muted">no schedule read<\/span>/);
  assert.match(headline(at({ channels: [{ ...one.channels[0], restarts: 1, healthy: true }] }, '2026-08-14T11:01:35Z'), 'ch-a', false),
    /<span class="sep">·<\/span>ready<span class="sep">·<\/span>1 restart<\/span>/);
});

test('while /api/streams fails the pill is a grey UNKNOWN as of the last answer, and now and next stay', () => {
  assert.match(headline(one, 'ch-a', false, 'Failed to fetch'),
    /^<span class="pill state-stopped"><b>UNKNOWN<\/b><span class="sep">·<\/span><span class="muted">as of 11:01:35Z<\/span><\/span><span class="nownext"><span><i>Now<\/i>Rapport .*<\/span><\/span><button/);
  assert.doesNotMatch(headline(notRunning, 'ch-y', false, 'Failed to fetch'), /class="reason/);
});

test('programme and service: the summary, the schedule read and the service', () => {
  const { programme } = sections(at(one, '2026-08-14T11:00:00Z'), 'ch-a', { past, future });
  assert.equal(programme.sum, 'Now Rapport (10:55–11:25Z) · next Sportnytt · SVT1 HD, service 1010 · schedule read 0ms ago');
  assert.equal(programme.flags, '');
  assert.match(programme.body, /<dl class="kv service"><dt>service id<\/dt><dd>1010<\/dd><dt>name<\/dt><dd>SVT1 HD<\/dd><dt>provider<\/dt><dd>Sveriges Television<\/dd><dt>observed<\/dt><dd>2026-08-14 11:01:33Z \(in 1m33s\)<\/dd><dt>stale<\/dt><dd>no<\/dd><\/dl>/);
  assert.match(programme.body, /<dt>schedule read<\/dt><dd>2026-08-14 11:00:00Z \(0ms ago\)<\/dd><dt>stale<\/dt><dd>no<\/dd>/);
});

// The programmes route's answer at 11:00:00Z (internal/output/programmes.go's
// programmeView) over the timeline the catch-up golden is drawn from, with a
// 60 s window: Rapport began before the floor, so no document is served for
// it; Sportnytt airs; Kulturnyheterna is the schedule's next, which the
// schedule route also answers.
const listed = [
  { id: 'ch-a/2026-08-14T10:58:30Z', title: 'Rapport', from: '2026-08-14T10:58:30Z', to: '2026-08-14T10:59:20Z', state: 'recorded', playable: false },
  { id: 'ch-a/2026-08-14T10:59:20Z', title: 'Sportnytt', from: '2026-08-14T10:59:20Z', to: '2026-08-14T11:20:00Z', state: 'airing', playable: true },
  { id: 'ch-a/2026-08-14T11:20:00Z', title: 'Kulturnyheterna', from: '2026-08-14T11:20:00Z', to: '2026-08-14T12:30:00Z', state: 'next', playable: false },
];
// The catch-up route's answer over that timeline (catchup_test.go).
const health = JSON.parse(read('TestTheCatchUpRouteCountsEachProgrammesSpan/window.golden'));

// drawn is each programme row's class and cells, the Play cell as its button's text.
const drawn = (html) => [...html.matchAll(/<tr class="(\w+)">(.*?)<\/tr>/g)].map(([, cls, cells]) =>
  [cls, ...[...cells.matchAll(/<td[^>]*>(.*?)<\/td>/g)].map(([, cell]) => cell.replace(/<button[^>]*>([^<]*)<\/button>/, '$1'))]);

test('the programme table is the catch-up programmes: status from the programmes and schedule routes, health, and Play on what plays', () => {
  assert.deepEqual(drawn(programmes({ recorded: listed, health, future })), [
    ['outside', 'Rapport', '10:58Z', '10:59Z', '1m', 'outside the window', '—', ''],
    ['airing', 'Sportnytt', '10:59Z', '11:20Z', '21m', 'recording now',
      '<span class="chip c-filler">32s filler</span><span class="chip c-error">17 missing</span>' +
      '<span class="chip c-degraded">1 concealed</span><span class="chip c-degraded">1 re-anchor</span>', '▶ Play'],
    ['planned', 'Kulturnyheterna', '11:20Z', '12:30Z', '1h10m', 'planned', '—', ''],
  ]);
  const html = programmes({ recorded: listed, health, future });
  assert.match(html, /<td class="st" title="Its start is before now − the channel&#39;s window, so the origin serves no document for it.">outside the window<\/td>/);
  assert.match(html, /<th>recording<\/th><th>health<\/th><th><\/th>/);
  assert.match(html, /<button type="button" class="btn play" data-play="2026-08-14T10:59:20Z" aria-pressed="false">▶ Play<\/button>/);
});

test('a recorded programme with nothing on the timeline is clean, and the one playing reads ■ Playing', () => {
  const row = { title: 'Nyheter', from: '2026-08-14T10:59:30Z', to: '2026-08-14T10:59:50Z', state: 'recorded', playable: true };
  const clean = { programmes: [{ ...row, filler_seconds: 0, segments_missing: 0, segments_concealed: 0, reanchors: 0 }] };
  const html = programmes({ recorded: [row], health: clean }, '2026-08-14T10:59:30Z');
  assert.deepEqual(drawn(html), [['recorded', 'Nyheter', '10:59Z', '10:59Z', '0m', 'recorded', '<span class="chip c-live">clean</span>', '■ Playing']]);
  assert.match(html, /data-play="2026-08-14T10:59:30Z" aria-pressed="true">■ Playing/);
  // A fraction of a second of filler is a chip, not clean; two re-anchors are plural.
  assert.equal(chips({ filler_seconds: 0.2, segments_missing: 0, segments_concealed: 0, reanchors: 2 }),
    '<span class="chip c-filler">1s filler</span><span class="chip c-degraded">2 re-anchors</span>');
  // Health not answered reads —.
  assert.deepEqual(drawn(programmes({ recorded: [row] })).map((r) => r[6]), ['—']);
});

test('a stale schedule or SDT is flagged, and a read that failed says so above the table', () => {
  const channel = one.channels[0];
  const stale = { ...one, channels: [{ ...channel, programme: { ...channel.programme, stale: true }, service: { ...channel.service, stale: true } }] };
  const { programme } = sections(stale, 'ch-a', { recordedError: '/origin/channels/ch-a/programmes answered 404', healthError: 'catch-up: this node keeps no timeline' });
  assert.equal(programme.flags, '<span class="flag">schedule stale</span><span class="flag">SDT stale</span>');
  assert.match(programme.body, /<p class="explain">\/origin\/channels\/ch-a\/programmes answered 404<\/p><p class="explain">catch-up: this node keeps no timeline<\/p><p class="empty">No programme is known/);
});

test('inputs and tracks: the summary counts what is receiving and fresh, flags the rest, and keeps both tables', () => {
  const { inputs } = sections(one, 'ch-a');
  assert.equal(inputs.sum, '3 inputs, 1 receiving, 1 not metered · 1 of 3 tracks fresh');
  assert.equal(inputs.flags, '<span class="flag">1 input stale</span><span class="flag bad">2 tracks not producing</span>');
  assert.match(inputs.body, /<th title="Where this input is read from[^"]*">endpoint<\/th><th class="n" title="What arrives on the socket[^"]*">bitrate<\/th>/);
  assert.match(row(inputs.body, 'primary'),
    /<td>srt <span class="badge" title="[^"]+">inherited timeline<\/span><\/td><td><code>srt:\/\/ch-a\/primary<\/code><\/td><td class="n">4\.81 Mbit\/s<\/td><td class="n">1478\/s<\/td><td>1\.0s ago<\/td>/);
  assert.match(row(inputs.body, 'backup'), /^<tr class="stale">.*<td>38\.0s ago <span class="warn" title="The input stopped delivering[^"]*">stale<\/span><\/td>/);
  assert.match(row(inputs.body, 'contribution'), /<td class="n">—<\/td><td class="n">—<\/td><td><span class="never" title="[^"]+">not metered<\/span><\/td>/);
  assert.match(row(inputs.body, 'v1080'), /<span class="yes">yes<\/span><\/td><td class="n">900ms ago<\/td><td class="n">—<\/td>/);
  assert.match(row(inputs.body, 'a-en'), /<span class="no">no<\/span><\/td><td class="n">14\.0s ago<\/td><td class="n">2<\/td>/);
  assert.match(row(inputs.body, 'v360'), /<td class="n"><span class="never">never<\/span><\/td>/);

  const all = { ...one, channels: [{ ...one.channels[0], inputs: [one.channels[0].inputs[2]], tracks: [{ id: 'v1080', producing: true }] }] };
  assert.equal(sections(all, 'ch-a').inputs.sum, '1 input receiving · 1 track fresh');
  assert.equal(sections(all, 'ch-a').inputs.flags, '');
});

test('recent events: how many in 12 h and the newest, then the newest forty, newest first', () => {
  const { recent } = sections(one, 'ch-a', { recent: past });
  const newest = past.events[past.events.length - 1];
  const sentence = newest.text.replace(/[&<>"']/g, (c) => `&#${c.charCodeAt(0)};`);
  assert.equal(recent.sum, `${past.events.length} in the last 12h · newest 10:59:52Z ${sentence}`);
  assert.match(recent.body, /^<div class="scroll"><table class="recent"><tbody><tr><td>2026-08-14 10:59:52Z<\/td><td class="kind">missing<\/td>/);
  assert.equal(sections(one, 'ch-a', { recent: { ...past, events: [] } }).recent.sum, 'nothing in the last 12h');
  // The route left older ones out (?limit=, dev-1636): the count says so.
  assert.equal(sections(one, 'ch-a', { recent: { ...past, truncated: true } }).recent.sum,
    `${past.events.length}+ in the last 12h · newest 10:59:52Z ${sentence}`);
  assert.equal(sections(one, 'ch-a', { recentError: 'Failed to fetch' }).recent.body, '<p class="explain">Failed to fetch</p>');
});

test('the page reads the events route twice: the timeline without concealed, the list its newest 40 (dev-1636)', () => {
  const paths = extrasPaths('ch a', Date.parse('2026-08-14T11:00:00Z'));
  const span = 'from=2026-08-13T23%3A00%3A00.000Z&to=2026-08-14T11%3A00%3A00.000Z';
  assert.equal(paths.past, `/api/channels/ch%20a/events?${span}&exclude=concealed`);
  assert.equal(paths.recent, `/api/channels/ch%20a/events?${span}&limit=40`);
  assert.equal(paths.future, '/api/channels/ch%20a/schedule?from=2026-08-14T11%3A00%3A00.000Z&to=2026-08-14T23%3A00%3A00.000Z');
  assert.equal(paths.recorded, '/origin/channels/ch%20a/programmes?nowMS=1786705200000');
  assert.equal(paths.health, '/api/channels/ch%20a/catchup?nowMS=1786705200000');
});

test('details: lifecycle, content, readiness, restarts, config hash, heartbeat and reason, summarised in one line', () => {
  const { details } = sections(one, 'ch-a');
  assert.equal(details.sum, 'running since 11:02:03Z · config <code>a12f9c04</code> · heartbeat 412ms ago');
  assert.match(details.body, /<dd class="lifecycle"><b>running<\/b> since 2026-08-14 11:02:03Z \(in 28\.0s\)<\/dd>/);
  assert.match(details.body, /<dd class="content"><b class="state state-degraded">DEGRADED<\/b> since 2026-08-14 11:00:00Z \(1m35s ago\)<\/dd>/);
  assert.match(details.body, /<dd class="readiness"><span class="no">not ready<\/span><\/dd><dt>restarts<\/dt><dd class="restarts">2<\/dd>/);
  assert.match(details.body, /<dd class="hash"><code>a12f9c04<\/code><\/dd><dt>heartbeat<\/dt><dd class="heartbeat">412ms ago<\/dd><\/dl>$/);

  const failed = sections(notRunning, 'ch-y');
  assert.match(failed.details.body, /<b class="state state-stopped">STOPPED<\/b> <span class="never">no stage has reported on this channel<\/span>/);
  assert.match(failed.details.body, /<dt>reason<\/dt><dd class="reason state-stopped">hub: pipeline stage panicked in the sink: nil map<\/dd>/);
  assert.match(failed.details.sum, /heartbeat <span class="never">the source has never reported<\/span>$/);
  assert.equal(failed.inputs.sum, 'no input declared · no tracks yet');
  assert.match(failed.inputs.body, /This channel declares no input\..*No Configuration has opened on this channel, so it declares no tracks yet\./);
  assert.equal(failed.programme.sum, 'schedule not read');
  assert.match(failed.programme.body, /This channel's schedule has not been read yet\..*No SDT has been read on this channel's inputs\./);
});

test('a reason, a title and an id are text, never markup', () => {
  const body = {
    node: { at: '2026-08-14T11:00:00Z' },
    channels: [{
      id: '<i>x</i>', lifecycle: 'failed', state: 'STOPPED', healthy: false, restarts: 0,
      config_hash: 'h', since: '2026-08-14T11:00:00Z', reason: '<b>boom</b>',
      programme: { now: { title: '<script>t</script>', start: '2026-08-14T11:00:00Z' }, observed_at: '2026-08-14T11:00:00Z' },
    }],
  };
  const drawn = sections(body, '<i>x</i>');
  const html = Object.values(drawn).map((s) => s.sum + s.body).join('') + layout('<i>x</i>') + headline(body, '<i>x</i>', false);
  assert.doesNotMatch(html, /<b>boom|<script>|<i>x/);
  assert.match(html, /&#60;b&#62;boom&#60;\/b&#62;/);
});
