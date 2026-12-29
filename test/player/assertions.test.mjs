// test/player/assertions.test.mjs — node --test over assertions.mjs's pure
// state machine, with no browser launched. This file imports nothing from
// playwright and never calls chromium.launch; `make player-driver-check`
// depends on that being true (see README.md).
import assert from "node:assert/strict";
import { test } from "node:test";
import {
  SCENARIOS,
  VERDICTS,
  validateExpectedVerdict,
  CONTROL_SCENARIOS,
  needsControl,
  SEGMENT_DURATION_SECONDS,
  SWITCH_DRAIN_SEGMENTS,
  SWITCH_SETTLE_TIMEOUT_SECONDS,
  fatalSinceBaseline,
  newStallSinceBaseline,
  stallsUnchangedSinceBaseline,
  timeAdvanced,
  stallSecondsAtEnd,
  STALL_GRACE_SECONDS,
  unfailableWindowVerdict,
  switchStatus,
  evaluateForcedSwitch,
  evaluateAbrSettle,
  evaluateDvrSeek,
  evaluateRecoveryAfterMutation,
  evaluatePDTStepRecovery,
  CATCH_UP_DRIFT_SECONDS,
  evaluateStablePlayback,
  evaluateRungStable,
  classifyPageError,
  startupBlockCheck,
  deriveCapBps,
  heightsFromSizes,
  evaluateReconfigurationRecovery,
  killRenditionPreconditionVerdict,
  killRenditionOutcome,
  blockedNotFailedVerdict,
  inconclusiveHarnessVerdict,
  combineVerdicts,
  outcomeForExpectation,
  soakCompletion,
  outcomeForRun,
  parseXsDuration,
  imageSheetsOfLastPeriod,
  tileMidpoints,
  judgeThumbnail,
  evaluateThumbnailPoints,
  thumbnailFraction,
  PROGRAMME_SCENARIOS,
  evaluateNodeRestart,
  playbackFaultAcrossPress,
  parseGoDuration,
  segmentSecondsOf,
  firstVariantOf,
  pressOutcomeBoundSeconds,
  observedRunVerdict,
  runVerdict,
  loadNotStarted,
  attemptOfLoads,
  pickProgramme,
  evaluateProgrammeEnded,
} from "./assertions.mjs";

function snap(overrides = {}) {
  return {
    level: 0,
    levelHeight: 1080,
    levels: [{ height: 360 }, { height: 720 }, { height: 1080 }],
    quality: 0,
    qualityHeight: 1080,
    qualities: [{ height: 360 }, { height: 720 }, { height: 1080 }],
    auto: true,
    currentTime: 0,
    playbackRate: 1,
    bufferAhead: 6,
    readyState: 4,
    networkState: 1,
    waiting: 0,
    stalled: 0,
    error: 0,
    fatalErrors: 0,
    fragmentRequests: 0,
    lastFragmentRequestAt: 0,
    seekable: { start: 0, end: 100 },
    at: 0,
    ...overrides,
  };
}

test("SCENARIOS lists exactly the twelve committed scenarios", () => {
  assert.deepEqual(
    [...SCENARIOS].sort(),
    [
      "abr-settle",
      "dvr-seek",
      "encoder-restart",
      "forced-switch",
      "kill-rendition",
      "pdt-step",
      "play-programme",
      "reconfiguration",
      "start-over",
      "start-over-behind",
      "thumbnails",
      "node-restart",
    ].sort(),
  );
});

test("VERDICTS carries the plan's exact ledger vocabulary", () => {
  assert.deepEqual(VERDICTS, [
    "passed",
    "measured-not-passed",
    "blocked-not-failed",
    "inconclusive-harness",
    "owed",
    "withdrawn",
    "closed-regression-guarded",
  ]);
});

test("validateExpectedVerdict accepts only the shared verdict vocabulary", () => {
  assert.equal(validateExpectedVerdict(null), null);
  assert.equal(validateExpectedVerdict("blocked-not-failed"), "blocked-not-failed");
  assert.throws(() => validateExpectedVerdict("failed"), /--expect-verdict.*passed.*blocked-not-failed/);
});

test("only the five origin-side scenarios need --control", () => {
  for (const s of SCENARIOS) {
    assert.equal(needsControl(s), CONTROL_SCENARIOS.includes(s), s);
  }
  assert.equal(needsControl("kill-rendition"), true);
  assert.equal(needsControl("encoder-restart"), true);
  assert.equal(needsControl("reconfiguration"), true);
  assert.equal(needsControl("thumbnails"), true);
  assert.equal(needsControl("pdt-step"), true);
  assert.equal(needsControl("abr-settle"), false);
  assert.equal(needsControl("forced-switch"), false);
  assert.equal(needsControl("dvr-seek"), false);
});

test("the switch-settle timeout budgets buffer depth, not one segment duration", () => {
  assert.ok(SWITCH_SETTLE_TIMEOUT_SECONDS > SEGMENT_DURATION_SECONDS);
  assert.ok(SWITCH_SETTLE_TIMEOUT_SECONDS >= SWITCH_DRAIN_SEGMENTS * SEGMENT_DURATION_SECONDS);
});

// --- trap 1: dash.js's one-time startup `waiting` must not be
// misclassified as a switch stall once it is already inside the baseline.
test("trap 1: a dash.js startup waiting already in the baseline is not a new stall", () => {
  const baseline = snap({ waiting: 1, at: 0 }); // dash's one-time initial buffering wait
  const sameCount = snap({ waiting: 1, at: 5000 });
  assert.equal(newStallSinceBaseline(baseline, sameCount), false);
  assert.equal(stallsUnchangedSinceBaseline(baseline, sameCount), true);

  const genuineNewStall = snap({ waiting: 2, at: 9000 });
  assert.equal(newStallSinceBaseline(baseline, genuineNewStall), true);
  assert.equal(stallsUnchangedSinceBaseline(baseline, genuineNewStall), false);
});

test("fatalSinceBaseline only fires on growth past the baseline", () => {
  const baseline = snap({ fatalErrors: 0 });
  assert.equal(fatalSinceBaseline(baseline, snap({ fatalErrors: 0 })), false);
  assert.equal(fatalSinceBaseline(baseline, snap({ fatalErrors: 1 })), true);
});

// --- trap 2: a forced switch that has not yet drained the buffer is
// pending, not failed.
test("trap 2: switchStatus reports pending, not failed, before the level catches up", () => {
  const baseline = snap({ fatalErrors: 0 });
  const stillOldLevel = snap({ level: 0, fatalErrors: 0 });
  const result = switchStatus(baseline, stillOldLevel, "hls", 2);
  assert.equal(result.status, "pending");
});

test("trap 2: evaluateForcedSwitch stays pending inside the drain budget and settles after", () => {
  const baseline = snap({ level: 0, waiting: 0, fatalErrors: 0, at: 0 });
  const callSnapshot = snap({ level: 0, currentTime: 10, at: 1000 });

  // 2s after the call: buffer has not drained yet (default is 2-3 segments,
  // i.e. 4-6s at the 2s segment duration this repo's live templates pin).
  const stillDraining = evaluateForcedSwitch({
    player: "hls",
    targetLevel: 2,
    baseline,
    callSnapshot,
    samples: [snap({ level: 0, currentTime: 10.5, at: 3000 })],
  });
  assert.equal(stillDraining.verdict, null);
  assert.equal(stillDraining.status, "pending");

  // Past the drain budget, level matches, time advanced, counters unchanged.
  const settled = evaluateForcedSwitch({
    player: "hls",
    targetLevel: 2,
    baseline,
    callSnapshot,
    samples: [
      snap({ level: 0, currentTime: 10.5, at: 3000 }),
      snap({ level: 2, currentTime: 14, at: 8000 }),
    ],
  });
  assert.equal(settled.verdict, "passed");
});

// --- trap 3: a fatal error is a failure even if currentTime later
// advances.
test("trap 3: a fatal error mid-switch fails the scenario even after currentTime recovers", () => {
  const baseline = snap({ fatalErrors: 0, at: 0 });
  const callSnapshot = snap({ level: 0, currentTime: 10, at: 1000 });
  const outcome = evaluateForcedSwitch({
    player: "hls",
    targetLevel: 2,
    baseline,
    callSnapshot,
    samples: [
      snap({ level: 0, currentTime: 10.2, fatalErrors: 1, at: 2000 }), // fatal here
      snap({ level: 2, currentTime: 40, fatalErrors: 1, at: 20000 }), // "recovers" later
    ],
  });
  assert.equal(outcome.verdict, "measured-not-passed");
  assert.match(outcome.reason, /fatal error/);
});

test("evaluateForcedSwitch fails after the timeout without a fatal error", () => {
  const baseline = snap({ at: 0 });
  const callSnapshot = snap({ level: 0, currentTime: 0, at: 0 });
  const outcome = evaluateForcedSwitch({
    player: "hls",
    targetLevel: 2,
    baseline,
    callSnapshot,
    samples: [snap({ level: 0, currentTime: 0.1, at: (SWITCH_SETTLE_TIMEOUT_SECONDS + 1) * 1000 })],
    timeoutSeconds: SWITCH_SETTLE_TIMEOUT_SECONDS,
  });
  assert.equal(outcome.verdict, "measured-not-passed");
  assert.match(outcome.reason, /not settled within/);
});

// --- abr-settle -----------------------------------------------------------

test("evaluateAbrSettle passes once the auto height drops below the cap and holds", () => {
  const baseline = snap({ levelHeight: 1080, qualityHeight: 1080, at: 0 });
  const samples = [
    snap({ qualityHeight: 1080, currentTime: 1, at: 1000 }),
    snap({ qualityHeight: 540, currentTime: 4, at: 4000 }),
    snap({ qualityHeight: 540, currentTime: 8, at: 8000 }),
    snap({ qualityHeight: 540, currentTime: 12, at: 12000 }),
  ];
  const outcome = evaluateAbrSettle({ player: "dash", baseline, samples, stabilizeSeconds: 6, timeoutSeconds: 30 });
  assert.equal(outcome.verdict, "passed");
  assert.equal(outcome.evidence.settledHeight, 540);
});

test("evaluateAbrSettle is measured-not-passed if it never leaves the top rendition", () => {
  const baseline = snap({ at: 0 });
  const samples = [snap({ at: 31000 })]; // still at top height (1080) after the timeout
  const outcome = evaluateAbrSettle({ player: "dash", baseline, samples, timeoutSeconds: 30 });
  assert.equal(outcome.verdict, "measured-not-passed");
});

test("evaluateAbrSettle fails immediately on a fatal error regardless of height", () => {
  const baseline = snap({ fatalErrors: 0, at: 0 });
  const samples = [snap({ qualityHeight: 540, fatalErrors: 1, at: 5000 })];
  const outcome = evaluateAbrSettle({ player: "dash", baseline, samples });
  assert.equal(outcome.verdict, "measured-not-passed");
  assert.match(outcome.reason, /fatal/);
});

// --- dvr-seek: must always resolve to passed or measured-not-passed,
// never inconclusive-harness (29-plan-test-improvements.md Phase 5 §5.2).

test("evaluateDvrSeek passes when the seek lands on target and playback then resumes", () => {
  const before = snap({ fatalErrors: 0 });
  // atSeek is the sample taken right after the seek call: it already carries
  // the target time (the seek landed) and one fragment fetched for it.
  const atSeek = snap({ currentTime: 120, fragmentRequests: 4, at: 0 });
  // after is a settle-window later: playback has kept advancing from there.
  const after = snap({ currentTime: 126, fragmentRequests: 7, at: 6000 });
  const outcome = evaluateDvrSeek({ player: "dash", before, atSeek, after, targetTime: 120 });
  assert.equal(outcome.verdict, "passed");
});

// Regression: measured directly against real Chrome (dvr-seek on
// examples/abr-ladder.cue), a working seek reports currentTime == target at
// atSeek and further along at `after` -- comparing `after` to the target
// instead of `atSeek` misjudged a working seek as never having reached it.
test("evaluateDvrSeek judges reached-target against atSeek, not the later settle-window sample", () => {
  const before = snap({ fatalErrors: 0 });
  const atSeek = snap({ currentTime: 18.0008622, fragmentRequests: 11, at: 0 });
  const after = snap({ currentTime: 23.944876, fragmentRequests: 51, at: 6000 });
  const outcome = evaluateDvrSeek({ player: "hls", before, atSeek, after, targetTime: 18.0008622 });
  assert.equal(outcome.verdict, "passed");
});

