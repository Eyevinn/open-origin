#!/usr/bin/env node
// hack/player/drive.mjs — drive real Chrome through hack/player's page, or
// hack/viewer's with --page viewer, and judge the result with assertions.mjs's
// pure state machine.
//
// Every decision about what counts as passed/failed lives in assertions.mjs
// and is unit-tested there without a browser (see assertions.test.mjs and
// `make player-driver-check`). This file only does browser plumbing: launch,
// navigate, poll `window.openOriginHarness.snapshot()`, call the player's own
// switch/seek APIs, optionally call an origin-side --control endpoint, and
// print the JSON result.
//
// Usage:
//
//   node hack/player/drive.mjs --base-url http://127.0.0.1:8000 \
//     --channel ladder --scenario abr-settle [--origin http://127.0.0.1:8081] [--repeat 3] \
//     [--player hls|dash|both] [--dash-mpd timeline|manifest] [--control URL] \
//     [--expect-verdict measured-not-passed] [--soak-seconds N] [--page player|viewer]
//
// Scenarios: abr-settle, forced-switch, kill-rendition, encoder-restart,
// reconfiguration, dvr-seek, thumbnails, pdt-step, play-programme, start-over,
// start-over-behind, node-restart.
// An unknown --scenario fails immediately with this list.
//
// node-restart (#2400) presses POST <node-control>/api/node/restart, the
// node's own control listener and not --control's rig, mid-playback, or with
// --observe watches a press something else makes, and judges the player across
// it; --programme start-over|play-programme plays that programme instead of the
// live edge.
//
// --control protocol (only used by kill-rendition, encoder-restart,
// reconfiguration, thumbnails, pdt-step; see README.md "Driving an origin mutation" for the full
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

import { readFileSync, realpathSync } from "node:fs";
import { fileURLToPath } from "node:url";
import { dirname, join } from "node:path";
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
  evaluatePDTStepRecovery,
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
  imageSheetsOfLastPeriod,
  tileMidpoints,
  judgeThumbnail,
  evaluateThumbnailPoints,
  thumbnailFraction,
  PROGRAMME_SCENARIOS,
  SEGMENT_DURATION_SECONDS,
  pickProgramme,
  evaluateProgrammeEnded,
  evaluateNodeRestart,
  parseGoDuration,
  segmentSecondsOf,
  firstVariantOf,
  pressOutcomeBoundSeconds,
  runVerdict,
  loadNotStarted,
  attemptOfLoads,
  NOT_STARTED_WINDOW_OVER,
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
const HARNESS_SURFACE = "window.openOriginHarness";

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

// The DASH documents index.html can hand dash.js: timeline.mpd, its default,
// or manifest.mpd, which a PDT channel serves as its SegmentTimeline (#1343)
// and any other channel as $Number$.
const DASH_MPDS = ["timeline", "manifest"];

// The pages this driver drives: hack/player's, which plays hls.js and dash.js
// side by side, and hack/viewer's (#2395), which plays one engine at a time, the
// one its <select> names, so --player both is one load per player there. The
// viewer's harness probes start only on ?harness; its addresses are hashes.
const PAGES = ["player", "viewer"];
// The scenarios hack/viewer's page can run (hack/player/README.md, "--page
// viewer"): the ones that read only snapshot(). abr-settle is its "live".
const VIEWER_SCENARIOS = ["abr-settle", "start-over", "play-programme", "node-restart"];

// pageScenarioRefusal names why --page cannot run the scenario, or null.
function pageScenarioRefusal(page, scenario) {
  if (page !== "viewer" || VIEWER_SCENARIOS.includes(scenario)) return null;
  return `--page viewer runs only ${VIEWER_SCENARIOS.join(", ")}; "${scenario}" needs hack/player's page`;
}
const VIEWER_ENGINES = { hls: "hlsjs", dash: "dash" };

// mpdQuery is the page's `mpd` parameter, which both pages read the same way.
function mpdQuery(dashMpd) {
  return dashMpd === "timeline" ? "" : `&mpd=${encodeURIComponent(dashMpd)}`;
}

// DEFAULT_ORIGIN is the node's default public listener, which index.html reads when
// the page is given no origin=.
const DEFAULT_ORIGIN = "http://127.0.0.1:8081";

// deliveryBase is where this run reads the channel's documents itself: the player
// page's players fetch the origin straight (--origin), the viewer's own proxy is
// its --base-url.
function deliveryBase(args) {
  return (args.page === "viewer" ? args.baseUrl : args.origin ?? DEFAULT_ORIGIN).replace(/\/$/, "");
}

function viewerPageUrl(baseUrl, dashMpd = "timeline") {
  return `${baseUrl.replace(/\/$/, "")}/?harness${mpdQuery(dashMpd)}`;
}

// viewerHash is hack/viewer's address for the channel live or one programme,
// its `from` as the list spells it (hack/viewer/viewer.mjs hashFor).
function viewerHash(channel, programme = null) {
  return programme ? `#${channel}/${programme.from}` : `#${channel}`;
}

function pageUrl(args, programme = null) {
  return args.page === "viewer" ? viewerPageUrl(args.baseUrl, args.dashMpd) : playerPageUrl(args.baseUrl, args.channel, args.dashMpd, programme, deliveryBase(args));
}

function playerPageUrl(baseUrl, channel, dashMpd = "timeline", programme = null, origin) {
  const from = programme ? `&programme=${encodeURIComponent(programme.from)}` : "";
  return `${baseUrl.replace(/\/$/, "")}/?channel=${encodeURIComponent(channel)}&origin=${encodeURIComponent(origin)}${mpdQuery(dashMpd)}${from}`;
}

