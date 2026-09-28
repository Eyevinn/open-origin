# CLAUDE.md

> Think carefully and implement the most concise solution that changes as little code as possible.

## Project Context

Read `CONTEXT.md` and `REQUIREMENTS.md` before making changes.

@AGENTS.md

## Testing

Always run checks before committing:

- `make test` — unit tests
- `make check` — the per-commit gate: `build test lint vet-tags api-deps api-freeze
  silence-check conventions doc-refs prbody-check conformance-verdict-check tsfeed-check
  alerts-test` (Makefile:204). `doc-refs` needs the network and both remotes
- `python3 hack/prbody/prbody.py body.md` — run on a PR body before `gh pr create`
- `make live` — **not in `check`**, and the only thing that runs the live suite. A green
  `check` has hidden a red `live` twice in this repository's history: for nine tasks once,
  and again in epic #238, where one of thirty-one applied simplifications was a behavioural
  regression that every one of the ten targets `check` then ran passed over. Run it before closing a
  piece of work that touched the media path.

## Code Style

Go. Follow existing patterns in the codebase; `make lint` must pass.

## GitHub

`origin` is the fork `Wkkkkk/fluxpackr`; `upstream` is `Eyevinn/fluxpackr`.
`gh` is pinned to the fork via `gh repo set-default` — keep issue/PR operations there.
