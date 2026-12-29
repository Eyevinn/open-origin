# What states can this be in, and what moves it?

Eighteen state machines run in the node, and only two of them are written as one type with one
place that moves it. This page writes down the rest: which pairs of two words can meet, which flag each
component reads while the node drains or hands over, which events latch and clear a track's loss, when
a missing span is open and when it is closed, and the machines that a takeover, a resumed channel, a
committing pack and the timing stage run. Each section names the states, the code that moves between
them, the combinations the types allow and the code never reaches, and the test that fails when a move
changes. A row states what the node does today; a change that moves a machine edits its row.

**Two machines here have their transitions in code.** The hub's `Lifecycle`
(`internal/hub/state.go`) is a typed enum and `Channel.enter` is the one place it moves, and
`internal/held`'s `State` (SM16) is moved only by its own methods. They are not the only enums. The
content word is a typed constant set too: `api.ChannelState` (`pkg/api/timeline.go`), with its
four values and `AllChannelStates` in `internal/monitor/reporter.go`. What it lacks is a
transition function: nine places write it and a tenth defaults it (SM1, table C). The timing stage's
`waitKind` (SM11) is an enum whose moves are spread over the stage. The rest are not enums at all.

**IDs.** SM1 to SM18 are the sections. A row is `SM<section>.<letter><n>`, and code comments and tests
cite it. An ID is never renumbered: a new row takes the next number, and a withdrawn row keeps its line
with a "withdrawn" note.

**At.** The function that makes the move and the file it is in. A function or a test named without a
file is in the file named just before it.

**Held by.** The test that fails when the row stops being true, with the part it holds in brackets
when it holds only a part. A row nothing holds says `none`. A `TestX` in `internal/live` belongs to the
live suite (`make live`), and `(live, ffmpeg)` or `(live, cmafposter)` names what fed it: ffmpeg, or
the sender and HLS origin in `test/cmafposter`.

**Seen as** (SM5 on). What an operator sees when the move is a failure: the log line, metric, reason or
banner. `silent` means that nothing says it, and `n/a` marks a move that is not a failure.

**Open.** A known defect, a limit or an untested part of the row, or a note on it. `none` means that
none is known.

## SM1. Lifecycle and content

Two words describe one channel and are written by different code. The **lifecycle** is
supervision's: which of seven values the supervisor has put the channel in. The **content** word is
the generation's: LIVE, FILLER or DEGRADED while a Configuration is open and STOPPED while none is.
`/api/streams` renders both in one row (`snapshot` and `renderChannel`,
`internal/monitor/streams.go`), and `/readyz` judges on the content word and reads the lifecycle only
to skip `rejected` (MON-14, `notReady`, `internal/monitor/streams.go`). Nothing else holds the pair.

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

`enter` is the only writer (`internal/hub/channel.go`). Terminal values are `rejected`,
`failed` and `stopped` (`isTerminal`): once `c.terminal` is set every later `enter` returns, and once
a stop is asked every value but `stopping` and the terminal ones is refused. A terminal channel is left
only by a reconcile that installs a new `Channel` (`installChannel`, `internal/hub/hub.go`).

| ID | Move | Written at | Held by | Open |
|---|---|---|---|---|
| SM1.L1 | new, then admitted | `admittedChannel`, `internal/hub/channel.go` | `TestAPanicRestartsTheChannelOnADeterministicBackoff`, `internal/hub/supervise_test.go` (golden `panic-then-recover.golden`, line 1 `lifecycle admitted`); `TestAStopWhileTheChainWiresIsNotTracedRunning`, `internal/hub/stoprace_test.go` (the trace starts `admitted`); `TestEveryAdmittedChannelReachesStopped`, `internal/hub/drain_test.go` (only that an admitted channel ends stopped) | none |
| SM1.L2 | new, then rejected (no stages, so none of the moves below) | `NewRejectedChannel`, `internal/hub/channel.go` | `TestTheExcessChannelsAreRejectedAtCapacity`, `internal/hub/admission_test.go`, with its WARN; live, opt-in (`SCALE_LOAD=1`): `TestFiftyChannelsAreAdmittedAndTheFiftyFirstIsRefusedOverBudget`, `internal/live/scale_live_test.go` | none |
| SM1.L3 | admitted, then stopped, with nothing to drain: a stop before `Start`; a `Start` after it starts nothing | `stop` and `Start`, `internal/hub/channel.go` | `TestAStopBetweenInstallAndStartStartsNothing`, `internal/hub/drain_test.go` (stopped, and the pipeline never built) | none |
| SM1.L4 | admitted, then running, once the chain is wired | `runOnce`, `internal/hub/supervise.go` | `TestAChannelThatNeverCameUpIsNotReportedRunning`, `internal/hub/supervise_test.go` (a chain that never wired is not running), `TestAPanicRestartsTheChannelOnADeterministicBackoff` (golden); live: `TestANonDividingGOPIsRefused`, `internal/live/gop_live_test.go` | none |
| SM1.L5 | running, then restarting, after the chain ended in a fault the restart policy retries | `backoff`, `internal/hub/supervise.go` | `TestTheRestartingChannelSaysWhyAndForHowLong`, `internal/hub/supervise_test.go`, `TestAPanicRestartsTheChannelOnADeterministicBackoff` (golden) | none |
| SM1.L6 | restarting, then running, on the next wired chain | `supervise` and `runOnce`, `internal/hub/supervise.go` | `TestAPanicRestartsTheChannelOnADeterministicBackoff`, `internal/hub/supervise_test.go` (golden) | none |
| SM1.L7 | admitted, running or restarting, then failed: a permanent defect, a demotion, or the storm limit | `supervise`, `internal/hub/supervise.go` | `TestAPermanentDefectFailsByNameWithNoRestarts`, `internal/hub/supervise_test.go` (defect), `TestADemotionIsTerminalRatherThanARestart` (demotion); `TestARestartStormEndsInATerminalFailed`, `internal/hub/restart_test.go` (storm, and a stop does not rewrite it); the defect also live, `TestANonDividingGOPIsRefused`, `internal/live/gop_live_test.go` | none |
| SM1.L8 | admitted (started), running or restarting, then stopping | `stop`, `internal/hub/channel.go`: it sets `c.stopping`, calls `enter` and closes `graceful` | `TestAStopAsksForTheBoundaryBeforeItCancels`, `internal/hub/drain_test.go` (the boundary is asked before the cancel); `TestAStopAsTheBackoffBeginsIsNotTracedRestarting`, `internal/hub/stoprace_test.go`, `TestAStopAsTheBackoffEndsBuildsNoChain` | none |
| SM1.L9 | stopping, then stopped, when the chain ends or the backoff is cut by the stop (a stop asked in the backoff is L8 first: `restarting` to `stopping`, then `backoff` returns false) | `supervise`, `internal/hub/supervise.go` | `TestEveryAdmittedChannelReachesStopped`, `internal/hub/drain_test.go`, `TestAChannelThatFailedWhileStoppingIsNotRestarted` (a chain that fails on its way out is stopped, not restarted); `TestAStopDuringTheBackoffIsAStop`, `internal/hub/supervise_test.go` (a stop in the backoff) | none |
| SM1.L10 | running or restarting, then stopped, with no stop asked: the context ended (in the backoff as well) or the chain ended on its own | `supervise`, `internal/hub/supervise.go` | the chain ending on its own: `TestAChannelThatEndsWhileConfiguredIsReleased`, `internal/hub/release_test.go`; the context ending: `TestAChannelWhoseContextEndsIsStoppedNotRestarted`, `internal/hub/supervise_test.go` | none |
| SM1.L11 | **stopping, then running; stopping, then restarting.** Never reached: a stop is never undone (NFR-13). Once a stop is asked `enter` refuses every value but `stopping` and the terminal ones, and `supervise` asks `stopRequested` again after the backoff, so no chain is built in the gap | `enter`, `internal/hub/channel.go`; `supervise`, `internal/hub/supervise.go` | `TestAStopWhileTheChainWiresIsNotTracedRunning`, `internal/hub/stoprace_test.go`, `TestAStopAsTheBackoffBeginsIsNotTracedRestarting`, `TestAStopAsTheBackoffEndsBuildsNoChain` (the traces never say running or restarting after stopping; no chain built, no restart counted) | none |
| SM1.L12 | **stopping, then failed.** The one exception to "once a stop is asked, only stopped". A stop lands after `supervise` read `stopRequested` and before its `enter(failed)`; `enter` lets a terminal value through a stop, so the write lands | `supervise`, `internal/hub/supervise.go`; `enter`, `internal/hub/channel.go` | `TestAStopBeforeTheStormVerdictLeavesTheChannelFailedWithItsReason`, `internal/hub/stoprace_test.go` (a stop inside the storm check: failed, with the storm reason), `TestAStopBeforeADefectOrDemotionVerdictLeavesTheChannelFailedWithItsReason` (the same before the defect's and the demotion's verdict); `TestARestartStormEndsInATerminalFailed`, `internal/hub/restart_test.go` (the other order, a stop after failed) | none. `failed` stays reachable from `stopping` by design. Refusing it would leave the channel at `stopping`, which is not terminal, after `supervise` has returned and nothing will write again. Rewriting it to `stopped` would lose the failure reason an operator reads (`enter`, `internal/hub/channel.go`) |

Illegal in the type, never reached: every move out of a terminal value, `admitted` or `rejected`
after any other value, and the two moves of SM1.L11.

### Table C. Content writers

The content word lives in two stores that are meant to agree: the gauge (`channelHealth.state`, which
`/api/streams`, `/readyz` and `open_origin_channel_state` read) and the durable log's `api.StateChange`
rows (which the timeline and the catch-up route read). Nine places write one of them and a tenth
defaults it. They part on purpose in one case: SM1.C10 sets the gauge STOPPED and leaves the log's last
word open.

| ID | Writes | At | When | Held by |
|---|---|---|---|---|
| SM1.C1 | gauge STOPPED | `Health.Channel`, `internal/monitor/reporter.go` | the first time any stage build asks for the channel's series (`Stages`, `internal/channel/stages.go`); a rebuild keeps the series and its word | `TestStreamsSaysWhichInputCarriesTheChannel`, `internal/monitor/streams_test.go` (the goldens' `running`/`STOPPED` rows), `TestStreamsCarriesServiceAndProgrammeInformation`, `internal/monitor/serviceinfo_test.go`; `TestASupervisedRebuildKeepsEveryRemainingSeries`, `internal/monitor/forget_test.go` (a rebuild keeps every series) |
| SM1.C2 | gauge LIVE, FILLER or DEGRADED | `presence.announce`, `internal/channel/presence.go` | once a Configuration's generation exists (`Sink.open`, `internal/channel/generation.go`), with the word the tracker was built with | `TestAFailedReconfigureOpenNeverPairsOpenContentWithRestartingOrFailed`, `internal/monitor/axes_test.go`, `TestADrainedChannelPairsOpenContentOnlyWithRunningOrStopping`, through `assertReached` (`running`/LIVE must be read) |
| SM1.C3 | gauge, any of the three | `presence.publish`, `internal/channel/presence.go` | when a unit, a produced segment, a stall or a fill moves the tracker's verdict | `TestAMissedDeadlineIsAnsweredByACompletedSegmentAndNotByAUnit`, `internal/channel/presence_test.go` (the reporter's recorded states hold exactly one DEGRADED over a run of missed positions) |
| SM1.C4 | gauge STOPPED | `Sink.closeGeneration`, `internal/channel/sink.go` | the sink ends with a Configuration open. With none open it returns at once and reports nothing | `TestADrainedChannelPairsOpenContentOnlyWithRunningOrStopping`, `internal/monitor/axes_test.go`, through `assertHeld` (a stopped row with open content breaks SM1.I1). A failed reconfiguration is SM1.C9's, a cut stop or a takeover SM1.C10's |
| SM1.C5 | log StateChange, the opening word | `Writer.open`, `internal/output/writer.go`, defaulting to LIVE (`openingState`) | each Configuration opens, with `presence.State()` (`Sink.open`, `internal/channel/generation.go`) | `TestAConfigurationOpensInTheStateItWasGivenAndRecordsEveryChangeAfter`, `internal/output/origin_test.go` |
| SM1.C6 | log StateChange, any word | `Sink.publishState`, `internal/channel/sink.go`, into `Writer.PublishState`, `internal/output/writer.go` | after a loss or a unit moves the tracker and the word differs from the last one published (`s.published`) | the writer: `TestAConfigurationOpensInTheStateItWasGivenAndRecordsEveryChangeAfter`, `internal/output/origin_test.go`; the sink: `TestAChannelWhoseWholeLadderStopsIsDegraded`, `internal/channel/starvation_test.go` (the sink logs DEGRADED) |
| SM1.C7 | log StateChange STOPPED | `Writer.Close`, `internal/output/writer.go`, beside `IntervalClosed` with reason `channel-stopped` | the sink closes its generation. `CloseForReconfigure` (`internal/output/writer.go`) appends the Interval close only, so a reconfiguration writes no STOPPED here (a failed one does, SM1.C9); `Writer.Abandon` writes no row (SM1.C10) | `TestAConfigurationOpensInTheStateItWasGivenAndRecordsEveryChangeAfter`, `internal/output/origin_test.go` (the last row of a closed Configuration is STOPPED) |
| SM1.C8 | read-side default STOPPED | `contentOf`, `internal/monitor/streams.go` | a channel no stage has ever reported on: rejected, or admitted and not yet built | `TestStreamsReportsAChannelThatIsNotRunning`, `internal/monitor/streams_test.go` (golden `one-failed-one-rejected.golden`: `failed`/`STOPPED`, `rejected`/`STOPPED`; two channels with no series) |
| SM1.C9 | gauge and log StateChange STOPPED | `Sink.stoppedBetweenConfigurations`, `internal/channel/sink.go` | a reconfiguration's close or open fails (`commitReconfigure`, `internal/channel/sink.go`), so no Configuration is open | `TestAReconfigurationWhoseOpenFailsReportsTheChannelStopped`, `internal/channel/reconfigurefail_test.go` (open: gauge and log end STOPPED), `TestAReconfigurationWhoseCloseFailsReportsTheChannelStopped` (close) |
| SM1.C10 | gauge STOPPED with no log row, the log's last word left open | `Sink.abandonGeneration`, `internal/channel/sink.go`; `Writer.Abandon` (`internal/output/writer.go`) records nothing | the drain deadline cuts a graceful stop (`stopOverran`, `internal/channel/sink.go`), or a takeover stops the channel (`Sink.takenOver`, the cause `hub.ErrTakenOver`); `Sink.Drain` chooses. The units the open position held are counted on the sink edge | a cut stop: `TestACancelledGracefulStopAbandonsTheOpenPosition`, `internal/channel/stop_test.go` (the gauge reads STOPPED; no IntervalClosed, so no STOPPED row); a takeover's stop: `TestATakenOverNodesStopAbandonsThePositionItWasWriting`, `internal/channel/takeoverstop_test.go` |

A reconfiguration that cannot finish leaves no generation open. `closeForReconfigure`
(`internal/channel/sink.go`) closes the old generation, sets `s.current` to nil and reports nothing, by
design, because the next generation opens at once. When that open fails (`commitReconfigure`: a
permanent defect from the track alignment check, or any other open error) or the old close fails,
`stoppedBetweenConfigurations` reports STOPPED to both stores (SM1.C9).

### Table P. Which pairs can meet

Rows are the lifecycle, columns the content word. `yes` is reached by design. `window` is reached for
the length of one scheduler gap, by reading the code and not seen in a run: a chain is wired and its
sink is consuming (`Pipeline.Started`, `internal/hub/pipeline.go`) before `runOnce` writes `running`
(`internal/hub/supervise.go`), so a Configuration can open while the lifecycle still says `admitted`
or `restarting`. `no` is not reached. The cells are SM1.P1 to SM1.P14, row by row, STOPPED first.

| Lifecycle | STOPPED | LIVE, FILLER or DEGRADED |
|---|---|---|
| rejected | yes (C8: no series) (P1) | no (P2): no stages were built. Beside a leftover (below) a rejected record has no row while the leftover runs |
| admitted | yes (C8, or C1 before the first Configuration) (P3) | window (P4). A replacement waiting on a leftover reads the leftover's stopping record instead |
| running | yes (before the first Configuration opens) (P5) | yes (P6) |
| restarting | yes (the old sink closed its generation on the way out) (P7) | window (P8); yes beside a leftover, I1's deviation |
| stopping | yes (the generation closed, the chain has not ended) (P9) | yes (P10: the drain finishes the position in hand) |
| stopped | yes (P11) | no (P12). A replacement stopped before it started reads the leftover's stopping record |
| failed | yes (P13) | no (P14), not even when a failed reconfigure open fails the channel at once; yes beside a leftover, I1's deviation |

Held by, the cells:

- P1: `TestStreamsReportsAChannelThatIsNotRunning`, `internal/monitor/streams_test.go` (golden), and
  `TestARejectedChannelIsListedAsStopped`, `cmd/open-origin/channellist_test.go`, a scripted snapshot.
- P3: through its two sources, C1 and C8.
- P5: `TestStreamsSaysWhichInputCarriesTheChannel`, `internal/monitor/streams_test.go` (golden), a
  scripted lifecycle.
- P6, P7, P10, P11, P13 and P14: `TestAFailedReconfigureOpenNeverPairsOpenContentWithRestartingOrFailed`
  and `TestADrainedChannelPairsOpenContentOnlyWithRunningOrStopping`, `internal/monitor/axes_test.go`,
  through `assertReached` and `assertHeld`.
- P4 and P8, the `window` cells: none. `internal/monitor/axes_test.go` says the window is not driven.
- P9: none. Nothing reads a row between the sink's `closeGeneration` and `enter(stopped)`.
- The leftover cells of P2, P4 and P12: the three tests named under "Two pipelines under one id".

**Invariant, SM1.I1: content other than STOPPED implies lifecycle in {running, stopping}.** It follows
from "a generation is open only while a chain runs". It holds in every cell above except the two
`window` cells and the deviation below. The `window` cells were not observed in 900 runs at zero delay,
and a 50 ms delay put in the window reaches both. Held over `/api/streams` by
`TestAFailedReconfigureOpenNeverPairsOpenContentWithRestartingOrFailed` and
`TestADrainedChannelPairsOpenContentOnlyWithRunningOrStopping`, `internal/monitor/axes_test.go`. No
metric or log line reports a broken pair.

**Two pipelines under one id.** A reapply whose stop of a channel overran its deadline leaves the old
pipeline running under the channel id, a leftover (`stopChannel`, `internal/hub/reconcile.go`). The
content gauge is one per id (`Health.Channel`, `internal/monitor/reporter.go`), so it reads the
leftover's open word, whatever record the reapply put under the id. `Hub.Snapshot`
(`internal/hub/hub.go`) keeps the two words of one row about one pipeline: while the leftover runs, a
rejected record has no row (P2), and a replacement still admitted (P4), or stopped before it started
(P12), reads as the leftover's stopping record. Held by, in `internal/monitor/axes_test.go`:
`TestARejectedChannelNeverPairsWithItsLeftoversContent`,
`TestAReplacementWaitingOnALeftoverNeverPairsWithItsContent` and
`TestADrainedReplacementNeverPairsWithALeftoversContent`. Until the leftover ends, which nothing
bounds, a rejected channel is missing from `/api/streams` and `GET /channels`, a deviation OUT-13
states.

