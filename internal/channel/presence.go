package channel

import (
	"time"

	"github.com/Eyevinn/fluxpackr/internal/monitor"
	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// DEGRADED is the state a ladder spends its interesting minutes in, and until this
// file existed nothing could report it. channel_state only ever said LIVE, when a
// generation opened, and STOPPED, when it closed — so a channel with a dead
// rendition or a corrupted input read as LIVE right up until it read as STOPPED,
// and the Phase 2 manual verification had nothing to assert the word "degrades"
// against.
//
// A track is missing for either of two reasons, and a channel with any missing
// track is degraded. One rule with two clauses, because the second exists to see
// precisely what the first cannot.
//
// The relative clause: the channel's leading segment has moved a whole segment
// past this track. What makes that reportable without a timer is that segment
// numbers are comparable across tracks. That is PKG-6's invariant, and it is
// checked rather than assumed: segment N names the same wall-clock instant on
// every track, whatever timescale that track counts in. So the channel's own
// leading edge is the highest segment any track has reached, and a track two
// segments behind it has missed a whole segment while its neighbours were
// producing. It needs no clock, which is why it works under a ScriptedClock that
// never advances, and it is what carries every mid-stream rendition loss.
//
// The absolute clause: the packager's deadline backstop fired for this track.
//
// It is here because the relative clause is blind in exactly the case the
// milestone's success criterion #4 describes — kill a live channel's input and
// both segment_freshness_seconds and channel_state move within one segment
// duration. When *one* rendition's input dies both move. When *every* input dies
// the leading edge stops moving too, so no track falls behind, so nothing
// reported: a live run watched the channel read LIVE for eighteen seconds with
// freshness climbing to twenty (10-manual-verification-phase-3.md). This comment
// used to argue that as an honest division of labour — "some tracks and not
// others" is what DEGRADED means, "nothing at all" is what freshness is for — and
// that argument loses to the criterion it fails. "Some tracks and not others" is a
// description of the common case, not a definition worth defending: a channel
// serving no media is not live.
//
// What that argument was right about is why this is a clause and not a poll. A
// time-based rule reports a stalled channel and a stalled *test* identically —
// unless it rides an injected scheduler, and PKG-5's deadline backstop is one: a
// position is overdue at d·(N+1) since the grid's origin plus grace, judged
// against the channel's own Clock, from the twice-a-segment poll the sink already
// runs. So this costs no goroutine, no timer and no knob (the same trade
// 4a0ed07's start deadline took), and channel_state cannot form a second opinion
// about when a track stopped from the SegmentsMissing rows the same verdict
// writes.
//
// Three consequences, each of them a choice.
//
// Every starved track is flagged missing, not merely the channel. That is what
// keeps this one rule rather than two: "a channel with any missing track is
// degraded" is untouched, and every track missing at once is the honest picture of
// an input that died rather than of a rendition that did.
//
// FILLER is not this, and ADR-0012 is not being contradicted. The ADR says
// whole-channel filler applies once all tracks are gone, and that is still the
// destination — but filler is GEN-1, in M3, and nothing in M1 inserts a frame of
// slate. A state that names what is being served while nothing is being served is
// worse than a state that is broad. When the generator lands, a starved channel
// becomes FILLER because it will then genuinely be producing something, and
// DEGRADED narrows back to the ladder. A fifth state was the other way out and was
// not taken: it would spend pkg/api vocabulary on a distinction whose two sides
// page the same operator with the same response.
//
// STOPPED wins. A channel being torn down is not a content condition, so the sink
// returns on its context before it consults a deadline (see consume): a deliberate
// stop cannot flicker through DEGRADED on its way down.

// missingLag is how far behind the channel's leading segment a track has to fall
// before it is reported missing.
//
// Two, not one. Tracks legitimately sit one segment apart: audio and video are
// interleaved by decode order, and a track whose next unit has not arrived yet is
// mid-segment rather than absent — TIME-4 puts audio segment N at the first audio
// frame at or after the video segment start, so the two cross a boundary a fraction
// of a segment apart every time. Two means a whole segment was produced by someone
// else while this track produced nothing, which is not something interleaving can
// explain.
const missingLag = 2

// presence is which declared tracks are producing, and the channel state that
// follows from it.
//
// It holds no lock: exactly one goroutine — the sink's consume loop — touches it,
// which is the same ownership rule every stage edge in the pipeline has.
type presence struct {
	report monitor.Reporter

	// at is the highest segment each declared track has reached. A track with no
	// entry has produced nothing yet and is not compared against the leading
	// edge: before a track's first unit there is no lag to measure, only a
	// generation that has not filled up.
	at map[api.TrackID]int64

	// missing is what was last reported per track, so a report happens on a
	// change and not on every unit. A ladder pushes tens of units a second and
	// re-reporting an unchanged gauge would be the same fact written a thousand
	// times a minute.
	missing map[api.TrackID]bool

	// stalled is which tracks the deadline backstop has fired for since they
	// last produced — the absolute clause's whole state. An entry is set by a
	// fired deadline and cleared by the next unit that arrives, so recovery
	// reverses along the path detection took rather than through a rule of its
	// own: a state that latches is a state an operator stops trusting.
	stalled map[api.TrackID]bool

	// state is the last published channel state, for the same reason.
	state api.ChannelState
}

// newPresence builds the tracker for one generation's declared track set and
// reports nothing yet.
//
// Nothing yet, because the state it derives is needed before the generation is
// known to be openable: the writer records it as the Configuration's opening
// condition, and a writer or a packager that then failed to build would have left a
// metric claiming a channel is live that never was. announce is the second half.
func newPresence(report monitor.Reporter, tracks []trackSpec, absent map[api.TrackID]bool) *presence {
	p := &presence{
		report:  report,
		at:      map[api.TrackID]int64{},
		missing: map[api.TrackID]bool{},
		stalled: map[api.TrackID]bool{},
	}
	p.state = monitor.ChannelLive
	for _, track := range tracks {
		p.missing[track.id] = absent[track.id]
		if absent[track.id] {
			// Opened thinner than it was declared. Computed here rather than
			// through reassess, which reports as it goes: a tracker whose
			// generation may still fail to build must not have said anything.
			p.state = monitor.ChannelDegraded
		}
	}
	return p
}

// announce publishes what the tracker was built with, once the generation it
// belongs to exists.
//
// Every track is reported, present or absent. The declared set is known the moment
// a Configuration opens, so "is any track missing on this node" must not be a query
// whose answer depends on whether one ever was — and a track absent at start under
// the degraded policy is flagged from the first scrape rather than from whenever the
// next unit happens to arrive.
func (p *presence) announce() {
	if p.report == nil {
		return
	}
	for track, missing := range p.missing {
		p.report.TrackMissing(track, missing)
	}
	p.report.State(p.state)
}

// State is the channel state the tracker last published.
func (p *presence) State() api.ChannelState { return p.state }

// saw records that a track produced a unit for a segment, and reassesses.
func (p *presence) saw(track api.TrackID, seg int64) {
	if known, seen := p.at[track]; !seen || seg > known {
		p.at[track] = seg
	}
	// Whatever the backstop concluded about this track, a unit arriving has
	// outlived it. This is the whole of the absolute clause's recovery, and it
	// is deliberately the same event that drives the relative one.
	delete(p.stalled, track)
	p.publish(p.reassess())
}

// missedDeadline records that the packager's backstop completed a segment short
// for this track, and reassesses.
//
// One fired deadline is enough. The backstop's grace already puts it a whole
// segment past the instant an ordinary close would have happened, so a track that
// reaches it produced nothing while a segment and a grace went by — the same
// evidence missingLag asks for, measured against the grid instead of against a
// neighbour. Nothing here is per-position either: the backstop keeps discovering
// that the next position is overdue too, for as long as the track stays dead, and
// all of that is this one unchanged flag.
//
// A track the Configuration does not declare cannot invent one, because reassess
// reads the declared set and never this map's keys.
func (p *presence) missedDeadline(track api.TrackID) {
	p.stalled[track] = true
	p.publish(p.reassess())
}

// reassess is the whole rule: a track is missing when the channel's leading segment
// has moved a whole segment past it or its own deadline has fired, and a channel
// with any missing track is degraded.
//
// It reports each track whose presence changed as it goes, and returns the channel
// state that follows, so the two can never describe different track sets.
func (p *presence) reassess() api.ChannelState {
	leading := int64(0)
	haveLeading := false
	for _, seg := range p.at {
		if !haveLeading || seg > leading {
			leading, haveLeading = seg, true
		}
	}

	degraded := false
	for track := range p.missing {
		at, produced := p.at[track]
		// A track that has produced nothing yet keeps whatever it was opened
		// with: absent under the degraded policy, present otherwise. Comparing an
		// unstarted track against the leading edge would report every channel as
		// degraded for its first two segments.
		missing := p.missing[track]
		if produced && haveLeading {
			missing = leading-at >= missingLag
		}
		// The absolute clause, as an or rather than a branch: a track can be
		// both behind its neighbours and past its own deadline, and either one
		// alone is the whole of the evidence needed. It also applies to a track
		// that has produced nothing yet — a deadline cannot fire for one, since
		// the backstop has nothing established to call overdue, so the two
		// conditions cannot argue.
		missing = missing || p.stalled[track]
		p.set(track, missing)
		degraded = degraded || missing
	}

	if degraded {
		return monitor.ChannelDegraded
	}
	return monitor.ChannelLive
}

// set reports a track's presence when it changed.
func (p *presence) set(track api.TrackID, missing bool) {
	if p.missing[track] == missing {
		return
	}
	p.missing[track] = missing
	if p.report != nil {
		p.report.TrackMissing(track, missing)
	}
}

// publish reports a channel state when it changed.
//
// The metric is this tracker's to write; the matching timeline row is the writer's,
// and the sink asks State for it. The two carry the same api.ChannelState value on
// purpose — a view service reading the log and a dashboard reading the metric
// describe the channel with one word, and two vocabularies would need a translation
// somewhere.
func (p *presence) publish(state api.ChannelState) {
	if p.state == state {
		return
	}
	p.state = state
	if p.report != nil {
		p.report.State(state)
	}
}

// stallWatch is the packager's Reporter with one more listener on it. Every method
// forwards to the node's reporter unchanged; SegmentMissed additionally tells the
// presence tracker, because a fired deadline is the only evidence in this tree
// that a track stopped producing when there is no neighbour still producing to
// compare it against.
//
// A tee rather than a fourth method on the tracker's own monitor.Reporter, and
// rather than a set of tracks returned from CheckDeadlines: the packager already
// reports this fact, per track, at the instant it decides it, and a second path to
// one fact is a second thing to keep in step. It also preserves the tracker's
// ownership rule — SegmentMissed is called from CheckDeadlines, which the sink's
// consume loop calls, which is the same single goroutine that calls saw.
//
// It holds monitor.Reporter rather than packager.Reporter because that is what the
// sink was given and what may be nil; forwarding through the narrower interface
// would only hide which of the two this channel actually reports to.
type stallWatch struct {
	report monitor.Reporter
	to     *presence
}

func (w stallWatch) SegmentProduced(track api.TrackID, seg int64, at time.Time) {
	if w.report != nil {
		w.report.SegmentProduced(track, seg, at)
	}
}

func (w stallWatch) SegmentRefused(track api.TrackID, seg int64, cause error) {
	if w.report != nil {
		w.report.SegmentRefused(track, seg, cause)
	}
}

func (w stallWatch) SegmentMissed(track api.TrackID, seg int64) {
	if w.report != nil {
		w.report.SegmentMissed(track, seg)
	}
	w.to.missedDeadline(track)
}
