# The timing input contract, as predicates on a stream

The contract `user-guide.md` states in prose ("Input requirements"), restated as predicates a test
can apply to one stream: what the stream may do, what the node does inside the predicate, what it
does outside. Living document; draft of 2026-11-05 from the timing study of that day, read at
`0d2b6bdb`.

**IDs.** C1–C16 are stable: never renumbered, additions appended, a withdrawn predicate keeps its
row with a "withdrawn" line. Issues, named shapes and the map records cite them. **Held by**: the
IDs in `internal/testsupport/timingshapes/contract.go`, and a gather test that every predicate has a
named shape and every shape cites a predicate *(timing-invariants epic #1683, milestone #5)*.

**Open defects.** A row states what the node does at HEAD and names the open issue that departs
from it; the task that fixes the issue edits the row, as it edits the user guide's open-limits
bullet. `verification.md` §6 says how a limit differs from a defect.

The thresholds the rows use are in §1.1; the one-clock rule behind C4–C6 and C11 is decision O1
(2026-10-28, `adr/0012-missing-data-and-multi-input.md`): only `ReferenceVideo` moves the channel's
map, on every node, across restarts, never by arrival order; everything else is judged against its
map or gets a per-track override (audio only).

## 1. Arrival-time anchors (TS over UDP, RTP, SRT; Enhanced RTMP; CMAF-Ingest without tfdt)

| ID | Name | Predicate on the stream | Inside: the node | Outside: the node | Source | Open |
|---|---|---|---|---|---|---|
| C1 | Jitter | a keyframe's offset from its lattice slot is at most half a frame, and the frame after it is back on the lattice | absorbed: the keyframe opens its boundary's position, no Interval, nothing lost | more than half a frame is a step (C3); at most half a frame that *lasts* into the next frame is a jump: a new Interval on that keyframe, the map moved by at most half a frame | TIME-8; decisions 10–13, 28 of the timing-contract epic | #1624 (a held keyframe judged by a unit not on its timeline) |
| C2 | Millisecond stamps | the clock quantum is 1 ms (FLV; RTMP remuxed to TS: every PTS a multiple of 90 ticks) | inside C1 (half a frame is at least 8.3 ms at 60 fps) | — | the user guide's millisecond row | — |
| C3 | Step on the reference | a reference frame more than half a frame off the lattice, early or late, that lasts | an Interval opens on its keyframe; a step under one frame loses at most one position (#1384), a frame or more up to two video segments and one of audio (#1156). A stepped IDR off its track's IDR lattice whose snap lands behind media already placed is concealed on the map in force as its continuation, and the map moves at the next lattice IDR by under half a frame, nothing lost (#2149, as #1470's lattice variant); telling it from a restart waits for the next position's first unit, up to one position on a steady replay or a pause and to the stall's end on a stall inside the wait, release minus arrival the stall plus up to about one position (1.79 s of video measured; #2149, 2026-11-18), and a restart keeps its cost (#271) | any size is inside; the cost is the bound | TIME-8; ADR-0008 | #1472 (an early sub-frame step on a millisecond clock loses two) |
| C4 | The band (every rendition but the reference) | each keyframe's offset against the reference's map: not more than half a frame early, less than one of the leg's own frames late | the keyframe opens its position; no Interval on the leg; no WARN | placed inside and then outside for one segment: refused as missing data, counted on `fluxpackr_units_unanchorable_total` (A26), one WARN, positions filled, DEGRADED; back on the first keyframe that opens its position. Never placed inside (the phase wrong from segment 1): PKG-6's permanent defect, not the band's. A leg with nothing placed is judged on the anchor alone with an asymmetric margin: d + DriftTolerance behind, DriftTolerance ahead | #1262 (2026-10-28); ADR-0012 | #1451, #1458, #1459 (the margin), #1482 |
| C5 | Encoder restart, DTS back | a unit decoding before the last one its track placed, or a step past the drift tolerance, corroborated over eight units | reference: re-anchor, new Interval. Sibling: refused (C4's WARN) until its keyframes open positions again. Audio alone: a map of its own (#233), bounded by lip-sync | — | ADR-0002; DEMUX-10; `canBreakAnchor` | — |
| C6 | Late return | the same timeline back on a new transport session, later than the drift tolerance against the map | re-anchored into a new Interval on its IDR (#253) | a stall within one session is not this: placed on the anchor it left, late | `CONTEXT.md` "Late return"; ADR-0008 | — |
| C7 | Legal gap | frames never sent; the next frame sits on the lattice | a gap, never a step, never a re-anchor; long enough, a filler span | — | DEMUX-10; decision 19 | — |
| C8 | Clock drift | PTS rate against NTP arrival, in ppm | not corrected at any rate; `fluxpackr_ingest_clock_skew_seconds` (A16). Fast: re-anchored at the lead cap, skipping about 30 s (#1045). Slow: tails lost past the deadline grace | the guide names ±30 ppm as the expectation; the node refuses nothing by ppm | ADR-0008 (2026-10-12) | — |
| C9 | Frame rate | the declared `frameRate` against the inter-frame DTS step | declared: the declaration is the rate; a contradicting stream is logged once. Undeclared: locked from the first two agreeing exact steps naming a broadcast rate, else after sixty steps by a fit of ±1 source tick per step, else the last step's rate | "rate off the declared one: accepted; an Interval per keyframe" (TIME-5) | TIME-3, TIME-5; `observeRate`, `fitBroadcastRate` | #1467 (the last-step fallback locks a wrong rate on a millisecond clock; over TS the channel never goes on air) |
| C10 | Keyframe interval | the GOP in time divides d, measured once two consecutive IDR intervals agree | — | the channel fails with both numbers (A14); a transport break restarts the measurement | TIME-9; #1258 | #1640 (the refusal has no counter reason) |
| C11 | Audio with its video | audio and video of one input share one timestamp alignment: neither steps while the other does not | one map for both; lip-sync at most max(20 ms, half a frame) (law 5) | audio stepped apart from its video is outside (ADR-0012); video stepped without its audio and placed on the map in force with no break, mid-GOP after a stall or back within the drift tolerance, takes its audio with it after the audio's debounce, as at a break (#2103, #2134, #2136), audio lost for the same stretch as its video counting as continued when its hole less its arrival's pause is within half the video's step of none (#2142, #2152), that step the owed step's lag where a step owed on the map in force is checked, the break's decode-time step at a break, the concealed run's own (its last placed unit plus one step less the run's head) where its video's return after the run is checked, and the break's step as its video's own arrival shows it once the follow is set: arrival jitter and a PES of frames under one arrival stay within it, and audio that returned as late as its video stepped with it, dropping about the step of audio on a step back (#2141), on the packager edge, with at most one `packager: refusing a unit for a position already settled` WARN per audio track for the break, when the follow reaches back into a settled position (accepted, #2146: on the GOP lattice 46, 42 or 23 audio units on a step of −1.0, −0.9 or −0.5 s); forward within the drift tolerance, it takes its audio at its next IDR, the audio the step behind until then (#2138), or at the video's break when its stall ends after that IDR (#2142), the stall's late audio dropped at the stage (accepted as #2138's cost, 2026-11-17: up to 89 audio units on a 3 s stall at +0.5 s and 136 at +1.0 s); across a lost gap of 9.5 s it follows at the break and steps back with the video at its next lattice IDR, the packager dropping 27 or 28 audio units there and none lost net (accepted as #2141's cost, 2026-11-17), and a follow still inside its debounce at a break is carried across it (#2150, as #2140's decision, 2026-11-17): on a step back of −0.233 to −0.9 s mid-GOP on the lattice before that gap the packager drops 87 to 93 audio units where it dropped 51 to 82 with the audio the step off, and after a step forward of 1.5 s on the lattice and a stall of 1 to 4 s the stage drops 33 to 95 audio units (2,601 on 42 rows, against 2,377 with the audio up to 1.7 s off); video restarted or stepped at an IDR off its lattice without its audio, then a lost gap, moves 4 or 5 of the audio units the break leaves behind from the stage's re-anchor edge to the packager edge, none lost net (accepted as #2141's was, #2149, 2026-11-17: 126 restart and 126 stepped-IDR rows of the sweep); a restart whose stepped IDR waits for the next position (C3) places what it placed without the wait, released up to one position later on a steady replay or a pause (accepted, #2149, 2026-11-17: video 280 ms to 1.8 s and audio 149 ms to 1.5 s on a 100 ms restart 200 ms into a position), and with a stall inside the wait at the stall's end, release minus arrival the stall plus up to 1.79 s of video and 1.49 s of audio against 0.28 s and 0.15 s on the same rows without the wait, with up to 115 more units past their deadline, on 2 to 5 of 64 to 70 rows at 3.5 s, 13 or 14 at 10 s and 13 of 64 at 30 s (accepted, #2149, 2026-11-18), and with the input lost inside the wait held until the next arrival or the input's close, 8 or 23 units lost 300 or 900 ms into it released the gap plus that much after arrival (up to 10.9 s), all late at a 10 s gap, against 0.28 s (accepted, #2149, 2026-11-18) | ADR-0012 | #1470 (both stepped back: the audio re-mapped a position early); #2163 and #2161 (accepted, user 2026-11-18, both found by synthetic test sweeps only and not seen on a real feed, the #2138 sweep of 16,200 rows): #2163, video stepping on the GOP lattice without its audio, then a skip, leaves the audio off its video after the return, 98 rows at a jump of +1.5 s and 14 at −10 s; #2161, video stepped back by −0.233, −0.5 or −0.9 s mid-GOP on the lattice, then 9.5 s with no arrival, placed 2.60 s behind its arrival (2.76 s with 4 frames of reorder) when the feed returns on a position boundary, past the snap's bound of a segment (C3), and a segment more than the 0.60 or 0.76 s of every neighbouring row, 24 rows |
| C12 | Audio lead or lag | audio more than d/2 behind its video on the map, more than d + d/2 ahead of it before any track is re-anchored, or more than d/2 ahead of it after | ahead by less at start: placed on the channel's map, on its picture; a re-anchor while it waits its lead out in the pacer loses up to its lead of it (#1465) | a map of its own, about its lead lost, that far off its picture until a re-anchor after the lead is gone; accepted | ADR-0012 notes (2026-10-28, 2026-11-16); #1109, #1465 | accepted; #2067 (the re-anchor's loss) |
| C13 | PTS against DTS | a unit's PTS more than d from its DTS | — | implausible: refused (#727) | ADR-0008 | #1625 (no reordered video in the cut-rule rows) |
| C14 | Plausibility | a single unit's map more than 60 s from its own arrival | — | refused outright, before corroboration | `defaultPlausibilityTolerance` | — |
| C15 | Epoch | none required: the first keyframe's NTP arrival places it | — | — | TIME-8 | — |
| C16 | The start (ladder) | the reference's first IDR arrives within min(d, 256 held units) of the first video IDR of any leg | the reference anchors; the earlier leg's own-IDR units are kept | the first leg anchors; the reference's IDR is placed if it opens its position, else re-anchors once | #1390 (2026-10-27) | #1416 (the count half ends the wait at about 2.6 s on a paced 25 fps ladder) |

### 1.1 Thresholds behind the rows (ADR-0008, 2026-10-28)

| Threshold | Value | Decides |
|---|---|---|
| cut rule | half a frame at the grid's rate, a tie inside | C1, C3, C4's early edge, misplaced-IDR judging |
| frames judged after a keyframe | 1 | C1 jump against jitter |
| drift tolerance | d/2 | C5's step arm, C6, C12 (d plus it ahead at start), C4's margin |
| debounce | 8 units | C5 corroboration |
| evidence buffer | 256 units a track | how long a run can be held (A26 reads it) |
| plausibility clamp | 60 s | C14 |
| lead cap | 30 s | C8 fast clock |
| band | half a frame early, one own frame late, for one segment | C4 |
| reference wait | min(d, 256 held units) | C16 |
| lip-sync | max(20 ms, half a frame) | C11, law 5 |

## 2. Inherited timelines (`cmaf-ingest-tfdt`, `hls-program-date-time`)

| Clause | Predicate | Node |
|---|---|---|
| timestamps are the positions | the encoder's tfdt or PDT, on the Unix epoch | never judged for jitter, steps or gaps (ING-14); drift never corrected; the skew gauge reads delivery latency |
| segment boundary | a video segment's tfdt on d·N (less than one delivered tick past N·d counts as on it) | else refused `off-grid` or `pdt-off-grid` |
| epoch | tfdt or PDT on the Unix epoch | else refused `tfdt-not-wallclock` or `pdt-missing` |
| PDT anchor | each segment placed by its own PDT within the printed resolution of a whole d | no state places a segment; a PDT step against decode times is told, moves nothing (#1314) |

A ladder from several encoders agrees here as closely as their NTP. The A/V drift gauge reads fetch
phase on these doors, not placement (#1672).

## 3. Accepted limits inside the contract

- A jittered leg at another frame rate than the grid's can lock its GOP a millisecond off and stop the channel (#1393).
- Audio re-mapped after an encoder restart can miss the lip-sync bound until the next re-anchor (#1446).
- Audio more than d/2 behind its video, more than d + d/2 ahead of it at start, or more than d/2 ahead after a re-anchor: a map of its own, that far off its picture (C12, #1109). Ahead by less at start, a re-anchor while it waits its lead out loses up to its lead of it (#1465, #2067).
- Two nodes write identical bytes from one encoder; from several encoders only on the reference rendition.
- A step under one frame costs at most one position; a frame or more, up to two video segments and one of audio.
- A fast clock skips about 30 s at the lead cap (#1045); a slow one loses tails past the deadline grace.
- An audio override drifts by its clock's drift since the anchor, until the next re-anchor (#653).
- Listed in the user guide as limits "for now", open in milestone #5: #1458, #1459, #1416.
- A rendition's keyframe stamped early at an anchor is placed in the position the anchor opens since #1938 (#1451). What stays of #1451's class is a sibling that steps early alone mid-stream, with no anchor: 11 law-4 shapes at 100,000 draws, accepted as a limit (user, 2026-11-16) and listed in the user guide.

## 4. What the output promises (the laws), and on which inputs

| Law | Claim | Holds on |
|---|---|---|
| 1b | jitter on an IDR alone, next frame on the lattice, never re-anchors | inside the contract |
| 2 | an anchor never moves without a Boundary on each track's first emitted unit | every input |
| 3 | a non-sync frame is never published into a position whose reference IDR was not | every input |
| 5 | no track's map more than max(20 ms, half a frame) off the audio | inside, no restart |
| 6 | an anchor move is the same under every arrival order of one sibling instant | ladders, every input |
| 7 | each position's tfdt is the previous one's plus its duration, inside an Interval | every input |
| 8 | a playlist's EXTINF sum matches the media within one frame | every input |
| monotonic | positions never go backward, the stage never stops | every input |
| 1a, 4 | nothing lost inside the contract; at most one position lost per Interval | not judged at `0d2b6bdb` (#1480); judged again since #1480 |

"Every input" is the user's decision of 2026-10-29: an out-of-contract feed may lose positions, but
the output must still be well-formed. That is why #1477 and #1482 are defects although their inputs
are out.

## 5. What to measure on a stream to place it against the rows

| Measurement | Rows it decides |
|---|---|
| clock quantum (the gcd of PTS/DTS deltas) and whether stamps are truncated or rounded | C2, C9, C4 on a millisecond clock |
| `frameRate` declared or not | C9 |
| keyframe offset from the lattice, σ and max, per leg | C1, C3, C4 |
| the GOP in frames and in time against d, and whether it holds | C10 |
| one encoder or several; the legs' relative keyframe offset at start; which leg's IDR arrives first | C4, C16, #1451, #1459 |
| audio lead or lag against video on the map, at start and after each break | C11, C12 |
| DTS going backward per track, and whether tracks do it together | C5, C11, #1470 |
| session breaks and how late the timeline comes back | C6 |
| frames missing with the next on the lattice | C7 |
| PTS against NTP arrival over the run: ppm and total offset | C8 |
| arrival pacing and bursts (units held before the anchor) | C16 |
