# How open-origin knows what it promises is true

The principle behind every claim this repository makes about its behaviour, which judge carries which
kind of claim, what each judge cannot see, and what a change owes.

**Where to start.** A reviewer reads § 2 and § 5. A contributor deciding what a change needs reads § 3
and the [developer guide](developer-guide.md) § 4.

## 1. The principle

A document that no test reads is a snapshot. So a claim about the node's behaviour has a **home**
(where it is stated) and a **gate** (what goes red when it stops being true). Three habits follow:

- **A claim is as strong as the judge it names.** "Passes" means nothing until the sentence says which
  law, invariant or lane would have gone red.
- **The cause stated in an issue is a premise, not a fact.** Check it with one read or one sum before
  acting on it, and say whether it held.
- **A measurement carries its date and its conditions.** What was measured on one machine on one day is
  evidence, not a promise about the next one.

## 2. Claims and their judges

| Kind of claim | Stated in | Judged by | What the judge cannot see |
|---|---|---|---|
| A **predicate** on an input (C1–C16: what a stream may do and what the node does to it) | [`timing/predicates.md`](timing/predicates.md); the user guide's input requirements | the named shapes in `internal/testsupport/timingshapes`, and the unit tests that cite the predicate | a real sender's timestamps, until a capture of them is replayed |
| A **law** on the output (the timing oracle's; the packager's identity laws) | `internal/timing/oracle_test.go`; `timing/predicates.md` | the oracle, over 1,000 random shapes in `make test` and more with `ORACLE_SHAPES=10000`; a known defect has an expected-red entry | state that is wrong while the output still looks right |
| An **invariant** on the timing stage's state (A1–E2) | [`timing/invariants.md`](timing/invariants.md) | a check after every unit, in the tests and, with `node.timingInvariants`, in every live lane | anything outside the stage: the doors before it, the packager after it |
| A **contract** between components (state machines, constants, assumptions) | [`contracts/`](contracts/) | the test named in the row's "Held by" cell | a row whose cell says `none` |
| A **lane** claim (one real door, one real sender, minutes) | `internal/live/*_live_test.go` | `make live`, and the sweep at the end of each lane (`quiet_live_test.go`) | hours of running; a hardware encoder |
| An **accepted limit** (what the node is allowed to cost on an input) | the user guide's known limits; `timing/predicates.md` § 3 | a named shape or an expected-red entry | nothing: it is a verified statement, not a gap |

## 3. The layers, and what each cannot prove

| Layer | Proves | Cannot prove | Costs |
|---|---|---|---|
| Requirements (`REQUIREMENTS.md`, the package charters in `doc.go`) | the promise itself | that it is kept | — |
| Unit tests (scripted clock) | a mechanism, step by step | pacing, sockets, real feeds | seconds |
| The timing oracle | properties over thousands of input shapes | anything outside the timing stage | seconds to minutes |
| Live lanes (`internal/live`) | the wall clock, real doors, the packager, two-node identity | real encoders; hours of running | the better part of an hour |
| Goldens | that a fixture's bytes did not move | that they were correct | seconds |
| External judges: GPAC and Shaka (`make oracle-check`), the DASH-IF validator (`make dashif-check`), Apple's validator (`make macos-check`) | that other implementations accept the output | behaviour over time | minutes, with Docker or a Mac |
| Players (`make live-player`) | that hls.js and dash.js play through a scenario | other players; what a viewer hears | minutes, with Chrome |

`make check` does not run `make live`, and a green `check` can hide a red `live`. The developer guide's
§ 4 says which gate each path owes.

## 4. What a green gate means

| Rule | Why | What to do |
|---|---|---|
| One live suite per machine | a lane beside another measures contention | run `make live` alone, from a copy nobody edits |
| A lone red timing lane in a parallel run is contention until shown otherwise | bounds on the wall clock move under load | run it again with `LIVE_PARALLEL=1` before reading it as red |
| A bound drawn from fewer than three runs is a sample | one run cannot tell a bound from chance | run a new or tightened bound three times before merging it |
| A test is trusted only after it was seen red | a green test may assert nothing | break the fix, see red, restore it, see green, and show both in the pull request |
| A fix that turns another invariant or law red is not merged | it moved the defect instead of removing it | the other red is a finding: follow it |
| A lane ends with its error counters at zero, unless it declares a reason | a counter that moved is a question somebody must answer | declare the event and its bound (`internal/live/quiet_live_test.go`) |

## 5. What a pull request shows

- Whether the cause stated in the issue held.
- What was red before the change: the law, invariant, named shape or test. If nothing was, why nothing
  judges the change.
- The red run and the green run, as two commands and their output.
- Which live lanes ran, if the change touches the media path.
- The output before and after, if a golden, a manifest or a metric moved.

A value no source decides that an operator or a player would see (a default, a threshold, a metric, a log
line) is a maintainer's decision. Derive it from the feed or the grid and say from what, or ask.

## 6. Limits

A limit is recorded, not left: a row among the user guide's known limits, and a named shape or an
expected-red entry that shows it. A limit is something the node is allowed to do; a defect is something
it should not do and still does, and has an issue.

## 7. Verdicts

A report uses one of these words, and the drivers under `test/` print them:

| Word | Meaning |
|---|---|
| `passed` | measured, and the result is what the claim asked for |
| `measured-not-passed` | measured, and the result is not what the claim asked for |
| `blocked-not-failed` | never measured, because something outside the repository stopped it. Never a silent skip, and never a pass |
| `inconclusive-harness` | an attempt that gave no usable measurement: the harness failed to observe, which says nothing about the node |
| `owed` | not measured yet, and by whom it is owed |
| `withdrawn` | reported as a finding earlier and taken back, with the reason |
| `closed-regression-guarded` | was open, is fixed, and a named test holds the fix |

## 8. Adding something new

A new member of one of these families is not finished until its judge covers it.

| When you add | Its inputs are | Its judge is |
|---|---|---|
| an ingest door | its real senders, and its timing options (timescale, anchor, pacing) | the oracle with those options, a live lane for each sender, and C1–C16 as they stand |
| encryption on the output | the players and decryptors | the identity laws on the plaintext, after a decrypt step |
| another schedule source | its feed: gaps, overlaps, edits on air, daylight saving, unknown channel ids | a schedule fuzzer in the style of `timingshapes`, and the programme routes' tests |

## 9. Words

| Term | Meaning |
|---|---|
| law | a property of the output, judged over fuzzed shapes |
| invariant | a property of the timing stage's state, judged after every unit |
| predicate | a clause of the input contract, stated as a test on a stream (C1–C16) |
| named shape | one input shape with a name, kept in `timingshapes` and cited by a predicate |
| expected red | a shape the oracle expects to fail because of a known defect; the fix removes the entry |
| lane | one live scenario in `internal/live`: one door, one sender |
| sweep | the check at a lane's end that holds counters and warnings at zero unless declared |
| golden | a fixture's exact output, compared byte for byte |