// chooseProgramme asks the origin's programme list for the
// programme a programme scenario plays (assertions.mjs's pickProgramme), and
// waits as it says until one is due. Asked once per attempt, so each attempt
// plays a programme inside the window at the time it starts. A list that names
// none within timeoutMs is a reason, not a throw: the attempt is then blocked.
async function chooseProgramme(args, kind, timeoutMs = 60000, segmentSeconds = SEGMENT_DURATION_SECONDS) {
  const url = `${deliveryBase(args)}/channels/${encodeURIComponent(args.channel)}/programmes`;
  const deadline = Date.now() + timeoutMs;
  let reason = "the programme list was never read";
  while (Date.now() < deadline) {
    try {
      const res = await fetch(url);
      if (!res.ok) reason = `GET ${url} answered ${res.status}`;
      else {
        const pick = pickProgramme(await res.json(), kind, Date.now(), segmentSeconds);
        if (pick.programme) return { programme: pick.programme };
        reason = pick.reason;
        await sleep(Math.min(pick.waitMs, deadline - Date.now()));
        continue;
      }
    } catch (err) {
      reason = `GET ${url} failed: ${err.message}`;
    }
    await sleep(1000);
  }
  return { reason: `no ${kind} programme to play within ${timeoutMs}ms: ${reason}` };
}

// Names why the player page cannot be loaded, or returns null if it can.
// Run before Chrome is launched: a dead --base-url is an ordinary way to run
// this driver, and it deserves a named answer, not a Playwright stack trace.
async function preflightReason(url, page = "player", timeoutMs = 5000) {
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
      `-- that is not hack/${page}/index.html. Check that --base-url points at ` +
      `hack/${page}/serve.py`
    );
  }
  return null;
}

function usage() {
  return `node hack/player/drive.mjs --base-url URL --channel NAME --scenario NAME [options]

Required:
  --base-url URL        hack/player's serve.py origin, e.g. http://127.0.0.1:8000,
                        or hack/viewer's with --page viewer
  --channel NAME         channel name in the URL, e.g. ladder
  --scenario NAME        one of: ${SCENARIOS.join(", ")}

Options:
  --log-requests          put every request the page made, as "METHOD path status",
                          in the report's requests (the page reads the origin
                          straight, so no proxy's log has them)
  --origin URL            the delivery listener the player page's players fetch
                          from, straight (default ${DEFAULT_ORIGIN}); the viewer
                          page proxies its own, so --page viewer ignores it
  --repeat N              repeat count for race-shaped evidence (default 3)
  --soak-seconds N        keep starting fresh attempts for at least N seconds
  --player hls|dash|both  restrict to one player (default both)
  --page player|viewer    the page driven (default player); the viewer plays
                          one engine at a time, so both is one load per player
  --dash-mpd timeline|manifest
                          the DASH document dash.js loads (default timeline)
  --control URL           origin-mutation control endpoint (required for
                          kill-rendition, encoder-restart, reconfiguration,
                          thumbnails, pdt-step;
                          see README.md for the exact protocol, including
                          the GET /leg-map it serves)
  --expect-verdict V      makes V (not "passed") the success condition --
                          exits 0 only when the combined verdict equals V
  --node-control URL      node-restart: the node's control listener, which it
                          presses POST /api/node/restart on and reads
                          GET /api/streams and /api/config from (required)
  --observe               node-restart: press nothing, watch a press something
                          else makes; live needs --soak-seconds, the window it
                          waits for one in
  --programme start-over|play-programme
                          node-restart: play that scenario's programme across
                          the press instead of the live edge
  --cap-bps N             node-restart: cap the page's throughput at N bit/s
                          before it loads (CDP network emulation)
  --help                  print this message
`;
}

function parseArgs(argv) {
  const args = {
    repeat: 3,
    soakSeconds: 0,
    player: "both",
    dashMpd: "timeline",
    control: null,
    expectVerdict: null,
    page: "player",
    origin: null,
    logRequests: false,
    nodeControl: null,
    observe: false,
    programme: null,
    capBps: null,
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
      case "--origin":
        args.origin = next();
        break;
      case "--log-requests":
        args.logRequests = true;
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
      case "--dash-mpd":
        args.dashMpd = next();
        break;
      case "--control":
        args.control = next();
        break;
      case "--expect-verdict":
        args.expectVerdict = next();
        break;
      case "--page":
        args.page = next();
        break;
      case "--node-control":
        args.nodeControl = next();
        break;
      case "--observe":
        args.observe = true;
        break;
      case "--programme":
        args.programme = next();
        break;
      case "--cap-bps":
        args.capBps = Number(next());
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
  if (!PAGES.includes(args.page)) throw new Error(`--page must be one of ${PAGES.join(", ")}, got ${args.page}`);
  if (!DASH_MPDS.includes(args.dashMpd)) throw new Error(`--dash-mpd must be one of ${DASH_MPDS.join(", ")}, got ${args.dashMpd}`);
  if (args.expectVerdict != null) args.expectVerdict = validateExpectedVerdict(args.expectVerdict);
  const refusal = nodeRestartRefusal(args);
  if (refusal) throw new Error(refusal);
  return args;
}

// nodeRestartRefusal names why node-restart's flags do not fit, or null: they
// are node-restart's alone, it needs the node's control listener, its programme
// is one of the two programme pickers, its --cap-bps is a positive bit rate,
// and a live --observe needs a window to wait for a press in.
function nodeRestartRefusal(args) {
  if (args.scenario !== "node-restart") {
    if (args.nodeControl || args.observe || args.programme || args.capBps != null) {
      return "--node-control, --observe, --programme and --cap-bps are node-restart's";
    }
    return null;
  }
  if (!args.nodeControl) return "node-restart needs --node-control, the node's control listener it presses and reads";
  if (args.capBps != null && !(args.capBps > 0 && Number.isFinite(args.capBps))) return "--cap-bps must be a positive number of bit/s";
  if (args.programme && !["start-over", "play-programme"].includes(args.programme)) {
    return `--programme must be start-over or play-programme, got ${args.programme}`;
  }
  if (args.observe && !args.programme && !(args.soakSeconds > 0)) {
    return "node-restart --observe on the live edge needs --soak-seconds, the window it waits for a press in";
  }
  return null;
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
  return page.evaluate(() => window.openOriginHarness.snapshot());
}

// window.openOriginHarness.snapshot() carries `at` (performance.now()) only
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
      if (player === "hls") window.openOriginHarness.hls.nextLevel(level);
      else {
        window.openOriginHarness.dash.auto(false);
        window.openOriginHarness.dash.quality(level);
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
    if (player === "hls") window.openOriginHarness.hls.auto();
    else window.openOriginHarness.dash.auto(true);
  }, player);
}

