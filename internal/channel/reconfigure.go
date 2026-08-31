package channel

import (
	"github.com/Eyevinn/fluxpackr/internal/timing"
	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// pendingReconfigure is a Configuration change being assembled from one or more
// tracks' paramset epochs, before it is minted.
//
// It exists because a Configuration is {framerate, GOP/d, track set, codec,
// init} for the *whole* channel (ADR-0004), and a pre-encoded ABR ladder is N
// independently muxed legs: a ladder-wide resolution change reaches this sink
// as N separate units, each on its own track, arriving within the same GOP of
// each other but never in the same call. Minting a Configuration off the first
// one alone — the shape this file had until it was measured on a live
// ladder — describes a ladder whose legs disagree with each other for as long
// as the remaining legs take to catch up: two renditions correctly described
// and a third still carrying the epoch it is about to leave, in *some*
// intermediate Configuration that is wrong the instant it is opened and stays
// open for microseconds before the next leg reconfigures it again. Three legs
// produced six Configurations on the run this was found on (node.log,
// TestAResolutionChangeKeepsBothProtocolsContinuous's cycle-2 evidence): every
// intermediate one owned no real content, and internal/dash/period.go
// correctly truncates a Configuration that ends up owning nothing — which is
// how a *previously rendered* Period disappeared from a dynamic MPD, the exact
// in-place mutation that file's header exists to prevent.
type pendingReconfigure struct {
	// opened is the grid position (GridUnit.Segment) the first track's new
	// epoch arrived at. It bounds the wait: PKG-6 already requires every
	// track's GOP to divide d, so a ladder-wide change that is going to signal
	// every leg has done so well within one more segment of the leg that
	// signalled first. A unit whose own Segment has moved past this one is
	// evidence that no further sibling is coming — not a reason to keep
	// waiting — which is what keeps a leg that changes alone, or a leg that
	// has stopped producing altogether, from wedging every other leg's
	// reconfiguration behind it forever.
	opened int64

	// sets accumulates the new epoch stated by every track that has spoken
	// since opened, keyed by track. next seeds the new Configuration's
	// observation from this merged with whatever the old one still describes
	// for the tracks that never changed — exactly the resolution the audio
	// track's unchanged ASC already needed before this change existed.
	sets map[api.TrackID]api.ParamSets

	// expectedVideo is the video tracks present when this pendingReconfigure
	// opened. It is the wait's other half: with it empty of anything but
	// audio, or once every entry in it has an epoch in sets, there is nothing
	// further this reconfiguration could still be assembling and it commits
	// immediately rather than idling out the bound for no reason. Snapshotted
	// at open rather than read live, so a track adopted mid-wait under the
	// degraded start policy cannot retroactively make an otherwise-complete
	// wait look unfinished.
	expectedVideo []api.TrackID

	// held is every unit seen since opened, across every track, in arrival
	// order. None of them can be pushed anywhere yet: the old generation's
	// description is no longer correct for the track that triggered this
	// wait, and the new generation does not exist until commitReconfigure
	// opens it — so they wait here and are replayed once it does, the same
	// pattern openWithHeld already uses for the units seen before the very
	// first generation opens.
	held []timing.GridUnit

	// grid and anchor are the triggering unit's — the first evidence of the
	// change, not whichever unit ends up completing the wait — because the
	// boundary belongs where the change was first seen (ADR-0008), not where
	// the last sibling happened to catch up.
	grid   timing.Grid
	anchor timing.Anchor
}

func newPendingReconfigure(placed timing.GridUnit, expectedVideo []api.TrackID) *pendingReconfigure {
	return &pendingReconfigure{
		opened:        placed.Segment,
		sets:          map[api.TrackID]api.ParamSets{},
		expectedVideo: expectedVideo,
		grid:          placed.Grid,
		anchor:        placed.Anchor,
	}
}

// states reports whether this epoch is already recorded for the track — the
// re-check reconfigureIfChanged makes before deciding a unit is describing
// something new.
func (p *pendingReconfigure) states(track api.TrackID, sets api.ParamSets) bool {
	already, waiting := p.sets[track]
	return waiting && sameParamSets(already, sets)
}

func (p *pendingReconfigure) record(track api.TrackID, sets api.ParamSets) {
	p.sets[track] = sets
}

func (p *pendingReconfigure) hold(placed timing.GridUnit) {
	p.held = append(p.held, placed)
}

// ready reports whether the reconfiguration being assembled is complete:
// nothing further video-side is expected, or nothing further is coming.
//
// A pending reconfiguration touching no video track — an audio-only ASC
// restatement, TestAParamsetChangeMintsANewConfiguration's own shape run on a
// single-video channel where that video track is the only entry
// expectedVideo could ever hold — commits on the unit that opened it, exactly
// as before this file coalesced anything: there is no sibling leg to wait for,
// so waiting would only add latency ADR-0008 never asked for.
func (p *pendingReconfigure) ready(placed timing.GridUnit, isVideo func(api.TrackID) bool) bool {
	touchesVideo := false
	for track := range p.sets {
		if isVideo(track) {
			touchesVideo = true
			break
		}
	}
	if !touchesVideo {
		return true
	}
	if placed.Segment > p.opened {
		// The bound: see pendingReconfigure.opened.
		return true
	}
	for _, track := range p.expectedVideo {
		if _, spoken := p.sets[track]; !spoken {
			return false
		}
	}
	return true
}

// next is the commit's arithmetic without the commit's side effects: the
// observation the new Configuration opens over — every track's epoch, changed
// or carried forward unchanged — and the units to replay into it. Sink's
// commitReconfigure owns the generation close/open and the replay; this owns
// what they are performed with.
func (p *pendingReconfigure) next(current observation) (observation, []timing.GridUnit) {
	merged := observation{
		grid:   p.grid,
		anchor: p.anchor,
		sets:   make(map[api.TrackID]api.ParamSets, len(current.sets)+len(p.sets)),
	}
	for id, sets := range current.sets {
		merged.sets[id] = sets
	}
	for id, sets := range p.sets {
		merged.sets[id] = sets
	}
	return merged, p.held
}
