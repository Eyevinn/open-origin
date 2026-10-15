# Discontinuity detection & classification: conceal / re-anchor / reconfigure

**Status:** accepted — feeds ADR-0004; refines DEMUX-10, TIME-3/5/8, GEN-8 — amended by #959 (2026-10-12): a source clock's drift is not corrected, and TIME-5's re-anchor clause is refused — corrected by #1031 (2026-10-14): a fast clock is re-anchored at the lead cap, not stopped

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

## Addendum (2026-10-02): a clock's accumulated offset is bounded at one segment — #609

**Status:** accepted. Implements issue #609 (decided 2026-10-02); amends the #560 addendum's "Inside
±1000 ppm the encoder's clock is let lead or lag" and nothing else above.

Letting a clock lead or lag left nothing to bound how far it got. A slow clock's positions completed
later every hour until the snap residual plus the lag passed the packager's `2·d` deadline grace, and
then positions were completed at their deadline and their late tails refused: at `d` = 2 s, 11 to
22 h in at 50 ppm. A fast clock's lead walked to the pacer's 30 s `MaxLead`, past which every unit
was refused, about 9 h in at 900 ppm. So the channel now re-anchors, in either direction, once the
clock's accumulated offset since the anchor passes one segment duration `d`, on the anchoring
track's next GOP-start IDR. One `d` is half the grace, and the snap residual, under one `d`, has the
other half. Nothing is dropped or padded frame by frame, and the grid does not move; what it costs
is a discontinuity per `d` of accumulated drift, about every 11 h at 50 ppm with `d` = 2 s.

The alternative was to leave the behaviour and document where content loss starts, retuning A16 to
fire before it. That keeps every boundary out of an in-band channel but loses content on every
long-running one, and the user chose the boundary. The re-anchor is the response this ADR already
gives a timeline the anchor in force no longer places. TIME-5 in `REQUIREMENTS.md` and the runbook's
clock section state the current rule and its edges.

### Amended (2026-10-02, on review of #609): the bound keeps the feed's jitter as margin, and a stall is not a clock

**Decided (user, 2026-10-02).** The bound is one segment less the anchoring track's measured
arrival jitter, not one segment exactly. A unit's lateness is the snap residual plus the
accumulated offset plus its own jitter. At exactly `d`, a feed whose arrivals scatter by ±20 ms or
±70 ms finished a position past its `2·d` deadline whenever the new anchor's snap sat within that
jitter of a whole segment: 3 and 27 of 1000 phases in a 2 ms sweep at −900 ppm. The margin is what
the feed has shown, the widest distance any reading has had from the estimator's own over the
current and the last estimator window, and no constant: a fixed figure was considered and
rejected. A clean feed still re-anchors at one segment.

A stall delivered as a burst is not read as drift. Once the estimator has settled, a reading more
than a segment off it, and every reading after it until one is back inside the measured jitter,
feeds neither the estimator nor the margin. A run of them as long as the estimator's own time
constant is read as a level that moved and stayed. Without this a 15 s stall at 0 ppm re-anchored
twice, there and back, where the channel had re-anchored nothing before #609.

The margin is capped at half a segment (final review of #609, 2026-10-03). The offset is measured
from one reading, the anchoring IDR's, whose own jitter can be as large as the margin. So a bound
below half a segment could be crossed by that error alone: a clock at 0 ppm with arrivals scattered
by ±0.7·`d` re-anchored four times in 30 minutes. Half a segment is where the bound and that error
meet, so the cap is derived from the grid and is not a chosen constant.

## Addendum (2026-10-04): one clock per channel — #656

**Decided (user, 2026-10-04).** The offset bound reads one clock, the anchoring video track's, and a
track on another encoder's clock is not re-mapped on its own when that clock drifts. The user chose
lip-sync over keeping such a track inside its deadline, and keeps ADR-0012's one map per channel for
audio as well as video. A per-track bound was built and measured (PR #698, closed unmerged). It
kept the audio inside the `2·d` grace, but it moved the audio up to a segment from its pictures at
every re-map. A track on a second clock is therefore an edge of the bound, and the runbook's clock
section lists it.

## Addendum (2026-10-12): a source clock's drift is not corrected — supersedes #609 and #656

**Status:** accepted. Decided by the owner (2026-10-12, #955). Supersedes the #609 addendum with its
amendment, the #656 addendum, and the #560 addendum's "Past ±1000 ppm the clock is re-anchored
periodically, as #169 decided". Those addenda stay as the record of what was built and why.

The node no longer corrects a drifting source clock at any rate. Removed: the offset bound (#609),
the re-anchor of a clock measured past ±1000 ppm (#169), the clock-skew estimator both of them read
with its two series (`fluxpackr_ingest_clock_skew_ppm`, `fluxpackr_ingest_clock_skew_restarts_total`),
the clock hand-off between ladder legs it fed (#655's offset half, #706), #653's drift correction of
an audio re-map, and runbook A27. The classification tree above stands: a step past the drift
tolerance is still a re-anchor, and a steady skew, whose every step is one frame, is concealed at any
rate. TIME-5's "too-large discrepancy → re-anchor" clause is refused.

The cost is accepted. A fast clock's lead in the pacer grows at the clock's rate until the 30 s
`MaxLead`, after which every unit is refused and the channel's output stops: about 8 h after an
anchor at +1000 ppm, 50 minutes at +1 %. A slow clock's positions pass the `2·d` deadline grace and
lose their late tails: at `d` = 2 s, 11 to 22 h after an anchor at 50 ppm. An audio track re-mapped
alone (#233) on a drifting clock sits the clock's drift since the anchor off its video. #656's
choice of one clock per channel holds with no bound behind it: every track rides the channel's one
map. An operator sees the drift on `fluxpackr_ingest_clock_skew_seconds` (runbook A16: a ticket at
5 s, a page at 30 s), and the fix is the encoder's clock, then a channel restart to re-anchor it.

What it bought was a smaller anchoring stage. The bound and its estimator were more than fifteen
changes and about 800 lines of `internal/timing/stage.go`, entangled with the late return removed
in the same pass, and each of their edges (arrival jitter, stalls, per-fragment stamping, a lost
anchoring leg) had been a defect of its own.

### Corrected (2026-10-14, #1031): a fast clock is re-anchored at the lead cap, not stopped

The paragraph above says that past the 30 s `MaxLead` "every unit is refused and the channel's
output stops". That is not what the stage does, and the decision above is not changed by saying so.
The pacer refuses the units past the cap, and their gap in the track's timestamps is a step past the
drift tolerance (half a segment) from the last unit placed, which this ADR's tree classifies as a
re-anchor: after half a segment of refused media the stage re-anchors (`cause="timeline"`),
discarding the ~30 s of media the pacer held ahead of the clock, and the lead starts again from
about zero. A fast clock therefore skips about 30 s of the programme once every 30 s of lead (about
8 h at +1000 ppm, 50 minutes at +1 %) rather than stopping it. Measured at unit level at +1 % and
+1000 ppm (#1031; the +1 % case is `internal/timing`'s
`TestAFastClockIsRefusedAtTheLeadBoundAndThenReanchored`). The skip is
filed as a defect, #1045; runbook A16 pages on the behind side only, because the skew gauge cannot
read much past 30 s ahead.
