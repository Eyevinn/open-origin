package store

import (
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// The janitor evicts whole partitions, never a segment (ARC-2), so that the
// disk tier (spill.go, the read-back-and-evict half of WriteThrough) reuses the
// same arithmetic — partitionSize, partitionOf — rather than a second eviction
// policy. There is no per-track-class override and no config field for the
// partition size: an operator sizes one thing, window, and everything else
// is derived (Decision 4).
//
// The primitive is K — partitions per grid, in positions — not a duration.
// partitionDuration(d) = max(10s, 5·d) is the nominal size, but a duration
// cannot be the primitive a partition boundary is drawn from: at d = 1.001s,
// 5·d is 5.005s, so the 10s floor binds, and 10s does not divide 1.001s. A
// duration-first scheme would have to choose between a partition that is not
// grid-aligned (segment N sometimes on one side of a boundary and sometimes
// the other, depending on where the grid happened to be when the pack rolled)
// or an operator-visible fudge to force alignment — exactly the per-track-class
// knob Decision 4 refuses to add. Rounding K up instead keeps every partition
// grid-aligned by construction, at the cost of the effective size (K·d) being
// slightly larger than the nominal one wherever the floor binds and d does not
// divide 10s evenly. At d = 1.001s, K = 10 and the effective size is 10.01s —
// not 10s, and a comment or a metric that said otherwise would be lying by one
// rounding.
//
// resident is the ring's safety margin (Decision 4): the +1 guarantees the
// partition holding the segment currently being written is always one of the
// partitions kept, however small window is driven, because a partition that
// small still keeps the current one and the one before it (§ residentPartitions
// below always returns at least 2 for a positive window).
//
// resident is what the *node* keeps, and once a durable tier is attached it is
// no longer what the *ring* keeps (Decision 11). window is a depth a viewer can
// seek, not a RAM budget: with spill configured the PRD lets it run to hours,
// which no ring holds, so the ring falls back to the hot tail — the current
// partition and the one before it — and the rest of the depth lives in packs.
// That leaves exactly one operator number, window, sizing exactly one thing,
// what a viewer can seek; both tiers derive from it, and TimeShiftDepth keeps
// reporting the node's depth rather than the ring's, because "what can this
// node still serve" is the question it exists to answer.
//
// Decision 9, re-checked against this code rather than assumed: the janitor
// reads trackState.highest directly, never the packaged-through watermark in
// internal/timeline/packaged.go. The two are not the same number.
// trackState.highest advances in segmentForWrite when a segment is *opened*;
// the watermark advances when one is *completed* (packaged.go). Eviction wants
// the opened number, because a partition holding a segment still being written
// must not be dropped out from under its writer — using the completed number
// would let a slow-to-complete segment's partition look older than it is and
// evict out from under an active append. A manifest wants the opposite: a
// client cannot fetch bytes for a position that has only been opened, so it
// needs the completed number. One shape (a per-{channel,configID,track} high
// mark), two numbers, two owners — folding them into one carrier, in either
// direction, would have been the bug.
//
// Eviction crosses no seam: it is a decision internal to the store, so it runs
// on the write path that already holds m.mu (segmentForWrite, on a partition
// roll) rather than behind a goroutine or timer of its own. Every path here
// that removes a segment returns it instead of abandoning it, because
// abandoning under m.mu is not this package's discipline — RemoveSegment
// already unlocks first, and a reader released while the lock is still held
// would be woken by a goroutine that has no reason to wait on it either way, so
// there is nothing to gain by being the one path that does it differently.

// MinPartitionDuration is the 10s floor in partitionDuration. At the default
// d = 2s this already satisfies ADR-0009's "audio must not use a long pack"
// for every track class, which is what lets M1 ship one number and no
// per-track-class knob. It was 30s (with a 15·d multiplier) until 2026-08-26;
// nothing in ADR-0009 pins the larger figure — its ceiling is "not an hour" —
// and the smaller one costs three times the pack count for an eviction cadence
// a third as long. A crash's loss no longer follows it: the start-up sweep keeps
// an open pack's whole segments (reclaim.go, #2261).
const MinPartitionDuration = 10 * time.Second

// partitionDuration is the nominal partition size an operator never sets —
// max(10s, 5·d). It is nominal rather than actual: see partitionSize for why
// the real, grid-aligned size is K·d and not this value.
func partitionDuration(d time.Duration) time.Duration {
	if nominal := 5 * d; nominal > MinPartitionDuration {
		return nominal
	}
	return MinPartitionDuration
}

// partitionSize is K: how many grid positions make up one partition. It is
// always an exact integer, which is what makes partition = floor(N/K)
// grid-aligned by construction rather than by convention — the derivation
// Decision 4 asks for.
func partitionSize(d time.Duration) int64 {
	k := ceilDivDuration(partitionDuration(d), d)
	if k < 1 {
		return 1
	}
	return k
}

// partitionOf is floor(seg/K), the partition a grid position belongs to.
//
// Grid positions are non-negative in practice — they count segments from an
// availabilityStartTime forward — but int64 division truncates toward zero
// rather than flooring, so a negative seg would silently round toward the
// wrong partition instead of failing loudly. Asserting the precondition here,
// once, is cheaper than auditing every caller for whether it could pass one.
func partitionOf(seg, k int64) int64 {
	if seg < 0 {
		panic(fmt.Sprintf("store: grid position %d is negative", seg))
	}
	if k < 1 {
		panic(fmt.Sprintf("store: partition size %d is not positive", k))
	}
	return seg / k
}

// residentPartitions is how many partitions the ring keeps, including the one
// currently being written — ceil(window / (K·d)) + 1. The +1 is the safety
// margin: without it, a window that divides the effective partition size
// exactly would keep only the current partition and evict the previous one the
// instant it stopped being current, which is correct arithmetic and a client
// mid-seek would not thank anyone for. It also guarantees at least 2 for any
// positive window, however small — the property the "current partition is
// never dropped" test drives to its extreme.
func residentPartitions(window, d time.Duration, k int64) int64 {
	span := time.Duration(k) * d
	return ceilDivDuration(window, span) + 1
}

// hotTailPartitions is how many partitions the RAM ring keeps once a durable
// tier is attached (Decision 11): the one being written and the one before it,
// and never a number derived from window. It keeps more only while a commit is
// in flight (#2307): a partition whose pack is still committing stays, and every
// one above it, until the commit settles (sweepLocked).
//
// Two is the floor residentPartitions already banks, so a channel whose window
// is smaller than the hot tail behaves identically with and without spill —
// which is what makes attaching a disk tier a change in depth rather than a
// change in the ring's own arithmetic. It is also the smallest number that is
// correct: the previous partition has to stay resident because a segment
// completes, and therefore spills, after the segment that follows it has
// already opened, so evicting on the roll itself would race the write-through
// of the last segment in the partition that just closed.
const hotTailPartitions = 2

// ringPartitions is how many partitions the RAM ring keeps, which is the node's
// depth when the ring is the only tier and the hot tail when it is not.
//
// It is min rather than a branch on which is larger, so a window shorter than
// the hot tail keeps the window's number: a durable tier must never make the
// ring hold *more* than it would have held alone.
func ringPartitions(resident int64, durable bool) int64 {
	if !durable {
		return resident
	}
	return min(resident, hotTailPartitions)
}

// ceilDivDuration is integer ceiling division on durations, kept exact rather
// than routed through float64: a partition boundary is drawn from this number,
// and a duration this package rounds via floating point is a duration that can
// end up not-quite-grid-aligned for reasons nobody can explain from the log
// output.
func ceilDivDuration(numerator, denominator time.Duration) int64 {
	q := int64(numerator / denominator)
	if numerator%denominator != 0 {
		q++
	}
	return q
}

// Retention is one channel's eviction arithmetic, read fresh at every sweep
// rather than captured once (Decision 10): window is an operator knob turned by
// SIGHUP while the channel keeps running, and capturing it at construction
// would leave the ring at its old size after the very same reload had already
// moved the manifest's advertised depth (internal/output's channelWindow takes
// the same live-lookup shape for the same reason).
type Retention struct {
	// Window is the channel's configured live-window depth. Zero or negative
	// means "do not evict this channel" — the same posture Options.Retention
	// being nil takes for the whole store, at the one-channel granularity a
	// live config lookup can fail in (an unknown channel, or one an operator
	// has not finished configuring).
	Window time.Duration

	// SegmentDuration is the grid's d for this channel's current
	// Configuration. Zero or negative means "do not evict", the same as
	// Window: the janitor has no size to derive a partition from otherwise,
	// and guessing one would be exactly the kind of silent prediction Decision
	// 10 rejects for the store as a whole.
	SegmentDuration time.Duration
}

// grids is each Configuration's own grid, recorded when it opens, and it is
// where a namespace's d comes from (#498).
//
// A Retention lookup answers per channel, from the live snapshot, and that is
// right for window and wrong for d. Window is an operator knob a running
// namespace follows; d is part of what a Configuration *is* — a change to it
// mints a new ConfigID — so the live d is the next Configuration's, and the
// previous one's positions were numbered on another grid. Partitioning them
// with it evicted positions its window still covered during the drain and read
// its packs back under the wrong K for as long as its span was advertised. A
// namespace therefore takes window from the lookup and d from here, and a
// Configuration's grid never changes once it opened, so recording it once is
// the whole of keeping it right.
//
// A namespace nothing recorded a grid for — a store driven without a sink, as
// most of this package's tests drive it — keeps the lookup's d, which is what
// every namespace took before.
type grids struct {
	mu sync.Mutex
	by map[configKey]api.GridConfig
}

// configKey is one Configuration of one channel: the half of a namespace's key
// a grid belongs to.
type configKey struct {
	channel  api.ChannelID
	configID api.ConfigID
}

// record keeps a Configuration's grid. It is idempotent: a resumed
// Configuration records the same grid again.
func (g *grids) record(channel api.ChannelID, opened api.ConfigurationOpened) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.by == nil {
		g.by = make(map[configKey]api.GridConfig)
	}
	g.by[configKey{channel: channel, configID: opened.ConfigID}] = opened.Grid
}

