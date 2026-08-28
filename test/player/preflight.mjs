// Is the player page actually being served, before Chrome is launched?
//
// drive.mjs, drive-safari.py and `make conformance` share one posture: each
// measures an origin somebody already started, and starts nothing itself. That
// makes "nothing is serving it" an ordinary way to run all three, and each one
// owes the same answer -- the condition, named, plus the commands that fix it,
// before the expensive tool starts.
//
// Measured before this module existed: `make player-check` against a dead
// origin launched Chrome, then failed from main()'s catch-all with
//
//     page.goto: net::ERR_CONNECTION_REFUSED at http://127.0.0.1:8000/?channel=demo
//     Call log: ...
//         at runOneAttempt (.../drive.mjs:936:14)
//
// -- a stack trace pointing into this repository's own source, for a condition
// that has nothing to do with this repository's code. drive-safari.py's
// equivalent was worse (an undefined-property JavaScript error); `make
// conformance` already got this right with a curl guard, and is the shape the
// other two now match.
//
// No import from playwright, deliberately, so preflight.test.mjs proves every
// branch with `node --test` and no browser launched at all -- the same rule
// assertions.mjs follows.

import { readFileSync } from "node:fs";
import { fileURLToPath } from "node:url";
import { dirname, join } from "node:path";

// The structured surface index.html defines and drive.mjs waits for
// (`page.waitForFunction(() => Boolean(window.fluxpackrHarness))`). Checking
// for it in the fetched HTML is what separates "some other server answered on
// :8000" from "the player page is up": a bare 200 proves neither.
export const HARNESS_SURFACE = "window.fluxpackrHarness";

// One text, three lanes, so the wording cannot drift between them. The
// Makefile's `conformance` guard prints this same file.
const HINT_PATH = join(dirname(fileURLToPath(import.meta.url)), "..", "origin-down.txt");

// A missing hint file must not turn a named failure into a crash -- the whole
// point of this module is that the operator gets an answer. The fallback is
// deliberately short: if hack/origin-down.txt is gone, something is wrong with
// the checkout, and repeating its contents here would just be the fourth copy
// the shared file exists to prevent.
const HINT_FALLBACK =
  "Nothing is serving the URL this lane drives. It measures an origin you " +
  "already started and starts none of it itself. See hack/player/README.md's " +
  '"Running it".\n';

export function originDownHint(path = HINT_PATH, read = readFileSync) {
  try {
    return read(path, "utf8");
  } catch {
    return HINT_FALLBACK;
  }
}

export function playerPageUrl(baseUrl, channel) {
  return `${baseUrl.replace(/\/$/, "")}/?channel=${encodeURIComponent(channel)}`;
}

// Node's fetch rejects with a bare `TypeError: fetch failed` and puts the
// useful part on `.cause` -- `connect ECONNREFUSED 127.0.0.1:8000`. Printing
// err.message alone would replace one unreadable failure with another, so the
// cause is unwrapped here rather than at the call site.
function describeFetchError(err) {
  const cause = err?.cause;
  if (cause?.message) return cause.code ? `${cause.code}: ${cause.message}` : cause.message;
  return err?.message ?? String(err);
}

/**
 * Names why the player page cannot be loaded, or returns null if it can.
 *
 * Returns a reason rather than throwing: the caller's job is to print it
 * beside originDownHint() and set a non-zero exit code, not to unwind a stack
 * that would look exactly like the trace this module exists to replace.
 *
 * `fetchImpl` is injectable so preflight.test.mjs can drive every branch with
 * no real HTTP traffic. Note there is no system-proxy problem to solve on this
 * side, unlike drive-safari.py's: Node's fetch (undici) ignores the macOS
 * system proxy unless a dispatcher is set explicitly, so loopback already goes
 * direct.
 */
export async function preflightReason(url, { fetchImpl = fetch, timeoutMs = 5000 } = {}) {
  let response;
  try {
    response = await fetchImpl(url, { signal: AbortSignal.timeout(timeoutMs) });
  } catch (err) {
    if (err?.name === "TimeoutError" || err?.name === "AbortError") {
      return `${url} did not answer within ${timeoutMs / 1000}s`;
    }
    return `could not reach ${url}: ${describeFetchError(err)}`;
  }
  if (!response.ok) {
    return `${url} answered HTTP ${response.status}, so there is no player page there`;
  }
  const body = await response.text();
  if (!body.includes(HARNESS_SURFACE)) {
    return (
      `${url} answered, but the page it returned does not define ${HARNESS_SURFACE} ` +
      "-- that is not hack/player/index.html. Check that --base-url points at " +
      "hack/player/serve.py"
    );
  }
  return null;
}
