# The timing input contract, as predicates on a stream

The contract `user-guide.md` states in prose ("Input requirements"), restated as predicates a test
can apply to one stream: what the stream may do, what the node does inside the predicate, what it
does outside. Living document.

**IDs.** C1–C16 are stable: never renumbered, additions appended, a withdrawn predicate keeps its
row with a "withdrawn" line. The named shapes and the code cite them.

**Held by.** The index `Clauses` in `internal/testsupport/timingshapes/contract.go`, and
`TestTheClauseIndexIsGathered`: every predicate has a law, a named shape, or a stated reason for
having neither, and every named shape is cited by a predicate.

**Open.** A row states what the node does today. Its last column says where the node departs from
the row, or which accepted limit applies to it. A change that closes one edits the row and the user
guide's "Known limits". `verification.md` §6 says how a limit differs from a defect.

The thresholds the rows use are in §1.1. The one-clock rule behind C4–C6 and C11 is ADR-0012's note
of 2026-10-28 (`adr/0012-missing-data-and-multi-input.md`), which code comments call decision O1:
only `ReferenceVideo` moves the channel's map, on every node, across restarts, never by arrival
order. Everything else is judged against its map or gets a per-track override (audio only).

## 1. Arrival-time anchors (TS over UDP, RTP, SRT; Enhanced RTMP; CMAF-Ingest without tfdt)