// lookup is the grid recorded for one Configuration, if any.
func (g *grids) lookup(channel api.ChannelID, configID api.ConfigID) (api.GridConfig, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	grid, known := g.by[configKey{channel: channel, configID: configID}]
	return grid, known && gridDuration(grid) > 0
}

// resolve is one namespace's Retention: the live window, and the d of the
// Configuration the namespace belongs to.
func (g *grids) resolve(live func(api.ChannelID) Retention, channel api.ChannelID, configID api.ConfigID) Retention {
	ret := live(channel)
	if grid, known := g.lookup(channel, configID); known {
		ret.SegmentDuration = gridDuration(grid)
	}
	return ret
}

// gridDuration is a grid's d as a duration. It is exact for every d a grid
// holds, because the timescale divides a second (TIME-2).
func gridDuration(grid api.GridConfig) time.Duration {
	if grid.Timescale <= 0 || grid.SegmentDuration <= 0 {
		return 0
	}
	return time.Duration(grid.SegmentDuration) * time.Second / time.Duration(grid.Timescale)
}

// evictable reports whether this Retention says anything may be evicted at
// all. A caller that gets false must not guess a fallback: it is the same
// "nil means no eviction" posture Options.Retention takes, at the
// per-channel granularity a live lookup can also come back empty at.
func (r Retention) evictable() bool {
	return r.Window > 0 && r.SegmentDuration > 0
}

