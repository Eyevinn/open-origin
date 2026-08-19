// Package gen owns generated content — the frames and samples fluxpackr makes
// itself when the input does not supply them. That is the api.SlateGenerator
// implementations and the selection between them, the silent AAC frame repeated
// on the audio grid, the synthesized default format that lets a channel serve
// before its first ingest, and the input-loss detector whose timeout, hysteresis,
// partial-loss handling, and max-filler limit decide when generation starts and
// stops (GEN-1..7).
//
// The property that makes slate useful is that it is not a fallback stream but
// the same stream: a generated frame matches the active Configuration's
// parameter sets, so live and slate share one init segment and a player splices
// without re-initializing (GEN-4). A generator that cannot match reports so
// through Supports, and selection falls through to the ffmpeg-subprocess backend
// rather than producing something the init does not describe (TRANS-2).
//
// It does not own the filler span. The span is timeline metadata — when dead air
// began and ended — and internal/timeline stores it; this package produces the
// content that occupies it. That distinction is CONTEXT.md's and it decides real
// questions: filler is never archived, because it is a deterministic function of
// the Configuration and is regenerated on demand, so a generator must be
// reproducible from the Configuration alone and must not depend on anything the
// archive does not hold (ARC-2). It does not own the grid (internal/timing), the
// packaging of what it generates (internal/packager), or the decision to
// restart a channel (internal/hub) — an input loss is a content condition, not a
// supervision failure.
//
// Governed by: GEN-1..9, ARC-2, TRANS-2, MON-11, OPS-2, MEDIA-2, DEMUX-3;
// ADR-0004, ADR-0012, ADR-0014.
//
// Vocabulary (CONTEXT.md): "slate" is the *content* this package generates;
// "filler span" is the span it occupies, and the two words are not
// interchangeable. A filler span is never a "gap" — it is filled, not a hole.
// A "Configuration" is the media one (configID) whose parameter sets a generator
// must match — never a "profile" or a "format". Channel health while on filler
// is the "health" axis, not the "lifecycle" axis: a channel serving slate is
// running.
package gen
