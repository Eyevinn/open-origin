// hack/player/assertions.mjs — pure snapshot logic for the Chrome driver.
//
// Everything here is a pure function over `window.openOriginHarness.snapshot()`
// shapes (see index.html) and imports nothing from Playwright, so
// `assertions.test.mjs` proves the state machine with `node --test` and no
// browser at all. `drive.mjs` is the only file in this directory that opens a
// page; it calls these functions on the snapshots it collects rather than
// deciding pass/fail inline, so the decision logic and the browser plumbing
// can be reviewed, tested, and mutated separately.
//
// Three misclassification traps this file exists to close, each with a
// dedicated test in assertions.test.mjs:
//
//   1. dash.js fires exactly one `waiting` event while it buffers its first
//      segment. A baseline snapshot taken once, right after playback visibly
//      starts, already carries that count — every later comparison diffs
//      against that same baseline, so the one-time startup wait is counted
//      once and never mistaken for a switch stall.
//   2. `hls.nextLevel` / dash's `setQualityFor` do not flush the buffer
//      (README.md, "The buttons use nextLevel, not currentLevel"), so the
//      level actually rendered lags the call by however much was already
//      buffered — two to three segments at the default. A sample taken
//      before that drains reports the *old* level truthfully: it is
//      `pending`, not `failed`.
//   3. A fatal error is a failure even if `currentTime` later advances — a
//      player that resumes playing something does not retract having fatally
//      errored on the thing it was asked to do.

export const SCENARIOS = Object.freeze([
  "abr-settle",
  "forced-switch",
  "kill-rendition",
  "encoder-restart",
  "reconfiguration",
  "dvr-seek",
  "thumbnails",
  "pdt-step",
  "play-programme",
  "start-over",
  "start-over-behind",
  "node-restart",
]);

// The verification ledger vocabulary. The driver emits the first four while
// the remaining lifecycle verdicts are recorded by hand. Keeping all of them
// here lets the CLI validate --expect-verdict against the shared vocabulary.
export const VERDICTS = Object.freeze([
  "passed",
  "measured-not-passed",
  "blocked-not-failed",
  "inconclusive-harness",
  "owed",
  "withdrawn",
  "closed-regression-guarded",
]);

export function validateExpectedVerdict(verdict) {
  if (verdict == null) return null;
  if (VERDICTS.includes(verdict)) return verdict;
  throw new Error(`--expect-verdict must be one of: ${VERDICTS.join(", ")}; got ${verdict}`);
}

// Scenarios whose mutation only the origin side can perform (cut a leg,
// stop/restart ffmpeg, restart the feed at new sizes) — see
// internal/live/harness_live_test.go's cutLeg/restoreLeg, stopFeed/
// restartFeed, startFeedWithSizes; or, for pdt-step, wait for a PDT step the
// origin was started to make (internal/live/pdtplayer_live_test.go).
// Everything else is player-API-only and needs no --control endpoint.
export const CONTROL_SCENARIOS = Object.freeze([
  "kill-rendition",
  "encoder-restart",
  "reconfiguration",
  "thumbnails",
  "pdt-step",
]);

export function needsControl(scenario) {
  return CONTROL_SCENARIOS.includes(scenario);
}

// hack/live's committed templates pin segmentDuration to 2s (ladder.cue.tmpl,
// watermark.cue.tmpl). A forced switch becomes visible only after the buffer
// that existed at the moment of the call drains — "two to three segments at
// the default" per README.md — so the wait budget for a forced switch has to
// cover that many segments, not one segment duration, or a still-draining
// switch reads as a failure.
export const SEGMENT_DURATION_SECONDS = 2;
export const SWITCH_DRAIN_SEGMENTS = 3;
export const SWITCH_SETTLE_TIMEOUT_SECONDS =
  SWITCH_DRAIN_SEGMENTS * SEGMENT_DURATION_SECONDS + 4;

// --- snapshot field access, hls.js and dash.js under one name ---------

export function levelOf(snapshot, player) {
  return player === "hls" ? snapshot.level : snapshot.quality;
}

export function heightOf(snapshot, player) {
  return player === "hls" ? snapshot.levelHeight : snapshot.qualityHeight;
}

// renderedHeightOf is the height the decoder is producing, when the page
// reports one, and the manifest's rung label otherwise. The two differ
// exactly when it matters: both players read their rung table from the
// manifest once at load and hls.js never reloads the multivariant playlist
// during live playback, so across a reconfiguration `levelHeight` /
// `qualityHeight` go on naming the ladder that *was* (#224 — a person read
// "1080p" through a 1080 -> 720 -> 900 change while the proxy log showed the
// new Configuration's segments being fetched). `decodedHeight` is
// videoHeight, what is on screen now. The fallback keeps the verdict
// readable over a snapshot from a page that predates the field; a decoded
// height of 0 is "no frame decoded yet" and falls back for the same reason.
export function renderedHeightOf(snapshot, player) {
  return snapshot.decodedHeight > 0 ? snapshot.decodedHeight : heightOf(snapshot, player);
}

export function levelsOf(snapshot, player) {
  return (player === "hls" ? snapshot.levels : snapshot.qualities) || [];
}

export function maxHeight(snapshot, player) {
  return levelsOf(snapshot, player).reduce(
    (max, l) => Math.max(max, l.height || 0),
    0,
  );
}

export function stallCounters(snapshot) {
  return {
    waiting: snapshot.waiting,
    stalled: snapshot.stalled,
    error: snapshot.error,
    fatalErrors: snapshot.fatalErrors,
  };
}

// elapsedSeconds reads both snapshots' `at` (performance.now() on the same
// page), so it is meaningful only between two snapshots of the same page.
//
// It is **wall clock, not playback advance**, and no prose built from it may
// say otherwise. The two are not interchangeable and the difference is the
// whole of what a recovery scenario measures: a frozen player accumulates
// elapsed seconds exactly as fast as a healthy one. The tell that this had gone
// wrong in a reason string was two engines reporting 34.256200000047684 --
// identical to twelve decimals. Two players do not advance playback identically
// to twelve decimals; they do share a clock.
export function elapsedSeconds(fromSnapshot, toSnapshot) {
  return (toSnapshot.at - fromSnapshot.at) / 1000;
}

// advancedSeconds is the other half of that pair: how far the media timeline
// actually moved between two snapshots, which is the quantity a reader means by
// "playback advanced".
export function advancedSeconds(fromSnapshot, toSnapshot) {
  return toSnapshot.currentTime - fromSnapshot.currentTime;
}

// --- a player library's own startup failure, distinguished from a
// scenario's own measurement -------------------------------------------
//
// classifyPageError attributes an uncaught page-level exception (a
// Playwright `pageerror` event) to the player library whose own bundle the
// stack trace names, or "other" when it names neither -- one page carries
// both hls.js and dash.js, and only one of them may have actually thrown.
// Traced directly (see hack/player/README.md, "Known library defect: dash.js
// startup null-dereference"): dash.js 4.7.4 can throw `Cannot read
// properties of null (reading 'range')` out of its own minified
// `dash.all.min.js`, from `getCurrentDVRInfo().range` being called before
// its DVR/AST-in-future state is populated -- a genuine dash.js defect,
// external to this repository, that surfaces more readily under real
// resource contention (a loaded composed harness) than a lightly loaded
// standalone check. Before this, an uncaught exception here crashed the
// whole attempt with no JSON at all, which could not distinguish "dash.js
// broke" from "hls.js broke" from "the harness itself broke" -- exactly the
// property this phase exists to establish. Now it becomes a per-player
// blocked-not-failed verdict instead: the other player is unaffected and is
// still evaluated on its own merits.
export function classifyPageError(err) {
  const stack = String((err && (err.stack || err.message)) || "");
  if (/dash\.?all|dashjs|dash\.mediaplayer/i.test(stack)) return "dash";
  if (/hls\.min|hls\.js/i.test(stack)) return "hls";
  return "other";
}

// startupBlockCheck is the one place every scenario runner asks "can this
// player even be evaluated?" before doing anything scenario-specific.
// base.unsupported (index.html: the library script itself never loaded, or
// the browser lacks MSE) and base._startupBlocked (drive.mjs's
// captureBaseline: the library loaded but threw before playback could
// start, attributed by classifyPageError) are two different failure shapes
// with the same consequence -- neither one is evidence about the scenario
// under test, so both report blocked-not-failed, never measured-not-passed,
// and never prevent the *other* player's own result.
export function startupBlockCheck(base, player) {
  if (base.unsupported) {
    return { verdict: "blocked-not-failed", status: "blocked", reason: `${player} player did not load` };
  }
  if (base._startupBlocked) {
    return { verdict: "blocked-not-failed", status: "blocked", reason: base._startupBlocked, evidence: { pageErrors: base._startupBlockedErrors || [] } };
  }
  return null;
}

// --- baseline / stall bookkeeping (trap 1) -----------------------------

export function fatalSinceBaseline(baseline, sample) {
  return sample.fatalErrors > baseline.fatalErrors;
}

export function newStallSinceBaseline(baseline, sample) {
  return sample.waiting > baseline.waiting || sample.stalled > baseline.stalled;
}

export function stallsUnchangedSinceBaseline(baseline, sample) {
  return (
    !newStallSinceBaseline(baseline, sample) &&
    !fatalSinceBaseline(baseline, sample)
  );
}

export function timeAdvanced(before, after, minSeconds = 1) {
  return after.currentTime - before.currentTime >= minSeconds;
}

