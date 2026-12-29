# open-origin — Domain Language

The canonical ubiquitous language for open-origin. Glossary only — no implementation detail. Term IDs
like `TIME-1` refer to `REQUIREMENTS.md`; architecture rationale lives in `docs/adr/`. The timeline
and contribution terms are drawn in `docs/diagrams/domain-diagrams.html`.

## Language

**Conditioned CMAF**:
The single normative internal/storage format that every component produces or consumes — chunked
CMAF/fMP4 laid on the wall-clock grid, with GOP/IDR/timestamp-aligned renditions, per-track init
segments, and versioned URL spaces per configuration. Live ingest, VOD/asset ingest, FAST assembly,
and retranscode are all producers of it; DASH, HLS, and (later) MoQ are *views* over it. **Optionally**
encrypted at rest (per channel / deployment).
_Avoid_: "the media format", "our fMP4", "mezzanine" (that is retranscode *source*, not this)

**Wall-clock grid**:
The rule that segment N covers presentation time `[d·N, d·(N+1))` since the Unix epoch, giving a
constant `$Number$` template and immutable `availabilityStartTime`. The grid is **per-configuration**:
its `d`/framerate come from the active Configuration, numbering is continuous within a configuration
(including across filler), and a configuration change starts a new grid. Because the grid position is
also the storage key and the MoQ group ID, *wall-clock time, segment number, storage key, and group
ID are the same number*. The database stores the timeline, never the segments.
_Avoid_: "segment index", "sequence number" (when you mean the grid position)

**Configuration**:
The packaging identity of a channel: framerate, GOP/segment duration, track set, codec, and init —
and the grid these define. Carries a monotonically increasing `configID`, which is the versioned
storage namespace. A new configuration begins whenever any of these changes in a way that cannot be
absorbed inband — a framerate/duration change, a track added or removed, or an init-requiring codec
change. Two runs of content that differ only by an outage between them share one configuration.
_Avoid_: "profile", "format" (unqualified), "version" (that is the configID); NOT the operator-authored "Channel config" (that is the config plane, not media packaging)

**Interval**:
A maximal span under one Configuration held together by a single valid timing anchor (the PTS→grid
map) and a single at-rest encryption key. A new interval begins when the anchor breaks (a timestamp
discontinuity such as an encoder restart, DEMUX-10, even with the Configuration unchanged), when the
Configuration changes, or when the at-rest key is deliberately rotated (contiguously — no gap). Each
interval has a monotonically increasing `intervalID`, a start-time, and, once ended, a stop-time; it
carries the anchor and KID and is timeline metadata, *not* part of the storage key. A channel
restarted in process resumes its Configuration on a new interval, numbered past the ones before it,
and the renderers mark it as a re-anchor only when its anchor moved the map. An interval may
contain filler spans if the encoder stays alive through a brief input gap.
_Avoid_: "period" (a DASH rendering of a configuration), "session", "segment"

**Handover**:
The grid position at which a Configuration's numbering takes over from the one before it — its
earliest Interval's timing anchor. It is where the new Configuration's content starts and where the
previous one's stops, and it is a position on the *new* Configuration's grid; compared with the
previous Configuration's own positions it must first be restated on that grid. A handover is not an
end: the previous Configuration stays in the window as a **retired Configuration**. A re-anchor
inside one Configuration is a new Interval, not a handover.
_Avoid_: "takeover" (in prose), "switchover" (that is the live-to-slate fill, GEN-4), "cut-over",
"end" of a Configuration

**Retired Configuration**:
A Configuration a later one has handed over from, still within the window: its segments and init
remain in the store and may still be listed, bounded at the handover restated on its *own* grid.
DASH keeps it as a Period for one window; the HLS media playlists keep it for one `hlsWindow` (at
most the window) only when its `d` equals its successor's and drop it at the handover otherwise,
because an HLS media sequence number is a grid position and one playlist cannot list two grids. It
leaves the store one window after the handover.
_Avoid_: "old" / "previous" / "expired" configuration, "stale" (the store's word for a namespace it
sweeps)