// Reporter is what the janitor needs of monitoring (Decision 6): a stage
// declares the narrow slice it calls and never imports internal/monitor, so
// drift between the two is a compile error at the one assertion that checks
// it, rather than a silently nil method value.
//
// The first three methods carry Phase 5's ring series: the ring fill, the
// eviction count, and the advertised time-shift depth — the one a
// SIGHUP-driven window change is verified against, because it is the only one
// of the three that answers "what can this node still serve", per channel, in
// one number. The next four are the spill tier's own series (spill.go,
// Decision 12): bytes resident on disk, packs committed on roll, packs the
// quota refused, and reads the volume could not answer. The last says a
// namespace is gone. The interface grew rather than gaining a sibling, because the
// janitor and the spill tier report through the one object the composition
// root already wires as store.Options.Reporter (internal/monitor.Health) —
// a second interface would only be a second place for that wiring to drift.
type Reporter interface {
	// PartitionEvicted reports that one partition was dropped in one pass —
	// never a per-segment delete (ARC-2) — and how many segments it actually
	// held. Zero is a real answer (a partition the track never wrote into),
	// not a sentinel: the monitoring package decides whether a zero-segment
	// eviction is worth a series entry of its own, the way it already decides
	// for Dropped(edge, n).
	PartitionEvicted(ref api.TrackRef, partition int64, segments int)

	// Resident reports how many segments this track's namespace holds in RAM
	// right after a sweep — the ring fill a memory graph reads, which is the
	// hot tail rather than the window once a durable tier is attached.
	Resident(ref api.TrackRef, segments int)

	// HeldByCommit reports how many partitions this track's namespace keeps in
	// RAM past its hot tail right after a sweep, because their pack's commit
	// has not settled (#2307, #2322). It is reported beside Resident whenever a
	// durable tier is attached, zero included: zero is the steady state, and a
	// stalled fsync is what moves it.
	HeldByCommit(ref api.TrackRef, partitions int)

	// TimeShiftDepth reports the depth this channel's retention arithmetic
	// keeps this node to across every tier it has — resident partitions times
	// the effective partition size, which is the number the SIGHUP
	// verification watches move. It is what window bought and not a reading of
	// what the tiers hold: both factors are derived from Retention alone, so a
	// pack the durable tier refused does not move it at all — that degradation
	// is PackRefused's, below, and nowhere else's.
	//
	// It is the node's depth and not the ring's: with a durable tier attached
	// the ring holds only the hot tail (Decision 11), and a series that
	// reported the ring's two partitions while a viewer could seek an hour
	// back would answer a question nobody asked. It is greater than or equal
	// to the configured window by construction — the same rounding margin
	// residentPartitions banks — never less, because a depth a client could
	// seek into and 404 against would be a worse statement than an honest one
	// that occasionally overshoots.
	TimeShiftDepth(channel api.ChannelID, depth time.Duration)

	// SpillResident reports how many bytes the spill tier currently holds on
	// disk for this track — the sum of every pack it has written and not
	// unlinked. It is a gauge, and it is written even at zero once the tier
	// has looked at this track at all, the same "a swept track's zero is a
	// fact" reasoning Resident already carries: a spill tier configured for a
	// channel that has not rolled a partition yet is not the same claim as a
	// spill tier that was never configured.
	SpillResident(ref api.TrackRef, bytes int64)

	// PackWritten reports that a partition rolled and its pack committed to
	// disk — the footer written, the bytes durable. bytes is the whole pack
	// (data, index and footer together), which is what SpillResident's total
	// is built from.
	PackWritten(ref api.TrackRef, partition int64, bytes int64)

	// PackRefused reports one partition whose pack was not written — the
	// quota was full, or the write itself failed. It is reported when the
	// refusal happens rather than when the partition rolls, because a quota
	// that fills mid-partition abandons the pack there and then, and a
	// counter that waited for the roll would be one partition behind the
	// disk that caused it.
	//
	// A refusal costs seekable depth and never liveness: a full volume must
	// not stop a channel packaging (Decision 14), so the segments go on
	// reaching the ring and the positions the abandoned pack would have held
	// stop being reachable once the hot tail passes them. That degradation is
	// visible here and nowhere else, which is why this series is the one to
	// alert on rather than the resident gauge beside it.
	PackRefused(ref api.TrackRef, partition int64)

	// SpillReadFailed reports one read the spill tier could not answer for a
	// reason other than a miss: a pack that committed and does not read back
	// (ErrPackCorrupt), or one the volume would not open (#570). The client is
	// still answered 404 (ADR-0012), so this series is the only place a failing
	// disk under the seekable depth shows up.
	SpillReadFailed(ref api.TrackRef)

	// Released reports that the store has forgotten one namespace: the ring
	// holds none of its segments and the disk tier none of its packs (#525,
	// #568). It is the last call made for that ref, so a reporter that keys its
	// series by channel and track can drop what the namespace left behind
	// unless another Configuration of the channel still declares the track
	// (#579).
	Released(ref api.TrackRef)
}

