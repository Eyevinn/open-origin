// Package transcode owns the optional conversion of media and the process
// boundary in front of it: the api.Transcoder implementations, the ffmpeg
// subprocess backend, the go-gst backend behind a build tag, and the supervision
// those subprocesses need — restart with backoff, crash-loop detection, orphan
// reaping, child resource limits, and a defined degradation when the backend is
// unavailable (TRANS-1..3, OPS-2).
//
// The interface's honest difficulty is stated where it lives: passthrough
// operates on api.MediaUnit, while a subprocess consumes and produces encoded
// byte streams or raw frames. This package owns that serialization and
// format-negotiation surface — pixel format, the GOP-alignment contract, and
// parameter-set re-extraction on the way back — rather than pretending a
// subprocess fits a chan MediaUnit signature unchanged (TRANS-1).
//
// It does not own ABR. Packaging N pre-encoded renditions into one ladder is
// internal/packager's core work and never touches this package; only a
// transcode-*generated* ladder does (PKG-7 versus TRANS-4). Reading this
// backwards is the mistake that turns an optional plugin into a runtime
// dependency. It does not own the core's purity either: no cgo reaches the
// default build, and every backend that needs it stays behind a build tag or a
// process boundary (NFR-7, NFR-9). And it does not own the real-time path — a
// transcode is a worker-role job, off the packager's critical path (ADR-0013).
//
// Governed by: TRANS-1..4, PKG-6, PKG-7, GEN-1, OPS-2, OPS-4, NFR-7, NFR-9,
// MON-13; ADR-0013.
//
// Vocabulary (CONTEXT.md): "mezzanine" names the *source* of a retranscode and
// is never a word for "Conditioned CMAF", which is what this system stores and
// serves. A transcoded rendition joins the ladder of an existing media
// "Configuration" or starts a new one (configID) — it is never a "profile", even
// though every encoder CLI calls it that, and the ffmpeg flag of that name does
// not travel into our identifiers.
package transcode
