package ingest

import (
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/timing"
)

// sessionClock is the scripted clock an hls-pull session runs on through
// Composite (#1874), so the idle check, the deadlines and the waits read one
// clock, and the origin slides on it too. It moves only while the session
// waits: when a (*branch).wait, a retry's T/2 or a playlist's next load, is
// due and no (*puller).hedged is in flight, it is advanced to that wait's due
// instant. A request so costs no scripted time, however long the runner takes
// to answer it, and the hedge, which also runs at T/2, never fires: every
// silence idle measures is the sum of the session's own waits, measured
// against its own 3·T bound. Built for a one-track input: one follower, so
// at most one wait at a time. One track never reaches the hedge check below,
// which needs a second request in flight beside a wait: it guards a second
// track and is not exercised here. A ticker a caller in unadvanced asks for
// runs on the clock but is never advanced to; any other caller panics: on the
// follower that is a SourceLost the test fails on, on the branch's own loop it
// ends the run, and on a guarded goroutine, the heartbeat for one, it only
// stops that goroutine.
type sessionClock struct {
	*timing.ScriptedClock

	mu      sync.Mutex
	waits   map[*sessionTicker]bool // the live waits, true once advanced to
	hedges  int                     // the live hedged requests
	changed chan struct{}
}

// newSessionClock starts a session clock at the wall clock's now, so a
// context deadline taken off it, which stays on the wall clock (#1433's
// decision 4), starts level with it. The scripted waits then carry it ahead, and the
// setup's and each request's wall time take some of that lead away.
func newSessionClock(t *testing.T) *sessionClock {
	c := &sessionClock{ScriptedClock: timing.NewScriptedClock(time.Now()), waits: map[*sessionTicker]bool{},
		changed: make(chan struct{}, 1)}
	go c.drive(t)
	return c
}

// unadvanced are the callers whose tickers run on the clock and are never
// advanced to.
var unadvanced = []string{".(*branch).beat"}

type sessionTicker struct {
	timing.Ticker
	clock *sessionClock
	due   time.Time
	wait  bool
	hedge bool
}

// NewTicker is the scripted clock's, told apart by the function that asks
// for it.
func (c *sessionClock) NewTicker(d time.Duration) timing.Ticker {
	var pcs [1]uintptr
	runtime.Callers(2, pcs[:])
	frame, _ := runtime.CallersFrames(pcs[:]).Next()
	wait := strings.HasSuffix(frame.Function, ".(*branch).wait")
	hedge := strings.HasSuffix(frame.Function, ".(*puller).hedged")
	if !wait && !hedge && !slices.ContainsFunc(unadvanced, func(s string) bool { return strings.HasSuffix(frame.Function, s) }) {
		// Not t.Fatal: this runs on the session's goroutine, and a silent
		// fall-through hangs to the wait cap naming nothing.
		panic("sessionClock: a ticker from " + frame.Function + ", which it does not know: add it to unadvanced")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	t := &sessionTicker{Ticker: c.ScriptedClock.NewTicker(d), clock: c, due: c.Now().Add(d), wait: wait, hedge: hedge}
	if t.wait {
		c.waits[t] = false
	}
	if t.hedge {
		c.hedges++
	}
	c.tell()
	return t
}

func (t *sessionTicker) Stop() {
	c := t.clock
	c.mu.Lock()
	defer c.mu.Unlock()
	t.Ticker.Stop()
	delete(c.waits, t)
	if t.hedge {
		c.hedges--
	}
	c.tell()
}

func (c *sessionClock) tell() {
	select {
	case c.changed <- struct{}{}:
	default:
	}
}

// drive advances the clock to the earliest wait due whenever no request is in
// flight, until the test ends.
func (c *sessionClock) drive(t *testing.T) {
	for {
		select {
		case <-t.Context().Done():
			return
		case <-c.changed:
		}
		c.mu.Lock()
		var next *sessionTicker
		for w, advanced := range c.waits {
			if !advanced && (next == nil || w.due.Before(next.due)) {
				next = w
			}
		}
		if next != nil && c.hedges == 0 {
			now := c.Advance(max(next.due.Sub(c.Now()), 0))
			for w := range c.waits {
				c.waits[w] = c.waits[w] || !w.due.After(now)
			}
		}
		c.mu.Unlock()
	}
}
