// Package inputclock owns the two clocks a channel's positions fall due on when
// its input runs behind the node's wall clock. Frontier is the origin-edge clock
// of an hls-program-date-time channel, read from the playlists its followers
// load (ADR-0015, dev-1342). Arrivals is every other channel's: the wall clock less
// the age of the oldest datagram still waiting in an input's socket queue
// (TIME-11, dev-2265). Each also holds a resumed channel's clock back while it
// catches up on what its origin still lists (catchup.go, dev-2520).
//
// Both are told and asked, and neither reads anything itself. internal/ingest's
// pull followers and datagram sockets report to them through a view of the
// channel's clock (While), which counts only while that input carries the
// channel. The follower's deadline, the redundancy arbiter, and in
// internal/channel the backstop, the fill and the silence clauses read them. A
// nil clock of either kind reads the wall clock and records nothing, so a caller
// never asks whether its channel has one.
//
// It does not own where a position lies: that stays PDT over d, or
// internal/timing's anchor, and a clock here says only when one is due. It does
// not own the wall clock either: every instant is an argument, so nothing here
// calls time.Now. What to do about a position that fell due is its reader's.
//
// Governed by: TIME-11, ING-15; ADR-0015.
//
// Vocabulary (CONTEXT.md): Frontier is the "Origin-edge clock", never a "lag",
// which is how far it runs behind and is not published. The "frontier" of
// internal/timing is another thing, the wall clock's position less the deadline
// grace. A "catch-up" here is a resumed channel's, not a viewer's.
package inputclock
