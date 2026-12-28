# A takeover: a new process takes a running node's sockets and writer, beside resume and mint

**Status:** accepted (user, 2026-11-18, scope and option; 2026-11-21 to 2026-11-24, the rules as built; epic
restart-without-loss, #2259 to #2264, #2313, #2314, #2331, #2333, #2348) — extends ADR-0004 (a restart
resumes or mints; this is the third way a process replaces another); ADR-0003's lease and Postgres
are step two and unchanged

ADR-0004 gives a restart two outcomes: it **resumes** the previous Configuration's namespace, or it
**mints** a new one. Both start from a stopped node, so both cost the seconds the node was down. A
planned upgrade can avoid that cost if the new process starts beside the old one. OUT-8 states what
the takeover does; this record states what it was chosen over and what it commits us to.

## Context

- A restart lost 2 s of content, silently when no gap was listed: the missing seconds plus the
  anchor's shift came to 2 s in 18 restarts on a Mac and 15 on Linux (measured in the restart
  exploration, 2026-11-10, a record outside the tree). The anchor was derived again on every start,
  and a cold start shifted it by a segment in 3 of 84 starts.
- Two processes on one segdir did not fence each other: the writer term lived in each process's
  memory and the spill's `Put` took none, so a second process could truncate the first's open pack
  (`internal/store/fence.go` states what replaced it).
- A listening UDP socket cannot simply be bound twice. `udp` and `rtp` inputs already bind with
  `SO_REUSEPORT` (ING-3), but the exploration's run (row 11, 2026-11-11) found that a second such
  socket takes about 1/n of the flows on Linux and every flow on a Mac, so two processes would each
  see a part of the stream.

## Considered options

The restart exploration (2026-11-10 to 2026-11-12, a record outside the tree) weighed seven
directions, A to G; this step takes A with E's clock fix and leaves the rest open, none for being
wrong.

- **A. A new process beside the old one, sockets and anchors passed, the writer switched** — chosen
  (user, 2026-11-18). It needs no machine beyond the node, and what it must get right is a short
  list of ordering rules that a model can check (below).
- **Bind the same address twice with `SO_REUSEPORT`.** Rejected: steals flows, as above. The sockets
  are passed as descriptors over a Unix socket and never bound again.
- **B. A door process and a packager process with an input journal between them.** Kept open, not
  built: it would also carry an SRT listener or an eRTMP encoder across a restart, and no encoder
  that cannot reconnect is named yet (epic Skipped).
- **C. Shared-nothing pairs with peer repair, and D. a shared archive with a coordinator
  (ADR-0003, ADR-0009, ADR-0013 as written).** Kept open: they answer a lost machine and disk,
  which is steps two and three, and need the database server and object store this step leaves out.
- **E. Restart in place (sockets parked in the service manager, the kernel queue holding the
  input).** Taken in part: its clock fix, that the position deadline counts from the input's clock
  while input waits in a socket queue, is built (TIME-11); the rest is kept open.
- **F. A shared input log, and G. a volume that moves.** Kept open (epic Skipped), with B, C and D.

## Decision

A takeover is `serve --takeover` on the config and segdir of a running node. It is the path a
planned upgrade takes; a restart that stops the node first still resumes or mints as ADR-0004
says.

**What the new process takes, and from where.**

- **Sockets** over `<segdir>/.state/handoff.sock` (mode 0600), as descriptors, so each is bound once
  and read by one process at a time: the datagram socket of every `udp` and `rtp` input, and the
  listening TCP sockets of the control, public and contribution listeners
  (`internal/ingest/handoff/handoff.go`, `internal/output/listeners.go`, `Sockets`). The SRT door's socket
  is not passed: its door binds once the running node's has closed. A hand-off frame's length is
  read uncapped, and its body allocated at the length the peer declares: the peer is a process of
  the same user behind that 0600 socket under the segdir, and is trusted (ING-12; `readBody`,
  `internal/ingest/handoff/takeover.go`).
