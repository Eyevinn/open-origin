# Deployment topology: node roles, co-location boundary, channel sharding

**Status:** accepted — concretizes ADR-0001 (Architecture B) and ADR-0003 (HA)

Architecture B's planes map to a concrete, scalable node topology.

## Decision

- **Node roles — one binary, roles selected by config:** `packager` | `view` | `worker`, or
  **all-in-one** (single-node). NFR-7's single static binary; a node runs the roles it's assigned.
  (Trimmed per-role binaries are only a build-tag optimization, not a different architecture.)
- **Packager role — the co-located real-time pipeline:** ingest → demux → **render** (condition to
  Conditioned CMAF segments) → **encrypt-on-write** → RAM ring → write-through. These scale
  **together, per channel** and are **not** split into separate services (splitting adds latency and
  drifts to the rejected mezzanine/JIT model). HA = leader/follower **per channel** (ADR-0003).
- **View role — stateless serving:** *manifest* rendering (ARC-4) + segment serving (hot tail from a
  packager, warm from the archive via the origin shim) + **transcryption at delivery** (DRM-12).
  Stateless → **scale horizontally by request load, behind the CDN.**
- **Worker role — async:** harvester, asset conditioner, retranscode, FAST scheduler; scale by job
  load.
- **Shared infra (external):** object store (packed archive) + Postgres (timeline / catalog / config /
  lease) + CDN.
- **Scaling by channel count = more packager nodes.** Channels are **sharded / placed across packager
  nodes** (each node hosts a subset); a channel's leader and follower(s) live on **different** nodes
  for HA. Placement is config-driven (or an orchestrator); the per-channel lease (ADR-0003) makes
  leadership independent of placement.
- **Two encryption planes** scale with their roles: **encrypt-on-write** (packager, ADR-0005) vs
  **transcryption** (view, DRM-12).

## Consequences

- NFR-2 (scale) extends from "≥ tens of channels per node" to **multi-node channel sharding**; NFR-7's
  single binary runs any role set.
- HA gains **channel placement across nodes** (new requirement).
- Single-node = all roles + local backends (the ADR-0001 A profile); no external infra required.
- The roles are exactly the plane split of `docs/system-architecture.md` §3 and §4.B; nothing new is
  invented, it is made a deployment contract.
