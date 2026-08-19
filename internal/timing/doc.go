// Package timing owns production time and — from M1 — the wall-clock grid that
// addresses every segment: the 240000 video timescale, exact rational frame
// rates, A/V alignment, and the timing anchor with its re-anchor rule
// (TIME-1..4, TIME-8, TIME-10).
//
// It does not own view time. A request's ?nowMS says what a manifest should look
// like at an instant (OUT-6); it is an ordinary parameter carried in
// api.ManifestInput, never a Clock. Nothing in this package reads a clock out of
// a context.Context, and nothing below cmd/ constructs a SystemClock — that
// combination is what keeps a caller from moving a channel's grid.
//
// Governed by: TIME-1..4, TIME-8, TIME-10, NFR-5, NFR-11; ADR-0002, ADR-0004.
//
// Vocabulary (CONTEXT.md): "Wall-clock grid" — never "segment index" or
// "sequence number" when the grid position is meant. "Timing anchor" — never
// "sync point" or "start offset". "Timing lock" — never "timing config" or
// "sync params"; the lock is the adopted parameter set, the anchor is one
// interval's map into the grid.
package timing
