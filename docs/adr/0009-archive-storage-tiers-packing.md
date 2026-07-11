# Archive storage: tiers, packed objects, sidx/mfra index, configurable granularity

**Status:** accepted — realizes ARC-1/ARC-2; refines PKG-11; sys-arch §5/§5.1

The `SegmentStore` (ARC-1) needs concrete tiers and a packed-object shared-archive layout that avoids
the per-segment **deletion** bottleneck (§5: at ~50 channels, naive 1-object-per-segment is ~325
creates **+ 325 deletes/s forever**, and the deletes are what bite — lifecycle lag, tombstones,
metadata churn, writer-side unlink/fsync storms).

## Tiers (behind the one SegmentStore API)

- **RAM ring** — LL tail + last minutes (always).
- **Node ring-files** — preallocated circular NVMe files, wrap-aware offset index → **zero namespace
  ops**; single-node/appliance and the packager's local spill.
- **Packed objects** — the **shared-archive tier for HA/multi-node** (ring-files are node-local, so a
  *shared* archive must be object storage): concatenate a track's segments into one object per pack;
  eviction **drops whole packs** (ARC-2); reads compute `segment → (pack, byte-range)` from the grid +
  the pack index. No per-segment objects.
- **Asset store** — permanent harvested/recorded copies.

Single-node runs RAM + ring-files; HA/multi-node adds the shared packed-object tier.

## Pack layout & index

- A pack is a **self-describing indexed fMP4**: the built segments carry **`sidx` / `mfra`**, so
  "unpackaging" (extracting a segment/fragment by byte-range) uses **standard MP4 boxes** — no bespoke
  footer format. A pack is therefore directly usable as a DASH-on-demand / HLS-byterange source and by
  the TAMS facade.
- The **origin shim** maps live-window DASH `$Number$` → `(pack, byte-range)` from the grid + `sidx`;
  HLS uses `EXT-X-BYTERANGE` natively.

## Pack granularity — configurable per track class

- **Video, audio, and subtitles each have an independently configurable pack granularity.**
- The choice trades **object count** (fewer/larger packs = less namespace churn) against the
  **crash-loss window**: a pack's content is only durable in the shared store once the pack is flushed,
  so a long pack risks losing that much on a node failure before flush. **Audio must not use a long
  (e.g. 1 h) pack** — the loss window is too large despite audio being tiny in bytes.
- Mitigations that bound the window: multipart/part-wise upload of a filling pack, and — in **HA** —
  the follower's failover backfill (HA-6) re-supplies an un-flushed pack lost to node failure.
  **Single-node has no such backstop**, so there pack granularity *is* the loss window.
- Defaults modest (order of minutes per class), tunable, revisited by a MinIO/S3 prototype.

## TAMS

- **Retrieval / interop tier only** — a write-side adapter at pack granularity + a read-side facade
  behind the ARC-1 seam (TAMS-speaking production tooling interoperates). **Never the delivery
  window** (§5.1: per-segment metadata writes, presigned-URL lookups, reference-tracking deletes, no
  LL).

## Consequences

- PKG-11 (`sidx`) extends to the pack index (`sidx`/`mfra` in built segments/packs).
- The **crash-loss window** is a first-class input to pack-granularity config (durability vs object
  count), with HA follower-backfill as the multi-node backstop.
- The packed store doubles as a DASH-on-demand / HLS-byterange source and a TAMS facade backend.
