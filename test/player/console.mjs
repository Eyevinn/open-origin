#!/usr/bin/env node
// test/player/console.mjs — drive real Chrome through the operator console a
// node serves on its control port (internal/monitor/ui, dev-1506) and check
// what each view shows (dev-1513, redesigned in dev-1550). internal/live's
// TestPlayersDriveTheOperatorConsole starts the node, its Prometheus and the
// cut, then runs this once.
//
// It is beside drive.mjs and not a mode of it: drive.mjs drives test/player's
// own page through window.openOriginHarness, and the console has no such
// surface, so all the two share is the Chrome launch and node_modules.
//
// Usage:
//
//   node test/player/console.mjs --base-url http://127.0.0.1:18080 \
//     --live-channel ladder --cut-channel cut --hls-window 30 --segment 2 [--out DIR]
//
// --live-channel is a channel that stays LIVE: its page is checked, its player
// played over HLS and then DASH, its HLS bar's hover tile drawn from its
// thumbnails (it must publish them), and its trends read. Its schedule must be
// short programmes back to back: its programme table must list a recorded
// one, which is played from its start over each protocol (dev-1551). --cut-channel is one the
// caller has already cut to filler: its card must stand apart, its timeline
// must draw the filler span, and its declaration is edited last in the drawer,
// once applied, once refused as stale (412) and once refused per field (422). Its window is written as an expression of a
// hidden _windowSeconds, so the drawer shows what it evaluates to, and a window
// edit is a live field, so the applied one restarts nothing. --hls-window and
// --segment are the live channel's EffectiveHLSWindow and d, in seconds; the
// DASH window is read off the channel's timeline.mpd, before and after the bar. --out keeps a screenshot
// of each view.
//
// Prints one JSON object, {overall, checks: [{name, verdict, observed}]}, and
// exits 0 only when every check passed. A check that throws is failed with the
// error as its observation, and the rest still run.
import { mkdirSync } from "node:fs";
import { join } from "node:path";
import { chromium } from "./node_modules/playwright/index.mjs";

function parseArgs(argv) {
  const args = {};
  for (let i = 0; i < argv.length; i += 2) {
    const key = argv[i].replace(/^--/, "").replace(/-(.)/g, (_, c) => c.toUpperCase());
    args[key] = argv[i + 1];
  }
  for (const need of ["baseUrl", "liveChannel", "cutChannel", "hlsWindow", "segment"]) {
    if (!args[need]) throw new Error(`console.mjs needs --${need.replace(/[A-Z]/g, (c) => `-${c.toLowerCase()}`)}`);
  }
  args.hlsWindow = Number(args.hlsWindow);
  args.segment = Number(args.segment);
  return args;
}

const args = parseArgs(process.argv.slice(2));
const checks = [];
const pageErrors = [];

function assert(condition, message) {
  if (!condition) throw new Error(message);
}

async function check(name, page, body) {
  let observed;
  try {
    observed = await body();
    checks.push({ name, verdict: "passed", observed });
  } catch (err) {
    checks.push({ name, verdict: "failed", observed: err.message });
  }
  if (args.out) await page.screenshot({ path: join(args.out, `${checks.length}-${name}.png`), fullPage: true }).catch(() => {});
}

// go moves the console's router: the view is the location's hash (app.js).
async function go(page, hash) {
  await page.evaluate((h) => { location.hash = h; }, hash);
}

const waitFor = (page, fn, arg, timeout) => page.waitForFunction(fn, arg, { timeout, polling: 250 });

// short reads overview.js short()'s rendering back, "30.0s" or "1m02s", as pattern finds it.
function short(pattern, text) {
  const m = text.match(pattern);
  return m ? Number(m[1] ?? 0) * 60 + Number(m[2]) : NaN;
}
// seconds reads the depth's "seeks back 30.0s"; captionSeconds a hover tile's
// "−16.8s" or "−1m02s" as seconds behind live.
const seconds = (text) => short(/seeks back (?:(\d+)m)?([\d.]+)s/, text);
const captionSeconds = (text) => short(/^−(?:(\d+)m)?([\d.]+)s$/, text);

// duration reads an xs:duration of hours, minutes and seconds.
function duration(text) {
  const m = text.match(/^PT(?:([\d.]+)H)?(?:([\d.]+)M)?(?:([\d.]+)S)?$/);
  return m ? Number(m[1] ?? 0) * 3600 + Number(m[2] ?? 0) * 60 + Number(m[3] ?? 0) : NaN;
}

const video = '[data-slot="player"] video';

// plays waits for the player's video to play and to go on playing.
async function plays(page) {
  await waitFor(page, (v) => document.querySelector(v)?.currentTime > 0 && document.querySelector(".slot-player .depth")?.textContent, video, 40000);
  const before = await page.$eval(video, (v) => v.currentTime);
  await page.waitForTimeout(3000);
  const after = await page.$eval(video, (v) => ({ t: v.currentTime, paused: v.paused, muted: v.muted }));
  assert(after.t - before >= 1.5 && !after.paused, `the video did not advance: ${before} → ${JSON.stringify(after)}`);
  return { before, after };
}

