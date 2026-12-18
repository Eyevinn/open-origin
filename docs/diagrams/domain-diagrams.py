#!/usr/bin/env python3
"""The source of domain-diagrams.html: CONTEXT.md's timeline and contribution terms, drawn.

    python3 docs/diagrams/domain-diagrams.py                     writes domain-diagrams.html beside it
    python3 docs/diagrams/domain-diagrams.py --touched BASE HEAD lists the sources BASE..HEAD changed

Edit this file, not the HTML. Every figure is static inline SVG laid out here, so a scale is a
lambda and a label is a call.

The page is drawn from the CONTEXT.md entries in TERMS and the code in CODE, as they read at
DRAWN_AT. open-origin:review runs --touched over a PR's range and notes a change to any of them;
open-origin:document diagrams, run by hand once a milestone closes, redraws from --touched
DRAWN_AT origin/main and moves DRAWN_AT.
"""
import argparse, itertools, os, re, subprocess, sys

OUT = os.path.join(os.path.dirname(os.path.abspath(__file__)), "domain-diagrams.html")
DRAWN_AT = "35a69c8"
# CONTEXT.md entries, by the bolded name that opens each.
TERMS = ("Wall-clock grid", "Configuration", "ChannelConfig", "Timing anchor", "Timing lock",
         "Reference video", "Interval", "Handover", "Retired Configuration", "Filler span", "Event", "Programme", "Door")
# (path, the line that opens the part drawn, or None for the whole file).
CODE = (("internal/timing/projection.go", "func BoundOn("),  # the handover's restatement, rounding down
        ("examples/contribution-doors.cue", None))            # door keys and ports in the Door figure


def _show(ref, path):
    r = subprocess.run(["git", "show", f"{ref}:{path}"], capture_output=True, text=True)
    return r.stdout if r.returncode == 0 else None


def _entry(text, term):
    m = re.search(rf"^\*\*{re.escape(term)}\*\*:\n(.*?)(?=^\*\*|^## |\Z)", text or "", re.M | re.S)
    return m and m[1]


def _part(text, opener):
    if text is None or opener is None:
        return text
    i = text.find(opener)
    return None if i < 0 else text[i:text.find("\n}\n", i) + 3]


def touched(base, head):
    """The depicted sources whose text differs between base and head, one per line."""
    out = []
    old, new = _show(base, "CONTEXT.md"), _show(head, "CONTEXT.md")
    for t in TERMS:
        e = _entry(new, t)
        if e is None or e != _entry(old, t):
            out.append(f"CONTEXT.md {t}" + (" (no such entry at head)" if e is None else ""))
    for path, opener in CODE:
        p = _part(_show(head, path), opener)
        if p is None or p != _part(_show(base, path), opener):
            out.append(f"{path} {opener or ''}".rstrip() + (" (gone at head)" if p is None else ""))
    return out
_ids = itertools.count()


def defs(n):
    return f'''<defs>
<pattern id="h{n}" width="6" height="6" patternUnits="userSpaceOnUse" patternTransform="rotate(45)"><rect width="6" height="6" class="hbg"/><line x1="0" y1="0" x2="0" y2="6" class="hln"/></pattern>
<pattern id="w{n}" width="5" height="5" patternUnits="userSpaceOnUse" patternTransform="rotate(-45)"><rect width="5" height="5" class="wbg"/><line x1="0" y1="0" x2="0" y2="5" class="wln"/></pattern>
<marker id="a{n}" viewBox="0 0 10 10" refX="9" refY="5" markerWidth="7" markerHeight="7" orient="auto-start-reverse"><path d="M0,0 L10,5 L0,10 z" class="ah"/></marker>
<marker id="m{n}" viewBox="0 0 10 10" refX="9" refY="5" markerWidth="7" markerHeight="7" orient="auto-start-reverse"><path d="M0,0 L10,5 L0,10 z" class="ahm"/></marker>
</defs>'''


class Fig:
    def __init__(self, w, h, label):
        self.n = next(_ids)
        self.w, self.h, self.label = w, h, label
        self.parts = [defs(self.n)]

    def add(self, s):
        self.parts.append(s)

    @property
    def hatch(self):
        return f"url(#h{self.n})"

    @property
    def warn(self):
        return f"url(#w{self.n})"

    def arrow(self, accent=False):
        return f'marker-end="url(#{"m" if accent else "a"}{self.n})"'

    def rect(self, x, y, w, h, cls="", fill=None, extra=""):
        f = f' fill="{fill}"' if fill else ""
        return self.add(f'<rect x="{x:.1f}" y="{y:.1f}" width="{w:.1f}" height="{h:.1f}" class="{cls}"{f} {extra}/>')

    def text(self, x, y, s, cls="t", anchor="start"):
        return self.add(f'<text x="{x:.1f}" y="{y:.1f}" class="{cls}" text-anchor="{anchor}">{s}</text>')

    def line(self, x1, y1, x2, y2, cls="ln", extra=""):
        return self.add(f'<line x1="{x1:.1f}" y1="{y1:.1f}" x2="{x2:.1f}" y2="{y2:.1f}" class="{cls}" {extra}/>')

    def diamond(self, x, y, r=6):
        self.add(f'<path d="M{x:.1f},{y-r:.1f} L{x+r:.1f},{y:.1f} L{x:.1f},{y+r:.1f} L{x-r:.1f},{y:.1f} z" class="anc"/>')

    def key(self, x, y):
        self.add(f'<circle cx="{x:.1f}" cy="{y:.1f}" r="5" class="kid"/>')

    def filler(self, x, y, w, h, cls="fl"):
        self.rect(x, y, w, h, cls, fill=self.hatch)

    def svg(self):
        body = "\n".join(self.parts)
        return (f'<div class="scroll"><svg viewBox="0 0 {self.w} {self.h}" role="img" '
                f'aria-label="{self.label}">\n{body}\n</svg></div>')


def figure(fig, caption):
    return f'<figure>{fig.svg()}<figcaption>{caption}</figcaption></figure>'


