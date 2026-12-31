# Changelog

All notable changes to this project will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.0.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html)

## [Unreleased]

Changes since the latest release are listed in [changelog.d](changelog.d/).

## [0.3.0] - 2027-01-01

### Added

- `open-origin serve --takeover` replaces a running node on its `node.segdir`: it takes the node's
  sockets and writer once both cut a position alike, with no gap on UDP, RTP or `hls-pull` input
- With `node.segdir`, the timeline is kept in `segdir/.state/timeline.db` (SQLite) and a restart
  projects it, keeping each Configuration, the Interval's anchor when the feed continues, and filler
- A restarted `hls-pull` channel catches up on the segments its origin still lists before it goes
  live; one INFO, `the resumed channel's catch-up ended`, gives its `reason`
- A start after a run that did not finish draining keeps the whole segments of packs left with no
  commit footer, counted on `open_origin_spill_segments_recovered_total`
- `open-origin validate -config <file>` runs `serve`'s loader on a document and exits 0 if it is
  accepted, 1 with the refusal; it needs no running node
- `GET /channels` on the public listener lists every channel's `id`, `state` and `programme` (now
  and next), with no credential
- Every answer on the public listener carries `Access-Control-Allow-Origin: *` and
  `Access-Control-Expose-Headers: Date, Open-Origin`, so a player on any page can read them
- Every answer on the public listener names the node's build in `Open-Origin`, as
  `v0.3.0, date: 2027-01-01` with the date of its commit
- `/api/streams` gives the serving process (`node.pid`, `node.started_at`), the last Restart's
  outcome (`node.restart`: `state`, `at`, `reason`) and each input's `carrying`
- `open_origin_ingest_udp_receive_buffer_bytes{channel,input}`, with one WARN naming the sysctl when a
  UDP or RTP input is granted less than the 4 MiB it asks for
- `open_origin_partition_held_by_commit{channel,track}` counts partitions the RAM ring keeps past its
  hot tail while their pack's commit has not settled
- `open_origin_track_offset_seconds{channel,track}` reads where the node put each track off the
  channel's timing reference, charted as the console's `trackoffset` series
- `hls-pull`'s `allowHosts` takes a domain with one leading dot (`.cdn.example`), which admits its
  subdomains and not the domain itself
- `pkg/api`: `IntervalDriftMeasured` (`interval.drift-measured`), `IntervalOpened.Drift`,
  `IntervalBoundary.Drift`, `SegmentsMissing.Unkept` and `DerivedJudgeFrames`

### Changed

- **Breaking:** the project is renamed from fluxpackr to open-origin: module `github.com/Eyevinn/open-origin`,
  binary `open-origin`, metrics `open_origin_*`, alerts `OpenOrigin*`, variables `OPEN_ORIGIN_*`
- An `arrival-time` channel with an `hls-pull` input and no `segmentDuration` takes the source's
  `EXTINF` at its first read, where it took 2 s; differing video `EXTINF`s are refused
  `extinf-unequal`, and `playlist-too-large` names the `window` that admits the playlist.
  Upgrading: a channel that relied on the 2 s default writes `segmentDuration: "2s"` (and its
  `window`) to keep its grid and window across the upgrade
- The console's **Restart** (`POST /api/node/restart`) starts `serve --takeover` and answers 202,
  where it drained and exited 75; a node that cannot be taken over answers 409 and runs on
- `listeners.srt.readTimeout` has no default: each SRT connection takes the `filler.lossTimeout` of
  the channel it routes to, where it was 30 s; a written value still applies to every route
- A `filler.lossTimeout` of 1 s or less is refused at load on a channel with a UDP, RTP or SRT
  input, whose demux marks a tear only after 1 s of silence
- With no spill tier, the window-fit WARN fires when every channel's window together projects past
  the memory the process can see (RAM or its cgroup limit), where it fired at 1 GiB per channel
- The seal of the open packs after a drain has a bound of its own, from each track's latest
  commit, and can run past `listeners.drainTimeout`, where it had what the drain left
- Every dynamic DASH manifest's `UTCTiming` is an `http-head` on the manifest itself and a
  `direct` with the document's time, where it named `time.akamai.com`
- A manifest held for a Configuration's or a programme's first segment waits up to 1.5·`d` plus the
  channel's `chunkDuration`, where it was 1.5·`d` plus 0.5 s