// seekChecks are a protocol's bar checks: it spans window to within one
// segment (a playlist lists whole segments, and dash.js's DVR window for a
// channel older than its depth is the whole depth), the caption
// at its right end reads live, and a click a quarter along seeks back inside
// the window and plays on. A window that grows (a channel younger than its
// MPD's depth) is read before the bar, as window, and again after it by
// latest: the bar is from dash.js's own MPD between the two reads, so it
// spans no more than the later one.
async function seekChecks(page, protocol, window, what, latest = async () => window) {
  const bar = await page.$('[data-slot="player"] .seek');
  let span = NaN;
  await check(`${protocol} seek bar spans ${what}`, page, async () => {
    const text = await page.$eval('[data-slot="player"] .depth', (p) => p.textContent);
    span = seconds(text);
    const top = await latest();
    assert(span >= window - args.segment && span <= top,
      `the bar spans ${span}s, want ${what}, ${window}s${top === window ? "" : ` to ${top}s`}, to within a ${args.segment}s segment: "${text}"`);
    return { text, span, window, top };
  });

  await check(`${protocol} live caption at the tip`, page, async () => {
    const box = await bar.boundingBox();
    await page.mouse.move(box.x + box.width - 1, box.y + box.height / 2);
    await waitFor(page, () => document.querySelector('[data-slot="player"] .tip .cap')?.textContent, null, 5000);
    const caption = await page.$eval('[data-slot="player"] .tip .cap', (c) => c.textContent);
    assert(caption === "live", `the caption at the bar's right end is ${JSON.stringify(caption)}, want "live"`);
    return caption;
  });

  await check(`${protocol} seek back lands inside the window`, page, async () => {
    const box = await bar.boundingBox();
    const x = box.x + box.width / 4;
    await page.mouse.move(x, box.y + box.height / 2);
    const caption = await page.$eval('[data-slot="player"] .tip .cap', (c) => c.textContent);
    const before = await page.$eval(video, (v) => v.currentTime);
    await page.mouse.click(x, box.y + box.height / 2);
    await page.waitForTimeout(1000);
    const landed = await page.$eval(video, (v) => v.currentTime);
    await page.waitForTimeout(3000);
    const playing = await page.$eval(video, (v) => v.currentTime);
    const live = await page.$eval('[data-slot="player"] .live-btn', (b) => b.textContent);
    const back = before - landed;
    assert(caption.startsWith("−"), `the caption a quarter along the bar is ${JSON.stringify(caption)}, want a time behind live`);
    assert(back >= span / 4 && back <= span + args.segment, `the seek moved back ${back}s, want between a quarter of and the whole ${span}s window`);
    // The caption is the time behind live the tile promised; where playback
    // landed is what the click delivered. They are two reads of one quantity
    // and the bound is d, from the grid. What separates them: the player's
    // drift from its target latency at the click; the edge's move between
    // hover and click, which slides the window only at the HLS playlist's
    // sawtooth top, by under d; the up to 1 s played before the `landed`
    // read, which lowers back; and the caption's whole-second rounding above
    // 60 s (DASH), under 1 s. Those leave about 1 s of the d to spare, so a
    // stall before the seek longer than that reads red here and is not a
    // caption defect (dev-1548).
    const promised = captionSeconds(caption);
    assert(Math.abs(back - promised) <= args.segment,
      `the seek moved back ${back}s, the caption promised ${promised}s (${JSON.stringify(caption)}), want them within a ${args.segment}s segment`);
    assert(playing - landed >= 1, `playback did not go on from the seek: ${landed} → ${playing}`);
    assert(/^−\S+ · LIVE$/.test(live), `behind the edge the LIVE button reads ${JSON.stringify(live)}, want "−Ns · LIVE"`);
    return { caption, promised, back, before, landed, playing, live };
  });

  await check(`${protocol} LIVE returns to the edge`, page, async () => {
    await page.click('[data-slot="player"] .live-btn');
    await waitFor(page, () => document.querySelector('[data-slot="player"] .live-btn')?.classList.contains("at-edge"), null, 10000);
    return page.$eval('[data-slot="player"] .live-btn', (b) => b.textContent);
  });
}

