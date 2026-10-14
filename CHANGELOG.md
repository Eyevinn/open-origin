# Changelog

All notable changes to this project will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.0.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html)

## [Unreleased]

### Added

- `fluxpackr` ingests a UDP/RTP MPEG-TS feed onto a wall-clock grid and serves DASH and HLS
  from one shared CMAF segment set, configured by a CUE-validated file
- Pre-encoded ABR ladders, encoder restarts and resolution changes as new DASH Periods and HLS
  discontinuities, and a DVR window that spills to disk and survives `SIGKILL`
- Always-on channels: input-loss detection, switchover to an AVC and AAC slate on the same grid,
  cold start on slate, and a partial-GOP policy
- `/readyz`, a bearer-guarded control listener, a read-only operator page, SDT/EIT service
  information in `/api/streams`, alert rules in `deploy/alerts.yaml`, and a graceful drain
- `thumbnails: true` writes a channel's scrub-bar thumbnails: a 3x1 sheet of JPEG tiles every
  three tiles, from its lowest-resolution AVC or HEVC rendition, listed as a DASH
  `thumbnail_tile` AdaptationSet and an HLS image playlist (`EXT-X-IMAGE-STREAM-INF`)

### Changed

- `/preview.jpg` serves the channel's lowest-resolution video rendition, not the first declared one

[Unreleased]: https://github.com/Eyevinn/fluxpackr/commits/main
