# What states can this be in, and what moves it?

Four state machines the node runs and no type states: which pairs of two words can meet, which flag
each component reads while the node drains, which events latch and clear a track's loss, and when a
missing span is open and when it is closed. Each row names the states, the code that moves them, the
combinations the types allow and the code never reaches, and the test that fails when a move changes.
Living document; written at `29f7f493` (wave D0, epic #1718).

**Only one machine here has its transitions in code.** The hub's `Lifecycle`
(`internal/hub/state.go:17-49`) is a typed enum and `Channel.enter` is the one place it moves. It is
not the only enum. The content word is a typed constant set too: `api.ChannelState`
(`pkg/api/timeline.go:71`), with its four values and `AllChannelStates` at
`internal/monitor/reporter.go:43-84`. What it lacks is a transition function: eight places write it and a ninth defaults it
(SM1, table C). SM2 to SM4 are not enums at all.

**IDs.** SM1 to SM4 are the sections. A row is `SM<section>.<letter><n>`: never renumbered, additions
appended, a withdrawn row keeps its line with a "withdrawn" note. Issues cite an ID on their `Spec:`
line (#1675).

**Held by.** The test that fails when the row stops being true. A row says `owed (#N)` until the task
that adds the test merges, and the epic's last commit replaces it, so the tasks never edit this
document. A task that finds a row stated wrongly corrects that row. A test already in the tree that
holds part of a row is named with what it holds, and a row nothing holds says `none`.

**Lines.** Every `file:line` is as of the epic's last commit, which replaced the `owed` cells and
re-read every line the epic's merges had moved. `make doc-refs` resolves commits and branches, not
Markdown lines, so a later change to a cited file moves them and no gate says so: the reviewer of that
change re-reads the lines it cites here.

**Open defects.** A row states what the node does at that commit and names the open issue that departs
from it. The task that fixes the issue edits the row.

## SM1. Lifecycle and content

Two words describe one channel and are written by different code. The **lifecycle** is
supervision's: which of seven values the supervisor has put the channel in. The **content** word is
the generation's: LIVE, FILLER or DEGRADED while a Configuration is open and STOPPED while none is
(user decision of 2026-11-09, #1720). `/api/streams` renders both in one row
(`internal/monitor/streams.go:368`) and `/readyz` judges on the content word and reads the
lifecycle only to skip `rejected` (MON-14, `streams.go:647`). Nothing else holds the pair.

### Table L. Lifecycle transitions

`enter` is the only writer (`internal/hub/channel.go:482-501`). Terminal values are `rejected`,
`failed` and `stopped`: once `c.terminal` is set every later `enter` returns, and once a stop is asked
every value but `stopping` and the terminal ones is refused (`channel.go:484-487`, `isTerminal`
`:507-511`). A terminal channel is left only by a reconcile that
builds a new `Channel` (`internal/hub/reconcile.go:331-345`).

| ID | Move | Written at | Held by | Open |
|---|---|---|---|---|
| SM1.L1 | new, then admitted | `admittedChannel`, `channel.go:223-226` | `internal/hub/drain_test.go:21` (every admitted channel reaches stopped) | none |
| SM1.L2 | new, then rejected (no stages, so none of the moves below) | `NewRejectedChannel`, `channel.go:235-244` | `internal/hub/admission_test.go:52` | none |
| SM1.L3 | admitted, then stopped, with nothing to drain: a stop before `Start`; a `Start` after it starts nothing (#619) | `channel.go:364-367`; `Start` `:277` | `internal/hub/drain_test.go:306` | none |
| SM1.L4 | admitted, then running, once the chain is wired | `runOnce`, `internal/hub/supervise.go:148-151` | `internal/hub/supervise_test.go:184` (a chain that never wired is not running) | none |
| SM1.L5 | running, then restarting, after the chain ended in a fault the restart policy retries | `backoff`, `supervise.go:165`, `:172` | `internal/hub/supervise_test.go:26` | none |
| SM1.L6 | restarting, then running, on the next wired chain | `supervise.go:108-113`, `:148-151` | `internal/hub/supervise_test.go:26` | none |
| SM1.L7 | admitted, running or restarting, then failed: a permanent defect, a demotion, or the storm limit | `supervise.go:86`, `:95`, `:101` | `internal/hub/supervise_test.go:271` (defect), `:221` (demotion); `internal/hub/restart_test.go:23` (storm, and a stop does not rewrite it, `:77`) | none |
| SM1.L8 | admitted (started), running or restarting, then stopping | `channel.go:345-375`: `c.stopping = true` `:351`, `enter` `:370`, `graceful` closed `:371-372` | `internal/hub/drain_test.go:124` | none |
| SM1.L9 | stopping, then stopped, when the chain ends or the backoff is cut by the stop (a stop asked in the backoff is L8 first: `restarting` to `stopping`, then `backoff` returns false) | `supervise.go:59-70`, `:109` | `internal/hub/drain_test.go:21`, `:184` (a chain that fails on its way out is stopped, not restarted); `internal/hub/supervise_test.go:146` (a stop in the backoff) | none |
| SM1.L10 | running or restarting, then stopped, with no stop asked: the context ended (in the backoff as well) or the chain ended on its own | `supervise.go:69`, `:74`, `:109` | none | none |
| SM1.L11 | **stopping, then running; stopping, then restarting.** Not reached since #1721 (PR #1977): a stop is never undone (NFR-13). Once a stop is asked `enter` refuses every value but `stopping` and the terminal ones, and `supervise` asks `stopRequested` again after the backoff, so no chain is built in the gap | `channel.go:484-487`; `supervise.go:104-110` | `internal/hub/stoprace_test.go:35` (a stop while the chain wires is not traced running), `:47` (a stop as the backoff begins is not traced restarting), `:61` (a stop as the backoff ends builds no chain) | none |
| SM1.L12 | **stopping, then failed.** The one sanctioned exception to "once a stop is asked, only stopped" (FR-3, as #1721 states it). A stop lands after `supervise` read `stopRequested` (`supervise.go:59`) and before its `enter(failed)` (`:86`, `:95`, `:101`); `enter` lets a terminal value through a stop, so the write lands | `supervise.go:86`, `:95`, `:101`; `channel.go:482-501` | `internal/hub/stoprace_test.go:84` (a stop inside the storm check, before `enter(failed)` at `:101`: failed, with the storm reason), `:103` (the same before `:86` and `:95`: failed, with the defect's or the demotion's reason); `internal/hub/restart_test.go:77` holds the other order, a stop after failed | decided with #1721 (PR #1977): `failed` stays reachable from `stopping`. Refusing it would leave the channel at `stopping`, which is not terminal, after `supervise` has returned and nothing will write again. Rewriting it to `stopped` would lose the failure reason an operator reads (`channel.go:469-476`) |

Illegal in the type, never reached by design: every move out of a terminal value, and `admitted` or
`rejected` after any other value. Reached at `29f7f493`, and not by design: SM1.L11, not reached since #1721.

### Table C. Content writers

The content word lives in two stores that are meant to agree: the gauge (`channelHealth.state`, which
`/api/streams`, `/readyz` and `open_origin_channel_state` read) and the durable log's `api.StateChange`
rows (which the timeline and the catch-up route read). Eight places write one of them and a ninth defaults it.

| ID | Writes | At | When | Held by |
|---|---|---|---|---|
| SM1.C1 | gauge STOPPED | `Health.Channel`, `internal/monitor/reporter.go:799` | the first time any stage build asks for the channel's series (`internal/channel/stages.go:317`); a rebuild keeps the series and its word | none for the initial word; `internal/monitor/forget_test.go:62` holds only that a rebuild keeps every series |
| SM1.C2 | gauge LIVE, FILLER or DEGRADED | `presence.announce`, `internal/channel/presence.go:373` | once a Configuration's generation exists (`generation.go:446-447`), with the word the tracker was built with | `internal/monitor/axes_test.go:58`, `:73` (the open word is read beside running once a Configuration opens) |
| SM1.C3 | gauge, any of the three | `presence.publish`, `presence.go:557` | when a unit, a produced segment, a stall or a fill moves the tracker's verdict | none: #1722's tests move no verdict |
| SM1.C4 | gauge STOPPED | `Sink.closeGeneration`, `internal/channel/sink.go:2186` | the sink ends with a Configuration open. It returns at `:2187-2189` with none open, so it reports nothing then | `internal/monitor/axes_test.go:73` (a drained channel reads STOPPED at stopped); a failed reconfiguration is SM1.C9's |
| SM1.C5 | log StateChange, the opening word | `Writer` open, `internal/output/writer.go:437-441`, defaulting to LIVE (`openingState`, `:602-607`) | each Configuration opens, with `presence.State()` (`generation.go:368`) | `internal/output/origin_test.go:271` |
| SM1.C6 | log StateChange, any word | `Sink.publishState` `sink.go:2009-2015` into `Writer.PublishState` `writer.go:622-633` | after a loss or a unit moves the tracker and the word differs from the last one published (`s.published`) | `internal/output/origin_test.go:271` |
| SM1.C7 | log StateChange STOPPED | `Writer.Close`, `writer.go:985-989`, beside `IntervalClosed` with reason `channel-stopped` | the sink closes its generation. `CloseForReconfigure` (`writer.go:1012-1031`) appends the Interval close only, so a reconfiguration writes no STOPPED here (a failed one does, SM1.C9) | `internal/output/origin_test.go:271` (the last row of a closed Configuration is STOPPED, `:294`) |
| SM1.C8 | read-side default STOPPED | `contentOf`, `internal/monitor/streams.go:604-610` | a channel no stage has ever reported on: rejected, or admitted and not yet built | `internal/monitor/streams_test.go:66` (the rows of two channels with no series) |
| SM1.C9 | gauge and log StateChange STOPPED | `Sink.stoppedBetweenConfigurations`, `sink.go:2074` | a reconfiguration's close (`sink.go:1880-1881`, #1978) or open (`:1883-1885`, #1720) fails, so no Configuration is open | `internal/channel/reconfigurefail_test.go:49` (open), `:133` (close) |

At `29f7f493` the two stores parted company on a reconfiguration that could not finish.
`closeForReconfigure` (`sink.go:2051-2063`) closes the old generation, sets `s.current` to nil and
reports nothing, by design, because the next generation opens at once. When that open fails
(`commitReconfigure`, `sink.go:1883-1885`: a permanent defect from the track alignment check, or any
other open error) or the old close fails (`sink.go:1880-1881`), no generation is open, and neither
store said so: the gauge kept the old word and the log's last row was the old word. Since #1720
(open) and #1978 (close), `stoppedBetweenConfigurations` reports STOPPED to both (SM1.C9).

### Table P. Which pairs can meet

Rows are the lifecycle, columns the content word. `yes` is reached by design. `window` is reached for
the length of one scheduler gap, by reading and not reproduced: a chain is wired and its sink is
consuming (`Pipeline.Started`, `internal/hub/pipeline.go:97-104`) before `runOnce` writes `running`
(`supervise.go:142-149`), so a Configuration can open while the lifecycle still says `admitted` or
`restarting`. `no` is not reached; where a cell names an issue, the pair was reached at `29f7f493`
through a failed reconfigure and that issue closed it (SM1.C9).

| Lifecycle | STOPPED | LIVE, FILLER or DEGRADED |
|---|---|---|
| rejected | yes (C8: no series) | no: no stages were built |
| admitted | yes (C8, or C1 before the first Configuration) | window |
| running | yes (before the first Configuration opens) | yes |
| restarting | yes (the old sink closed its generation on the way out) | window (the failed-reconfigure pair is closed by #1720, #1978); yes beside a leftover, I1's deviation (#2715) |
| stopping | yes (the generation closed, the chain has not ended) | yes (the drain finishes the position in hand) |
| stopped | yes | no (#1720, #1978) |
| failed | yes | no (#1720: a failed reconfigure open that fails the channel at once); yes beside a leftover, I1's deviation (#2715) |

**Invariant, SM1.I1: content other than STOPPED implies lifecycle in {running, stopping}.** It follows
from "a generation is open only while a chain runs". It holds at the epic's last commit in every cell
above except the two `window` cells and the deviation below. The `window` cells are reached by reading
and not observed: none in 900 runs at zero delay, and a 50 ms delay put in the window reaches both (#1722's review). Held by:
`internal/monitor/axes_test.go:58` (a failed reconfigure open never pairs open content with restarting
or failed) and `:73` (a drained channel pairs open content only with running or stopping), over
`/api/streams`, with no new metric or log line (user decision of 2026-11-09). The `window` cells are
held by none, and no issue tracks them: #1722 narrowed its first criterion to the cells it drives.

**Deviation from SM1.I1: a started replacement beside a leftover** (user decision of 2026-12-10, #2715).
A reapply whose stop of a channel overran its deadline leaves the old pipeline running under the id, a
leftover (`internal/hub/reconcile.go:431`), and a restart's replacement starts beside it once one more
drain timeout passes (`leftoverEndOrBound`, `reconcile.go:476-499`, built at `:211` and waited on at
`internal/hub/hub.go:270`). The content word is one per id (`Health.Channel`,
`internal/monitor/reporter.go:799`), and a replacement whose chain fails before its sink opens its first
Configuration reports no word of its own. One such failure: the strict start policy refusing a declared
track its input does not carry (`internal/channel/sink.go:1377`, `:1488`), a permanent defect that fails
the channel at once, so a restart reapply that adds a track the feed lacks puts `failed` beside the
leftover's LIVE. A retryable failure before the first open reaches `restarting` first. The
replacement's `restarting` and `failed`, with their reasons, sit beside the leftover's open word until
the leftover's pipeline ends, which nothing bounds. Allowed: the record is the replacement's own and
true, and the alternative is keying content per pipeline. The store plays no part: it opens the
replacement's Configuration as it opens any (`internal/store/memory.go:221-237`). Held by
`internal/monitor/axes_test.go:167`, which reads both pairs over the real store. Its replacement's
scripted source fails to start, which no shipped input does: it stands in for a failure before the
first open, retryable so that `restarting` is read too. A record that never started is not shown beside
a leftover's content (`Hub.Snapshot`, `internal/hub/hub.go:426-450`; #2663, PR #2712): a rejected one has no row (`:103`),
and an admitted or stopped one reads the leftover's stopping record (`:119`, `:135`).

Illegal in the types, never reached: a content word outside the four (the type is a string; nothing
checks it at the writers); `rejected` with an open generation.

## SM2. The loss latch of a door's tracks

A track is **latched** when a SourceLost named it and nothing has cleared the latch since. A latched
track is down at once, with no silence timer and subject only to the spacing of SM2.A6
(`internal/loss/detector.go:282-284`), and the fill follows
at the next decision (`internal/channel/fill.go:225-249`). The latch is the detector's
(`d.lost`, a track to the number of the loss that set it); the sink decides which tracks an event
speaks for.

| ID | Move | At | Held by | Open |
|---|---|---|---|---|
| SM2.A1 | **latch**: SourceLost latches each track in scope with the loss's number and breaks every run of real media in progress on them | `Detector.Observe`, `detector.go:254-263` | `internal/loss/detector_test.go:147` | none |
| SM2.A2 | **scope of a Lost**: the tracks whose `trackSpec.input` is the event's `Input`. No input named: every track. An input that owns no track: every track as well, because an empty list means every track. On a channel that declares a standby (`trackSpec.pair`), the tracks the named active declares (`trackSpec.active`) and every track no active declares: a redundant pair's legs do not speak to the sink, and the arbiter says one Lost for each active whose tracks no leg the channel is on carries (`arbiter.voice`, `internal/ingest/redundancy.go:423`) | `Sink.sourceSaid` `internal/channel/sink.go:836-856`, `lostTracks` `:876-888` (the pair rule `:883`, empty rule `:874-875`); `trackSpec.input` `:121`, `active` `:130`, set by `declaredTracks` (`internal/channel/stages.go:877`) | `internal/loss/detector_test.go:171` (a named subject latches only itself); `internal/channel/partialloss_test.go:23` (one input's loss fills only its tracks); `internal/channel/pairloss_test.go:19` (a pair's Lost fills every track of the pair); `internal/ingest/redundancy_test.go:2097` (a pair speaks to the channel with one voice); `internal/channel/splitladder_test.go:18`, `:76` and `internal/ingest/splitladder_test.go:36` (a split ladder's lost active fills its own tracks while its sibling carries) | none: #1723 (PR #1988) for a standby's loss; #1992 (PR #1994) for one active lost while a sibling active carries, which latched nothing at `29f7f493`. The empty-owner rule is unreachable, so no test holds it (#2666): the loader refuses an input with no track (`internal/config/schema/input.cue:38`, `internal/config/testdata/cases/input-fields-out-of-bound/want-error.txt:2`) and a track name two actives declare (`internal/config/load.go:2426`), so on a channel with no standby every input owns a track, and on one with a standby the pair rule scopes the Lost |
| SM2.A3 | **ownership**: a track belongs to the first declaring input in sorted order, whatever its role; a later input declaring the same name owns nothing | `declaredTracks`, `internal/channel/stages.go:830-882` (skip `:849-851`, `input: name` `:874`); `InputNames` sorts, `internal/config/channel.go:604-611` | none | none: ownership does not scope a pair's Lost; `trackSpec.active` does (SM2.A2) |
| SM2.A4 | **clear by transport**: Connected or Reconnected clears every track's latch, whichever input said it. It concludes nothing: the encoder behind a socket may still be dead. On a redundant pair only the arbiter's Reconnected reaches the sink, said when a leg the channel is on carries again. A heartbeat latches and clears nothing: it moves the detector's edge, and the sink decides on it at the next tick, not at once (#268) | `Detector.Observe`, `detector.go:264-267` (heartbeat `:268-270`); `sourceSaid`'s heartbeat return; `lostTracks` returns every track for any event but a Lost naming an input | `internal/loss/detector_test.go:234` (the detector half: the clear, which concludes nothing); `internal/channel/partialloss_test.go:92` (the sink half: another input's Connected or Reconnected clears a Lost input's latch, and its heartbeat arm: a heartbeat clears none); `internal/channel/fill_test.go:2349` (a heartbeat gets no decision of its own); `internal/ingest/redundancy_test.go:2097` (a leg's events stop at the arbiter) | none for a pair since #1723 (PR #1988): a leg's Connected or Reconnected stops at the arbiter. On a split ladder one active's Reconnected also clears a sibling's latch while that sibling is still down (#1992's report); its tracks stay filled, because a fill ends only on sustained media (SM2.A6). The non-redundant case (another input's Connected clears a latch whose input is still down) is #1723's recorded "Skipped": no cost found, a fix when a test shows a track leaving fill without media |
| SM2.A5 | **clear by media**: a unit on a latched track clears the latch of every track that same loss latched, and no other | `Detector.Saw`, `detector.go:223-229` | `internal/loss/detector_test.go:147`, `:171`; `:217` (and no other: two losses) | none |
| SM2.A6 | **after the clear**: coming back needs a sustained run of real media, and no more than one transition per hysteresis window | `Decide`, `detector.go:325-331`; `Settled`, `:418-424` | `internal/loss/detector_test.go:243`, `:265`, `:366` | none |

Which door says what. Every contribution door and `udp`, `rtp`, `srt` input runs as a `branch`
(`internal/ingest/composite.go:725-757`), and the branch's session ends in a Lost naming its input
(`:746-752`); the next session opens with Connected the first time and Reconnected every time after
(`:816-823`, `b.bound`). hls-pull adds a second pair inside one session: Lost when every track of the
input was served nothing for its idle timeout (`internal/ingest/hlspull.go:1512`), Reconnected when a
track delivers again (`:1673`), once each (`s.gone`). A pull input therefore speaks while its session
is open, and the latch it sets is cleared by SM2.A4 or SM2.A5 like any other. On a channel that
declares a standby, every input is a leg of one redundant pair: its Lost, Connected and Reconnected go
to the arbiter only (`relayEvents`, `internal/ingest/composite.go:449`), and the sink hears the
arbiter's Switched and its own Lost and Reconnected for each active (#1723, #1992).

Illegal in the types, reached: a latch cleared while its input is still down (SM2.A4, another input's
Connected on a channel with no standby, or a sibling active's Reconnected on a split ladder). The silence clause takes over, so the fill waits for the
loss timeout where the transport had said it at once. A latch on a track whose input is alive, a
standby's loss, is not reached since #1723 (PR #1988), nor a sibling active's on a split ladder since
#1992 (PR #1994). Illegal, not reached: a latch on an undeclared track (`Observe` skips it, `detector.go:245-252`).

## SM3. Node drain

The drain is one deadline spent over ordered phases (`cmd/open-origin/serve.go:1098-1193`, `drain`).
Every phase runs whatever the one before it did with the deadline.

| ID | Phase | At | What changes |
|---|---|---|---|
| SM3.P1 | readiness fails | `serve.go:1103`; `Readiness.BeginDrain`, `internal/monitor/handler.go:47` | `/readyz` answers 503 `draining` (`handler.go:493`); `Transactions` refuse Apply and Reload (`internal/monitor/transaction.go:416`, `:482-484`, `:709`) |
| SM3.P2 | the contribution doors are told | `serve.go:1127-1135`: `CMAFIngestDoor.Drain`, `internal/ingest/cmafingest.go:2651`; `SRTDoor.Drain`, `internal/ingest/srt.go:1191`; the eRTMP keyring's `draining` (`serve.go:1134`), read through `ERTMPDoorOptions.Draining` (`internal/ingest/ertmp.go:798`) | each door refuses a new session `draining` on its own refusal path and counter and keeps the ones it has (SM3.D1 to SM3.D3); a new wait for a CMAF rebind does not start (`cmafingest.go:2862`) |
| SM3.P3 | delivery drains | `serve.go:1136`; `DrainDelivery`, `internal/output/listeners.go:650` | the public listener drains: `boundServer.draining` closes (`:667`), `Shutdown` waits for requests in flight, a deadline forces the sockets closed (`:661-683`). No door closes here (#1724) |
| SM3.P4 | channels stop | `serve.go:1145-1151`, under `Quiesce` (`:1148`); `Hub.Stop`, `internal/hub/hub.go:364`, which sets `closed` at `:366` | `Hub.closed` is set, so no reconcile installs a channel (`hub.go:312`, `reconcile.go:137`, `:548`); each channel gets SM1.L8 and finishes the position in hand |
| SM3.P5 | open packs are sealed | `serve.go:1152-1154` | only when every channel stopped without error |
| SM3.P8 | the contribution doors close (added by #1724; it runs between P5 and P6) | `serve.go:1157`; `CloseIngest`, `listeners.go:654`, into `closeIngest` (`:699`) | the eRTMP and CMAF-Ingest doors close and `http.Server.Close` drops what each held (`:707`); its error is carried as delivery's, and it spends none of the deadline |
| SM3.P6 | control drains | `serve.go:1158`; `DrainControl`, `listeners.go:659` | the control listener, last, so the observability outlives the drain |
| SM3.P7 | the run ends | `serve.go:524`, then the deferred `srt.Close()` at `serve.go:343-349` | the SRT door's listener closes, which closes every SRT session |

### The flags

| ID | Flag | Set | Read |
|---|---|---|---|
| SM3.F1 | `Readiness.draining` (`handler.go:41`) | P1 | `/readyz` (`handler.go:50`, `:493`); `Transactions.draining` (`transaction.go:482`) |
| SM3.F2 | `CMAFIngestDoor.draining` (`cmafingest.go:2506`) | P2 | `awaitRebind` `:2862`; the new-source check `:3486` (`established`, `:3470`); the truncation check `:3686` |
| SM3.F3 | `boundServer.draining`, a channel (`listeners.go:86`) | P3 and P6, one per listener (`:667`) | each request through `drainingOf` (`:97`): a held past-end refusal is answered at once (#1932) |
| SM3.F4 | `Hub.closed` (`hub.go:116`) | P4 | `hub.go:312`; `reconcile.go:137`, `:548` |
| SM3.F5 | `Channel.stopping` (`internal/hub/channel.go:198`) | P4, and any `Stop` | `stopRequested` (`channel.go:204-208`): `supervise`, `backoff`, `Start` (`:277`) |
| SM3.F6 | `SRTDoor.draining` (`internal/ingest/srt.go:1066`) | P2 | `admit` (`:1254`), at `:1283` |
| SM3.F7 | `ertmpKeyring.draining` (`cmd/open-origin/serve.go:2792`) | P2 | each eRTMP publish after its handshake, through `ERTMPDoorOptions.Draining` (`ertmp.go:798`), at `ertmp.go:970` |

### What each door does to a live session, and to a new one

| ID | Door | Live session at the drain | New session during the drain | Held by | Open |
|---|---|---|---|---|---|
| SM3.D1 | eRTMP | kept: the accept loop keeps no set of connections (`internal/ingest/ertmp.go:877-896`). The session ends when its channel stops in P4, and the listener closes in P8 | refused `draining` at publish, after the handshake (`ertmp.go:970`, `RejectAction`), counted on `transport="ertmp"` | `internal/ingest/doordrain_test.go:74`; `internal/ingest/ertmpcanary_test.go:178` (the `draining` row); `internal/output/doors_test.go:272` (the doors close after the channel phase), `:340` (an open session does not spend delivery's deadline); the lane `TestEveryDoorKeepsItsSessionAndRefusesANewOneThroughTheDrain` (`internal/live/drain_live_test.go:1290`) | none (#1724, PR #1995) |
| SM3.D2 | CMAF-Ingest | kept: a POST in flight, and a publisher's next per-fragment POST, is delivered until its channel stops in P4, and `http.Server.Close` drops what is left in P8. A peer's cut inside a fragment after P2 is refused `fragment-malformed`, not a loss (`cmafingest.go:3686`) | a new source, one that does not already publish that point with no wrong credential (`cmafingest.go:3470`), is refused `draining` before routing (`:3486`), 503 with no Retry-After (`:732-733`), counted on `transport="cmaf-ingest"`; after P8 it is refused at TCP | `internal/ingest/doordrain_test.go:110`, `:136`; `internal/ingest/cmafdoor_test.go:783` (a publisher's next POST is delivered); `internal/ingest/cmafcanary_test.go:231` (the `draining` row); the lane | none (#1724, PR #1995) |
| SM3.D3 | SRT | kept: closed by the defer in SM3.P7, after `supervise` returns. A session ends when its channel stops in P4, and the rest when P7 closes the listener | refused `draining` in `admit`, before the route is parsed (`internal/ingest/srt.go:1283`, REJ_CLOSE), counted on `transport="srt"`; `Serve` (`:1210`) keeps accepting until P7 | `internal/ingest/doordrain_test.go:25`; `internal/ingest/srtcanary_test.go:116` (the `draining` row); the lane | none (#1724, PR #1995) |
| SM3.D4 | UDP, RTP, SRT caller, hls-pull | no door: the feed is the node's own socket or fetch and ends with its channel in P4 (the branch returns when its context ends, `internal/ingest/composite.go:725-745`) | not applicable | none | none |

Illegal in the flags, reached: `Readiness.draining` set with every channel still running (P1 to P4, by
design: the node is being taken out of rotation while it finishes), `Hub.closed` set with a channel not
yet stopped (inside P4), a contribution door draining and still open (P2 to P8, by design since
#1724: each channel finishes its position on its own feed). Illegal, not reached: a channel installed after `Hub.closed`
(`TestAReconcileAfterStopStartsNothing`, `internal/hub/drain_test.go:250`).

Held by, the phases: `cmd/open-origin/drain_test.go:53` (every phase runs when one overran), `:365` (a
transaction in flight finishes before the stop), `:444` (a reload queued behind one is refused once
the drain begins), `:789` (the doors close only after the channels have stopped), `:829` (every door
is told before delivery drains); `internal/output/listeners_test.go:475` (the control plane outlives
delivery); the lane `internal/live/drain_live_test.go:1290` (every door keeps its session and refuses
a new one through the drain).

## SM4. The missing span

A span is a run of grid positions a track did not produce, identified by (ConfigID, track, From).
`api.SegmentsMissing` rows with that key are its rows. **One row is open**: a reader extends it to its
own bound. **More than one row is closed**: the largest To is its exact extent. The writer's mirror of
the state is `fragmenter.missingFrom` (`internal/packager/fragment.go:703-709`): the From of the open
span, or `noSegment`.

| ID | Move | At | Held by | Open |
|---|---|---|---|---|
| SM4.W1 | **opens**, one row: the backstop rules a position missing with no span open | `CheckDeadlines`, `fragment.go:1271-1273`; the row at `:1286-1289` (`spanOpenedThisCall`) | `internal/packager/fragment_test.go:1568` | none |
| SM4.W2 | **opens**, one row: a push jumps over positions nobody ruled on | `ruleSkipped`, `fragment.go:1304-1309`, called at `fragment.go:942` and `internal/packager/gop.go:269` | `internal/packager/handover_test.go:26` | none |
| SM4.W3 | **grows, silently**: the backstop rules more positions with the span open; no row, `missingFrom` unchanged | `CheckDeadlines`, `fragment.go:1219-1232` (why), `:1278-1285` (what stays silent) | `internal/packager/fragment_test.go:1568` | none |
| SM4.W4 | **closes**, a second row: a segment completes above `missingFrom`; the extent is `[missingFrom, openSeg)`. `missingFrom` is cleared | `closeSegment`, `fragment.go:1910-1914` | `internal/packager/fragment_test.go:1621` | none |
| SM4.W5 | **closes or opens**, at the end of a Configuration: a span already open gets its second row. With none open and positions its last completion never reached, one row is written and the span stays open for its readers, bounded at the handover | `closeMissingSpan`, `fragment.go:1083-1104` (the one row `:1112`) | `internal/packager/fragment_test.go:1732` | none since #1725 (PR #1987): every reader bounds the one row at the handover (SM4.R1, SM4.R2) |
| SM4.W6 | **closes at a resume**: a resumed run writes the outage the restart itself is as two identical rows, and closes at its own From a span its predecessor left at one row | `unsettled`, `internal/channel/generation.go:1050-1090`; `adoptedHoles`, `internal/output/writer.go:520-540` (two rows `:537`) | `internal/channel/resumedspans_test.go:247`, `:314` | none |
| SM4.R1 | **read**: the manifests. An open span is extended to the smaller of the live edge and the backstop's frontier, `DeadlineGraceSegments` behind the view instant (or the published ruling); a closed span is read at its largest To. A closed Configuration's open span is bounded at its handover | `missingSpans`, `internal/timing/projection.go:439-477` (the `s.rows == 1` test `:470`), via `MissingSegments` `:410-420`, in `internal/hls/media.go:463` and `internal/dash/timeline.go:372` | `internal/timing/missingextent_test.go:24`, `:53`; `internal/timing/regrid_test.go:92` | none |
| SM4.R2 | **read**: the catch-up route, through SM4.R1's rule: `timing.MissingSegments` (`catchup.go:205`), with an ended Configuration's open span bounded at its successor's handover (`timing.FillHandovers`, `:186`) | `missingReader`, `internal/monitor/catchup.go:131`: `newMissingReader` `:158-192`, `within` `:195-208` | `internal/monitor/catchup_test.go:52`; `internal/monitor/catchupspans_test.go:28` (an ended Configuration's span stops at its handover), `:71` (a Configuration a successor took over wholly counts nothing) | none since #1725 (PR #1987) |
| SM4.R3 | **read**: the events listing folds the second copy of a closed span, the same key and extent at the same instant, into the first | `restatesSpan`, `internal/monitor/events.go:52-57` | `internal/monitor/events_test.go:169` (the route's answer lacks the second copy) | none |

A span that closes with one row is the state a reader cannot tell from one still growing. At
`29f7f493` three readers decided open and closed separately (SM4.R1, SM4.R2 and `unsettled`, SM4.W6),
and SM4.R2 disagreed with the other two for an ended Configuration: that was #1725's premise. Since
#1725 the catch-up route reads through timing's rule, so two rules remain, timing's and `unsettled`.

Illegal in the types, reached: a one-row span in a Configuration that has ended (SM4.W5), which every
reader bounds at the handover since #1725 (SM4.R1, SM4.R2). A span that opens and closes
at one position (`openSeg == missingFrom`) is not closed by `closeSegment` (`fragment.go:1910`): it
stays open until the next completion. Illegal, not reached: a span whose From is above the watermark
(`unsettled` closes it at its own From if one ever is, `generation.go:1086-1090`).
