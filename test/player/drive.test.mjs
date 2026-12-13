// hack/player/drive.test.mjs — node --test over drive.mjs's --page viewer
// helpers, with no browser launched and no npm tree (drive.mjs loads
// playwright only when it launches Chrome). Importing drive.mjs must not run
// its CLI.
import assert from "node:assert/strict";
import { test } from "node:test";
import { spawn, spawnSync } from "node:child_process";
import { mkdtempSync, rmSync, writeFileSync } from "node:fs";
import { createServer } from "node:http";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { fileURLToPath, pathToFileURL } from "node:url";
import { VIEWER_SCENARIOS, pageScenarioRefusal, pageUrl, deliveryBase, viewerHash, viewerCapBps, nextLoad, runOneAttempt } from "./drive.mjs";
import { SCENARIOS, attemptOfLoads, NOT_STARTED_WINDOW_OVER } from "./assertions.mjs";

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
  assert.deepEqual(VIEWER_SCENARIOS, ["abr-settle", "start-over", "play-programme", "node-restart"]);
});

test("pageUrl and viewerHash address each page", () => {
  const prog = { from: "2026-01-01T00:00:00Z" };
  const v = { page: "viewer", baseUrl: "http://h:1/", channel: "c1", dashMpd: "manifest" };
  assert.equal(pageUrl(v, prog), "http://h:1/?harness&mpd=manifest");
  assert.equal(pageUrl({ ...v, dashMpd: "timeline" }), "http://h:1/?harness");
  assert.equal(viewerHash("c1"), "#c1");
  assert.equal(viewerHash("c1", prog), "#c1/2026-01-01T00:00:00Z");
  const p = { ...v, page: "player" };
  assert.equal(pageUrl(p, prog), "http://h:1/?channel=c1&origin=http%3A%2F%2F127.0.0.1%3A8081&mpd=manifest&programme=2026-01-01T00%3A00%3A00Z");
  assert.equal(pageUrl({ ...p, dashMpd: "timeline" }), "http://h:1/?channel=c1&origin=http%3A%2F%2F127.0.0.1%3A8081");
});