# ---------------------------------------------------------------- overview map
def fig_map():
    f = Fig(900, 250, "One channel's timeline: programme and event overlays, two configurations, "
            "four intervals, two filler spans, and the grid segments underneath")
    X = lambda t: 160 + 4.8 * t
    rows = [("Programme", 24), ("Event", 54), ("Configuration", 96), ("Interval", 134), ("Segments", 174)]
    for name, y in rows:
        f.text(16, y + 15, name, "tl")
    # overlays
    f.rect(X(0), 24, X(60) - X(0) - 2, 22, "prog"); f.text(X(0) + 8, 39, "Evening news", "t")
    f.rect(X(60), 24, X(150) - X(60), 22, "prog"); f.text(X(60) + 8, 39, "Cup final", "t")
    f.rect(X(64), 54, X(146) - X(64), 22, "evt"); f.text(X(64) + 8, 69, "Football match", "t")
    # configurations
    f.rect(X(0), 96, X(120) - X(0) - 2, 28, "cA"); f.text(X(0) + 8, 115, "cfg 7 · 25 fps · d = 4 s", "tb")
    f.rect(X(120), 96, X(150) - X(120), 28, "cB"); f.text(X(120) + 8, 115, "cfg 8 · d = 6 s", "tb")
    # intervals
    iv = [(0, 8, None), (8, 56, "#31"), (56, 72, None), (72, 100, "#32"), (100, 120, "#33"), (120, 150, "#34")]
    for a, b, name in iv:
        w = X(b) - X(a) - (0 if b == 150 else 2)
        if name is None:
            f.filler(X(a), 134, w, 28, "fA")
            if b - a > 10:
                f.text((X(a) + X(b)) / 2, 152, "filler", "ts", "middle")
        else:
            f.rect(X(a), 134, w, 28, "cB" if name == "#34" else "cA")
            f.text(X(a) + 8, 152, f"interval {name}", "t")
    for t in (8, 72, 120):
        f.diamond(X(t), 134)
    f.key(X(100), 134)
    # segments
    for t in range(0, 120, 4):
        filled = t < 8 or 56 <= t < 72
        if filled:
            f.filler(X(t), 174, 4 * 4.8 - 1.5, 16, "fA")
        else:
            f.rect(X(t), 174, 4 * 4.8 - 1.5, 16, "sA")
    for t in range(120, 150, 6):
        f.rect(X(t), 174, 6 * 4.8 - 1.5, 16, "sB")
    # axis
    f.line(X(0), 202, X(150), 202, "ax")
    for t in range(0, 151, 30):
        f.line(X(t), 198, X(t), 206, "ax")
        f.text(X(t), 220, f"12:0{t // 60}:{t % 60:02d}", "tm", "middle")
    # numbered moments
    for i, t in enumerate((0, 8, 56, 72, 100, 120), 1):
        f.line(X(t), 92, X(t), 196, "guide")
        f.add(f'<circle cx="{X(t):.1f}" cy="238" r="9" class="num"/>')
        f.text(X(t), 242, str(i), "numt", "middle")
    return f


# ---------------------------------------------------------------- grid
def fig_grid():
    f = Fig(900, 270, "The wall-clock grid: segment N covers d·N to d·(N+1) seconds since the epoch, "
            "and that one number is also the template number, the archive key and the MoQ group ID")
    base, x0, cw = 447735600, 40, 136
    f.text(x0, 12, "seconds since 1970-01-01 UTC, d = 4 s", "tl")
    for i in range(6):
        x = x0 + i * cw
        hl = i == 3
        f.rect(x, 50, cw - 6, 40, "cA hl" if hl else "sA")
        f.text(x + (cw - 6) / 2, 75, f"{base + i:,}".replace(",", " "), "tmb" if hl else "tm", "middle")
        f.line(x, 34, x, 50, "ax")
        f.text(x, 30, f"12:00:{4 * i:02d}", "tm")
    f.text(x0 + 6 * cw, 75, "…", "t")
    f.line(x0, 42, x0 + 6 * cw - 6, 42, "ax")
    # fan-out from the highlighted cell
    cx = x0 + 3 * cw + (cw - 6) / 2
    card_x, card_w, card_y = 190, 520, 128
    f.line(cx, 90, cx, card_y, "ln", f.arrow(True))
    f.rect(card_x, card_y, card_w, 124, "card")
    f.text(card_x + 16, card_y + 22, "grid position N = 447 735 603 is, at once:", "tb")
    rows = [("presentation time", "[d·N, d·(N+1)) = 12:00:12 – 12:00:16 UTC"),
            ("manifest template", "$Number$ = 447735603"),
            ("archive key", "news/7/v720/447735603"),
            ("MoQ group ID", "447735603")]
    for i, (k, v) in enumerate(rows):
        y = card_y + 48 + i * 22
        f.text(card_x + 16, y, k, "tl")
        f.text(card_x + 170, y, v, "tm")
    return f


# ---------------------------------------------------------------- configuration
def fig_config():
    f = Fig(900, 240, "Comparison: an outage keeps one configuration and its numbering; a framerate change "
            "starts a new configuration with its own grid and storage namespace")
    X = lambda t: 160 + 12 * (t - 408)

    def row(y, label, cells, bands, note):
        f.text(16, y + 18, label, "tl")
        for t0, d, n, kind in cells:
            if kind == "fill":
                f.filler(X(t0), y, d * 12 - 2, 26, "fA")
            else:
                f.rect(X(t0), y, d * 12 - 2, 26, kind)
            f.text(X(t0) + (d * 12 - 2) / 2, y + 17, str(n), "tm", "middle")
        for a, b, cls, txt in bands:
            f.rect(X(a), y + 32, X(b) - X(a) - 2, 20, cls)
            f.text(X(a) + 8, y + 46, txt, "ts")
        f.text(160, y + 74, note, "ts")

    a_cells = [(408 + 4 * i, 4, 102 + i, "fill" if 106 + 0 <= 102 + i <= 107 else "sA") for i in range(14)]
    row(20, "Outage only", a_cells, [(408, 464, "cA", "cfg 7")],
        "one configuration · keys news/7/v720/102 … /115 · numbering runs on through the filler")
    b_cells = [(408 + 4 * i, 4, 102 + i, "sA") for i in range(6)] + \
              [(432 + 6 * i, 6, 72 + i, "sB") for i in range(5)]
    row(130, "Framerate 25 → 50", b_cells,
        [(408, 432, "cA", "cfg 7 · d = 4 s"), (432, 462, "cB", "cfg 8 · d = 6 s")],
        "new configuration · keys news/8/v720/72 … · positions counted on cfg 8's own grid")
    return f


