# Discontinuity detection & classification: conceal / re-anchor / reconfigure

**Status:** accepted — feeds ADR-0004; refines DEMUX-10, TIME-3/5/8, GEN-8 — amended by #959 (2026-10-12): a source clock's drift is not corrected, and TIME-5's re-anchor clause is refused — corrected by #1031 (2026-10-14): a fast clock is re-anchored at the lead cap, not stopped — noted by #1065 (2026-10-16): the debounce and the skip at the lead cap are accepted departures, and the costs of the timing epic (#1060) — corrected by the #1060 coverage audit (2026-10-16): the two-boundary cost of a corrupted SPS, the PMT's part in classification, and followers' adoption of the policy — corrected by #1156 (2026-10-19): a hidden step can cost more than one segment — noted by #1260 (2026-10-28): the input contract's thresholds and their sources — corrected by #1486 (2026-10-29): the lip-sync row's source — corrected by #1416 (2026-11-11): the reference wait's count — amended by #1878 (2026-11-12): a track-set add opens at the video's next random-access point — corrected by #2044 (2026-11-15): the add waits a position longer when the audio trails the video — noted by #2172 (2026-11-18): a reconfiguration's trailing segment takes the `gopPolicy` answer, and GEN-8's "corrupt" is structure and timeline — noted by #2246 (2026-11-19): a re-anchor's trailing segment takes it too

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
reported on `open_origin_ingest_clock_skew_seconds` and `_ppm` (runbook A16). Past ±1000 ppm the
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
with its two series (`open_origin_ingest_clock_skew_ppm`, `open_origin_ingest_clock_skew_restarts_total`),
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
map. An operator sees the drift on `open_origin_ingest_clock_skew_seconds` (runbook A16: a ticket at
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

## Note (2026-10-16, #1065): accepted departures, and what the timing epic (#1060) cost

Appended, nothing above is rewritten. Each item says what was decided, against what, and what it
costs. The decisions are the user's, 2026-10-15 and 2026-10-16.

**Debounce.** The Debounce section asks for a reconfiguration to be corroborated and sustained for
N frames before it is a boundary. Under out-of-band carriage that is not built for a parameter-set
epoch: the sets are in the init, so the epoch is definitive when it is seen and is a boundary at once
(`classify`, `internal/timing/classify.go:54-57`; `TestAParamsetEpochShortCircuitsDebounce`,
`internal/timing/classify_test.go:231`). The debounce still judges a timestamp break. A single
corrupted SPS costs two boundaries, the damaged set and the intact one returning (user guide section
3, "Corrupted input"). Accepted, so `internal/demux/doc.go` no longer calls it owed work (#982).

**The skip at the lead cap (#1045).** The 2026-10-14 correction above files the ~30 s skip of a fast
clock as a defect. It is accepted for now and noted as to be solved later. The skew gauge is TIME-5's
detection (REQUIREMENTS.md's TIME-5 note). Trigger to revisit: runbook A16's ticket,
`open_origin_ingest_clock_skew_seconds` past +5 s, fires on the ahead side for a real source.

**A run whose IDRs land off their boundaries (#1073, #1077; #1079).** An unflagged step the stage
conceals, or an off-phase restart after an outage past d/2, leaves every later IDR off its position's
boundary, and the packager drops each such position whole (`loseHead`, #70). The stage now
re-anchors at the next IDR that lands off its boundary: one `EXT-X-DISCONTINUITY` per event, no
hold, the channel stays LIVE. Chosen over holding video until a corrected IDR (a narrow hold was
prototyped and measured, and no-hold kept), over re-aligning without an Interval, and over accepting
the loss as a limit. The cost is one segment (of d) per event, the one the misplaced key frame lands
in, listed as `EXT-X-GAP`; ordinary packet loss is identical to base (28 shapes measured). A step of
a whole number of GOPs still heals with no re-anchor. Residual: a loss burst of k >= 2 frames across a
boundary that takes its head IDR, plus a scene cut at exactly boundary + k frames, costs 2 segments. A backward
step under one frame re-anchors the same way (#1097, #1101). That trade is accepted: on a
millisecond clock the head re-anchors more than base (10,629 against 6,820 over 11,270 jittered
rows), but only on positions base already loses, and the lost positions fall from 314,214 to 229,414.

**Markers.** `periodPolicy` (#1063, #1078) adds an opt-in DASH Period per Interval and leaves the
default one per Configuration. A re-anchor out of filler is pushed past the positions the fill
already wrote, so HLS's `EXT-X-DISCONTINUITY` and the DASH Period start at the first position the fill
did not write and never before a published segment (#1080). An in-process resume numbers its
Intervals on past the log's, and both renderers mark a resume only when its timing map moved (#1076,
#1084), so a config-edit restart on an unmoved map stays unmarked. Its known limits (a d that is not a
whole number of nanoseconds, or after a wrap not a whole number of 90 kHz ticks) are in developer
guide section 8.16.

**A dead input.** "Within one segment duration of a dead input" is measured from the last media the
channel accepted, not from the input's last arrival, and presence's timing is unchanged (#1081,
#1083).

**Open, deferred by the user on 2026-10-16** and moved out of epic #1060: #1102 (a torn return's
re-anchor discards a position of audio, draft PR #1108), #1103 (an IDR one tick early loses its
position; ±1 ms jitter on a millisecond clock loses 30 to 60 % of positions), #1104 (a 50 fps leg
stepping alone by under one 25 fps frame, judged first, still re-anchors the channel), #1106 (a
re-anchor moving the grid by under half a frame is vetoed by a sibling) and #1109 (audio arriving
1.25 to 2 s ahead of its video at start gets its own map and plays about 2 s off).

## Correction (2026-10-16, #1060 coverage audit): three statements above hold less than they say

Appended, nothing above is rewritten. The epic's coverage audit read each of these against the
tree at `de3cc90f`; the decisions the notes above record stand.

**One corrupted SPS costs two boundaries: only when the damaged set still builds an init.** The
#1065 note's sentence is true of a damaged set that still builds an init: the damaged set opens a
Configuration and the intact one returning opens another. A set that cannot be packaged (a flipped
ADTS frequency index states an AAC 88.2 kHz configuration, which the `mp4a` sample entry cannot
carry) costs no boundary: the epoch is refused, the Configuration in force stays, and the track is
quarantined, each of its units counted as dropped on the sink edge, until an epoch that can be
packaged arrives
(`TestAnUnpackageableFormatEpochDoesNotRestartOrReplaceTheConfiguration`,
`internal/channel/reconfigure_test.go:271`). An SPS that does not parse costs none either: the demuxer refuses it before the stage sees it
(`errMalformedSPS`, `internal/demux/es/sps.go:61`). The test behind the two-boundary case uses a
well-formed alternate SPS, not a damaged one.

**A PMT version change feeds no classification, and a PMT-level track change opens no
Configuration.** The classification tree's "PMT **track-set change** (PID add/remove)" under *New
Configuration*, and the Debounce section's "a PMT-version bump *and* an actual paramset/track
change", describe a detector the build does not have. The demuxer logs a PMT version change and
adopts the new PMT, and nothing reaches the flag or `internal/timing`
(`internal/demux/doc.go:66-72`, `internal/demux/session.go:545-554`). The track set is the declared
set, not the PMT's: a declared track that arrives late opens one Configuration, a declared track
that stops leaves the set alone and the channel DEGRADED
(ADR-0006, ADR-0012; REQUIREMENTS.md's DEMUX-10 note on a track-set change).

**The thresholds are published, and followers do not match.** The Consequences section's "published
in the Timing lock (ADR-0002/0003) so followers match" is half built. The policy is published as
`ConfigurationOpened.Classification` (`pkg/api/timeline.go:489`), and no follower adopts it: each
node builds its policy from its own channel config (`classificationPolicy`,
`internal/channel/stages.go:781`), so two nodes configured differently classify the same input
differently. It is left until HA is built (#982), and REQUIREMENTS.md's DEMUX-10 note says so.

### Corrected (2026-10-16, #1114): a whole-GOP step heals only within the drift tolerance

The note's "A step of a whole number of GOPs still heals with no re-anchor" holds only for a step
within the drift tolerance, half a segment as the channel derives it. #1079 measured it at GOP 1 s
and 0.4 s, both inside. A longer step is a jump: it is held as evidence and re-anchors at its next
IDR, as any timestamp break does. So at GOP = d, where one GOP is a whole segment, no whole-GOP step
heals. A one-GOP step opens one Interval on its next IDR and loses no position; landed mid-GOP, the
frames before that IDR are discarded (`TestAOneGOPStepAtGOPEqualToDIsAJump`,
`internal/timing/stepboundary_test.go`).

## Correction (2026-10-19, #1156): a hidden step can cost more than one segment

The note above (#1065) says the cost of a re-anchor on a hidden step is one segment (of d) per event.
That holds for a step under one frame, which costs the one misplaced position. A step of one frame or
more can also cost the rest of the position it lands in, when it stays inside the open position: the
packager truncates the open position at a forward decode step of two frames or more (`lostFrames`,
`gop.go`) and at a unit decoding behind the held one (`fragment.go`), so video can lose up to two
segments, and audio up to one on a forward step. A backward step loses a step's worth of audio. A
step that lands in the previous position costs the misplaced position only. Measured: a +100 ms step
one frame after a position's start lost up to two segments of video and one of audio, and -100 ms at
12.04 s lost the misplaced position only (some rows one run). The decision stands, since GEN-8 forbids
emitting the corrupt segment. Appended, nothing above is rewritten.

Note (2026-10-29, #1474): read "decoding behind" above as "decoding at or behind": an audio unit decoding at the held one's time is now dropped too.

## Note (2026-10-27, #1261): the tail of a closed Interval, and the Boundary on every track

A unit that continues the timeline a break abandoned, within one segment, is that Interval's tail
only if the anchor in force places it **ahead of its own arrival** and the abandoned anchor explains it
better (`stranded`, `internal/timing/stage.go`). Without the first condition, a break at the drift
tolerance alone (#198) let the abandoned anchor win for the resuming feed's own media: a torn return's
audio lost the first position beside its video (#1102), and a step of about a second at a short GOP
lost the IDR the new anchor was taken from, which moved the anchor with no Boundary (#1121). A unit
placed at or behind its arrival opens no position the clock has not reached, which is the whole of
what the tail costs. The exemption for a splice the encoder signalled inside the step tolerance and
for a misplaced IDR stays: audio arriving ahead of its video is placed ahead by its lead, and without
the exemption a signalled splice lost a segment of it (520 of 46,080 shapes, PR #1108 review r3).

A unit placed more than DriftTolerance ahead of its arrival, past the lead its track held over the
anchoring track in the closed Interval, is the tail whichever anchor explains it better (#1137, the
user's decision of 2026-10-27): a new encode's offset can put a retired tail nearer the new map than the
old, and placed, it opens a position the clock has not reached. The lead keeps audio that led its video
all along out of it (#1099). DriftTolerance so has a second meaning: how far drift may go before a
break, and how far ahead, past its track's lead, a unit continuing the abandoned timeline may be placed
before the track places anything. What stays placed is a
tail whose first unit lands inside the tolerance (204 of r2's 20,160 shapes at d = 2 s, 152 at d = 1 s):
once the track has placed it, the question is closed for the Interval.

And the anchor never moves without a Boundary on each track's first emitted unit on it (TIME-8): the
Boundary is owed to every track when the anchor moves and rides forward to whichever unit of the track
goes out first. The sink opens one Interval per anchor however many tracks carry it. Appended,
nothing above is rewritten.

## Addendum (2026-10-28, #1260): the input contract

Appended, nothing above is rewritten. Epic #1254 states what an encoder's timestamps must do as a
contract: for an operator in the user guide's section 5, "Input requirements", and as REQUIREMENTS.md's
TIME-5, TIME-8 and DEMUX-10 notes. This addendum lists the thresholds the timing stage judges an input
by, each with the decision that sets it, so that none is a value nobody chose, and answers #1125's S4 to
S7. Lines are at `8413b138`. Each threshold has a source, given in the table, and none is an operator
setting (`classificationPolicy`, `internal/channel/stages.go:924-947`).

| Threshold | Value | Where | Source |
|---|---|---|---|
| Jitter and step (the cut rule) | half a frame at the grid's rate, a tie inside | `Grid.WithinHalfFrame`, `internal/timing/grid.go:169-175` | epic #1254 decisions 10 and 12 (in decision 18's words), 16, 19, 20 |
| Frames judged | 1, from 1 to the frames left in the GOP; 0 refused | `stages.go:945`; `internal/timing/stage.go:975-980` | decisions 13 and 25 |
| Drift tolerance | half a segment | `stages.go:932` | the 2026-10-02 addendum as amended (#609), the #1114 correction, the #1261 note's second meaning |
| Debounce | 8 frames | `stages.go:936` | this ADR's Debounce section asks for N; 8 is M1's, argued at that line (about 320 ms at 25 fps) |
| Evidence buffer | 256 units a track | `defaultMaxSuspect`, `stage.go:468` | argued at that line (a debounce plus one GOP's wait at 25 fps); runbook A26 reads it |
| Plausibility clamp | 60 s | `stage.go:450` | runbook A16, "Where both numbers come from" |
| Lead cap | 30 s | `defaultMaxLead`, `stage.go:484` | the 2026-10-14 correction (#1031); its skip accepted as #1045 |
| Timestamps that disagree | PTS and DTS a segment or more apart | `offsetImplausible`, `evidence.go:31` | #727 (user, 2026-10-07) |
| Keyframe interval | divides d, measured once two consecutive intervals agree | `observeGOP`, `cadence.go:106` | decision 2; REQUIREMENTS.md's TIME-9 note (#1258) |
| Lip-sync | max(20 ms, half a frame) | the packager's `normOf`, `internal/packager/fragment.go:1525`; `maxTrackAnchorAVSkew`, `reanchor.go:447` | ADR-0012's 2026-10-04 amendment and 2026-10-26 note (decision 28) |
| The band | a keyframe more than half a frame early, or one of the leg's own frames or more late, for one segment | `band`, `band.go:89`; `noteBand`, `:194`; `outsideBand`, `:165`, on the paths `band` is not asked on (#1450) | #1262 (user, 2026-10-28); ADR-0012's note of that day |
| Waiting for the reference video | one segment or 256 held units, whichever ends first | `chooseAnchor`, `stage.go:1242-1247` | #1390 (user, 2026-10-27); the longer wait is #1416 |

**#1125's S4, the misplaced-IDR thresholds** (`misplaced`, `cadence.go:302-364`; `noteOpening`,
`:403-448`). Named: each is the cut rule's half a frame or the locked cadence, and there is no
other number. An IDR is on the lattice within half its track's frame of a whole GOP from the anchor
(`onLattice`, `:352-358`; decision 10). An IDR one locked cadence after its position's opener, to
within `WithinHalfFrame`, is judged (`unclaimed` and `next`, `:334-338`; #1384, #1410), and only
where that cadence divides d (`again`, `next`; decision 2). The frame an opener's gap is measured in
is the median step of the track's placed window, not the smallest one S4 named, and a gap counts
past half that frame (`:418-440`; #1384). `repeats` takes a step equal to the cadence (`:360-361`;
#1097). The sibling veto at half a frame is retired: `misplaced` judges the timeline, and only the
reference video's misplaced IDR moves the map (`realign`, `:379`; #1262).

**S5, the d/4 refresh around an `interval` Period.** Named: a re-anchor's Period is marked a takeover
(`internal/dash/period.go:183`), so it takes the Configuration handover's cadence, d/4 for two
refreshes either side, argued at `internal/dash/number.go:33-57` (a client has to hold the document
that first carries the Period before it can fetch across it; the two refreshes are m3-contribution
AD-8). The CDN cost is stated where the operator opts in (user guide section 2, the
`timeline.mpd` bullet).

**S6, `SameMap`'s exact comparison** (`internal/timing/anchor.go:324-341`). Named: exact, because two
nodes replaying one log must agree (HA-4), and a tolerance would be a number no source gives. Its
cost, a d that is not a whole number of nanoseconds or, after a wrap, of 90 kHz ticks (1.25125 s), is a
stated limit (user guide section 2, "A restart marks only a moved timeline"; developer guide 8.16).

**S7, the filler floor and its exception** (`internal/channel/fill.go`). Named: a new filler span
opens no lower than the end of the span this Configuration last closed (`fill.go:964-974`, #1082's
fix), and the cost is stated there: a lagging track's positions below it are filled with no row over
them, so a read cannot regenerate them, and none is a gap. On a stop or a reconfiguration
`closeFillerSpan` dates its rows up to a position ahead of the clock (`fill.go:1092-1095`, #1078,
#1082). No decision has accepted that exception against #1082's "stamp at or behind the clock"; it
goes to epic #1461 with #1125's other items.

**The cost of an early step just past half a frame.** The #1156 correction says a step under one frame
costs the misplaced position, and the bounded check of 2026-10-26 found an early step just past half
a frame losing up to three (decision 21). #1384 brought it to one: such a step opens an Interval and
loses at most one position, on or off the step's IDR, before and after the cadence locks, under ±1 ms
and one-tick jitter (`TestAnEarlyStepPastHalfAFrameLosesAtMostOnePosition`,
`internal/timing/stepboundary_test.go:1387`), and at a GOP of d/2 (#1410, `:1533`). #1408 had taken
the one-frame late class from three positions to two, and #1410 (PR #1415) dropped `next`'s
sub-frame-only condition, which moved 29 one-frame rows from two lost to one, a GOP earlier, with the
same Intervals. #1156's upper bound stands: a step of a frame or more can still cost up to two
segments of video and one of audio.

The #1065 note's open list is closed or owned: #1102 by #1261, #1103 by #1257, #1104 and #1106 by
#1262, and #1109 is task #1263's.

## Correction (2026-10-29, #1486): the lip-sync row's source

Appended, nothing above is rewritten. The addendum's Lip-sync row gives max(20 ms, half a frame) at
`maxTrackAnchorAVSkew` (`internal/timing/reanchor.go:447`), but that constant is a flat 20 ms: a residue
bound on how far a per-track anchor may leave a track from its Interval's offset once applied, and not
the lip-sync bound. What holds max(20 ms, half a frame) is law 5 of the timing oracle (`lipSync` and
`lipSyncHolds`, `internal/timing/oracle_test.go`), over the packager's `normOf`
(`internal/packager/fragment.go:1529`), which moves a position's presentation by up to half a frame.
The row's value and its sources stand. Lines are at `8e2059b0`.

## Correction (2026-11-11, #1416): the reference wait's count

Appended, nothing above is rewritten. The #1260 addendum's row "Waiting for the reference video" gives
one segment or 256 held units, whichever ends first. The 256, half of `DefaultMaxHeld`, was a value no
source decided; it is now derived from `maxRateSteps`, `MaxHeld` and the feed's interleave (user,
2026-11-10 on #1416). The count ends the wait at the first held unit that leaves no more room under
`MaxHeld` than an anchor latched there needs to name its rate: `maxRateSteps` frames of the first IDR's
track, at the units the feed holds a frame, until that track names its rate, and the steps it took
after. Before it names, the count ends nothing until that track's third frame, since an exact clock
names its rate in two agreeing steps (#1853). At `DefaultMaxHeld` and 25 fps, once the rate is named,
that is about 5.2 s for two legs and one AAC track and 4.1 s for three. The one-segment bound by
arrival and the fallback to the first IDR stand. Lines are at `7d39b3ed`: `chooseAnchor` and
`waitEnd`, `internal/timing/stage.go:1346-1410`.

## Amendment (2026-11-12, #1878): a track-set add opens at the video's next random-access point

**Status:** accepted. Decided by the user on 2026-11-12 on #1878. Appended, nothing above is
rewritten; *Boundary placement* stands for every change but this one.

When a declared non-video track that a degraded start went on air without states its first epoch,
and the Configuration carries video, the boundary that adopts it goes at the video's next
random-access point that opens a position, not at the unit that stated the epoch. Put at that unit,
which can sit anywhere
inside a position, the boundary cut every video track's position short and opened the new
Configuration mid-GOP: video lost the position, and the takeover was announced as far in the past as
the unit sat into its position (1.75 s at unit level on the capture, 2.6–2.9 s on a node in #1878).

- **Where it lands.** Each video track stays on the old Configuration up to its own next
  random-access point that opens a position, the first one placed in a later position than the
  track's last. A random-access point inside a position, which a GOP shorter than d has, would cut
  that position the same way, so it is not one. The first such point seats the boundary and the new
  Configuration's grid and anchor. The other tracks the old Configuration carries stay on it below
  the boundary.
- **What it costs.** The added track's units from the trigger to the boundary have no Configuration
  to go to. They are dropped below the handover and counted on the sink edge, as every other drop
  there is (#658): up to a position of the added track's media, 10 units at unit level when it
  arrives 1.75 s into a 2 s position. With a GOP shorter than d the drop can be up to one GOP longer
  than it would be to the video's next random-access point, since the ones inside the position are
  passed over: 78 units at unit level with a 1 s GOP and the audio 0.29 s into a 2 s position, 33 of
  them before the mid-position random-access point.
- **Its bound.** PKG-6 makes every video track's GOP divide d, so a producing video track has a
  random-access point that opens a position at the latest where the trigger's next position opens. A
  unit placed past that position with none seen is evidence none is coming, and the add then commits
  where the trigger put it, as before, and at the cost it had before: the trigger's video position
  is cut there, and the cut segment is never advertised and counted on no edge. Only a unit placed is
  that evidence: an added track that falls silent after its first unit, on a video track that
  carries no random-access point at all, waits until either speaks; such a video already breaks
  PKG-6.
- **Unchanged.** An epoch restated by a track already on air (an audio ASC restatement) commits at
  once, a video track's epoch keeps the ladder's sibling wait, and a channel with no video has nothing
  to wait for.

Lines are at `2afa5094`: `pendingReconfigure.adds`, `keepsOld` and `ready`,
`internal/channel/reconfigure.go:76-213`; the trigger, `internal/channel/sink.go:1767-1768`; the
tests, `internal/channel/trackadd_test.go`.

## Correction (2026-11-15, #2044): a track-set add waits a position longer when the audio trails the video

Appended, nothing above is rewritten. The #1878 amendment says the added track's drop is "up to a
position" of its media and puts the bound "where the trigger's next position opens". That holds
while the video's random-access point for that position is still ahead of the trigger. When the
audio trails the video, as ffmpeg's TS interleave delivers it (about 0.32 s on the live lane), the
point can already be placed before the trigger arrives. Nothing placed after it in that position is
a random-access point, so the boundary waits for the next one that opens a position: a position
later, two past the trigger's own.

- **What it costs.** (d - the trigger's offset into its position) + d of the added track's media,
  dropped below the handover and counted on the sink edge as before: 104 units at unit level with
  the trigger 1.76 s into a 2 s position, and 105 units, 2.24 s, on the live lane (#2043's sink
  reason; the user's "About 2.2 s" on #1878).
- **Its bound.** The bound stands as the amendment states it: a unit placed past the trigger's
  next position with no random-access point seen ends the wait. In this case the video's point
  that opens the position after that one is the first such unit; `keepsOld` sees it before
  `ready()` does and seats the boundary, so the wait is never judged expired.
- **Unchanged.** Nothing in the product moved. The boundary stays at the video's random-access
  point; the unit test `internal/channel/trackadd_test.go` now holds a row of this shape, which
  asserts the adopting Configuration opens two positions past the trigger's.

Lines are at `b107da3d`: `pendingReconfigure.adds`, `keepsOld` and `ready`,
`internal/channel/reconfigure.go:76-213`.

## Note (2026-11-18, #2172): a reconfiguration's trailing segment takes the `gopPolicy` answer

Appended, nothing above is rewritten. *Boundary placement* says the old Configuration's trailing
segment is "emitted short or dropped entirely (per policy) — never run to the grid boundary with a
concealed tail". The build does not do that, and the user decided on 2026-11-18 on #2172 to record
the departure rather than change the output. The boundary still lands at the change; what departs is
the shape of the position the old Configuration leaves behind.

- **What the build does.** A reconfiguration closes the old Configuration's packager the way a stop
  does, so its trailing position goes through GEN-8's decision point like any segment whose media
  stopped short: under `pad`, the schema's default, and under `splice`, the tail is concealed to the
  grid boundary; only `short` publishes it short. A position nothing was laid in is released
  unpublished, which is the "dropped" above. No policy chooses between short and dropped.
- **When it is short anyway.** A policy whose producer cannot cover the tail answers short, and the
  row says short (#1412): pad when the last picture's slice header cannot be read, splice when the
  track has no slate, and both when the channel has no concealer.
- **Why it holds for HA.** The concealed tail is a function of the old Configuration and the last
  picture only, never of the clock (`Sink.Conceal`), so two nodes that place the change at the same
  unit conceal the same frames (HA-4); the determinism argument above still stands.
- **What it costs.** A player shows the old Configuration's last picture held, or the slate, for the
  rest of the position before the discontinuity: less than one segment. The new
  Configuration's media is not delayed by it: the close concludes the position at once rather than
  waiting for the boundary (`Sink.closeForReconfigure`).
- **"Corrupt" in GEN-8.** "Never emit a corrupt segment" holds for structure and timeline: the fMP4
  boxes and sample table, and the tfdt and sample durations on the grid. The coded bytes inside a
  picture are not checked, so a damaged IDR's bytes pass through as received; MON-4 costs it one
  thumbnail tile.

Source: the epic #2056 close-out coverage record,
`docs/internal/archive/audit/requirements-wave-h-closeout-2026-11-18.md` (gaps 1 and 7, A2's drift 1).
Lines are at `e47f9810`: `Sink.closeForReconfigure`, `internal/channel/sink.go:2114`;
`generation.closeForReconfigure`, `internal/channel/generation.go:1735`; `fragmenter.close`,
`internal/packager/fragment.go:1041`; `fragmenter.conceal`, `internal/packager/gop.go:312`;
`Sink.padded` and `Sink.spliced`, `internal/channel/fill.go:1208` and `:1174`. The test,
`TestTheOldConfigurationsTrailingSegmentFollowsTheGOPPolicy` in `internal/channel/reconfigure_test.go`,
asserts the trailing position's duration under each policy.

## Note (2026-11-19, #2246): a re-anchor's trailing segment takes the `gopPolicy` answer too

Appended, nothing above is rewritten. *Boundary placement* says the old Interval's trailing segment
is "emitted short or dropped entirely (per policy) — never run to the grid boundary with a concealed
tail". The note of 2026-11-18 above records the build's departure from that for a reconfiguration
only. A re-anchor departs the same way, and this note records it; it changes neither the output nor
the text above.

- **What the build does.** An encoder that restarts inside an open position, with no outage, opens
  a new Interval there, and the old Interval's trailing position goes through GEN-8's decision point
  as a reconfiguration's does. Restarted one second into a 2 s position, the old Interval's last
  v720 position spans d/2 under `short` and d under `pad` and `splice`, concealed to the grid
  boundary, and its one concealment row names the policy that answered, with a shortfall of d/2
  (`TestTheOldIntervalsTrailingSegmentFollowsTheGOPPolicy`, `internal/channel/reanchor_test.go`,
  #2244).
- **What agrees with it.** DEMUX-10's row in `REQUIREMENTS.md` states the rule for every boundary:
  the trailing segment takes GEN-8's `gopPolicy` answer, concealed under `pad` and `splice`, short
  under `short`, dropped when nothing was laid in it.
- **What is not decided here.** The user's decision on #2172 covers a reconfiguration. No decision
  on a re-anchor's trailing segment is recorded, and this note takes none: it records where
  *Boundary placement* and the build part, and the test that shows it.

Source: the milestone #5 close-out (#2246, the lead's comment of 2026-11-19, from #2244).
