# Changelog

All notable changes to this project will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.0.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html)

## [Unreleased]

### Added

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
- `/readyz`, a bearer-guarded control listener, a read-only operator page, SDT/EIT service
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

### Changed

- `/preview.jpg` serves the channel's lowest-resolution video rendition, not the first declared one
- HLS media and I-frame playlists list `hlsWindow` of the channel's `window`, by default 15
  segments; a segment older than that but inside `window` is still served
- A 33-bit PTS wrap continues the Interval instead of re-anchoring the channel
- A TS `discontinuity_indicator` re-anchors the channel when the step across it is not one frame
- A mid-run IDR cadence that no longer divides `segmentDuration` fails the channel, as it does at
  startup
- `/preview.jpg` answers 404 when the node runs no preview decoder and 422 for a picture it does not
  decode (10-bit, 4:2:2, MBAFF AVC), in place of 501 or 503
- An HEVC input whose SPS declares a coding tree block outside 16 to 64, or a picture size that is
  not a multiple of its minimum coding block, is refused at ingest like any SPS that does not parse
- A `segdir` spill pack ends in an `mfra` listing each fragment's first sync sample, so standard MP4
  readers can seek in it; packs written by earlier versions still read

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

### Security

- Built with the go1.26.10 toolchain, which fixes standard-library CVEs in `net/http`,
  `net/textproto`, `crypto/tls`, `crypto/x509` and `html/template`; `golang.org/x/net` is v0.61.0

[Unreleased]: https://github.com/Eyevinn/fluxpackr/commits/main
