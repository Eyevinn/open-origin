// Tests for preflight.mjs -- no Chrome, no Playwright, no network.
//
// Same convention as assertions.test.mjs: the module under test imports
// nothing from playwright, so every branch runs under `node --test` with no
// browser launched. `make player-driver-check` runs this file.

import test from "node:test";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { fileURLToPath } from "node:url";
import { dirname, join } from "node:path";

import {
  HARNESS_SURFACE,
  originDownHint,
  playerPageUrl,
  preflightReason,
} from "./preflight.mjs";

const HERE = dirname(fileURLToPath(import.meta.url));

function okResponse(body) {
  return { ok: true, status: 200, text: async () => body };
}

test("playerPageUrl is the URL drive.mjs navigates to", () => {
  assert.equal(playerPageUrl("http://127.0.0.1:8000", "demo"), "http://127.0.0.1:8000/?channel=demo");
});

test("playerPageUrl does not double a trailing slash", () => {
  assert.equal(playerPageUrl("http://127.0.0.1:8000/", "demo"), "http://127.0.0.1:8000/?channel=demo");
});

test("playerPageUrl encodes a channel name that needs it", () => {
  assert.equal(playerPageUrl("http://127.0.0.1:8000", "a b"), "http://127.0.0.1:8000/?channel=a%20b");
});

// Regression for the measured M1 shape: `make player-check` against a dead
// origin launched Chrome and then printed a Playwright stack trace pointing
// into drive.mjs, for a condition that is not about drive.mjs at all.
test("a refused connection is named, with the cause unwrapped from Node's bare 'fetch failed'", async () => {
  const err = new TypeError("fetch failed");
  err.cause = { code: "ECONNREFUSED", message: "connect ECONNREFUSED 127.0.0.1:8000" };
  const reason = await preflightReason("http://127.0.0.1:8000/?channel=demo", {
    fetchImpl: async () => {
      throw err;
    },
  });
  assert.match(reason, /could not reach/);
  assert.match(reason, /127\.0\.0\.1:8000/);
  assert.match(reason, /ECONNREFUSED/);
  // The useless top-level message must not be what the operator reads.
  assert.doesNotMatch(reason, /^fetch failed$/);
});

test("a timeout is named as a timeout rather than as an unreachable address", async () => {
  const reason = await preflightReason("http://127.0.0.1:8000/?channel=demo", {
    timeoutMs: 3000,
    fetchImpl: async () => {
      const err = new Error("The operation was aborted due to timeout");
      err.name = "TimeoutError";
      throw err;
    },
  });
  assert.match(reason, /did not answer within 3s/);
});

test("an HTTP error status is named rather than treated as a page", async () => {
  const reason = await preflightReason("http://127.0.0.1:8000/?channel=demo", {
    fetchImpl: async () => ({ ok: false, status: 503, text: async () => "" }),
  });
  assert.match(reason, /503/);
});

test("a page from some other server is named by what it is missing", async () => {
  const reason = await preflightReason("http://127.0.0.1:8000/?channel=demo", {
    fetchImpl: async () => okResponse("<html><body>some other server</body></html>"),
  });
  assert.match(reason, new RegExp(HARNESS_SURFACE.replace(/\./g, "\\.")));
});

// Structural, and the counterpart of test_drive_safari.py's
// test_the_committed_native_html_satisfies_preflight: the surface this module
// looks for is the one the committed page actually defines. Rename it in only
// one of the two files and this fails here rather than a Chrome run failing
// later.
test("the committed index.html satisfies preflight", async () => {
  const body = readFileSync(join(HERE, "index.html"), "utf8");
  const reason = await preflightReason("http://127.0.0.1:8000/?channel=demo", {
    fetchImpl: async () => okResponse(body),
  });
  assert.equal(reason, null);
});

test("a healthy page produces no reason at all", async () => {
  const reason = await preflightReason("http://127.0.0.1:8000/?channel=demo", {
    fetchImpl: async () => okResponse(`<script>${HARNESS_SURFACE} = {};</script>`),
  });
  assert.equal(reason, null);
});

// The hint is one file shared by drive.mjs, drive-safari.py and the Makefile's
// `conformance` guard, so that the three lanes cannot answer the same question
// three different ways. These assert this side actually reads it.
test("the hint is the committed shared file, not a copy of its words", () => {
  const onDisk = readFileSync(join(HERE, "..", "origin-down.txt"), "utf8");
  assert.equal(originDownHint(), onDisk);
});

test("the shared hint names the commands that start each missing piece", () => {
  const hint = originDownHint();
  assert.match(hint, /ffmpeg/);
  assert.match(hint, /fluxpackr serve/);
  assert.match(hint, /serve\.py/);
  // All three lanes are named in it, because all three print it.
  assert.match(hint, /make conformance/);
  assert.match(hint, /make player-check/);
  assert.match(hint, /make safari-check/);
});

test("a missing hint file degrades to a short answer instead of throwing", () => {
  const hint = originDownHint("/nonexistent/origin-down.txt");
  assert.match(hint, /Running it/);
});
