# Missing data: don't serve, signal, track — and multi-input ABR

**Status:** accepted — refines MEDIA-3, PKG-4/5/6, GEN-7, OUT-1, MON-11, ARC-3; supersedes the
per-rendition-loss "alias" idea floated during grilling

## Multi-input ABR

A **ChannelConfig binds a set of inputs**, each mapped to one or more renditions/tracks. A channel's
ABR ladder may arrive as **N separate TS streams, one per video bitrate** (as well as audio/subtitle
on their own streams) — distinct from one MPTS carrying everything and from *redundant* feeds for the
same content, which `m3-contribution` implemented as hot/standby input redundancy: `#Input.role`,
one arbiter per redundant group inside `internal/ingest`'s merge that discards the inactive leg's
units, `SourceSwitched` as a re-anchor, `fluxpackr_input_active`, and `switchBack` (ING-13, and
`m3-contribution` AD-5 for the shape). A redundant pair is still not a ladder and the distinction
this paragraph draws is unchanged: the legs of a ladder are all live at once and must be aligned to
each other, and the legs of a redundant pair are never both live, which is why one of them may
carry a different clock at all. Because fluxpackr **does not transcode or re-time**, the separate inputs must be
**GOP/IDR/timestamp-aligned** to form one coherent ladder on the **one per-channel grid** (PKG-6);
each input has its own jitter/reorder buffer (ING-6); misalignment is **alarmed/rejected**, not
resampled.

## Missing data

- **Normally, all tracks' segments for a grid position are available together**, so the DASH
  `SegmentTimeline` MPD (and HLS playlists) advance in lockstep.
- **A missing segment is not served.** DASH: absent → the client gets a 404; HLS: **signal
  `EXT-X-GAP`** on that segment. Either way **ABR clients fall back to another rendition/track.**
  fluxpackr does **not** server-side alias a missing *live* segment to another rendition — client
  fallback is the mechanism. (Aliasing/slot-filling, ADR-0006, is only for *planned structural*
  track-set variation across configurations/assets, not transient live misses.)
- **Bounded wait, fast down-signal.** A late segment is waited for a bounded time; **no traffic
  arriving on the input is a clear, fast signal** it is down — don't wait the full timeout. Per-track
  segment freshness (MON-11).
- **Track the missing data.** Every missing segment/track span is recorded (timeline / ARC-3) so
  manifests reflect it (GAP/omission), catch-up/VOD know, and monitoring/alerting sees it.
- **A completely missing track is an error condition — with a configurable policy.** At channel start,
  a configured track whose input never arrives is handled per policy: **reject (channel does not
  start)** for strict deployments, or **start degraded** on the available tracks with the missing track
  **alarmed/warned** (`channel_state = DEGRADED`, MON-11) for lenient ones. Mid-stream, a track that
  goes fully missing is 404/GAP + **alarmed** while the channel continues on its remaining tracks; only
  when **all** tracks are gone does whole-channel **filler** apply (GEN-7).

## Consequences

- OUT-1 serves 404 for a missing segment; PKG-5 emits `EXT-X-GAP`; PKG-4 `SegmentTimeline` omits/gaps
  it; DASH clients 404-and-fall-back.
- MON-11 tracks **per-track** segment freshness; missing spans are timeline events (ARC-3) and
  alarmable (MON-15).
- OPS-1 admission/startup rejects a channel with a completely-absent configured track.
- Two distinct mechanisms, not to be conflated: **structural** rendition slot-filling (ADR-0006) vs
  **transient** missing-segment GAP + client fallback (this ADR).

## Amendment (2026-10-04, #656): one clock per channel

**Decided (user, 2026-10-04).** Every track of a channel stays on the channel's one map onto the
grid, audio as well as video. A track whose input comes from another encoder, and whose clock
drifts against the anchoring video's, is not given a map of its own: the inputs of a channel must
share a clock, as they must share GOP and timestamp alignment. Such a track drifts against its own
arrival: its late media is completed at the deadline, its media past MaxLead is refused, and both are counted
(`docs/runbook.md`, the clock section's edges). The per-track anchor (#233) stays what it is: the
repair for a track whose *timeline* restarted, not for a clock.

## Note (2026-10-16, #1065): a leg that steps alone, and the per-rendition map

Appended, nothing above is rewritten. A ladder leg whose timestamps step while its siblings' do not
no longer re-anchors the channel when its IDR is judged first (#1100, #1105): the sibling veto counts
a sibling that placed a unit after the leg's position opener arrived, whatever the order. A ladder
that steps together still re-anchors. So the leg that stepped alone pays its own loss, as this ADR's
one-clock rule has it, and its unstepped siblings do not (their lost positions fell from 1430 to 462
on the probe, and a lone +100 ms step costs 495 positions in total against 867 on base). The user
accepted the cost, which falls on ladders whose legs are stamped independently on a millisecond clock
(one RTMP publish per rung): 83,016 positions lost against 72,267 on the W probe, because a leg's
IDR stamped 1 ms early is now vetoed rather than re-anchored through the order bug (#1106, open).

A per-rendition map for a video leg that steps alone (#1107, the #233 per-track anchor that only
audio gets) is not built. It would cut a lone step's loss from 495 to 9 positions, but could not
refuse a rung whose pictures and timestamps move together while arrival does not, and would serve it
40 to 480 ms off its siblings. Lip-sync comes first: the 2026-10-04 amendment above stands, and a map
may never leave a rendition more than 20 ms off the audio. Closed by decision D (user, 2026-10-16);
the prototype is parked at commit 43c83340 (cited in #1107's decision comment, https://github.com/Wkkkkk/fluxpackr/issues/1107#issuecomment-6209997618). Still open: #1104, a 50 fps leg stepping alone by
under one 25 fps frame, judged first.
