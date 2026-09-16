package loss

import (
	"time"

	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// Policy is the three thresholds the machine reads, as a plain struct.
//
// Plain, rather than internal/config's decoded shape, because this package
// decides when a subject is down and not how an operator spells it. The config
// plane validates and defaults (#3) and each caller translates; a detector that
// imported the decoded shape would make every test here construct a channel
// document to say "two seconds".
type Policy struct {
	// LossTimeout is how long a gap may stand before the subject is declared
	// down. Non-positive leaves only SourceLost — the clock-driven clauses are
	// switched off rather than made instantaneous, because a zero threshold
	// would declare every subject down between two units.
	LossTimeout time.Duration

	// Hysteresis is how long real media must be sustained before a subject is
	// believed back, and the minimum spacing between one subject's transitions.
	// Non-positive removes the debounce entirely.
	Hysteresis time.Duration

	// Silence is the liveness threshold a caller already publishes an SLI on —
	// for internal/channel, presence's absolute threshold, d minus the poll
	// interval — and it is what breaks a run of real media on a subject
	// something else is feeding (#71, see the package doc). The caller sets it
	// from that threshold rather than from a channel document, so nobody
	// spells it twice. Non-positive leaves a run to break on the loss timeout
	// alone.
	Silence time.Duration
}

// Detector is the per-subject gap machine for one fixed set of subjects.
//
// The subject is a type parameter so the rule is written once: internal/channel
// instantiates it over api.TrackID and internal/ingest's arbiter over input
// names, and neither has a second opinion about what "down" means.
//
// It holds no lock, no timer and no goroutine, and it never reads a clock of
// its own — every instant it knows arrives as an argument. Exactly one
// goroutine touches one Detector: for internal/channel that is the sink's
// consume loop, where the injected clock's tick is already consumed for PKG-5
// (AD-4); for the arbiter it is the composite's merge loop. That is what makes
// every threshold here scriptable: there is no timer to fire early and no wall
// clock to read, and a move of this machine that spent that property would have
// cost more than it saved.
type Detector[K comparable] struct {
	policy Policy

	// declared is the subject set this detector opened with. A map for
	// membership; the value is unused.
	declared map[K]struct{}

	// edge is the leading edge — the far end of every gap measured here, and
	// the later of the injected clock and the latest thing any source said. It
	// only ever moves forward.
	edge time.Time

	// lastReal is the arrival of the last real unit per subject. Real, so
	// filler arriving through the same path cannot end its own fill.
	lastReal map[K]time.Time

	// down is the decision, per subject.
	down map[K]bool

	// since is when a subject's current run of real media began, zero when it
	// has none in progress. It is reset rather than extended whenever the run
	// breaks, which is what makes recovery a sustained condition and not a
	// single unit.
	since map[K]time.Time

	// broken is the edge at which a subject's run of real media last broke —
	// the transition itself, or a silence or a loss after it. A unit stamped
	// before it belongs to a run that is over and cannot start the next one
	// (#72, both faces).
	broken map[K]time.Time

	// changed is when a subject's decision last moved, zero before its first
	// transition. Zero rather than the opening instant: a caller must be able
	// to act on its first loss without waiting out a window it never toggled
	// in.
	changed map[K]time.Time

	// lost is the transport's own verdict, latched. It is detector-wide because
	// SourceEvents are: a source speaks for the contribution feed, not for one
	// of the subjects behind it.
	lost bool
}

// New builds the machine for one fixed subject set and decides nothing yet.
//
// at is the opening instant, and it seeds both the leading edge and every
// subject's last-real-unit stamp. Seeding rather than leaving them zero is what
// makes a caller that never receives anything conclude on the loss timeout
// after it opened, instead of on the loss timeout after the epoch (GEN-5's cold
// start, #9, arrives at the same answer from the other side).
func New[K comparable](policy Policy, subjects []K, at time.Time) *Detector[K] {
	d := &Detector[K]{
		policy:   policy,
		declared: make(map[K]struct{}, len(subjects)),
		edge:     at,
		lastReal: make(map[K]time.Time, len(subjects)),
		down:     make(map[K]bool, len(subjects)),
		since:    make(map[K]time.Time, len(subjects)),
		broken:   make(map[K]time.Time, len(subjects)),
		changed:  make(map[K]time.Time, len(subjects)),
	}
	for _, subject := range subjects {
		d.declared[subject] = struct{}{}
		d.lastReal[subject] = at
	}
	return d
}

// Subjects is the set this detector was opened on, for a caller that iterates
// it. Read-only to that caller, on the single-goroutine ownership rule the type
// doc states: a copy per tick would be garbage produced to defend against a
// caller that does not exist.
func (d *Detector[K]) Subjects() map[K]struct{} { return d.declared }

// Policy is the thresholds this detector was built with.
func (d *Detector[K]) Policy() Policy { return d.policy }

// Edge is the leading edge every gap here is measured against.
func (d *Detector[K]) Edge() time.Time { return d.edge }

// Lost reports whether the transport's own verdict is latched.
func (d *Detector[K]) Lost() bool { return d.lost }

// Verdict reports whether this subject is currently believed down.
func (d *Detector[K]) Verdict(subject K) bool { return d.down[subject] }

// Verdicts is the whole decision map, read-only to its caller on the same
// ownership rule as Subjects.
func (d *Detector[K]) Verdicts() map[K]bool { return d.down }

// Declare sets a subject's verdict with no transition recorded, which is what
// an opening condition is as opposed to a decision.
//
// It is GEN-5 stated in this package's vocabulary: a caller whose subject set
// was synthesised has no ingest to have lost, so there is no gap to time out
// and the verdict is an opening condition. Nothing else is seeded — no
// transition is recorded, so the first sustained run of real media clears it on
// the hysteresis alone, the way it would clear any other.
func (d *Detector[K]) Declare(subject K, down bool) { d.down[subject] = down }

// Saw records a real unit for a subject.
//
// It deliberately takes the unit's arrival stamp rather than a clock reading: a
// unit already buffered in the pipeline when an encoder exits dates from when
// it arrived, not from when this loop got to it.
//
// A real unit also clears the transport latch. SourceLost said the socket was
// gone and a unit says media is flowing, and of two contradicting facts the
// later one wins — a latch nothing could clear would keep a reconnected caller
// on filler forever if a reconnect event were ever missed.
func (d *Detector[K]) Saw(subject K, at time.Time) {
	if _, declared := d.declared[subject]; !declared {
		return
	}
	d.Advance(at)
	if previous := d.lastReal[subject]; at.After(previous) {
		d.lastReal[subject] = at
	}
	// A run starts from the first unit stamped after the run last broke, not
	// from the first unit to arrive (#72, see the package doc).
	if d.since[subject].IsZero() && at.After(d.broken[subject]) {
		d.since[subject] = at
	}
	d.lost = false
}

// Observe folds one api.SourceEvent in.
//
// Only SourceLost changes a decision. Connected and reconnected clear the latch
// without concluding anything, because a transport coming back is not media
// coming back: the encoder behind it may still be dead, and a caller that went
// live on the strength of a TCP handshake would be publishing empty segments.
// What ends a loss is media, sustained, and nothing else.
func (d *Detector[K]) Observe(event api.SourceEvent) {
	d.Advance(event.At)
	switch event.Kind {
	case api.SourceLost:
		d.lost = true
		// Every run of real media in progress is over: the socket carrying it
		// is gone, so no subject can be part-way to recovery.
		for subject := range d.declared {
			if !d.since[subject].IsZero() {
				d.since[subject], d.broken[subject] = time.Time{}, d.edge
			}
		}
	case api.SourceConnected, api.SourceReconnected:
		d.lost = false
	case api.SourceHeartbeat:
		// The edge advance above is the whole effect, and it is the point: a
		// heartbeat is proof that time is passing on a silent subject.
	}
}

// Down is whether a subject is currently without input: the transport says so,
// or the caller's own liveness tracker says so and the gap has stood for the
// loss timeout.
//
// starved is that caller's verdict, and it gates every clock-driven decision
// here: this package never concludes a subject is in trouble that the caller
// has not already said so about.
func (d *Detector[K]) Down(subject K, starved bool) bool {
	if d.lost {
		return true
	}
	if !starved || d.policy.LossTimeout <= 0 {
		return false
	}
	return !d.edge.Before(d.lastReal[subject].Add(d.policy.LossTimeout))
}

// Decide applies the debounce and moves one subject's verdict.
func (d *Detector[K]) Decide(subject K, down bool) {
	if down || d.Quiet(subject) {
		// A gap breaks whatever run of real media was accumulating, whether or
		// not the subject is already down. A subject still inside its window
		// when the input dies again starts its next recovery from scratch —
		// from the silence a liveness tracker would have called, not only from
		// a gap that has reached the loss timeout (#71).
		if !d.since[subject].IsZero() {
			// A run in progress is discarded, and the fence moves to here: a
			// unit stamped before this instant belongs to the run that just
			// ended. Moving it on every silent tick instead would fence out
			// media that arrived during the last poll and was still queued —
			// and, under a scripted clock, a cold start's whole feed.
			d.since[subject], d.broken[subject] = time.Time{}, d.edge
		}
	}
	if d.down[subject] == down {
		return
	}
	if !d.Settled(subject) {
		return
	}
	if !down {
		// Coming back needs a sustained run, not merely the absence of a gap.
		// The gap closed on the first unit; the window is measured from there.
		if start := d.since[subject]; start.IsZero() || d.edge.Before(start.Add(d.policy.Hysteresis)) {
			return
		}
	}
	d.down[subject] = down
	d.changed[subject] = d.edge
	if down {
		// Going down fences the run too, whether or not one was in progress:
		// nothing stamped before this instant is media coming back.
		d.broken[subject] = d.edge
	}
}

// Flowing is whether real media is arriving on a subject right now: a run is in
// progress, by this package's own reading of what a run is — units stamped
// after the last break, with no silence a liveness tracker would have called
// since (#71, #72).
//
// It is what a caller's own filler defers to (internal/channel's fillTracks). A
// subject whose run is in progress owns the position the clock is in, whether
// or not the detector has yet believed the recovery: the media for that
// position is on its way, lagging the clock by ADR-0002's snap residual, and a
// fill that took the position first would hand the returning feed nothing to
// write into (#79).
func (d *Detector[K]) Flowing(subject K) bool {
	return !d.since[subject].IsZero()
}

// Quiet is whether a subject has delivered nothing for the caller's liveness
// threshold: the silence that tracker's absolute clause would report on a live
// subject, read off this detector's own input-only clock because a filled
// subject's liveness is fed by whatever is standing in for it (#71, see the
// package doc).
func (d *Detector[K]) Quiet(subject K) bool {
	if d.policy.Silence <= 0 {
		return false
	}
	return !d.edge.Before(d.lastReal[subject].Add(d.policy.Silence))
}

// Settled reports whether a subject is far enough past its last transition to
// have another one. A subject that has never transitioned always is.
//
// The window is Hysteresis, the same one Decide measures a returning run
// against. That is deliberate and not a coincidence of one caller — one knob is
// "how long real media must be sustained before the subject is believed back"
// and "the minimum spacing between one subject's transitions in either
// direction" — so a recovery is believed at the later of the two, and an
// observer timing one from the outside is timing max(the run, the spacing).
// #59 measured which of them holds a live recovery and recorded it where such
// an observer reads it (internal/live/filler_live_test.go, the hysteresis
// assertion). A redundancy switch-back inherits exactly that, and does not get
// a second knob (m3-contribution AD-5).
func (d *Detector[K]) Settled(subject K) bool {
	last := d.changed[subject]
	if last.IsZero() || d.policy.Hysteresis <= 0 {
		return true
	}
	return !d.edge.Before(last.Add(d.policy.Hysteresis))
}

// Advance moves the leading edge, which never goes backwards. Out-of-order
// arrival stamps and an event whose source stamped it before this detector
// started are both ordinary, and neither may shorten a gap already measured.
func (d *Detector[K]) Advance(at time.Time) {
	if at.After(d.edge) {
		d.edge = at
	}
}
