# What states can this be in, and what moves it?

Eighteen state machines the node runs and, but for two, no type states: which pairs of two words can
meet, which flag each component reads while the node drains or hands over, which events latch and
clear a track's loss, when a missing span is open and when it is closed, and the machines a takeover,
a resumed channel, a committing pack and the timing stage run. Each row names the states, the code
that moves them, the combinations the types allow and the code never reaches, and the test that fails
when a move changes. Living document: SM1 to SM4 written at `29f7f493` (wave D0, epic #1718); the
machines record of the milestone #7 close (`docs/internal/archive/audit/machines-m7close-2026-12-10.md`,
taken at `f60b28ae`) folded in and every row brought to `b055d2f1`, fork main 228 commits later,
after the close's fix wave.

**Two machines here have their transitions in code.** The hub's `Lifecycle`
(`internal/hub/state.go:17-49`) is a typed enum and `Channel.enter` is the one place it moves, and
`internal/held`'s `State` (SM16) is moved only by its own methods. They are not the only enums. The
content word is a typed constant set too: `api.ChannelState` (`pkg/api/timeline.go:72`), with its
four values and `AllChannelStates` in `internal/monitor/reporter.go:43-84`. What it lacks is a
transition function: nine places write it and a tenth defaults it (SM1, table C). The timing stage's
`waitKind` (SM11) is an enum whose moves are spread over the stage. The rest are not enums at all.

