# Discontinuity detection & classification: conceal / re-anchor / reconfigure

**Status:** accepted — feeds ADR-0004; refines DEMUX-10, TIME-3/5/8, GEN-8

> **Note, 2026-10-02.** This ADR is appended to, not rewritten. Its "drift is absorbed (drop/pad,
> TIME-5)" under *Frame-rate specifics* names a mechanism the tree no longer has; the addendum at the
> end says what replaced it (#560).

The interval/configuration machinery needs a detector that classifies raw input anomalies into exactly
one response.

## Classification tree

- **Conceal in-segment (GEN-8, no boundary):** a few missing frames / partial GOP / brief corruption
  (RAI gap, CC-counter anomaly, missing reference frame), and **small timestamp-step fluctuations**
  (jitter / minor drift) — handled as constant frame-rate via drift handling (TIME-5).
- **New Interval, same Configuration (re-anchor, TIME-8):** PCR `discontinuity_indicator`, a PTS/DTS
  jump distinct from 33-bit wrap (DEMUX-4), encoder restart, or a **timestamp discrepancy too large to
  absorb as drift while the frame-rate is unchanged**. Same `configID`; new `intervalID` + re-anchor.
- **New Configuration:** a resolution/codec change needing a new init, a **frame-rate change**, or a
  PMT **track-set change** (PID add/remove). New init / `configID` / grid.
- **Inband-absorbed (stay in Configuration):** SPS/PPS/VPS paramset changes carriable inband
  (avc3/hev1, PKG-1) — no boundary unless timing also jumped.
- **FILLER (GEN-7):** full input loss beyond the loss-timeout; on resume, a new Interval iff the
  timestamp sequence broke.

## Frame-rate specifics

Frame-rate is detected from the **inter-frame timestamp step**:
- **Small fluctuations → constant frame-rate** — the locked rate holds (TIME-3); drift is absorbed
  (drop/pad, TIME-5). No boundary.
- **Large discrepancy, same nominal rate → new Interval** (same `configID`, re-anchor).
- **Step settles at a different rate → new Configuration** (grid `d`/framerate change).

## In practice: format changes are interruption-wrapped

A format / frame-rate change on a real feed rarely happens frame-to-frame — the encoder reconfigures,
so there is typically a **short input interruption**. The common flow is: old Configuration →
**input loss → FILLER** (in the *old* config's slate, GEN-7) → **input resumes with the new format →
new Configuration**. So a new Configuration is usually detected **on resume** (by comparing the
resumed format), not mid-stream: the old config's trailing real segment truncates at the interruption
(emit-short or drop), filler covers the gap in the old config, and the new Configuration begins on
resume. A **clean, announced, frame-accurate** switch with no interruption (format adoption, TIME-6;
or a CMAF-Ingest signal) is the exception, not the rule.

## Debounce

Boundaries are expensive and player-visible, so **confirm before you boundary**: a reconfiguration
needs corroboration (e.g. a PMT-version bump *and* an actual paramset/track change) sustained for N
frames; a lone anomaly is concealed, never boundary-ed. This mirrors the GEN-7 filler hysteresis.

## Boundary placement — truncate at the change

The boundary lands **exactly at the detected change**; the old Configuration/Interval's trailing
segment is **emitted short or dropped entirely** (per policy) — never run to the grid boundary with a
concealed tail. This is deterministic (same input → same change point on every node), hence HA-safe.

## Consequences

- DEMUX-10 gains this explicit tree, the timestamp-step frame-rate detector, and the
  too-large-discrepancy → re-anchor rule.
- The store/packager must accept a **short or dropped final segment** at a truncation boundary
  (monotonic numbering still holds; the next Configuration/Interval starts fresh).
- **Detection must be deterministic** for byte-identical HA — both nodes must classify and place
  boundaries identically. Classification runs off the shared input, and the thresholds (drift
  tolerance, debounce N) are config **published in the Timing lock** (ADR-0002/0003) so followers match.

## Addendum (2026-10-02): drift inside the band is not absorbed in content — #560

**Status:** accepted. Implements issue #560 (decided 2026-10-01); supersedes the words "drift is
absorbed (drop/pad, TIME-5)" under *Frame-rate specifics* and nothing else above.

The classification tree stands: a small timestamp-step fluctuation is still concealed as constant
frame-rate with no boundary, and a discrepancy too large to treat that way is still a re-anchor. What
changed is how the first branch is carried out. Inside ±1000 ppm the encoder's clock is let lead or
lag: nothing is dropped and nothing is padded for drift, the grid does not move, and the skew is
reported on `fluxpackr_ingest_clock_skew_seconds` and `_ppm` (runbook A16). Past ±1000 ppm the
clock is re-anchored periodically, as #169 decided.

The drop/pad correction was removed because it bought nothing and cost content. Positions come from
presentation time through the anchor, so a dropped or padded frame moved no position and no drift
reading. A dropped frame was a two-frame decode step at which the packager truncated the rest of its
position, and a padded frame ran a position past `d`. Keeping the correction was the alternative:
on a feed 50 ppm fast at 25 fps it cut a video and an audio position short about every 800 s, a jump
a viewer sees and hears, and moved no position and no drift reading in return. TIME-5 in
`REQUIREMENTS.md` states the current rule.
