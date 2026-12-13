// index.html's own wiring, lifted out of the committed file: a test of a copy
// would not notice the page drifting. Its probe is probe.mjs (probe.test.mjs).
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { test } from "node:test";

const page = readFileSync(new URL("./index.html", import.meta.url), "utf8");

function lift(re) {
  const m = page.match(re);
  assert.ok(m, `index.html no longer declares ${re}`);
  return m[0];
}

// Both players are probed by probe.mjs (#2420), and where each first played
// from is its rule.
test("the page takes its probe and its first-playing rule from probe.mjs", () => {
  assert.match(page, /\n<script type="module">\nimport \{ notePlaying, startProbe \} from '\.\/probe\.mjs';\n/);
  assert.match(lift(/^function opening\(video\) \{\n[\s\S]*?\n\}$/m), /video\.addEventListener\('playing', \(\) => notePlaying\(state, video\)\);/);
  assert.match(page, /\nconst probes = \{ hls: startProbe\(document\.getElementById\('v-hls'\)\), dash: startProbe\(document\.getElementById\('v-dash'\)\) \};\nfunction probeFields\(name\) \{ return probes\[name\]\(\); \}\n/);
  assert.match(lift(/^function hlsSnapshot\(\) \{\n[\s\S]*?\n\}$/m), /\.\.\.probeFields\('hls'\)/);
  assert.match(lift(/^function dashSnapshot\(\) \{\n[\s\S]*?\n\}$/m), /\.\.\.probeFields\('dash'\)/);
});

// dash.js's liveCatchup runs only in low-latency mode unless the page turns it on (the
// user, 2026-10-31): without it a stall adds to the player's delay for good. At
// 0.95–1.05×, since its default ±0.5 drained a push channel's buffer and stalled it. Off on a
// programme (#1532): liveCatchup seeks a player more than 12 s behind back to the live edge,
// which is where a start-over viewer is not.
test("the dash.js player turns liveCatchup on, gently, except on a programme", () => {
  const settings = lift(/^ {2}player\.updateSettings\(\{ streaming: .*\);$/m);
  assert.match(settings, /liveCatchup: \{ enabled: !programme, playbackRate: \{ min: -0\.05, max: 0\.05 \} \}/);
});

// A programme is the page's programme= (#1505): both players load the
// programme's documents and start at its start, whatever their default.
test("programme= loads a programme's documents from its start", () => {
  const documents = lift(/^const documents = .*;$/m);
  assert.match(documents, /origin \+ \(programme \? `\/channels\/\$\{channel\}\/programmes\/\$\{programme\}`/);
  assert.match(lift(/^ {2}const hls = new Hls\(.*\);$/m), /programme \? \{ startPosition: 0 \} : \{\}/);
  assert.match(lift(/^ {2}player\.initialize\(.*\);$/m), /`\$\{documents\}\/dash\/\$\{dashMpd\}\.mpd`, true, programme \? 0 : NaN/);
  assert.match(lift(/^ {2}hls\.loadSource\(.*\);$/m), /`\$\{documents\}\/hls\/index\.m3u8`/);
});

// The players fetch the delivery origin straight (#2750): no document is a path on this page's own origin.
test("the page reads the origin= it is given, the node's default public listener when absent", () => {
  assert.match(lift(/^const origin = .*;$/m), /params\.get\('origin'\) \|\| 'http:\/\/127\.0\.0\.1:8081'/);
  assert.equal(page.match(/`\/channels\//g).length, 2, "every /channels/ path in the page is the documents line's");
});
