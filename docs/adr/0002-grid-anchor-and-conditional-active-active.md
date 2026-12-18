# Grid anchoring by wall-clock snap; active/active is conditional

**Status:** accepted — amended by ADR-0015 (2026-10-21): `hls-program-date-time` joins the anchor
hierarchy, with the packager's-clock limit it carries; amended 2026-10-23: a track whose sample
step is not constant in its own timescale is a second condition on byte identity, documented and not
fixed; amended 2026-10-24 by ADR-0015 (#1342): on `hls-program-date-time` the backstop concludes a
position on the origin's live edge, not the wall clock; corrected 2026-11-10 (#1647): "nearest" is a
floor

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
about does not arise. The flagging metric is `open_origin_channel_anchor_nondeterministic{channel,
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

## Addendum (2026-10-21): `hls-program-date-time` joins the hierarchy — ADR-0015

**Status:** accepted. Decided by the user (2026-10-21, PRD `hls-cmaf-bridge`, epic #1242); the input
it serves is ADR-0015's `hls-pull` (ING-15).

The vocabulary becomes `arrival-time | cmaf-ingest-tfdt | hls-program-date-time | temi |
smpte-timecode | coordinated-external`. The new source is deterministic, a second Tier-1 path beside
CMAF-Ingest's `tfdt`:

- **What it is.** A pulled HLS segment's position is its `tfdt` shifted by the playlist's
  `EXT-X-PROGRAM-DATE-TIME`: `(tfdt + offset·timescale) / d`, with `offset = PDT − tfdt/timescale`
  recomputed for every segment. Two nodes pulling the same playlist compute the same offsets, so the
  same positions, with no handshake, and `open_origin_channel_anchor_nondeterministic` reads 0 under it.
- **Where it applies.** Only on a channel whose inputs are all `hls-pull`; anything else is refused at
  config load. `cmaf-ingest-tfdt` keeps its meaning, a CMAF-Ingest door's inherited `tfdt`, and an
  `hls-pull` input is refused under it. Under `arrival-time` an `hls-pull` input is admitted, and is
  as non-deterministic as any other input there.
- **What it shares with `cmaf-ingest-tfdt`.** The timeline is inherited: positions count from the Unix
  epoch, nothing re-anchors, and the source's fragments set the segment length. Media follows PDT, an
  off-grid offset is refused, and a missing PDT is refused (ADR-0015, behaviours 1–3).

**The known limit: the packager's clock** (user, 2026-10-21, noted and not fixed). PDT is a wall-clock
claim the source's packager writes, separate from the media, and this anchor trusts it.

- **If that clock steps** (an NTP correction, a failover to a packager whose clock disagrees), the
  offset jumps and media follows it. A forward step costs a filled gap of its own length, and a
  backward step costs the dropped overlap. Nothing re-anchors, because an inherited timeline has no
  anchor to re-establish.
- **If that clock drifts slowly,** the node does not follow it. The drift builds up against the grid,
  as `CONTEXT.md`'s **Timing anchor** entry and ADR-0008's 2026-10-12 addendum already say of encoder
  clocks.

Nothing corrects a stepping or drifting PDT. The spike's record
(`docs/internal/hls-bridge-spike-2026-10-21.md`) saw one offset on every segment for 4 h, and no SVT
packager restart, so what a restart does to PDT is `blocked-not-failed`. The 24 h trial (#1251)
records the offset over its run. Revisit when a run shows an offset change with no `tfdt` reset behind
it, or a drift against the node's NTP-corrected clock.

## Addendum (2026-10-23): the chunk stride is measured, so a coarse audio clock is a second condition

**Status:** accepted. Decided by the user on 2026-10-23: documented, not fixed.

The anchor is not the only thing a position's bytes depend on. Each track's fragmenter freezes its
chunk stride from the first sample step it measures (`emitHeld`,
`internal/packager/fragment.go:1482`; the freeze is at 1536-1549): how many samples a fragment holds
(`framesPer`), and the stride its `mfhd` numbers are laid out on (`chunksPer`). Two packagers fed
the same media produce the same bytes only if they measure the same first step.

**Video does.** A packager's first video unit opens a position, and `d` is a whole number of frames
and of milliseconds, so every position starts at the same phase of the millisecond rounding. The
first step measured there is the same wherever the packager started.

**Audio does not, on a millisecond clock.** 2 s holds 93.75 AAC frames, so each position's first
audio frame sits at a different phase. A 48 kHz AAC frame is 21⅓ ms, and whole-millisecond
timestamps step 21, 21, 22. At a 500 ms chunk, a packager that measured 21 ms first holds 23 frames
per fragment, and one that measured 22 ms holds 22: the same position is `[23 23 23 23 2]` samples
on one and `[22 22 22 22 6]` on the other.

**Where it applies.** The Enhanced RTMP door keeps the publisher's milliseconds
(`internal/ingest/ertmp.go:65-72`). That door runs only on `arrival-time`, which this ADR already
rules out of byte identity, so today it changes nothing anyone compares. It becomes a condition of
its own once the anchor is agreed (ADR-0003's adopted lock). The CMAF-Ingest door delivers every
track in 90 kHz (`internal/ingest/cmafingest.go:173-201`), so on `cmaf-ingest-tfdt` 48 kHz AAC
converts exactly (1920 ticks a frame) and never reaches it. 44.1 kHz AAC steps 1114 or 1115 ticks of
the grid's 48000 audio timescale, and either first step gives 21 frames a fragment and 5 fragments a
position at the default 500 ms chunk and 2 s segment. Only an encoder whose audio timescale rounds a
frame by a millisecond or more reaches it, against CMAF-Ingest §6.3 item 4's advice to use 44.1 or
48 kHz. That is arithmetic, not a measurement.

**What it costs.** Nothing that plays: where a segment's fragments are cut does not change what a
player decodes. What differs is the bytes, which is what a byte-identity comparison and a CDN in
front of two origins see.

**Decided against: deriving audio's stride from the codec.** That means samples per frame × 48000 /
sample rate, held as an exact ratio because 44.1 kHz has no whole frame in 48000. The user chose to
document the case instead.

## Addendum (2026-10-24): the backstop's clock on `hls-program-date-time` — ADR-0015, #1342

**Status:** accepted (the user, 2026-10-24, option (c) on #1342).

PKG-5's backstop concludes a position d·(N+1) plus `DeadlineGraceSegments`·d after its start, on
the instant its caller hands `CheckDeadlines`. On every anchor but `hls-program-date-time` that
instant is the wall clock, unchanged. On that one it is the origin's live edge (ADR-0015's
2026-10-24 amendment): the newest listed PDT plus EXTINF, extrapolated from when it was listed,
never ahead of the wall clock and at most min(3·T, window − 2·d) behind it. The fill's floor and
ceiling read the backstop's instant on the same tick, and fillStep reads the same clock at the unit
it places, before that unit can move it, so the three readers `internal/timing`'s
`DeadlineGraceSegments` names still meet at that number. The renderers' MissingSegments frontier
is the backstop's published ruling on that anchor (#1343, ADR-0015's 2026-10-25 amendment). The grid and every position are unchanged. Only when a position is
judged moves.

## Correction (2026-11-10, #1647): "nearest" is a floor

The Decision's first bullet says the anchor is the arrival "snapped to the nearest grid boundary",
and its own formula, `floor(t_arrival / d)`, says otherwise. The arrival is snapped down to the
boundary of the segment that contains it: the anchoring picture is stamped at that boundary, and its
arrival lies in [0, d) after it, never before. The code floors (`SnapToGrid`,
`internal/timing/anchor.go:79-109`, through `Grid.Segment`'s `floorDiv`,
`internal/timing/grid.go:442-443`), and `TestAnIntervalNotJudgedSnapsItsKeyframesArrival`
(`internal/timing/stepboundary_test.go:1714-1722`) pins it. Read "nearest" as "the boundary at or
before". The straddle cost the Decision names is unchanged: two nodes whose arrivals fall either
side of one boundary still differ by one segment. Appended, nothing above is rewritten.
