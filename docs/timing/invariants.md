# The timing stage's state invariants

Nineteen statements about the state of `internal/timing/stage.go` that hold after every unit the
stage forwards, in five groups. The checker that judges them is `violated()` in
`internal/timing/invariants.go`, and its `invariantIDs` lists the IDs in the order used here. No
test reads this document: a new or renamed ID is edited here by hand.

**IDs.** A1–E2 are stable: never renumbered, additions appended, a withdrawn invariant keeps its
row. A fix that turns a *different* invariant red is not merged (`verification.md` §4). Where an
invariant restates a decision, the row says so: it is proved by the checker, not by reading.

**The option vector.** The predicates are parameterised by the stage's options — source timescale,
anchor source (arrival time or an inherited timeline), the declared frame rate, pacing to arrival —
so one checker serves every door: TS, RTP and SRT at 90 kHz on arrival time; Enhanced RTMP at 1000;
CMAF-Ingest on arrival time and on tfdt; hls-pull on PDT; a ladder from two encoders.

**What it does not reach.** The hub's ledger after the stage (its own conservation test,
`internal/hub/ledger_test.go`) and the doors before it.

## A. The channel's map

| ID | Invariant | Reads | Encodes |
|---|---|---|---|
| A1 | an anchor in force ⇒ `built`: the grid is whole frames per d and the rate is in `broadcastRates` or declared. Before that, no units are held without a grid once the anchoring track has run the rate window (`maxRateSteps`), unless the rate refused is a broadcast rate | `anchor`, the grid, the rate, `held` | TIME-1, TIME-9: no rate is locked that is no broadcast rate |
| A2 | between Boundaries `anchor` never changes: when it moves, a Boundary is emitted on the new anchor or owed | `anchor`, `boundaryOwed` | law 2 on state |
| A3 | `waiting ⇒ !anchored`, and `firstIDR` indexes a video IDR in `held` | the start wait | C16 |
| A4 | `anchorTrack == reference` on an anchored arrival-time stage, unless the reference never came within the wait | `anchorTrack`, `ReferenceVideo` | the one-clock rule (O1, `predicates.md`) |
| A5 | `reanchored ⇒` an Interval Boundary was emitted or is owed, or a track has a map of its own; judged only until the first re-anchor's Boundary, since the watch counts every Boundary from its start and never resets, and A2 judges the anchor after that | the re-anchor flag, the emitted Boundaries | law 2 |

## B. Per-track placement

| ID | Invariant | Reads | Encodes |
|---|---|---|---|
| B1 | `lastPlaced[t]` is the DTS of the last unit placed on t (the pacer's newest, or the last emitted), unwrapped; `placed[t]` holds at most `suspectBound(t)` decode times (the violation's text calls it placedDTS); and two units placed one after the other on one anchor never share a decode time, except a unit that opens a parameter-set epoch and a clamped stamp on the Enhanced RTMP door | the placement records, the emitted units | monotonic positions |
| B2 | `lastPlaced` is cleared only by `breakAnchor` and `reanchorTrack`. When a break replaces the anchor, `abandoned` holds the last placement, unless the break is a splice or a misplaced IDR; a track with neither has not placed yet | `lastPlaced`, `abandoned` | what a re-anchor carries of a late track |
| B3 | `boundaryOwed[t]` set ⇒ nothing emitted on t since the move; cleared ⇒ the first unit carried the Boundary | `boundaryOwed` | law 2 on state |
| B4 | `inFlight[t] ⇒ abandonedAnchor` is set and the placements lie below the new boundary, read on the track's own map (the channel's, or its map of its own); below a stepped IDR's lattice boundary, on its carrier alone | `inFlight`, `abandonedAnchor`, `trackAnchors`, `continuation` | the judged-jump path, a misplaced IDR's re-anchor over a held run, and a stepped IDR concealed as its continuation |
| B5 | `suspect[t].held` is in arrival order and its length at most `suspectBound(t)`; so is the length of `parked` against the reference's bound. A held unit may decode behind `lastPlaced[t]`: a backward unit is held for that alone | the suspect hold, `parked` | a hold is bounded |
| B6 | a track is in at most one of suspect and judging. In flight is not a hold: it names the anchor that places the track's next unit | the two holds | — |

## C. Overrides and the band

| ID | Invariant | Reads | Encodes |
|---|---|---|---|
| C1 | `trackAnchors` keys are audio only | `trackAnchors`; its one writer `reanchorTrack` | the one-clock rule (O1; proved by the checker, not by grep) |
| C2 | a new override leaves its track within lip-sync, max(20 ms, half a frame), of the offset the Interval established for it, unless `abandoned[t]` | the override, `intervalDrift` | law 5 on state |
| C3 | `bands` keys are video legs other than the reference, and a leg outside for one segment is no longer held: it has been refused, and counted on `open_origin_units_unanchorable_total` | `bands` | C4 of `predicates.md` |
| C4 | on an inherited timeline `judging`, `baseline`, `lastIDR` and `bands` are empty | the arrival-time state | `timing/predicates.md` §2 |

## D. Conservation

| ID | Invariant | Reads | Encodes |
|---|---|---|---|
| D1 | units in = emitted + still held (`held` + Σ suspect + Σ bands + Σ judging + Σ paced + `unsent` + `parked`) + counted on a named edge | every holding field, the discard edges | the hub ledger's method, brought inward |
| D2 | `flush` and `abandon` leave every holding field empty and the difference counted | the end-of-run paths | — |

## E. Output against state

| ID | Invariant | Reads | Encodes |
|---|---|---|---|
| E1 | positions are non-decreasing per track on one anchor; a unit that stepped back by more than a frame is not judged | the emitted positions | monotonic |
| E2 | an emitted unit carries an anchor that was in force for its track when it was placed: the channel's, the track's own, or the replaced one that still carries the track | the emitted unit, the anchors | law 2 |

## How a violation shows

In tests: a runner calls `violated()` after every `forward` on every named shape and on the oracle's
draw, and fails with the shape, the unit index and the invariant. An invariant known to be red on a
shape is an entry in `ExpectedRed` (`internal/testsupport/timingshapes/expected.go`), beside the
oracle's laws; there is none today.

In production, behind `node.timingInvariants` (on in every live lane, off by default): the stage
judges itself after every unit, and once more when the channel stops. Each invariant that breaks
counts on `open_origin_timing_invariant_violations_total{channel,invariant}` and logs one WARN while
one anchor is in force. Nothing else changes, and no unit is refused. At the end of every live lane
the counter must be zero, and a lane cannot declare an exception, since invariants hold across
re-anchors.
