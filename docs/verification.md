# How open-origin knows what it promises is true

A living guide: the principle behind every verification claim in this repository, the artefacts that
carry the timing contract's claims, what keeps each one true, and how the picture is re-run when the
system grows. Written 2026-11-05; cells marked *(timing-invariants epic)* name work
that epic #1683 of milestone #5 then landed.

**Where to start.** A reviewer reads §2 and §9. A developer deciding what a change owes reads §3
and `developer-guide.md` §4. A lead re-running the picture reads §10 and §11. An agent is sent here
by `AGENTS.md` and needs only the tables: every row names an action and where it is held.

## 1. The principle

A document nobody's test reads is a snapshot. So every claim this project makes about its behaviour
has a **home** (where it is stated) and a **gate** (what goes red when it stops being true), or it
is a dated record that says so in its name. Three habits follow:

- **Lessons live in guides, instances live in records.** A guide states a rule, its reason, the
  action it asks for and where it is held. A record states what was measured, on what commit, on
  what date, and is never edited (`internal/README.md`).
- **A claim is as strong as the judge it names.** "Passes" means nothing until the sentence says
  which law, invariant, lane or trial check would have gone red.
- **The cause stated in an issue is a premise, not a fact** (`AGENTS.md` rule 13). One read or one
  sum before acting; "did it hold" is the first line of every report.

## 2. Claims and their judges

| Kind of claim | Stated in | Judged by | Proof a PR carries | What the judge cannot see |
|---|---|---|---|---|
| A **predicate** on an input (C1–C16: what a stream may do and what the node does to it) | `timing/predicates.md`; the user guide's input table | named shapes (`internal/testsupport/timingshapes`), the unit rows that cite the predicate | a named row seen red with the fix reverted | a real sender's stamps, until a capture is replayed |
| A **law** on the output (the oracle's eight; the packager's identity laws) | `internal/timing/oracle_test.go`; `timing/predicates.md` §4 | the oracle at the default draw and at `ORACLE_SHAPES=10000`, at `100000` for an expected-red rewrite and on a wave's final base (developer-guide §6); an expected-red entry per open defect | the entry removed in the same change; counts at both draws | state that is wrong while the output still looks right |
| An **invariant** on the stage's state (A1–E2) | `timing/invariants.md` | `violated()` after every unit in the runner and, behind `node.timingInvariants`, in every live lane and trial *(timing-invariants epic)* | the `Spec:` line of the PR body: the invariant red at HEAD, green with the fix, no other invariant red | anything outside the stage: the doors before it, the hub after it |
| A **lane** claim (one real door, one real sender, minutes) | `internal/live/*_live_test.go` | `make live` from a committed copy under the machine lock; the teardown sweep (`quiet_live_test.go`) | three runs for a moved bound (rule 9); the lane's declarations seen red once (rule 12) | hours; a real encoder (the senders are fixtures) |
| A **trial** claim (one real encoder, hours) | `hack/fieldtrial/trial.py`'s checks; the record | the record's verdicts, given by a person | the record under `internal/` | a law: check 10 is the one that reads one, the invariant counter *(timing-invariants epic)* |
| An **accepted limit** (what the node is allowed to cost on an input) | the user guide's known limits; `timing/predicates.md` §3 | a named shape or an expected-red entry, and the audit's RD grade | the decision's date on the row | nothing: it is a verified statement, not a gap |

## 3. The layers, and what each cannot prove

| Layer | Proves | Cannot prove | Costs |
|---|---|---|---|
| Clauses (`REQUIREMENTS.md`, the package charters in `doc.go`) | the promise itself | — | — |
| Unit (`internal/*/*_test.go`, a scripted clock) | a mechanism step by step; every mutation proof | pacing, sockets, NTP, real feeds | seconds |
| Oracle (laws over fuzzed shapes; the bounded enumeration) | properties over a hundred thousand shapes; every arrival order | nothing of its own: laws 1a and 4 count lost positions *(timing-invariants epic)* and `FuzzInherited` fuzzes inherited timelines *(same)* | minutes |
| Checker *(timing-invariants epic)* | the stage's state consistent after every unit, in tests and on live feeds | the doors and the hub | nothing extra |
| Live (`internal/live`) | the wall clock, real doors, the packager, two-node identity | real encoders; durations past ten minutes | the better part of an hour |
| Goldens (`make golden`) | an exact-clock fixture's bytes did not move | correctness | seconds |
| Trials and rigs (`hack/fieldtrial`, `hack/viewer`) | a real encoder over a day | any law; what a viewer hears | a day |
| Audits (`internal/archive/audit/`) | the grade of every clause at one commit | anything after that commit | a day of reading |