# ---------------------------------------------------------------- timing anchor
def fig_anchor():
    f = Fig(900, 250, "Timing anchor: each run of an encoder's relative PTS is mapped onto the absolute grid; "
            "after a restart a new anchor maps the restarted PTS to a later position")
    cw, x0 = 72, 160
    f.text(16, 52, "encoder PTS", "tl"); f.text(16, 68, "(90 kHz)", "tl")
    f.text(16, 182, "wall-clock grid", "tl")
    runs = [(0, 1_234_000), (6, 900_000)]
    for start, pts in runs:
        f.rect(x0 + start * cw, 40, 4 * cw - 2, 30, "enc")
        for i in range(4):
            x = x0 + (start + i) * cw
            f.line(x, 70, x, 162, "map", f.arrow(i == 0) if i == 0 else "")
            f.text(x + 4, 34, f"{pts + 360000 * i:,}".replace(",", " "), "tm")
    f.text(x0 + 4 * cw + cw, 60, "encoder restarted", "ts", "middle")
    for i in range(10):
        x = x0 + i * cw
        if i in (4, 5):
            f.filler(x, 164, cw - 2, 30, "fA")
        else:
            f.rect(x, 164, cw - 2, 30, "sA")
        f.text(x + cw / 2, 184, f"…{600 + i}", "tm", "middle")
    for start, pts, n, iv in ((0, 1_234_000, 447735600, 31), (6, 900_000, 447735606, 32)):
        x = x0 + start * cw
        f.rect(x + 6, 98, 210, 38, "hbg")
        f.diamond(x, 116, 7)
        f.text(x + 12, 112, f"anchor of #{iv}", "tb")
        f.text(x + 12, 128, f"PTS {pts:,} ↦ N {n}".replace(",", " "), "tm")
    f.line(x0, 210, x0, 236, "pin")
    f.text(x0 + 8, 232, "availabilityStartTime: fixed, never moved by a re-anchor", "ts")
    return f


# ---------------------------------------------------------------- interval
def fig_interval():
    f = Fig(900, 262, "In a running channel, three things start a new interval: a broken anchor, a configuration change, "
            "a key rotation. A brief gap with the encoder alive does not")
    f.text(632, 18, "what broke", "tl")
    rows = [
        ("Encoder restart", [("#31", 160, 340, "cA"), (None, 340, 420, "fA"), ("#32", 420, 600, "cA")],
         [160, 420], [], "anchor", "chipA"),
        ("Key rotation", [("#32", 160, 380, "cA"), ("#33", 380, 600, "cA")], [160], [380],
         "at-rest key (no gap)", "chipA"),
        ("Configuration change", [("#33", 160, 380, "cA"), ("#34", 380, 600, "cB")], [160, 380], [],
         "configuration → handover", "chipB"),
        ("Brief gap, encoder alive", [("#31", 160, 600, "cA")], [160], [],
         "nothing: one interval", "chipN"),
    ]
    for i, (label, bars, ancs, keys, why, chip) in enumerate(rows):
        y = 34 + i * 56
        f.text(16, y + 19, label, "tl")
        for name, a, b, cls in bars:
            w = b - a - (2 if b < 600 else 0)
            if name is None:
                f.filler(a, y, w, 28, cls)
            else:
                f.rect(a, y, w, 28, cls)
                f.text(a + 10, y + 18, f"interval {name}", "t")
        if i == 3:
            f.filler(340, y + 6, 80, 16, "fA")
            f.text(380, y + 42, "filler span inside", "ts", "middle")
        for x in ancs:
            f.diamond(x, y)
        for x in keys:
            f.key(x, y)
        f.rect(632, y + 2, 248, 24, chip, extra='rx="12"')
        f.text(646, y + 18, why, "t")
    return f


# ---------------------------------------------------------------- handover
def fig_handover():
    f = Fig(900, 262, "Handover at t = 6006 s: position 1001 on cfg 8's grid, restated on cfg 7's grid as the bound 1501; "
            "the 2 s between cfg 7's last listed segment and the handover are listed by neither")
    X = lambda t: 160 + 24 * (t - 5988)
    f.add(f'<clipPath id="c{f.n}"><rect x="160" y="0" width="720" height="262"/></clipPath>')
    f.add(f'<g clip-path="url(#c{f.n})">')
    for n in range(1497, 1505):
        t = 4 * n
        listed = n < 1501
        f.rect(X(t), 56, 96 - 2, 34, "sA" if listed else "ghost")
        f.text(X(t) + (71 if n == 1501 else 47), 78, str(n), "tm" if listed else "tmg", "middle")
    for n in range(998, 1003):
        t = 6 * n
        mine = n >= 1001
        f.rect(X(t), 150, 144 - 2, 34, ("sB hlB" if n == 1001 else "sB") if mine else "ghost")
        f.text(X(t) + 71, 172, str(n), ("tmb" if n == 1001 else "tm") if mine else "tmg", "middle")
    f.add("</g>")
    f.rect(X(6004), 56, X(6006) - X(6004), 34, "wr", fill=f.warn)
    f.text(16, 72, "cfg 7 grid", "tl"); f.text(16, 88, "d = 4 s", "tm")
    f.text(16, 166, "cfg 8 grid", "tl"); f.text(16, 182, "d = 6 s", "tm")
    hx = X(6006)
    f.line(hx, 30, hx, 200, "hand")
    f.text(hx, 24, "handover · t = 6006 s", "tbm", "middle")
    f.text(X(6006) - 8, 108, "listed by neither (less than d)", "ts", "end")
    f.text(hx + 8, 202, "H = 1001, a position on cfg 8's grid", "ts")
    f.text(160, 232, "restated on cfg 7's grid:  ⌊1001 × 6 ∕ 4⌋ = ⌊1501.5⌋ = 1501", "tm")
    f.text(160, 252, "cfg 7 stays listed below 1501, so 1500 is its last segment; cfg 8 starts at 1001", "ts")
    return f