test("evaluateDvrSeek resolves to measured-not-passed, never inconclusive-harness, when no fragment request follows", () => {
  const before = snap({ fatalErrors: 0, fragmentRequests: 3 });
  const atSeek = snap({ currentTime: 120, fragmentRequests: 3, at: 0 });
  const after = snap({ currentTime: 120, fragmentRequests: 3, at: 6000 }); // stuck, exactly the doc-23 shape
  const outcome = evaluateDvrSeek({ player: "dash", before, atSeek, after, targetTime: 120 });
  assert.equal(outcome.verdict, "measured-not-passed");
  assert.ok(VERDICTS.includes(outcome.verdict));
  assert.notEqual(outcome.verdict, "inconclusive-harness");
  assert.match(outcome.reason, /no fragment request/);
});

test("evaluateDvrSeek reports a fatal error even if currentTime reached the target", () => {
  const before = snap({ fatalErrors: 0 });
  const atSeek = snap({ currentTime: 120, fragmentRequests: 3, at: 0 });
  const after = snap({ currentTime: 126, fragmentRequests: 4, fatalErrors: 1, at: 6000 });
  const outcome = evaluateDvrSeek({ player: "dash", before, atSeek, after, targetTime: 120 });
  assert.equal(outcome.verdict, "measured-not-passed");
});

test("evaluateDvrSeek polls until an asynchronous seek reaches the target and resumes", () => {
  const before = snap({ currentTime: 180, fragmentRequests: 10, at: 0 });
  const atSeek = snap({ currentTime: 180, fragmentRequests: 10, at: 10 });
  const pending = evaluateDvrSeek({
    player: "dash",
    before,
    atSeek,
    samples: [snap({ currentTime: 179, fragmentRequests: 10, at: 1000 })],
    targetTime: 120,
    timeoutSeconds: 10,
  });
  assert.equal(pending.verdict, null);

  const settled = evaluateDvrSeek({
    player: "dash",
    before,
    atSeek,
    samples: [
      snap({ currentTime: 120, fragmentRequests: 11, at: 1500 }),
      snap({ currentTime: 122, fragmentRequests: 12, at: 3500 }),
    ],
    targetTime: 120,
    timeoutSeconds: 10,
  });
  assert.equal(settled.verdict, "passed");
  assert.equal(settled.evidence.reachedAt, 120);
});

test("evaluateDvrSeek counts a fragment request already visible immediately after seek", () => {
  const before = snap({ currentTime: 180, fragmentRequests: 10, at: 0 });
  const atSeek = snap({ currentTime: 120, fragmentRequests: 11, at: 10 });
  const outcome = evaluateDvrSeek({
    player: "hls",
    before,
    atSeek,
    samples: [snap({ currentTime: 122, fragmentRequests: 11, at: 2010 })],
    targetTime: 120,
    timeoutSeconds: 10,
  });
  assert.equal(outcome.verdict, "passed");
  assert.equal(outcome.evidence.fragmentsIssued, 1);
});

// --- recovery after an origin-side mutation --------------------------

test("evaluateRecoveryAfterMutation passes once currentTime resumes advancing", () => {
  const baseline = snap({ fatalErrors: 0, at: 0 });
  const mutateSnapshot = snap({ currentTime: 40, at: 1000 });
  const samples = [
    snap({ currentTime: 40.1, at: 2000 }),
    snap({ currentTime: 40.1, at: 9000 }), // frozen through the outage
    snap({ currentTime: 50, at: 20000 }), // recovered
  ];
  const outcome = evaluateRecoveryAfterMutation({ player: "hls", baseline, mutateSnapshot, samples, freezeSeconds: 8, timeoutSeconds: 40 });
  assert.equal(outcome.verdict, "passed");
});

// pdt-step (#1356; ADR-0015's 2026-10-31 amendment): rebuffering across the
// step is the accepted cost, however many `waiting` events it fires. The step
// is at 1 s and currentTime 40; dash.js at its 5 s target unless a case says
// otherwise.
const pdtStep = { player: "dash", baseline: snap({ at: 0 }), mutateSnapshot: snap({ currentTime: 40, at: 1000 }), freezeSeconds: 8, timeoutSeconds: 40 };
const onTarget = { liveLatency: 5, targetLatency: 5 };
const afterStep = (rows, last = {}) =>
  rows.map(([at, currentTime, waiting], i) => snap({ at, currentTime, waiting, ...onTarget, ...(i === rows.length - 1 ? last : {}) }));

test("evaluatePDTStepRecovery passes a player that rebuffered across the step and then played a freeze window of media", () => {
  assert.equal(evaluatePDTStepRecovery({ ...pdtStep, samples: afterStep([[3000, 42, 0], [6000, 44, 0], [16000, 55, 0]]) }).verdict, "passed");
  // Two waiting events, the last at currentTime 44: 11 s of media by the end.
  assert.equal(evaluatePDTStepRecovery({ ...pdtStep, samples: afterStep([[3000, 42, 1], [6000, 44, 2], [16000, 55, 2]]) }).verdict, "passed");
});

test("evaluatePDTStepRecovery counts clean play in media seconds from where the last stall began", () => {
  // The last stall began at currentTime 50: 5 s of media by the end, pending inside the timeout...
  const rows = [[3000, 42, 1], [6000, 44, 1], [12000, 50, 2], [16000, 55, 2]];
  assert.equal(evaluatePDTStepRecovery({ ...pdtStep, samples: afterStep(rows) }).verdict, null);
  // ...and failed past it.
  const late = evaluatePDTStepRecovery({ ...pdtStep, timeoutSeconds: 15, samples: afterStep(rows) });
  assert.equal(late.verdict, "measured-not-passed");
  assert.match(late.reason, /still stalling 15s after the PDT step/);
  // A stall between the step and the first sample begins at that sample (42), not at the step (40).
  assert.equal(evaluatePDTStepRecovery({ ...pdtStep, samples: afterStep([[3000, 42, 1], [6000, 44, 1], [16000, 49.5, 1]]) }).verdict, null);
  // A playhead that sat through the rebuffer has played nothing: 10 s on the clock, 2 s of media.
  assert.equal(evaluatePDTStepRecovery({ ...pdtStep, samples: afterStep([[3000, 42, 1], [6000, 43, 2], [16000, 45, 2]]) }).verdict, null);
});

test("evaluatePDTStepRecovery fails a stall in the steady play before the step", () => {
  const before = evaluatePDTStepRecovery({ ...pdtStep, mutateSnapshot: snap({ currentTime: 40, at: 1000, waiting: 1 }),
    samples: afterStep([[3000, 42, 1], [6000, 44, 1], [16000, 55, 1]]) });
  assert.equal(before.verdict, "measured-not-passed");
  assert.match(before.reason, /before the PDT step/);
});

test("evaluatePDTStepRecovery holds dash.js behind its target to speeding up, and to reporting its latency", () => {
  const rows = [[3000, 42, 1], [6000, 44, 2], [16000, 55, 2]];
  const lagging = evaluatePDTStepRecovery({ ...pdtStep, samples: afterStep(rows, { liveLatency: 7, playbackRate: 1 }) });
  assert.equal(lagging.verdict, "measured-not-passed");
  assert.match(lagging.reason, /2\.0s behind its target delay and not speeding up/);
  assert.equal(evaluatePDTStepRecovery({ ...pdtStep, samples: afterStep(rows, { liveLatency: 7, playbackRate: 1.04 }) }).verdict, "passed");
  assert.equal(evaluatePDTStepRecovery({ ...pdtStep, samples: afterStep(rows, { liveLatency: 5 + CATCH_UP_DRIFT_SECONDS, playbackRate: 1 }) }).verdict, "passed");
  const silent = evaluatePDTStepRecovery({ ...pdtStep, samples: afterStep(rows, { liveLatency: null, targetLatency: null }) });
  assert.equal(silent.verdict, "measured-not-passed");
  assert.match(silent.reason, /reported no live latency/);
  // hls.js reports none and is held to the stall counters alone.
  assert.equal(evaluatePDTStepRecovery({ ...pdtStep, player: "hls", samples: afterStep(rows, { liveLatency: undefined, targetLatency: undefined }) }).verdict, "passed");
});

// Regression: measured directly against real Chrome (kill-rendition on
// examples/abr-ladder.cue) -- a run that stopped polling the moment
// currentTime had advanced 2s past the cut reported "passed" while the
// player was still coasting on already-buffered content, before the
// doc-17/23 freeze shape had any chance to onset.
test("evaluateRecoveryAfterMutation withholds passed until the minimum observation window elapses", () => {
  const baseline = snap({ fatalErrors: 0, at: 0 });
  const mutateSnapshot = snap({ currentTime: 40, at: 1000 });
  const stillEarly = evaluateRecoveryAfterMutation({
    player: "hls",
    baseline,
    mutateSnapshot,
    samples: [snap({ currentTime: 42, at: 3000 })], // only 2s observed since the mutation
    freezeSeconds: 8,
    timeoutSeconds: 40,
  });
  assert.equal(stillEarly.verdict, null, "must keep polling rather than pass on 2s of evidence");

  const afterTheWindow = evaluateRecoveryAfterMutation({
    player: "hls",
    baseline,
    mutateSnapshot,
    samples: [
      snap({ currentTime: 42, at: 3000 }),
      snap({ currentTime: 46, at: 7000 }),
      snap({ currentTime: 55, at: 16000 }), // 15s observed, past the default 12s minimum
    ],
    freezeSeconds: 8,
    timeoutSeconds: 40,
  });
  assert.equal(afterTheWindow.verdict, "passed");
});

test("evaluateRecoveryAfterMutation is measured-not-passed for a permanent freeze past the timeout", () => {
  const baseline = snap({ fatalErrors: 0, at: 0 });
  const mutateSnapshot = snap({ currentTime: 40, at: 1000 });
  const samples = [
    snap({ currentTime: 40.1, at: 2000 }),
    snap({ currentTime: 40.1, at: 30000 }),
    snap({ currentTime: 40.1, at: 41000 }), // still frozen past the timeout -- the doc-17/23 stall shape
  ];
  const outcome = evaluateRecoveryAfterMutation({ player: "hls", baseline, mutateSnapshot, samples, freezeSeconds: 8, timeoutSeconds: 40 });
  assert.equal(outcome.verdict, "measured-not-passed");
  assert.match(outcome.reason, /frozen/);
});

// --- the kill-rendition freeze that could not fail ----------------------
//
// Everything above this line runs at freezeSeconds 8 against timeoutSeconds
// 40, where the onset allowance is 32 seconds wide and no arithmetic in the
// evaluator can bite. kill-rendition runs at freezeSeconds 30 against
// timeoutSeconds 40, and that is the only place the defect these tests guard
// existed. A regression test written at the comfortable values would have
// passed against the broken code.

const KILL_RENDITION = { freezeSeconds: 30, timeoutSeconds: 40, maxOnsetSeconds: 10 };

// firstVerdict is what pollAllPlayers (drive.mjs) actually does: evaluate every
// prefix of the samples as they arrive and latch the *first* non-null verdict,
// after which that player stops being sampled. Evaluating only the complete
// sample list would test a loop the driver does not run, and would have missed
// this defect entirely -- the full list does contain a detectable freeze; the
// point is that a pass latched 4 seconds before it became detectable.
function firstVerdict(samples, evaluate) {
  for (let i = 1; i <= samples.length; i++) {
    const outcome = evaluate(samples.slice(0, i));
    if (outcome && outcome.verdict) return { outcome, atSeconds: samples[i - 1].at / 1000 };
  }
  return { outcome: null, atSeconds: null };
}

// coastThenFreezeSamples reproduces the measured shape: dash.js advanced for
// ~8.3s past a kill-rendition cut and then held currentTime for 52 consecutive
// samples, readyState 2, never recovering. Detection needed 38.3s. The pass
// landed at 34.26s.
function coastThenFreezeSamples({ onsetSeconds = 8.3, untilSeconds = 45, intervalMs = 500 } = {}) {
  const samples = [];
  for (let ms = intervalMs; ms <= untilSeconds * 1000; ms += intervalMs) {
    const advanced = Math.min(ms / 1000, onsetSeconds);
    samples.push(snap({ currentTime: 1000 + advanced, readyState: 2, at: ms }));
  }
  return samples;
}

test("evaluateRecoveryAfterMutation does not pass a freeze that onsets past the onset allowance", () => {
  const baseline = snap({ fatalErrors: 0, at: -1000 });
  const mutateSnapshot = snap({ currentTime: 1000, at: 0 });
  const samples = coastThenFreezeSamples();
  const { outcome, atSeconds } = firstVerdict(samples, (prefix) =>
    evaluateRecoveryAfterMutation({ player: "dash", baseline, mutateSnapshot, samples: prefix, ...KILL_RENDITION }));
  assert.equal(outcome.verdict, "measured-not-passed", `latched ${outcome && outcome.verdict} at ${atSeconds}s`);
  assert.ok(atSeconds >= 34, "the verdict must not be reachable before the pass floor it replaced");
});

