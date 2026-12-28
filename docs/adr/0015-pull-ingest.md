# Pull ingest: `hls-pull`, `allowHosts`, and the `hls-program-date-time` anchor

**Status:** accepted — adds ING-15; amends ADR-0002 (its 2026-10-21 addendum adds
`hls-program-date-time` to the anchor hierarchy); refines ING-11, ING-12, MEDIA-2, GEN-4, GEN-7,
MON-11; shares ING-14's decode path; amended 2026-10-22 (#1285: an hls-pull input's silence
threshold is d/2 + 2·k·d), 2026-10-23 (#1314: the PDT anchor is stateless per
segment), 2026-10-24 (#1342: positions are judged on the origin's live edge, which moves PKG-5's
backstop on this anchor and adds ADR-0002's 2026-10-24 addendum), 2026-10-25 (#1343: the renderers
list what is closed, and DASH `manifest.mpd` is the SegmentTimeline document on this anchor) and
2026-10-26 (#1357: that document's delay is 2·d plus the cap) and 2026-10-31 (that delay is
2·d + T instead)

Every input the node had was pushed to it: UDP, RTP, SRT, Enhanced RTMP and CMAF-Ingest. An HLS or
CMAF origin, the most common shape a broadcaster publishes, could reach the node only through an
external relay. The #475 field trial used one: ffmpeg remuxed SVT1's HLS CMAF feed to MPEG-TS, tsp
paced it, and UDP carried it. That relay threw the source's timeline away, so every ffmpeg restart
cost a re-anchor. It carried one rendition of SVT's five, and its pacing made the stream choppy on all
five attempts of 2026-10-20 (#1241).

This ADR records the design of the native input that replaces the relay. It was designed against a
measured run, not against assumptions: the spike's record,
`docs/internal/hls-bridge-spike-2026-10-21.md` (#1245), which ran SVT1's whole ladder through an HLS
bridge into the CMAF-Ingest door for 4 h 03 m. The decisions are the PRD's (epic #1242,
`hls-cmaf-bridge`: its Constraints and F4–F11), the user's on #1246 and #1247, and the values the lead
accepted on #1246 under the user's standing grant. Each is attributed below.

## Considered options

- **Keep the relay** (ffmpeg → TS → UDP). Rejected: it loses the source's timeline, carries one
  rendition, and needs a pacing layer a CMAF source does not need.
- **Keep the bridge** (`hack/cmafposter -source hls` POSTing into the CMAF-Ingest door on
  `cmaf-ingest-tfdt`). It is the spike, and it works: 4 h with no shape refusal and an unchanged
  offset. Not the product path (user, 2026-10-21: the bridge comes first, as a measured spike): an
  operator whose upstream is an HLS origin should declare an input, with no relay process beside the
  node (PRD, user stories). It stays a `hack/` tool.
- **A native input reusing `cmaf-ingest-tfdt`.** Rejected (user, 2026-10-21): `cmaf-ingest-tfdt`
  keeps its meaning, a CMAF-Ingest door's inherited `tfdt`. A pulled source's positions come from its
  playlist's PDT, which is a separate claim with its own failure modes (behaviours 2 and 3), so it is
  a source of its own.
- **A native input with its own anchor** — chosen.

## Decision

### The input

- **`hls-pull` is a new input transport (ING-15, P1).** It names a master playlist URL, an optional
  `maxBandwidth` and an optional `allowHosts` list (PRD F4). P1, as SRT, eRTMP and CMAF-Ingest are
  (lead, auto-accepted on #1246).
- **What it pulls.** A declared track names its rendition by URI substring (`rendition:`), and the
  cap filters the declared tracks (user, 2026-10-21). So the input pulls every declared video track
  whose rendition's `BANDWIDTH` is at or under `maxBandwidth`, and every declared audio track in the
  selected renditions' `AUDIO` group. A rendition no track declares has no track to package under.
  Unset, the cap admits every declared video track, and the whole ladder's disk cost is the
  operator's to size with `segdirQuota` (user, 2026-10-21). A track binds by name, so `checkTracks`' `pid` rule does not
  apply to it (#1247).
- **One box reader.** The input feeds the CMAF decode path the CMAF-Ingest door uses (ING-14), so the
  two share one reader, and a segment is held to the door's per-fragment byte budget and refused for
  the door's reasons.
- **Out of scope** (user, 2026-10-21): DASH pull, encrypted HLS (`EXT-X-KEY`), LL-HLS parts, SVT's
  I-frame playlists (the node builds its own, #477), and ING-13 failover across two `hls-pull` inputs.
- **No new dependency** (NFR-9). Playlists are parsed with `Eyevinn/hls-m3u8` v0.6.5 and boxes with
  `Eyevinn/mp4ff` v0.59.0, both already in `go.mod`.

### The outbound-request policy

The node already dials out: an SRT input in `caller` mode connects to a host and port its own
configuration names (`internal/config/schema/input.cue`, `mode`). What is new is the node pulling
media on an input's behalf from destinations a **remote document** chooses: a master playlist names
media playlists, and a media playlist names segments and init segments. Without a rule, whoever
writes the playlist chooses where the node sends requests.

- **The rule** (user, 2026-10-21): playlists and segments must resolve to the master URL's scheme and
  host, or to a host the input lists in `allowHosts`. Anything else is refused `host-not-allowed`.
- **Its reach** (lead, auto-accepted on #1246): every request, and every redirect hop, must meet the
  rule. An `allowHosts` entry is a bare host name, matched on the master playlist's scheme at any
  port. Why every hop: a followed 3xx is otherwise a request no rule checked, and Go's default HTTP
  client follows up to ten of them without asking.
- **The master's own host** (lead, auto-accepted on #1246, raised on PR #1273) is matched the way an
  `allowHosts` entry is: on the master's scheme, at any port. The PRD says "the master URL's scheme
  and host" and names no port.

### The anchor: `hls-program-date-time`

- **A new `anchorSource` value** (PRD F5). A segment's position is
  `(tfdt + offset·timescale) / segmentDuration`, where `offset = PDT − tfdt/timescale` is taken from
  the playlist's `EXT-X-PROGRAM-DATE-TIME` and recomputed for every segment. Positions then count
  from the Unix epoch, as `cmaf-ingest-tfdt`'s do, and the timeline is an inherited one: the node
  numbers positions from the source's timestamps and never re-cuts a fragment.
- **Determinism.** Two nodes pulling the same playlist compute the same offsets and so the same
  positions, with no handshake. `open_origin_channel_anchor_nondeterministic` reads 0 on this anchor
  (ADR-0002's deterministic case).
- **Which channels may use it.** Only a channel whose inputs are all `hls-pull`; anything else is
  refused at config load (PRD F5). The other way round (#1247, lead, auto-accepted): an `hls-pull`
  input is refused under `cmaf-ingest-tfdt`, with a reason that names `hls-program-date-time`, and
  admitted under `arrival-time`, which numbers it on arrival and gives up determinism.
- **A declared format is required** (lead, auto-accepted on #1246), as on `cmaf-ingest-tfdt`, and
  refused at load the same way (`internal/config/load.go`, the `DeclaresFormat` case). It is the same
  inherited path, whose grid is built from `frameRate` and estimates nothing from the stream, and
  `FRAME-RATE` is optional in HLS.

**Behaviour 1: media follows PDT** (user, 2026-10-21; restated the same day, PRD F6). An inherited
timeline has no re-anchor: a unit's position is its shifted `tfdt` over d (`placedBy`,
`internal/timing/stage.go`). So after an offset step, media lands at its PDT position.

- A forward step leaves a gap of its own length, which the filler covers (user, 2026-10-23, on
  #1249): the k positions a track's media skipped are filled under a filler span as its media lands
  at the stepped position. A position holding some of the track's media is never half filler, so an
  audio track whose segments are not a whole number of d keeps the two positions the gap straddles
  concealed. Every other missing segment is the packager's gap, as before.
- A backward step drops the units for positions already published, counted on the input's
  dropped-units edge, until media passes the last published position. That holds for a step of any
  size within the cap, because the channel is judged on its origin's edge (the 2026-10-24
  amendment below, #1342).
- Neither re-anchors. Each step emits `pdt.offset-changed` with its size.
- A packager restart that keeps PDT and `tfdt` consistent produces no step at all.

**Behaviour 2: an off-grid PDT is refused** (PRD F7), with `pdt-off-grid`. Each segment is judged
by itself, with nothing carried from the segments before it (user, 2026-10-23, on #1314; the
amendment below). A refusal is never a quiet fallback to arrival time.

- **What it judges** (user, 2026-10-22, (b) on #1249, as #1314 restates it): a PDT that is not a
  whole number of the track's ticks within the PDT text's printed resolution (#1244's tolerance,
  user, 2026-10-21), on every track; and, on a video track, a PDT that is not within R of a whole
  number of d, R being that printed resolution plus one tick. The fixture's half-segment fault is
  the second.
- **Where a segment is placed.** A video segment's position is PDT / d. Within R of a whole d, its
  first unit is placed on that d, so text rounding never takes video off the grid the door judges.
  The units after it in the segment keep their `tfdt` spacing. An audio segment is placed at its
  own offset, PDT − `tfdt`, moved by what its session's video was moved (the 2026-11-25 amendment,
  #2354), and is judged against no d. A video track whose d is not a whole number
  of its ticks can place no segment on the grid, so every one is refused.
- **No state decides a position.** There is no track offset, no last accepted offset and no rejoin:
  every node places every video segment the same way from the same playlist, wherever it joined.
  Audio carries one thing, its session's latest video move (the 2026-11-25 amendment, #2354). A step
  is told when a segment's offset differs by more than R from the one placed before it in
  media-sequence order. Telling moves nothing. A step within R of a whole number of d is told as
  that many d, and a segment fetched after a later one (#1286) tells nothing.
- **A refusal is served, not idle** (#1314, superseding the user's B3 on #1249). The origin answered,
  so a `pdt-off-grid` refusal leaves no silence, as every door refusal does. Only real silence counts
  `idle`.
- **What a drift costs: a long video outage, not short gaps.** A drift is outside the contract (the
  amendment's first assumption), and nothing is snapped to absorb it. Video is placed while the
  printed drift is within R. It is refused from then until the drift has added up to a whole d,
  and it comes back only then. At R = 1 ms plus one 90 kHz tick, a PDT printed to the millisecond
  and a drift of 0.2 ms/s, the video goes out about 7.5 s after the drift starts, once the rounded
  text shows 2 ms (10 s if the origin truncates). It comes back after (d − 1.5 ms) / rate, or
  (d − 1 ms) / rate if the origin truncates: about 2.8 h at d = 2 s and about 4.4 h at SVT's
  3.2 s either way. Then it plays for about 15 s while the drift is
  within R of that whole d, and goes out again for the next d / rate. Its return is told as a
  `pdt.offset-changed` of +d. Audio plays throughout, at its own PDT moved by the last video move
  placed before the outage (the 2026-11-25 amendment, #2354). Each refused
  video position is the packager's gap, filled as any missing position is. The operator's signal is
  `open_origin_ingest_refusals_total{transport="hls-pull",reason="pdt-off-grid"}`, absent until the
  first refusal. Deadlines come from the drifted PDT.

**Behaviour 3: a playlist without PDT is refused** (PRD F8): at config load where that can be known,
and at runtime, with `pdt-missing` and the event `pdt.missing`, when PDT goes missing. A segment
listed with no PDT after a stamped one in the same read takes that stamp plus the `EXTINF`s between
(the 2026-11-25 amendment, #2360).

### The segment duration is the source's

On an inherited timeline the source sets the segment length. The node refuses a video fragment whose
boundary is not a multiple of d, so the node's d must divide the source's (PRD, "Known constraint").
SVT's fragments open every 3.2 s: a node at 3.2, 1.6 or 0.8 s takes every one, and one at 2 s would
refuse nearly all of them.

- **The default is the source's** (user, 2026-10-21, on #1246). On `hls-program-date-time` the schema
  gives `segmentDuration` no default. Amended 2026-11-25 (user, on #2362): nor on `arrival-time` with
  an `hls-pull` input, which takes the source's `EXTINF` at its first read the same way; a written
  value wins on either. Elsewhere it stays `"2s"` (`internal/config/schema/channel.cue`).
- **When it is read.** The channel stays unbuilt until the first playlist read. The read value is
  written into the resolved configuration **before the config digest is taken**, because
  `segmentDuration` is part of the digest (`internal/config/channel.go`). A restart that reads the same
  source gets the same digest. A source whose duration changed is a new Configuration, as an edit of
  `segmentDuration` is today (ADR-0004).
- **Refused at the first read** (lead, auto-accepted on #1246), each a reason on the refusals series:
  - `extinf-unequal`: the video `EXTINF`s are not all equal (PRD F6a); on `arrival-time` only when
    `segmentDuration` is left to the source, and the refusal asks for it (user, 2026-11-25, on #2362);
  - `segment-duration-off-grid`: a declared `segmentDuration` does not divide the source's (PRD F6a).
    One refusal at the first read replaces an `off-grid` refusal on nearly every fragment;
  - `rendition-unknown`: a declared track's `rendition:` substring matches no rendition;
  - `rendition-ambiguous`: it matches more than one.

  The channel stays unbuilt, and the read is retried at the reload pacing below, so an origin that is
  fixed needs no restart.

### Pulling

- **The join** (user, 2026-10-21, amending RFC 8216 §6.3.3's three target durations from the end): the
  live edge is joined at the newest listed segment, the one that has just ended. A packager's deadline
  is 2·d (#1244), so a join three target durations back would start late.
- **Reload pacing** (user, 2026-10-21, from the bridge's fix #1265; replaces F9's flat half-target
  reload, as the PRD first had it). The first reload aims at the next segment's expected end, its PDT plus its
  `EXTINF`. A retry after an unchanged load waits half the target duration (§6.3.4). The wait is
  clamped to [0, T], where T is `EXT-X-TARGETDURATION`. RFC 8216's whole target duration after a
  changed playlist is not followed: over SVT's 3.2 s segments under a 4 s target it slipped 0.8 s a
  segment, which was attempt 1's 16 s flap in the spike.
- **A segment that cannot be fetched** is retried until its position's deadline, then given up; the
  position goes to concealment or filler (GEN-4, GEN-7). A segment never served is counted on
  `open_origin_pull_fetch_failures_total`, not on the dropped-units edge (#1248, decision 6); that edge
  counts units that were fetched and not offered, among them late and repeated ones. Each fetch has a
  deadline derived from the segment duration, so a slow or hung fetch never blocks the channel and a
  late segment costs only its own position (NFR-3, ING-11). That
  deadline is the position's own and, for a segment still in time, is its request's only bound, its
  headers' included (user, 2026-10-23, #1325: a headers bound of T/2, 2 s on SVT, gave up answers
  that would have landed inside the 6.4 s a position has). A segment already past its deadline is
  requested once, its headers within T/2 and the whole within T, and counted late (#1286). A playlist request has no headers bound either: the whole within T
  alone (user, 2026-10-23, #1327; the bridge's bound). A dead origin's second attempt comes at
  T + T/2, 6 s on SVT, not T/2 + T/2, and idle detection, checked before each load, lands up to
  T/2 later.
- **A request with no headers after T/2 is hedged** (user, 2026-10-30, after the hls-pull
  pre-trials): an in-time segment's or a playlist's request is sent again on a new connection beside
  the first, which keeps the bound above; the first to succeed is used, the other cancelled, and
  `open_origin_pull_hedges_total{object,outcome}` and an info line name which answered. A failure the
  origin answered on the first request stands at once.
  In 4h53m without it, every logged failure was one request waiting for headers on the shared, reused
  HTTP/2 connection while the other tracks on it were served: 7 segments given up, 6 filler events.
  The 5 h run with it had 24 hedges, 7 answered on the new connection, and no outage.
- **The 2·d grace from a segment's end extends to `hls-pull`** (user, 2026-10-21, from #1266). Its
  units carry their duration, from the sample table and checked against `EXTINF`, so a position
  completes on its own last sample and a whole-segment fragment has 2·d past its end: 6.4 s on SVT.

### Idle and loss

- **Idle is per track** (user, 2026-10-21, #1271 question 1). An idle track goes to filler alone,
  counted on the refusals series as `idle`, and the input counts as gone only when every track is
  idle. This holds for the CMAF-Ingest door and `hls-pull` alike. In the spike, one track's 8 s
  silence rebound the whole input five times, and those five rebinds cost 142 of the run's 166 missed
  track-positions (#1271). It changes the door's shipped behaviour, so its head-against-base cost is
  shown before it merges. The door's change lands as its own task, #1271, not inside #1249 (the
  pre-dispatch check's call, posted on #1246). **An accepted limit** (user, 2026-10-22,
  on #1271): an idle
  track keeps its session while another track delivers. A sender that restarts that track alone with
  a header at a different timescale is therefore refused `timescale-changed` for as long as another
  track delivers, where the whole-input rebind used to clear it after 8 s. Its first fragment back
  also skips the wall-clock check, which runs once per session. #1251 watches for it.
- **Headers do not survive a rebind** (user, 2026-10-22, reversing the 2026-10-21 decision on #1271
  question 2). A rebind
  drops every track's CMAF header, as before, and the sender re-posts it: its fragments are refused
  `no-init` until it does. The 2026-10-21 decision kept each track's last header and assumed that a
  fragment that does not match it is refused, as today. No such check exists, because a `moof`
  carries no timescale, so a kept header would decode a returning encoder's fragments against a
  header it may have replaced. The spike's 35 `no-init` refusals were a rebound session holding no
  header, and per-track idle removes the rebinds that caused them.
- **The idle bound for a pulled source is 3 × `EXT-X-TARGETDURATION`** (user, 2026-10-21, #1271
  question 3), derived from the playlist: 12 s on SVT. It was meant to cover one failed fetch, the
  retry and the next segment. On the spike's record, the margin for that is thin or absent. SVT lists
  a segment from under 2 s to more than 5 s after its end, and the record has consecutive segments
  posted 8 s and 9 s apart with nothing lost between them. So one lost segment leaves a track quiet
  for at least 11.2 s, about 12.2 s on the record's 1 s stamps, which is at or past the 12 s bound.
  The user kept the bound after that sum was found (2026-10-21, on #1246, after the review of
  PR #1273), and it is an **accepted limit**. Under per-track idle, a spurious idle
  costs one track's idle event and its rejoin at the newest listed segment, which skips a segment
  listed beside it that was still in time: that position is filled or a gap, counted on no input
  series. #1251 watches for it. Two consecutive losses on one track
  (a-tal's 218566 and 218567 in the spike) go past it, and that track then goes to filler alone. The
  door's 8 s default (`sourceIdleTimeout`) stays for pushed sources.
- **The silence threshold is d/2 + 2·k·d, with k = ceil(EXTINF / d)**, on both anchors (user,
  2026-10-22, #1285, amending the 2.5·d of 2026-10-21, #1270). A pulled track is silent for one
  source segment between deliveries, and a source segment is k of the channel's d whenever d is
  pinned below the EXTINF or left to arrival-time's 2 s default. At k = 1 it is 2.5·d, so SVT on the
  PDT anchor with d unset keeps 8 s; SVT on arrival-time (k = 2) goes from 5 s to 9 s, and a 6 s
  source at d = 2 s from 5 s, which flapped on every delivery, to 13 s. The first read carries the
  longest EXTINF any selected video rendition of any input lists to the channel, so k is the first
  read's: it stays fixed until the pulled half is edited, the channel is declared again, or the node
  restarts, and a source whose EXTINF grows after it can flap again, never below 2.5·d. Every other
  transport, the CMAF-Ingest door included, keeps 2.5·d on a channel with no hls-pull input; a
  channel that pairs one with a pushed input is sized for the pull, as #175 sizes a mixed pair for its
  coarser leg. It stays an accepted limit: a lateness swing
  over the threshold less the EXTINF ((k + 0.5)·d where d divides it) between deliveries would trip
  it with nothing missed. The spike did not see such a swing on SVT, and #1251 watches for it.

### Names: reasons, series, events

- **Refusals** (PRD Constraints) go on `open_origin_ingest_refusals_total{transport="hls-pull",reason}`.
  The new reasons are `host-not-allowed`, `pdt-missing`, `pdt-off-grid`, `playlist-too-large`,
  `playlist-malformed`, `no-rendition-under-cap`, and the four first-read reasons above. Segments reuse
  the door's reasons (`fragment-too-large`, `fragment-malformed`, `box-not-allowed`, `not-sync-start`,
  `timescale-changed`, …), and an idle track is `idle`.
  - **Side effect, carried with them:** the series' help text counts "things a contribution door
    turned away" (`internal/monitor/collectors.go`). An `hls-pull` refusal has no door and no peer that
    pushed, so the help text and the runbook's reason table are amended in the change that first
    counts one.
- **Fetch failures** go on a new `open_origin_pull_fetch_failures_total{channel,input,object,reason}`,
  with `object` `playlist` or `segment` and `reason` the closed set `http-4xx`, `http-5xx`, `timeout`,
  `connect`. It counts what the origin failed to serve, and is never summed with refusals, as SRT
  caller rejections are kept apart (#272). It carries `channel` (lead, auto-accepted on #1246), where
  the PRD named `{input,object,reason}`: an input name is unique only within its channel, and every
  per-input series already carries `channel`.
- **Events** (MEDIA-2; user, 2026-10-21, on #1246):
  - `playlist.unreachable` and `playlist.recovered` are the existing `SourceLost` and
    `SourceReconnected` (`pkg/api/ingest.go`), with the name as their `Detail`. They drive the
    existing input-loss detector. `SourceLost` fires only when every track has been idle past
    3 × `EXT-X-TARGETDURATION` (lead, auto-accepted on #1246). One media playlist failing is counted on
    `fetch_failures` and on `refusals{reason="idle"}`, and its track goes to filler alone.
    `SourceReconnected` follows a `SourceLost` when a track delivers again, since the input is gone
    only while every track is idle. #1249 builds them in the session, which is not torn down for
    them: an idle track joins its playlist again at the newest segment, and a failed bind carries
    the same two names.
  - `pdt.offset-changed` and `pdt.missing` are new timeline event types, a frozen `pkg/api` addition
    under the developer guide's §3, built in #1249. **Their shape** (user, 2026-10-22, (c) on #1249):
    two per-track types in a family of their own, `pdt`, shaped as `SegmentConcealed` and
    `SegmentsMissing` are: `PDTOffsetChanged{ConfigID, Track, Position, Step, Changed}`, `Step` a signed
    `time.Duration` and `Position` the first position at the new offset, and
    `PDTMissing{ConfigID, Track, Detected}`. Each is appended once per transition: once per step per
    track, and `pdt.missing` once when a track's PDT goes missing and again only after it has returned.
    The input knows no `ConfigID`, so it tells each transition to the channel, which appends it under
    the Configuration it has open.

### Hostile input (ING-12)

Every playlist is bounded in bytes and in entries before it is parsed, with the bounds derived from
the channel's window (user, 2026-10-21); the derivation is stated where it lands. A malformed playlist
must not panic the channel or grow memory without bound. The playlist parser and the PDT arithmetic
get native fuzz targets beside the CMAF ones.

## What rests on samples

Three statements above stand on less than they may read as. Each is the user's decision either way,
so nothing hinges on the sample, but the evidence is what it is:

- **No programme data** (user, 2026-10-21). `hls-pull` carries no now/next. The node's now/next comes
  only from a TS multiplex's EIT (DEMUX-12, MON-5; `internal/monitor/doc.go`), and SVT's playlists were found
  to carry no `EXT-X-DATERANGE`, `emsg` or ID3. That finding is **one** v1080 media playlist read and
  **one** of its segments; no audio playlist or segment was read (spike record, "For #1246"). #1251
  grades the trial's check 5 (now/next) not applicable on this path.
- **The silence threshold's limit** (#1270) rests on one 4 h run, whose bridge log has 1 s stamps:
  arrival p99.9 5.4 s, maximum 8.4 s.
- **What an SVT packager restart does to `tfdt` and PDT** is `blocked-not-failed`: SVT did not restart
  in either attempt of the spike. By design behaviour 1 covers it, and #1251 records it if it happens.

## Consequences

- **ING-15** enters `REQUIREMENTS.md` (P1), with a note under the ING table.
- **ADR-0002's hierarchy** gains `hls-program-date-time`, and its 2026-10-21 addendum states the
  packager's-clock limit: a stepping PDT is followed, a drifting one is not corrected.
- **The CMAF-Ingest door changes too:** idle is per track. A rebind still drops every track's header,
  as before, since decision 3 was reversed on 2026-10-22
  (user, on #1271). The
  change is user-visible on a pushed source, so the door's head-against-base cost is shown before that
  task merges.
- **The implementing tasks** are #1247 (the transport and the anchor in config), #1248 (follow,
  select, fetch and decode, with fetch failures counted), #1249 (the PDT anchor, its refusals and
  events), #1271 (the door's idle scope; headers stay dropped on a rebind) and #1250–#1251 (the rig
  and the 24 h trial, graded on this path with check 5 not applicable).

## Amendment (2026-10-23, #1314): the PDT anchor is stateless per segment

The user reconstructed the drift problem and decided (2026-10-23, on #1314) to replace the
history-based offset rules: #1308's judging against the last accepted offset (PR #1310), #1309's
kept offset and frozen n (PR #1311, closed unmerged), #1249's B3 (refusals count as idle) and #1249's
lead decision 1 (an in-resolution offset keeps the previous one, which becomes "within R counts as
whole", decided per segment).

**Three assumptions.**
1. **The offset is constant.** PDT and `tfdt` come from one encoder and one clock, so a drift is
   outside the contract. The user verified the premise on 2026-10-23: an origin's PDT sits on the d
   grid. SVT's position is PDT / 3.2, and at k > 1 d divides EXTINF, which the first read enforces.
2. **Under a drift, determinism and no snap.** Gaps are allowed and the grid always holds;
   continuous video is given up.
3. **Edge cases are documented, not solved.**

**The rule** is behaviour 2's: a video segment at PDT / d within R of a whole d, else `pdt-off-grid`;
the units inside a segment by `tfdt` from its first; audio at its own offset moved by its session's
latest video move (the 2026-11-25 amendment, #2354); nothing else carried between segments decides
a position, beyond a derived PDT's stamp in the same read (the 2026-11-25 amendment, #2360). What does not depend on a node's history stays: both refusals and both
events (`api.PDTOffsetChanged`, `api.PDTMissing`, unchanged), a forward step filled and a backward
step's overlap dropped (behaviour 1), per-track idle at 3·T for real silence, SourceLost and
SourceReconnected, and the audio straddle concealed.

**Edge cases, documented and not solved.**
- **A drift** is a long video outage, with the numbers behaviour 2 gives. Audio plays at its PDT moved
  by the last video segment placed, and nothing else is moved.
- **An off-d fault** is refused for exactly as long as it lasts. The first corrected segment plays.
- **A `tfdt` reset under a continuous PDT** plays at once, since the PDT still lands on the grid. Its
  offset change is told at its size, and the channel fills nothing for it, since it is not a whole
  number of d.
- **A session started on a drifted origin** has its video refused while the PDT is off the grid
  (#1313).
- **1024-sample AAC rounding under a drift** (#1312) shows only under a drift, so it is outside the
  contract.
- **Audio PDT rounding drops frames, and A28 fires on it** (user, 2026-10-23, O1 on #1314: kept and
  documented). Each segment's PDT text is off its media by up to half its printed resolution, so
  the placements of two consecutive segments can differ by up to R, about 1 ms with a millisecond
  PDT. A segment placed early overlaps the one before it. Its first unit is behind what the track
  offered, so it is dropped, counted on the input's dropped-units edge and logged as `an hls-pull
  segment repeats media the track already offered`, as a backward step's overlap is. The repeat
  test has no tolerance. A segment placed late leaves a gap that the stage conceals. It happens
  wherever an audio segment is not a whole number of milliseconds. For 1024-sample AAC with a
  millisecond PDT and no drift, a probe of 1000 segments (PR #1316) counted:

  | Audio | d | dropped of offered | per 5-minute window |
  |---|---|---|---|
  | 48 kHz | 3.2 s (SVT's shape: 150 frames exactly) | 0 of 150000 | 0 |
  | 48 kHz | 2 s | 500 of 93750 | 75 |
  | 44.1 kHz | 3.2 s | 687 of 137813 | 64 to 65 |
  | 44.1 kHz | 2 s | 188 of 86133 | 28 to 29 |

  No window is empty on the last three shapes, so A28 (`OpenOriginMediaDiscardedContinuously`, five
  minutes held for 30 minutes) raises a ticket 30 minutes after such a channel starts and stays
  firing. The fixture prints PDT to the nanosecond, so no lane shows it.
- **A video-only input refused for a whole fault is not reported lost.** Its refusals are served, so
  no track goes idle, and its positions are the packager's gaps.
- **Two nodes can hold different media at a backward step's overlap.** The one piece of state that
  outlives a segment and touches media is `through`, the end of what the track has offered, which
  behaviour 1's overlap drop reads. It decides no position, only whether a unit is dropped. A node
  that saw the media before a backward step drops the overlap, while a node that joined after the
  step offers it, so the overlap positions carry the earlier segment's media on one and the later
  segment's on the other. The same holds for audio rounding: a node never trims the first segment
  it sees.
- **What is told can differ between nodes.** `last`, `judged` and `told` are kept only to tell a
  step against the segment placed before it in media-sequence order, and a segment fetched late
  (#1286) tells nothing. They move no media. A node that joined at or after a step tells nothing for
  it, and the positions that step skipped lie before that node's first segment, so the node fills
  none of them. A node that told the step fills them as behaviour 1 says.

## Amendment (2026-10-24, #1342): positions are judged on the origin's live edge

On the wall clock, a backward step of k put every later segment k·d past its deadline whenever
k·d plus the origin's listing delay passed the 2·d grace. That is k ≥ 2 on any origin, and k = 1 on
SVT, which lists a segment up to 6.6 s after its end. The track then stayed on filler until the
origin's PDT came forward again. The user chose option (c) on #1342: on this anchor alone, the
channel judges its positions on the origin's own edge. Every other anchor keeps the wall clock.

**The clock** (`internal/ingest/inputclock` `Frontier`). On every load, each track's follower records the end of
the newest segment listed (its PDT plus its EXTINF) and the instant that end was first listed. The
clock at t is the newest such end plus the time since it was listed. It never runs ahead of t and
never more than the cap behind it. It decides when a position is due, never where one is: positions
stay PDT / d (the 2026-10-23 amendment).

- **The cap** is min(3·T, window − 2·d): 3·T is the idle bound below, and window − 2·d keeps the
  newest segment inside the window a wall-clock client may still fetch. At SVT's T = 4 s it is 12 s
  (the user, 2026-10-24). An origin standing further behind is judged at the cap, and its later
  segments are late, as before.
- **The fallback.** A track's edge stops counting once the wall clock is the cap plus 3·T past it,
  and with no edge counting the clock is the wall clock. The trigger is the playlist's edge, not when
  a node first listed it, so two nodes holding the same newest playlist fall back at one instant.
- **Who reads it.**
  - The follower's deadline is moved by the lag.
  - The sink reads it through one view: the packager's backstop, the fill's floor and ceiling, the
    loss detector and presence's starvation. An arrival is stamped with its own track's reading of
    the clock at its arrival instant (the listings bounded by that track's handed record alone),
    from the listings as they stand when the sink processes it. A stamp on the view's minimum over
    every track aged a track's media by however long a sibling held the clock back. After a forward
    step, the fill then wrote the track's next position over media on its way. fillStep reads the
    view at the stepped unit's placement, and the rest read it on the tick. A track's stamp can sit
    above the shared reading, by at most a sibling's hold, and that only delays a verdict, with one
    exception. The loss detector's edge advances to the stamp, so its timeout clause can run up to
    the hold early for a sibling still on the held clock. A loss also needs presence's starvation,
    which is judged on the shared reading. On this anchor that starvation is the track's own: its
    silence, a missed deadline or its fill, never its position against its siblings' (decided by
    the user, 2026-12-03 (#2515)). So the ruling comes earlier only where LossTimeout is
    above the starvation threshold (not at the 2·d default). Even then it is never ahead of the wall
    clock, and never more than the cap ahead of the shared reading.
  - The redundancy arbiter judges its legs' silence on it.
  - The renderers do not read it. They read what the backstop ruled on it (the 2026-10-25
    amendment below, #1343).
- **A forward move waits for its media.** Each consumer bounds the listings by the newest media it has
  been handed, per track: that unit's own end and arrival, extrapolated as the listings are, so the
  record takes the lag a backward step adds as well as the one a forward step removes. So an origin's
  forward step reaches the backstop and fillStep only behind each track's stepped unit, and its
  skipped positions are filled, not concluded missing. A record counts only while its track's
  listing does, so a track that died behind holds the clock back no longer than its own edge counts.
  A track whose playlist keeps listing while its media never reaches the consumer (its segments 404,
  are late past the cap or are refused) keeps its record. It holds the view at that track's
  last-handed lag, at most the cap, for as long as its playlist moves. That delays verdicts and
  loses nothing.
- **It is not monotone.** A backward listing moves it back k·d at once. Every reader above tolerates
  that: the loss detector keeps its edge as a maximum, presence compares stored stamps, and the
  backstop and the fill only write less. A renderer does not, since a window or a gap mark must
  never retract, so the renderers read the backstop's rulings instead, which are never taken back
  (the 2026-10-25 amendment below).

**What it changes.**
- After a backward step of k within the cap, only the k repeated segments are dropped, or k − 1 when
  a track gives up the step's first repeat at its deadline (#1361). Nothing is late, silent or
  filled, and the channel runs k·d behind the wall clock until the origin's PDT comes forward or an
  outage outlasts the fallback.
- The same holds for an origin whose PDT runs behind the node's clock by less than the cap: it is
  delivered rather than left on filler.
- On a prompt origin, a missing position is judged, and filled, up to the listing lag later (at most
  T/2 of poll phase).
- A dead origin fills on the extrapolated clock as before. When the fallback fires, the clock jumps
  to the wall clock and the fill writes the jump in one tick.
- An origin that comes back still behind costs that lag again in filler, since the fill went on to
  the wall clock.
- When a lagged channel stops, the packager's stop closes its open span on the wall clock, so it
  records the Λ/d positions between the channel's clock and the wall clock as missing on the
  retiring namespace. Those positions were never the channel's to reach; what a renderer shows of
  them is a closed span: they are listed as gaps on the retired namespace (the 2026-10-25
  amendment below).

**Per-node state it carries.** The instant each edge was first listed, and each consumer's newest
handed unit. Neither places a position. The first moves a node's clock by its poll phase, at most
T/2, so a fetch that races its deadline can end differently on two nodes, as it can on the wall
clock. The fallback does not depend on either.

## Amendment (2026-10-25, #1343): the renderers list what is closed

On this anchor the channel's clock runs behind the wall clock by a lag that varies continuously. The
renderers drew their documents on the wall clock, so on a channel running Λ ≥ d behind, a missing
position's EXT-X-GAP mark ran up to Λ/d positions past what the backstop had ruled, and was taken
back when the lagged media closed the span (#21's `gap mode not match previous playlist`). The HLS
and image playlists listed Λ/d fewer segments than the window, which broke RFC 8216's 3·T at
`timing.MinimumWindow`. dash.js on `$Number$`, whose edge is the wall clock less 2·d, asked for
positions that did not exist yet. The user rejected publishing the lag, as a stepped value or in
whole positions (2026-10-24), and chose this (2026-10-25):

- **The record carries what the backstop ruled.** `api.Timeline.PublishResolved` is a checkpoint
  beside `PublishPackaged`, under the same rules: fenced, never regressing, keyed by Configuration
  and track. It holds the newest position the backstop has ruled missing; positions produced are the
  watermark's, and the newer of the two is what is closed. The writer publishes it on this anchor
  alone (`output.WriterOptions.Resolved`). It is seeded with the
  watermark at open, and moved by each backstop poll that rules a position missing, after the span's
  row. It reaches the renderers as `api.ManifestInput.ResolvedThrough`. This is a method on a frozen
  interface, taken under the developer guide's §3 with the user's decision. No lag value crosses
  `pkg/api`: the lag stays implicit in which positions the backstop, ruling on the continuous clock,
  has closed.
- **Every edge comes from what is closed.** An open span is extended to the ruling, not to a
  frontier on the view instant (`timing.MissingSegments`). The window is counted back from the
  newest position any track has closed, produced or ruled, and never from after the view instant, so
  it always lists the window and its 3·T. The top is the watermark or the ruled gaps, as before. A
  filled position is regenerated only up to what its track has closed. A ruling is never taken back,
  so neither end of a window and no gap mark retracts, and no separate hold is needed.
- **DASH serves SegmentTimeline on this anchor.** `$Number$` addresses positions from the client's
  wall clock, and no document can bound that by what is closed. So on this anchor `manifest.mpd` is
  the SegmentTimeline document `timeline.mpd` serves, which lists only what is closed. Every other
  anchor keeps `$Number$`.
- **Its delay is 2·d plus the cap** (the user, 2026-10-26, #1357; superseded by the 2026-10-31
  amendment below, which makes it 2·d + T). dash.js on this document asked for
  nothing past the last S element, but it keeps its latency on the wall clock, so at 2·d it held
  1.4 to 3.9 s of buffer and stalled across a 2·d backward step (#1356's lane). The document's
  `@suggestedPresentationDelay` is 2·d + cap, the cap being the Frontier's min(3·T, window − 2·d) at
  the largest T its tracks' playlists list (12 s on SVT, so the SPD is 18.4 s there). Before the
  first listing it is 2·d, which is the delay the lag then is. A manifest served in that window, on a
  silent origin at start or after a reapply rebuilds the stage with a fresh Frontier, still carries
  2·d. dash.js fixes its live delay once at load, so that one session keeps 2·d. The
  cap reaches the renderer as `api.ManifestInput.PresentationDelay`, read from
  `ingest.Frontier.Cap` through the node's `channel.Frontiers` table. It is a bound from the
  origin's T and never follows the lag, so the rule above that no lag value crosses `pkg/api` holds.
  `@timeShiftBufferDepth` already covers it, since it is the window plus the lag and the cap is at
  most window − 2·d.
- **Every other anchor is unchanged byte for byte.** No checkpoint is published, and every renderer
  falls back to the view instant as before.
- **Not changed.** `api.TimingLockAt` and `@publishTime` still take the view instant. Neither is an
  edge. A reconfiguration on a lagged channel opens its Configuration when its media arrives, so the
  positions it retires were closed before it opened. That is reasoned, not tested.

## Amendment (2026-10-31): the SegmentTimeline document's delay is 2·d + T (first T/2)

The user wants an hls-pull channel's DASH latency near the push anchors', whose delay is 2·d. The
cap that #1357 added was sized for backward PDT steps. A 5 h probe of SVT's playlists on air
(2026-10-31, 04:20Z–09:20Z, 5,625 segments) saw none, forward or backward, and no hole. What a player
waits on is the origin's listing lag: after a segment's end SVT listed it within 2.3 s at p50, 2.7 s
at p90 and 3.3 s at p99, with a tail of episodes up to 16.5 s.

- **The delay is 2·d + T/2** (the user, 2026-10-31). 2·d is the push anchors' delay. T/2 is what
  pulling adds to it: after an unchanged load the follower reloads at T/2, so a node may see a listed
  segment up to T/2 later. On SVT (d 3.2 s, T 4 s) it is 8.4 s, down from 18.4 s, and leaves 4.9 s
  after a segment's end for listing and fetch. `api.ManifestInput.PresentationDelay` now carries T/2,
  read from `ingest.Frontier.HalfTarget`, the largest listed T halved. It is still a bound from T
  that never follows the lag. Before the first listing it is zero, as before.
- **What it costs.** A listing later than that margin, or a backward step that stands the edge
  still for longer, stalls a dash.js player once. On the probe's tail a player at this delay would
  have stalled about five times an hour. dash.js 4.7.4 returns to its delay after a stall only with
  `liveCatchup` on, which it turns on by itself only for a low-latency stream
  (`availabilityTimeComplete=false`). Without it each stall adds to the player's delay for good.
  This document makes no low-latency claim and carries no `ServiceDescription` (the user, 2026-10-31).
  The repository's two dash.js pages, the field-trial portal and the player lane, turn
  `liveCatchup` on at 0.95–1.05× (the user, 2026-10-31). dash.js's default 0.5–1.5× sped a push
  channel's player to 1.26× and ran its d of buffer dry. A player elsewhere needs the same setting.
  The player lane on a backward step of 2·d now lets dash.js rebuffer across the step, and then
  holds it to a whole freeze window of clean play and to speeding up, where #1357 held it to no
  stall at all. One episode there fired `waiting` twice while the edge stood still.
- **HLS is unchanged.** Its players hold back three target durations from the newest listed segment,
  which RFC 8216bis sets as the least `HOLD-BACK` may be. hls.js keeps its defaults.
- **Later the same day: 2·d + T** (the user, 2026-10-31). The 24 h trial at 7070b0e7 served 8.4 s,
  and its portal's dash.js stalled 10 times in its first 3 minutes, for 0.02 to 0.41 s each, while the
  node counted no fetch failure. The user raised the delay to 2·d + T: 10.4 s on SVT, 6.2 s after a
  segment's end. `ingest.Frontier.HalfTarget` became `Target`, the largest listed T. The rest of this
  amendment stands, with T in place of T/2.
- **An operator can set it per channel** (the user, 2026-10-31). A channel's `presentationDelay`, when
  written, is the whole `@suggestedPresentationDelay` of both of its DASH documents, on every anchor,
  in place of the derived 2·d (+ T on this anchor). It is a live field like `hlsWindow`: a reload
  reaches the next manifest with no restart, and a player picks it up when it next loads. The loader
  refuses it below 2·d and above `window` less one segment, since a `$Number$` document's
  `@timeShiftBufferDepth` is the window cut down to whole segments and is never raised to the delay
  (#39). `api.ManifestInput.PresentationDelay` now carries it, less
  2·d, to the `$Number$` document too, so a push channel's delay is no longer 2·d unconditionally.

## Amendment (2026-11-25, #2357): a redirected master is a base, and an entry may name a domain

The 2026-11-24 feeds trial met a master that answers 307 to a token path on a CDN host that changes
per request (`cdn03`, `cdn19`, `cdn30` in four tries on one domain). The node followed the hop and
then resolved the master's relative rendition URIs against the configured URL, where they do not
exist.

- **The base is the URL the master was read from** (RFC 3986 §5.1.3). A master's rendition URIs
  resolve against the URL its final response came from, after every redirect hop, at the first read
  and in the session. A media playlist's segments still resolve against the URL the follower asked
  for; a media playlist that redirects on its own is not handled yet.
- **An `allowHosts` entry may name a domain** (the user, 2026-11-25). "A bare host name" under
  "Its reach" above now has a second form: an entry with one leading dot, `.example.com`, admits
  every subdomain of `example.com` and not `example.com` itself, as `NO_PROXY` reads it. It is
  matched, like a host, on the master's scheme at any port. A wildcard, a lone `.` and a second
  leading dot stay refused. Every request and every redirect hop is still judged by the rule.

## Amendment (2026-11-25, #2360): a segment with no PDT takes the stamp before it in the same read

The 2026-11-24 feeds trial met origins that print `EXT-X-PROGRAM-DATE-TIME` once per playlist, or
once in many segments (S4C prints 120 over 1,875). RFC 8216 lets a client extrapolate the rest by
`EXTINF`. Behaviour 3 refused every unstamped segment `pdt-missing`, so six of sixteen PDT feeds sat
on filler.

- **A derived PDT** (the user, 2026-11-25, on #2360): a segment listed with no PDT takes the PDT of
  the nearest stamped segment before it in the same playlist read, plus the `EXTINF`s between them.
  It is then placed by behaviour 2's rule like any other. A segment with no stamped segment before
  it in that read is still refused `pdt-missing`, and `pdt.missing` is told as before. Extrapolating
  backwards from a later stamp is not done.
- **Still stateless.** Nothing is carried between reads, so every node that reads the same playlist
  derives the same PDT. Two nodes that read at different moments agree as far as the origin's own
  stamps and `EXTINF`s do. The 2026-10-23 amendment's "nothing carried between segments decides a
  position" now reads: nothing outside the segment's own playlist read decides it.
- **Its R** (the user's option (a), 2026-11-25): the stamp's R plus half the printed resolution of
  each `EXTINF` summed into the PDT. A step is told when an offset differs by more than the larger R
  of the two segments compared. Printed audio `EXTINF`s are rounded (1024-sample AAC is no whole
  number of ms), so a run of derived audio PDTs drifts from the media by up to that sum, and the
  whole of it comes back at the next stamp. With R from the stamp alone, a 48 kHz feed stamped once
  in eight 2 s segments told a step of 1.7 ms at every stamp. Video stays exact, since its d is the
  printed `EXTINF`. No constant is added: the slack is read from the `EXTINF` text.
- **R is capped at d/2** (the user, 2026-11-25, on #2360): a derived segment's R is at most half the
  channel's grid segment, d being the channel's `segmentDuration`. `EXTINF`s printed to the whole
  second (`#EXTINF:4,`) add half a second each, so without the cap a few derived segments would hide
  a forward step of one d, and its position would be a gap, not filler. NPO 1 prints 73 such segments
  under one stamp; the cap binds there, and its reads agree to 0 ms, so it tells no step. Two side
  effects follow, both accepted by the user (2026-11-25, on #2360). Where the cap binds, a step of
  more than d/2 is told as a whole number of d, so one between d/2 and 1.5·d fills one position,
  and a step of d/2 or less is not told. A derived segment whose `EXTINF`s are printed to the ms or
  coarser is never refused `pdt-off-grid` for being off the track's ticks: its slack is at least
  half a tick, which is as far as a PDT can be from them. On video, where the cap binds, it is not
  refused off the grid either: R = d/2 places any PDT on the nearest d. A known limit, the same as
  base (the user, 2026-11-25, on #2355): a genuine step of X whose return arrives more than X − d/2
  late is read as loss. The limit is X − DriftTolerance (d/2 in production): below it `keptPace` in
  `internal/timing/reanchor.go` alone holds the step as a step; above it the misplaced read in
  `anomalous` (`internal/timing/evidence.go`) decides, with `keptPace` a second guard behind it.
- **An `EXTINF` that does not read exactly ends the derivation** (the user, 2026-11-25, on #2360):
  the segments after it in the read keep no PDT, and are refused `pdt-missing`, until the next
  stamp. Its value is not taken from the parser's float.

## Amendment (2026-11-25, #2354): audio is moved by what its video was moved

The 2026-11-24 feeds trial met an origin (`skynewsarabia`) that prints its video PDT in whole
seconds, one second before each 4 s grid line, and its audio PDT to the millisecond. Behaviour 2
put the video on the grid line, R being a whole second, and the audio at its own PDT, so the
channel played its picture 1.0000 s behind its sound for six hours.

- **The audio follows the video's move** (the user's option 2, 2026-11-25, on #2354). The session
  holds the move of the latest placed video position, how far behaviour 2 put that segment off its
  PDT. An audio segment is placed at its own PDT − `tfdt` moved by it, so the channel keeps the
  source's own A/V relation. A source whose video PDT sits on the grid moves nothing, as before.
  This is the one thing carried between segments, and it is carried for audio only; video stays
  stateless.
- **Renditions must agree** (the user, 2026-11-25, on #2354). A video rendition moved otherwise than
  another at the same position is refused `pdt-off-grid`, its detail naming the other rendition,
  since the audio follows one move. The session keeps the first move placed at each position, so a
  rendition behind is judged against the position it places, whichever is ahead (#2428's review). A
  position is kept while it lies within the input's playlist bound (the channel's window over d,
  plus three) of the newest placed, so a session keeps at most that many plus one, however long a
  rendition disagrees (#2428's second review). Which of two disagreeing renditions is
  refused still depends on order: the one that places the position second.
- **Audio waits for the first video placement** (the user, 2026-11-25, on #2354). An audio track on
  this anchor loads its playlist but joins it only once its session has placed a video segment, so
  its first segment is already moved. Its first join in the session, whether it waited or its
  first loads failed until the video placed, is at its earliest listed segment that, moved as the
  video was, ends after the start of the session's first placed video position and whose deadline
  has not passed, not at its newest, so audio and video start at the same position on every start,
  restart and redial (the user, 2026-11-25, option 2 on #2428: a restart scheduled from the
  operator page has no impact on viewers). A position whose deadline has passed cannot take audio,
  so an audio playlist that fails past it starts at the earliest position still in time, and none
  is fetched only to be dropped (#2428's fourth review). Since D-2536-1 (the user, 2026-12-05, on
  #2536, over declaring the late WARN in the lane), "in time" means a deadline more than the
  session's margin away: how long the fetch that placed the session's first video took on this
  node, its header, hedges and retries included, so a segment due sooner is skipped as one past its
  deadline is, even one the audio's own quicker fetch would have made, and an audio fetch slower
  than the margin can still land late, its units dropped and warned of. A later join, after idle, or a playlist
  that lists no such segment, joins at its newest as before. A session that declares no video track
  waits for nothing and is placed unmoved; an audio playlist
  that lists no PDT waits for nothing either, joins, and is refused `pdt-missing` (behaviour 3). A
  waiting audio track is served its
  playlist, so after 3·T it goes quiet without being counted `idle` or warned of. A wait whose
  playlist then fails is warned of and counted `idle` once, as any track is: only a counted silence
  is handled, so the wait's uncounted one is still owed its count (#2452). The input is
  still reported gone only when every track is quiet, so an origin that never serves the video
  is reported gone as before. On the arrival-time anchor an audio track likewise joins only once
  its session has offered a video unit (the user, 2026-12-03, B on #2528), since audio fetched a
  segment at a time could otherwise fill the anchoring stage's one hold for the channel before any
  video reached it. The video's first unit wakes it, and it joins its newest then, not at its next
  load T/2 on, so audio and video start at the same position, and stay there, on every start,
  restart and redial, as they did before it waited (the user, 2026-12-03, D-2528-4, as #2428's
  option 2 on this anchor); a resumed channel's catch-up keeps its own start (#2520).
- **A change of move is told as a step** (the user, 2026-11-25, on #2354). It changes the audio's
  offset, so behaviour 1 tells it on the audio track like any other step. An audio segment placed
  before its position's video takes the move in force then, the latest placed.
- **What it costs.** Two nodes that joined at different segments can place the same audio segment
  differently while the video is refused, under a drift for instance: each holds the last video
  move it placed. They agree again at the next video segment both place.
- **`open_origin_track_offset_seconds`** reads the audio's move off its PDT less the reference video's,
  so a channel whose audio follows its video reads 0 on both.

## Amendment (2026-12-03, #2520): a resumed channel catches up before it goes live

A node restarted over its volume rejoined the origin at its newest listed segment, so the downtime
was a closed missing span even while the origin still listed every segment it missed. A resumed
channel now fetches what the origin still lists from where its volume stops, then goes live (the
user's shape B1, D-2520-2).

- **Where it starts.** The stage build reads the lowest track's newest position on the volume, plus
  one. There is no catch-up for a taker (its predecessor still runs), a fresh channel, a track that
  holds nothing, or a run whose d, reference video or track set differ from the log's. A track's
  first join of the session starts at the latest of that position, the origin's oldest listed
  segment plus 2·d (D-2520-5), and the origin's edge at the rejoin less the window (D-2520-6). What
  the volume lacks below it stays a closed missing span. On the PDT anchor a segment's instant is
  its PDT. On the arrival-time anchor it is read off the load: the newest segment ends where it was
  loaded, each one `EXTINF` before the next, and the start is the segment that reaches the volume's
  newest position, which the sink drops as held.
- **It fetches at today's rate** (D-2520-4): one load, its segments back to back.
- **The clock is held while it runs.** On the PDT anchor the Frontier follows the lowest track's
  fetched end and the 2026-10-24 amendment's cap yields (D-2520-7). On the arrival-time anchor the
  channel's input clock is held back by the most any track's fetched media stands behind its
  listed edge, with no limit (D-2520-10). The deadline backstop, the fill, the arrival stamps and
  the follower's deadlines move with it, so a segment the origin still lists falls due as it is
  fetched and is never counted late. As the hold drops, the arrival stamps presence and the loss
  detector already keep move forward by as much as was let go (D-2520-16). Left where they were
  taken, a catch-up ending at once read its last hold as silence: every track missing and the next
  position filled. A track that stops is still caught a loss timeout after its last media.
- **The arrival-time map is kept** (D-2520-10). The map the log left is adopted without its
  half-segment drift test, and the catch-up's units are judged on it by PTS continuity alone,
  because they arrive a downtime late. A unit is the catch-up's by its own arrival, so one still on
  its way when the catch-up ends is judged as the rest were (#39). Nor does the 60 s plausibility
  clamp judge them (D-2520-15), so a downtime longer than a minute keeps the map too; a corrupt
  timestamp is still refused by the offset and continuity checks. A real step, a replay or an
  encoder signal is still a break, and once a re-anchor leaves the kept map its units are judged as
  any unit is. No Frontier is built on this anchor, so its renderers, its presentation delay and its
  own silence clauses are as before.
- **Where it ends** (D-2520-8, D-2520-12, D-2520-14). Once every configured track has fetched its
  listed edge, or one track's fetched media stands more than the window behind the origin's newest
  listed segment. A segment counts as fetched once its units have left the input's buffer for the
  channel: counted at the fetch, an origin faster than the channel ended the catch-up with that
  media still queued, and its positions were ruled missing (#39). Both are measured against the
  listing, not the wall clock. A start the window bound places is therefore not ended at once. A
  configured track that has not joined holds the end for at most the channel's lossTimeout from when
  every joined track reached its edge, and the clock waits for it as if it had joined at the first
  join's start. Once over, the catch-up does not start again in that build, and the cap applies
  again. What left the playlist by then is closed by the follower's existing "left the playlist"
  skip. A track first listed after the end joins at its newest, as before. A catch-up no track
  joined before the channel opened on its first media or its cold start never starts.
- **What a viewer sees** (D-2520-9). The downtime stalls, then the edge moves faster than real time
  until it reaches live. HLS and DASH `SegmentTimeline` documents list the catch-up as it is written.
  A DASH `$Number$` client asks for the wall-clock edge and is refused until the catch-up reaches
  it, as over a gap today. No renderer changes.
