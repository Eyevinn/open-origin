# AV1 support: `av01` packaging, inband sequence headers, hiav1 slate

**Status:** accepted — extends PKG-1/PKG-7/PKG-12/PKG-13, DEMUX-2/3/9/13, DRM-2, GEN-1/2/5/6 (adds
GEN-9), MON-4, NFR-9/10; refines ADR-0004, amends ADR-0010

> **Note, 2026-09-09 — not built in M3.** This ADR records the decision as it was taken and is not
> edited to match the present. What the present is: `Eyevinn/hiav1` was re-verified unpublished on
> 2026-09-09 (proxy 404 and `git ls-remote` "Repository not found", against a hi265 control that
> resolved), so AV1 slate (GEN-9) was deferred past M3, and the ffmpeg-subprocess fallback this ADR
> leans on for the AV1 gaps — TRANS-2, with OPS-2's supervisor — was deferred with it. An AV1
> channel is therefore detected, named and alarmed, and filled by no path. The decision, its
> reasoning and the probes are in `docs/internal/reuse-risks.md` R-2; the epic that would have
> carried it is recorded in `docs/internal/archive/m3-codecs-hdr-verification.md`.
>
> **Note, 2026-10-14 — thumbnails for AV1, as built.** Gap 2 below and "ADR-0010 is amended" under
> Consequences describe an avcodec subprocess that was not built. Epic #477 decoded tiles in
> process, for AVC and HEVC only, and AV1 is neither refused at load nor served: a Configuration
> with no AVC or HEVC video track opens no image track, says so once, and the channel stays `LIVE`
> (user, 2026-10-13, on #480). The record is ADR-0010's 2026-10-14 addendum, "Narrower than the
> decision above".

AV1 already appeared in the requirements as an *ingest* codec (ING-5 eRTMP multitrack) and as an HDR
correctness path (DEMUX-13), but there was no decision on packaging it, and no AV1 counterpart to the
hi264/hi265 slate generators — so ING-5's own rule ("never advertise an ingest codec open-origin cannot
carry into a CMAF track") was unmet for AV1.

Two things changed that. **mp4ff** now ships a complete pure-Go `av1` package — the `av01`/`av1C`
carriage and AV1 encryption protect-ranges in **v0.54.0**, then **metadata OBUs (HDR CLL/MDCV,
timecode) and CTA-608 captions in AV1** in **v0.55.0** (2026-07-27) — and
**`github.com/Eyevinn/hiav1`** now exists as the AV1 sister project to hi264/hi265. AV1 therefore
becomes a first-class codec on the same terms as AVC and HEVC — with three real gaps that this ADR
names rather than hides.

## Decision

- **AV1 is a first-class packaged video codec.** `av01` sample entry + `av1C` config record in the CMAF
  init; `av01.…` CODECS strings in both manifests. Verified pure-Go support in the mp4ff `av1` package:
  `av1.ParseSequenceHeader`, `av1.CodecConfRecFromSequenceHeader`, `av1.CodecString`,
  `TrakBox.SetAV1Descriptor`, `mp4/av1c.go`, and an `ivf` package. **This raises the mp4ff floor from
  v0.52.0 to v0.55.0** for the whole project (v0.54.0 for `av01`/`av1C` + protect-ranges, v0.55.0 for
  the metadata OBUs below).
- **Realistic ingest paths are eRTMP (ING-5) and CMAF-Ingest (ING-14)**, where AV1 already arrives as a
  signalled FourCC or as `av01` fMP4. **AV1-in-MPEG-2-TS is best-effort (P2)**: the AOM TS mapping
  (stream_type `0x06` + `AV01` registration descriptor) is rare in real contribution and its exact
  descriptor layout MUST be re-verified at coding time (NFR-8's point-in-time rule).
- **The sequence header OBU is AV1's parameter set** (DEMUX-3's analogue of SPS/PPS/VPS), tracked with
  `av1.ParseSequenceHeader` and feeding the `av1C`.
- **Inband sequence headers are AV1's `avc3`/`hev1` analogue.** There is no second FourCC: `av01` is the
  only sample entry, and AV1 temporal units normally repeat the sequence header before each key frame.
  So the PKG-1 codec-choice policy reads differently for AV1 — `av1C` is *always* present (out-of-band),
  while the inband repeat is what carries a stream through paramset variation. `av1C`'s **numeric**
  fields (profile, level, tier, bit depth, chroma subsampling/position) are the init-defining ones; a
  change in those is a **new Configuration** (ADR-0004). `configOBUs` differences alone are not.
- **Encrypted AV1 is covered.** mp4ff v0.54.0 has `GetAV1ProtectRanges(dec *av1.FrameHeaderDecoder,
  sample, scheme)` alongside the AVC/HEVC equivalents, so DRM-2's subsample/protect-range computation
  (OBU headers in clear, tile data encrypted) needs no new work — and DRM-12 transcryption inherits it.
- **Metadata OBUs are AV1's SEI analogue** — AV1 has no SEI, and mp4ff v0.55.0's `av1.MetadataOBU` +
  `MetadataType{HDRCLL, HDRMDCV, ITUTT35, Timecode, Scalability}` map three existing requirements onto
  AV1 without new parsers:
  - **DEMUX-13 / PKG-13 (HDR):** AV1 static HDR metadata rides as `MetadataTypeHDRCLL` /
    `MetadataTypeHDRMDCV` OBUs in the bitstream, feeding the same `colr`/`mdcv`/`clli` boxes and
    manifest signaling open-origin already emits for HEVC.
  - **DEMUX-9 / SUB-9 (captions):** `av1.CreateCTA608MetadataOBU` / `av1.ExtractCTA608` carry CTA-608
    in an ITU-T T.35 metadata OBU. The `cc_data()` payload is **identical** to the AVC/HEVC SEI one —
    only the envelope differs — so DEMUX-9's caption path extends to AV1 as an envelope switch, not a
    second decoder. (v0.55.0 also **renames** `sei.CEA608sei`/`ParseCEA608`/`ExtractCEA608sei` to
    `sei.CTA608*` — a breaking change that lands with this bump on the AVC/HEVC path too.)
  - **GEN-6 (monitoring timecode):** `MetadataTypeTimecode` is the Picture-Timing-SEI analogue for
    frame-accurate monitoring of generated frames. hiav1 lists timecode metadata OBUs as *planned*, but
    mp4ff can already build them, so open-origin can attach them to slate itself.
- **Slate/filler via hiav1, behind a new `SlateGenerator` seam.** With a third codec, the slate path
  stops being a pair of special cases: `SlateGenerator` joins `ThumbnailGenerator`/`Transcoder`/
  `OCREngine` in `pkg/api`, with `{hi264, hi265, hiav1}` in-process implementations selected by the
  active Configuration's codec, plus the ffmpeg-subprocess fallback (TRANS-2). hiav1 covers the GEN-1
  content set — SMPTE 75% bars, solid colours, grids, and **readable text/clock** ("No input HH:MM:SS")
  via an 8×8-granularity partition quadtree — reusing hi264's `pkg/yuv` glyphs, and is the **fastest**
  of the three generators (~0.8 ms vs ~9 ms hi264 / ~35 ms hi265 for a 1280×720 timecode frame),
  because its quadtree merges the uniform background instead of visiting every block.
- **Seamless switchover (GEN-4) works for AV1** via the inband sequence header: slate and live share one
  init as long as the `av1C` numeric fields match (profile 0, 8-bit, 4:2:0, same resolution), even
  though hiav1's own sequence header differs from the live encoder's in flags that `av1C` does not
  carry (CDEF/loop-restoration/superres off, `disable_cdf_update`). Each slate temporal unit carries its
  own sequence header, so it decodes under the shared init.

### The three gaps — and two further constraints

- **Gap 1 — no inter frames.** hiav1 codes only `KEY_FRAME`s; there is no `P_Skip` analogue to
  hi264's `AppendPSkipFrames`. An AV1 filler span is therefore **all key frames**, costing roughly
  **0.6 Mbit/s** at 720p50 (~1.5 kB/frame measured) against the ~tens-of-kbit/s an AVC IDR+P_Skip slate
  costs — a ~30× wire-cost difference on a stream nobody is watching. We **accept** this: it is bounded,
  it is cheap in absolute CDN terms, and the frames are *generated once per distinct clock second and
  repeated*, so the per-frame cost is container overhead, not encode time. The framerate cannot be
  lowered as a mitigation (the grid's framerate belongs to the Configuration, TIME-1). The correct fix
  is AV1's **`show_existing_frame`** (planned upstream in hiav1), which reduces a repeated frame to a
  few bytes; revisit GEN-9's cost note when it lands. Minor upside meanwhile: every AV1 slate frame is
  a key frame, so every filler segment is independently decodable.
- **Gap 2 — no decoder, so no in-process AV1 thumbnails.** hiav1 is generator-only by design (decoding
  is explicitly out of scope; output is verified against dav1d/aomdec/ffmpeg rather than a bundled
  decoder). It therefore does **not** back `ThumbnailGenerator` for AV1 — ADR-0010's **external avcodec
  subprocess** is the only AV1 path for PKG-12 tiles and the MON-4 `/preview.jpg`, supervised (OPS-2)
  under the MON-4 hardened-decode budget. Consequence: an AV1 channel *with thumbnails enabled* carries
  a subprocess dependency, priced in admission control (OPS-1); when the subprocess is unavailable,
  **thumbnails degrade and the channel does not** (OPS-2's graceful-degradation rule).
- **Gap 3 — 8-bit 4:2:0 only, so no HDR AV1 slate.** hiav1 signals colour primaries/transfer/range but
  is 8-bit only. A 10-bit PQ/HLG AV1 channel's `av1C` has `high_bitdepth=1`, so 8-bit slate **cannot
  share its init** — this is an init mismatch, not a cosmetic one. Policy: an HDR AV1 channel's filler
  comes from the **ffmpeg-subprocess slate backend** (TRANS-2 already lists slate fallback) or holds the
  last frame; hiav1 serves the 8-bit SDR AV1 case. DEMUX-13/PKG-13 HDR *carriage* for AV1 is
  unaffected and is now concretely supported (HDR CLL/MDCV metadata OBUs above) — the gap is
  **slate-only**, not a hole in the HDR path.
- **hiav1 is an unreleased dependency.** It has **no tagged release** (it builds against published
  mp4ff v0.54.0 and hi264 v0.10.0; open-origin's own v0.55.0 floor satisfies it). Pin it by
  pseudo-version and keep it behind `SlateGenerator` (NFR-10's wrap-volatile-APIs rule); the AV1 slate
  path stays **P2** until a tag exists. License is MIT, consistent with NFR-9.
- **Conformance oracles (PKG-15).** hiav1 output is byte-verified against dav1d, aomdec and ffmpeg. One
  caveat to carry: hiav1's size-padding uses `OBU_PADDING`, which is spec-conformant and accepted by
  dav1d/ffmpeg but **rejected by aomdec's front-end** — if open-origin ever pads slate to a target
  bitrate, dav1d/ffmpeg are the oracles for that path.

## Consequences

- **New GEN-9** (hiav1 AV1 slate/filler) beside GEN-1 (hi264) and GEN-2 (hi265); GEN-5's default-format
  synthesis gains an AV1 variant. A new **`SlateGenerator`** interface in `pkg/api` (NFR-11's
  interface-freeze discipline applies) replaces the implicit hi264/hi265 pair.
- **PKG-1** gains `av01`/`av1C` and an AV1-specific reading of the codec-choice policy; **PKG-7**
  gains `av01.…` CODECS strings; **DEMUX-2** gains AV1 detection (P2 for TS); **DEMUX-3** gains
  sequence-header tracking; **DRM-2** gains `GetAV1ProtectRanges`; **DEMUX-9/SUB-9**, **DEMUX-13/PKG-13**
  and **GEN-6** gain their AV1 metadata-OBU envelopes — all pure-Go, no new dependency beyond the
  mp4ff bump.
- **The mp4ff floor rises to v0.55.0** project-wide (NFR-10 pinning), which also brings the breaking
  `sei.CEA608*` → `sei.CTA608*` rename onto the existing AVC/HEVC caption path.
- **ADR-0010 is amended**: its avcodec subprocess is **required, not optional, for AV1** — the one codec
  with no in-process decoder — so it is load-bearing for AV1 thumbnails rather than an efficiency
  choice.
- **Roadmap:** AV1 packaging + GEN-9 land in **M3**, next to eRTMP where AV1 ingest already lives, so
  ING-5's ingest/package consistency rule is satisfied in the same milestone.
- open-origin uses hiav1's `pkg/encode` (`SolidColorKeyFrame`, `FlatGridKeyFrame`, `FlatCellsKeyFrame`,
  `GrayKeyFrame`) for **temporal units**, and its own mp4ff packager to lay them on the grid — not
  hiav1's whole-file `WriteAV1MP4`/`WriteAV1IVF` writers, which are CLI conveniences.
