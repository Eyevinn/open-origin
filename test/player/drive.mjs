#!/usr/bin/env node
// hack/player/drive.mjs — drive real Chrome through hack/player's page and
// judge the result with assertions.mjs's pure state machine.
//
// Every decision about what counts as passed/failed lives in assertions.mjs
// and is unit-tested there without a browser (see assertions.test.mjs and
// `make player-driver-check`). This file only does browser plumbing: launch,
// navigate, poll `window.fluxpackrHarness.snapshot()`, call the player's own
// switch/seek APIs, optionally call an origin-side --control endpoint, and
// print the JSON result.
//
// Usage:
//
//   node hack/player/drive.mjs --base-url http://127.0.0.1:8000 \
//     --channel ladder --scenario abr-settle [--repeat 3] \
//     [--player hls|dash|both] [--control http://127.0.0.1:9100] \
//     [--expect-verdict measured-not-passed] [--soak-seconds N]
//
// Scenarios: abr-settle, forced-switch, kill-rendition, encoder-restart,
// reconfiguration, dvr-seek. An unknown --scenario fails immediately with
// this list.
//
// --control protocol (only used by kill-rendition, encoder-restart,
// reconfiguration; see README.md "Driving an origin mutation" for the full
// specification with examples):
//
//   POST <control>/actions/cut-rendition        {"rendition": "lo"}
//   POST <control>/actions/restore-rendition     {"rendition": "lo"}
//   POST <control>/actions/stop-encoder          {}
//   POST <control>/actions/restart-encoder       {}
//   POST <control>/actions/reconfigure-encoder   {"sizes": {"hi": "...", "mid": "...", "lo": "..."}}
//   GET  <control>/leg-map                       -> {"hi": 1080, "mid": 720, "lo": 540}
//
// Every action returns JSON; 2xx means the mutation happened, any other
// status (or --control being entirely absent, or the endpoint being
// unreachable) is a refusal. A refusal never produces a "passed" verdict —
// the scenario reports blocked-not-failed, because a mutation the harness
// could not perform is not evidence about the player under test.
//
// kill-rendition needs to know which *encoded height* the "lo" leg actually
// feeds, and that mapping is config-specific, not something this driver can
// assume (hack/live/ladder.cue.tmpl feeds "lo" at 180p, not 540p). GET
// /leg-map is how the --control endpoint reports the mapping it actually
// knows -- it started the encoder, so it is the authority.
//
// Chrome only: {channel: 'chrome'}, never Playwright's bundled Chromium —
// hack/player/.npmrc turns that download off on purpose (see README.md), so
// there isn't one installed here, and falling back to it would fail
// confusingly deep inside Playwright rather than with a clear message here.

import { readFileSync } from "node:fs";
import { fileURLToPath } from "node:url";
import { dirname, join } from "node:path";
import { chromium } from "./node_modules/playwright/index.mjs";
import {
  SCENARIOS,
  validateExpectedVerdict,
  needsControl,
  SWITCH_SETTLE_TIMEOUT_SECONDS,
  levelsOf,
  heightOf,
  evaluateForcedSwitch,
  evaluateAbrSettle,
  evaluateDvrSeek,
  evaluateRecoveryAfterMutation,
  evaluateReconfigurationRecovery,
  evaluateStablePlayback,
  evaluateRungStable,
  classifyPageError,
  startupBlockCheck,
  deriveCapBps,
  heightsFromSizes,
  killRenditionPreconditionVerdict,
  killRenditionOutcome,
  blockedNotFailedVerdict,
  inconclusiveHarnessVerdict,
  combineVerdicts,
  soakCompletion,
  outcomeForRun,
} from "./assertions.mjs";

// README.md's originally-recorded figure (~2.2 Mbit/s) is tuned to one
// config's declared bitrates (examples/abr-ladder.cue: 540p@1412k
// 720p@3274k 1080p@6310k), where it sits between the bottom two rungs. It is
// used only as abr-settle's default -- that scenario just needs *some*
// rendition below the top, and a cap that turns out to be too high for a
// different ladder fails loudly (never settles below top -> measured-not-
// passed) rather than silently. kill-rendition needs a specific rung, so it
// never uses this constant -- see deriveCapBps and resolveTargetHeight.
const DEFAULT_CAP_BPS = 2_200_000;
const PLAYERS = ["hls", "dash"];

// The structured surface index.html defines and this driver waits for.
// Checking for it in the fetched HTML is what separates "some other server
// answered" from "the player page is up": a bare 200 proves neither.
const HARNESS_SURFACE = "window.fluxpackrHarness";

// One operator hint, shared with drive-safari.py and the Makefile's
// conformance guard, so the wording cannot drift between lanes.
const HINT_PATH = join(dirname(fileURLToPath(import.meta.url)), "..", "origin-down.txt");

function originDownHint() {
  try {
    return readFileSync(HINT_PATH, "utf8");
  } catch {
    return (
      "Nothing is serving the URL this lane drives. It measures an origin you " +
      "already started and starts none of it itself. See hack/player/README.md's " +
      '"Running it".\n'
    );
  }
}

function playerPageUrl(baseUrl, channel) {
  return `${baseUrl.replace(/\/$/, "")}/?channel=${encodeURIComponent(channel)}`;
}

// Names why the player page cannot be loaded, or returns null if it can.
// Run before Chrome is launched: a dead --base-url is an ordinary way to run
// this driver, and it deserves a named answer, not a Playwright stack trace.
async function preflightReason(url, timeoutMs = 5000) {
  let response;
  try {
    response = await fetch(url, { signal: AbortSignal.timeout(timeoutMs) });
  } catch (err) {
    if (err?.name === "TimeoutError" || err?.name === "AbortError") {
      return `${url} did not answer within ${timeoutMs / 1000}s`;
    }
    // Node's fetch rejects with a bare `TypeError: fetch failed` and puts the
    // useful part on `.cause`.
    const cause = err?.cause;
    const detail = cause?.message ? (cause.code ? `${cause.code}: ${cause.message}` : cause.message) : (err?.message ?? String(err));
    return `could not reach ${url}: ${detail}`;
  }
  if (!response.ok) {
    return `${url} answered HTTP ${response.status}, so there is no player page there`;
  }
  if (!(await response.text()).includes(HARNESS_SURFACE)) {
    return (
      `${url} answered, but the page it returned does not define ${HARNESS_SURFACE} ` +
      "-- that is not hack/player/index.html. Check that --base-url points at " +
      "hack/player/serve.py"
    );
  }
  return null;
}