- A standby that redeclares a track with another kind, bandwidth, language, codec, resolution or
  channels, or declares one of them on one side only, is refused at load
- An input's arrival reading in `/api/streams` is `stale` after a quarter of its channel's
  `filler.lossTimeout`, at least 2 s, where it was 5 s
- A transport-stream input counts the frame in progress that a continuity break or a silence over
  1 s drops, on `open_origin_dropped_units_total{edge="ingest-demux"}`, with one WARN
- A hole inside a position logs one WARN per track and position, `packager: a hole inside a
  position; its media ends at the hole`, beside its units on `edge="packager"`
- A UDP datagram's arrival is the kernel's receive stamp, so a read stall is no longer an arrival
  gap; the fill also covers a silence ruled on inside the debounce, where it left a gap
- A parameter set over 65,535 bytes, the most an `avcC` or `hvcC` carries, drops its access unit
  on TS and is ignored on eRTMP (where the bound was 1 MiB), counted on `edge="ingest-demux"`
- An `hls-pull` input's requests before its first read are bounded at 8 s, where a declared
  CMAF-Ingest door's `sourceIdleTimeout` set the bound
- The CMAF-Ingest door refuses as `too-many-samples` a fragment of more samples than E-AC-3 carries
  in its `sourceIdleTimeout` (1500 at the default 8 s, at most 4096), where the bound was 4096
- On `cmaf-ingest-tfdt` a session's first fragment more than ⌈`window` ÷ `d`⌉ positions from the
  channel's clock is refused `tfdt-not-wallclock`, where the bound was 10,000 positions
- A channel waiting for every declared track's parameter sets holds its start grace and one
  segment of units (and its `window` with an `hls-pull` input) before it fails, not 4096 units
- `/preview.jpg` and thumbnail tiles refuse an HEVC access unit of more than 699 NAL units, and
  walk an AVC one up to `preview.maxPixels`/256 + 291, where both stopped at 1024
- SRT (gosrt v0.17.0): a caller-mode input asks for the same UDP receive buffer as the door, and a
  dial to a peer with no passphrase or another one fails, where it could connect
- SRT: a connection holds at most 8192 packets between arrival and delivery (43 Mbit/s at a `latency`
  of 2 s), and a `latency` above 65.535 s is refused, where it wrapped
- The effective configuration's CUE text is aligned as CUE v0.18 aligns it; no value changes

### Fixed

- A failover between two inputs on one clock no longer sends a unit twice when the lost input's last
  unit was still on its way to the packager
- A restarted `hls-pull` channel no longer moves its positions, or marks fetched ones missing, when
  its origin serves the catch-up faster than the node packages it
- A restart no longer packages again, with other bytes, a position the volume holds, and a
  position listed before a `SIGKILL` but in no pack is marked missing
- A position the volume refused or never wrote is marked missing when the RAM ring lets it go or
  at the process's last commit, where it stayed listed with no gap mark once gone
- A drain that overruns abandons the position each channel was building instead of serving it
  half-built, and a pack commit that lags past the hot tail keeps its partitions in RAM
- A position's deadline counts on the input's own clock while a datagram waits to be read
- A segment whose stored read fails partway aborts its response instead of ending as a short
  `200` a CDN could cache
- An airing programme's DASH `timeShiftBufferDepth` counts from the start of its first position,
  so a player starting it from its start no longer skips its first second or so
- A master playlist that redirects has its renditions read under the URL it redirected to, where
  the first read failed
- On `hls-program-date-time`, audio moves by what its video was moved when a PDT printed coarser
  than the grid moves the video, where it stayed and played out of lip sync
- On `hls-program-date-time`, a segment listed with no `EXT-X-PROGRAM-DATE-TIME` takes its PDT
  from the stamp before it in the same read, where it was refused
- On `hls-program-date-time`, renditions at different timescales are no longer refused
  `pdt-off-grid` for one PDT, and one listed a segment behind its siblings is no longer missing
- An arrival-time `hls-pull` channel whose audio arrives before its first video IDR no longer
  fails at its join, and an audio's first join no longer drops a segment late with a WARN
- An `hls-pull` audio that waits for its video past three target durations and whose playlist then
  fails is counted and warned of as idle
