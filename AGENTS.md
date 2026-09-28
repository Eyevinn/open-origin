# Agents working in fluxpackr

The rules an agent in a worktree must know that no gate enforces and no other document states.
`CLAUDE.md` imports this file. A rule the tree already holds is pointed at, not restated. Each rule
cites its row in `docs/internal/archive/audit/context-harvest-2026-09-28.md`, which carries the evidence and
the trip that put it here.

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
   `git archive <sha> | tar -x -C <dir>`. `make doc-refs` skips there; run it in the checkout.
   (harvest 3)
4. A gate red on a file you do not own is not yours: re-run it, do not fix it, say so. (harvest 4)
5. golangci-lint's and Go's caches are per user and shared by every tree. A finding on a path
   outside your tree, or a snippet that does not match its line, is cache poison: re-run with fresh
   `GOLANGCI_LINT_CACHE` and `GOCACHE` directories. (harvest 5; `Makefile:891`)
6. Kill only PIDs you started and recorded; never `pkill -f` or `kill $(pgrep -f …)`. Ask what runs
   with `ps -Ao pid,comm`, never `pgrep -f`, which matches its own shell. (harvest 6)
7. Before binding a manual rig, find each port's owner with `lsof -nP -iTCP:<port> -sTCP:LISTEN`;
   a bare `lsof -i:<port>` also matches client sockets. (harvest 7)
8. One live suite per machine. A lane run beside another measures contention. (harvest 8;
   `Makefile:129-133`)
9. A lone red timing lane in a parallel run is contention until `LIVE_PARALLEL=1` says otherwise. A
   property drawn from fewer than three runs is a sample. (harvest 9; #253)
10. Take a baseline on the base commit and record its SHA with `git rev-parse`. `git checkout main`
    fails in a linked worktree; detach at an explicit SHA. (harvest 10; #253)
11. In `RUN=`, write every `$` as `$$`: make eats a single one, so `RUN='^A$|^B$'` runs `^A^B`.
    (harvest 11; `Makefile:196-197`)
12. A new or changed test is seen failing: break the fix or gate the mutation as a throwaway commit,
    show red, restore, show green, and put both runs in the PR body. (harvest 12; #383, #362)
13. An issue's stated cause, fact or measurement is a premise. Check it with one read or one sum
    before writing the fix, and make "did it hold" your first report. (harvest 13;
    `docs/internal/archive/retrospective-wrong-premise-2026-09-28.md`)
14. Before blaming the node, read the rig's own output: the sender's pacing, the fixture's feed
    order, the player's buffer. (harvest 14; #351)
15. Before trusting a red SRT row, check `ffmpeg -protocols | grep -w srt`. (harvest 15;
    `Makefile:545` checks only that an ffmpeg exists)
16. `make golden` refuses a `git archive` copy, since it guards with `git diff`. Run
    `git init -q && git add -A && git commit -qm base` in the copy first. (harvest 16;
    `Makefile:219-220`)
17. Before parallel agents, list the files each fix touches and pair by disjoint files. One agent owns
    a shared prerequisite (`go.mod`, a harness struct, a metric) and lands it first. (harvest 17)
18. An upstream PR is pushed to `Eyevinn/fluxpackr` and opened there: the fork is not a GitHub fork,
    and upstream takes rebase and squash merges only. (harvest 18; `CLAUDE.md` names the remotes)

## Where the other rules live

- The gate for what you touched, and the live-suite traps: `docs/developer-guide.md` §4.
- Test conventions, fixture claims, "assert the kind, not the configuration": §6.
- Which document takes a new paragraph: `docs/README.md` §3. A record under `docs/internal` is never
  edited: `docs/internal/README.md`, held by `make doc-refs`.
- A PR body is checked before `gh pr create`: `python3 hack/prbody/prbody.py body.md`.
- Every live scenario is swept at teardown for counters and WARN lines: `internal/live/quiet_live_test.go`.

## Grading words

A verification claim takes one of seven words, defined in `docs/internal/archive/m1-verification.md`
("Verdict vocabulary"): `passed`, `measured-not-passed`, `blocked-not-failed`,
`inconclusive-harness`, `owed`, `withdrawn`, `closed-regression-guarded`. A coverage audit grades a
clause L (asserted live), U (asserted unit), RD (refused, documented), RU (refused, undocumented)
or UT (untested), as each record under `docs/internal/archive/audit/` states in its header. Two records use
VERIFIED / PARTIAL / REFUTED instead; the records index says so, and new work uses the seven.
