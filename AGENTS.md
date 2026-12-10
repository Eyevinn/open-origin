# Agents working in open-origin

Rules no check can hold. Other sessions share this clone and machine; most rules follow from that.
Numbers are stable because code cites them (`make conventions` checks every citation resolves).
Evidence for each: `docs/internal/archive/audit/context-harvest-2026-10-*.md`.

1, 2, 6, 19. Held by the open-origin plugin's Bash guard (`hooks/guard.py`): no stash, discard, add-all,
   pattern kill or bare push. Test code, too, stops only the processes it started.
3. While anyone else edits the tree, run gates and live lanes on a committed copy
   (`git archive <sha> | tar -x -C <dir>`); run `make doc-refs` in the checkout.
4. A gate red on a file you do not own is not yours: re-run it, say so, do not fix it.
5, 11, 15, 16. Held by the Makefile (`lint`'s per-checkout cache, `RUN` read unexpanded, `live`'s
   SRT warning, `golden`'s no-repository message).
7. Before binding a manual rig, find each port's owner: `lsof -nP -iTCP:<port> -sTCP:LISTEN`.
8. One live suite per machine; a lane beside another measures contention.
9. A lone red timing lane in a parallel run is contention until `LIVE_PARALLEL=1` says otherwise. A
   new or tightened bound, or a change that moves a lane's timing, is gated three times before merge.
10. Record the base commit's SHA before measuring against it; detach at that SHA in a linked worktree.
12. A new or changed test is seen failing (break the fix, show red, restore, show green), and both
    runs go in the PR body.
13. A stated cause, fact or measurement from an issue, reviewer or lead is a premise: check it with
    one read or one sum first, and report whether it held.
14. Before blaming the node, read the rig's own output: the sender's pacing, the feed, the player.
17. Before parallel agents, pair work by disjoint files; one agent lands a shared prerequisite first.
18. Upstream PRs are pushed to and opened on `Eyevinn/open-origin` (not a GitHub fork; rebase and
    squash merges only).
20. A value no source decides that someone outside would see (a default, threshold, metric or log
    line) is the user's: derive it from the feed or grid and say from what, or ask. A change to the
    common path's output is shown to the user, head against base, before it merges.
21. Held by `make conventions` for this machine's paths and host name; no session id or fork handle
    enters the tree either.

A verification claim takes one of the seven verdict words in `docs/internal/archive/m1-verification.md`.