# ---------------------------------------------------------------- retired configuration
def fig_retired():
    f = Fig(900, 250, "A retired configuration over one window: DASH keeps it as a Period, HLS keeps it for one "
            "hlsWindow only if d is unchanged, and the store drops it one window after the handover")
    H, W = 340, 180
    Wh = W * 30 / 60  # hlsWindow's default 15 × d at d = 2 s, under window's default 60 s
    cols = [("DASH", 545), ("HLS, same d", 630), ("HLS, new d", 715), ("store", 800)]
    for name, x in cols:
        f.text(x + 40, 22, name, "tl", "middle")
    rows = [
        ("now = handover", H, ["P7 + P8", "7 + 8", "8", "7 + 8"]),
        ("handover + hlsWindow", H + Wh, ["P7 + P8", "8", "8", "7 + 8"]),
        ("handover + 1 window", H + W, ["P8", "8", "8", "8"]),
    ]
    for i, (label, now, cells) in enumerate(rows):
        y = 40 + i * 64
        f.text(16, y + 22, label, "tl")
        f.rect(160, y + 6, H - 160 - 1, 24, "sA")
        if now > H:
            f.rect(H + 1, y + 6, now - H - 1, 24, "sB")
        f.text(170, y + 22, "cfg 7", "ts")
        if now - H > 50:
            f.text(H + 10, y + 22, "cfg 8", "ts")
        f.rect(now - W, y, W, 36, "win")
        f.rect(now - Wh, y + 3, Wh, 30, "hwin")
        f.line(now, y - 4, now, y + 40, "now")
        f.line(H, y + 2, H, y + 34, "hand")
        for j, (name, x) in enumerate(cols):
            v = cells[j]
            cls = "chipA" if "7" in v else "chipB"
            f.rect(x, y + 6, 80, 24, cls, extra='rx="12"')
            f.text(x + 40, y + 22, v, "tm", "middle")
    f.text(H, 232, "handover", "tbm", "middle")
    f.add(f'<rect x="{H + 70}" y="222" width="22" height="12" class="win"/>')
    f.text(H + 98, 232, "the time-shift window", "ts")
    f.add(f'<rect x="{H + 240}" y="222" width="22" height="12" class="hwin"/>')
    f.text(H + 268, 232, "hlsWindow, the part HLS lists", "ts")
    return f


# ---------------------------------------------------------------- filler span
def fig_filler():
    f = Fig(900, 330, "Four shapes of filler span: an outage between intervals, the stretch before the first ingest, "
            "dead air across a configuration change recorded as two spans, and partial loss of one track")

    def bar(name, a, b, cls, y, h=28):
        if name is None:
            f.filler(a, y, b - a - 2, h, cls)
        else:
            f.rect(a, y, b - a - 2, h, cls)
            f.text(a + 10, y + h / 2 + 5, name, "t")

    y = 20
    f.text(16, y + 19, "Outage", "tl")
    bar("interval #31", 160, 420, "cA", y); bar(None, 420, 600, "fA", y); bar("interval #32", 600, 880, "cA", y)
    f.text(510, y + 19, "span · cfg 7 · FILLER", "tsb", "middle")

    y = 82
    f.text(16, y + 19, "Before first ingest", "tl")
    bar(None, 160, 380, "fA", y); bar("interval #31", 380, 880, "cA", y)
    f.text(270, y + 19, "span · cfg 7", "tsb", "middle")
    f.text(160, y + 44, "channel opens (GEN-5)", "ts")

    y = 168
    f.text(16, y + 19, "Outage across a", "tl"); f.text(16, y + 35, "configuration change", "tl")
    bar("interval #33", 160, 340, "cA", y); bar(None, 340, 520, "fA", y)
    bar(None, 520, 700, "fB", y); bar("interval #34", 700, 880, "cB", y)
    f.text(430, y + 19, "span · cfg 7", "tsb", "middle"); f.text(610, y + 19, "span · cfg 8", "tsb", "middle")
    f.add(f'<path d="M340,{y - 4} v-8 h358 v8" class="brace"/>')
    f.text(519, y - 18, "one stretch of dead air, two spans", "ts", "middle")

    y = 238
    f.text(16, y + 15, "Partial loss", "tl")
    f.text(150, y + 15, "video", "tm", "end"); f.text(150, y + 51, "audio", "tm", "end")
    bar("", 160, 880, "cA", y, 22)
    bar("", 160, 400, "cA", y + 36, 22); bar(None, 400, 640, "fA", y + 36, 22); bar("", 640, 880, "cA", y + 36, 22)
    f.text(520, y + 85, "span open while any declared track is filled · DEGRADED", "tsb", "middle")
    f.line(400, y + 60, 400, y + 72, "ln"); f.line(638, y + 60, 638, y + 72, "ln"); f.line(400, y + 72, 638, y + 72, "ln")
    return f


