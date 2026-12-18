# The timing stage's state invariants

Nineteen statements about the state of `internal/timing/stage.go` that hold after every unit the
stage forwards, in five groups. Specified 2026-11-05 (the verification discussion of that day, read
at `0d2b6bdb`); the checker that judges them, `violated()` in `internal/timing/invariants.go`, landed
with the timing-invariants epic of milestone #5 (#1683), and its `invariantIDs` lists the IDs here in
this order. No test reads this document: a new or renamed ID is edited here by hand.

**IDs.** A1–E2 are stable: never renumbered, additions appended, a withdrawn invariant keeps its row.
A fix that turns a *different* invariant red is `measured-not-passed`, not merged (`verification.md`
§5). Where an invariant restates a decision, the row says so: it is proved by the checker, not by
reading.

**The option vector.** The predicates are parameterised by the stage's options — source timescale,
anchor source (arrival time or an inherited timeline), the declared frame rate, pacing to arrival —
so one checker serves every door: TS, RTP and SRT at 90 kHz on arrival time; Enhanced RTMP at 1000;
CMAF-Ingest on arrival time and on tfdt; hls-pull on PDT; a ladder from two encoders.

**What it does not reach.** The hub's ledger after the stage (its own conservation test,
`internal/hub/ledger_test.go`) and the doors before it.

## A. The channel's map

| ID | Invariant | Reads | Encodes |
|---|---|---|---|
| A1 | `anchored ⇒ built`: the grid is whole frames per d and the rate is in `broadcastRates` or declared | `anchored`, the grid, the rate | TIME-1, TIME-9; #1467's class (a locked rate that is no broadcast rate) |
| A2 | between Boundaries `anchor` never changes | `anchor` | law 2 on state; #1482 |
| A3 | `waiting ⇒ !anchored`, and `firstIDR` indexes a video IDR in `held` | the start wait | C16; #1416 |
| A4 | `anchorTrack == reference` on an anchored arrival-time stage, unless the reference never came within the wait | `anchorTrack`, `ReferenceVideo` | decision O1; #1416 |
| A5 | `reanchored ⇒` an Interval Boundary was emitted; judged only until the first re-anchor's Boundary, since the watch counts every Boundary from its start and never resets, and A2 judges the anchor after that | the re-anchor flag, the emitted Boundaries | law 2; #1772 |

## B. Per-track placement

| ID | Invariant | Reads | Encodes |
|---|---|---|---|
| B1 | `lastPlaced[t]` is the DTS of the last unit emitted on t, unwrapped, and the decode times in `placed[t]` are strictly increasing (its bound WARN still names it placedDTS) | the placement records | monotonic positions |
| B2 | `lastPlaced` is cleared only in `breakAnchor`, and then `abandoned` holds it unless splice or misplaced; a track with neither is reachable only before its first placement | `breakAnchor`, `abandoned` | a decision: #1458 is fixed only if it is #1459's cause |
| B3 | `boundaryOwed[t]` set ⇒ nothing emitted on t since the move; cleared ⇒ the first unit carried the Boundary | `boundaryOwed` | law 2 on state; #1482 |
| B4 | `inFlight[t] ⇒ abandonedAnchor` is set and the placements lie below the new boundary, read on the track's own map (the channel's, or its map of its own); below a stepped IDR's lattice boundary, on its carrier alone | `inFlight`, `abandonedAnchor`, `trackAnchors`, `continuation` | the judged-jump path, a misplaced IDR's re-anchor over a held run (#2106), and a stepped IDR concealed as its continuation (#2149) |
| B5 | `suspect[t].held` is in arrival order, DTS at least `lastPlaced[t]` unless refused, and its length at most `suspectBound(t)` | the suspect hold | C4's margin; #1459 |
| B6 | a track is in at most one of suspect, judging, inFlight | the three holds | — |

## C. Overrides and the band

| ID | Invariant | Reads | Encodes |
|---|---|---|---|
| C1 | `trackAnchors` keys are audio only | `trackAnchors`; its one writer `reanchorTrack` | decision O1 (proved by the checker, not by grep) |
| C2 | `trackAnchors[t].At − anchor.At` is within lip-sync unless `abandoned[t]` | the override and the anchor | law 5 on state; #1470 |
| C3 | `bands` keys are video legs other than the reference, and a leg outside for one segment is counted on `open_origin_units_unanchorable_total` | `bands`, the counter | C4; #1451, #1459 |
| C4 | on an inherited timeline `judging`, `baseline`, `lastIDR`, `bands` and `noise` are empty | the arrival-time state | `timing/predicates.md` §2 |

## D. Conservation

| ID | Invariant | Reads | Encodes |
|---|---|---|---|
| D1 | units in = emitted + still held (`held` + Σ suspect + Σ judging + Σ paced + `unsent`) + counted on a named edge | every holding field, the discard edges | the hub ledger's method, brought inward |
| D2 | `flush` and `abandon` leave every holding field empty and the difference counted | the end-of-run paths | — |

D lands after the production switch, because D1 needs the stage's edge counts collected where they
are read today only by the channel's metrics.

## E. Output against state

| ID | Invariant | Reads | Encodes |
|---|---|---|---|
| E1 | positions are non-decreasing per track within an Interval | the emitted positions | monotonic |
| E2 | an emitted unit's Interval is the anchor in force's | the emitted unit, `anchor` | law 2 |

## How a violation shows

In tests: a runner calls `violated()` after every `forward` on every named shape and the oracle's
draw, and fails with the shape, the unit index and the invariant; an invariant red at HEAD on a
shape is an expected-red entry tied to an issue, beside the oracle's. In production, behind
`node.timingInvariants` (on in every live lane and trial, off in release): one WARN per invariant
per Interval and `open_origin_timing_invariant_violations_total{channel,invariant}`; nothing else
changes. The teardown sweep holds the counter at zero with no declarations, since invariants hold
across re-anchors; the field trial's tenth check reads it. *(All of this: the timing-invariants
epic.)*
