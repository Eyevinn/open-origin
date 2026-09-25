package ingest

import (
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/Eyevinn/fluxpackr/internal/timing"
)

// The shared door limiter (m3-contribution AD-9, ING-12).
//
// One implementation for three doors. It shipped here with no caller at all,
// which was deliberate: SRT, Enhanced RTMP and CMAF-Ingest landed in three
// parallel tasks, and three tasks each writing a limiter is three limiters with
// three sets of bounds, three counters and three off-by-ones. #163 wired it, and
// each door now constructs one of these — srt.go, ertmp.go and cmafingest.go.
//
// It bounds three things, because the three costs a hostile source can impose on
// a contribution door are different and only one of them is bandwidth:
//
//   - **Connections per door.** The memory bound. Each connection costs a demux
//     session or a parser and a buffer, and a door that accepts without limit
//     is a door whose worst case is the node's RSS.
//   - **Connection attempts per source per minute.** The handshake bound. An SRT
//     handshake negotiates encryption and a TLS one does key exchange, so a
//     source that reconnects in a loop costs far more CPU than one that stays
//     connected — and it costs it whether or not it is ever admitted.
//   - **Bytes per second per connection, before the demux.** The parser bound. A
//     source sending faster than its declared bitrate is misconfigured or
//     hostile, and either way the cost lands on this node's CPU rather than on
//     the wire.
//
// Every bound is zero by default and zero means **no limit**, not "refuse
// everything". A bound whose unset value refused every connection would make
// declaring a door a way to break it, and the door is the feature. What keeps
// that honest is that every refusal is counted under a named reason, so an
// operator can watch what a bound would have refused before they set it.
//
// The bounds are a struct of this package's own and not config.DoorLimits, for
// the reason internal/channel's fillerPolicy is not config.Filler: the config
// plane validates and defaults these and this package decides what to do about
// them, and importing the decoded shape would close a cycle (internal/config
// imports this package for the transport registry) as well as make every test
// here construct a channel document to say "eight connections".

// ErrDoorLimit is the refusal a bound produces. It is named because a caller
// counts these and answers the peer with a protocol-appropriate rejection
// rather than failing: a source over its limit is an ordinary event on a door
// reachable from the internet.
var ErrDoorLimit = errors.New("ingest: a door limit is reached")

// The three reasons the shared door limiter refuses, which are three of the
// counter's label values.
//
// They are not the whole vocabulary. Every transport declares its own reasons
// beside these in its own file — srt.go, ertmp.go and cmafingest.go — and the
// label's values are the union, forty Refused* constants in this package at
// this tip. What MON-12 asks for is the property that survives that number:
// every value is a constant this package declares, so the label's cardinality
// is bounded by the code and never by what a peer sends. refusalreasons_test.go
// holds the count to a ceiling, so the bound is checked rather than asserted.
const (
	// RefusedConnections is the door holding as many connections as it may.
	RefusedConnections = "connections"

	// RefusedAttempts is one source having tried too often in the last minute.
	RefusedAttempts = "attempts"

	// RefusedBytes is one connection delivering faster than it may.
	RefusedBytes = "bytes"
)

// attemptWindow is the period the attempt bound is expressed over. It is a
// minute because that is the unit an operator reasons about a reconnect loop in,
// and because a shorter window would refuse the legitimate burst of a node
// restarting every input at once.
const attemptWindow = time.Minute

// maxTrackedSources bounds the attempt table itself.
//
// Without it the table is the amplification: one packet per source name, and the
// map grows with the set of names an attacker chose to use. Above the bound a
// source this door has not seen inside the window is refused rather than
// tracked, which is the right direction under a flood — a source already inside
// the table is unaffected, so a legitimate encoder that is already reconnecting
// keeps its budget while a name-spraying flood gets nothing. The alternative,
// admitting untracked sources, would make the bound a suggestion.
const maxTrackedSources = 4096

// DoorReporter is the slice of monitoring the door limiter needs, declared here
// for the reason Reporter is declared here: this interface *is* the
// documentation of what the limiter reports, and internal/monitor imports
// nothing from this package.
type DoorReporter interface {
	// DoorRefused reports one refusal on a door, under one of the reasons
	// this package declares: the three above, plus each transport's own.
	DoorRefused(door, reason string)
}