**Deviation from SM1.I1: a started replacement beside a leftover.** A restart's replacement starts
beside a leftover once one more drain timeout passes (`leftoverEndOrBound`,
`internal/hub/reconcile.go`, waited on in `installChannel`, `internal/hub/hub.go`). A replacement whose
chain fails before its sink opens its first Configuration reports no content word of its own. One such
failure: the strict start policy refusing a declared track its input does not carry (`decideAbsent`,
`internal/channel/sink.go`), a permanent defect that fails the channel at once, so a restart reapply
that adds a track the feed lacks puts `failed` beside the leftover's LIVE. A retryable failure before
the first open reaches `restarting` first. The replacement's `restarting` and `failed`, with their
reasons, sit beside the leftover's open word until the leftover's pipeline ends, which nothing bounds.
This is allowed: the record is the replacement's own and true, and the alternative is keying content
per pipeline. The store plays no part: it opens the replacement's Configuration as it opens any
(`OpenWrite`, `internal/store/memory.go`). Held by
`TestAStartedReplacementPairsItsRecordWithALeftoversContent`, `internal/monitor/axes_test.go`, which
reads both pairs over the real store. Its replacement's scripted source fails to start, which no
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
  note right of Unlatched: an event before the first Configuration opens is dropped (A7)
```

| ID | Move | At | Held by | Open |
|---|---|---|---|---|
| SM2.A1 | **latch**: SourceLost latches each track in scope with the loss's number and breaks every run of real media in progress on them | `Detector.Observe`, `internal/loss/detector.go` | `TestSourceLostSatisfiesTheTimeoutOutrightAndAUnitClearsIt`, `internal/loss/detector_test.go` (latched, down at once); `TestSourceLostDiscardsEveryRunInProgress` (every run in progress broken) | none |
| SM2.A2 | **scope of a Lost**: the tracks whose `trackSpec.input` is the event's `Input`. No input named: every track. An input that owns no track: every track as well, because an empty list means every track. On a channel that declares a standby (`trackSpec.pair`), the tracks the named active declares (`trackSpec.active`) and every track no active declares: a redundant pair's legs do not speak to the sink, and the arbiter says one Lost for each active whose tracks no leg the channel is on carries (`arbiter.voice`, `internal/ingest/redundancy.go`) | `Sink.sourceSaid`, `internal/channel/sink.go`, `lostTracks` (the pair rule, the empty rule); `trackSpec.input` and `trackSpec.active`, set by `declaredTracks` (`internal/channel/stages.go`) | a named input: `TestOneInputsSourceLostFillsOnlyThatInputsTracks`, `internal/channel/partialloss_test.go`; none named: `TestSourceLostSatisfiesTheTimeoutOutrightAndAUnitClearsIt`, `internal/loss/detector_test.go`; a pair and a split ladder: `TestAPairLostFillsEveryTrackOfThePair`, `internal/channel/pairloss_test.go`, `TestASplitLadderLostActiveFillsOnlyItsOwnTracks`, `internal/channel/splitladder_test.go`, `TestASplitLadderDeclaresEachTrackOnTheActiveThatCarriesIt`; `TestAPairSpeaksToTheChannelWithOneVoice`, `internal/ingest/redundancy_test.go`. An input that owns no track: none, and none can hold it (below) | none. The empty-owner rule is unreachable, so no test holds it: the loader refuses an input with no track (`internal/config/schema/input.cue`, `internal/config/testdata/cases/input-fields-out-of-bound/want-error.txt`) and a track name two actives declare (`checkTrackNames`, `internal/config/load.go`), so on a channel with no standby every input owns a track, and on one with a standby the pair rule scopes the Lost |
| SM2.A3 | **ownership**: a track's `input` and `address` are its active's where an active declares it, else the first declaring input's in sorted order, and every other input that declares it is a standby leg (`trackSpec.standbys`, in name order). The loader refuses a standby that redeclares a track with another kind, bandwidth, language, codec, resolution or channels, so which input sorts first changes none of those; its pid, rendition and reference mark may differ. | `declaredTracks`, `internal/channel/stages.go`; `trackSpec.standbys`, `internal/channel/sink.go`; `InputNames`, `internal/config/channel.go` (the sorted order) | `TestAPairedTracksStartDeadlineDefectNamesEveryLegActiveFirst`, `internal/channel/inputaddress_test.go` (the active takes the track and the standbys follow in name order); the dedup: `TestASplitLadderDeclaresEachTrackOnTheActiveThatCarriesIt`, `internal/channel/splitladder_test.go`; the loader's refusal: `TestAStandbyRedeclaresATrackWithItsKind`, `internal/config/loadrules_test.go`, `TestAStandbyRedeclaresATrackWithItsAttributes` | none. Ownership reaches only the strict-start defect's text, which names every leg; a pair's Lost is scoped by `trackSpec.active` (SM2.A2) |
| SM2.A4 | **clear by transport**: Connected or Reconnected clears every track's latch, whichever input said it. It concludes nothing: the encoder behind a socket may still be dead. On a redundant pair only the arbiter's Reconnected reaches the sink, said when a leg the channel is on carries again. A heartbeat latches and clears nothing: it moves the detector's edge, and the sink decides on it at the next tick, not at once | `Detector.Observe`, `internal/loss/detector.go`; `Sink.sourceSaid`, `internal/channel/sink.go` (the heartbeat return); `lostTracks` returns every track for any event but a Lost naming an input | `TestATransportComingBackIsNotMediaComingBack`, `internal/loss/detector_test.go` (the detector half: the clear, which concludes nothing); `TestAnotherInputsConnectedClearsALostInputsLatch`, `internal/channel/partialloss_test.go` (the sink half, and its heartbeat arm: a heartbeat clears none); `TestAHeartbeatDoesNotBreakARecoveryWhoseStampsTrailTheClock`, `internal/channel/fill_test.go` (a heartbeat gets no decision of its own); `TestAPairSpeaksToTheChannelWithOneVoice`, `internal/ingest/redundancy_test.go` (a leg's events stop at the arbiter) | a known limit: a clear by transport also clears a latch whose own input is still down. On a split ladder one active's Reconnected clears a sibling active's latch; on a channel with several inputs and no standby another input's Connected does. The tracks stay filled, because a fill ends only on sustained media (SM2.A6), and no case is known where a track leaves its fill without media. A pair is not affected |
| SM2.A5 | **clear by media**: a unit on a latched track clears the latch of every track that same loss latched, and no other | `Detector.Saw`, `internal/loss/detector.go` | `TestSourceLostSatisfiesTheTimeoutOutrightAndAUnitClearsIt`, `internal/loss/detector_test.go` (every track that loss latched); `TestAUnitClearsOnlyTheLatchesOfItsOwnLoss` (and no other: two losses) | none |
| SM2.A6 | **after the clear**: coming back needs a sustained run of real media, and no more than one transition per hysteresis window | `Detector.Decide` and `Settled`, `internal/loss/detector.go` | `TestRecoveryIsNotDeclaredOnASingleUnit`, `internal/loss/detector_test.go`, `TestRecoverySustainedPastTheWindowEndsTheLoss`, `TestAtMostOneTransitionPerWindow` | none |
| SM2.A7 | withdrawn: no event reaches the detector before a generation. `Sink.sourceSaid` (`internal/channel/sink.go`) returns while the detector is nil, which it is until the first Configuration opens, so a Lost before that is dropped | none | none | none |

**Which door says what.** Every contribution door and `udp`, `rtp`, `srt` input runs as a `branch`
(`branch.run`, `internal/ingest/composite.go`), and the branch's session ends in a Lost naming
its input; the next session opens with Connected the first time and Reconnected every time after
(`session`, by `b.bound`). hls-pull adds a second pair inside one session: Lost when every track of
the input was served nothing for its idle timeout (`idle`, `internal/ingest/hlspull.go`), Reconnected
when a track delivers again (`recovered`), once each (`s.gone`, SM7). A pull input therefore speaks
while its session is open, and the latch it sets is cleared by SM2.A4 or SM2.A5 like any other. On a
channel that declares a standby, every input is a leg of one redundant pair: its Lost, Connected and
Reconnected go to the arbiter only (`relayEvents`, `internal/ingest/composite.go`), and the sink hears
the arbiter's Switched and its own Lost and Reconnected for each active.

**No latch crosses a takeover.** The hand-off passes only sockets and anchors (`Offer`,
`internal/ingest/handoff/handoff.go`), so the taker's detector starts fresh. A forwarded udp or rtp
input that is silent on the running node cannot pass the same-cut gate (SM5.A7), so the takeover is
refused rather than handed over. What the taker says for a connection-fed track in the reconnect gap is
not determined.

Illegal in the types, reached: a latch cleared while its input is still down (SM2.A4, another input's
Connected on a channel with no standby, or a sibling active's Reconnected on a split ladder). The
silence clause takes over, so the fill waits for the loss timeout where the transport had said it at
once. Illegal, not reached: a latch on a track whose input is alive, whether from a standby's loss or
from a sibling active's on a split ladder, and a latch on an undeclared track (`Detector.Observe`,
`internal/loss/detector.go`, scopes only declared subjects).

## SM3. Node drain

The drain is one deadline spent over ordered phases (`drain`, `cmd/open-origin/serve.go`), except for
the seal, which has a bound of its own (SM3.P10). Every phase runs whatever the one before it did with
the deadline. The table below lists the phases in the order they run. A node a taker answered leaves by
a second way out, `takenOver`, with phases of its own (SM3.T1 to SM3.T9).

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
    ChannelsStoppedAtOnce --> OverrunReported: SM3.T7
  }
  HandingOver --> Exited: exit 0, signals unread (SM3.T9)
```

| ID | Phase | At | What changes |
|---|---|---|---|
| SM3.P1 | readiness fails | `drain`, `cmd/open-origin/serve.go`; `Readiness.BeginDrain`, `internal/monitor/handler.go` | `/readyz` answers 503 `draining` (`readyz`, `internal/monitor/handler.go`); `Transactions` refuse Apply and Reload (`Apply` and `Reload`, `internal/monitor/transaction.go`) |
| SM3.P2 | the contribution doors are told | `drain`, `cmd/open-origin/serve.go`: `CMAFIngestDoor.Drain`, `internal/ingest/cmafingest.go`; `SRTDoor.Drain`, `internal/ingest/srt.go`; the eRTMP keyring's `draining` (`cmd/open-origin/serve.go`), read through `ERTMPDoorOptions.Draining` (`internal/ingest/ertmp.go`) | each door refuses a new session `draining` on its own refusal path and counter and keeps the ones it has (SM3.D1 to SM3.D3); a new wait for a CMAF rebind does not start (`awaitRebind`, `internal/ingest/cmafingest.go`) |
| SM3.P3 | delivery drains | `drain`, `cmd/open-origin/serve.go`; `DrainDelivery`, `internal/output/listeners.go` | the public listener drains: `boundServer.draining` closes (`drain`, `internal/output/listeners.go`), `Shutdown` waits for requests in flight, a deadline forces the sockets closed. No door closes here |
| SM3.P4 | channels stop | `drain`, `cmd/open-origin/serve.go`, under the transaction lock (`Quiesce`); `Hub.Stop`, `internal/hub/hub.go`, through `stop`, which sets `closed` | `Hub.closed` is set, so no reconcile installs a channel (`put`, `internal/hub/hub.go`; `Reconcile` and `releaseLocked`, `internal/hub/reconcile.go`); each channel gets SM1.L8 and finishes the position in hand |
| SM3.P5 | open packs are sealed | `drain`, into `sealOpenPacks`, `cmd/open-origin/serve.go` | only when every channel stopped without error, under its own bound (SM3.P10) |
| SM3.P9 | unwritten positions are marked, whether or not P5 ran | `drain`, into `markUnwritten`, `cmd/open-origin/serve.go`, and `output.MarkUnwritten`, `internal/output/writer.go` | each position the spill tier still holds unwritten is logged as a closed span the volume did not keep, two rows (SM4.W9) |
| SM3.P8 | the contribution doors close | `drain`, `cmd/open-origin/serve.go`; `CloseIngest`, `internal/output/listeners.go`, into `closeIngest` | the eRTMP and CMAF-Ingest doors close and `http.Server.Close` drops what each held; its error is reported as delivery's, and it spends none of the deadline |
| SM3.P6 | control drains | `drain`, `cmd/open-origin/serve.go`; `DrainControl`, `internal/output/listeners.go` | the control listener, last, so the observability outlives the drain |
| SM3.P7 | the run ends | `serve`, `cmd/open-origin/serve.go`: `supervise` returns, then the deferred `srt.Close()` runs | the SRT door's listener closes, which closes every SRT session |
| SM3.P10 | the seal has a bound of its own | `sealOpenPacks`, `cmd/open-origin/serve.go`, which gives `CommitOpenPacks` the bound `SealBound(drainTimeout)`, `internal/store/spill.go` | the slowest commit this run timed, times the packs to seal, never below the drain timeout: not what the phases before it left of the drain deadline |
| SM3.P11 | a seal its bound cut short | `sealOpenPacks`, `cmd/open-origin/serve.go` | the packs are left footerless; one WARN `the drain could not finish sealing this run's open spill packs within its bound`, and the next start recovers them to their whole segments |
| SM3.P12 | a SIGTERM or SIGINT during the start | `watchStart`, `cmd/open-origin/serve.go`; `loop` drains what the start got to; `reclaim` ends a start signalled during the reclaim | readiness fails at once (a second setter of SM3.F1), and the start's channels drain; a signal during the reclaim ends the start with nothing to drain |

Held by, the phases, in `cmd/open-origin/drain_test.go` where no file is named:

- The order: `TestEveryDrainPhaseRunsEvenWhenTheOneBeforeItOverran`;
  `TestADrainStopsTheChannelsAfterATransactionInFlight`;
  `TestAReloadQueuedBehindATransactionIsRefusedOnceTheDrainBegins`;
  `TestTheDrainClosesTheDoorsOnlyAfterTheChannelsHaveStopped`;
  `TestTheDrainTellsEveryDoorBeforeItDrainsDelivery`.
- P1 to P3: live (ffmpeg), `TestEveryDoorKeepsItsSessionAndRefusesANewOneThroughTheDrain` (the drain
  test of the doors below) and
  `TestASIGTERMDrainFailsReadinessBeforeItFinishesAnInFlightSegment` (readiness first),
  `internal/live/drain_live_test.go`.
- P4: `TestEveryAdmittedChannelReachesStopped`, `TestAReconcileAfterStopStartsNothing` and
  `TestAStopBetweenInstallAndStartStartsNothing`, `internal/hub/drain_test.go`.
- P5: `TestEveryDrainPhaseRunsEvenWhenTheOneBeforeItOverran` and
  `TestADrainSealsEveryOpenPackAfterTheOtherPhasesSpentTheDeadline`.
- P9: `TestADrainMarksWhatItsLastCommitLeavesUnwritten`.
- P8: `TestTheDrainClosesTheDoorsOnlyAfterTheChannelsHaveStopped`, and
  `TestTheContributionDoorsCloseAfterTheChannelPhase`, `internal/output/doors_test.go`.
- P6: only at the listener level, `TestTheControlPlaneOutlivesDeliveryDuringADrain`,
  `internal/output/listeners_test.go`. No test of `drain` fails if `DrainControl` moves before the
  channel stop.
- P7: none, and nothing would fail if the defer went, because process exit closes the socket.
- P10: `TestADrainSealsEveryOpenPackAfterTheOtherPhasesSpentTheDeadline`,
  `TestADrainSealCutShortSaysTheNextStartRecoversThePacks`, and
  `TestSealBoundIsTheSlowestCommitTimesThePacksNeverBelowTheFloor` and
  `TestTheSealBoundTakesTheSlowestTrackAndCountsARollStillCommitting`, `internal/store/spill_test.go`.
- P11: `TestADrainSealCutShortSaysTheNextStartRecoversThePacks`, and
  `TestSealingStopsWaitingWhenTheDeadlineIsGone`, `internal/store/spill_test.go`.
- P12: `TestASIGTERMBeforeTheSignalLoopDrainsAndExitsCleanly`,
  `TestALoopDrainsAStartThatWasInterrupted` and `TestAStartStoppedDuringTheReclaimEndsThere`,
  `cmd/open-origin/startsignals_test.go`.

A SIGHUP during the drain is refused with a line (`refuseReloads`, `cmd/open-origin/serve.go`; held by
`TestASIGHUPDuringTheDrainIsRefusedWithALine`, `cmd/open-origin/startsignals_test.go`). No row states
it.

### The takeover exit

A taker's answer ends the loop through `takenOver`, not `drain`. Relative to the phases above it never
fails readiness, tells and closes the doors before the channels stop, closes SRT at once, stops the
channels at once, does not seal (the packs were committed before the answer), and drains delivery and
control after the channels. SM17 is the running node's end of the takeover before the answer; SM5 the
hand-off frames.

