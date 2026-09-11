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

## Addendum (2026-09-11): a standalone restart resumes its namespace — #40's option 1, revisited

**Status:** accepted, narrower than the option it revisits. Implements issue #116; supersedes
nothing above.

Deciding a ConfigID by projecting the channel's own events is correct given its input, and in the
standalone profile its input is not: `internal/timeline`'s log lives in the process, so a restarted
node projects an empty log and concludes the channel has never run. #40 closed the collision that
follows — two runs writing two formats into namespace `1` — by raising every *minted* ConfigID above
the namespaces the spill directory already holds. The resumption exemption was supposed to keep an
unedited channel out of that path, but a resumption is decided by matching the observation against a
`prior` that only the log can supply, so in the one profile the floor exists for the exemption could
never fire. Every restart minted, and the whole of the previous window was left under a ConfigID no
manifest referenced again: measured at 28 packs and 35 MB on a ten-minute HEVC channel, correctly
counted against `segdirQuota` the whole time and unlinked at the first ordinary eviction, but
addressable only by a URL somebody already held.

**The decision is to persist the comparison's own input beside the volume.** The latest
`api.ConfigurationOpened` for a channel is written to `segdir/{channel}/.configuration`, encoded
with the existing event codec, replaced whenever a Configuration opens, temp file plus rename. In
the `ErrNoTimingLock` branch `api.TimingLockAt` over that single row reconstructs exactly the
`prior` the in-process projection would have produced, and the ordinary comparison runs on it: same
grid, same track set, same per-track parameter sets resumes the namespace; anything else mints above
`max(highest namespace, the record's own ConfigID)`. Taking the record's number into that floor as
well as the directory names is strictly safer than the names alone, because a run that opened a
Configuration and spilled nothing under it leaves no directory to raise above. IDs therefore still
never repeat: A → B → A mints 3.

This is #40's rejected option 1 — a small durable record beside `segdir` — accepted at one tenth its
original scope. It is one event, not a log, and it decides one question: which namespace this run
continues in. It stops short of the other thing that option could have been, **rebuilding the
advertised window from disk**, which stays rejected (OUT-8, user guide §9.3, issue #39): both
manifests still restart at the live edge, and the surviving packs are fetchable without being
listed. What changes for a client is that they are now *decodable* by one that arrives after the
restart, because the init the resumed namespace advertises is the init they were written against.

The guard stays exactly as durable as the hazard, which is the property the floor was built on and
this does not weaken. Without `segdir` there is no record and no surviving bytes. With a durable
timeline (HA-1) the projection answers for itself and the record is never read. A record that is
missing, corrupt, or describing a namespace the volume has moved past is *absent*, and absent means
mint — which is what every restart did before it existed. A volume written by an older build is that
case and needs no migration: it carries no record, so the first restart after the upgrade mints once
more as it always did, and resumes from the record that restart writes. A write failure is logged
and never fails the open: it costs the next restart one resumption, not the invariant.

One cost is accepted with it. A restart quick enough to land inside the partition the previous run
was writing reopens that partition's pack under the resumed namespace and truncates it
(`Spill.createLocked`, which settles the tier's books first for exactly this case). Up to one
partition of the previous run's trailing positions is lost — ten seconds at the 2 s default — and
they are positions no restarted node advertises in any case.

## Addendum (2026-09-11): a resumed restart rebuilds its advertised window — #39's objection, answered

**Status:** accepted. Implements issue #119; reverses the addendum above where it says rebuilding
the advertised window from disk stays rejected, and removes the one cost that addendum accepted.

#39 refused to advertise a restarted node's spilled window, and the refusal was about a *number*.
`@timeShiftBufferDepth` is one MPD-level attribute and the retention floor is one integer per track,
so a depth read off the store would have promised seekable range over every position between the
oldest pack and the live edge — including the outage the restart is, and including whatever the
previous run never spilled. There was no way to say "this much, but only for the positions the sweep
found", so both manifests were clamped to the timeline this process had produced, and the surviving
packs stayed fetchable by a URL somebody already held.

**Three things have since made that sentence sayable, and none of them is a depth.** Every committed
pack carries its own index of segment numbers, so what the volume holds is a *list of positions* and
not an estimate (`Spill.CommittedPositions`, footer reads only). The startup sweep already opens each
footer and adopts the committed packs as this tier's own (#57, #55). And #116 put them under the
*live* ConfigID, so they are this Configuration's own content rather than a previous
Configuration's.

**The decision is that a resumed open seeds the writer from the volume.** The Configuration's
published anchor is reached back to the lowest committed position across its tracks — both halves of
the anchor move together (`timing.PullBackTo`, `PushPast`'s mirror), so the PTS→grid map is the
identical function and no media is renumbered — each track's produced-through watermark is seeded at
its own highest committed position, and every hole in between is recorded as a *closed*
`api.SegmentsMissing` span: the outage between the runs, a rendition whose own packs start higher,
and a leg that committed nothing at all. Nothing new is rendered. `internal/hls` already turns those
spans into `EXT-X-GAP` inside one contiguous media-sequence run and `internal/dash` into
`SegmentTimeline` breaks, and #39's handover clamp — which is read off the timeline rather than off
the store — follows the handover down on its own. Both manifests therefore advertise one window by
construction, and the depth is true of every position either document lists.

It fires on a resumption decided against the volume's record and nowhere else. A **mint** — an
edited declaration, no record, or a record describing a namespace the volume has moved past —
inherits nothing and still begins at the live edge, which is what OUT-8 says about it. A resumption
decided against a *surviving* log (HA-1) is also left alone: its window is already described by rows
the renderers read, and seeding a second copy would state twice what is stated once. A store that
cannot answer, or a volume that will not read, costs the rebuild and nothing else — the window then
begins where the process did, which is what every restart did before this.

**The truncate is gone, and it had to be.** The addendum above accepted losing up to one partition of
the previous run's trailing positions, because a restart landing inside that partition reopened its
pack with `O_TRUNC` and nothing advertised those positions anyway. They are advertised now, so the
same truncate would take listed media off the volume. A resumed run that lands in a partition a
committed pack already holds writes a second pack beside it — `{partition}.{n}.pack` — and the kept
pack is left byte for byte as the previous run committed it. A partition is every pack that holds it:
`Get` reads them in turn and eviction unlinks them together, so the quota, the sweep and ARC-2's
whole-unit rule are unchanged. The one-way cost is a rollback: a volume this build has written is not
fully readable by an earlier one, which classifies every `{partition}.{n}.pack` as `Foreign` — never
read, never unlinked, and never counted against the quota.

What "full" means after a restart is therefore: the configured window, minus the outage, minus
whatever the previous run never committed — up to `max(10s, 5·d)` if it was killed rather than
drained (#57 seals the open packs on a graceful stop, so a rolling deploy loses only the outage).
Those appear as a gap *behind* the live edge, which a player skips, rather than as a window that
grows from zero in front of it.
