# Configuration management: CUE-validated, templated, transactional

**Status:** accepted — refines MON-7 / MON-9 / OPS-5 / MON-3

**Terminology (collision guard).** This ADR concerns the **operator-authored config plane** — channel
setup, global settings, DRM/ad settings, templates, node/cluster config. It is **not** the media
**Configuration** / `configID` of ADR-0004 (packaging identity). To keep them apart:
`configID` / "Configuration" = **media packaging** (always written with `configID` when ambiguous);
"**ChannelConfig**" (per-channel operator doc) / "**config plane**" (the whole surface) = the
operator-authored declarative config.

## Decision

- **CUE (cuelang) is the schema + validation layer for the entire config surface** — global, per-channel
  **Channel configs**, DRM, ad, and node/cluster config (the MON-7 hierarchy), not just channels. The
  cuelang **Go evaluator is embedded**, so *every* config change is **validated at apply time** (types,
  constraints, defaults, cross-field rules). CUE is Apache-2.0 (NFR-9).
- **Templates are CUE definitions.** A Channel config = a base **template unified with per-channel
  overrides**; templates are themselves versioned config objects. Reuse + per-channel deltas, validated
  together.
- **All configuration updates are transactional:** stage → CUE-validate the *full resulting* config →
  **commit atomically or roll back**. A rejected change leaves the running config untouched (OPS-5: a
  typo can't take down running channels); an accepted change **hot-reloads atomically per channel**
  (MON-9). This resolves OPS-5's declarative-vs-imperative tension: **the CUE-validated document is the
  single source of truth**, and UI / Control-API edits are transactions against it.
- **Source of truth / store:** file-backed for single-node; for HA the config lives in **Postgres**
  (shared; every node reads + hot-reloads; the DB transaction *is* the config transaction) — the same
  substrate as the timeline and leader-lease. This is essential when **multiple nodes serve the same
  channel** (leader/follower): they must all read the *identical* ChannelConfig, so a shared,
  transactional Postgres config is the natural fit.
- **UI (MON-3, behind auth MON-10)** edits templates and Channel configs, emitting transactional
  CUE-validated updates via the Control API. Secrets stay referenced indirectly (OPS-5 / DRM-8), never
  inline.

## Consequences

- MON-7 upgrades from "JSON file + precedence" to a **CUE-schema'd, typed, defaulted** config;
  precedence (built-in < file/DB < flag) still applies, expressed in CUE.
- MON-9 hot reload becomes a transactional CUE-validated commit; OPS-5's source-of-truth reconciliation
  is resolved (declarative CUE document + transactional mutations). **Realised in M3** by the
  `m3-node-at-scale` epic (#142, #143, #144): five mutating `/api/config` routes and the operator
  page's two forms are one transaction in `internal/monitor/transaction.go`, each requiring
  `If-Match` against the `ETag` of `GET /api/config`, each staging and validating the whole resulting
  document before anything reaches the disk or a running channel, and each answering with the
  per-channel plan — which channels restart, which update, which were not touched. The scope realised
  is the **single-node, file-backed** half: the writable source is one document in the precedence
  chain, and a node whose configuration comes from a read-only source refuses the write by naming
  which source it came from. Postgres stays where this ADR puts it, at Milestone HA.
- New dependency: **cuelang.org/go** (Apache-2.0), embedded for apply-time validation.
- HA: config in Postgres, transactional and shared — followers pick up committed config like the
  timeline.