- On `arrival-time`, a video that returns later than the drift tolerance behind on-time audio is
  placed on the anchor in force, with one INFO, where the audio was left seconds off it
- An encoder that restarts with its audio ahead of its video keeps the audio on the video's map,
  where it took a map of its own and stepped inside a position at the break
- A track's first sample before its cadence is measured, and a lost head's one-unit run, last one
  declared frame in the `trun`, where they lasted one tick
- An RTP input measures its dropout edge from the highest sequence number received, as RFC 3550
  A.1 does
- A strict-start rejection of a track an active and a standby share names every leg it waited on,
  the active first, where it named the leg that sorts first
- During a reload whose stop of the old pipeline overruns, the channel reports that pipeline's
  state, where a rejected or stopped record could sit beside its LIVE content
- On `cmaf-ingest-tfdt`, a segment may hold several fragments or chunks. Every video fragment after
  its first was refused `off-grid`, while the channel said `LIVE`
- SRT: an encrypted caller-mode input receives through a relay that forwards the sender's key, such as
  SRT Splice, where the connection was closed (gosrt v0.17.0)

### Security

- An `hls-pull` master shows as its host alone in `/api/streams`' `endpoint` (`hls-pull://<host>`)
  and `reason`, a refused `url` drops its query, and logs name a request by its relative URI

## 0.2.0 - 2026-11-19

### Added

- A programme keeps its XMLTV `<sub-title>`, `<desc>`, `<category>` and `<icon>` on its timeline row,
  and the programme list serves them as `subTitle`, `description`, `category` and `icon`
- With `node.segdir`, recorded programmes survive a restart: each channel keeps them in
  `segdir/{channel}/.programmes.jsonl` and lists the ones still in its window again
- The console's **Restart** (`POST /api/node/restart`) drains the node as `SIGTERM` does and exits
  with status 75, for its supervisor to start the binary on disk again
- `pkg/api`: `ConfigurationOpened.ReferenceVideo` and `TimingLock.ReferenceVideo`
- `reference: true` on one video track marks the channel's reference video, whose IDR alone opens
  an Interval and which moves the timing map in place of the first declared video track; it is
  refused on more than one track and on audio, and setting or moving it is a new Configuration
- `node.timingInvariants: true` checks the timing stage's state after every unit and counts a
  broken invariant on `open_origin_timing_invariant_violations_total{channel,invariant}`, with one
  WARN; it is off by default and takes effect on restart
- `OpenOriginIngestResidualPastTwoMilliseconds` raises a ticket when a track's frames sit more than
  2 ms off their lattice slots for ten minutes
