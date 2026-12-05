package channel

import (
	"log/slog"
	"maps"
	"time"

	"github.com/Eyevinn/open-origin/internal/loss"
	"github.com/Eyevinn/open-origin/internal/monitor"
	"github.com/Eyevinn/open-origin/pkg/api"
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
// # Where the gap itself is measured
//
// The measurement is not here. internal/loss holds it — the leading edge, the
// per-subject last-real-unit stamp, the transport latch, the run of real media
// and the four predicates over them — and its package doc is where the two
// clauses, the heartbeat's role and the fence a broken run leaves behind are
// argued. It moved there because m3-contribution AD-3's arbiter reaches the
// same verdict per input that this file reaches per track, and internal/ingest
// cannot import this package (internal/channel imports internal/ingest, see
// stages.go). The same refusal of "two independent notions of not producing"
// that this header aims at presence is what forbids a second copy of the rule
// for the arbiter, so there is one copy and both callers instantiate it.
//
// What stayed is everything that reads internal/monitor or speaks about a
// channel: the fill verdict, the three-way state word, the max-filler bound and
// its alarm. That split is the import graph's and not a preference — see
// internal/loss's package doc.
//
// # SourceLost, and what authoritative does not mean
//
// internal/loss argues why a closed socket satisfies the loss timeout outright
// and why the debounce still governs when the channel may act on it. The
// consequence worth stating in this file's vocabulary is that both paths land
// in the same state: a killed process (socket closes, SourceLost) and a wedged
// one (socket open, silence) both end up with every track filled and the
// channel in FILLER. The second is slower by the loss timeout, and that is the
// only difference.
//
// "Every track" is every track of the input whose socket closed, and on a
// channel fed by one input that is the same thing. On one fed by several it is
// not: a SourceLost names its input (ingest.LostInput), and the sink latches
// only that input's tracks, so the audio input of a video-plus-audio pair going
// away fills audio and reports DEGRADED, exactly as the silence path does
// (#349, sink.go's lostTracks).
//
// "Filled" there is this file's decision, and the decision is not yet the
// channel's state. Everything below answers whether the channel should reach
// for the generator; whether the generator takes the target is fill.go's to
// discover, and channel_state names what is going out — so what presence
// reports FILLER on is the tracks the generator actually stood in for (fill.go's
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
// The rule is internal/loss's and its reasons are argued there. Its one
// channel-level consequence: the hysteresis window is applied in both
// directions from the last transition, per track and not per channel, because
// AD-5 makes every decision here per track — audio-gone/video-fine fills audio,
// and video's untouched fill state is why.
//
// That is not the second notion of "not producing" the head of this file
// refuses. presence measures production, and on a filled track production is
// the generator's: its units reach presence.saw through deliver exactly as real
// ones do, so a filled track's lastSeen is always fresh and presence cannot see
// its input go quiet again. The detector measures ingest — its lastReal is real
// media only — and a filled track is precisely where the two measurements part.
// Silence is presence's number read off the detector's clock, so an operator
// still has two thresholds to know and not three.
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

// fillerPolicy is GEN-7's thresholds as this package spells them: the three the
// detector's own machine reads, embedded from internal/loss, and the two only a
// channel has.
//
// Plain, rather than internal/config's Filler, because this package decides when
// to reach for the generator and not how an operator spells it. The config plane
// validates and defaults (#3) and the sink translates (#7); a detector that
// imported the decoded shape would make every test here construct a channel
// document to say "two seconds".
//
// Embedded rather than copied field by field so the two cannot drift: a
// threshold the machine reads is declared once, where the machine is. The one
// cost is that a composite literal has to name the embedded struct — Go does not
// promote fields into literals — which is why the handful of construction sites
// in this package say fillerPolicy{Policy: loss.Policy{…}}.
type fillerPolicy struct {
	// Policy is the machine's own three thresholds: LossTimeout, Hysteresis and
	// Silence. Their meanings are internal/loss's to state.
	loss.Policy

	// MaxDuration is how long the channel may be wholly on filler before it is
	// declared dead. Zero means indefinitely. It stays here because nothing in
	// the machine reads it: bound and declareDead are this package's.
	MaxDuration time.Duration

	// GOPPolicy is GEN-8's, and it is here rather than beside the detector's
	// own state because the channel document says it in the same block. Nothing
	// in this file reads it: corrupt-GOP handling is decided at segment
	// completion and never consults the detector (AD-7), so the value travels
	// through to internal/packager and fill.go's Conceal and is inert here. The
	// empty string is "short", the packager's zero PolicyShort; the schema's
	// default is pad, and a declared channel states it.
	GOPPolicy string

	// Poll is how often the sink evaluates the detector, which is how far apart
	// two tracks' releases have to be before a tick can land between them
	// (#319, evaluate). Like Silence it is not the caller's to set: NewSink
	// fills it in from its own deadline cadence.
	Poll time.Duration

	// SegmentGranular is the sink's own bit, copied in by NewSink. On such a
	// channel a filled track's recovering run is broken by Down only once the
	// gap reaches max(LossTimeout, Silence), the number its fill was entered
	// at (#1299, evaluate).
	SegmentGranular bool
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
// Tracks is the detector's own map, or a copy of it while a release is held
// back (see releasingBy), and is read-only to its caller, on the same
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

// lossDetector is GEN-7 for one generation's declared track set: internal/loss's
// machine over api.TrackID, plus the channel-level word for its verdict and the
// max-filler bound over that word.
//
// It holds no lock and starts no goroutine — the machine's property, and this
// wrapper adds nothing that would spend it. Like presence, exactly one goroutine
// touches it: the sink's consume loop, which is where the injected clock's tick
// is already consumed for PKG-5 (AD-4).
type lossDetector struct {
	core   *loss.Detector[api.TrackID]
	policy fillerPolicy
	report fillReporter

	// log is where the max-filler transition is announced. Nil discards, which
	// is what every box-level test wants and what the sink hands over when its
	// caller named no logger.
	log *slog.Logger

	// fillingSince is when the channel last became wholly filled, zero when it
	// is not. It is the only thing max-filler measures.
	fillingSince time.Time

	// dead is whether the max-filler bound has been exceeded, and stated so
	// the report happens on a change rather than on every tick.
	dead bool

	// held is each track whose fill the machine released less than a poll ago
	// while a sibling's release was due inside that poll, and when the poll
	// ends. It is reported filled until then (see releasingBy).
	held map[api.TrackID]time.Time
}

// newLossDetector builds the machine for one generation's declared tracks and
// decides nothing yet.
//
// at is the generation's opening instant; what it seeds and why is internal/
// loss's New.
func newLossDetector(policy fillerPolicy, report fillReporter, log *slog.Logger,
	tracks []trackSpec, at time.Time) *lossDetector {

	subjects := make([]api.TrackID, 0, len(tracks))
	for _, track := range tracks {
		subjects = append(subjects, track.id)
	}
	return &lossDetector{
		core:   loss.New(policy.Policy, subjects, at),
		policy: policy,
		report: report,
		log:    log,
		held:   map[api.TrackID]time.Time{},
	}
}

// saw records a real unit for a track, and observe folds one api.SourceEvent in.
// Both are the machine's, forwarded so this package's call sites read in this
// package's vocabulary.
func (d *lossDetector) saw(track api.TrackID, at time.Time) {
	d.core.Saw(track, at)
}

func (d *lossDetector) observe(event api.SourceEvent, tracks ...api.TrackID) {
	d.core.Observe(event, tracks...)
}

// lapsed is whether a silence that ends at a unit's stamp, judged before saw
// records the unit, lapsed past the loss timeout: Down, with the edge at the
// later of itself and the stamp. The debounce is not asked. It spaces the
// verdict's transitions, and the fill a lapsed silence takes moves no verdict
// (fillSkipped records no transition), so a silence inside the debounce of the
// last transition is filled whether or not a tick found it down there (#2270,
// and #2300, the user's decision of 2026-11-23, which reverses #2230's option
// a). fillSilence reads it between two ticks. The edge it advances is the one
// saw advances it to next.
func (d *lossDetector) lapsed(track api.TrackID, at time.Time, starved bool) bool {
	d.core.Advance(at)
	return d.core.Down(track, starved)
}

// flowing is whether real media is arriving on a track right now — the
// machine's Flowing, and fill.go's fillTracks is what defers to it.
func (d *lossDetector) flowing(track api.TrackID) bool { return d.core.Flowing(track) }

// filled is the decision map, which generation.go hands to the presence tracker
// so a fill already in force is an opening condition there too.
func (d *lossDetector) filled() map[api.TrackID]bool { return d.core.Verdicts() }

// coldStart declares every track filled before a tick has run.
//
// It is GEN-5 stated in this file's vocabulary, and the machine's Declare is why
// it records no transition: the first sustained run of real media ends the fill
// on the hysteresis alone, the way it would end any other.
func (d *lossDetector) coldStart() {
	for track := range d.core.Subjects() {
		d.core.Declare(track, true)
	}
}

// evaluate is the tick. starved is presence's per-track verdict — the merged
// relative (except on hls-program-date-time), absolute and missed-deadline
// clauses — and gates every clock-driven decision the machine makes: this
// package never concludes a track is in trouble that presence has not already
// said so about.
func (d *lossDetector) evaluate(now time.Time, starved map[api.TrackID]bool) fill {
	d.core.Advance(now)

	for track := range d.core.Subjects() {
		was := d.core.Verdict(track)
		starve := starved[track]
		// A filled track is always starved to presence, so Down broke its
		// recovering run at the loss timeout, which a healthy delivery longer
		// than it reaches every time: the fill never ended at k = 3 (#1299). On a
		// segment-granular channel Down is gated at max(LossTimeout, Silence)
		// instead, so the run breaks at Silence, through Decide's own Quiet,
		// whatever the loss timeout. The entry, and every access-unit channel,
		// are unchanged.
		if was && d.policy.SegmentGranular && d.policy.Silence > 0 {
			starve = starve && d.core.Quiet(track)
		}
		down := d.core.Down(track, starve)
		d.core.Decide(track, down)
		if was && !d.core.Verdict(track) {
			d.held[track] = d.core.Edge().Add(d.policy.Poll)
		}
	}

	verdicts := d.core.Verdicts()
	for track, until := range d.held {
		if !d.releasingBy(until) {
			delete(d.held, track)
		}
	}
	if len(d.held) > 0 {
		verdicts = maps.Clone(verdicts)
		for track := range d.held {
			verdicts[track] = true
		}
	}
	filled := 0
	for track := range d.core.Subjects() {
		if verdicts[track] {
			filled++
		}
	}

	state := fillState(len(d.core.Subjects()), filled)
	d.bound(state)
	return fill{Tracks: verdicts, State: state, Dead: d.dead}
}

// releasingBy is whether a track still filled has a run of real media the
// machine will believe by until, and while one has, a track released less than
// a poll ago is still reported filled (#319).
//
// A feed's tracks start their runs a few frames apart — a muxer interleaves by
// decode time, so a joining feed's audio reaches the node behind the video it
// presents with (#314) — and each track's window is measured from its own first
// unit. The verdict is taken on the sink's poll, so a poll that landed between
// the two windows closing released one track and kept the other, and the
// channel read DEGRADED for that poll on a feed whose every track was carrying
// real media: the live cold-start lane saw it on half its B-frame joins.
// Neither track was on slate for it, because a flowing track is not written
// (fill.go's fillTracks); only the word moved.
//
// So a release is reported up to one poll late when a sibling's follows inside
// that poll, and the two land together. That spends nothing the hysteresis
// promises: the window is a minimum, and the poll already rounds it up by as
// much. It is one poll and never more, and the machine's own verdict is not
// touched: a sibling whose run breaks, that is not flowing at all, or whose
// window closes later than that, is a partial loss or a late track, and the
// held release is reported the moment that is known.
func (d *lossDetector) releasingBy(until time.Time) bool {
	for track := range d.core.Subjects() {
		if d.core.Verdict(track) && d.core.Sustained(track, until) {
			return true
		}
	}
	return false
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
		d.fillingSince = d.core.Edge()
	}
	if d.policy.MaxDuration <= 0 {
		return
	}
	d.declareDead(!d.core.Edge().Before(d.fillingSince.Add(d.policy.MaxDuration)))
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
		"at", d.core.Edge().UTC().Format(time.RFC3339Nano),
		"since", d.fillingSince.UTC().Format(time.RFC3339Nano),
		"elapsed", d.core.Edge().Sub(d.fillingSince),
		"maxDuration", d.policy.MaxDuration)
}