// The stall gate is the part that does the work, and this pins that it is: the
// same shape, evaluated with the *old* four-second onset allowance, still must
// not pass. If someone later removes the gate and keeps the wider floor, this
// fails and the one above does not.
test("evaluateRecoveryAfterMutation withholds a pass mid-stall even at the old onset allowance", () => {
  const baseline = snap({ fatalErrors: 0, at: -1000 });
  const mutateSnapshot = snap({ currentTime: 1000, at: 0 });
  const samples = coastThenFreezeSamples();
  const { outcome } = firstVerdict(samples, (prefix) =>
    evaluateRecoveryAfterMutation({
      player: "dash", baseline, mutateSnapshot, samples: prefix,
      freezeSeconds: 30, timeoutSeconds: 40, maxOnsetSeconds: 4, // minObservationSeconds 34, the shipped value
    }));
  assert.notEqual(outcome.verdict, "passed");

  // And the pending reason at the moment the old code passed says what is
  // actually happening, rather than nothing.
  const atThirtyFour = samples.filter((s) => s.at <= 34000);
  const held = evaluateRecoveryAfterMutation({
    player: "dash", baseline, mutateSnapshot, samples: atThirtyFour,
    freezeSeconds: 30, timeoutSeconds: 40, maxOnsetSeconds: 4,
  });
  assert.equal(held.verdict, null);
  assert.match(held.reason, /standing still/);
});

test("evaluateRecoveryAfterMutation still passes a player that is genuinely advancing at kill-rendition's values", () => {
  const baseline = snap({ fatalErrors: 0, at: -1000 });
  const mutateSnapshot = snap({ currentTime: 1000, at: 0 });
  const samples = coastThenFreezeSamples({ onsetSeconds: 1e9 }); // never freezes
  const { outcome, atSeconds } = firstVerdict(samples, (prefix) =>
    evaluateRecoveryAfterMutation({ player: "hls", baseline, mutateSnapshot, samples: prefix, ...KILL_RENDITION }));
  assert.equal(outcome.verdict, "passed");
  assert.equal(atSeconds, 40, "the floor is freezeSeconds + maxOnsetSeconds, and it is reached rather than overshot");
});

test("stallSecondsAtEnd measures the stall in progress, not the fixed freeze window", () => {
  assert.equal(stallSecondsAtEnd([]), 0);
  assert.equal(stallSecondsAtEnd([snap({ currentTime: 5, at: 0 })]), 0);
  const advancing = [
    snap({ currentTime: 1, at: 0 }),
    snap({ currentTime: 2, at: 1000 }),
    snap({ currentTime: 3, at: 2000 }),
  ];
  assert.equal(stallSecondsAtEnd(advancing), 0);
  const stalled = [
    snap({ currentTime: 1, at: 0 }),
    snap({ currentTime: 9, at: 1000 }),
    snap({ currentTime: 9, at: 5000 }),
    snap({ currentTime: 9, at: 9000 }),
  ];
  assert.equal(stallSecondsAtEnd(stalled), 8, "the stall began at the sample currentTime last moved to 9");
  assert.ok(stallSecondsAtEnd(stalled) < 30, "and it is well short of kill-rendition's freeze window, which is the point");
  assert.ok(stallSecondsAtEnd(stalled) >= STALL_GRACE_SECONDS);
});

// A parameter set whose pass floor sits above its own polling budget cannot
// produce a pass at all: a healthy player runs out the clock and is recorded as
// "driver timed out", measured-not-passed for a harness reason and attributed
// to the player. That is the same failure mode as the freeze that could not
// fail -- arithmetic deciding the answer ahead of the measurement -- so it is
// refused by name.
test("unfailableWindowVerdict refuses a floor above the polling budget and passes everything else", () => {
  assert.equal(unfailableWindowVerdict({ freezeSeconds: 30, minObservationSeconds: 40, timeoutSeconds: 40 }), null);
  assert.equal(unfailableWindowVerdict({ freezeSeconds: 8, minObservationSeconds: 12, timeoutSeconds: 40 }), null);
  const refused = unfailableWindowVerdict({ freezeSeconds: 30, minObservationSeconds: 45, timeoutSeconds: 40 });
  assert.equal(refused.verdict, "inconclusive-harness");
  assert.ok(VERDICTS.includes(refused.verdict));
  assert.notEqual(refused.verdict, "passed");
});

test("evaluateRecoveryAfterMutation reports the harness refusal rather than a verdict about the player", () => {
  const baseline = snap({ fatalErrors: 0, at: 0 });
  const mutateSnapshot = snap({ currentTime: 40, at: 1000 });
  const outcome = evaluateRecoveryAfterMutation({
    player: "hls", baseline, mutateSnapshot,
    samples: [snap({ currentTime: 60, at: 41000 })],
    freezeSeconds: 30, maxOnsetSeconds: 30, timeoutSeconds: 40, // floor 60 against a 40s budget
  });
  assert.equal(outcome.verdict, "inconclusive-harness");
});

// A3: the pass reason used to read "playback advanced for 34.3s", built from
// elapsedSeconds, which is the difference between two performance.now()
// readings. The tell that it was wall clock was both engines reporting
// 34.256200000047684 -- identical to twelve decimals. Two players do not
// advance playback identically to twelve decimals; they do share a clock.
test("evaluateRecoveryAfterMutation's pass reason distinguishes wall clock from playback advance", () => {
  const baseline = snap({ fatalErrors: 0, at: 0 });
  const mutateSnapshot = snap({ currentTime: 40, at: 1000 });
  const samples = [
    snap({ currentTime: 42, at: 3000 }),
    snap({ currentTime: 46, at: 7000 }),
    snap({ currentTime: 49, at: 16000 }), // 15s of wall clock, 9s of advance
  ];
  const outcome = evaluateRecoveryAfterMutation({ player: "hls", baseline, mutateSnapshot, samples, freezeSeconds: 8, timeoutSeconds: 40 });
  assert.equal(outcome.verdict, "passed");
  assert.match(outcome.reason, /observed for 15\.0s/);
  assert.match(outcome.reason, /currentTime advanced 9\.0s/);
  assert.doesNotMatch(outcome.reason, /playback advanced for 15\.0s/);
  assert.equal(outcome.evidence.elapsedTotal, 15);
  assert.equal(outcome.evidence.advancedTotal, 9);
});

test("evaluateRecoveryAfterMutation requires the reconfigured height when one is expected", () => {
  const baseline = snap({ fatalErrors: 0, at: 0 });
  const mutateSnapshot = snap({ currentTime: 40, levelHeight: 720, at: 1000 });
  const samples = [snap({ currentTime: 55, levelHeight: 720, at: 41000 })];
  const outcome = evaluateRecoveryAfterMutation({
    player: "hls",
    baseline,
    mutateSnapshot,
    samples,
    expectedHeight: 360,
    timeoutSeconds: 40,
  });
  assert.equal(outcome.verdict, "measured-not-passed");
  assert.match(outcome.reason, /decoder height/);
});

// --- control refusal / blocked-not-failed ------------------------------

test("blockedNotFailedVerdict never returns passed", () => {
  const outcome = blockedNotFailedVerdict("no --control endpoint supplied; mutation cannot be performed");
  assert.equal(outcome.verdict, "blocked-not-failed");
});

test("inconclusiveHarnessVerdict names an attempt the harness could not measure", () => {
  const outcome = inconclusiveHarnessVerdict("browser context crashed");
  assert.equal(outcome.verdict, "inconclusive-harness");
  assert.equal(outcome.status, "failed");
  assert.match(outcome.reason, /browser context crashed/);
});

// --- combining verdicts -------------------------------------------------

test("combineVerdicts picks the most severe verdict present", () => {
  assert.equal(combineVerdicts(["passed", "passed"]), "passed");
  assert.equal(combineVerdicts(["passed", "measured-not-passed"]), "measured-not-passed");
  assert.equal(combineVerdicts(["passed", "blocked-not-failed"]), "blocked-not-failed");
  assert.equal(combineVerdicts(["blocked-not-failed", "measured-not-passed"]), "measured-not-passed");
  assert.equal(combineVerdicts([]), "blocked-not-failed");
});

// --- --expect-verdict -----------------------------------------------

test("outcomeForExpectation requires passed when no expectation is given", () => {
  assert.equal(outcomeForExpectation("passed", undefined).ok, true);
  assert.equal(outcomeForExpectation("measured-not-passed", undefined).ok, false);
});

test("outcomeForExpectation makes the expected verdict the success condition", () => {
  assert.equal(outcomeForExpectation("measured-not-passed", "measured-not-passed").ok, true);
  // An unexpected pass on a known-failing scenario must fail loudly, not
  // silently swallow the superseded finding.
  const surprised = outcomeForExpectation("passed", "measured-not-passed");
  assert.equal(surprised.ok, false);
  assert.match(surprised.message, /superseded finding is news/);
});

test("soakCompletion marks an early control harness error incomplete until the requested deadline", () => {
  const completion = soakCompletion({
    soakSeconds: 120,
    startedAtMs: 1000,
    finishedAtMs: 31000,
    harnessError: "control scenario stopped after attempt 2 raised",
  });
  assert.equal(completion.required, true);
  assert.equal(completion.complete, false);
  assert.equal(completion.elapsedSeconds, 30);
  assert.equal(completion.remainingSeconds, 90);
  assert.match(completion.reason, /control scenario.*90\.0s short/);
});

test("outcomeForRun cannot accept an expected harness verdict for an incomplete soak", () => {
  const completion = soakCompletion({
    soakSeconds: 120,
    startedAtMs: 0,
    finishedAtMs: 30000,
    harnessError: "control mutation raised",
  });
  const outcome = outcomeForRun("inconclusive-harness", "inconclusive-harness", completion);
  assert.equal(outcome.ok, false);
  assert.match(outcome.message, /soak incomplete/);
});

test("soakCompletion records full-duration evidence only at or after the deadline", () => {
  const before = soakCompletion({ soakSeconds: 120, startedAtMs: 1000, finishedAtMs: 120999 });
  const atDeadline = soakCompletion({ soakSeconds: 120, startedAtMs: 1000, finishedAtMs: 121000 });
  assert.equal(before.complete, false);
  assert.equal(atDeadline.complete, true);
  assert.equal(atDeadline.remainingSeconds, 0);
  assert.equal(outcomeForRun("passed", null, atDeadline).ok, true);
});

test("ordinary repeat runs do not acquire a soak completion requirement", () => {
  const completion = soakCompletion({
    soakSeconds: 0,
    startedAtMs: 1000,
    finishedAtMs: 1001,
    harnessError: "ordinary repeat still uses its existing exception path",
  });
  assert.deepEqual(completion, { required: false, complete: true });
  assert.equal(outcomeForRun("passed", null, completion).ok, true);
});

test("timeAdvanced respects the minimum-advance threshold", () => {
  assert.equal(timeAdvanced(snap({ currentTime: 10 }), snap({ currentTime: 10.9 }), 1), false);
  assert.equal(timeAdvanced(snap({ currentTime: 10 }), snap({ currentTime: 11 }), 1), true);
});

// --- evaluateAbrSettle with an explicit expectedHeight (the kill-rendition
// precondition reuse) -----------------------------------------------------

test("evaluateAbrSettle with expectedHeight passes only when the settled rung matches exactly", () => {
  const baseline = snap({ qualityHeight: 1080, at: 0 });
  const settledAtWrongRung = [
    snap({ qualityHeight: 720, currentTime: 1, at: 1000 }),
    snap({ qualityHeight: 720, currentTime: 8, at: 8000 }),
  ];
  const wrongRung = evaluateAbrSettle({
    player: "dash",
    baseline,
    samples: settledAtWrongRung,
    expectedHeight: 540,
    timeoutSeconds: 5, // already past timeout at the last sample (8s elapsed)
  });
  assert.notEqual(wrongRung.verdict, "passed");

  const settledAtRightRung = [
    snap({ qualityHeight: 540, currentTime: 1, at: 1000 }),
    snap({ qualityHeight: 540, currentTime: 4, at: 4000 }),
    snap({ qualityHeight: 540, currentTime: 8, at: 8000 }),
    snap({ qualityHeight: 540, currentTime: 12, at: 12000 }),
  ];
  const rightRung = evaluateAbrSettle({
    player: "dash",
    baseline,
    samples: settledAtRightRung,
    expectedHeight: 540,
    stabilizeSeconds: 6,
    timeoutSeconds: 30,
  });
  assert.equal(rightRung.verdict, "passed");
  assert.equal(rightRung.evidence.settledHeight, 540);
});