**Filler span**:
A span of a channel served by the generator rather than by an ingest — typically the outage between
two Intervals of one Configuration, but *not* only that: a span also precedes the first Interval of a
channel that opened before its first ingest (GEN-5), and an outage that outlives the Configuration it
began under is one span of dead air recorded as a span per Configuration, because a span carries the
`configID` it is regenerable from. A span is open while *any* declared track is filled, so it covers
partial loss (`DEGRADED`) as well as whole loss (`FILLER`). In live it is materialised as slate
(hi264 or hi265 video + AAC, AC-3 or E-AC-3 silence, matching the configuration's parameter sets; AV1
has no in-process generator — `hiav1` is unpublished — so an AV1 channel is `DEGRADED` rather than
filled) as ordinary segments on
the continuous grid, so the live timeline is unbroken. When harvested to a VOD asset it is elided —
the real intervals are joined and the dead air removed. It is **not archived** — being a deterministic
function of the Configuration, it is regenerated on demand (live edge, catch-up views), so the archive
stores only real content. Distinct from a sub-segment glitch, which is concealed inside a segment.
_Avoid_: "gap" (a gap is frames a source never sent; a filler span is what the node fills), "slate"
(that is the *content*, not the span)

**Event**:
A semantic, scheduled span of a channel (e.g. a football match) with its own start and stop. An
overlay on the timeline — usually aligned to configuration/interval boundaries but distinct from them:
one Event may span several intervals or configurations.
_Avoid_: "interval", "configuration", "programme" (reserve for EPG entries)

**Timing anchor**:
The map from an interval's inbound media PTS onto the wall-clock grid, established when the interval
starts and re-established only when it breaks (a corroborated timestamp discontinuity, or a late
return) — never moving `availabilityStartTime`; an outage the encoder's timestamps run through keeps
it. It is what turns a relative encoder feed into an absolute grid position. It does not follow a
drifting encoder clock: the drift accumulates against the grid until the encoder's clock is fixed and
the channel re-anchored (ADR-0008, 2026-10-12 addendum). Its cross-node determinism is in
ADR-0002/0003. The **PDT anchor** is the exception: it holds no map at all.
_Avoid_: "sync point", "start offset"

