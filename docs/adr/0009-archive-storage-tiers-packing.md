# Archive storage: tiers, packed objects, sidx/mfra index, configurable granularity

**Status:** accepted — realizes ARC-1/ARC-2; refines PKG-11 and `docs/system-architecture.md`
§5/§5.1

The `SegmentStore` (ARC-1) needs concrete tiers and a packed-object shared-archive layout that
avoids the per-segment **deletion** bottleneck (system architecture §5: at ~50 channels, naive
1-object-per-segment is ~325 creates **+ 325 deletes/s forever**, and the deletes are what bite —
lifecycle lag, tombstones, metadata churn, writer-side unlink/fsync storms).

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
  **crash-loss window**: a pack's content is only durable in the shared store once the pack is
  flushed, so a long pack risks losing that much on a node failure before flush. **Audio must not
  use a long (e.g. 1 h) pack** — the loss window is too large despite audio being tiny in bytes.
- Mitigations that bound the window: multipart/part-wise upload of a filling pack, and — in **HA** —
  the follower's failover backfill (HA-6) re-supplies an un-flushed pack lost to node failure.
  **Single-node has no such backstop**, so there pack granularity *is* the loss window.
- Defaults modest (order of minutes per class), tunable, revisited by a MinIO/S3 prototype.

## TAMS

- **Retrieval / interop tier only** — a write-side adapter at pack granularity + a read-side facade
  behind the ARC-1 seam (TAMS-speaking production tooling interoperates). **Never the delivery
  window** (system architecture §5.1: per-segment metadata writes, presigned-URL lookups,
  reference-tracking deletes, no LL).

## Consequences

- PKG-11 (`sidx`) extends to the pack index (`sidx`/`mfra` in built segments/packs).
- The **crash-loss window** is a first-class input to pack-granularity config (durability vs object
  count), with HA follower-backfill as the multi-node backstop.
- The packed store doubles as a DASH-on-demand / HLS-byterange source and a TAMS facade backend.

## Addendum (2026-10-30): the spill pack's `mfra`, as built

**Status:** accepted. The local spill tier's packs (`internal/store/spill.go`, `mfra.go`) are the
first packs built, and they carry half of the index this ADR asks for.

**What a committed pack is.** The segments, as served; then the tier's own segment index and its
commit footer, inside one `free` box; then an `mfra` as the last box in the file, closed by its
`mfro`. The whole pack is a run of MP4 boxes, and a reader that knows MP4 and nothing of this tier
finds the `mfra` from the file's last four bytes (ISO/IEC 14496-12 8.8.9 to 8.8.11). Packs committed
before this, whose footer is last in the file, still read.

**What the `mfra` lists.** The first sync sample of each track fragment (14496-12 A.11), with
`moof_offset` counted from the pack's first byte. For audio that is every chunk; for video it is the
chunks that open on an IDR, so each segment's first. A video chunk that opens on anything else is
found by walking `moof` and `mdat` headers forward from the entry before it.

**Decided against:**

- **An entry for every `moof`.** 8.8.10 defines a `tfra` entry as a sync sample. Listing a chunk that
  opens on a P-frame tells a reader that decoding can start there.
- **A `sidx`.** It has to come before the fragments it indexes, and those were served live before the
  pack existed. Adding one when the pack commits changes bytes a client already has, and a position
  regenerated from the timeline is no longer the one served (ARC-3).
- **Chunk lengths in the tier's own index.** Exact for every track, but readable only by this tier.
- **The init ahead of each pack.** An init can change version inside a Configuration (TIME-6), so one
  pack can span two, and the spill tier never receives inits. A reader that writes an init ahead of a
  pack adds that init's length to every `moof_offset`.

**What stays bespoke.** The segment index and the footer. `Get` needs grid position → byte range,
and no standard box carries a grid position. The footer is also the commit record (the `mfro`, last,
is how a reader finds it). So "no bespoke footer format" above is not met; the footer is wrapped in
a `free` box so that it is at least a well-formed one.