- Per-input transport readings, charted by the operator console:
  `open_origin_ingest_mux_delay_seconds` (a TS input's PTS less PCR),
  `open_origin_ingest_srt_rtt_seconds`, `open_origin_ingest_srt_recv_lost_total`,
  `open_origin_ingest_srt_recv_dropped_total` (the packets the receiver gave up on, the holes TSBPD
  skipped), and
  `open_origin_ingest_oneway_latency_seconds` from an RTCP sender report on RTP or a `prft` on
  CMAF-Ingest
- `open_origin_ingest_dts_repeats_total` counts the units an eRTMP input sends on its track's last
  decode time; the stage passes them on, and the packager drops an audio repeat, counted on
  `open_origin_dropped_units_total{edge="packager"}`, while a video repeat ends its position early
- `POST /api/config/validate` warns, on a channel that leaves `segmentDuration` to its `hls-pull`
  source, of the rules only the first playlist read checks; `/api/streams`' reason for a channel
  held as `awaiting_first_read` carries the read's last failure
- `/api/channels/{id}/events` takes `?exclude=<kind>,…` and `?limit=N` (the newest N), and answers
  `"truncated": true` when it left older events out; an unknown kind is a 400 naming the kinds

### Changed

- `open_origin_units_unanchorable_total` carries a `reason` label: `off-map` for the media it counted
  before, and `gop-off-grid`, once per track, for a channel failed on a keyframe interval that does
  not divide `segmentDuration`; `OpenOriginUnanchorableMedia` reads every reason but `gop-off-grid`.
  From the upgrade on, a query that does not sum over `reason` sees a new series, and a track still
  dropping media then fires the alert again under `reason="off-map"`, beside the old alert until
  that one resolves within five minutes
- During a drain every contribution door refuses a new session as `draining` (503 on CMAF-Ingest)
  and keeps its live ones, CMAF POSTs in flight included, until their channel stops
- `/preview.jpg` and thumbnail tiles decode under one permit per channel rather than one per node,
  and `open_origin_preview_failures_total` carries a `channel` label
- A declared `frameRate` below 20 fps, or one whose numbers overflow int64, is refused at load
- The SRT door asks for a 12,288,000-byte UDP receive buffer before it binds, takes the largest the
  OS grants, and logs both at INFO
- A unit on the decode time its track placed last, unless it opens new parameter sets, is refused
  and counted on `open_origin_pts_implausible_total` instead of reaching the packager as a sample of no
  duration; on eRTMP it is passed on and counted on `open_origin_ingest_dts_repeats_total`
- A channel on a millisecond clock with no declared `frameRate` is refused at load as
  `rate-naming-past-held` when its tracks would hold more units than the stage's 512 while it names
  the rate (three renditions and four AAC tracks at 29.97 fps), where it never started; declaring
  the format names the rate at once, and a track declared `codec: "ac3"` counts at its 1536-sample
  frame
- Two channel ids, or two track names on one channel, that the store writes as one path element
  (every character outside `A-Z a-z 0-9 . _ -` as `_`, so `news 1` and `news_1`) are refused at
  load and on reload, where they shared one configuration record and one pack directory
- `hls-pull`'s `allowHosts` compares host names without case and without one trailing dot, and an
  input keeps as many idle connections per origin host as it has tracks
- A segment whose decoder panics is counted `fragment-malformed` on `hls-pull` and logged at ERROR,
  as on CMAF-Ingest, where it was a WARN counted nowhere
- CMAF-Ingest counts as the input's loss only a chunked body cut inside a chunk and an HTTP/2 body
  that ends short of its `Content-Length`; a body complete by its framing that ends inside a box,
  after a `moof`, or after a `styp` with at most a `prft` or `emsg`, an HTTP/2 reset or dropped
  connection inside a fragment, and a POST cut or closed by the node's own drain are refused
  `fragment-malformed`
- `open_origin_av_drift_seconds` is not reported on a channel anchored on `cmaf-ingest-tfdt` or
  `hls-program-date-time`, where a unit's arrival is its whole object's and the reading was the
  fetch phase, not lip-sync
- On a programme path a request at or past the programme's end is held from that end and answered
  404 at the end plus `2·d` and the MPD's `@minimumUpdatePeriod`, so a DASH client sees the
  document turn static first; a delivery drain answers held requests at once

### Fixed

- On the eRTMP door a keyframe that opens new parameter sets on a held IDR's decode time opens the
  new Interval itself, as on every other door, instead of the IDR opening it under the old sets
- `open_origin_av_drift_seconds` reads the video's skew on its decode time, so a synced feed with
  B-frames no longer reads its reorder delay as drift and fires `OpenOriginAVDriftHigh`
- Audio stays on its video, and ladder renditions on their reference, after a timestamp step, a
  stall, a lost gap or a re-anchor, and at a start where the audio arrives ahead, where it could sit
  from a fraction of a second to the whole step off until the next re-anchor
- A ladder leg or IDR stamped, stepped or jittered by a frame or less, a jittered anchoring IDR and
  a reordered GOP's B-frames no longer cost the first GOP or a position; the start waits up to a
  segment for the reference video's IDR; and a reference that restarts or steps forward alone no
  longer leaves its siblings placed positions off it, uncounted: a leg ahead of its map waits for
  it, and one left behind is refused and counted on A26
- Media held across a break or a degraded start is placed, not dropped: a whole GOP of video at a
  stepped IDR's stall, about 3 s of audio after a realign, twice the step of audio following a
  backward step, a leading audio run (199 units, uncounted), and what a degraded start held before
  a jump; a format change held before the open no longer opens an empty first Configuration, and a
  degraded start also opens when a later held epoch is packageable
- Whole-millisecond feeds on 15,360 or 12,800 Hz clocks, and a millisecond clock with no declared
  `frameRate`, lock the rate they carry instead of faulting the channel or locking a wrong one (40,
  50 or 45.45 fps for a 30 fps feed)
- Media on a new anchor carries its Boundary, so the DASH Period or HLS discontinuity it opens is
  no longer missed after a re-anchor on reordered video, two judged jumps within one audio lag, a
  sibling left outside the band, or on a 1 kHz clock with B-frames, and a held keyframe no longer
  opens a second Interval; an encoder's frame-rate change re-anchors on its new grid with its
  current parameter sets, where an out-of-band parameter-set epoch kept the old grid
- A CMAF-Ingest or `hls-pull` channel whose `tfdt` restarts at 0 is no longer unwrapped as a 33-bit
  TS timestamp, which held placement or anchored the new Interval whole wraps off; a channel with a
  UDP, RTP or SRT input still unwraps
- A track added after a degraded start opens its Configuration at the video's next random-access
  point that opens a position, instead of at the added track's first unit, which cut every video
  track's position short there; the added track's units before it are dropped and counted on the
  sink edge
- Under splice a lost head's or a spliced tail's slate ends where the next media starts, where it
  could overlap it by up to a frame on a ladder, a double-rate leg or a millisecond clock
- On a millisecond clock a lawful AAC head is no longer recorded concealed every 64th position
- Five or more Intervals opening inside one position no longer count a seam on
  `open_origin_output_identity_violations_total`
- An `hls-pull` channel that leaves `segmentDuration` to its source keeps its packs and resumption
  record across a graceful restart, where the startup sweep deleted them and it came back with an
  empty window
- An idle `hls-pull` rejoin on a frozen playlist no longer fetches its newest segment again every
  three target durations
- A redundant pair's standby that flaps no longer fills the channel's tracks while the active
  carries, and on a split ladder an active lost while a sibling carries has its tracks filled at
  once
- A contained panic at a trunk edge ends that input's session, which reports the source lost and
  rebinds, instead of stopping a single-input channel with no reason given
- A reconfiguration whose close of the old Configuration or open of the new one fails reports the
  channel's content STOPPED to the state gauge, `/api/streams` and the log, instead of leaving LIVE
- A stop asked as a restart's backoff ends no longer builds a new chain or counts a restart
- The node log keeps logging timeline events after a resume writes more than 64 rows at once
- A live edit of a channel's `schedule` keeps `/api/streams`' programme block, the schedule-age
  series and the origin's next programme on the held schedule until the edited one is read, where
  they went blank for up to 30 s
- A programme path cuts its media at the programme's end once the programme's start or end has
  left the window, instead of serving the last position whole
- The catch-up route's `segments_missing` no longer grows with time for every programme after a
  Configuration that ended with positions missing

### Security

- Built with the go1.26.11 toolchain, which fixes GO-2026-6859 in `net/http`, a header race in an
  HTTP/1 server whose request body is read through `MaxBytesReader`
- Built with the go1.26.12 toolchain and `golang.org/x/net` v0.64.0, which fix GO-2026-7037,
  GO-2026-7039, GO-2026-7049, GO-2026-7051 and GO-2026-7052
- mp4ff v0.65.0, hi265 v0.6.2 and hi264 v0.12.2: hi265 refuses an HEVC slice whose QP is outside
  0 to 51, where it panicked, so `/preview.jpg` and thumbnails answer `decode` for it, not `panic`

## 0.1.0 - 2026-11-06

### Added

- open-origin is released under the MIT License (`LICENSE`)
- `open-origin` ingests a UDP/RTP MPEG-TS feed onto a wall-clock grid and serves DASH and HLS
  from one shared CMAF segment set, configured by a CUE-validated file
- SRT, eRTMP and CMAF-Ingest doors (`listeners.srt`, `listeners.rtmp`, `listeners.cmafIngest`)
  route by an input's `streamid`, `app` and `streamKeyRef`, or `path`; a rotated SRT or eRTMP
  key ends the sessions it admitted, and a refusal reason logs once per route, then once a minute
- HEVC video and AC-3 and E-AC-3 audio, packaged beside AVC and AAC (a track's `codec` may state
  `"hevc"`, `"ac3"` or `"eac3"`); Dolby is filled only as AC-3 2.0 192k or E-AC-3 5.1 384k
- Hot/standby input redundancy on any transport: an input with `role: "standby"` is connected and
  metered beside the active and takes over when it fails, and `switchBack` says when it hands back
- Pre-encoded ABR ladders, encoder restarts and resolution changes as new DASH Periods and HLS
  discontinuities, and a DVR window that spills to disk and survives `SIGKILL`
- Always-on channels: input-loss detection, switchover to an AVC or HEVC video and AAC or Dolby
  audio slate on the same grid, cold start on slate, and a partial-GOP policy
- `/readyz`, a bearer-guarded control listener, an operator console, SDT/EIT service
  information in `/api/streams`, alert rules in `deploy/alerts.yaml`, and a graceful drain
- `thumbnails: true` writes a channel's scrub-bar thumbnails: a 3x1 sheet of display-aspect JPEG
  tiles every three tiles, from its lowest-resolution AVC or HEVC rendition, listed as a DASH
  `thumbnail_tile` AdaptationSet and an HLS image playlist (`EXT-X-IMAGE-STREAM-INF`); its
  `window` defaults to the image playlist's minimum (`"94s"` at `"2s"`) and may not be set below it
- `periodPolicy: "interval"` opens one DASH Period per Interval, so a re-anchor starts a Period of
  its own; the default, `"configuration"`, keeps one Period per Configuration
- Every media segment carries one `prft` box before its first `moof`, stamped
  `availabilityStartTime` + `tfdt`
- `pkg/api`: `MediaUnit.SignalledDiscontinuity`, `IntervalOpened.PeriodPolicy`, and the
  `PeriodPerConfiguration` and `PeriodPerInterval` constants
- An ERROR line names each recovered `/preview.jpg` or thumbnail decoder panic
- An `hls-pull` input pulls an HLS CMAF origin's ladder itself (`url`, `maxBandwidth`,
  `allowHosts`, a track's `rendition`), at most one per channel; the channel is held out as
  `awaiting_first_read` until its first read of the origin is applied, and fetch failures count on
  `open_origin_pull_fetch_failures_total`
- `anchorSource: "hls-program-date-time"` places each segment by its `EXT-X-PROGRAM-DATE-TIME`, so
  two nodes pulling one origin publish the same positions; `segmentDuration` may be left to the
  source, and an off-grid or missing PDT is a gap (`pdt-off-grid`, `pdt-missing`)
- `schedule: xmltv: {file, channel, refresh}` gives a channel a planned programme schedule, by
  default hourly (`<channel> HH:00`); each programme is recorded on the timeline at its start,
  `open_origin_schedule_age_seconds` reports the last read's age, and an edit restarts no channel
- Know-your-input readings per video track: `open_origin_ingest_pts_residual_seconds`,
  `open_origin_ingest_frame_noise_seconds` and `open_origin_ingest_jumps_within_noise_total`; a broken
  tfdt chain or EXTINF sum logs a WARN and counts on `open_origin_output_identity_violations_total`
- `open_origin_ingest_dts_recurrences_total` counts a DTS that recurs inside the redundancy merge's
  window
- `GET /channels/{channel}/programmes` lists a channel's recorded, airing and next programmes within
  its `window`, and `/channels/{channel}/programmes/{from}/…` serves the channel's DASH and HLS
  documents over one programme, rebased to zero: an HLS EVENT playlist that closes with
  `EXT-X-ENDLIST` and a DASH MPD that turns static at the programme's end plus `2·d`; no media is
  served past its end, and an off-grid end is trimmed where it falls
- `presentationDelay` sets a channel's DASH `@suggestedPresentationDelay`, between `2·d` and
  `window` less one `segmentDuration`, and a reload applies it; unset, it is `2·d`, plus the
  playlists' target duration on an `hls-program-date-time` channel
- `prometheus: {url}` names the Prometheus server the operator console draws its trends from
- The operator console on the control listener shows each channel's status, picture, inputs,
  tracks, programme timeline, recent events and trends, plays it through `/origin/*` (DASH or
  HLS), and edits a channel's or template's CUE through `GET /api/config/channels/{id}`,
  `GET /api/config/templates/{id}` and the `evaluated` read beside each
- Console routes under `/api`: `/channels/{id}/events`, `/channels/{id}/schedule`,
  `/channels/{id}/catchup`, `/channels/{id}/series` and `/node/series` (trends, queried from
  `prometheus.url`)
- `open_origin_pull_hedges_total{channel,input,object,outcome}` counts an `hls-pull` request sent
  again on a new connection when the first has no response headers after half the target
  duration; a failed fetch's log line names its stage and its connection
- `pkg/api`: the `PDTOffsetChanged` and `PDTMissing` events, `Classification.JudgeFrames`,
  `ManifestInput.ResolvedThrough` and `PresentationDelay`, and `Timeline.PublishResolved`

### Changed

- `/preview.jpg` serves the channel's lowest-resolution video rendition, not the first declared one
- HLS media and I-frame playlists list `hlsWindow` of the channel's `window`, by default 15
  segments; a segment older than that but inside `window` is still served
- A 33-bit PTS wrap continues the Interval instead of re-anchoring the channel
- A TS `discontinuity_indicator` on the PCR PID re-anchors the channel when the step across it is
  not one frame; on any other PID it is only an expected continuity-counter jump
- A mid-run IDR cadence that no longer divides `segmentDuration` fails the channel, as it does at
  startup
- `/preview.jpg` answers 404 when the node runs no preview decoder and 422 for a picture it does not
  decode (10-bit, 4:2:2, MBAFF AVC), in place of 501 or 503
- `/api/streams` and the operator page take `programme.now` and `next` from the channel's
  schedule, not from the input's EIT
- A keyframe up to half a frame off its segment boundary opens that segment instead of losing the
  position; source timestamps are not rewritten
- Only the first declared video track moves the channel's timing map; a leg that leaves it mid-run
  is refused, filled as missing, counted on `open_origin_units_unanchorable_total` and logged once,
  and the channel goes DEGRADED
- A CMAF-Ingest channel weighs 1 against the node's admission budget, not 2
- On SRT, `open_origin_dropped_units_total{edge="ingest-demux"}` counts sequence gaps, not duplicates
- An HEVC input whose SPS declares a coding tree block outside 16 to 64, or a picture size that is
  not a multiple of its minimum coding block, is refused at ingest like any SPS that does not parse
- A `segdir` spill pack ends in an `mfra` listing each fragment's first sync sample, so standard MP4
  readers can seek in it; packs written by earlier versions still read
- An unset `window` is `"4h"` on a node running with a disk tier (`node.segdir`) and `"60s"`
  without one, so an hourly programme stays playable from its start
- A config edit through `/api/config` changes a member in the top-level field that declares it,
  refuses one declared in two, and a delete removes the emptied field; a `prometheus.url` with a
  query or fragment is refused
- The operator page is a client console: `GET /` serves it and the form routes
  `POST /config/channels/{id}` and `POST /config/templates/{id}` are gone, as is `/ui.css`; it edits
  through the `/api` routes

### Fixed

- A hidden timestamp step that leaves IDRs off their segment boundaries re-anchors at the next
  IDR, on one leg or a mixed-rate ladder, instead of losing every later position
- A re-anchor out of filler no longer puts `EXT-X-DISCONTINUITY` before an already-listed segment,
  and an in-process resume whose timing moved is marked as a discontinuity
- I-frame playlists restate `EXT-X-MAP` after each `EXT-X-DISCONTINUITY`
- HLS `AVERAGE-BANDWIDTH` no longer freezes or wraps once a rendition has delivered 9.2 Gbit
  (about 26 minutes at 6 Mbit/s)
- A duplicate TS packet (same continuity counter, same bytes) is dropped, not fed to the PES twice
- On a PMT PID shared by several programs, only the PAT-selected program's PMT is followed
- A `segmentDuration` whose positions would begin at no whole nanosecond is refused at load,
  naming the nearest writable one
- `/preview.jpg` refuses an HEVC stream whose coding tree block is outside 16 to 64 instead of
  hanging the decoder
- An audio frame that repeats its predecessor's decode time is dropped

### Security

- Built with the go1.26.10 toolchain, which fixes standard-library CVEs in `net/http`,
  `net/textproto`, `crypto/tls`, `crypto/x509` and `html/template`; `golang.org/x/net` is v0.61.0

[Unreleased]: https://github.com/Eyevinn/open-origin/compare/v0.3.0...HEAD
[0.3.0]: https://github.com/Eyevinn/open-origin/releases/tag/v0.3.0