- **Anchors from the log, not the hand-off.** The hand-off carries each channel's anchor, and the
  taker logs how many it was handed and no more (`cmd/open-origin/takeover.go:51`). It keeps the
  anchor because its stage adopts the open Interval from the shared timeline log, the database at
  `<segdir>/.state/timeline.db` (HA-1, OUT-8; `internal/timing/framerate.go`, `adopt`). Two
  sources of one anchor could disagree; there is one.
- **A drift test the takeover skips, and a half-frame rule it keeps.** Adopting an anchor after a
  restart is held to "exactly when a live gap of the same length would keep it": the anchoring IDR
  within the drift tolerance of the drift in force when the node stopped (the last
  `IntervalDriftMeasured`, else the opening drift), and opening a position within half a frame.
  While the running node still runs, a takeover keeps the anchor on the half-frame rule alone and does not test the drift (user, 2026-11-24, #2333): the drift is not read again on
  a gapless flow, so an encoder that caught up from a late start would fail a test the running node
  never applied, with no gap to show for it. A feed that reconnects after the running node stopped
  is judged as any restart is (`internal/timing/stage.go`, `Adopt.Takeover`).

**The six steps**, in order: start and connect; sockets and anchors passed; the same input; package
without writing and compare cuts; seal and switch the writer; switch who answers, and the old
process exits. The taker takes its writer terms before it answers, and writes nothing to the
volume or the log until the running node has acknowledged the answer: by its 'E', or by its
connection ending with every term still the taker's (#2347, #2516). The running node forwards
what it reads to the taker, and the **same-cut gate** holds the seal until both have cut a
position alike on every track it forwards. A position cut
differently, no agreement within five positions of the largest segment duration among the
channels it forwards (#2469; `listeners.drainTimeout` bounds shutdown, not this), or a taker
whose hand-off protocol version differs (a taker that sent none reads as version 0), refuses the
takeover before the seal:
one ERROR line, the running node runs on, the taker exits. A node that forwards nothing has no cut
to compare and waits only for the taker's version, within five positions of the largest d among
all its channels. With no d at all, a node with no channel (no cut to share) or one whose only
channels are hls-pull before their first playlist read, it waits for the version within
`listeners.drainTimeout`, as before #2469 (the user on PR #2472). A known limit: the last of the
five positions covers closing the told position, measured up to 0.84 s, which does not shrink
with d, so below about d = 1 s that position is thin. A second known limit, which the user
decided on 2026-12-01 to keep (option (a) on #2481): when the taker anchors on a leg that is not ReferenceVideo and
ReferenceVideo's first IDR reaches it later, mid-position on the kept map, that IDR re-anchors the channel once (ADR-0012's note of 2026-10-28, #1262), so no position on
ReferenceVideo is cut alike and the takeover is refused before the seal: one ERROR line, the running
node runs on, the taker exits. It was refused before #2480 too; #2480 changes where the taker leaves
the map (at ReferenceVideo's first IDR, not at its own first IDR mid-position), not the outcome.

**The six rules**, each a fault `hack/models/takeover/Takeover.tla` finds when it is taken out
(a R1, b R2, c Rc, d R3c, e R4, f R5b, and f's take-back across the answer TB0-hole; `RESULTS.md`,
`check.sh`; `make takeover-model`, which is not in `make check`):

- (a) No sweep and no new pack where the old process's pack is uncommitted. The pack lock
  (`internal/store/fence.go`) and the segdir lock enforce it where `flock` exists; a plain start on
  a segdir a running node holds is refused (user, #2262), and only `--takeover` shares it.
- (b) The old process keeps reading and packaging after its seal, so no position goes unlisted
  between the seal and the answer.
- (c) The new process skips positions at or below the seal and writes past the newest committed one.
  It serves them as committed too: before it answers, its ring gives up each completed position at
  or below the newest committed one whose bytes are not the committed pack's (`store.Memory.Yield`);
  once its answer is acknowledged, it writes the packs it held, and its log withdraws the
  `segment.concealed` rows it held for every position it then serves from the volume, given up or
  never in its ring (`Yielded.FromVolume`, `InProcess.Release`), so such a
  position's listed bytes and EXTINF are the running node's (#2489). It withdraws too the
  `segments.missing` rows it held whose whole span the volume holds: the taker reads the running
  node's progress once, as its Configuration opens, and rules missing a position that node then
  completes (#2501). A span the volume holds only in part stays whole, and a closing row written
  after the release never stands alone as an open span: it is withdrawn with its span, or, if it
  reaches past what the volume holds, the span is written back whole. Its journal logged each such
  row at append, so the taker logs one INFO line at the release naming the rows it withdrew,
  `msg="withdrew the segment.concealed and segments.missing events for positions this node serves
  as the running node cut them" withdrawn=[…] missing_withdrawn=[…]`, each key only when it names
  one, and none when it withdrew none (the user, on #2491). It is mostly the taker's first
  position per track, which the same-cut gate leaves out: the taker opens inside it, or on a PDT-anchored pull conceals one just below the
  first it may write, and its audio may be concealed there. A position
  the volume lacks, one cut alike, and one still growing at the answer keep the taker's copy and its
  row, so EXTINF stays that of the bytes served; the last is served as the taker completes it. A
  track's first position is never still growing: its gate passes only once a later position is cut
  alike. A known limit: the taker loads the timeline once, at its start, and never loads a
  concealment row the running node writes after that, so a position the running node concealed in
  that time and the taker cut differently is served short with no row on the taker.
- (d) Answering is handed over with a wait, and a wait is not a stall: a connection made between
  the old process's last accept and the new one's first waits in the passed socket's accept queue.
- (e) One socket reader at a time. The old process stops reading when the taker answers, and the
  taker reads the inherited sockets once the forwarding has ended.
- (f) If the new process dies or stalls before it answers, the old one takes its writer terms back
  and runs on (#2331: a taker takes each term only from the one the seal carried, so a node that
  took its terms back is never fenced out by a taker that resumes after). A take-back that crosses
  the taker's answer leaves the taker having written nothing, since it writes only once acknowledged
  (#2516; run TB holds, and TB0-hole, the taker writing before the acknowledgement, leaves a hole). Once the new process has
  answered, the old one stops its channels, drains delivery, then control, and exits whatever the new one
  does next (`takenOver`). Until its delivery drain ends, up to the drain timeout, its control listener is the only one
  accepting on the passed socket, and it refuses a configuration write there (rule (g)). The new
  process accepts on none of the passed TCP sockets (delivery,
  control, eRTMP, CMAF ingest) until the old one has drained and closed the hand-off connection, or the
  drain timeout from the end of the taker's write of what it held, once the old one has sent its
  end ('E'), so a held delivery response leaves new connections in the accept queue of rule (d)
  that long: a known limit (#2487). An old one whose connection ends with no 'E' never said what it
  had and is gone, so the taker serves once it has written what it held (D-2516-9).
- (g) No configuration change during a takeover (#2684). The taker runs the configuration it loaded at
  its start, so a change the old process applied once a taker was on its socket was undone at the
  hand-over, or answered 200 and never applied once it had answered. From the moment a taker reaches
  the hand-off socket until the old process takes the takeover back, or to its exit, it refuses a
  control transaction with 503 and a SIGHUP with a WARN, both saying `a takeover of this node is under
  way`. A first read's re-apply is not refused: it re-applies the running generation from memory. A
  change made between the taker's load and its reaching the socket is still lost: a known limit.

**The writer is switched by a term in the database**, not by a lease: `TakeTerm` raises a channel's
term, and every spill `Put` and commit reads the term back before a byte reaches the file, refusing
a stale one with `api.ErrStaleTerm` (`internal/store/fence.go`, `internal/timeline/database.go`).
That is a check before the write, not a term carried in the bytes, and a commit by a process that
holds no term is not checked. It holds while the database takes rows: after a failed write or a
failed open the term is held in memory (`InProcess.TakeTerm`), and two processes no longer fence each
other by it.

## Consequences

- **HA-2 and HA-3 hold on one node only.** The term is a row in a SQLite file with no lease, no
  TTL and no self-fence; Postgres and a lease stay the target for step two, and both requirements
  say so. Rewording the target would drop the lease, which is why the clauses gained a sentence and
  were not rewritten.
- **A takeover is seamless for `udp` and `rtp` input only.** A connection a sender holds (SRT, RTMP,
  CMAF ingest) does not move: the sender stays with the running node until the answer and then
  reconnects to the taker through its own retry, so those encoders see the restart (epic Skipped:
  a seamless restart for SRT with the node listening, and for eRTMP).
- **A taker that dies after it answered leaves no node.** The old process has stopped reading and
  closed its doors by then, and the take-back of rule (f) is only before the answer; a supervisor
  restarts the node, and what that costs is a restart's (ADR-0004). A taker that dies between its
  answer and writing what it held since the seal also leaves the positions its channels completed
  in that span off the volume: at the measured 0.24-1.18 s, at most one per track where d is 1.2 s
  or more and two at the 1 s floor; a pulled channel does not fetch them again today (#2516, #2520).
- **A taker waits for the running node's end with no time limit, and a stop bounds it.** Once the
  wait has passed the drain timeout of its answer it says so at WARN, at most once, and names the
  way out: ending the running node's process (SIGKILL if a SIGTERM does not end it) lets the taker
  write what it holds and serve at once (D-2516-9, D-2516-10). An old node in its hand-over exit
  never reads a SIGTERM, and a SIGSTOPped one reads it only once resumed. A SIGTERM or SIGINT during
  the wait is waited out for the drain timeout from when the wait sees it; an 'E' in by then is the
  hand-over, and otherwise the taker exits with one ERROR having written nothing (D-2516-3,
  D-2516-7, the user 2026-12-03). That loses media only when the running node sends no 'E' within
  one drain timeout of the stop, a frozen or wedged one: a slow one that confirms in time is a plain
  hand-over. Then every channel's media since the seal is on no volume and nothing serves until a
  node is started; a pushed channel never gets it back, a pulled one gets back what the origin still
  lists only once #2520 is fixed, and a taker that dies after its answer already costs the same.
- **The rule-(a) lock is unix-only.** Where `flock` does not exist (`internal/store/packlock_other.go`)
  two processes on one segdir are not fenced by the lock, and the term check is all that is left.
- **Both processes read the same database and the same segdir**, so a takeover needs `node.segdir`
  and `node.segdirQuota`; a node without them is refused (`takeOver`), and a node that cannot open
  its hand-off socket starts without it, says so once, and cannot be taken over (user, 2026-11-22).
- **The model is outside `make check`.** TLC needs Java; the model brings the six rules into the
  tree with a seeded fault for each of them (#2376 added (c)'s); TLC stays out of `check` by the
  user's decision in #2264. A change to the order of the steps is a change to
  the model first.
- **What an operator sees** is in the user guide, section 8, and the hand-off send buffer's WARN
  in the runbook.

## Addendum (2026-11-25): the console's Restart starts the takeover

**Status:** accepted (user, 2026-11-25, epic restart-by-takeover, #2397); supersedes nothing above.

The console's Restart (`POST /api/node/restart`, MON-3) drained the node and exited 75 for a
supervisor to start the binary again, and with none the node stayed stopped. It now starts the
takeover itself: the running node starts the binary at the path it was started from as `serve
--takeover` with its own arguments, in a session of its own (`Setsid`) and on its own stdout and
stderr, does not wait on it, and answers 202; the hand-off then runs as the rules above state, and
the old process exits 0 once the taker answers. Nothing falls back to a drain.

- **A node that cannot be taken over refuses** with 409 and its reason, and runs on: no
  `node.segdir` and `segdirQuota`, no hand-off socket, a takeover already under way (rule (a)'s
  lock refuses a second taker anyway; the press says so first), or a node that is PID 1, whose exit
  would end a container and the taker with it. A binary that cannot be started is a 500.
- **The outcome is reported, not only logged.** `/api/streams` carries the serving process's `pid`
  and `started_at`, and `node.restart: {state, at, reason}` from the first press. A press whose
  takeover ends with the running node running on, at any of the "runs on" endings above or with
  the taker's exit before it reached the socket, is `refused` with the line the node logged.
- **A session of its own is not a cgroup of its own.** Under a systemd service unit with the
  default `KillMode=control-group`, the old process's exit stops the taker too; a node run as a
  service uses Restart only from a scope. Telling systemd the main process moved
  (`sd_notify MAINPID=`) is left until a deployment runs the node as a service and presses Restart
  (epic Skipped).
- **Exit status 75 is gone**, and with it the laptop rig's loop that restarted the node on it.

## Addendum (2026-11-27): an hls-pull channel is gated, not forwarded

**Status:** accepted (user, 2026-11-27, epic restart-by-takeover, #2402); widens the consequence
"seamless for `udp` and `rtp` input only" to `hls-pull` input as well, within a bound. It replaces
the plan decided on #2402 on 2026-11-25 and never merged (the first heads of PR #2482), which
forwarded each pulled unit and resumed the taker's pull at the running node's next media sequence:
that asked the hand-off socket for a segment's bytes at once, which a default Linux host's
`net.core.wmem_max` refuses.

An hls-pull input has no socket to pass, and now nothing is forwarded for it: the taker starts its
own pull at the playlist's live edge, as before, and makes its first playlist read, with the
re-apply that starts the channel under its held writes, while it waits for the seal rather than
after it (the user, 2026-11-27): the gate seals only once the taker has cut the channel's tracks, so
a read begun after the seal would never come. What changed is the same-cut gate: it judges an
hls-pull channel's tracks too, once the channel's first playlist read is applied (before it the
channel has no d and is not gated). Two pulls of one origin cut the same bytes at a position both
packaged while the taker keeps the log's map (the taker trails the running node's fetches by at most
half a target duration on a playlist with no PDT, and cuts alike measured up to 2.1 s behind at d
2 s; a unit test holds it). So a takeover the gate passes leaves no hole, and End already names the
running node's newest position, which the taker catches up to before it serves. A taker that cuts a
position differently is refused before the seal naming the track, and one that cuts none of it within
the same-cut bound is refused naming the bound; either way the running node runs on.

The goal is identical bytes in steady state (the user, 2026-11-27). Outside it (an origin that
stalls or changes across the press, or a taker whose first read resolves another d or rendition)
the two pulls cut nothing alike, so the press is refused and the running node runs on, which is
acceptable; nothing is lost. A passed gate is logged per track it judged, before the seal line,
with the position both cut alike and each one's sha256, which is what the live lane asserts.

The gate passes only once every track it judges has a position both cut alike, whether or not the
running node has packaged that track yet when another agrees, and it judges only the channels the
running node runs: one refused admission or failed terminally packages nothing on either process,
so it is not gated, and a track of a running channel that is never cut alike refuses the press at
the same-cut bound (#2402; review r4 of PR #2482).

- **The protocol version stays 1.**
- **A live lane holds it** on a PDT-anchored and on an arrival-time origin.

## Addendum (2026-12-05): #2520 is in, so a pulled channel's restart fetches the span again

**Status:** accepted (user, 2026-12-05, #2566); it brings up to date the two sentences in
Consequences that say a pulled channel does not fetch the span again until #2520 is fixed, which stay
as written, at their date.

#2520 is merged into the epic (#2526). A start that resumes a pulled (`hls-pull`) channel over a
volume now catches up before it goes live: it fetches from the first position the volume lacks,
bounded by 2·d after the origin's oldest listed segment and by the channel's window before the
origin's edge, and both manifests list the catch-up as it is written (D-2520-5, D-2520-6,
D-2520-9). What it does not reach stays a closed missing span. A taker still joins at its live edge
and catches nothing up.

So the two costs read now:

- **A taker that dies between its answer and writing what it held** leaves those positions off the
  volume until a node is started again; on a pulled channel that start fetches them back while the
  origin still lists them, and on a pushed one they stay lost.
- **A taker stopped with no 'E'** leaves every channel's media since the seal on no volume until a
  node is started; that start gets a pulled channel's span back as far as the origin still lists it,
  and a pushed channel never gets it back.