// --- how long the playhead has been standing still, right now -----------
//
// The freeze detector below is a *fixed* trailing window: it asks whether
// currentTime moved across the whole of the last freezeSeconds. That question
// cannot be answered yes-or-no until freezeSeconds after the freeze began, and
// in the interval between the two it answers "not frozen" -- which is true, and
// is not the same statement as "advancing".
//
// Measured, on the run that made this necessary: dash.js advanced ~8.3s past a
// kill-rendition cut and then held currentTime for 52 consecutive samples. At
// 34s of observation the trailing 30s window straddled both the moving part and
// the stuck part, so "frozen" was false, and every other pass condition was
// met. The verdict latched. Detection would have needed 38.3s.
//
// stallSecondsAtEnd is the question the fixed window cannot ask: how long has
// the playhead been where it is *as of the last sample*. It walks back while
// currentTime has not moved 0.5s and returns the wall-clock span it covered, so
// a freeze in progress shows up from about half a second after it starts rather
// than only once it is freezeSeconds old. A pass gated on this cannot be issued
// mid-freeze, whatever the freeze window's arithmetic works out to.
export function stallSecondsAtEnd(samples) {
  if (!samples || samples.length === 0) return 0;
  const last = samples[samples.length - 1];
  let start = last;
  for (let i = samples.length - 1; i >= 0; i--) {
    if (timeAdvanced(samples[i], last, 0.5)) break;
    start = samples[i];
  }
  return elapsedSeconds(start, last);
}

// STALL_GRACE_SECONDS is how much standing still is ordinary rather than a
// freeze in progress. It has to clear a live-edge player waiting for its next
// fetch: at the 2s segment default a healthy player routinely shows a couple of
// seconds of flat currentTime between segments, and the 500ms poll interval
// needs two or three samples before it can see 0.5s of movement at all. Five
// seconds is two segments plus a sample.
//
// Being over it is never a failure on its own -- it withholds the pass and
// keeps polling. It only becomes a verdict if the playhead is still standing
// still when the observation budget runs out, which is a different and weaker
// claim than the freeze detector's, and is reported as such.
export const STALL_GRACE_SECONDS = 5;

// unfailableWindowVerdict refuses a parameter set that cannot produce a
// trustworthy pass, out loud, instead of producing an untrustworthy one.
//
// A pass is withheld until minObservationSeconds have elapsed; the poll loop
// stops at timeoutSeconds. A floor above the budget means a perfectly healthy
// player never reaches a verdict and is recorded as "driver timed out" --
// measured-not-passed for a harness reason, attributed to the player. That is
// the same class of mistake as the one this whole gate exists to fix: an
// instrument whose arithmetic decides the answer before the measurement does.
// The relationship between these three numbers was implicit for as long as it
// was wrong, so it is checked here rather than left to whoever next edits a
// default.
export function unfailableWindowVerdict({ freezeSeconds, minObservationSeconds, timeoutSeconds }) {
  if (minObservationSeconds <= timeoutSeconds) return null;
  return {
    verdict: "inconclusive-harness",
    status: "failed",
    reason: `this scenario cannot produce a pass: it withholds one until ${minObservationSeconds}s of observation ` +
      `(a ${freezeSeconds}s freeze window plus its onset allowance) but stops polling at ${timeoutSeconds}s`,
    evidence: { freezeSeconds, minObservationSeconds, timeoutSeconds },
  };
}

// --- forced switch (trap 2, trap 3) -------------------------------------

// switchStatus classifies one sample against the call that triggered the
// switch. It never returns "failed" for a level mismatch alone — only a
// fatal error (since baseline) fails a single sample; everything else that
// has not yet reached the target level is "pending".
export function switchStatus(baseline, sample, player, targetLevel) {
  if (fatalSinceBaseline(baseline, sample)) {
    return { status: "failed", reason: "fatal error observed" };
  }
  if (levelOf(sample, player) !== targetLevel) {
    return { status: "pending", reason: "level has not switched yet" };
  }
  return { status: "settled", reason: "level matches target" };
}

// evaluateForcedSwitch scans every sample collected so far (oldest to
// newest) and decides a verdict, or returns verdict: null to mean "keep
// polling" — drive.mjs stops polling once verdict is non-null or its own
// timeout elapses. A fatal error at *any* point makes the final verdict
// measured-not-passed even if a later sample looks healthy (trap 3): once
// `sawFatal` is set it is never cleared.
export function evaluateForcedSwitch({
  player,
  targetLevel,
  baseline,
  callSnapshot,
  samples,
  timeoutSeconds = SWITCH_SETTLE_TIMEOUT_SECONDS,
}) {
  if (samples.length === 0) {
    return { verdict: null, status: "pending", reason: "no samples yet" };
  }
  let sawFatal = false;
  for (const sample of samples) {
    if (fatalSinceBaseline(baseline, sample)) sawFatal = true;
  }
  const last = samples[samples.length - 1];
  if (sawFatal) {
    return {
      verdict: "measured-not-passed",
      status: "failed",
      reason: "fatal error observed during forced switch",
      evidence: { baselineFatal: baseline.fatalErrors, lastFatal: last.fatalErrors },
    };
  }
  const current = switchStatus(baseline, last, player, targetLevel);
  if (current.status !== "settled") {
    const elapsed = elapsedSeconds(callSnapshot, last);
    if (elapsed < timeoutSeconds) {
      return { verdict: null, status: "pending", reason: current.reason };
    }
    return {
      verdict: "measured-not-passed",
      status: "failed",
      reason: `switch not settled within ${timeoutSeconds}s`,
      evidence: { elapsed, level: levelOf(last, player), targetLevel },
    };
  }
  if (!timeAdvanced(callSnapshot, last, 1)) {
    const elapsed = elapsedSeconds(callSnapshot, last);
    if (elapsed < timeoutSeconds) {
      return { verdict: null, status: "pending", reason: "currentTime has not advanced yet" };
    }
    return {
      verdict: "measured-not-passed",
      status: "failed",
      reason: "currentTime did not advance after the switch settled",
      evidence: { before: callSnapshot.currentTime, after: last.currentTime },
    };
  }
  if (!stallsUnchangedSinceBaseline(baseline, last)) {
    return {
      verdict: "measured-not-passed",
      status: "failed",
      reason: "stall/fatal counters changed since the post-startup baseline",
      evidence: { baseline: stallCounters(baseline), last: stallCounters(last) },
    };
  }
  return {
    verdict: "passed",
    status: "settled",
    reason: "level matches target with advancing time and unchanged counters",
    evidence: { targetLevel, currentTime: last.currentTime },
  };
}

// --- ABR settle ----------------------------------------------------------

// evaluateAbrSettle requires the auto-selected height to drop below the top
// rendition (the bandwidth cap must make that true — see README.md "Cap the
// bandwidth, or the ladder never gets used") and to hold there for
// `stabilizeSeconds` before calling it settled. A fatal error fails
// immediately regardless of height.
//
// `expectedHeight`, when given, tightens "settled below the top rendition"
// to "settled at exactly this rung" — this is the precondition
// kill-rendition reuses (rather than a sleep) to confirm the leg it is
// about to cut is actually the rendition in use before cutting it. Without
// this, a settle that lands one rung above or below the intended target
// would read as a pass for the wrong reason.
export function evaluateAbrSettle({
  player,
  baseline,
  samples,
  stabilizeSeconds = 6,
  timeoutSeconds = 30,
  expectedHeight = null,
}) {
  if (samples.length === 0) {
    return { verdict: null, status: "pending", reason: "no samples yet" };
  }
  const last = samples[samples.length - 1];
  if (fatalSinceBaseline(baseline, last)) {
    return {
      verdict: "measured-not-passed",
      status: "failed",
      reason: "fatal error during ABR settle",
      evidence: { fatalErrors: last.fatalErrors },
    };
  }
  const cap = maxHeight(last, player);
  const settledHeight = heightOf(last, player);
  const elapsed = elapsedSeconds(baseline, last);
  const belowTop = settledHeight && cap && settledHeight < cap;
  const atExpected = expectedHeight == null || settledHeight === expectedHeight;
  if (!belowTop || !atExpected) {
    if (elapsed < timeoutSeconds) {
      return {
        verdict: null,
        status: "pending",
        reason: expectedHeight != null
          ? `has not settled on the ${expectedHeight}p rendition yet`
          : "has not settled below the top rendition yet",
      };
    }
    return {
      verdict: "measured-not-passed",
      status: "failed",
      reason: expectedHeight != null
        ? `did not settle on the ${expectedHeight}p rendition within ${timeoutSeconds}s`
        : `did not settle below the top rendition within ${timeoutSeconds}s`,
      evidence: { settledHeight, cap, expectedHeight },
    };
  }
  let windowStart = samples.length - 1;
  while (windowStart > 0 && heightOf(samples[windowStart - 1], player) === settledHeight) {
    windowStart--;
  }
  const windowSpan = elapsedSeconds(samples[windowStart], last);
  if (windowSpan < stabilizeSeconds) {
    if (elapsed < timeoutSeconds) {
      return { verdict: null, status: "pending", reason: "settled height has not stabilized long enough yet" };
    }
    return {
      verdict: "measured-not-passed",
      status: "failed",
      reason: "height never stabilized for the required window",
      evidence: { settledHeight, windowSpan, stabilizeSeconds },
    };
  }
  if (!timeAdvanced(samples[windowStart], last, Math.max(stabilizeSeconds - 2, 1))) {
    return {
      verdict: "measured-not-passed",
      status: "failed",
      reason: "currentTime did not advance through the settle window",
      evidence: { windowSpan },
    };
  }
  return {
    verdict: "passed",
    status: "settled",
    reason: `auto settled at ${settledHeight}p (cap ${cap}p) and held for ${windowSpan.toFixed(1)}s`,
    evidence: { settledHeight, cap, windowSpan },
  };
}

