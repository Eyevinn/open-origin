package channel

import (
	"slices"

	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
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
	// the last sibling happened to catch up. A track-set add is the one
	// exception: see adds.
	grid   timing.Grid
	anchor timing.Anchor
	drift  *int64

	// adds is a track-set add the video has no part in: a declared non-video
	// track the Configuration opened without has stated its first epoch, with
	// expected video to wait for. Its boundary goes at the expected video's
	// next random-access point that opens a position, not at the triggering
	// unit (ADR-0008's track-added amendment, dev-1878): put at the trigger, which
	// can sit anywhere inside a position, it cut every video track's position
	// short and opened the new Configuration mid-GOP, so video lost that
	// position and the takeover was announced up to a whole position in the
	// past. A random-access point inside a position, which a GOP shorter than d
	// has, would cut it the same way. Until each expected video track reaches
	// such a point it stays on the old Configuration (keepsOld), and the added
	// track's units from before that point are dropped at the replay, below the
	// handover, and counted.
	adds bool

	// atRAP says the first expected video random-access point has been seen
	// and opened, grid and anchor re-seated on it; reached is which expected
	// video tracks have reached theirs; last is the position each expected
	// video track was last placed in, seeded from the sink's segmentOpened, so
	// that a unit placed in a later one opens it. All are the add wait's alone.
	atRAP   bool
	reached map[api.TrackID]bool
	last    map[api.TrackID]int64
}

func newPendingReconfigure(placed timing.GridUnit, expectedVideo []api.TrackID) *pendingReconfigure {
	return &pendingReconfigure{
		opened:        placed.Segment,
		sets:          map[api.TrackID]api.ParamSets{},
		expectedVideo: expectedVideo,
		grid:          placed.Grid,
		anchor:        placed.Anchor,
		drift:         placed.Drift,
		reached:       map[api.TrackID]bool{},
		last:          map[api.TrackID]int64{},
	}
}

// keepsOld reports whether a unit seen during a track-set add's wait still
// belongs to the Configuration the add has not yet left, and so goes to it
// rather than being held. Always false outside an add: every other wait holds
// every unit.
//
// An expected video track belongs to the old Configuration up to its own next
// random-access point that opens a position, the first unit placed in a later
// position than the track's last; that unit and every later one of the track
// are held, and the first such unit seats the boundary. The added track is
// always held.
// Any other track the old Configuration carries belongs to it below the
// boundary — below the trigger's next position while no random-access point
// has been seen, which is where PKG-6 puts the latest one can come. A point
// placed before the trigger is not ahead of it, so when the audio trails the
// video the boundary is the next one, a position later (ADR-0008, dev-2044).
func (p *pendingReconfigure) keepsOld(placed timing.GridUnit) bool {
	if !p.adds {
		return false
	}
	track := placed.Unit.TrackID
	if _, added := p.sets[track]; added {
		return false
	}
	if slices.Contains(p.expectedVideo, track) {
		if p.reached[track] {
			return false
		}
		last, seen := p.last[track]
		p.last[track] = placed.Segment
		if !placed.Unit.RandomAccess || seen && placed.Segment == last {
			return true
		}
		p.reached[track] = true
		if !p.atRAP {
			p.atRAP = true
			p.opened, p.grid, p.anchor, p.drift = placed.Segment, placed.Grid, placed.Anchor, placed.Drift
		}
		return false
	}
	if p.atRAP {
		return placed.Segment < p.opened
	}
	return placed.Segment <= p.opened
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
// so waiting would only add latency.
//
// A track-set add (adds) waits instead for every expected video track to
// reach a random-access point that opens a position. Its bound is the ladder
// wait's, one position later while no such point has been seen: PKG-6 makes
// every video track's GOP divide d, so a producing video track has one where
// the trigger's next position opens, and a unit placed past that position is
// evidence none is coming. The add then commits where the trigger put it. When
// the video's point for that position was placed before the trigger, the next
// is a position later and sets atRAP in keepsOld before this bound can judge
// the wait expired (dev-2044). Only
// a held unit is that evidence, so an added track that falls silent on a video
// track that never carries a random-access point waits until either speaks;
// such a video already breaks PKG-6.
func (p *pendingReconfigure) ready(placed timing.GridUnit, isVideo func(api.TrackID) bool) bool {
	if p.adds {
		if !p.atRAP {
			return placed.Segment > p.opened+1
		}
		return placed.Segment > p.opened || allVideo(p.expectedVideo, p.reached)
	}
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
	return allVideo(p.expectedVideo, p.sets)
}

// allVideo reports whether every expected video track is in seen.
func allVideo[V any](expected []api.TrackID, seen map[api.TrackID]V) bool {
	for _, track := range expected {
		if _, ok := seen[track]; !ok {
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
		drift:  p.drift,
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
