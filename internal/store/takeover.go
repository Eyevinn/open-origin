package store

import (
	"context"
	"errors"
	"fmt"
	"math"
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
// keeps nothing. Every write path goes through unlessHeld: a pack Put and a
// configuration's or a programme's record. EvictPartition unlinks nothing while
// held, since the process the tier is held for may still serve the pack. The
// states are internal/held's; the gate and Release are this tier's.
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
// is nil, else a record whose write is the closure.
type heldWrite struct {
	track api.TrackRef
	seg   int64
	data  []byte
	write func() error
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
	s.hold.gate.Unlock()
}

// Release writes what the tier held, in order, and lets later writes through.
// A held position at or below the newest one the volume has committed for its
// track is not written: the process that sealed the volume wrote it already,
// and the taker skips positions up to the seal (#2264). Release after Drop
// writes nothing and the tier stays dropped.
func (s *Spill) Release() error {
	s.hold.gate.Lock()
	defer s.hold.gate.Unlock()
	s.hold.mu.Lock()
	writes := s.hold.writes.Release()
	s.hold.mu.Unlock()

	newest := map[api.TrackRef]int64{}
	var errs []error
	for _, w := range writes {
		if w.write != nil {
			errs = append(errs, w.write())
			continue
		}
		top, known := newest[w.track]
		if !known {
			top = math.MinInt64
			positions, err := s.committedSwept(w.track)
			errs = append(errs, err)
			if len(positions) > 0 {
				top = positions[len(positions)-1]
			}
			newest[w.track] = top
		}
		if w.seg <= top {
			continue
		}
		errs = append(errs, s.put(w.track, w.seg, w.data))
	}
	s.mu.Lock()
	s.swept = nil
	s.mu.Unlock()
	return errors.Join(errs...)
}

// Seal holds the tier and commits every open pack, answering an error unless
// each one committed within ctx: a refused pack, one the deadline cut short and
// one whose footer failed all count. It is the running node's seal before it
// tells a taker 'S' (#2264, user, 2026-11-24): a takeover goes on
// only over a volume whose every position is readable. On an error the tier
// stays held, and the caller releases it to run on.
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