// Limits are one door's bounds. Zero on any of them is no limit.
type Limits struct {
	// Connections is how many connections the door holds at once.
	Connections int

	// AttemptsPerMinute is how often one source may try to connect.
	AttemptsPerMinute int

	// BytesPerSecond is how fast one connection may deliver, measured before
	// the demux.
	BytesPerSecond int
}

// Limiter is one door's admission and pacing.
//
// It is safe for concurrent use, which is the one thing about it that is not
// like the rest of this package: a branch is one goroutine and needs no lock,
// and a door is an accept loop plus one goroutine per connection, all asking
// the same limiter.
type Limiter struct {
	door   string
	limits Limits
	clock  timing.Clock
	report DoorReporter

	mu   sync.Mutex
	held int

	// attempts is each source's attempt instants inside the window. It is
	// pruned on every admission rather than by a timer, so an idle door holds
	// nothing and there is no goroutine to stop.
	attempts map[string][]time.Time
}

// NewLimiter builds a door's limiter. A nil clock is a programming error rather
// than a default, because a limiter that read the wall clock could not be tested
// and a bound nobody can test is a comment.
func NewLimiter(door string, limits Limits, clock timing.Clock, report DoorReporter) (*Limiter, error) {
	if clock == nil {
		return nil, errors.New("ingest: a door limiter needs a clock")
	}
	if limits.Connections < 0 || limits.AttemptsPerMinute < 0 || limits.BytesPerSecond < 0 {
		return nil, fmt.Errorf("ingest: door %s has a negative bound: %+v", door, limits)
	}
	return &Limiter{
		door:     door,
		limits:   limits,
		clock:    clock,
		report:   report,
		attempts: map[string][]time.Time{},
	}, nil
}

// Admit takes one connection attempt from a source and either returns the
// connection's budget or refuses.
//
// source is whatever the door can name the far side by before it has trusted
// anything it said — a peer IP, not a streamid or a stream key. Naming it by
// something the peer chose would let one attacker be a thousand sources.
//
// The returned Connection must be Closed exactly once, which is what releases
// the connection count. A door that forgot would leak its own capacity.
func (l *Limiter) Admit(source string) (*Connection, error) {
	return l.admit(source, true)
}

// AdmitEstablished is Admit for a connection from a source that is *already
// publishing into this node*: it takes the connection slot and hands back the
// byte budget exactly as Admit does, and charges no attempt.
//
// **It exists because "an attempt" is not the same unit at every door (#249).**
// On SRT and Enhanced RTMP one connection carries a whole publish, so a
// connection and an attempt are the same thing and neither of those doors calls
// this — their semantics are untouched. On CMAF-Ingest an encoder opens a
// request per track (§6.2 item 8) and, on the shape §6.2 item 3 actually
// describes, a request per *fragment*. Counting each of those as an attempt
// made a two-track encoder spend its own budget on itself: the observed failure
// was one track declaring its format while the other went on being refused
// under `attempts` until its feeder gave up, which leaves a channel running on
// audio alone — the condition #233's media loss is reached through.
//
// What it does not do is weaken the bound for anyone who is not already being
// served: a source with no session on this door is charged by Admit, before
// authentication, exactly as it was. Which of the two applies is the caller's
// to decide, because only the caller knows whether this peer is already
// publishing.
func (l *Limiter) AdmitEstablished(source string) (*Connection, error) {
	return l.admit(source, false)
}

func (l *Limiter) admit(source string, attempt bool) (*Connection, error) {
	now := l.clock.Now()

	l.mu.Lock()
	defer l.mu.Unlock()

	if reason, refused := l.refuse(source, now, attempt); refused {
		if l.report != nil {
			l.report.DoorRefused(l.door, reason)
		}
		return nil, fmt.Errorf("%w: door %s refused %s on %s", ErrDoorLimit, l.door, source, reason)
	}

	l.held++
	if attempt && l.limits.AttemptsPerMinute > 0 {
		// Only a door that is counting attempts keeps a table. An unbounded one
		// that recorded them would accumulate an entry per source that ever
		// connected, for a bound it is never going to check.
		l.attempts[source] = append(l.attempts[source], now)
	}
	return &Connection{
		limiter: l,
		budget:  budget{rate: l.limits.BytesPerSecond},
	}, nil
}