// --- deriving a bandwidth cap from the served ladder ----------------------
//
// 2.2 Mbit/s (README.md's original figure) was tuned to one config's
// declared bitrates (examples/abr-ladder.cue: 540p@1412k 720p@3274k
// 1080p@6310k) and sits between the bottom two rungs there. Against a
// different config's declared bitrates it can sit between different rungs
// entirely -- measured directly: hack/live/ladder.cue.tmpl's ladder is
// 900k/1800k/3000k, where 2.2 Mbit/s sits between *mid* and *hi*, so `auto`
// settles on the mid leg and capping at that fixed figure while trying to
// test the lo leg measures nothing. deriveCapBps reads the ladder actually
// being served (from a snapshot's own `levels`/`qualities`, which carry real
// measured-or-declared bitrates) and picks a cap strictly between the
// target rendition's rung and the next one up, so it is correct for
// whichever config produced the snapshot.
export function deriveCapBps(levels, targetHeight) {
  if (!levels || levels.length === 0) return null;
  const sorted = [...levels].sort((a, b) => a.height - b.height);
  const idx = sorted.findIndex((l) => l.height === targetHeight);
  if (idx === -1) return null;
  const above = sorted[idx + 1];
  if (!above) return null; // the target is already the top rung; no cap selects it over something higher
  return Math.round((sorted[idx].bitrate + above.bitrate) / 2);
}

// --- the kill-rendition precondition gate --------------------------------
//
// A settle outcome (evaluateAbrSettle with expectedHeight set) is the raw
// measurement; this is the gate kill-rendition actually applies before
// cutting anything. The only way it reports `met: true` is a settle outcome
// whose own verdict was "passed" -- a wrong rung, a fatal error, or an
// exhausted timeout all become blocked-not-failed here, never "passed",
// because the mutation this scenario exists to measure has not even started
// yet (23-manual-verification-players-phase-6.md's own control case: "a
// dead rendition costs a player nothing unless it is the rendition in
// use" -- a kill-rendition run that never established that precondition is
// that control case, not the scenario).
export function killRenditionPreconditionVerdict(settleOutcome, { leg, targetHeight } = {}) {
  if (settleOutcome && settleOutcome.verdict === "passed") {
    return { met: true, ...settleOutcome };
  }
  return {
    met: false,
    verdict: "blocked-not-failed",
    status: "blocked",
    reason: `precondition not met: never settled on the ${targetHeight}p rendition the "${leg}" leg feeds` +
      (settleOutcome ? ` (${settleOutcome.reason})` : " (no settle outcome collected)"),
    evidence: (settleOutcome && settleOutcome.evidence) || {},
  };
}

export function killRenditionOutcome(recovery, { targetHeight, atCut, atEnd }) {
  if (!atEnd || atEnd.held) return recovery;
  const escaped = `the player escaped the dead rendition: pinned to ${targetHeight}p ` +
    `(level ${atCut.level}, auto false) at the cut, ended at height ${atEnd.height} with auto ${atEnd.auto}`;
  if (recovery.verdict !== "passed") return { ...recovery, reason: `${recovery.reason}; ${escaped}` };
  return {
    ...recovery,
    verdict: "measured-not-passed",
    status: "failed",
    reason: `${escaped}; continued playback therefore does not prove tolerance while pinned`,
  };
}

// --- a stable-playback precondition for scenarios that mutate the whole
// feed (encoder-restart, reconfiguration) -------------------------------
//
// Unlike kill-rendition, these mutations affect every rendition equally, so
// there is no specific rung to wait for -- only that the player was
// genuinely playing, not still mid-startup, when the mutation landed. A
// fatal error or a lack of continuous advancement before the mutation is a
// harness/timing problem, not a finding about the mutation itself, so this
// reports blocked-not-failed rather than measured-not-passed.
export function evaluateStablePlayback({ baseline, samples, stabilizeSeconds = 4, timeoutSeconds = 20 }) {
  if (samples.length === 0) {
    return { verdict: null, status: "pending", reason: "no samples yet" };
  }
  const last = samples[samples.length - 1];
  if (fatalSinceBaseline(baseline, last)) {
    return {
      verdict: "blocked-not-failed",
      status: "blocked",
      reason: "fatal error before the mutation could be attempted from a stable baseline",
      evidence: { fatalErrors: last.fatalErrors },
    };
  }
  const elapsed = elapsedSeconds(baseline, last);
  if (!timeAdvanced(baseline, last, Math.max(stabilizeSeconds - 1, 1))) {
    if (elapsed < timeoutSeconds) {
      return { verdict: null, status: "pending", reason: "has not played continuously for the stabilization window yet" };
    }
    return {
      verdict: "blocked-not-failed",
      status: "blocked",
      reason: `playback never stabilized for ${stabilizeSeconds}s within ${timeoutSeconds}s`,
      evidence: { elapsed },
    };
  }
  return {
    verdict: "passed",
    status: "settled",
    reason: `playback stable for ${elapsed.toFixed(1)}s before the mutation`,
    evidence: { elapsed },
  };
}

// evaluateRungStable is evaluateStablePlayback's stricter sibling: it
// confirms the rung itself -- not just currentTime -- has held steady for
// stabilizeSeconds, reusing evaluateAbrSettle's own "walk back while the
// height is unchanged" window computation, without evaluateAbrSettle's
// belowTop/expectedHeight requirements (an uncapped recovery scenario has
// no cap to settle below). reconfiguration uses it as a precondition so the
// evidence it records ("was this player already stable before the
// boundary, or still mid-startup noise") is honest -- see
// evaluateReconfigurationRecovery's own doc comment for why that evidence
// no longer feeds a *predicted* post-mutation height: measured directly,
// hls.js held a genuinely flat rung for 8.1s straight by this exact check
// and still recovered on a different rung after the mutation, which is what
// retired the rank-prediction model this function used to feed
// (expectedHeightAfterReconfiguration, since removed) rather than the
// precondition itself. A rung that never stabilizes within timeoutSeconds
// is blocked-not-failed, never measured-not-passed and never passed.
// requireHeldSeconds is how much of a *flat* rung the precondition insists
// on, and it is separate from stabilizeSeconds -- which now only sets the
// default -- because demanding a flat rung is itself a claim about the
// subject, and one player does not make it. Measured over six runs of the
// reconfiguration scenario: hls.js passed 18 of 18 attempts, while dash.js
// was blocked in 4 for "rung never held steady for 8s", and raising the
// budget from 20s to 40s moved that only from 3-in-9 to 1-in-9. More time
// does not fix it, which is the evidence that dash.js's ABR *oscillates* on
// an uncapped connection rather than converging and holding. Requiring it to
// hold flat is the same over-specification as expecting a rank to survive an
// encoder restart (see evaluateReconfigurationRecovery's comment): the
// subject never promised it.
//
// So requireHeldSeconds: 0 means "record the rung and how long it has held,
// require only that the rung is *known* and playback is advancing". That is
// what the precondition's stated purpose actually needs -- a player still
// mid-startup when the mutation lands is not evidence about surviving a
// boundary -- and it is all it needs, because nothing downstream reads the
// pre-mutation rung any more. evaluateReconfigurationRecovery's claim is
// untouched: currentTime advances through and past the boundary, no new
// fatal or stall, a fragment request after the boundary, and a final height
// belonging to the new ladder. None of those depend on the rung having been
// flat beforehand.
export function evaluateRungStable({ baseline, samples, player, stabilizeSeconds = 4, requireHeldSeconds = null, timeoutSeconds = 20 }) {
  const heldTarget = requireHeldSeconds == null ? stabilizeSeconds : requireHeldSeconds;
  if (samples.length === 0) {
    return { verdict: null, status: "pending", reason: "no samples yet" };
  }
  const last = samples[samples.length - 1];
  if (fatalSinceBaseline(baseline, last)) {
    return {
      verdict: "blocked-not-failed",
      status: "blocked",
      reason: "fatal error before the mutation could be attempted from a stable rung",
      evidence: { fatalErrors: last.fatalErrors },
    };
  }
  const elapsed = elapsedSeconds(baseline, last);
  const settledHeight = heightOf(last, player);
  let windowStart = samples.length - 1;
  while (windowStart > 0 && heightOf(samples[windowStart - 1], player) === settledHeight) {
    windowStart--;
  }
  const windowSpan = elapsedSeconds(samples[windowStart], last);
  const heightKnown = settledHeight != null;
  const held = heightKnown && windowSpan >= heldTarget;
  // When no flat rung is demanded, "is it playing" has to be measured across
  // the whole observation rather than across the flat window -- that window
  // is a single sample wide while the rung is still moving, and comparing a
  // sample against itself would report playback as stalled.
  const advanceFrom = heldTarget > 0 ? samples[windowStart] : samples[0];
  const advanceBy = Math.max(heldTarget - 2, 1);
  if (!held || !timeAdvanced(advanceFrom, last, advanceBy)) {
    if (elapsed < timeoutSeconds) {
      return { verdict: null, status: "pending", reason: "rung has not held steady for the stabilization window yet", evidence: { settledHeight, windowSpan } };
    }
    return {
      verdict: "blocked-not-failed",
      status: "blocked",
      reason: heldTarget > 0
        ? `rung never held steady for ${heldTarget}s within ${timeoutSeconds}s`
        : `no known rung with advancing playback within ${timeoutSeconds}s`,
      evidence: { settledHeight, windowSpan },
    };
  }
  return {
    verdict: "passed",
    status: "settled",
    reason: heldTarget > 0
      ? `rung held at ${settledHeight}p for ${windowSpan.toFixed(1)}s before the mutation`
      : `playing on a known rung (${settledHeight}p, flat for ${windowSpan.toFixed(1)}s) before the mutation`,
    evidence: { settledHeight, windowSpan },
  };
}