def fig_filler_views():
    f = Fig(900, 196, "The same filler span in three places: slate segments on the unbroken live grid, "
            "removed from a harvested VOD asset, and absent from the archive because it is regenerated on demand")
    cw = 40
    labels = [("Live timeline", 20), ("VOD asset", 82), ("Archive", 144)]
    for name, y in labels:
        f.text(16, y + 19, name, "tl")
    for i in range(18):
        x = 160 + i * cw
        if 7 <= i <= 10:
            f.filler(x, 20, cw - 3, 28, "fA")
            f.rect(x, 144, cw - 3, 28, "ghost")
        else:
            f.rect(x, 20, cw - 3, 28, "sA")
            f.rect(x, 144, cw - 3, 28, "sA")
    f.text(160 + 9 * cw - 1, 39, "slate", "tsb", "middle")
    f.text(160 + 9 * cw - 1, 163, "not stored", "ts", "middle")
    for i in range(14):
        f.rect(160 + i * cw, 82, cw - 3, 28, "sA")
    sx = 160 + 7 * cw - 1.5
    f.line(sx, 76, sx, 116, "hand")
    f.text(sx + 6, 128, "intervals joined, dead air removed", "ts")
    f.text(519, 190, "regenerated from cfg 7 when the live edge or a catch-up view asks for it", "ts", "middle")
    return f


# ---------------------------------------------------------------- door
def fig_door():
    f = Fig(900, 420, "Doors (illustrative): three node-level listeners shared by every channel route each connection to an input "
            "by the key it presents; UDP and RTP inputs bind their own socket and an SRT caller binds nothing")
    f.rect(258, 10, 628, 400, "node")
    f.text(272, 30, "node (illustrative)", "tb")
    senders = [
        ("SRT encoder", 46), ("SRT encoder", 102), ("RTMP encoder", 176), ("CMAF-Ingest encoder", 250),
        ("UDP / RTP source", 322), ("remote SRT listener", 378),
    ]
    for name, y in senders:
        f.rect(16, y - 18, 200, 36, "snd")
        f.text(30, y + 5, name, "t")
    doors = [("SRT door", "listeners.srt :5010", 40, 128), ("eRTMP door", "listeners.rtmp :5011", 150, 202),
             ("CMAF-Ingest door", "listeners.cmafIngest :5012", 224, 276)]
    for name, sub, a, b in doors:
        f.rect(300, a, 200, b - a, "door")
        mid = (a + b) / 2
        f.text(314, mid - 3, name, "tb")
        f.text(314, mid + 13, sub, "tm")
    f.text(400, 296, "each door + its admission limits", "ts", "middle")
    chans = [("srt-in", "main", 46), ("news", "main", 102), ("rtmp-in", "main", 176), ("cmaf-in", "main", 250),
             ("udp-in", "main", 322), ("srt-pull", "main", 378)]
    for name, inp, y in chans:
        f.rect(660, y - 18, 210, 36, "chan")
        f.text(674, y + 5, f"channel {name}", "t")
        f.rect(806, y - 11, 52, 22, "inp", extra='rx="11"')
        f.text(832, y + 4, "input", "ts", "middle")
    for y in (46, 102, 176, 250):
        f.line(216, y, 298, y, "ln", f.arrow())
    keys = [(46, "streamid srt-in/main"), (102, "streamid news/main"), (176, "app live + stream key"),
            (250, "path /live/cmaf-in/…")]
    for y, k in keys:
        f.line(500, y, 658, y, "ln", f.arrow())
        f.text(579, y - 7, k, "tm", "middle")
    f.line(216, 322, 658, 322, "lnd", f.arrow())
    f.text(437, 314, "no door: the input binds its own socket", "ts", "middle")
    f.line(660, 378, 218, 378, "lnd", f.arrow())
    f.text(437, 370, "no door: caller mode dials out, binds nothing", "ts", "middle")
    return f