// sweepLocked runs the janitor for one namespace on a partition roll. It must
// be called with m.mu held: eviction crosses no seam (Decision 9), so it rides
// the lock the write that triggered it already holds rather than a goroutine or
// timer of its own (Decision 10).
//
// It returns work rather than doing it, twice over, and for the same reason
// both times: neither the segments it evicted nor the partitions the durable
// tier should unlink may be touched under m.mu. A segment's abandon() wakes
// readers blocked on its own condition variable, and an unlink is a filesystem
// call that would stall every writer on the node behind it. The caller releases
// the lock and then does both (see AppendChunk).
//
// stale is a namespace that no longer receives writes, swept at a position
// translated from the channel's newer Configuration rather than at one it opened
// (see sweepStaleLocked). Two things differ for it. The partition holding its
// last segment stays in the ring until the disk lets it go too, because a writer
// that stopped never rolled that pack and it has no footer to read back through;
// and once the window has passed the last segment, released reports that
// nothing of the namespace is left, so the caller can forget it.
//
// keepFrom is the disk's edge on a roll, the first partition the window still
// holds, and zero otherwise: a previous run's kept packs below it are past the
// window, and they leave by it on every roll rather than at this run's first
// eviction, which a run replaced more often than once per window never reaches
// (#2500). The caller hands it to the durable tier with no lock held.
func (m *Memory) sweepLocked(ref api.TrackRef, state *trackState, ret Retention, opened int64,
	stale bool) (evicted []*segment, unlink []int64, keepFrom int64, released bool) {
	if !ret.evictable() {
		return nil, nil, 0, false
	}

	k := partitionSize(ret.SegmentDuration)
	current := partitionOf(opened, k)

	if !state.sweepInitialized {
		state.sweepInitialized = true
		state.observedPartition = current
		state.sweptTo = partitionOf(state.firstOpened, k)
		state.unlinkedTo = state.sweptTo
	}
	if current <= state.observedPartition {
		// Nothing has rolled since the last time this namespace was checked —
		// still within the partition the last check saw. Recomputing K and
		// resident here would cost nothing wrong, but there is nothing for
		// them to say that the last sweep did not already say.
		return nil, nil, 0, false
	}
	state.observedPartition = current

	// One arithmetic, two cursors. resident is the node's depth — what window
	// bought — and it is what the durable tier keeps and what TimeShiftDepth
	// reports. The ring keeps ringPartitions of that, which is the hot tail
	// once a durable tier is attached (Decision 11). Deriving both from the
	// same resident is what makes the ring's cursor provably never lag the
	// disk's: ringKeepFrom >= diskKeepFrom for every window, so a partition is
	// dropped from RAM before it is unlinked and never the other way round,
	// except while a commit is in flight (#2307): the loop below keeps a
	// partition whose pack is still committing, which the disk may unlink.
	resident := residentPartitions(ret.Window, ret.SegmentDuration, k)
	diskKeepFrom := current - resident + 1
	ringKeepFrom := current - ringPartitions(resident, m.durable != nil) + 1
	last := partitionOf(state.highest, k)
	if stale && m.durable != nil && diskKeepFrom <= last {
		ringKeepFrom = min(ringKeepFrom, last)
	}

	// A partition whose pack is still committing stays, and every one above it
	// with it, since sweptTo is one cursor (#2307): a failed commit raises the
	// disk floor past it, and until then the floor listed it, so only the ring
	// can serve what was listed. It goes at the first roll after the commit
	// settles, which is a refused pack's rule too (spill.go's commitLocked).
	for ; state.sweptTo < ringKeepFrom; state.sweptTo++ {
		if m.durable != nil && m.durable.committingPartition(ref, state.sweptTo) {
			break
		}
		evicted = append(evicted, m.evictPartitionLocked(ref, state, state.sweptTo, k)...)
	}

	// The partitions to unlink are returned rather than unlinked, because an
	// unlink is a filesystem call and m.mu is held. unlinkedTo is a second
	// cursor rather than a recomputation from sweptTo: with a hot tail the two
	// are a whole window apart, and a partition must be handed to the durable
	// tier exactly once however many rolls happen between.
	if m.durable != nil {
		for partition := state.unlinkedTo; partition < diskKeepFrom; partition++ {
			unlink = append(unlink, partition)
		}
		if diskKeepFrom > state.unlinkedTo {
			state.unlinkedTo = diskKeepFrom
		}
		keepFrom = diskKeepFrom
	}

	released = stale && state.sweptTo > last && (m.durable == nil || state.unlinkedTo > last)
	if m.reporter != nil {
		m.reporter.Resident(ref, len(state.segments))
		if m.durable != nil {
			m.reporter.HeldByCommit(ref, int(max(0, ringKeepFrom-state.sweptTo)))
		}
		if !stale {
			// The channel's depth is the live Configuration's to report; a
			// namespace ageing out of the window would flap it.
			effectivePartition := time.Duration(k) * ret.SegmentDuration
			m.reporter.TimeShiftDepth(ref.Channel, time.Duration(resident)*effectivePartition)
		}
	}
	return evicted, unlink, keepFrom, released
}