// --- reconfiguration's own recovery claim ---------------------------------
//
// A ladder-wide reconfiguration used to be measured against a *rank*
// prediction: whichever rung (by rank, top/middle/bottom) a player was
// tracking before the mutation, expectedHeightAfterReconfiguration expected
// the same rank afterward. That model is over-specified and retired. The
// evidence: with evaluateRungStable confirming the precondition honestly,
// hls.js held a genuinely flat 180p rung for 8.1s straight -- not a
// transient pause mid-climb, a real, measured hold -- and still recovered
// on 360p once the reconfigure-encoder mutation landed. reconfigure-encoder
// is a full encoder stop+restart (the same shape
// TestAResolutionChangeKeepsBothProtocolsContinuous already establishes,
// and what internal/live/player_live_test.go's own --control server does),
// which drains the buffer and resets ABR's own bandwidth estimate, so on
// the uncapped connection every reconfiguration/encoder-restart scenario
// runs over, ABR re-climbs from a cold start and converges wherever the
// connection allows -- rank is not preserved across that boundary by
// construction. A scenario asserting it was asserting something the system
// never promised, and holding the rung flatter or longer cannot make a
// false claim true.
//
// heightsFromSizes/evaluateReconfigurationRecovery replace it with the
// claim §5.2 of the plan actually states for scenario completion --
// "advancing currentTime, expected level/quality, and unchanged
// fatal/stall counters" -- read for reconfiguration as: currentTime
// advances through and past the boundary; fatal/stall counters are
// unchanged against the post-startup baseline; the player ends on a height
// that belongs to the *newly encoded* ladder, not a stale one; and it
// issued a fragment request after the boundary, so it demonstrably fetched
// the new init/segments rather than coasting on what was already buffered.
// That is still a real gate -- it is exactly the shape
// 23-manual-verification-players-phase-6.md records failing at a
// reconfiguration boundary (a 10-20s freeze, buffering ahead while frozen,
// then a jump across the hole) -- it just no longer asserts a rank the
// system was never going to preserve.

// heightsFromSizes parses a leg->"WxH" map (reconfigure-encoder's own
// request shape) into the set of heights the new ladder actually encodes.
export function heightsFromSizes(sizesByLeg) {
  return Object.values(sizesByLeg || {})
    .map((wh) => Number(String(wh).split("x")[1]))
    .filter((h) => Number.isFinite(h));
}

export function evaluateReconfigurationRecovery({
  player,
  baseline,
  mutateSnapshot,
  samples,
  newHeights,
  freezeSeconds = 8,
  timeoutSeconds = 40,
  // Same two parameters evaluateRecoveryAfterMutation uses and for the same
  // reason: a kill-rendition run that stopped polling the moment currentTime
  // had advanced 2s past the mutation reported passed while still coasting on
  // already-buffered content. See that function for what the onset allowance
  // is and why the floor is a sum rather than a margin.
  maxOnsetSeconds = 4,
  minObservationSeconds = freezeSeconds + maxOnsetSeconds,
  stallGraceSeconds = STALL_GRACE_SECONDS,
}) {
  return evaluateRecoveryAfterMutation({
    player, baseline, mutateSnapshot, samples, freezeSeconds, timeoutSeconds,
    maxOnsetSeconds, minObservationSeconds, stallGraceSeconds,
    validateRecovery: ({ last, elapsedTotal }) => {
      // The *decoded* height, not the manifest's rung label: the label is
      // stale across this very boundary (renderedHeightOf), and a stale label
      // that happens to name a height the new ladder also encodes would pass
      // a player still showing the old Configuration's frames.
      const currentHeight = renderedHeightOf(last, player);
      if (!Array.isArray(newHeights) || !newHeights.includes(currentHeight)) {
        return elapsedTotal < timeoutSeconds
          ? { verdict: null, status: "pending", reason: "decoded height is not yet one of the newly encoded ladder's heights" }
          : { verdict: "measured-not-passed", status: "failed", reason: "decoded height never matched any rendition of the newly encoded ladder", evidence: { got: currentHeight, manifestHeight: heightOf(last, player), decodedHeight: last.decodedHeight, newHeights } };
      }
      if (!(last.fragmentRequests > mutateSnapshot.fragmentRequests)) {
        return elapsedTotal < timeoutSeconds
          ? { verdict: null, status: "pending", reason: "no fragment request observed since the boundary yet -- may still be coasting on buffer" }
          : { verdict: "measured-not-passed", status: "failed", reason: "no fragment request followed the reconfiguration boundary -- playback may be coasting on already-buffered content rather than decoding the new Configuration", evidence: { fragmentRequestsAtMutation: mutateSnapshot.fragmentRequests, fragmentRequestsNow: last.fragmentRequests } };
      }
      return null;
    },
    describePass: ({ elapsedTotal, advancedTotal, stalled, last }) => ({
      reason: `observed for ${elapsedTotal.toFixed(1)}s after the reconfiguration boundary, over which currentTime advanced ${advancedTotal.toFixed(1)}s, decoding a rendition from the new ladder (${renderedHeightOf(last, player)}p; the manifest's rung label reads ${heightOf(last, player)}p), with a fragment request after the boundary, no fatal error or freeze, and the playhead moving at the last sample`,
      evidence: { elapsedTotal, advancedTotal, stallSeconds: stalled, currentTime: last.currentTime, height: renderedHeightOf(last, player), manifestHeight: heightOf(last, player), decodedHeight: last.decodedHeight, newHeights, fragmentRequestsAtMutation: mutateSnapshot.fragmentRequests, fragmentRequestsNow: last.fragmentRequests },
    }),
  });
}

// --- DVR seek --------------------------------------------------------------
//
// player.seek() (dash) / setting the native currentTime (hls.js, which has
// no separate seek call of its own — README.md's control surface only names
// a seek API for dash) is always reachable through
// window.openOriginHarness, so a DVR seek scenario never reports
// inconclusive-harness: the call either reaches the network (fragmentRequests
// grows and playback resumes at the target) or it does not, and both are
// real findings about the player under test, not about the driver.
export function evaluateDvrSeek({
  player,
  before,
  atSeek,
  after = null,
  samples = after ? [after] : [],
  targetTime,
  tolerance = 3,
  timeoutSeconds = 0,
}) {
  if (samples.length === 0) {
    return { verdict: null, status: "pending", reason: "no samples yet" };
  }
  const observations = [atSeek, ...samples];
  const last = observations[observations.length - 1];
  if (observations.some((sample) => fatalSinceBaseline(before, sample))) {
    return {
      verdict: "measured-not-passed",
      status: "failed",
      reason: "fatal error after DVR seek",
      evidence: { fatalErrors: last.fatalErrors },
    };
  }
  // Compare with the pre-call snapshot so a request already visible in
  // atSeek still counts as a request caused by the seek.
  const fragmentsIssued = last.fragmentRequests > before.fragmentRequests;
  // The seek may land synchronously or on a later poll. Remember the first
  // sample at the target, then require playback to advance from there.
  const reachedAt = observations.find((sample) => Math.abs(sample.currentTime - targetTime) <= tolerance);
  const resumedPlayback = reachedAt ? timeAdvanced(reachedAt, last, 1) : false;
  if (reachedAt && fragmentsIssued && resumedPlayback) {
    return {
      verdict: "passed",
      status: "settled",
      reason: "seek resolved against the manifest timeline and playback resumed",
      evidence: {
        targetTime,
        reachedAt: reachedAt.currentTime,
        currentTime: last.currentTime,
        fragmentsIssued: last.fragmentRequests - before.fragmentRequests,
      },
    };
  }
  const elapsed = elapsedSeconds(atSeek, last);
  let reason = "playback did not resume after the seek";
  if (!fragmentsIssued) reason = "player.seek() issued no fragment request for the new position";
  else if (!reachedAt) reason = "currentTime never reached the seek target";
  if (elapsed < timeoutSeconds) {
    return { verdict: null, status: "pending", reason };
  }
  return {
    verdict: "measured-not-passed",
    status: "failed",
    reason,
    evidence: {
      targetTime,
      currentTimeAtSeek: atSeek.currentTime,
      currentTimeAfter: last.currentTime,
      fragmentRequestsBefore: before.fragmentRequests,
      fragmentRequestsAtSeek: atSeek.fragmentRequests,
      fragmentRequestsAfter: last.fragmentRequests,
      elapsed,
    },
  };
}

