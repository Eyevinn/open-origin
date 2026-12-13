package store

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"

	"github.com/Eyevinn/open-origin/internal/held"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// A takeover (#2264) runs two processes on one volume for a while, and only one
// of them may write. hold is how this tier keeps the other one's writes to
// itself: the taker holds from its start until the running node has sealed and
// it answers, and the running node holds from its seal on, dropping for good
// once the taker answered.
//
// A held write is kept in RAM, in order, and written by Release; a dropped tier
// keeps nothing. Every write path goes through unlessHeld: a pack Put, a
// configuration's or a programme's record, and EvictPartition. EvictPartition,
// ageKept (#2570), dropIdleKept (#2575) and the start-up sweep (#2683) unlink
// nothing while held, since the process the tier is held for may still serve
// the pack: an eviction is kept, and the sweep books its removals and
// recoveries, for Release to make and Drop to discard (#2688). ageKept's and
// dropIdleKept's are not kept, since the first roll after the release makes them.
// The states are internal/held's; the gate and Release are this tier's.
type hold struct {
	// gate is read-held by every write for the whole write, so Hold returns
	// only once no write is running and Release writes before any later one.
	// The hold's state changes only under it, written.
	gate sync.RWMutex

	// mu guards the writes kept, which writes add under the gate read-held.
	mu      sync.Mutex
	writes  held.Kept[heldWrite]
	observe func(track api.TrackRef, seg int64, data []byte)
}

// heldWrite is a write kept while the tier is held: a pack position when write
// is nil, else a record whose write is the closure, or a partition's eviction,
// seg, when evict is set.
type heldWrite struct {
	track api.TrackRef
	seg   int64
	data  []byte
	write func() error
	evict bool
}

// unlessHeld runs write, or keeps w when the tier is held.
func (s *Spill) unlessHeld(w heldWrite, write func() error) error {
	s.hold.gate.RLock()
	defer s.hold.gate.RUnlock()
	switch s.hold.writes.State() {
	case held.Off:
		return write()
	case held.Dropped:
		return nil
	}
	if w.write == nil {
		w.data = slices.Clone(w.data)
	}
	s.hold.mu.Lock()
	s.hold.writes.Keep(w)
	s.hold.mu.Unlock()
	return nil
}

// holds reports whether the tier is held.
func (s *Spill) holds() bool {
	s.hold.gate.RLock()
	defer s.hold.gate.RUnlock()
	return s.hold.writes.State() != held.Off
}

// observed hands a Put to the observer, held or not.
func (s *Spill) observed(track api.TrackRef, seg int64, data []byte) {
	s.hold.mu.Lock()
	observe := s.hold.observe
	s.hold.mu.Unlock()
	if observe != nil {
		observe(track, seg, data)
	}
}

// Observe hands every later Put to fn before it is written or held: a
// takeover's two processes compare the bytes they cut with it. fn must not
// keep data.
func (s *Spill) Observe(fn func(track api.TrackRef, seg int64, data []byte)) {
	s.hold.mu.Lock()
	s.hold.observe = fn
	s.hold.mu.Unlock()
}

// Hold keeps every later write in RAM until Release or Drop, and returns once
// no write is running.
func (s *Spill) Hold() {
	s.hold.gate.Lock()
	s.hold.writes.Hold()
	s.hold.gate.Unlock()
}

// Drop discards what the tier holds and every later write: the process this
// tier belongs to has handed the volume to another.
func (s *Spill) Drop() {
	s.hold.gate.Lock()
	s.hold.mu.Lock()
	s.hold.writes.Drop()
	s.hold.mu.Unlock()
	s.mu.Lock()
	s.booked = nil
	s.mu.Unlock()
	s.hold.gate.Unlock()
}