// sweepStaleLocked sweeps every namespace of a channel that a newer
// Configuration has taken over from, and forgets the ones the window has left
// entirely (#498). It runs on the live namespace's partition roll, under m.mu,
// and returns its work the way sweepLocked does.
//
// A namespace sweeps itself only on its own writes, so one whose Configuration
// ended was never swept again: it kept a window of segments in RAM and its packs
// on the volume for the life of the process. The live namespace's position is
// the clock it lacks. The two grids share an origin (TIME-1), so the live
// position's instant is a position on the older grid too, and the older
// namespace is swept there with its own d — the positions it still holds leave
// when its own window says so, not when the new grid's arithmetic does.
//
// A namespace with no recorded grid on either side is left alone: without both
// there is no instant to translate, and guessing one would be evicting on a
// clock nobody stated.
func (m *Memory) sweepStaleLocked(live api.TrackRef, opened int64) []sweepResult {
	liveGrid, known := m.grids.lookup(live.Channel, live.ConfigID)
	if !known {
		return nil
	}
	at := liveGrid.AvailabilityStart.Add(time.Duration(opened) * gridDuration(liveGrid))

	var work []sweepResult
	for key, state := range m.tracks {
		if key.channel != live.Channel || key.configID >= live.ConfigID || !state.started {
			continue
		}
		grid, recorded := m.grids.lookup(key.channel, key.configID)
		if !recorded || at.Before(grid.AvailabilityStart) {
			continue
		}
		position := int64(at.Sub(grid.AvailabilityStart) / gridDuration(grid))
		if position <= state.highest {
			continue
		}
		ref := api.TrackRef{Channel: key.channel, ConfigID: key.configID, Track: key.track}
		ret := m.grids.resolve(m.retention, key.channel, key.configID)
		evicted, unlink, _, released := m.sweepLocked(ref, state, ret, position, true)
		if released {
			delete(m.tracks, key)
		}
		if len(evicted) > 0 || len(unlink) > 0 || released {
			work = append(work, sweepResult{ref: ref, segments: evicted, partitions: unlink, released: released,
				ringFrom: state.sweptTo * partitionSize(ret.SegmentDuration)})
		}
	}
	m.retireInitsLocked(live, at)
	return work
}