test("evaluateAbrSettle without expectedHeight keeps its original any-rung-below-cap behavior", () => {
  const baseline = snap({ qualityHeight: 1080, at: 0 });
  const samples = [
    snap({ qualityHeight: 720, currentTime: 1, at: 1000 }),
    snap({ qualityHeight: 720, currentTime: 8, at: 8000 }),
  ];
  const outcome = evaluateAbrSettle({ player: "dash", baseline, samples, timeoutSeconds: 30 });
  // Still pending -- 7s elapsed is short of the default 6s *stabilization*
  // window measured from when it first arrived at 720p, but nothing here
  // rejects 720p just because it is not some other specific rung.
  assert.notEqual(outcome.reason, "has not settled on the 540p rendition yet");
});

// --- deriveCapBps ----------------------------------------------------------

test("deriveCapBps picks a value strictly between the target rung and the next one up", () => {
  // examples/abr-ladder.cue's declared bitrates (23-manual-verification-
  // players-phase-6.md): 540p@1412k 720p@3274k 1080p@6310k.
  const levels = [
    { height: 540, bitrate: 1412000 },
    { height: 720, bitrate: 3274000 },
    { height: 1080, bitrate: 6310000 },
  ];
  const cap = deriveCapBps(levels, 540);
  assert.ok(cap > 1412000 && cap < 3274000, `cap ${cap} must sit between the 540p and 720p rungs`);
});

test("deriveCapBps on a differently-shaped ladder lands between the correct rungs, not a fixed figure", () => {
  // test/live/ladder.cue.tmpl's declared bandwidths: v1080=3000000,
  // v720=1800000, v540=900000 -- a fixed 2.2 Mbit/s cap sits between mid and
  // hi here, not between lo and mid, which is why it cannot be hardcoded.
  const levels = [
    { height: 540, bitrate: 900000 },
    { height: 720, bitrate: 1800000 },
    { height: 1080, bitrate: 3000000 },
  ];
  const cap = deriveCapBps(levels, 540);
  assert.ok(cap > 900000 && cap < 1800000, `cap ${cap} must sit between the 540p and 720p rungs on this ladder`);
  assert.notEqual(cap, 2200000, "must not be the fixed figure tuned to a different config");
});

test("deriveCapBps returns null when the target is already the top rung", () => {
  const levels = [
    { height: 540, bitrate: 900000 },
    { height: 720, bitrate: 1800000 },
    { height: 1080, bitrate: 3000000 },
  ];
  assert.equal(deriveCapBps(levels, 1080), null);
});

test("deriveCapBps returns null when the target height is not in the served ladder", () => {
  const levels = [{ height: 540, bitrate: 900000 }, { height: 1080, bitrate: 3000000 }];
  assert.equal(deriveCapBps(levels, 720), null);
});

// --- evaluateStablePlayback --------------------------------------------

test("evaluateStablePlayback passes once currentTime has advanced continuously before any mutation", () => {
  const baseline = snap({ fatalErrors: 0, currentTime: 10, at: 0 });
  const samples = [
    snap({ currentTime: 12, at: 2000 }),
    snap({ currentTime: 14, at: 4000 }),
  ];
  const outcome = evaluateStablePlayback({ baseline, samples, stabilizeSeconds: 4, timeoutSeconds: 20 });
  assert.equal(outcome.verdict, "passed");
});

test("evaluateStablePlayback reports blocked-not-failed, never measured-not-passed, on a fatal error before the mutation", () => {
  const baseline = snap({ fatalErrors: 0, at: 0 });
  const samples = [snap({ fatalErrors: 1, at: 500 })];
  const outcome = evaluateStablePlayback({ baseline, samples });
  assert.equal(outcome.verdict, "blocked-not-failed");
});

test("evaluateStablePlayback reports blocked-not-failed, not passed, if it never stabilizes within the timeout", () => {
  const baseline = snap({ currentTime: 10, at: 0 });
  const samples = [snap({ currentTime: 10.1, at: 21000 })]; // barely moved, past the 20s timeout
  const outcome = evaluateStablePlayback({ baseline, samples, stabilizeSeconds: 4, timeoutSeconds: 20 });
  assert.equal(outcome.verdict, "blocked-not-failed");
});

// --- evaluateRungStable ---------------------------------------------------
//
// Coordinator-requested regression: reconfiguration's real, evidenced false
// negative was an uncapped hls.js still climbing off its cold-start rung
// when evaluateStablePlayback -- which only checks currentTime continuity --
// called the precondition met. These tests pin the fix: the rung itself, not
// just currentTime, must have held steady.

test("evaluateRungStable passes once the rung has held one height for the stabilization window", () => {
  const baseline = snap({ levelHeight: 720, currentTime: 10, at: 0 });
  const samples = [
    snap({ levelHeight: 720, currentTime: 10, at: 0 }),
    snap({ levelHeight: 720, currentTime: 12, at: 2000 }),
    snap({ levelHeight: 720, currentTime: 14, at: 4000 }),
  ];
  const outcome = evaluateRungStable({ baseline, samples, player: "hls", stabilizeSeconds: 4, timeoutSeconds: 20 });
  assert.equal(outcome.verdict, "passed");
  assert.equal(outcome.evidence.settledHeight, 720);
});

test("evaluateRungStable does not report passed while the rung is still climbing, even though currentTime advances continuously (the false negative this closes)", () => {
  const baseline = snap({ levelHeight: 180, currentTime: 0, at: 0 });
  const samples = [
    snap({ levelHeight: 180, currentTime: 2, at: 2000 }),
    snap({ levelHeight: 270, currentTime: 4, at: 4000 }),
    snap({ levelHeight: 360, currentTime: 6, at: 6000 }),
  ];
  // The exact samples reconfiguration measured: currentTime advances the
  // whole time, so the weaker check evaluateStablePlayback still passes --
  // that pass is the false negative's root cause, reproduced here as a
  // fact about the weaker check rather than asserted away.
  const weaker = evaluateStablePlayback({ baseline, samples, stabilizeSeconds: 4, timeoutSeconds: 20 });
  assert.equal(weaker.verdict, "passed");
  const outcome = evaluateRungStable({ baseline, samples, player: "hls", stabilizeSeconds: 4, timeoutSeconds: 20 });
  assert.notEqual(outcome.verdict, "passed");
  assert.equal(outcome.verdict, null);
  assert.equal(outcome.status, "pending");
});

test("evaluateRungStable reports blocked-not-failed, never a rank mismatch reported as a failure, if the rung never holds steady within the timeout", () => {
  const baseline = snap({ levelHeight: 180, currentTime: 0, at: 0 });
  const samples = [
    snap({ levelHeight: 180, currentTime: 2, at: 2000 }),
    snap({ levelHeight: 270, currentTime: 22, at: 22000 }), // still changing past the 20s timeout
  ];
  const outcome = evaluateRungStable({ baseline, samples, player: "hls", stabilizeSeconds: 4, timeoutSeconds: 20 });
  assert.equal(outcome.verdict, "blocked-not-failed");
  assert.notEqual(outcome.verdict, "measured-not-passed");
  assert.notEqual(outcome.verdict, "passed");
});

// requireHeldSeconds: 0 -- the oscillating-subject case. dash.js does not
// hold one rung for 8s on an uncapped connection at any timeout, so
// reconfiguration records the rung instead of requiring it to be flat.
// These pin that the relaxation is exactly that and nothing more.

test("evaluateRungStable with requireHeldSeconds 0 passes on an oscillating rung, as long as it is known and playing", () => {
  const baseline = snap({ levelHeight: 180, currentTime: 0, at: 0 });
  // The same never-settling samples the test above proves are blocked when a
  // flat rung is demanded.
  const samples = [
    snap({ levelHeight: 180, currentTime: 2, at: 2000 }),
    snap({ levelHeight: 360, currentTime: 4, at: 4000 }),
    snap({ levelHeight: 270, currentTime: 6, at: 6000 }),
  ];
  assert.notEqual(
    evaluateRungStable({ baseline, samples, player: "hls", stabilizeSeconds: 8, timeoutSeconds: 40 }).verdict,
    "passed",
  );
  const outcome = evaluateRungStable({ baseline, samples, player: "hls", stabilizeSeconds: 8, requireHeldSeconds: 0, timeoutSeconds: 40 });
  assert.equal(outcome.verdict, "passed");
  // The rung is still reported, which is the whole point of recording rather
  // than requiring it.
  assert.equal(outcome.evidence.settledHeight, 270);
});

test("evaluateRungStable with requireHeldSeconds 0 still blocks when the rung is unknown", () => {
  const baseline = snap({ levelHeight: null, currentTime: 0, at: 0 });
  const samples = [
    snap({ levelHeight: null, currentTime: 2, at: 2000 }),
    snap({ levelHeight: null, currentTime: 42, at: 42000 }),
  ];
  const outcome = evaluateRungStable({ baseline, samples, player: "hls", stabilizeSeconds: 8, requireHeldSeconds: 0, timeoutSeconds: 40 });
  assert.equal(outcome.verdict, "blocked-not-failed");
  assert.match(outcome.reason, /no known rung/);
});

test("evaluateRungStable with requireHeldSeconds 0 still blocks when playback is not advancing at all", () => {
  const baseline = snap({ levelHeight: 360, currentTime: 5, at: 0 });
  // A known rung, frozen: this is the case the precondition exists to catch,
  // and relaxing the flat-rung requirement must not let it through.
  const samples = [
    snap({ levelHeight: 360, currentTime: 5, at: 2000 }),
    snap({ levelHeight: 360, currentTime: 5, at: 42000 }),
  ];
  const outcome = evaluateRungStable({ baseline, samples, player: "hls", stabilizeSeconds: 8, requireHeldSeconds: 0, timeoutSeconds: 40 });
  assert.equal(outcome.verdict, "blocked-not-failed");
  assert.notEqual(outcome.verdict, "passed");
});

test("evaluateRungStable reports blocked-not-failed, never measured-not-passed, on a fatal error before the mutation", () => {
  const baseline = snap({ fatalErrors: 0, levelHeight: 720, at: 0 });
  const samples = [snap({ fatalErrors: 1, levelHeight: 720, at: 500 })];
  const outcome = evaluateRungStable({ baseline, samples, player: "hls" });
  assert.equal(outcome.verdict, "blocked-not-failed");
});

// --- classifyPageError / startupBlockCheck ---------------------------------
//
// Coordinator-requested regression: dash.js 4.7.4's own startup null-
// dereference must become a per-player blocked-not-failed verdict naming the
// library and the specific error, not an uncaught exception with no JSON,
// and it must never withhold the *other* player's own measurement.

test("classifyPageError attributes a dash.js stack to dash", () => {
  const err = { message: "Cannot read properties of null (reading 'range')", stack: "TypeError: ...\n    at de (http://127.0.0.1:8000/vendor/dashjs/dist/dash.all.min.js:2:222954)" };
  assert.equal(classifyPageError(err), "dash");
});

test("classifyPageError attributes an hls.js stack to hls", () => {
  const err = { message: "boom", stack: "Error: boom\n    at http://127.0.0.1:8000/vendor/hls.js/dist/hls.min.js:1:2345" };
  assert.equal(classifyPageError(err), "hls");
});

test("classifyPageError attributes an unrecognized stack to other rather than guessing", () => {
  const err = { message: "boom", stack: "Error: boom\n    at http://127.0.0.1:8000/index.html:10:1" };
  assert.equal(classifyPageError(err), "other");
});

test("startupBlockCheck reports blocked-not-failed by library name when a player's own bundle threw during startup", () => {
  const base = snap({ readyState: 0, currentTime: 0, _startupBlocked: "dashjs failed to initialize: Cannot read properties of null (reading 'range')" });
  const outcome = startupBlockCheck(base, "dash");
  assert.equal(outcome.verdict, "blocked-not-failed");
  assert.match(outcome.reason, /dashjs failed to initialize/);
});

test("startupBlockCheck reports blocked-not-failed when the library never loaded at all", () => {
  const base = { unsupported: true };
  const outcome = startupBlockCheck(base, "hls");
  assert.equal(outcome.verdict, "blocked-not-failed");
  assert.match(outcome.reason, /hls player did not load/);
});

test("startupBlockCheck returns null -- not blocked -- for a player with neither failure shape, so the other player's crash cannot erase it", () => {
  const base = snap({ readyState: 4, currentTime: 5 });
  assert.equal(startupBlockCheck(base, "hls"), null);
});

// --- heightsFromSizes / evaluateReconfigurationRecovery -------------------
//
// Coordinator-requested regression: expectedHeightAfterReconfiguration's
// rank-preservation model was retired after direct measurement --
// evaluateRungStable confirmed hls.js genuinely flat at 180p for 8.1s
// straight, and it still recovered on 360p once the mutation landed, on the
// uncapped connection reconfiguration/encoder-restart both run over.
// reconfigure-encoder is a full stop+restart, which resets ABR's own
// estimate, so rank is not preserved across that boundary by construction.
// These tests pin the replacement claim instead: advancing currentTime,
// unchanged fatal/stall counters, a height that belongs to the *new*
// ladder, and a fragment request after the boundary.

