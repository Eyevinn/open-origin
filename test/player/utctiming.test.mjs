// The node's UTCTiming against dash.js's own clock sync (dev-2626). The pinned
// dash.js's TimeSyncController is sliced verbatim from its debug build and run
// under a fake clock against the UTCTiming sources of the committed manifest
// golden, with a node whose clock is the player's (true offset 0) and which
// answers HEAD on its two DASH documents with net/http's Date header.
//
// The sequence is the one that stepped a direct-only player back: full syncs
// on the MPD refreshes, then, 60 s after the last one, a media segment's first
// attempt answered 404. dash.js re-asks the source of its last full sync
// (_attemptBackgroundSync): a direct value then is that sync's manifest
// instant, 60 s old, and the offset steps back 60 s until the next full sync.
// An http-head source is asked again and nothing moves.
//
// Runs under make player-driver-check (it needs test/player/node_modules).
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { test } from "node:test";

const here = new URL(".", import.meta.url);
const debugBuild = new URL("node_modules/dashjs/dist/modern/esm/dash.all.debug.js", here);
const golden = new URL("../../internal/output/testdata/TestTheManifestIsAGoldenAtAFrozenViewInstant/manifest.golden", here);
const manifestURL = "http://node.test/channels/ch/dash/manifest.mpd";

// TimeSyncController as dash.js 5.2.1 ships it, with its imports and constants stubbed.
function timeSyncController(clock, bus, settings) {
  const lines = readFileSync(debugBuild, "utf8").split("\n");
  const start = lines.findIndex((l) => l.startsWith("function TimeSyncController() {"));
  const end = lines.findIndex((l, i) => i > start && l === "}");
  assert.ok(start >= 0 && end > start, "TimeSyncController not found in the pinned debug build");
  const RealDate = Date;
  class FakeDate extends RealDate {
    constructor(...a) { if (a.length === 0) super(clock.now); else super(...a); }
    static now() { return clock.now; }
  }
  // The node: HEAD of either DASH document answers 200 and Date; anything else 404.
  class NodeXHR {
    open(verb, url) { this.verb = verb; this.url = url; }
    send() {
      clock.heads.push(this.url);
      this.status = this.verb === "HEAD" && /\/dash\/(manifest|timeline)\.mpd$/.test(this.url) ? 200 : 404;
      this.onload();
      this.onloadend();
    }
    getResponseHeader(h) { return h === "Date" ? new RealDate(clock.now).toUTCString() : null; }
  }
  const mod = (o) => ({ default: o });
  const make = new Function("Date", "XMLHttpRequest",
    "_core_EventBus_js__WEBPACK_IMPORTED_MODULE_2__", "_utils_URLUtils_js__WEBPACK_IMPORTED_MODULE_7__",
    "_core_Debug_js__WEBPACK_IMPORTED_MODULE_6__", "_core_events_Events_js__WEBPACK_IMPORTED_MODULE_3__",
    "_vo_metrics_HTTPRequest_js__WEBPACK_IMPORTED_MODULE_1__", "_vo_DashJSError_js__WEBPACK_IMPORTED_MODULE_0__",
    "_core_errors_Errors_js__WEBPACK_IMPORTED_MODULE_4__",
    "const DEFAULT_MAXIMUM_ALLOWED_DRIFT=100, DEFAULT_TIME_BETWEEN_SYNC_ATTEMPTS_ADJUSTMENT_FACTOR=2, " +
    "DEFAULT_BACKGROUND_ATTEMPTS=2, DEFAULT_TIME_BETWEEN_SYNC_ATTEMPTS=30, " +
    "DEFAULT_MINIMUM_TIME_BETWEEN_BACKGROUND_SYNC_ATTEMPTS=30, DEFAULT_MAXIMUM_TIME_BETWEEN_SYNC=600, " +
    "DEFAULT_MINIMUM_TIME_BETWEEN_SYNC=2, HTTP_TIMEOUT_MS=5000;\n" +
    lines.slice(start, end + 1).join("\n") + "\nreturn TimeSyncController;");
  const TimeSyncController = make(FakeDate, NodeXHR,
    mod(() => ({ getInstance: () => bus })),
    mod(() => ({ getInstance: () => ({ isRelative: (u) => !/^[a-z]+:/i.test(u), resolve: (u, b) => new URL(u, b).href }) })),
    mod(() => ({ getInstance: () => ({ getLogger: () => ({ debug() {}, info() {}, warn() {}, error() {} }) }) })),
    mod(bus.events), { HTTPRequest: { HEAD: "HEAD", GET: "GET" } }, mod(function () {}), mod({}));
  const tsc = TimeSyncController.call({ context: {} });
  tsc.setConfig({
    settings: { get: () => settings },
    dashMetrics: { getLatestMPDRequestHeaderValueByID: () => null },
    baseURLController: { resolve: () => ({ url: manifestURL }) },
    errHandler: { error() {} },
  });
  tsc.initialize();
  return tsc;
}

// dash.js 5.2.1's defaults (Settings.js, streaming.utcSynchronization).
const defaults = { streaming: { utcSynchronization: {
  enabled: true, useManifestDateHeaderTimeSource: true, backgroundAttempts: 2,
  timeBetweenSyncAttempts: 30, maximumTimeBetweenSyncAttempts: 600, minimumTimeBetweenSyncAttempts: 2,
  timeBetweenSyncAttemptsAdjustmentFactor: 2, maximumAllowedDrift: 100,
  enableBackgroundSyncAfterSegmentDownloadError: true, artificialTimeOffsetToApply: 0,
} } };

// The golden's UTCTiming elements, in order. A direct value is the render's
// view instant, so each refresh writes the node's current second into it.
function sourcesAt(nowMS) {
  const xml = readFileSync(golden, "utf8");
  return [...xml.matchAll(/<UTCTiming schemeIdUri="([^"]+)" value="([^"]*)"/g)].map(([, schemeIdUri, value]) => ({
    schemeIdUri,
    value: schemeIdUri.endsWith(":direct:2014") ? new Date(Math.floor(nowMS / 1000) * 1000).toISOString().replace(".000Z", "Z") : value,
  }));
}

test("a segment 404 long after a full sync does not step the player's clock", () => {
  const clock = { now: Date.UTC(2026, 11, 9, 12, 0, 0), heads: [] };
  const t0 = clock.now;
  const offsets = [];
  const listeners = {};
  const bus = {
    events: { ATTEMPT_BACKGROUND_SYNC: "abs", TIME_SYNCHRONIZATION_COMPLETED: "tsc", UPDATE_TIME_SYNC_OFFSET: "utso" },
    on: (e, f) => { listeners[e] = f; },
    off: () => {},
    trigger: (e, p) => { if (e === "utso") offsets.push({ at: (clock.now - t0) / 1000, offset: p.offset }); },
  };
  const tsc = timeSyncController(clock, bus, defaults);
  for (let s = 0; s <= 240; s += 2) { // an MPD refresh every 2 s
    clock.now = t0 + s * 1000;
    tsc.attemptSync(sourcesAt(clock.now), true);
    if (s === 150) listeners.abs(); // the first attempt of a media segment answered 404
  }
  assert.ok(offsets.length >= 3, `dash.js completed ${offsets.length} syncs`);
  const off = offsets.filter((o) => Math.abs(o.offset) >= 1000);
  assert.deepEqual(off, [], "the player's clock left the node's by a second or more");
  assert.ok(clock.heads.length > 0 && clock.heads.every((u) => u === manifestURL),
    `dash.js asked the node at ${JSON.stringify([...new Set(clock.heads)])}, want a HEAD of ${manifestURL}`);
});
