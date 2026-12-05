package channel

import (
	"time"

	"github.com/Eyevinn/open-origin/internal/monitor"
	"github.com/Eyevinn/open-origin/pkg/api"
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
// never advances, and it is what carries every mid-stream rendition loss on
// every anchor but hls-program-date-time. It does not apply there (decided by
// the user, 2026-12-03, #2515; see ownClauses): an origin may list one
// rendition a segment or more after its siblings, so a track on that anchor is
// missing only by the absolute clause, a missed deadline or its fill.
//
// The absolute clause: nothing has been accepted for this track since the
// previous poll, and the last unit that was accepted arrived longer ago than the
// silence threshold. Both halves, because the second reads an arrival stamp and
// the first reads the packager, and a paced stage puts a lead between them (see
// delivered).
//
// It is here because the relative clause is blind in exactly the case the
// milestone's success criterion #4 describes — kill a live channel's input and
// both segment_freshness_seconds and channel_state move within one segment
// duration of the last media the channel accepted (#1081). Accepted, not
// arrived: a paced stage still releases what it held after the input stops, and
// a track publishing that media is not missing yet, so the clock starts at the
// last unit delivered (see delivered and starvationThreshold). When *one*
// rendition's input dies both move. When *every* input dies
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
// unless it rides an injected scheduler. The sink already polls its injected
// Clock twice per segment for PKG-5, so presence uses that cadence too, without a
// second goroutine, timer, or knob. The threshold is d minus that known polling
// interval: waiting a full d before a d/2 poll could only guarantee a verdict by
// 1.5d. This is deliberately earlier than PKG-5's media-completion deadline: an
// operational SLI can say the input is silent by d without claiming that an open
// segment is already safe to complete short.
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
// That is what fill is, and the condition attached to it has two halves.
//
// The first is the whole of the paragraph above: FILLER is reported for a track
// set something has decided to fill, and never for one that is merely starved.
// Starvation is evidence about the input; a fill is a statement about the
// output, and only the second can say what is going out.
//
// The second half is that the decision is not the fill, and reporting the first
// as though it were the second was the same lie in a smaller place (#24).
// loss.go decides which tracks to reach for the generator over; fill.go then
// discovers which of them the generator will take, and a Configuration it
// refuses — an AV1 ladder, a 44.1 kHz audio track, an interlaced HEVC ladder,
// any of internal/slate's categorical refusals — is a decision that produced
// nothing. So what arrives
// here is fill.go's answer and not loss.go's: the tracks the generator is
// standing in for, which is the only one of the two that is about the output.
//
// A wholly unfillable ladder therefore reads DEGRADED, which is the broad word
// M1 gave a starved channel and is here for the same reason: a state that names
// what is being served while nothing is being served is worse than a state that
// is broad. That is not a hole in the vocabulary. DEGRADED beside a per-track
// gauge raised on every rendition says "this channel is serving none of its
// tracks", and it is segments_missed_deadline_total that separates that channel
// from a filled one — it moves on the first and stays flat on the second, which
// is what MON-11's closing sentence about a channel silently dead on filler now
// rests on. FILLER would say the opposite of all of it.
//
// So a channel whose ladder dies still reads DEGRADED until loss.go's timeout
// and hysteresis have run, and it reads FILLER from the moment they have and the
// generator has accepted this Configuration — still before the first slate unit
// arrives, because what is left between the two is a Generate call on a target
// already answered for, and the decision is what an operator is watching for.
//
// One place still opens on a decision alone: newPresence takes the fill in force
// across a generation boundary, before fill.go has asked the *new* format
// whether it can be filled. It is a tick and not a condition — the first
// fillLost narrows it — and closing it would mean asking Supports before the
// generation that holds the track specs exists.
//
// DEGRADED narrows exactly as promised, and no further. It keeps the partial
// case, which AD-5 makes the common one: video live and audio filled is a
// channel serving real media, and calling it FILLER would tell an operator the
// programme is off air when most of it is not.
//
// A filled track stays flagged missing. It is producing — that is the point of
// filling it — but not from the ingest, and "which of my renditions lost its
// input" is the question the per-track gauge exists to answer. It is also what
// keeps FILLER stable once slate is flowing: the units the generator hands to
// saw would otherwise clear every starvation clause on the next tick and walk
// the channel back to LIVE while nothing real had returned.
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
//
// "A fraction of a segment" is the sentence a segment-granular input falsifies,
// and granularLag is what it costs. A CMAF-Ingest track arrives a whole segment
// at a time (ingest.SegmentGranular), so the interleaving that puts audio a
// fraction of a segment ahead of video puts it a *whole* delivery ahead instead:
// the batch carrying audio's position N+1 is pushed entire before the batch
// carrying video's N+1 is pushed at all, and for the milliseconds between them
// the leading edge is two segments past the video track. #175 measured that
// flicker once per fragment for as long as the channel ran — a TrackMissing
// report and a DEGRADED row in the timeline every two seconds, on a channel that
// never dropped a fragment and never disconnected.
//
// One, and not the delivery's whole span: the budget is counted in segments and
// a delivery is one segment, because a CMAF-Ingest object is a CMAF segment. So
// three means a whole segment was produced by someone else while this track
// produced nothing *and* it was more than a delivery behind — which is the
// sentence missingLag already makes, with the one term this transport adds.
// That holds at one segment per delivery; a pulled delivery of k segments
// counts missingLag in deliveries instead (newPresence, #1289).
const (
	missingLag  = 2
	granularLag = 1
)

// presence is which declared tracks are producing, and the channel state that
// follows from it.
//
// It holds no lock: exactly one goroutine — the sink's consume loop — touches it,
// which is the same ownership rule every stage edge in the pipeline has.
type presence struct {
	report monitor.Reporter

	// lag is how far behind the leading edge a track has to fall before the
	// relative clause reports it missing: missingLag, plus granularLag on a
	// channel whose input delivers a whole segment at a time, and missingLag
	// deliveries plus granularLag when a delivery is k segments
	// (newPresence). It is a field rather than the constant read
	// directly because that budget is a statement about the input's delivery
	// shape, and the input is the sink's to know.
	lag int64

	// ownClauses drops the relative clause, on an hls-program-date-time
	// channel (decided by the user, 2026-12-03, #2515). There a segment's
	// fate is its own PDT on the channel clock, never a sibling's position:
	// an origin may list one rendition a segment or more after the others,
	// and that rendition is starving only by its own silence, its own missed
	// deadline or its fill. A stopped one is then ruled at the silence
	// clause, later than the relative clause would have: its fill 0 to 0.5·d
	// (a tick) later and DEGRADED 0 to 1·d later, by when its last reload
	// landed and whether the audio overhangs the grid boundary.
	ownClauses bool

	// at is the highest segment each declared track has reached. A track with no
	// entry has produced nothing yet and is not compared against the leading
	// edge: before a track's first unit there is no lag to measure, only a
	// generation that has not filled up.
	at map[api.TrackID]int64

	// lastSeen is the arrival time of the last unit the packager accepted for each
	// track, seeded at the Configuration's opening instant. Arrival time, rather
	// than wall time at method entry, keeps this rule deterministic under the
	// injected clock and includes units already buffered in the pipeline when an
	// encoder process exits.
	//
	// Seeded, and that is the whole of #63. Every declared track has an entry from
	// the moment the tracker exists, so the silence clause is measured against
	// *something* for a track that never produces here at all — which after a
	// reconfiguration is every track, since a Configuration can open having
	// received nothing: its handover is pushed past its predecessor's when the two
	// collide in one cell (ADR-0004, timing.PushPast), and push then drops the
	// very units that opened it. Without a seed the map was empty, checkStarvation
	// walks it, and so a channel whose input died at a Configuration boundary read
	// LIVE with every track present indefinitely — the detector 30 s past its loss
	// timeout and gated shut behind a verdict that could never arrive, because
	// starving() is this map and none of the three clauses can move without a
	// first unit.
	lastSeen map[api.TrackID]time.Time

	// missing is what was last reported per track, so a report happens on a
	// change and not on every unit. A ladder pushes tens of units a second and
	// re-reporting an unchanged gauge would be the same fact written a thousand
	// times a minute.
	missing map[api.TrackID]bool

	// stalled is which tracks have exceeded the absolute silence bound since they
	// last produced. Recovery clears it on the next accepted unit.
	stalled map[api.TrackID]bool

	// delivered is which tracks the packager has accepted a unit for since the
	// previous poll, cleared by each poll. It is what stops the absolute clause
	// from raising a verdict the very next unit is about to withdraw.
	//
	// The two halves of that clause used to disagree about what they were
	// measuring. The verdict compares the poll's clock against lastSeen, which
	// is an *arrival* stamp; the recovery is "a unit was accepted", with no
	// clock in it at all. Those are the same question only when arrival and
	// acceptance are the same instant, and on a live channel they are not: the
	// anchoring stage is a delay line there (timing.StageOptions.PaceToArrival),
	// holding each unit until the wall clock reaches the grid position it landed
	// on, so a feed that opens with a burst — which that option's own comment
	// names as legitimate, and budgets thirty seconds of lead for — leaves every
	// arrival stamp a fixed lead behind the instant the packager sees it.
	//
	// Past a lead of one threshold the two halves ping-pong: the poll reads an
	// arrival stamp older than the bound and stalls the track, and the paced
	// unit already on its way clears it again. #185 measured that on the eRTMP
	// lane — a channel that never dropped a frame and never disconnected
	// reporting DEGRADED at every poll and LIVE about 26 ms later, twice a
	// second for the life of the run, with whether it happened at all drawn once
	// from the lead its feed's opening burst established. No threshold can
	// absorb a lead the pacer bounds at thirty seconds, so what settles it is
	// that a track the packager is still accepting units for is producing,
	// whatever those units' stamps say — which is what the other two clauses
	// have always meant by producing.
	//
	// It costs the silence verdict nothing: a track whose input really stopped
	// has no unit to deliver between two polls, so the arrival comparison
	// decides it exactly as before. It costs one poll in a case nobody can
	// construct outside a fixture — a track delivered between polls whose stamps
	// were already past the bound — and starvationThreshold's promise survives
	// that, because the poll after it sees a whole d and fires.
	delivered map[api.TrackID]bool

	// filled is which tracks the generator is standing in for (GEN-7/GEN-4) —
	// the decision loss.go took *and* fill.go carried out, never the decision
	// alone. It is set from outside rather than derived here, because neither
	// half of it is this file's: the thresholds that reach for the generator are
	// the operator's and the refusals are the codec's, while this file's clauses
	// are the node's. presence says a track is not producing, loss.go says how
	// long the channel puts up with that, fill.go says what could be done about
	// it, and each has to be downstream of the last for the three to agree.
	filled map[api.TrackID]bool

	// missed is the later packager verdict. It remains separate from stalled so
	// operational liveness does not alter when media is completed short or when a
	// SegmentsMissing span opens.
	//
	// It is withdrawn by a completed segment and not by an arriving unit, and
	// that is #372. A unit the packager accepts is not a unit it publishes: a
	// position whose head was lost has nothing decodable to open on, so under
	// gopPolicy "short" and "pad" every unit of it is dropped inside Push without
	// an error (the fragmenter's damagedSeg). A UDP link cut 500 ms in every
	// second, with the boundary IDR landing in the closed half, loses the head of
	// every video position that way: the track published nothing for the whole
	// flap, the backstop gave up on each position in turn, and each verdict was
	// withdrawn tens of milliseconds later by a unit of the next position that
	// was about to be dropped too — DEGRADED at every other poll and LIVE
	// between, on a track sitting behind one open SegmentsMissing span. A
	// completed segment is the one close the backstop's own verdict can be
	// answered by, for the reason it is the only close of a missing span (see
	// the packager's closeSegment).
	missed map[api.TrackID]bool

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
//
// A delivery may carry more than one segment, as starvationThreshold's
// source is for the silence clause: an hls-pull source whose EXTINF is
// k = ceil(source / segment) grid positions (#1285). Each rendition has its own follower, so one runs a whole delivery,
// k positions, ahead of another, and the lag is missingLag deliveries plus the
// one granularLag: 2k + 1, which is the 3 above at k = 1 (#1289).
func newPresence(report monitor.Reporter, tracks []trackSpec,
	absent, filled map[api.TrackID]bool, opened time.Time, granular bool,
	segment, source time.Duration) *presence {

	lag := int64(missingLag)
	if granular {
		lag = missingLag*segmentsPerDelivery(segment, source) + granularLag
	}

	p := &presence{
		report:    report,
		lag:       lag,
		at:        map[api.TrackID]int64{},
		lastSeen:  map[api.TrackID]time.Time{},
		missing:   map[api.TrackID]bool{},
		stalled:   map[api.TrackID]bool{},
		delivered: map[api.TrackID]bool{},
		filled:    map[api.TrackID]bool{},
		missed:    map[api.TrackID]bool{},
	}

	// Both conditions are computed here rather than through reassess, which
	// reports as it goes: a tracker whose generation may still fail to build
	// must not have said anything.
	//
	// filled is the fill decision already in force, and it is why a filled
	// channel that reconfigures does not flicker through LIVE. The tracker is
	// scoped to a Configuration and a reconfiguration builds a new one, but the
	// outage that opened the fill is the same outage — so the decision crosses
	// the boundary with the sink's detector and arrives here as an opening
	// condition, exactly as the degraded start policy's absences do.
	degraded, fills := false, 0
	for _, track := range tracks {
		p.lastSeen[track.id] = opened
		p.filled[track.id] = filled[track.id]
		p.missing[track.id] = absent[track.id] || filled[track.id]
		degraded = degraded || p.missing[track.id]
		if p.filled[track.id] {
			fills++
		}
	}

	switch {
	case fillState(len(tracks), fills) == monitor.ChannelFiller:
		p.state = monitor.ChannelFiller
	case degraded:
		p.state = monitor.ChannelDegraded
	default:
		p.state = monitor.ChannelLive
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
func (p *presence) saw(track api.TrackID, seg int64, at time.Time) {
	if known, seen := p.at[track]; !seen || seg > known {
		p.at[track] = seg
	}
	if previous := p.lastSeen[track]; !at.IsZero() && (previous.IsZero() || at.After(previous)) {
		p.lastSeen[track] = at
	}
	// A unit arriving outlives the silence verdict. This is the whole of the
	// absolute clause's recovery, and it is deliberately the same event that
	// drives the relative one. It does not outlive the backstop's verdict: that
	// one waits for a segment the packager completes (see missed and produced).
	p.delivered[track] = true
	delete(p.stalled, track)
	p.publish(p.reassess())
}

// produced records that the packager completed a segment for a track, which is
// what withdraws the backstop's verdict on it, and reassesses.
func (p *presence) produced(track api.TrackID) {
	delete(p.missed, track)
	p.publish(p.reassess())
}

// checkStarvation applies the operational silence threshold on the sink's
// existing injected-clock tick. It says nothing about segment completeness;
// CheckDeadlines owns that later verdict independently.
func (p *presence) checkStarvation(now time.Time, silenceAfter time.Duration) {
	if silenceAfter <= 0 {
		return
	}
	for track, last := range p.lastSeen {
		// A track the packager accepted a unit for since the previous poll is
		// producing, and the arrival stamp that unit carried is not evidence
		// about the input's liveness on a channel whose stage paces its output.
		// See delivered.
		if p.delivered[track] {
			continue
		}
		if !now.Before(last.Add(silenceAfter)) {
			p.stalled[track] = true
		}
	}
	clear(p.delivered)
	p.publish(p.reassess())
}

// starving is the per-track verdict reassess last reached: the relative,
// absolute and missed-deadline clauses already merged into one answer per
// declared track. It is what loss.go's timeout is gated on, so that GEN-7 never
// reaches for the generator over a track this file considers healthy.
//
// It returns the live map rather than a copy, on the ownership rule this whole
// type rests on: one goroutine — the sink's consume loop — is what calls saw,
// checkStarvation and the detector's evaluate, so a defensive copy every tick
// would be garbage allocated against a caller that cannot exist. Read-only by
// contract, like every other map handed across an edge in this package.
func (p *presence) starving() map[api.TrackID]bool { return p.missing }

// fill records which tracks the generator is standing in for and reassesses.
//
// Standing in for, not chosen to stand in for: this is fill.go's covered and not
// loss.go's verdict, and the head comment's second half is why. A detector that
// reached for a generator which refused the target has changed nothing about
// what is going out, and channel_state is a statement about what is going out.
//
// The map is the caller's and is only read here. Tracks the Configuration does
// not declare are ignored for the same reason missedDeadline's are: reassess
// walks the declared set and never this map's keys, so nothing outside the
// generation can invent a track into it.
func (p *presence) fill(filled map[api.TrackID]bool) {
	for track := range p.missing {
		p.filled[track] = filled[track]
	}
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
// all of that is this one unchanged flag — until the packager completes a
// segment for the track, which is the one thing that says it is publishing again
// (#372: units kept arriving while every position was dropped).
//
// A track the Configuration does not declare cannot invent one, because reassess
// reads the declared set and never this map's keys.
func (p *presence) missedDeadline(track api.TrackID) {
	p.missed[track] = true
	p.publish(p.reassess())
}

// reassess is the whole rule: a track is missing when the channel's leading segment
// has moved a whole segment past it (except on hls-program-date-time, see
// ownClauses), it is silent, its own deadline has fired, or the generator is
// standing in for its input; and a channel with any missing track is degraded,
// unless the generator is standing in for every one of them, which is FILLER.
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
	filled := 0
	for track := range p.missing {
		at, produced := p.at[track]
		// A track that has produced nothing yet keeps whatever it was opened
		// with: absent under the degraded policy, present otherwise. Comparing an
		// unstarted track against the leading edge would report every channel as
		// degraded for its first two segments.
		missing := p.missing[track]
		if produced && haveLeading {
			missing = !p.ownClauses && leading-at >= p.lag
		}
		// The absolute clauses are ors rather than branches: a track can be both
		// behind its neighbours and silent or past its media deadline, and any one
		// is sufficient evidence. They also apply to a track that has produced
		// nothing yet only when another owner established that fact; neither the
		// silence clock nor the packager deadline can start without a first unit.
		//
		// A filled track joins them rather than replacing them: it is producing,
		// from the generator, and the fill is precisely the admission that its
		// input is not.
		missing = missing || p.stalled[track] || p.missed[track] || p.filled[track]
		p.set(track, missing)
		degraded = degraded || missing
		if p.filled[track] {
			filled++
		}
	}

	// FILLER outranks DEGRADED because it is the more specific true statement
	// about the same channel, and loss.go owns the three-way rule so the two
	// files cannot drift on where the boundary between them is.
	if fillState(len(p.missing), filled) == monitor.ChannelFiller {
		return monitor.ChannelFiller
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
// compare it against — and SegmentProduced tells it the track is publishing
// again, which is the only answer to that verdict (see missed).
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
	w.to.produced(track)
}

func (w stallWatch) SegmentRefused(track api.TrackID, seg int64, cause error) {
	if w.report != nil {
		w.report.SegmentRefused(track, seg, cause)
	}
}

func (w stallWatch) Dropped(edge monitor.Edge, n int) {
	if w.report != nil {
		w.report.Dropped(edge, n)
	}
}

func (w stallWatch) DroppedOn(edge monitor.Edge, track api.TrackID, n int) {
	if w.report != nil {
		w.report.DroppedOn(edge, track, n)
	}
}

func (w stallWatch) OutputIdentityViolated(track api.TrackID, identity string) {
	if w.report != nil {
		w.report.OutputIdentityViolated(track, identity)
	}
}

func (w stallWatch) SegmentMissed(track api.TrackID, seg int64) {
	if w.report != nil {
		w.report.SegmentMissed(track, seg)
	}
	w.to.missedDeadline(track)
}
