# Multi-node HA is a goal: leader/follower archive with content-fingerprint alignment

**Status:** accepted — reverses the single-node non-goal; extends ADR-0002

Multi-node high availability was originally an explicit **non-goal** (Vision & Scope), with
byte-identical cross-node output kept only as a documented *affordance*. It is now a **goal** the
product is to deliver. It is not built yet.

## Decision

- **Topology = leader/follower.** All nodes package the same contribution and serve live behind the
  CDN (active/active for *availability*). Exactly one node — the **leader** — writes through to the
  shared archive. **Followers** stay byte-aligned to the leader and are hot standbys.
- **Leader publishes, followers adopt.** The leader establishes the per-channel, **per-interval**
  Timing lock (framerate, grid anchor, audio anchor + audio→segment mapping + displacements) and
  publishes it — with a rolling content fingerprint — as an O(1)-row beacon in the shared DB.
  **Followers adopt the lock verbatim** rather than deriving it independently (independent estimation
  of framerate / audio phase is a divergence risk). The **content fingerprint is verification**: a
  follower confirms its received content matches the lock it adopted. With adoption + deterministic
  coalescing + deterministic IVs (DRM-9), every node's output is byte-identical **by construction** —
  no ±1 straddle. CMAF-Ingest channels inherit the lock from the encoder and skip publication.
- **Leader election = Postgres lease + fencing token.** Acquire an expired lease by atomic CAS;
  carry a monotonic `term` fencing token on every archive write; the archive **rejects writes with a
  stale term.** Bare advisory locks are insufficient — they do not fence a partitioned ex-leader.
- **Failover backfill.** A follower buffers ≥ the maximum failover window so that on promotion it
  **backfills the archive gap** produced between leader death and its own promotion.
- **Byte-identical output across nodes is now a P0 correctness property**, gated by CI + soak (two
  nodes, same input, media-box byte-diff with frozen time — extends PKG-15).
- **Rejected:** full active/active *dual-writer* archive. Leader/follower with a pre-aligned hot
  standby gives the same availability with far less concurrency risk; dual-write buys nothing here.

## Consequences

- Vision & Scope's single-node non-goal is reversed. The shared DB + object store become **required**
  for HA deployments; single-node still runs standalone with local backends and the ADR-0002
  standalone semantics.
- Determinism hardens to P0: deterministic chunk→segment coalescing; DRM-9 deterministic IVs → P0;
  **coordinated key rotation** — both nodes rotate at the same grid-aligned key-period boundary,
  driven by the shared key-period history (DRM-13), or output diverges.
- **Coordination substrate = the configured Postgres.** HA is *gated on Postgres being configured*;
  without it open-origin runs standalone (ADR-0002 semantics). Postgres's own availability is the
  operator's responsibility, documented as a deployment requirement (cf. MON-8 TLS modes). The leader
  writes while it holds a valid lease and **self-fences when the lease TTL expires without renewal**,
  so a Postgres blip shorter than the remaining lease is a non-event; failover time ≈ lease TTL
  (default ~10–15 s, tunable). During failover only *archive writes* pause and are backfilled by the
  new leader — **live serving has zero failover gap** (all nodes serve live). Fencing makes a spurious
  handoff safe.
- A new requirements family (HA / cluster: election, fencing, alignment, backfill, failover
  semantics) and a roadmap slot are needed.
- The content fingerprint doubles as a conformance / monitoring signal (MON).
