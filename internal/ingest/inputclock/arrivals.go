package inputclock

import (
	"log/slog"
	"sync"
	"time"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// Arrivals is the clock a push channel judges its positions on while input
// waits to be read: the wall clock less the age of the oldest datagram still in
// a socket's queue, and the wall clock once nothing waits (#2265, the user's
// rule of 2026-11-18). A pause in reading left media queued while the backstop
// counted from the wall clock, and gave up the positions that media was for.
// Judged on this clock they wait for it, and a sender that goes silent leaves
// nothing queued, so its positions fall due at the same instant as on the wall
// clock.
//
// The clock runs at most window − 2·d behind the wall clock, the second term of
// Frontier's cap and for its reason: the channel's newest segment stays inside
// the window a wall-clock client may still fetch (the user, 2026-11-21). A
// reader stuck behind a full queue is judged at that bound.
//
// It decides when a position is due and nothing else. It is not a Frontier, so
// a push channel's renderers keep the view instant and its documents do not
// change (the user, 2026-11-21); timing.MissingSegments states what that
// leaves.
//
// A resumed arrival-time channel catches up before it goes live (#2520,
// D-2520-10), as Frontier's does on the PDT anchor: the stage build sets where
// (Resume), each hls-pull track's first join of a session starts there
// (CatchUp) and reports what is still listed past each segment it fetched
// (Fetched). Its listings carry no PDT, so a segment's instant is read back from
// the load: the edge at the instant it was loaded, each segment one EXTINF
// before the next. While a track catches up the clock is held by the most any
// track's fetched media stands behind (Lag), with no limit, so a backlog the
// origin still lists falls due as it is fetched, and the stage judges its units
// on the map its log left (timing.Adoptable.CatchUp). The catch-up ends, for
// this Arrivals' life, once every track that joined fetched its listed edge or
// one's fetched media stands more than the window behind its listed edge (an
// origin that outruns the fetch, D-2520-8): both against the listing, not the
// wall clock.
//
// One Arrivals per channel, built by internal/channel. An input's branch holds a
// view of it (While) whose sockets count only while the input carries the
// channel, so a hot standby's queue never holds the clock back. A nil
// Arrivals reads the wall clock.
type Arrivals struct {
	to       *Arrivals
	carrying func() bool

	// limit is window − 2·d, the most the clock may run behind.
	limit time.Duration
	// window and segment are the channel's W and d, for the catch-up.
	window, segment time.Duration

	mu      sync.Mutex
	next    int
	waiting map[int]Waiting

	// The catch-up (#2520): from is the instant of the volume's newest position
	// + 1, set by Resume; caught is each catching-up track's fetched edge on its
	// listing's instants; over says it ended and does not start again. until is
	// the newest instant one of its segments was reported at or it ended at,
	// which no unit of it arrived after.
	from          time.Time
	resumes, over bool
	until         time.Time
	caught        map[api.TrackID]caught
	wait          catchUpWait
	log           *slog.Logger // where the catch-up's end is told, nil for none (Resume)
}

// caught is one catching-up track: the instant its fetched media reaches on
// its listing's instants, when that was seen, and how far it stood behind the
// listed edge then.
type caught struct {
	edge, seen time.Time
	behind     time.Duration
}

// Waiting is one socket's report: how long the oldest datagram in its queue has
// waited, and whether one waits at all.
type Waiting func() (age time.Duration, waits bool)

// NewArrivals is the input clock of a channel keeping window at segment
// duration d.
func NewArrivals(window, segment time.Duration) *Arrivals {
	return &Arrivals{limit: max(window-2*segment, 0), window: window, segment: segment, waiting: map[int]Waiting{}}
}

// While is Frontier.While for this clock: the input's sockets count only while
// it carries the channel. A nil Arrivals' is nil.
func (a *Arrivals) While(carrying func() bool) *Arrivals {
	if a == nil {
		return nil
	}
	return &Arrivals{to: a, carrying: carrying}
}

// Resume sets where a resumed channel's catch-up starts: from, the lowest
// track's newest position on the volume plus one, at d each from the grid's
// epoch (#2520), and, as Frontier.Resume, the configured tracks its end waits
// for, the longest it waits for one (D-2520-14) and the log told of its end.
// The stage build sets it, before any follower joins. A nil Arrivals records
// nothing.
func (a *Arrivals) Resume(from int64, tracks []api.TrackID, loss time.Duration, log *slog.Logger) {
	if a == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.from, a.resumes = time.Unix(0, 0).UTC().Add(time.Duration(from)*a.segment), true
	a.wait, a.log = catchUpWait{tracks: tracks, loss: loss}, log
}

// end is Frontier.end for this clock, at at. Called with mu held.
func (a *Arrivals) end(reason string, at time.Time) {
	a.caught, a.over = nil, true
	a.reached(at)
	endedCatchUp(a.log, reason)
}

// Disarm is Frontier.Disarm for this clock. A nil Arrivals records nothing.
func (a *Arrivals) Disarm() {
	if a == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.caught) == 0 {
		if a.resumes && !a.over {
			endedCatchUp(a.log, catchUpDisarmed)
		}
		a.over = true
	}
}

