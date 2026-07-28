# Thumbnail subsystem: tiled JPEG image track, pluggable generator, archived

**Status:** accepted — expands PKG-12 / MON-4; refines ARC, OPS-2

The monitor view and trickplay both need low-resolution preview images. Extracting IDR frames — or an
I-frame playlist — is **not** enough: a scrub-bar needs small **JPEG tiles**.

## Decision

- **A derived image track.** fluxpackr generates low-res JPEG thumbnails by decoding **one video
  variant's IDRs at a configurable cadence** (default ~10 s), scaled down, and **tiled** into one image
  per configurable grid (to avoid a flood of tiny files). Published as a **DASH-IF tiled-thumbnail**
  AdaptationSet (`EssentialProperty …thumbnail_tile`, `NxM`) and an **HLS image playlist**
  (`EXT-X-IMAGE-STREAM-INF`), extensible to other tiled formats. It is a track type alongside
  video/audio/subtitle.
- **Distinct from I-frame trick-play.** `EXT-X-I-FRAME-STREAM-INF` (and DASH equivalents) give
  I-frame-rate *video* scrubbing but no preview images; the JPEG tiles are the scrub-bar previews.
  PKG-12 covers both, separately.
- **Two consumers, one generator:** the monitor view serves the *latest* thumbnail (MON-4
  `/preview.jpg`); trickplay serves the *tiled track* over the window / VOD.
- **Pluggable generator (`ThumbnailGenerator`):** **hi264/hi265 in-process** (pure-Go intra-decode +
  scale; AVC/HEVC) is the default; an **external avcodec subprocess** is optional for efficiency and
  codec generality (AV1/VP9/…), **supervised** (OPS-2) under the MON-4 hardened-decode budget. Same
  seam pattern as `Transcoder` / `OCREngine`. **For AV1 the subprocess is not optional but required**
  (ADR-0014): hiav1 is generator-only — decoding is explicitly out of its scope — so there is no
  in-process AV1 path. An AV1 channel with thumbnails enabled therefore carries a subprocess
  dependency, priced in admission control (OPS-1), and **thumbnails degrade while the channel does
  not** when it is unavailable.
- **Archived, not regenerated — the opposite call to filler.** Thumbnails are *expensive* to
  regenerate (decode archived, possibly encrypted, video) but *tiny* to store, so the thumbnail image
  track is **archived/packed like any track**; catch-up/VOD trickplay reads it directly.
  Regenerate-on-demand is a fallback only.
- **Leader-generated, not byte-identical.** Thumbnails are auxiliary; the leader (single archive
  writer) generates them, and nodes need not produce byte-identical tiles (a ≤1-tile failover diff is
  invisible) — which sidesteps cross-node avcodec-version determinism.
- **Hardened like MON-4:** attacker-controlled bitstream, hard CPU/time/memory budget, panic boundary,
  skip-on-error, bounded concurrency.

## Consequences

- PKG-12 becomes first-class **tiled-JPEG thumbnails** (DASH-IF + HLS image playlist), *distinct* from
  I-frame playlists; MON-4 shares the same generator.
- A new **`ThumbnailGenerator`** pluggable interface (hi264/hi265 default; avcodec subprocess optional,
  supervised — and mandatory for AV1, ADR-0014).
- The thumbnail image track is a companion derived track, archived/packed (ARC) and present as a
  constant rendition (so it's part of the HLS rendition superset).
- Generation is a leader / single-writer activity; it is **not** on the byte-identity release gate.
