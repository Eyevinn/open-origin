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

## What has been realised (2026-09-16, M3's contribution epic)

Both of the first two Consequences above are now code rather than intent, and one of them is
deliberately half-done.

**`AnchorSource` exists and the metric is a rule.** The vocabulary ships whole —
`arrival-time | cmaf-ingest-tfdt | temi | smpte-timecode | coordinated-external`, declared per
channel — and declaring one this build does not implement is a validation error rather than a silent
fallback. `cmaf-ingest-tfdt` is implemented: a fragment's grid position is its own `tfdt` over `d`
against a grid whose origin is the epoch, so the encoder owns the timeline and the ±1 this ADR is
about does not arise. The flagging metric is `fluxpackr_channel_anchor_nondeterministic{channel,
source}`, where the label is what the channel *declared* and the value is what the build is running
on — so a 1 under `cmaf-ingest-tfdt` is a channel that asked for determinism and did not get it.
That reading is alarmed as **A25** in `docs/runbook.md`, with a rule in `deploy/alerts.yaml`; the
`arrival-time` series is constantly 1 by construction and is scoped out of the rule's expression
rather than watched.

**The byte-identity property has been measured, and it holds under the condition this ADR names.**
Two whole nodes fed one CMAF-Ingest poster, sharing nothing but the machine, over a thirty-minute
`make contribution-soak` window: 1800 keys compared and **every one byte-identical by SHA-256**, the
same `configID` on both nodes projected independently, and the same position range on both —
`894782328..894783228`, which is where a 2 s grid counted from the epoch is today and is exactly
what a wall-clock `tfdt` buys (ING-14, PKG-15). What it compares is what both nodes *list*, the
delivery origin's own view; nothing there diffs the two stores directly, and PKG-15's frozen-time
box diff is the gate that closes that gap. And it is the *precursor* Milestone HA consumes rather
than HA itself: nothing here elects a leader, holds a lease, or aligns a follower, and ADR-0003's
gate is unchanged.

**The restatement in `REQUIREMENTS.md` has not been made, and that is a decision.** The byte-identity
claims at the Vision non-goal note, TIME-1, TIME-8, OUT-8 and DRM-9 still read unconditionally.
`REQUIREMENTS.md` is the specification and is not edited by an implementation epic; the condition is
stated here, in `docs/runbook.md` A25, and in the guide instead. A reader of those requirement lines
should take this ADR as the qualifier they are missing.
