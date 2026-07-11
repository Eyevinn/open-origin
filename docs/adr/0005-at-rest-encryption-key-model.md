# At-rest encryption: optional, stable per-channel key, rotation as an interval boundary

**Status:** accepted — extends ADR-0004; reconciles DRM-1/4/6/9/10/13

The archive **may** store Conditioned CMAF encrypted at rest (encrypt-on-write, Common Encryption).
Delivery DRM (client-facing cenc/cbcs) is a *separate* concern applied at delivery — via transcryption
when the archive is encrypted. Open questions were: is at-rest encryption mandatory, does the at-rest
key rotate, and where is the key kept.

## Decision

- **At-rest encryption is OPTIONAL** (per channel / deployment). Disabled → the archive stores **clear**
  Conditioned CMAF and any client-facing DRM is applied at delivery. Enabled → segments are encrypted
  on write under Common Encryption.
- **Two distinct key classes:**
  - **At-rest key** — an *infrastructure* key encrypting the archive. Per-channel, normally stable. It
    **must be persistent and retrievable** (to read the archive later), so it is **not** memory-only.
    **Stored in the PostgreSQL database as a first step; a secrets vault (e.g. OpenBao) is a planned
    second step.** This is a deliberate, documented relaxation of DRM-10 **for this key class only**.
  - **Delivery keys** — client-facing DRM keys (Widevine / PlayReady / FairPlay / Clear Key) via
    CPIX/SPEKE. These stay **DRM-10-strict**: memory-only, never persisted, fail-closed, zeroized on
    teardown. DRM-13's "the timeline stores KIDs and ranges, never keys" applies to *these*.
- **The at-rest key is never delivered.** Content is never served encrypted under the storage key:
  delivery is always either **clear** or **re-encrypted with a delivery key** obtained from the
  external DRM/license server (SPEKE/CPIX). The storage key stays server-internal — which is precisely
  why Postgres-first storage is acceptable. **Exception:** if a deployment sources the storage key
  *from the DRM server* (the storage key is itself DRM-managed), Postgres is insufficient and a secure
  vault (OpenBao) is required.
- **The at-rest key normally does NOT rotate.** Its exposure surface is small — server-side, never
  client-facing (clients get transcrypted content under delivery keys). Time-based rotation belongs to
  the delivery keys (DRM-6). **Stable at rest, rotate at delivery.**
- **Rotating the at-rest key, when desired, starts a new interval** beginning where the previous ends
  (contiguous, no filler). So the at-rest key is a **per-interval** property: normally all intervals of
  a channel share one key; a change is a new interval with a new KID. The per-interval KID recorded in
  the timeline **is** the at-rest key-period history.
- **The KID is not part of the Configuration.** The Configuration owns the *clear* init structure;
  encryption boxes (`tenc` default_KID, `pssh`) are stamped **per interval**. A key change is therefore
  a **new interval, not a new configuration** — `configID`/namespace and grid are unchanged.
- **HA coupling.** The leader decides a key change, opens the new interval with the new KID, and records
  `{intervalID, KID, grid range}` in the Postgres timeline; followers adopt and obtain the key **by KID**
  (from Postgres now, the vault later).

## Consequences

- At-rest encryption off → clear archive → no transcryption on read; delivery DRM (if any) is applied
  fresh at delivery.
- At-rest key in Postgres (step 1) is weaker isolation than a vault; documented, with **OpenBao** as the
  upgrade path. Database access must be controlled accordingly.
- **DRM-10 "keys never persisted" applies to delivery keys**; the at-rest infrastructure key is
  explicitly exempt (persisted in Postgres/vault).
- IV derivation `{KID, configID, $Number$}` stays deterministic and byte-identical across nodes — only
  relevant when at-rest encryption is enabled.
- Requires the init-assembly split (clear template + per-interval encryption boxes) when at-rest
  encryption is enabled.