// --- recovery after an origin-side mutation (kill-rendition,
// encoder-restart, reconfiguration) ----------------------------------------
//
// The three control-dependent scenarios share one shape: something happens
// to the origin, and the question is whether playback keeps advancing
// afterward without a fatal error, optionally at a new decoder height
// (reconfiguration). A currentTime that has not moved for freezeSeconds is
// read as frozen, not merely rebuffering.
export function evaluateRecoveryAfterMutation({
  player,
  baseline,
  mutateSnapshot,
  samples,
  freezeSeconds = 8,
  timeoutSeconds = 40,
  expectedHeight = null,
  // How long after the mutation a freeze may still *begin* -- how long a
  // player can coast on already-buffered content before the loss reaches the
  // playhead. This is the parameter the observation floor below is built out
  // of, and naming it is half the point: the floor used to be written
  // `freezeSeconds + 4`, which reads as "the freeze window plus a margin" and
  // is not what the 4 was doing. A margin on *elapsed time* is not a margin on
  // *onset*, and at freezeSeconds = 30 the difference was six seconds of
  // undetectable freeze.
  maxOnsetSeconds = 4,
  // A "passed" verdict is withheld until at least this much time has been
  // observed since the mutation, even once every other condition already
  // looks healthy. Measured directly: a kill-rendition run that stopped
  // polling the moment currentTime had advanced 2s past the cut reported
  // passed while the player was still coasting on already-buffered content
  // -- the doc-17/23 freeze shape onsets only once that buffer drains,
  // which this window exists to wait out before calling anything settled.
  //
  // A freeze that begins at onset is detectable no earlier than
  // onset + freezeSeconds, so that sum is the floor, and it is the only value
  // of it that makes the sentence above true.
  minObservationSeconds = freezeSeconds + maxOnsetSeconds,
  stallGraceSeconds = STALL_GRACE_SECONDS,
  validateRecovery = null,
  describePass = null,
}) {
  const unfailable = unfailableWindowVerdict({ freezeSeconds, minObservationSeconds, timeoutSeconds });
  if (unfailable) return unfailable;
  if (samples.length === 0) {
    return { verdict: null, status: "pending", reason: "no samples yet" };
  }
  const last = samples[samples.length - 1];
  if (fatalSinceBaseline(baseline, last)) {
    return {
      verdict: "measured-not-passed",
      status: "failed",
      reason: "fatal error after mutation",
      evidence: { fatalErrors: last.fatalErrors },
    };
  }
  const elapsedTotal = elapsedSeconds(mutateSnapshot, last);
  let windowStart = samples[0];
  for (let i = samples.length - 1; i >= 0; i--) {
    if (elapsedSeconds(samples[i], last) >= freezeSeconds) {
      windowStart = samples[i];
      break;
    }
  }
  const haveFullWindow = elapsedSeconds(windowStart, last) >= freezeSeconds - 0.5;
  const frozen = haveFullWindow && !timeAdvanced(windowStart, last, 0.5);
  if (frozen) {
    if (elapsedTotal < timeoutSeconds) {
      return { verdict: null, status: "pending", reason: "currentTime frozen so far; still inside the timeout" };
    }
    return {
      verdict: "measured-not-passed",
      status: "failed",
      reason: `currentTime frozen for at least ${freezeSeconds}s and did not recover within ${timeoutSeconds}s`,
      evidence: { frozenAt: windowStart.currentTime, elapsedTotal },
    };
  }
  if (expectedHeight != null && heightOf(last, player) !== expectedHeight) {
    if (elapsedTotal < timeoutSeconds) {
      return { verdict: null, status: "pending", reason: "has not reconfigured to the expected height yet" };
    }
    return {
      verdict: "measured-not-passed",
      status: "failed",
      reason: "decoder height never matched the reconfigured size",
      evidence: { got: heightOf(last, player), expectedHeight },
    };
  }
  if (!timeAdvanced(mutateSnapshot, last, 2)) {
    if (elapsedTotal < timeoutSeconds) {
      return { verdict: null, status: "pending", reason: "currentTime has not yet advanced past the mutation" };
    }
    return {
      verdict: "measured-not-passed",
      status: "failed",
      reason: "currentTime never advanced past the mutation",
      evidence: { before: mutateSnapshot.currentTime, after: last.currentTime },
    };
  }
  const validation = validateRecovery ? validateRecovery({ last, elapsedTotal }) : null;
  if (validation) return validation;
  // A pass may not be issued while the playhead is standing still, however
  // healthy everything else looks and however much time has elapsed. This is
  // the gate the 34s-against-a-38.3s-freeze pass went through unimpeded.
  const stalled = stallSecondsAtEnd(samples);
  if (stalled >= stallGraceSeconds) {
    if (elapsedTotal < timeoutSeconds) {
      return {
        verdict: null,
        status: "pending",
        reason: `currentTime has been standing still for ${stalled.toFixed(1)}s; a freeze may be underway, so nothing is settled yet`,
      };
    }
    return {
      verdict: "measured-not-passed",
      status: "failed",
      reason: `currentTime had been standing still for ${stalled.toFixed(1)}s when the ${timeoutSeconds}s observation budget ran out — short of the ${freezeSeconds}s freeze window, so this is a stall still in progress rather than a confirmed freeze, and either way it is not recovery`,
      evidence: { stallSeconds: stalled, freezeSeconds, elapsedTotal, currentTime: last.currentTime },
    };
  }
  if (elapsedTotal < minObservationSeconds) {
    return { verdict: null, status: "pending", reason: "healthy so far, but the minimum observation window has not elapsed yet" };
  }
  const advancedTotal = advancedSeconds(mutateSnapshot, last);
  const described = describePass ? describePass({ elapsedTotal, advancedTotal, stalled, last }) : null;
  return {
    verdict: "passed",
    status: "settled",
    reason: described?.reason || `observed for ${elapsedTotal.toFixed(1)}s after the mutation, over which currentTime advanced ${advancedTotal.toFixed(1)}s, with no fatal error, no freeze, and the playhead moving at the last sample`,
    evidence: described?.evidence || { elapsedTotal, advancedTotal, stallSeconds: stalled, currentTime: last.currentTime, height: heightOf(last, player) },
  };
}

// --- a PDT step on an hls-pull channel (#1356) ------------------------------
//
// evaluatePDTStepRecovery is evaluateRecoveryAfterMutation with the stall
// counters held as well. A backward PDT step stands the channel's live edge
// still for the step's length (ADR-0015). A PDT channel's delay is 2·d + T
// (ADR-0015's 2026-10-31 amendment), which leaves less buffer than a step of
// 2·d stands still for, so a player may rebuffer on the way through it: the
// user accepted that cost on 2026-10-31. One episode can fire `waiting` more
// than once while the edge stands still (#1356's lane, 3cdf0f97: twice, 3.5 s
// apart), so the episode is not counted. What fails the attempt is a stall in
// the steady play before the step, a player that has not played a whole freeze
// window of media since its last stall began by the end, and a dash.js player
// that reports no live latency or is left behind its target delay without
// playing faster, which is its liveCatchup not working.
//
// Play is media seconds (currentTime), so the rebuffer itself never counts as
// clean. "Behind" is more than CATCH_UP_DRIFT_SECONDS behind: dash.js speeds up
// at about 0.02 s of drift at 0.95–1.05×, so half a second is past its own
// threshold and clear of sampling noise. hls.js reports no latency and is held
// to the stall counters alone.
export const CATCH_UP_DRIFT_SECONDS = 0.5;

export function evaluatePDTStepRecovery({ player, baseline, mutateSnapshot, samples, freezeSeconds = 8, timeoutSeconds = 40, ...args }) {
  return evaluateRecoveryAfterMutation({
    player,
    baseline,
    mutateSnapshot,
    samples,
    freezeSeconds,
    timeoutSeconds,
    ...args,
    validateRecovery: ({ last, elapsedTotal }) => {
      const evidence = {
        baseline: stallCounters(baseline),
        atStep: stallCounters(mutateSnapshot),
        last: stallCounters(last),
        liveLatency: last.liveLatency,
        targetLatency: last.targetLatency,
        playbackRate: last.playbackRate,
      };
      const failed = (reason) => ({ verdict: "measured-not-passed", status: "failed", reason, evidence });
      if (newStallSinceBaseline(baseline, mutateSnapshot)) {
        return failed("the player stalled in the steady play before the PDT step: its waiting/stalled counters moved");
      }
      // The first observation with the last one's counters: where the last
      // stall began, or the step if there was none since it.
      const seen = [mutateSnapshot, ...samples];
      let lastStall = mutateSnapshot;
      for (let i = seen.length - 1; i >= 0; i--) {
        if (newStallSinceBaseline(seen[i], last)) {
          lastStall = seen[i + 1];
          break;
        }
      }
      const played = advancedSeconds(lastStall, last);
      if (played < freezeSeconds) {
        if (elapsedTotal < timeoutSeconds) {
          return { verdict: null, status: "pending", reason: `${played.toFixed(1)}s of media played since the last stall, short of ${freezeSeconds}s` };
        }
        return failed(`the player was still stalling ${timeoutSeconds}s after the PDT step: ${played.toFixed(1)}s of media played since its last stall, short of ${freezeSeconds}s`);
      }
      if (player === "dash") {
        if (!Number.isFinite(last.liveLatency) || !Number.isFinite(last.targetLatency)) {
          return failed("dash.js reported no live latency or target, so its liveCatchup cannot be judged");
        }
        const drift = last.liveLatency - last.targetLatency;
        if (drift > CATCH_UP_DRIFT_SECONDS && !(last.playbackRate > 1)) {
          return failed(`the player is ${drift.toFixed(1)}s behind its target delay and not speeding up: playbackRate ${last.playbackRate}`);
        }
      }
      return null;
    },
  });
}

// --- thumbnails (PKG-12, #485) ------------------------------------------
//
// dash.js 4.7.4 answers a thumbnail request with provideThumbnail(time, cb):
// `time` is relative to the DVR window's start, as seek()'s is, and it maps it
// to a presentation time through getDVRSeekOffset before ThumbnailController
// picks a tile by that time modulo the sheet's duration. The node's sheets sit
// on the absolute grid: sheet s covers [s·S, (s+1)·S) of the presentation
// timeline for a sheet duration S, tile i of it the i-th cadence of that span
// (internal/dash/thumbnail.go). So the tile a presentation time `p` owes is
// floor(p / cadence) counted across sheets, and that is what an answer is held
// to, whatever dash.js did to address it.

// parseXsDuration reads an xs:duration (PnDTnHnMnS) into seconds, or null.
export function parseXsDuration(value) {
  const m = /^P(?:(\d+(?:\.\d+)?)D)?(?:T(?:(\d+(?:\.\d+)?)H)?(?:(\d+(?:\.\d+)?)M)?(?:(\d+(?:\.\d+)?)S)?)?$/.exec(value || "");
  if (!m || value === "P" || value.endsWith("T")) return null;
  const [, d = 0, h = 0, min = 0, sec = 0] = m;
  return Number(d) * 86400 + Number(h) * 3600 + Number(min) * 60 + Number(sec);
}

