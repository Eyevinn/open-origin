package channel

import (
	"log/slog"
	"time"

	"github.com/Eyevinn/fluxpackr/internal/monitor"
	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// GEN-7 is the decision that presence.go stops one step short of. presence
// answers "is this track producing", which is an operational SLI and is
// deliberately early — d minus the poll interval, so a dashboard can say the
// input is silent before anything irreversible has happened. GEN-7 answers the
// question after it: how long the channel tolerates that silence before it
// reaches for the generator instead, and how long it will keep serving slate
// before it admits the channel is dead.
//
// Those are different thresholds on purpose, and the ordering between them is
// load-bearing. The loss timeout defaults to 2·d, twice presence's, so every
// track this file fills is a track presence already called missing — which is
// why presence's verdict is an entry condition here rather than a second
// opinion. One package judges whether a track is producing; this one judges how
// much of that the channel puts up with. Two independent notions of "not
// producing" would eventually disagree, and an operator reading DEGRADED beside
// a channel on filler could not tell which of the two was wrong.
//
// That makes presence's threshold a floor, which is the one consequence worth
// stating outright: a loss timeout configured shorter than d minus the poll
// interval does not fill any sooner. Buying nothing is the point — a channel
// that switched sources before anything had said the input was in trouble would
// be a switch nobody could account for afterwards. The schema's default of two
// segments is chosen so it never comes up.
//
// # One gap, two places to read its far end
//
// Everything below is one measurement: the channel's leading edge minus the
// arrival of this track's last real unit. The clauses are not separate rules,
// they are separate answers to where the leading edge is.
//
// Where media is still arriving, the edge is the media's own latest arrival
// stamp. This is presence's relative clause in the units GEN-7 states its
// threshold in: a track whose neighbours have carried the channel two segments
// further has been absent for those two segments whatever a clock says, so
// partial loss is detected with no clock reading at all — which is exactly the
// property that keeps it testable under a ScriptedClock that never advances,
// and the property presence.go paid for and this file must not spend.
//
// Where nothing is arriving, there is no neighbour to measure against and the
// injected clock is the only edge left. This is presence's absolute clause, and
// it is why the whole-ladder-dies case needs a clock at all: when every input
// goes at once no track falls behind any other, so the media stops saying
// anything about how long ago it stopped.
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
// They do not, on their own, fill anything: presence's verdict is still the
// entry condition, and presence reads the sink's clock. In production that costs
// nothing, because the source and the sink are handed the same injected clock —
// a heartbeat and the sink's own tick are two readings of one instant. Under a
// scripted clock that only the source is advanced on, the edge moves and no
// track fills, which is the honest reading of a rule that is a conjunction.
//
// # SourceLost, and what authoritative does not mean
//
// SourceLost is authoritative: a closed socket is a fact, not an inference, and
// spending 2·d re-deriving it from a clock would be pretending not to know. So
// it satisfies the loss timeout outright rather than starting it.
//
// It is authoritative about the fact and not about the action. The debounce
// below still governs when the channel is allowed to change what it is serving,
// because the debounce is not a statement about evidence quality — it is a
// statement about how often an audience should be moved between two sources. A
// contribution feed whose socket closes and reopens twice a second is the exact
// input hysteresis exists for, and honouring every one of those closures
// immediately would be flapping with better citations.
//
// Both paths land in the same state, which is the property worth naming: a
// killed process (socket closes, SourceLost) and a wedged one (socket open,
// silence) both end up with every track filled and the channel in FILLER. The
// second is slower by the loss timeout, and that is the only difference.
//
// "Filled" there is this file's decision, and the decision is not yet the
// channel's state. Everything below answers whether the channel should reach for
// the generator; whether the generator takes the target is fill.go's to
// discover, and channel_state names what is going out — so what presence reports
// FILLER on is the tracks the generator actually stood in for (fill.go's
// covered, presence.go's fill). A ladder no generator supports reaches both
// paths' end and reads DEGRADED, with nothing produced and
// segments_missed_deadline_total moving, however certain this file is that it
// wants filling. The two words coincide on every channel slate can cover, which
// is why this file may go on stating its thresholds in FILLER's vocabulary
// without being what publishes it.
//
// Both paths are reachable from a running channel, which they were not until
// #14: internal/hub forks the source's event stream, so the sink's consume loop
// folds every api.SourceEvent in here before it evaluates (see sourceSaid). The
// first path used to exist only in this file's tests, and the sentence above
// used to describe an intention.
//
// Which outages actually take the first path is a property of the transport, and
// on M1's two it is a narrower set than "the encoder died". UDP and RTP are
// connectionless: the socket stays bound and silent when the sender goes away,
// no read fails, and internal/ingest emits SourceLost only where a read or a
// bind does. So the common outage on those transports is the second path, and
// what the first one carries there is bind failures, read failures, and the
// rebind that follows each. It becomes the ordinary path for the
// connection-oriented transports M3 brings, where a closed connection is an
// immediate signal rather than an absence.
//
// # Recovery is never declared on one unit
//
// The fill ends when real media has been sustained for the hysteresis window,
// measured on the same edge. One stray packet from a half-dead encoder moves
// lastReal and starts a run; a run that breaks before the window closes is
// discarded and starts over. Without that, a link delivering one packet per
// second would take the channel live→filler→live once a second, and every
// player on it would re-buffer each time.
//
// The run starts at the first unit stamped after the run last broke — the
// transition into filler, or any silence or loss since — not at the first unit
// to arrive. A demux resuming after an outage first completes the frame it was
// holding when the input died, stamped with that frame's pre-cut arrival
// (internal/demux, deliberately: a buffered unit dates from when it arrived),
// and a run seeded from that stamp would be credited with the whole outage and
// end the fill inside one tick of the resume (#72). The break, not the
// transition, is the right fence: a frame held across a later cut inside one
// span is stamped after the transition and still belongs to a run that is over. The same stamp is still the right clock for lastReal, which is the
// near end of a gap: the unit did arrive when its stamp says, and moving the
// near end to it shortens no gap the edge has already measured. What it may not
// be is the start of a run that has to be sustained from here.
//
// A run is broken by any silence presence would have reported on a live track
// — the edge reaching lastReal plus policy.Silence, which is presence's own
// threshold — and not only by a gap that has itself reached the loss timeout.
// The defaults are where that matters: the window is one second longer than
// the timeout, so a return of two seconds that then dies reaches the window
// before its silence reaches the timeout, and the fill ended on a track
// receiving nothing, then re-opened a span whose from lay below the last one's
// to (#71).
//
// That is not the second notion of "not producing" the head of this file
// refuses. presence measures production, and on a filled track production is
// the generator's: its units reach presence.saw through deliver exactly as real
// ones do, so a filled track's lastSeen is always fresh and presence cannot see
// its input go quiet again. The detector measures ingest — lastReal is real
// media only — and a filled track is precisely where the two measurements part.
// Silence is presence's number read off the detector's clock, so an operator
// still has two thresholds to know and not three.
//
// The window is applied in both directions, from the last transition. A channel
// that just came off filler does not go back on for a window, and vice versa,
// so "at most one transition per window" is a property of the machine rather
// than a hope about the input. It is stated per track, not per channel, because
// AD-5 makes every decision here per track: audio-gone/video-fine fills audio,
// and video's untouched fill state is why.
//
// # Max-filler, and why FILLER is not a fifth state away from dead
//
// A non-zero max duration bounds how long the channel serves slate before it is
// declared dead. Declared, and reported, and nothing else: the state stays
// FILLER because slate is still what is going out, and a channel does not stop
// serving media because a threshold elapsed. presence.go's argument against a
// fifth channel state applies verbatim — the two sides of dead-versus-not-dead
// page the same operator with the same response, and the alarm is what pages.
// The metric carries it, and the sink decides what to do about it (GEN-4, #7).
// The log carries it too, because a gauge is a fact with no time attached and
// the operator the alarm pages arrives at the log looking for one: see
// declareDead.
//
// It measures the wholly-on-filler span, not the degraded one. A channel with
// live video and filled audio is contributing real media and is DEGRADED; a
// max-filler alarm on it would tell an operator the channel is dead while it is
// visibly not. Zero means no bound, which is the right default for an
// always-on channel: an unattended slate is better than dead air.

// fillerPolicy is the three GEN-7 thresholds, as a plain struct.
//
// Plain, rather than internal/config's Filler, because this package decides when
// to reach for the generator and not how an operator spells it. The config plane
// validates and defaults (#3) and the sink translates (#7); a detector that
// imported the decoded shape would make every test here construct a channel
// document to say "two seconds".
type fillerPolicy struct {
	// LossTimeout is how long a gap may stand before the track is filled. Non-
	// positive leaves only SourceLost — the clock-driven clauses are switched
	// off rather than made instantaneous, because a zero threshold would fill
	// every track between two units.
	LossTimeout time.Duration

	// Hysteresis is how long real media must be sustained before a fill ends,
	// and the minimum spacing between one track's transitions. Non-positive
	// removes the debounce entirely.
	Hysteresis time.Duration

	// MaxDuration is how long the channel may be wholly on filler before it is
	// declared dead. Zero means indefinitely.
	MaxDuration time.Duration

	// Silence is presence's absolute threshold — the sink's own starvation
	// threshold, d minus the poll interval — and it is what breaks a run of
	// real media on a track the generator is feeding (#71, see the header).
	// The sink sets it from that threshold rather than from the channel
	// document, so no caller spells it. Non-positive leaves a run to break on
	// the loss timeout alone.
	Silence time.Duration

	// GOPPolicy is GEN-8's, and it is here rather than beside the detector's
	// own state because the channel document says it in the same block. Nothing
	// in this file reads it: corrupt-GOP handling is decided at segment
	// completion and never consults the detector (AD-7), so the value travels
	// through to internal/packager and fill.go's Conceal and is inert here. The
	// empty string is "short", which is the schema's default.
	GOPPolicy string
}

// fillReporter is the slice of monitoring this file writes, declared here rather
// than taken as a monitor.Reporter for the reason every other stage declares its
// own: the detector calls one method, and the assertion that monitor.Reporter
// satisfies it lives in stages.go with the others.
type fillReporter interface {
	// FillerExceeded reports whether the channel has been on filler longer than
	// its configured maximum — the MON-11 alarm the max duration exists to arm.
	FillerExceeded(exceeded bool)
}

// fill is one evaluation's verdict: which tracks the generator feeds, the
// channel-level word for that, and whether the max-filler bound has gone.
//
// Tracks is the detector's own map and is read-only to its caller, on the same
// single-goroutine ownership rule presence states: the sink's consume loop is
// the only thing that evaluates, so a copy per tick would be garbage produced to
// defend against a caller that does not exist.
type fill struct {
	Tracks map[api.TrackID]bool
	State  api.ChannelState
	Dead   bool
}

// Filled reports whether the generator feeds this track.
func (f fill) Filled(track api.TrackID) bool { return f.Tracks[track] }

// fillState is the channel-level word for a per-track fill decision, and it is
// the whole of AD-5: FILLER when the generator feeds every declared track,
// DEGRADED when it feeds some of them, LIVE when it feeds none.
//
// It takes two counts rather than the maps, because both callers — this file's
// detector and presence's reassess — already have the loop they count in, and
// the rule that must not be written twice is the three-way comparison and not
// the iteration.
func fillState(declared, filled int) api.ChannelState {
	switch {
	case declared > 0 && filled >= declared:
		return monitor.ChannelFiller
	case filled > 0:
		return monitor.ChannelDegraded
	default:
		return monitor.ChannelLive
	}
}

// lossDetector is GEN-7's state machine for one generation's declared track set.
//
// It holds no lock and starts no goroutine. Like presence, exactly one goroutine
// touches it — the sink's consume loop, which is where the injected clock's tick
// is already consumed for PKG-5 (AD-4). That is what makes every threshold here
// scriptable: there is no timer to fire early and no wall clock to read.
type lossDetector struct {
	policy fillerPolicy
	report fillReporter

	// log is where the max-filler transition is announced. Nil discards, which
	// is what every box-level test wants and what the sink hands over when its
	// caller named no logger.
	log *slog.Logger

	// declared is the track set this generation opened with, and the
	// denominator FILLER is defined against. A map for membership; the value is
	// unused.
	declared map[api.TrackID]struct{}

	// edge is the channel's leading edge — the far end of every gap measured
	// here, and the later of the injected clock and the latest thing any source
	// said. It only ever moves forward.
	edge time.Time

	// lastReal is the arrival of the last real unit per track. Real, so slate
	// arriving through the same path in #7 cannot end its own fill.
	lastReal map[api.TrackID]time.Time

	// filled is the decision, per track.
	filled map[api.TrackID]bool

	// since is when a track's current run of real media began, zero when it has
	// none in progress. It is reset rather than extended whenever the run
	// breaks, which is what makes recovery a sustained condition and not a
	// single unit.
	since map[api.TrackID]time.Time

	// broken is the edge at which a track's run of real media last broke —
	// the transition into filler, or a silence or a loss after it. A unit
	// stamped before it belongs to a run that is over and cannot start the
	// next one (#72, both faces).
	broken map[api.TrackID]time.Time

	// changed is when a track's fill decision last moved, zero before its
	// first transition. Zero rather than the generation's opening instant: a
	// channel must be able to reach for filler on its first loss without
	// waiting out a window it never toggled in.
	changed map[api.TrackID]time.Time

	// lost is the transport's own verdict, latched. It is channel-wide because
	// SourceEvents are: a source speaks for the contribution feed, not for one
	// of the tracks demuxed out of it.
	lost bool

	// fillingSince is when the channel last became wholly filled, zero when it
	// is not. It is the only thing max-filler measures.
	fillingSince time.Time

	// dead is whether the max-filler bound has been exceeded, and stated so
	// the report happens on a change rather than on every tick.
	dead bool
}

// newLossDetector builds the machine for one generation's declared tracks and
// decides nothing yet.
//
// at is the generation's opening instant, and it seeds both the leading edge and
// every track's last-real-unit stamp. Seeding rather than leaving them zero is
// what makes a channel that never receives anything fill on the loss timeout
// after it opened, instead of on the loss timeout after the epoch (GEN-5's cold
// start, #9, arrives at the same answer from the other side).
func newLossDetector(policy fillerPolicy, report fillReporter, log *slog.Logger,
	tracks []trackSpec, at time.Time) *lossDetector {

	d := &lossDetector{
		policy:   policy,
		report:   report,
		log:      log,
		declared: make(map[api.TrackID]struct{}, len(tracks)),
		edge:     at,
		lastReal: make(map[api.TrackID]time.Time, len(tracks)),
		filled:   make(map[api.TrackID]bool, len(tracks)),
		since:    make(map[api.TrackID]time.Time, len(tracks)),
		broken:   make(map[api.TrackID]time.Time, len(tracks)),
		changed:  make(map[api.TrackID]time.Time, len(tracks)),
	}
	for _, track := range tracks {
		d.declared[track.id] = struct{}{}
		d.lastReal[track.id] = at
	}
	return d
}

// coldStart declares every track filled before a tick has run.
//
// It is GEN-5 stated in this file's vocabulary: a channel whose Configuration
// was synthesised has no ingest to have lost, so there is no gap to time out and
// the fill is an opening condition rather than a verdict. Nothing else is
// seeded — no transition is recorded, so the first sustained run of real media
// ends the fill on the hysteresis alone, the way it would end any other.
func (d *lossDetector) coldStart() {
	for track := range d.declared {
		d.filled[track] = true
	}
}

// saw records a real unit for a track.
//
// It is the same event presence's saw consumes and deliberately takes the
// unit's arrival stamp rather than a clock reading, for the same reason: a unit
// already buffered in the pipeline when an encoder exits dates from when it
// arrived, not from when this loop got to it.
//
// A real unit also clears the transport latch. SourceLost said the socket was
// gone and a unit says media is flowing, and of two contradicting facts the
// later one wins — a latch nothing could clear would keep a reconnected channel
// on filler forever if a reconnect event were ever missed.
func (d *lossDetector) saw(track api.TrackID, at time.Time) {
	if _, declared := d.declared[track]; !declared {
		return
	}
	d.advance(at)
	if previous := d.lastReal[track]; at.After(previous) {
		d.lastReal[track] = at
	}
	// A run starts from the first unit stamped after the run last broke, not
	// from the first unit to arrive (#72, see the header).
	if d.since[track].IsZero() && at.After(d.broken[track]) {
		d.since[track] = at
	}
	d.lost = false
}

// observe folds one api.SourceEvent in.
//
// Only SourceLost changes a decision. Connected and reconnected clear the latch
// without ending any fill, because a transport coming back is not media coming
// back: the encoder behind it may still be dead, and a channel that went live
// on the strength of a TCP handshake would be publishing empty segments. What
// ends a fill is media, sustained, and nothing else.
func (d *lossDetector) observe(event api.SourceEvent) {
	d.advance(event.At)
	switch event.Kind {
	case api.SourceLost:
		d.lost = true
		// Every run of real media in progress is over: the socket carrying it
		// is gone, so no track can be part-way to recovery.
		for track := range d.declared {
			if !d.since[track].IsZero() {
				d.since[track], d.broken[track] = time.Time{}, d.edge
			}
		}
	case api.SourceConnected, api.SourceReconnected:
		d.lost = false
	case api.SourceHeartbeat:
		// The edge advance above is the whole effect, and it is the point: a
		// heartbeat is proof that time is passing on a silent channel.
	}
}

// evaluate is the tick. starved is presence's per-track verdict — the merged
// relative, absolute and missed-deadline clauses — and gates every clock-driven
// decision here: this file never concludes a track is in trouble that presence
// has not already said so about.
func (d *lossDetector) evaluate(now time.Time, starved map[api.TrackID]bool) fill {
	d.advance(now)

	filled := 0
	for track := range d.declared {
		d.decide(track, d.down(track, starved[track]))
		if d.filled[track] {
			filled++
		}
	}

	state := fillState(len(d.declared), filled)
	d.bound(state)
	return fill{Tracks: d.filled, State: state, Dead: d.dead}
}

// down is whether a track is currently without input: the transport says so, or
// presence says so and the gap has stood for the loss timeout.
func (d *lossDetector) down(track api.TrackID, starved bool) bool {
	if d.lost {
		return true
	}
	if !starved || d.policy.LossTimeout <= 0 {
		return false
	}
	return !d.edge.Before(d.lastReal[track].Add(d.policy.LossTimeout))
}

// decide applies the debounce and moves one track's fill state.
func (d *lossDetector) decide(track api.TrackID, down bool) {
	if down || d.quiet(track) {
		// A gap breaks whatever run of real media was accumulating, whether or
		// not the track is filled. A track still inside its window when the
		// input dies again starts its next recovery from scratch — from the
		// silence presence would have called, not only from a gap that has
		// reached the loss timeout (#71).
		if !d.since[track].IsZero() {
			// A run in progress is discarded, and the fence moves to here: a
			// unit stamped before this instant belongs to the run that just
			// ended. Moving it on every silent tick instead would fence out
			// media that arrived during the last poll and was still queued —
			// and, under a scripted clock, a cold start's whole feed.
			d.since[track], d.broken[track] = time.Time{}, d.edge
		}
	}
	if d.filled[track] == down {
		return
	}
	if !d.settled(track) {
		return
	}
	if !down {
		// Coming back needs a sustained run, not merely the absence of a gap.
		// The gap closed on the first unit; the window is measured from there.
		if start := d.since[track]; start.IsZero() || d.edge.Before(start.Add(d.policy.Hysteresis)) {
			return
		}
	}
	d.filled[track] = down
	d.changed[track] = d.edge
	if down {
		// Going onto filler fences the run too, whether or not one was in
		// progress: nothing stamped before this instant is media coming back.
		d.broken[track] = d.edge
	}
}

// flowing is whether real media is arriving on a track right now: a run is in
// progress, by this file's own reading of what a run is — units stamped after
// the last break, with no silence presence would have called since (#71, #72).
//
// It is what the tick's fill defers to (fill.go's fillTracks). A track whose run
// is in progress owns the position the clock is in, whether or not the detector
// has yet believed the recovery: the media for that position is on its way,
// lagging the clock by ADR-0002's snap residual, and a fill that took the
// position first would hand the returning feed nothing to write into (#79).
func (d *lossDetector) flowing(track api.TrackID) bool {
	return !d.since[track].IsZero()
}

// quiet is whether a track has delivered nothing for presence's threshold: the
// silence presence's absolute clause would report on a live track, read off the
// detector's own input-only clock because a filled track's presence is fed by
// the generator (#71, see the header).
func (d *lossDetector) quiet(track api.TrackID) bool {
	if d.policy.Silence <= 0 {
		return false
	}
	return !d.edge.Before(d.lastReal[track].Add(d.policy.Silence))
}

// settled reports whether a track is far enough past its last transition to
// have another one. A track that has never transitioned always is.
//
// The window is Hysteresis, the same one decide() measures a returning run
// against. That is the schema's rule and not a coincidence of this file — one
// knob is "how long real media must be sustained before the fill ends" and "the
// minimum spacing between one track's transitions in either direction" — so a
// recovery is believed at the later of the two, and an observer timing one from
// the outside is timing max(the run, the spacing). #59 measured which of them
// holds a live recovery and recorded it where such an observer reads it
// (internal/live/filler_live_test.go, the hysteresis assertion).
func (d *lossDetector) settled(track api.TrackID) bool {
	last := d.changed[track]
	if last.IsZero() || d.policy.Hysteresis <= 0 {
		return true
	}
	return !d.edge.Before(last.Add(d.policy.Hysteresis))
}

// bound applies the max-filler duration to the channel-level state.
func (d *lossDetector) bound(state api.ChannelState) {
	if state != monitor.ChannelFiller {
		// Cleared before the span is forgotten, in that order, so that the
		// clearing line can still name the span it is clearing (see announce).
		d.declareDead(false)
		d.fillingSince = time.Time{}
		return
	}
	if d.fillingSince.IsZero() {
		d.fillingSince = d.edge
	}
	if d.policy.MaxDuration <= 0 {
		return
	}
	d.declareDead(!d.edge.Before(d.fillingSince.Add(d.policy.MaxDuration)))
}

// declareDead reports the alarm when it changed, to the metric and to the log.
//
// To both, because a gauge flip is a fact with no time attached. MON-11 expects
// an operator to alert on filler_max_duration_exceeded, and until this line
// existed the page arrived with nothing in the log to correlate it against: the
// alarm was the one channel-level transition the node made silently.
//
// A log line and not a timeline event, because the alarm changes nothing about
// what is published — the state stays FILLER and the slate keeps going out — so
// a view service regenerating this span from the log needs no row for it
// (ARC-3), and pkg/api is frozen besides. A log line and not a hub trace,
// because a TraceEvent carries one Detail string, and what announce has to say
// would have to go into it as prose.
func (d *lossDetector) declareDead(dead bool) {
	if d.dead == dead {
		return
	}
	d.dead = dead
	if d.report != nil {
		d.report.FillerExceeded(dead)
	}
	d.announce(dead)
}

// announce writes the transition: the span it is about, and how long that span
// had run when the threshold was crossed.
//
// # The duration is the measurement, and the two instants are not
//
// The span is stated three times over — its start, its end, and its length —
// which looks like one fact too many and is not. The bound is applied by
// comparing two instants this package took from the injected clock (see bound),
// and a Go instant taken from a clock carries a monotonic reading that its
// comparisons prefer and that no rendering of it can show. So `elapsed` is the
// quantity the threshold was actually applied to, and `at` and `since` are the
// same span as the wall clock will admit it — which is what an operator needs to
// line the alarm up against filler.opened, a segment's availability, or another
// node's log.
//
// The two readings do not agree, and the difference is not noise. A wall clock
// under NTP discipline is slewed against the monotonic one continuously: at the
// few tens of ppm that is ordinary, a 30 s monotonic span renders as 30 s minus
// a millisecond or so of wall clock. An observer subtracting the rendered
// instants therefore finds the channel was declared dead *inside* its own
// allowance, every time, by an amount that is far too small to see and far too
// systematic to be jitter. That is #62, and `elapsed` is the answer to it: the
// interval the node measured is a duration, and a duration is the only form of
// it that survives being written down.
//
// Nanosecond precision on the instants for the neighbouring reason, rather than
// the timeline's whole seconds: a bound stated in seconds cannot be correlated
// against a granularity of one second.
//
// Both edges are warnings. An operator filtering to warnings would otherwise
// see every alarm and no clearing, which is the one pair a log has to keep
// together.
func (d *lossDetector) announce(dead bool) {
	if d.log == nil {
		return
	}
	message := "the channel is no longer wholly on filler and is no longer declared dead"
	if dead {
		message = "the channel has been wholly on filler past its maximum and is declared dead"
	}
	d.log.Warn(message,
		"at", d.edge.UTC().Format(time.RFC3339Nano),
		"since", d.fillingSince.UTC().Format(time.RFC3339Nano),
		"elapsed", d.edge.Sub(d.fillingSince),
		"maxDuration", d.policy.MaxDuration)
}

// advance moves the leading edge, which never goes backwards. Out-of-order
// arrival stamps and an event whose source stamped it before this channel
// started are both ordinary, and neither may shorten a gap already measured.
func (d *lossDetector) advance(at time.Time) {
	if at.After(d.edge) {
		d.edge = at
	}
}
