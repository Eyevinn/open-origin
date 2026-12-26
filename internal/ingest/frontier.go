package ingest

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
// session (Fetched, hlsSession.tell). While any track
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

// The reasons a catch-up ends, as the line that tells of it names them (#2665,
// the user 2026-12-10).
const (
	catchUpCaughtUp    = "caught-up"          // every track fetched its listed edge
	catchUpOutrun      = "outrun"             // a track's fetch fell more than the window behind (D-2520-8)
	catchUpNeverJoined = "track-never-joined" // lossTimeout passed waiting for a configured track (D-2520-14)
	catchUpDisarmed    = "disarmed"           // the channel opened on something else before any track joined
)

// endedCatchUp tells log, nil for none, that the catch-up ended and why.
func endedCatchUp(log *slog.Logger, reason string) {
	if log != nil {
		log.Info("the resumed channel's catch-up ended", "reason", reason)
	}
}

// catchUpWait is the catch-up's wait for the configured tracks it has not seen
// join (D-2520-14). From the first join, each holds the clock where that join
// started, as if it had joined there too, so a late first read finds its
// positions not yet due. Once every track it caught reached its listed edge,
// one that has not joined within the channel's lossTimeout no longer holds the
// end or the clock, as the filler gives such a track up after it too.
type catchUpWait struct {
	tracks  []api.TrackID
	loss    time.Duration
	since   time.Time // when every caught track had reached its edge; zero before
	pending map[api.TrackID]pendingTrack
}

// pendingTrack is where a configured track that has not joined holds the
// clock: the first join's start, seen at that join's instant.
type pendingTrack struct{ edge, seen time.Time }

// hold makes every configured track but joining, and none caught, pending at
// the first join's start edge, seen at seen.
func (w *catchUpWait) hold(joining api.TrackID, caught func(api.TrackID) bool, edge, seen time.Time) {
	if w.pending == nil {
		w.pending = map[api.TrackID]pendingTrack{}
		for _, track := range w.tracks {
			if track != joining && !caught(track) {
				w.pending[track] = pendingTrack{edge: edge, seen: seen}
			}
		}
	}
	delete(w.pending, joining)
}

// done says whether the end may come at at, the caught tracks all at their
// edge: every configured track has joined. If one has not, the wait for it
// starts at the first such at, and the clock's next reading after loss ends
// the catch-up (expired).
func (w *catchUpWait) done(caught func(api.TrackID) bool, at time.Time) bool {
	missing := false
	for _, track := range w.tracks {
		missing = missing || !caught(track)
	}
	if missing && w.since.IsZero() {
		w.since = at
	}
	return !missing
}

// expired says whether the wait for a track that never joined is over at t.
func (w *catchUpWait) expired(t time.Time) bool {
	return !w.since.IsZero() && t.Sub(w.since) >= w.loss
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
// view of it (to, carrying) whose sockets count only while the input carries
// the channel, so a hot standby's queue never holds the clock back. A nil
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
