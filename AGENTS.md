# Agents working in open-origin

The rules an agent in a worktree must know that no gate enforces and no other document states.
`CLAUDE.md` imports this file. A rule the tree already holds is pointed at, not restated. Each rule
cites its harvest row, which carries the evidence and the trip that put it here: rows 1 to 24 in
`docs/internal/archive/audit/context-harvest-2026-10-13.md`, 25 on in `context-harvest-2026-10-20.md`.

## Before you start

- `CONTEXT.md` for the words, `REQUIREMENTS.md` for the IDs, and the charter in the package's `doc.go`.
- `docs/developer-guide.md` §4: which gate to run for what you touched. §6: test conventions.

## Rules the tree states nowhere else

Other agents and sessions often share this clone and this machine. Most of these follow from that.

1. Never `git stash`, `git checkout -- <path>`, `git reset --hard` or `git clean`. The stash is one
   ref for every worktree. Undo a mutation by restoring a saved copy with `cp`. (harvest 1)
2. Commit only your paths: `git commit --only <paths>`, then `git show --stat HEAD`. Never `git add`
   a tracked file; use `git add -N` for a new one. (harvest 2; #158)
3. While anyone else edits the tree, run gates and live lanes on a committed copy:
   `git archive <sha> | tar -x -C <dir>`. `make doc-refs` skips there; run it in the checkout. (harvest 3)
4. A gate red on a file you do not own is not yours: re-run it, do not fix it, say so. (harvest 4)
5. golangci-lint's and Go's caches are per user and shared by every tree. A finding on a path
   outside your tree or a snippet that does not match its line is cache poison, and a red after a
   full disk may be: re-run with fresh `GOLANGCI_LINT_CACHE` and `GOCACHE`. (harvest 5, 27; `Makefile:926`)
6. Kill only PIDs you started and recorded; never `pkill -f` or `kill $(pgrep -f …)`. Ask what runs
   with `ps -Ao pid,comm`, never `pgrep -f`, which matches its own shell. (harvest 6)
7. Before binding a manual rig, find each port's owner with `lsof -nP -iTCP:<port> -sTCP:LISTEN`;
   a bare `lsof -i:<port>` also matches client sockets. (harvest 7)
8. One live suite per machine: a lane beside another measures contention. The one exception, two
   suites on a Mac within its encoder budget, is in `docs/developer-guide.md` §4. (harvest 8;
   `Makefile:123-130`)
9. A lone red timing lane in a parallel run is contention until `LIVE_PARALLEL=1` says otherwise. A
   property drawn from fewer than three runs is a sample, so a new or tightened bound, or a review
   nit that moves a lane's timing, is gated three times before merge. (harvest 9, 20; #253, #890, #891)
10. Take a baseline on the base commit and record its SHA with `git rev-parse`. `git checkout main`
    fails in a linked worktree; detach at an explicit SHA. (harvest 10; #253)
11. In `RUN=`, write every `$` as `$$`: make eats a single one, so `RUN='^A$|^B$'` runs `^A^B`.
    (harvest 11; `Makefile:188`)
12. A new or changed test is seen failing: break the fix or gate the mutation as a throwaway commit,
    show red, restore, show green, and put both runs in the PR body. A change that only adds or loosens
    a lane's declaration is proved by the head with the declaration removed. (harvest 12, 19; #383, #884)
13. An issue's, a reviewer's or a lead's stated cause, fact or measurement is a premise. Check it
    with one read or one sum before acting; "did it hold" is your first report. (harvest 13, 24; #848)
14. Before blaming the node, read the rig's own output: the sender's pacing, the fixture's feed
    order, the player's buffer. (harvest 14; #351)
15. Before trusting a red SRT row, check `ffmpeg -protocols | grep -w srt`. (harvest 15;
    `Makefile:592` checks only that an ffmpeg exists)
16. `make golden` refuses a `git archive` copy, since it guards with `git diff`. Run
    `git init -q && git add -A && git commit -qm base` in the copy first. (harvest 16; `Makefile:209-211`)
17. Before parallel agents, list the files each fix touches and pair by disjoint files. One agent owns
    a shared prerequisite (`go.mod`, a harness struct, a metric) and lands it first. (harvest 17)
18. An upstream PR is pushed to `Eyevinn/open-origin` and opened there: the fork is not a GitHub fork,
    and upstream takes rebase and squash merges only. (harvest 18; `CLAUDE.md` names the remotes)
19. After `git switch -c`, check `git branch --show-current`, and push only as `git push -u origin
    HEAD:refs/heads/<branch>`: a bare push once published a branch holding only `main`. (harvest 21)
20. A value no source decides that someone outside would see (a default, a threshold, a metric or log
    line) is the user's: derive a threshold from the feed or the grid and say from what, never tune a
    constant on one rig. Read a decision's side effect before merging, never widen it to a new kind
    by precedent: ask. A change to the common path's output is shown to the user, head against base,
    before it merges, whoever decided it. (harvest 22, 23, 25; #554, #646, #654, #1076)
21. No path on your own machine (a home, temporary or agent working directory), host name, session
    id or fork handle enters the tree. (harvest 26; #1223)

## Where the other rules live

- The gate for what you touched, and the live-suite traps: `docs/developer-guide.md` §4.
- Test conventions, fixture claims, "assert the kind, not the configuration": §6.
- Which document takes a new paragraph: `docs/README.md` §3. A record under `docs/internal` is never
  edited: `docs/internal/README.md`, held by `make doc-refs`.
- What a claim's judge and gate are, and what a green gate cannot see: `docs/verification.md`.
- A PR body is checked before `gh pr create`: `python3 hack/prbody/prbody.py body.md`.
- Every live scenario is swept at teardown for counters and WARN lines: `internal/live/quiet_live_test.go`.

## Grading words

A verification claim takes one of seven words, defined in `docs/internal/archive/m1-verification.md`
("Verdict vocabulary"): `passed`, `measured-not-passed`, `blocked-not-failed`,
`inconclusive-harness`, `owed`, `withdrawn`, `closed-regression-guarded`. A coverage audit grades a
clause L (asserted live), U (asserted unit), RD (refused, documented), RU (refused, undocumented)
or UT (untested), as each record under `docs/internal/archive/audit/` states in its header. Two records
use VERIFIED / PARTIAL / REFUTED instead (the records index says so); new work uses the seven.
