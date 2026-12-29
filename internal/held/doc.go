// Package held owns the one state machine a takeover's hold on a file runs
// (dev-2264, dev-2387): off, held and dropped, and what moves between them. Hold
// keeps every later item and does not undo a Drop; Drop discards what was kept,
// and every later item, for good; Release hands back what was kept, in order,
// and lets later items through, except after Drop, which it leaves dropped.
//
// It does not own what an item is or how one is written. internal/timeline
// holds its rows and internal/store its pack positions and records; each keeps
// its own Release body and its own locking, since the two differ: the store
// skips positions at or below the ones committed and gates every write behind a
// lock, and the timeline renumbers after the newest row its file holds. Nor
// does it own what a dropped item means to its owner: it says the state, and
// the owner decides what a dropped item costs before it would be kept (a
// dropped timeline takes no row even in memory, dev-2389).
//
// Governed by: OUT-8 (ADR-0017).
//
// Vocabulary (CONTEXT.md): the hold is a **takeover**'s, on the **taker**
// until it answers and on the running node from its **seal** on.
//
// It is a leaf on purpose. internal/timeline and internal/store each hold a
// file through a takeover, and neither may import the other (their charters):
// one definition of the states lives where both can reach it.
package held
