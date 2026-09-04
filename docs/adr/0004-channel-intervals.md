# Channel configurations and intervals: per-configuration grid, monotonic IDs

**Status:** accepted — extends ADR-0002/0003; reshapes TIME-1

A channel is not homogeneous over time. Framerate, GOP/segment duration, the track set (renditions,
audio languages, subtitle tracks), and codec configuration can all change — at EVENT boundaries, on
announced format adoption, or on unannounced discontinuities — and the channel can lose input or the
encoder can restart. A single global grid from epoch (TIME-1) cannot express a varying segment
duration, and a single init cannot express a track-set or codec change.

## Decision

Two identities, cleanly separated:

- **Configuration** (`configID`, monotonic per channel): the *packaging identity* of the channel —
  `{framerate, GOP/segment duration d, track set, codec, init}` and the **grid** those imply. The
  `configID` is the versioned storage namespace `channel/{configID}/{track}/$Number$`, subsuming
  TIME-6's `v{n}`. A **new configuration** begins on any change that cannot be absorbed inband:
  framerate/`d` change, a **track added or removed**, or an init-requiring codec/parameter change
  (avc3/hev1 *inband* paramset changes stay within the configuration — PKG-1). Announced → format
  adoption (TIME-6); unannounced → discontinuity (DEMUX-10).
- **Interval** (`intervalID`, monotonic per channel): a maximal span under one configuration held
  together by a **single valid timing anchor** (the PTS→grid map). A new interval begins when the
  anchor breaks — a **timestamp discontinuity such as an encoder restart** (DEMUX-10), *even though
  the configuration is unchanged* — or when the configuration itself changes. An interval carries its
  anchor and is timeline metadata; it is **not** part of the storage key.

**The grid is per-configuration.** `availabilityStartTime` stays immutable (the channel epoch), but
each configuration has its own `d`/framerate and a **continuous** segment numbering — continuous
*across* the filler between same-config intervals. A configuration change starts a new grid; within a
configuration the grid never breaks.

**Filler spans** are dead air during an input outage — a span flagged `real=false`, **orthogonal to
interval boundaries**: it falls *within* an interval if the encoder stayed alive through the gap
(timestamps continuous → anchor still valid), or *between* two intervals if the encoder restarted
(timestamp discontinuity → new anchor → new interval).
- **Live:** filled with slate (hi264/hi265/hiav1 + silent AAC, matching the configuration's parameter sets —
  GEN-1/3/5) as ordinary segments on the continuous grid → the live player sees an unbroken timeline.
- **VOD / time-shift harvest — filler policy (per asset, default gapless):** **gapless** (filler
  removed, real spans back-to-back, a configuration change → a Period); **collapsed marker** (each
  filler span → one short "data missing" slate segment via hi264/hi265/hiav1 text overlay); or **as-run**
  (full-length slate / air-times preserved). All three are pure harvest-time choices over the same
  archive (real content) + timeline (filler spans) + deterministic slate generator — no media rewrite.
- **Not archived — regenerated on demand:** filler is a deterministic function of the Configuration
  (byte-identical slate), so the archive stores **only real content**. The live edge serves filler
  from its ring; catch-up/DVR views **regenerate** it from the timeline's filler span + config; harvest
  omits it. The timeline is the recipe; slate bytes are never stored.
- A **sub-segment glitch** (a few missing frames) is concealed within the segment (GEN-8), not a span.

**No overlap — monotonic numbering per configuration.** Segment numbers within a `{configID, track}`
namespace are **strictly increasing across intervals and filler**. A resuming interval starts at
`max(wall-clock-snapped position, last_written + 1)`; because the anchor is wall-clock-based
(ADR-0002) the resumed content is naturally placed *after* the outage, and the store **rejects any
write to a segment number ≤ the highest already written** in that namespace — so a re-anchored
interval can never clobber the previous one (this complements the HA fencing token of ADR-0003, which
prevents cross-*node* collision; this prevents cross-*interval* collision on one node). If a restart's
natural position would fall at or before `last_written`, it is pushed forward (a sub-second shift)
rather than overlapping.

**The timeline table** stores configurations `{configID, framerate, d, track set, per-track init
refs}`, intervals `{intervalID, configID, start, stop|null, anchor}`, and filler spans `{configID,
start, stop, real=false}` — a few rows per channel per day, never per-segment. The universal address
becomes wall-clock → (configID, segment) via a lookup.

**Views** render each configuration as a DASH Period (own SegmentTemplate + init) and an HLS
discontinuity + new `EXT-X-MAP`; same-config filler needs no discontinuity in live. Single-period
simplicity holds *within* a configuration.

**HA:** the leader opens configurations and intervals, assigns their IDs, and publishes them (with the
Timing lock) to the timeline; followers adopt. Deterministic across nodes (extends ADR-0003).

**EVENT / EPG-programme** is a semantic overlay — usually aligned to configuration/interval boundaries
but a separate concept (an event may span several intervals or configurations).

## Consequences

- TIME-1 reworded: the grid is per-configuration; the global-from-epoch formula holds only *within* a
  configuration. TIME-6's `v{n}` is unified into `configID`.
- TIME-8/DEMUX-10: a timestamp discontinuity (encoder restart) forces a re-anchor **and** a new
  interval even when the configuration is unchanged.
- OUT-7/ARC-1: the segment store enforces strictly-monotonic segment numbers per `{configID, track}`
  (rejects `≤ last_written`) as a structural no-overlap guarantee.
- Storage key = `channel/{configID}/{track}/$Number$`; init dedups per configuration.
- `MediaUnit`/segments are tagged with `configID` + `intervalID` + real/filler; configurations,
  intervals, and filler spans are `TimelineEvent`s (ARC-3); harvest elides filler (ARC-2).
- Retrieval/VOD spanning multiple configurations → multi-period asset; a single-config event →
  single-period asset with dead air removed.
- **Cross-protocol limit (ADR-0006):** a Configuration change that keeps the track set is expressible
  in both HLS (`EXT-X-DISCONTINUITY`) and DASH (Period). HLS requires a **constant rendition set**;
  track/ladder variation across configurations is absorbed by a **stable superset with slot-filling** —
  empty subtitle track, copied audio, and **next-lower-bitrate aliasing** for a missing video
  rendition. DASH multi-period expresses the true set per Period; dual channels declare the superset
  up front.