function usage() {
  return `node hack/player/drive.mjs --base-url URL --channel NAME --scenario NAME [options]

Required:
  --base-url URL        hack/player's serve.py origin, e.g. http://127.0.0.1:8000
  --channel NAME         channel name in the URL, e.g. ladder
  --scenario NAME        one of: ${SCENARIOS.join(", ")}

Options:
  --repeat N              repeat count for race-shaped evidence (default 3)
  --soak-seconds N        keep starting fresh attempts for at least N seconds
  --player hls|dash|both  restrict to one player (default both)
  --control URL           origin-mutation control endpoint (required for
                          kill-rendition, encoder-restart, reconfiguration;
                          see README.md for the exact protocol, including
                          the GET /leg-map it serves)
  --expect-verdict V      makes V (not "passed") the success condition --
                          exits 0 only when the combined verdict equals V
  --help                  print this message
`;
}

function parseArgs(argv) {
  const args = {
    repeat: 3,
    soakSeconds: 0,
    player: "both",
    control: null,
    expectVerdict: null,
  };
  for (let i = 0; i < argv.length; i++) {
    const a = argv[i];
    const next = () => argv[++i];
    switch (a) {
      case "--help":
      case "-h":
        args.help = true;
        break;
      case "--base-url":
        args.baseUrl = next();
        break;
      case "--channel":
        args.channel = next();
        break;
      case "--scenario":
        args.scenario = next();
        break;
      case "--repeat":
        args.repeat = Number(next());
        break;
      case "--soak-seconds":
        args.soakSeconds = Number(next());
        break;
      case "--player":
        args.player = next();
        break;
      case "--control":
        args.control = next();
        break;
      case "--expect-verdict":
        args.expectVerdict = next();
        break;
      default:
        throw new Error(`unknown flag ${a}\n\n${usage()}`);
    }
  }
  return args;
}

function validateArgs(args) {
  if (!Number.isInteger(args.repeat) || args.repeat < 1) throw new Error("--repeat must be a positive integer");
  if (!Number.isFinite(args.soakSeconds) || args.soakSeconds < 0) throw new Error("--soak-seconds must be a non-negative number");
  if (args.expectVerdict != null) args.expectVerdict = validateExpectedVerdict(args.expectVerdict);
  return args;
}

function playersToRun(filter) {
  if (filter === "both" || !filter) return PLAYERS;
  if (!PLAYERS.includes(filter)) {
    throw new Error(`--player must be one of ${PLAYERS.join(", ")} or "both", got ${filter}`);
  }
  return [filter];
}

async function callControl(controlBase, action, body = {}) {
  if (!controlBase) {
    return { ok: false, reason: "no --control endpoint supplied; mutation cannot be performed" };
  }
  const url = `${controlBase.replace(/\/$/, "")}/actions/${action}`;
  let res;
  try {
    res = await fetch(url, {
      method: "POST",
      headers: { "content-type": "application/json" },
      body: JSON.stringify(body),
    });
  } catch (err) {
    return { ok: false, reason: `control endpoint unreachable at ${url}: ${err.message}` };
  }
  let parsed = {};
  try {
    parsed = await res.json();
  } catch {
    // A non-JSON body from a refusing endpoint is still a refusal.
  }
  if (!res.ok) {
    return { ok: false, reason: parsed.error || `control refused ${action}: HTTP ${res.status}` };
  }
  return { ok: true, response: parsed };
}

// resolveTargetHeight answers "which encoded height does this leg feed?" --
// the fact kill-rendition's precondition and cap derivation both need, and
// the fact 23-manual-verification-players-phase-6.md's own control case
// shows is fatal to assume. The --control endpoint's GET /leg-map is the
// authority: it started the encoder. Returns null -- never a guess -- when
// it does not resolve.
async function resolveTargetHeight(control, legName) {
  if (!control) return null;
  try {
    const res = await fetch(`${control.replace(/\/$/, "")}/leg-map`);
    if (!res.ok) return null;
    const map = await res.json();
    if (map && map[legName] != null) return { height: map[legName], source: "control GET /leg-map" };
  } catch {
    // An unreachable GET /leg-map falls through to "unresolved" rather than
    // throwing; the scenario then reports blocked-not-failed by name.
  }
  return null;
}

function sleep(ms) {
  return new Promise((resolve) => setTimeout(resolve, ms));
}

async function snapshotOf(page) {
  return page.evaluate(() => window.fluxpackrHarness.snapshot());
}

// window.fluxpackrHarness.snapshot() carries `at` (performance.now()) only
// once, at the top level -- hlsSnapshot()/dashSnapshot() in index.html do
// not repeat it per player. assertions.mjs's elapsedSeconds() reads `.at`
// off whatever it is given, so every per-player sample handed to it needs
// that top-level `at` folded back in, or every elapsed-time computation
// silently becomes NaN (which JSON serializes as null -- if evidence ever
// shows a null duration, this is the first place to look).
function perPlayer(combinedSnapshot, player) {
  return { ...combinedSnapshot[player], at: combinedSnapshot.at };
}

function partitionStartupPlayers(baseline, players) {
  const results = {};
  const active = [];
  for (const player of players) {
    const blocked = startupBlockCheck(perPlayer(baseline, player), player);
    if (blocked) results[player] = blocked;
    else active.push(player);
  }
  return { results, active };
}

// pollUntil calls `evaluateOutcome` after every new snapshot until it
// returns a non-null verdict or `timeoutMs` elapses, at which point the
// evaluator is asked to render its final judgement (its own timeout logic —
// see assertions.mjs — turns "pending forever" into "measured-not-passed"
// once its timeoutSeconds is exceeded, so this loop's timeoutMs is set
// generously above that).
async function pollUntil(page, { intervalMs = 500, timeoutMs, evaluateOutcome }) {
  const started = Date.now();
  const samples = [];
  for (;;) {
    samples.push(await snapshotOf(page));
    const outcome = evaluateOutcome(samples);
    if (outcome && outcome.verdict) return { outcome, samples };
    if (Date.now() - started > timeoutMs) {
      return {
        outcome: outcome && outcome.verdict === null
          ? { verdict: "measured-not-passed", status: "failed", reason: `driver timed out after ${timeoutMs}ms with no evaluator decision`, evidence: {} }
          : outcome,
        samples,
      };
    }
    await sleep(intervalMs);
  }
}

