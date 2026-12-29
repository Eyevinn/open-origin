# open-origin — System Architecture Study: 24/7 + Events + Retrieval + VOD/FAST

**This document is in the future tense.** It is an exploratory design study of a system that does
not exist yet, and it argues between four candidate architectures for it. Its sibling
[`docs/architecture.md`](architecture.md) is in the past tense: the 4+1 view of the code as built,
every claim citing the file it was read from. **Nothing here is a statement about what runs today,
and nothing there is a statement about where the system is going.** A capability you find here and
not there has not been built — read a paragraph of this document as a design option, never as a
shipped fact.

**Status:** exploratory design study, written in July 2026.
[ADR-0001](adr/0001-architecture-b-target.md) took its recommendation. It deliberately steps
*outside* the scope REQUIREMENTS.md had when it was written (a single-node live origin packager with
an in-memory sliding window) and asks: what does a **full system** look like that

1. runs 24/7 channels *and* time-limited events,
2. stores media **and metadata** for later retrieval driven by an EPG (catch-up, start-over, nPVR,
   live-to-VOD),
3. keeps everything in **one common format** that can be *repackaged on the fly* — and optionally
   *retranscoded from the highest-bitrate rendition*,
4. holds an efficient **24 h sliding window** (where naive block/object storage and per-segment
   deletion become the bottleneck),
5. serves HLS/DASH including low-latency at the edge,
6. naturally extends to **VOD assets** and **FAST channels** (VOD chaining + ads), and
7. maps onto **MoQ** (pub/sub, SUBSCRIBE + FETCH) instead of HTTP request/response.

Nothing here invalidates REQUIREMENTS.md; the question is which *system* architecture the packager
should be a component of, and where the seams go.

---

## 1. What the "full system" adds beyond the current scope

| Capability | Current REQUIREMENTS.md | Full system |
|---|---|---|
| Live edge (DASH/HLS/LL) | ✅ core | unchanged |
| Time-shift window | in-memory ring, minutes–hours, lost on restart; with `node.segdir`, a disk tier on the one node that a restart reads back (OUT-2/OUT-8) | durable 24 h+ window, survives restart, shared across nodes |
| Catch-up / start-over | programme views over the node's own window (OUT-12) | EPG-addressed retrieval of any past interval as VOD-style or seekable-live manifests |
| Live-to-VOD | ❌ | "harvest" a programme/event interval into a permanent VOD asset |
| nPVR | ❌ | per-user recording entitlements over the same archive (policy: common-copy vs private-copy) |
| VOD asset store | ❌ (FAST clips only, AD-9) | first-class conditioned asset library |
| FAST channels | AD-9 (P2, V2L assembler) | scheduler + virtual channels over the asset store |
| Retranscode | TRANS extension | archive-driven: regenerate ladders/codecs from the stored top rendition (or stored contribution) |
| Metadata | SDT service name and the planned schedule surfaced in UI (MON-5, DEMUX-12) | EPG + timeline database as a queryable system of record |

---

## 2. Two load-bearing invariants (keep these, everything else composes)

### 2.1 The dense wall-clock grid is a universal address

TIME-1 already defines: segment N covers `[d·N, d·(N+1))` from the Unix epoch, immutable
`availabilityStartTime`, constant `$Number$`. GEN-4/GEN-7 guarantee the grid is **dense** — input
loss produces slate, never holes. (As built, the node fills AVC and HEVC video, AAC audio, and AC-3
and E-AC-3 audio in the shapes it has a silence frame for. A track it cannot fill, AV1 included,
still leaves holes, so density is for now a property of the design that codec coverage has to catch
up with rather than one already true of every channel.) Together this means:

