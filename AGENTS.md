# Agents working in open-origin

Rules for coding agents that no check can hold. Several sessions often share one clone and one machine,
and most of the rules follow from that. The numbers are stable, because code cites them (`make
conventions` checks that every citation resolves); a number that is missing here is a rule a check holds.

1. Leave what you did not make: no `git stash`, no discarding of changes, no `git add -A`, no bare
   `git push`.
3. While anyone else edits the tree, run gates and live lanes on a committed copy
   (`git archive <sha> | tar -x -C <dir>`).
4. A gate that is red on a file you do not own is not yours: run it again, say so, and do not fix it.
6. Stop only the processes you started, by their pid, and never by a name or a pattern. This holds for
   test code too.
7. Before binding a manual rig, find each port's owner: `lsof -nP -iTCP:<port> -sTCP:LISTEN`.
8. One live suite per machine: a lane beside another measures contention.
9. A lone red timing lane in a parallel run is contention until `LIVE_PARALLEL=1` says otherwise. A
   new or tightened bound, or a change that moves a lane's timing, is run three times before merge.
10. Record the base commit's SHA before measuring against it, and detach at that SHA in a worktree.
12. A new or changed test is seen failing (break the fix, show red, restore, show green), and both
    runs go in the pull request's description.
13. A stated cause, fact or measurement in an issue or a review is a premise: check it with one read
    or one sum first, and report whether it held.
14. Before blaming the node, read the rig's own output: the sender's pacing, the feed, the player.
17. Before running agents in parallel, divide the work by disjoint files. One agent lands a shared
    prerequisite first.
18. Pull requests are merged by rebase or squash, and a maintainer merges them.
20. A value no source decides that someone outside would see (a default, threshold, metric or log
    line) is a maintainer's decision: derive it from the feed or the grid and say from what, or ask. A
    change to the common path's output is shown, before and after, before it merges.
21. No path or host name of a machine and no session id enters the tree, a commit message or a pull
    request.

A change that users will notice adds an entry file, as [`changelog.d/README.md`](changelog.d/README.md)
describes. `CHANGELOG.md` is edited only in the pull request that prepares a release.

A claim that something was verified uses one of the seven words in
[`docs/verification.md`](docs/verification.md) § 7.