CSS = r"""
:root{
  /* Layout: one reading column; each term = name, definition, figure, words to avoid. */
  --bg:#f5f6f8; --panel:#ffffff; --fg:#17212b; --muted:#5a6775; --line:#c8cfd8;
  --cA:#2d6aa8; --cA-soft:#d7e5f4; --cB:#b0601b; --cB-soft:#f4e1cd;
  --anc:#b02f6b; --warn:#c23b2a; --win:#17212b;
  --f-display:"IBM Plex Sans Condensed","Arial Narrow",system-ui,sans-serif;
  --f-body:"IBM Plex Sans",system-ui,-apple-system,"Segoe UI",sans-serif;
  --f-mono:"IBM Plex Mono",ui-monospace,"SF Mono",Menlo,monospace;
}
@media (prefers-color-scheme: dark){:root:not([data-theme="light"]){
  --bg:#0f141a; --panel:#161d25; --fg:#e2e7ed; --muted:#95a2b0; --line:#2e3944;
  --cA:#72a9e4; --cA-soft:#1c344e; --cB:#e49a58; --cB-soft:#43301d;
  --anc:#e872a8; --warn:#f07c68; --win:#e2e7ed; color-scheme:dark}}
:root[data-theme="dark"]{
  --bg:#0f141a; --panel:#161d25; --fg:#e2e7ed; --muted:#95a2b0; --line:#2e3944;
  --cA:#72a9e4; --cA-soft:#1c344e; --cB:#e49a58; --cB-soft:#43301d;
  --anc:#e872a8; --warn:#f07c68; --win:#e2e7ed; color-scheme:dark}
body{margin:0;background:var(--bg);color:var(--fg);font:15px/1.6 var(--f-body)}
footer{border-top:1px solid var(--line);padding-top:16px;font-size:13px;color:var(--muted)}
.wrap{max-width:980px;margin:0 auto;padding-inline:20px;padding-block:40px 80px}
h1{font:600 2.4rem/1.1 var(--f-display);letter-spacing:-.01em;margin:0 0 .4rem;text-wrap:balance}
h2{font:600 1.55rem/1.2 var(--f-display);margin:0;text-wrap:balance}
.lede{color:var(--muted);max-width:68ch;margin:0}
.lede code,p code,li code,figcaption code{font:.88em var(--f-mono);background:var(--panel);border:1px solid var(--line);padding:0 .3em;border-radius:3px}
nav{display:flex;flex-wrap:wrap;gap:6px;margin:24px 0 8px}
nav a{font:500 13px var(--f-body);color:var(--fg);text-decoration:none;border:1px solid var(--line);background:var(--panel);padding:3px 10px;border-radius:999px}
nav a:hover,nav a:focus-visible{border-color:var(--cA);color:var(--cA);outline:none}
section{display:grid;gap:14px;padding-block:36px;border-top:1px solid var(--line);scroll-margin-top:12px}
section:first-of-type{border-top:0}
.head{display:flex;flex-wrap:wrap;align-items:baseline;gap:4px 14px}
.ids{font:12px var(--f-mono);color:var(--muted);letter-spacing:.02em}
section>p,section>ul,section>ol{margin:0;max-width:72ch}
section li{margin-block:2px}
.avoid{display:flex;flex-wrap:wrap;gap:6px;align-items:center;font-size:13px;color:var(--muted)}
.avoid b{font:600 11px var(--f-body);text-transform:uppercase;letter-spacing:.08em}
.avoid s{text-decoration:line-through;text-decoration-color:var(--warn);color:var(--fg);background:var(--panel);border:1px solid var(--line);border-radius:4px;padding:0 6px;font-size:12.5px}
figure{margin:0;background:var(--panel);border:1px solid var(--line);border-radius:8px;overflow:hidden}
figcaption{padding:10px 16px 14px;color:var(--muted);font-size:13.5px;border-top:1px solid var(--line)}
figcaption ol{margin:6px 0 0;padding-left:1.4em;columns:2 300px;column-gap:28px}
.scroll{overflow-x:auto}
.scroll svg{display:block;width:100%;min-width:720px;height:auto;color:var(--fg)}
.legend{display:flex;flex-wrap:wrap;gap:6px 18px;font-size:12.5px;color:var(--muted);padding:10px 16px 0}
.legend span{display:inline-flex;align-items:center;gap:6px}
.sw{width:18px;height:11px;border:1px solid;display:inline-block}
.sw.a{background:var(--cA-soft);border-color:var(--cA)}.sw.b{background:var(--cB-soft);border-color:var(--cB)}
.sw.f{background:repeating-linear-gradient(45deg,var(--panel) 0 3px,var(--muted) 3px 4px);border-color:var(--muted)}
.dm{width:9px;height:9px;background:var(--anc);transform:rotate(45deg);display:inline-block}
.kd{width:10px;height:10px;border-radius:50%;background:var(--panel);border:2px solid var(--anc);display:inline-block}
.note{font-size:13.5px;color:var(--muted)}
/* svg vocabulary */
svg text{font-family:var(--f-body)}
.t{font-size:12.5px;fill:var(--fg)} .tb{font-size:12.5px;font-weight:600;fill:var(--fg)}
.tl{font-size:12px;fill:var(--muted);font-weight:500}
.ts{font-size:11.5px;fill:var(--muted)} .tsb{font-size:11.5px;fill:var(--fg);font-weight:600}
.tm{font:11.5px var(--f-mono);fill:var(--fg)} .tmb{font:600 12px var(--f-mono);fill:var(--fg)}
.tmg{font:11.5px var(--f-mono);fill:var(--muted);opacity:.7}
.tbm{font-size:12px;font-weight:600;fill:var(--anc)}
.cA{fill:var(--cA-soft);stroke:var(--cA);stroke-width:1.2}
.cB{fill:var(--cB-soft);stroke:var(--cB);stroke-width:1.2}
.sA{fill:var(--cA-soft);stroke:var(--cA);stroke-width:.8}
.sB{fill:var(--cB-soft);stroke:var(--cB);stroke-width:.8}
.hl{stroke-width:2.4} .hlB{stroke-width:2.4}
.fA{stroke:var(--cA);stroke-width:1.2} .fB{stroke:var(--cB);stroke-width:1.2} .fl{stroke:var(--muted)}
.hbg{fill:var(--panel)} .hln{stroke:var(--muted);stroke-width:1.4;opacity:.75}
.wbg{fill:var(--panel)} .wln{stroke:var(--warn);stroke-width:1.6}
.wr{stroke:var(--warn);stroke-width:1.2}
.ghost{fill:none;stroke:var(--line);stroke-width:1;stroke-dasharray:3 3}
.prog{fill:var(--panel);stroke:var(--muted);stroke-width:1}
.evt{fill:var(--panel);stroke:var(--fg);stroke-width:1.2;stroke-dasharray:5 3}
.enc{fill:var(--panel);stroke:var(--fg);stroke-width:1}
.card{fill:var(--bg);stroke:var(--line);stroke-width:1}
.node{fill:var(--bg);stroke:var(--line);stroke-width:1.4;stroke-dasharray:6 4}
.snd{fill:var(--panel);stroke:var(--muted);stroke-width:1}
.door{fill:var(--cB-soft);stroke:var(--cB);stroke-width:1.4}
.chan{fill:var(--cA-soft);stroke:var(--cA);stroke-width:1.2}
.inp{fill:var(--panel);stroke:var(--cA);stroke-width:1}
.chipA{fill:var(--cA-soft);stroke:var(--cA);stroke-width:1}
.chipB{fill:var(--cB-soft);stroke:var(--cB);stroke-width:1}
.chipN{fill:var(--panel);stroke:var(--muted);stroke-width:1;stroke-dasharray:4 3}
.win{fill:none;stroke:var(--win);stroke-width:2}
.hwin{fill:none;stroke:var(--win);stroke-width:1.2;stroke-dasharray:4 3}
.now{stroke:var(--fg);stroke-width:1.2;stroke-dasharray:2 2}
.ln{stroke:var(--fg);stroke-width:1.2;fill:none} .lnd{stroke:var(--fg);stroke-width:1.2;stroke-dasharray:5 4;fill:none}
.ax{stroke:var(--muted);stroke-width:1}
.guide{stroke:var(--muted);stroke-width:1;stroke-dasharray:2 3;opacity:.8}
.map{stroke:var(--muted);stroke-width:1;stroke-dasharray:3 3}
.hand{stroke:var(--anc);stroke-width:2.2}
.pin{stroke:var(--fg);stroke-width:2.4}
.brace{fill:none;stroke:var(--fg);stroke-width:1.2}
.anc{fill:var(--anc)} .kid{fill:var(--panel);stroke:var(--anc);stroke-width:2.2}
.num{fill:var(--fg)} .numt{font-size:11px;font-weight:600;fill:var(--bg)}
.ah{fill:var(--fg)} .ahm{fill:var(--anc)}
"""