// pollAllPlayers is pollUntil's multi-player sibling, for scenarios where
// one mutation (a bandwidth cap taking effect, an origin-side cut) is
// observed by every player from the same page at once. Running each
// player's own pollUntil loop to completion *before* starting the next
// player's compresses the second player's observation window by however
// long the first player's loop took to decide -- measured directly against
// real Chrome on kill-rendition: hls's loop ran for ~12.5s of real time
// before settling, so dash's "first" sample was already ~12.5s past the
// mutation, leaving it a single late data point instead of its own
// independently-sampled window. One shared poll loop, ticking once and
// evaluating every still-undecided player against its own per-player sample
// history, gives every player the same real-time-dense observation.
async function pollAllPlayers(page, players, { intervalMs = 500, timeoutMs, evaluateOutcome }) {
  const started = Date.now();
  const combinedSamples = [];
  const decided = {};
  for (;;) {
    combinedSamples.push(await snapshotOf(page));
    for (const player of players) {
      if (decided[player]) continue;
      const perSamples = combinedSamples.map((s) => perPlayer(s, player));
      const outcome = evaluateOutcome(player, perSamples);
      if (outcome && outcome.verdict) decided[player] = { outcome, samples: perSamples };
    }
    if (players.every((p) => decided[p])) return decided;
    if (Date.now() - started > timeoutMs) {
      for (const player of players) {
        if (decided[player]) continue;
        const perSamples = combinedSamples.map((s) => perPlayer(s, player));
        decided[player] = {
          outcome: {
            verdict: "measured-not-passed",
            status: "failed",
            reason: `driver timed out after ${timeoutMs}ms with no evaluator decision`,
            evidence: {},
          },
          samples: perSamples,
        };
      }
      return decided;
    }
    await sleep(intervalMs);
  }
}

function playerReady(snap, player) {
  const s = snap[player];
  return s.unsupported || (s.readyState >= 2 && s.currentTime > 0);
}

// waitForPlaybackStarted waits for each player independently rather than
// requiring both hls and dash ready in lockstep, and it never throws: a
// player that is neither ready nor blocked by a page error simply keeps
// waiting until timeoutMs, at which point it is reported blocked (a plain
// startup timeout, distinct from a library defect but the same consequence
// -- no measurement is possible). A player whose bundle threw
// (classifyPageError attributes the page-level exception to it) is marked
// blocked the moment that happens, without waiting out the rest of the
// timeout, and -- the property this exists for -- without blocking the
// *other* player's own wait. `pageErrors` is populated by a `pageerror`
// listener runOneAttempt installs before navigation.
async function waitForPlaybackStarted(page, pageErrors, timeoutMs = 20000) {
  const started = Date.now();
  const blockedReasons = {};
  let snap = null;
  for (;;) {
    snap = await snapshotOf(page);
    for (const player of PLAYERS) {
      if (blockedReasons[player] || playerReady(snap, player)) continue;
      const errors = pageErrors[player];
      if (errors.length > 0) {
        const last = errors[errors.length - 1];
        const library = player === "dash" ? "dashjs" : "hls.js";
        blockedReasons[player] = { reason: `${library} failed to initialize: ${last.message}`, errors: errors.map((e) => e.message) };
      }
    }
    if (PLAYERS.every((p) => blockedReasons[p] || playerReady(snap, p))) break;
    if (Date.now() - started > timeoutMs) {
      for (const player of PLAYERS) {
        if (!blockedReasons[player] && !playerReady(snap, player)) {
          blockedReasons[player] = { reason: `playback did not start within ${timeoutMs}ms`, errors: [] };
        }
      }
      break;
    }
    await sleep(250);
  }
  return { snap, blockedReasons };
}

function pickForcedTarget(baseline, player) {
  const list = player === "hls" ? baseline.hls.levels : baseline.dash.qualities;
  const current = player === "hls" ? baseline.hls.level : baseline.dash.quality;
  if (!list || list.length < 2) return null;
  return current === 0 ? list.length - 1 : 0;
}

// levelIndexForHeight resolves a rendition height to the index the player's own
// switch API takes. Both engines expose their ladder as an array whose position
// *is* that index (hls.js `hls.levels`, dash.js `getBitrateInfoListFor`), which
// is the same correspondence pickForcedTarget relies on.
function levelIndexForHeight(snapshot, player, height) {
  const idx = levelsOf(snapshot, player).findIndex((l) => l.height === height);
  return idx === -1 ? null : idx;
}

// pinToLevel takes a player off adaptive switching and holds it on one rung,
// through the page's own control surface -- hls.nextLevel for hls.js,
// autoSwitchBitrate off plus setQualityFor for dash.js. That is the path
// index.html's buttons use and the path every by-hand run used, so a driven run
// and a hand run are doing the same thing to the player rather than two things
// that resemble each other.
//
// It confirms the pin took rather than assuming it: both snapshots carry
// `auto`, so "adaptive switching is off and we are still on the target rung" is
// observable, and a pin that did not land is a precondition failure rather than
// a scenario result.
async function pinToLevel(page, player, level, targetHeight, timeoutMs = 5000) {
  await page.evaluate(
    ({ player, level }) => {
      if (player === "hls") window.fluxpackrHarness.hls.nextLevel(level);
      else {
        window.fluxpackrHarness.dash.auto(false);
        window.fluxpackrHarness.dash.quality(level);
      }
    },
    { player, level },
  );
  const started = Date.now();
  let last = null;
  for (;;) {
    last = perPlayer(await snapshotOf(page), player);
    if (last.auto === false && heightOf(last, player) === targetHeight) {
      return { pinned: true, level, auto: last.auto, height: heightOf(last, player) };
    }
    if (Date.now() - started > timeoutMs) {
      return { pinned: false, level, auto: last.auto, height: heightOf(last, player) };
    }
    await sleep(250);
  }
}

// unpinToAuto hands the player back to its own ABR, so the next repeat starts
// from the same state the first one did.
async function unpinToAuto(page, player) {
  await page.evaluate((player) => {
    if (player === "hls") window.fluxpackrHarness.hls.auto();
    else window.fluxpackrHarness.dash.auto(true);
  }, player);
}

async function applyBandwidthCap(page, capBps) {
  const client = await page.context().newCDPSession(page);
  const bytesPerSecond = capBps / 8;
  await client.send("Network.emulateNetworkConditions", {
    offline: false,
    downloadThroughput: bytesPerSecond,
    uploadThroughput: bytesPerSecond,
    latency: 0,
  });
}

