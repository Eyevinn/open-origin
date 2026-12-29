// The harness's probe: what the players' own counters cannot see. One module
// for test/player's page and viewer's (dev-2420), which load it as
// /probe.mjs. Moved from the player pass's injected probe v2 (dev-275, dev-348) with
// its calibration unchanged. Measurements only: nothing in assertions.mjs
// judges these fields.

// SMPTE 75 % bars as the browser presents limited-range video (full-range RGB).
// The band sits above the slate's NO INPUT overlay, which starts at ~22 % of
// height; ±50 because magenta's G reads 42 against 0 (dev-331).
export const SLATE_BARS = [[191, 191, 191], [191, 191, 0], [0, 191, 191], [0, 191, 0], [191, 0, 191], [191, 0, 0], [0, 0, 191]];
export const SLATE = { band: [0.02, 0.18], tolerance: 50, match: 6 };

// frameHash is FNV-1a over a 64x36 RGBA frame.
export function frameHash(d) {
  let h = 0x811c9dc5;
  for (let i = 0; i < d.length; i++) { h ^= d[i]; h = Math.imul(h, 16777619) >>> 0; }
  return h.toString(16);
}

// bandColumns is the mean colour of seven equal columns across the band of a
// 64x36 RGBA frame.
export function bandColumns(d) {
  const y0 = Math.floor(36 * SLATE.band[0]), y1 = Math.max(y0 + 1, Math.floor(36 * SLATE.band[1]));
  const columns = [];
  for (let c = 0; c < 7; c++) {
    const x0 = Math.floor(c * 64 / 7) + 1, x1 = Math.floor((c + 1) * 64 / 7) - 1, s = [0, 0, 0];
    let n = 0;
    for (let y = y0; y < y1; y++) for (let x = x0; x < x1; x++) {
      const o = (y * 64 + x) * 4; s[0] += d[o]; s[1] += d[o + 1]; s[2] += d[o + 2]; n++;
    }
    columns.push(s.map(v => Math.round(v / n)));
  }
  return columns;
}

export function isSlate(columns) {
  if (!columns) return false;
  const matched = columns.filter((col, c) => col.every((v, k) => Math.abs(v - SLATE_BARS[c][k]) <= SLATE.tolerance));
  return matched.length >= SLATE.match;
}

// notePlaying keeps where the player first played from: the first `playing`
// event's currentTime, never a later one.
export function notePlaying(state, video) {
  if (state.firstPlayingTime === null) state.firstPlayingTime = video.currentTime;
}

function round1(x) { return Math.round(x * 10) / 10; }

// One canvas and one AudioContext for every probe on the page. captureStream()
// taps the audio while the element stays muted; the zero-gain sink pulls the
// analyser without making the page audible. Without a user gesture the context
// may start suspended, and audioLevel stays null until a click on the page
// resumes it.
let shared = null;
function page() {
  if (shared) return shared;
  const canvas = Object.assign(document.createElement('canvas'), { width: 64, height: 36 });
  const ctx = canvas.getContext('2d', { willReadFrequently: true });
  const audio = window.AudioContext ? new AudioContext() : null;
  let sink = null;
  if (audio) {
    sink = audio.createGain();
    sink.gain.value = 0;
    sink.connect(audio.destination);
    document.addEventListener('click', () => audio.resume());
  }
  shared = { ctx, audio, sink };
  return shared;
}

// look reads the presented frame: its hash and the band's columns.
function look(video) {
  if (!video.videoWidth) return null;
  let d;
  try {
    page().ctx.drawImage(video, 0, 0, 64, 36);
    d = page().ctx.getImageData(0, 0, 64, 36).data;
  } catch (_) { return { hash: 'tainted', columns: null }; }
  return { hash: frameHash(d), columns: bandColumns(d) };
}

// Taps (or re-taps, after a source reset ends the track) the element's audio.
function tapAudio(p) {
  const { audio, sink } = page();
  if (!audio || !p.video.captureStream) return;
  if (!p.stream) p.stream = p.video.captureStream();
  const track = p.stream.getAudioTracks().find(t => t.readyState === 'live');
  if (!track || track === p.track) return;
  p.track = track;
  p.analyser = audio.createAnalyser();
  p.analyser.fftSize = 2048;
  p.buf = new Float32Array(p.analyser.fftSize);
  audio.createMediaStreamSource(new MediaStream([track])).connect(p.analyser);
  p.analyser.connect(sink);
}

// startProbe samples the video each second and returns the function that
// answers its probe fields: frames presented, a hash of the frame and how long
// it has held, whether it is the slate's bars, and the audio's level.
export function startProbe(video) {
  const { audio } = page();
  const p = { video, presented: 0, hash: null, hashSince: performance.now(), slate: false, stream: null, track: null, analyser: null, buf: null };
  // presentedFrames is the browser's own count. Counting callbacks undercounts:
  // Chrome coalesces them (16–20/s against 25/s decoded, 0 dropped).
  if (video.requestVideoFrameCallback) {
    const onFrame = (_now, md) => { p.presented = md.presentedFrames; video.requestVideoFrameCallback(onFrame); };
    video.requestVideoFrameCallback(onFrame);
  }
  setInterval(() => {
    const l = look(video);
    const hash = l ? l.hash : null;
    if (hash !== p.hash) { p.hash = hash; p.hashSince = performance.now(); }
    p.slate = isSlate(l && l.columns);
    tapAudio(p);
  }, 1000);
  return () => {
    let audioLevel = null;
    if (p.analyser && audio.state === 'running') {
      p.analyser.getFloatTimeDomainData(p.buf);
      let s = 0;
      for (const v of p.buf) s += v * v;
      audioLevel = round1(10 * Math.log10(s / p.buf.length + 1e-12));
    }
    return {
      framesPresented: p.presented,
      frameHash: p.hash,
      hashUnchangedFor: round1((performance.now() - p.hashSince) / 1000),
      slate: p.slate,
      audioLevel,
    };
  };
}