// The player page's players fetch the origin straight (#2750): the page is told it by origin=, and the
// driver reads the channel's documents from it too. The viewer page proxies its own, so its base is the page's.
test("the player page is given the origin, and the driver reads the channel from it", () => {
  const p = { page: "player", baseUrl: "http://h:1/", channel: "c1", dashMpd: "timeline", origin: "http://o:2/" };
  assert.equal(pageUrl(p), "http://h:1/?channel=c1&origin=http%3A%2F%2Fo%3A2");
  assert.equal(deliveryBase(p), "http://o:2");
  assert.equal(deliveryBase({ ...p, origin: null }), "http://127.0.0.1:8081");
  assert.equal(deliveryBase({ ...p, page: "viewer" }), "http://h:1");
  assert.equal(pageUrl({ ...p, page: "viewer" }), "http://h:1/?harness");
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

test("node-restart's flags are refused by name before a browser starts, exit 1", () => {
  const cases = [
    [["--scenario", "node-restart"], /needs --node-control/],
    [["--scenario", "abr-settle", "--node-control", "http://127.0.0.1:9"], /node-restart's/],
    [["--scenario", "abr-settle", "--observe"], /node-restart's/],
    [["--scenario", "node-restart", "--node-control", "http://127.0.0.1:9", "--programme", "start-over-behind"], /--programme must be start-over or play-programme/],
    [["--scenario", "node-restart", "--node-control", "http://127.0.0.1:9", "--observe"], /needs --soak-seconds/],
    [["--scenario", "abr-settle", "--cap-bps", "3000000"], /node-restart's/],
    [["--scenario", "node-restart", "--node-control", "http://127.0.0.1:9", "--cap-bps", "0"], /--cap-bps must be a positive/],
    [["--scenario", "node-restart", "--node-control", "http://127.0.0.1:9", "--cap-bps", "x"], /--cap-bps must be a positive/],
  ];
  for (const [flags, message] of cases) {
    const r = drive(...flags);
    assert.equal(r.status, 1, flags.join(" "));
    assert.match(r.stderr, message, flags.join(" "));
  }
});

test("node-restart --observe on a programme needs no soak window, and reaches the page preflight", () => {
  const r = drive("--scenario", "node-restart", "--node-control", "http://127.0.0.1:9", "--observe", "--programme", "play-programme", "--page", "viewer");
  assert.equal(r.status, 1);
  assert.match(r.stderr, /the player page is not loadable/);
});

test("node-restart --observe on the live edge starts no load of an attempt once its window is over, and lists it (#2486)", () => {
  const players = ["hls", "dash"];
  const observe = { observe: true, programme: null, soakDeadline: 1000 };
  const viewer = { ...observe, page: "viewer" };
  const player = { ...observe, page: "player" };
  const ran = (p) => ({ outcome: { [p]: { verdict: "passed" } } });

  // Window open: hack/viewer starts hls, then dash; hack/player both in one load.
  assert.deepEqual(nextLoad(viewer, players, {}, 999), ["hls"]);
  assert.deepEqual(nextLoad(viewer, players, { hls: ran("hls") }, 999), ["dash"]);
  assert.equal(nextLoad(viewer, players, { hls: ran("hls"), dash: ran("dash") }, 999), null);
  assert.deepEqual(nextLoad(player, players, {}, 999), ["hls", "dash"]);
  assert.equal(nextLoad(player, players, { hls: ran("hls"), dash: ran("hls") }, 999), null);

  // Window over before the first load: not even the first load starts.
  assert.equal(nextLoad(viewer, players, {}, 1000), null);
  assert.equal(nextLoad(player, players, {}, 1000), null);
  assert.deepEqual(attemptOfLoads(1, players, {}).notStarted,
    { hls: NOT_STARTED_WINDOW_OVER, dash: NOT_STARTED_WINDOW_OVER });

  // Window over after hls: dash does not start, is listed, and is never in outcome.
  const loads = { hls: ran("hls") };
  assert.equal(nextLoad(viewer, players, loads, 1000), null);
  const attempt = attemptOfLoads(2, players, loads);
  assert.deepEqual(attempt.notStarted, { dash: "not started, window over" });
  assert.deepEqual(attempt.outcome, { hls: { verdict: "passed" } });

  // A pressing run, or --programme: every load starts, whatever the clock says.
  for (const args of [{ ...viewer, observe: false }, { ...viewer, programme: "start-over" }]) {
    assert.deepEqual(nextLoad(args, players, {}, 5000), ["hls"]);
    assert.deepEqual(nextLoad(args, players, { hls: ran("hls") }, 5000), ["dash"]);
    assert.equal(attemptOfLoads(3, players, { hls: ran("hls"), dash: ran("dash") }).notStarted, undefined);
  }
  for (const args of [{ ...player, observe: false }, { ...player, programme: "play-programme" }]) {
    assert.deepEqual(nextLoad(args, players, {}, 5000), ["hls", "dash"]);
  }
});

test("runOneAttempt starts the loads nextLoad names, on its own clock, and keeps hack/player's attempt shape (#2486)", async () => {
  // A stub load: each takes one tick of a scripted clock, and records what it ran.
  const run = async (args) => {
    let clock = 0;
    const calls = [];
    const load = async (_browser, _args, _attempt, players) => {
      calls.push(players.join("+"));
      clock++;
      return { preNavCapBps: null, baseline: { tick: clock }, outcome: Object.fromEntries(players.map((p) => [p, { verdict: "passed" }])) };
    };
    const attempt = await runOneAttempt(null, { player: null, ...args }, 7, load, () => clock);
    return { attempt, calls };
  };
  const observe = { observe: true, programme: null, soakDeadline: 1 };

  // hack/viewer, window open: hls, then dash, one load each.
  const open = await run({ ...observe, page: "viewer", soakDeadline: 99 });
  assert.deepEqual(open.calls, ["hls", "dash"]);
  assert.deepEqual(open.attempt.outcome, { hls: { verdict: "passed" }, dash: { verdict: "passed" } });
  assert.equal(open.attempt.notStarted, undefined);

  // hack/viewer, window over once hls's load has taken its tick: dash is listed, not run.
  const over = await run({ ...observe, page: "viewer" });
  assert.deepEqual(over.calls, ["hls"]);
  assert.deepEqual(over.attempt.outcome, { hls: { verdict: "passed" } });
  assert.deepEqual(over.attempt.notStarted, { dash: "not started, window over" });

  // hack/player: one load with both players, and the attempt is that load's report.
  const player = await run({ ...observe, page: "player" });
  assert.deepEqual(player.calls, ["hls+dash"]);
  assert.deepEqual(player.attempt, { attempt: 7, preNavCapBps: null, baseline: { tick: 1 },
    outcome: { hls: { verdict: "passed" }, dash: { verdict: "passed" } } });

  // A pressing run, or --programme: every load starts, the window long over.
  for (const args of [{ ...observe, observe: false }, { ...observe, programme: "start-over" }]) {
    assert.deepEqual((await run({ ...args, page: "viewer", soakDeadline: 0 })).calls, ["hls", "dash"]);
    assert.deepEqual((await run({ ...args, page: "player", soakDeadline: 0 })).calls, ["hls+dash"]);
  }
});

test("node-restart's --cap-bps caps the page before it loads, and the attempt records the cap (#2506)", async () => {
  const sent = [];
  const page = { on() {}, context: () => ({ newCDPSession: async () => ({ send: async (m, p) => { sent.push([m, p]); } }) }) };
  const browser = { newContext: async () => ({ newPage: async () => page, close: async () => {} }) };
  const args = { scenario: "node-restart", page: "viewer", player: "hls", observe: false, programme: null,
    soakDeadline: null, baseUrl: "http://127.0.0.1:9", channel: "c", nodeControl: "http://127.0.0.1:9", capBps: 3_128_000 };
  const attempt = await runOneAttempt(browser, args, 1);
  assert.deepEqual(sent, [["Network.emulateNetworkConditions",
    { offline: false, downloadThroughput: 391_000, uploadThroughput: 391_000, latency: 0 }]]);
  assert.equal(attempt.loads.hls.preNavCapBps, 3_128_000);
});

// #2400-P1: a node-restart run presses the node's Restart mid-playback, once
// the player has played a position past its baseline: one POST
// /api/node/restart as JSON, which the node answers 202, and the serving pid
// that changes after it is the hand-over the player rides through. A fake node
// answers the channel's playlists, /api/streams and /api/config, and a fake
// page plays one more second at each sample.
test("node-restart presses POST /api/node/restart as JSON mid-playback, and rides the hand-over (#2400)", async (t) => {
  const presses = [];
  let samples = 0;
  const node = createServer((req, res) => {
    let body = "";
    req.on("data", (d) => { body += d; });
    req.on("end", () => {
      const json = (value) => { res.setHeader("Content-Type", "application/json"); res.end(JSON.stringify(value)); };
      if (req.method === "POST" && req.url === "/api/node/restart") {
        presses.push({ type: req.headers["content-type"], body, afterSample: samples });
        res.statusCode = req.headers["content-type"] === "application/json" ? 202 : 415;
        return res.end(res.statusCode === 202 ? "taking over\n" : "want application/json\n");
      }
      if (req.url === "/api/streams") return json({ node: { pid: presses.length > 0 ? 2 : 1, restart: null } });
      if (req.url === "/api/config") return json({ effective: { listeners: { drainTimeout: "1s" } } });
      if (req.url === "/channels/c/hls/index.m3u8") return res.end("#EXTM3U\nv.m3u8\n");
      if (req.url === "/channels/c/hls/v.m3u8") return res.end("#EXTM3U\n#EXTINF:1.000,\n0.m4s\n");
      res.statusCode = 404;
      res.end();
    });
  });
  await new Promise((resolve) => node.listen(0, "127.0.0.1", resolve));
  t.after(() => node.close());
  const at = `http://127.0.0.1:${node.address().port}`;
  const page = {
    on() {}, goto: async () => {}, waitForFunction: async () => {},
    evaluate: async () => {
      samples++;
      return { at: samples * 1000, dash: { unsupported: true },
        hls: { readyState: 4, currentTime: samples, framesPresented: 25 * samples, bufferAhead: 0, fatalErrors: 0,
          waiting: 0, stalled: 0, error: 0 } };
    },
  };
  const browser = { newContext: async () => ({ newPage: async () => page, close: async () => {} }) };
  const args = { scenario: "node-restart", page: "player", player: "hls", observe: false, programme: null,
    soakDeadline: null, baseUrl: at, origin: at, channel: "c", nodeControl: at };
  const attempt = await runOneAttempt(browser, args, 1);
  assert.equal(presses.length, 1, `want one press, got ${JSON.stringify(presses)}`);
  assert.deepEqual(presses[0], { type: "application/json", body: "{}", afterSample: 2 });
  assert.equal(attempt.outcome.hls.verdict, "passed", JSON.stringify(attempt.outcome.hls.reason));
  assert.equal(attempt.outcome.hls.evidence.press.state, "handed-over");
});

// #2400: installed Chrome's updater children held Chrome's stdio open, so
// Playwright's browser.close() never settled, the report was never written and
// node never exited. A fake browser whose close never settles stands in for it.
test("a browser.close() that never settles still ends the run with a parseable report (#2400)", async (t) => {
  const page = createServer((_req, res) => res.end("window.openOriginHarness"));
  await new Promise((resolve) => page.listen(0, "127.0.0.1", resolve));
  const dir = mkdtempSync(join(tmpdir(), "drive-close-"));
  t.after(() => { page.close(); rmSync(dir, { recursive: true, force: true }); });
  const child = join(dir, "child.mjs");
  writeFileSync(child, `import { run } from ${JSON.stringify(pathToFileURL(fileURLToPath(new URL("./drive.mjs", import.meta.url))).href)};
const browser = { newContext: async () => { throw new Error("fake browser"); }, close: () => new Promise(() => {}) };
// The one handle a stuck close leaves: Chrome's stdio sockets, here an interval.
setInterval(() => {}, 1000);
run({ launch: async () => browser }, 200);
`);
  const base = `http://127.0.0.1:${page.address().port}/`;
  const proc = spawn(process.execPath, [child, "--base-url", base, "--channel", "c", "--scenario", "abr-settle", "--soak-seconds", "1"]);
  let stdout = "", stderr = "";
  proc.stdout.on("data", (d) => { stdout += d; });
  proc.stderr.on("data", (d) => { stderr += d; });
  const killer = setTimeout(() => proc.kill("SIGKILL"), 15_000);
  const [code, signal] = await new Promise((resolve) => proc.on("close", (c, s) => resolve([c, s])));
  clearTimeout(killer);
  assert.equal(signal, null, `the run did not exit on its own within 15 s; stderr:\n${stderr}`);
  assert.equal(code, 1, stderr);
  assert.match(stderr, /browser\.close\(\) did not settle within 0\.2s/);
  const report = JSON.parse(stdout);
  assert.equal(report.scenario, "abr-settle");
  assert.equal(report.attempts[0].harnessError.includes("fake browser"), true);
});

// #2552: a programme viewer (hack/fieldtrial/viewers.py's, no --soak-seconds)
// whose page closed mid-attempt wrote no report, so what it had seen across
// the press was lost. It now reports the samples it took: blocked-not-failed
// when the run was sent SIGTERM (the launcher's stop, on which Playwright
// closes the browser), inconclusive-harness when the page closed on its own.
// A soak run's raise is kept as before, and a SIGTERM once Playwright's handler
// is gone (Chrome exited) still ends the run. A fake node hands a press over
// after the second /api/streams read; the fake page closes at its fifth
// sample. PW_HANDLER stands for Playwright's SIGTERM handler, installed at launch.
test("a programme run whose page closes mid-attempt still reports its samples, blocked when SIGTERMed (#2552)", async (t) => {
  let streams = 0;
  const node = createServer((req, res) => {
    const json = (value) => { res.setHeader("Content-Type", "application/json"); res.end(JSON.stringify(value)); };
    const now = Date.now();
    if (req.url === "/api/streams") return json({ node: { pid: ++streams > 2 ? 2 : 1, restart: null } });
    if (req.url === "/api/config") return json({ effective: { listeners: { drainTimeout: "1s" } } });
    if (req.url === "/channels/c/programmes") {
      return json([{ from: new Date(now - 10_000).toISOString(), to: new Date(now + 600_000).toISOString(),
        state: "airing", playable: true, title: "p" }]);
    }
    if (req.url === "/channels/c/hls/index.m3u8") return res.end("#EXTM3U\nv.m3u8\n");
    if (req.url === "/channels/c/hls/v.m3u8") return res.end("#EXTM3U\n#EXTINF:1.000,\n0.m4s\n");
    if (req.url.startsWith("/?")) return res.end("window.openOriginHarness");
    res.statusCode = 404;
    res.end();
  });
  await new Promise((resolve) => node.listen(0, "127.0.0.1", resolve));
  const dir = mkdtempSync(join(tmpdir(), "drive-closed-"));
  t.after(() => { node.close(); rmSync(dir, { recursive: true, force: true }); });
  const child = join(dir, "child.mjs");
  writeFileSync(child, `import { run } from ${JSON.stringify(pathToFileURL(fileURLToPath(new URL("./drive.mjs", import.meta.url))).href)};
let samples = 0;
const page = {
  on() {}, goto: async () => {}, waitForFunction: async () => {},
  evaluate: async () => {
    if (++samples === 5) {
      if (process.env.TERM_SELF) {
        process.kill(process.pid, "SIGTERM");
        await new Promise((resolve) => setTimeout(resolve, 100));
      }
      throw new Error("page.evaluate: Target page, context or browser has been closed");
    }
    return { at: samples * 1000, dash: { unsupported: true },
      hls: { readyState: 4, currentTime: samples / 10, framesPresented: 25 * samples, bufferAhead: 0, fatalErrors: 0,
        waiting: 0, stalled: 0, error: 0, startedLive: true, firstPlayingTime: 0, ended: false } };
  },
};
if (process.env.PW_HANDLER) process.on("SIGTERM", () => {});
run({ launch: async () => ({ newContext: async () => ({ newPage: async () => page, close: async () => {} }), close: async () => {} }) }, 200);
`);
  const at = `http://127.0.0.1:${node.address().port}`;
  const drive = async (env, run = ["--programme", "start-over"], want = { signal: null }) => {
    streams = 0;
    const proc = spawn(process.execPath, [child, "--base-url", `${at}/`, "--origin", at, "--channel", "c", "--scenario", "node-restart",
      "--node-control", at, "--observe", ...run, "--player", "hls", "--repeat", "1"],
    { env: { ...process.env, ...env } });
    let stdout = "", stderr = "";
    proc.stdout.on("data", (d) => { stdout += d; });
    proc.stderr.on("data", (d) => { stderr += d; });
    const killer = setTimeout(() => proc.kill("SIGKILL"), 15_000);
    const [code, signal] = await new Promise((resolve) => proc.on("close", (c, s) => resolve([c, s])));
    clearTimeout(killer);
    assert.equal(signal, want.signal, `the run was ended by ${signal}; stderr:\n${stderr}`);
    if (want.signal) return null;
    assert.equal(code, 1, stderr);
    assert.notEqual(stdout, "", `no report; stderr:\n${stderr}`);
    return JSON.parse(stdout);
  };
  for (const [env, want] of [[{ PW_HANDLER: "1", TERM_SELF: "1" }, "blocked-not-failed"], [{ PW_HANDLER: "1" }, "inconclusive-harness"]]) {
    const report = await drive(env);
    assert.equal(report.overall, want);
    const hls = report.attempts[0].outcome.hls;
    assert.equal(hls.verdict, want);
    assert.match(hls.reason, /Target page, context or browser has been closed/);
    assert.equal(/sent SIGTERM/.test(hls.reason), want === "blocked-not-failed", hls.reason);
    assert.deepEqual(hls.samples.map((s) => s.framesPresented), [50, 75, 100]);
    assert.equal(hls.evidence.press.state, "handed-over");
  }
  // A soak run's raise, SIGTERMed or not, is kept as at origin/main: inconclusive-harness, no press, no samples.
  for (const env of [{ PW_HANDLER: "1", TERM_SELF: "1" }, { PW_HANDLER: "1" }]) {
    const hls = (await drive(env, ["--soak-seconds", "2"])).attempts[0].outcome.hls;
    assert.deepEqual({ ...hls, reason: undefined }, { verdict: "inconclusive-harness", status: "failed", reason: undefined, evidence: {} });
    assert.doesNotMatch(hls.reason, /SIGTERM/);
  }
  // Playwright's handler gone (Chrome exited): SIGTERM ends a programme run, with no report, as at origin/main.
  await drive({ TERM_SELF: "1" }, undefined, { signal: "SIGTERM" });
});