// --- scenario runners -----------------------------------------------------
// Each returns { hls: outcome, dash: outcome } (an entry may be omitted if
// --player restricted the run to one). An "outcome" always carries `verdict`
// once settled.

async function runAbrSettle(page, control, ctx) {
  const { results, active } = partitionStartupPlayers(ctx.baseline, ctx.players);
  if (active.length === 0) return results;
  const baselines = Object.fromEntries(active.map((p) => [p, perPlayer(ctx.baseline, p)]));
  const decided = await pollAllPlayers(page, active, {
    timeoutMs: 30 * 1000 + 5000,
    evaluateOutcome: (player, samples) =>
      evaluateAbrSettle({
        player,
        baseline: baselines[player],
        samples,
        timeoutSeconds: 30,
      }),
  });
  for (const player of active) results[player] = { ...decided[player].outcome, samples: decided[player].samples };
  return results;
}

async function runForcedSwitch(page, control, ctx) {
  const { results, active } = partitionStartupPlayers(ctx.baseline, ctx.players);
  for (const player of active) {
    const base = perPlayer(ctx.baseline, player);
    const target = pickForcedTarget(ctx.baseline, player);
    if (target === null) {
      results[player] = { verdict: "blocked-not-failed", status: "blocked", reason: `${player} manifest carries fewer than two levels; no switch to force` };
      continue;
    }
    await page.evaluate(
      ({ player, target }) => {
        if (player === "hls") window.fluxpackrHarness.hls.nextLevel(target);
        else {
          window.fluxpackrHarness.dash.auto(false);
          window.fluxpackrHarness.dash.quality(target);
        }
      },
      { player, target },
    );
    const callSnapshot = perPlayer(await snapshotOf(page), player);
    const timeoutSeconds = SWITCH_SETTLE_TIMEOUT_SECONDS;
    const { outcome, samples } = await pollUntil(page, {
      timeoutMs: timeoutSeconds * 1000 + 5000,
      evaluateOutcome: (all) =>
        evaluateForcedSwitch({
          player,
          targetLevel: target,
          baseline: base,
          callSnapshot,
          samples: all.map((s) => perPlayer(s, player)),
          timeoutSeconds,
        }),
    });
    // Restore auto mode so the next attempt/scenario starts from a known state.
    await page.evaluate((player) => {
      if (player === "hls") window.fluxpackrHarness.hls.auto();
      else window.fluxpackrHarness.dash.auto(true);
    }, player);
    results[player] = { ...outcome, target, samples: samples.map((s) => perPlayer(s, player)) };
  }
  return results;
}

async function runDvrSeek(page, control, ctx) {
  const { results, active } = partitionStartupPlayers(ctx.baseline, ctx.players);
  for (const player of active) {
    // Freshly taken right before this player's own seek -- ctx.baseline was
    // captured once at attempt start, before either player's turn. On a live
    // DVR window that moves forward every second, reusing it for the second
    // player processed is stale by however long the first player's turn
    // took (including its own settle sleep): measured directly, that made a
    // working dash.js seek look ~6s short of a target computed from a
    // window that had already slid forward by the time the seek actually
    // ran.
    const base = perPlayer(await snapshotOf(page), player);
    if (!base.seekable) {
      results[player] = { verdict: "blocked-not-failed", status: "blocked", reason: `${player} reported no seekable range yet` };
      continue;
    }
    const span = base.seekable.end - base.seekable.start;
    const offsetSeconds = Math.min(20, span * 0.3);
    // The absolute currentTime this offset should land on. hls.js's video
    // element seeks in this same absolute coordinate space. dash.js's public
    // MediaPlayer#seek(value) does not: its own doc comment states "value
    // should be relative to DVRWindow.start" -- passing the absolute time
    // there sends it looking for a position outside the DVR window entirely,
    // which is indistinguishable from "seek did nothing" until this is
    // known. Verified directly: passing the absolute time made dash.js's
    // currentTime keep advancing at the live edge as if seek() were never
    // called; passing offsetSeconds (this fix) lands it correctly.
    const targetTime = base.seekable.start + offsetSeconds;
    await page.evaluate(
      ({ player, offsetSeconds, targetTime }) => {
        if (player === "dash") window.fluxpackrHarness.dash.seek(offsetSeconds);
        // hls.js has no separate seek API of its own -- the native element's
        // currentTime *is* its seek mechanism, resolved against hls.js's own
        // seekable range (README.md's "never mutate the video element" rule
        // is about switching renditions, which has dedicated player APIs;
        // seeking does not) -- and it seeks in absolute time, not an offset.
        else document.getElementById("v-hls").currentTime = targetTime;
      },
      { player, offsetSeconds, targetTime },
    );
    const atSeek = perPlayer(await snapshotOf(page), player);
    const timeoutSeconds = 10;
    const { outcome, samples } = await pollUntil(page, {
      timeoutMs: timeoutSeconds * 1000 + 5000,
      evaluateOutcome: (all) => evaluateDvrSeek({
        player,
        before: base,
        atSeek,
        samples: all.map((s) => perPlayer(s, player)),
        targetTime,
        timeoutSeconds,
      }),
    });
    results[player] = {
      ...outcome,
      samples: [atSeek, ...samples.map((s) => perPlayer(s, player))],
    };
  }
  return results;
}

function bothBlocked(players, reason) {
  const out = {};
  for (const player of players) out[player] = blockedNotFailedVerdict(reason);
  return out;
}