**IDs.** SM1 to SM18 are the sections. A row is `SM<section>.<letter><n>`: never renumbered,
additions appended, a withdrawn row keeps its line with a "withdrawn" note. Issues cite an ID on their
`Spec:` line (#1675). Every row from SM5 on, and every SM1 to SM4 row the record added, is the record's
row of the same ID.

**Held by.** The test that fails when the row stops being true. A test already in the tree that holds
part of a row is named with what it holds, and a row nothing holds says `none`. A probe the record ran
(`SMcP1` and so on, the record's section 5) is named where it decided the cell.

**Seen as** (SM5 on). What an operator sees when the move is a failure: the log line, metric, reason or
banner. `silent` names the issue that took it up; `n/a` is a move that is not a failure.

**Lines.** Every `file:line` is as of `b055d2f1`: the record's line at `f60b28ae` re-pointed through
the diff `f60b28ae..b055d2f1` and read at `b055d2f1`. Where the record's line was already wrong at
`f60b28ae`, it was corrected by reading the code. Every path is written in full. `make doc-refs` resolves commits and branches,
not Markdown lines, so a later change to a cited file moves them and no gate says so: the reviewer of
that change re-reads the lines it cites here.

**Open defects.** A row states what the node does at `b055d2f1` and names the open issue that departs
from it. A row a fix of the close's wave changed is rewritten to what the code does now and cites the
issue and its merged PR ("#2662, PR #2705"); the issue's decision comment is the source of the
behaviour. The task that fixes an open issue edits the row.

## SM1. Lifecycle and content

Two words describe one channel and are written by different code. The **lifecycle** is
supervision's: which of seven values the supervisor has put the channel in. The **content** word is
the generation's: LIVE, FILLER or DEGRADED while a Configuration is open and STOPPED while none is
(user decision of 2026-11-09, #1720). `/api/streams` renders both in one row
(`internal/monitor/streams.go:406`, `:446`) and `/readyz` judges on the content word and reads the
lifecycle only to skip `rejected` (MON-14, `internal/monitor/streams.go:719`). Nothing else holds the pair.

```mermaid
stateDiagram-v2
    [*] --> admitted: L1 admittedChannel
    [*] --> rejected: L2 NewRejectedChannel
    admitted --> stopped: L3 stop before Start
    admitted --> running: L4 runOnce wired
    running --> restarting: L5 retried fault
    restarting --> running: L6 next chain wired
    admitted --> failed: L7 defect/demotion/storm
    running --> failed: L7
    restarting --> failed: L7
    admitted --> stopping: L8 Stop
    running --> stopping: L8
    restarting --> stopping: L8
    stopping --> stopped: L9 chain ends / backoff cut
    running --> stopped: L10 ctx ended or chain ended on its own
    restarting --> stopped: L10
    stopping --> failed: L12 verdict already on its way
    note right of stopping: L11 stopping to running or restarting is refused (enter guard)
    rejected --> [*]
    stopped --> [*]
    failed --> [*]
```

```mermaid
stateDiagram-v2
    [*] --> STOPPED: C1 Health.Channel first series / C8 read-side default
    STOPPED --> OPEN: C2 announce, C5 Writer open (LIVE default)
    OPEN --> OPEN: C3 presence.publish, C6 publishState (LIVE/FILLER/DEGRADED)
    OPEN --> STOPPED: C4 closeGeneration, C7 Writer.Close
    OPEN --> STOPPED: C9 failed reconfigure close or open
    OPEN --> STOPPED: C10 abandonGeneration (gauge only, log keeps the open word)
```

### Table L. Lifecycle transitions

`enter` is the only writer (`internal/hub/channel.go:484-503`). Terminal values are `rejected`,
`failed` and `stopped`: once `c.terminal` is set every later `enter` returns, and once a stop is asked
every value but `stopping` and the terminal ones is refused (`internal/hub/channel.go:486-489`, `isTerminal`
`:509-513`). A terminal channel is left only by a reconcile that installs a new `Channel`
(`internal/hub/hub.go:245`, `:260`).

| ID | Move | Written at | Held by | Open |
|---|---|---|---|---|
| SM1.L1 | new, then admitted | `admittedChannel`, `internal/hub/channel.go:223-226` | `internal/hub/supervise_test.go:74` (golden `panic-then-recover.golden`, line 1 `lifecycle admitted`); `internal/hub/stoprace_test.go:41` (the trace starts `admitted`); `internal/hub/drain_test.go:21` holds only that an admitted channel ends stopped | none |
| SM1.L2 | new, then rejected (no stages, so none of the moves below) | `NewRejectedChannel`, `internal/hub/channel.go:235-244` | `internal/hub/admission_test.go:76`, its WARN `:64-66`; live, opt-in (`SCALE_LOAD=1`): `internal/live/scale_live_test.go:859-860` | none |
| SM1.L3 | admitted, then stopped, with nothing to drain: a stop before `Start`; a `Start` after it starts nothing (#619) | `internal/hub/channel.go:365-368`; `Start` `:277` | `internal/hub/drain_test.go:335` (stopped, and the pipeline never built) | none |
| SM1.L4 | admitted, then running, once the chain is wired | `runOnce`, `internal/hub/supervise.go:148-151` | `internal/hub/supervise_test.go:213` (a chain that never wired is not running), `:74` (golden); live `internal/live/gop_live_test.go:143-144` | none |
| SM1.L5 | running, then restarting, after the chain ended in a fault the restart policy retries | `backoff`, `internal/hub/supervise.go:165`, `:172` | `internal/hub/supervise_test.go:131-132`, `:74` (golden) | none |
| SM1.L6 | restarting, then running, on the next wired chain | `internal/hub/supervise.go:108-113`, `:148-151` | `internal/hub/supervise_test.go:59-60`, `:74` (golden) | none |
| SM1.L7 | admitted, running or restarting, then failed: a permanent defect, a demotion, or the storm limit | `internal/hub/supervise.go:86`, `:95`, `:101` | `internal/hub/supervise_test.go:294-298` (defect), `:244-251` (demotion); `internal/hub/restart_test.go:54-57` (storm, and a stop does not rewrite it, `:79-81`); the defect also live, `internal/live/gop_live_test.go:130`, `:134` | none |
| SM1.L8 | admitted (started), running or restarting, then stopping | `internal/hub/channel.go:345-376`: `c.stopping = true` `:352`, `enter` `:371`, `graceful` closed `:372-373` | `internal/hub/drain_test.go:173-176` (the boundary is asked before the cancel); `internal/hub/stoprace_test.go:55`, `:72` | none |
| SM1.L9 | stopping, then stopped, when the chain ends or the backoff is cut by the stop (a stop asked in the backoff is L8 first: `restarting` to `stopping`, then `backoff` returns false) | `internal/hub/supervise.go:59-70`, `:109` | `internal/hub/drain_test.go:56`, `:228`, `:232` (a chain that fails on its way out is stopped, not restarted); `internal/hub/supervise_test.go:175-176` (a stop in the backoff) | none |
| SM1.L10 | running or restarting, then stopped, with no stop asked: the context ended (in the backoff as well) or the chain ended on its own | `internal/hub/supervise.go:69`, `:74`, `:109` | the chain ending on its own: `internal/hub/release_test.go:88-89`; the context ending: `TestAChannelWhoseContextEndsIsStoppedNotRestarted`, `internal/hub/supervise_test.go:393`, which probe SMcP4 survived at `f60b28ae` | none since #2668 (PR #2718) |
| SM1.L11 | **stopping, then running; stopping, then restarting.** Not reached since #1721 (PR #1977): a stop is never undone (NFR-13). Once a stop is asked `enter` refuses every value but `stopping` and the terminal ones, and `supervise` asks `stopRequested` again after the backoff, so no chain is built in the gap | `internal/hub/channel.go:486-489`; `internal/hub/supervise.go:104-110` | `internal/hub/stoprace_test.go:41`, `:55`, `:72-75` (the traces never say running or restarting after stopping; no chain built, no restart counted) | none |
| SM1.L12 | **stopping, then failed.** The one sanctioned exception to "once a stop is asked, only stopped" (FR-3, as #1721 states it). A stop lands after `supervise` read `stopRequested` (`internal/hub/supervise.go:59`) and before its `enter(failed)` (`:86`, `:95`, `:101`); `enter` lets a terminal value through a stop, so the write lands | `internal/hub/supervise.go:86`, `:95`, `:101`; `internal/hub/channel.go:484-503` | `internal/hub/stoprace_test.go:92-96` (a stop inside the storm check: failed, with the storm reason), `:118-122` (the same before the defect's and the demotion's verdict); `internal/hub/restart_test.go:79-81` holds the other order, a stop after failed | decided with #1721 (PR #1977): `failed` stays reachable from `stopping`. Refusing it would leave the channel at `stopping`, which is not terminal, after `supervise` has returned and nothing will write again. Rewriting it to `stopped` would lose the failure reason an operator reads (`internal/hub/channel.go:491`) |

Illegal in the type, never reached by design: every move out of a terminal value, and `admitted` or
`rejected` after any other value. Reached at `29f7f493`, and not by design: SM1.L11, not reached since #1721.

### Table C. Content writers

The content word lives in two stores that are meant to agree: the gauge (`channelHealth.state`, which
`/api/streams`, `/readyz` and `open_origin_channel_state` read) and the durable log's `api.StateChange`
rows (which the timeline and the catch-up route read). Nine places write one of them and a tenth
defaults it. They part on purpose in one case: SM1.C10 sets the gauge STOPPED and leaves the log's last
word open (user decision of 2026-11-24 on #2315).

| ID | Writes | At | When | Held by |
|---|---|---|---|---|
| SM1.C1 | gauge STOPPED | `Health.Channel`, `internal/monitor/reporter.go:799`, the word at `:805` | the first time any stage build asks for the channel's series (`internal/channel/stages.go:343`); a rebuild keeps the series and its word | `internal/monitor/streams_test.go:428` (the goldens' `running`/`STOPPED` rows), `TestStreamsCarriesServiceAndProgrammeInformation`, `internal/monitor/serviceinfo_test.go:41`: probe SMcP1 killed by all three; `internal/monitor/forget_test.go:66` holds that a rebuild keeps every series |
| SM1.C2 | gauge LIVE, FILLER or DEGRADED | `presence.announce`, `internal/channel/presence.go:381`, the write at `:388` | once a Configuration's generation exists (`internal/channel/generation.go:481`), with the word the tracker was built with | `internal/monitor/axes_test.go:66`, `:85`, through `assertReached` `:414-415` (`running`/LIVE must be read) |
| SM1.C3 | gauge, any of the three | `presence.publish`, `internal/channel/presence.go:567`, the write at `:573` | when a unit, a produced segment, a stall or a fill moves the tracker's verdict | `internal/channel/presence_test.go:269-276` (the reporter's recorded states hold exactly one DEGRADED over a run of missed positions) |
| SM1.C4 | gauge STOPPED | `Sink.closeGeneration`, `internal/channel/sink.go:2227`, the write at `:2235-2237` | the sink ends with a Configuration open. It returns at `internal/channel/sink.go:2228-2230` with none open, so it reports nothing then | `internal/monitor/axes_test.go:83` with `assertHeld` `:426-427` (a stopped row with open content breaks SM1.I1); a failed reconfiguration is SM1.C9's, a cut stop or a takeover SM1.C10's |
| SM1.C5 | log StateChange, the opening word | `Writer` open, `internal/output/writer.go:462-466`, defaulting to LIVE (`openingState`, `:638-644`) | each Configuration opens, with `presence.State()` (`internal/channel/generation.go:397`) | `internal/output/origin_test.go:274-276` |
| SM1.C6 | log StateChange, any word | `Sink.publishState` `internal/channel/sink.go:2213-2220` into `Writer.PublishState` `internal/output/writer.go:659-670` | after a loss or a unit moves the tracker and the word differs from the last one published (`s.published`) | the writer: `internal/output/origin_test.go:282-283`; the sink: `internal/channel/starvation_test.go:329` (the sink logs DEGRADED) |
| SM1.C7 | log StateChange STOPPED | `Writer.Close`, `internal/output/writer.go:1093`, the rows at `:1105-1113`, beside `IntervalClosed` with reason `channel-stopped` | the sink closes its generation. `CloseForReconfigure` (`internal/output/writer.go:1153-1172`) appends the Interval close only, so a reconfiguration writes no STOPPED here (a failed one does, SM1.C9); `Writer.Abandon` (`:1129-1138`) writes no row (SM1.C10) | `internal/output/origin_test.go:293-296` (the last row of a closed Configuration is STOPPED) |
| SM1.C8 | read-side default STOPPED | `contentOf`, `internal/monitor/streams.go:675-681` | a channel no stage has ever reported on: rejected, or admitted and not yet built | `internal/monitor/streams_test.go:97` (golden `one-failed-one-rejected.golden`: `failed`/`STOPPED`, `rejected`/`STOPPED`); `internal/monitor/streams_test.go:69` (two channels with no series) |
| SM1.C9 | gauge and log StateChange STOPPED | `Sink.stoppedBetweenConfigurations`, `internal/channel/sink.go:2324-2327` | a reconfiguration's close (`internal/channel/sink.go:2065-2067`, #1978) or open (`:2068-2071`, #1720) fails, so no Configuration is open | `internal/channel/reconfigurefail_test.go:70`, `:96` (open: gauge and log end STOPPED), `:154`, `:180` (close) |
| SM1.C10 | gauge STOPPED with no log row, the log's last word left open | `Sink.abandonGeneration`, `internal/channel/sink.go:2272-2286`; `Writer.Abandon` (`internal/output/writer.go:1129-1138`) records nothing | the drain deadline cuts a graceful stop (`stopOverran`, `internal/channel/sink.go:2245-2269`, #2318), or, since #2770 (PR #2773), a takeover stops the channel (`Sink.takenOver`, `internal/channel/sink.go:2263-2265`, the cause `hub.ErrTakenOver`); both are chosen at `internal/channel/sink.go:703-704`. The units the open position held are counted on the sink edge | the log half: `internal/channel/stop_test.go:191-194` (no IntervalClosed, so no STOPPED row); the gauge half: `TestACancelledGracefulStopAbandonsTheOpenPosition`, `internal/channel/stop_test.go:171` (#2668, PR #2718; probe SMcP5 survived at `f60b28ae`); a takeover's stop: `TestATakenOverNodesStopAbandonsThePositionItWasWriting`, `internal/channel/takeoverstop_test.go:37` (#2770, PR #2773) |

At `29f7f493` the two stores parted company on a reconfiguration that could not finish.
`closeForReconfigure` (`internal/channel/sink.go:2301-2313`) closes the old generation, sets
`s.current` to nil and reports nothing, by design, because the next generation opens at once. When
that open fails (`commitReconfigure`, `internal/channel/sink.go:2068-2071`: a permanent defect from the
track alignment check, or any other open error) or the old close fails (`:2065-2067`), no generation is
open, and neither store said so: the gauge kept the old word and the log's last row was the old word.
Since #1720 (open) and #1978 (close), `stoppedBetweenConfigurations` reports STOPPED to both (SM1.C9).

### Table P. Which pairs can meet

Rows are the lifecycle, columns the content word. `yes` is reached by design. `window` is reached for
the length of one scheduler gap, by reading and not reproduced: a chain is wired and its sink is
consuming (`Pipeline.Started`, `internal/hub/pipeline.go:97-104`) before `runOnce` writes `running`
(`internal/hub/supervise.go:148-151`), so a Configuration can open while the lifecycle still says
`admitted` or `restarting`. `no` is not reached; where a cell names an issue, the pair was reached and
that issue closed it. The record graded each cell as SM1.P1 to SM1.P14, rows in this order, STOPPED
first.

| Lifecycle | STOPPED | LIVE, FILLER or DEGRADED |
|---|---|---|
| rejected | yes (C8: no series) (P1) | no (P2): no stages were built. Beside a leftover (below) a rejected record has no row while the leftover runs (#2663, PR #2712) |
| admitted | yes (C8, or C1 before the first Configuration) (P3) | window (P4). A replacement waiting on a leftover reads the leftover's stopping record instead (#2663, PR #2712) |
| running | yes (before the first Configuration opens) (P5) | yes (P6) |
| restarting | yes (the old sink closed its generation on the way out) (P7) | window (P8; the failed-reconfigure pair is closed by #1720, #1978); yes beside a leftover, I1's deviation (#2715, PR #2758) |
| stopping | yes (the generation closed, the chain has not ended) (P9) | yes (P10: the drain finishes the position in hand) |
| stopped | yes (P11) | no (P12: #1720, #1978). A replacement stopped before it started reads the leftover's stopping record (#2663, PR #2712) |
| failed | yes (P13) | no (P14; #1720: a failed reconfigure open that fails the channel at once); yes beside a leftover, I1's deviation (#2715, PR #2758) |

Held by, the cells: P1 by `internal/monitor/streams_test.go:97` (golden) and
`cmd/open-origin/channellist_test.go:75`, a scripted snapshot; P5 by `internal/monitor/streams_test.go:428`
(golden), a scripted lifecycle; P3 through its two sources, C1 and C8; P6, P10 by
`internal/monitor/axes_test.go:66`, `:85`; P7, P11, P13 by `internal/monitor/axes_test.go:63-67`, `:83`
with `assertHeld` `:427`; P14 by `internal/monitor/axes_test.go:58-67`. P4 and P8, the `window` cells,
are held by none: `internal/monitor/axes_test.go:43-48` says the window is not driven. P9 is held by
none: nothing reads a row between the sink's `closeGeneration` and `enter(stopped)`. The leftover
cells of P2, P4 and P12 by `internal/monitor/axes_test.go:103`, `:119`, `:135` (#2663, PR #2712).

**Invariant, SM1.I1: content other than STOPPED implies lifecycle in {running, stopping}.** It follows
from "a generation is open only while a chain runs". It holds at `b055d2f1` in every cell above except
the two `window` cells and the deviation below. The `window` cells are reached by reading and not
observed: none in 900 runs at zero delay, and a 50 ms delay put in the window reaches both (#1722's
review). Held by: `internal/monitor/axes_test.go:58` (a failed reconfigure open never pairs open
content with restarting or failed) and `internal/monitor/axes_test.go:73` (a drained channel pairs
open content only with running or stopping), over `/api/streams`, with no new metric or log line (user
decision of 2026-11-09). The `window` cells are held by none, and no issue tracks them: #1722 narrowed
its first criterion to the cells it drives.

**Two pipelines under one id** (#2663, PR #2712; user decision of 2026-12-10). The record found that a
reapply whose stop the deadline cut leaves the old pipeline running under the channel id, a leftover,
and the gauge is per id, so `/api/streams` read the leftover's open word beside a `rejected` record
(P2), a replacement `admitted` for up to a drain timeout or longer (P4), or, in a node drain, a
replacement gone straight to `stopped` (P12). The user ruled those pairs not allowed. Since PR #2712,
`Hub.Snapshot` (`internal/hub/hub.go:425-460`) shows no row for a rejected record while its leftover
runs, and the leftover's stopping record for an admitted one or one stopped before it started; held
by `TestARejectedChannelNeverPairsWithItsLeftoversContent`, `internal/monitor/axes_test.go:103`,
`TestAReplacementWaitingOnALeftoverNeverPairsWithItsContent`, `internal/monitor/axes_test.go:119`
and `TestADrainedReplacementNeverPairsWithALeftoversContent`, `internal/monitor/axes_test.go:135`.
Until the leftover ends, which nothing bounds, a rejected channel is missing from `/api/streams` and
`GET /channels` (the PR's OUT-13 deviation note).

**Deviation from SM1.I1: a started replacement beside a leftover** (user decision of 2026-12-10, #2715,
PR #2758). A reapply whose stop of a channel overran its deadline leaves the old pipeline running
under the id, a leftover (`internal/hub/reconcile.go:431`), and a restart's replacement starts beside
it once one more drain timeout passes (`leftoverEndOrBound`, `internal/hub/reconcile.go:476-499`, built
at `:211` and waited on at `internal/hub/hub.go:270`). The content word is one per id (`Health.Channel`,
`internal/monitor/reporter.go:799`), and a replacement whose chain fails before its sink opens its first
Configuration reports no word of its own. One such failure: the strict start policy refusing a declared
track its input does not carry (`internal/channel/sink.go:1310`, `:1529`), a permanent defect that fails
the channel at once, so a restart reapply that adds a track the feed lacks puts `failed` beside the
leftover's LIVE. A retryable failure before the first open reaches `restarting` first. The
replacement's `restarting` and `failed`, with their reasons, sit beside the leftover's open word until
the leftover's pipeline ends, which nothing bounds. Allowed: the record is the replacement's own and
true, and the alternative is keying content per pipeline. The store plays no part: it opens the
replacement's Configuration as it opens any (`internal/store/memory.go:221-237`). Held by
`TestAStartedReplacementPairsItsRecordWithALeftoversContent`, `internal/monitor/axes_test.go:167`,
which reads both pairs over the real store. Its replacement's scripted source fails to start, which no
shipped input does: it stands in for a failure before the first open, retryable so that `restarting`
is read too.

Illegal in the types, never reached: a content word outside the four (the type is a string; nothing
checks it at the writers); `rejected` with an open generation.

## SM2. The loss latch of a door's tracks

A track is **latched** when a SourceLost named it and nothing has cleared the latch since. A latched
track is down at once, with no silence timer and subject only to the spacing of SM2.A6, and the fill
follows at the next decision. The latch is the detector's (`d.lost`, a track to the number of the loss
that set it); the sink decides which tracks an event speaks for.

```mermaid
stateDiagram-v2
  %% SM2 loss latch
  [*] --> Unlatched
  Unlatched --> Latched: SourceLost in scope, runs broken (A1, A2, A3)
  Latched --> Unlatched: Connected/Reconnected, any input (A4)
  Latched --> Unlatched: unit on a track the same loss latched (A5)
  Latched --> Down: next decision
  Unlatched --> Up: sustained run, spacing passed (A6)
  Down --> Up: sustained run, spacing passed (A6)
  note right of Unlatched: before a generation the event moves the detector only (A7)
```

The record's diagram keeps A7's note; the row is withdrawn below.

| ID | Move | At | Held by | Open |
|---|---|---|---|---|
| SM2.A1 | **latch**: SourceLost latches each track in scope with the loss's number and breaks every run of real media in progress on them | `Detector.Observe`, `internal/loss/detector.go:254-263` | `internal/loss/detector_test.go:168`, `:172` (latched, down at once); `:486` (every run in progress broken) | none |
| SM2.A2 | **scope of a Lost**: the tracks whose `trackSpec.input` is the event's `Input`. No input named: every track. An input that owns no track: every track as well, because an empty list means every track. On a channel that declares a standby (`trackSpec.pair`), the tracks the named active declares (`trackSpec.active`) and every track no active declares: a redundant pair's legs do not speak to the sink, and the arbiter says one Lost for each active whose tracks no leg the channel is on carries (`arbiter.voice`, `internal/ingest/redundancy.go:423`) | `Sink.sourceSaid` `internal/channel/sink.go:931-953`, `lostTracks` `:976-988` (the pair rule `:983`, the empty rule `:978-980`); `trackSpec.input` `:127`, `active` `:137`, set by `declaredTracks` (`internal/channel/stages.go:996`) | a named input: `internal/channel/partialloss_test.go:73`; none named: `internal/loss/detector_test.go:168`; a pair and a split ladder: `internal/channel/pairloss_test.go:59`, `internal/channel/splitladder_test.go:68`, `:91`, `internal/ingest/redundancy_test.go:2129`. An input that owns no track: none, and none can hold it (below) | none: #1723 (PR #1988) for a standby's loss; #1992 (PR #1994) for one active lost while a sibling active carries, which latched nothing at `29f7f493`. The empty-owner rule is unreachable, so no test holds it (#2666, PR #2769): the loader refuses an input with no track (`internal/config/schema/input.cue:38`, `internal/config/testdata/cases/input-fields-out-of-bound/want-error.txt:2`) and a track name two actives declare (`internal/config/load.go:2459`), so on a channel with no standby every input owns a track, and on one with a standby the pair rule scopes the Lost |
| SM2.A3 | **ownership**: a track's `input` and `address` are its active's where an active declares it, else the first declaring input's in sorted order, and every other input that declares it is a standby leg (`trackSpec.standbys`, in name order). The loader refuses a standby that redeclares a track with another kind, bandwidth, language, codec, resolution or channels, so which input sorts first changes none of those; its pid, rendition and reference mark may differ. Rewritten from the record's "the first declaring input in sorted order, whatever its role" by #2754 (PR #2766), #2736 (PR #2738) and #2740 (PR #2753) | `declaredTracks`, `internal/channel/stages.go:940-1001` (another leg `:959-970`, the active taking the track `:963-965`); `trackSpec.standbys`, `internal/channel/sink.go:129`; `InputNames` sorts, `internal/config/channel.go:630-637` | `TestAPairedTracksStartDeadlineDefectNamesEveryLegActiveFirst`, `internal/channel/inputaddress_test.go:314` (the active takes the track and the standbys follow in name order); the dedup: `internal/channel/splitladder_test.go:91`; the loader's refusal: `TestAStandbyRedeclaresATrackWithItsKind`, `internal/config/loadrules_test.go:819` (#2736, PR #2738), and `TestAStandbyRedeclaresATrackWithItsAttributes`, `:870` (#2740, PR #2753) | none: ownership reaches only the strict-start defect's text, which names every leg since #2754; a pair's Lost is scoped by `trackSpec.active` (SM2.A2) |
| SM2.A4 | **clear by transport**: Connected or Reconnected clears every track's latch, whichever input said it. It concludes nothing: the encoder behind a socket may still be dead. On a redundant pair only the arbiter's Reconnected reaches the sink, said when a leg the channel is on carries again. A heartbeat latches and clears nothing: it moves the detector's edge, and the sink decides on it at the next tick, not at once (#268) | `Detector.Observe`, `internal/loss/detector.go:264-267` (heartbeat `:268-270`); `sourceSaid`'s heartbeat return; `lostTracks` returns every track for any event but a Lost naming an input | `TestATransportComingBackIsNotMediaComingBack`, `internal/loss/detector_test.go:234` (the detector half: the clear, which concludes nothing); `TestAnotherInputsConnectedClearsALostInputsLatch`, `internal/channel/partialloss_test.go:94` (the sink half, and its heartbeat arm: a heartbeat clears none); `internal/channel/fill_test.go:2349` (a heartbeat gets no decision of its own); `internal/ingest/redundancy_test.go:2129` (probe SMiP1 killed: a leg's events stop at the arbiter) | none since #2666 (PR #2769) for the tests. None for a pair since #1723 (PR #1988): a leg's Connected or Reconnected stops at the arbiter. On a split ladder one active's Reconnected also clears a sibling's latch while that sibling is still down (#1992's report); its tracks stay filled, because a fill ends only on sustained media (SM2.A6). The non-redundant case (another input's Connected clears a latch whose input is still down) is #1723's recorded "Skipped": no cost found, a fix when a test shows a track leaving fill without media |
| SM2.A5 | **clear by media**: a unit on a latched track clears the latch of every track that same loss latched, and no other | `Detector.Saw`, `internal/loss/detector.go:223-229` | `internal/loss/detector_test.go:178` (every track that loss latched); `TestAUnitClearsOnlyTheLatchesOfItsOwnLoss`, `internal/loss/detector_test.go:217` (and no other: two losses; probe SMiP2 survived at `f60b28ae`) | none since #2666 (PR #2769) |
| SM2.A6 | **after the clear**: coming back needs a sustained run of real media, and no more than one transition per hysteresis window | `Decide`, `internal/loss/detector.go:325-331`; `Settled`, `:418-424` | `internal/loss/detector_test.go:294`, `:315`, `:415`, `:420` | none |
| SM2.A7 | withdrawn (#2767, PR #2774; the user, 2026-12-11). The record's row read "**before a generation**: an event with no Configuration open, or a heartbeat, moves the detector only; the generation adopts the latch when it opens" (`sourceSaid`, `internal/channel/sink.go` lines 928-934 at `f60b28ae`; probe SMiP3 survived). No product order reaches it: `sourceSaid` returns first while the detector is nil, which it is until the first Configuration opens, so a Lost before that is dropped there. PR #2774 deleted the unreachable `s.current == nil` half; the heartbeat return stays (SM2.A4) | none at `b055d2f1` | none | none |

Which door says what. Every contribution door and `udp`, `rtp`, `srt` input runs as a `branch`
(`branch.run`, `internal/ingest/composite.go:788-824`), and the branch's session ends in a Lost naming
its input; the next session opens with Connected the first time and Reconnected every time after
(`internal/ingest/composite.go:922-926`, `b.bound`). hls-pull adds a second pair inside one session:
Lost when every track of the input was served nothing for its idle timeout
(`internal/ingest/hlspull.go:1816`), Reconnected when a track delivers again (`:1992`), once each
(`s.gone`, SM7). A pull input therefore speaks while its session is open, and the latch it sets is
cleared by SM2.A4 or SM2.A5 like any other. On a channel that declares a standby, every input is a leg
of one redundant pair: its Lost, Connected and Reconnected go to the arbiter only (`relayEvents`,
`internal/ingest/composite.go:494`), and the sink hears the arbiter's Switched and its own Lost and
Reconnected for each active (#1723, #1992).

No latch crosses a takeover (the record's proposed SM2.A8, not graded): the hand-off passes only
sockets and anchors (`internal/ingest/handoff.go:29-32`), so the taker's detector starts fresh, and a
forwarded udp or rtp input silent on the running node cannot pass the same-cut gate (SM5.A7), so the
press is refused rather than handed over. What the taker says for a connection-fed track in the
reconnect gap is not determined.

Illegal in the types, reached: a latch cleared while its input is still down (SM2.A4, another input's
Connected on a channel with no standby, or a sibling active's Reconnected on a split ladder). The
silence clause takes over, so the fill waits for the loss timeout where the transport had said it at
once. A latch on a track whose input is alive, a standby's loss, is not reached since #1723 (PR
#1988), nor a sibling active's on a split ladder since #1992 (PR #1994). Illegal, not reached: a latch
on an undeclared track (`Observe` scopes only declared subjects, `internal/loss/detector.go:247-252`).

## SM3. Node drain

The drain is one deadline spent over ordered phases (`cmd/open-origin/serve.go:1268-1355`, `drain`),
but for the seal, which has a bound of its own (SM3.P10, #2359; the record's drift note). Every phase
runs whatever the one before it did with the deadline. A node a taker answered leaves by a second way
out, `takenOver`, with phases of its own (SM3.T1 to SM3.T9).

```mermaid
stateDiagram-v2
  [*] --> Starting
  Starting --> Draining: SIGTERM/SIGINT in the start (SM3.P12)
  Starting --> Exited: signal during the reclaim (SM3.P12)
  Starting --> Running
  Running --> Draining: SIGTERM/SIGINT
  state Draining {
    [*] --> ReadinessFailed: SM3.P1
    ReadinessFailed --> DoorsTold: SM3.P2
    DoorsTold --> DeliveryDrained: SM3.P3
    DeliveryDrained --> ChannelsStopped: SM3.P4
    ChannelsStopped --> PacksSealed: stopped without error (SM3.P5, own bound SM3.P10)
    ChannelsStopped --> SealCut: bound passed (SM3.P11)
    PacksSealed --> UnwrittenMarked: SM3.P9
    SealCut --> UnwrittenMarked: SM3.P9
    ChannelsStopped --> UnwrittenMarked: a channel failed to stop (SM3.P9)
    UnwrittenMarked --> DoorsClosed: SM3.P8
    DoorsClosed --> ControlDrained: SM3.P6
  }
  Draining --> Exited: SM3.P7
  Running --> HandingOver: taker answered (SM3.T1)
  state HandingOver {
    [*] --> DoorsToldAndClosed: readiness unset (SM3.T2, SM3.T3)
    DoorsToldAndClosed --> EndSent
    DoorsToldAndClosed --> EndStalled: SM3.T8
    EndSent --> ChannelsStoppedAtOnce: SM3.T4
    EndStalled --> ChannelsStoppedAtOnce: SM3.T4
    ChannelsStoppedAtOnce --> DeliveryThenControlDrained: SM3.T6
    ChannelsStoppedAtOnce --> OverrunUnreported: SM3.T7
  }
  HandingOver --> Exited: exit 0, signals unread (SM3.T9)
```

The record's diagram draws SM3.T7 as the overrun unreported; since #2665 (PR #2756) the hand-over line
reports it (SM3.T7 below).

| ID | Phase | At | What changes |
|---|---|---|---|
| SM3.P1 | readiness fails | `cmd/open-origin/serve.go:1273`; `Readiness.BeginDrain`, `internal/monitor/handler.go:47` | `/readyz` answers 503 `draining` (`internal/monitor/handler.go:523-525`); `Transactions` refuse Apply and Reload (`internal/monitor/transaction.go:421`, `:493`, `:720`) |
| SM3.P2 | the contribution doors are told | `cmd/open-origin/serve.go:1297-1305`: `CMAFIngestDoor.Drain`, `internal/ingest/cmafingest.go:2750`; `SRTDoor.Drain`, `internal/ingest/srt.go:1295`; the eRTMP keyring's `draining` (`cmd/open-origin/serve.go:1304`), read through `ERTMPDoorOptions.Draining` (`internal/ingest/ertmp.go:799`) | each door refuses a new session `draining` on its own refusal path and counter and keeps the ones it has (SM3.D1 to SM3.D3); a new wait for a CMAF rebind does not start (`internal/ingest/cmafingest.go:2961`) |
| SM3.P3 | delivery drains | `cmd/open-origin/serve.go:1306`; `DrainDelivery`, `internal/output/listeners.go:710` | the public listener drains: `boundServer.draining` closes (`internal/output/listeners.go:727`), `Shutdown` waits for requests in flight, a deadline forces the sockets closed (`:721-745`). No door closes here (#1724) |
| SM3.P4 | channels stop | `cmd/open-origin/serve.go:1315-1321`, under `Quiesce` (`:1318`); `Hub.Stop`, `internal/hub/hub.go:368`, through `stop`, which sets `closed` at `:391` | `Hub.closed` is set, so no reconcile installs a channel (`internal/hub/hub.go:312`, `internal/hub/reconcile.go:137`, `:548`); each channel gets SM1.L8 and finishes the position in hand |
| SM3.P5 | open packs are sealed | `cmd/open-origin/serve.go:1322-1324` | only when every channel stopped without error, under its own bound (SM3.P10) |
| SM3.P9 | unwritten positions are marked (added by #2576; it runs between P5 and P8, whether or not P5 ran) | `markUnwritten`, `cmd/open-origin/serve.go:1325`, body `:1523-1531`, into `output.MarkUnwritten` (`internal/output/writer.go:801-817`) | each position the spill tier still holds unwritten is logged as a closed span the volume did not keep, two rows (SM4.W9) |
| SM3.P8 | the contribution doors close (added by #1724; it runs between P9 and P6) | `cmd/open-origin/serve.go:1328`; `CloseIngest`, `internal/output/listeners.go:714`, into `closeIngest` (`:759`) | the eRTMP and CMAF-Ingest doors close and `http.Server.Close` drops what each held; its error is carried as delivery's, and it spends none of the deadline |
| SM3.P6 | control drains | `cmd/open-origin/serve.go:1329`; `DrainControl`, `internal/output/listeners.go:719` | the control listener, last, so the observability outlives the drain |
| SM3.P7 | the run ends | `return supervise`, `cmd/open-origin/serve.go:617`, then the deferred `srt.Close()` at `cmd/open-origin/serve.go:405` (the block `:400-414`) | the SRT door's listener closes, which closes every SRT session |
| SM3.P10 | the seal has a bound of its own (#2359) | P5's `CommitOpenPacks` under `SealBound(drainTimeout)`, `cmd/open-origin/serve.go:1488-1493`; `internal/store/spill.go:825-844` | the slowest commit this run timed, times the packs to seal, never below the drain timeout: not what the phases before it left of the drain deadline |
| SM3.P11 | a seal its bound cut short | `cmd/open-origin/serve.go:1495-1503` | the packs are left footerless; one WARN `the drain could not finish sealing this run's open spill packs within its bound`, and the next start recovers them to their whole segments |
| SM3.P12 | a SIGTERM or SIGINT during the start | `watchStart`, `cmd/open-origin/serve.go:647-650`; the loop drains what the start got to, `:912-915`; one during the reclaim, `:670-702` | readiness fails at once (a second setter of SM3.F1), and the start's channels drain; a signal during the reclaim ends the start with nothing to drain |

Held by, the phases: `TestEveryDrainPhaseRunsEvenWhenTheOneBeforeItOverran`,
`cmd/open-origin/drain_test.go:56`; `TestADrainStopsTheChannelsAfterATransactionInFlight`, `:576`;
`TestAReloadQueuedBehindATransactionIsRefusedOnceTheDrainBegins`, `:655`;
`TestTheDrainClosesTheDoorsOnlyAfterTheChannelsHaveStopped`, `:1000`;
`TestTheDrainTellsEveryDoorBeforeItDrainsDelivery`, `:1040`;
`TestTheControlPlaneOutlivesDeliveryDuringADrain`, `internal/output/listeners_test.go:476`; the lane
`TestEveryDoorKeepsItsSessionAndRefusesANewOneThroughTheDrain`, `internal/live/drain_live_test.go:1164`
(ffmpeg). Readiness first, live: `internal/live/drain_live_test.go:144`, `:150-151`. Each row the
record graded: P1 to P3 live; P4 by `internal/hub/drain_test.go:56`, `:286`, `:331`; P5 by
`cmd/open-origin/drain_test.go:78-83`, `:144-148`; P8 by `cmd/open-origin/drain_test.go:1024-1028` and
`internal/output/doors_test.go:272`; P6's "last" only at the listener level,
`internal/output/listeners_test.go:511-522`, and no test of `supervision.drain` fails if
`DrainControl` moves before the channel stop; P7 by none, and nothing would fail if the defer went,
because process exit closes the socket (declined by the user, 2026-12-10); P9 by
`cmd/open-origin/drain_test.go:314`; P10 by `cmd/open-origin/drain_test.go:149-151`, `:158`, `:164` and
`internal/store/spill_test.go:852`, `:859`, `:863`, `:973`, `:976`; P11 by
`cmd/open-origin/drain_test.go:164`, `:173-174`, `:177-178` and `internal/store/spill_test.go:770`,
`:793`; P12 by `cmd/open-origin/startsignals_test.go:116-119`, `:176`, `:326`. A SIGHUP during the drain
is refused with a line (`refuseReloads`, `cmd/open-origin/serve.go:1364-1390`;
`cmd/open-origin/startsignals_test.go:228`), which no row states.

### The takeover exit

A taker's answer ends the loop through `takenOver`, not `drain`. Relative to the phases above it never
fails readiness, tells and closes the doors before the channels stop, closes SRT at once, stops the
channels at once, does not seal (the packs were committed before the answer), and drains delivery and
control after the channels. SM17 is the running node's end of the takeover before the answer; SM5 the
hand-off frames.

| ID | Phase | At | What changes | Held by | Seen as |
|---|---|---|---|---|---|
| SM3.T1 | the taker's answer ends the loop | `takenOver`, `cmd/open-origin/serve.go:931-932`; `cmd/open-origin/takeover.go:980` | the loop returns through `takenOver`, not `drain` | `cmd/open-origin/handoff_test.go:508` (the loop returns nil after the taker answered) | n/a |
| SM3.T2 | readiness stays unset | no `BeginDrain` in `cmd/open-origin/takeover.go:980-1035` | `/readyz` answers on the channels' states. Since #2684 (PR #2714; the user's decision of 2026-12-10), while a taker is on the hand-off socket (`restarter.handing`, from `began` to the exit) a transaction is refused 503 with `TakeoverRefusal`, `internal/monitor/transaction.go:487`, `:731` and a SIGHUP is refused with a WARN `reload refused: a takeover of this node is under way`; at `f60b28ae` a configuration write accepted then was answered 200 and not applied. A change committed between the taker's load and `began` is still applied and undone (ADR-0017 rule (g), a known limit) | `docs/adr/0017-takeover.md:142-145` (#2487, closed: readiness is not failed); the refusals (#2684, PR #2714): `TestATakeoverRefusesEveryTransactionUntilItEnds`, `internal/monitor/transaction_test.go:1496`, and `TestASIGHUPDuringATakeoverAppliesNothing`, `cmd/open-origin/reapply_test.go:171` | the 503 `refusal` and the WARN, for a write in the window |
| SM3.T3 | the doors are told draining, then closed at once, before the channels stop; a sender's session does not move, it reconnects to the taker | `cmd/open-origin/takeover.go:988-996`, `:997-1000` | without the close the doors would close only when `Serve` returns (`closeIngest`, `internal/output/listeners.go:755-759`), after delivery and control drained. That sessions do not move is ADR-0017's ("A takeover is seamless for `udp` and `rtp` input only") | `TestATakenOverNodeClosesItsDoorsBeforeItsChannelsStop`, `cmd/open-origin/takeoverexit_test.go:116` (#2668, PR #2718; probe SMsP5 survived at `f60b28ae`) | n/a |
| SM3.T4 | the channels stop at once, under `Quiesce`, not at a boundary | `StopAtOnce`, `cmd/open-origin/takeover.go:1013-1019`; `internal/hub/hub.go:379` | since #2770 (PR #2773) each channel is cancelled with the cause `hub.ErrTakenOver` (`internal/hub/hub.go:379`, `:387`), and its sink abandons the open position as an overrun stop does (SM1.C10): a reader of that position retries against the taker. At `f60b28ae` the sink completed it concealed | `cmd/open-origin/handoff_test.go:1646-1647`; the abandoned position (#2770, PR #2773): `TestATakenOverNodesStopAbandonsThePositionItWasWriting`, `internal/channel/takeoverstop_test.go:37` | n/a |
| SM3.T5 | no seal: the packs were committed before the answer (SM17.M2); after the answer the tier marks unwritten, writes the held unkept rows through and drops | `cmd/open-origin/takeover.go:546`, `:648-653` | the seal and its refusal belong to SM17 | `cmd/open-origin/handoff_test.go:519` (the tier asked `seal`, `drop`), `:649-652` | n/a |
| SM3.T6 | delivery, then control, drain after the channels; one INFO, exit 0 | `cmd/open-origin/takeover.go:1020`, the line `:1029-1034` | INFO `handed over to the process taking this node over; exiting` | the order: none, ADR-0017 states it (`docs/adr/0017-takeover.md:142`); the line, live: `internal/live/hlspull_takeover_live_test.go:34-37` (cmafposter); exit nil: `cmd/open-origin/handoff_test.go:508` | n/a |
| SM3.T7 | failure: a deadline overrun on the takeover exit (listeners force-closed) | `cmd/open-origin/takeover.go:1020-1033` | since #2665 (PR #2756) the hand-over INFO carries `phase` and `error` as `drain`'s line does (`drainPhase`, shared, `cmd/open-origin/takeover.go:1026-1030`); the exit still returns nil on an overrun, as at `f60b28ae` | `TestAHandOverThatOverranItsDrainSaysSoAsTheDrainDoes`, `cmd/open-origin/takeoverexit_test.go:533` | INFO `handed over to the process taking this node over; exiting` with `phase` and `error` (silent at `f60b28ae`, #2665) |
| SM3.T8 | failure: the taker answered and had not read what this node forwarded (`End` returns `ErrTakerStalled`); the node exits anyway | `cmd/open-origin/takeover.go:1001-1012` | since #2689 (PR #2762) the ERROR names the `datagrams` and `bytes` `End` discarded | `cmd/open-origin/handoff_test.go:2174-2176`; the sizes (#2689, PR #2762): `TestTheUntakeableEndSizesWhatItDiscards`, `cmd/open-origin/takeoverdiscard_test.go:24`, and `TestEndSizesTheDatagramsItDiscards`, `internal/ingest/handoff_test.go:785` | ERROR `the process taking this node over answered but had not read what this node forwarded`, with `datagrams` and `bytes` |
| SM3.T9 | a SIGTERM or SIGINT on the takeover exit is not read: the loop has returned and nothing reads the signals | `cmd/open-origin/serve.go:931-932`, `cmd/open-origin/takeover.go:980-1035` | refused, documented: `docs/adr/0017-takeover.md:187` | none (RD) | n/a |

### The flags

| ID | Flag | Set | Read |
|---|---|---|---|
| SM3.F1 | `Readiness.draining` (`internal/monitor/handler.go:41`) | P1; and P12 (`cmd/open-origin/serve.go:649`). Never on the takeover exit (SM3.T2) | `/readyz` (`internal/monitor/handler.go:523-525`); `Transactions.draining` (`internal/monitor/transaction.go:493`) |
| SM3.F2 | `CMAFIngestDoor.draining` (`internal/ingest/cmafingest.go:2605`) | P2; and SM3.T3 (`cmd/open-origin/takeover.go:989`) | `awaitRebind` `internal/ingest/cmafingest.go:2961`; the new-source check `:3587` (`established`, `:3571`); the truncation check `:3799` |
| SM3.F3 | `boundServer.draining`, a channel (`internal/output/listeners.go:92`) | P3 and P6, one per listener (`:727`) | each request through `drainingOf` (`internal/output/listeners.go:103`): a held past-end refusal is answered at once (#1932; `internal/output/programmeendhold_test.go:148-151`) |
| SM3.F4 | `Hub.closed` (`internal/hub/hub.go:116`) | P4, set at `internal/hub/hub.go:391`; and SM3.T4, through the same `stop` | `internal/hub/hub.go:312`; `internal/hub/reconcile.go:137`, `:548` |
| SM3.F5 | `Channel.stopping` (`internal/hub/channel.go:198`) | P4, and any stop (`Channel.stop`, `internal/hub/channel.go:352`) | `stopRequested` (`internal/hub/channel.go:204-208`): `supervise`, `backoff`, `Start` (`:277`) |
| SM3.F6 | `SRTDoor.draining` (`internal/ingest/srt.go:1134`) | P2; and SM3.T3 (`cmd/open-origin/takeover.go:992`) | `admit` (`internal/ingest/srt.go:1373`), at `:1402` |
| SM3.F7 | `ertmpKeyring.draining` (`cmd/open-origin/serve.go:3024`, wired at `:2999`) | P2; and SM3.T3 (`cmd/open-origin/takeover.go:995`) | each eRTMP publish after its handshake, through `ERTMPDoorOptions.Draining` (`internal/ingest/ertmp.go:799`), at `internal/ingest/ertmp.go:974` |

Held by, the flags: F1 live (`internal/live/drain_live_test.go:144`) and `cmd/open-origin/drain_test.go:836-838`;
F2 by `cmd/open-origin/drain_test.go:1086-1090`; F3 by `internal/output/programmeendhold_test.go:148-151`;
F4 by `internal/hub/drain_test.go:286`, `:331`; F5 by `internal/hub/drain_test.go:232`, `:331`; F6 by
`cmd/open-origin/drain_test.go:1097`; F7 by `cmd/open-origin/drain_test.go:1100`.

### What each door does to a live session, and to a new one

| ID | Door | Live session at the drain | New session during the drain | Held by | Open |
|---|---|---|---|---|---|
| SM3.D1 | eRTMP | kept: the accept loop keeps no set of connections (`internal/ingest/ertmp.go:878-894`). The session ends when its channel stops in P4, and the listener closes in P8. On the takeover exit it is dropped at the answer, before the channels stop (SM3.T3) | refused `draining` at publish, after the handshake (`internal/ingest/ertmp.go:974`, `RejectAction`), counted on `transport="ertmp"` | `internal/ingest/doordrain_test.go:74`; `internal/ingest/ertmpcanary_test.go:178` (the `draining` row); `internal/output/doors_test.go:272` (the doors close after the channel phase), `:340` (an open session does not spend delivery's deadline); the lane, `internal/live/drain_live_test.go:1204`, `:1225` (the channel lost no input, opened no filler and concealed nothing during the drain) | none (#1724, PR #1995) |
| SM3.D2 | CMAF-Ingest | kept: a POST in flight, and a publisher's next per-fragment POST, is delivered until its channel stops in P4, and `http.Server.Close` drops what is left in P8. A peer's cut inside a fragment after P2 is refused `fragment-malformed`, not a loss (`internal/ingest/cmafingest.go:3799`) | a new source, one that does not already publish that point with no wrong credential (`internal/ingest/cmafingest.go:3571`), is refused `draining` before routing (`:3587`), 503 with no Retry-After (`:732-733`), counted on `transport="cmaf-ingest"`; after P8 it is refused at TCP | `internal/ingest/doordrain_test.go:110`, `:136`; `internal/ingest/cmafdoor_test.go:783` (a publisher's next POST is delivered); `internal/ingest/cmafcanary_test.go:231` (the `draining` row); the lane | none (#1724, PR #1995) |
| SM3.D3 | SRT | kept: closed by the defer in SM3.P7, after `supervise` returns. A session ends when its channel stops in P4, and the rest when P7 closes the listener. On the takeover exit SRT closes at once (SM3.T3) | refused `draining` in `admit`, before the route is parsed (`internal/ingest/srt.go:1402`, REJ_CLOSE), counted on `transport="srt"`; `Serve` (`:1322`) keeps accepting until P7 | `internal/ingest/doordrain_test.go:25`; `internal/ingest/srtcanary_test.go:116` (the `draining` row); the lane | none (#1724, PR #1995) |
| SM3.D4 | UDP, RTP, SRT caller, hls-pull | no door: the feed is the node's own socket or fetch and ends with its channel in P4 (the branch returns when its context ends, `branch.run`, `internal/ingest/composite.go:788-824`) | not applicable | none; the drain lane skips udp (`internal/live/drain_live_test.go:1167`) | declined by the user, 2026-12-10 |

Illegal in the flags, reached: `Readiness.draining` set with every channel still running (P1 to P4, by
design: the node is being taken out of rotation while it finishes), `Hub.closed` set with a channel not
yet stopped (inside P4), a contribution door draining and still open (P2 to P8, by design since
#1724: each channel finishes its position on its own feed), and on the takeover exit a node exiting
with readiness never failed (SM3.T2, ADR-0017). Illegal, not reached: a channel installed after
`Hub.closed` (`TestAReconcileAfterStopStartsNothing`, `internal/hub/drain_test.go:250`).

## SM4. The missing span

A span is a run of grid positions a track did not produce, identified by (ConfigID, track, From).
`api.SegmentsMissing` rows with that key are its rows. **One row is open**: a reader extends it to its
own bound. **More than one row is closed**: the largest To is its exact extent. **An unkept span is
closed at its first row**, whatever its count (#2664, PR #2702). The writer's mirror of the state is
`fragmenter.missingFrom` (`internal/packager/fragment.go:772-778`): the From of the open span, or
`noSegment`. Since #2523 a second family of closed spans, `Unkept`, is written where the volume did not
keep a position (SM4.W8 to SM4.W14).

```mermaid
stateDiagram-v2
  [*] --> NoSpan
  NoSpan --> OpenOneRow: backstop rules a position missing (W1)
  NoSpan --> OpenOneRow: push jumps over unruled positions (W2)
  OpenOneRow --> OpenOneRow: backstop rules more, silent (W3)
  OpenOneRow --> ClosedTwoRows: a segment completes above missingFrom (W4)
  OpenOneRow --> ClosedTwoRows: the Configuration ends (W5)
  NoSpan --> EndedOneRow: Configuration ends with positions unreached (W5)
  EndedOneRow --> ClosedAtResume: a resume closes it at its own From (W6)
  NoSpan --> ClosedAtResume: a resume states the restart outage (W6)
  NoSpan --> NoSpan: taker beside a running predecessor (W7)
  NoSpan --> UnkeptClosed: ring lets go unwritten (W8)
  NoSpan --> UnkeptClosed: drain's last commit (W9)
  NoSpan --> UnkeptClosed: takeover answered (W10)
  UnkeptClosed --> AdoptedByTaker: W11
  NoSpan --> Unmarked: append refused (W12, W13)
  NoSpan --> Unmarked: SIGKILL or crash (W14)
  UnkeptClosed --> UnkeptOneRow: second append fails (C1)
```

| ID | Move | At | Held by | Open |
|---|---|---|---|---|
| SM4.W1 | **opens**, one row: the backstop rules a position missing with no span open. An overdue position that has media is not ruled missing (`produced`, `internal/packager/fragment.go:1339-1348`) | `Packager.CheckDeadlines` through `fragmenter.checkDeadline`, `internal/packager/fragment.go:1350-1352`; the row at `:1365-1369` (`spanOpenedThisCall`) | `internal/packager/fragment_test.go:1729` (one row while open) | none |
| SM4.W2 | **opens**, one row: a push jumps over positions nobody ruled on | `ruleSkipped`, `internal/packager/fragment.go:1383-1389`, called at `:1020` and `internal/packager/gop.go:269` | `internal/packager/handover_test.go:78` | none |
| SM4.W3 | **grows, silently**: the backstop rules more positions with the span open; no row, `missingFrom` unchanged | `Packager.CheckDeadlines` through `fragmenter.checkDeadline`, `internal/packager/fragment.go:1292-1310` (why), `:1358-1364` (what stays silent) | `internal/packager/fragment_test.go:1729`, `:1669` | none |
| SM4.W4 | **closes**, a second row: a segment completes above `missingFrom`; the extent is `[missingFrom, openSeg)`. `missingFrom` is cleared | `closeSegment`, `internal/packager/fragment.go:2038-2043` | `internal/packager/fragment_test.go:1831`, `:1839` | none |
| SM4.W5 | **closes or opens**, at the end of a Configuration: a span already open gets its second row. With none open and positions its last completion never reached, one row is written and the span stays open for its readers, bounded at the handover | `closeMissingSpan`, `internal/packager/fragment.go:1174-1192` (the one row `:1190`) | `internal/packager/fragment_test.go:1894` (an open span gets its second row); the none-open branch: probe SMsP4 killed (`internal/channel/frontier_test.go:469`, `internal/channel/resumedspans_test.go:255`) | none since #1725 (PR #1987): every reader bounds the one row at the handover (SM4.R1, SM4.R2) |
| SM4.W6 | **closes at a resume**: a resumed run writes the outage the restart itself is as two identical rows, and closes at its own From a span its predecessor left at one row. A From that holds an unkept row is closed already: no hole is adopted from it (#2664, PR #2702) | `unsettled`, `internal/channel/generation.go:1087-1130` (the one-row close, with its unkept test, `:1115`); `adoptedHoles`, `internal/output/writer.go:557-577` (two rows `:574`) | `internal/channel/resumedspans_test.go:283`, `:336-345`; `TestALoneUnkeptRowIsNotAnOpenSpanToTheResumingRun`, `internal/channel/loneunkept_test.go:17` | none |
| SM4.W7 | **states nothing** for a taker beside a predecessor that still runs: `unsettled` returns nothing while `predecessorRuns`, nor `killedBuilding` (#2264) | `internal/channel/generation.go:1088`, `:2728-2730`; `:1189` | `internal/channel/takeover_test.go:78-79` | none |
| SM4.W8 | **closes, unkept**: a position the ring lets go that no pack holds (a refused, failed or fenced write or commit, `unwrittenLocked`, `internal/store/spill.go:1520`; handed over by `takeUnwritten`, `:1539`, through the session, `internal/store/memory.go:651-673`) is logged by its writer as a closed span of two rows with `Unkept` (#2523) | `recordUnwritten`, `internal/output/writer.go:768-785` | `internal/store/unwritten_test.go:73-76`, `:97`, `:197`; `internal/output/unwritten_test.go:98-107` | none |
| SM4.W9 | **closes, unkept, at the drain's last commit** (SM3.P9): two rows per run | `Spill.Unwritten`, `internal/store/takeover.go:216-227`, to `MarkUnwritten`, `internal/output/writer.go:801-817` (`:808`) | `cmd/open-origin/drain_test.go:314`; `internal/output/unwritten_test.go:194` | none |
| SM4.W10 | **closes, unkept, at a takeover's answer**: the running node marks through its held log and writes the rows through (`WriteUnkept`) before the drop; a takeover refused at the seal or taken back marks nothing | `cmd/open-origin/takeover.go:642-653` | `cmd/open-origin/handoff_test.go:649-652`, `:655-657`, `:660-661` | none |
| SM4.W11 | the taker **adopts** the unkept spans the running node wrote after the taker loaded the log | `adoptUnkept`, `internal/timeline/takeover.go:164` | `cmd/open-origin/handoff_test.go:649-652` ("adopted at its release"); `internal/timeline/takeover_test.go:386` | none |
| SM4.W12 | failure: a writer's unkept span whose rows do not append is lost: one WARN, not tried again; a later process lists the positions with no gap mark | `internal/output/writer.go:780-784` | `internal/output/unwritten_test.go:65-68` | none |
| SM4.W13 | failure: the same loss at the last commit: `MarkUnwritten`'s error at the drain, or at a takeover `MarkUnwritten`'s or `WriteUnkept`'s; the same WARN (`unmarkedSpans`, `cmd/open-origin/serve.go:1535`) | `cmd/open-origin/serve.go:1528-1530`; `cmd/open-origin/takeover.go:649-651` | `TestADrainSaysWhenItsLastCommitsMarksDoNotReachTheLog`, `cmd/open-origin/drain_test.go:322`; `TestTheLastCommitAtATakeoverSaysWhenItsMarksDoNotReachTheLog`, `cmd/open-origin/takeoverexit_test.go:287`, two subtests (#2668, PR #2718) | none since #2668 |
| SM4.W14 | failure: a SIGKILL or a crash marks nothing: a position the ring still held unwritten is listed by the next process with no gap mark | `cmd/open-origin/serve.go:1521-1522` (the code comment) | refused, documented since #2669 (PR #2729): `docs/runbook.md:452-456` (A11, "If the node is killed while this has fired"); the record graded it RU | none |
| SM4.R1 | **read**: the manifests. An open span is extended to the smaller of the live edge and the backstop's frontier, `DeadlineGraceSegments` behind the view instant (or the published ruling); a closed span is read at its largest To; an unkept span at its first row's extent, never extended (#2664, PR #2702). A closed Configuration's open span is bounded at its handover | `missingSpans`, `internal/timing/projection.go:454-496` (the `s.rows == 1` test `:487`, which reads `!s.unkept` since #2664: `internal/timing/projection.go:487`), via `MissingSegments` `internal/timing/projection.go:425`, in `internal/hls/media.go:463` and `internal/dash/timeline.go:372` | `internal/timing/missingextent_test.go:40-44`, `:66`; `TestALoneUnkeptRowIsReadAtItsOwnExtent`, `internal/timing/missingextent_test.go:77`; `internal/timing/regrid_test.go:108`, `:113` | none |
| SM4.R2 | **read**: the catch-up route, through SM4.R1's rule: `timing.MissingSegments` (`internal/monitor/catchup.go:205`), with an ended Configuration's open span bounded at its successor's handover (`timing.FillHandovers`, `:185`) | `missingReader`, `internal/monitor/catchup.go:146`: `newMissingReader` `:158`, `within` `:195` | `internal/monitor/catchup_test.go:87`, `:92`; `internal/monitor/catchupspans_test.go:55`, `:59` (an ended Configuration's span stops at its handover), `:96` (a Configuration a successor took over wholly counts nothing) | none since #1725 (PR #1987) |
| SM4.R3 | **read**: the events listing folds the second copy of a closed span, the same key and extent at the same instant, into the first | `restatesSpan`, `internal/monitor/events.go:52-57` | `internal/monitor/events_test.go:201` (the route's events equal the window's rows less the second copy) | none |
| SM4.R4 | **read**: the events listing describes an unkept span as the volume's loss, not the track's, exempts it from the image-track resume-floor wording, and gathers each roll's unkept spans into one event (D-2523-4). It changes no row and does not decide open or closed | `describeUnkept`, `internal/monitor/events.go:141-142`, `:164-171`; `:134`; `unkeptGroups`, `:176-182` | `internal/monitor/missingrows_test.go:89`, `:93`, `:123`, `:127`, `:148`, `:199`, `:246`, `:262`, `:284` | none |

| ID | Combination | Reached | Held by | Open |
|---|---|---|---|---|
| SM4.C1 | an unkept span with one row: every writer appends two, and a second append that fails after the first landed leaves one (`recordClosed`, `internal/output/writer.go:825`, through `record` `:943-949`; `MarkUnwritten` `:808`) | reachable on a partial append failure. Since #2664 (PR #2702) every reader takes it at its first row's extent, so it is no longer read as open and extended (SM4.R1, SM4.W6). The residual, accepted by the user on 2026-12-10: an adopted hole's rows are written with `Unkept` false, so a lone adopted-hole row still reads open until the log closes | `TestAnUnkeptSpanMissingItsSecondRowIsNotExtended`, `internal/output/unwritten_test.go:256`; SM4.R1's and SM4.W6's tests | none (#2664 closed; the residual is the user's accepted limit) |

A span that closes with one row is the state a reader cannot tell from one still growing. At
`29f7f493` three readers decided open and closed separately (SM4.R1, SM4.R2 and `unsettled`, SM4.W6),
and SM4.R2 disagreed with the other two for an ended Configuration: that was #1725's premise. Since
#1725 the catch-up route reads through timing's rule, so two rules remain, timing's and `unsettled`,
and since #2664 both read an unkept span as closed at its first row.

Illegal in the types, reached: a one-row span in a Configuration that has ended (SM4.W5), which every
reader bounds at the handover since #1725 (SM4.R1, SM4.R2); a one-row unkept span (SM4.C1). A span that
opens and closes at one position (`openSeg == missingFrom`) is not closed by `closeSegment`
(`internal/packager/fragment.go:2038`): it stays open until the next completion. Illegal, not reached:
a span whose From is above the watermark (`unsettled` closes it at its own From if one ever is).

## SM5. The running node's half of the hand-off

The running node's side of the hand-off socket (`internal/ingest/takeover.go`, `Handoff`): it forwards
what its udp sockets read to the taker, waits for the same-cut gate and the taker's protocol version,
seals, and ends with the taker's answer or a refusal. SM17 is cmd's layer over the same exchange: the
outcomes and their lines. The state is a set of fields (`stalled`, `sealed`, `kept`, `version`,
`cutsOK`, `decided`, `answered`) plus three process-wide ones (`forwardingTo`, `paused`,
`ceasedReading`); none is an enum.

```mermaid
stateDiagram-v2
  %% SM5 running node's half
  [*] --> Forwarding: hand-off accepted (A1)
  Forwarding --> CutsAlike: every gated track cut alike (A2) / no track gated (A4)
  CutsAlike --> GatePassed: taker version equal (A3)
  Forwarding --> Refused: cut differs (A5) / version differs (A6) / bound expired (A7) / bad frame (A9)
  Forwarding --> TakerGone: connection ends (A8)
  Forwarding --> Stalled: frame not taken (A10)
  Stalled --> Stalled: Seal refused (A12)
  GatePassed --> Sealed: S sent (A11)
  Sealed --> Paused: frame not taken, reads paused (A13)
  Sealed --> Answered: A (A14)
  Paused --> Answered: A (A14)
  Sealed --> GoneAfterSeal: connection ends (A15)
  Paused --> GoneAfterSeal: connection ends (A15)
  Refused --> Closed: Refuse then Close (A16, A19)
  TakerGone --> Closed: Close (A19)
  Stalled --> Closed: Close (A19)
  GoneAfterSeal --> Closed: Close resumes reads (A19)
  Answered --> Ended: E sent, reads ceased (A17)
  Answered --> EndStalled: E not taken, reads ceased (A18)
```

| ID | Move | At | Held by | Seen as | Open |
|---|---|---|---|---|---|
| SM5.A1 | hand-off accepted → forwarding: the header and sockets are written, then this Handoff becomes the one every socket read forwards to (`forward` from udp `deliver`) | internal/ingest/takeover.go:212; internal/ingest/handoff.go:145-153; internal/ingest/udp.go:576-580 | internal/ingest/handoff_test.go:386 (forwarded datagrams reach the taker first, in order) | n/a | none |
| SM5.A2 | forwarding → cuts alike: a position both processes cut alike, per track; with GateOn every named track must agree, packaged here or not, and with none every track packaged here must | internal/ingest/takeover.go:291-310, :317-338 | internal/live/hlspull_takeover_live_test.go:49, :57 (gate passed on equal digests for every track before the seal) (live, cmafposter); unit: internal/ingest/handoff_test.go:428, :498 (not decided with one track of two) | n/a | none |
| SM5.A3 | cuts alike → gate passed only once the taker's 'V' equals HandoffVersion, in either order | internal/ingest/takeover.go:340-345, :349-360 | internal/ingest/handoff_test.go:1159, :1169 | n/a | none |
| SM5.A4 | GateOn with no track → cuts alike at once; the gate still waits for the version | internal/ingest/takeover.go:374-381 | internal/live/takeback_live_test.go:169 (udp active failed over to srt: the node seals and hands over; takeOverNode fails on a refusal) (live, ffmpeg); unit: internal/ingest/handoff_test.go:1159/:1169 with GateOn(nil); cmd/open-origin/handoff_test.go:1486 | n/a | none |
| SM5.A5 | failure: a position cut differently → gate decided against, refused before the seal | internal/ingest/takeover.go:297-301 | internal/ingest/handoff_test.go:436, :454 (the taker reads the refusal) | ERROR `the takeover is refused before the seal; this node runs on` (cmd/open-origin/takeover.go:526), plus `/api/streams` `node.restart.state` `refused` with this line as the reason when a press started it (internal/ingest/takeover.go:845). No live lane makes the cuts differ. | none |
| SM5.A6 | failure: the taker's version differs, or none came (first frame not 'V', or none by the bound) → refused before the seal | internal/ingest/takeover.go:228-229, :352-355, GiveUp :417-420 | internal/ingest/handoff_test.go:1174; cmd/open-origin/handoff_test.go:1499, :1503 | Same ERROR as SM5.A5, whose reason names `ErrHandoffVersion` and both versions. | none |
| SM5.A7 | failure: gate undecided at the same-cut bound → GiveUp refuses ("cut no position alike … within …") | internal/ingest/takeover.go:415-423 (caller cmd/open-origin/takeover.go:499-506) | internal/live/press_live_test.go:650-653 (`node.restart.reason` starts with GiveUp's text) (live, ffmpeg); also internal/live/takeback_live_test.go:191-192 (silent udp input); unit: internal/ingest/handoff_test.go:510 | `node.restart.reason`, and the ERROR `the takeover is refused before the seal`. | none |
| SM5.A8 | failure: the taker's connection ends before the gate is decided → ErrTakerGone | internal/ingest/takeover.go:222-227 | internal/live/takeback_live_test.go:84 (before-the-seal arm waits for the WARN) (live, ffmpeg) | WARN `the process taking this node over went away before it sealed; this node runs on` (cmd/open-origin/takeover.go:516). | none |
| SM5.A9 | failure: an unknown frame, or an unreadable 'V'/'C' body, from the taker → gate decided with that error | internal/ingest/takeover.go:235-257 | `TestABadFrameFromTheTakerDecidesTheGateWithItsError`, `internal/ingest/handoff_test.go:1315` (#2666, PR #2769) | the caller logs it as a refusal, ERROR `the takeover is refused before the seal; this node runs on` (cmd/open-origin/takeover.go:526), not as a taker gone | none since #2666 |
| SM5.A10 | failure: before the seal, a frame the connection cannot take whole → stalled, forwarding ends, gate decided ErrTakerStalled | `stallBeforeSeal`, `internal/ingest/takeover.go:537`, called from `send` (one method since #2665, PR #2756; `StallForwarding`, `internal/ingest/stallseam.go`, the tests' seam, calls it too, #2717) | internal/ingest/handoff_test.go:700, :703, :716 | WARN `stopped reading what this node forwards before it sealed` (cmd/open-origin/takeover.go:522) | none |
| SM5.A11 | gate passed → sealed: 'S' with the writer terms sent, then `sealed` set | internal/ingest/takeover.go:572-584 | internal/live/takeovergop_live_test.go:32; internal/live/hlspull_takeover_live_test.go:36 (live, ffmpeg); unit: internal/ingest/handoff_test.go:530 | n/a | none |
| SM5.A12 | failure: Seal on a stalled connection returns ErrTakerStalled and sends nothing | internal/ingest/takeover.go:495-497 | internal/ingest/handoff_test.go:706 | WARN `stopped reading what this node forwards before it was told the seal` (cmd/open-origin/takeover.go:587). | none |
| SM5.A13 | failure: after the seal, a frame not taken at once → it is kept and every socket read pauses (read deadlines set in the past) | internal/ingest/takeover.go:506-513, pauseReading :699-707 | internal/ingest/handoff_test.go:890, :954, :965, :1000; the lines: `TestAStallBetweenTheSealAndTheAnswerPausesTheReadsUntilTheTakerAnswers`, `internal/ingest/handoff_test.go:934`; `TestATakerGoneBetweenTheSealAndTheAnswerResumesTheReads`, `:1008`; `TestATakerThatStopsReadingAfterItAnswersIsSaidOnceAndTheNodeExits`, `cmd/open-origin/handoff_test.go:2114` | since #2665 (PR #2756): WARN `the process taking this node over stopped reading what this node forwards after the seal; this node pauses reading its udp sockets, …` as the reads pause, and one more as they end (SM5.A17) or resume (SM5.A19); `Handoff.LogTo` (`internal/ingest/takeover.go:476`). Silent at `f60b28ae`. What overflows a socket's kernel buffer meanwhile is dropped uncounted, as the line says | none since #2665 |
| SM5.A14 | sealed → answered: 'A' closes Answered with Err nil | internal/ingest/takeover.go:232-233 | internal/live/hlspull_takeover_live_test.go:36, :40 (taker answered, running node handed over) (live, cmafposter); unit: internal/ingest/handoff_test.go:741, :971 | n/a | none |
| SM5.A15 | failure: the taker goes after the seal without answering → Answered with ErrTakerGone | internal/ingest/takeover.go:222-227 | internal/live/takeback_live_test.go:84 (after-the-seal arm), :87 (live, ffmpeg); unit: internal/ingest/handoff_test.go:535, :1038 | WARN `went away before it answered; this node takes its writer terms back` (cmd/open-origin/takeover.go:638). | none |
| SM5.A16 | Refuse: forwarding stops; 'R' is sent if the connection takes it, else it is kept and never sent | internal/ingest/takeover.go:590-598 | internal/ingest/handoff_test.go:454 (arrives), :1089 (kept after a stall, never arrives) | n/a | This carries out the failure decided in SM5.A5–A9, A15; the lines named there are what an operator sees. |
| SM5.A17 | answered → ended: reads stop for good once every read under way is forwarded, then the kept frames and 'E' with Newest are sent. Newest is a lower bound: the newest packaged when End was called (#2689, PR #2762) | internal/ingest/takeover.go:637-667 | internal/ingest/handoff_test.go:367, :993; internal/ingest/sentend_test.go:37 | n/a; a pause that ends here says so (WARN `this node's udp socket reads, paused since a stall after the seal, end here: …`, `internal/ingest/takeover.go:646`, #2665) | `ceasedReading` is process-wide and never cleared; legal: End runs only on a hand-over, before the exit. A position this node cuts after 'E' is accepted and documented, no remedy (#2689's decision, item 6) |
| SM5.A18 | failure: End to a connection that cannot take it → connection closed, ErrTakerStalled, reads stay stopped; End counts the datagrams whose frame it could not send (`Discarded`, `internal/ingest/takeover.go:685`; #2689, PR #2762) | internal/ingest/takeover.go:650-665 | internal/ingest/handoff_test.go:758, :764; what End discards (#2689, PR #2762): `TestEndSizesTheDatagramsItDiscards`, `internal/ingest/handoff_test.go:785`, `TestEndCountsAFrameItsShortWriteEndsOnAsSent`, `internal/ingest/handoff_test.go:858`, and at the node `TestTheUntakeableEndSizesWhatItDiscards`, `cmd/open-origin/takeoverdiscard_test.go:24` | ERROR `the process taking this node over answered but had not read what this node forwarded; …` with `datagrams` and `bytes` (SM3.T8) | none |
| SM5.A19 | Close: forwarding ends, connection closed, paused reads resume | internal/ingest/takeover.go:763-774 | internal/ingest/handoff_test.go:1044; `internal/ingest/handoff_test.go:1008` (the resume's WARN) | n/a; a pause that resumes here says so since #2665 (PR #2756): WARN `this node resumes reading its udp sockets, paused since a stall after the seal: the process taking it over went away or did not answer within the drain timeout, or this node stops; …` (`internal/ingest/takeover.go:770`; the three causes, the user 2026-12-11) | none |

| ID | Combination | Reached | Held by | Open |
|---|---|---|---|---|
| SM5.A20 | sealed and stalled | unreachable-and-illegal: send's `if h.stalled` (internal/ingest/takeover.go:495) returns before `h.sealed = true` (:582), and stalled is set only on the not-sealed branch (:515) | internal/ingest/handoff_test.go:706 | none |
| SM5.A21 | kept frames with no seal | unreachable: `kept` is written only under `if h.sealed` (internal/ingest/takeover.go:506) | internal/ingest/handoff_test.go:700 (a stall before the seal decides the gate rather than keeping) | none |
| SM5.A22 | gate passed with the taker's version unseen or different | unreachable: decideLocked(nil) runs only under `h.version` (internal/ingest/takeover.go:342, :356-358) | internal/ingest/handoff_test.go:1159, :1174 | none |
| SM5.A23 | Seal while the gate is undecided or refused | the types allow it (Seal reads neither `decided` nor `gateErr`, internal/ingest/takeover.go:572-584); the caller's order keeps it out (cmd/open-origin/takeover.go:502-528) | cmd/open-origin/handoff_test.go:1380, :1397 (refused: the tier was never asked to seal) | The guard is in shard c's file. |
| SM5.A24 | forwarding ended by a hard write error (not would-block) with the gate undecided | reachable (internal/ingest/takeover.go:502-504): the gate is then decided only by `await`'s read error, and a Seal error other than a stall is dropped by the caller (cmd/open-origin/takeover.go:580 checks only ErrTakerStalled) | none | Nothing says the forwarding ended. The outcome shows later as the taker-gone WARN, if the peer has gone. Reached only with a half-closed peer; I found no harm. |

## SM6. The taker's half of the hand-off, and its queues

The taker's side (`internal/ingest/takeover.go`, `Taking`): it reads the running node's frames,
queues each forwarded datagram on its socket's queue, takes the seal, answers, and hands its queues
to its own readers once the running node's 'E' or the connection's end says the forwarding is over.
SM18 is cmd's layer. Each queue's reader edge is `queueState` (`internal/ingest/udp.go`).

```mermaid
stateDiagram-v2
  %% SM6 taker's half and its queues
  [*] --> VersionRefused: header of another version (B1)
  [*] --> Receiving: header and sockets
  Receiving --> Receiving: D queued (B3), C told (B2)
  Receiving --> Sealed: S (B4)
  Receiving --> EndedUnhanded: bad S (B5) / R (B6) / connection end (B8) / unknown frame (B16)
  Sealed --> Answered: Answer (B15)
  Sealed --> EndedUnhanded: R after seal (B7)
  Answered --> EndedUnhanded: R after seal (B7)
  Answered --> Handed: E (B12)
  Answered --> Unhanded: connection end, no E (B9, B13)
  Unhanded --> Handed: Hand (B10)
  Handed --> CaughtUp: newest packaged (B14)
  state Queue {
    [*] --> Open
    Open --> Open: queueGot (B17)
    Open --> SocketRead: ended handed, empty (B18)
    Open --> Stopped: ended unhanded or ctx done (B19)
  }
```

| ID | Move | At | Held by | Seen as | Open |
|---|---|---|---|---|---|
| SM6.B1 | failure: a header of another version, or none → Takeover returns ErrHandoffVersion after answering with its own 'V' | internal/ingest/handoff.go:242-254 | internal/ingest/handoff_test.go:1267, :1270 | ERROR `the takeover is refused before the seal; the running node runs on and this process exits` (cmd/open-origin/takeover.go:46). | none |
| SM6.B2 | each Cut but the first per track is told as 'C' until the answer | internal/ingest/takeover.go:998-1012 | internal/ingest/handoff_test.go:436, :447 (the alike case passes only if the first cut is not told) | n/a | none |
| SM6.B3 | a forwarded 'D' is queued on its socket's queue, in order | internal/ingest/takeover.go:830-838 | internal/ingest/handoff_test.go:386 | n/a | none |
| SM6.B4 | 'S' → Sealed, Outcome nil, terms set | internal/ingest/takeover.go:839-844 | internal/ingest/handoff_test.go:530 | n/a | none |
| SM6.B5 | failure: an unreadable 'S' body → Outcome is that error, queues ended unhanded | internal/ingest/takeover.go:840-842 | `TestABadFrameFromTheRunningNodeEndsTheTakeover`, `internal/ingest/handoff_test.go:1373` (#2666, PR #2769) | ERROR `the takeover ended before this node answered` (cmd/open-origin/takeover.go:235) | none since #2666 |
| SM6.B6 | failure: 'R' before the seal → Refused set, Outcome the refusal, queues ended unhanded | internal/ingest/takeover.go:845-855, stop :891-898 | internal/ingest/handoff_test.go:454 | ERROR cmd/open-origin/takeover.go:235, naming `the running node refused the takeover`. | none |
| SM6.B7 | failure: 'R' after the seal → Refused set, queues ended unhanded, Outcome stays nil | internal/ingest/takeover.go:845-855, :895 | cmd/open-origin/handoff_test.go:1109 | ERROR `the takeover ended before this node answered` (cmd/open-origin/takeover.go:235), which joins Refused(); see also cmd/open-origin/takeover.go:290. | none |
| SM6.B8 | failure: the connection ends before the seal → Outcome error, queues ended unhanded | internal/ingest/takeover.go:825-827, lost :905-908 | internal/ingest/handoff_test.go:713, :716 | ERROR `the takeover ended before this node answered` (cmd/open-origin/takeover.go:235). | none |
| SM6.B9 | the connection ends after the seal → queues stay open, marked unhanded, until Hand (since #2666, PR #2769, `lost` does only this after the seal) | `Taking.lost`, `internal/ingest/takeover.go:905-913` | internal/ingest/handoff_test.go:1103 | n/a | none |
| SM6.B10 | Hand after an unhanded end → queues ended handed | internal/ingest/takeover.go:920-925 | internal/ingest/handoff_test.go:774, :1108; cmd/open-origin/handoff_test.go:2466 | n/a | none |
| SM6.B11 | withdrawn (#2666, PR #2769; the user, 2026-12-10: delete it). The record's row read "the connection ends after the seal with Hand already called → queues handed at once" (`internal/ingest/takeover.go` lines 823-825 at `f60b28ae`; probe SMiP4 survived). It was dead in the caller's order: `Hand` runs only after `Ended`, which closes after `lost` has run. PR #2769 deleted the branch and the `handing` field | none at `b055d2f1` | none | n/a | none |
| SM6.B12 | 'E' → the running node's newest per track recorded, catch-up armed, queues handed, Ended | internal/ingest/takeover.go:856-872 | internal/ingest/handoff_test.go:993; internal/ingest/sentend_test.go:37 | n/a | none |
| SM6.B13 | Ended with no 'E' → SentEnd false | internal/ingest/takeover.go:964-968, :821 | internal/ingest/sentend_test.go:37 | n/a | none |
| SM6.B14 | CaughtUp closes once every track 'E' named has been packaged here | internal/ingest/takeover.go:1015-1030 | cmd/open-origin/handoff_test.go:1267, :1279 | n/a | none |
| SM6.B15 | Answer → 'A' sent; later cuts are not told | internal/ingest/takeover.go:1034-1044 | internal/ingest/handoff_test.go:741 | n/a | none |
| SM6.B16 | failure: an unknown frame from the running node → lost | internal/ingest/takeover.go:873-875 | `TestABadFrameFromTheRunningNodeEndsTheTakeover`, `internal/ingest/handoff_test.go:1373` (#2666, PR #2769: before the seal the outcome is the error; after it no outcome and the queues open until Hand) | silent after the seal: it reads as an end with no 'E', so the taker serves on with no line saying a frame was bad; before the seal, ERROR `the takeover ended before this node answered` (cmd/open-origin/takeover.go:235). Same-version peers do not send one; #2666 added no line | none |
| SM6.B17 | the reader takes a queued datagram first (queueGot) | internal/ingest/takeover.go:1124-1132; internal/ingest/udp.go:532-535 | internal/ingest/handoff_test.go:386, :1094 | n/a | none |
| SM6.B18 | queue ended handed and empty → queueHanded → the queue is dropped and the socket read from then on | internal/ingest/takeover.go:1133-1137; internal/ingest/udp.go:540 | internal/ingest/handoff_test.go:570 (handed=true reads the socket) | n/a | none |
| SM6.B19 | failure: queue ended unhanded, or ctx done → queueStopped → the reader reads nothing until ctx ends | internal/ingest/takeover.go:1136-1146; internal/ingest/udp.go:536-538 | internal/ingest/handoff_test.go:570 (handed=false reads nothing) | The reader itself says nothing. The process says ERROR `the takeover ended before this node answered` (cmd/open-origin/takeover.go:235). | none |

| ID | Combination | Reached | Held by | Open |
|---|---|---|---|---|
| SM6.B20 | a datagram pushed after its queue ended | unreachable: push drops it when done (internal/ingest/takeover.go:1096-1098) | none | searched internal/ingest/handoff_test.go and takeover tests for a push after the queue ended: none; the guard is internal/ingest/takeover.go:1096-1098 |
| SM6.B21 | 'E' before 'S' (queues handed, Outcome from the 'E' body, no terms) | the types allow it; only the protocol order keeps it out (End runs only after the answer, cmd/open-origin/takeover.go:1001; the taker answers only after a nil Sealed outcome, cmd/open-origin/takeover.go:196-240) | none | The taker has no guard of its own. |

## SM7. The hls-pull follower

Each hls-pull track's follower (`internal/ingest/hlspull.go`): `joined`, `waiting`, `rejoin`, `quiet`
and the session's `gone`. An audio track waits for its session's first video before it joins
(#2354, #2528); a track served nothing for its idle timeout leaves and rejoins at the newest (#1614);
every track quiet is the input gone (SM2's Lost).

```mermaid
stateDiagram-v2
  %% SM7 hls-pull follower
  [*] --> Unjoined
  Unjoined --> Waiting: audio before session's first video (C1)
  Waiting --> Waiting: woken by first video unit (C2)
  Waiting --> Joined: video offered or placed (C3)
  Unjoined --> Joined: first join, catch-up or newest (C3, C4)
  Waiting --> QuietUncounted: no media for 3T (C6)
  Waiting --> Idle: own playlist fails (C7)
  Joined --> Idle: nothing for 3T, counted (C5)
  Idle --> Joined: rejoin at newest, no catch-up (C10, C11)
  state Session {
    [*] --> Live
    Live --> Gone: every track quiet, Lost (C8)
    Gone --> Live: a unit offered, Reconnected (C9)
  }
```

| ID | Move | At | Held by | Seen as | Open |
|---|---|---|---|---|---|
| SM7.C1 | an audio's first load, with a declared video, before its session's first video (arrival time: the first unit offered; PDT: the first placement) → waiting, nothing fetched, next load at T/2 | internal/ingest/hlspull.go:1490-1492; waits :2164-2173 | internal/ingest/hlspullmove_test.go:241; internal/ingest/hlspullheld_test.go:244 | n/a | none |
| SM7.C2 | a waiting arrival-time audio is woken by its session's first video unit | internal/ingest/hlspull.go:1942-1946; wake :1397-1411; sleep :1379-1391 | internal/ingest/hlspullheld_test.go:326, :344 | n/a | none |
| SM7.C3 | waiting → joined at its video's first position still in time, else at its newest | internal/ingest/hlspull.go:1498-1499, withVideo :2202-2220 | internal/ingest/hlspullmove_test.go:274; internal/ingest/hlspulljoin_test.go:201, :212, :220; internal/ingest/hlspullheld_test.go:277 | n/a | none |
| SM7.C4 | a track's first join in a session on a resumed channel starts at the catch-up | internal/ingest/hlspull.go:1502-1504 | internal/ingest/hlspullheld_test.go:306; internal/ingest/catchup_test.go:232 | n/a | none |
| SM7.C5 | failure: a joined track served nothing for 3·T → unjoined, quiet, counted idle, WARN once per silence | internal/ingest/hlspull.go:1786-1803 | internal/live/hlspull_live_test.go:692 (each track counted idle once) (live, cmafposter); unit: internal/ingest/hlspull_test.go:1868, :1874 | `open_origin_ingest_refusals_total{reason="idle",transport="hls-pull"}` and WARN `an hls-pull track was served nothing for its idle timeout`. | none |
| SM7.C6 | failure: a waiting audio goes quiet uncounted, so only its video's idle reports the input gone | internal/ingest/hlspull.go:1794 | internal/ingest/hlspullmove_test.go:259, :310, :314; internal/ingest/hlspulljoin_test.go:372 | silent | Silent by decision (#2354): its playlist was served. Once its video is idle the input is still said gone (SM7.C8). |
| SM7.C7 | failure: a waiting audio whose own playlist fails is counted idle (waiting cleared at every load) | internal/ingest/hlspull.go:1456 | internal/ingest/hlspullmove_test.go:346; internal/ingest/hlspulljoin_test.go:389 | `open_origin_ingest_refusals_total{reason="idle"}`, and the idle WARN. | none |
| SM7.C8 | failure: every track quiet → the input is gone: SourceLost `playlist.unreachable`, once | internal/ingest/hlspull.go:1805-1821 | internal/live/hlspull_live_test.go:683 (gone once across one outage) (live, cmafposter); unit: internal/ingest/hlspull_test.go:1871 | WARN `every track of an hls-pull input was served nothing for its idle timeout; the input is reported gone`. | none |
| SM7.C9 | gone → back: the first unit offered says SourceReconnected `playlist.recovered`, once | internal/ingest/hlspull.go:1984-1993 | internal/live/hlspull_live_test.go:686 (live, cmafposter); unit: internal/ingest/hlspull_test.go:1882 | n/a | none |
| SM7.C10 | idle → rejoin at the newest, not at its video's position | internal/ingest/hlspull.go:1514 (set), :2205 (guard) | internal/ingest/hlspulljoin_test.go:265 (**probe SMiP5 KILLED**); internal/ingest/hlspull_test.go:1936, :1941 | n/a | none |
| SM7.C11 | idle → rejoin skips the catch-up on a resumed channel | internal/ingest/hlspull.go:1502 | `TestAnIdleRejoinDuringACatchUpJoinsAtTheNewest`, `internal/ingest/hlspull_test.go:1965` (#2666, PR #2769) | n/a | none since #2666 |

| ID | Combination | Reached | Held by | Open |
|---|---|---|---|---|
| SM7.C12 | waiting and joined | unreachable: waiting is written as `!f.joined && f.waits(...)` (internal/ingest/hlspull.go:1490) and cleared at every load (:1456) | none | Nearly equivalent: `waits` is false after the session's first video anyway. |
| SM7.C13 | the input gone while a track is not quiet | reachable and legal: an item served with no unit offered clears quiet (internal/ingest/hlspull.go:1908), while `recovered` runs only on an offered unit (:1948) | none | No second Lost: one Lost per outage holds (`internal/live/hlspull_live_test.go:683` covers the whole outage, not this pair) |

## SM8. A resumed channel's catch-up

A resumed channel's hls-pull input fetches from where the volume stopped up to the listing's edge
before it follows live (#2520). Two copies run it: `Frontier` on a PDT anchor and `Arrivals` on an
arrival-time one (`internal/ingest/frontier.go`); each is held separately. Its state is `resumed`,
`over`, `caught` and `wait`. Since #2665 (PR #2756) every end goes through `end(reason)` and logs one
INFO, `the resumed channel's catch-up ended` with `reason` (`internal/ingest/frontier.go:91-100`); at
`f60b28ae` no end was logged.

```mermaid
stateDiagram-v2
  %% SM8 resumed channel's catch-up (Frontier and Arrivals)
  [*] --> NotResumed
  NotResumed --> NotResumed: CatchUp declines (D2)
  NotResumed --> Armed: Resume (D1)
  NotResumed --> Over: Disarm (D10)
  Armed --> Over: Disarm before any join (D7)
  Armed --> Catching: first join on the carrying input (D3, D8)
  Catching --> Over: every track at its edge (D4)
  Catching --> Over: fetch W behind its listing (D5)
  Catching --> Over: configured track never joined (D6)
```

| ID | Move | At | Held by | Seen as | Open |
|---|---|---|---|---|---|
| SM8.D1 | not resumed → armed: Resume sets the start, the configured tracks, lossTimeout and, since #2665 (PR #2756), the logger its end is told to | internal/ingest/frontier.go:286; Arrivals :664-665 | internal/ingest/catchup_test.go:66, :305 | n/a | none |
| SM8.D2 | not resumed, over, or a non-carrying view → CatchUp declines | internal/ingest/frontier.go:331-333, :323-328; Arrivals :712-714, :705-710 | internal/ingest/catchup_test.go:154, :158, :383, :387 | n/a | none |
| SM8.D3 | armed → catching: a track's first join starts at the latest of three bounds, is registered, and holds every configured track not yet joined | internal/ingest/frontier.go:334-345; Arrivals :715-740 | internal/ingest/catchup_test.go:45, :66, :285, :305, :435, :478 | n/a | none |
| SM8.D4 | catching → over once every listed track has fetched its listed edge and every configured track joined, for the clock's life. A segment counts once its units have left the input's buffer (`hlsSession.tell`, #39) | internal/ingest/frontier.go:373-385; Arrivals :805-811 | internal/ingest/catchup_test.go:93, :99, :341, :351, :440, :483; `TestACatchUpHoldsTheClockUntilItsMediaIsPassedOn`; the line: `TestACatchUpsEndIsLoggedWithItsReason`, `internal/ingest/catchup_test.go:532` | INFO `the resumed channel's catch-up ended` `reason=caught-up` (#2665, PR #2756; silent at `f60b28ae`) | none |
| SM8.D5 | failure: catching → over when the fetch stands more than W behind its listing (the origin outruns it) | internal/ingest/frontier.go:233-240; Arrivals :795 | internal/ingest/catchup_test.go:129, :134, :367, :371; `internal/ingest/catchup_test.go:532` | INFO `the resumed channel's catch-up ended` `reason=outrun` (#2665, PR #2756; silent at `f60b28ae`); the follower's `left` WARN follows only if sequences have left the playlist | none since #2665 |
| SM8.D6 | failure: a configured track that never joined within lossTimeout after the others reached their edge → over | internal/ingest/frontier.go:203-205; Arrivals :850-852 | internal/ingest/catchup_test.go:449, :452, :494, :498; `internal/ingest/catchup_test.go:532` | INFO `the resumed channel's catch-up ended` `reason=track-never-joined` (#2665, PR #2756; silent at `f60b28ae`); the filler gives that track up after its own lossTimeout | none since #2665 |
| SM8.D7 | failure: Disarm when the channel opened on something else before any track joined → over; a running catch-up goes on | internal/ingest/frontier.go:299-311; Arrivals :675-686; caller internal/channel/sink.go:1360-1361 | internal/ingest/catchup_test.go:512, :518, :525; `internal/ingest/catchup_test.go:532`; `TestAResumedChannelsCatchUpEndIsToldByTheClockThatHoldsIt`, `internal/channel/catchupfrom_test.go:279` | INFO `the resumed channel's catch-up ended` `reason=disarmed`, only when a catch-up was armed, had not ended and no track had joined (#2665, PR #2756; silent at `f60b28ae`). The volume's gap stays a missing span. On a PDT anchor only the Frontier logs (`resumeCatchUp`, `internal/channel/stages.go`) | none since #2665 |
| SM8.D8 | a hot standby's view neither starts nor moves the catch-up | internal/ingest/frontier.go:323-328, :362-367; Arrivals :705-710, :770-775 | internal/ingest/catchup_test.go:392, :403 | n/a | Lines approximate within each function. |

| ID | Combination | Reached | Held by | Open |
|---|---|---|---|---|
| SM8.D9 | over with tracks still catching | unreachable: every write of `over` clears `caught`, Disarm sets it only with `caught` empty (internal/ingest/frontier.go:305; :680), and CatchUp declines once over | internal/ingest/catchup_test.go:99, :525 | none |
| SM8.D10 | over and not resumed | reachable (Disarm on a channel never resumed) and legal: CatchUp declines either way | none | Harmless. |

## SM9. The SRT door's deferred bind

A taker's SRT door is built unbound and binds the running node's port once the hand-off passes it
(`internal/ingest/srt.go`, `BindLater`, `listen`, `listener`, `ready`).

```mermaid
stateDiagram-v2
  %% SM9 SRT door deferred bind
  [*] --> Unbound: BindLater (E1)
  Unbound --> Bound: Bind (E2)
  Unbound --> BindFailed: Bind error (E3)
  Unbound --> ClosedUnbound: Close (E4)
```

| ID | Move | At | Held by | Seen as | Open |
|---|---|---|---|---|---|
| SM9.E1 | BindLater → the door is built unbound: Addr is the configured address and Serve waits on `ready` | internal/ingest/srt.go:1247-1251, :1322 | internal/ingest/srtbuffer_test.go:201 | n/a | none |
| SM9.E2 | unbound → bound: Bind binds once and closes `ready` | internal/ingest/srt.go:1258-1268 | internal/ingest/srtbuffer_test.go:207, :210 | n/a | none |
| SM9.E3 | failure: a later Bind fails → no listener, `ready` closed, Serve returns nil, never retried (the user's decision on #2665: no retry) | internal/ingest/srt.go:1264-1266, :1324-1329 | the line: `TestATakerWhoseSRTDoorCannotBindSaysItServesOnWithNone`, `cmd/open-origin/handoff_test.go:1159` (#2665, PR #2756); the eager path's refusal: internal/ingest/srtbuffer_test.go:197 | ERROR `the srt door could not take the running node's port; this node serves on with no srt door, and does not retry the bind` (cmd/open-origin/takeover.go:336); whether a metric shows it is not determined | none since #2665 |
| SM9.E4 | Close before Bind → Serve returns nil and a later Bind binds nothing | internal/ingest/srt.go:1306-1310, :1259-1261 | internal/ingest/srtbuffer_test.go:224 | n/a | none |
## SM10. A committing spill pack

A spill pack that rolls leaves `open` for `committing`, and four bools say where it stands: `settled`,
`committed`, `evicted` and `released` (`internal/store/spill.go:1352-1361`), with `done` closed once its
books are settled. All are set in `finishCommit`, `EvictPartition` and a release. Since #2688 (PR
#2703) an eviction a held tier is asked for is kept, in order with its other held writes, and made at
`Release` (SM16; `TestAnEvictionAHeldTierPassedOverIsMadeAtTheRelease`,
`internal/store/takeover_test.go:783`).

```mermaid
stateDiagram-v2
  [*] --> Open
  Open --> HoleAdmitted: roll of a refused pack (M2)
  Open --> Committing: roll (M1)
  Committing --> Evicted: EvictPartition before settled (M4)
  Committing --> Released: namespace released (M5)
  Evicted --> EvictedReleased: released (C3)
  Committing --> Stalled: fsync never returns (F4)
  Stalled --> Committing: fsync returns
  Committing --> Committed: syncs land (M3)
  Committing --> Refused: sync or close fails (F1)
  Committing --> Refused: fenced (F2)
  Evicted --> Unlinked: commit lands (M4)
  EvictedReleased --> Unlinked: commit lands, unreported (C3)
  Released --> CommittedQuiet: syncs land (M5)
  Released --> RefusedQuiet: commit fails (F3)
  Committed --> Done: done closed (M6)
  Refused --> Done: M6
  Unlinked --> Done: M6
  CommittedQuiet --> Done: M6
  RefusedQuiet --> Done: M6
  Done --> [*]
```

| ID | Move | At | Held by | Seen as | Open |
|---|---|---|---|---|---|
| SM10.M1 | **rolls**: an open pack not refused leaves `open` for `committing`, unsettled, with its commit on a goroutine of its own | `commitLocked`, `internal/store/spill.go:1309-1341`; `committingPack`, `:1346-1366` | `internal/store/spillroll_test.go:167` (a Get waits while the pack commits), `:176` | n/a | none |
| SM10.M2 | failure: a refused pack at its roll enters no commit; the hole is admitted by raising the floor past the partition | `internal/store/spill.go:1312-1333` | `internal/store/spill_test.go:735`, `:742`, `:747` | `open_origin_spill_packs_refused_total` (`refuseLocked` reports `PackRefused`, `internal/store/spill.go:1498`) | none |
| SM10.M3 | **settles committed**: both syncs land and the file closes: `settled`, `committed`, resident books grow, `PackWritten` | `internal/store/spill.go:1409`, `:1426-1434`, `:1450` | `internal/store/spill_test.go:680`; `internal/store/spillroll_test.go:108` (two syncs) | n/a | none |
| SM10.F1 | failure: the commit fails (a sync, or the close): unlinked, settled, not committed, floor raised past the partition, positions recorded unwritten, `PackRefused` | `internal/store/spill.go:1396-1404`, `:1420-1425`, `:1446-1448` | `internal/store/commitlag_test.go:68`, `:78`; `internal/store/unwritten_test.go:197` (row "a failed commit") | `open_origin_spill_packs_refused_total` | none |
| SM10.F2 | failure: a commit under a term another process took writes nothing (`fence`): as SM10.F1, and no commit cost is timed | `internal/store/spill.go:1391-1393`, `:1406` | `internal/store/fence_test.go:106`, `:112`, `:115`; `internal/store/spill_test.go:913` | `open_origin_spill_packs_refused_total` | none |
| SM10.F3 | failure: a commit that fails after its namespace was released: unlinked, and nothing is reported, no floor raised and no position marked unwritten. Legal by the field comment (`internal/store/spill.go:1359-1362`): the release already deleted the books and the series | `internal/store/spill.go:1421-1425`, `:1443` | none | silent; declined by the user, 2026-12-10 | none |
| SM10.F4 | failure: a commit that never returns holds a Get for its partition without bound and keeps the ring's partitions past the hot tail | `internal/store/spill.go:611-621`; `internal/store/partition.go:426-436` | `internal/store/commitlag_test.go:113`; `internal/store/spillroll_test.go:167` | `open_origin_partition_held_by_commit` (`docs/runbook.md:861`) | none |
| SM10.M4 | **evicted while committing**: `EvictPartition` reaching a pack not yet settled sets `evicted` and leaves it; `finishCommit` then unlinks it, takes its bytes off and reports nothing | `internal/store/spill.go:737-741`; `:1415-1419`, `:1443` | `internal/store/spillroll_test.go:209`, `:212` (probe SMsP1, flaky by the script, killed by this test in both runs) | n/a | none |
| SM10.M5 | **released while committing**: a release of the namespace sets `released` on its committing packs; the commit then moves no books, gauge, cost or Reporter | `internal/store/spill.go:997-1001`; `:1406`, `:1422`, `:1430-1437`, `:1443` | `internal/store/spillroll_test.go:314`, `:318`; `internal/store/spill_test.go:930`; probe SMsP2 killed | n/a | none |
| SM10.M6 | **done**: the pack leaves `committing` and `done` closes once its books are settled; the waiters are Get, the seal, Settle (`waitCommits`) and `sealChannel` | `internal/store/spill.go:1379-1382`; Get `:620-625`, the seal `:889-897`, `:1458-1472`, `:932` | `internal/store/spillroll_test.go:172-178` (Get answers once the commit lands); `internal/store/spill_test.go:1000` | n/a | none |
| SM10.R1 | read: the seal counts only packs whose commit is `committed`; refused or failed ones are not counted. Since #2685 (PR #2707) it also does not count a pack refused before the seal among the packs it must commit, so a full volume no longer fails the seal (SM17.F4) | `internal/store/spill.go:889-896` | `internal/store/spill_test.go:747`; `internal/store/fence_test.go:106`; `TestASealPassesOverAPackTheQuotaRefused`, `internal/store/sealrefused_test.go:16` (#2685, PR #2707) | n/a | none |
| SM10.G1 | guard: a create at a path whose pack is still committing and unsettled steps past it rather than truncating it. Reachable only if a partition's path is created again inside its commit window (a re-admitted or resumed namespace) | `occupiedLocked`, `internal/store/spill.go:1196-1203` | `TestACreateStepsPastAPackStillCommittingAtItsPath`, `internal/store/spillroll_test.go:330` (#2668, PR #2718; probe SMsP3 survived at `f60b28ae`) | n/a | none since #2668 |

| ID | Combination | Reached | Held by | Open |
|---|---|---|---|---|
| SM10.C1 | `committed` and not `settled` | unreachable: `committed` is written only after `settled`, in one hold of `mu` (`internal/store/spill.go:1409`, `:1433`); readers take `mu` (`:893`), an equivalent site | none: no test is possible | declined by the user, 2026-12-10 |
| SM10.C2 | `evicted` and `committed` | unreachable: `finishCommit`'s switch takes the evicted case first and never sets `committed` there (`internal/store/spill.go:1414-1419`) | `internal/store/spillroll_test.go:212` (an evicted pack is never reported written) | none |
| SM10.C3 | `evicted` and `released` | reachable and legal: the evicted case unlinks and credits the node total, and nothing is reported (`internal/store/spill.go:1415-1419`, `:1435`, `:1443`) | none | declined by the user, 2026-12-10 |
| SM10.C4 | `settled` while still in `committing` | reachable between the books (`internal/store/spill.go:1409`) and the deferred Delete (`:1381`). `EvictPartition` and `occupiedLocked` treat it as an ordinary file (`:737`, `:1197`); `SealBound` (`:835`) and `committingPartition` (`:976-986`) count it by presence. Legal: the presence count only keeps a ring partition one roll longer, or a bound one pack higher | none | none |

## SM11. The timing reference's epoch and step wait

The timing stage's reference track can hold its run and park every other track's units while it
waits: for a rate to fit across an out-of-band parameter-set epoch (`epoch`, #1864), or for the next
position's first unit after a stepped IDR that snapped behind placed media (`step`, #2149). The kind is
`waitKind` (`internal/timing/stage.go`), with `givenUp` naming a wait already abandoned. Rows SM11.F1 to
SM11.F4 are silent by the user's decline of 2026-12-10: the epoch wait's give-ups are tested and their
break is seen as a re-anchor or a Configuration.

```mermaid
stateDiagram-v2
  title SM11 the reference's wait
  [*] --> none
  none --> epoch: run Reconfigured on an OOB epoch, rate fit undecided (M1)
  epoch --> none: next unit fits a rate (M3)
  epoch --> none: next unit fits none, IDR breaks alone (M4)
  epoch --> none: given up, arrival lapse (F1)
  epoch --> none: given up, parked at bound (F2)
  epoch --> none: given up, session lost (F3)
  epoch --> none: given up, input closed (F4)
  none --> step: stepped IDR snaps behind placed media (M5)
  step --> none: next position's first unit (M6)
  step --> none: reference holds no run (M8)
  step --> none: given up in hold (F5)
  step --> none: given up, input closed (F6)
  epoch --> step: given-up epoch's break starts a step wait (C1)
  note right of step: pacer holds (M7). Parked units wait under epoch and step (M2)
  none --> abandoned: unpark send fails (F7)
```

| ID | Move | At | Held by | Seen as | Open |
|---|---|---|---|---|---|
| SM11.M1 | none → epoch: the reference's held run is judged Reconfigured on an out-of-band parameter-set epoch, `rateAcrossEpoch` is Undecided, `givenUp` is none (#1864) | written at `internal/timing/stage.go:2160`, guard at `:2155` | `internal/timing/rate_test.go:1056` (audio past the epoch is not sent on the old anchor), `:1214` | n/a | none |
| SM11.M2 | epoch or step: another track's unit is parked, not sent | `internal/timing/stage.go:1490-1491` | `internal/timing/rate_test.go:1056`, `:1119` | n/a | none |
| SM11.M3 | epoch → none: the reference's next plausible unit fits a rate across the epoch (Rerated, no break) | `internal/timing/stage.go:1502`; also judgeHeld `:2160` with a decided verdict | `internal/timing/rate_test.go:1221` (a halved rate gives 1 reconfigure, 0 re-anchors) | n/a | none |
| SM11.M4 | epoch → none: the reference's next unit leaves no rate to fit; endWait breaks the IDR alone and the unit follows it | `internal/timing/stage.go:1495-1500` | `internal/timing/rate_test.go:1116`, `:1119`, `:1217` | n/a | none |
| SM11.F1 | epoch given up by arrival: a parked unit arrives more than maxArrivalGap (one segment) after the epoch's IDR; endWait judges with givenUp=epoch, Reconfigured as before #1864 | `internal/timing/stage.go:1492`, epochLapsed `:2280-2287`, endWait `:2320-2332`. No log line or counter names the given-up wait; only the break it makes is seen | `internal/timing/rate_test.go:258`, `:281` | silent | none |
| SM11.F2 | epoch given up by memory: parked reaches the reference's suspectBound | `internal/timing/stage.go:2282`. Invariant B5 (`internal/timing/invariants.go:266`) checks it only when TimingInvariants is on, which is off by default | `internal/timing/rate_test.go:338` | silent | none |
| SM11.F3 | epoch given up at a lost session's tick (no arrival for lostAfter) | `internal/timing/pacing.go:160` | `internal/timing/rate_test.go:406` | silent | none |
| SM11.F4 | epoch given up when the input closes | flush, `internal/timing/stage.go:3062` | `internal/timing/rate_test.go:1269`, `:1272` | silent | none |
| SM11.M5 | none → step: a stepped reference IDR whose snap lands behind placed media waits for the next position's first unit (steppedOffLattice, #2149) | `internal/timing/reanchor.go:635-640` | `internal/timing/stepwait_test.go:110-117`; `internal/timing/rate_test.go:886`, `:895`, `:924`; **probe SMtP6 KILLED** | n/a | none |
| SM11.M6 | step → none: the next position's first unit arrives, reanchor runs again with wait false, and the map moves at the lattice IDR | `internal/timing/reanchor.go:638` | `internal/timing/rate_test.go:886` (the Boundary sits on the lattice IDR); SMtP6 KILLED | n/a | none |
| SM11.M7 | step: the reference's units are held as the run, and the pacer releases nothing on arrivals or on the wall clock's ticks | `internal/timing/stage.go:1779`, `:2085-2091`; `internal/timing/pacing.go:115`, `:166` | `internal/timing/stepwait_test.go:114` (nothing goes out inside the stall), `:107` | n/a | none |
| SM11.M8 | step → none: the reference holds no run any more | `internal/timing/stage.go:1487-1489` | none: no path reaches it, by a bounded search of every caller of `take` (#2727, PR #2735), so no test can; kept as defence with a comment saying so | n/a | none (defence, #2727) |
| SM11.F5 | step given up in hold: the session skipped the loss, the run reached its bound, or a unit does not continue the run; endWait breaks as before steppedOffLattice | `internal/timing/stage.go:2085-2098` | `TestAStepWaitGivenUpBreaksOnItsSteppedIDR`, `internal/timing/stepwait_test.go:176` (#2667, PR #2728: each give-up breaks on the stepped IDR, every unit placed or counted) | silent: no line names the given-up wait; only the break it makes is seen | none |
| SM11.F6 | step given up when the input closes, after any epoch wait, in that order | `internal/timing/stage.go:3059-3062` | `TestAStepWaitGivenUpBreaksOnItsSteppedIDR`, `internal/timing/stepwait_test.go:176`, its input-closing subtest (#2667, PR #2728) | silent, as SM11.F5 | none |
| SM11.F7 | a send fails while unparking (only a cancelled context): the rest of parked goes to unsent, and abandon counts it on StageEdge | `internal/timing/stage.go:2340-2347`, `:3093` | none found | `open_origin_dropped_units_total{edge="timing"}` | none |

| ID | Combination | Reached | Held by | Open |
|---|---|---|---|---|
| SM11.C1 | waits=step while givenUp=epoch: reachable. An epoch given up judges its run again, and that break may start a step wait, because `internal/timing/reanchor.go:635` excludes only givenUp=step. Legal: flush ends the epoch wait and then the step wait | `internal/timing/stage.go:3059-3062` comment states it | none found | none |
| SM11.C2 | waits=epoch with givenUp≠none: unreachable and illegal | not probed | guard `internal/timing/stage.go:2155` (`s.givenUp == waitNone`); no test reads givenUp | none |
| SM11.C3 | waits=step with givenUp=step: unreachable and illegal | not probed | guard `internal/timing/reanchor.go:635` (`s.givenUp != waitStep`); no test | none |
| SM11.C4 | parked above the reference's suspectBound under either wait: unreachable, by epochLapsed's count, which `internal/timing/stage.go:1492` asks whatever the wait's kind | weakest part: only the epoch wait is tested; a step wait's parked bound is not | `internal/timing/rate_test.go:338` | none |

## SM12. The map a restart, takeover or catch-up adopts

At its first IDR a restarted, taken-over or catching-up channel's timing stage either keeps the
anchor the channel's log left (`kept`) or derives one afresh (`internal/timing/framerate.go`, `adopt`).
`takeover`, `catchUp` and `kept` (`internal/timing/stage.go`) carry it; a takeover whose first IDR is
mid-position on the kept map defers `lockGrid` until one that opens a position on it
(`awaitsKeptBoundary`, #2476, #2479), which no enum names.

```mermaid
stateDiagram-v2
  title SM12 the adopted map
  [*] --> notBuilt
  notBuilt --> awaitingKeptBoundary: takeover, first IDR mid-position (M4)
  awaitingKeptBoundary --> kept: on-map IDR found, passed-over GOPs dropped (M4, F6)
  awaitingKeptBoundary --> derived: d by arrival or MaxHeld (F5)
  notBuilt --> kept: IDR continues the log's map (M1, M2 takeover, M3 catch-up)
  notBuilt --> derived: drift past tolerance (F1)
  notBuilt --> derived: off a boundary (F2)
  notBuilt --> derived: no drift (F3)
  notBuilt --> derived: other grid or no arrival (F4)
  kept --> keptCatchingUp: CatchUp(arrival) true (M7)
  keptCatchingUp --> kept: CatchUp(arrival) false (M7)
  kept --> notKept: re-anchor (M8)
  kept --> notKept: same-map release remeasured (M9)
  keptCatchingUp --> notKept: re-anchor (M8)
  kept --> notKept: late ReferenceVideo IDR re-anchors a takeover, refused at the gate (C4)
  note right of kept: judgedFrom opened drift (M5); takeover spares video legs' first units (M6)
```

| ID | Move | At | Held by | Seen as | Open |
|---|---|---|---|---|---|
| SM12.M1 | not built → kept: adopt keeps the map the log left, sets kept=true, and keeps the drift the map opened with | `internal/timing/framerate.go:256-273` (log `:262`, kept `:273`), `:375`; INFO `timing: kept the anchor the channel's log left` | `internal/live/spill_live_test.go:903` (restart), `internal/live/takeovergop_live_test.go:34` (takeover); also U `internal/timing/adopt_test.go:56-61` (live, ffmpeg) | n/a | none |
| SM12.F1 | not built → derived: the first IDR sits further than DriftTolerance from the opening drift (no takeover, no catch-up) | `internal/timing/framerate.go:351-357` | `internal/live/press_live_test.go:535`; U `internal/timing/adopt_test.go:237`, `:246-251` (live, ffmpeg) | `timing: derived the anchor afresh, since ... further from the map ...` | none |
| SM12.F2 | not built → derived: the first IDR is more than half a frame off a boundary on the kept map | `internal/timing/framerate.go:366-370` | `internal/timing/adopt_test.go:238`, `:246-251`; a takeover: `:300-301` | `... more than half a frame off a position boundary` | none |
| SM12.F3 | not built → derived: the log's row records no drift | `internal/timing/framerate.go:333-338` | `internal/timing/adopt_test.go:239`, `:246-251`; `:79`, `:83-93`; `TestARestartThatDerivesItsAnchorSaysWhichRuleRefusedTheMap`, `internal/timing/adopt_test.go:220`, its `drift` arm (#2667, PR #2728) | INFO `timing: derived the anchor afresh, …`, one message shared with SM12.F4; its `drift`, `sameGrid` and `arrival` keys say which rule refused the map | none |
| SM12.F4 | not built → derived: the map is on another grid, or the IDR has no arrival | `internal/timing/framerate.go:333` (`left.Grid != grid.cfg`, `idr.ArrivalTS.IsZero()`) | `internal/timing/adopt_test.go:220`, its `sameGrid` and `arrival` arms (#2667, PR #2728). The arrival arm calls `adopt` directly: the stage never reaches it, since `lockGrid`'s `SnapToGrid` refuses an IDR with no arrival first; kept as defence (#2727, PR #2735) | the same INFO as SM12.F3, with `sameGrid=` or `arrival=` | none since #2667 |
| SM12.M2 | takeover: the drift test is skipped while the running node runs; Takeover() is read once, at adopt | `internal/timing/framerate.go:347`, `:351` | `internal/timing/adopt_test.go:294-295` (kept), `:297-298` (a cold start derives) | n/a | none |
| SM12.M3 | catch-up: the drift test is skipped for a first IDR that arrived during the catch-up, Arrivals.CatchingUp(arrival) (#2520, #39) | `internal/timing/framerate.go:350-351` | `internal/timing/catchup_test.go:49-53` | n/a | none |
| SM12.M4 | takeover with its first IDR mid-position on the kept map: lockGrid defers until an anchoring-leg IDR that opens a position on that map, and anchorIndex moves to it (#2476, #2479) | `internal/timing/framerate.go:236-238`, `:421-436` | `internal/live/takeovergop_live_test.go:34` (GOP 1 s at d = 2 s, "kept the anchor" on every press); U `internal/timing/adopt_test.go:410-413`, `:470-473` (live, ffmpeg) | n/a | none |
| SM12.F5 | the kept-boundary wait gives up: d held by arrival with no on-map IDR, or MaxHeld reached first (lockGrid giveUp); the anchor is derived afresh on the first IDR | `internal/timing/framerate.go:440-442` | `internal/timing/adopt_test.go:546-548` (not the kept map), `:549-551` (first unit is the first IDR) | `internal/timing/stage.go:1576-1577`; adopt's `derived the anchor afresh ... half a frame off`. Downstream, the same-cut gate refuses the takeover with one ERROR line (ADR-0017) | none |
| SM12.F6 | the GOPs passed over are dropped on every track and counted on StageEdge; with the anchor off the reference leg, the reference's off-map GOPs are dropped too | `internal/timing/stage.go:1706-1719` | `internal/timing/adopt_test.go:582-584` (per-track counts on "timing"), `:585-587` (none on the reanchor edge); `internal/timing/adopt_test.go:464-473` | `open_origin_dropped_units_total{edge="timing"}` (user N1 on #2476) | none |
| SM12.M5 | kept: the anchoring track's live gaps are judged from the drift the map opened with (judgedFrom) | `internal/timing/framerate.go:476-482` | `internal/timing/adopt_test.go:200-209`, `:131-133` | n/a | none |
| SM12.M6 | kept with a takeover: every video leg's first unit on the kept map is spared the drift judgment; audio is not; later units are judged | `internal/timing/framerate.go:492-496`, `internal/timing/evidence.go:401` (#2333, #2551) | `internal/timing/adopt_test.go:632-640`, `:645-650`; `:322-327`; `:304-311` | n/a | none |
| SM12.M7 | kept while catching up: units that arrived during the catch-up are judged by PTS continuity alone and the plausibility clamp is off; this ends with the first unit CatchUp(arrival) reads false for (#39) | `internal/timing/framerate.go:505-507`; `internal/timing/evidence.go:408-410`; `internal/timing/stage.go:2587` | `internal/timing/catchup_test.go:49-58`, `:102-106`, `:142-156`, `:174-176` | n/a | none |
| SM12.M8 | kept → not kept at any re-anchor (recordDrift) | `internal/timing/framerate.go:449`; the doc comment at `:502-504` relies on it | `TestAReanchorEndsACatchUpsJudgmentByPTSContinuityAlone`, `internal/timing/catchup_test.go:188` (#2667, PR #2728; probe SMtP1 survived at `f60b28ae`) | n/a | none since #2667 |
| SM12.M9 | kept → not kept at a same-map release that reads the drift again (remeasured) | `internal/timing/framerate.go:468` | `TestASameMapReleaseEndsATakeoversKeptMap`, `internal/timing/adopt_test.go:342` (#2667, PR #2728; probe SMtP2 survived at `f60b28ae`) | n/a | none since #2667 |

| ID | Combination | Reached | Held by | Open |
|---|---|---|---|---|
| SM12.C1 | takeover ∧ ¬kept: reachable. adopt sets takeover at `internal/timing/framerate.go:347` before refusing at `:366`, and any re-anchor clears kept. Legal: every reader also asks kept (takenOver `:494`, passedOver `internal/timing/stage.go:1706`) | reachable, legal | `TestOnlyATakeoverSparesTheKeptMapsFirstUnitTheDriftJudgment`, `internal/timing/adopt_test.go:317`, its off-the-kept-map arm (#2667, PR #2728; probe SMtP4 survived at `f60b28ae`) | none since #2667 |
| SM12.C2 | catchUp ∧ ¬kept: reachable after a re-anchor. Legal: catchingUp requires kept | `internal/timing/framerate.go:506` | `internal/timing/catchup_test.go:177-180`, `:201-204` | none |
| SM12.C3 | takeover ∧ catchUp: whether the product reaches this is not determined (an arrival-time hls-pull taker still catching up beside a running predecessor). The two exemptions combine with OR | `internal/timing/framerate.go:351`; wiring at `internal/channel/generation.go:2038-2041` (shard c/i) | none | none |
| SM12.C4 | #2481: takeover ∧ kept ∧ the anchor on a leg other than the reference, and ReferenceVideo's first IDR arrives after the anchor, mid-position on the kept map. strays re-anchors once (#1262 O1), the map leaves the kept one, and the same-cut gate refuses the takeover | reachable; refused, documented: `docs/adr/0017-takeover.md:93-99`, which since #2667 (PR #2728) says the user decided (option (a) on #2481, 2026-12-01: keep O1); code `internal/timing/band.go:288-295` via `internal/timing/stage.go:1794` | `TestALateReferenceIDRMidPositionReanchorsATakeoverOnce`, `internal/timing/adopt_test.go:484` (#2667, PR #2728: hi from frame 365, 2 anchors and 99 of 185 units off the kept map; from frame 340, 1 anchor and none off) | none: #2481 closed. Seen: one ERROR, `the takeover is refused before the seal; this node runs on` (ADR-0017) |

## SM13. The owed step

On an arrival-time timeline, a reference video unit more than a frame off one frame after `stepBase`
makes the reference owe a step (`stepped`, `internal/timing/reanchor.go`, #2138, #2145): the offset is
carried until the video's next break or the first IDR past the step that opens a position.

```mermaid
stateDiagram-v2
  title SM13 the owed step
  [*] --> none
  none --> owed: reference unit off by more than a frame (M1)
  owed --> owed: offset accumulates, kept = median of 3 (M2); tracks marked continued (M7)
  owed --> none: taken back within half a frame (M3)
  owed --> none: consumed at the next break (M4)
  owed --> none: consumed by followStep (M5)
  owed --> none: track re-mapped on its own (M6)
```

| ID | Move | At | Held by | Seen as | Open |
|---|---|---|---|---|---|
| SM13.M1 | none → owed: a reference video unit more than a frame off one frame after stepBase, its arrival nearer the step than a loss; arrival-time timelines only | `internal/timing/reanchor.go:1114-1153`, set `:1153`; guards `:1118-1119`; stepBase is written only by baseSteps (`:1157-1162`, `internal/timing/stage.go:1984`) | `internal/timing/rate_test.go:714` (the #2138 rows "steps forward ... with no gap") | n/a | none |
| SM13.M2 | owed → owed: each later unit adds its offset, and kept is the median of the newest three (#2145) | `internal/timing/reanchor.go:1140-1145` | `TestAnOwedStepCarriesTheMiddleOfItsNewestThreeOffsets`, `internal/timing/rate_test.go:736` (#2667, PR #2728) | n/a | none since #2667 |
| SM13.M3 | owed → none: the summed offset is back within half a frame | `internal/timing/reanchor.go:1146-1148` | `internal/timing/rate_test.go:736`, its take-back arm (#2667, PR #2728) | n/a | none since #2667 |
| SM13.M4 | owed → consumed at the video's next break: followBy adds lag to each track that continued, and kept to its carry | `internal/timing/reanchor.go:973-974`, `:1017-1021` | `internal/timing/rate_test.go:714` | n/a | none |
| SM13.M5 | owed → consumed by followStep: the first IDR after the step that opens its position on the map in force | `internal/timing/reanchor.go:1175-1187` | `internal/timing/rate_test.go:714` (#2138: "or at the video's first IDR past the step that opens a new position") | n/a | none |
| SM13.M6 | owed → dropped when the track is re-mapped on its own | `internal/timing/reanchor.go:381` | none: only the reference owes a step and `reanchorTrack` returns for every video track, so the line runs only for a non-video reference. The one way to one, a standby sorting first that redeclares the reference as audio, is refused at load since #2736 (PR #2738; `TestAStandbyRedeclaresATrackWithItsKind`, `internal/config/loadrules_test.go:819`). Kept as defence, with a comment citing #2736 (#2727, PR #2735) | n/a | none (defence, #2727) |
| SM13.M7 | continuedAcross marks each non-video track that continued across an owed step before its placed window drops it | `internal/timing/reanchor.go:1193-1206` via `internal/timing/stage.go:1991-1992` | not determined; no test isolates it | n/a | none |

## SM14. The follow

At a break, each non-video track that continued across the video's step (or an owed one, SM13) gets
a follow on the new anchor less its lag (`following`, `internal/timing/reanchor.go`): pending until it
is decided after `Debounce` continuing units, or after the first when it is sure.

```mermaid
stateDiagram-v2
  title SM14 the follow
  [*] --> none
  none --> pending: break, track continued across the step (M1)
  pending --> decided: Debounce continuing units, or first if sure (M2)
  pending --> ended: unit does not continue (M3)
  decided --> ended: unit does not continue (M3)
  pending --> pending: carried across the next break (M4)
  decided --> pending: carried across the next break (M4)
  none --> decided: followStep replaces own anchors (M5)
  ended --> [*]
```

| ID | Move | At | Held by | Seen as | Open |
|---|---|---|---|---|---|
| SM14.M1 | none → pending: at a break, each non-video track that continued across the video's step (or an owed one) gets a follow on the new anchor less its lag | `internal/timing/reanchor.go:970-1042` (write `:1041`); callers `internal/timing/evidence.go:114`, `internal/timing/reanchor.go:713`, `:742`, `:1182` | `internal/timing/rate_test.go:714` | n/a | none |
| SM14.M2 | pending → decided: after Debounce continuing units, or after the first when sure (the break has no step of its own); trackAnchors set | `internal/timing/reanchor.go:1319-1325` | `internal/timing/rate_test.go:714`; **probe SMtP3 KILLED** | n/a | none |
| SM14.M3 | pending or decided → ended: a unit that neither continues nor paused for the skip; a decided follow's trackAnchors entry is deleted | `internal/timing/reanchor.go:1304-1312` | not determined; not probed | n/a | none |
| SM14.M4 | carried across the next break: a decided follow on its anchor, or an undecided one, keeps its carry (#2150) | `internal/timing/reanchor.go:986-1000` | `internal/timing/rate_test.go:714` (#2150 row) | n/a | none |
| SM14.M5 | followStep's follow replaces the followed tracks' own anchors | `internal/timing/reanchor.go:1183-1185` | `internal/timing/rate_test.go:714` | n/a | none |

| ID | Combination | Reached | Held by | Open |
|---|---|---|---|---|
| SM14.C1 | decided ∧ trackAnchors[id] ≠ f.anchor: reachable (an own re-map replaces trackAnchors, `internal/timing/reanchor.go:359`). Legal: every reader asks both (`:987`, `:996`, `:1310`, `:1334`) | not probed; searched internal/timing rate_test.go and the reanchor tests for an own re-map during a decided follow: none | not probed | none |
| SM14.C2 | sure ∧ ¬decided: reachable until the follow's first continuing unit; legal |  | `internal/timing/rate_test.go:714`; SMtP3 KILLED | none |

## SM15. The Restart press outcome

The console's Restart press (`restarter`, `cmd/open-origin/takeover.go`; #2397) starts `serve
--takeover` and reports its outcome on `/api/streams` `node.restart` and the console banner. Its state
is three bools, `child`, `handing` and `pressed`, and the outcome has two words, `taking-over` and
`refused` (`internal/monitor/restart.go:34-38`): there is no `done`, a handed-over node exits with
`taking-over` as its last word. Since #2684 (PR #2714) `handing` also refuses a configuration change
(SM3.T2).

```mermaid
stateDiagram-v2
    [*] --> absent
    absent --> taking_over: M1 press accepted
    refused --> taking_over: M2 press accepted again
    absent --> refused: F1 no segdir / F2 no socket / F3 socket not yet open / F4 PID 1 / F7 start failed
    refused --> refused: F1-F4, F7 on a later press
    taking_over --> taking_over: F5 press while successor runs / F6 press while a taker hands / M3 successor exits mid hand-off
    taking_over --> refused: F8 successor exited before the socket
    taking_over --> refused: F9 hand-off ended, node runs on (ranOn)
    refused --> refused: M4 successor exits after the hand-off ended
    taking_over --> [*]: M5 successor answered, node exits 0
    note right of taking_over: C1 pressed without child or handing is unreachable; C2 a second taker is refused at holdSegDir
```

| ID | Move | At | Held by | Seen as | Open |
|---|---|---|---|---|---|
| SM15.M1 | press accepted: absent or refused, then `taking-over` (child, pressed set) | `restarter.Restart`, `cmd/open-origin/takeover.go:758-769` | `cmd/open-origin/restart_test.go:85` | n/a | The live press lanes assert the 202 and a started successor (`internal/live/press_live_test.go:891-894`), not the `taking-over` word. The HTTP mapping: `internal/monitor/restart_test.go:52`. |
| SM15.M2 | press accepted again once the successor exited: refused, then `taking-over` | `cmd/open-origin/takeover.go:758-769` | `cmd/open-origin/restart_test.go:108-109` | n/a | none |
| SM15.M3 | `taking-over`, the successor exits while a hand-off is under way: no move (the hand-off's end sets the outcome) | `exited`, `cmd/open-origin/takeover.go:791-794` (`r.handing`) | `TestASuccessorThatExitsMidHandOffLeavesTheOutcomeToTheHandOff`, `cmd/open-origin/restart_test.go:325` (#2668, PR #2718; probe SMcP3 survived at `f60b28ae`) | n/a | none since #2668. No live lane reaches it: the press lanes' successors exit only after the outcome is set |
| SM15.M4 | `refused` (the hand-off ended, node runs on), then the successor exits: no move | `exited`, `cmd/open-origin/takeover.go:792` (`!r.pressed`) | `cmd/open-origin/restart_test.go:209-210` | n/a | none |
| SM15.M5 | `taking-over`, the successor answered: no outcome move; the node hands over and exits 0 (`takenOver`, `cmd/open-origin/takeover.go:980-1035`) |  | `internal/live/press_live_test.go:929-930` (pressed node exits) and `:898-903` (the successor's answer logged) (live, ffmpeg) | n/a | There is no `done` word: `node.restart` has two states (`internal/monitor/restart.go:34-38`); the pressed node's last word stays `taking-over` until it exits, and the successor's own `node.restart` is absent. udp-rtp half of `TestAPressHandsTheNodeOverAndEveryChannelServesOn`; the hls-pull half uses the test's stub origin (synthetic). |
| SM15.F1 | press refused, no segdir: `refused` with the reason | `cmd/open-origin/takeover.go:708-711`, `:740-756`; 409 | `internal/live/press_live_test.go:685-688` (`node.restart` refused with the reason), `:681` (409); unit `cmd/open-origin/restart_test.go:154` (live, ffmpeg) | ERROR `a restart was asked for on the control listener and is refused` with `reason`; `/api/streams` `node.restart.state` = `refused` + `reason`; 409; console banner `Restart refused` (`internal/monitor/ui/app/restart.test.mjs:150`). | none |
| SM15.F2 | press refused, hand-off socket could not be opened: `refused` with the line serveHandoff logged | `opened`, `cmd/open-origin/takeover.go:454-457`, `:806-813` | `cmd/open-origin/restart_test.go:154` (case "no hand-off socket"); `cmd/open-origin/handoff_test.go:287` | WARN `this node starts without its hand-off socket…` at start; ERROR `…is refused` at the press; `node.restart`; 409. | none |
| SM15.F3 | press refused, hand-off socket not yet opened (`unable`'s initial value) | `cmd/open-origin/takeover.go:706-707` | none | Every test calls `opened` before pressing (`cmd/open-origin/restart_test.go:74`, `:138-141`). By reading not reached by a press: serve opens the socket (`cmd/open-origin/serve.go:607`) before it serves the control listener (`cmd/open-origin/serve.go:610`). Seen would be as F1. | none |
| SM15.F4 | press refused, PID 1 | `cmd/open-origin/takeover.go:745-746` | `cmd/open-origin/restart_test.go:154` (case "PID 1") | Seen as F1: ERROR `a restart was asked for on the control listener and is refused; this node runs on` with reason `this node is PID 1`, and `node.restart.state` `refused`. | none |
| SM15.F5 | press refused while a successor a press started runs: refused, outcome kept `taking-over` | `cmd/open-origin/takeover.go:742`, `:746-753` | `cmd/open-origin/restart_test.go:90-97` | ERROR `…is refused` with `a takeover of this node is under way`; 409 | The outcome is deliberately not replaced. |
| SM15.F6 | press refused while a taker no press started is on the hand-off socket (`handing`) | `cmd/open-origin/takeover.go:742` | `TestAPressBesideATakerNoPressStartedIsRefused`, `cmd/open-origin/restart_test.go:305` (#2668, PR #2718; probe SMcP2 survived at `f60b28ae`) | as F5: ERROR `…is refused` with `a takeover of this node is under way`, 409 | none since #2668 |
| SM15.F7 | press whose successor could not be started: `refused` with the start's error, 500 | `cmd/open-origin/takeover.go:758-763` | `cmd/open-origin/restart_test.go:148`, `:154` (case "start failed", not ErrRestartRefused); `internal/monitor/restart_test.go:52` (500) | ERROR `…is refused` with `error`; `node.restart`; 500. | none |
| SM15.F8 | `taking-over`, the successor exits before it reached the hand-off socket: `refused` with its exit status | `exited`, `cmd/open-origin/takeover.go:787-801` | `cmd/open-origin/restart_test.go:101-106` (reason and ERROR) | ERROR `the serve --takeover this node started exited before it took this node over…`; `node.restart`; console banner (`internal/monitor/ui/app/restart.test.mjs:171`). | none |
| SM15.F9 | `taking-over`, the hand-off ends with the node running on: `refused` with the line serveHandoff logged | `ranOn`, `cmd/open-origin/takeover.go:836-846`, called from `:464-467` | `internal/live/press_live_test.go:651-660` (`node.restart.state` refused, reason the gate's line) (live, ffmpeg); unit: `cmd/open-origin/restart_test.go:191`, `:238`, `:265` (three of the eight ends) | the end's own WARN/ERROR line (SM17), `node.restart` refused + `reason`, console banner `Restart refused`. | none |

| ID | Combination | Reached | Held by | Open |
|---|---|---|---|---|
| SM15.C1 | `pressed` true with `child` and `handing` both false | unreachable-and-illegal | `cmd/open-origin/restart_test.go:101` (exited clears `pressed`), `:191` (ranOn clears it) | Guards: `exited` clears `pressed` when it clears the last of the two (`cmd/open-origin/takeover.go:791-800`), `ranOn` clears both together (`:842-845`). A broken clear would leave `taking-over` standing, which those tests would catch. |
| SM15.C2 | `handing` from a taker other than the press's successor while `child` is true | unreachable-and-illegal | `cmd/open-origin/segdir_test.go:81-82` (a second `--takeover` start is refused `ErrSegDirHeld`) | Guard: `holdSegDir` under `--takeover` (`cmd/open-origin/takeover.go:372-390`, `store.HoldSegDir`): a second taker exits before it reaches the socket, and a press while a manual taker is on the socket is refused (F6), so `ranOn` never sets a press's outcome from another taker's end. The cmd ERROR line for the refused second taker (`another start is taking this segdir`) is asserted by no test. |

## SM16. Held writes

`internal/held`'s `Kept` holds a file's writes, the timeline log's and the spill tier's, while a
takeover decides who writes (ADR-0017): a taker from its start until the running node acknowledges its
answer, the running node from its seal until the answer or a take-back. Its `State` (Off, On, Dropped)
is a typed enum moved only by `Hold`, `Release` and `Drop`. Since #2688 (PR #2703) a held tier keeps an
eviction too, made at `Release`, and since #2683 (PR #2697) a taker's start-up sweep books its
removals and recoveries while its tier is held: `Release` makes them before the held writes, `Drop`
discards them. Held by `TestAnEvictionAHeldTierPassedOverIsMadeAtTheRelease`,
`internal/store/takeover_test.go:783`, `TestAHeldTakersSweepUnlinksNothingAndATakeBackFindsEveryPack`,
`:653`, and `TestAHeldTakersBookedRemovalsHappenAtItsRelease`, `:708`.

```mermaid
stateDiagram-v2
    [*] --> Off
    Off --> On: M1 Hold
    On --> On: M2 Hold again
    On --> Off: M3 Release (answers kept, in order)
    Off --> Off: M4 Release (answers nothing)
    On --> Dropped: F1 Drop (kept items discarded)
    Dropped --> Dropped: M5 Hold / M6 Release
    note right of On: C1 Keep only while On (owners' guards); C2 log and tier differ for one call; C3 held through a SIGTERM drain
```

| ID | Move | At | Held by | Seen as | Open |
|---|---|---|---|---|---|
| SM16.M1 | Off, then On | `Kept.Hold`, `internal/held/held.go:28-32`; taker at start (`cmd/open-origin/serve.go:250-251`), running node at the seal (`cmd/open-origin/takeover.go:538`, `store.Spill.Seal` → `Hold`, `internal/store/takeover.go:249`) | `internal/held/held_test.go:22-23` | n/a | Area: `internal/held/` has no row in areas.tsv; graded under its two owners' area. |
| SM16.M2 | On, then On: a second Hold keeps what is kept | `internal/held/held.go:29` | `internal/held/held_test.go:21-25` | n/a | none |
| SM16.M3 | On, then Off: Release answers what was kept, in order | `internal/held/held.go:46-52`; taker after the acknowledged answer (`cmd/open-origin/takeover.go:297`, `:324`), running node on a take-back (`:551`, `:581`, `:619`) | `internal/held/held_test.go:25-27` | n/a | Owners: `internal/store/takeover_test.go:39` (held packs written past the seal), `internal/timeline/takeover_test.go:41`. |
| SM16.M4 | Off, then Off: Release on a zero hold answers nothing | `internal/held/held.go:46-52` | `internal/held/held_test.go:14-15` | n/a | none |
| SM16.M5 | Dropped, then Dropped on Hold | `internal/held/held.go:29` | `internal/held/held_test.go:32-35` | n/a | none |
| SM16.M6 | Dropped, then Dropped on Release, answering nothing | `internal/held/held.go:47-49` | `internal/held/held_test.go:36-38` | n/a | none |
| SM16.F1 | On, then Dropped: Drop discards what was kept and every later item | `internal/held/held.go:40-42`; running node once the taker answered (`cmd/open-origin/takeover.go:652-653`) | `internal/held/held_test.go:31-35`; owners `internal/store/takeover_test.go:111-113`, `internal/timeline/takeover_test.go:82-83` | INFO `handed over to the process taking this node over; exiting` (`cmd/open-origin/takeover.go:1029`); no count of the dropped items is logged. | A lost-by-design move: the taker writes those positions. |

| ID | Combination | Reached | Held by | Open |
|---|---|---|---|---|
| SM16.C1 | Keep while Off or Dropped (the type allows it; its owners must not call it) | unreachable-and-illegal | `internal/store/takeover_test.go:111-113` (a dropped tier writes nothing); `internal/timeline/takeover_test.go:82-83` (a dropped log takes no row, even in memory) | Guards: `store.Spill.unlessHeld` switch (`internal/store/takeover.go:58-63`), `timeline.InProcess` append switch (`internal/timeline/inproc.go:309-317`). |
| SM16.C2 | the log and the tier of one process in different hold states | reachable, legal | `cmd/open-origin/handoff_test.go:2101` (the running node asked its tier seal then release on a take-back) | Reached for one call between `events.Hold` (`cmd/open-origin/takeover.go:538`) and `tier.Seal` (`:546`), and between `tier.Drop` and `events.Drop` (`:652-653`); every release path releases both (`:551`, `:581`, `:619`). |
| SM16.C3 | the running node held (sealed, unanswered) while it drains on a SIGTERM | reachable; since #2662 (PR #2705; the user's decision "Release + WARN", 2026-12-10) the hand-off's `quit` arm takes the takeover back and releases both holds (SM17.F10), and `runServe`'s stop waits for it, so the release lands before the timeline closes (`cmd/open-origin/takeover.go:604-607`, `:618-632`, `:668-671`). At `f60b28ae` the drain's post-seal writes stayed in RAM and were lost, silently | `TestARunningNodeStoppedBeforeTheAnswerWritesWhatItHeld`, `cmd/open-origin/handoff_test.go:928` | none: #2662 closed |

## SM17. The running node's end of a takeover

`serveHandoff`'s `hand` (`cmd/open-origin/takeover.go`): what the running node does with a taker on its
hand-off socket, from the forwarding through the seal to the answer, and every way it ends. Each end
that leaves the node running is logged through `ranOn`, which also sets a press's outcome (SM15.F9).
SM5 is the frame layer below it; SM3.T1 to SM3.T9 the exit after the answer. Since #2686 (PR #2765)
each pre-seal end (F1 to F3) also calls `events.TakeBack`, which logs one WARN and goes on in memory if
the taker marked the shared timeline untrusted (`cmd/open-origin/takeover.go:510-513`; held by
`TestATakeBackBeforeTheSealWarnsOnceThatTheTakerMarkedTheTimeline`, `cmd/open-origin/handoff_test.go:1956`).

```mermaid
stateDiagram-v2
    [*] --> listening: socket opened
    listening --> forwarding: M1 a taker on the socket
    forwarding --> sealed: M2 gate agreed, log and tier held, S sent
    forwarding --> runs_on: F1 taker gone / F2 taker stalled / F3 gate refused
    sealed --> runs_on: F4 seal could not commit / F5 stalled before told / F6 stalled, release failed
    sealed --> runs_on: F7 no answer in drain timeout / F8 taker gone / F9 take-back failed
    sealed --> [*]: F10 node stopped (SIGTERM), nothing released
    sealed --> handed_over: M3 answered, drop, takenOver
    handed_over --> [*]: exit 0
    runs_on --> listening
```

| ID | Move | At | Held by | Seen as | Open |
|---|---|---|---|---|---|
| SM17.M1 | hand-off socket open (`opened("")`), then a taker on it: forwarding | `serveHandoff` `hand`, `cmd/open-origin/takeover.go:477`, `began` at `:479` | `cmd/open-origin/handoff_test.go:233` (the taker takes the listeners and anchors) | n/a | The running node's end of a takeover (ADR-0017). The handshake itself (`ingest.Handoff`) is shard i's. |
| SM17.M2 | forwarding, the same-cut gate agrees: sealed, log and tier held, `S` sent | `cmd/open-origin/takeover.go:532-557` | `internal/live/takeback_live_test.go:70-71` (the running node logs `sealed for the process taking this node over`) (live, ffmpeg); unit: `cmd/open-origin/takeoverseal_test.go:58`, `cmd/open-origin/handoff_test.go:871` | n/a | none |
| SM17.M3 | sealed, the taker answered: marks unwritten, drops, hands over and exits 0 | `cmd/open-origin/takeover.go:643-659`, `takenOver` `:980-1035` | `internal/live/press_live_test.go:898-903`, `:929-930`; `internal/live/hlspull_takeover_live_test.go:34` (`handed over…; exiting`) (live, ffmpeg); unit: `cmd/open-origin/handoff_test.go:577` (marks unwritten once answered) | n/a | none |
| SM17.F1 | forwarding, the taker went away before the seal: runs on | `cmd/open-origin/takeover.go:514-518` | `internal/live/takeback_live_test.go:84` (waits for the line), no-gap assertions `:106-110` (live, ffmpeg); unit `cmd/open-origin/restart_test.go:191` | WARN `the process taking this node over went away before it sealed; this node runs on`; `node.restart` refused when pressed. | none |
| SM17.F2 | forwarding, the taker stopped reading before the seal: taken back | `cmd/open-origin/takeover.go:519-524` | `cmd/open-origin/handoff_test.go:1927-1940` | WARN `…stopped reading what this node forwards before it sealed; this node takes the takeover back and runs on`. | none |
| SM17.F3 | forwarding, the gate refused (a divergent cut or no agreement within the bound): refused before the seal | `cmd/open-origin/takeover.go:503-506`, `:525-528` | `internal/live/press_live_test.go:651-660` (live, ffmpeg) | ERROR `the takeover is refused before the seal; this node runs on`; unit `cmd/open-origin/handoff_test.go:1391`. | none |
| SM17.F4 | sealing, a pack could not be committed: refused, releases what it held. Since #2685 (PR #2707) a pack refused before the seal (a full volume's quota, a failed open or write) does not fail the seal: its positions are handed over unwritten (SM4.W10); a failed footer or the seal's bound still does | `cmd/open-origin/takeover.go:546-553` | `cmd/open-origin/handoff_test.go:1771-1789` (case "a pack left open"); the refused pack: `TestASealPassesOverAPackTheQuotaRefused`, `internal/store/sealrefused_test.go:16` | ERROR `the takeover is refused: this node could not commit every pack it had open…` | none |
| SM17.F5 | sealed, the taker stopped reading before it was told: taken back, writes what it held | `cmd/open-origin/takeover.go:580`, `:587-590` | `cmd/open-origin/handoff_test.go:2095-2101`; `TestATakerThatStalledBeforeTheSealIsTakenBack`, `cmd/open-origin/takeoverexit_test.go:243` (#2717, PR #2732) | WARN `…before it was told the seal; this node takes the takeover back, writes what it held and runs on` | none |
| SM17.F6 | sealed, the taker stopped reading and the release failed: runs on without writing what it held | `cmd/open-origin/takeover.go:581-585` | `TestATakerThatStalledBeforeTheSealIsTakenBack`, `cmd/open-origin/takeoverexit_test.go:243`, its unreleasable case, through the tests' seam `ingest.StallForwarding` (#2717, PR #2732) | ERROR `…before it was told the seal, and this node could not write what it held; it runs on` | none since #2717 |
| SM17.F7 | sealed, no answer within the drain timeout: takes its terms back and runs on | `cmd/open-origin/takeover.go:595-603`, `:633-636` | `cmd/open-origin/handoff_test.go:907`; `cmd/open-origin/restart_test.go:265` | ERROR `…did not answer within the drain timeout after the seal…` | none |
| SM17.F8 | sealed, the taker went away before it answered: takes its terms back and runs on | `cmd/open-origin/takeover.go:638-639` | `internal/live/takeback_live_test.go:84` (second case, `:41-42`) (live, ffmpeg); unit `cmd/open-origin/handoff_test.go:628` | WARN `…went away before it answered; this node takes its writer terms back and runs on` | none |
| SM17.F9 | sealed, the take-back failed (a term or a release): runs on, whether or not it holds its writer terms | `cmd/open-origin/takeover.go:608-626` | `TestATakeBackThatCannotReleaseSaysSoAndRunsOn`, `cmd/open-origin/takeoverexit_test.go:211` (#2668, PR #2718) | ERROR `…could not take its writer terms back; it runs on` | none since #2668 |
| SM17.F10 | sealed, the node itself is stopped (SIGTERM or SIGINT) before the answer: since #2662 (PR #2705; the user's decision "Release + WARN", 2026-12-10) it refuses naming the stop, takes its writer terms back, writes what it held and exits; a node stopped while it seals does not send the seal. The taker then exits too (the user accepted that side effect on #2662, 2026-12-10). At `f60b28ae` `hand` returned with nothing released | `cmd/open-origin/takeover.go:604-607`, `:618-632`; the unsent seal `:572-579` | `TestARunningNodeStoppedBeforeTheAnswerWritesWhatItHeld`, `cmd/open-origin/handoff_test.go:928`; the unsent seal: `TestARunningNodeStoppedWhileItSealsNeverTellsTheTaker`, `cmd/open-origin/handoff_test.go:1008` | WARN `this node was stopped before the process taking it over answered; it ends the takeover, takes its writer terms back, writes what it held and exits`, or, if the take-back or the release fails, ERROR `…and could not take its writer terms back or write what it held; it exits`; the taker's ERROR carries the stop in `error` (silent at `f60b28ae`, #2662) | none: #2662 closed |

## SM18. The taker's end of a takeover

`takeOver` and `takeOverWrites` (`cmd/open-origin/takeover.go`): a `serve --takeover` process holds the
segdir, takes the sockets and anchors, holds its log and tier through the seal, answers, and writes and
serves once the running node acknowledges. SM6 is the frame layer below it.

```mermaid
stateDiagram-v2
    [*] --> holding: M1 segdir held, sockets taken, log and tier held
    [*] --> exited: F2 stopped before the socket answered / C1 another start takes the segdir
    holding --> exited: F1 refused or stopped before the answer
    holding --> answered: sealed, terms taken, Answer
    answered --> exited: F3 taken back before the answer reached it / F4 SIGTERM, unconfirmed
    answered --> serving: M2 acknowledged, Release
    serving --> serving: F5 a held write failed, marked missing later
```

| ID | Move | At | Held by | Seen as | Open |
|---|---|---|---|---|---|
| SM18.M1 | taker started: holds the segdir, takes the sockets and anchors, holds its log and tier | `takeOver` `cmd/open-origin/takeover.go:38-68`, `cmd/open-origin/serve.go:249-253` | `internal/live/press_live_test.go:898-903` (the taker logs its answer after holding through the seal) (live, ffmpeg); unit `cmd/open-origin/handoff_test.go:233` | n/a | none |
| SM18.M2 | sealed, terms taken, answered, acknowledged (`E` or an end with every term still the running node's): releases what it held and serves | `cmd/open-origin/takeover.go:202-270`, `:294-341` | `internal/live/press_live_test.go:898-903` (the udp-rtp press waits for `the running node sealed and this node answered`) (live, ffmpeg); also `internal/live/hlspull_takeover_live_test.go:39`, whose sender is the test's stub origin (synthetic); unit: `cmd/open-origin/handoff_test.go:484`; the booked removals (#2683, PR #2697): `TestAHeldTakersBookedRemovalsHappenAtItsRelease`, `internal/store/takeover_test.go:708`, and their lines, `TestATakersReclaimLinesPrintAtItsReleaseAndNotAfterATakeBack`, `cmd/open-origin/takeoverexit_test.go:381` | n/a | none. Since #2683 (PR #2697) the release first makes the removals and recoveries its start-up sweep booked while held (SM16) |
| SM18.F1 | taker refused before the seal (gate, version, running node gone, a SIGTERM before the answer), or, since #2662 (PR #2705), a running node stopped before it answered: exits having written nothing, its held items lost by design | `cmd/open-origin/takeover.go:43-47`, `:237-241` | `cmd/open-origin/handoff_test.go:1384-1385` (errTakeoverEnded), `:1704` (SIGTERM before the answer); `cmd/open-origin/lateanswer_test.go:909-912` (ERROR line) | ERROR `the takeover ended before this node answered; it exits, and the running node runs on`, failed exit; when the running node was stopped, its `error` says so and the running node does not run on (#2662's accepted side effect) | none |
| SM18.F2 | taker stopped before the hand-off socket answered: exits | `startWatch.takeOver`, `cmd/open-origin/takeover.go:399-414` | `cmd/open-origin/handoff_test.go:342-343` | ERROR `serve --takeover was stopped before the running node handed its sockets over…`. | none |
| SM18.F3 | answered, the running node took it back before the answer reached it: exits having written nothing | `cmd/open-origin/takeover.go:286-292` | `cmd/open-origin/handoff_test.go:2333-2335` | ERROR `the running node took the takeover back before this node's answer reached it…`. | none |
| SM18.F4 | answered, a SIGTERM and no confirmation within the drain timeout: exits having written nothing | `cmd/open-origin/takeover.go:271-282` | `cmd/open-origin/lateanswer_test.go:544-545`, `:567` (stoppedLine) | ERROR `serve --takeover was stopped, and the running node did not confirm the takeover…`; its media since the seal is on no volume (the line says so). | none |
| SM18.F5 | released, a held position or record could not be written: serves on, marked missing later | `cmd/open-origin/takeover.go:297-318` | `cmd/open-origin/lateanswer_test.go:834-836` | ERROR `this node could not write every position it held since the seal; it serves on`. | none |

| ID | Combination | Reached | Held by | Open |
|---|---|---|---|---|
| SM18.C1 | a second `serve --takeover` while one takes the segdir | unreachable-and-illegal | `cmd/open-origin/segdir_test.go:81-82` | Guard `holdSegDir` (`cmd/open-origin/takeover.go:372-390`). The cmd ERROR line is untested. |
