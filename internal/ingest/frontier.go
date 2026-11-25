package ingest

import (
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
// One Frontier per channel, built by internal/channel for this anchor alone;
// every other channel has none, and a nil Frontier reads the wall clock. An
// input's branch holds a view of it (to, carrying) that records only while the
// input carries the channel, as PDTFacts does, so a hot standby's origin never
// sets the channel's clock.
type Frontier struct {
	// to is the channel's Frontier when this is one input's view of it, which
	// records only while carrying says the input carries the channel.
	to       *Frontier
	carrying func() bool

	// window and segment are the channel's, for the cap's second term.
	window, segment time.Duration

	mu     sync.Mutex
	listed map[api.TrackID]listing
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
	return ok && t.Sub(l.edge) < f.cap(l.target)+3*l.target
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
// with nothing counting, at most the cap. It is the follower's: a segment's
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
// consumer in this package and in internal/channel tolerates that (the loss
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
// clock. Down also needs presence's starvation, judged on the shared reading,
// so that comes earlier only where LossTimeout is above the starvation
// threshold (not the 2·d default), and never ahead of the wall clock or more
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

// UnitEnd is where a pulled unit's media ends on the wall clock: its decode time
// plus its duration, on the epoch the hls-program-date-time anchor shifts every
// pulled tfdt onto, in the timescale an hls-pull input delivers in.
func UnitEnd(unit api.MediaUnit) time.Time {
	end := unit.DTS + unit.Duration
	return time.Unix(end/deliveredTimescale, (end%deliveredTimescale)*int64(time.Second)/deliveredTimescale)
}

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
// One Arrivals per channel, built by internal/channel. An input's branch holds a
// view of it (to, carrying) whose sockets count only while the input carries
// the channel, so a hot standby's queue never holds the clock back. A nil
// Arrivals reads the wall clock.
type Arrivals struct {
	to       *Arrivals
	carrying func() bool

	// limit is window − 2·d, the most the clock may run behind.
	limit time.Duration

	mu      sync.Mutex
	next    int
	waiting map[int]Waiting
}

// Waiting is one socket's report: how long the oldest datagram in its queue has
// waited, and whether one waits at all.
type Waiting func() (age time.Duration, waits bool)

// NewArrivals is the input clock of a channel keeping window at segment
// duration d.
func NewArrivals(window, segment time.Duration) *Arrivals {
	return &Arrivals{limit: max(window-2*segment, 0), waiting: map[int]Waiting{}}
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

// At is the channel's input clock at wall instant t: t less the age of the
// oldest datagram waiting on any socket, never more than the limit behind t.
func (a *Arrivals) At(t time.Time) time.Time {
	if a == nil {
		return t
	}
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
	return t.Add(-min(lag, a.limit))
}