// runRecoveryScenario is encoder-restart's and reconfiguration's shared
// shape: both mutate the whole feed (every rendition equally).
// encoder-restart's precondition is only that the player was genuinely
// playing -- not still mid-startup -- when the mutation landed
// (evaluateStablePlayback, requireStableBaseline, on by default), and its
// recovery claim is the default evaluateRecoveryAfterMutation: currentTime
// advances past the mutation with no fatal error and no freeze.
// reconfiguration asks a stronger precondition (evaluateRungStable,
// requireRungStablePrecondition -- see its doc comment) so the "was this
// player already stable before the boundary" evidence it records is
// honest, and a stronger, scenario-specific recovery claim of its own
// (recoveryEvaluator = evaluateReconfigurationRecovery, see its doc comment
// for why a rank prediction was retired in favor of "advanced, unchanged
// counters, on a rendition from the new ladder, with a fragment request
// after the boundary"). kill-rendition needs a stronger, leg-specific
// precondition still and is its own dedicated function below.
async function runRecoveryScenario(page, control, ctx, {
  mutate,
  restore,
  freezeSeconds = 8,
  requireStableBaseline = true,
  requireRungStablePrecondition = false,
  // How much flat rung the precondition demands, when it is asking about the
  // rung at all. null means "the same as stabilizeSeconds", which is what
  // evaluateRungStable did before this was a separate number; 0 means
  // "record the rung, require only that it is known and playing". See
  // evaluateRungStable's comment for the measurement that made the two worth
  // separating.
  requireRungHeldSeconds = null,
  stabilizeSeconds = 4,
  // How long the precondition may wait in total. It is derived rather than
  // fixed because the two numbers are not independent: the precondition has
  // to observe stabilizeSeconds of *held* rung inside this window, so a fixed
  // total silently pays for a longer hold out of the convergence budget. At a
  // fixed 20s, the 4s default left 16s for ABR to converge while
  // reconfiguration's 8s hold left only 12s -- the stricter precondition
  // quietly halved its own room, which is why it blocked a player that was
  // going to settle. Deriving it keeps the convergence budget constant
  // instead, and the default of stabilizeSeconds + 16 reproduces exactly the
  // 20s every already-green scenario runs with today.
  stableTimeoutSeconds = null,
  // (player, {baseline, mutateSnapshot, samples, freezeSeconds, timeoutSeconds}) => outcome.
  // Defaults to evaluateRecoveryAfterMutation with no expectedHeight.
  recoveryEvaluator = null,
}) {
  const { results, active } = partitionStartupPlayers(ctx.baseline, ctx.players);
  if (active.length === 0) return results;

  let readyPlayers = active;
  const stablePrecondition = {};
  if (requireStableBaseline) {
    const stableTimeout = stableTimeoutSeconds ?? stabilizeSeconds + 16;
    const decided = await pollAllPlayers(page, active, {
      timeoutMs: stableTimeout * 1000 + 5000,
      evaluateOutcome: (player, samples) =>
        requireRungStablePrecondition
          ? evaluateRungStable({
              baseline: perPlayer(ctx.baseline, player),
              samples,
              player,
              stabilizeSeconds,
              requireHeldSeconds: requireRungHeldSeconds,
              timeoutSeconds: stableTimeout,
            })
          : evaluateStablePlayback({
              baseline: perPlayer(ctx.baseline, player),
              samples,
              stabilizeSeconds,
              timeoutSeconds: stableTimeout,
            }),
    });
    readyPlayers = [];
    for (const player of active) {
      const { outcome } = decided[player];
      stablePrecondition[player] = outcome;
      if (outcome.verdict === "passed") {
        readyPlayers.push(player);
      } else {
        results[player] = {
          verdict: "blocked-not-failed",
          status: "blocked",
          reason: `precondition not met before the mutation: ${outcome.reason}`,
          precondition: { stableBaseline: outcome },
        };
      }
    }
    if (readyPlayers.length === 0) return results;
  }

  const mutation = await mutate();
  if (!mutation.ok) {
    for (const player of readyPlayers) {
      results[player] = {
        verdict: "blocked-not-failed",
        status: "blocked",
        reason: mutation.reason,
        precondition: requireStableBaseline ? { stableBaseline: stablePrecondition[player] } : undefined,
      };
    }
    return results;
  }
  const mutateSnapshotAll = await snapshotOf(page);
  const timeoutSeconds = 40;
  const mutateSnapshots = Object.fromEntries(readyPlayers.map((p) => [p, perPlayer(mutateSnapshotAll, p)]));
  const evaluateOutcome = (player, args) =>
    recoveryEvaluator
      ? recoveryEvaluator(player, args)
      : evaluateRecoveryAfterMutation({ player, ...args });
  const decided = await pollAllPlayers(page, readyPlayers, {
    timeoutMs: timeoutSeconds * 1000 + 5000,
    evaluateOutcome: (player, samples) =>
      evaluateOutcome(player, {
        baseline: perPlayer(ctx.baseline, player),
        mutateSnapshot: mutateSnapshots[player],
        samples,
        freezeSeconds,
        timeoutSeconds,
      }),
  });
  for (const player of readyPlayers) {
    results[player] = {
      ...decided[player].outcome,
      samples: decided[player].samples,
      precondition: requireStableBaseline ? { stableBaseline: stablePrecondition[player] } : undefined,
    };
  }
  if (restore) await restore();
  return results;
}

