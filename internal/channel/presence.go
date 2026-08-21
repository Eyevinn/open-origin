package channel

import (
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
// What makes it reportable without a timer is that segment numbers are comparable
// across tracks. That is PKG-6's invariant, and it is checked rather than assumed:
// segment N names the same wall-clock instant on every track, whatever timescale
// that track counts in. So the channel's own leading edge is the highest segment
// any track has reached, and a track two segments behind it has missed a whole
// segment while its neighbours were producing.
//
// Two consequences worth stating, because both are deliberate.
//
// It is relative, so a channel where *every* track stops reports nothing: the
// leading edge stops moving too, and no track falls behind. That is the honest
// division of labour — "some tracks and not others" is what DEGRADED means, and
// "nothing at all" is what segment_freshness_seconds is for, which is the SLI that
// moved in both runs of the corrupted-stream test when nothing else did.
//
// And it needs no clock, which is why it works under a ScriptedClock that never
// advances. A time-based rule would need the deadline scheduler that arrives with
// the missing-span work, and it would report a stalled channel and a stalled *test*
// identically.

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
	p.publish(p.reassess())
}

// reassess is the whole rule: a track is missing when the channel's leading segment
// has moved a whole segment past it, and a channel with any missing track is
// degraded.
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
