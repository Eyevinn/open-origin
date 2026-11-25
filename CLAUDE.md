# CLAUDE.md

> Think carefully and implement the most concise solution that changes as little code as possible.

@AGENTS.md

## Testing

Always run checks before committing:

- `make test` — unit tests
- `make -j8 check` — the per-commit gate CI runs (the Makefile's `check:` target;
  `docs/developer-guide.md` §4), its targets side by side. `doc-refs` needs the network and both remotes
- `make live` — **not in `check`**, and the only thing that runs the live suite. A green
  `check` has hidden a red `live` twice in this repository's history: for nine tasks once,
  and again in epic #238, where one of thirty-one applied simplifications was a behavioural
  regression that every one of the ten targets `check` then ran passed over. Run it before closing a
  piece of work that touched the media path.

## GitHub

`origin` is the clone you push to; `upstream` is `Eyevinn/open-origin`.
Point `gh` with `gh repo set-default` at the repository whose issues and PRs you work in.