test("heightsFromSizes parses a leg->WxH map into the heights the new ladder encodes", () => {
  assert.deepEqual(heightsFromSizes({ hi: "640x360", mid: "480x270", lo: "320x180" }), [360, 270, 180]);
});

test("heightsFromSizes ignores a malformed size rather than throwing", () => {
  assert.deepEqual(heightsFromSizes({ hi: "640x360", mid: "not-a-size" }), [360]);
});

test("heightsFromSizes returns an empty array for no sizes at all", () => {
  assert.deepEqual(heightsFromSizes(undefined), []);
  assert.deepEqual(heightsFromSizes({}), []);
});

test("evaluateReconfigurationRecovery passes once currentTime advances past the boundary onto a new-ladder height with a fresh fragment request", () => {
  const baseline = snap({ fatalErrors: 0, at: 0 });
  const mutateSnapshot = snap({ currentTime: 10, levelHeight: 180, fragmentRequests: 5, at: 1000 });
  const samples = [
    snap({ currentTime: 11, levelHeight: 360, fragmentRequests: 6, at: 2000 }),
    snap({ currentTime: 22, levelHeight: 360, fragmentRequests: 9, at: 13000 }),
  ];
  const outcome = evaluateReconfigurationRecovery({
    player: "hls", baseline, mutateSnapshot, samples, newHeights: [360, 270, 180], freezeSeconds: 8, timeoutSeconds: 40,
  });
  assert.equal(outcome.verdict, "passed");
  assert.equal(outcome.evidence.height, 360);
});

// Mutation check: a boundary freeze -- currentTime not advancing for at
// least freezeSeconds -- must still fail this replacement claim exactly the
// way it failed the retired one. This is the shape
// 23-manual-verification-players-phase-6.md records at a reconfiguration
// boundary (a 10-20s freeze) and is exactly what a weaker claim must not
// paper over.
// #224: the rung label is read from the manifest once, so across a
// reconfiguration it is stale. The verdict has to read what the decoder is
// producing, and the two cases below are the two ways a label-only read goes
// wrong: a stale label that names a rung the new ladder no longer has, on a
// player that is in fact decoding the new ladder (a false failure), and a
// stale label that happens to name a height the new ladder also encodes, on
// a player still showing the old Configuration's frames (a false pass).
test("evaluateReconfigurationRecovery reads the decoded height, so a stale manifest label does not fail a player that is decoding the new ladder", () => {
  const baseline = snap({ fatalErrors: 0, at: 0 });
  const mutateSnapshot = snap({ currentTime: 10, levelHeight: 1080, decodedHeight: 1080, fragmentRequests: 5, at: 1000 });
  const samples = [
    snap({ currentTime: 11, levelHeight: 1080, decodedHeight: 1080, fragmentRequests: 6, at: 2000 }),
    // hls.js never reloads the multivariant playlist: the label stays 1080p
    // while the decoder is producing the new ladder's 720 lines.
    snap({ currentTime: 22, levelHeight: 1080, decodedHeight: 720, fragmentRequests: 9, at: 13000 }),
  ];
  const outcome = evaluateReconfigurationRecovery({
    player: "hls", baseline, mutateSnapshot, samples, newHeights: [720, 540, 360], freezeSeconds: 8, timeoutSeconds: 40,
  });
  assert.equal(outcome.verdict, "passed");
  assert.equal(outcome.evidence.height, 720);
  assert.equal(outcome.evidence.decodedHeight, 720);
  assert.equal(outcome.evidence.manifestHeight, 1080);
});

test("evaluateReconfigurationRecovery does not pass a stale manifest label that coincides with a new-ladder height while the decoder still shows the old frames", () => {
  const baseline = snap({ fatalErrors: 0, at: 0 });
  // The old ladder was 360/270/180 and the new one 480/360/240: a label of
  // 360p is stale and *also* one of the new heights.
  const mutateSnapshot = snap({ currentTime: 10, levelHeight: 360, decodedHeight: 360, fragmentRequests: 5, at: 1000 });
  const stillOld = [
    snap({ currentTime: 11, levelHeight: 360, decodedHeight: 360, fragmentRequests: 6, at: 2000 }),
    snap({ currentTime: 22, levelHeight: 360, decodedHeight: 360, fragmentRequests: 9, at: 13000 }),
  ];
  const pending = evaluateReconfigurationRecovery({
    player: "hls", baseline, mutateSnapshot, samples: stillOld, newHeights: [480, 360, 240], freezeSeconds: 8, timeoutSeconds: 40,
  });
  // 360 is in the new ladder, so a decoder at 360 lines is a legitimate
  // pass whichever Configuration coded them — the height alone cannot tell
  // them apart, and the verdict does not pretend it can.
  assert.equal(pending.verdict, "passed");
  // But a decoder still at the *old* top rung's 360 lines when the new
  // ladder is 900/600/300 is not decoding the new ladder, however the label
  // reads, and a label of 900p that a reloaded manifest might show cannot
  // rescue it either.
  const labelSaysNew = [
    snap({ currentTime: 11, levelHeight: 900, decodedHeight: 360, fragmentRequests: 6, at: 2000 }),
    snap({ currentTime: 22, levelHeight: 900, decodedHeight: 360, fragmentRequests: 9, at: 13000 }),
    snap({ currentTime: 52, levelHeight: 900, decodedHeight: 360, fragmentRequests: 12, at: 43000 }),
  ];
  const failed = evaluateReconfigurationRecovery({
    player: "hls", baseline, mutateSnapshot, samples: labelSaysNew, newHeights: [900, 600, 300], freezeSeconds: 8, timeoutSeconds: 40,
  });
  assert.equal(failed.verdict, "measured-not-passed");
  assert.match(failed.reason, /decoded height never matched/);
  assert.equal(failed.evidence.decodedHeight, 360);
  assert.equal(failed.evidence.manifestHeight, 900);
});

test("evaluateReconfigurationRecovery falls back to the manifest label for a snapshot that carries no decoded height", () => {
  const baseline = snap({ fatalErrors: 0, at: 0 });
  const mutateSnapshot = snap({ currentTime: 10, levelHeight: 180, fragmentRequests: 5, at: 1000 });
  const samples = [
    snap({ currentTime: 11, levelHeight: 360, decodedHeight: 0, fragmentRequests: 6, at: 2000 }),
    snap({ currentTime: 22, levelHeight: 360, decodedHeight: 0, fragmentRequests: 9, at: 13000 }),
  ];
  const outcome = evaluateReconfigurationRecovery({
    player: "hls", baseline, mutateSnapshot, samples, newHeights: [360, 270, 180], freezeSeconds: 8, timeoutSeconds: 40,
  });
  assert.equal(outcome.verdict, "passed");
  assert.equal(outcome.evidence.height, 360);
});

test("evaluateReconfigurationRecovery is measured-not-passed for a boundary freeze that never recovers within the timeout", () => {
  const baseline = snap({ fatalErrors: 0, at: 0 });
  const mutateSnapshot = snap({ currentTime: 10, levelHeight: 180, fragmentRequests: 5, at: 0 });
  // currentTime pinned at 10 for the whole window -- a frozen player, not a
  // slow one -- past both freezeSeconds and timeoutSeconds.
  const samples = [
    snap({ currentTime: 10, levelHeight: 180, fragmentRequests: 5, at: 9000 }),
    snap({ currentTime: 10, levelHeight: 180, fragmentRequests: 5, at: 41000 }),
  ];
  const outcome = evaluateReconfigurationRecovery({
    player: "hls", baseline, mutateSnapshot, samples, newHeights: [360, 270, 180], freezeSeconds: 8, timeoutSeconds: 40,
  });
  assert.equal(outcome.verdict, "measured-not-passed");
  assert.match(outcome.reason, /frozen/);
});

test("evaluateReconfigurationRecovery is measured-not-passed when the height never belongs to the new ladder, even with currentTime advancing", () => {
  const baseline = snap({ fatalErrors: 0, at: 0 });
  const mutateSnapshot = snap({ currentTime: 10, levelHeight: 540, fragmentRequests: 5, at: 0 });
  // currentTime keeps advancing (not frozen), but the height (540p) is a
  // stale rendition from the *old* ladder -- newHeights below never
  // includes it.
  const samples = [
    snap({ currentTime: 15, levelHeight: 540, fragmentRequests: 8, at: 5000 }),
    snap({ currentTime: 51, levelHeight: 540, fragmentRequests: 20, at: 41000 }),
  ];
  const outcome = evaluateReconfigurationRecovery({
    player: "hls", baseline, mutateSnapshot, samples, newHeights: [360, 270, 180], freezeSeconds: 8, timeoutSeconds: 40,
  });
  assert.equal(outcome.verdict, "measured-not-passed");
  assert.match(outcome.reason, /newly encoded ladder/);
});

test("evaluateReconfigurationRecovery is measured-not-passed when no fragment request follows the boundary, even on a new-ladder height", () => {
  const baseline = snap({ fatalErrors: 0, at: 0 });
  const mutateSnapshot = snap({ currentTime: 10, levelHeight: 180, fragmentRequests: 5, at: 0 });
  // currentTime advances and the height already reads as a new-ladder
  // value, but fragmentRequests never grows past the mutation snapshot --
  // coasting on an already-buffered segment that happens to report the new
  // height, not evidence of having fetched anything new.
  const samples = [
    snap({ currentTime: 15, levelHeight: 180, fragmentRequests: 5, at: 5000 }),
    snap({ currentTime: 51, levelHeight: 180, fragmentRequests: 5, at: 41000 }),
  ];
  const outcome = evaluateReconfigurationRecovery({
    player: "hls", baseline, mutateSnapshot, samples, newHeights: [360, 270, 180], freezeSeconds: 8, timeoutSeconds: 40,
  });
  assert.equal(outcome.verdict, "measured-not-passed");
  assert.match(outcome.reason, /fragment request/);
});

test("evaluateReconfigurationRecovery fails immediately on a fatal error regardless of height or fragment requests", () => {
  const baseline = snap({ fatalErrors: 0, at: 0 });
  const mutateSnapshot = snap({ currentTime: 10, levelHeight: 180, fragmentRequests: 5, at: 0 });
  const samples = [snap({ currentTime: 11, levelHeight: 360, fragmentRequests: 6, fatalErrors: 1, at: 1000 })];
  const outcome = evaluateReconfigurationRecovery({
    player: "hls", baseline, mutateSnapshot, samples, newHeights: [360, 270, 180],
  });
  assert.equal(outcome.verdict, "measured-not-passed");
});

// --- killRenditionPreconditionVerdict ------------------------------------
//
// Coordinator-requested regression: a kill-rendition outcome whose pre-cut
// rendition is not the cut leg must never come out "passed". This is the
// gate 23-manual-verification-players-phase-6.md's own control case names:
// cutting a leg nobody was using measures nothing.

test("killRenditionPreconditionVerdict never reports passed when the settle outcome itself is not passed", () => {
  const wrongRung = {
    verdict: "measured-not-passed",
    status: "failed",
    reason: "did not settle on the 540p rendition within 30s",
    evidence: { settledHeight: 720 },
  };
  const gate = killRenditionPreconditionVerdict(wrongRung, { leg: "lo", targetHeight: 540 });
  assert.equal(gate.met, false);
  assert.equal(gate.verdict, "blocked-not-failed");
  assert.notEqual(gate.verdict, "passed");
});

test("killRenditionPreconditionVerdict never reports passed when no settle outcome was collected at all", () => {
  const gate = killRenditionPreconditionVerdict(null, { leg: "lo", targetHeight: 540 });
  assert.equal(gate.met, false);
  assert.equal(gate.verdict, "blocked-not-failed");
});

test("killRenditionPreconditionVerdict passes through only a genuinely settled precondition", () => {
  const settled = {
    verdict: "passed",
    status: "settled",
    reason: "auto settled at 540p (cap 720p) and held for 6.0s",
    evidence: { settledHeight: 540 },
  };
  const gate = killRenditionPreconditionVerdict(settled, { leg: "lo", targetHeight: 540 });
  assert.equal(gate.met, true);
  assert.equal(gate.verdict, "passed");
});

test("killRenditionOutcome cannot pass when the player escaped the dead pinned rendition", () => {
  const recovery = { verdict: "passed", status: "settled", reason: "playback advanced", evidence: {} };
  const outcome = killRenditionOutcome(recovery, {
    targetHeight: 180,
    atCut: { level: 0, auto: false, height: 180 },
    atEnd: { auto: true, height: 360, held: false },
  });
  assert.equal(outcome.verdict, "measured-not-passed");
  assert.match(outcome.reason, /escaped.*dead rendition/);
});