| ID | Phase | At | What changes | Held by | Seen as |
|---|---|---|---|---|---|
| SM3.T1 | the taker's answer ends the loop | `loop`, `cmd/open-origin/serve.go`, into `takenOver`, `cmd/open-origin/takeover.go` | the loop returns through `takenOver`, not `drain` | `TestATakeoverHandsHTTPToTheTakerOnlyOnceItAnswers`, `cmd/open-origin/handoff_test.go` (the loop returns nil after the taker answered) | n/a |
| SM3.T2 | readiness stays unset | no `BeginDrain` in `takenOver`, `cmd/open-origin/takeover.go` | `/readyz` answers on the channels' states. While a taker is on the hand-off socket (`restarter.handing`, from `began` to the exit), a transaction is refused 503 with `TakeoverRefusal` (`Apply`, `internal/monitor/transaction.go`), and a SIGHUP is refused with a WARN `reload refused: a takeover of this node is under way` (`reload`, `cmd/open-origin/serve.go`). A change committed between the taker's load of its configuration and `began` is still applied here and undone at the hand-over (ADR-0017 rule (g), a known limit) | `/readyz`: live, `TestAPressHandsTheNodeOverAndEveryChannelServesOn`, `internal/live/press_live_test.go` (it never answers `draining`); the refusals: `TestATakeoverRefusesEveryTransactionUntilItEnds`, `internal/monitor/transaction_test.go`, and `TestASIGHUPDuringATakeoverAppliesNothing`, `cmd/open-origin/reapply_test.go` | the 503 `refusal` and the WARN, for a write in the window |
| SM3.T3 | the doors are told draining, then closed at once, before the channels stop; a sender's session does not move, it reconnects to the taker | `takenOver`, `cmd/open-origin/takeover.go` | without the close the doors would close only when `Serve` returns (`closeIngest`, `internal/output/listeners.go`), after delivery and control drained. That sessions do not move is ADR-0017's ("A takeover is seamless for `udp` and `rtp` input only") | `TestATakenOverNodeClosesItsDoorsBeforeItsChannelsStop`, `cmd/open-origin/takeoverexit_test.go`; the SRT port is free before the channels stop: `TestATakenOverNodeFreesItsSRTPortForTheTakerBeforeItsChannelsStop`, `cmd/open-origin/takeoverorder_test.go` | n/a |
| SM3.T4 | the channels stop at once, under `Quiesce`, not at a boundary | `takenOver`, `cmd/open-origin/takeover.go`, into `Hub.StopAtOnce`, `internal/hub/hub.go` | each channel is cancelled with the cause `hub.ErrTakenOver`, and its sink abandons the open position as an overrun stop does (SM1.C10): a reader of that position retries against the taker. | `TestARunningNodeHandsOverWithoutFinishingAPositionItsClosedInputCannotEnd`, `cmd/open-origin/handoff_test.go`; the abandoned position: `TestATakenOverNodesStopAbandonsThePositionItWasWriting`, `internal/channel/takeoverstop_test.go` | n/a |
| SM3.T5 | no seal: the packs were committed before the answer (SM17.M2); after the answer the tier marks unwritten, writes the held unkept rows through and drops | `serveHandoff`, `cmd/open-origin/takeover.go` | the seal and its refusal belong to SM17 | `TestATakeoverHandsHTTPToTheTakerOnlyOnceItAnswers`, `cmd/open-origin/handoff_test.go` (the tier is asked `seal`, then `drop`), `TestARunningNodeMarksWhatItHoldsUnwrittenOnceTheTakerAnswered` | n/a |
| SM3.T6 | delivery, then control, drain after the channels; one INFO, exit 0 | `takenOver`, `cmd/open-origin/takeover.go` | INFO `handed over to the process taking this node over; exiting` | the order: `TestATakenOverNodeStopsItsChannelsThenDrainsDeliveryThenControl`, `cmd/open-origin/takeoverorder_test.go`; the line, live: `TestAnHLSPullChannelRidesThroughATakeover`, `internal/live/hlspull_takeover_live_test.go` (cmafposter); exit nil: `TestATakeoverHandsHTTPToTheTakerOnlyOnceItAnswers`, `cmd/open-origin/handoff_test.go` | n/a |
| SM3.T7 | failure: a deadline overrun on the takeover exit (listeners force-closed) | `takenOver`, `cmd/open-origin/takeover.go` | the hand-over INFO carries `phase` and `error` as `drain`'s line does (`drainPhase`, `cmd/open-origin/serve.go`, shared); the exit still returns nil on an overrun | `TestAHandOverThatOverranItsDrainSaysSoAsTheDrainDoes`, `cmd/open-origin/takeoverexit_test.go` | INFO `handed over to the process taking this node over; exiting` with `phase` and `error` |
| SM3.T8 | failure: the taker answered and had not read what this node forwarded (`End` returns `ErrTakerStalled`); the node exits anyway | `takenOver`, `cmd/open-origin/takeover.go` | the ERROR names the `datagrams` and `bytes` `End` discarded | `TestATakerThatStopsReadingAfterItAnswersIsSaidOnceAndTheNodeExits`, `cmd/open-origin/handoff_test.go`; the sizes: `TestTheUntakeableEndSizesWhatItDiscards`, `cmd/open-origin/takeoverdiscard_test.go`, and `TestEndSizesTheDatagramsItDiscards`, `internal/ingest/handoff/handoff_test.go` | ERROR `the process taking this node over answered but had not read what this node forwarded`, with `datagrams` and `bytes` |
| SM3.T9 | a SIGTERM or SIGINT on the takeover exit is not read: the loop has returned and nothing reads the signals | `loop`, `cmd/open-origin/serve.go`; `takenOver`, `cmd/open-origin/takeover.go` | nothing, by design: the exit is bounded by the drain timeout, and `docs/adr/0017-takeover.md` states it | none | n/a |

### The flags

| ID | Flag | Set | Read |
|---|---|---|---|
| SM3.F1 | `Readiness.draining` (`internal/monitor/handler.go`) | P1; and P12 (`watchStart`, `cmd/open-origin/serve.go`). Never on the takeover exit (SM3.T2) | `/readyz` (`readyz`, `internal/monitor/handler.go`); `Transactions.draining` (`internal/monitor/transaction.go`) |
| SM3.F2 | `CMAFIngestDoor.draining` (`internal/ingest/cmafingest.go`) | P2; and SM3.T3 (`takenOver`, `cmd/open-origin/takeover.go`) | `awaitRebind`, `internal/ingest/cmafingest.go`; `ServeHTTP`, for the new-source check (`established`) and the truncation check (`errIngestTruncated`) |
| SM3.F3 | `boundServer.draining`, a channel (`internal/output/listeners.go`) | P3 and P6, one per listener | each request through `drainingOf` (`internal/output/listeners.go`): a held past-end refusal is answered at once (`TestADeliveryDrainAnswersAHeldPastEndRefusalAtOnce`, `internal/output/programmeendhold_test.go`) |
| SM3.F4 | `Hub.closed` (`internal/hub/hub.go`) | P4, in `stop`, `internal/hub/hub.go`; and SM3.T4, through the same `stop` | `put`, `internal/hub/hub.go`; `Reconcile` and `releaseLocked`, `internal/hub/reconcile.go` |
| SM3.F5 | `Channel.stopping` (`internal/hub/channel.go`) | P4, and any stop (`Channel.stop`, `internal/hub/channel.go`) | `stopRequested` (`internal/hub/channel.go`), asked by `supervise` and `backoff`; `Start` |
| SM3.F6 | `SRTDoor.draining` (`internal/ingest/srt.go`) | P2; and SM3.T3 (`takenOver`, `cmd/open-origin/takeover.go`) | `admit`, `internal/ingest/srt.go` |
| SM3.F7 | `ertmpKeyring.draining` (`cmd/open-origin/serve.go`, wired in `ertmpDoorOptions`) | P2; and SM3.T3 (`takenOver`, `cmd/open-origin/takeover.go`) | each eRTMP publish after its handshake, through `ERTMPDoorOptions.Draining` (`serve`, `internal/ingest/ertmp.go`) |

Held by, the flags:

- F1: live, `TestASIGTERMDrainFailsReadinessBeforeItFinishesAnInFlightSegment`,
  `internal/live/drain_live_test.go`; and
  `TestASIGTERMDuringAReapplyFailsReadinessAtOnceAndDrainsInsideOneDeadline`,
  `cmd/open-origin/drain_test.go`.
- F2, F6 and F7: `TestTheDrainTellsEveryDoorBeforeItDrainsDelivery`, `cmd/open-origin/drain_test.go`.
- F3: `TestADeliveryDrainAnswersAHeldPastEndRefusalAtOnce`, `internal/output/programmeendhold_test.go`.
- F4: `TestAReconcileAfterStopStartsNothing` and `TestAStopBetweenInstallAndStartStartsNothing`,
  `internal/hub/drain_test.go`.
- F5: `TestAChannelThatFailedWhileStoppingIsNotRestarted`, `internal/hub/drain_test.go`.

### What each door does to a live session, and to a new one

| ID | Door | Live session at the drain | New session during the drain | Held by | Open |
|---|---|---|---|---|---|
| SM3.D1 | eRTMP | kept: the accept loop keeps no set of connections (`accept`, `internal/ingest/ertmp.go`). The session ends when its channel stops in P4, and the listener closes in P8. On the takeover exit it is dropped at the answer, before the channels stop (SM3.T3) | refused `draining` at publish, after the handshake (`serve`, `internal/ingest/ertmp.go`, `RejectAction`), counted on `transport="ertmp"` | `TestADrainingERTMPDoorRefusesANewPublishAndKeepsItsLiveOne`, `internal/ingest/doordrain_test.go`; `TestNoERTMPRefusalWritesAStringItDoesNotDeclare`, `internal/ingest/ertmpcanary_test.go` (the `draining` row); `TestTheContributionDoorsCloseAfterTheChannelPhase`, `internal/output/doors_test.go` (the doors close after the channel phase), `TestAContributionSessionStillOpenDoesNotSpendDeliverysDeadline` (an open session does not spend delivery's deadline); live, the drain test, `TestEveryDoorKeepsItsSessionAndRefusesANewOneThroughTheDrain`, `internal/live/drain_live_test.go` (the channel lost no input, opened no filler and concealed nothing during the drain) | none |
| SM3.D2 | CMAF-Ingest | kept: a POST in flight, and a publisher's next per-fragment POST, is delivered until its channel stops in P4, and `http.Server.Close` drops what is left in P8. A peer's cut inside a fragment after P2 is refused `fragment-malformed`, not a loss (`ServeHTTP`, `internal/ingest/cmafingest.go`) | a new source, one that does not already publish that point with no wrong credential (`ServeHTTP`, `internal/ingest/cmafingest.go`), is refused `draining` before routing, 503 with no Retry-After (`ingestRefusalStatus`), counted on `transport="cmaf-ingest"`; after P8 it is refused at TCP | `TestADrainingCMAFIngestDoorRefusesANewSource`, `internal/ingest/doordrain_test.go`, `TestADrainingCMAFIngestDoorKeepsThePostInFlight`; `TestAtTheDrainAPublishersNextPostIsDelivered`, `internal/ingest/cmafdoor_test.go` (a publisher's next POST is delivered); `TestNoCMAFIngestRefusalWritesAPathItDoesNotDeclare`, `internal/ingest/cmafcanary_test.go` (the `draining` row); the drain test | none |
| SM3.D3 | SRT | kept: closed by the defer in SM3.P7, after `supervise` returns. A session ends when its channel stops in P4, and the rest when P7 closes the listener. On the takeover exit SRT closes at once (SM3.T3) | refused `draining` in `admit`, before the route is parsed (`internal/ingest/srt.go`, REJ_CLOSE), counted on `transport="srt"`; `Serve` keeps accepting until P7 | `TestADrainingSRTDoorRefusesANewCallerAndKeepsItsLiveOne`, `internal/ingest/doordrain_test.go`; `TestNoSRTRefusalWritesAStreamIDItDoesNotDeclare`, `internal/ingest/srtcanary_test.go` (the `draining` row); the drain test | none |
| SM3.D4 | UDP, RTP, SRT caller, hls-pull | no door: the feed is the node's own socket or fetch and ends with its channel in P4 (the branch returns when its context ends, `branch.run`, `internal/ingest/composite.go`) | not applicable | none; the drain test skips udp (`TestEveryDoorKeepsItsSessionAndRefusesANewOneThroughTheDrain`, `internal/live/drain_live_test.go`) | no test drives a drain on these inputs |

Illegal in the flags, reached: `Readiness.draining` set with every channel still running (P1 to P4, by
design: the node is being taken out of rotation while it finishes), `Hub.closed` set with a channel not
yet stopped (inside P4), a contribution door draining and still open (P2 to P8, by design: each
channel finishes its position on its own feed), and on the takeover exit a node exiting
with readiness never failed (SM3.T2, ADR-0017). Illegal, not reached: a channel installed after
`Hub.closed` (`TestAReconcileAfterStopStartsNothing`, `internal/hub/drain_test.go`).

## SM4. The missing span

A span is a run of grid positions a track did not produce, identified by (ConfigID, track, From).
`api.SegmentsMissing` rows with that key are its rows. **One row is open**: a reader extends it to its
own bound. **More than one row is closed**: the largest To is its exact extent. **An unkept span is
closed at its first row**, whatever its count. The writer's mirror of the state is
`fragmenter.missingFrom` (`internal/packager/fragment.go`): the From of the open span, or
`noSegment`. A second family of closed spans, `Unkept`, is written where the volume did not keep a
position (SM4.W8 to SM4.W14).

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
| SM4.W1 | **opens**, one row: the backstop rules a position missing with no span open. An overdue position that has media is not ruled missing (`produced`) | `Packager.CheckDeadlines` through `fragmenter.checkDeadline`, `internal/packager/fragment.go` (`spanOpenedThisCall` marks the row) | `TestASpanDeadForManyPositionsIsOneRowUntilItCloses`, `internal/packager/fragment_test.go` (one row while open) | none |
| SM4.W2 | **opens**, one row: a push jumps over positions nobody ruled on | `ruleSkipped`, `internal/packager/fragment.go`, called by `push` and by `loseHead`, `internal/packager/gop.go` | `TestThePositionsBeforeATracksFirstUnitPastTheHandoverAreMissing`, `internal/packager/handover_test.go` | none |
| SM4.W3 | **grows, silently**: the backstop rules more positions with the span open; no row, `missingFrom` unchanged | `Packager.CheckDeadlines` through `fragmenter.checkDeadline`, `internal/packager/fragment.go` | `TestASpanDeadForManyPositionsIsOneRowUntilItCloses`, `internal/packager/fragment_test.go`, `TestCheckDeadlinesKeepsReportingATrackThatStopsEntirely` | none |
| SM4.W4 | **closes**, a second row: a segment completes above `missingFrom`; the extent is `[missingFrom, openSeg)`. `missingFrom` is cleared | `closeSegment`, `internal/packager/fragment.go` | `TestRecoveringAmendsTheSpanExactlyOnce`, `internal/packager/fragment_test.go` | none |
| SM4.W5 | **closes or opens**, at the end of a Configuration: a span already open gets its second row. With none open and positions its last completion never reached, one row is written and the span stays open for its readers, bounded at the handover | `closeMissingSpan`, `internal/packager/fragment.go` | `TestTheConfigurationEndingAmendsAStillOpenSpanOnce`, `internal/packager/fragment_test.go` (an open span gets its second row); the none-open branch: `TestALaggedChannelsStopRecordsUpToTheWallClockMissingOnItsOwnNamespace`, `internal/channel/frontier_test.go`, `TestAResumeClosesTheSpanItsPredecessorLeftOpen`, `internal/channel/resumedspans_test.go` | none. Every reader bounds the one row at the handover (SM4.R1, SM4.R2) |
| SM4.W6 | **closes at a resume**: a resumed run writes the outage the restart itself is as two identical rows, and closes at its own From a span its predecessor left at one row. A From that holds an unkept row is closed already: no hole is adopted from it | `unsettled`, `internal/channel/generation.go` (the one-row close, with its unkept test); `adoptedHoles`, `internal/output/writer.go` (two rows) | `TestAResumeClosesTheSpanItsPredecessorLeftOpen`, `internal/channel/resumedspans_test.go`, `TestAResumeMarksTheCellItsPredecessorEndedIn`; `TestALoneUnkeptRowIsNotAnOpenSpanToTheResumingRun`, `internal/channel/loneunkept_test.go` | none |
| SM4.W7 | **states nothing** for a taker beside a predecessor that still runs: `unsettled` and `killedBuilding` return nothing while `predecessorRuns` | `unsettled`, `killedBuilding` and `predecessorRuns`, `internal/channel/generation.go` | `TestATakerOpensBesideARunningPredecessorWithNoGap`, `internal/channel/takeover_test.go` | none |
| SM4.W8 | **closes, unkept**: a position the ring lets go that no pack holds (a refused, failed or fenced write or commit, `unwrittenLocked`, `internal/store/spill.go`; handed over by `takeUnwritten`, through the session, `AppendChunk`, `internal/store/memory.go`) is logged by its writer as a closed span of two rows with `Unkept` | `recordUnwritten`, `internal/output/writer.go` | `TestARefusedPositionIsMarkedMissingWhenTheRingLetsItGo`, `internal/store/unwritten_test.go`, `TestEachCauseOfAnUnwrittenPositionIsMarkedWhenTheRingLetsItGo`; `TestARefusedPositionTheRingLetGoIsAGapToTheNextProcess`, `internal/output/unwritten_test.go` | none |
| SM4.W9 | **closes, unkept, at the drain's last commit** (SM3.P9): two rows per run | `Spill.Unwritten`, `internal/store/takeover.go`, to `MarkUnwritten`, `internal/output/writer.go` | `TestADrainMarksWhatItsLastCommitLeavesUnwritten`, `cmd/open-origin/drain_test.go`; `TestARefusedPositionTheRingStillHeldAtTheEndIsAGapToTheNextProcess`, `internal/output/unwritten_test.go` | none |
| SM4.W10 | **closes, unkept, at a takeover's answer**: the running node marks through its held log and writes the rows through (`WriteUnkept`) before the drop; a takeover refused at the seal or taken back marks nothing | `serveHandoff`, `cmd/open-origin/takeover.go` | `TestARunningNodeMarksWhatItHoldsUnwrittenOnceTheTakerAnswered`, `cmd/open-origin/handoff_test.go` | none |
| SM4.W11 | the taker **adopts** the unkept spans the running node wrote after the taker loaded the log | `adoptUnkept`, `internal/timeline/takeover.go` | `TestARunningNodeMarksWhatItHoldsUnwrittenOnceTheTakerAnswered`, `cmd/open-origin/handoff_test.go` (the taker adopts at its release); `TestATakerAdoptsTheUnkeptSpansTheRunningNodeWroteAfterItLoaded`, `internal/timeline/takeover_test.go` | none |
| SM4.W12 | failure: a writer's unkept span whose rows do not append is lost: one WARN, not tried again; a later process lists the positions with no gap mark | `recordUnwritten`, `internal/output/writer.go` | `TestASpanTheTimelineRefusesIsLogged`, `internal/output/unwritten_test.go` | none |
| SM4.W13 | failure: the same loss at the last commit: `MarkUnwritten`'s error at the drain, or at a takeover `MarkUnwritten`'s or `WriteUnkept`'s; the same WARN (`unmarkedSpans`, `cmd/open-origin/serve.go`) | `markUnwritten`, `cmd/open-origin/serve.go`; `serveHandoff`, `cmd/open-origin/takeover.go` | `TestADrainSaysWhenItsLastCommitsMarksDoNotReachTheLog`, `cmd/open-origin/drain_test.go`; `TestTheLastCommitAtATakeoverSaysWhenItsMarksDoNotReachTheLog`, `cmd/open-origin/takeoverexit_test.go`, two subtests | none |
| SM4.W14 | failure: a SIGKILL or a crash marks nothing: a position the ring still held unwritten is listed by the next process with no gap mark | `markUnwritten`, `cmd/open-origin/serve.go` | none | a known limit, which `docs/runbook.md` tells the operator (A11, "If the node is killed while this has fired") |
| SM4.R1 | **read**: the manifests. An open span is extended to the smaller of the live edge and the backstop's frontier, `DeadlineGraceSegments` behind the view instant (or the published ruling); a closed span is read at its largest To; an unkept span at its first row's extent, never extended. A closed Configuration's open span is bounded at its handover | `missingSpans`, `internal/timing/projection.go` (a span is open when it has one row and is not unkept), via `MissingSegments`, called by `mediaRuns`, `internal/hls/media.go`, and `trackRun`, `internal/dash/timeline.go` | `TestMissingSegmentsEnumeratesOnlyTheListableRun`, `internal/timing/missingextent_test.go`, `TestIsMissingAnswersOnePositionWithoutAWindow`; `TestALoneUnkeptRowIsReadAtItsOwnExtent`, `internal/timing/missingextent_test.go`; `TestARetiredConfigurationsOpenSpanIsExtendedOnItsOwnGrid`, `internal/timing/regrid_test.go` | none |
| SM4.R2 | **read**: the catch-up route, through SM4.R1's rule (`timing.MissingSegments`), with an ended Configuration's open span bounded at its successor's handover (`timing.FillHandovers`) | `missingReader`, `internal/monitor/catchup.go`: `newMissingReader` and `within` | `TestTheCatchUpRouteCountsEachProgrammesSpan`, `internal/monitor/catchup_test.go`; `TestTheCatchUpRouteStopsAnEndedConfigurationsSpanAtItsHandover`, `internal/monitor/catchupspans_test.go` (an ended Configuration's span stops at its handover), `TestTheCatchUpRouteCountsNothingForAConfigurationASuccessorTookOverWholly` (a Configuration a successor took over wholly counts nothing) | none |
| SM4.R3 | **read**: the events listing folds the second copy of a closed span, the same key and extent at the same instant, into the first | `restatesSpan`, `internal/monitor/events.go` | `TestTheEventsRouteAnswersTheWindowByDefault`, `internal/monitor/events_test.go` (the route's events equal the window's rows less the second copy) | none |
| SM4.R4 | **read**: the events listing describes an unkept span as the volume's loss, not the track's, exempts it from the image-track resume-floor wording, and gathers each roll's unkept spans into one event. It changes no row and does not decide open or closed | `describe`, `describeUnkept` and `unkeptGroups`, `internal/monitor/events.go` | `TestSpansTheVolumeDidNotKeepReadAsOneEventPerRollNamingTheVolume`, `internal/monitor/missingrows_test.go`, `TestARollThatRefusedOneTrackIsNotJoinedByTheNext`, `TestASpanBelowTheRollsFirstStartsItsOwnEvent`, `TestAThumbnailChannelsRollIsOneEventWhateverOrderItsRowsLand`, `TestASheetJoinsOnlyTheRollWhosePartitionItTrails`, `TestAnImageTracksSheetsTheVolumeDidNotKeepNameTheVolume`, `TestARowTheConsoleLeavesOutDoesNotSplitARoll` | none |

| ID | Combination | Reached | Held by | Open |
|---|---|---|---|---|
| SM4.C1 | an unkept span with one row: every writer appends two, and a second append that fails after the first landed leaves one (`recordClosed`, `internal/output/writer.go`, through `record`; `MarkUnwritten`) | reachable on a partial append failure. Every reader takes it at its first row's extent and never extends it (SM4.R1, SM4.W6). An adopted hole's rows are written with `Unkept` false, so a lone adopted-hole row reads as an open span until the log closes | `TestAnUnkeptSpanMissingItsSecondRowIsNotExtended`, `internal/output/unwritten_test.go`; SM4.R1's and SM4.W6's tests | a known limit: the lone adopted-hole row |

A span that closes with one row is the state a reader cannot tell from one still growing. Two rules
decide open and closed: timing's, which the manifests and the catch-up route read through (SM4.R1,
SM4.R2), and `unsettled`'s (SM4.W6). Both read an unkept span as closed at its first row.