// viewerCapBps is abr-settle's cap on hack/viewer: deriveCapBps over the
// ladder the engine read, aimed at its bottom rung, so the cap sits between
// the bottom two rungs as DEFAULT_CAP_BPS does on the ladder it was tuned to.
// null when the ladder has one rung or none.
function viewerCapBps(baseline, player) {
  const levels = levelsOf(perPlayer(baseline, player), player);
  if (levels.length === 0) return null;
  return deriveCapBps(levels, Math.min(...levels.map((l) => l.height)));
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
        if (player === "hls") window.openOriginHarness.hls.nextLevel(target);
        else {
          window.openOriginHarness.dash.auto(false);
          window.openOriginHarness.dash.quality(target);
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
      if (player === "hls") window.openOriginHarness.hls.auto();
      else window.openOriginHarness.dash.auto(true);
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
        if (player === "dash") window.openOriginHarness.dash.seek(offsetSeconds);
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

// runPDTStep (#1356): the origin was started to step its PDT back at a set
// media sequence, so the "mutation" is waiting for it. await-pdt-step answers
// once every track told the step, and refuses if it was told before the
// player was stably playing, so a step during startup is blocked, never
// absorbed into the baseline. One step per origin: run it with --repeat 1.
async function runPDTStep(page, control, ctx) {
  return runRecoveryScenario(page, control, ctx, {
    mutate: () => callControl(control, "await-pdt-step"),
    restore: null,
    freezeSeconds: 8,
    recoveryEvaluator: (player, args) => evaluatePDTStepRecovery({ player, ...args }),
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

// --- thumbnails (PKG-12, #485) --------------------------------------------
//
// Two claims about dash.js 4.7.4 and the node's image AdaptationSet, judged by
// assertions.mjs (judgeThumbnail): at three points across the Period the player
// is playing, provideThumbnail answers the tile the point's presentation time
// owes, and the sheet it names is served (criterion 5). Then, across a
// reconfiguration, the share of the new Period's sheets it answers for, before
// and after a reload (#992). That share before the reload is measured and
// recorded, not graded; after the reload every sample is owed.
//
// Where dash.js 4.7.4 has no answer to give, and why the samples stay out of it
// (both measured on this lane, 2026-10-14):
//
//   - A Period's ThumbnailController is built when the Stream is activated
//     (Stream.activate -> _initializeMedia -> _initializeMediaForType(IMAGE)),
//     so a Period the player has not played answers nothing: an earlier Period
//     in the DVR window of a player that loaded at the live edge, and a new
//     Period whose image set was withheld when the player activated it (#992).
//     The earlier Periods' answers are recorded, not graded.
//   - A SegmentTimeline sheet is available to dash.js once its span has ended,
//     and the node lists a sheet at its last tile, one cadence earlier; a time in
//     the newest listed sheet resolves to ".../NaN.jpg". Samples end a sheet
//     before the newest listed one.

// The ladders the reconfiguration alternates between, attempt by attempt, so
// every attempt is a Configuration boundary: runReconfiguration's new ladder,
// then the harness's starting one.
const THUMBNAIL_LADDERS = [
  { hi: "534x300", mid: "426x240", lo: "256x144" },
  { hi: "640x360", mid: "480x270", lo: "320x180" },
];

async function fetchedFromPage(page, url) {
  return page.evaluate(async (url) => {
    try {
      const res = await fetch(url, { cache: "no-store" });
      await res.arrayBuffer();
      return { status: res.status, contentType: res.headers.get("content-type") };
    } catch (err) {
      return { status: 0, error: String(err) };
    }
  }, url);
}

async function judgeThumbnailsAt(page, times, geometry) {
  const judged = [];
  for (const time of times) {
    const answer = await page.evaluate((t) => window.openOriginHarness.dash.thumbnailAt(t), time);
    const thumbnail = answer ? answer.thumbnail : null;
    const fetched = thumbnail ? await fetchedFromPage(page, thumbnail.url) : null;
    judged.push({ asked: time, ...judgeThumbnail({ time: answer ? answer.time : time, thumbnail, fetched }, geometry) });
  }
  return judged;
}

async function newestImageSheets(ctx) {
  const url = `${ctx.delivery}/channels/${encodeURIComponent(ctx.channel)}/dash/timeline.mpd`;
  const res = await fetch(url, { cache: "no-store" });
  return imageSheetsOfLastPeriod(await res.text());
}

function geometryOf(sheets) {
  return { tiles: sheets.tiles, cadenceSeconds: sheets.sheetSeconds / sheets.tiles };
}

async function dashPlaying(page, timeoutMs) {
  const started = Date.now();
  while (Date.now() - started < timeoutMs) {
    const s = (await snapshotOf(page)).dash;
    if (s.readyState >= 2 && s.currentTime > 0) return true;
    await sleep(250);
  }
  return false;
}

async function measureWithheldPeriod(page, control, ctx, loaded) {
  const sizes = THUMBNAIL_LADDERS[(ctx.attempt - 1) % THUMBNAIL_LADDERS.length];
  const mutated = await callControl(control, "reconfigure-encoder", { sizes });
  if (!mutated.ok) return blockedNotFailedVerdict(mutated.reason);
  // Three sheets of the new Period listed, so the share is over the two before
  // the newest, and the next attempt loads on a Period long enough for its
  // three points.
  let newest = null;
  const deadline = Date.now() + 180 * 1000;
  while (Date.now() < deadline) {
    newest = await newestImageSheets(ctx);
    if (newest && newest.periodId !== loaded.periodId && newest.sheets && newest.sheets.count >= 3) break;
    newest = null;
    await sleep(2000);
  }
  if (!newest) return inconclusiveHarnessVerdict("the new Period listed no three sheets within 180s of the reconfiguration");
  const geometry = geometryOf(newest.sheets);
  const from = Math.max(newest.periodStart, newest.sheets.firstTime);
  const to = newest.sheets.firstTime + (newest.sheets.count - 1) * newest.sheets.sheetSeconds;
  const times = tileMidpoints(from, to, geometry.cadenceSeconds);
  const withheld = await judgeThumbnailsAt(page, times, geometry);
  await page.reload({ waitUntil: "domcontentloaded" });
  await page.waitForFunction(() => Boolean(window.openOriginHarness), undefined, { timeout: 30000 });
  if (!(await dashPlaying(page, 20000))) {
    return inconclusiveHarnessVerdict("dash.js did not play again within 20s of the reload", { withheld: thumbnailFraction(withheld) });
  }
  const reloaded = await judgeThumbnailsAt(page, times, geometry);
  const before = thumbnailFraction(withheld);
  const after = thumbnailFraction(reloaded);
  const evidence = { sizes, periodId: newest.periodId, periodStart: newest.periodStart, sheets: newest.sheets, before, after, withheld, reloaded };
  const measured = `#992: ${before.answered}/${before.total} of the new Period's tiles answered before a reload, ${after.answered}/${after.total} after it`;
  if (after.answered !== after.total) {
    return { verdict: "measured-not-passed", status: "failed", reason: `${measured}; a reload owes every one`, evidence };
  }
  return { verdict: "passed", status: "settled", reason: measured, evidence };
}

async function runThumbnails(page, control, ctx) {
  const results = {};
  if (ctx.players.includes("hls")) {
    // hls.js has no thumbnail API and never fetches an image playlist; that it
    // plays beside one is abr-settle's and forced-switch's to judge.
    results.hls = blockedNotFailedVerdict("hls.js has no thumbnail API to ask");
  }
  if (!ctx.players.includes("dash")) return results;
  const blocked = startupBlockCheck(perPlayer(ctx.baseline, "dash"), "dash");
  if (blocked) {
    results.dash = blocked;
    return results;
  }
  const loaded = await newestImageSheets(ctx);
  if (!loaded || !loaded.sheets) {
    results.dash = blockedNotFailedVerdict("the newest Period listed no image set when the player loaded");
    return results;
  }
  const geometry = geometryOf(loaded.sheets);
  const cadence = geometry.cadenceSeconds;
  // Inside the Period being played and the DVR window: a point past the
  // window's first cadence is in a sheet whose last tile the window still holds,
  // so the sheet is listed, and one a sheet behind the window's end (which is
  // already the live delay behind now) is in a sheet whose span has ended (see
  // above).
  const dvr = await page.evaluate(() => window.openOriginHarness.dash.dvr());
  const lo = Math.max(dvr.start + 1.5 * cadence, loaded.periodStart, loaded.sheets.firstTime);
  const hi = dvr.end - loaded.sheets.sheetSeconds;
  // Each point is moved to the middle of its cadence, and back inside [lo, hi]
  // when that crossed an edge: a Period that opens mid-cadence would otherwise
  // put its first point in the Period before it.
  const snap = (p) => {
    const mid = (Math.floor(p / cadence) + 0.5) * cadence;
    return mid < lo ? mid + cadence : mid > hi ? mid - cadence : mid;
  };
  // Three distinct cadences, or fewer and the verdict says the window was short.
  const times = hi - lo >= cadence ? [...new Set([lo, (lo + hi) / 2, hi].map(snap))] : [];
  const points = evaluateThumbnailPoints({ judged: await judgeThumbnailsAt(page, times, geometry) });
  const earlier = thumbnailFraction(
    await judgeThumbnailsAt(page, tileMidpoints(dvr.start + 1.5 * cadence, loaded.periodStart - cadence, cadence), geometry),
  );
  const reconfiguration = control
    ? await measureWithheldPeriod(page, control, ctx, loaded)
    : blockedNotFailedVerdict("no --control endpoint supplied; the reconfiguration cannot be performed");
  results.dash = {
    verdict: combineVerdicts([points.verdict, reconfiguration.verdict]),
    status: points.status,
    reason: `points: ${points.reason} || earlier Periods: ${earlier.answered}/${earlier.total} answered ` +
      `|| reconfiguration: ${reconfiguration.reason}`,
    evidence: { dvr, loaded, points, earlierPeriods: earlier, reconfiguration },
  };
  return results;
}

// runProgramme plays the attempt's programme (ctx.programme) to its end on every
// active player at once, judged by evaluateProgrammeEnded.
async function runProgramme(page, control, ctx) {
  const { results, active } = partitionStartupPlayers(ctx.baseline, ctx.players);
  if (active.length === 0) return results;
  const timeoutSeconds = ctx.programme.lengthSeconds + 4 * SEGMENT_DURATION_SECONDS;
  const decided = await pollAllPlayers(page, active, {
    timeoutMs: timeoutSeconds * 1000 + 5000,
    evaluateOutcome: (player, samples) =>
      evaluateProgrammeEnded({ baseline: perPlayer(ctx.baseline, player), samples, programme: ctx.programme, timeoutSeconds }),
  });
  for (const player of active) results[player] = { ...decided[player].outcome, samples: decided[player].samples };
  return results;
}

// --- node-restart (#2400) ------------------------------------------------

// readNodeStreams reads the node half of GET <node>/api/streams: the serving
// pid and the last press's outcome (MON-3). Never throws.
async function readNodeStreams(node, timeoutMs = 2000) {
  const url = `${node.replace(/\/$/, "")}/api/streams`;
  try {
    const res = await fetch(url, { signal: AbortSignal.timeout(timeoutMs) });
    if (!res.ok) return { ok: false, reason: `GET ${url} answered ${res.status}` };
    const body = await res.json();
    return { ok: true, pid: body?.node?.pid, restart: body?.node?.restart ?? null };
  } catch (err) {
    return { ok: false, reason: `GET ${url} failed: ${err.cause?.message ?? err.message}` };
  }
}

// readSegmentSeconds is --channel's d, read from the delivery base off the
// channel's first variant playlist (segmentSecondsOf): a channel that takes the
// source's d, as an hls-pull one does (svt1's 3.2 s), has it in no document but
// its playlists. Never throws.
async function readSegmentSeconds(args) {
  const master = `${deliveryBase(args)}/channels/${encodeURIComponent(args.channel)}/hls/index.m3u8`;
  try {
    const res = await fetch(master, { signal: AbortSignal.timeout(5000) });
    if (!res.ok) return { reason: `GET ${master} answered ${res.status}, so the channel's d is unknown` };
    const variant = firstVariantOf(await res.text());
    if (!variant) return { reason: `${master} lists no variant, so the channel's d is unknown` };
    const media = new URL(variant, master).href;
    const listed = await fetch(media, { signal: AbortSignal.timeout(5000) });
    const seconds = listed.ok ? segmentSecondsOf(await listed.text()) : null;
    return seconds ? { seconds } : { reason: `${media} answered ${listed.status} with no EXTINF, so the channel's d is unknown` };
  } catch (err) {
    return { reason: `reading ${master} failed: ${err.cause?.message ?? err.message}` };
  }
}

// readDrainTimeout is the node's effective listeners.drainTimeout in seconds,
// from GET <node>/api/config, or null.
async function readDrainTimeout(node) {
  try {
    const res = await fetch(`${node.replace(/\/$/, "")}/api/config`, { signal: AbortSignal.timeout(2000) });
    if (!res.ok) return null;
    return parseGoDuration((await res.json())?.effective?.listeners?.drainTimeout);
  } catch {
    return null;
  }
}

// pressNode presses the console's Restart: POST /api/node/restart with
// Content-Type: application/json, which a local node answers 202 with no token
// (user, 2026-11-25). Anything else is the press refused, with its answer.
async function pressNode(node) {
  const url = `${node.replace(/\/$/, "")}/api/node/restart`;
  try {
    const res = await fetch(url, { method: "POST", headers: { "Content-Type": "application/json" }, body: "{}",
      signal: AbortSignal.timeout(5000) });
    const text = (await res.text()).trim();
    return res.status === 202 ? { ok: true } : { ok: false, reason: `POST ${url} answered ${res.status}: ${text}` };
  } catch (err) {
    return { ok: false, reason: `POST ${url} failed: ${err.cause?.message ?? err.message}` };
  }
}

// runNodeRestart plays the live edge, or ctx.programme, on every active player
// at once across one press, judged by evaluateNodeRestart. Active: once each
// player has played a segment past the baseline, so the press lands on a player
// out of its start-up, it presses. --observe presses nothing and waits for a
// press node.restart or the pid shows, until the soak window ends on the live
// edge, or the programme ends. The press's outcome is read off /api/streams each
// sample: the pid changing is handed over, node.restart refused with a newer
// `at` is refused. It is waited for as long as the node's own bounds allow
// (pressOutcomeBoundSeconds, on the channel's d and the node's drainTimeout from
// /api/config); past that it is undecided. d is the channel's own, read off its
// playlist (ctx.segmentSeconds), for the press's bound, the play-through and a
// programme's grid alike.
async function runNodeRestart(page, control, ctx) {
  const { results, active } = partitionStartupPlayers(ctx.baseline, ctx.players);
  if (active.length === 0) return results;
  const node = ctx.nodeControl;
  const first = await readNodeStreams(node);
  if (!first.ok) return { ...results, ...bothBlocked(active, first.reason) };
  const drainSeconds = await readDrainTimeout(node);
  const d = ctx.segmentSeconds;
  const outcomeBoundMs = pressOutcomeBoundSeconds(d, drainSeconds ?? 30) * 1000;
  const press = { state: ctx.observe ? "waiting" : "settling", oldPid: first.pid, restartAt: first.restart?.at ?? null,
    drainTimeoutSeconds: drainSeconds, streamsFailures: [] };
  const baselineTime = Math.min(...active.map((p) => ctx.baseline[p].currentTime));
  const settleBy = Date.now() + 20000;
  let pressedAtMs = null;
  const waitUntil = ctx.programme ? null : ctx.soakDeadline;
  const guardMs = 20000 + outcomeBoundMs + (ctx.programme ? (ctx.programme.lengthSeconds + 4 * d) * 1000 : 0) +
    (ctx.observe && waitUntil ? Math.max(0, waitUntil - Date.now()) : 0) + 60000;
  const started = Date.now();
  const combined = [];
  const decided = {};
  for (;;) {
    const snap = await snapshotOf(page).catch((err) => {
      // A page closed mid-attempt (#2552): the attempt's report keeps what each player was seen doing.
      err.observed = Object.fromEntries(active.map((p) => [p, decided[p] ??
        { evidence: { press: { ...press } }, samples: combined.map((s) => perPlayer(s, p)) }]));
      throw err;
    });
    combined.push(snap);
    const index = combined.length - 1;
    if (press.state === "settling") {
      const played = Math.min(...active.map((p) => snap[p].currentTime)) - baselineTime;
      if (played >= d) {
        const pressed = await pressNode(node);
        if (!pressed.ok) {
          press.state = "refused";
          press.reason = pressed.reason;
          press.decidedAt = index;
        } else {
          press.state = "pressed";
          press.pressedAt = index;
          pressedAtMs = Date.now();
        }
      } else if (Date.now() > settleBy) {
        return { ...results, ...bothBlocked(active, `playback did not advance a segment past the baseline within 20s; nothing was pressed`) };
      }
    } else if (press.state === "waiting" || press.state === "pressed") {
      const now = await readNodeStreams(node);
      if (!now.ok) {
        if (press.streamsFailures.length < 10) press.streamsFailures.push({ sample: index, reason: now.reason });
      } else if (now.pid !== press.oldPid) {
        Object.assign(press, { state: "handed-over", newPid: now.pid, decidedAt: index });
      } else if (now.restart && now.restart.at !== press.restartAt) {
        if (now.restart.state === "refused") {
          Object.assign(press, { state: "refused", reason: now.restart.reason, decidedAt: index });
        } else if (press.state === "waiting") {
          Object.assign(press, { state: "pressed", pressedAt: index });
          pressedAtMs = Date.now();
        }
      }
      if (press.state === "pressed" && Date.now() - pressedAtMs > outcomeBoundMs) {
        Object.assign(press, { state: "undecided", decidedAt: index,
          reason: `no new pid and no refusal on /api/streams within ${outcomeBoundMs / 1000}s of the press` });
      } else if (press.state === "waiting" && waitUntil && Date.now() > waitUntil) {
        Object.assign(press, { state: "none", decidedAt: index });
      }
    }
    for (const player of active) {
      if (decided[player]) continue;
      const samples = combined.map((s) => perPlayer(s, player));
      const outcome = evaluateNodeRestart({ baseline: perPlayer(ctx.baseline, player), samples, press: { ...press }, programme: ctx.programme, segmentSeconds: d });
      if (outcome.verdict) decided[player] = { ...outcome, samples };
    }
    if (active.every((p) => decided[p])) break;
    if (Date.now() - started > guardMs) {
      for (const player of active) {
        if (!decided[player]) {
          decided[player] = { verdict: "measured-not-passed", status: "failed",
            reason: `driver timed out after ${guardMs}ms with no evaluator decision (press ${press.state})`,
            evidence: { press }, samples: combined.map((s) => perPlayer(s, player)) };
        }
      }
      break;
    }
    await sleep(500);
  }
  return { ...results, ...decided };
}

const SCENARIO_RUNNERS = {
  "abr-settle": runAbrSettle,
  "forced-switch": runForcedSwitch,
  "kill-rendition": runKillRendition,
  "encoder-restart": runEncoderRestart,
  reconfiguration: runReconfiguration,
  "dvr-seek": runDvrSeek,
  thumbnails: runThumbnails,
  "pdt-step": runPDTStep,
  "play-programme": runProgramme,
  "start-over": runProgramme,
  "start-over-behind": runProgramme,
  "node-restart": runNodeRestart,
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

// nextLoad is the players whose load starts next in an attempt that has run
// loads, or null once none does: hack/player's page plays every player in one
// load, hack/viewer's one load per player in turn, and none starts once
// loadNotStarted refuses it at nowMs (#2486). It reads no clock.
function nextLoad(args, players, loads, nowMs) {
  const left = players.filter((p) => !(p in loads));
  if (left.length === 0 || loadNotStarted(args, nowMs)) return null;
  return args.page === "player" ? left : [left[0]];
}

// runOneAttempt is one load of hack/player's page with every player, or on
// hack/viewer's one load per player, each choosing its own programme, since a
// start-over is over once the load before it has played it to its end. A load
// nextLoad does not start is listed as not started (#2486). load and now are
// runOneLoad and the wall clock; a test passes a stub of each.
async function runOneAttempt(browser, args, attempt, load = runOneLoad, now = Date.now) {
  const players = playersToRun(args.player);
  const loads = {};
  for (let next; (next = nextLoad(args, players, loads, now())); ) {
    const ran = await load(browser, args, attempt, next);
    for (const p of next) loads[p] = ran;
  }
  if (args.page === "player" && loads[players[0]]) return { attempt, ...loads[players[0]] };
  return attemptOfLoads(attempt, players, loads);
}

async function runOneLoad(browser, args, attempt, players) {
  const context = await browser.newContext();
  try {
    if (args.requestLog) {
      context.on("response", (res) => {
        const url = new URL(res.url());
        args.requestLog.push(`${res.request().method()} ${url.pathname}${url.search} ${res.status()}`);
      });
    }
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
    // On hack/viewer the one engine has the page's cap to itself, so a fixed
    // figure can sit above the whole ladder (2.2 Mbit/s over a 2041k top rung):
    // there the cap comes from the ladder once the baseline has read it
    // (viewerCapBps; user, 2026-11-25).
    // node-restart takes its cap from --cap-bps: the field trial's viewers
    // share one measured link (hack/fieldtrial/viewers.py, #2506).
    const preNavCapBps = args.capBps ??
      (args.scenario === "abr-settle" && args.page === "player" ? DEFAULT_CAP_BPS : null);
    if (preNavCapBps) await applyBandwidthCap(page, preNavCapBps);

    // node-restart judges on the channel's own grid, read off its playlist
    // (readSegmentSeconds); the other scenarios keep hack/live's 2 s.
    let segmentSeconds = SEGMENT_DURATION_SECONDS;
    if (args.scenario === "node-restart") {
      const read = await readSegmentSeconds(args);
      if (!read.seconds) return { preNavCapBps, baseline: null, outcome: bothBlocked(players, read.reason) };
      segmentSeconds = read.seconds;
    }
    let programme = null;
    const kind = PROGRAMME_SCENARIOS[args.scenario] ?? (args.programme ? PROGRAMME_SCENARIOS[args.programme] : undefined);
    if (kind) {
      const chosen = await chooseProgramme(args, kind, 60000, segmentSeconds);
      if (!chosen.programme) return { preNavCapBps, baseline: null, outcome: bothBlocked(players, chosen.reason) };
      programme = chosen.programme;
    }

    await page.goto(pageUrl(args, programme), { waitUntil: "domcontentloaded" });
    await page.waitForFunction(() => Boolean(window.openOriginHarness), undefined, { timeout: 30000 });
    if (args.page === "viewer") {
      // The viewer's own controls: its engine <select>, then its address.
      await page.selectOption("#engine", VIEWER_ENGINES[players[0]]);
      await page.evaluate((hash) => { location.hash = hash; }, viewerHash(args.channel, programme));
    }

    const baseline = await captureBaseline(page, pageErrors);
    // A player that never started has no ladder; the runner reports its own
    // startup reason and evidence, so it gets no cap.
    const capped = args.scenario === "abr-settle" && args.page === "viewer" &&
      partitionStartupPlayers(baseline, players).active.length > 0;
    const viewerCap = capped ? { capBps: viewerCapBps(baseline, players[0]) } : {};
    if (viewerCap.capBps === null) {
      return { preNavCapBps, ...viewerCap, baseline, programme,
        outcome: bothBlocked(players, "could not derive a bandwidth cap from the served ladder (one rung, or no manifest parsed yet)") };
    }
    if (viewerCap.capBps) await applyBandwidthCap(page, viewerCap.capBps);
    const runner = SCENARIO_RUNNERS[args.scenario];
    const ctx = { players, baseline, control: args.control, delivery: deliveryBase(args), channel: args.channel, attempt, programme,
      nodeControl: args.nodeControl, observe: args.observe, segmentSeconds,
      soakDeadline: args.soakDeadline ?? null };
    const outcome = await runner(page, args.control, ctx);
    return { preNavCapBps, ...viewerCap, baseline, programme, outcome };
  } finally {
    await context.close();
  }
}

// A programme run's raised attempt keeps what its players were seen doing (err.observed, #2552), and
// one that raised once the run was sent SIGTERM was ended from outside (hack/fieldtrial/viewers.py
// stops its viewers so): blocked-not-failed. Any other raise is the harness's, and a soak run's is
// kept as before, with no samples, so the trial's grader judges it as before (trialgrade.judge_report).
let terminated = false;
function inconclusiveAttempt(args, attempt, err) {
  const { observed, ended } = args.programme ? { observed: err.observed, ended: terminated } : {};
  const reason = `attempt ${attempt} raised before producing a scenario verdict: ${err.stack || err}` +
    (ended ? " (after this run was sent SIGTERM)" : "");
  const verdict = ended ? blockedNotFailedVerdict : inconclusiveHarnessVerdict;
  const outcome = Object.fromEntries(playersToRun(args.player).map((player) => {
    const seen = observed?.[player];
    return [player, seen?.verdict ? seen : { ...verdict(reason, seen?.evidence), ...(seen && { samples: seen.samples }) }];
  }));
  return { attempt, preNavCapBps: null, baseline: null, outcome, harnessError: reason };
}

// How long browser.close() may take before the report is written without it
// (#2400). Installed Chrome starts GoogleUpdater about 19 s after launch, and
// the updater's children inherit Chrome's stdio; with two Chromes side by side
// they lived for minutes, and Playwright's close waits for that stdio to end,
// so it never settled. Nothing in the report depends on the close. 30 s is
// Playwright's own bound for the same wait: gracefullyProcessExitDoNotHang in
// playwright-core 1.61.0 gives closing every browser 30 s, then exits anyway.
// A close that settles took 0.05-0.1 s on the rig that found the hang.
const CLOSE_BOUND_MS = 30_000;

async function closeBounded(browser, boundMs) {
  let timer;
  const bound = new Promise((resolve) => { timer = setTimeout(resolve, boundMs, false); });
  try {
    if (!(await Promise.race([browser.close().then(() => true), bound]))) {
      process.stderr.write(`browser.close() did not settle within ${boundMs / 1000}s; writing the report without it\n`);
    }
  } finally {
    clearTimeout(timer);
  }
}

// chromium and closeBoundMs are seams for drive.test.mjs; the CLI passes neither.
async function main(chromium, closeBoundMs = CLOSE_BOUND_MS) {
  const args = validateArgs(parseArgs(process.argv.slice(2)));
  if (args.logRequests) args.requestLog = [];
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
  const refusal = pageScenarioRefusal(args.page, args.scenario);
  if (refusal) {
    process.stderr.write(`${refusal}\n`);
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
  const preflight = await preflightReason(pageUrl(args), args.page);
  if (preflight !== null) {
    process.stderr.write(`the player page is not loadable: ${preflight}\n${originDownHint()}`);
    process.exitCode = 1;
    return;
  }

  // Loaded here so a test can import this file without the npm tree; outside
  // the try below so a missing tree reports its path, not a Chrome failure.
  chromium ??= (await import("./node_modules/playwright/index.mjs")).chromium;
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

  // A programme run notes a SIGTERM while Playwright's own handler keeps the process alive and
  // closes the browser (inconclusiveAttempt, #2552). Once that handler is gone, Chrome having
  // exited, a SIGTERM ends the run as it would with no listener.
  const onTerm = () => {
    terminated = true;
    if (process.listenerCount("SIGTERM") > 1) return;
    process.off("SIGTERM", onTerm);
    process.kill(process.pid, "SIGTERM");
  };
  if (args.programme) process.on("SIGTERM", onTerm);
  const attempts = [];
  const startedAt = new Date();
  const soakDeadline = Date.now() + args.soakSeconds * 1000;
  args.soakDeadline = soakDeadline;
  let harnessError = null;
  try {
    for (let attempt = 1; attempt <= args.repeat || Date.now() < soakDeadline; attempt++) {
      try {
        attempts.push(await runOneAttempt(browser, args, attempt));
      } catch (err) {
        // A programme run (hack/fieldtrial/viewers.py's) has no soak, and still reports what it saw (#2552).
        if (args.soakSeconds === 0 && !args.programme) throw err;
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
    await closeBounded(browser, closeBoundMs);
    process.off("SIGTERM", onTerm);
  }

  const players = playersToRun(args.player);
  const { overall, observed } = runVerdict(attempts, players, args.observe);

  const finishedAt = new Date();
  const soak = soakCompletion({
    soakSeconds: args.soakSeconds,
    startedAtMs: startedAt.getTime(),
    finishedAtMs: finishedAt.getTime(),
    harnessError,
  });
  const report = {
    scenario: args.scenario,
    page: args.page,
    baseUrl: args.baseUrl,
    origin: deliveryBase(args),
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
    ...(observed ? { observed } : {}),
    ...(args.requestLog ? { requests: args.requestLog } : {}),
    overall,
  };
  // process.exitCode (not process.exit()) here is deliberate: process.exit()
  // terminates the process immediately, and Node's own docs are explicit that
  // this can truncate output still queued for a non-TTY stdout -- writes to a
  // pipe are asynchronous, unlike a regular file or a TTY. Measured directly:
  // the JSON above regularly exceeds one pipe buffer (64KiB) at --repeat 3,
  // and internal/live/player_live_test.go captures this process's stdout
  // through exactly such a pipe (os/exec with a non-*os.File Writer). A
  // process.exit(0) here reproduced "unexpected end of JSON input" with the
  // tail of the report cut off at exactly 65536 bytes. run() exits only once
  // stdout and stderr have drained: it cannot wait for the event loop to
  // empty, since a close cut off by closeBounded leaves Chrome's stdio
  // sockets open and the loop never empties (#2400).
  process.stdout.write(JSON.stringify(report, null, 2) + "\n");

  const expectation = outcomeForRun(overall, args.expectVerdict, soak);
  if (observed?.reason) process.stderr.write(`${observed.reason}\n`);
  const notStarted = attempts.flatMap((a) => Object.keys(a.notStarted ?? {}).map((p) => `attempt ${a.attempt} ${p}`));
  if (notStarted.length) process.stderr.write(`${NOT_STARTED_WINDOW_OVER}: ${notStarted.join(", ")}\n`);
  process.stderr.write(expectation.message + "\n");
  process.exitCode = expectation.ok ? 0 : 1;
}

// The CLI: main, then exit once stdout and stderr have drained (see the
// comment above the report's write in main).
async function run(chromium, closeBoundMs) {
  try {
    await main(chromium, closeBoundMs);
  } catch (err) {
    process.stderr.write(`${err.stack || err}\n`);
    process.exitCode = 1;
  }
  await Promise.all([process.stdout, process.stderr].map((s) => new Promise((resolve) => s.write("", resolve))));
  process.exit();
}

export { run, VIEWER_SCENARIOS, pageScenarioRefusal, pageUrl, deliveryBase, viewerHash, viewerCapBps, nextLoad, runOneAttempt };

// Run as a CLI only when started as one, so a test can import the helpers.
if (process.argv[1] && fileURLToPath(import.meta.url) === realpathSync(process.argv[1])) {
  run();
}
