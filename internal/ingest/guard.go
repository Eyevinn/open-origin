package ingest

import (
	"errors"
	"fmt"
	"runtime/debug"
)

// ING-12's last clause is the one a fuzz target cannot reach: "A malformed
// packet MUST NOT panic the process (per-channel recover boundary, NFR-4)."
// The fuzzing makes a panic unlikely; the recover boundary is what makes it
// survivable when the unlikely happens, and the two are not substitutes.
//
// internal/hub recovers the panic sites it can see — stage construction and the
// sink — and its own doc draws the line: "A panic inside a stage's own goroutine
// is that stage's to recover, since nothing outside it can see the goroutine at
// all." The composite source is a stage that owns goroutines, and everything
// downstream of the socket runs in them: the read loop, the reorder window, the
// PSI/PES/ES parsers. That is precisely the attacker-controlled surface, and it
// sits on the far side of the boundary the hub can reach. Without a recover of
// its own, one malformed datagram on one leg of one channel takes down every
// channel on the node.
//
// The line this draws is between a panic and an error. A panic here is a defect,
// never a stream condition — a stream condition is an error, and the parsers
// return those in quantity. So guard does not exist to keep a channel running
// through bad input; it exists so the blast radius of a bug is the branch that
// hit it rather than the process that hosted it.

// ErrSourcePanic reports that a goroutine the composite source owns panicked and
// was contained.
//
// It is a sentinel for the same reason hub.ErrStagePanic is: a caller deciding
// what to do about a dead input needs to tell a defect apart from a network that
// went away, and both arrive as the same SourceLost event. Matched with
// errors.Is, never by message (the message carries a stack).
var ErrSourcePanic = errors.New("ingest: a source goroutine panicked")

// guard runs fn and converts a panic into an ErrSourcePanic naming what was
// running and carrying the stack.
//
// The stack is captured here rather than logged at the recover site because the
// callers report through different paths — one turns the error into a
// SourceLost event that reaches the timeline, the others log it — and a stack
// that only exists in one of them is a stack missing from the other.
//
// what is a phrase that completes "… in <what>", so it names the goroutine
// rather than the package: two branches of one ladder panicking in the same
// parser are two different inputs, and an operator needs to know which.
func guard(what string, fn func() error) (err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("%w in %s: %v\n%s", ErrSourcePanic, what, recovered, debug.Stack())
		}
	}()
	return fn()
}

// guarded is guard for the goroutines that report no error of their own. It
// returns whether fn completed, so a caller can log the difference rather than
// discard it: a heartbeat that stopped because its context ended and one that
// stopped because it panicked are not the same fact about a channel.
func guarded(what string, fn func()) error {
	return guard(what, func() error {
		fn()
		return nil
	})
}