// attributes is a playlist tag's attribute list, its quoted values unquoted.
function attributes(line) {
  return Object.fromEntries([...line.matchAll(/([A-Z0-9-]+)=("[^"]*"|[^,]*)/g)].map(([, k, v]) => [k, v.replace(/^"|"$/g, "")]));
}

// imageSheets is an image playlist's sheets: each one's first instant (Unix
// seconds, its EXT-X-PROGRAM-DATE-TIME and the EXTINFs before it), its URL and
// its EXT-X-TILES grid. It is the driver's own reading, not player.js's.
function imageSheets(text, base) {
  const out = [];
  let at = null;
  let grid = null;
  let span = null;
  for (const line of text.split("\n").map((l) => l.trim())) {
    if (line.startsWith("#EXT-X-PROGRAM-DATE-TIME:")) at = Date.parse(line.slice(25)) / 1000;
    else if (line.startsWith("#EXT-X-TILES:")) {
      const a = attributes(line);
      const [width, height] = a.RESOLUTION.split("x").map(Number);
      const [cols, rows] = a.LAYOUT.split("x").map(Number);
      grid = { width, height, cols, rows, duration: Number(a.DURATION) };
    } else if (line.startsWith("#EXTINF:")) span = parseFloat(line.slice(8));
    else if (line && !line.startsWith("#") && at !== null && grid && span !== null) {
      out.push({ start: at, url: new URL(line, base).href, ...grid });
      at += span;
      span = null;
    }
  }
  return out;
}

// listed is a media playlist's first instant and the seconds its segments
// span: hls.js's bar is its fragments, and the instant under its pointer the
// first one's EXT-X-PROGRAM-DATE-TIME moved by the pointer's share of them.
function listed(text) {
  const pdt = text.match(/^#EXT-X-PROGRAM-DATE-TIME:(.+)$/m);
  const span = [...text.matchAll(/^#EXTINF:([\d.]+)/gm)].reduce((sum, [, s]) => sum + Number(s), 0);
  return { start: pdt ? Date.parse(pdt[1]) / 1000 : NaN, span };
}

// hoverTile is the HLS bar's hover over a thumbnail (MON-3, dev-1860). It reads
// the channel's image playlist and the media playlist the bar spans from the
// origin, picks a listed tile that is not its sheet's first (so its offset is
// not 0 0) and whose middle is inside the bar by a segment, hovers the bar at
// that middle, and holds the tip to that tile: its sheet's URL, under
// /origin/, and the tile's offset drawn as a negative background-position in a
// sheet whose decoded size is the playlist's grid. A tile spans k segments and
// the bar the driver reads is at most a segment off hls.js's, so the middle
// stays inside the tile. With no such tile yet it tries again a segment later,
// for a sheet's span.
async function hoverTile(page, live) {
  const root = new URL(`/origin/channels/${encodeURIComponent(live)}/hls/index.m3u8`, args.baseUrl).href;
  const text = (url) => page.evaluate(async (u) => {
    const r = await fetch(u, { cache: "no-store" });
    if (!r.ok) throw new Error(`${u} answered ${r.status}`);
    return r.text();
  }, url);
  const bar = await page.$('[data-slot="player"] .seek');
  const multivariant = await text(root);
  const image = attributes(multivariant.split("\n").find((l) => l.startsWith("#EXT-X-IMAGE-STREAM-INF:")) ?? "").URI;
  assert(image, `the multivariant playlist names no image playlist:\n${multivariant}`);
  const lines = multivariant.split("\n");
  const media = lines[lines.findIndex((l) => l.startsWith("#EXT-X-STREAM-INF:")) + 1]?.trim();
  const imageUrl = new URL(image, root).href;
  const mediaUrl = new URL(media, root).href;
  let tried = 0;
  for (const deadline = Date.now() + 40000; ; tried++) {
    const sheets = imageSheets(await text(imageUrl), imageUrl);
    const box = await bar.boundingBox();
    await page.mouse.move(box.x - 10, box.y - 40);
    // Entering the bar reads the image playlist afresh (player.js's enter).
    await page.mouse.move(box.x + box.width / 2, box.y + box.height / 2);
    await page.waitForTimeout(1500);
    const shown = listed(await text(mediaUrl));
    const inside = (t) => t >= shown.start + args.segment && t <= shown.start + shown.span - args.segment;
    const tiles = sheets.flatMap((s) => Array.from({ length: s.cols * s.rows - 1 }, (_, i) => i + 1)
      .map((index) => ({ sheet: s, index, mid: s.start + (index + 0.5) * s.duration })));
    const middle = shown.start + shown.span / 2;
    const pick = tiles.filter((t) => inside(t.mid)).sort((a, b) => Math.abs(a.mid - middle) - Math.abs(b.mid - middle))[0];
    if (!pick) {
      assert(Date.now() < deadline, `after ${tried + 1} reads no listed tile past its sheet's first is inside the bar ` +
        `${JSON.stringify(shown)}: ${JSON.stringify(sheets.map((s) => [s.start, s.url]))}`);
      await page.waitForTimeout(args.segment * 1000);
      continue;
    }
    const { sheet, index, mid } = pick;
    const x = (index % sheet.cols) * sheet.width;
    const y = Math.floor(index / sheet.cols) * sheet.height;
    await page.mouse.move(box.x + ((mid - shown.start) / shown.span) * box.width, box.y + box.height / 2);
    await waitFor(page, () => document.querySelector('[data-slot="player"] .tip .tile div, [data-slot="player"] .tip .none'), null, 5000);
    const drawn = await page.evaluate(() => {
      const tile = document.querySelector('[data-slot="player"] .tip .tile div');
      return tile
        ? { image: tile.style.backgroundImage, position: tile.style.backgroundPosition, width: tile.style.width, height: tile.style.height }
        : { none: document.querySelector('[data-slot="player"] .tip .none')?.textContent };
    });
    await page.mouse.move(box.x - 10, box.y - 40);
    const decoded = await page.evaluate(async (u) => {
      const img = new Image();
      img.src = u;
      await img.decode();
      return [img.naturalWidth, img.naturalHeight];
    }, sheet.url);
    const want = { image: `url(${JSON.stringify(sheet.url)})`, position: `${-x}px ${-y}px`, width: `${sheet.width}px`, height: `${sheet.height}px` };
    const observed = { instant: new Date(mid * 1000).toISOString(), index, bar: shown, drawn, want, decoded, tried };
    assert(new URL(sheet.url).pathname.startsWith(`/origin/channels/${encodeURIComponent(live)}/`), `the sheet ${sheet.url} is not under the channel's /origin/`);
    assert(decoded[0] === sheet.cols * sheet.width && decoded[1] === sheet.rows * sheet.height,
      `the sheet decodes to ${decoded.join("x")}, want its ${sheet.cols}x${sheet.rows} grid of ${sheet.width}x${sheet.height} tiles`);
    assert(JSON.stringify(drawn) === JSON.stringify(want), `the hover drew ${JSON.stringify(drawn)}, want tile ${index} of its sheet, ${JSON.stringify(want)}`);
    return observed;
  }
}

async function main() {
  if (args.out) mkdirSync(args.out, { recursive: true });
  const browser = await chromium.launch({
    channel: "chrome",
    headless: true,
    args: ["--autoplay-policy=no-user-gesture-required", "--mute-audio"],
  });
  try {
    const page = await browser.newPage({ viewport: { width: 1400, height: 1000 } });
    page.on("pageerror", (err) => pageErrors.push(err.message));
    const live = args.liveChannel;
    const cut = args.cutChannel;
    await page.goto(`${args.baseUrl}/#/`);

    await check("overview", page, async () => {
      await waitFor(page, (cut) => {
        const cards = [...document.querySelectorAll("ul.cards li.card")];
        const apart = cards.find((li) => li.querySelector("h2")?.textContent === cut);
        // The node panel draws after its own fetch, not with the cards.
        return cards.length === 2 && apart?.classList.contains("apart") && document.querySelector('[data-slot="node"] h2');
      }, cut, 20000);
      const seen = await page.evaluate(() => ({
        fleet: document.querySelector(".fleet")?.textContent,
        cards: [...document.querySelectorAll("ul.cards li.card")].map((li) => ({
          id: li.querySelector("h2").textContent, class: li.className, state: li.querySelector(".pill b").textContent,
          rows: [...li.querySelectorAll("dt")].map((dt) => dt.textContent),
        })),
        node: document.querySelector('[data-slot="node"] h2')?.textContent,
      }));
      const [first, second] = seen.cards;
      assert(first.id === cut && !first.class.includes("state-live"), `the cut channel is not first and apart: ${JSON.stringify(seen.cards)}`);
      assert(second.id === live && second.class.includes("state-live") && !second.class.includes("apart"),
        `the live channel's card is not LIVE: ${JSON.stringify(seen.cards)}`);
      assert(seen.cards.every((c) => c.rows.join() === "Now"), `a card shows more than now: ${JSON.stringify(seen.cards)}`);
      assert(/^2 channels1 LIVE0 DEGRADED1 FILLER0 STOPPEDnode /.test(seen.fleet),
        `the fleet line reads ${JSON.stringify(seen.fleet)}, want 2 channels, 1 LIVE, 0 DEGRADED, 1 FILLER, 0 STOPPED`);
      assert(seen.node === "Node", `the overview has no node panel: ${JSON.stringify(seen.node)}`);
      return seen;
    });

    await go(page, `#/channel/${encodeURIComponent(live)}`);

    await check("channel page layout", page, async () => {
      // Recent events' summary draws two fetches after the pill (readExtras).
      await waitFor(page, () => document.querySelector("#top .pill b")?.textContent === "LIVE" &&
        ((sums) => sums.length === 4 && sums.every((s) => s.textContent))([...document.querySelectorAll("details .sum")]), null, 30000);
      const seen = await page.evaluate(() => ({
        pill: document.querySelector("#top .pill").textContent,
        switcher: [...document.querySelectorAll("#top .menu a")].map((a) => a.textContent),
        slots: [...document.querySelectorAll(".page > [data-slot], .page > .slot-sections")].map((e) => e.dataset.slot ?? "sections"),
        sections: [...document.querySelectorAll("details")].map((d) => [d.dataset.key, d.querySelector("h2").textContent, d.querySelector(".sum").textContent]),
        gone: document.querySelectorAll('[data-slot="status"], [data-slot="picture"]').length,
        inputs: document.querySelectorAll('details[data-key="inputs"] table.inputs tbody tr').length,
        tracks: [...document.querySelectorAll('details[data-key="inputs"] table.tracks tbody tr td:first-child')].map((td) => td.textContent),
      }));
      assert(/^LIVE·\S+·ready·\d+ restarts?$/.test(seen.pill), `the pill reads ${JSON.stringify(seen.pill)}`);
      assert(seen.slots.join() === "player,timeline,trends,sections,drawer", `the page's slots are ${seen.slots}`);
      assert(seen.sections.map(([k]) => k).join() === "programme,inputs,recent,details", `the sections are ${JSON.stringify(seen.sections)}`);
      assert(seen.sections.every(([, , sum]) => sum.length > 0), `a section has no summary: ${JSON.stringify(seen.sections)}`);
      assert(seen.gone === 0, "the page still has a health block or a picture panel");
      assert(seen.inputs === 2 && seen.tracks.length === 3, `the inputs and tracks section does not hold the two inputs and three tracks: ${JSON.stringify(seen)}`);
      assert(seen.switcher.length === 3, `the switcher lists ${JSON.stringify(seen.switcher)}`);
      return seen;
    });

    await check("open sections are kept", page, async () => {
      await page.click('details[data-key="recent"] summary');
      // details fires toggle in a task of its own, so the choice is stored
      // only after the click returns.
      await waitFor(page, () => JSON.parse(localStorage.getItem("console.sections") ?? "{}").recent === true, null, 5000);
      await page.reload();
      await waitFor(page, () => document.querySelector('details[data-key="recent"] .sum')?.textContent, null, 20000);
      const open = await page.$$eval("details", (all) => all.filter((d) => d.open).map((d) => d.dataset.key));
      assert(open.join() === "recent", `after a reload the open sections are ${JSON.stringify(open)}, want recent`);
      await page.click('details[data-key="recent"] summary');
      return open;
    });
    // The reload mounted the player afresh.
    const mounted = Date.now();

    await check("trends from Prometheus", page, async () => {
      await waitFor(page, () => [...document.querySelectorAll(".slot-sparks .spark")]
        .some((s) => s.querySelector(".label")?.textContent.startsWith("segment freshness") &&
          [...s.querySelectorAll("svg path:not(.base)")].some((p) => /^M[\d.]+,[\d.]+/.test(p.getAttribute("d")))), null, 40000);
      await page.click(".slot-sparks [data-more]");
      await waitFor(page, () => [...document.querySelectorAll(".slot-alltrends figure.trend")]
        .some((f) => f.querySelector("figcaption")?.textContent === "segment freshness by track" && f.querySelector("svg path")), null, 20000);
      return page.evaluate(() => ({
        sparks: [...document.querySelectorAll(".slot-sparks .spark")].map((s) => [s.querySelector(".label").textContent, s.querySelector(".value").textContent]),
        groups: [...document.querySelectorAll(".slot-alltrends .grp")].map((h) => h.textContent),
        charts: document.querySelectorAll(".slot-alltrends figure.trend").length,
        absent: document.querySelector(".slot-alltrends .absent")?.textContent ?? null,
      }));
    });

    await check("HLS plays live", page, () => plays(page));
    // Watch longer than the HLS window, so a bar read off the element's
    // seekable range would span more than the window (dev-1535).
    const watch = (args.hlsWindow + 2 * args.segment) * 1000 - (Date.now() - mounted);
    if (watch > 0) await page.waitForTimeout(watch);
    await seekChecks(page, "HLS", args.hlsWindow, "the HLS window");
    await check("HLS hover draws the tile at the instant under it", page, () => hoverTile(page, live));

    const mpdDepth = async () => {
      const mpd = await page.evaluate(async (url) => (await fetch(url)).text(), `/origin/channels/${encodeURIComponent(live)}/dash/timeline.mpd`);
      return duration(mpd.match(/timeShiftBufferDepth="([^"]+)"/)?.[1] ?? "");
    };
    const depth = await mpdDepth();
    const marked = await page.$eval(video, (v) => { v.dataset.mark = "hls"; return v.muted; });

    await check("DASH plays live", page, async () => {
      await page.click('[data-slot="player"] [data-proto="DASH"]');
      await waitFor(page, () => document.querySelector(".slot-player .depth")?.textContent.includes("timeShiftBufferDepth"), null, 40000);
      const played = await plays(page);
      const swapped = await page.$eval(video, (v) => ({ mark: v.dataset.mark ?? null, muted: v.muted }));
      assert(swapped.muted === marked, `switching protocol changed the mute state: ${marked} → ${swapped.muted}`);
      assert(swapped.mark === null, "switching protocol kept the HLS video element");
      return { ...played, depth };
    });
    await seekChecks(page, "DASH", depth, "the MPD's timeShiftBufferDepth", mpdDepth);

    await check("unmute toggle", page, async () => {
      await page.click('[data-slot="player"] button.sound');
      const label = () => page.evaluate(() => ({
        muted: document.querySelector('[data-slot="player"] video').muted,
        label: document.querySelector('[data-slot="player"] button.sound').getAttribute("aria-label"),
      }));
      const sound = await label();
      assert(!sound.muted && sound.label === "mute", `unmute left ${JSON.stringify(sound)}`);
      await page.click('[data-slot="player"] [data-proto="HLS"]');
      // The swap is done once the HLS video plays: the state it plays with
      // is the one switching back left it in.
      await waitFor(page, (v) => document.querySelector(v)?.currentTime > 0 &&
        document.querySelector(".slot-player .depth")?.textContent.includes("HLS window"), video, 40000);
      const back = await page.$eval(video, (v) => v.muted);
      assert(back === false, "switching back to HLS muted the player again");
      return sound;
    });

    // The dock (dev-1550): with the player's place scrolled under the
    // sticky header, half the header's height from the top, the same video
    // docks in a corner and plays on; scrolled back, it returns to its place.
    const screen = '[data-slot="player"] .screen';
    await check("player docks while its place is out of view", page, async () => {
      await page.$eval(video, (v) => { v.dataset.mark = "place"; });
      const scrolled = await page.evaluate(() => {
        const header = document.getElementById("top").offsetHeight;
        const place = () => document.querySelector('[data-slot="player"] .place').getBoundingClientRect().bottom;
        window.scrollBy(0, place() - header / 2);
        return { header, bottom: place() };
      });
      assert(scrolled.bottom > 0 && scrolled.bottom < scrolled.header,
        `the place's bottom is at ${scrolled.bottom}px, want it under the ${scrolled.header}px header`);
      await waitFor(page, (s) => document.querySelector(s)?.classList.contains("docked"), screen, 5000);
      const played = await plays(page);
      const docked = await page.evaluate(({ v, s }) => ({
        mark: document.querySelector(v).dataset.mark ?? null,
        videos: document.querySelectorAll("video").length,
        docked: document.querySelector(s).classList.contains("docked"),
        box: document.querySelector(s).getBoundingClientRect().toJSON(),
      }), { v: video, s: screen });
      assert(docked.mark === "place" && docked.videos === 1, `docking changed the video element: ${JSON.stringify(docked)}`);
      assert(docked.docked, "the player undocked while its place was out of view");
      await page.evaluate(() => window.scrollTo(0, 0));
      await waitFor(page, (s) => !document.querySelector(s)?.classList.contains("docked"), screen, 5000);
      return { scrolled, ...played, ...docked };
    });

    // Catch-up (dev-1551): the programme table lists the ladder's short
    // programmes with their recording status and health, and Play on the
    // newest recorded one plays it from its start, over HLS and then DASH,
    // each picked afresh so it is still inside the window.
    const table = 'details[data-key="programme"] table.prog-table tbody';
    await check("catch-up table", page, async () => {
      await page.click('details[data-key="programme"] summary');
      await waitFor(page, (t) => document.querySelector(`${t} tr.recorded [data-play]`) &&
        document.querySelector(`${t} tr.airing [data-play]`), table, 60000);
      const rows = await page.$$eval(`${table} tr`, (all) => all.map((tr) => {
        const td = [...tr.querySelectorAll("td")].map((c) => c.textContent);
        return { cls: tr.className, title: td[0], recording: td[4], health: td[5], play: td[6] };
      }));
      const chips = /^(clean|(\d+s filler|\d+ missing|\d+ concealed|\d+ re-anchors?)+)$/;
      for (const r of rows) {
        const plays = r.cls === "recorded" || r.cls === "airing";
        assert(plays ? chips.test(r.health) && r.play === "▶ Play" : r.health === "—" && r.play === "",
          `the ${r.cls} row reads ${JSON.stringify(r)}`);
      }
      assert(rows.some((r) => r.cls === "airing" && r.recording === "recording now"), `no row is recording now: ${JSON.stringify(rows)}`);
      return rows;
    });

    for (const protocol of ["HLS", "DASH"]) {
      await check(`${protocol} catches up on a programme from its start`, page, async () => {
        if (await page.$eval(`[data-slot="player"] [data-proto="${protocol}"]`, (b) => b.getAttribute("aria-pressed")) !== "true") {
          await page.click(`[data-slot="player"] [data-proto="${protocol}"]`);
        }
        const from = await page.$$eval(`${table} tr.recorded [data-play]`, (all) => all[all.length - 1].dataset.play);
        await page.click(`${table} [data-play="${from}"]`);
        await waitFor(page, () => document.querySelector(".slot-player .depth")?.textContent === "the whole programme, from its start", null, 40000);
        const played = await plays(page);
        const seen = await page.evaluate(({ f, t }) => ({
          bar: document.querySelector('[data-slot="player"] .catchupbar:not([hidden])')?.textContent,
          elapsed: document.querySelector('[data-slot="player"] .elapsed').textContent,
          live: !document.querySelector('[data-slot="player"] .live-btn').hidden,
          pause: !document.querySelector('[data-slot="player"] .pause').hidden,
          button: document.querySelector(`${t} [data-play="${f}"]`)?.textContent,
        }), { f: from, t: table });
        const [into, length] = seen.elapsed.split(" / ").map((t) => t.split(":").reduce((a, b) => a * 60 + Number(b), 0));
        assert(/^● Catch-up .+ \d\d:\d\d–\d\d:\d\dZBack to live$/.test(seen.bar ?? ""), `the catch-up bar reads ${JSON.stringify(seen.bar)}`);
        assert(into >= 1 && into <= 12 && into < length, `${seen.elapsed} into the programme, want a few seconds from its start`);
        assert(!seen.live && seen.pause && seen.button === "■ Playing", `the controls read ${JSON.stringify(seen)}`);
        return { from, ...played, ...seen };
      });

      await check(`${protocol} back to live returns to the edge`, page, async () => {
        await page.click('[data-slot="player"] .catchupbar [data-back]');
        await waitFor(page, () => document.querySelector('[data-slot="player"] .live-btn')?.classList.contains("at-edge"), null, 40000);
        const seen = await page.evaluate(() => ({
          bar: document.querySelector('[data-slot="player"] .catchupbar').hidden,
          live: document.querySelector('[data-slot="player"] .live-btn').textContent,
          playing: document.querySelectorAll('[data-play][aria-pressed="true"]').length,
        }));
        assert(seen.bar && seen.playing === 0, `back at live the page reads ${JSON.stringify(seen)}`);
        return seen;
      });
    }

    await go(page, `#/channel/${encodeURIComponent(cut)}`);

    await check("timeline filler span", page, async () => {
      await waitFor(page, () => document.querySelector('[data-slot="timeline"] [data-lane="filler"] span.filler')?.title, null, 20000);
      return page.evaluate(() => ({
        state: document.querySelector("#top .pill b")?.textContent,
        spans: [...document.querySelectorAll('[data-slot="timeline"] [data-lane="filler"] span.filler')]
          .map((s) => ({ style: s.getAttribute("style"), title: s.title })),
        glyphs: document.querySelectorAll('[data-slot="timeline"] [data-lane="events"] .g').length,
      }));
    });

    // The drawer, deep-linked: the same page with the editor open beside the
    // player, which keeps playing and is not remounted.
    const member = '.drawer .member:first-child';
    await check("edit drawer deep link keeps the player", page, async () => {
      await waitFor(page, (v) => document.querySelector(v)?.currentTime > 0, video, 30000);
      await page.$eval(video, (v) => { v.dataset.mark = "before"; });
      await go(page, `#/edit/${encodeURIComponent(cut)}`);
      await page.waitForSelector(`${member} textarea`, { timeout: 10000 });
      const before = await page.$eval(video, (v) => v.currentTime);
      // Played on a second under the open drawer; then whether it is still the
      // element marked before it opened.
      await waitFor(page, (p) => document.querySelector(p.v)?.currentTime - p.before >= 1, { v: video, before }, 10000);
      const seen = await page.evaluate((v) => ({
        mark: document.querySelector(v).dataset.mark,
        t: document.querySelector(v).currentTime,
        editing: document.querySelector(".page").classList.contains("editing"),
        button: document.querySelector("#top [data-edit]").textContent,
      }), video);
      assert(seen.mark === "before", "opening the drawer remounted the player");
      assert(seen.t - before >= 1, `the player did not go on playing under the drawer: ${before} → ${seen.t}`);
      assert(seen.editing && seen.button === "Close editor", `the drawer is not open: ${JSON.stringify(seen)}`);
      return seen;
    });

    await check("edit shows what an expression evaluates to", page, async () => {
      await waitFor(page, (m) => document.querySelector(`${m} .evals .eval`), member, 10000);
      const rows = await page.$$eval(`${member} .evals .eval`, (all) => all.map((r) => r.textContent));
      assert(rows.some((r) => r.includes("window") && r.includes('"60s"') && r.includes("_windowSeconds")),
        `no row says window evaluates to "60s": ${JSON.stringify(rows)}`);
      return rows;
    });

    await check("edit applied", page, async () => {
      const generation = await page.evaluate(async () => (await (await fetch("/api/config")).json()).generation);
      const text = await page.$eval(`${member} textarea`, (t) => t.value);
      assert(/_windowSeconds:\s*60\b/.test(text), `the declaration has no _windowSeconds: 60 to edit:\n${text}`);
      await page.fill(`${member} textarea`, text.replace(/_windowSeconds:\s*60\b/, "_windowSeconds: 90"));
      await page.click(`${member} button[data-action="save"]`);
      await page.waitForSelector(`${member} .outcome .saved`, { timeout: 30000 });
      const saved = await page.$eval(`${member} .outcome .saved`, (p) => p.textContent);
      await waitFor(page, (m) => [...document.querySelectorAll(`${m} .evals .eval`)].some((r) => r.textContent.includes('"90s"')), member, 10000);
      const now = await page.$eval(`${member} textarea`, (t) => t.value);
      assert(new RegExp(`^Saved: applied as generation ${generation + 1} at \\d\\d:\\d\\d:\\d\\dZ$`).test(saved),
        `the save answered "${saved}", want generation ${generation + 1}`);
      assert(/_windowSeconds:\s*90\b/.test(now), `the editor read back without the saved window:\n${now}`);
      return { saved, generation };
    });

    // Another save moves the node's tag behind the drawer's read, and then the
    // drawer saves against the tag it read: the 412 an operator with two tabs
    // open gets (dev-1548). The refusal shows what the node holds now and keeps
    // what was typed; Discard hides it so the next step reads its own.
    await check("edit refused as stale", page, async () => {
      const text = await page.$eval(`${member} textarea`, (t) => t.value);
      const behind = await page.evaluate(async (url) => {
        const read = await fetch(url, { cache: "no-store" });
        const body = (await read.text()).replace(/_windowSeconds:\s*90\b/, "_windowSeconds: 120");
        const put = await fetch(url, { method: "PUT", headers: { "If-Match": read.headers.get("ETag") }, body });
        return { status: put.status, answer: await put.text() };
      }, `/api/config/channels/${encodeURIComponent(cut)}`);
      assert(behind.status === 200, `the save behind the drawer answered ${behind.status}: ${behind.answer}`);
      const typed = `${text}\n// typed against the tag read before another save\n`;
      try {
        await page.fill(`${member} textarea`, typed);
        await page.click(`${member} button[data-action="save"]`);
        await page.waitForSelector(`${member} .outcome .explain`, { timeout: 30000 });
        const refused = await page.evaluate((m) => ({
          head: document.querySelector(`${m} .outcome .explain b`).textContent,
          saved: document.querySelectorAll(`${m} .outcome .saved`).length,
          holds: document.querySelector(`${m} .outcome details[open] pre`)?.textContent,
          kept: document.querySelector(`${m} textarea`).value,
        }), member);
        assert(refused.head === "Refused 412:", `the refusal reads "${refused.head}", want "Refused 412:"`);
        assert(refused.saved === 0, "a save against a stale tag was reported as saved");
        assert(/_windowSeconds:\s*120\b/.test(refused.holds ?? ""),
          `"what this node holds now" does not show the window saved behind the drawer: ${JSON.stringify(refused.holds)}`);
        assert(refused.kept === typed, "the refused text was not kept in the editor");
        return { head: refused.head, holds: refused.holds };
      } finally {
        // Whatever failed above, hide this outcome: the next step waits for
        // its own, and would otherwise read this one.
        await page.click(`${member} button[data-action="discard"]`);
      }
    });

    await check("edit refused per field", page, async () => {
      const text = await page.$eval(`${member} textarea`, (t) => t.value);
      const invalid = text.replace(/_windowSeconds:\s*90\b/, '_windowSeconds: "ninety"');
      await page.fill(`${member} textarea`, invalid);
      await page.click(`${member} button[data-action="save"]`);
      await page.waitForSelector(`${member} .outcome .explain`, { timeout: 30000 });
      const refused = await page.evaluate((m) => ({
        head: document.querySelector(`${m} .outcome .explain b`).textContent,
        fields: [...document.querySelectorAll(`${m} .outcome table.errors tbody tr`)]
          .map((tr) => [...tr.querySelectorAll("td")].map((td) => td.textContent)),
        kept: document.querySelector(`${m} textarea`).value,
      }), member);
      assert(refused.head === "Refused 422:", `the refusal reads "${refused.head}", want "Refused 422:"`);
      assert(refused.fields.some(([path]) => path.includes("window")), `no field error names window: ${JSON.stringify(refused.fields)}`);
      assert(refused.kept === invalid, "the refused text was not kept in the editor");
      // Discard puts back the text as read, so closing asks nothing.
      await page.click(`${member} button[data-action="discard"]`);
      await page.click('.drawer [data-close]');
      await waitFor(page, () => location.hash.startsWith("#/channel/") && document.querySelector(".drawer").hidden, null, 5000);
      return { head: refused.head, fields: refused.fields };
    });

    checks.push({ name: "no uncaught page error", verdict: pageErrors.length === 0 ? "passed" : "failed", observed: pageErrors });
  } finally {
    await browser.close();
  }
}

try {
  await main();
} catch (err) {
  checks.push({ name: "driver", verdict: "failed", observed: err.stack ?? String(err) });
}
const overall = checks.length > 0 && checks.every((c) => c.verdict === "passed") ? "passed" : "failed";
process.stdout.write(`${JSON.stringify({ overall, checks }, null, 2)}\n`);
process.exitCode = overall === "passed" ? 0 : 1;