| ID | Name | Predicate on the stream | Inside: the node | Outside: the node | Source | Open |
|---|---|---|---|---|---|---|
| C1 | Jitter | a keyframe's offset from its lattice slot is at most half a frame, and the frame after it is back on the lattice | absorbed: the keyframe opens its boundary's position, no Interval, nothing lost | more than half a frame is a step (C3); at most half a frame that *lasts* into the next frame is a jump: a new Interval on that keyframe, the map moved by at most half a frame | TIME-8; ADR-0008 | — |
| C2 | Millisecond stamps | the clock quantum is 1 ms (FLV; RTMP remuxed to TS: every PTS a multiple of 90 ticks) | inside C1 (half a frame is at least 8.3 ms at 60 fps) | — | the user guide's millisecond row | — |
| C3 | Step on the reference | a reference frame more than half a frame off the lattice, early or late, that lasts | an Interval opens on its keyframe; a step under one frame loses at most one position, a frame or more up to two video segments and one of audio. A stepped IDR off its track's IDR lattice whose snap lands behind media already placed is concealed on the map in force as its continuation, and the map moves at the next lattice IDR by under half a frame, nothing lost. Telling it from a restart waits for the next position's first unit: up to one position on a steady replay or a pause, and on a stall inside the wait to the stall's end, release minus arrival the stall plus up to about one position (accepted). A restart keeps its cost | any size is inside; the cost is the bound | TIME-8; ADR-0008 | — |
| C4 | The band (every rendition but the reference) | each keyframe's offset against the reference's map: not more than half a frame early, less than one of the leg's own frames late | the keyframe opens its position; no Interval on the leg; no WARN | placed inside and then outside for one segment: refused as missing data, counted on `open_origin_units_unanchorable_total` (A26), one WARN, positions filled, DEGRADED; back on the first keyframe that opens its position. Never placed inside (the phase wrong from segment 1): PKG-6's permanent defect, not the band's. A video leg with nothing placed goes on the map in force while it sits less than the packager's grace, 2·d, behind or ahead of it (`DeadlineGraceSegments`, `internal/timing/projection.go`), and the band judges it there by its keyframes; a sibling still on the timeline the reference left is judged apart (`offItsReference`; both in `anomalous`, `internal/timing/evidence.go`). Only outside that grace is it judged on the anchor alone with the asymmetric margin, d + DriftTolerance behind, DriftTolerance ahead; at the drift tolerance of d/2 both edges lie inside the grace, so such a leg is refused (A26, the WARN) | ADR-0012 (2026-10-28) | accepted limits (`user-guide.md`, "Known limits"): a sibling that steps early alone mid-stream can lose up to 256 of its own units, 4.5–10 s; a rendition arriving later than the gap between two reference re-anchors loses its units from before the first of them that arrive after the second; a sibling the reference's step leaves outside the band returns on the new anchor with no Boundary |
| C5 | Encoder restart, DTS back | a unit decoding before the last one its track placed, or a step past the drift tolerance, corroborated over eight units | reference: re-anchor, new Interval. Sibling: refused (C4's WARN) until its keyframes open positions again. Audio alone: a map of its own, bounded by lip-sync | — | ADR-0002; DEMUX-10; `canBreakAnchor` | — |
| C6 | Late return | the same timeline back on a new transport session, later than the drift tolerance against the map | re-anchored into a new Interval on its IDR | a stall within one session is not this: placed on the anchor it left, late | `CONTEXT.md` "Late return"; ADR-0008 | — |
| C7 | Legal gap | frames never sent; the next frame sits on the lattice | a gap, never a step, never a re-anchor; long enough, a filler span | — | DEMUX-10 | — |
| C8 | Clock drift | PTS rate against NTP arrival, in ppm | not corrected at any rate; `open_origin_ingest_clock_skew_seconds` (A16). Fast: re-anchored at the lead cap, skipping about 30 s. Slow: tails lost past the deadline grace | the guide names ±30 ppm as the expectation; the node refuses nothing by ppm | ADR-0008 (2026-10-12) | — |
| C9 | Frame rate | the declared `frameRate` against the inter-frame DTS step | declared: the declaration is the rate; a contradicting stream is logged once. Undeclared: locked from the first two agreeing exact steps naming a broadcast rate, else after sixty steps by a fit of ±1 source tick per step, else the last step's rate | "rate off the declared one: accepted; an Interval per keyframe" (TIME-5) | TIME-3, TIME-5; `observeRate`, `fitBroadcastRate` | — |
| C10 | Keyframe interval | the GOP in time divides d, measured once two consecutive IDR intervals agree | — | the channel fails with both numbers (A14); a transport break restarts the measurement | TIME-9 | — |
| C11 | Audio with its video | audio and video of one input share one timestamp alignment: neither steps while the other does not | one map for both; lip-sync at most max(20 ms, half a frame) (law 5) | audio stepped apart from its video is outside (ADR-0012). Video stepped without its audio and placed on the map in force with no break (mid-GOP after a stall, or back within the drift tolerance) takes its audio with it after the audio's debounce, as at a break. Audio lost for the same stretch as its video counts as continued when the skip in its timeline, less its arrival's pause, is within half the video's step of none (the step is under the table). On a step back the audio the follow overlaps is dropped on the packager edge, with at most one `packager: refusing a unit for a position already settled` WARN per audio track for the break when the follow reaches back into a settled position (accepted). Forward within the drift tolerance, the video takes its audio at its next IDR, the audio the step behind until then, or at the video's break when its stall ends after that IDR, the stall's late audio dropped at the stage (accepted). A follow still inside its debounce at a break is carried across it. Video restarted or stepped at an IDR off its lattice without its audio, then a lost gap, moves a few of the audio units the break leaves behind from the stage's re-anchor edge to the packager edge, none lost net (accepted). A restart whose stepped IDR waits for the next position (C3) holds its audio for the same wait, released up to one position later, at the stall's end with a stall inside it, and at the next arrival or the input's close with the input lost inside it (accepted) | ADR-0012 | accepted limits, both found by synthetic test sweeps only and not seen on a real feed: video stepping on the GOP lattice without its audio, then a skip, leaves the audio off its video after the return; video stepped back mid-GOP on the lattice, then a long gap with no arrival, is placed behind its arrival when the feed returns on a position boundary, past the snap's bound of a segment (C3) |
| C12 | Audio lead or lag | audio more than d/2 behind its video on the map, more than d + d/2 ahead of it before any track is re-anchored, or more than d/2 ahead of it after | ahead by less at start: placed on the channel's map, on its picture; a re-anchor while it waits its lead out in the pacer loses up to its lead of it | a map of its own, about its lead lost, that far off its picture until a re-anchor after the lead is gone; accepted | ADR-0012 notes (2026-10-28, 2026-11-16) | accepted limits: the re-anchor's loss, and the offset of audio on a map of its own |
| C13 | PTS against DTS | a unit's PTS more than d from its DTS | — | implausible: refused | ADR-0008 | — |
| C14 | Plausibility | a single unit's map more than 60 s from its own arrival | — | refused outright, before corroboration | `defaultPlausibilityTolerance` | — |
| C15 | Epoch | none required: the first keyframe's NTP arrival places it | — | — | TIME-8 | — |
| C16 | The start (ladder) | the reference's first IDR arrives within the reference wait (§1.1) of the first video IDR of any leg | the reference anchors; the earlier leg's own-IDR units are kept | the first leg anchors; the reference's IDR is placed if it opens its position, else re-anchors once | ADR-0008 (2026-10-28, corrected 2026-11-11) | — |

**C11's step.** The step the continued check measures against is the owed step's lag where a step
owed on the map in force is checked; the break's decode-time step at a break; the concealed run's
own (its last placed unit plus one step less the run's head) where its video's return after the run
is checked; and the break's step as its video's own arrival shows it once the follow is set. Arrival
jitter and a PES of frames under one arrival stay within it, and audio that returned as late as its
video stepped with it, dropping about the step of audio on a step back.

### 1.1 Thresholds behind the rows (ADR-0008, 2026-10-28)

| Threshold | Value | Decides |
|---|---|---|
| cut rule | half a frame at the grid's rate, a tie inside | C1, C3, C4's early edge, misplaced-IDR judging |
| frames judged after a keyframe | 1 | C1 jump against jitter |
| drift tolerance | d/2 | C5's step arm, C6, C12 (d plus it ahead at start), C4's margin |
| debounce | 8 units | C5 corroboration |
| evidence buffer | what the track carries over two segments plus the debounce, never fewer than 256 units | how long a run can be held (A26 reads it) |
| plausibility clamp | 60 s | C14 |
| lead cap | 30 s | C8 fast clock |
| band | half a frame early, one own frame late, for one segment | C4 |
| reference wait | one segment by arrival, or until the held units leave no more room under the held-unit bound (512) than an anchor latched there needs to name its rate, whichever is first; the second is about 5.2 s for two renditions and AAC at 25 fps on a 90 kHz clock, 4.1 s for three | C16 |
| lip-sync | max(20 ms, half a frame) | C11, law 5 |

## 2. Inherited timelines (`cmaf-ingest-tfdt`, `hls-program-date-time`)

| Clause | Predicate | Node |
|---|---|---|
| timestamps are the positions | the encoder's tfdt or PDT, on the Unix epoch | never judged for jitter, steps or gaps (ING-14); drift never corrected; the skew gauge reads delivery latency |
| segment boundary | a video segment's first tfdt on d·N (less than one delivered tick past N·d counts as on it), its later fragments before d·(N+1) | else refused `off-grid` or `pdt-off-grid` |
| epoch | tfdt or PDT on the Unix epoch | else refused `tfdt-not-wallclock` or `pdt-missing` |
| PDT anchor | each segment placed by its own PDT within the printed resolution of a whole d | no state places a segment; a PDT step against decode times is told, moves nothing |

A ladder from several encoders agrees here as closely as their NTP. No A/V drift is reported on these
doors: their arrival instants are object arrivals, one per fetch or POST, so the two skews differ by
the objects' phase, not by lip-sync, and the stage reports A/V drift only off an inherited timeline
(`internal/timing/stage.go`).

## 3. Accepted limits inside the contract

- A jittered leg at another frame rate than the grid's can lock its GOP a millisecond off and stop the channel.
- Audio re-mapped after an encoder restart can miss the lip-sync bound until the next re-anchor.
- Audio more than d/2 behind its video, more than d + d/2 ahead of it at start, or more than d/2 ahead after a re-anchor: a map of its own, that far off its picture (C12). Ahead by less at start, a re-anchor while it waits its lead out loses up to its lead of it.
- Two nodes write identical bytes from one encoder; from several encoders only on the reference rendition.
- A step under one frame costs at most one position; a frame or more, up to two video segments and one of audio.
- A fast clock skips about 30 s at the lead cap; a slow one loses tails past the deadline grace.
- An audio override drifts by its clock's drift since the anchor, until the next re-anchor.
- A rendition arriving later than the gap between two reference re-anchors loses its units from
  before the first of them that arrive after the second: only the latest replaced map carries a late
  leg (`carriedBy`, `internal/timing/stage.go`).
- The start's wait for the reference's keyframe is capped by the held-unit bound, not only by a
  segment (§1.1). A reference keyframe later than that is not waited for: the channel starts on
  another rendition's and re-anchors once on the reference's.
- A rendition's keyframe stamped early at an anchor is placed in the position the anchor opens. A
  sibling that steps early alone mid-stream, with no anchor, still loses positions: 11 shapes of
  100,000 drawn break law 4 (§4).

## 4. What the output promises (the laws), and on which inputs

| Law | Claim | Holds on |
|---|---|---|
| 1b | jitter on an IDR alone, next frame on the lattice, never re-anchors | inside the contract |
| 2 | an anchor never moves without a Boundary on each track's first emitted unit | every input |
| 3 | a non-sync frame is never published into a position whose reference IDR was not | every input |
| 5 | no track's map more than max(20 ms, half a frame) off the audio | inside, no restart |
| 6 | an anchor move is the same under every arrival order of one sibling instant | ladders, every input |
| 7 | each position's tfdt is the previous one's plus its duration, inside an Interval | every input |
| 8 | a playlist's EXTINF sum matches the media within one frame | inside the contract |
| monotonic | positions never go backward, the stage never stops | every input but a step back of more than a frame, whose content is placed where its timestamps say, behind what came before |
| 1a | a feed whose frames are all within half a frame of the lattice loses no position, less the jitter a previous jump was anchored on | inside, no step and no restart |
| 4 | a re-anchor costs each track at most one position for a step under a frame, and for a step of a frame or more at most two of video and one of audio | inside the contract |

Decided 2026-10-29: an out-of-contract feed may lose positions, but the output must still be
well-formed. That is what "every input" means.

The departures the oracle has found are recorded, law by law and with their size, in `ExpectedRed`
(`internal/testsupport/timingshapes/expected.go`):

- A feed with B-frames, stepped on an arrival anchor, breaks law 8 on 1 shape of 1,000 drawn and on
  42 of 100,000. It breaks monotonic on 1 shape of 100,000 in law 5's draw and on 1 in law 6's. This
  was found by synthetic test sweeps only and is not seen on a real feed.
- A sibling that steps early alone breaks law 4 on 11 shapes of 100,000 and law 8 on 27: an accepted
  limit (C4).
- Video and audio stepped back together inside a GOP, with the audio ahead of its video by more than
  its debounce, break law 5 on one named shape: an accepted limit.
- A sibling the reference's step leaves outside the band returns without a Boundary, against law 2:
  an accepted limit (C4). No shape drawn today shows it.

## 5. What to measure on a stream to place it against the rows

| Measurement | Rows it decides |
|---|---|
| clock quantum (the gcd of PTS/DTS deltas) and whether stamps are truncated or rounded | C2, C9, C4 on a millisecond clock |
| `frameRate` declared or not | C9 |
| keyframe offset from the lattice, σ and max, per leg | C1, C3, C4 |
| the GOP in frames and in time against d, and whether it holds | C10 |
| one encoder or several; the legs' relative keyframe offset at start; which leg's IDR arrives first | C4, C16 |
| audio lead or lag against video on the map, at start and after each break | C11, C12 |
| DTS going backward per track, and whether tracks do it together | C5, C11 |
| session breaks and how late the timeline comes back | C6 |
| frames missing with the next on the lattice | C7 |
| PTS against NTP arrival over the run: ppm and total offset | C8 |
| arrival pacing and bursts (units held before the anchor) | C16 |
