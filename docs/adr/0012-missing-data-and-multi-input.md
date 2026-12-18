# Missing data: don't serve, signal, track — and multi-input ABR

**Status:** accepted — refines MEDIA-3, PKG-4/5/6, GEN-7, OUT-1, MON-11, ARC-3; supersedes the
per-rendition-loss "alias" idea floated during grilling; amended 2026-10-28 (#1449: only
ReferenceVideo moves the map, and a leg outside the band is refused)

## Multi-input ABR

A **ChannelConfig binds a set of inputs**, each mapped to one or more renditions/tracks. A channel's
ABR ladder may arrive as **N separate TS streams, one per video bitrate** (as well as audio/subtitle
on their own streams) — distinct from one MPTS carrying everything and from *redundant* feeds for the
same content, which `m3-contribution` implemented as hot/standby input redundancy: `#Input.role`,
one arbiter per redundant group inside `internal/ingest`'s merge that discards the inactive leg's
units, `SourceSwitched` as a re-anchor, `open_origin_input_active`, and `switchBack` (ING-13, and
`m3-contribution` AD-5 for the shape). A redundant pair is still not a ladder and the distinction
this paragraph draws is unchanged: the legs of a ladder are all live at once and must be aligned to
each other, and the legs of a redundant pair are never both live, which is why one of them may
carry a different clock at all. Because open-origin **does not transcode or re-time**, the separate inputs must be
**GOP/IDR/timestamp-aligned** to form one coherent ladder on the **one per-channel grid** (PKG-6);
each input has its own jitter/reorder buffer (ING-6); misalignment is **alarmed/rejected**, not
resampled.

## Missing data

- **Normally, all tracks' segments for a grid position are available together**, so the DASH
  `SegmentTimeline` MPD (and HLS playlists) advance in lockstep.
- **A missing segment is not served.** DASH: absent → the client gets a 404; HLS: **signal
  `EXT-X-GAP`** on that segment. Either way **ABR clients fall back to another rendition/track.**
  open-origin does **not** server-side alias a missing *live* segment to another rendition — client
  fallback is the mechanism. (Aliasing/slot-filling, ADR-0006, is only for *planned structural*
  track-set variation across configurations/assets, not transient live misses.)
- **Bounded wait, fast down-signal.** A late segment is waited for a bounded time; **no traffic
  arriving on the input is a clear, fast signal** it is down — don't wait the full timeout. Per-track
  segment freshness (MON-11).
- **Track the missing data.** Every missing segment/track span is recorded (timeline / ARC-3) so
  manifests reflect it (GAP/omission), catch-up/VOD know, and monitoring/alerting sees it.
- **A completely missing track is an error condition — with a configurable policy.** At channel start,
  a configured track whose input never arrives is handled per policy: **reject (channel does not
  start)** for strict deployments, or **start degraded** on the available tracks with the missing track
  **alarmed/warned** (`channel_state = DEGRADED`, MON-11) for lenient ones. Mid-stream, a track that
  goes fully missing is 404/GAP + **alarmed** while the channel continues on its remaining tracks; only
  when **all** tracks are gone does whole-channel **filler** apply (GEN-7).

## Consequences

- OUT-1 serves 404 for a missing segment; PKG-5 emits `EXT-X-GAP`; PKG-4 `SegmentTimeline` omits/gaps
  it; DASH clients 404-and-fall-back.
- MON-11 tracks **per-track** segment freshness; missing spans are timeline events (ARC-3) and
  alarmable (MON-15).
- OPS-1 admission/startup rejects a channel with a completely-absent configured track.
- Two distinct mechanisms, not to be conflated: **structural** rendition slot-filling (ADR-0006) vs
  **transient** missing-segment GAP + client fallback (this ADR).

## Amendment (2026-10-04, #656): one clock per channel

