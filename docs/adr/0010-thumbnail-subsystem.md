# Thumbnail subsystem: tiled JPEG image track, pluggable generator, archived

**Status:** accepted — expands PKG-12 / MON-4; refines ARC, OPS-2

The monitor view and trickplay both need low-resolution preview images. Extracting IDR frames — or an
I-frame playlist — is **not** enough: a scrub-bar needs small **JPEG tiles**.

## Decision

- **A derived image track.** open-origin generates low-res JPEG thumbnails by decoding **one video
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

## Addendum (2026-10-14): mechanism 1 as built — epic #477's O1–O8, and the ARC-2 exception

**Status:** accepted. Records what epic #477 decided for PKG-12 mechanism 1 and where the build is
narrower than the decision above; supersedes nothing above.

| # | Decided | Instead of |
|---|---|---|
| O1 | The image track is a second derived kind in `internal/iframe`: its parent's name plus `-thumbs`, answered by the same function as the I-frame suffix, so `pkg/api` does not change | a marker field on the track, which a frozen `pkg/api` cannot take, and a second "is this derived" answer that drifts from the first |
| O2 | The cadence is k = max(1, round(10 s / d)) grid positions a tile, and a tile is the first picture of its first position: 5 at 2 s, 3 at 3.2 s, 2 at 6 s (user, 2026-09-30) | an exact 10 s, which a grid that does not divide it cannot place on a segment's first sample (PKG-6) |
| O3 | A hand-written box filter scales the tile | `golang.org/x/image`, a dependency for a 1/3 to 1/12 downscale that needs nothing better |
| O4 | A tile is 320 px wide, its height from the cropped SPS's aspect rounded to even; three tiles make a 3×1 sheet | a configurable grid: the layout is fixed, and a renderer derives it from the parameter sets and the grid |
| O5 | One field, `thumbnails: *false \| bool` per channel | a cadence and grid in the config, which a fixed layout has no use for |
| O6 | Admission prices a channel with thumbnails at one unit (measured by #485 and settled by the note below) | no term, as the preview has: tiles are a standing per-channel demand on the shared permit, not a viewer's |
| O7 | The image track's watermark is the grid position of its newest complete sheet's last tile, which is also the sheet's store key; the URL's number is the sheet's | a sheet-numbered watermark, which every reader of `PackagedThrough` would have to convert |
| O8 | Tiles, and `/preview.jpg` with them, come from the video track with the smallest coded picture, read off the Configuration's SPS, ties by declaration order (user, 2026-09-30) | a bandwidth hint, which the operator edits and which would make two nodes' answers differ (HA-4) |

**Narrower than the decision above.** The cadence and grid are fixed, not configurable. There is no
`ThumbnailGenerator` seam and no avcodec subprocess: the tiles are decoded by `internal/preview`'s
in-process hi264/hi265 decoder, behind the one permit `/preview.jpg` takes (MON-4). So AV1 is not
refused and not served: a Configuration that opens with no AVC or HEVC video track opens no image
track, says so once, and the channel stays `LIVE` (user, 2026-10-13, on #480). The sheets are made
by the node that runs the channel, in its sink.

**The ARC-2 exception.** ARC-2 keeps filler out of the archive because the slate regenerates it on
read. A sheet cannot be regenerated on read: it mixes live and slate tiles, and each slate tile is
decoded from that position's own slate IDR, whose burned-in clock changes every segment. So the
image track is **never marked filler**, and a sheet holding slate tiles is stored and spilled like
any sheet (user, 2026-10-13, on #481). This is the "archived, not regenerated" call
above, applied to the one case where the two rules meet.

**O6, settled (2026-10-14, user, on #485).** The weight stays 1, following the input-term precedent,
though #485 measured a thumbnails channel at 0.465 of a UDP channel's memory (0.279 of its CPU) and
1 unit is about 1/14 of a reference channel: the term under-prices a thumbnails channel's RSS about
6.5 times, and a node of thumbnail channels is memory-bound before `maxUnits` says so. The runbook's
section 9 states the consequence and `internal/hub/cost.go` the constant. A weight that follows the
measurement was the alternative and was not taken.

**DASH lists a sheet when HLS does (2026-10-14, lead-auto-accepted, on #998).** A sheet is listed in
both renderings once its last tile is complete, up to (k−1)·d before its span ends, and dash.js
4.7.4 answers no thumbnail for that sheet's span until the span ends. Listing a sheet in DASH only
once its span ends was the alternative and was not taken: it would delay every DASH sheet by
(k−1)·d, and so widen #992's accepted limit (a Period's image set is left out until its first sheet
is listed, and dash.js that reads the Period before then shows none until a reload), and it would split the one watermark both renderings list at (O7). The user guide's
"Scrub-bar thumbnails" states the limit.

**O4, the tile follows the display aspect (2026-10-19, user, on #1160).** A tile's height comes from
the cropped picture's display aspect, its width times the sample aspect ratio the SPS's VUI declares
(`aspect_ratio_idc` or the Extended_SAR pair; unspecified is 1:1), and not from the pixel grid
alone, because a player draws the tile at the advertised `RESOLUTION` or `@width`×`@height`. PAL
720×576 at 16:11 and NTSC 720×480 at 40:33 are 320×176 tiles, not 320×256 and 320×214; 1440×1080
at 4:3 is 320×180, not 320×240. A square-sampled source is unchanged. `paramsets.SampleAspectRatio`
reads it and `preview.TileSize` takes it, so the stage and both renderers still call one function
on one SPS. A tile is still never upscaled (PRD F10): its width is the least of 320, the coded width
and the display width, and its height follows the display aspect at that width, so 240×180 at 4:3
is 240×135 (2026-10-19, lead-auto-accepted, on #1160). A change of SAR alone is absorbed, since
`initFieldsOf` has no SAR field, so the tiles and both manifests keep the first SAR until the next
Configuration.

**Where the build departs from the sentences above, and where it is written.** A sheet is written
once its last tile is decoded, ahead of that position's packaging; `manifest.mpd`'s steady-state
flat template offers sheets by the clock, not by the watermark, so it is not bounded by it as
`timeline.mpd` is; a blank tile is black, not the slate's background; and a resume whose volume lacks
a sheet records a `SegmentsMissing` row for the image track, which the I-frame track's derived-track rule in
PKG-12 did not expect. These are behaviour and not decisions: the user guide's "Scrub-bar thumbnails"
(section 5) states each.