Illegal in the types, reached: a one-row span in a Configuration that has ended (SM4.W5), which every
reader bounds at the handover (SM4.R1, SM4.R2); a one-row unkept span (SM4.C1). A span that opens and
closes at one position (`openSeg == missingFrom`) is not closed by `closeSegment`
(`internal/packager/fragment.go`): it stays open until the next completion. Illegal, not reached:
a span whose From is above the watermark (`unsettled` closes it at its own From if one ever is).

## SM5. The running node's half of the hand-off

The running node's side of the hand-off socket (`Handoff`, `internal/ingest/handoff/takeover.go`): it
forwards what its udp sockets read to the taker, waits for the same-cut gate and the taker's protocol
version, seals, and ends with the taker's answer or a refusal. SM17 is the layer in `cmd/open-origin`
over the same exchange: the outcomes and their lines. The state is a set of fields (`stalled`,
`sealed`, `kept`, `version`, `cutsOK`, `decided`, `answered`) plus three process-wide ones
(`forwardingTo`, `paused`, `ceasedReading`); none is an enum.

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
| SM5.A1 | hand-off accepted → forwarding: the header and sockets are written, then this Handoff becomes the one every socket read forwards to (`handoff.Forward`, called by `deliver`) | `newHandoff`, `internal/ingest/handoff/takeover.go`; `Serve`, `internal/ingest/handoff/handoff.go`; `deliver`, `internal/ingest/udp.go` | `TestOneProcessReadsEachSocketThroughATakeover`, `internal/ingest/handoff_test.go` (forwarded datagrams reach the taker first, in order) | n/a | none |
| SM5.A2 | forwarding → cuts alike: a position both processes cut alike, per track; with GateOn every named track must agree, packaged here or not, and with none every track packaged here must | `compare` and `agreedOnAll`, `internal/ingest/handoff/takeover.go` | `TestAnHLSPullChannelRidesThroughATakeover`, `internal/live/hlspull_takeover_live_test.go` (gate passed on equal digests for every track before the seal) (live, cmafposter); unit `TestTheRunningNodeSealsOnlyWhenTheTakerCutEveryTrackAsItDid`, `internal/ingest/handoff/handoff_test.go`, `TestTheGateWaitsForEveryTrackItGatesNotOnlyThoseThisNodeHasPackaged` (not decided with one track of two) | n/a | none |
| SM5.A3 | cuts alike → gate passed only once the taker's 'V' equals `handoff.Version`, in either order | `agreeLocked` and `theirVersion`, `internal/ingest/handoff/takeover.go` | `TestATakeoverOfAnotherProtocolVersionIsRefusedBeforeTheSeal`, `internal/ingest/handoff/handoff_test.go` | n/a | none |
| SM5.A4 | GateOn with no track → cuts alike at once; the gate still waits for the version | `GateOn`, `internal/ingest/handoff/takeover.go` | `TestATakeoverOfAChannelItForwardsNothingOfEndsWithALine`, `internal/live/takeback_live_test.go` (a udp active failed over to srt: the node seals and hands over) (live, ffmpeg); unit `TestATakeoverOfAnotherProtocolVersionIsRefusedBeforeTheSeal`, `internal/ingest/handoff/handoff_test.go` (with `GateOn(nil)`); `TestAnEmptyNodeIsTakenOverWithNoCutButNotByAnotherVersion`, `cmd/open-origin/handoff_test.go` | n/a | none |
| SM5.A5 | failure: a position cut differently → gate decided against, refused before the seal | `compare`, `internal/ingest/handoff/takeover.go` | `TestTheRunningNodeSealsOnlyWhenTheTakerCutEveryTrackAsItDid`, `internal/ingest/handoff/handoff_test.go` (the taker reads the refusal) | ERROR `the takeover is refused before the seal; this node runs on` (`serveHandoff`, `cmd/open-origin/takeover.go`), plus `/api/streams` `node.restart.state` `refused` with this line as the reason when a press started it | no live test makes the cuts differ |
| SM5.A6 | failure: the taker's version differs, or none came (first frame not 'V', or none by the bound) → refused before the seal | `await`, `theirVersion` and `GiveUp`, `internal/ingest/handoff/takeover.go` | `TestATakeoverOfAnotherProtocolVersionIsRefusedBeforeTheSeal`, `internal/ingest/handoff/handoff_test.go`; `TestAnEmptyNodeIsTakenOverWithNoCutButNotByAnotherVersion`, `cmd/open-origin/handoff_test.go` | Same ERROR as SM5.A5, whose reason carries `handoff.ErrVersion` and names both versions | none |
| SM5.A7 | failure: gate undecided at the same-cut bound → GiveUp refuses ("cut no position alike … within …") | `GiveUp`, `internal/ingest/handoff/takeover.go` (called by `serveHandoff`, `cmd/open-origin/takeover.go`) | `TestAPressTheTakerCannotCutAlikeIsRefusedAndTheNodeRunsOn`, `internal/live/press_live_test.go` (`node.restart.reason` starts with GiveUp's text) (live, ffmpeg); also `TestATakeoverOfAChannelItForwardsNothingOfEndsWithALine`, `internal/live/takeback_live_test.go` (silent udp input); unit `TestTheGateWaitsForEveryTrackItGatesNotOnlyThoseThisNodeHasPackaged`, `internal/ingest/handoff/handoff_test.go` | `node.restart.reason`, and the ERROR `the takeover is refused before the seal` | none |
| SM5.A8 | failure: the taker's connection ends before the gate is decided → ErrTakerGone | `await`, `internal/ingest/handoff/takeover.go` | `TestATakerGoneBeforeItAnswersLeavesTheRunningNodeServingWithNoGap`, `internal/live/takeback_live_test.go` (its `before-the-seal` arm waits for the WARN) (live, ffmpeg) | WARN `the process taking this node over went away before it sealed; this node runs on` (`serveHandoff`, `cmd/open-origin/takeover.go`) | none |
| SM5.A9 | failure: an unknown frame, or an unreadable 'V'/'C' body, from the taker → gate decided with that error | `await`, `internal/ingest/handoff/takeover.go` | `TestABadFrameFromTheTakerDecidesTheGateWithItsError`, `internal/ingest/handoff/handoff_test.go` | the caller logs it as a refusal, ERROR `the takeover is refused before the seal; this node runs on` (`serveHandoff`, `cmd/open-origin/takeover.go`), not as a taker gone | none |
| SM5.A10 | failure: before the seal, a frame the connection cannot take whole → stalled, forwarding ends, gate decided ErrTakerStalled | `stallBeforeSeal`, `internal/ingest/handoff/takeover.go`, called from `send` (and from `StallForwarding`, `internal/ingest/handoff/testseam.go`, which only tests call) | `TestATakerThatStopsReadingHasTheTakeoverTakenBack`, `internal/ingest/handoff_test.go` | WARN `stopped reading what this node forwards before it sealed` (`serveHandoff`, `cmd/open-origin/takeover.go`) | none |
| SM5.A11 | gate passed → sealed: 'S' with the writer terms sent, then `sealed` set | `Seal`, `internal/ingest/handoff/takeover.go` | `TestATakeoverOfAFeedWhoseGOPIsShorterThanDSealsAtTheSameCut`, `internal/live/takeovergop_live_test.go` (live, ffmpeg); `TestAnHLSPullChannelRidesThroughATakeover`, `internal/live/hlspull_takeover_live_test.go` (live, cmafposter); unit `TestATakerThatGoesAwayAfterTheSealLeavesTheRunningNodeToTakeBack`, `internal/ingest/handoff/handoff_test.go` | n/a | none |
| SM5.A12 | failure: Seal on a stalled connection returns ErrTakerStalled and sends nothing | `send`, `internal/ingest/handoff/takeover.go` | `TestATakerThatStopsReadingHasTheTakeoverTakenBack`, `internal/ingest/handoff_test.go` | WARN `stopped reading what this node forwards before it was told the seal` (`serveHandoff`, `cmd/open-origin/takeover.go`) | none |
| SM5.A13 | failure: after the seal, a frame not taken at once → it is kept and every socket read pauses (read deadlines set in the past) | `send`, `internal/ingest/handoff/takeover.go`, and `pauseReading`, `internal/ingest/handoff/reader.go` | `TestAStallBetweenTheSealAndTheAnswerPausesTheReadsUntilTheTakerAnswers`, `internal/ingest/handoff_test.go`, `TestATakerGoneBetweenTheSealAndTheAnswerResumesTheReads` (the pause and its lines); `TestATakerThatStopsReadingAfterItAnswersIsSaidOnceAndTheNodeExits`, `cmd/open-origin/handoff_test.go` | WARN `the process taking this node over stopped reading what this node forwards after the seal; this node pauses reading its udp sockets, …` as the reads pause, and one more as they end (SM5.A17) or resume (SM5.A19); `Handoff.LogTo` sets the logger. What overflows a socket's kernel buffer meanwhile is dropped uncounted, as the line says | a known limit: the overflow is not counted |
| SM5.A14 | sealed → answered: 'A' closes Answered with Err nil | `await`, `internal/ingest/handoff/takeover.go` | `TestAnHLSPullChannelRidesThroughATakeover`, `internal/live/hlspull_takeover_live_test.go` (taker answered, running node handed over) (live, cmafposter); unit `TestAStallAfterTheAnswerEndsWithTheReadsStopped`, `internal/ingest/handoff/handoff_test.go`; `TestAStallBetweenTheSealAndTheAnswerPausesTheReadsUntilTheTakerAnswers`, `internal/ingest/handoff_test.go` | n/a | none |
| SM5.A15 | failure: the taker goes after the seal without answering → Answered with ErrTakerGone | `await`, `internal/ingest/handoff/takeover.go` | `TestATakerGoneBeforeItAnswersLeavesTheRunningNodeServingWithNoGap`, `internal/live/takeback_live_test.go` (its `after-the-seal` arm) (live, ffmpeg); unit `TestATakerThatGoesAwayAfterTheSealLeavesTheRunningNodeToTakeBack`, `internal/ingest/handoff/handoff_test.go`; `TestATakerGoneBetweenTheSealAndTheAnswerResumesTheReads`, `internal/ingest/handoff_test.go` | WARN `went away before it answered; this node takes its writer terms back` (`serveHandoff`, `cmd/open-origin/takeover.go`) | none |
| SM5.A16 | Refuse: forwarding stops; 'R' is sent if the connection takes it, else it is kept and never sent | `Refuse`, `internal/ingest/handoff/takeover.go` | `TestTheRunningNodeSealsOnlyWhenTheTakerCutEveryTrackAsItDid`, `internal/ingest/handoff/handoff_test.go` (arrives); `TestATakerResumedAfterTheTakeBackReadsNoSocket`, `internal/ingest/handoff_test.go` (kept after a stall, never arrives) | n/a | This carries out the failure decided in SM5.A5 to A9 and A15; the lines named there are what an operator sees |
| SM5.A17 | answered → ended: reads stop for good once every read under way is forwarded, then the kept frames and 'E' with Newest are sent. Newest is a lower bound: the newest packaged when End was called | `End`, `internal/ingest/handoff/takeover.go` | `TestOneProcessReadsEachSocketThroughATakeover`, `internal/ingest/handoff_test.go`, `TestAStallBetweenTheSealAndTheAnswerPausesTheReadsUntilTheTakerAnswers`; `TestTheTakerKnowsWhetherTheRunningNodeSentItsEnd`, `internal/ingest/handoff/sentend_test.go` | n/a; a pause that ends here says so (WARN `this node's udp socket reads, paused since a stall after the seal, end here: …`) | `ceasedReading` is process-wide and never cleared; legal, since `End` runs only on a hand-over, before the exit. A known limit: this node's channels may cut a later position, from reads already made, until they stop, and 'E' does not name it |
| SM5.A18 | failure: End to a connection that cannot take it → connection closed, ErrTakerStalled, reads stay stopped; End counts the datagrams whose frame it could not send (`Discarded`) | `End`, `internal/ingest/handoff/takeover.go` | `TestAStallAfterTheAnswerEndsWithTheReadsStopped`, `internal/ingest/handoff/handoff_test.go`; what End discards: `TestEndSizesTheDatagramsItDiscards` and `TestEndCountsAFrameItsShortWriteEndsOnAsSent`, and at the node `TestTheUntakeableEndSizesWhatItDiscards`, `cmd/open-origin/takeoverdiscard_test.go` | ERROR `the process taking this node over answered but had not read what this node forwarded; …` with `datagrams` and `bytes` (SM3.T8) | none |
| SM5.A19 | Close: forwarding ends, connection closed, paused reads resume | `Close`, `internal/ingest/handoff/takeover.go` | `TestATakerGoneBetweenTheSealAndTheAnswerResumesTheReads`, `internal/ingest/handoff_test.go` (with the resume's WARN) | n/a; a pause that resumes here says so: WARN `this node resumes reading its udp sockets, paused since a stall after the seal: the process taking it over went away or did not answer within the drain timeout, or this node stops; …` | none |

| ID | Combination | Reached | Held by | Open |
|---|---|---|---|---|
| SM5.A20 | sealed and stalled | unreachable and illegal: `send` (`internal/ingest/handoff/takeover.go`) returns on `h.stalled` before `Seal` sets `h.sealed`, and sets `stalled` only when not sealed | `TestATakerThatStopsReadingHasTheTakeoverTakenBack`, `internal/ingest/handoff_test.go` | none |
| SM5.A21 | kept frames with no seal | unreachable: `kept` is written only under `if h.sealed` (`send`, `internal/ingest/handoff/takeover.go`) | `TestATakerThatStopsReadingHasTheTakeoverTakenBack`, `internal/ingest/handoff_test.go` (a stall before the seal decides the gate rather than keeping) | none |
| SM5.A22 | gate passed with the taker's version unseen or different | unreachable: `decideLocked(nil)` runs only under `h.version` (`agreeLocked` and `theirVersion`, `internal/ingest/handoff/takeover.go`) | `TestATakeoverOfAnotherProtocolVersionIsRefusedBeforeTheSeal`, `internal/ingest/handoff/handoff_test.go` | none |
| SM5.A23 | Seal while the gate is undecided or refused | the types allow it: `Seal` (`internal/ingest/handoff/takeover.go`) reads neither `decided` nor `gateErr`; the caller's order keeps it out (`serveHandoff`, `cmd/open-origin/takeover.go`) | `TestARunningNodeRefusesATakeoverItsGateNeverAgreesOn`, `cmd/open-origin/handoff_test.go` (refused: the tier was never asked to seal) | `Seal` has no guard of its own |
| SM5.A24 | forwarding ended by a hard write error (not would-block) with the gate undecided | reachable (`send`, `internal/ingest/handoff/takeover.go`): the gate is then decided only by `await`'s read error, and a Seal error other than a stall is dropped by the caller (`serveHandoff`, `cmd/open-origin/takeover.go` checks only ErrTakerStalled) | none | Nothing says the forwarding ended. The outcome shows later as the taker-gone WARN, if the peer has gone. Reached only with a half-closed peer; no harm is known |

## SM6. The taker's half of the hand-off, and its queues

The taker's side (`Taking`, `internal/ingest/handoff/takeover.go`): it reads the running node's frames,
queues each forwarded datagram on its socket's queue, takes the seal, answers, and hands its queues
to its own readers once the running node's 'E' or the connection's end says the forwarding is over.
SM18 is the layer in `cmd/open-origin`. What a reader finds in its queue is a `QueueState`
(`Queue.Next`, `internal/ingest/handoff/reader.go`), read by `receive` (`internal/ingest/udp.go`).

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
    Open --> Open: QueueGot (B17)
    Open --> SocketRead: ended handed, empty (B18)
    Open --> Stopped: ended unhanded or ctx done (B19)
  }
```

| ID | Move | At | Held by | Seen as | Open |
|---|---|---|---|---|---|
| SM6.B1 | failure: a header of another version, or none → `handoff.Takeover` returns `handoff.ErrVersion` after answering with its own 'V' | `receiveOffer`, `internal/ingest/handoff/handoff.go` | `TestATakerRefusesARunningNodeOfAnotherProtocolVersion`, `internal/ingest/handoff/handoff_test.go` | ERROR `the takeover is refused before the seal; the running node runs on and this process exits` (`takeOver`, `cmd/open-origin/takeover.go`) | none |
| SM6.B2 | each Cut but the first per track is told as 'C' until the answer | `Taking.Cut`, `internal/ingest/handoff/takeover.go` | `TestTheRunningNodeSealsOnlyWhenTheTakerCutEveryTrackAsItDid`, `internal/ingest/handoff/handoff_test.go` (the alike case passes only if the first cut is not told) | n/a | none |
| SM6.B3 | a forwarded 'D' is queued on its socket's queue, in order | `receive`, `internal/ingest/handoff/takeover.go` | `TestOneProcessReadsEachSocketThroughATakeover`, `internal/ingest/handoff_test.go` | n/a | none |
| SM6.B4 | 'S' → Sealed, Outcome nil, terms set | `receive`, `internal/ingest/handoff/takeover.go` | `TestATakerThatGoesAwayAfterTheSealLeavesTheRunningNodeToTakeBack`, `internal/ingest/handoff/handoff_test.go` | n/a | none |
| SM6.B5 | failure: an unreadable 'S' body → Outcome is that error, queues ended unhanded | `receive`, `internal/ingest/handoff/takeover.go` | `TestABadFrameFromTheRunningNodeEndsTheTakeover`, `internal/ingest/handoff/handoff_test.go` | ERROR `the takeover ended before this node answered` (`takeOverWrites`, `cmd/open-origin/takeover.go`) | none |
| SM6.B6 | failure: 'R' before the seal → Refused set, Outcome the refusal, queues ended unhanded | `receive` and `stop`, `internal/ingest/handoff/takeover.go` | `TestTheRunningNodeSealsOnlyWhenTheTakerCutEveryTrackAsItDid`, `internal/ingest/handoff/handoff_test.go` | the same ERROR as SM6.B5, naming `the running node refused the takeover` | none |
| SM6.B7 | failure: 'R' after the seal → Refused set, queues ended unhanded, Outcome stays nil | `receive` and `stop`, `internal/ingest/handoff/takeover.go` | `TestATakerThatResumesAfterTheDrainTimeoutTakesNothing`, `cmd/open-origin/handoff_test.go` | ERROR `the takeover ended before this node answered` (`takeOverWrites`, `cmd/open-origin/takeover.go`), with the refusal joined to its `error`; once this node has answered, the ERROR of SM18.F3 instead | none |
| SM6.B8 | failure: the connection ends before the seal → Outcome error, queues ended unhanded | `receive` and `lost`, `internal/ingest/handoff/takeover.go` | `TestATakerThatStopsReadingHasTheTakeoverTakenBack`, `internal/ingest/handoff_test.go` | ERROR `the takeover ended before this node answered` (`takeOverWrites`, `cmd/open-origin/takeover.go`) | none |
| SM6.B9 | the connection ends after the seal → queues stay open, marked unhanded, until Hand | `Taking.lost`, `internal/ingest/handoff/takeover.go` | `TestATakerResumedAfterTheTakeBackReadsNoSocket`, `internal/ingest/handoff_test.go` | n/a | none |
| SM6.B10 | Hand after an unhanded end → queues ended handed | `Hand`, `internal/ingest/handoff/takeover.go` | `TestAStallAfterTheAnswerEndsWithTheReadsStopped`, `internal/ingest/handoff/handoff_test.go`; `TestATakerResumedAfterTheTakeBackReadsNoSocket`, `internal/ingest/handoff_test.go`; `TestATakerWhoseRunningNodeEndsWithoutAnEndReadsItsSockets`, `cmd/open-origin/handoff_test.go` | n/a | none |
| SM6.B11 | withdrawn: the connection cannot end after the seal with `Hand` already called, because `Hand` runs only after `Ended`, which closes after `lost` has run | none | none | n/a | none |
| SM6.B12 | 'E' → the running node's newest per track recorded, catch-up armed, queues handed, Ended | `receive`, `internal/ingest/handoff/takeover.go` | `TestAStallBetweenTheSealAndTheAnswerPausesTheReadsUntilTheTakerAnswers`, `internal/ingest/handoff_test.go`; `TestTheTakerKnowsWhetherTheRunningNodeSentItsEnd`, `internal/ingest/handoff/sentend_test.go` | n/a | none |
| SM6.B13 | Ended with no 'E' → SentEnd false | `SentEnd` and `receive`, `internal/ingest/handoff/takeover.go` | `TestTheTakerKnowsWhetherTheRunningNodeSentItsEnd`, `internal/ingest/handoff/sentend_test.go` | n/a | none |
| SM6.B14 | CaughtUp closes once every track 'E' named has been packaged here | `catchUpLocked`, `internal/ingest/handoff/takeover.go` | `TestATakerCatchesUpOnlyOnTheTracksTheRunningNodeForwards`, `cmd/open-origin/handoff_test.go` | n/a | none |
| SM6.B15 | Answer → 'A' sent; later cuts are not told | `Answer`, `internal/ingest/handoff/takeover.go` | `TestAStallAfterTheAnswerEndsWithTheReadsStopped`, `internal/ingest/handoff/handoff_test.go` | n/a | none |
| SM6.B16 | failure: an unknown frame from the running node → lost | `receive`, `internal/ingest/handoff/takeover.go` | `TestABadFrameFromTheRunningNodeEndsTheTakeover`, `internal/ingest/handoff/handoff_test.go` (before the seal the outcome is the error; after it there is no outcome and the queues stay open until Hand) | silent after the seal: it reads as an end with no 'E', so the taker serves on with no line saying a frame was bad; before the seal, ERROR `the takeover ended before this node answered` (`takeOverWrites`, `cmd/open-origin/takeover.go`) | a known limit: no line after the seal. A peer of the same version sends no unknown frame |
| SM6.B17 | the reader takes a queued datagram first (`QueueGot`) | `Queue.Next`, `internal/ingest/handoff/reader.go`; `receive`, `internal/ingest/udp.go` | `TestOneProcessReadsEachSocketThroughATakeover`, `internal/ingest/handoff_test.go`, `TestATakerResumedAfterTheTakeBackReadsNoSocket` | n/a | none |
| SM6.B18 | queue ended handed and empty → `QueueHanded` → the queue is dropped and the socket read from then on | `Queue.Next`, `internal/ingest/handoff/reader.go`; `receive`, `internal/ingest/udp.go` | `TestARefusedTakerNeverReadsItsSocket`, `internal/ingest/handoff_test.go` (handed=true reads the socket) | n/a | none |
| SM6.B19 | failure: queue ended unhanded, or ctx done → `QueueStopped` → the reader reads nothing until ctx ends | `Queue.Next`, `internal/ingest/handoff/reader.go`; `receive`, `internal/ingest/udp.go` | `TestARefusedTakerNeverReadsItsSocket`, `internal/ingest/handoff_test.go` (handed=false reads nothing) | The reader itself says nothing. The process says ERROR `the takeover ended before this node answered` (`takeOverWrites`, `cmd/open-origin/takeover.go`) | none |

| ID | Combination | Reached | Held by | Open |
|---|---|---|---|---|
| SM6.B20 | a datagram pushed after its queue ended | unreachable: `Queue.push` drops it when the queue is done (`internal/ingest/handoff/reader.go`) | none | no test pushes after a queue has ended |
| SM6.B21 | 'E' before 'S' (queues handed, Outcome from the 'E' body, no terms) | the types allow it; only the protocol order keeps it out (`takenOver`, `cmd/open-origin/takeover.go`, runs `End` only after the answer, and `takeOverWrites` answers only after a nil outcome of `Sealed`) | none | the taker has no guard of its own |

## SM7. The hls-pull follower

Each hls-pull track's follower (`internal/ingest/hlspull.go`): `joined`, `waiting`, `rejoin`, `quiet`
and the session's `gone`. An audio track waits for its session's first video before it joins;
a track served nothing for its idle timeout, 3·T, leaves and rejoins at the newest, T being its
playlist's target duration (24 s before T is known); every track quiet is the input gone (SM2's Lost).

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
| SM7.C1 | an audio's first load, with a declared video, before its session's first video (arrival time: the first unit offered; PDT: the first placement) → waiting, nothing fetched, next load at T/2 | `step` and `waits`, `internal/ingest/hlspull.go` | `TestAudioWaitsForTheFirstVideoPlacement`, `internal/ingest/hlspullmove_test.go`; `TestArrivalTimeAudioWaitsForItsSessionsFirstVideo`, `internal/ingest/hlspullheld_test.go` | n/a | none |
| SM7.C2 | a waiting arrival-time audio is woken by its session's first video unit | `deliver`, `wake` and `sleep`, `internal/ingest/hlspull.go` | `TestAWaitingAudioWakesWhenItsSessionOffersAVideoUnit`, `internal/ingest/hlspullheld_test.go` | n/a | none |
| SM7.C3 | waiting → joined at its video's first position still in time, else at its newest | `step` and `withVideo`, `internal/ingest/hlspull.go` | `TestAudioWaitsForTheFirstVideoPlacement`, `internal/ingest/hlspullmove_test.go`; `TestAudioAndVideoStartAtTheSamePositionOnEveryDial`, `internal/ingest/hlspulljoin_test.go`; `TestArrivalTimeAudioStartsAtItsVideosPosition`, `internal/ingest/hlspullheld_test.go` | n/a | none |
| SM7.C4 | a track's first join in a session on a resumed channel starts at the catch-up | `step`, `internal/ingest/hlspull.go` | `TestAResumedArrivalTimeChannelsAudioKeepsItsCatchUpStart`, `internal/ingest/hlspullheld_test.go`; `TestAResumedPDTChannelFetchesALongDowntimeTheOriginStillListsAndCountsNothingLate`, `internal/ingest/catchup_test.go` | n/a | none |
| SM7.C5 | failure: a joined track served nothing for 3·T → unjoined, quiet, counted idle, WARN once per silence | `idle`, `internal/ingest/hlspull.go` | `TestAnUnreachableOriginFillsAndRecovers`, `internal/live/hlspull_live_test.go` (each track counted idle once) (live, cmafposter); unit `TestATrackIdleForThreeTargetDurationsIsCountedAndTheInputIsLostOnlyWhenEveryTrackIs`, `internal/ingest/hlspull_test.go` | `open_origin_ingest_refusals_total{reason="idle",transport="hls-pull"}` and WARN `an hls-pull track was served nothing for its idle timeout` | none |
| SM7.C6 | failure: a waiting audio goes quiet uncounted, so only its video's idle reports the input gone | `idle`, `internal/ingest/hlspull.go` | `TestAudioWaitsForTheFirstVideoPlacement`, `internal/ingest/hlspullmove_test.go`, `TestAnInputWhoseVideoIsNeverServedIsReportedGoneThoughItsAudioWaits`; `TestAWaitingAudioIsWarnedOfOnlyOnceItsPlaylistFails`, `internal/ingest/hlspulljoin_test.go` | silent | none. It is silent because its playlist was served; once its video is idle the input is still said gone (SM7.C8) |
| SM7.C7 | failure: a waiting audio whose own playlist fails is counted idle (waiting cleared at every load) | `step`, `internal/ingest/hlspull.go` | `TestAWaitingAudioWhosePlaylistFailsIsCountedIdle`, `internal/ingest/hlspullmove_test.go`; `TestAWaitingAudioIsWarnedOfOnlyOnceItsPlaylistFails`, `internal/ingest/hlspulljoin_test.go` | `open_origin_ingest_refusals_total{reason="idle"}`, and the idle WARN | none |
| SM7.C8 | failure: every track quiet → the input is gone: SourceLost `playlist.unreachable`, once | `idle`, `internal/ingest/hlspull.go` | `TestAnUnreachableOriginFillsAndRecovers`, `internal/live/hlspull_live_test.go` (gone once across one outage) (live, cmafposter); unit `TestATrackIdleForThreeTargetDurationsIsCountedAndTheInputIsLostOnlyWhenEveryTrackIs`, `internal/ingest/hlspull_test.go` | WARN `every track of an hls-pull input was served nothing for its idle timeout; the input is reported gone` | none |
| SM7.C9 | gone → back: the first unit offered says SourceReconnected `playlist.recovered`, once | `recovered`, `internal/ingest/hlspull.go` | `TestAnUnreachableOriginFillsAndRecovers`, `internal/live/hlspull_live_test.go` (live, cmafposter); unit `TestATrackIdleForThreeTargetDurationsIsCountedAndTheInputIsLostOnlyWhenEveryTrackIs`, `internal/ingest/hlspull_test.go` | n/a | none |
| SM7.C10 | idle → rejoin at the newest, not at its video's position | `step` (sets `rejoin`) and `withVideo` (reads it), `internal/ingest/hlspull.go` | `TestAudioAndVideoStartAtTheSamePositionOnEveryDial`, `internal/ingest/hlspulljoin_test.go`; `TestAnIdleRejoinOnAFrozenPlaylistFetchesNothingAgain`, `internal/ingest/hlspull_test.go` | n/a | none |
| SM7.C11 | idle → rejoin skips the catch-up on a resumed channel | `step`, `internal/ingest/hlspull.go` | `TestAnIdleRejoinDuringACatchUpJoinsAtTheNewest`, `internal/ingest/hlspull_test.go` | n/a | none |

| ID | Combination | Reached | Held by | Open |
|---|---|---|---|---|
| SM7.C12 | waiting and joined | unreachable: waiting is written as `!f.joined && f.waits(...)` (`step`, `internal/ingest/hlspull.go`) and cleared at every load | none | none. `waits` is false after the session's first video anyway |
| SM7.C13 | the input gone while a track is not quiet | reachable and legal: an item served with no unit offered clears quiet (`deliver`, `internal/ingest/hlspull.go`), while `recovered` runs only on an offered unit | none | none. It says no second Lost: `TestAnUnreachableOriginFillsAndRecovers`, `internal/live/hlspull_live_test.go`, holds one Lost over a whole outage, not this pair |

## SM8. A resumed channel's catch-up

A resumed channel's hls-pull input fetches from where the volume stopped up to the listing's edge
before it follows live. Two copies run it: `Frontier` on a PDT anchor
(`internal/ingest/inputclock/frontier.go`) and `Arrivals` on an arrival-time one
(`internal/ingest/inputclock/arrivals.go`); each is held separately, and a function named in this
section is in both files. Its state is `resumed`, `over`, `caught` and `wait`. Every end goes through
`end(reason)` or `Disarm` and logs one INFO, `the resumed channel's catch-up ended` with `reason`
(`endedCatchUp`, `internal/ingest/inputclock/catchup.go`).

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
| SM8.D1 | not resumed → armed: Resume sets the start, the configured tracks, lossTimeout and the logger its end is told to | `Resume` | `TestAResumedChannelsClockFollowsWhatItFetchedUntilEveryTrackCaughtUp`, `internal/ingest/inputclock/catchup_test.go`, `TestAResumedArrivalTimeChannelsClockIsHeldUntilEveryTrackFetchedItsListedEdge` | n/a | none |
| SM8.D2 | not resumed, over, or a non-carrying view → CatchUp declines | `CatchUp` | `TestAFrontierThatWasNotResumedHasNoCatchUp`, `internal/ingest/inputclock/catchup_test.go`, `TestOnlyAResumedArrivalsOnACarryingInputCatchesUp` | n/a | none |
| SM8.D3 | armed → catching: a track's first join starts at the latest of three bounds, is registered, and holds every configured track not yet joined | `CatchUp` | `TestACatchUpStartsAtTheLatestOfItsThreeBounds`, `internal/ingest/inputclock/catchup_test.go`, `TestAResumedChannelsClockFollowsWhatItFetchedUntilEveryTrackCaughtUp`, `TestAnArrivalTimeCatchUpStartsAtTheLatestOfItsThreeBounds`, `TestAResumedArrivalTimeChannelsClockIsHeldUntilEveryTrackFetchedItsListedEdge`, `TestAResumedPDTChannelWaitsForAConfiguredTrackUpToItsLossTimeout`, `TestAResumedArrivalTimeChannelWaitsForAConfiguredTrackUpToItsLossTimeout` | n/a | none |
| SM8.D4 | catching → over once every listed track has fetched its listed edge and every configured track joined, for the clock's life. A segment counts once its units have left the input's buffer (`hlsSession.tell`, `internal/ingest/hlspull.go`) | `Frontier.settle`; `Arrivals.Fetched` | `TestAResumedChannelsClockFollowsWhatItFetchedUntilEveryTrackCaughtUp`, `internal/ingest/inputclock/catchup_test.go`, `TestAResumedArrivalTimeChannelsClockIsHeldUntilEveryTrackFetchedItsListedEdge`, `TestAResumedPDTChannelWaitsForAConfiguredTrackUpToItsLossTimeout`, `TestAResumedArrivalTimeChannelWaitsForAConfiguredTrackUpToItsLossTimeout`; the line: `TestACatchUpsEndIsLoggedWithItsReason`; the segment count: `TestACatchUpHoldsTheClockUntilItsMediaIsPassedOn`, `internal/ingest/catchup_test.go` | INFO `the resumed channel's catch-up ended` `reason=caught-up` | none |
| SM8.D5 | failure: catching → over when the fetch stands more than W behind its listing (the origin outruns it) | `Frontier.read`; `Arrivals.Fetched` | `TestACatchUpAnOriginOutrunsEndsOnceItsFetchIsTheWindowBehindItsListing`, `internal/ingest/inputclock/catchup_test.go`, `TestAnArrivalTimeCatchUpTheOriginOutrunsEndsPastTheWindowBehindItsListing`; the line: `TestACatchUpsEndIsLoggedWithItsReason` | INFO `the resumed channel's catch-up ended` `reason=outrun`; the follower's `left` WARN follows only if sequences have left the playlist | none |
| SM8.D6 | failure: a configured track that never joined within lossTimeout after the others reached their edge → over | `Frontier.read`; `Arrivals.At` | `TestAResumedPDTChannelWaitsForAConfiguredTrackUpToItsLossTimeout`, `internal/ingest/inputclock/catchup_test.go`, `TestAResumedArrivalTimeChannelWaitsForAConfiguredTrackUpToItsLossTimeout`; the line: `TestACatchUpsEndIsLoggedWithItsReason` | INFO `the resumed channel's catch-up ended` `reason=track-never-joined`; the filler gives that track up after its own lossTimeout | none |
| SM8.D7 | failure: Disarm when the channel opened on something else before any track joined → over; a running catch-up goes on | `Disarm`, called by `openWithHeld`, `internal/channel/sink.go` | `TestACatchUpNoTrackJoinedBeforeTheChannelOpenedNeverStarts`, `internal/ingest/inputclock/catchup_test.go`, `TestACatchUpsEndIsLoggedWithItsReason`; `TestAResumedChannelsCatchUpEndIsToldByTheClockThatHoldsIt`, `internal/channel/catchupfrom_test.go` | INFO `the resumed channel's catch-up ended` `reason=disarmed`, only when a catch-up was armed, had not ended and no track had joined. The volume's gap stays a missing span. On a PDT anchor only the Frontier logs (`resumeCatchUp`, `internal/channel/stages.go`) | none |
| SM8.D8 | a hot standby's view neither starts nor moves the catch-up | `CatchUp` and `Fetched` | `TestOnlyAResumedArrivalsOnACarryingInputCatchesUp`, `internal/ingest/inputclock/catchup_test.go` | n/a | none |

| ID | Combination | Reached | Held by | Open |
|---|---|---|---|---|
| SM8.D9 | over with tracks still catching | unreachable: every write of `over` clears `caught`, `Disarm` sets it only with `caught` empty, and CatchUp declines once over | `TestAResumedChannelsClockFollowsWhatItFetchedUntilEveryTrackCaughtUp`, `internal/ingest/inputclock/catchup_test.go`, `TestACatchUpNoTrackJoinedBeforeTheChannelOpenedNeverStarts` | none |
| SM8.D10 | over and not resumed | reachable (Disarm on a channel never resumed) and legal: CatchUp declines either way | none | none |

## SM9. The SRT door's deferred bind

A taker's SRT door is built unbound and binds the running node's port once the hand-off passes it
(`SRTDoorOptions.BindLater`, `internal/ingest/srt.go`). Its state is `listener` and `ready`.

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
| SM9.E1 | BindLater → the door is built unbound: Addr is the configured address and Serve waits on `ready` | `NewSRTDoor` and `Serve`, `internal/ingest/srt.go` | `TestATakersSRTDoorBindsOnlyOnceTheRunningNodesHasClosed`, `internal/ingest/srtbuffer_test.go` | n/a | none |
| SM9.E2 | unbound → bound: Bind binds once and closes `ready` | `Bind`, `internal/ingest/srt.go` | `TestATakersSRTDoorBindsOnlyOnceTheRunningNodesHasClosed`, `internal/ingest/srtbuffer_test.go` | n/a | none |
| SM9.E3 | failure: a later Bind fails → no listener, `ready` closed, Serve returns nil, never retried, because a retry would race the running node's exit with no bound | `Bind` and `Serve`, `internal/ingest/srt.go` | `TestATakerWhoseSRTDoorCannotBindSaysItServesOnWithNone`, `cmd/open-origin/handoff_test.go` (the line) | ERROR `the srt door could not take the running node's port; this node serves on with no srt door, and does not retry the bind` (`takeOverWrites`, `cmd/open-origin/takeover.go`); no metric is known to show it | none |
| SM9.E4 | Close before Bind → Serve returns nil and a later Bind binds nothing | `Close` and `Bind`, `internal/ingest/srt.go` | `TestATakersSRTDoorBindsOnlyOnceTheRunningNodesHasClosed`, `internal/ingest/srtbuffer_test.go` | n/a | none |

## SM10. A committing spill pack

A spill pack that rolls leaves `open` for `committing`, and four bools say where it stands: `settled`,
`committed`, `evicted` and `released` (`committingPack`, `internal/store/spill.go`), with `done` closed
once its books are settled. All are set in `finishCommit`, `EvictPartition` and a release. An eviction
that a held tier is asked for is kept, in order with its other held writes, and made at `Release` (SM16;
`TestAnEvictionAHeldTierPassedOverIsMadeAtTheRelease`, `internal/store/takeover_test.go`).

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
| SM10.M1 | **rolls**: an open pack not refused leaves `open` for `committing`, unsettled, with its commit on a goroutine of its own | `commitLocked`, `internal/store/spill.go` | `TestAGetWaitsForThePackItsPartitionIsStillCommitting`, `internal/store/spillroll_test.go` (a Get waits while the pack commits) | n/a | none |
| SM10.M2 | failure: a refused pack at its roll enters no commit; the hole is admitted by raising the floor past the partition | `commitLocked`, `internal/store/spill.go` | `TestSealingIsIdempotentAndSaysNothingAboutARefusedPartition`, `internal/store/spill_test.go` | `open_origin_spill_packs_refused_total` (`refuseLocked`, `internal/store/spill.go`, reports `PackRefused`) | none |
| SM10.M3 | **settles committed**: both syncs land and the file closes: `settled`, `committed`, resident books grow, `PackWritten` | `finishCommit`, `internal/store/spill.go` | `TestSealingAnOpenPackKeepsAPartlyFilledPartitionAcrossARestart`, `internal/store/spill_test.go`; `TestAPackCommitIsTwoSyncsAndAPutNone`, `internal/store/spillroll_test.go` (two syncs) | n/a | none |
| SM10.F1 | failure: the commit fails (a sync, or the close): unlinked, settled, not committed, floor raised past the partition, positions recorded unwritten, `PackRefused` | `finishCommit`, `internal/store/spill.go` | `TestACommitThatLagsPastTheHotTailAndFailsListedNothingItThenRefuses`, `internal/store/commitlag_test.go`; `TestEachCauseOfAnUnwrittenPositionIsMarkedWhenTheRingLetsItGo`, `internal/store/unwritten_test.go` (row "a failed commit") | `open_origin_spill_packs_refused_total` | none |
| SM10.F2 | failure: a commit under a term another process took writes nothing (`fence`): as SM10.F1, and no commit cost is timed | `finishCommit`, `internal/store/spill.go` | `TestAWriteOrCommitUnderAStaleTermIsRefusedAndNothingReachesTheFile`, `internal/store/fence_test.go`; `TestTheSealBoundForgetsAStallAtTheTracksNextCommit`, `internal/store/spill_test.go` | `open_origin_spill_packs_refused_total` | none |
| SM10.F3 | failure: a commit that fails after its namespace was released: unlinked, and nothing is reported, no floor raised and no position marked unwritten. Legal: the release already deleted the books and the series | `finishCommit`, `internal/store/spill.go` | none | silent, since the series it would count on is gone | no test |
| SM10.F4 | failure: a commit that never returns holds a Get for its partition without bound and keeps the ring's partitions past the hot tail | `Get`, `internal/store/spill.go`; `sweepLocked`, `internal/store/partition.go` | `TestAStalledCommitIsNamedByTheHeldByCommitGauge`, `internal/store/commitlag_test.go`; `TestAGetWaitsForThePackItsPartitionIsStillCommitting`, `internal/store/spillroll_test.go` | `open_origin_partition_held_by_commit` (`docs/runbook.md`) | none |
| SM10.M4 | **evicted while committing**: `EvictPartition` reaching a pack not yet settled sets `evicted` and leaves it; `finishCommit` then unlinks it, takes its bytes off and reports nothing | `evictPartition` and `finishCommit`, `internal/store/spill.go` | `TestAPartitionEvictedWhileItsPackCommitsIsUnlinkedWhenTheCommitLands`, `internal/store/spillroll_test.go` | n/a | none |
| SM10.M5 | **released while committing**: a release of the namespace sets `released` on its committing packs; the commit then moves none of the track's books, gauge or timed cost and calls no Reporter | `release` and `finishCommit`, `internal/store/spill.go` | `TestACommitThatLandsAfterItsNamespaceIsReleasedReportsNothing`, `internal/store/spillroll_test.go`; `TestTheSealBoundForgetsAStallAtTheTracksNextCommit`, `internal/store/spill_test.go` | n/a | none |
| SM10.M6 | **done**: the pack leaves `committing` and `done` closes once its books are settled; the waiters are `Get`, the seal (`commitOpenPacks`), `Settle` (`waitCommits`) and `sealChannel` | `finishCommit`, `internal/store/spill.go` | `TestAGetWaitsForThePackItsPartitionIsStillCommitting`, `internal/store/spillroll_test.go` (Get answers once the commit lands); `TestADrainSealsEveryOpenPackOfAFiveChannelNodeWithinItsBound`, `internal/store/spill_test.go` | n/a | none |
| SM10.R1 | read: the seal counts only packs whose commit is `committed`; refused or failed ones are not counted. A pack refused before the seal is not among the packs it must commit, so a full volume does not fail the seal (SM17.F4) | `commitOpenPacks`, `internal/store/spill.go` | `TestSealingIsIdempotentAndSaysNothingAboutARefusedPartition`, `internal/store/spill_test.go`; `TestAWriteOrCommitUnderAStaleTermIsRefusedAndNothingReachesTheFile`, `internal/store/fence_test.go`; `TestASealPassesOverAPackTheQuotaRefused`, `internal/store/sealrefused_test.go` | n/a | none |
| SM10.G1 | guard: a create at a path whose pack is still committing and unsettled steps past it rather than truncating it. Reachable only if a partition's path is created again inside its commit window (a re-admitted or resumed namespace) | `occupiedLocked`, `internal/store/spill.go` | `TestACreateStepsPastAPackStillCommittingAtItsPath`, `internal/store/spillroll_test.go` | n/a | none |

| ID | Combination | Reached | Held by | Open |
|---|---|---|---|---|
| SM10.C1 | `committed` and not `settled` | unreachable: `finishCommit` (`internal/store/spill.go`) writes `committed` only after `settled`, in one hold of `mu`, and readers take `mu` | none: no test is possible | none |
| SM10.C2 | `evicted` and `committed` | unreachable: `finishCommit`'s switch takes the evicted case first and never sets `committed` there (`internal/store/spill.go`) | `TestAPartitionEvictedWhileItsPackCommitsIsUnlinkedWhenTheCommitLands`, `internal/store/spillroll_test.go` (an evicted pack is never reported written) | none |
| SM10.C3 | `evicted` and `released` | reachable and legal: the evicted case unlinks and credits the node total, and nothing is reported (`finishCommit`, `internal/store/spill.go`) | none | no test |
| SM10.C4 | `settled` while still in `committing` | reachable in `finishCommit` (`internal/store/spill.go`), between the books and the deferred `Delete`. `EvictPartition` and `occupiedLocked` treat it as an ordinary file; `SealBound` and `committingPartition` count it by presence. Legal: the presence count only keeps a ring partition one roll longer, or a bound one pack higher | none | none |

## SM11. The timing reference's epoch and step wait

The timing stage's reference track can hold its run and park every other track's units while it
waits: for a rate to fit across an out-of-band parameter-set epoch (`epoch`), or for the next
position's first unit after a stepped IDR that snapped behind placed media (`step`). The kind is
`waitKind` (`internal/timing/stage.go`), with `givenUp` naming a wait already abandoned. No log line or
counter names a wait that was given up (SM11.F1 to SM11.F6): what is seen is the break it makes, a
re-anchor or a Configuration.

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
| SM11.M1 | none → epoch: the reference's held run is judged Reconfigured on an out-of-band parameter-set epoch, `rateAcrossEpoch` is Undecided, `givenUp` is none | `judgeHeld`, `internal/timing/stage.go` | `TestTheOtherTracksMeetAnEpochsBreakWhereTheyMetItBeforeTheWait`, `internal/timing/rate_test.go` (audio past the epoch is not sent on the old anchor), `TestAFrameLostAfterAHighRateEpochIsNoRateChange` | n/a | none |
| SM11.M2 | epoch or step: another track's unit is parked, not sent | `forward`, `internal/timing/stage.go` | `TestTheOtherTracksMeetAnEpochsBreakWhereTheyMetItBeforeTheWait`, `internal/timing/rate_test.go`, `TestAnEpochFollowedByAStallIsStillBrokenOnItsIDR` | n/a | none |
| SM11.M3 | epoch → none: the reference's next plausible unit fits a rate across the epoch (Rerated, no break) | `forward`, `internal/timing/stage.go`; also `judgeHeld`, with a decided verdict | `TestAFrameLostAfterAHighRateEpochIsNoRateChange`, `internal/timing/rate_test.go` (a halved rate gives 1 reconfigure, 0 re-anchors) | n/a | none |
| SM11.M4 | epoch → none: the reference's next unit leaves no rate to fit; `endWait` breaks the IDR alone and the unit follows it | `forward`, `internal/timing/stage.go` | `TestAnEpochFollowedByAStallIsStillBrokenOnItsIDR`, `internal/timing/rate_test.go`, `TestAFrameLostAfterAHighRateEpochIsNoRateChange` | n/a | none |
| SM11.F1 | epoch given up by arrival: a parked unit arrives more than `maxArrivalGap` (one segment) after the epoch's IDR; `endWait` judges the run with `givenUp` set to the epoch wait, so it is Reconfigured, the verdict it has with no wait | `forward`, `epochLapsed` and `endWait`, `internal/timing/stage.go` | `TestAReferenceSilentAfterItsEpochDoesNotHoldTheOtherTracks`, `internal/timing/rate_test.go` | silent | none |
| SM11.F2 | epoch given up by memory: `parked` reaches the reference's `suspectBound` | `epochLapsed`, `internal/timing/stage.go`. Invariant B5 (`docs/timing/invariants.md`; `violated`, `internal/timing/invariants.go`) checks it only when `TimingInvariants` is on, which is off by default | `TestABurstBehindAnEpochIsParkedNoFurtherThanItsBound`, `internal/timing/rate_test.go` | silent | none |
| SM11.F3 | epoch given up at a lost session's tick (no arrival for `lostAfter`) | `releaseLost`, `internal/timing/pacing.go` | `TestALiveSessionLostAfterItsEpochHoldsNothingWithTheInputOpen`, `internal/timing/rate_test.go` | silent | none |
| SM11.F4 | epoch given up when the input closes | `flush`, `internal/timing/stage.go` | `TestAnInputThatClosesDuringAnEpochsWaitBreaksOnItsIDR`, `internal/timing/rate_test.go` | silent | none |
| SM11.M5 | none → step: a stepped reference IDR whose snap lands behind placed media waits for the next position's first unit (`steppedOffLattice`) | `breakAnchor`, `internal/timing/reanchor.go` | `TestAPauseOrAStallInAStepWaitPlacesWhatTheRestartPlacedWithout`, `internal/timing/stepwait_test.go`; `TestAnAudioRunHeldAcrossAMisplacedRealignIsCarriedOnTheReplacedAnchor`, `internal/timing/rate_test.go` | n/a | none |
| SM11.M6 | step → none: the next position's first unit arrives, `reanchor` runs again with `wait` false, and the map moves at the lattice IDR | `breakAnchor`, `internal/timing/reanchor.go` | `TestAnAudioRunHeldAcrossAMisplacedRealignIsCarriedOnTheReplacedAnchor`, `internal/timing/rate_test.go` (the Boundary sits on the lattice IDR) | n/a | none |
| SM11.M7 | step: the reference's units are held as the run, and the pacer releases nothing on arrivals or on the wall clock's ticks | `send` and `hold`, `internal/timing/stage.go`; `drainPaced` and `releaseLost`, `internal/timing/pacing.go` | `TestAPauseOrAStallInAStepWaitPlacesWhatTheRestartPlacedWithout`, `internal/timing/stepwait_test.go` (nothing goes out inside the stall) | n/a | none |
| SM11.M8 | step → none: the reference holds no run any more | `forward`, `internal/timing/stage.go` | none: no caller of `take` is known to reach it, so no test can; it is kept as defence, and its comment says so | n/a | none (defence) |
| SM11.F5 | step given up in hold: the session skipped the loss, the run reached its bound, or a unit does not continue the run; `endWait` breaks on the stepped IDR, as with no wait | `hold`, `internal/timing/stage.go` | `TestAStepWaitGivenUpBreaksOnItsSteppedIDR`, `internal/timing/stepwait_test.go` (each give-up breaks on the stepped IDR, every unit placed or counted) | silent | none |
| SM11.F6 | step given up when the input closes, after any epoch wait, in that order | `flush`, `internal/timing/stage.go` | `TestAStepWaitGivenUpBreaksOnItsSteppedIDR`, `internal/timing/stepwait_test.go`, its input-closing subtest | silent | none |
| SM11.F7 | a send fails while unparking (only a cancelled context): the rest of `parked` goes to `unsent`, and `abandon` counts it on `StageEdge` | `unpark` and `abandon`, `internal/timing/stage.go` | none | `open_origin_dropped_units_total{edge="timing"}` | none |

| ID | Combination | Reached | Held by | Open |
|---|---|---|---|---|
| SM11.C1 | `waits` is step while `givenUp` is epoch | reachable, legal: an epoch given up judges its run again, and that break may start a step wait, because `breakAnchor` (`internal/timing/reanchor.go`) excludes only a step given up. `flush` (`internal/timing/stage.go`) ends the epoch wait and then the step wait | none | none |
| SM11.C2 | `waits` is epoch with `givenUp` set | unreachable and illegal: `judgeHeld` (`internal/timing/stage.go`) starts the wait only when `s.givenUp == waitNone` | none: no test reads `givenUp` | none |
| SM11.C3 | `waits` is step with `givenUp` step | unreachable and illegal: `breakAnchor` (`internal/timing/reanchor.go`) starts the wait only when `s.givenUp != waitStep` | none | none |
| SM11.C4 | `parked` above the reference's `suspectBound`, under either wait | unreachable: `forward` (`internal/timing/stage.go`) asks `epochLapsed`, which counts `parked`, whatever the wait's kind | the epoch wait: `TestABurstBehindAnEpochIsParkedNoFurtherThanItsBound`, `internal/timing/rate_test.go` | no test holds a step wait's parked bound |

## SM12. The map a restart, takeover or catch-up adopts

At its first IDR a restarted, taken-over or catching-up channel's timing stage either keeps the
anchor the channel's log left (`kept`) or derives one afresh (`internal/timing/framerate.go`, `adopt`).
`takeover`, `catchUp` and `kept` (`internal/timing/stage.go`) carry it; a takeover whose first IDR is
mid-position on the kept map defers `lockGrid` until one that opens a position on it
(`awaitsKeptBoundary`, `internal/timing/framerate.go`), which no enum names.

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
| SM12.M1 | not built → kept: `adopt` keeps the map the log left, sets `kept`, and keeps the drift the map opened with | `lockGrid` and `adopt`, `internal/timing/framerate.go`; INFO `timing: kept the anchor the channel's log left` | `TestASpilledWindowSurvivesANodeRestart`, `internal/live/spill_live_test.go` (restart) (live, ffmpeg); `TestATakeoverOfAFeedWhoseGOPIsShorterThanDSealsAtTheSameCut`, `internal/live/takeovergop_live_test.go` (takeover) (live, ffmpeg); unit `TestARestartedStageKeepsTheMapItsLogLeftOnlyWhenTheFeedContinuesIt`, `internal/timing/adopt_test.go` | n/a | none |
| SM12.F1 | not built → derived: the first IDR sits further than DriftTolerance from the opening drift (no takeover, no catch-up) | `adopt`, `internal/timing/framerate.go` | `TestAPressOnAPerFragmentCMAFIngestInputJoinsColdAndCutsNoPosition`, `internal/live/press_live_test.go` (live, ffmpeg); unit `TestARestartThatDerivesItsAnchorSaysWhichRuleRefusedTheMap`, `internal/timing/adopt_test.go` | INFO `timing: derived the anchor afresh, since the feed's first IDR sits further from the map …` | none |
| SM12.F2 | not built → derived: the first IDR is more than half a frame off a boundary on the kept map | `adopt`, `internal/timing/framerate.go` | `TestARestartThatDerivesItsAnchorSaysWhichRuleRefusedTheMap`, `internal/timing/adopt_test.go`; under a takeover: `TestATakeoverKeepsTheMapThoughItsFeedCaughtUpFromALateStart` | INFO `timing: derived the anchor afresh, since the feed's first IDR is more than half a frame off a position boundary …` | none |
| SM12.F3 | not built → derived: the log's row records no drift | `adopt`, `internal/timing/framerate.go` | `TestARestartedStageKeepsTheMapItsLogLeftOnlyWhenTheFeedContinuesIt` and `TestARestartThatDerivesItsAnchorSaysWhichRuleRefusedTheMap`, `internal/timing/adopt_test.go`, its `drift` arm | INFO `timing: derived the anchor afresh, …`, one message shared with SM12.F4; its `drift`, `sameGrid` and `arrival` keys say which rule refused the map | none |
| SM12.F4 | not built → derived: the map is on another grid, or the IDR has no arrival | `adopt`, `internal/timing/framerate.go` (`left.Grid != grid.cfg`, `idr.ArrivalTS.IsZero()`) | `TestARestartThatDerivesItsAnchorSaysWhichRuleRefusedTheMap`, `internal/timing/adopt_test.go`, its `sameGrid` and `arrival` arms. The arrival arm calls `adopt` directly: the stage never reaches it, since `lockGrid`'s `SnapToGrid` refuses an IDR with no arrival first; kept as defence | the same INFO as SM12.F3, with `sameGrid=` or `arrival=` | none |
| SM12.M2 | takeover: the drift test is skipped while the running node runs; `Takeover()` is read once, in `adopt` | `adopt`, `internal/timing/framerate.go` | `TestATakeoverKeepsTheMapThoughItsFeedCaughtUpFromALateStart`, `internal/timing/adopt_test.go` (the takeover keeps the map, a cold start derives one) | n/a | none |
| SM12.M3 | catch-up: the drift test is skipped for a first IDR that arrived during the catch-up, `Arrivals.CatchingUp(arrival)` | `adopt`, `internal/timing/framerate.go` | `TestACatchUpKeepsTheMapItsLogLeftThoughItsMediaArrivesADowntimeLate`, `internal/timing/catchup_test.go` | n/a | none |
| SM12.M4 | takeover with its first IDR mid-position on the kept map: `lockGrid` defers until an anchoring-leg IDR that opens a position on that map, and `anchorIndex` moves to it | `lockGrid` and `awaitsKeptBoundary`, `internal/timing/framerate.go` | `TestATakeoverOfAFeedWhoseGOPIsShorterThanDSealsAtTheSameCut`, `internal/live/takeovergop_live_test.go` (GOP 1 s at d = 2 s, `kept the anchor` on every press) (live, ffmpeg); unit `TestATakeoverOfAFeedWhoseGOPIsShorterThanDKeepsTheMap`, `internal/timing/adopt_test.go`, `TestATakeoverAnchoredOffTheReferenceLegKeepsTheMap` | n/a | none |
| SM12.F5 | the kept-boundary wait gives up: d held by arrival with no on-map IDR, or `MaxHeld` reached first (`giveUp` in `lockGrid`); the anchor is derived afresh on the first IDR | `awaitsKeptBoundary`, `internal/timing/framerate.go`; `forward`, `internal/timing/stage.go` | `TestATakeoverThatFindsNoIDROnTheKeptMapDerivesItsAnchorAsBefore`, `internal/timing/adopt_test.go` (not the kept map, and its first unit is the first IDR) | `adopt`'s INFO, as SM12.F2; the same-cut gate then refuses the takeover with one ERROR line (ADR-0017) | none |
| SM12.F6 | the GOPs passed over are dropped on every track and counted on `StageEdge`; with the anchor off the reference leg, the reference's off-map GOPs are dropped too | `replay`, `internal/timing/stage.go` | `TestATakeoverCountsTheGOPsItPassesOverOnEveryTrack`, `internal/timing/adopt_test.go` (per-track counts on the `timing` edge, none on the `reanchor` edge); `TestATakeoverAnchoredOffTheReferenceLegKeepsTheMap`, `internal/timing/adopt_test.go` | `open_origin_dropped_units_total{edge="timing"}` | none |
| SM12.M5 | kept: the anchoring track's live gaps are judged from the drift the map opened with (`judgedFrom`) | `judgedFrom`, `internal/timing/framerate.go` | `TestAGapInAnAdoptedRunIsJudgedAgainstTheDriftItsMapOpenedWith`, `internal/timing/adopt_test.go`, `TestARestartIsJudgedAgainstTheDriftItsMapOpenedWith` | n/a | none |
| SM12.M6 | kept with a takeover: every video leg's first unit on the kept map is spared the drift judgment; audio is not; later units are judged | `takenOver`, `internal/timing/framerate.go`; `anomalous`, `internal/timing/evidence.go` | `TestATakeoverSparesEveryVideoLegsFirstUnitOnTheKeptMapTheDriftJudgment`, `internal/timing/adopt_test.go`; `TestOnlyATakeoverSparesTheKeptMapsFirstUnitTheDriftJudgment`; `TestATakeoverKeepsTheMapThoughItsFeedCaughtUpFromALateStart` | n/a | none |
| SM12.M7 | kept while catching up: units that arrived during the catch-up are judged by PTS continuity alone and the plausibility clamp is off; this ends with the first unit `CatchUp(arrival)` is false for | `catchingUp`, `internal/timing/framerate.go`; `anomalous`, `internal/timing/evidence.go`; `place`, `internal/timing/stage.go` | `TestACatchUpKeepsTheMapItsLogLeftThoughItsMediaArrivesADowntimeLate`, `internal/timing/catchup_test.go`, `TestACorruptTimestampMidCatchUpIsStillRefused`, `TestARealStepMidCatchUpIsStillABreak`, `TestOnlyACatchUpOnTheKeptMapIsJudgedByPTSContinuityAlone` | n/a | none |
| SM12.M8 | kept → not kept at any re-anchor | `recordDrift`, `internal/timing/framerate.go`; `catchingUp` relies on it | `TestAReanchorEndsACatchUpsJudgmentByPTSContinuityAlone`, `internal/timing/catchup_test.go` | n/a | none |
| SM12.M9 | kept → not kept at a same-map release that reads the drift again | `remeasured`, `internal/timing/framerate.go` | `TestASameMapReleaseEndsATakeoversKeptMap`, `internal/timing/adopt_test.go` | n/a | none |

| ID | Combination | Reached | Held by | Open |
|---|---|---|---|---|
| SM12.C1 | `takeover` without `kept` | reachable, legal: `adopt` (`internal/timing/framerate.go`) sets `takeover` before it may refuse the map, and any re-anchor clears `kept`. Every reader also asks `kept` (`takenOver`, `internal/timing/framerate.go`; `replay`, `internal/timing/stage.go`) | `TestOnlyATakeoverSparesTheKeptMapsFirstUnitTheDriftJudgment`, `internal/timing/adopt_test.go`, its off-the-kept-map arm | none |
| SM12.C2 | `catchUp` without `kept` | reachable after a re-anchor, legal: `catchingUp` (`internal/timing/framerate.go`) requires `kept` | `TestOnlyACatchUpOnTheKeptMapIsJudgedByPTSContinuityAlone`, `internal/timing/catchup_test.go`, `TestAReanchorEndsACatchUpsJudgmentByPTSContinuityAlone` | none |
| SM12.C3 | `takeover` with `catchUp`: an arrival-time hls-pull taker still catching up beside a running predecessor | not determined whether the node reaches it; both are wired in `leftAnchor` (`internal/channel/generation.go`), and `adopt` (`internal/timing/framerate.go`) skips the drift test for either | none | no test |
| SM12.C4 | `takeover` and `kept`, the anchor on a leg other than the reference, and ReferenceVideo's first IDR arriving after the anchor, mid-position on the kept map | reachable, refused: `strays` (`internal/timing/band.go`, from `send`, `internal/timing/stage.go`) re-anchors the channel once, its map leaves the kept one, and the same-cut gate refuses the takeover with one ERROR, `the takeover is refused before the seal; this node runs on` | `TestALateReferenceIDRMidPositionReanchorsATakeoverOnce`, `internal/timing/adopt_test.go` (the reference from frame 365: 2 anchors and 99 of 185 units off the kept map; from frame 340: 1 anchor and none off) | a known limit, kept by decision (`docs/adr/0017-takeover.md`): such a takeover is refused |

## SM13. The owed step

On an arrival-time timeline, a reference video unit more than a frame off one frame after `stepBase`
makes the reference owe a step (`stepped`, `internal/timing/reanchor.go`): the offset is carried until
the video's next break or the first IDR past the step that opens a position.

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
| SM13.M1 | none → owed: a reference video unit more than a frame off one frame after `stepBase`, its arrival nearer the step than a loss; arrival-time timelines only | `stepOn`, `internal/timing/reanchor.go`; only `baseSteps` writes `stepBase`, called from `stepOn` and from `placedOn`, `internal/timing/stage.go` | `TestAnUndecidedRunWaitsForItsTracksNextUnitAcrossAGap`, `internal/timing/rate_test.go` (its cases that step forward with no gap) | n/a | none |
| SM13.M2 | owed → owed: each later unit adds its offset, and `kept` is the median of the newest three | `stepOn`, `internal/timing/reanchor.go` | `TestAnOwedStepCarriesTheMiddleOfItsNewestThreeOffsets`, `internal/timing/rate_test.go` | n/a | none |
| SM13.M3 | owed → none: the summed offset is back within half a frame | `stepOn`, `internal/timing/reanchor.go` | `TestAnOwedStepCarriesTheMiddleOfItsNewestThreeOffsets`, `internal/timing/rate_test.go`, its take-back arm | n/a | none |
| SM13.M4 | owed → consumed at the video's next break: `followBy` adds `lag` to each track that continued, and `kept` to its carry | `followBy`, `internal/timing/reanchor.go` | `TestAnUndecidedRunWaitsForItsTracksNextUnitAcrossAGap`, `internal/timing/rate_test.go` | n/a | none |
| SM13.M5 | owed → consumed by `followStep`: the first IDR after the step that opens its position on the map in force | `followStep`, `internal/timing/reanchor.go` | `TestAnUndecidedRunWaitsForItsTracksNextUnitAcrossAGap`, `internal/timing/rate_test.go` | n/a | none |
| SM13.M6 | owed → dropped when the track is re-mapped on its own | `reanchorTrack`, `internal/timing/reanchor.go` | none: only the reference owes a step and `reanchorTrack` returns for every video track, so the line runs only for a non-video reference. The one way to one, a standby sorting first that redeclares the reference as audio, is refused at load (`TestAStandbyRedeclaresATrackWithItsKind`, `internal/config/loadrules_test.go`). Kept as defence, and its comment says so | n/a | none (defence) |
| SM13.M7 | `continuedAcross` marks each non-video track that continued across an owed step before its placed window drops it | `continuedAcross`, `internal/timing/reanchor.go`, from `placedOn`, `internal/timing/stage.go` | none on its own | n/a | no test isolates it |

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
| SM14.M1 | none → pending: at a break, each non-video track that continued across the video's step (or an owed one) gets a follow on the new anchor less its lag | `followBy`, `internal/timing/reanchor.go`, from `breakAnchor` and `followStep` there and from `releaseConcealed`, `internal/timing/evidence.go` | `TestAnUndecidedRunWaitsForItsTracksNextUnitAcrossAGap`, `internal/timing/rate_test.go` | n/a | none |
| SM14.M2 | pending → decided: after `Debounce` continuing units, or after the first when sure (the break has no step of its own); `trackAnchors` set | `followItsVideo`, `internal/timing/reanchor.go` | `TestAnUndecidedRunWaitsForItsTracksNextUnitAcrossAGap`, `internal/timing/rate_test.go` | n/a | none |
| SM14.M3 | pending or decided → ended: a unit that neither continues nor paused for the skip; a decided follow's `trackAnchors` entry is deleted | `followItsVideo`, `internal/timing/reanchor.go` | none known | n/a | no test is known to hold it |
| SM14.M4 | carried across the next break: a decided follow on its anchor, or an undecided one, keeps its carry | `followBy`, `internal/timing/reanchor.go` | `TestAnUndecidedRunWaitsForItsTracksNextUnitAcrossAGap`, `internal/timing/rate_test.go` | n/a | none |
| SM14.M5 | `followStep`'s follow replaces the followed tracks' own anchors | `followStep`, `internal/timing/reanchor.go` | `TestAnUndecidedRunWaitsForItsTracksNextUnitAcrossAGap`, `internal/timing/rate_test.go` | n/a | none |

| ID | Combination | Reached | Held by | Open |
|---|---|---|---|---|
| SM14.C1 | a decided follow whose `trackAnchors` entry is not its anchor | reachable, legal: a re-map of the track on its own (`reanchorTrack`, `internal/timing/reanchor.go`) replaces the entry, and every reader asks both (`followBy`, `followItsVideo`, `onItsVideosMap`) | none | no test re-maps a track on its own during a decided follow |
| SM14.C2 | a sure follow not yet decided | reachable until the follow's first continuing unit, legal | `TestAnUndecidedRunWaitsForItsTracksNextUnitAcrossAGap`, `internal/timing/rate_test.go` | none |

## SM15. The Restart press outcome

The console's Restart press (`restarter`, `cmd/open-origin/takeover.go`) starts `serve
--takeover` and reports its outcome on `/api/streams` `node.restart` and the console banner. Its state
is three bools, `child`, `handing` and `pressed`, and the outcome has two words, `taking-over` and
`refused` (`internal/monitor/restart.go`): there is no `done`, a handed-over node exits with
`taking-over` as its last word. While `handing` is set a configuration change is refused too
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
| SM15.M1 | press accepted: absent or refused, then `taking-over` (child, pressed set) | `restarter.Restart`, `cmd/open-origin/takeover.go` | `TestARestartStartsServeTakeoverWithTheNodesArgumentsOnce`, `cmd/open-origin/restart_test.go`; the HTTP mapping: `TestARestartIsPressedOnceAndOnlyWithAJSONBody`, `internal/monitor/restart_test.go` | n/a | The live press tests (`internal/live/press_live_test.go`) assert the 202 and a started successor, not the `taking-over` word |
| SM15.M2 | press accepted again once the successor exited: refused, then `taking-over` | `restarter.Restart`, `cmd/open-origin/takeover.go` | `TestARestartStartsServeTakeoverWithTheNodesArgumentsOnce`, `cmd/open-origin/restart_test.go` | n/a | none |
| SM15.M3 | `taking-over`, the successor exits while a hand-off is under way: no move (the hand-off's end sets the outcome) | `exited`, `cmd/open-origin/takeover.go` (`r.handing`) | `TestASuccessorThatExitsMidHandOffLeavesTheOutcomeToTheHandOff`, `cmd/open-origin/restart_test.go` | n/a | No live test reaches it: the press tests' successors exit only after the outcome is set |
| SM15.M4 | `refused` (the hand-off ended, node runs on), then the successor exits: no move | `exited`, `cmd/open-origin/takeover.go` (`!r.pressed`) | `TestAPressWhoseTakerGoesAwayIsRefusedWithTheLineTheNodeLogged`, `cmd/open-origin/restart_test.go` | n/a | none |
| SM15.M5 | `taking-over`, the successor answered: no outcome move; the node hands over and exits 0 | `supervision.takenOver`, `cmd/open-origin/takeover.go` | `TestAPressHandsTheNodeOverAndEveryChannelServesOn`, `internal/live/press_live_test.go` (the pressed node exits, the successor logs its answer) (live, ffmpeg for its udp and rtp inputs and cmafposter for its hls-pull ones) | n/a | There is no `done` word: the pressed node's last word stays `taking-over` until it exits, and the successor's own `node.restart` is absent |
| SM15.F1 | press refused, no segdir: `refused` with the reason | `newRestarter` and `Restart`, `cmd/open-origin/takeover.go` | `TestAPressOnANodeWithNoSegdirIsRefusedAndNothingDrains`, `internal/live/press_live_test.go` (409, `node.restart` refused with the reason) (live, ffmpeg); unit `TestANodeThatCannotBeTakenOverRefusesAPressWithItsReason`, `cmd/open-origin/restart_test.go` | ERROR `a restart was asked for on the control listener and is refused` with `reason`; `/api/streams` `node.restart.state` = `refused` + `reason`; 409; console banner `Restart refused` (`internal/monitor/ui/app/restart.test.mjs`) | none |
| SM15.F2 | press refused, hand-off socket could not be opened: `refused` with the line `serveHandoff` logged | `serveHandoff` and `opened`, `cmd/open-origin/takeover.go` | `TestANodeThatCannotBeTakenOverRefusesAPressWithItsReason`, `cmd/open-origin/restart_test.go` (case "no hand-off socket"); `TestANodeWhoseHandoffPathIsTooLongStartsWithoutItAndRefusesTakeover`, `cmd/open-origin/handoff_test.go` | WARN `this node starts without its hand-off socket…` at start; ERROR `…is refused` at the press; `node.restart`; 409 | none |
| SM15.F3 | press refused, hand-off socket not yet opened (`unable`'s initial value) | `newRestarter`, `cmd/open-origin/takeover.go` | none | as SM15.F1 | No press is known to reach it: `serve` (`cmd/open-origin/serve.go`) opens the socket before it serves the control listener. Every test calls `opened` before it presses |
| SM15.F4 | press refused, PID 1 | `Restart`, `cmd/open-origin/takeover.go` | `TestANodeThatCannotBeTakenOverRefusesAPressWithItsReason`, `cmd/open-origin/restart_test.go` (case "PID 1") | as SM15.F1: ERROR `a restart was asked for on the control listener and is refused; this node runs on` with a `reason` that starts `this node is PID 1`, and `node.restart.state` `refused` | none |
| SM15.F5 | press refused while a successor a press started runs: refused, outcome kept `taking-over` | `Restart`, `cmd/open-origin/takeover.go` | `TestARestartStartsServeTakeoverWithTheNodesArgumentsOnce`, `cmd/open-origin/restart_test.go` | ERROR `…is refused` with `a takeover of this node is under way`; 409 | The outcome is deliberately not replaced |
| SM15.F6 | press refused while a taker no press started is on the hand-off socket (`handing`) | `Restart`, `cmd/open-origin/takeover.go` | `TestAPressBesideATakerNoPressStartedIsRefused`, `cmd/open-origin/restart_test.go` | as SM15.F5: ERROR `…is refused` with `a takeover of this node is under way`, 409 | none |
| SM15.F7 | press whose successor could not be started: `refused` with the start's error, 500 | `Restart`, `cmd/open-origin/takeover.go` | `TestANodeThatCannotBeTakenOverRefusesAPressWithItsReason`, `cmd/open-origin/restart_test.go` (case "start failed", not `ErrRestartRefused`); `TestARestartIsPressedOnceAndOnlyWithAJSONBody`, `internal/monitor/restart_test.go` (500) | ERROR `…is refused` with `error`; `node.restart`; 500 | none |
| SM15.F8 | `taking-over`, the successor exits before it reached the hand-off socket: `refused` with its exit status | `exited`, `cmd/open-origin/takeover.go` | `TestARestartStartsServeTakeoverWithTheNodesArgumentsOnce`, `cmd/open-origin/restart_test.go` (reason and ERROR) | ERROR `the serve --takeover this node started exited before it took this node over…`; `node.restart`; console banner (`internal/monitor/ui/app/restart.test.mjs`) | none |
| SM15.F9 | `taking-over`, the hand-off ends with the node running on: `refused` with the line `serveHandoff` logged | `ranOn`, `cmd/open-origin/takeover.go`, called from `serveHandoff` | `TestAPressTheTakerCannotCutAlikeIsRefusedAndTheNodeRunsOn`, `internal/live/press_live_test.go` (`node.restart.state` refused, with the gate's line as the reason) (live, ffmpeg); unit `TestAPressWhoseTakerGoesAwayIsRefusedWithTheLineTheNodeLogged`, `cmd/open-origin/restart_test.go`, `TestAPressWhoseGateNeverAgreesIsRefusedWithTheLineTheNodeLogged`, `TestAPressWhoseTakerNeverAnswersTheSealIsRefusedWithTheLineTheNodeLogged` (three of the nine ends, SM17.F1 to SM17.F9) | the end's own WARN/ERROR line (SM17), `node.restart` refused + `reason`, console banner `Restart refused` | none |

| ID | Combination | Reached | Held by | Open |
|---|---|---|---|---|
| SM15.C1 | `pressed` true with `child` and `handing` both false | unreachable and illegal: `exited` (`cmd/open-origin/takeover.go`) clears `pressed` when it clears the last of the two, and `ranOn` clears `pressed` with `handing` | `TestARestartStartsServeTakeoverWithTheNodesArgumentsOnce`, `cmd/open-origin/restart_test.go` (`exited` clears `pressed`), `TestAPressWhoseTakerGoesAwayIsRefusedWithTheLineTheNodeLogged` (`ranOn` clears it) | none |
| SM15.C2 | `handing` from a taker other than the press's successor while `child` is true | unreachable and illegal: under `--takeover`, `holdSegDir` (`cmd/open-origin/takeover.go`) makes a second taker exit before it reaches the socket, and a press while a manual taker is on the socket is refused (SM15.F6), so `ranOn` never sets a press's outcome from another taker's end | `TestATakeoverThatCannotHoldTheSegdirNeverStartsTheHandoff`, `cmd/open-origin/segdir_test.go` (a second `--takeover` start is refused with `ErrSegDirHeld`) | no test asserts the ERROR line for the refused second taker (`another start is taking this segdir`) |

## SM16. Held writes

`internal/held`'s `Kept` holds a file's writes, the timeline log's and the spill tier's, while a
takeover decides who writes (ADR-0017): a taker from its start until the running node acknowledges its
answer, the running node from its seal until the answer or a take-back. Its `State` (Off, On, Dropped)
is a typed enum moved only by `Hold`, `Release` and `Drop`. A held tier keeps an eviction too, made at
`Release` (`TestAnEvictionAHeldTierPassedOverIsMadeAtTheRelease`, `internal/store/takeover_test.go`). A
taker's start-up sweep books its removals and recoveries while its tier is held: `Release` makes them
before the held writes, and `Drop` discards them
(`TestAHeldTakersSweepUnlinksNothingAndATakeBackFindsEveryPack` and
`TestAHeldTakersBookedRemovalsHappenAtItsRelease`, `internal/store/takeover_test.go`).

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
| SM16.M1 | Off, then On | `Kept.Hold`, `internal/held/held.go`; a taker at its start (`serve`, `cmd/open-origin/serve.go`), a running node at the seal (`serveHandoff`, `cmd/open-origin/takeover.go`; `Spill.Seal`, `internal/store/takeover.go`) | `TestAHoldKeepsInOrderAndADropSticks`, `internal/held/held_test.go` | n/a | none |
| SM16.M2 | On, then On: a second Hold keeps what is kept | `Hold`, `internal/held/held.go` | `TestAHoldKeepsInOrderAndADropSticks`, `internal/held/held_test.go` | n/a | none |
| SM16.M3 | On, then Off: `Release` answers what was kept, in order | `Release`, `internal/held/held.go`; a taker once its answer is acknowledged (`takeOverWrites`, `cmd/open-origin/takeover.go`), a running node on a take-back (`serveHandoff`) | `TestAHoldKeepsInOrderAndADropSticks`, `internal/held/held_test.go`; its owners: `TestATakersHeldPacksAreWrittenPastWhatTheSealCommitted`, `internal/store/takeover_test.go` (held packs written past the seal), `TestATakersHeldRowsFollowTheRowsTheRunningNodeWrote`, `internal/timeline/takeover_test.go` | n/a | none |
| SM16.M4 | Off, then Off: Release on a zero hold answers nothing | `Release`, `internal/held/held.go` | `TestAHoldKeepsInOrderAndADropSticks`, `internal/held/held_test.go` | n/a | none |
| SM16.M5 | Dropped, then Dropped on Hold | `Hold`, `internal/held/held.go` | `TestAHoldKeepsInOrderAndADropSticks`, `internal/held/held_test.go` | n/a | none |
| SM16.M6 | Dropped, then Dropped on Release, answering nothing | `Release`, `internal/held/held.go` | `TestAHoldKeepsInOrderAndADropSticks`, `internal/held/held_test.go` | n/a | none |
| SM16.F1 | On, then Dropped: Drop discards what was kept and every later item | `Drop`, `internal/held/held.go`; a running node once the taker answered (`serveHandoff`, `cmd/open-origin/takeover.go`) | `TestAHoldKeepsInOrderAndADropSticks`, `internal/held/held_test.go`; its owners: `TestADroppedTierWritesNothingAndReleasesNothing`, `internal/store/takeover_test.go`, `TestADroppedLogTakesNoRowEvenInMemory`, `internal/timeline/takeover_test.go` | INFO `handed over to the process taking this node over; exiting` (`takenOver`, `cmd/open-origin/takeover.go`); no count of the dropped items is logged | A loss by design: the taker writes those positions |

| ID | Combination | Reached | Held by | Open |
|---|---|---|---|---|
| SM16.C1 | `Keep` while Off or Dropped (the type allows it; its owners must not call it) | unreachable and illegal: `Spill.unlessHeld` (`internal/store/takeover.go`) and `InProcess.append` (`internal/timeline/inproc.go`) switch on the state first | `TestADroppedTierWritesNothingAndReleasesNothing`, `internal/store/takeover_test.go` (a dropped tier writes nothing); `TestADroppedLogTakesNoRowEvenInMemory`, `internal/timeline/takeover_test.go` (a dropped log takes no row, even in memory) | none |
| SM16.C2 | the log and the tier of one process in different hold states | reachable, legal: in `serveHandoff` (`cmd/open-origin/takeover.go`), for one call between `events.Hold` and `tier.Seal`, and between `tier.Drop` and `events.Drop`; every release path releases both | `TestATakerThatStopsReadingWhileTheNodeSealsIsTakenBackFrom`, `cmd/open-origin/handoff_test.go` (on a take-back the running node seals its tier, then releases it) | none |
| SM16.C3 | the running node held (sealed, unanswered) while it drains on a SIGTERM | reachable, legal: the hand-off's `quit` arm (`serveHandoff`, `cmd/open-origin/takeover.go`) takes the takeover back and releases both holds (SM17.F10), and `serve` (`cmd/open-origin/serve.go`) waits for the hand-off to end, so the release lands before the timeline closes | `TestARunningNodeStoppedBeforeTheAnswerWritesWhatItHeld`, `cmd/open-origin/handoff_test.go` | none |

## SM17. The running node's end of a takeover

`serveHandoff`'s `hand` (`cmd/open-origin/takeover.go`): what the running node does with a taker on its
hand-off socket, from the forwarding through the seal to the answer, and every way it ends. Each end
that leaves the node running is logged through `ranOn`, which also sets a press's outcome (SM15.F9).
SM5 is the frame layer below it; SM3.T1 to SM3.T9 the exit after the answer. Each pre-seal end (SM17.F1
to SM17.F3) also calls `events.TakeBack`, which logs one WARN and goes on in memory if the taker marked
the shared timeline untrusted (`TestATakeBackBeforeTheSealWarnsOnceThatTheTakerMarkedTheTimeline`,
`cmd/open-origin/handoff_test.go`).

```mermaid
stateDiagram-v2
    [*] --> listening: socket opened
    listening --> forwarding: M1 a taker on the socket
    forwarding --> sealed: M2 gate agreed, log and tier held, S sent
    forwarding --> runs_on: F1 taker gone / F2 taker stalled / F3 gate refused
    sealed --> runs_on: F4 seal could not commit / F5 stalled before told / F6 stalled, release failed
    sealed --> runs_on: F7 no answer in drain timeout / F8 taker gone / F9 take-back failed
    sealed --> [*]: F10 node stopped (SIGTERM), terms back, held writes made
    sealed --> handed_over: M3 answered, drop, takenOver
    handed_over --> [*]: exit 0
    runs_on --> listening
```

| ID | Move | At | Held by | Seen as | Open |
|---|---|---|---|---|---|
| SM17.M1 | hand-off socket open (`opened("")`), then a taker on it: forwarding | `hand` in `serveHandoff`, `cmd/open-origin/takeover.go` | `TestServeTakeoverTakesTheRunningNodesListenersAndAnchors`, `cmd/open-origin/handoff_test.go` (the taker takes the listeners and anchors) | n/a | none |
| SM17.M2 | forwarding, the same-cut gate agrees: sealed, log and tier held, `S` sent | `serveHandoff`, `cmd/open-origin/takeover.go` | `TestATakerGoneBeforeItAnswersLeavesTheRunningNodeServingWithNoGap`, `internal/live/takeback_live_test.go` (the running node logs `sealed for the process taking this node over`) (live, ffmpeg); unit `TestATakeoverSealSaysWhereItsBoundCameFrom`, `cmd/open-origin/takeoverseal_test.go`, `TestTheRunningNodeLogsWhatItsGatePassedOnBeforeItSeals`, `cmd/open-origin/handoff_test.go` | n/a | none |
| SM17.M3 | sealed, the taker answered: marks unwritten, drops, hands over and exits 0 | `serveHandoff` and `takenOver`, `cmd/open-origin/takeover.go` | `TestAPressHandsTheNodeOverAndEveryChannelServesOn`, `internal/live/press_live_test.go` (`handed over…; exiting`) (live, ffmpeg); `TestAnHLSPullChannelRidesThroughATakeover`, `internal/live/hlspull_takeover_live_test.go` (live, cmafposter); unit `TestARunningNodeMarksWhatItHoldsUnwrittenOnceTheTakerAnswered`, `cmd/open-origin/handoff_test.go` | n/a | none |
| SM17.F1 | forwarding, the taker went away before the seal: runs on | `serveHandoff`, `cmd/open-origin/takeover.go` | `TestATakerGoneBeforeItAnswersLeavesTheRunningNodeServingWithNoGap`, `internal/live/takeback_live_test.go`, its before-the-seal case (the line, and no gap in what the node lists) (live, ffmpeg); unit `TestAPressWhoseTakerGoesAwayIsRefusedWithTheLineTheNodeLogged`, `cmd/open-origin/restart_test.go` | WARN `the process taking this node over went away before it sealed; this node runs on`; `node.restart` refused when pressed | none |
| SM17.F2 | forwarding, the taker stopped reading before the seal: taken back | `serveHandoff`, `cmd/open-origin/takeover.go` | `TestATakerThatStopsReadingBeforeTheGateAgreesIsTakenBackFrom`, `cmd/open-origin/handoff_test.go` | WARN `…stopped reading what this node forwards before it sealed; this node takes the takeover back and runs on` | none |
| SM17.F3 | forwarding, the gate refused (a divergent cut or no agreement within the bound): refused before the seal | `serveHandoff`, `cmd/open-origin/takeover.go` | `TestAPressTheTakerCannotCutAlikeIsRefusedAndTheNodeRunsOn`, `internal/live/press_live_test.go` (live, ffmpeg); unit `TestARunningNodeRefusesATakeoverItsGateNeverAgreesOn` (no agreement) and `TestTheGateJudgesTheTracksItsStartForwarded`, `cmd/open-origin/handoff_test.go` | ERROR `the takeover is refused before the seal; this node runs on` | none |
| SM17.F4 | sealing, a pack could not be committed: refused, releases what it held. A pack refused before the seal (a full volume's quota, a failed open or write) does not fail the seal: its positions are handed over unwritten (SM4.W10); a failed footer or the seal's bound does | `serveHandoff`, `cmd/open-origin/takeover.go` | `TestARunningNodeRefusesATakeoverItCannotSealAlike`, `cmd/open-origin/handoff_test.go` (case "a pack left open"); the refused pack: `TestASealPassesOverAPackTheQuotaRefused`, `internal/store/sealrefused_test.go` | ERROR `the takeover is refused: this node could not commit every pack it had open…` | none |
| SM17.F5 | sealed, the taker stopped reading before it was told: taken back, writes what it held | `serveHandoff`, `cmd/open-origin/takeover.go` | `TestATakerThatStopsReadingWhileTheNodeSealsIsTakenBackFrom`, `cmd/open-origin/handoff_test.go`; `TestATakerThatStalledBeforeTheSealIsTakenBack`, `cmd/open-origin/takeoverexit_test.go` | WARN `…before it was told the seal; this node takes the takeover back, writes what it held and runs on` | none |
| SM17.F6 | sealed, the taker stopped reading and the release failed: runs on without writing what it held | `serveHandoff`, `cmd/open-origin/takeover.go` | `TestATakerThatStalledBeforeTheSealIsTakenBack`, `cmd/open-origin/takeoverexit_test.go`, its unreleasable case, through the tests' seam `handoff.StallForwarding` (`internal/ingest/handoff/testseam.go`) | ERROR `…before it was told the seal, and this node could not write what it held; it runs on` | none |
| SM17.F7 | sealed, no answer within the drain timeout: takes its terms back and runs on | `serveHandoff`, `cmd/open-origin/takeover.go` | `TestATakerThatNeverAnswersTheSealIsEndedAtTheDrainTimeout`, `cmd/open-origin/handoff_test.go`; `TestAPressWhoseTakerNeverAnswersTheSealIsRefusedWithTheLineTheNodeLogged`, `cmd/open-origin/restart_test.go` | ERROR `…did not answer within the drain timeout after the seal…` | none |
| SM17.F8 | sealed, the taker went away before it answered: takes its terms back and runs on | `serveHandoff`, `cmd/open-origin/takeover.go` | `TestATakerGoneBeforeItAnswersLeavesTheRunningNodeServingWithNoGap`, `internal/live/takeback_live_test.go` (its after-the-seal case) (live, ffmpeg); unit `TestARunningNodeMarksWhatItHoldsUnwrittenOnceTheTakerAnswered`, `cmd/open-origin/handoff_test.go` | WARN `…went away before it answered; this node takes its writer terms back and runs on` | none |
| SM17.F9 | sealed, the take-back failed (a term or a release): runs on, whether or not it holds its writer terms | `serveHandoff`, `cmd/open-origin/takeover.go` | `TestATakeBackThatCannotReleaseSaysSoAndRunsOn`, `cmd/open-origin/takeoverexit_test.go` | ERROR `…could not take its writer terms back; it runs on` | none |
| SM17.F10 | sealed, the node itself is stopped (SIGTERM or SIGINT) before the answer: it refuses the takeover, naming the stop, takes its writer terms back, writes what it held and exits. A node stopped while it seals does not send the seal. The taker then exits too, so nothing serves until a node is started | `serveHandoff`, `cmd/open-origin/takeover.go` | `TestARunningNodeStoppedBeforeTheAnswerWritesWhatItHeld`, `cmd/open-origin/handoff_test.go`; the unsent seal: `TestARunningNodeStoppedWhileItSealsNeverTellsTheTaker` | WARN `this node was stopped before the process taking it over answered; it ends the takeover, takes its writer terms back, writes what it held and exits`, or, if the take-back or the release fails, ERROR `…and could not take its writer terms back or write what it held; it exits`; the taker's ERROR (SM18.F1) carries the stop in `error` | none |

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
| SM18.M1 | taker started: holds the segdir, takes the sockets and anchors, holds its log and tier | `takeOver`, `cmd/open-origin/takeover.go`; `serve`, `cmd/open-origin/serve.go` | `TestAPressHandsTheNodeOverAndEveryChannelServesOn`, `internal/live/press_live_test.go` (the taker logs its answer after holding through the seal) (live, ffmpeg); unit `TestServeTakeoverTakesTheRunningNodesListenersAndAnchors`, `cmd/open-origin/handoff_test.go` | n/a | none |
| SM18.M2 | sealed, terms taken, answered, acknowledged (`E` or an end with every term still the running node's): makes the removals and recoveries its start-up sweep booked while held (SM16), then writes what it held, and serves | `takeOverWrites`, `cmd/open-origin/takeover.go` | `TestAPressHandsTheNodeOverAndEveryChannelServesOn`, `internal/live/press_live_test.go` (its udp and rtp press waits for `the running node sealed and this node answered`) (live, ffmpeg); `TestAnHLSPullChannelRidesThroughATakeover`, `internal/live/hlspull_takeover_live_test.go` (live, cmafposter); unit `TestATakeoverHandsHTTPToTheTakerOnlyOnceItAnswers`, `cmd/open-origin/handoff_test.go`; the booked removals: `TestAHeldTakersBookedRemovalsHappenAtItsRelease`, `internal/store/takeover_test.go`, and their lines, `TestATakersReclaimLinesPrintAtItsReleaseAndNotAfterATakeBack`, `cmd/open-origin/takeoverexit_test.go` | n/a | none |
| SM18.F1 | taker refused before the seal (gate, version, running node gone, a SIGTERM before the answer), or by a running node stopped before the answer (SM17.F10): exits having written nothing, its held items lost by design | `takeOver` and `takeOverWrites`, `cmd/open-origin/takeover.go` | `TestARunningNodeRefusesATakeoverItsGateNeverAgreesOn`, `cmd/open-origin/handoff_test.go` (`errTakeoverEnded`), `TestASignalToTheTakerAfterTheSealLeavesTheRunningNodeWriting` (SIGTERM before the answer); `TestAVolumeThatDoesNotReadAtYieldRefusesThePress`, `cmd/open-origin/lateanswer_test.go` (ERROR line) | ERROR `the takeover ended before this node answered; it exits, and the running node runs on`, failed exit; when the running node was stopped, its `error` says so and the running node does not run on (a side effect accepted by decision) | none |
| SM18.F2 | taker stopped before the hand-off socket answered: exits | `startWatch.takeOver`, `cmd/open-origin/takeover.go` | `TestASignalEndsATakeoverWhoseRunningNodeNeverAnswers`, `cmd/open-origin/handoff_test.go` | ERROR `serve --takeover was stopped before the running node handed its sockets over…` | none |
| SM18.F3 | answered, the running node took it back before the answer reached it: exits having written nothing | `takeOverWrites`, `cmd/open-origin/takeover.go` | `TestATakerWhoseAnswerCameLateWritesNothingAndExits`, `cmd/open-origin/handoff_test.go` | ERROR `the running node took the takeover back before this node's answer reached it…` | none |
| SM18.F4 | answered, a SIGTERM and no confirmation within the drain timeout: exits having written nothing | `takeOverWrites`, `cmd/open-origin/takeover.go` | `TestAStopWhileTheTakerWaitsForTheEndIsHonouredWithinTheDrainTimeout`, `cmd/open-origin/lateanswer_test.go` (the ERROR line) | ERROR `serve --takeover was stopped, and the running node did not confirm the takeover…`; its media since the seal is on no volume (the line says so) | none |
| SM18.F5 | released, a held position or record could not be written: serves on, marked missing later | `takeOverWrites`, `cmd/open-origin/takeover.go` | `TestATakerWhoseReleaseFailsSaysSoAndServesOn`, `cmd/open-origin/lateanswer_test.go` | ERROR `this node could not write every position it held since the seal; it serves on` | none |

| ID | Combination | Reached | Held by | Open |
|---|---|---|---|---|
| SM18.C1 | a second `serve --takeover` while one takes the segdir | unreachable and illegal: `holdSegDir` (`cmd/open-origin/takeover.go`) refuses the second | `TestATakeoverThatCannotHoldTheSegdirNeverStartsTheHandoff`, `cmd/open-origin/segdir_test.go` | no test asserts its ERROR line, `another start is taking this segdir…` |
