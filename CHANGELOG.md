# Changelog

All notable changes to this project will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.0.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html)

## [Unreleased]

### Added

- fluxpackr is released under the MIT License (`LICENSE`)
- `fluxpackr` ingests a UDP/RTP MPEG-TS feed onto a wall-clock grid and serves DASH and HLS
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
  `fluxpackr_pull_fetch_failures_total`
- `anchorSource: "hls-program-date-time"` places each segment by its `EXT-X-PROGRAM-DATE-TIME`, so
  two nodes pulling one origin publish the same positions; `segmentDuration` may be left to the
  source, and an off-grid or missing PDT is a gap (`pdt-off-grid`, `pdt-missing`)
- `schedule: xmltv: {file, channel, refresh}` gives a channel a planned programme schedule, by
  default hourly (`<channel> HH:00`); each programme is recorded on the timeline at its start,
  `fluxpackr_schedule_age_seconds` reports the last read's age, and an edit restarts no channel
- Know-your-input readings per video track: `fluxpackr_ingest_pts_residual_seconds`,
  `fluxpackr_ingest_frame_noise_seconds` and `fluxpackr_ingest_jumps_within_noise_total`; a broken
  tfdt chain or EXTINF sum logs a WARN and counts on `fluxpackr_output_identity_violations_total`
- `fluxpackr_ingest_dts_recurrences_total` counts a DTS that recurs inside the redundancy merge's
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
- `fluxpackr_pull_hedges_total{channel,input,object,outcome}` counts an `hls-pull` request sent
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
  is refused, filled as missing, counted on `fluxpackr_units_unanchorable_total` and logged once,
  and the channel goes DEGRADED
- A CMAF-Ingest channel weighs 1 against the node's admission budget, not 2
- On SRT, `fluxpackr_dropped_units_total{edge="ingest-demux"}` counts sequence gaps, not duplicates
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
- `fluxpackr_units_unanchorable_total` carries a `reason` label: `off-map` for the media it counted
  before, and `gop-off-grid`, once per track, for a channel failed on a keyframe interval that does
  not divide `segmentDuration`; `FluxpackrUnanchorableMedia` reads every reason but `gop-off-grid`.
  From the upgrade on, a query that does not sum over `reason` sees a new series, and a track still
  dropping media then fires the alert again under `reason="off-map"`, beside the old alert until
  that one resolves within five minutes
- During a drain every contribution door refuses a new session as `draining` (503 on CMAF-Ingest)
  and keeps its live ones, CMAF POSTs in flight included, until their channel stops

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
- On the eRTMP door a keyframe that opens new parameter sets on a held IDR's decode time opens the
  new Interval itself, as on every other door, instead of the IDR opening it under the old sets

### Security

- Built with the go1.26.10 toolchain, which fixes standard-library CVEs in `net/http`,
  `net/textproto`, `crypto/tls`, `crypto/x509` and `html/template`; `golang.org/x/net` is v0.61.0
- Built with the go1.26.11 toolchain, which fixes GO-2026-6859 in `net/http`, a header race in an
  HTTP/1 server whose request body is read through `MaxBytesReader`

[Unreleased]: https://github.com/Eyevinn/fluxpackr/commits/main
