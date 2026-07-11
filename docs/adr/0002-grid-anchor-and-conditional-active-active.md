# Grid anchoring by wall-clock snap; active/active is conditional

**Status:** accepted

Segment number = `floor(T_grid(frame) / d)`, where `T_grid` comes from the timing anchor (TIME-8) —
the map from inbound media time onto the epoch grid. Anchoring from **local first-arrival time** is
non-deterministic across nodes, so two independent packagers fed the same contribution would number
the same content differently. That silently breaks the byte-identical property TIME-1 / OUT-8 /
DRM-9 imply and the Vision non-goal note asserts.

## Decision

- **Anchor = the GOP-start IDR's NTP-wall-clock arrival, snapped to the nearest grid boundary**
  (`floor(t_arrival / d)`). The shared reference is the NTP clock both nodes already assume
  (TIME-10). We do **not** derive the anchor by *counting* IDRs — counting is fragile to stray /
  extra IDRs. Stray in-segment IDRs never move the anchor; they are just extra SAPs inside a segment.
- **No synchronization protocol.**
- Two NTP-synced nodes agree on the anchor except when their arrival of the *same* anchoring IDR
  straddles a grid boundary, in which case they differ by **exactly 1 segment**. P(straddle)
  ≈ `δ_network / d` per channel start (near-zero when the contribution encoder is UTC/GOP-time
  aligned). If it occurs, the offset **persists for the life of the anchor** — it is not transient.
- Therefore:
  - **Active/active live behind a CDN is an availability pattern.** A failover costs at most a
    ≤1-segment (≤ `d`) jump. Accepted.
  - **The shared archive is single-writer.** One designated node writes through; every other node
    and all view/harvest services *read*. This is B's natural default (one writer, many readers) and
    avoids the systematic whole-stream offset a dual writer would suffer on a straddle.
- **Dual-writer archive HA is deferred.** When write-path HA is needed it is enabled by either a
  deterministic in-stream anchor (**CMAF Ingest `tfdt`** / TEMI / SMPTE timecode + reference date)
  or a **one-shot anchor handshake** (agree the anchor value once at channel start, then run
  independently — *not* an ongoing sync protocol).
- **CMAF Ingest** as an ingest source (encoder owns the timeline → both nodes inherit identical
  `tfdt`) eliminates the ±1 entirely and is the clean Tier-1 path where available. Kept as an
  optional ingest, not a requirement.

## Consequences

- The byte-identity claims in REQUIREMENTS.md (Vision non-goal note, TIME-1, TIME-8, OUT-8, DRM-9)
  must be restated as **conditional** on a deterministic anchor.
- Add an explicit `AnchorSource` to the timing model:
  `CMAFIngestTfdt | Temi | SmpteTimecode(+refDate) | CoordinatedExternal | ArrivalTime`, declared
  per channel, with a metric flagging any channel running on the non-deterministic `ArrivalTime`
  anchor (i.e. which channels can/can't participate in dual-writer / byte-identical scenarios).
- **Superseded default (see ADR-0003):** multi-node HA is now a *goal*, so the end-state is
  leader/follower with follower self-alignment (byte-identical failover). "Single-writer + accept
  ±1" here is now the **standalone** and **degraded/during-coordination-outage** behaviour, not the
  target. The anchoring analysis above (snap-to-grid, content fingerprint) is unchanged and
  underpins ADR-0003.
