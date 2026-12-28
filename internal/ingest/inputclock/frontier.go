package inputclock

import (
	"log/slog"
	"sync"
	"time"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// Frontier is the clock an hls-program-date-time channel judges its positions
// on: the origin's own live edge rather than the node's wall clock (the user's
// (c) on #1342, ADR-0015 behaviour 1).
//
// A position on that anchor is its PDT over d (#1314), so a backward PDT step of
// k segments puts every later segment k·d later than its position says. Judged
// on the wall clock — the follower's deadline, the packager's backstop, the
// fill, the silence clauses — every one of them was then late, and the channel
// stayed on filler until the origin's PDT came forward again. Judged on this
// clock the channel waits the k·d out, drops the k repeats as overlap, and runs
// k·d behind the wall clock from then on. Nothing here places a position:
// positions stay PDT / d, and this decides only when a position is due.
//
// The clock is read from the playlists. Each track's follower records, on every
// load, the end of the newest segment listed (its PDT plus EXTINF) and the
// instant that edge was first listed; a load listing the same edge again moves
// nothing, so a playlist that stopped moving is extrapolated one d per d rather
// than frozen, and a silent origin still fills on time. The reading at t is the
// newest such edge plus the time since it was listed, never ahead of t and
// never more than the cap behind it.
//
// The cap is min(3·T, window − 2·d), T the playlist's EXT-X-TARGETDURATION: 3·T
// is ADR-0015's idle bound, the longest the node waits on a silent origin, and
// window − 2·d keeps the channel's newest segment inside the window a
// wall-clock client may still fetch (the user's value, 2026-10-24). An origin
// standing further behind than the cap is judged at the cap, and its segments
// are late as they were before.
//
// A track's edge stops counting once the wall clock is the cap plus 3·T past
// it. The trigger is the playlist's edge against the shared wall clock and not
// the instant this node first listed it, so two nodes holding the same newest
// playlist fall back at the same instant, and so does a node restarted
// mid-outage that loads the same stale playlist (B5 of the design's review).
// With no track counting, the clock is the wall clock: every other transport's,
// and this channel's before its first load.
//
// A resumed channel catches up before it goes live (#2520, D-2520-2): the stage
// build sets where (Resume), each track's first join of a session starts there
// (CatchUp) and reports every segment it fetched once its units have left the
// session (Fetched). While any track
// catches up the clock is the lowest track's newest fetched end, extrapolated
// one d per d as a listing is and never above that track's listing, and the
// cap's floor and the stale-listing drop yield (D-2520-7), so a backlog the
// origin still lists falls due as it is fetched, not as it was listed. Once
// every listed track's fetched edge has reached its listed edge, or a track's
// fetched end stands more than the window behind its listed edge (D-2520-8, an
// origin that outruns the fetch), the catch-up is over for this Frontier's life
// and the rules above apply again.
//
// One Frontier per channel, built by internal/channel for this anchor alone;
// every other channel has none, and a nil Frontier reads the wall clock. An
// input's branch holds a view of it (While) that records only while the input
// carries the channel, so a hot standby's origin never sets the channel's clock.
type Frontier struct {
	// to is the channel's Frontier when this is one input's view of it, which
	// records only while carrying says the input carries the channel.
	to       *Frontier
	carrying func() bool

	// window and segment are the channel's, for the cap's second term.
	window, segment time.Duration

	mu     sync.Mutex
	listed map[api.TrackID]listing

	// The catch-up (#2520): from is the volume's newest position + 1, set by
	// Resume; caught is each catching-up track's newest fetched end; over says
	// it ended and does not start again. The end waits for every configured
	// track, but none longer than loss after the caught ones reached their
	// edge (waiting, D-2520-14).
	from          int64
	resumes, over bool
	caught        map[api.TrackID]listing
	wait          catchUpWait
	log           *slog.Logger // where the catch-up's end is told, nil for none (Resume)
}

// listing is one track's newest listed edge: the end of its newest segment, the
// instant this node first listed that end, and the playlist's T.
type listing struct {
	edge, seen time.Time
	target     time.Duration
}

// NewFrontier is the clock of a channel keeping window at segment duration d.
func NewFrontier(window, segment time.Duration) *Frontier {
	return &Frontier{window: window, segment: segment, listed: map[api.TrackID]listing{}}
}

// While is an input's view of f: it reads f, and records into it only while
// carrying says the input carries the channel. A nil Frontier's is nil.
func (f *Frontier) While(carrying func() bool) *Frontier {
	if f == nil {
		return nil
	}
	return &Frontier{to: f, carrying: carrying}
}

// Listed records a track's newest listed edge at at, the instant its playlist
// was read. A nil Frontier records nothing.
func (f *Frontier) Listed(track api.TrackID, edge time.Time, target time.Duration, at time.Time) {
	if f == nil || edge.IsZero() {
		return
	}
	if f.to != nil {
		// carrying takes the arbiter's lock, which may be held by a reader of
		// the channel's Frontier: asked before this one's lock is taken, so the
		// two are never nested this way round.
		if f.carrying() {
			f.to.Listed(track, edge, target, at)
		}
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if held, ok := f.listed[track]; ok && held.edge.Equal(edge) {
		held.target = target
		f.listed[track] = held
		return
	}
	f.listed[track] = listing{edge: edge, seen: at, target: target}
}

// read is the clock at t from the listings alone, the floor the cap puts under
// it, and whether any listing counts. Unrecorded or all stale, it is t.
func (f *Frontier) read(t time.Time) (at, floor time.Time, ok bool) {
	if f == nil {
		return t, t, false
	}
	if f.to != nil {
		return f.to.read(t)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.caught) > 0 && f.wait.expired(t) {
		f.end(catchUpNeverJoined)
	}
	if len(f.caught) > 0 {
		// Catching up: the lowest track's fetched end, no floor and no drop.
		var held time.Duration // how far the most-behind fetch is behind its listing
		for track, c := range f.caught {
			candidate := c.edge.Add(t.Sub(c.seen))
			if l, listed := f.listed[track]; listed {
				listing := l.edge.Add(t.Sub(l.seen))
				held = max(held, listing.Sub(candidate))
				if listing.Before(candidate) {
					candidate = listing
				}
			}
			if !ok || candidate.Before(at) {
				at, ok = candidate, true
			}
		}
		for _, p := range f.wait.pending {
			if candidate := p.edge.Add(t.Sub(p.seen)); candidate.Before(at) {
				at = candidate
			}
		}
		if at.After(t) {
			at = t
		}
		if f.window <= 0 || held <= f.window {
			return at, time.Time{}, true
		}
		// The hold behind the listings passed the window (D-2520-8): an origin
		// that outruns the fetch. Measured against the listing, not the wall
		// clock, since a start the window bound (D-2520-6) is already the window
		// behind the listed edge at the rejoin. The catch-up is over and the cap
		// applies again; what has left the origin's playlist by then the
		// follower skips as left.
		f.end(catchUpOutrun)
		at, ok = time.Time{}, false
	}
	for _, l := range f.listed {
		limit := f.cap(l.target)
		if t.Sub(l.edge) >= limit+3*l.target {
			continue
		}
		candidate := l.edge.Add(t.Sub(l.seen))
		low := t.Add(-limit)
		if candidate.Before(low) {
			candidate = low
		}
		if !ok || candidate.After(at) {
			at, floor, ok = candidate, low, true
		}
	}
	if !ok || at.After(t) {
		return t, t, ok
	}
	return at, floor, true
}

// counts says whether track's listing counts toward the clock at t: listed, and
// not yet the cap plus 3·T behind the wall clock (read's own test).
func (f *Frontier) counts(track api.TrackID, t time.Time) bool {
	if f.to != nil {
		return f.to.counts(track, t)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	l, ok := f.listed[track]
	return ok && (len(f.caught) > 0 || t.Sub(l.edge) < f.cap(l.target)+3*l.target)
}

// Resume sets where a resumed channel's catch-up starts: from, the lowest
// track's newest position on the volume plus one (#2520), the configured
// tracks its end waits for, and loss, the channel's lossTimeout, the longest it
// waits for one that has not joined (D-2520-14); log, nil for none, is told of
// its end (#2665). The stage build sets it, before any follower joins. A nil
// Frontier records nothing.
func (f *Frontier) Resume(from int64, tracks []api.TrackID, loss time.Duration, log *slog.Logger) {
	if f == nil {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.from, f.resumes, f.wait, f.log = from, true, catchUpWait{tracks: tracks, loss: loss}, log
}

// end ends the catch-up, for this Frontier's life, and tells why. Called with
// mu held.
func (f *Frontier) end(reason string) {
	f.caught, f.over = nil, true
	endedCatchUp(f.log, reason)
}

// Disarm ends a resume no track has joined, for this Frontier's life: the
// channel opened on something else, so the volume has moved past the seed. A
// catch-up already running goes on. A nil Frontier records nothing.
func (f *Frontier) Disarm() {
	if f == nil {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.caught) == 0 {
		if f.resumes && !f.over {
			endedCatchUp(f.log, catchUpDisarmed)
		}
		f.over = true
	}
}

// CatchUp is where track's first join of a session starts on a resumed
// channel, given the origin's oldest listed PDT and its listed edge at the
// rejoin, and whether there is a catch-up: none unless Resume was set, once it
// is over, or on an input that does not carry the channel. It registers track
// as catching up from there at at; a track already catching up resumes from its
// fetched edge.
func (f *Frontier) CatchUp(track api.TrackID, oldest, edge, at time.Time) (time.Time, bool) {
	if f == nil {
		return time.Time{}, false
	}
	if f.to != nil {
		if !f.carrying() {
			return time.Time{}, false
		}
		return f.to.CatchUp(track, oldest, edge, at)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.resumes || f.over {
		return time.Time{}, false
	}
	if c, ok := f.caught[track]; ok {
		return c.edge, true
	}
	start := catchUpStart(f.from, f.segment, f.window, oldest, edge)
	if f.caught == nil {
		f.caught = map[api.TrackID]listing{}
	}
	f.wait.hold(track, func(t api.TrackID) bool { _, ok := f.caught[t]; return ok }, start, at)
	f.caught[track] = listing{edge: start, seen: at}
	f.settle(at)
	return start, true
}

// Fetched records the end of a segment of track, delivered or given up, whose
// units had all been passed on at at, while the track catches up. A nil
// Frontier records nothing.
func (f *Frontier) Fetched(track api.TrackID, end, at time.Time) {
	if f == nil || end.IsZero() {
		return
	}
	if f.to != nil {
		if f.carrying() {
			f.to.Fetched(track, end, at)
		}
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if c, ok := f.caught[track]; ok && end.After(c.edge) {
		f.caught[track] = listing{edge: end, seen: at}
	}
	f.settle(at)
}

// settle ends the catch-up at at once every listed track's fetched edge has
// reached its listed edge and every configured track joined, or lossTimeout
// passed waiting for one that did not (D-2520-14): per channel, since the views
// read the lowest track. Called with mu held.
func (f *Frontier) settle(at time.Time) {
	if len(f.caught) == 0 {
		return
	}
	for track, l := range f.listed {
		if c, ok := f.caught[track]; !ok || c.edge.Before(l.edge) {
			return
		}
	}
	if f.wait.done(func(track api.TrackID) bool { _, ok := f.caught[track]; return ok }, at) {
		f.end(catchUpCaughtUp)
	}
}

// catchUpStart is where a resumed channel's catch-up starts (#2520): the latest
// of the volume's newest position + 1 (from, at d each), the origin's oldest
// listed segment plus 2·d (D-2520-5) and the origin's edge at the rejoin less the
// window (D-2520-6; none for a channel with no window). What the volume lacks
// below it stays a closed missing span.
func catchUpStart(from int64, segment, window time.Duration, oldest, edge time.Time) time.Time {
	start := time.Unix(0, 0).UTC().Add(time.Duration(from) * segment)
	if margin := oldest.Add(2 * segment); margin.After(start) {
		start = margin
	}
	if back := edge.Add(-window); window > 0 && back.After(start) {
		start = back
	}
	return start
}

// cap is how far behind the wall clock the channel may run on a playlist of
// target duration T: min(3·T, window − 2·d), and never below zero.
func (f *Frontier) cap(target time.Duration) time.Duration {
	limit := 3 * target
	if f.window > 0 {
		limit = min(limit, f.window-2*f.segment)
	}
	return max(limit, 0)
}

// Target is the largest T over the tracks listed so far, zero before the
// first listing and on a nil Frontier: what a PDT channel's SegmentTimeline
// document adds to its 2·d presentation delay (api.ManifestInput.PresentationDelay;
// the user, 2026-10-31, in place of #1357's cap). It covers the follower's
// reload pace, at most T/2 after an unchanged load, and T/2 more, which the
// trial at T/2 alone showed a player needed. It is a bound from the playlists'
// T, so it does not follow the lag.
func (f *Frontier) Target() time.Duration {
	if f == nil {
		return 0
	}
	if f.to != nil {
		return f.to.Target()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	var largest time.Duration
	for _, l := range f.listed {
		largest = max(largest, l.target)
	}
	return largest
}

// Lag is how far the listings put the channel behind the wall clock at t: zero
// with nothing counting, at most the cap, and while a resumed channel catches
// up the listings' lag plus at most the window (#2520). It is the follower's: a segment's
// deadline is its position's, d·(N+1) plus the 2·d grace, moved by it.
func (f *Frontier) Lag(t time.Time) time.Duration {
	at, _, _ := f.read(t)
	return t.Sub(at)
}

// View is one consumer's reading of the clock: the sink's, which every verdict
// on a position and every silence is judged at, and the redundancy arbiter's.
// A nil Frontier's view is nil, and a nil view reads the wall clock.
func (f *Frontier) View() *FrontierView {
	if f == nil {
		return nil
	}
	return &FrontierView{f: f, pushed: map[api.TrackID]listing{}}
}

// FrontierView is the clock as one consumer reads it, bounded by the media that
// consumer has itself been handed (B1 of the design's review).
//
// The listings move the clock at the load that lists a segment, before the
// segment is fetched, decoded and queued. A backward move is wanted that early:
// the repeats it announces are dropped before anything downstream sees them,
// so nothing else could tell the consumer to wait. A forward move is not. After
// a backward step the channel runs behind; the origin's correcting forward step
// of k then moved the clock k·d forward at the listing, the backstop concluded
// the positions the step skipped before the segment that skipped them arrived,
// and fillStep, reading the moved clock, reached back too short to fill them.
// So each consumer bounds the listings by the newest media it was handed per
// track, extrapolated one d per d as the listings are: a forward move reaches
// it in its own unit order, after the stepped segment's first unit, which is
// in-band without carrying anything in the unit. Per track and the lowest of
// them, because each track's step reaches its own fillStep. A dead track is
// extrapolated from its last unit, so it holds the clock back by no more than it
// stood behind when it died (and never below the cap), and only while its own
// listing still counts.
//
// The view is not monotone: a backward listing moves it back k·d at once. Every
// consumer, in internal/ingest and in internal/channel, tolerates that (the loss
// detector keeps its edge as a maximum, presence compares stored stamps, the
// backstop and the fill only write less). A renderer does not, since a window
// or a gap mark must never retract, so the renderers read what the backstop
// ruled on this clock instead, which is never taken back (#1343).
//
// Not safe for concurrent use: one consumer, one goroutine or one lock.
type FrontierView struct {
	f      *Frontier
	pushed map[api.TrackID]listing
}

// At is the channel's clock at wall instant t, never after t.
func (v *FrontierView) At(t time.Time) time.Time {
	if v == nil {
		return t
	}
	at, _, ok := v.f.read(t)
	if !ok {
		return t
	}
	for track := range v.pushed {
		if !v.f.counts(track, t) {
			// Its listing no longer counts: the track left the playlists, or
			// its origin fell back to the wall clock. Its record goes with it,
			// so a track that died lagged holds the clock back no longer than
			// its own listing does.
			delete(v.pushed, track)
			continue
		}
		if a := v.AtFor(track, t); a.Before(at) {
			at = a
		}
	}
	return at
}

// AtFor is track's own reading of the clock at wall instant t: the listings
// bounded by that track's handed record alone, never below the cap's floor. It
// is the stamp a track's arrival takes for the silence clauses. Stamped on At,
// the minimum over every track, a track's arrival sat as far behind as a
// sibling still held the clock back, and once the sibling let go its silence
// read that much longer at once (#1342, review r3). AtFor is never below At,
// so a stamp can sit above the shared reading a verdict is taken at; that only
// delays the verdict, by at most the hold. The one exception is the loss
// detector's edge: Detector.Saw advances it to the stamp, so its timeout
// clause can run up to a sibling's hold early for a track still on the held
// clock. Down also needs presence's starvation, judged on the shared reading
// and, on this anchor, by the track's own clauses alone, never its position
// against its siblings' (decided by the user, 2026-12-03, #2515), so that
// comes earlier only where LossTimeout is above the starvation threshold (not
// the 2·d default), and never ahead of the wall clock or more
// than the cap ahead of the shared reading.
func (v *FrontierView) AtFor(track api.TrackID, t time.Time) time.Time {
	if v == nil {
		return t
	}
	at, floor, ok := v.f.read(t)
	if !ok {
		return t
	}
	if p, held := v.pushed[track]; held && v.f.counts(track, t) {
		if handed := p.edge.Add(t.Sub(p.seen)); handed.Before(at) {
			at = handed
		}
	}
	if at.Before(floor) {
		at = floor
	}
	return at
}

// Handed records the end of a unit of track the consumer was handed at wall
// instant at, after it has acted on the unit: the newest media's own end and
// arrival, so the record takes the lag a backward step adds as well as the one
// a forward step removes. A unit ending at or before the record's end (an
// overlap, a reordered unit) moves nothing.
//
// The record is the newest unit's, not its segment's: within a segment handed
// in one burst it stands below the listing by up to d until the segment's last
// unit, and so does a stamp taken then. That only ever delays a verdict.
func (v *FrontierView) Handed(track api.TrackID, end, at time.Time) {
	if v == nil || end.IsZero() {
		return
	}
	if p, ok := v.pushed[track]; ok && !end.After(p.edge) {
		return
	}
	v.pushed[track] = listing{edge: end, seen: at}
}