// runKillRendition is its own dedicated implementation, not a
// runRecoveryScenario call, because its precondition is stronger than
// "playback was stable": the leg about to be cut must actually be the
// rendition in use, or the run measures the control case
// (23-manual-verification-players-phase-6.md's own words: "a dead rendition
// costs a player nothing unless it is the rendition in use") rather than
// the scenario. Steps, in order, all recorded in the returned
// `precondition` object per player:
//
//   1. resolve which encoded height the lo leg feeds (resolveTargetHeight);
//   2. derive (or accept an explicit) bandwidth cap that sits strictly below
//      the next rung up from that height (deriveCapBps);
//   3. apply the cap and wait for `auto` to settle exactly on that height
//      (evaluateAbrSettle with expectedHeight) -- reusing its stabilization
//      logic rather than a sleep;
//   4. **pin** the settled player to that rung through the page's own control
//      surface, and confirm from the next snapshot that `auto` went false and
//      the height held. A settle alone leaves adaptive switching on, which
//      makes the rung a preference rather than a constraint and leaves the
//      player free to escape upward the moment it dies -- measured: hls.js
//      finished at 360 against a settled 180. Steps 3 and 4 are both needed
//      and neither substitutes for the other: the settle proves the player is
//      *on* the leg, the pin makes it *stay*;
//   5. only once settled and pinned does the leg actually get cut, and only
//      for the players that got through both -- a player that never got there
//      is blocked-not-failed and is never handed to the recovery evaluator at
//      all, so it cannot come out "passed" by accident
//      (killRenditionPreconditionVerdict, mutation-checked in
//      assertions.test.mjs).
async function runKillRendition(page, control, ctx) {
  const legName = "lo";
  const { results, active } = partitionStartupPlayers(ctx.baseline, ctx.players);
  if (active.length === 0) return results;

  const resolved = await resolveTargetHeight(control, legName);
  if (!resolved) {
    const reason = `no rendition mapping available for leg "${legName}"; the --control endpoint must serve GET /leg-map`;
    for (const player of active) results[player] = blockedNotFailedVerdict(reason);
    return results;
  }
  const { height: targetHeight, source: mappingSource } = resolved;

  let levels = null;
  for (const player of active) {
    const candidate = levelsOf(perPlayer(ctx.baseline, player), player);
    if (candidate && candidate.length > 0) {
      levels = candidate;
      break;
    }
  }
  const capBps = levels ? deriveCapBps(levels, targetHeight) : null;
  const capSource = "derived from the served ladder";
  if (capBps == null) {
    const reason = `could not derive a bandwidth cap for the ${targetHeight}p rendition from the served ladder (is it the top rung, or was no manifest parsed yet?)`;
    for (const player of active) results[player] = blockedNotFailedVerdict(reason);
    return results;
  }
  await applyBandwidthCap(page, capBps);

  const settleTimeoutSeconds = 30;
  const settleDecided = await pollAllPlayers(page, active, {
    timeoutMs: settleTimeoutSeconds * 1000 + 5000,
    evaluateOutcome: (player, samples) =>
      evaluateAbrSettle({
        player,
        baseline: perPlayer(ctx.baseline, player),
        samples,
        expectedHeight: targetHeight,
        timeoutSeconds: settleTimeoutSeconds,
      }),
  });

  const settledPlayers = [];
  for (const player of active) {
    const gate = killRenditionPreconditionVerdict(settleDecided[player].outcome, { leg: legName, targetHeight });
    const precondition = {
      leg: legName,
      targetHeight,
      mappingSource,
      capBps,
      capSource,
      met: gate.met,
      settleEvidence: settleDecided[player].outcome.evidence,
    };
    if (!gate.met) {
      results[player] = { ...gate, precondition, samples: settleDecided[player].samples };
      continue;
    }
    settledPlayers.push(player);
    results[player] = { precondition };
  }
  if (settledPlayers.length === 0) return results;

  // Step 3.5: pin, before anything is cut.
  //
  // The cap-and-settle above leaves adaptive switching enabled, so a settled
  // player is one that *chose* the target rung and can still choose otherwise
  // the moment the rung dies. It does: the run this scenario was last
  // reconciled against records hls.js finishing at height 360 against a settled
  // height of 180. That is a real measurement of recovery under adaptive
  // switching with one rung dead -- it is just not what "tolerating a dead
  // rendition" names, and this scenario's own comment is unusually clear that
  // the precondition is the whole point: a dead rendition costs a player
  // nothing unless it is the rendition in use.
  //
  // Every by-hand run pinned, through index.html's buttons. That is why the
  // hand runs and the automated run disagreed and why the disagreement was
  // recorded for weeks as a contradiction about the *product*: two scenarios
  // were being compared as one. Pinning here makes them one scenario. The cap
  // and the settle stay -- confirming the player is on the leg about to be cut
  // is still work the pin does not do, since pinning to a rung it never reached
  // would measure a switch rather than a loss.
  const pinnedPlayers = [];
  for (const player of settledPlayers) {
    const snap = perPlayer(await snapshotOf(page), player);
    const level = levelIndexForHeight(snap, player, targetHeight);
    if (level == null) {
      const gate = blockedNotFailedVerdict(
        `cannot pin ${player} to the ${targetHeight}p rendition: no level in its own ladder reports that height`,
        { levels: levelsOf(snap, player) },
      );
      results[player] = { ...gate, precondition: { ...results[player].precondition, met: false, pinned: null } };
      continue;
    }
    const pin = await pinToLevel(page, player, level, targetHeight);
    if (!pin.pinned) {
      const gate = blockedNotFailedVerdict(
        `pinning ${player} to level ${level} (${targetHeight}p) did not take: auto=${pin.auto}, height=${pin.height}`,
        pin,
      );
      results[player] = { ...gate, precondition: { ...results[player].precondition, met: false, pinned: pin } };
      continue;
    }
    results[player] = { precondition: { ...results[player].precondition, pinned: pin } };
    pinnedPlayers.push(player);
  }
  if (pinnedPlayers.length === 0) return results;
  const settledPinnedPlayers = pinnedPlayers;

  const mutation = await callControl(control, "cut-rendition", { rendition: legName });
  if (!mutation.ok) {
    for (const player of settledPinnedPlayers) {
      results[player] = { ...results[player], verdict: "blocked-not-failed", status: "blocked", reason: mutation.reason };
    }
    for (const player of settledPinnedPlayers) await unpinToAuto(page, player);
    return results;
  }
  const mutateSnapshotAll = await snapshotOf(page);
  const timeoutSeconds = 40;
  // Wider than the other recovery scenarios' default: 23-manual-
  // verification-players-phase-6.md records both players still frozen at
  // 34-49s of observation, with no sign of recovering on their own while the
  // leg stays down (unlike an encoder restart or a reconfiguration, which
  // are transient by construction). A short window here would call "still
  // coasting on buffer" the same thing as "genuinely tolerating the loss".
  const freezeSeconds = 30;
  // How long after the cut the freeze may still begin. The default onset
  // allowance is 4s, and at freezeSeconds = 30 that made this scenario's
  // assertion unable to fail: a pass latched at 34s while a freeze starting
  // later than 4s past the cut was not detectable until onset + 30s. The one
  // measurement there is puts onset at 8.3s -- dash.js advanced ~8.3s and then
  // held currentTime for 52 consecutive samples, needing 38.3s to detect
  // against a pass that landed at 34.26s. 10s is that measurement with room
  // above it, and it is also the largest value the 40s budget admits: the floor
  // it produces is 30 + 10 = 40, exactly timeoutSeconds, which
  // unfailableWindowVerdict is the check on.
  //
  // The floor is not what catches the measured shape any more -- the stall gate
  // in evaluateRecoveryAfterMutation does that, and does it at ~13s rather than
  // at 40s. This is the second line: it is what stops a *pass* being issued in
  // the interval where a freeze is real and not yet provable.
  const maxOnsetSeconds = 10;
  const mutateSnapshots = Object.fromEntries(settledPinnedPlayers.map((p) => [p, perPlayer(mutateSnapshotAll, p)]));
  const decided = await pollAllPlayers(page, settledPinnedPlayers, {
    timeoutMs: timeoutSeconds * 1000 + 5000,
    evaluateOutcome: (player, samples) =>
      evaluateRecoveryAfterMutation({
        player,
        baseline: perPlayer(ctx.baseline, player),
        mutateSnapshot: mutateSnapshots[player],
        samples,
        freezeSeconds,
        maxOnsetSeconds,
        timeoutSeconds,
      }),
  });
  // Whether the pin *survived* the cut is part of the verdict. Measured on the first run of the pinned
  // scenario: hls.js was pinned at level 0 / 180p with auto false, the leg was
  // cut, and it finished the attempt at auto true -- its own error handling
  // drops manual level selection and returns to adaptive when the selected
  // level stops loading. So the escape hls.js took under a bandwidth cap is not
  // an artifact of the cap; it is what hls.js does.
  //
  // Continued playback after that escape is useful evidence, but it does not
  // prove the scenario's narrower claim: tolerating the dead rendition while
  // pinned to it. killRenditionOutcome therefore fails closed on an escape.
  for (const player of settledPinnedPlayers) {
    const samples = decided[player].samples;
    const outcome = decided[player].outcome;
    const last = samples.length > 0 ? samples[samples.length - 1] : null;
    const atEnd = last
      ? { auto: last.auto, height: heightOf(last, player), held: last.auto === false && heightOf(last, player) === targetHeight }
      : null;
    const atCut = results[player].precondition.pinned;
    const graded = killRenditionOutcome(outcome, { targetHeight, atCut, atEnd });
    results[player] = {
      ...graded,
      pin: { atCut, atEnd },
      samples,
      precondition: results[player].precondition,
    };
  }
  await callControl(control, "restore-rendition", { rendition: legName });
  for (const player of settledPinnedPlayers) await unpinToAuto(page, player);
  return results;
}