`make check` does not run `make live`, and a green `check` has hidden a red `live` twice
(`CLAUDE.md`). The gate for a path is the tier `developer-guide.md` §4 names *(the tiers land with
the timing-invariants epic)*.

## 4. The five artefacts of the timing picture

| Artefact | Home | Held true by | Re-run when |
|---|---|---|---|
| The contract as predicates, C1–C16 | `timing/predicates.md`; prose for operators in the user guide's input table | the predicate IDs in `internal/testsupport/timingshapes/contract.go`; a gather test: every predicate has a named shape, every shape cites a predicate *(timing-invariants epic)* | a clause or a decision changes |
| The stream inventory (every feed we have fed the node, with its measured shape) | the dated map record (§10); captures in the evidence repository with a manifest *(timing-invariants epic: `hack/timingreplay` measures the shape; no path enters the tree, rule 21)* | the numbers come from the tool, not from a hand | a new sender, a new capture, an incident |
| Streams × clauses matrix | the dated map record, generated from the inventory and the predicates | the committed table equals the generated one | either input changes |
| The defect catalogue by predicate | GitHub issues, each naming its predicate; a snapshot in the dated map record | compiled at each regeneration, never maintained | each regeneration |
| The layers table (§3) and the tiers | this guide; `developer-guide.md` §4 | the coverage audit's grades (`open-origin:coverage`, with the inputs axis) | milestone close |

## 5. What a green gate means

| Rule | Why | Action | Held by |
|---|---|---|---|
| One live suite per machine | a lane beside another measures contention | run `make live` alone, from an archive copy, under the machine lock | `AGENTS.md` rule 8; `Makefile` |
| A lone red timing lane in a parallel run is contention until `LIVE_PARALLEL=1` says otherwise | wall-clock bounds move under load | re-run alone before reading it as red | rule 9 |
| A bound drawn from fewer than three runs is a sample | one run cannot tell a bound from a draw | gate a new or tightened bound three times before merge | rule 9 |
| A test is trusted only after it was seen red | a green test may assert nothing | break the fix or gate the mutation as a throwaway, show red, restore, show green, both runs in the PR body | rule 12; `hack/prbody/prbody.py` |
| A fix that turns a different invariant or law red is `measured-not-passed` | the hidden-regression class of epic #238 | not merged; the other red is a finding | the checker *(timing-invariants epic)* |
| A lane's teardown holds counters at zero unless the lane declares a reason | a counter that moved is a ticket, not a reading | declare, with the event and its bound, never `anyAmount` without a reason | `internal/live/quiet_live_test.go` |

## 6. Limits, decisions and evidence

- **A limit is recorded, not left.** The user guide's known-limits row, a named shape or an
  expected-red entry tied to the issue, the decision's date. The audit grades it RD. A limit with no
  shape is a gap wearing a decision's name.
- **A value no source decides is the user's** (rule 20): a threshold is derived from the feed or the
  grid and says from what; a change to the common path's output is shown head against base before
  it merges, whoever decided it.
- **Evidence lives where a gate can read it or a record can cite it.** Gates run from a `git archive`
  copy (rule 3). Captures and run logs live in the evidence repository; the tree holds their
  manifest, never a path to a machine (rule 21). A record cites commits by SHA and is indexed in
  `internal/README.md`, which `make doc-refs` reads.
- **A PR body is the proof's home**: the premise line, the `Spec:` line *(required from the
  timing-invariants epic on)*, the red/green pair, the lanes `lane-map.py` owed, the head-vs-base
  table when output moved. `python3 hack/prbody/prbody.py body.md` before `gh pr create`.

## 7. Roles