**PDT anchor**:
The `hls-program-date-time` anchor source, open only to a channel of **pull ingest**: each segment
is placed by its own `EXT-X-PROGRAM-DATE-TIME` (a segment listed with none takes the nearest stamped
one's before it in the same read plus the `EXTINF`s between). A video segment lands at position PDT
/ d when its PDT is within the PDT text's printed resolution of a whole d and is refused as off the
grid otherwise; an audio segment lands at its own PDT moved by its session's latest video move, and
unmoved in a session whose input declares no video (ADR-0015). No state decides a video position: no
offset, no last accepted position and no rejoin places a segment (the previous offset is kept only
to tell a step), so every node places every video segment the same way from the same playlist
wherever it joined; audio carries only that one video move. A step in the PDT against the media's
own decode times is told as an event and moves nothing, and a drift is outside its contract, never
corrected.
_Avoid_: "PDT offset" for what places a segment (the offset is only what a step is told by), "rejoin",
"re-anchor" (the anchor never re-anchors)

**Origin-edge clock**:
The clock a channel on the PDT anchor judges its positions on, in place of the node's wall clock: the
newest segment end its origin's playlists list, plus the time since it was first listed, never ahead
of the wall clock and never more than a cap behind it (`inputclock.Frontier`). It decides only
when a position is due, for the follower's deadline, the packager's backstop, the fill and the silence
clauses; it places nothing. Every other channel's clock is the wall clock, less the age of the oldest
datagram still waiting in an input's socket queue and never more than window − 2·d behind
(`inputclock.Arrivals`), and so is this one's before its first playlist load and once no track's
listed edge is younger than the cap plus 3·T.
_Avoid_: "frontier" (the timing code's word for the wall clock's position less the deadline grace,
the edge a renderer predicts from), "lag" (how far the clock runs behind is never published)

**Resolved-through**:
The newest grid position the packager's backstop has ruled missing on a track, published per
Configuration and track beside the packaged-through watermark (`Timeline.PublishResolved`).
What is closed is the newer of the two, and a renderer lists what is closed rather than predicting it
from a clock; a ruling is never taken back, so no window end or gap mark retracts. Only a channel on
the PDT anchor publishes it.
_Avoid_: "ruled-through" (the decision's word for it; the code says resolved), "unresolved" (a
segment duration not yet read from the first playlist)

**Late return**:
A source back on the timeline it left off on, but later than those timestamps say — typically a
relay replaying from its buffer — on a new transport session after its SRT, UDP or RTP session was
lost. Because the session was lost, the return is marked, judged against the timing anchor, and
re-anchored into a new Interval when the anchor no longer places it. A source that comes back late
within one session (a silent UDP or RTP sender, a stalled Enhanced RTMP or arrival-anchored
CMAF-Ingest session) is not a late return: nothing marks it, and it is placed on the anchor it left.
_Avoid_: "late return" for a within-session stall; "restart" (an encoder restart is a new clock, a
late return the same clock arriving late)

**Reference video**:
The video track a channel marks `reference: true`, and with none marked the first video track it
declares, its inputs taken in name order. On `arrival-time` it alone moves the channel's timing
anchor, on every node and across restarts, and every other video rendition is judged against the
**band** it sets; it is read from the declaration, never from arrival, and its Configuration's row
states a marked one (TIME-8).
_Avoid_: "the anchoring leg" (after a fallback start another leg anchors, with no authority),
"master", "primary"

**Jitter**:
A keyframe's offset from its slot on the frame lattice, no more than half a frame of the grid's rate,
that does not last into the frame after it. Absorbed: the keyframe opens its boundary's position, and
no Interval opens (TIME-8, DEMUX-10).
_Avoid_: "noise" for one offset (the noise is σ over a track's offsets, frame to frame), "drift" (a
clock's rate off NTP)

**Jump**:
An offset under half a frame that lasts into the frame judged after its keyframe. It opens a new
Interval on that keyframe (TIME-8).
_Avoid_: "step" (past half a frame), "jitter" (an offset that does not last)

**Step**:
A frame more than half a frame off the lattice, early or late. On the **reference video** its keyframe
opens a new Interval; on another rendition it is judged against the **band** (DEMUX-10).
Not the PDT anchor's step, a PDT moved against the media's decode times, nor the packager's decode
step from one sample to the next.
_Avoid_: "jump" (under half a frame), "gap" (frames missing is not a step)

**Gap**:
Frames a source never sent, while the frame after them sits on the lattice. Never a step and never a
re-anchor; one long enough to be an outage is filled as a **filler span** (DEMUX-10).
_Avoid_: "hole" (the timing oracle's field name for it; a hole in a playlist is a missing segment)

**Band**:
On `arrival-time`, how far a rendition other than the **reference video** may sit from the
reference's map: its keyframes no more than half a frame early and less than one of its own frames
late. One placed inside it and then outside it for one segment is refused as missing data, its
positions filled, the channel's other renditions untouched (TIME-8; ADR-0012).
Not the noise band, 3σ of a track's frame-to-frame noise, nor the band of positions
a long `lossTimeout` leaves marked `EXT-X-GAP`.
_Avoid_: "tolerance" (the drift tolerance is half a segment), "sibling veto"

**Timing lock**:
The complete set of deterministic timing parameters a node must use to produce byte-identical output:
the Configuration's grid parameters (framerate, `d`) and audio-frame→segment mapping, plus each
Interval's timing anchor. In an HA cluster the leader establishes and publishes the lock and followers
adopt it verbatim; for CMAF-Ingest contribution it is inherited from the encoder.
_Avoid_: "timing config", "sync params"

**Archive**:
The durable shared store of completed Conditioned CMAF segments, written through from the packager
under grid-derived keys (`channel/{configID}/{track}/$Number$`). Idempotent by construction (same key
+ deterministic bytes), evicted coarsely by time, never per-segment and never refcounted.
_Avoid_: "cache", "DVR store", "recorder" (those name behaviours, not the store)

**Virtual (FAST) channel**:
A channel whose timeline is written ahead of time by a scheduler over pre-conditioned VOD assets and
ad pods, rather than by live ingest — yet **presented as a live stream** (dynamic manifests, a live
edge, wall-clock-gated segment availability). It reuses the Configuration/Interval/timeline machinery,
and its timeline may mix asset-backed and live intervals (e.g. VOD pre-roll → live event → VOD
post-roll). A uniform segment duration across its assets is advantageous, especially for live
insertion.
_Avoid_: "playlist channel", "loop" (a FAST channel is a scheduled timeline presented live, not a static list)

**Programme**:
An EPG entry — a titled time-range on the channel wall-clock, read from the channel's XMLTV file or
a generated hourly schedule (DEMUX-12) and recorded as a timeline overlay when it starts. Programmes
are the unit that recording rules target and that recordings are trimmed to. A semantic overlay like
an Event; distinct from a Configuration or Interval (which are about media format, not schedule).
_Avoid_: "show", "asset" (a Programme is a schedule entry, not the media)
_Avoid_ above all the American spelling: "program" is MPEG's word for a multiplexed set of
elementary streams — `program_number`, a single-program transport stream — and that sense keeps it,
unanglicised, because it is the standards' own. The two senses meet in the same files and sometimes
the same paragraph (`internal/config/channel.go`, `internal/monitor/streams.go`), so the spelling is
what says which one is meant: `programme` is the schedule entry, `program` is the multiplex. The
code depends on it: `pkg/api` spells the schedule entry `ProgrammeEntry` / `ProgrammeID` and puts
`programme.entry`, `programme` and `programmeID` on the wire, so every remaining "program" in this
repository is a standard's own: MPEG's multiplex, SCTE-35's `Program Start`/`Program End`
(0x10/0x11), or HLS's `EXT-X-PROGRAM-DATE-TIME`. Anglicising one of them — in `internal/demux/`, or
in "single-program transport stream" — does not merely read oddly; it removes the only thing that
tells the two apart.

**Recording**:
A durable, deletable copy-or-entitlement of a Programme's span, kept per recording rules while the rest
of the channel stays transient time-shift. Trimmed to the programme boundaries and usually rebased to a
zero-based presentation timeline. Realized either by **retaining the span in place** (durable tiers)
or **exporting** it (copy-out) to a recording store; common-copy (one shared copy per programme + per-user
entitlement rows), never a per-user media copy.
_Avoid_: "clip" (implies editing), "DVR" (that is the transient time-shift window)

**Catch-up**:
Viewing a past span of a channel after it aired — addressed by a Programme from the EPG, or by
time — through a view generated from the timeline over segments still held, with any filler span
in it regenerated rather than read back. Unlike a Recording it keeps nothing: what has left the
window or the archive cannot be caught up on.
_Avoid_: "catch-up" for a receiver delivering at once what it held through a network stall (that is
a burst)

**Thumbnail track**:
A derived, low-resolution image track for scrub-bar preview, opted into per channel
(`thumbnails: true`): JPEG tiles decoded from the IDRs of the channel's smallest video rendition,
one tile per about 10 s, three to a **sheet**, each sheet one object (DASH-IF tiled-thumbnail / HLS
image playlist). Distinct from an I-frame playlist (which scrubs video but yields no preview images).
Decoded in-process by hi264/hi265 behind the preview's permit; AV1 has no in-process decoder, and the
external avcodec path ADR-0014 names for it is not built, so a channel with no AVC or HEVC video has
no Thumbnail track. Archived like any track, slate tiles included. "Image track" is the same thing
named the way HLS and DASH name it (`EXT-X-IMAGE-STREAM-INF`, the image AdaptationSet), and the code
and the operator docs use both.
_Avoid_: "I-frame track" (different thing), "preview" (that is the monitor's single latest image)

**I-frame track**:
A derived video track the packager writes per rendition, whose segment at grid position *n* holds
that segment's first sample — an IDR, because every segment opens on one — with its own `TrackID`,
its own init, its own storage keys and its own packaged-through watermark. It exists so the HLS
ladder can carry an `EXT-X-I-FRAME-STREAM-INF` pointing at an ordinary media playlist marked
`EXT-X-I-FRAMES-ONLY`, rather than at byte ranges into the rendition's own segments. Its name is the
rendition's plus a fixed suffix, and a Channel config that declares that name is refused, because a
track name is a storage key. It is not a Rendition: no client plays it end to end, no
`EXT-X-STREAM-INF` and no DASH `Representation` names it, and it carries none of the packager-health
SLIs. Distinct from a Thumbnail track, which yields preview images and no video.
_Avoid_: "trick-play track" (that names both mechanisms), "keyframe track", "byte-range playlist"
(which is the design this one replaces)

**ChannelConfig**:
The operator-authored, declarative setup of a channel (its inputs, outputs, DRM, ad, and other
settings) — part of the CUE-validated **config plane**, built from templates, edited via UI, and
applied transactionally (validate → commit-or-rollback). Distinct from a media **Configuration**
(`configID`): a Channel config is control-plane and human-authored; a Configuration is runtime and
derived from the stream.
_Avoid_: "configuration" unqualified (ambiguous with `configID`), "profile", "settings"

**Restart-only field**:
A field of the node's configuration document that the node reads only when it binds or starts —
most of `listeners`, `logging` and `node`. A transaction or a reload validates and keeps it, applies
the rest of the document, and names it under `takes_effect_on_restart` instead of applying it; it
applies at the next start.
_Avoid_: "static setting", "immutable field" (it can be changed; it applies at the next start)

**Door**:
A node-level contribution socket a connection arrives on — the SRT, Enhanced RTMP or CMAF-Ingest
listener, plus its admission limits — shared by every channel on the node. An **input** is what one
channel declares; a connection is routed through a door to an input by a key it presents (an SRT
`streamid`, an eRTMP `app` plus stream key, a CMAF-Ingest path prefix). UDP and RTP inputs have no
door — each binds its own socket — and an SRT input in caller mode binds nothing, nor does a
**pull ingest**, which dials out.
_Avoid_: "listener" when you mean a door (the delivery origin and the control plane are listeners
too), "ingest endpoint", "port", "input" for the socket

**Pull ingest**:
An input the node fetches rather than one pushed to it: the `hls-pull` transport (ING-15), which
names an HLS master playlist and pulls its declared tracks' media playlists and CMAF segments from
the master's own host or from hosts its `allowHosts` names, and from nowhere else. Its segments
share the CMAF-Ingest door's decode path, yet it has no door: nothing connects to the node. A
channel takes at most one `hls-pull` input. The channel is held unbuilt until its first playlist
read, which decides the declared tracks it builds and, unless one is written, its segment duration,
on `arrival-time` as on the PDT anchor.
_Avoid_: "relay" or "bridge" (a process outside the node; the node itself pulls), "HLS ingest"
unqualified (the node takes no HLS pushed to it), "poller"

**Operator console**:
The web UI the node embeds (MON-3): a client page with no build step, served from the control listener
over its own JSON routes, where the operator reads stream and channel state, plays a channel from the
delivery origin the listener mounts under `/origin/`, and edits Channel configs and templates through the
Control API. It has no route of its own that changes anything.
_Avoid_: "portal", "dashboard" (a Grafana dashboard is a separate thing the node does not ship)

**Takeover**:
Replacing a running node with a new process on the same config and segdir without stopping it
(`serve --takeover`, ADR-0017, OUT-8): the running node passes its sockets over the **hand-off**,
goes on reading and forwards what it reads to the **taker**, which packages beside it with its writes
held until both have cut a position alike on every track forwarded; then the running node **seals**,
the taker takes each channel's **writer term** and answers, and the running node stops reading and
exits. Beside a restart's resume and mint: the taker writes on the same Interval, so no position is
a gap. Refused before the seal, the running node runs on.
_Avoid_: "handover" (a grid position), "failover" (there is no second machine), "restart"
unqualified (a restart stops the node first)

**Taker**:
The process a **takeover** starts, the one that replaces the running node. Before the seal it writes
nothing; a taker gone before it answers leaves the running node to take its writer terms back.
_Avoid_: "new node", "follower", "standby" (an input's redundancy role, ING-13)

**Hand-off**:
The connection a running node serves on `<segdir>/.state/handoff.sock` for one **takeover**, and what
crosses it: the sockets as descriptors and each channel's anchor first, then the forwarded reads, both
sides' cuts, the seal and the answer, under one protocol version both ends must share.
_Avoid_: "handover" (a grid position), "migration"

**Same-cut gate**:
What a takeover waits for before the **seal**: the running node and the **taker** cut the same reads
without the taker writing, and their cuts are compared position by position. The gate passes when both
have cut one position alike on every track that is forwarded, and refuses the takeover on a position
cut differently or when none agrees in time.

**Seal**:
The running node's word to the **taker** that it writes no more: sent only once every pack it had
open is committed, and carrying each channel's **writer term**, which the taker takes over only from
that one. A takeover is refused only before the seal; after it, one the taker does not answer is
taken back, not refused, and until the answer the running node only reads, forwards and packages.
_Avoid_: "freeze", "fence" (the term check is the fence; the seal is the message)

**Writer term**:
A channel's count of who may write it, held in the timeline's database where both processes of a
**takeover** read it. A process takes a term to write; a write or commit under a term another process
has since raised is refused before a byte reaches the file. A term, not a lease: it has no expiry.
_Avoid_: "lease", "epoch", "generation" (a Configuration's), "term" alone where another term is meant
