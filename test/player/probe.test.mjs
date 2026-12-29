// probe.mjs, the probe both pages load (dev-2420): the slate signature against
// the calibration the player pass measured (dev-331, dev-348), the frame hash, the
// band's columns, the first-playing rule, and startProbe composing them over
// a stub page.
import assert from "node:assert/strict";
import { test } from "node:test";
import { bandColumns, frameHash, isSlate, notePlaying, SLATE_BARS, startProbe } from "./probe.mjs";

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

// frame is a 64x36 RGBA frame of `rest`, with rows [top, bottom) painted as
// seven equal columns of `colours`.
function frame(colours, top, bottom, rest = [128, 128, 128]) {
  const d = new Uint8ClampedArray(64 * 36 * 4);
  for (let y = 0; y < 36; y++) for (let x = 0; x < 64; x++) {
    const rgb = y >= top && y < bottom ? colours[Math.min(6, Math.floor(x * 7 / 64))] : rest;
    d.set([...rgb, 255], (y * 64 + x) * 4);
  }
  return d;
}

test("the frame hash is FNV-1a: its offset basis and its known vectors, and one byte moves it", () => {
  assert.equal(frameHash([]), "811c9dc5");
  assert.equal(frameHash([0x61]), "e40c292c"); // "a"
  assert.equal(frameHash([...Buffer.from("foobar")]), "bf9cf968");
  const d = frame(SLATE_BARS, 0, 36);
  assert.equal(frameHash(d), frameHash(frame(SLATE_BARS, 0, 36)));
  d[64 * 36 * 4 - 2] ^= 1;
  assert.notEqual(frameHash(d), frameHash(frame(SLATE_BARS, 0, 36)));
});

test("the columns are the band's, 2 % to 18 % of the height: bars there are the slate, bars below are not", () => {
  // The band is rows 0 to 5 of 36; the slate's NO INPUT overlay starts at ~22 %.
  assert.deepEqual(bandColumns(frame(SLATE_BARS, 0, 6)), SLATE_BARS);
  assert.equal(isSlate(bandColumns(frame(SLATE_BARS, 0, 6))), true);
  assert.equal(isSlate(bandColumns(frame(SLATE_BARS, 6, 36))), false);
  assert.deepEqual(bandColumns(frame(SLATE_BARS, 6, 36)), Array(7).fill([128, 128, 128]));
});

test("firstPlayingTime is the first playing's currentTime, never a later one's", () => {
  const state = { firstPlayingTime: null };
  notePlaying(state, { currentTime: 12.5 });
  assert.equal(state.firstPlayingTime, 12.5);
  notePlaying(state, { currentTime: 40 });
  assert.equal(state.firstPlayingTime, 12.5);
});

test("startProbe reads the presented frame each second: its hash, how long it held, and the slate", () => {
  let pixels = frame(SLATE_BARS, 0, 36);
  let now = 1000;
  const ticks = [];
  const saved = { document: globalThis.document, window: globalThis.window, setInterval: globalThis.setInterval, now: performance.now };
  globalThis.document = {
    createElement: () => ({ getContext: () => ({ drawImage() {}, getImageData: () => ({ data: pixels }) }) }),
    addEventListener() {},
  };
  globalThis.window = {}; // no AudioContext: audioLevel stays null
  globalThis.setInterval = (f) => ticks.push(f);
  performance.now = () => now;
  try {
    let onFrame = null;
    const video = { videoWidth: 640, requestVideoFrameCallback: (f) => { onFrame = f; } };
    const fields = startProbe(video);
    assert.equal(ticks.length, 1);
    onFrame(0, { presentedFrames: 25 });
    ticks[0]();
    now += 3000;
    assert.deepEqual(fields(), { framesPresented: 25, frameHash: frameHash(pixels), hashUnchangedFor: 3, slate: true, audioLevel: null });
    ticks[0]();
    assert.equal(fields().hashUnchangedFor, 3, "an unchanged frame keeps its hash's age");
    pixels = frame(Array(7).fill([10, 200, 30]), 0, 36);
    ticks[0]();
    now += 500;
    assert.deepEqual(fields(), { framesPresented: 25, frameHash: frameHash(pixels), hashUnchangedFor: 0.5, slate: false, audioLevel: null });
    video.videoWidth = 0;
    ticks[0]();
    assert.deepEqual([fields().frameHash, fields().slate], [null, false], "no picture yet");
  } finally {
    Object.assign(globalThis, { document: saved.document, window: saved.window, setInterval: saved.setInterval });
    performance.now = saved.now;
  }
});
