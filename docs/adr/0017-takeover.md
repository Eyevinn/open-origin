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
  (`internal/ingest/handoff.go`, `internal/output/listeners.go`, `Sockets`). The SRT door's socket
  is not passed: its door binds once the running node's has closed.
- **Anchors from the log, not the hand-off.** The hand-off carries each channel's anchor, and the
  taker logs how many it was handed and no more (`cmd/open-origin/serve.go:3501`). It keeps the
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
process exits. The running node forwards what it reads to the taker, and the **same-cut gate**
holds the seal until both have cut a position alike on every track it forwards. A position cut
differently, no agreement within `listeners.drainTimeout`, or a taker whose hand-off protocol
version differs (a taker that sent none reads as version 0), refuses the takeover before the seal:
one ERROR line, the running node runs on, the taker exits.

**The six rules**, each a fault `hack/models/takeover/Takeover.tla` finds when it is taken out
(a R1, b R2, c Rc, d R3c, e R4, f R5b; `RESULTS.md`, `check.sh`; `make takeover-model`, which is not
in `make check`):

- (a) No sweep and no new pack where the old process's pack is uncommitted. The pack lock
  (`internal/store/fence.go`) and the segdir lock enforce it where `flock` exists; a plain start on
  a segdir a running node holds is refused (user, #2262), and only `--takeover` shares it.
- (b) The old process keeps reading and packaging after its seal, so no position goes unlisted
  between the seal and the answer.
- (c) The new process skips positions at or below the seal and writes past the newest committed
  one.
- (d) Answering is handed over with a wait, and a wait is not a stall: a connection made between
  the old process's last accept and the new one's first waits in the passed socket's accept queue.
- (e) One socket reader at a time. The old process stops reading when the taker answers, and the
  taker reads the inherited sockets once the forwarding has ended.
- (f) If the new process dies or stalls before it answers, the old one takes its writer terms back
  and runs on (#2331: a taker takes each term only from the one the seal carried, so a node that
  took its terms back is never fenced out by a taker that resumes after). Once the new process has
  answered, the old one drains and exits whatever the new one does next (`handOver`).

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
  restarts the node, and what that costs is a restart's (ADR-0004).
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