test("killRenditionOutcome preserves a recovery failure when the pin escaped", () => {
  const recovery = { verdict: "measured-not-passed", status: "failed", reason: "fatal error", evidence: {} };
  const outcome = killRenditionOutcome(recovery, {
    targetHeight: 180,
    atCut: { level: 0, auto: false, height: 180 },
    atEnd: { auto: true, height: 360, held: false },
  });
  assert.equal(outcome.verdict, "measured-not-passed");
  assert.match(outcome.reason, /fatal error/);
});

// --- thumbnails (#485) ----------------------------------------------------

// A timeline.mpd as internal/dash writes it: a Period handed over at 1000s,
// whose image set's S run begins with the sheet holding that instant, ten
// seconds before the Period does, and Go's encoding/xml closing every element.
const TWO_PERIOD_MPD = `<?xml version="1.0" encoding="UTF-8"?>
<MPD xmlns="urn:mpeg:dash:schema:mpd:2011" type="dynamic" availabilityStartTime="1970-01-01T00:00:00Z">
  <Period id="P1" start="PT0S">
    <AdaptationSet contentType="image"><Representation id="v540-thumbs"><EssentialProperty schemeIdUri="http://dashif.org/thumbnail_tile" value="3x1"></EssentialProperty>
      <SegmentTemplate media="../1/v540-thumbs/$Number$.jpg" timescale="240000" startNumber="1"><SegmentTimeline><S t="0" d="7200000" r="4"></S></SegmentTimeline></SegmentTemplate></Representation></AdaptationSet>
  </Period>
  <Period id="P7" start="PT16M40S">
    <AdaptationSet contentType="video" mimeType="video/mp4"></AdaptationSet>
    <AdaptationSet contentType="image" mimeType="image/jpeg">
      <Representation id="v540-thumbs" bandwidth="20000" width="768" height="144" mimeType="image/jpeg">
        <EssentialProperty value="3x1" schemeIdUri="http://dashif.org/thumbnail_tile"></EssentialProperty>
        <SegmentTemplate media="../7/v540-thumbs/$Number$.jpg" timescale="240000" presentationTimeOffset="240000000" startNumber="33">
          <SegmentTimeline><S t="237600000" d="7200000" r="1"></S></SegmentTimeline>
        </SegmentTemplate>
      </Representation>
    </AdaptationSet>
  </Period>
</MPD>`;

test("parseXsDuration reads the durations an MPD states, and nothing else", () => {
  assert.equal(parseXsDuration("PT0S"), 0);
  assert.equal(parseXsDuration("PT1H2M3.5S"), 3723.5);
  assert.equal(parseXsDuration("P1DT1S"), 86401);
  assert.equal(parseXsDuration("PT"), null);
  assert.equal(parseXsDuration("1000"), null);
  assert.equal(parseXsDuration(null), null);
});

test("imageSheetsOfLastPeriod reads the newest Period's listed sheets on the presentation timeline", () => {
  assert.deepEqual(imageSheetsOfLastPeriod(TWO_PERIOD_MPD), {
    periodId: "P7",
    periodStart: 1000,
    // S@t is 990s on the grid's timescale and the offset restates the Period's
    // start, so the first listed sheet begins ten seconds before the Period.
    sheets: { tiles: 3, sheetSeconds: 30, firstSheet: 33, firstTime: 990, count: 2 },
  });
});

test("imageSheetsOfLastPeriod says when the newest Period has no image set to list", () => {
  const withheld = TWO_PERIOD_MPD.replace(/<AdaptationSet contentType="image" mimeType[\s\S]*?<\/AdaptationSet>/, "");
  assert.deepEqual(imageSheetsOfLastPeriod(withheld), { periodId: "P7", periodStart: 1000, sheets: null });
  assert.equal(imageSheetsOfLastPeriod("<MPD></MPD>"), null);
});

test("tileMidpoints names each cadence whose middle is in the span, once", () => {
  assert.deepEqual(tileMidpoints(990, 1050, 10), [995, 1005, 1015, 1025, 1035, 1045]);
  assert.deepEqual(tileMidpoints(997, 1020, 10), [1005, 1015]);
  assert.deepEqual(tileMidpoints(1000, 1000, 10), []);
});

const GEOMETRY = { tiles: 3, cadenceSeconds: 10 };
const SERVED = { status: 200, contentType: "image/jpeg" };

function answer(sheet, tile, overrides = {}) {
  return { url: `http://127.0.0.1:8000/channels/ladder/7/v540-thumbs/${sheet}.jpg`, x: tile * 256, y: 0, width: 256, height: 144, ...overrides };
}

test("judgeThumbnail takes the tile a time owes, across sheets, within one cadence", () => {
  // 1015s is tile 101: sheet 33 holds tiles 99, 100 and 101.
  const exact = judgeThumbnail({ time: 1015, thumbnail: answer(33, 2), fetched: SERVED }, GEOMETRY);
  assert.equal(exact.ok, true, exact.reason);
  assert.equal(exact.exact, true);
  const neighbour = judgeThumbnail({ time: 1015, thumbnail: answer(33, 1), fetched: SERVED }, GEOMETRY);
  assert.equal(neighbour.ok, true, neighbour.reason);
  assert.equal(neighbour.exact, false);
  const nextSheet = judgeThumbnail({ time: 1015, thumbnail: answer(34, 0), fetched: SERVED }, GEOMETRY);
  assert.equal(nextSheet.ok, true, nextSheet.reason);
});

test("judgeThumbnail refuses a tile two cadences off, the wrong row, and a sheet that is not served", () => {
  const far = judgeThumbnail({ time: 1015, thumbnail: answer(32, 2), fetched: SERVED }, GEOMETRY);
  assert.equal(far.ok, false);
  assert.match(far.reason, /tile 98 is -3 cadences from tile 101/);
  assert.equal(judgeThumbnail({ time: 1015, thumbnail: answer(33, 2, { y: 144 }), fetched: SERVED }, GEOMETRY).ok, false);
  const missing = judgeThumbnail({ time: 1015, thumbnail: answer(33, 2), fetched: { status: 404 } }, GEOMETRY);
  assert.match(missing.reason, /answered 404/);
  const html = judgeThumbnail({ time: 1015, thumbnail: answer(33, 2), fetched: { status: 200, contentType: "text/html" } }, GEOMETRY);
  assert.match(html.reason, /served as text\/html/);
  const none = judgeThumbnail({ time: 1015, thumbnail: null, fetched: null }, GEOMETRY);
  assert.match(none.reason, /no thumbnail/);
  const nameless = judgeThumbnail({ time: 1015, thumbnail: answer(33, 2, { url: "blob:x" }), fetched: SERVED }, GEOMETRY);
  assert.match(nameless.reason, /names no sheet number/);
});

test("evaluateThumbnailPoints passes three right points, fails one wrong one, and is blocked short of three", () => {
  const right = [1005, 1015, 1025].map((time) =>
    judgeThumbnail({ time, thumbnail: answer(33 + Math.floor((time - 990) / 30), Math.floor(((time - 990) % 30) / 10)), fetched: SERVED }, GEOMETRY));
  assert.equal(evaluateThumbnailPoints({ judged: right }).verdict, "passed");
  const wrong = [...right.slice(0, 2), judgeThumbnail({ time: 1025, thumbnail: null, fetched: null }, GEOMETRY)];
  assert.equal(evaluateThumbnailPoints({ judged: wrong }).verdict, "measured-not-passed");
  assert.equal(evaluateThumbnailPoints({ judged: right.slice(0, 2) }).verdict, "blocked-not-failed");
});

test("thumbnailFraction is the answered share, and none of nothing is not a share", () => {
  assert.deepEqual(thumbnailFraction([{ ok: true }, { ok: false }, { ok: false }, { ok: true }]), { answered: 2, total: 4, fraction: 0.5 });
  assert.deepEqual(thumbnailFraction([]), { answered: 0, total: 0, fraction: null });
});

// --- programmes (#1505) -------------------------------------------------

const T0 = Date.parse("2026-11-02T10:00:00Z");
const iso = (ms) => new Date(ms).toISOString().replace(".000Z", "Z");
function entry(fromMs, state, overrides = {}) {
  return { id: `ladder/${iso(fromMs)}`, title: "P", from: iso(fromMs), to: iso(fromMs + 8000), state, playable: true, ...overrides };
}

test("every programme scenario plays a list state and needs no --control", () => {
  assert.deepEqual(Object.keys(PROGRAMME_SCENARIOS).sort(), ["play-programme", "start-over", "start-over-behind"]);
  for (const s of Object.keys(PROGRAMME_SCENARIOS)) {
    assert.ok(SCENARIOS.includes(s), s);
    assert.equal(needsControl(s), false, s);
  }
});

test("play-programme picks the newest recorded programme closed two segments", () => {
  const list = [entry(T0, "recorded"), entry(T0 + 8000, "recorded"), entry(T0 + 16000, "recorded"), entry(T0 + 24000, "airing")];
  // T0+16 ended at T0+24, one segment ago: not yet; T0+8 ended at T0+16.
  const pick = pickProgramme(list, "recorded", T0 + 26000);
  assert.equal(pick.programme.from, iso(T0 + 8000));
  assert.equal(pick.programme.lengthSeconds, 8);
  assert.equal(pick.programme.state, "recorded");
  assert.equal(pickProgramme(list, "recorded", T0 + 28000).programme.from, iso(T0 + 16000));
});

test("a programme off the grid is judged over what its documents state, from From's position to To", () => {
  // From and To a second past the grid: the documents start at From's position
  // and end at To (#1577), nine seconds where To − From is eight.
  const list = [entry(T0 + 1000, "recorded"), entry(T0 + 9000, "airing")];
  assert.equal(pickProgramme(list, "recorded", T0 + 13000).programme.lengthSeconds, 9);
  assert.equal(pickProgramme(list, "airing", T0 + 14000).programme.lengthSeconds, 9);
});

test("play-programme skips an unplayable programme and waits when none is closed", () => {
  const list = [entry(T0, "recorded", { playable: false }), entry(T0 + 8000, "airing")];
  const pick = pickProgramme(list, "recorded", T0 + 12000);
  assert.equal(pick.programme, undefined);
  assert.equal(pick.waitMs, 2000);
  assert.equal(pickProgramme([], "recorded", T0).waitMs, 2000);
});

test("start-over waits for two segments of the airing programme", () => {
  const list = [entry(T0, "airing")];
  assert.deepEqual(pickProgramme(list, "airing", T0 + 1000).waitMs, 3000);
  assert.equal(pickProgramme(list, "airing", T0 + 4000).programme.from, iso(T0));
  assert.equal(pickProgramme(list, "airing", T0 + 6000).programme.from, iso(T0));
});

test("start-over waits for the next programme once the airing one ends within a segment", () => {
  const list = [entry(T0, "airing")];
  const pick = pickProgramme(list, "airing", T0 + 6500);
  assert.equal(pick.programme, undefined);
  assert.equal(pick.waitMs, 1500 + 4000);
  assert.equal(pickProgramme([entry(T0, "recorded")], "airing", T0).waitMs, 2000);
});

test("start-over-behind picks the airing programme between four and two segments before its end", () => {
  const list = [entry(T0, "airing", { to: iso(T0 + 50000) })];
  const early = pickProgramme(list, "behind", T0 + 1000);
  assert.equal(early.programme, undefined);
  assert.equal(early.waitMs, 49000 - 8000);
  const pick = pickProgramme(list, "behind", T0 + 42000);
  assert.equal(pick.programme.from, iso(T0));
  assert.equal(pick.programme.state, "airing");
  assert.equal(pick.programme.lengthSeconds, 50);
  assert.equal(pickProgramme(list, "behind", T0 + 46000).programme.from, iso(T0));
});

test("start-over-behind waits for the next programme once the airing one ends within two segments", () => {
  const list = [entry(T0, "airing", { to: iso(T0 + 50000) })];
  const pick = pickProgramme(list, "behind", T0 + 46500);
  assert.equal(pick.programme, undefined);
  assert.equal(pick.waitMs, 3500 + 50000 - 8000);
  assert.equal(pickProgramme([entry(T0, "recorded")], "behind", T0).waitMs, 2000);
});

function programmeSnap(overrides = {}) {
  return snap({ ended: false, duration: 8, firstPlayingTime: 0.1, startedLive: false, currentTime: 0.3, ...overrides });
}
const recorded = { from: iso(T0), to: iso(T0 + 8000), state: "recorded", lengthSeconds: 8 };
const airing = { ...recorded, state: "airing" };

test("a programme played to its length with ended passes", () => {
  const baseline = programmeSnap();
  const samples = [programmeSnap({ currentTime: 4, at: 3700 }), programmeSnap({ currentTime: 8, ended: true, at: 7800 })];
  assert.equal(evaluateProgrammeEnded({ baseline, samples, programme: recorded }).verdict, "passed");
  const live = programmeSnap({ startedLive: true });
  assert.equal(evaluateProgrammeEnded({ baseline: live, samples, programme: airing }).verdict, "passed");
});

