# Recordings: EPG-driven, retain-in-place or export, trimmed and rebased

**Status:** accepted — builds on ADR-0004 (intervals/harvest) and ADR-0005; refines ARC-2, DEMUX-12

Beyond the transient time-shift window, operators/users want durable **recordings** of programmes,
chosen by EPG-driven rules, deletable later, and presented as clean VOD.

## Decision

- **EPG programmes are timeline entities.** Programme start/end (from EIT or external XMLTV — DEMUX-12) are
  recorded on the channel wall-clock timeline as a semantic overlay (alongside configurations,
  intervals, events). They are the unit that recording rules target.
- **Recording is rule-driven.** A recording configuration decides what is **kept as a recording** vs
  left as **transient time-shift** — by programme, series, keyword, time, or channel. Anything not
  matched is evicted with the window.
- **A recording is a programme-scoped asset/entitlement**, **trimmed to the programme boundaries**
  (presentation trim at the manifest level — media segments stay whole) and, in most cases, with its
  **presentation time-offset reset to 0** (a VOD-style zero-based timeline via
  `presentationTimeOffset`/edit-list — the gapless rebasing of ADR-0004, no media rewrite).
- **Realization is storage-dependent:**
  - **Retain-in-place** — on a durable tier that supports retention extension, keep the programme's span
    in place (coarse boundaries + presentation trim) rather than copying.
  - **Export** — on a tight ring/window, or when the recording must move, **copy-out (harvest)** the
    span to a separate recording/asset store.
  This **refines ARC-2**: the *sliding window* stays pure time-evict (no per-segment pin); *durable
  tiers* may support retain-in-place recordings.
- **Retroactive recording:** a recording may be started against content **still in the time-shift
  buffer** (not yet purged) — bounded by buffer depth — so "record what just aired / is airing" works.
- **Removable:** recordings are deleted by retention policy or user action. On the asset store a
  recording is retained until its retention/entitlement lapses (entitlement-driven retention).
- **Common-copy still holds:** N recordings of the same programme share **one** stored copy; per-recording
  key isolation via a per-recording **delivery** key at transcryption (ADR-0005). Private-copy is out
  of scope.

## Consequences

- The timeline gains **EPG programme** entries (DEMUX-12 → timeline); the recording-rule engine runs
  over them.
- Views support **trim-to-programme** and **reset-to-0** as stateless manifest operations (ARC-4).
- The store seam supports two recording realizations (retain-in-place / export); the window tier stays
  a pure time-ring.
- A recording can be created over buffered-but-not-yet-purged content (retroactive), bounded by window
  depth.

## Addendum (2026-10-27): EPG programmes come from the channel's schedule, not the EIT — #1418

**Status:** accepted. Records the decision that amended DEMUX-12 (user, 2026-10-22; epic #1291);
supersedes the words "from EIT or external XMLTV" under *Decision* and nothing else above.

In-band EIT is not an EPG source. A channel's Programmes come from its planned schedule: the
external XMLTV file its ChannelConfig names or, without one, a generated hourly schedule. The EIT
was decided against because it is an input's, and a channel's schedule is the channel's and no
input's: a channel shows the same Programmes whichever ingest carries it (PRD programme-schedule
SC-1, #1294). internal/demux still decodes the EIT present/following table, and nothing reads it
(#1294). The rest of this ADR stands: Programmes are timeline entities, one row per Programme
appended at its start, and they are what recording rules target.

## Addendum (2026-11-18): when a Programme row is appended — #2203

**Status:** accepted. Corrects one phrase of the 2026-10-27 addendum above and nothing else.

The row is stamped with its Programme's start but is appended when the channel first has the
Programme on air or, with segdir, replayed from the programme journal when the channel reopens after
a restart; no reader depends on append order. "Appended at its start" above is read as that;
DEMUX-12 in REQUIREMENTS.md carries the corrected wording.