function attribute(text, name) {
  const m = new RegExp(`\\b${name}="([^"]*)"`).exec(text);
  return m ? m[1] : null;
}

// imageSheetsOfLastPeriod reads the newest Period of an MPD and the sheets its
// image AdaptationSet lists by an S run: the Period's id and start, and the
// layout's tile count, a sheet's duration, and the first listed sheet's number
// and presentation time with how many follow it — or sheets null when the
// newest Period lists no image set, which the node leaves out until it has a
// sheet to list (#316).
export function imageSheetsOfLastPeriod(mpdText) {
  const periods = [...mpdText.matchAll(/<Period\b([^>]*)>([\s\S]*?)<\/Period>/g)];
  if (periods.length === 0) return null;
  const [, periodAttrs, body] = periods[periods.length - 1];
  const periodId = attribute(periodAttrs, "id");
  const periodStart = parseXsDuration(attribute(periodAttrs, "start")) ?? 0;
  const set = /<AdaptationSet\b(?=[^>]*contentType="image")[^>]*>([\s\S]*?)<\/AdaptationSet>/.exec(body);
  const layout = set && /<EssentialProperty\b(?=[^>]*schemeIdUri="http:\/\/dashif\.org\/thumbnail_tile")[^>]*value="(\d+)x(\d+)"/.exec(set[1]);
  const template = set && /<SegmentTemplate\b([^>]*)>/.exec(set[1]);
  const s = set && /<S\b([^>]*?)\/?>/.exec(set[1]);
  if (!layout || !template || !s) return { periodId, periodStart, sheets: null };
  const timescale = Number(attribute(template[1], "timescale") || 1);
  const pto = Number(attribute(template[1], "presentationTimeOffset") || 0);
  const t = Number(attribute(s[1], "t") || 0);
  return {
    periodId,
    periodStart,
    sheets: {
      tiles: Number(layout[1]) * Number(layout[2]),
      sheetSeconds: Number(attribute(s[1], "d")) / timescale,
      firstSheet: Number(attribute(template[1], "startNumber") || 1),
      firstTime: periodStart + (t - pto) / timescale,
      count: Number(attribute(s[1], "r") || 0) + 1,
    },
  };
}

// tileMidpoints is the middle of every cadence whose middle is in [from, to): a
// sample there names one tile, with half a cadence either side of it.
export function tileMidpoints(from, to, cadenceSeconds) {
  const points = [];
  for (let i = Math.floor(from / cadenceSeconds - 0.5); (i + 0.5) * cadenceSeconds < to; i++) {
    if ((i + 0.5) * cadenceSeconds >= from) points.push((i + 0.5) * cadenceSeconds);
  }
  return points;
}