- **wall-clock time ⇔ segment number ⇔ storage key ⇔ MoQ group ID** are all the *same number*
  (`floor(epochTime/d)`; TIME-7's UTC-modulo group IDs are the identical formula).
- An EPG entry `{start, end}` *is* a segment range. Catch-up manifest generation needs **no
  per-segment database rows** — only the timeline *exceptions* (discontinuities, format-adoption
  version switches, DRM key periods, SCTE-35 events, programme boundaries).
- Two packagers, or a packager restarted at any time, produce the same keys and (with DRM-9
  deterministic IVs) the same bytes → writes to shared storage are **idempotent**; active/active
  falls out of the design instead of being an HA feature.

The classic mistake in recorder systems is a `segments` table with tens of millions of rows/day.
The grid makes that table unnecessary. **The database stores the timeline, not the segments.**

### 2.2 One "Conditioned CMAF" common format

Define a single normative internal/storage format — call it **Conditioned CMAF**:

- chunked CMAF/fMP4, video timescale 240000 / audio 48000 (TIME-2), fixed GOP on the grid,
  GOP/IDR/timestamp-aligned ladder (PKG-6), per-track init segments, versioned URL spaces on
  format adoption (TIME-6);
- stpp/wvtt sparse subtitle tracks; emsg for in-band events;
- stored **cbcs-encrypted with deterministic IVs** (encrypt-on-write; §8); where delivery needs a
  different key context, segments are **transcrypted on the fly**, never stored twice.

Everything is a producer or consumer of this one format:

- live ingest → conditioner/packager → Conditioned CMAF;
- VOD asset ingest → **asset conditioner** (same code path, offline) → Conditioned CMAF;
- FAST channel = a schedule over already-conditioned assets (§7);
- DASH/HLS/MoQ are *views* — manifest/playlist/catalog generation over the same bytes (PKG-3
  already mandates the three views share one byte buffer; this extends that rule to storage);
- retranscode = read top rendition (or archived contribution), produce new Conditioned CMAF tracks.

"Repackage on the fly" then means **manifest-level work only** (cheap, stateless), not remuxing.
Remuxing/re-segmenting is only needed if you deliberately choose Architecture C (§4.3).

---

## 3. Component inventory (planes and seams)

Independent of which architecture is chosen, the same logical components appear. The architectures
differ in **which seams become process/network boundaries**.

**Media plane**
1. **Ingest/normalize** — contribution transports → `MediaUnit` (ING/DEMUX, unchanged).
2. **Conditioner/packager** — MediaUnit → Conditioned CMAF on the grid (TIME/PKG/GEN, unchanged).
3. **Window store** — tiered segment storage: RAM ring (LL tail) → durable 24 h window → asset
   store. Generalization of OUT-2; same read API over all tiers.
4. **Delivery edge** — HTTP origin + CDN today; MoQ relay mesh later.

**Metadata plane**
5. **Timeline service** — append-only log of per-channel events: discontinuity/re-anchor,
   format-adoption version switch, DRM key period, SCTE-35 (break/program/blackout), EPG programme
   boundaries (DEMUX-12, from an external XMLTV file), channel state (LIVE/FILLER). The system of record
   from which any manifest for any interval is regenerable.
6. **Catalog** — channels, EPG programmes, VOD assets, recordings (nPVR entitlements), FAST schedules.

**Control plane**
7. **Views (manifest service)** — stateless: `(channel|asset|recording, interval, protocol,
   session) → MPD/M3U8/MoQ-catalog`, reading timeline + computing segment references from the grid.
8. **Harvester** — EPG- or API-driven copy-out of an interval into a VOD asset (live-to-VOD, event
   archival, nPVR materialization).
9. **Scheduler / FAST assembler** — writes *future* timeline for virtual channels from assets + ad pods.
10. **DRM key service** (CPIX, key-period history), **Ad services** (SGAI resolver, VAST proxy,
    creative normalizer → conditions ads into the asset store) — as in REQUIREMENTS.md.

Interface sketch (the new seams, in the spirit of `pkg/api`):

```go
// Window/archive store: tiered behind one API. Writes are idempotent (grid keys).
type SegmentStore interface {
    PutInit(track TrackRef, version int, data []byte) error
    AppendChunk(track TrackRef, seg int64, chunk []byte) error // hot tier only
    CompleteSegment(track TrackRef, seg int64) error           // triggers write-through
    Read(track TrackRef, seg int64) (io.ReaderAt, int64, error)
    ReadRange(track TrackRef, from, to int64) (SegmentIter, error)
    // Eviction is time-based and coarse (whole packs/files); no per-segment delete, no refcounts.
}

// Timeline: the metadata system of record.
type Timeline interface {
    Append(ch ChannelID, ev TimelineEvent) error               // typed: Discontinuity|Version|KeyPeriod|Scte35|Programme|State
    Query(ch ChannelID, from, to time.Time) ([]TimelineEvent, error)
    Watch(ch ChannelID) (<-chan TimelineEvent, error)          // views cache + follow
}

// Views: stateless manifest generation.
type View interface {
    Manifest(ref MediaRef, win Window, proto Proto, sess Session) ([]byte, string, error)
    // MediaRef = live channel | archive interval | asset | recording | virtual (FAST) channel
}

type Harvester interface {
    Harvest(ch ChannelID, from, to time.Time, opts HarvestOpts) (AssetID, error) // copy-out, never pin
}
```

---

## 4. Candidate architectures

### A. Extended monolith (integrated origin + recorder)

Grow the current single service: the packager keeps its RAM ring, adds a disk/object spill that
retains 24 h instead of minutes, embeds the timeline in SQLite/bbolt, and serves live + time-shift +
catch-up + harvest itself.

```
contribution ──▶ [ open-origin node ]───────────────▶ CDN ─▶ players
                 ingest→demux→packager
                 RAM ring + local 24h spill
                 timeline (embedded db)
                 views (DASH/HLS) + harvest
```

**Pros**
- Smallest delta from REQUIREMENTS.md; one binary, one deploy, one node.
- Lowest live latency (everything in-process); LL trivially unchanged.
- No network storage dependency; great for appliance/edge/single-tenant deployments.
- Timeline in an embedded DB is simple and fast.

**Cons**
- Channel count, window depth, and retrieval load all compete for one node's disk/CPU/NIC;
  catch-up read storms (popular programme) hit the same node that must never miss a segment deadline.
- Archive dies with the node (or needs node-level replication bolted on later).
- VOD/FAST/harvest workloads don't belong on a real-time node; they'll be added there anyway
  because that's where the data is — the classic monolith gravity well.
- Every future scale-out step requires extracting a component that was never designed as a seam.

**Verdict:** right as the *packaging core* and as the small-deployment profile, wrong as the
end-state system architecture.

---

### B. Write-through segment archive + stateless views  ⟵ **recommended target**

The packager stays a real-time conditioner but **writes through** to a shared archive using
grid-derived keys; manifests come from stateless view services reading the timeline DB; the CDN
pulls media from the archive origin (hot tail from the packager).

```
contribution ─▶ [packager nodes]───write-through────▶ [segment archive]
                RAM ring (LL tail)   grid keys, packs   object store / ring files
                     │ timeline events                        │
                     ▼                                        │ range reads
              [timeline + catalog DB (Postgres)]              │
                     │                                        │
        ┌────────────┴───────────┐                            │
        ▼                        ▼                            ▼
  [view services]          [harvester]  [FAST scheduler]  [origin shim]
  MPD/M3U8/catalog          → asset store  → timeline       hot(packager)/warm(archive) routing
        └───────────────────────────┬─────────────────────────┘
                                    ▼
                                 CDN ─▶ players
```

Key mechanics:
- **Hot/warm split:** LL parts and in-progress segments are served from the packager's RAM ring
  exactly as today (OUT-2/3/7). Completed segments are written through to the archive. Segment
  URLs are one namespace; the origin shim (or the packager's own origin proxying misses) routes
  requests older than the ring to the archive. CDN immutability caching means archive-miss traffic
  is small.
- **Idempotent writes:** grid keys + deterministic bytes (TIME-1/DRM-9) make dual-writer
  active/active safe with no coordination — the archive is conflict-free shared state.
- **Timeline, not segments, in the DB:** events are O(few per minute per channel); Postgres
  trivially holds years. Views cache per-channel timelines and follow via LISTEN/NOTIFY.
- **Catch-up:** EPG row → segment range (computed) + timeline events (queried) → static MPD /
  bounded playlist. Start-over: same, with a live tail. 24 h DVR live: DASH is *free* (constant
  MPD, `timeShiftBufferDepth=24h`, `$Number$`); HLS needs delta playlists
  (`CAN-SKIP-UNTIL`/`EXT-X-SKIP`) — a 2 s-segment 24 h playlist is ~43 200 entries (megabytes), so
  cap plain-HLS DVR (e.g. 4 h) and serve deeper time-shift as programme-bounded catch-up playlists.
- **Harvest by copy, never by reference:** a VOD asset is a *copy* of the interval's segments
  (optionally concatenated into one progressive fMP4 + sidx per track — which is directly a
  DASH-on-demand/HLS-byterange asset). The window store stays a pure time-evicted ring with zero
  refcounting (§5).
- **Channel lifecycle for events:** packager nodes are stateless (grid recomputable, OUT-8), so an
  event channel is: create → run → harvest → teardown; the asset outlives the channel.

**Pros**
- Clean separation: real-time (packager) / storage (archive) / request-scaling (views+CDN) scale
  and fail independently; retrieval storms never touch the packaging deadline.
- Packager remains almost exactly the REQUIREMENTS.md design; the deltas are a `SegmentStore`
  write-through tier and externalized timeline events (both natural extensions of OUT-2/OUT-4).
- Repackage-on-the-fly is manifest-level and stateless — cheap to scale, easy to add tenants/views.
- Catch-up, live-to-VOD, nPVR, FAST all become metadata operations over one media substrate.
- Restart/HA story is strong: nothing in the media path holds unique state.

**Cons**
- A shared archive + DB become hard dependencies (deploy MinIO/S3 + Postgres even for mid-size
  installs; the single-node profile degenerates to Architecture A with local backends — same code,
  different config, keep both).
- LL correctness needs the hot/warm routing done right (single URL namespace, shim or proxy-miss).
- Object-store PUT rate/small-object overhead must be engineered (packing, §5) — naive
  1-object-per-segment is where the deletion bottleneck lives.
- The encrypted archive makes key-period history as critical as the media itself (§8).

---

### C. Mezzanine recorder + JIT packaging (Unified-Origin/Quortex style)

Invert the order: record first, package on demand. The recorder stores continuous per-track
mezzanine (indexed fMP4 track files, or the received TS) and **every** output — including live —
is packaged just-in-time by stateless packagers reading byte ranges.

```
contribution ─▶ [recorder] ─▶ [mezzanine track store + index]
                                   │ byte-range reads
                                   ▼
                     [JIT packagers (stateless)] ─▶ CDN ─▶ players
                      segment + encrypt + manifest per request pattern
```

**Pros**
- Maximum output flexibility: any segment duration, any container (TS/CMAF), per-request DRM,
  frame-accurate clipping, late re-decisions — nothing is baked at ingest.
- One copy of media serves live, catch-up, VOD, clipping and (with a transcoder) retranscode; the
  mezzanine *is* the archive.
- Live is just "a window ending now" — no separate live/VOD code paths at all.

**Cons**
- Rebuilds open-origin's core as a stateless per-request function: the wall-clock grid, seamless
  slate, LL chunk pipeline, and byte-identical multi-node properties all have to be re-achieved
  *at request time* instead of falling out of a single conditioning pass. This discards the most
  worked-out parts of REQUIREMENTS.md (TIME/GEN/OUT-7).
- LL is fundamentally harder: sub-second parts must be cut from a mezzanine on the hot path;
  in practice JIT systems keep a separate live fast path anyway — reintroducing the split C
  claimed to remove.
- JIT compute scales with *request diversity* (device matrix × DRM × segment policy), and CDN
  efficiency drops when outputs are per-session.
- Needs a real byte-range index (PTS→offset) per track — the per-segment metadata cost the grid
  design avoids.
- ABR ladders from pre-encoded contribution still need conditioning at ingest (alignment checks),
  so ingest doesn't actually get simpler.

**Verdict:** the right architecture when output diversity is the product (multi-tenant
package-anything origins). For open-origin's goals — one conditioned format, LL, FAST — it's the
wrong trade. **Adopt its one killer idea in miniature:** optionally retain the *top rendition*
(and/or raw contribution TS) in the archive as retranscode source material (§7.3).

---

### D. Pub/sub media backbone (MoQ-native)

Make the transport between components a pub/sub fabric with named tracks — concretely MoQT with
MSF/CMSF (+ LOCMAF), which the packager already targets as an output (MOQ-1..5).

```
contribution ─▶ [conditioner] ══publish══▶ ⟨ relay mesh ⟩ ══subscribe══▶ MoQ players
                 (packager)                │  │      ║
                                 subscribe │  │ FETCH ╚═══▶ [HLS/DASH gateway] ─▶ CDN ─▶ HTTP players
                                           ▼  │
                                    [recorder subscriber]
                                           ▼  │ backfill
                                    [archive] ┘  (FETCH handler reads archive by group ID)
                                    [FAST assembler = another publisher]
```

The protocol has the live/archive split built in: **SUBSCRIBE = live tail; FETCH = everything
older** (standalone FETCH = catch-up; joining FETCH = start-over/DVR join). Because group IDs are
UTC-modulo (TIME-7) — i.e. *the same grid numbers* — an archive-backed FETCH handler computes
object locations exactly like the HTTP views compute segment URLs. The 24 h window becomes relay
cache policy + archive retention; manifests disappear in favor of the MSF catalog + an out-of-band
EPG/discovery API (which the timeline DB already is).

**Pros**
- One protocol end-to-end (contribution can be MoQT too, ING-9): fan-out, LL, and
  backfill are protocol primitives instead of bespoke long-poll/chunked-transfer machinery
  (OUT-3/PKG-9/10 complexity collapses at the edge).
- Recorder, gateways, FAST assemblers are *just subscribers/publishers* — the cleanest component
  seams of all four architectures; adding a consumer never touches the producer.
- Relays give CDN-like scaling with native sub-second latency; FETCH unifies
  time-shift/catch-up/VOD retrieval semantics.
- FAST channel = a publisher stitching asset tracks; ad replacement = per-subscriber track
  selection at group boundaries (SGAI's natural pub/sub analogue).

**Cons**
- Ecosystem maturity (2026): players, relays/CDN support, DRM/ads practice are still forming;
  HLS/DASH gateways remain mandatory for years — so D is an *addition*, not a replacement, and you
  run both edges.
- Operational novelty: QUIC/WebTransport ops, relay capacity planning, cache policy for FETCH.
- Archive/DB questions (§5–6) are unchanged — pub/sub moves bytes, it doesn't store them.

**Verdict:** not an alternative to B but its **transport evolution**: B's seams (conditioner →
store → views → edge) are exactly the seams D needs. Design B's internal interfaces
"MoQ-shaped" (tracks/groups/objects = tracks/segments/chunks) so D is a new edge + a FETCH
handler, not a rearchitecture.

---

### Comparison matrix

| | A monolith | B archive + views | C mezzanine JIT | D MoQ backbone |
|---|---|---|---|---|
| Live latency / LL | ★★★ in-proc | ★★★ (hot tail in packager) | ★ (JIT hot path) | ★★★ (native) |
| Divergence from REQUIREMENTS.md | minimal | small (store + timeline seams) | large (core inverted) | medium (adds edge; MOQ-* exist) |
| 24 h window durability/HA | node-bound | shared, idempotent writes | shared | shared (archive-backed relays) |
| Retrieval (catch-up/nPVR) scale | competes w/ live | independent, stateless | independent | independent (FETCH) |
| Repackage flexibility | manifest-level | manifest-level | ★★★ anything | catalog-level |
| Retranscode source | awkward | top-rendition/contribution in archive | native | via archive |
| VOD/FAST fit | bolted on | metadata-only (virtual channels) | good | publishers (cleanest) |
| Ops complexity | ★ lowest | ★★ store+DB | ★★★ index+JIT fleet | ★★★ novel edge |
| Multi-node active/active | affordance only | native (idempotent grid writes) | needs deterministic JIT | native |
| CDN efficiency | ★★★ | ★★★ (immutable shared segments) | ★–★★ (per-session risk) | relays |

---

## 5. The 24 h sliding window — storage that doesn't choke on deletion

Working numbers (per channel): 8-step video ladder ≈ 18 Mbps + 3×128 kbps audio + text ≈
**~19 Mbps ≈ 200 GB/day**; 2 s segments × ~13 tracks = **~560 k segments/day/channel**.
At 50 channels: ~10 TB steady-state window, ~116 MB/s sustained writes, and — naively —
**~325 object creates + 325 deletes per second, forever**. Creation is fine; *namespace churn* is
the bottleneck: S3 lifecycle is asynchronous/imprecise (can lag under load) and versioned buckets
turn deletes into tombstones; MinIO metadata churns; filesystems suffer unlink/fsync storms that
show up as p99 latency on the *writer*. Small-object overhead is worst for audio (32 KB) and text
(bytes) segments.

**Design rules**

1. **Evict coarse, never fine.** Delete whole time-partitioned units, never individual segments.
2. **Never refcount the window.** Retention (catch-up beyond window, nPVR, VOD) is a **copy-out
   harvest** before expiry; the window store stays a dumb time ring. (Refcounting/pinning is
   exactly how "removal becomes a bottleneck.")
3. **Names are computed, not listed.** No directory listings, no per-segment DB rows; readers
   derive keys from the grid; only *packs* have (tiny, embedded) indexes.

**Backend options behind the same `SegmentStore` API**

| Backend | Layout | Delete cost | Fit |
|---|---|---|---|
| Per-segment objects (S3/MinIO) | `ch/track/v{n}/$Number$.m4s` | **high**: 1 op/segment; lifecycle imprecise | only for low channel counts; simplest CDN origin (URL = key) |
| **Packed objects** (recommended shared tier) | one object per track per 1–5 min (or per hour for audio/text): concatenated segments + offset-index footer | **low**: 36–150× fewer ops; drop whole packs | needs range reads: HLS gets `EXT-X-BYTERANGE` natively (playlists are generated anyway); VOD/catch-up DASH gets `SegmentBase/sidx`; **live-window DASH `$Number$` can't template ranges** → origin shim maps segment→(pack,range) — computed key + index footer, no DB |
| **Preallocated ring files** (recommended node tier) | one fixed-size circular file per track on NVMe; write pointer wraps; small wrap-aware offset index | **zero**: no namespace ops at all; classic broadcast-server design | perfect for single-node/appliance (Architecture A profile) and as the packager's local spill; node-local → not shared HA |
| Directory-per-hour on FS | `ch/2026-07-01T13/…` | medium: `rm -rf` per hour | acceptable middle ground for A |
| Kafka/Redpanda-style log | topic per track, time retention (drops whole log segments) | low | right *pattern*, wrong *tool* for media bytes (broker replication ≈ another full copy of 1 Gbps+, awkward random access); fine for the **timeline/event bus**, not the archive |
| TAMS store (BBC spec / AWS impl) | Flows of registered Flow Segments over S3; timerange-addressed | per-object async deletion **+ reference tracking** (copy-by-reference shares objects across flow segments) | **archive/interop tier only** (§5.1): per-segment metadata writes, expiring presigned-URL reads, no partial segments/LL — front it with the ARC-1 adapter at pack granularity, or a facade over the packed store |

**Tiering:** RAM ring (existing OUT-2; LL parts + last minutes) → node ring-file spill (fast
restart, node-local DVR) → shared packed-object archive (24 h+ window, catch-up, harvest source) →
asset store (permanent, harvested copies). One read API; deployment profile chooses which tiers
exist. Write path is append-only and sequential — friendly to NVMe endurance, HDD, and ZNS alike.

### 5.1 TAMS (BBC Time-Addressable Media Store) — right shape, wrong layer

TAMS ([bbc/tams](https://github.com/bbc/tams), spec v8.1 as of May 2026; AWS reference
implementation + tooling) is immutable segments over object storage addressed by timerange —
philosophically the same design as the grid, and the models map 1:1: channel → **Source**,
Conditioned CMAF track → **Flow**, segment/pack → **Flow Segment**, grid interval → **timerange**.
The question is which layer it plays at.

**Not the delivery window.** Serving the DVR/time-shift window from a TAMS store re-introduces the
three costs the grid design eliminates:

1. **Per-segment metadata writes** (`POST /flows/{id}/segments`; Neptune + DynamoDB + Lambda in
   the AWS implementation): at the §5 working numbers ~325 registrations/s sustained, forever —
   for information the grid computes for free (§2.1).
2. **Lookup-based reads with expiring presigned URLs** (`GET /segments?timerange=`): a metadata
   round trip in manifest-generation and origin-miss paths, and poor CDN cacheability; a 2 h
   catch-up programme enumerates ~47 k URLs across tracks.
3. **Per-object async deletion plus reference tracking**: copy-by-reference — a headline TAMS
   feature — means media objects are shared by multiple flow segments, i.e. exactly the
   refcounting that design rule 2 (§5) forbids in the window store. The AWS tools' "Loop Recorder"
   (trim a flow to a duration) proves the sliding-window use case works, but at queue-driven
   per-object cost.

Additionally there is **no live edge**: TAMS registers *completed* segments — no partial segments,
no blocking reads — so the LL tail stays in the packager regardless, and TAMS could only ever be a
warm tier. The AWS implementation's deployment weight (Neptune + DynamoDB + Lambda + VPC) also
disqualifies it for the single-node/appliance profile. Verdict: workable for non-LL time-shift at
tens of channels, but strictly more moving parts, cost, and latency than grid-computed packed
storage.

**Yes as the archive/interop tier** — the ecosystem momentum is real (BBC spec, AWS implementation
and tools: HLS ingest/playback, replication, edit-by-reference, MediaConvert integration), and two
cheap moves capture it behind the ARC-1 seam without touching the delivery path:

- **TAMS adapter (write side):** one archive-tier backend is a TAMS client registering flow
  segments at **pack granularity** (~1 min objects; the spec's `ts_offset`/`object_timerange` lets
  clients skip within objects) — ~36× less API churn than per-2 s-segment registration, and the
  archive becomes visible to TAMS-speaking production tooling.
- **TAMS facade (read side):** since (grid + timeline) answers `segments?timerange=`
  deterministically, a thin stateless facade can present *our* packed store as a TAMS store —
  clipping/edit-by-reference/MAM tools interoperate without the TAMS API ever entering the
  per-request delivery path.

---

## 6. Metadata: timeline + catalog, in a boring database

- **Postgres** as system of record: channels, EPG programmes (XMLTV ingest), assets, recordings,
  FAST schedules, DRM **key-period history** (KID + period ↔ time range; the keys themselves stay
  in the KMS/CPIX domain, never in this DB), and the **timeline event log** per channel
  (discontinuity/re-anchor, `v{n}` format adoption, SCTE-35 in/out + program + blackout, channel
  state changes, pack boundaries if needed). Event rate is a few rows/minute/channel — years fit
  in gigabytes; BRIN time indexes keep interval queries flat.
- **Views cache** per-channel timeline in memory and follow LISTEN/NOTIFY (or an outbox stream);
  manifest generation touches the DB ~never on the hot path.
- **Recoverability rule:** everything needed to regenerate any manifest for any stored interval =
  grid config + init segments (in the archive) + timeline events. Snapshot timeline periodically
  into the archive itself so media outlives the DB (disaster recovery, or moving an asset between
  systems).
- **What deliberately has no rows:** segments. (§2.1.)
- nPVR: **common-copy by design** — a recording is a catalog row `{user, channel, interval}`
  granting a manifest-time entitlement over the shared archive; per recording it costs one row and
  zero media-plane bytes. Where per-user/per-recording key separation is required, the
  transcryptor (§8) re-encrypts the shared bytes to a recording-specific key at delivery time —
  storage is unaffected. **Private-copy (per-user media duplication) is explicitly out of scope**:
  it multiplies storage by the subscriber base for no technical benefit; if a deployment ever
  legally requires it, it would be an external harvest consumer, not a system mode.

---

## 7. VOD assets and FAST channels — yes, they're natural here

### 7.1 VOD assets
Harvest already produces VOD assets in the common format (concatenated fMP4+sidx per track is
simultaneously DASH-on-demand and HLS-byterange). Add the inverse door: an **asset conditioner**
that ingests external mezzanine/VOD (file → Transcoder if needed → Conditioned CMAF, aligned
ladder). This is AD-8's creative normalizer generalized to all assets — ads are just short assets
with tracking metadata. One asset store, one format, one conditioning pipeline.

### 7.2 FAST channels = virtual channels (metadata-only)
With B's seams, a FAST channel needs **no packager and no ingest**: the scheduler writes *future
timeline* — programme N = asset X starting at grid time T, ad pods at breaks — and the view layer
resolves manifests over asset segments (DASH: period per programme pointing into asset storage;
HLS: discontinuity + URIs into the asset store). This is channel-engine's manifest-stitching
model, made robust by every asset being pre-conditioned to the same format. SGAI (AD-5/6) covers
ads identically for linear and virtual channels. The V2L↔LIVE↔VOD state machine (AD-9) is then
just a channel whose timeline mixes virtual (asset) intervals and real (packager) intervals —
live event insertion into a FAST channel comes free.

Cost note: a virtual channel consumes ~zero media-plane resources — the expensive resource
(conditioning) is paid once per asset, not per channel. That is the FAST business model in one line.

### 7.3 Retranscode from the highest bitrate
Keep it as an **offline archive consumer**, never in the live path: a worker reads the top
rendition (or, if configured, an archived raw contribution TS ring — one extra ~10–20 Mbps track
set, worth it when the top ABR rendition's quality ceiling matters) and emits new Conditioned CMAF
tracks via the TRANS interface — e.g. denser ladders for harvested VOD, AV1/HEVC variants,
frame-accurate re-clips. It writes to the asset store and timeline like any other producer.

---

## 8. Where DRM happens — encrypted archive + re-encryption on the fly

**Decision:** the archive holds **encrypted bytes** (encrypt-on-write: cbcs, deterministic IVs per
DRM-9), and whenever delivery needs a *different* key context the system **transcrypts on the
fly** — decrypt with the archived key period, re-encrypt with the target key — rather than ever
storing a second copy.

- **Encrypt-on-write** keeps the linear window CDN-cacheable and byte-identical across nodes
  (idempotent archive writes preserved), and extends fail-closed (DRM-10) to data at rest. The
  price: the **key-period history** (KID ↔ time range, §6) becomes exactly as durable-critical as
  the media — losing it bricks the archive. Retain it for the lifetime of the longest-lived asset
  and snapshot/escrow it alongside the timeline DR snapshots.
- **Transcryptor** — a small trusted service in the view/delivery layer (naturally co-located with
  the origin shim): segment in → decrypt (archive key via KMS/CPIX) → re-encrypt (target key) →
  segment out. AES is hardware-cheap and the subsample/protect-range layout (senc/saiz/saio,
  slice-headers-in-clear) is *reused as-is* — only the crypto payload changes, no re-packaging,
  no bitstream parsing on the hot path. This one primitive serves:
  - catch-up/VOD assets under their own keys, decoupled from the linear channel's rotation;
  - per-tenant keys over one shared archive;
  - retroactive key rotation / key-compromise recovery without rewriting media;
  - cross-scheme delivery (cbcs archive → cenc for a legacy device population) — note the
    protect-range pattern (1:9) is preserved, which cbcs↔cenc allows;
  - per-recording nPVR keys on common-copy storage (§6).
- **Trust boundary:** the transcryptor and the packager are the only components that ever hold
  content keys — control-plane network, mTLS to KMS/CPIX, keys memory-only and zeroized (DRM-8/10
  apply verbatim). The delivery cache must treat transcrypted output as per-key-context
  cacheable (cache key includes the target key period), never cache-poison across contexts.
- **Harvest** copies encrypted bytes + key-period references verbatim by default (cheapest, keeps
  byte-identity); harvest-time transcryption to an asset-specific key is the option when an asset
  must not depend on the source channel's key history.
- **Retranscode** (§7.3) uses the same decrypt machinery; its clear intermediate exists only
  in-process inside the worker.

---

## 9. What MoQ changes (and doesn't)

- **Changes the edge, not the core.** SUBSCRIBE replaces LL long-poll/chunked-transfer; FETCH
  replaces catch-up/DVR manifest+GET; the catalog replaces manifests; relays replace CDN
  request-collapsing. The conditioner, grid, archive, timeline, harvest, FAST scheduler are
  untouched — provided B's seams exist.
- **The grid is the bridge:** group ID = segment number = storage key (TIME-7). An archive-backed
  FETCH handler is the MoQ twin of the origin shim; both compute locations from time. LOCMAF
  (MOQ-2) rides as alternate tracks in the same store.
- **Retrieval semantics improve:** start-over = joining FETCH; catch-up = standalone FETCH range;
  the EPG stays an out-of-band API (the timeline DB) in both worlds.
- **Open areas** (flag, don't block on): DRM practice over MoQ (MOQ-3 covers CMAF encryption
  survival), SGAI analogue (per-subscriber track switch at group boundaries), relay cache policy
  as the new "window" knob.
- **Sequencing:** ship B with HTTP; add the MoQ publisher (MOQ-1) off the same RAM ring; add the
  FETCH handler off the same archive; run HLS/DASH gateways indefinitely.

---

## 10. Recommendation

1. **Build the packager per REQUIREMENTS.md (Architecture A profile), but cut Architecture B's
   seams now:** `SegmentStore` (tiered, idempotent, coarse-evicting), `Timeline` (externalizable
   event log — the events already exist internally for DEMUX-10/TIME-6/AD-*), and stateless
   `View` manifest generation (already implied by OUT-6/`?nowMS`). These cost little in M0/M1
   (they are generalizations of OUT-2/OUT-4) and are the difference between "origin with a big
   ring" and "system."
2. **Target Architecture B** for the full system: write-through packed archive + Postgres
   timeline/catalog + stateless views + harvest-by-copy. Single-node deployments run the same
   binary with RAM+ring-file tiers and embedded timeline — A is B with local backends.
3. **Reject C as the core** (it inverts the design's strongest properties) but adopt its archive
   idea: retain top-rendition/contribution as retranscode source.
4. **Treat D (MoQ) as B's second edge**, not a fork: keep internal naming MoQ-shaped
   (track/group/object ↔ track/segment/chunk) so the relay/FETCH world is additive.
5. **Storage:** RAM ring → node ring-files → packed objects; evict whole packs; harvest by copy;
   no per-segment rows, no refcounts, no per-segment deletes. **Metadata:** timeline events +
   catalog in Postgres; manifests are pure functions of (grid, timeline, interval).
6. **VOD/FAST:** one asset conditioner, one asset store, FAST as virtual channels writing future
   timeline — packager-free.
7. **DRM:** encrypted archive (encrypt-on-write, deterministic IVs) with a transcryptor in the
   view/delivery layer for on-the-fly re-encryption; nPVR is common-copy entitlements over the
   shared archive, with per-recording keys via transcryption when required — private copies are
   out of scope.

### Open questions
- Pack granularity per track class (video 1–5 min vs audio/text 1 h?) and the pack index format
  (footer vs sidecar; the local spill pack's answer is a footer plus an `mfra` last, ADR-0009's
  2026-10-30 addendum) — prototype against MinIO and S3 lifecycle behavior; if the TAMS adapter is
  enabled, align TAMS flow-segment granularity to pack boundaries (§5.1).
- Origin shim vs packager-proxies-misses for the hot/warm URL namespace (and CDN failover config).
- HLS deep-DVR policy: delta-update playlists vs bounded catch-up playlists — device matrix decides.
- Transcryptor deployment shape: co-located with the origin shim vs a separate scalable fleet;
  CDN cache-key design per target key context (transcrypt-per-miss vs pre-transcrypt popular
  intervals).
- Key-period history durability/DR: it is now as critical as the media — snapshot/escrow policy
  and retention tied to longest-lived asset.
- Does the timeline event bus warrant Kafka/NATS at multi-node scale, or is Postgres
  LISTEN/NOTIFY + snapshots enough until proven otherwise? (Bias: boring first.)
- Archived-contribution ring (raw TS) as standard or per-channel opt-in (storage vs re-work value).