// Release makes the removals and recoveries a held sweep booked (#2683), for
// Reclaimed to say, then writes what the tier held, in order, makes the
// evictions it held, and lets later writes through. The sweep's first, so a removal finds each file as the sweep did.
// A held position at or below the newest one the volume has committed for its
// track is not written: the process that sealed the volume wrote it already,
// and the taker skips positions up to the seal (#2264). One of those the volume
// does not hold, which that process's quota refused or it never wrote, is
// recorded unwritten, for this tier's ring, which keeps its copy (Memory.Yield),
// to mark missing as it lets it go (#2576, D-2523-2). Release after Drop
// writes nothing and the tier stays dropped.
//
// It answers the held positions it could not write, which Put answered nil for
// when it held them: refused as put refuses (Decision 14), or failed with the
// error it also returns. The ring marks each missing once it lets it go (#2523,
// D-2523-2); the error is every other failure, a record's, or a read of the
// volume's committed positions, which ErrUnreadVolume marks.
func (s *Spill) Release() ([]Unwritten, error) {
	s.hold.gate.Lock()
	defer s.hold.gate.Unlock()
	s.hold.mu.Lock()
	writes := s.hold.writes.Release()
	s.hold.mu.Unlock()
	s.mu.Lock()
	s.reclaimBookedLocked()
	s.mu.Unlock()

	committed := map[api.TrackRef][]int64{}
	held := map[api.TrackRef][2]int64{}
	var errs []error
	var evictions []heldWrite
	for _, w := range writes {
		if w.evict {
			evictions = append(evictions, w)
			continue
		}
		if w.write != nil {
			errs = append(errs, w.write())
			continue
		}
		positions, known := committed[w.track]
		if !known {
			var err error
			positions, err = s.committedSwept(w.track)
			if err != nil {
				errs = append(errs, fmt.Errorf("%w: %s/%d/%s: %w", ErrUnreadVolume, w.track.Channel, w.track.ConfigID,
					w.track.Track, err))
			}
			committed[w.track] = positions
		}
		if len(positions) > 0 && w.seg <= positions[len(positions)-1] {
			if _, kept := slices.BinarySearch(positions, w.seg); !kept {
				s.mu.Lock()
				s.unwrittenLocked(keyOf(w.track), w.seg)
				s.mu.Unlock()
			}
			continue
		}
		if span, seen := held[w.track]; seen {
			held[w.track] = [2]int64{min(span[0], w.seg), max(span[1], w.seg)}
		} else {
			held[w.track] = [2]int64{w.seg, w.seg}
		}
		if err := s.put(w.track, w.seg, w.data); err != nil {
			errs = append(errs, err)
			s.mu.Lock()
			s.unwrittenLocked(keyOf(w.track), w.seg)
			s.mu.Unlock()
		}
	}
	// The janitor hands each partition over once, so a held eviction is made
	// here or never (#2688). Its error is dropped as the janitor drops it
	// (Memory.unlinkPartitions).
	for _, w := range evictions {
		_ = s.evictPartition(w.track, w.seg)
	}
	s.mu.Lock()
	s.swept = nil
	var unwritten []Unwritten
	for track, span := range held {
		var positions []int64
		for seg := range s.unwritten[keyOf(track)] {
			if seg >= span[0] && seg <= span[1] {
				positions = append(positions, seg)
			}
		}
		unwritten = append(unwritten, runsOf(track, positions)...)
	}
	s.mu.Unlock()
	sortRuns(unwritten)
	return unwritten, errors.Join(errs...)
}

// Unwritten hands over, once, every position still recorded unwritten, those
// the ring still holds included. It is for a process's last commit, the
// drain's seal or a takeover's (D-2576-1, #2576): no ring of this process
// outlives it to let them go, so nothing else would mark them.
func (s *Spill) Unwritten() []Unwritten {
	s.mu.Lock()
	var runs []Unwritten
	for key, set := range s.unwritten {
		track := api.TrackRef{Channel: key.channel, ConfigID: key.configID, Track: key.track}
		runs = append(runs, runsOf(track, slices.Collect(maps.Keys(set)))...)
	}
	s.unwritten = nil
	s.mu.Unlock()
	sortRuns(runs)
	return runs
}

// sortRuns orders runs by track, then by position.
func sortRuns(runs []Unwritten) {
	slices.SortFunc(runs, func(a, b Unwritten) int {
		return cmp.Or(cmp.Compare(a.Track.Channel, b.Track.Channel), cmp.Compare(a.Track.ConfigID, b.Track.ConfigID),
			cmp.Compare(a.Track.Track, b.Track.Track), cmp.Compare(a.From, b.From))
	})
}

// ErrUnreadVolume marks Release's failure to read which positions the volume
// holds for a held track: it writes each one it held for that track.
var ErrUnreadVolume = errors.New("store: the volume's committed positions did not read")

// Seal holds the tier and commits every open pack, answering an error unless
// each one committed within ctx: one the deadline cut short and one whose
// footer failed both count. A refused pack does not (the user, 2026-12-10,
// #2685): its positions are booked unwritten already and marked at this node's
// last commit, so a full volume does not refuse a takeover. It is the running
// node's seal before it tells a taker 'S' (#2264). On an error the tier stays
// held, and the caller releases it to run on.
func (s *Spill) Seal(ctx context.Context) error {
	s.Hold()
	sealed, attempted, err := s.commitOpenPacks(ctx)
	if err != nil {
		return err
	}
	if sealed < attempted {
		return fmt.Errorf("store: sealing the open packs in %s: %d of %d committed", s.dir, sealed, attempted)
	}
	return nil
}
