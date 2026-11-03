// The contract the console's modules build to (#1507, #1550): each panel
// exports mount(element, channel) returning its unmount, the node panel
// mountNode(element), and channel.js and app.js link against them. The
// timeline is mount(element): it reads nothing, and channel.js hands it its
// reads (#1602). An export renamed or dropped fails module linking here rather
// than blanking the whole console in a browser.
import { test } from 'node:test';
import { readdirSync, readFileSync } from 'node:fs';
import assert from 'node:assert/strict';
import { mount as channel } from './channel.js';
import { mount as timeline } from './timeline.js';
import { mount as trends, mountNode } from './trends.js';
import { mount as player } from './player.js';
import { mount as edit } from './edit.js';

// The shape only: a real panel builds DOM, which Node has none of, so calling
// one here would turn this red the day its task lands.
test('the channel page, every panel but the timeline and the editor export mount(element, channel); the timeline mount(element), the node panel mountNode(element)', () => {
  for (const mount of [channel, trends, player, edit]) {
    assert.equal(typeof mount, 'function');
    assert.equal(mount.length, 2);
  }
  assert.equal(timeline.length, 1);
  assert.equal(mountNode.length, 1);
});

// The console reads /api/streams once a poll, in app.js, and hands the answer
// down (NFR-5, ui/doc.go), so two fields of one view cannot come from two
// snapshots: no other module names the route in a read.
test('app.js alone reads /api/streams', () => {
  const here = new URL('.', import.meta.url);
  for (const file of readdirSync(here).filter((f) => f.endsWith('.js'))) {
    const source = readFileSync(new URL(file, here), 'utf8');
    const reads = [...source.matchAll(/(?:fetch|read)\(\s*['"`]\/api\/streams/g)].length;
    assert.equal(reads, file === 'app.js' ? 1 : 0, `${file} reads /api/streams ${reads} times`);
  }
});
