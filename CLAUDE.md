# CLAUDE.md

> Think carefully and implement the most concise solution that changes as little code as possible.

## Project Context

Read `CONTEXT.md` and `REQUIREMENTS.md` before making changes.

## Testing

Always run checks before committing:

- `make test` — unit tests
- `make check` — full gate (build, test, lint, api-deps, api-freeze, conventions, conformance)

## Code Style

Go. Follow existing patterns in the codebase; `make lint` must pass.

## GitHub

`origin` is the fork `Wkkkkk/fluxpackr`; `upstream` is `Eyevinn/fluxpackr`.
`gh` is pinned to the fork via `gh repo set-default` — keep issue/PR operations there.