// judgeThumbnail holds one provideThumbnail answer to the tile its presentation
// time owes, within one cadence either way (#485 criterion 5), and to the sheet
// being served.
export function judgeThumbnail({ time, thumbnail, fetched }, { cadenceSeconds, tiles }) {
  const expectedTile = Math.floor(time / cadenceSeconds + 1e-9);
  if (!thumbnail) return { ok: false, time, expectedTile, reason: `dash.js answered no thumbnail at ${time.toFixed(3)}` };
  const sheet = /\/(\d+)\.jpg(?:[?#].*)?$/.exec(thumbnail.url || "");
  if (!sheet) return { ok: false, time, expectedTile, reason: `the thumbnail URL ${thumbnail.url} names no sheet number` };
  const returnedTile = Number(sheet[1]) * tiles + Math.round(thumbnail.x / thumbnail.width);
  const reasons = [];
  if (thumbnail.y !== 0) reasons.push(`y=${thumbnail.y} on a ${tiles}x1 sheet`);
  if (Math.abs(returnedTile - expectedTile) > 1) {
    reasons.push(`tile ${returnedTile} is ${returnedTile - expectedTile} cadences from tile ${expectedTile}, which time ${time.toFixed(3)} owes`);
  }
  if (!fetched || fetched.status !== 200) reasons.push(`${thumbnail.url} answered ${fetched ? fetched.status : "nothing"}`);
  else if (!/^image\/jpeg/.test(fetched.contentType || "")) reasons.push(`${thumbnail.url} is served as ${fetched.contentType}`);
  return {
    ok: reasons.length === 0,
    time,
    expectedTile,
    returnedTile,
    exact: returnedTile === expectedTile,
    url: thumbnail.url,
    reason: reasons.join("; ") || "the owed tile, served",
  };
}

// evaluateThumbnailPoints is criterion 5's verdict over the points sampled in
// the window: passed when there are as many as it asks for and each is judged
// right.
export function evaluateThumbnailPoints({ judged, required = 3 }) {
  if (judged.length < required) {
    return blockedNotFailedVerdict(`only ${judged.length} of ${required} points fit the window's listed sheets`, { judged });
  }
  const wrong = judged.filter((j) => !j.ok);
  if (wrong.length > 0) {
    return { verdict: "measured-not-passed", status: "failed", reason: wrong.map((j) => j.reason).join(" | "), evidence: { judged } };
  }
  return {
    verdict: "passed",
    status: "settled",
    reason: `${judged.length} points, each answered with its owed tile (${judged.filter((j) => j.exact).length} exactly)`,
    evidence: { judged },
  };
}

// thumbnailFraction is the share of samples dash.js answered with a served,
// right tile: #992's measurement of a Period whose image set the player had
// not seen when it loaded.
export function thumbnailFraction(judged) {
  const answered = judged.filter((j) => j.ok).length;
  return { answered, total: judged.length, fraction: judged.length === 0 ? null : answered / judged.length };
}

// --- control refusal --------------------------------------------------

// --- a programme played to its end (#1505) -----------------------------
//
// play-programme plays a recorded programme and start-over the airing one, each
// from its start through the page's programme= (index.html), and both are held
// to the same end: the player's `ended`, with currentTime within half a segment of the
// programme's length (#1505, Sources). Which programme is the driver's: the
// origin's programme list names it, and nothing else does.

// The programme scenarios and the pick each plays (pickProgramme's kind).
export const PROGRAMME_SCENARIOS = Object.freeze({
  "play-programme": "recorded",
  "start-over": "airing",
  "start-over-behind": "behind",
});

// pickProgramme answers which programme of the origin's list (GET
// /channels/{channel}/programmes) a programme scenario plays at nowMs, or how
// long to wait before asking again.
//
// recorded is the newest playable recorded programme whose end is two segments
// past: one for its last position to complete and one for the document to be
// rendered closed, so the player is handed a document that has already ended.
//
// airing is the airing programme once two segments of it are packaged, which
// leaves a started player a segment of buffer ahead at 1x, and no later than one
// segment before its end, so the player loads it while its document is still
// open. Outside that the wait is to the next moment it holds: the same
// programme's second segment, or the next programme's.
//
// behind is the airing programme between four and two segments before its end
// (#1532): a player started then plays from the start at least the programme's
// length less four segments behind the live edge, which the lane's programme
// length puts further behind than dash.js buffers
// (internal/live/programmeplayer_live_test.go), and two segments leave it time
// to load the document while it is still open. Outside that the wait is to the
// same programme's four segments before its end, or the next programme's.
export function pickProgramme(list, kind, nowMs, segmentSeconds = SEGMENT_DURATION_SECONDS) {
  const d = segmentSeconds * 1000;
  const state = kind === "behind" ? "airing" : kind;
  const spans = (list || [])
    .filter((p) => p.playable && p.state === state)
    .map((p) => ({ ...p, fromMs: Date.parse(p.from), toMs: Date.parse(p.to) }));
  if (kind === "recorded") {
    const ended = spans.filter((p) => p.toMs <= nowMs - 2 * d).sort((a, b) => b.fromMs - a.fromMs);
    if (ended.length === 0) return { waitMs: d, reason: "no recorded programme has been closed two segments" };
    return { programme: programmeOf(ended[0], d) };
  }
  const airing = spans[0];
  if (!airing) return { waitMs: d, reason: "no programme is airing" };
  if (kind === "behind") {
    const left = airing.toMs - nowMs;
    if (left > 4 * d) return { waitMs: left - 4 * d, reason: "the airing programme is more than four segments from its end" };
    if (left < 2 * d) {
      return { waitMs: left + (airing.toMs - airing.fromMs) - 4 * d, reason: "the airing programme ends within two segments" };
    }
    return { programme: programmeOf(airing, d) };
  }
  const elapsed = nowMs - airing.fromMs;
  if (elapsed < 2 * d) return { waitMs: 2 * d - elapsed, reason: "the airing programme has fewer than two segments" };
  if (airing.toMs - nowMs < d) return { waitMs: airing.toMs - nowMs + 2 * d, reason: "the airing programme ends within a segment" };
  return { programme: programmeOf(airing, d) };
}

// programmeOf is the pick a player is judged against. Its length is what the
// documents state: from the start of the position holding From, which an
// off-grid From keeps, to To (decisions, user, 2026-11-02, #1577); the grid is
// epoch-anchored (ADR-0002), and on an on-grid From it is To − From.
function programmeOf(p, d) {
  const startMs = Math.floor(p.fromMs / d) * d;
  return { from: p.from, to: p.to, state: p.state, title: p.title, lengthSeconds: (p.toMs - startMs) / 1000 };
}

// evaluateProgrammeEnded judges one player across one programme: it first
// played within one segment of the programme's start, the first document it
// loaded was open exactly when the programme was airing, it fired `ended` with
// currentTime within half a segment of the programme's length (one whole
// segment lost at the end is a fail, #1525), and it took the
// wall-clock time that playing that far takes, less a segment, so a jump to the
// end is not a pass. A fatal error fails it whatever came after (trap 3).
//
// A start-over whose document had already closed when the player loaded it
// measured a recorded programme instead, which is the driver's timing and not
// the player's: blocked-not-failed. A recorded programme whose document was
// still open is the origin's: measured-not-passed. A document whose seekable
// range starts more than a segment past the programme's start was packaged by a
// channel that joined it late, which no player can play from its start:
// blocked-not-failed (#2400).
export function evaluateProgrammeEnded({
  baseline,
  samples,
  programme,
  segmentSeconds = SEGMENT_DURATION_SECONDS,
  timeoutSeconds = programme.lengthSeconds + 4 * segmentSeconds,
}) {
  if (samples.length === 0) return { verdict: null, status: "pending", reason: "no samples yet" };
  const last = samples[samples.length - 1];
  const length = programme.lengthSeconds;
  const evidence = {
    programme,
    startedLive: baseline.startedLive,
    firstPlayingTime: baseline.firstPlayingTime,
    seekable: baseline.seekable,
    currentTime: last.currentTime,
    duration: last.duration,
    ended: last.ended,
  };
  const failed = (reason) => ({ verdict: "measured-not-passed", status: "failed", reason, evidence });
  if (samples.some((sample) => fatalSinceBaseline(baseline, sample))) {
    return failed("fatal error while playing the programme");
  }
  const airing = programme.state === "airing";
  if (baseline.startedLive == null) {
    return inconclusiveHarnessVerdict("the page recorded no first document for this player", evidence);
  }
  if (baseline.startedLive !== airing) {
    if (airing) {
      return blockedNotFailedVerdict("the airing programme's document had closed before the player loaded it", evidence);
    }
    return failed("a recorded programme's document was still open");
  }
  // A document lists from the channel's first held position (internal/dash/
  // number.go's availabilityStart), so on a programme the channel joined late
  // its seekable range starts past the programme's start and a player rightly
  // starts there: the start the check below asks for is not there to play
  // (#2400). The bound is the same segment that check allows. hls.js counts 0
  // from its first listed segment, so its range starts near 0 either way: a late
  // join is seen here on dash.js alone.
  if (baseline.seekable && baseline.seekable.start > segmentSeconds) {
    return blockedNotFailedVerdict(
      `the channel holds the programme from ${baseline.seekable.start}s, not its start`,
      evidence,
    );
  }
  if (!(baseline.firstPlayingTime <= segmentSeconds)) {
    return failed(`the player first played at ${baseline.firstPlayingTime}s, not within a segment of the programme's start`);
  }
  // One that first played at the start and then jumped towards the live edge
  // before the baseline (dash.js 4.7.4 on timeline.mpd, #1532) is not playing
  // the programme from its start either, and "played" below would be measured
  // from where it landed.
  if (!(baseline.currentTime <= segmentSeconds)) {
    return failed(`the player was at ${baseline.currentTime}s once playing, not within a segment of the programme's start`);
  }
  const endedAt = samples.find((sample) => sample.ended);
  if (endedAt) {
    const played = elapsedSeconds(baseline, endedAt);
    const owed = length - baseline.currentTime - segmentSeconds;
    evidence.endedAt = endedAt.currentTime;
    evidence.playedSeconds = played;
    if (Math.abs(endedAt.currentTime - length) > segmentSeconds / 2) {
      return failed(`ended at ${endedAt.currentTime}s, not within half a segment of the programme's ${length}s`);
    }
    // No track's media runs past the programme's stated end (decision, user,
    // 2026-11-02, #1532), and endOfStream raises the element's duration to the
    // furthest media buffered, so an ended duration past the length is media
    // past To: the last audio frame's phase (up to 16 ms on a 2 s grid) or a
    // position past it. Media past the end is what traps dash.js 5.2.1 paused
    // half a second short once it ends the stream early.
    evidence.endedDuration = endedAt.duration;
    if (endedAt.duration > length) {
      return failed(`ended with duration ${endedAt.duration}s: media runs past the programme's ${length}s`);
    }
    // The same duration a quarter segment short is media that stops before
    // the end (#1577): a programme whose To is off the grid ended To mod d
    // short, at least 1 s on a 2 s grid, which half a segment of currentTime
    // admits. A whole programme ends short by at most its last audio frame
    // (21 ms) or, on B-frames, the frames between two anchors (120 ms at
    // -bf 3, 25 fps), both well inside d/4.
    if (endedAt.duration < length - segmentSeconds / 4) {
      return failed(`ended with duration ${endedAt.duration}s: media stops short of the programme's ${length}s`);
    }
    if (played < owed) {
      return failed(`ended ${played}s after it started at ${baseline.currentTime}s, too soon to have played to ${length}s`);
    }
    return { verdict: "passed", status: "settled", reason: "played the programme from its start and fired ended at its length", evidence };
  }
  if (elapsedSeconds(baseline, last) < timeoutSeconds) {
    return { verdict: null, status: "pending", reason: "the player has not fired ended" };
  }
  return failed(`no ended within ${timeoutSeconds}s`);
}

// --- node-restart: a player across a press on the console's Restart ------
//
// node-restart (#2400) presses POST /api/node/restart on the node's control
// listener mid-playback, or, with --observe, watches a press something else
// makes (rig.py press, #2401), and judges the player across it. The pass rule is
// #2400's, and it has no threshold: every count is zero or rising (user,
// 2026-11-25). From the start-up baseline on, no new `waiting`, `stalled` or
// `error` event and no fatal error, `framesPresented` rising from each of the
// driver's samples to the next until the player ends, and no slate (README.md, "Driving it without a
// human": the probe's fields). The start-up `waiting` dash.js fires is in the
// baseline (trap 1).

// playbackFaultAcrossPress is the first sample that breaks the pass rule, as
// a reason, or null; inconclusive is set instead when the page reports no
// frame count to judge. Frames are judged from the second sample on, each
// against the sample before it, never against the baseline: the driver samples
// at once after it, within one frame (#2486). So a player decided on its first
// sample has no frames judged, and evaluateNodeRestart does not pass it.
export function playbackFaultAcrossPress(baseline, samples) {
  let previous = null;
  for (const sample of samples) {
    if (fatalSinceBaseline(baseline, sample)) return { reason: `fatal error at currentTime ${sample.currentTime}s` };
    for (const counter of ["waiting", "stalled", "error"]) {
      if (sample[counter] > baseline[counter]) {
        return { reason: `${sample[counter] - baseline[counter]} ${counter} event(s) after the start-up baseline, at currentTime ${sample.currentTime}s` };
      }
    }
    if (sample.slate === true) return { reason: `the slate was on screen at currentTime ${sample.currentTime}s` };
    if (previous?.ended) break;
    if (typeof sample.framesPresented !== "number" || typeof (previous ?? baseline).framesPresented !== "number") {
      return { inconclusive: "the page reported no framesPresented, so frames on screen could not be judged (the probe starts only on ?harness)" };
    }
    if (previous && !sample.ended && sample.framesPresented <= previous.framesPresented) {
      return { reason: `framesPresented did not rise between two samples (${previous.framesPresented} then ${sample.framesPresented}) at currentTime ${sample.currentTime}s` };
    }
    previous = sample;
  }
  return null;
}

// evaluateNodeRestart judges one player across one press. press is what the
// driver read off the node's GET /api/streams, by sample:
//
//   - state: "settling" before an active press, "waiting" while --observe waits
//     for one, "pressed" once one is under way, then "handed-over" (the
//     serving pid changed), "refused" (node.restart.state refused, the node
//     running on), "undecided" (neither within the driver's bound) or "none"
//     (--observe saw no press in its window);
//   - decidedAt: the index into samples of the first sample taken once the
//     outcome was read; reason: node.restart.reason or what the driver saw.
//
// A handed-over press passes once the player has played past everything it had
// buffered when the hand-over was read and two positions more, the first the
// successor cut and the next, so the successor's own media is on screen: the
// bound is the player's buffer and the grid, no constant. Playing that far at
// 1x takes as long, and two positions more is the most it may take. With a
// programme (start-over or play-programme under a press) the programme must
// also play to its end as evaluateProgrammeEnded holds it.
//
// A pass needs frames judged, so a load that would pass on fewer than two
// samples is blocked-not-failed (user, 2026-12-01, #2486): a load the driver
// starts after --observe's window reads press "none" on its first sample. A
// fault, which is judged against the baseline, still fails on one sample.
export function evaluateNodeRestart(args) {
  const outcome = judgeNodeRestart(args);
  if (outcome.verdict !== "passed" || args.samples.length >= 2) return outcome;
  return blockedNotFailedVerdict("fewer than two samples, frames not judged", outcome.evidence);
}

function judgeNodeRestart({ baseline, samples, press, programme = null, segmentSeconds = SEGMENT_DURATION_SECONDS }) {
  if (samples.length === 0) return { verdict: null, status: "pending", reason: "no samples yet" };
  const last = samples[samples.length - 1];
  const evidence = { press, currentTime: last.currentTime };
  const fault = playbackFaultAcrossPress(baseline, samples);
  if (fault?.reason) return { verdict: "measured-not-passed", status: "failed", reason: `${fault.reason} (press: ${press.state})`, evidence };
  if (fault?.inconclusive) return inconclusiveHarnessVerdict(fault.inconclusive, evidence);
  const ended = programme
    ? evaluateProgrammeEnded({ baseline, samples, programme, segmentSeconds })
    : null;
  if (ended) evidence.programme = { verdict: ended.verdict, reason: ended.reason };
  if (ended?.verdict && ended.verdict !== "passed") return { ...ended, evidence: { ...ended.evidence, press } };
  switch (press.state) {
    case "refused":
      return blockedNotFailedVerdict(`the press was refused and the node ran on, so nothing was handed over: ${press.reason}`, evidence);
    case "undecided":
      return { verdict: "measured-not-passed", status: "failed", reason: `the press was neither handed over nor refused: ${press.reason}`, evidence };
    case "none":
      if (programme && !ended?.verdict) break;
      return { verdict: "passed", status: "settled", reason: "no fault while watching; no press fell within this attempt", evidence };
    case "handed-over": {
      const at = samples[press.decidedAt];
      if (!at) break;
      const target = at.currentTime + (at.bufferAhead || 0) + 2 * segmentSeconds;
      evidence.playThrough = { from: at.currentTime, bufferAhead: at.bufferAhead, target };
      const through = last.currentTime >= target || (programme && last.ended);
      if (through && (!programme || ended?.verdict === "passed")) {
        return { verdict: "passed", status: "settled", reason: `rode through the press: played to ${last.currentTime}s, past the hand-over's buffer and two positions (${target}s), with no fault`, evidence };
      }
      if (!through && elapsedSeconds(at, last) > target - at.currentTime + 2 * segmentSeconds) {
        return { verdict: "measured-not-passed", status: "failed", reason: `the playhead did not reach ${target}s, past the hand-over's buffer and two positions, at 1x and two positions more`, evidence };
      }
      break;
    }
    default:
      if (programme && ended?.verdict === "passed") {
        if (press.state === "waiting") {
          return { verdict: "passed", status: "settled", reason: "played the programme to its end with no fault; no press fell within this attempt", evidence };
        }
        return blockedNotFailedVerdict("the programme ended before the press was decided", evidence);
      }
  }
  return { verdict: null, status: "pending", reason: `press ${press.state}`, evidence };
}

// observedRunVerdict is a node-restart --observe run's verdict over every
// attempt's outcome on every player (user, 2026-11-27, #2486 B2 option 1): a
// run in which no attempt saw a press decided, handed over or refused, measured
// nothing across a press, so it is blocked-not-failed, "no press seen", and
// exits non-zero; one that saw at least one keeps the attempts' combined
// verdict, which passes only if a press was handed over, none was refused (a
// refused attempt is blocked-not-failed) and nothing stalled: a refused press
// keeps its attempt blocked-not-failed; a run passes only when every decided
// press was handed over and nothing stalled (user, 2026-11-30, a run with one
// press handed over and another refused included). A stall is reported as the
// stall, whether or not a press was seen.
export function observedRunVerdict(outcomes) {
  const overall = combineVerdicts(outcomes.map((o) => o?.verdict));
  const decided = outcomes.filter((o) => ["handed-over", "refused"].includes(o?.evidence?.press?.state)).length;
  if (decided > 0) return { verdict: overall, decidedPresses: decided, reason: null };
  const reason = "no press seen: no attempt saw a press handed over or refused";
  return { verdict: combineVerdicts([overall, "blocked-not-failed"]), decidedPresses: 0, reason };
}

// runVerdict is a run's verdict over every attempt on every player: the
// attempts' combined verdict, or, on an --observe run, observedRunVerdict's.
export function runVerdict(attempts, players, observe) {
  const outcomes = attempts.flatMap((a) => players.map((p) => a.outcome[p]).filter(Boolean));
  const observed = observe ? observedRunVerdict(outcomes) : null;
  return { overall: observed ? observed.verdict : combineVerdicts(outcomes.map((o) => o.verdict)), observed };
}

// A load not started (user, 2026-12-01, #2486 option 1): node-restart --observe
// on the live edge starts no load once its --soak-seconds window is over, since
// a load whose first sample falls after it watches nothing. Such a load is
// listed in its attempt's notStarted, never in its outcome, so it is never a
// pass and never counted: the run's verdict is the loads that ran. A pressing
// run and a --programme one have no window to close, and start every load.
export const NOT_STARTED_WINDOW_OVER = "not started, window over";

export function loadNotStarted(args, nowMs) {
  return args.observe && !args.programme && nowMs >= args.soakDeadline ? NOT_STARTED_WINDOW_OVER : null;
}

// attemptOfLoads is one attempt from its loads by player: each load that ran
// gives its player's outcome, and a player with no load is listed not started.
export function attemptOfLoads(attempt, players, loads) {
  const notStarted = players.filter((p) => !loads[p]);
  return { attempt, loads, outcome: Object.fromEntries(players.filter((p) => loads[p]).map((p) => [p, loads[p].outcome[p]])),
    ...(notStarted.length ? { notStarted: Object.fromEntries(notStarted.map((p) => [p, NOT_STARTED_WINDOW_OVER])) } : {}) };
}

// parseGoDuration reads a Go time.Duration string as /api/config spells one
// ("30s", "1m30s", "500ms"), in seconds, or null.
export function parseGoDuration(text) {
  if (typeof text !== "string" || !/^(\d+(\.\d+)?(h|m|s|ms|us|µs|ns))+$/.test(text)) return null;
  const unit = { h: 3600, m: 60, s: 1, ms: 1e-3, us: 1e-6, "µs": 1e-6, ns: 1e-9 };
  let seconds = 0;
  for (const [, value, , name] of text.matchAll(/(\d+(\.\d+)?)(h|ms|m|s|us|µs|ns)/g)) seconds += Number(value) * unit[name];
  return seconds;
}

// segmentSecondsOf is a channel's d, read off one of its media playlists: the
// median EXTINF, to the millisecond, or null when none is listed. A position
// on the node's grid is d long whole, so the median is d whatever the partial
// newest or a short one at a Configuration's edge (OUT-1).
export function segmentSecondsOf(mediaPlaylist) {
  const durations = [...String(mediaPlaylist).matchAll(/^#EXTINF:([0-9.]+)/gm)].map((m) => Number(m[1])).sort((a, b) => a - b);
  if (durations.length === 0) return null;
  return Math.round(durations[Math.floor(durations.length / 2)] * 1000) / 1000;
}

// firstVariantOf is the first variant URI a master playlist lists, or null.
export function firstVariantOf(masterPlaylist) {
  const line = String(masterPlaylist).split("\n").map((l) => l.trim()).find((l) => l && !l.startsWith("#"));
  return line ?? null;
}

// pressOutcomeBoundSeconds is how long a press can take to be decided, by the
// node's own bounds (cmd/open-origin/takeover.go): the same-cut gate's five
// positions of d (#2469), the seal at its floor, the drain timeout (#2359), the
// taker's answer, waited for the drain timeout from the seal (#2331), and 10 s
// for the successor to start; internal/live's press lanes wait the same.
export function pressOutcomeBoundSeconds(segmentSeconds, drainTimeoutSeconds) {
  return 5 * segmentSeconds + 2 * drainTimeoutSeconds + 10;
}

// A scenario that needs a mutation it cannot perform reports blocked-not-
// failed, never passed — whether --control was never supplied, the endpoint
// was unreachable, or the server explicitly refused the action.
export function blockedNotFailedVerdict(reason, evidence = {}) {
  return { verdict: "blocked-not-failed", status: "blocked", reason, evidence };
}

export function inconclusiveHarnessVerdict(reason, evidence = {}) {
  return { verdict: "inconclusive-harness", status: "failed", reason, evidence };
}

// --- combining verdicts across players and repeats ----------------------

const SEVERITY = {
  passed: 0,
  "blocked-not-failed": 1,
  "inconclusive-harness": 2,
  "measured-not-passed": 3,
};

// combineVerdicts picks the most severe verdict present. A single failing
// player or a single failing repeat makes the whole scenario's reported
// verdict that failure — race-shaped scenarios repeat specifically to catch
// a failure that does not show up every time, so an intermittent
// measured-not-passed must not be averaged away by two passing runs.
export function combineVerdicts(verdicts) {
  const present = verdicts.filter(Boolean);
  if (present.length === 0) return "blocked-not-failed";
  return present.reduce((worst, v) => (SEVERITY[v] > SEVERITY[worst] ? v : worst), present[0]);
}

// --- --expect-verdict -------------------------------------------------

// outcomeForExpectation is what makes --expect-verdict the success condition
// rather than a label: player-diagnose passes only when the actual verdict
// matches what was expected, in either direction. A kill-rendition run that
// unexpectedly passes must fail loudly here — a superseded finding is news,
// not a silent green.
export function outcomeForExpectation(actualVerdict, expectedVerdict) {
  if (!expectedVerdict) {
    const ok = actualVerdict === "passed";
    return { ok, message: ok ? "passed" : `expected passed, got ${actualVerdict}` };
  }
  const ok = actualVerdict === expectedVerdict;
  return {
    ok,
    message: ok
      ? `verdict matched the expectation (${expectedVerdict})`
      : `expected verdict ${expectedVerdict}, got ${actualVerdict} -- a superseded finding is news, not a silent pass`,
  };
}

export function soakCompletion({ soakSeconds, startedAtMs, finishedAtMs, harnessError = null }) {
  if (soakSeconds === 0) return { required: false, complete: true };
  const elapsedSeconds = Math.max(0, (finishedAtMs - startedAtMs) / 1000);
  const remainingSeconds = Math.max(0, soakSeconds - elapsedSeconds);
  const complete = remainingSeconds === 0;
  return {
    required: true,
    complete,
    requestedSeconds: soakSeconds,
    elapsedSeconds,
    remainingSeconds,
    reason: complete
      ? null
      : `${harnessError || "run ended before the soak deadline"}; soak stopped ${remainingSeconds.toFixed(1)}s short of the requested duration`,
  };
}

export function outcomeForRun(actualVerdict, expectedVerdict, completion) {
  if (completion.required && !completion.complete) {
    return { ok: false, message: `soak incomplete: ${completion.reason}` };
  }
  return outcomeForExpectation(actualVerdict, expectedVerdict);
}