The **user** decides: every value no source decides, every accepted limit, every merge. The
**agent** proves: the premise line, the red/green pair, the counts at both draws. The **reviewer**
checks the evidence, not the story (`open-origin:review`'s evidence axis): is the red real, is the
lane owed, is the bound derived. A claim that skips a role is reported as owed, in the seven words
of `AGENTS.md` "Grading words".

## 8. Adding an axis

A new member of an axis is incomplete until the generated tables carry it; nothing is remembered,
the gates ask.

| When you add | The inputs axis is | The predicates are | The judge is |
|---|---|---|---|
| an ingest door | its real senders and its option vector (source timescale, anchor source, rate, pacing) | C1–C16 as they stand; §2 of `timing/predicates.md` for an inherited timeline | its vector fuzzed in the oracle; a capture of a real sender replayed; its lanes in the matrix; its ING rows graded |
| encryption on the output | the consumers: players and decryptors | the identity laws on the plaintext (3, 7, 8) | one more law: identity under the key, judged after a decrypt step; the matrix is players × clauses |
| another schedule source | the sources: XMLTV, EIT, console edits | predicates on a schedule: gaps, overlaps, edits on air, DST, foreign ids | a schedule fuzzer in the `timingshapes` mould; the programme-route laws; the lanes of the sender family |

## 9. Reading a PR body, a record, an audit

A PR body: the premise line says whether the issue's cause held; the `Spec:` line names what was
red at HEAD; the red/green pair is two commands and their output, not a sentence; the lanes named
are the ones `lane-map.py` printed for the diff; a head-vs-base table appears whenever a golden or a
series moved. A trial record: nine checks (ten from the timing-invariants epic), each with a
verdict a person gave and the sample it rests on. An audit: a state per clause (L, U, RD, RU, UT)
with its evidence line and the sender behind every L.

## 10. The cadence

| When | What runs | Who | Writes |
|---|---|---|---|
| every PR | the gather test, the generated tables, `prbody.py`, the lanes the diff owes | the agent, then the reviewer | the PR body |
| every wave close | `make live` on the epic branch from a committed copy under the lock; the sweep | the lead | the epic PR |
| every milestone close | the coverage audit with the inputs axis (`open-origin:coverage`): grades per clause, the inventory, the matrix, the catalogue snapshot | the lead | a dated map record under `internal/archive/verification/` |
| an incident | capture → replay through the stage under the door's vector → a named shape → an issue naming its predicate → a fix that removes the entry | whoever holds the capture | the issue; the next map record |

The first map is `internal/archive/verification/2026-11-05-timing-map.md`, written by hand from the
timing study of that day; every later one is generated and must reproduce its table shapes so two
dates diff.

## 11. A worked example: TIME-9

TIME-9 says the keyframe interval divides the segment. Its predicate is C10: the GOP in time,
measured once two consecutive IDR intervals agree, divides d. Inside the predicate nothing happens;
outside, the channel fails with both numbers (alert A14, `runbook.md`). The judge is the named shape
and the GOP lane (`internal/live/gop_live_test.go`, `-g 75` on d = 2 s, refused), graded L in the
audit. On 2026-11-05 a second lane, `rtmp-ratelock`, was found green for a reason unrelated to its
claim: it reads its manifests and exits about 3.3 s after the feed starts, the instant the third IDR
would let the GOP lock, so whether the channel is then refused is invisible to it. The lesson is §1's
second habit; the instance is in the first map record. The checker adds invariant A1 (an anchored
stage is built on whole frames at a known rate) so that the state, not only the lane, says so.

## 12. Not done here

No proof language: the bounded enumeration is the project's model, and a second implementation
drifts. No hand-maintained matrix. No constant tuned on one rig. No coverage by reading where a
mutation can decide. No "the lane is green so it holds".

## 13. This document among the others

| Document | Its question |
|---|---|
| `REQUIREMENTS.md` | what is promised, by ID |
| `CONTEXT.md` | the words |
| `user-guide.md` | the contract and its limits, for someone running the binary |
| `developer-guide.md` §4, §6 | which gate, which test convention |
| `adr/` | what was decided and against what |
| `internal/` | what was measured, on what commit, on what date |
| `timing/predicates.md`, `timing/invariants.md` | the timing contract's claims, by ID |
| this guide | how we know |

## 14. Glossary

| Term | Meaning |
|---|---|
| spec | the law, invariant or named shape that is red at HEAD and green with a fix; named on the PR body's `Spec:` line |
| law | a property of the output the oracle judges over fuzzed shapes |
| invariant | a property of the stage's state, judged after every unit |
| predicate | a clause of the input contract stated as a test on a stream (C1–C16) |
| named shape | one input shape with a name, carried in `timingshapes` and cited by a predicate |
| expected red | a shape the oracle expects to fail, tied to an open issue; the fix removes the entry |
| lane | one live scenario in `internal/live`, one door, one sender |
| sweep | the teardown check that holds counters and WARN lines at zero unless declared |
| declaration | a lane's stated reason for a counter to move, with its event and bound |
| golden | a fixture's exact output, diffed by `make golden` |
| trial check | one of the field trial's verdict rows, given by a person on a record |
| grade, verdict | the audit's five states per clause; the seven words a claim takes (`AGENTS.md`) |

## 15. Where this came from

Two green gates that hid a red live suite (`CLAUDE.md`), and the timing study of 2026-11-05, which
read the contract as predicates, inventoried every stream the node had been fed, crossed the two,
captured a real publisher and a ladder from two encoders, and found two escapes no lane or law was
red for. The record of that day is the first map (§10).