async function runEncoderRestart(page, control, ctx) {
  return runRecoveryScenario(page, control, ctx, {
    mutate: async () => {
      const stopped = await callControl(control, "stop-encoder");
      if (!stopped.ok) return stopped;
      await sleep(6000); // let the outage register before restarting
      return callControl(control, "restart-encoder");
    },
    restore: null,
    freezeSeconds: 8,
  });
}

async function runReconfiguration(page, control, ctx) {
  // A ladder whose three heights are all *different from the starting
  // ladder's* (640x360 / 480x270 / 320x180, the harness's default), and all
  // below the 640x360 test source so no leg upscales. Until 2026-09-21 this
  // asked for the starting sizes themselves, so the "reconfiguration" was an
  // encoder restart at the same format: no Configuration boundary a player
  // could see, and the recovery verdict's "decoding a rendition from the new
  // ladder" was satisfied by any height at all. Disjoint heights make that
  // check a real one, and they are what exposes #224 in this lane's own
  // evidence: after the boundary the manifest's rung label still reads the
  // old ladder while decodedHeight reads the new one.
  const sizes = { hi: "534x300", mid: "426x240", lo: "256x144" };
  // The set of heights the *new* ladder actually encodes -- what
  // evaluateReconfigurationRecovery checks the post-boundary rendition
  // against, not a per-player rank prediction (see its doc comment for why
  // rank is not preserved across this mutation).
  const newHeights = heightsFromSizes(sizes);
  return runRecoveryScenario(page, control, ctx, {
    mutate: () => callControl(control, "reconfigure-encoder", { sizes }),
    restore: null,
    freezeSeconds: 8,
    // Still asks for a genuinely steady pre-mutation rung (evaluateRungStable,
    // longer than runRecoveryScenario's 4s default so the "was this player
    // already stable" evidence recorded per attempt is honest) -- not because
    // anything downstream predicts a rank from it anymore, but because a
    // player still mid-startup when the mutation lands is not evidence about
    // surviving a reconfiguration boundary either.
    requireRungStablePrecondition: true,
    // The rung is recorded, not required to be flat: dash.js's ABR
    // oscillates on the uncapped connection this scenario runs over, and no
    // amount of waiting makes it hold one height for 8s. The measurement and
    // the reasoning are in evaluateRungStable's comment. stabilizeSeconds
    // stays 8 because it still sets how long the precondition is willing to
    // watch before deciding.
    stabilizeSeconds: 8,
    requireRungHeldSeconds: 0,
    // 8s of observation plus 32s of room, matching the recovery side's own
    // 40s. Kept generous rather than trimmed to the derived default (8 + 16)
    // because the precondition only gates *when the mutation is applied* --
    // spending seconds here changes nothing about what
    // evaluateReconfigurationRecovery then asserts.
    stableTimeoutSeconds: 40,
    recoveryEvaluator: (player, args) => evaluateReconfigurationRecovery({ player, newHeights, ...args }),
  });
}

const SCENARIO_RUNNERS = {
  "abr-settle": runAbrSettle,
  "forced-switch": runForcedSwitch,
  "kill-rendition": runKillRendition,
  "encoder-restart": runEncoderRestart,
  reconfiguration: runReconfiguration,
  "dvr-seek": runDvrSeek,
};

// captureBaseline folds waitForPlaybackStarted's per-player blocked verdict
// straight into the baseline snapshot, as `_startupBlocked`/
// `_startupBlockedErrors` on that player's own sub-object -- perPlayer()
// spreads it through untouched, so startupBlockCheck sees it exactly where
// every existing base.unsupported check already looks.
async function captureBaseline(page, pageErrors) {
  const { snap, blockedReasons } = await waitForPlaybackStarted(page, pageErrors);
  for (const player of PLAYERS) {
    const blocked = blockedReasons[player];
    if (blocked) {
      snap[player] = { ...snap[player], _startupBlocked: blocked.reason, _startupBlockedErrors: blocked.errors };
    }
  }
  return snap;
}

async function runOneAttempt(browser, args, attempt) {
  const context = await browser.newContext();
  try {
    const page = await context.newPage();
    // pageErrors collects every uncaught page-level exception for the whole
    // attempt, classified by classifyPageError as soon as it fires -- captured
    // here (not inside captureBaseline) so a library defect during the
    // startup wait and one during the scenario itself are recorded the same
    // way, from one listener installed before navigation ever starts.
    const pageErrors = { hls: [], dash: [], other: [] };
    page.on("pageerror", (err) => {
      const owner = classifyPageError(err);
      pageErrors[owner].push({ message: err.message, at: Date.now() });
    });
    // Only abr-settle gets a cap pre-applied before navigation. kill-rendition
    // establishes an uncapped baseline first (it needs the served ladder's
    // real levels/bitrates to resolve the lo leg's height and derive a cap
    // that actually targets it -- see runKillRendition/deriveCapBps), and
    // encoder-restart/reconfiguration mutate the whole feed and use no cap at
    // all.
    const preNavCapBps = args.scenario === "abr-settle" ? DEFAULT_CAP_BPS : null;
    if (preNavCapBps) await applyBandwidthCap(page, preNavCapBps);

    await page.goto(playerPageUrl(args.baseUrl, args.channel), {
      waitUntil: "domcontentloaded",
    });
    await page.waitForFunction(() => Boolean(window.fluxpackrHarness), { timeout: 15000 });

    const baseline = await captureBaseline(page, pageErrors);
    const players = playersToRun(args.player);
    const runner = SCENARIO_RUNNERS[args.scenario];
    const ctx = { players, baseline, control: args.control };
    const outcome = await runner(page, args.control, ctx);
    return { attempt, preNavCapBps, baseline, outcome };
  } finally {
    await context.close();
  }
}

