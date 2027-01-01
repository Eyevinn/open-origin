### Added

- The SCTE-35 cues of a transport-stream input are stated in the manifests: `EXT-X-DATERANGE` in HLS
  and an `EventStream` (`urn:scte:scte35:2014:xml+bin`) in DASH. No segment boundary moves for a cue

### Changed

- `segdir/.state/timeline.db` is written at schema version 3. A node rolled back to v0.3.0 logs a
  WARN, keeps its timeline in memory and resumes each channel from the media on disk