// CatchUp is the index of the listed segment track's first join of a session
// starts at on a resumed channel, given the listing's EXTINFs, oldest first,
// and the instant it was loaded, and whether there is a catch-up: none unless
// Resume was set, once it is over, or on an input that does not carry the
// channel. A segment's instant is the edge it was listed at (loaded less the
// EXTINFs after it), which is where its media stands on the channel's grid: it
// arrived as it was listed. The start is the newest the volume reaches, so one
// it may already hold (the sink drops what a position holds), and no further
// back than the oldest listed plus 2·d (D-2520-5) or the window before the edge
// (D-2520-6). A track already catching up starts from its own fetched edge. It
// registers track as catching up from there.
func (a *Arrivals) CatchUp(track api.TrackID, extinfs []time.Duration, loaded time.Time) (int, bool) {
	if a == nil || len(extinfs) == 0 {
		return 0, false
	}
	if a.to != nil {
		if !a.carrying() {
			return 0, false
		}
		return a.to.CatchUp(track, extinfs, loaded)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.resumes || a.over {
		return 0, false
	}
	from := a.from
	if c, ok := a.caught[track]; ok {
		from = c.edge
	}
	var total time.Duration
	for _, extinf := range extinfs {
		total += extinf
	}
	start, behind := 0, total // behind: what is listed from start on
	for i, at := 0, loaded.Add(-total); i < len(extinfs)-1; i++ {
		at = at.Add(extinfs[i]) // where segment i was listed
		// Past segment i while the next is held too, more than the window is
		// listed from it, or it is within 2·d of the oldest: each a prefix.
		if !at.Add(extinfs[i+1]).After(from) || (a.window > 0 && behind > a.window) || total-behind < 2*a.segment {
			start, behind = i+1, behind-extinfs[i]
		}
	}
	if a.caught == nil {
		a.caught = map[api.TrackID]caught{}
	}
	a.wait.hold(track, func(t api.TrackID) bool { _, ok := a.caught[t]; return ok }, loaded.Add(-behind), loaded)
	a.caught[track] = caught{edge: loaded.Add(-behind), seen: loaded, behind: behind}
	return start, true
}

// Await adds a socket's report to the clock and returns the call that removes
// it. A nil Arrivals records nothing.
func (a *Arrivals) Await(report Waiting) (remove func()) {
	if a == nil {
		return func() {}
	}
	if a.to != nil {
		// carrying takes the arbiter's lock, so it is asked with none of the
		// channel's held (At).
		return a.to.Await(func() (time.Duration, bool) {
			if !a.carrying() {
				return 0, false
			}
			return report()
		})
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	id := a.next
	a.next++
	a.waiting[id] = report
	return func() {
		a.mu.Lock()
		defer a.mu.Unlock()
		delete(a.waiting, id)
	}
}

// Fetched records that track fetched a segment, delivered or given up, whose
// units had all been passed on at at, with behind still listed past it in the
// load of loaded, while it catches up. A nil Arrivals records nothing.
func (a *Arrivals) Fetched(track api.TrackID, behind time.Duration, loaded, at time.Time) {
	if a == nil {
		return
	}
	if a.to != nil {
		if a.carrying() {
			a.to.Fetched(track, behind, loaded, at)
		}
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	c, ok := a.caught[track]
	if !ok {
		return
	}
	if edge := loaded.Add(-behind); edge.After(c.edge) {
		c.edge, c.seen = edge, at
	}
	c.behind = behind
	a.caught[track] = c
	a.reached(at)
	// The end (D-2520-8): this track stands more than the window behind its
	// listed edge, or every track that joined fetched its own.
	if a.window > 0 && behind > a.window {
		a.end(catchUpOutrun, at)
		return
	}
	over := true
	for _, c := range a.caught {
		over = over && c.behind == 0
	}
	if over && a.wait.done(func(track api.TrackID) bool { _, ok := a.caught[track]; return ok }, at) {
		a.end(catchUpCaughtUp, at)
	}
}

// reached moves until to at, never back: a tick that ends the catch-up (At) can
// be older than the last report. Called with mu held.
func (a *Arrivals) reached(at time.Time) {
	if at.After(a.until) {
		a.until = at
	}
}

// CatchingUp is whether the channel was catching up (#2520) when a unit
// arrived at arrival: a track had joined on a resume and the catch-up was not
// over. The stage reads it for the map its log left (timing.Adoptable.CatchUp).
// It is asked of the unit's arrival and not of now: the last of the catch-up's
// units are still on their way to the stage when it ends (#39).
func (a *Arrivals) CatchingUp(arrival time.Time) bool {
	if a == nil {
		return false
	}
	if a.to != nil {
		return a.carrying() && a.to.CatchingUp(arrival)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.caught) > 0 || (!a.until.IsZero() && !arrival.After(a.until))
}

// Lag is how far the catch-up holds the clock back: the most any catching-up
// track's fetched media stands behind its listed edge as it was last seen,
// zero once the catch-up is over or before any track joined, and on an input
// that does not carry the channel. The follower moves its deadlines by it.
func (a *Arrivals) Lag() time.Duration {
	if a == nil {
		return 0
	}
	if a.to != nil {
		if !a.carrying() {
			return 0
		}
		return a.to.Lag()
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	var lag time.Duration
	for _, c := range a.caught {
		lag = max(lag, c.seen.Sub(c.edge))
	}
	if len(a.caught) > 0 {
		for _, p := range a.wait.pending {
			lag = max(lag, p.seen.Sub(p.edge))
		}
	}
	return lag
}

// At is the channel's input clock at wall instant t: t less the age of the
// oldest datagram waiting on any socket, never more than the limit behind t,
// or less the catch-up's Lag while it is longer.
func (a *Arrivals) At(t time.Time) time.Time {
	if a == nil {
		return t
	}
	a.mu.Lock()
	if len(a.caught) > 0 && a.wait.expired(t) {
		a.end(catchUpNeverJoined, t)
	}
	a.mu.Unlock()
	held := a.Lag()
	a.mu.Lock()
	reports := make([]Waiting, 0, len(a.waiting))
	for _, report := range a.waiting {
		reports = append(reports, report)
	}
	a.mu.Unlock()
	var lag time.Duration
	for _, report := range reports {
		if age, waits := report(); waits {
			lag = max(lag, age)
		}
	}
	return t.Add(-max(min(lag, a.limit), held))
}
