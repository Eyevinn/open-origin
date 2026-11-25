// hack/player/drive.test.mjs — node --test over drive.mjs's --page viewer
// helpers, with no browser launched and no npm tree (drive.mjs loads
// playwright only when it launches Chrome). Importing drive.mjs must not run
// its CLI.
import assert from "node:assert/strict";
import { test } from "node:test";
import { spawnSync } from "node:child_process";
import { fileURLToPath } from "node:url";
import { VIEWER_SCENARIOS, pageScenarioRefusal, pageUrl, viewerHash, viewerCapBps } from "./drive.mjs";
import { SCENARIOS } from "./assertions.mjs";

const ladder = [
  { height: 360, bitrate: 800_000 },
  { height: 540, bitrate: 1_400_000 },
  { height: 1080, bitrate: 2_000_000 },
];

test("viewerCapBps aims at the bottom rung, for either engine", () => {
  const between = (1_400_000 + 800_000) / 2;
  assert.equal(viewerCapBps({ hls: { levels: ladder } }, "hls"), between);
  assert.equal(viewerCapBps({ dash: { qualities: [...ladder].reverse() } }, "dash"), between);
});

test("viewerCapBps is null for one rung or none", () => {
  assert.equal(viewerCapBps({ hls: { levels: [ladder[0]] } }, "hls"), null);
  assert.equal(viewerCapBps({ hls: { levels: [] } }, "hls"), null);
  assert.equal(viewerCapBps({ hls: {} }, "hls"), null);
});

test("--page viewer refuses, by name, a scenario its page cannot run", () => {
  for (const s of SCENARIOS) {
    const reason = pageScenarioRefusal("viewer", s);
    if (VIEWER_SCENARIOS.includes(s)) assert.equal(reason, null, s);
    else assert.match(reason, new RegExp(`"${s}"`), s);
    assert.equal(pageScenarioRefusal("player", s), null, s);
  }
  assert.deepEqual(VIEWER_SCENARIOS, ["abr-settle", "start-over", "play-programme"]);
});

test("pageUrl and viewerHash address each page", () => {
  const prog = { from: "2026-01-01T00:00:00Z" };
  const v = { page: "viewer", baseUrl: "http://h:1/", channel: "c1", dashMpd: "manifest" };
  assert.equal(pageUrl(v, prog), "http://h:1/?harness&mpd=manifest");
  assert.equal(pageUrl({ ...v, dashMpd: "timeline" }), "http://h:1/?harness");
  assert.equal(viewerHash("c1"), "#c1");
  assert.equal(viewerHash("c1", prog), "#c1/2026-01-01T00:00:00Z");
  const p = { ...v, page: "player" };
  assert.equal(pageUrl(p, prog), "http://h:1/?channel=c1&mpd=manifest&programme=2026-01-01T00%3A00%3A00Z");
  assert.equal(pageUrl({ ...p, dashMpd: "timeline" }), "http://h:1/?channel=c1");
});

// The CLI itself: both refusals come before any page load or browser.
function drive(...flags) {
  const script = fileURLToPath(new URL("./drive.mjs", import.meta.url));
  const base = ["--base-url", "http://127.0.0.1:9", "--channel", "c"];
  return spawnSync(process.execPath, [script, ...base, ...flags], { encoding: "utf8" });
}

test("main refuses a viewer-incapable scenario by name, exit 2", () => {
  const r = drive("--scenario", "kill-rendition", "--page", "viewer");
  assert.equal(r.status, 2);
  assert.match(r.stderr, /"kill-rendition"/);
});

test("main refuses a --page value that is neither page, exit 1", () => {
  const r = drive("--scenario", "abr-settle", "--page", "x");
  assert.equal(r.status, 1);
  assert.match(r.stderr, /--page must be one of/);
});