function inconclusiveAttempt(args, attempt, err) {
  const reason = `attempt ${attempt} raised before producing a scenario verdict: ${err.stack || err}`;
  const outcome = Object.fromEntries(
    playersToRun(args.player).map((player) => [player, inconclusiveHarnessVerdict(reason)]),
  );
  return { attempt, preNavCapBps: null, baseline: null, outcome, harnessError: reason };
}

async function main() {
  const args = validateArgs(parseArgs(process.argv.slice(2)));
  if (args.help) {
    process.stdout.write(usage());
    process.exitCode = 0;
    return;
  }
  if (!args.baseUrl || !args.channel || !args.scenario) {
    process.stderr.write(`--base-url, --channel and --scenario are required\n\n${usage()}`);
    process.exitCode = 2;
    return;
  }
  if (!SCENARIOS.includes(args.scenario)) {
    process.stderr.write(
      `unknown scenario "${args.scenario}"; valid scenarios are: ${SCENARIOS.join(", ")}\n`,
    );
    process.exitCode = 2;
    return;
  }
  if (needsControl(args.scenario) && !args.control) {
    process.stderr.write(
      `warning: scenario "${args.scenario}" needs --control; running without it will report blocked-not-failed\n`,
    );
  }

  // Before Chrome is launched, and before --repeat multiplies the wait. This
  // driver measures an origin somebody already started (README.md, "Running
  // it") and starts none of it itself, so a dead --base-url is an ordinary way
  // to run it, not an exotic one -- and it used to answer with a Playwright
  // stack trace pointing into runOneAttempt for a condition that is not about
  // this file at all. `make conformance`'s curl guard and drive-safari.py's
  // preflight_reason are the same check for the same posture.
  const pageUrl = playerPageUrl(args.baseUrl, args.channel);
  const preflight = await preflightReason(pageUrl);
  if (preflight !== null) {
    process.stderr.write(`the player page is not loadable: ${preflight}\n${originDownHint()}`);
    process.exitCode = 1;
    return;
  }

  let browser;
  try {
    browser = await chromium.launch({
      channel: "chrome",
      headless: true,
      args: ["--autoplay-policy=no-user-gesture-required", "--mute-audio"],
    });
  } catch (err) {
    process.stderr.write(
      "Could not launch Google Chrome via Playwright's {channel: 'chrome'}.\n" +
        "This driver never falls back to Playwright's bundled Chromium (see .npmrc and README.md) -- " +
        "install Google Chrome, or point PATH/PLAYWRIGHT at a machine that has it.\n" +
        `Underlying error: ${err.message}\n`,
    );
    process.exitCode = 1;
    return;
  }

  const attempts = [];
  const startedAt = new Date();
  const soakDeadline = Date.now() + args.soakSeconds * 1000;
  let harnessError = null;
  try {
    for (let attempt = 1; attempt <= args.repeat || Date.now() < soakDeadline; attempt++) {
      try {
        attempts.push(await runOneAttempt(browser, args, attempt));
      } catch (err) {
        if (args.soakSeconds === 0) throw err;
        attempts.push(inconclusiveAttempt(args, attempt, err));
        // A control scenario may have failed between opposite mutations. Its
        // origin state is then unknown, so preserve the report and stop rather
        // than manufacturing later attempts against a possibly cut leg or
        // stopped encoder. Player-only scenarios can safely open a fresh
        // context and continue gathering evidence.
        if (needsControl(args.scenario)) {
          harnessError = `control scenario stopped after attempt ${attempt} raised; origin state may be between opposite mutations`;
          break;
        }
        await sleep(1000); // avoid a hot loop on a persistent browser failure
      }
    }
  } finally {
    await browser.close();
  }

  const players = playersToRun(args.player);
  const perPlayerVerdicts = {};
  for (const player of players) {
    perPlayerVerdicts[player] = attempts.map((a) => a.outcome[player]?.verdict).filter(Boolean);
  }
  const overall = combineVerdicts(players.flatMap((p) => perPlayerVerdicts[p]));

  const finishedAt = new Date();
  const soak = soakCompletion({
    soakSeconds: args.soakSeconds,
    startedAtMs: startedAt.getTime(),
    finishedAtMs: finishedAt.getTime(),
    harnessError,
  });
  const report = {
    scenario: args.scenario,
    baseUrl: args.baseUrl,
    channel: args.channel,
    control: args.control || null,
    repeat: args.repeat,
    soakSeconds: args.soakSeconds,
    attemptCount: attempts.length,
    players,
    startedAt: startedAt.toISOString(),
    finishedAt: finishedAt.toISOString(),
    durationSeconds: (finishedAt - startedAt) / 1000,
    soak,
    at: finishedAt.toISOString(),
    attempts,
    overall,
  };
  // process.exitCode (not process.exit()) below is deliberate: process.exit()
  // terminates the process immediately, and Node's own docs are explicit that
  // this can truncate output still queued for a non-TTY stdout -- writes to a
  // pipe are asynchronous, unlike a regular file or a TTY. Measured directly:
  // the JSON above regularly exceeds one pipe buffer (64KiB) at --repeat 3,
  // and internal/live/player_live_test.go captures this process's stdout
  // through exactly such a pipe (os/exec with a non-*os.File Writer). A
  // process.exit(0) here reproduced "unexpected end of JSON input" with the
  // tail of the report cut off at exactly 65536 bytes; setting exitCode and
  // letting main() return lets the event loop drain the write before the
  // process exits on its own (nothing else -- Chrome is already closed --
  // keeps it alive).
  process.stdout.write(JSON.stringify(report, null, 2) + "\n");

  const expectation = outcomeForRun(overall, args.expectVerdict, soak);
  process.stderr.write(expectation.message + "\n");
  process.exitCode = expectation.ok ? 0 : 1;
}

main().catch((err) => {
  process.stderr.write(`${err.stack || err}\n`);
  process.exitCode = 1;
});