test("a programme still playing is pending until its timeout", () => {
  const baseline = programmeSnap();
  const at = (ms) => [programmeSnap({ currentTime: 7.9, at: ms })];
  assert.equal(evaluateProgrammeEnded({ baseline, samples: at(10000), programme: recorded }).verdict, null);
  const late = evaluateProgrammeEnded({ baseline, samples: at(16000), programme: recorded });
  assert.equal(late.verdict, "measured-not-passed");
  assert.match(late.reason, /no ended within 16s/);
});

test("ended away from the programme's length fails", () => {
  const baseline = programmeSnap();
  const out = evaluateProgrammeEnded({ baseline, samples: [programmeSnap({ currentTime: 5.9, ended: true, at: 5700 })], programme: recorded });
  assert.equal(out.verdict, "measured-not-passed");
  assert.match(out.reason, /not within half a segment/);
});

test("ended one whole segment short of the programme's length fails (#1525)", () => {
  const baseline = programmeSnap();
  const out = evaluateProgrammeEnded({ baseline, samples: [programmeSnap({ currentTime: 6.016, ended: true, at: 6100 })], programme: recorded });
  assert.equal(out.verdict, "measured-not-passed");
  assert.match(out.reason, /not within half a segment/);
});

test("ended with media past the programme's length fails (#1532)", () => {
  const baseline = programmeSnap();
  const out = evaluateProgrammeEnded({
    baseline,
    samples: [programmeSnap({ currentTime: 8.010666, duration: 8.010666, ended: true, at: 7800 })],
    programme: recorded,
  });
  assert.equal(out.verdict, "measured-not-passed");
  assert.match(out.reason, /media runs past the programme's 8s/);
});

test("ended with media stopping a quarter segment short of the programme's length fails (#1577)", () => {
  const baseline = programmeSnap();
  const short = evaluateProgrammeEnded({
    baseline,
    samples: [programmeSnap({ currentTime: 7, duration: 7, ended: true, at: 7000 })],
    programme: recorded,
  });
  assert.equal(short.verdict, "measured-not-passed");
  assert.match(short.reason, /media stops short of the programme's 8s/);
  const frame = evaluateProgrammeEnded({
    baseline,
    samples: [programmeSnap({ currentTime: 7.979, duration: 7.979, ended: true, at: 7900 })],
    programme: recorded,
  });
  assert.equal(frame.verdict, "passed");
});

test("ended sooner than playing the programme takes fails", () => {
  const baseline = programmeSnap();
  const out = evaluateProgrammeEnded({ baseline, samples: [programmeSnap({ currentTime: 8, ended: true, at: 3000 })], programme: recorded });
  assert.equal(out.verdict, "measured-not-passed");
  assert.match(out.reason, /too soon/);
});

test("a programme first played away from its start fails", () => {
  const baseline = programmeSnap({ firstPlayingTime: 4.5 });
  const out = evaluateProgrammeEnded({ baseline, samples: [programmeSnap({ currentTime: 8, ended: true, at: 4000 })], programme: recorded });
  assert.equal(out.verdict, "measured-not-passed");
  assert.match(out.reason, /first played at 4.5s/);
});

test("a programme that jumps away from its start once playing fails (#1532)", () => {
  const baseline = programmeSnap({ firstPlayingTime: 2, currentTime: 38.1, startedLive: true });
  const out = evaluateProgrammeEnded({ baseline, samples: [programmeSnap({ currentTime: 8, ended: true, at: 8000 })], programme: airing });
  assert.equal(out.verdict, "measured-not-passed");
  assert.match(out.reason, /was at 38.1s once playing/);
});

test("a programme whose start the channel does not hold is blocked, not failed (#2400)", () => {
  // Step 4b's dash.js: the channel joined the airing programme 210 s late, so
  // its document lists from 210 s and the player rightly started there.
  const programme = { from: iso(T0), to: iso(T0 + 300000), state: "airing", lengthSeconds: 300 };
  const late = { firstPlayingTime: 210.338, currentTime: 210.418, startedLive: true };
  const samples = [programmeSnap({ ...late, seekable: { start: 210, end: 216.5 }, at: 1000 })];
  const held = evaluateProgrammeEnded({ baseline: programmeSnap({ ...late, seekable: { start: 210, end: 216.5 } }), samples, programme });
  assert.equal(held.verdict, "blocked-not-failed");
  assert.match(held.reason, /holds the programme from 210s, not its start/);
  // A document that lists the start within a segment judges the late first play as before.
  const listed = evaluateProgrammeEnded({ baseline: programmeSnap({ ...late, seekable: { start: 2, end: 216.5 } }), samples, programme });
  assert.equal(listed.verdict, "measured-not-passed");
  assert.match(listed.reason, /first played at 210.338s/);
});

test("a fatal error fails a programme that then ended", () => {
  const baseline = programmeSnap();
  const samples = [programmeSnap({ fatalErrors: 1, at: 1000 }), programmeSnap({ currentTime: 8, ended: true, fatalErrors: 1, at: 7800 })];
  assert.equal(evaluateProgrammeEnded({ baseline, samples, programme: recorded }).verdict, "measured-not-passed");
});

test("which document the player found open decides who owns the result", () => {
  const samples = [programmeSnap({ currentTime: 8, ended: true, at: 7800 })];
  const closedStartOver = evaluateProgrammeEnded({ baseline: programmeSnap({ startedLive: false }), samples, programme: airing });
  assert.equal(closedStartOver.verdict, "blocked-not-failed");
  const openRecorded = evaluateProgrammeEnded({ baseline: programmeSnap({ startedLive: true }), samples, programme: recorded });
  assert.equal(openRecorded.verdict, "measured-not-passed");
  assert.match(openRecorded.reason, /still open/);
  const unknown = evaluateProgrammeEnded({ baseline: programmeSnap({ startedLive: null }), samples, programme: recorded });
  assert.equal(unknown.verdict, "inconclusive-harness");
});

// --- node-restart (#2400) ----------------------------------------------

// pressSnap is one player's sample across a press: a second of play per second
// of wall time, 25 frames presented a second.
function pressSnap(second, extra = {}) {
  return { currentTime: 10 + second, at: second * 1000, framesPresented: 100 + 25 * second, bufferAhead: 4,
    waiting: 1, stalled: 0, error: 0, fatalErrors: 0, slate: false, ended: false, ...extra };
}
const pressBaseline = pressSnap(0);
const pressSamples = (n, extra = () => ({})) => Array.from({ length: n }, (_, i) => pressSnap(i + 1, extra(i + 1)));

test("node-restart passes once the player has played past the hand-over's buffer and two positions", () => {
  // Handed over at sample 2 (currentTime 13, 4 s buffered): the target is 13 + 4 + 2*2 = 21.
  const press = { state: "handed-over", decidedAt: 2 };
  const pending = evaluateNodeRestart({ baseline: pressBaseline, samples: pressSamples(10), press });
  assert.equal(pending.verdict, null);
  const passed = evaluateNodeRestart({ baseline: pressBaseline, samples: pressSamples(11), press });
  assert.equal(passed.verdict, "passed", passed.reason);
  assert.equal(passed.evidence.playThrough.target, 21);
});

test("node-restart fails a playhead that does not reach the hand-over's play-through at 1x and two positions more", () => {
  const press = { state: "handed-over", decidedAt: 2 };
  // From sample 4 on the playhead holds at 14 while frames still rise.
  const held = pressSamples(16, (i) => (i >= 4 ? { currentTime: 14 } : {}));
  const r = evaluateNodeRestart({ baseline: pressBaseline, samples: held, press });
  assert.equal(r.verdict, "measured-not-passed");
  assert.match(r.reason, /did not reach 21s/);
});

test("node-restart counts the start-up waiting in the baseline, and every later waiting, stalled or error event", () => {
  const press = { state: "pressed", pressedAt: 1 };
  assert.equal(evaluateNodeRestart({ baseline: pressBaseline, samples: pressSamples(3), press }).verdict, null);
  for (const counter of ["waiting", "stalled", "error"]) {
    const samples = pressSamples(3, (i) => (i === 3 ? { [counter]: pressBaseline[counter] + 1 } : {}));
    const r = evaluateNodeRestart({ baseline: pressBaseline, samples, press });
    assert.equal(r.verdict, "measured-not-passed", counter);
    assert.match(r.reason, new RegExp(`1 ${counter} event`), counter);
  }
  const fatal = evaluateNodeRestart({ baseline: pressBaseline, samples: pressSamples(2, () => ({ fatalErrors: 1 })), press });
  assert.match(fatal.reason, /fatal error/);
});

test("node-restart fails on a slate and on framesPresented that does not rise, and cannot judge a page with no frame count", () => {
  const press = { state: "pressed", pressedAt: 1 };
  const slate = evaluateNodeRestart({ baseline: pressBaseline, samples: pressSamples(3, (i) => ({ slate: i === 2 })), press });
  assert.equal(slate.verdict, "measured-not-passed");
  assert.match(slate.reason, /slate/);
  const flat = evaluateNodeRestart({ baseline: pressBaseline, samples: pressSamples(3, (i) => (i === 3 ? { framesPresented: 150 } : {})), press });
  assert.equal(flat.verdict, "measured-not-passed");
  assert.match(flat.reason, /framesPresented did not rise/);
  const none = evaluateNodeRestart({ baseline: { ...pressBaseline, framesPresented: undefined }, samples: pressSamples(2), press });
  assert.equal(none.verdict, "inconclusive-harness");
});

test("node-restart reads a refused press as blocked, an undecided one as failed, and no press under --observe as watched", () => {
  const samples = pressSamples(3);
  const refused = evaluateNodeRestart({ baseline: pressBaseline, samples, press: { state: "refused", reason: "R", decidedAt: 2 } });
  assert.equal(refused.verdict, "blocked-not-failed");
  assert.match(refused.reason, /refused.*: R$/);
  const undecided = evaluateNodeRestart({ baseline: pressBaseline, samples, press: { state: "undecided", reason: "U", decidedAt: 2 } });
  assert.equal(undecided.verdict, "measured-not-passed");
  const none = evaluateNodeRestart({ baseline: pressBaseline, samples, press: { state: "none", decidedAt: 2 } });
  assert.equal(none.verdict, "passed");
  assert.match(none.reason, /no press fell within this attempt/);
  // A fault fails the attempt whatever the press did.
  const faulted = evaluateNodeRestart({ baseline: pressBaseline, samples: pressSamples(3, () => ({ stalled: 1 })), press: { state: "refused", reason: "R" } });
  assert.equal(faulted.verdict, "measured-not-passed");
});

test("node-restart with a programme holds it to its end across the press", () => {
  const programme = { state: "recorded", lengthSeconds: 10 };
  const base = { ...pressBaseline, currentTime: 0.5, firstPlayingTime: 0.2, startedLive: false, duration: 10 };
  const play = (n, endAt = null) => Array.from({ length: n }, (_, i) => {
    const t = Math.min(0.5 + (i + 1), 10);
    return { ...pressSnap(i + 1), currentTime: t, duration: 10, ended: endAt !== null && i + 1 >= endAt };
  });
  const handed = { state: "handed-over", decidedAt: 1 };
  assert.equal(evaluateNodeRestart({ baseline: base, samples: play(5), press: handed, programme }).verdict, null);
  const ended = evaluateNodeRestart({ baseline: base, samples: play(10, 10), press: handed, programme });
  assert.equal(ended.verdict, "passed", ended.reason);
  // The programme over before the press was decided measured nothing across a press.
  const early = evaluateNodeRestart({ baseline: base, samples: play(10, 10), press: { state: "pressed", pressedAt: 9 }, programme });
  assert.equal(early.verdict, "blocked-not-failed");
  // Under --observe, a programme played to its end with no press is a watch with no fault.
  const watched = evaluateNodeRestart({ baseline: base, samples: play(10, 10), press: { state: "waiting" }, programme });
  assert.equal(watched.verdict, "passed");
  assert.match(watched.reason, /no press fell/);
});

test("node-restart on a programme the channel joined late is blocked, not failed, and keeps the press (#2552, #2495)", () => {
  // Step 4b's dash.js across a press: the channel holds the airing programme
  // from 210 s, so the player rightly first played there, past the programme's start.
  const programme = { state: "airing", lengthSeconds: 300 };
  const late = { firstPlayingTime: 210.338, startedLive: true, seekable: { start: 210, end: 216.5 } };
  const base = { ...pressBaseline, ...late, currentTime: 210.418 };
  const samples = pressSamples(3).map((s) => ({ ...s, currentTime: 210.418 + s.at / 1000 }));
  const handed = { state: "handed-over", decidedAt: 1 };
  const r = evaluateNodeRestart({ baseline: base, samples, press: handed, programme });
  assert.equal(r.verdict, "blocked-not-failed", r.reason);
  assert.match(r.reason, /holds the programme from 210s, not its start/);
  assert.deepEqual(r.evidence.press, handed);
  // The same play on a document that lists the start within a segment is the player's late first play.
  const listed = evaluateNodeRestart({ baseline: { ...base, seekable: { start: 1, end: 216.5 } }, samples, press: handed, programme });
  assert.equal(listed.verdict, "measured-not-passed");
  assert.match(listed.reason, /first played at 210.338s/);
});

// The first live node-restart run (#2486, 2486-observe): the driver samples
// at once after the start-up baseline, within one frame, so the first sample's
// frame count equals the baseline's. That is not a stall; frames must rise
// between the driver's own samples from the first on.
test("playbackFaultAcrossPress does not judge the first sample's frames against the start-up baseline, and still fails a stall after it", () => {
  const atStartUp = pressSnap(0, { at: 4, currentTime: 10.004 });
  assert.equal(playbackFaultAcrossPress(pressBaseline, [atStartUp, pressSnap(1), pressSnap(2)]), null);
  const stall = playbackFaultAcrossPress(pressBaseline, [atStartUp, pressSnap(1), pressSnap(2, { framesPresented: 125 })]);
  assert.match(stall.reason, /framesPresented did not rise between two samples \(125 then 125\)/);
  const stuckFromStart = playbackFaultAcrossPress(pressBaseline, [atStartUp, pressSnap(1, { framesPresented: 100 })]);
  assert.match(stuckFromStart.reason, /framesPresented did not rise between two samples \(100 then 100\)/);
});

// A load with fewer than two samples has no frames judged, so it does not pass
// (user, 2026-12-01, #2486 r5 N15): --observe reads a load started after its
// window as press "none" on its first sample (2486-observe3: five of six loads).
test("a node-restart load decided on fewer than two samples is blocked-not-failed, frames not judged; from two on, frames decide", () => {
  const none = { state: "none", decidedAt: 0 };
  const atStartUp = pressSnap(0, { at: 4, currentTime: 10.004 });
  const one = evaluateNodeRestart({ baseline: pressBaseline, samples: [pressSnap(1)], press: none });
  assert.equal(one.verdict, "blocked-not-failed");
  assert.equal(one.reason, "fewer than two samples, frames not judged");
  // Frozen at the baseline on its one sample: neither failed (the start-up race) nor passed.
  const frozen = evaluateNodeRestart({ baseline: pressBaseline, samples: [atStartUp], press: none });
  assert.equal(frozen.verdict, "blocked-not-failed");
  // Nor does a run pass with it beside a press handed over (the r5 reviewer's reproduction).
  const handed = evaluateNodeRestart({ baseline: pressBaseline, samples: pressSamples(11), press: { state: "handed-over", decidedAt: 2 } });
  assert.equal(handed.verdict, "passed");
  const run = observedRunVerdict([handed, frozen]);
  assert.equal(run.verdict, "blocked-not-failed");
  assert.equal(run.decidedPresses, 1);
  // A fault is judged against the baseline and still fails on one sample; a load still waiting is not decided.
  assert.equal(evaluateNodeRestart({ baseline: pressBaseline, samples: [pressSnap(1, { stalled: 1 })], press: none }).verdict, "measured-not-passed");
  assert.equal(evaluateNodeRestart({ baseline: pressBaseline, samples: [pressSnap(1)], press: { state: "waiting" } }).verdict, null);
  // From two samples on, frames decide: frozen fails, rising passes.
  const twoFrozen = evaluateNodeRestart({ baseline: pressBaseline, samples: [atStartUp, pressSnap(1, { framesPresented: 100 })], press: { state: "none", decidedAt: 1 } });
  assert.equal(twoFrozen.verdict, "measured-not-passed");
  assert.match(twoFrozen.reason, /framesPresented did not rise between two samples \(100 then 100\)/);
  assert.equal(evaluateNodeRestart({ baseline: pressBaseline, samples: [atStartUp, pressSnap(1)], press: { state: "none", decidedAt: 1 } }).verdict, "passed");
});

test("playbackFaultAcrossPress stops judging frames once the player has ended", () => {
  const samples = [pressSnap(1), pressSnap(2, { ended: true }), pressSnap(3, { ended: true, framesPresented: 150 })];
  assert.equal(playbackFaultAcrossPress(pressBaseline, samples), null);
});

// Option 1 (user, 2026-12-01, #2486 r6 N18): --observe on the live edge starts
// no load once its --soak-seconds window is over. A load not started is listed,
// never a pass and never counted; the run is the loads that ran (2486-observe3's
// shape: attempt 1's hls ran, its dash and attempts 2 and 3 were not started).
test("node-restart --observe on the live edge starts no load once its window is over, and the run is the loads that ran", () => {
  const observe = { observe: true, programme: null, soakDeadline: 1000 };
  assert.equal(loadNotStarted(observe, 999), null);
  assert.equal(loadNotStarted(observe, 1000), "not started, window over");
  // A pressing run and a --programme one have no window to close.
  assert.equal(loadNotStarted({ ...observe, observe: false }, 5000), null);
  assert.equal(loadNotStarted({ ...observe, programme: "start-over" }, 5000), null);
  const players = ["hls", "dash"];
  const load = (player, state, samples = pressSamples(11)) => ({ outcome: { [player]: evaluateNodeRestart({ baseline: pressBaseline, samples,
    press: { state, decidedAt: state === "none" ? samples.length - 1 : 2, reason: "R" } }) } });
  const run = (hls) => [attemptOfLoads(1, players, { hls }), attemptOfLoads(2, players, {}), attemptOfLoads(3, players, {})];
  const handed = run(load("hls", "handed-over"));
  assert.equal(handed.length, 3);
  assert.deepEqual(Object.keys(handed[0].outcome), ["hls"]);
  assert.deepEqual(handed[0].notStarted, { dash: "not started, window over" });
  assert.deepEqual(handed[2].outcome, {});
  assert.deepEqual(handed[2].notStarted, { hls: "not started, window over", dash: "not started, window over" });
  const soak = soakCompletion({ soakSeconds: 120, startedAtMs: 0, finishedAtMs: 125000 });
  const exit = (r) => (outcomeForRun(r.overall, null, soak).ok ? 0 : 1);
  const passed = runVerdict(handed, players, true);
  assert.equal(passed.overall, "passed");
  assert.equal(exit(passed), 0);
  const unseen = runVerdict(run(load("hls", "none")), players, true);
  assert.equal(unseen.overall, "blocked-not-failed");
  assert.match(unseen.observed.reason, /^no press seen/);
  assert.equal(exit(unseen), 1);
  const refused = runVerdict(run(load("hls", "refused")), players, true);
  assert.equal(refused.overall, "blocked-not-failed");
  assert.equal(exit(refused), 1);
  const mixed = runVerdict([attemptOfLoads(1, players, { hls: load("hls", "handed-over"), dash: load("dash", "refused") }), attemptOfLoads(2, players, {})], players, true);
  assert.equal(mixed.overall, "blocked-not-failed");
  // A load that did start and was decided on one sample (a start-up straddling the deadline) stays blocked (option c).
  const straddled = runVerdict([attemptOfLoads(1, players, { hls: load("hls", "handed-over"), dash: load("dash", "none", [pressSnap(1)]) })], players, true);
  assert.equal(straddled.overall, "blocked-not-failed");
  assert.equal(exit(straddled), 1);
});

test("parseGoDuration reads /api/config's durations in seconds", () => {
  assert.equal(parseGoDuration("30s"), 30);
  assert.equal(parseGoDuration("1m30s"), 90);
  assert.equal(parseGoDuration("500ms"), 0.5);
  assert.equal(parseGoDuration("1h0m0s"), 3600);
  assert.equal(parseGoDuration("thirty"), null);
  assert.equal(parseGoDuration(undefined), null);
});

test("node-restart's play-through is on the channel's own d", () => {
  // svt1 takes the source's 3.2 s: handed over at currentTime 13 with 4 s buffered, the target is 13 + 4 + 2*3.2.
  const press = { state: "handed-over", decidedAt: 2 };
  const r = evaluateNodeRestart({ baseline: pressBaseline, samples: pressSamples(11), press, segmentSeconds: 3.2 });
  assert.equal(r.verdict, null);
  assert.equal(r.evidence.playThrough.target, 13 + 4 + 6.4);
  assert.equal(evaluateNodeRestart({ baseline: pressBaseline, samples: pressSamples(14), press, segmentSeconds: 3.2 }).verdict, "passed");
});

test("segmentSecondsOf reads d off a media playlist, whatever its newest or a short position", () => {
  const playlist = "#EXTM3U\n#EXT-X-TARGETDURATION:4\n#EXTINF:3.200,\na.m4s\n#EXTINF:3.2,\nb.m4s\n#EXTINF:1.12,\nc.m4s\n#EXTINF:3.200,\nd.m4s\n";
  assert.equal(segmentSecondsOf(playlist), 3.2);
  assert.equal(segmentSecondsOf("#EXTM3U\n#EXTINF:2.000,\na.m4s\n"), 2);
  assert.equal(segmentSecondsOf("#EXTM3U\n"), null);
});

test("firstVariantOf is a master playlist's first variant", () => {
  const master = '#EXTM3U\n#EXT-X-MEDIA:TYPE=AUDIO,URI="a0.m3u8"\n#EXT-X-STREAM-INF:BANDWIDTH=1\nv1.m3u8\n#EXT-X-STREAM-INF:BANDWIDTH=2\nv2.m3u8\n';
  assert.equal(firstVariantOf(master), "v1.m3u8");
  assert.equal(firstVariantOf("#EXTM3U\n"), null);
});

test("pressOutcomeBoundSeconds is the node's own bounds: five positions, the seal and the answer at the drain timeout, 10 s of start", () => {
  assert.equal(pressOutcomeBoundSeconds(3.2, 30), 16 + 60 + 10);
  assert.equal(pressOutcomeBoundSeconds(2, 30), 80);
});

// B2 (user, 2026-11-27, #2486 option 1): an --observe run is graded on whether
// it saw a press decided, not attempt by attempt alone.
test("an --observe run that saw no press decided is blocked, no press seen; a run passes only with a press handed over and nothing stalled", () => {
  const watched = (state, extra = {}) => evaluateNodeRestart({ baseline: pressBaseline, samples: pressSamples(11, () => extra),
    press: { state, decidedAt: 2, reason: "R" } });
  const none = [watched("none"), watched("none"), watched("none")];
  for (const o of none) assert.equal(o.verdict, "passed");
  const unseen = observedRunVerdict(none);
  assert.equal(unseen.verdict, "blocked-not-failed");
  assert.match(unseen.reason, /^no press seen/);
  assert.equal(unseen.decidedPresses, 0);
  const seen = observedRunVerdict([watched("none"), watched("handed-over"), watched("none")]);
  assert.equal(seen.verdict, "passed");
  assert.equal(seen.decidedPresses, 1);
  assert.equal(seen.reason, null);
  // A refused press is a decided one; its attempt's own verdict stands.
  assert.equal(observedRunVerdict([watched("refused")]).decidedPresses, 1);
  assert.equal(observedRunVerdict([watched("refused")]).verdict, "blocked-not-failed");
  // One press handed over and another refused is not a pass (user, 2026-11-30).
  assert.equal(observedRunVerdict([watched("handed-over"), watched("refused")]).verdict, "blocked-not-failed");
  // A stall is the stall, press or none.
  const stalled = observedRunVerdict([watched("none", { stalled: 1 })]);
  assert.equal(stalled.verdict, "measured-not-passed");
  assert.equal(observedRunVerdict([watched("handed-over", { stalled: 1 })]).verdict, "measured-not-passed");
});

// N9 (#2486 review r3): the run's verdict, as drive.mjs main reports and exits on it.
test("an --observe run's verdict is observedRunVerdict's, and without --observe the attempts' combined verdict", () => {
  const watched = (state) => evaluateNodeRestart({ baseline: pressBaseline, samples: pressSamples(11, () => ({})),
    press: { state, decidedAt: 2, reason: "R" } });
  const attempts = [{ outcome: { hls: watched("none") } }, { outcome: { hls: watched("none"), dash: undefined } }];
  const observedRun = runVerdict(attempts, ["hls", "dash"], true);
  assert.equal(observedRun.overall, "blocked-not-failed");
  assert.match(observedRun.observed.reason, /^no press seen/);
  const plain = runVerdict(attempts, ["hls", "dash"], false);
  assert.equal(plain.overall, "passed");
  assert.equal(plain.observed, null);
});