// Forget marks a channel the node no longer runs — one a reapply removed or no
// longer admits (hub.Options.Forget) — so SweepRemoved ages its namespaces out
// (#568). Nothing is dropped here: a view pinned inside the window still reads
// them. A channel that opens a write session again is live again, and its
// namespaces go back to sweeping on their own writes.
func (m *Memory) Forget(channel api.ChannelID) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.removed == nil {
		m.removed = make(map[api.ChannelID]struct{})
	}
	m.removed[channel] = struct{}{}
}

// isRemoved reports whether channel is still marked, under m.mu.
func (m *Memory) isRemoved(channel api.ChannelID) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, removed := m.removed[channel]
	return removed
}

// SweepRemoved sweeps every namespace of a forgotten channel at the node
// clock's position, and releases each one the window has left entirely (#568).
//
// It is sweepStaleLocked with a different clock. A removed channel has no newer
// Configuration whose roll could stand in for the time, so now does, translated
// onto each namespace's own grid. The window is the one the namespace last ran
// with (trackState.retention), never the live snapshot's, which answers zero for
// a channel it no longer declares — and a zero window would release at once,
// out from under a view still pinned inside it.
//
// The composition root calls this on a ticker. The work runs after m.mu is let
// go, as every sweep's does (finishSweeps), and the channel's open packs are
// sealed before the ring is swept, so a position leaves the ring only once its
// pack can answer for it (Spill.sealChannel).
//
// The same tick ages the previous run's kept packs of every channel that holds
// no namespace here, removed or never started (Spill.dropIdleKept, #661).
func (m *Memory) SweepRemoved(now time.Time) {
	if m.durable != nil {
		m.mu.Lock()
		removed := slices.Collect(maps.Keys(m.removed))
		holding := make(map[api.ChannelID]struct{})
		for key := range m.tracks {
			holding[key.channel] = struct{}{}
		}
		m.mu.Unlock()
		if m.afterRemovedCopy != nil {
			m.afterRemovedCopy()
		}
		for _, channel := range removed {
			m.durable.sealChannel(channel, m.isRemoved)
		}
		m.durable.dropIdleKept(now, func(channel api.ChannelID) bool {
			_, holds := holding[channel]
			return holds
		})
	}

	m.mu.Lock()
	var work []sweepResult
	for key, state := range m.tracks {
		if _, removed := m.removed[key.channel]; !removed || !state.started {
			continue
		}
		grid, recorded := m.grids.lookup(key.channel, key.configID)
		if !recorded || now.Before(grid.AvailabilityStart) {
			continue
		}
		position := int64(now.Sub(grid.AvailabilityStart) / gridDuration(grid))
		if position <= state.highest {
			continue
		}
		ref := api.TrackRef{Channel: key.channel, ConfigID: key.configID, Track: key.track}
		evicted, unlink, _, released := m.sweepLocked(ref, state, state.retention, position, true)
		if released {
			delete(m.tracks, key)
			for init := range m.inits {
				if init.trackKey == key {
					delete(m.inits, init)
				}
			}
		}
		if len(evicted) > 0 || len(unlink) > 0 || released {
			work = append(work, sweepResult{ref: ref, segments: evicted, partitions: unlink, released: released})
		}
	}
	m.mu.Unlock()
	m.finishSweeps(work)
}

