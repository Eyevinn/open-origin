// The slate signature in index.html's probe, against the calibration the
// player pass measured (#331, #348). The page is a script tag, not a module,
// so the three declarations are lifted out of the committed file itself:
// a test of a copy would not notice the page drifting.
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { test } from "node:test";

const page = readFileSync(new URL("./index.html", import.meta.url), "utf8");

function lift(re) {
  const m = page.match(re);
  assert.ok(m, `index.html no longer declares ${re}`);
  return m[0];
}

const isSlate = new Function(
  [
    lift(/^const SLATE_BARS = .*;$/m),
    lift(/^const SLATE = .*;$/m),
    lift(/^function isSlate\(columns\) \{\n[\s\S]*?\n\}$/m),
    "return isSlate;",
  ].join("\n"),
)();

// hls.js on the 640x360 slate, headless Chromium, 2026-09-24 (rig/inject.md).
const measuredSlate = [[191, 191, 191], [192, 180, 1], [3, 172, 187], [0, 162, 25], [187, 42, 174], [206, 19, 11], [3, 11, 185]];

test("the measured slate matches", () => {
  assert.equal(isSlate(measuredSlate), true);
});

test("one column off still matches (6/7), two do not", () => {
  const one = measuredSlate.map((c, i) => (i === 3 ? [128, 128, 128] : c));
  assert.equal(isSlate(one), true);
  const two = one.map((c, i) => (i === 5 ? [128, 128, 128] : c));
  assert.equal(isSlate(two), false);
});

test("SMPTE 75 % bars match with any one column lost", () => {
  const bars = [[191, 191, 191], [191, 191, 0], [0, 191, 191], [0, 191, 0], [191, 0, 191], [191, 0, 0], [0, 0, 191]];
  for (let lost = 0; lost < 7; lost++) {
    assert.equal(isSlate(bars.map((c, i) => (i === lost ? [128, 128, 128] : c))), true, `column ${lost} lost`);
  }
});

test("the tolerance is ±50 inclusive", () => {
  // One column already off, so the edge column decides.
  const base = measuredSlate.map((c, i) => (i === 3 ? [128, 128, 128] : c));
  const at = base.map((c, i) => (i === 4 ? [191, 50, 191] : c));
  assert.equal(isSlate(at), true);
  const past = base.map((c, i) => (i === 4 ? [191, 51, 191] : c));
  assert.equal(isSlate(past), false);
});

test("100 % bars and no picture are not the slate", () => {
  const full = [[255, 255, 255], [255, 255, 0], [0, 255, 255], [0, 255, 0], [255, 0, 255], [255, 0, 0], [0, 0, 255]];
  assert.equal(isSlate(full), false);
  assert.equal(isSlate(null), false);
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
  assert.match(documents, /`\/channels\/\$\{channel\}\/programmes\/\$\{programme\}`/);
  assert.match(lift(/^ {2}const hls = new Hls\(.*\);$/m), /programme \? \{ startPosition: 0 \} : \{\}/);
  assert.match(lift(/^ {2}player\.initialize\(.*\);$/m), /`\$\{documents\}\/dash\/\$\{dashMpd\}\.mpd`, true, programme \? 0 : NaN/);
  assert.match(lift(/^ {2}hls\.loadSource\(.*\);$/m), /`\$\{documents\}\/hls\/index\.m3u8`/);
});