**Decided (user, 2026-10-04).** Every track of a channel stays on the channel's one map onto the
grid, audio as well as video. A track whose input comes from another encoder, and whose clock
drifts against the anchoring video's, is not given a map of its own: the inputs of a channel must
share a clock, as they must share GOP and timestamp alignment. Such a track drifts against its own
arrival: its late media is completed at the deadline, its media past MaxLead is refused, and both are counted
(`docs/runbook.md`, the clock section's edges). The per-track anchor (#233) stays what it is: the
repair for a track whose *timeline* restarted, not for a clock.

## Note (2026-10-16, #1065): a leg that steps alone, and the per-rendition map

Appended, nothing above is rewritten. A ladder leg whose timestamps step while its siblings' do not
no longer re-anchors the channel when its IDR is judged first (#1100, #1105): the sibling veto counts
a sibling that placed a unit after the leg's position opener arrived, whatever the order. A ladder
that steps together still re-anchors. So the leg that stepped alone pays its own loss, as this ADR's
one-clock rule has it, and its unstepped siblings do not (their lost positions fell from 1430 to 462
on the probe, and a lone +100 ms step costs 495 positions in total against 867 on base). The user
accepted the cost, which falls on ladders whose legs are stamped independently on a millisecond clock
(one RTMP publish per rung): 83,016 positions lost against 72,267 on the W probe, because a leg's
IDR stamped 1 ms early is now vetoed rather than re-anchored through the order bug (#1106, open).

A per-rendition map for a video leg that steps alone (#1107, the #233 per-track anchor that only
audio gets) is not built. It would cut a lone step's loss from 495 to 9 positions, but could not
refuse a rung whose pictures and timestamps move together while arrival does not, and would serve it
40 to 480 ms off its siblings. Lip-sync comes first: the 2026-10-04 amendment above stands, and a map
may never leave a rendition more than 20 ms off the audio. Closed by decision D (user, 2026-10-16);
#1107's decision comment of that day says where the prototype is parked. Still open: #1104, a 50 fps leg stepping alone by
under one 25 fps frame, judged first.

## Note (2026-10-26, #1257): the lip-sync bound is max(20 ms, half a frame)

Appended, nothing above is rewritten. The cut rule (epic #1254) places a video IDR up to half a frame
off its boundary in that boundary's position, and the packager presents the position from d·N, so its
video moves by the IDR's offset against the audio (`normOf`). Half a frame is 20 ms at 25 fps and
less above it, but 20.85 ms at 23.976 fps. The bound the note above states is therefore max(20 ms,
half a frame): a departure below 25 fps only, by at most 0.85 ms. Decided as decision 28 on #1257
(user, 2026-10-26); the timing contract (#1260) states it.

## Note (2026-10-28, #1262): the reference leg alone moves the map; a leg outside the band is missing data

Appended, nothing above is rewritten; it amends the note of 2026-10-16. The sibling veto that note
describes is retired: it judged a leg's step by its siblings' latest units, so its verdict read
which leg's units of one instant arrived first (#1104, #1106), and #1257's cut rule had added two
paths (a judged jump, a late IDR repeating) that re-anchored the channel from any one leg with no
sibling check at all. Decided by the user on #1262 (2026-10-28):

- **Authority.** ReferenceVideo, the first video track the channel declares (decision 31 of epic
  #1254), alone moves the channel's map, on every node and across restarts, being read from the
  declaration and never from arrival. No other leg's step, restart or departure moves it, judged
  first or last. After a fallback start the leg that anchored gives the map and no authority:
  ReferenceVideo's first IDR is placed if it opens its position and re-anchors the channel once if
  not. While ReferenceVideo is silent nothing hands over.
- **The band.** A leg other than ReferenceVideo is outside the band when its keyframe is more than
  half a frame early, or one of the leg's own frames or more late: early, the keyframe sits in the
  position before (the cut rule's); late, the frame before it heads the position. The band is
  asymmetric because the packager is: it moves a position's presentation by at most half a frame
  (decision 28), so a keyframe placed in its boundary's position from further than that presents
  before d·N and the packager refuses the position (TIME-4). Decision 2 of 2026-10-28 on PR #1449
  had put the early edge at a frame too, and so widened the cut rule for such legs; that restarted
  the channel, and the user revised it on #1262 the same day. A keyframe in a position its leg
  opened on a sync sample is a scene cut, not this. On an inherited timeline the doors already
  refuse a video segment off d·N by more than decision 4's band (`RefusedOffGrid`,
  `RefusedPDTOffGrid`).
- **Missing data.** A leg other than ReferenceVideo that was placed inside the band (one of its
  keyframes opened its position, with the leg's frame before it in the position before) and is then
  outside it for one segment duration is refused: its units counted on
  `open_origin_units_unanchorable_total` (A26), one WARN naming it as it leaves, with its offset, and
  one INFO as it returns, its positions covered by the filler, no other leg's touched. An encoder
  restarted alone, its corroborated run refused, is named by the same WARN with no offset. What
  the leg places before the keyframe that shows the departure is dropped once on the packager's
  edge: nothing before that keyframe says the leg left. Late, that is the frames it stamps past a
  boundary, at most ⌊offset / frame⌋; early, it is up to one position, as the first early keyframe
  lands in a position the leg opened on a keyframe, as a scene cut does, and the GOP after it opens
  the next position off a sync sample. Only what follows is refused, each unit in a
  position that opened off a sync sample. A leg back within the segment, or put back by
  ReferenceVideo moving the map within it, loses nothing to the hold, and ReferenceVideo moving the
  map by less (its own jitter re-anchors it now and then, #1101) neither shows nor hides a
  departure: a leg whose timeline goes on is judged on the new map against where its own last unit
  sits on it. A cadence that does not divide d is still the channel's permanent defect (decision
  2), and so is a rendition whose keyframes miss the grid from its first segment (PKG-6's phase
  check; decision 1 of 2026-10-28 on PR #1449): it was never placed inside the band, and the band
  does not judge it.

Measured on the stage, head against base (13488d4a), positions lost being those over the channel's
video span with no unit of the leg or a first unit that is not a sync sample: PR #1105's W probe,
6,880 rows a shape. Legs stamped on their own millisecond clocks: positions lost 17,725 to 15,328,
ReferenceVideo's 8,888 to 4,604 and its sibling's 8,837 to 10,724, Intervals 149,033 to 108,222,
and no row whose Interval count depends on arrival order (2,116 pairs at base). Legs on one clock:
lost 9,292 to 9,293, ReferenceVideo's 4,646 to 4,604 and its sibling's 4,646 to 4,689, Intervals
108,176 to 108,222. No row places a keyframe where the packager cannot open its position (the
TIME-4 condition), at base or here. The sibling's loss is what only ReferenceVideo moving the map
costs: a sibling more than half a frame early on that map is refused, where base let the sibling
move it. Legs stepping together (#1086) lose 120 to 120. #1107's lone +100 ms step, over each
stepped leg's six rows (three arrival lags, both orders), costs a leg other than the reference 324
positions against 342 at base, and costs the reference's two siblings 648, where base lost 342:
ReferenceVideo stepping alone now moves the map, and the siblings it leaves 100 ms early are
refused. A −30 ms step costs a leg other than the reference 324, as at base, now refused rather
than lost to the packager, and costs ReferenceVideo 6 (324), its siblings 30 ms late still opening
their positions.

Recorded as measured alternatives, not built: a hand-over to the next declared leg after one silent
segment of ReferenceVideo (it reads absence on each node's own clock, so two nodes, or a node and
its restart, would choose differently; its gain is about one position); a one-sibling-frame deferral
(b) and the current-cell veto (d) of the 2026-10-16 note. Lost positions still differ by arrival
order around a ReferenceVideo re-anchor, always on a sibling, never on ReferenceVideo: on the W
probe, 2,407 of 3,440 independent-clock pairs by up to seven positions a row, and 165 of 3,440
one-clock pairs by up to four positions or by their refused count alone (none at base). A
sibling's unit of that instant arriving before the reference's IDR is placed on the map it is
leaving. The deferral is what would close it. A leg whose keyframes sit within its jitter of the
band's edge (half a frame early, one of its frames late) leaves and returns every few segments, one
WARN and one INFO each time (on 40 ms frames at ±1 ms: 1 to 6 pairs in 58 segments at 20 and
21 ms early, 3 to 12 at 39 and 40 ms late), and between its departures loses the positions its
out-of-band keyframes open off a sync sample to the packager, since one such keyframe alone is not
a departure. No hysteresis is built (N5 of 2026-10-28 on #1262).

## Note (2026-10-28, #1263): audio leading its video keeps a map of its own (#1109 accepted)

Appended, nothing above is rewritten. At start, and after every re-anchor (which clears each
track's last unit and Interval offset), an audio track has placed nothing on the anchor in force, so
`anomalous` has no step to read and judges its first unit on that anchor alone. Ahead of its arrival, the margin is
DriftTolerance from the track's Interval offset, which is 0 before it places: audio the anchor maps
more than d/2 ahead of its arrival (a lead over its video of d/2 to 1.5·d, by where that anchor
snapped) is held, its run corroborates, and since audio cannot move the channel's map, #233's
per-track map is given to it. It loses about its lead of audio there and then sits that far behind
its video on the grid: a viewer hears it that much before its picture. While the lead lasts, every
re-anchor judges the audio again on where its own anchor snapped, so the offset can stay, clear or
begin there; it ends for good only at a re-anchor after the lead has gone. On #1099's gap shape with the lead
held through the run, the flagged return's re-anchor cleared the offset on 1,756 of the 4,912 rows
that had it at d = 2 s and began it on 1,128 rows that had been in sync (848 and 848 at d = 1 s).
At d = 2 s, leads of 1.5, 2 and 2.5 s, where held, lose 71, 94 and 118 AAC frames and sit 1.5, 2
and 2.5 s off, measured at 16821cd5.

Measured on the stage before anything was built (#1263's report, head against 16821cd5). Four
candidates, each limited to the first Interval: the forward half widened to one segment plus
DriftTolerance (A, and Aa for audio only), and no map without a step in the track's own timestamps,
releasing the run on the channel's map (B, and Bf for a lead only). The families were #1261's seven sweeps at d = 1 s and 2 s, PR #1447's
review families (#1439's and #1446's shapes), and four new ones: start (audio −4 to +4 s against its
video, 6,480 shapes a d), far leads (−60 to +10 s, 440; the runner stopped at a 15 s lead on every tree, base included, so
nothing past it is measured), a start lead followed by a restart or an audio-only step
(4,140), and #1099's gap shape with A/V read (16,320). Aa and Bf are 0 worse on every existing family
and on the start and far families, and fix every start lead they cover. No candidate is 0 worse on
every probe: after the first break the leading audio has placed nothing on the new anchor, so it can
be given the same map again, and a candidate that held it in sync until then steps it back one position
there (Aa: 60 and 100 worse of 4,140 at d = 2 s and 1 s; 5 and 48 of 16,320 at the gap's return).
B places audio arriving behind its video behind its arrival (1,090 and 2,080 of 6,480 worse at
start). Dropping the first-Interval condition loses audio after every restart (after a start lead, 1,045 and 1,233 of 4,140 worse at d = 2 s, 362 and 1,076 at
d = 1 s). Carrying the lead across a break is PR #1447's mechanism, closed unmerged.

Decided by the user on #1263 (2026-10-28): the status quo, #1109 accepted as a known limit, since no
candidate met the bar of 0 worse on every probe. Aa and the break-carry question are #1465, under epic
#1461.

Added 2026-10-28 (user, on #1256): the mirror, audio arriving more than half a segment behind its
video, keeps a map of its own the same way and is accepted with #1109 (#1465 carries both directions).

## Correction (2026-10-29, #1486): what the inherited doors refuse

Appended, nothing above is rewritten. The 2026-10-28 note says that on an inherited timeline the doors
refuse a video segment off d·N "by more than decision 4's band". Neither door judges a band.
CMAF-Ingest refuses any video fragment whose boundary is not on d·N once rescaled to the delivered
ticks, which floor, so only less than one delivered tick past N·d counts as on it (`RefusedOffGrid`,
`internal/ingest/cmafingest.go:2192-2196`). HLS pull refuses a video segment whose PDT is further
from a whole d than R, the PDT text's printed resolution plus one tick (`RefusedPDTOffGrid`,
`internal/ingest/hlspull.go:1551-1557`; #1249, #1314). Decision 4's alignment on these anchors, twice
the NTP error between two encoders, is what those refusals leave: disagreement inside them is not
measured, as the user guide's section 5 says. Lines are at `8e2059b0`.

## Note (2026-11-16, #1465): audio leading its video at start is placed on the channel's map (Aa)

Appended, nothing above is rewritten. Built: candidate Aa of the 2026-10-28 note. Until any track
is re-anchored (the channel's map replaced, or any one track re-mapped), an audio track that has
placed nothing on the channel's map is judged ahead of its arrival with a margin of d plus
DriftTolerance, not DriftTolerance (`anomalous`). Audio up to 1.5·d ahead of its video at start is
placed on the channel's map, on its picture, and waits its lead out in the pacer; none of it is lost
at start. Audio more than 1.5·d ahead at start, more than d/2 ahead after a re-anchor, or more than
d/2 behind its video (the mirror, unchanged) keeps a map of its own as the 2026-10-28 note says, and
#1109 stays accepted for those. Decided by the user on #1465 (2026-11-12): take Aa.

Measured on the stage, head against `24254f8b` (#1959's fix in), on the 2026-10-28 note's families
at d = 1 s and 2 s. 0 worse on start, far, tail, r2, gap, p1099, split and wide, and on PR #1447's
review families at d = 2 s; better on 1,420 and 800 of 6,480 start shapes (d = 2 s and
1 s), with nothing lost at start up to a lead of 1.5·d. Worse on three:

- A start lead then a restart (4,140 shapes): 693 worse at d = 2 s, 260 at d = 1 s. The audio
  waiting its lead out in the pacer is discarded when the video's restart breaks the anchor without
  a judged jump (`breakAnchor` discards the pacer, #645): up to its lead of audio, lost at the
  break instead of at start. The break's carried skew (#1844) is read at the first break only, so a
  second break discards again and gives the audio a map of its own, as at base. Over the 692 rows
  where audio after the break fell at d = 2 s, 54,348 fewer units are placed after it and 32,822
  fewer in all (d = 1 s: 260 rows, 1,392 and 464); A/V at the end moved on 453 rows (900 at
  d = 1 s), all closer. The 693rd row (`restartM2s`, tail 6, lead 1,900 ms, phase 1,400 ms) loses
  five units before the break, its A/V unchanged: 1,664 to 1,659 audio units placed, 942 after the
  break and -1,900 ms at the end on both trees. On the row traced, base lost the lead at start and
  none at the break, since its audio already had a map of its own. Carrying paced audio across a
  break that was not judged is the break-carry question, open as #2067.
- #1099's gap shape with A/V read (16,320): 1 worse at d = 2 s, 0 at d = 1 s: one more position
  goes back at the gap's return, while 28 more audio units are placed and A/V at start is 0, from
  1.7 s.
- Three renditions restarting (r3, 46,080): 150 worse at d = 2 s and 720 at d = 1 s, judged on
  units dropped summed per track. Audio arriving before the first video anchor, once held on a map
  of its own, is now dropped at the stage's edge: one or two units on a row. In all, 101,464 and
  701,068 more units are placed.

The 2026-10-28 note's counts for Aa (60 and 100 of 4,140; 5 and 48 of 16,320) were measured at
`16821cd5`, before #1844 and #1959.

Merged with this cost by the user's decision on #1465 (2026-11-16, comment 6906771770); carrying
paced audio across an unjudged break is fixed separately on #2067.

## Note (2026-11-16, #2042): a reference restarting alone leaves its siblings off Configuration 2, as intended

Appended, nothing above is rewritten; it restates the 2026-10-28 note (#1262) for one shape and
changes no behaviour. Decided by the lead on #2042 (2026-11-15, accepted on the wave H triage
recommendation; shown to the user at close).

When ReferenceVideo restarts alone, its PTS returning to zero and its SPS moving while the other
legs' PTS run on, only the reference moves the map and Configuration 2 opens on its epoch. A sibling
that did not restart sits ahead of the new map by the time elapsed before the restart. Its
corroborated run cannot move the map, so it is held; once the run has outgrown the evidence
buffer's bound (256 units, `defaultMaxSuspect`, about 10 s at 25 fps) it is refused and the leg is
missing data: its units are counted on `open_origin_units_unanchorable_total` (A26) and one WARN names
it with the reference. It places nothing under Configuration 2 until its own keyframes open their
positions again. A per-rendition map for such a leg
(#1107's parked prototype) is not built: it would reverse #1262 for this shape and change the common
path's output. One mux restarts every leg together, which is the shape
`TestASingleLadderLegChangingAloneStillReconfigures` pins (#2021); this one needs a separate encoder
per leg.

`TestALadderReferenceRestartingAloneLeavesItsSiblingsOffConfigurationTwo` pins it on a 400-frame
three-leg ladder: v720 and v540 hold no Configuration-2 segment, A26 counts their units and no
other track's, and the log names each once. A feed that ends within 256 units of the restart ends
before the refusal: `flush` conceals the siblings' held run onto Configuration 2, uncounted on A26
and unnamed. That is not pinned here; it is #2090.

## Correction (2026-11-16, #2038): the opener bound enforces TIME-1, not TIME-4

Appended, nothing above is rewritten. The 2026-10-28 note says that a keyframe presenting before d·N
makes the packager refuse the position "(TIME-4)". That refusal is the opener bound, and it enforces
TIME-1 (segment N covers presentation time [d·N, d·(N+1))). TIME-4 is the audio/video alignment policy.

## Correction (2026-11-18, #2090): a feed that ends under the bound refuses the held run, it does not conceal it

Appended, nothing above is rewritten. The 2026-11-16 note (#2042) ends by saying that a feed ending
within 256 units of a reference's lone restart has `flush` conceal the siblings' held run onto
Configuration 2, uncounted on A26 and unnamed, and that this is #2090. #2112 closed #2090 and makes
that sentence untrue: `flush` now calls `refuseHeld` for a run already judged refused, as the evidence
buffer's bound would have. The run is dropped, its units are counted on
`open_origin_units_unanchorable_total` (A26), and the one leaveBand WARN names the leg with the
reference. Configuration 2 holds none of its segments, the same as when the feed runs past the bound.
A run not judged refused when the input closes, one still being judged (which never corroborated)
among them, is concealed as before.
`TestALadderReferenceRestartingAloneUnderTheBoundIsRefusedWhenTheInputEnds` pins it on the same
ladder with the input ending 75 units after the restart: v720 and v540 each refuse those 75 units,
hold no Configuration-2 segment, and are named once. No behaviour changes with this note.

## Note (2026-11-18, #2188): the measurements of the 2026-11-16 note on #1465 are held in a record

Appended, nothing above is rewritten; it changes no decision and no behaviour. The 2026-11-16 note on
#1465 states what was decided and built. The measured block in it (the families measured on the stage
at d = 1 s and 2 s, and the three that are worse) is evidence, and `docs/README.md` §3 sends evidence
to a record. `docs/internal/archive/wave-h-timing-measurements-2026-11-18.md` holds that block's
figures as that note gave them, with the costs of audio following its video's step that
`docs/timing/predicates.md` and the user guide carried and now cite it for. The ADR's figures stay as
written, since an ADR is not rewritten; cite the record for their size.
