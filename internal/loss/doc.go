// Package loss owns one question about one subject: is it down, and may its
// state change yet. It owns the gap measurement behind that (the leading edge,
// the per-subject last-real-unit stamp, the transport latch), the run of real
// media a recovery has to sustain, and the four predicates over them — Down,
// Quiet, Settled and Flowing (GEN-7, ING-13, NFR-5).
//
// It does not own what a caller does about the verdict. The generator, the
// channel-level state word, the max-filler bound and its alarm stayed in
// internal/channel; the switch between a redundant group's legs is
// internal/ingest's. It reports nothing: no metric, no timeline row, no log
// line. It reads no clock — every instant arrives as an argument — starts no
// goroutine and holds no lock.
//
// Governed by: GEN-7, ING-13, MEDIA-2, NFR-5, NFR-11; m3-contribution AD-3,
// AD-5; ADR-0002.
//
// Vocabulary (CONTEXT.md): "subject" is this package's word for whatever the
// verdict is about — a track for internal/channel, an input for the arbiter —
// and it is deliberately neither, because the rule is the same one. "Down"
// means without input, never "missing" (which is presence's SLI word) and never
// "filled" (which is what internal/channel does about it). "Leading edge" is
// the far end of every gap here, never "now".
//
// It is a leaf on purpose, and the import graph is what decides that. Two
// packages need this verdict. internal/channel reaches it per track, to decide
// when the generator stands in for an input (GEN-7). internal/ingest reaches it
// per input, to decide when a redundant group's active leg has gone and the
// standby should carry the channel (m3-contribution AD-5, ING-13). But
// internal/channel imports internal/ingest directly (internal/channel/stages.go
// builds the composite source), so internal/ingest may never import
// internal/channel, and the rule cannot live where it started.
//
// internal/timing is the only existing leaf both of them already share, and it
// is a package about grids, anchors and intervals — a gap detector in it would
// be there for the dependency graph and for no other reason. So the rule moves
// here, to a package that imports pkg/api and time and nothing else. That
// constraint is the package's whole design: the monitoring, the channel-level
// state word, the max-filler bound and the slate all stayed behind in
// internal/channel, because each of them reads internal/monitor, which imports
// internal/hub and internal/config — and pulling those into internal/ingest's
// dependency set (today internal/demux, internal/timing, internal/paramsets,
// pkg/api) to share one predicate would be the wrong trade by a wide margin.
//
// The alternative was a second implementation of the same rule, one per caller,
// and internal/channel's own header refuses it in the same words it is refused
// here: two independent notions of "not producing" would eventually disagree,
// and an operator reading DEGRADED beside a channel on filler could not tell
// which of the two was wrong. A channel that filled a track its arbiter thought
// healthy, or switched away from an input its detector thought live, is that
// disagreement with a switchover attached.
//
// # One gap, two places to read its far end
//
// Everything below is one measurement: the leading edge minus the arrival of
// this subject's last real unit. The clauses are not separate rules, they are
// separate answers to where the leading edge is.
//
// Where media is still arriving, the edge is the media's own latest arrival
// stamp. A subject whose neighbours have carried the channel two segments
// further has been absent for those two segments whatever a clock says, so
// partial loss is detected with no clock reading at all — which is exactly the
// property that keeps it testable under a scripted clock that never advances,
// and the property internal/channel's presence.go paid for and this package
// must not spend.
//
// Where nothing is arriving, there is no neighbour to measure against and the
// injected clock is the only edge left. This is why the whole-ladder-dies case
// needs a clock at all: when every input goes at once no subject falls behind
// any other, so the media stops saying anything about how long ago it stopped.
//
// The edge is the later of the two, always. In production the clock is ahead of
// every arrival stamp — the stamps are read off the same clock — so the max is
// the clock and the media half costs nothing. Under a scripted clock that has
// not moved, the media's stamps are the only honest measure of a gap that
// really opened. Taking the later of them means the rule never reads a gap
// smaller than the one that elapsed, in either world.
//
// A heartbeat moves the edge and nothing else, which is the whole of MEDIA-2's
// reason for having heartbeats: SourceHeartbeat says the socket is alive and has
// nothing to report, so it is evidence that time is passing and not evidence
// that media is flowing. A source heartbeating into a channel with a dead
// encoder behind it is the "running but silent" case, and the heartbeats are
// what keep the gap measurable while it lasts.
//
// # SourceLost, and what authoritative does not mean
//
// SourceLost is authoritative: a closed socket is a fact, not an inference, and
// spending the loss timeout re-deriving it from a clock would be pretending not
// to know. So it satisfies the loss timeout outright rather than starting it.
//
// It is authoritative about the fact and not about the action. The debounce
// below still governs when a decision is allowed to change, because the
// debounce is not a statement about evidence quality — it is a statement about
// how often an audience should be moved between two sources. A contribution
// feed whose socket closes and reopens twice a second is the exact input
// hysteresis exists for, and honouring every one of those closures immediately
// would be flapping with better citations. That sentence was written for a
// filler transition and applies verbatim to a redundancy switch, which is the
// second reason this rule is written once.
//
// # Recovery is never declared on one unit
//
// A subject comes back when real media has been sustained for the hysteresis
// window, measured on the same edge. One stray packet from a half-dead encoder
// moves lastReal and starts a run; a run that breaks before the window closes
// is discarded and starts over. Without that, a link delivering one packet per
// second would take the channel live→filler→live once a second, and every
// player on it would re-buffer each time.
//
// The run starts at the first unit stamped after the run last broke — the
// transition itself, or any silence or loss since — not at the first unit to
// arrive. A demux resuming after an outage first completes the frame it was
// holding when the input died, stamped with that frame's pre-cut arrival
// (internal/demux, deliberately: a buffered unit dates from when it arrived),
// and a run seeded from that stamp would be credited with the whole outage and
// end the fill inside one tick of the resume (#72). The break, not the
// transition, is the right fence: a frame held across a later cut inside one
// span is stamped after the transition and still belongs to a run that is over.
// The same stamp is still the right clock for lastReal, which is the near end
// of a gap: the unit did arrive when its stamp says, and moving the near end to
// it shortens no gap the edge has already measured. What it may not be is the
// start of a run that has to be sustained from here.
//
// A run is broken by any silence a liveness tracker would have reported on a
// live subject — the edge reaching lastReal plus Policy.Silence — and not only
// by a gap that has itself reached the loss timeout. The defaults are where
// that matters: the window is one second longer than the timeout, so a return
// of two seconds that then dies reaches the window before its silence reaches
// the timeout, and the fill ended on a track receiving nothing, then re-opened
// a span whose from lay below the last one's to (#71).
//
// The window is applied in both directions, from the last transition. A subject
// that just came back does not go away again for a window, and vice versa, so
// "at most one transition per window" is a property of the machine rather than
// a hope about the input. It is stated per subject, because every decision here
// is per subject: audio-gone/video-fine fills audio, and video's untouched fill
// state is why.
package loss