// refuse is the whole decision, under the lock: which bound this attempt breaks,
// if any. It is a separate function so the three clauses read in the order they
// are argued for in the header — cheapest check first, and the one that does not
// allocate before the one that does.
func (l *Limiter) refuse(source string, now time.Time, attempt bool) (string, bool) {
	if l.limits.Connections > 0 && l.held >= l.limits.Connections {
		return RefusedConnections, true
	}
	if !attempt {
		// A source already publishing into this node is not attempting
		// anything (AdmitEstablished). The connection bound above still
		// applies to it: what it has stopped being is churn.
		return "", false
	}
	if l.limits.AttemptsPerMinute <= 0 {
		// No attempt bound, so no table to keep: a door that is not counting
		// attempts must not accumulate one entry per source that ever
		// connected.
		return "", false
	}

	l.prune(now)
	recent, tracked := l.attempts[source]
	if !tracked && len(l.attempts) >= maxTrackedSources {
		return RefusedAttempts, true
	}
	if len(recent) >= l.limits.AttemptsPerMinute {
		return RefusedAttempts, true
	}
	return "", false
}

// prune drops every attempt older than the window, and every source left with
// none. It is O(sources) per admission, which is the price of having no timer
// goroutine and no idle memory — and it is bounded by maxTrackedSources.
func (l *Limiter) prune(now time.Time) {
	edge := now.Add(-attemptWindow)
	for source, instants := range l.attempts {
		kept := instants[:0]
		for _, at := range instants {
			if at.After(edge) {
				kept = append(kept, at)
			}
		}
		if len(kept) == 0 {
			delete(l.attempts, source)
			continue
		}
		l.attempts[source] = kept
	}
}

// Connection is one admitted connection's byte budget and its hold on the
// door's connection count.
type Connection struct {
	limiter *Limiter

	mu     sync.Mutex
	budget budget
	closed bool
}

// Deliver accounts n bytes arriving on this connection, before the demux, and
// refuses when the connection is over its budget.
//
// A refusal is the connection's and not the door's: the caller closes this
// connection and the door goes on admitting others, because one source sending
// too fast says nothing about the next.
func (c *Connection) Deliver(n int) error {
	c.mu.Lock()
	ok := c.budget.take(n, c.limiter.clock.Now())
	c.mu.Unlock()
	if ok {
		return nil
	}
	if c.limiter.report != nil {
		c.limiter.report.DoorRefused(c.limiter.door, RefusedBytes)
	}
	return fmt.Errorf("%w: door %s refused %d bytes on %s",
		ErrDoorLimit, c.limiter.door, n, RefusedBytes)
}

// Close releases this connection's hold on the door's count, idempotently —
// under api.IngestSource.Close's rule, and for the same reason: a teardown path
// that ran twice would hand the door capacity it does not have.
func (c *Connection) Close() {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	c.closed = true
	c.mu.Unlock()

	c.limiter.mu.Lock()
	defer c.limiter.mu.Unlock()
	if c.limiter.held > 0 {
		c.limiter.held--
	}
}

// open reports whether this hold has not been released yet: the connection it
// accounts for is still somebody's.
func (c *Connection) open() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return !c.closed
}

// budget is a token bucket whose capacity is one second's worth of its rate.
//
// A bucket rather than a fixed window, because a fixed window admits twice the
// bound across its boundary — a burst at the end of one second and another at
// the start of the next — and the bound exists to protect a parser from exactly
// that shape. The capacity is one second because a contribution feed is paced in
// segments and a segment's worth of burst is what a well-behaved encoder
// produces.
type budget struct {
	rate   int
	tokens float64
	last   time.Time
}

func (b *budget) take(n int, now time.Time) bool {
	if b.rate <= 0 {
		// No limit. Stated as the first clause so that the zero bound costs
		// nothing per datagram on a door nobody has bounded.
		return true
	}
	if b.last.IsZero() {
		// A connection starts with a full bucket, so its first datagram is
		// never the one that is refused.
		b.last, b.tokens = now, float64(b.rate)
	}
	if elapsed := now.Sub(b.last).Seconds(); elapsed > 0 {
		b.tokens = min(b.tokens+elapsed*float64(b.rate), float64(b.rate))
		b.last = now
	}
	if b.tokens < float64(n) {
		return false
	}
	b.tokens -= float64(n)
	return true
}