// retireInitsLocked drops the inits of the released namespaces that no manifest
// can name any more (#525). Releasing a namespace is not that moment: a
// namespace whose writer stopped long before the handover is released as soon
// as the window has passed its last segment, while its init may still be named.
// The renderers name a retired Configuration's init at most until the window's
// start has passed the position its successor took over at. DASH keeps the
// Period until the window passes the retired span's last position ending by
// the handover, restated on its own grid (timing.BoundOn, rounding down, so at
// or before the handover). HLS keeps it for that window only when the retired
// segmentDuration equals the successor's, and on another d drops it at the
// handover (internal/hls/configuration.go's listable; #533).
//
// The live namespace's first position stands in for the handover. It is the
// handover, or later when the successor was itself superseded. at is the start
// of the segment the live writer just opened, which is no later than any view
// instant that can list it. So an init goes at the point both renderers stop
// naming it or after it, and never before.
func (m *Memory) retireInitsLocked(live api.TrackRef, at time.Time) {
	state, known := m.tracks[keyOf(live)]
	grid, recorded := m.grids.lookup(live.Channel, live.ConfigID)
	window := m.retention(live.Channel).Window
	if !known || !recorded || window <= 0 {
		return
	}
	handover := grid.AvailabilityStart.Add(time.Duration(state.firstOpened) * gridDuration(grid))
	if at.Add(-window).Before(handover) {
		return
	}
	for key := range m.inits {
		if key.channel != live.Channel || key.configID >= live.ConfigID {
			continue
		}
		if _, held := m.tracks[key.trackKey]; !held {
			delete(m.inits, key)
		}
	}
}