LEGEND = '''<div class="legend"><span><i class="sw a"></i>cfg 7</span><span><i class="sw b"></i>cfg 8</span>
<span><i class="sw f"></i>filler span (slate)</span><span><i class="dm"></i>timing anchor set</span>
<span><i class="kd"></i>at-rest key rotated</span></div>'''


def avoid(*words):
    return '<div class="avoid"><b>Avoid</b>' + "".join(f"<s>{w}</s>" for w in words) + "</div>"


def section(id_, name, ids, body):
    tag = f'<span class="ids">{ids}</span>' if ids else ""
    return f'<section id="{id_}"><div class="head"><h2>{name}</h2>{tag}</div>{body}</section>'


def main():
    m = fig_map()
    map_fig = (f'<figure>{LEGEND}{m.svg()}<figcaption>Two and a half minutes of channel <code>news</code>. '
               'The numbered moments:<ol>'
               '<li>The channel opens before any encoder connects. The generator fills it.</li>'
               '<li>The first ingest arrives and sets the timing anchor. Interval #31 starts.</li>'
               '<li>The input is lost. The encoder is gone, so a filler span runs on the same grid.</li>'
               '<li>The encoder restarts with new timestamps. A new anchor starts interval #32.</li>'
               '<li>The at-rest key is rotated. Interval #33 starts with no gap and the same anchor.</li>'
               '<li>The framerate changes. Configuration 8 hands over from configuration 7, with its own grid, d = 6 s.</li>'
               '</ol>The Event and Programme rows are overlays. The football match spans three intervals and both '
               'configurations without being bounded by any of them.</figcaption></figure>')

    sections = [
        section("map", "The map", "",
                '<p>Every term below is one row or one mark in this picture. Configurations sit on top of intervals, '
                'intervals sit on top of grid segments, and filler fills whatever ingest did not.</p>' + map_fig),
        section("grid", "Wall-clock grid", "TIME-1",
                '<p>Segment <i>N</i> covers <code>[d·N, d·(N+1))</code> seconds since the Unix epoch. '
                'So the manifest needs one constant <code>$Number$</code> template and an '
                '<code>availabilityStartTime</code> that never moves.</p>'
                + figure(fig_grid(), 'Wall-clock time, segment number, storage key and MoQ group ID are the same '
                         'number. The database stores the timeline (which configuration and interval covered which '
                         'positions), never the segments. The grid belongs to a configuration: its <i>d</i> comes '
                         'from there, and a new configuration starts a new grid.')
                + avoid("segment index", "sequence number")),
        section("configuration", "Configuration", "configID",
                '<p>A channel\'s packaging identity: framerate, segment duration, track set, codec and init, and the '
                'grid these define. Its <code>configID</code> is the versioned storage namespace. A new one begins '
                'only when a change cannot be absorbed inband.</p>'
                + figure(fig_config(), 'The two rows differ in one thing. An outage changes nothing about the '
                         'packaging, so both runs share configuration 7 and its numbering. A framerate change does, '
                         'so configuration 8 gets new keys and a grid with a different <i>d</i>. Its first position, '
                         '72, is 432 s ∕ 6 s on that grid.')
                + '<p class="note">A <b>ChannelConfig</b> is a different thing: the operator-authored, CUE-validated '
                  'setup of a channel (inputs, outputs, DRM). It lives in the config plane. A Configuration is '
                  'derived at runtime from the stream.</p>'
                + avoid("profile", "format", "version", "configuration (meaning ChannelConfig)")),
        section("anchor", "Timing anchor", "ADR-0002 · ADR-0003 · TIME-8",
                '<p>The map from an interval\'s inbound PTS to a grid position. It turns a relative encoder clock '
                'into an absolute position. It is set again only when it breaks: an outage the encoder\'s '
                'timestamps run through keeps it. It does not follow a drifting clock: the drift accumulates '
                'against the grid until the encoder\'s clock is fixed and the channel re-anchored. The <b>PDT anchor</b> of a '
                'pull-ingest channel is the exception: it holds no map at all.</p>'
                + figure(fig_anchor(), 'The restarted encoder\'s PTS fell back to 900 000. '
                         'That break cannot be carried by the old anchor, so the second run gets its own. The grid '
                         'underneath does not move. Together with the configuration\'s grid parameters, the '
                         'anchors make up the <b>timing lock</b>, which an HA leader publishes and followers adopt '
                         'verbatim.')
                + '<p class="note">Which track moves the anchor is the <b>reference video</b>: the video track '
                  'marked <code>reference: true</code>, or with none marked the first video track declared, its '
                  'inputs taken in name order. On <code>arrival-time</code> it alone moves the anchor, on every '
                  'node and across restarts, and every other video rendition is judged against the band it sets. '
                  'It is read from the declaration, never from arrival. Not "the anchoring leg", "master" or '
                  '"primary".</p>'
                + avoid("sync point", "start offset")),
        section("interval", "Interval", "intervalID · DEMUX-10",
                '<p>A maximal span under one configuration that has one valid timing anchor and one at-rest key. '
                'It has an <code>intervalID</code>, a start time and, once ended, a stop time. It is timeline '
                'metadata and is not part of the storage key. A channel restarted in process resumes its '
                'configuration on a new interval, numbered past the ones before it, and is marked as a re-anchor '
                'only when its anchor moved the map.</p>'
                + figure(fig_interval(), 'The fourth row is the case people get wrong. If the encoder stays alive '
                         'through a brief input gap, its timestamps keep running, the anchor holds, and the interval '
                         'simply contains a filler span. A key rotation is the only cause with no gap at all.')
                + avoid("period", "session", "segment")),
        section("handover", "Handover", "",
                '<p>The grid position where a new configuration\'s numbering takes over: the timing anchor of its '
                'earliest interval. It is a position on the <i>new</i> grid. To compare it with the old '
                'configuration\'s positions you restate it on the old grid first.</p>'
                + figure(fig_handover(), 'Restating rounds down (<code>timing.BoundOn</code>): cfg 7\'s position '
                         '1501 would run past the instant cfg 8 took over, so it is not listed. The cost is the part '
                         'of one old segment before the handover, always less than one <i>d</i>. A handover is not an '
                         'end: cfg 7 stays in the window as a retired configuration. A re-anchor inside one '
                         'configuration is a new interval, not a handover.')
                + avoid("takeover (in prose)", "switchover", "cut-over", "end of a configuration")),
        section("retired", "Retired configuration", "",
                '<p>A configuration that a later one has handed over from, while it is still inside the window. Its '
                'segments and init stay in the store and can still be listed, bounded at the handover restated on '
                'its own grid.</p>'
                + figure(fig_retired(), 'DASH keeps the retired configuration as its own Period for one window. The '
                         'HLS media playlists keep it for one <code>hlsWindow</code>, the part of the window they list '
                         '(at most the window; half of it here, its default 15 × <i>d</i> at <i>d</i> = 2 s under a '
                         '60 s window), and only when its <i>d</i> equals its successor\'s: an HLS media sequence number is a '
                         'grid position, and one playlist cannot count two grids. When <i>d</i> changed, HLS drops '
                         'it at the handover. Either way it leaves the store one window after the handover.')
                + avoid("old configuration", "previous configuration", "expired configuration", "stale")),
        section("filler", "Filler span", "GEN-4 · GEN-5",
                '<p>A span served by the generator instead of an ingest. It carries the <code>configID</code> it is '
                'regenerated from, so it never crosses a configuration boundary.</p>'
                + figure(fig_filler(), 'A span is usually the outage between two intervals, but not always: it also '
                         'covers a channel that opened before its first ingest, and partial loss. It is open while '
                         '<i>any</i> declared track is filled, so the channel reports <code>DEGRADED</code> for a lost '
                         'track and <code>FILLER</code> for whole loss. AV1 has no in-process generator, so an AV1 '
                         'channel goes <code>DEGRADED</code> instead of filled.')
                + figure(fig_filler_views(), 'Live, the span is slate (hi264 or hi265 video with AAC, AC-3 or E-AC-3 '
                         'silence, matching the configuration\'s parameter sets) as ordinary segments on the '
                         'continuous grid. A harvested VOD asset drops it. The archive never stores it, because it is '
                         'a deterministic function of the configuration. A sub-segment glitch is different: it is '
                         'concealed inside one segment and is not a span.')
                + avoid("gap (a gap is frames a source never sent; a filler span is what the node fills)", "slate (that is the content, not the span)")),
        section("door", "Door", "",
                '<p>A node-level contribution socket: the SRT, Enhanced RTMP or CMAF-Ingest listener plus its '
                'admission limits, shared by every channel on the node. An <b>input</b> is what one channel '
                'declares. The door routes a connection to an input by the key it presents.</p>'
                + figure(fig_door(), 'Illustrative: channel names and keys are examples, not the doors <code>examples/contribution-doors.cue</code> declares (ports and key forms follow it). SRT matches '
                         '<code>streamid</code> exactly, eRTMP matches the pair (<code>app</code>, stream key), and '
                         'CMAF-Ingest matches a path prefix because the encoder appends track and fragment to it. '
                         'UDP and RTP inputs have no door. Neither does an SRT input in caller mode, which dials its '
                         'peer, nor a pull ingest (<code>hls-pull</code>), which dials out.')
                + avoid("listener (meaning a door)", "ingest endpoint", "port", "input (meaning the socket)")),
    ]
    nav = "".join(f'<a href="#{i}">{n}</a>' for i, n in [
        ("map", "The map"), ("grid", "Wall-clock grid"), ("configuration", "Configuration"),
        ("anchor", "Timing anchor"), ("interval", "Interval"), ("handover", "Handover"),
        ("retired", "Retired configuration"), ("filler", "Filler span"), ("door", "Door")])
    sources = ", ".join(TERMS)
    code = ", ".join(f"<code>{p}</code>" for p, _ in CODE)
    html = f'''<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1, viewport-fit=cover">
<title>open-origin Domain Diagrams</title>
<link rel="preconnect" href="https://fonts.googleapis.com"><link rel="preconnect" href="https://fonts.gstatic.com" crossorigin>
<link rel="stylesheet" href="https://fonts.googleapis.com/css2?family=IBM+Plex+Mono:wght@400;600&family=IBM+Plex+Sans+Condensed:wght@600&family=IBM+Plex+Sans:wght@400;500;600&display=swap">
<style>{CSS}</style>
</head>
<body>
<main class="wrap">
<h1>open-origin domain diagrams</h1>
<p class="lede">Pictures for the terms in <code>CONTEXT.md</code> that are about time and contribution. Each definition
is condensed from the glossary, and the glossary stays the authority. Numbers are kept small for legibility; real grid
positions count from the Unix epoch.</p>
<nav aria-label="Terms">{nav}</nav>
{"".join(sections)}
<footer>Drawn at <code>{DRAWN_AT}</code> from the CONTEXT.md entries {sources}, and from {code}.
Generated by <code>docs/diagrams/domain-diagrams.py</code>: edit that, not this page.</footer>
</main>
</body>
</html>
'''
    with open(OUT, "w") as fh:
        fh.write(html)


if __name__ == "__main__":
    ap = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    ap.add_argument("--touched", nargs=2, metavar=("BASE", "HEAD"))
    a = ap.parse_args()
    if a.touched:
        print("\n".join(touched(*a.touched)) or "none", file=sys.stdout)
    else:
        main()
