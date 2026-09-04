# FAST / virtual channels: scheduler-written timeline, presented as live

**Status:** accepted — builds on ADR-0004; refines AD-9

A FAST (VOD2Live) channel plays pre-conditioned VOD assets + ad pods on a schedule and must look like
a live-linear channel.

## Decision

- **A FAST channel is a channel whose timeline is written by a scheduler (future) instead of by
  ingest (live).** The scheduler places programmes (assets) and ad pods on the wall-clock grid as
  Configurations/Intervals in the same Postgres timeline; stateless views resolve manifests by
  referencing asset storage. No packager, no ingest for the asset parts.
- **Presented as live, one segment at a time.** Even though the bytes pre-exist as VOD, the channel
  is served as a **live** stream: dynamic DASH MPD / live HLS playlist, a live edge at `now`, a
  sliding time-shift window, and **segment availability gated by wall-clock** (a scheduled segment is
  advertised only once `now ≥` its grid time). Manifests/playlists update in real time. This is the
  stateless live view (ARC-4 / OUT-6 `?nowMS`) applied to scheduled asset segments.
- **Config uniformity — both supported, uniform is advantageous.** A **uniform channel Configuration**
  (and, at minimum, a **uniform segment duration `d`**) makes programme-to-programme joins seamless and —
  crucially — makes **live insertion into the middle of the channel** simple (one shared grid). The
  asset conditioner conditions assets to the channel profile. **Per-programme native configs remain
  possible** at the cost of a discontinuity / Period per programme (cheaper conditioning). Prefer
  uniform for channels that mix live and VOD or need a seamless linear look.
- **Live insertion (AD-9 V2L↔LIVE↔VOD):** the timeline freely mixes asset-backed and real (live
  packager) intervals — e.g. **VOD pre-roll → LIVE event → VOD post-roll**, all presented as one
  continuous live transmission. Uniform `d`/config makes this seamless.
- **HA-clean:** asset bytes are immutable and shared, so there is nothing to byte-align; only the
  schedule is written (the leader writes it to Postgres) and views are stateless.

## Cross-protocol constraint (also refines ADR-0004)

- **HLS cannot change the track set mid-channel** — the variant set (number/identity of video
  renditions, audio/subtitle groups) is fixed for a continuous HLS presentation. It *can* carry
  `EXT-X-DISCONTINUITY` with framerate / codec / encoding-parameter changes.
- **DASH multi-period is more flexible** — different AdaptationSets per Period allow track-set changes.
- Therefore a Configuration change that **keeps the track set** (framerate/codec/params) is
  expressible in both (HLS discontinuity, DASH Period). HLS keeps a **constant rendition set**,
  maintained by declaring a **stable rendition superset** and **filling** any slot an interval lacks:
  an **empty subtitle track** (empty `vtte`/stpp), a **copied/duplicated audio track**, and — for a
  **missing video bitrate — aliasing the next-lower available rendition**. So audio, subtitle, *and*
  video-ladder variation are all absorbed in HLS (constant count); DASH multi-period expresses the
  true set per Period. **Dual HLS+DASH channels declare the rendition superset up front.**

## Consequences

- AD-9 FAST assembler = the scheduler writing future Configurations/Intervals + ad pods; the views
  serve them as live (wall-clock-gated availability, identical to a live channel).
- Uniform segment duration across VOD assets + live is the recommended profile for mixed channels.
- ADR-0004's "track add/remove → new Configuration" holds for DASH (multi-period) but is **not**
  representable in a continuous HLS presentation; dual-output channels fix the track set for their
  lifetime. SGAI ad breaks already live at boundaries, so they compose with both.