// RetainedFrom is the retention floor: for each of this Configuration's tracks,
// the oldest grid position from which every position above it is still
// retrievable from this node. It is the exact mirror of the packaged-through
// watermark — that one is the ceiling of the advertised span and this one is its
// floor — and it reaches a renderer the same way, as a field on the frozen
// api.ManifestInput rather than as a store lookup inside one (Decision 8,
// ARC-3).
//
// It is *not* a timeline checkpoint, and the difference from the watermark is
// the reason to state it here rather than leave the next reader to ask. The
// watermark is published-and-read because HA-4 forbids a follower to form its
// own opinion about which positions exist: two nodes rendering one instant must
// agree, so one of them publishes and the other reads. Retention is the opposite
// kind of fact. Two nodes have two rings and two volumes, and their depths
// genuinely differ — a node advertising a depth it does not hold is precisely
// the defect this closes (section 3 of 21-manual-verification-spill-and-window).
// So this is node-local by construction, read from the very store a request's
// bytes come from, and a node that has less says less.
//
// The floor is per track for the same reason the watermark is: a quota refuses
// whichever pack happened to be open when it filled, which is one track's
// partition and not the channel's (Decision 14).
//
// A track with no entry is a track nobody is claiming anything about, and a
// renderer falls back to the window the operator asked for — the same rule
// api.ManifestInput.PackagedThrough states, for the same reason. That covers a
// store with no Retention (nothing is evicted, so nothing is lost), a channel
// whose configuration the node does not hold, and a namespace that has not
// swept yet.
func (m *Memory) RetainedFrom(channel api.ChannelID, configID api.ConfigID) map[api.TrackID]int64 {
	if m.retention == nil {
		return nil
	}
	ret := m.grids.resolve(m.retention, channel, configID)
	if !ret.evictable() {
		// Nothing is evicted for this channel, so nothing has left: the ring is
		// unbounded and the disk tier declines the channel for the same
		// Retention (spill.go's gridFor). Claiming a floor here would be
		// claiming a loss that cannot have happened.
		return nil
	}
	k := partitionSize(ret.SegmentDuration)

	// The ring's own floors are read under the lock and the durable tier is
	// asked afterwards, never under m.mu. That is the discipline the whole
	// janitor already keeps (see unlinkPartitions): the tier's lock is held
	// across file writes, so reaching for it here would put a slow volume on
	// the manifest path — which is served on every client refresh.
	type pending struct {
		ref  api.TrackRef
		ring int64
	}
	var floors []pending

	m.mu.Lock()
	for key, state := range m.tracks {
		if key.channel != channel || key.configID != configID || !state.sweepInitialized {
			continue
		}
		floors = append(floors, pending{
			ref:  api.TrackRef{Channel: key.channel, ConfigID: key.configID, Track: key.track},
			ring: state.sweptTo,
		})
	}
	m.mu.Unlock()

	if len(floors) == 0 {
		return nil
	}
	out := make(map[api.TrackID]int64, len(floors))
	for _, floor := range floors {
		partition := floor.ring
		if m.durable != nil {
			// min, not max: everything at or above sweptTo is in the ring and
			// retrievable whatever the volume did, so a disk cursor above the
			// ring's floor says nothing about what this node can serve. Below
			// it, the disk is the only tier there is.
			partition = min(partition, m.durable.ContiguousFrom(floor.ref))
		}
		out[floor.ref.Track] = partition * k
	}
	return out
}

// evictPartitionLocked drops every segment present in one partition, in one
// pass, under the lock the caller already holds — ARC-2's "whole
// time-partitioned units, never per-segment deletes, never refcounting". It
// never consults a reader and never asks whether a segment is still open: a
// partition rolling out of window takes everything in it, which is the
// property that keeps this a fixed six-creates-six-unlinks-a-minute operation
// at the default d rather than a per-segment one.
func (m *Memory) evictPartitionLocked(ref api.TrackRef, state *trackState, partition, k int64) []*segment {
	lo := partition * k
	var evicted []*segment
	for seg := lo; seg < lo+k; seg++ {
		if victim, present := state.segments[seg]; present {
			delete(state.segments, seg)
			evicted = append(evicted, victim)
		}
	}
	if m.reporter != nil {
		m.reporter.PartitionEvicted(ref, partition, len(evicted))
	}
	return evicted
}
