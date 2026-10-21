// Package timing owns production time and — from M1 — the wall-clock grid that
// addresses every segment: the 240000 video timescale, exact rational frame
// rates, A/V alignment, and the timing anchor with its re-anchor rule
// (TIME-1..4, TIME-8, TIME-10). It also owns the shared manifest projection —
// the Configuration-chain arithmetic both renderer packages read
// (projection.go); protocol policy stays in internal/dash and internal/hls.
//
// It does not own view time. A request's ?nowMS says what a manifest should look
// like at an instant (OUT-6); it is an ordinary parameter carried in
// api.ManifestInput, never a Clock. Nothing in this package reads a clock out of
// a context.Context, and nothing below cmd/ constructs a SystemClock — that
// combination is what keeps a caller from moving a channel's grid.
//
// Pacing is not an exception to that, and it is the one thing here that looks
// like one. A paced stage will not hand a unit downstream until the wall clock
// has passed the grid position it landed on (StageOptions.PaceToArrival), and the
// clock it reads is api.MediaUnit.ArrivalTS: internal/ingest stamps it from the
// node's one clock as it reads the socket, so the newest arrival this package has
// seen is that clock, measured where it belongs and carried in the stream, for
// as long as the arrivals come. A session whose arrivals have stopped leaves no
// newest arrival to read, and only then does a paced stage read the clock the
// channel injects (StageOptions.Clock, #889); nothing below cmd/ constructs one.
//
// Governed by: TIME-1..4, TIME-8, TIME-10, DEMUX-10, NFR-5, NFR-11; ADR-0002, ADR-0004, ADR-0008.
//
// Vocabulary (CONTEXT.md): "Wall-clock grid" — never "segment index" or
// "sequence number" when the grid position is meant. "Timing anchor" — never
// "sync point" or "start offset". "Timing lock" — never "timing config" or
// "sync params"; the lock is the adopted parameter set, the anchor is one
// interval's map into the grid.
package timing
