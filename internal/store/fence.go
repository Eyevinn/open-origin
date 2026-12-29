package store

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// Two processes on one segdir are fenced in two ways (HA-3, ADR-0017 rule (a), dev-2262).
//
// The writer term: each channel's term is held where both processes see it, in
// the timeline's database, and the spill writes a channel under the term it
// took. Every Put and every commit reads the term back, and one another process
// has raised since is refused with api.ErrStaleTerm before a byte reaches the
// file. A process takes a channel's term at its first write; the takeover
// sequence (dev-2264) takes it at the seal instead, through TakeTerm.
//
// The pack lock: a pack is locked from its creation until it is closed, so a
// footerless pack another process holds is one it is still writing. The write
// side refuses its partition rather than truncate it, and the start-up sweep
// neither recovers nor unlinks it.

// segDirLock is the file HoldSegDir locks, beside segDirMarker and named for
// it; both sweeps pass over it by name.
const segDirLock = segDirMarker + ".lock"

// errHeld is a lock another holder has.
var errHeld = errors.New("another process holds it")

// ErrSegDirHeld is a plain start on a segdir a running node holds.
var ErrSegDirHeld = errors.New("store: a running node holds the segdir")

// Terms is where the spill's writer term is held: the timeline's database on a
// node with one (timeline.InProcess).
type Terms interface {
	// TakeTerm raises channel's term by one and returns the new one.
	TakeTerm(channel api.ChannelID) (api.Term, error)
	// TakeTermFrom raises channel's term by one only while it is still from,
	// and returns the new one; otherwise it fails with api.ErrStaleTerm.
	TakeTermFrom(channel api.ChannelID, from api.Term) (api.Term, error)
	// WriterTerm is channel's term as it stands.
	WriterTerm(channel api.ChannelID) (api.Term, error)
}

// FenceWith makes every write and commit from here on carry this process's term
// for the channel, read against terms. A tier with no terms is not fenced.
func (s *Spill) FenceWith(terms Terms) {
	s.termMu.Lock()
	defer s.termMu.Unlock()
	s.terms = terms
}

// TakeTerm makes this process channel's writer: its term is raised, and a
// process that wrote under the old one is refused from its next write or
// commit. What it had committed before then is on the volume, so the first
// position the taker owes is the one after its last committed pack.
func (s *Spill) TakeTerm(channel api.ChannelID) error {
	s.termMu.Lock()
	defer s.termMu.Unlock()
	return s.take(channel, nil)
}

// TakeTermFrom is TakeTerm only while channel's term is still from, the one
// the running node sealed under: a term raised since, by a running node that
// took its terms back, is refused with api.ErrStaleTerm and this process takes
// nothing (dev-2331).
func (s *Spill) TakeTermFrom(channel api.ChannelID, from api.Term) error {
	s.termMu.Lock()
	defer s.termMu.Unlock()
	return s.take(channel, &from)
}

// take raises channel's term, from any term when from is nil and only from
// *from otherwise, and holds the new one. The caller holds termMu.
func (s *Spill) take(channel api.ChannelID, from *api.Term) error {
	if s.terms == nil {
		return nil
	}
	var term api.Term
	var err error
	if from == nil {
		term, err = s.terms.TakeTerm(channel)
	} else {
		term, err = s.terms.TakeTermFrom(channel, *from)
	}
	if err == nil {
		s.held[channel] = term
	}
	return err
}

// fence reports whether this process may still write channel: nil while the
// term it holds is the channel's, api.ErrStaleTerm once another process has
// taken a newer one. A write with take set takes the term the first time this
// process writes the channel.
func (s *Spill) fence(channel api.ChannelID, take bool) error {
	s.termMu.Lock()
	defer s.termMu.Unlock()
	if s.terms == nil {
		return nil
	}
	held, holds := s.held[channel]
	if !holds {
		if !take {
			return nil
		}
		return s.take(channel, nil)
	}
	current, err := s.terms.WriterTerm(channel)
	if err != nil {
		return err
	}
	if current > held {
		return fmt.Errorf("store: channel %s has moved to term %d, this writer holds %d: %w",
			channel, current, held, api.ErrStaleTerm)
	}
	return nil
}

// HoldSegDir holds dir for this process's life, and returns what lets it go. A
// plain start refuses a segdir another process holds, with ErrSegDirHeld: that
// is a running node, whose role only serve --takeover takes. A takeover shares
// it with the node it takes over, and then holds it alone once that node exits.
//
// The lock is on segDirLock, a regular file opened for writing, not on the
// directory: where flock is emulated as a whole-file fcntl lock (Linux NFS), an
// exclusive lock needs a descriptor open for writing, which a directory's never
// is.
func HoldSegDir(dir string, takeover bool) (release func(), err error) {
	if err = os.MkdirAll(dir, spillDirMode); err != nil {
		return nil, fmt.Errorf("store: holding the segdir %s: %w", dir, err)
	}
	held, err := os.OpenFile(filepath.Join(dir, segDirLock), os.O_RDWR|os.O_CREATE, spillFileMode) //nolint:gosec // under the operator's segdir
	if err != nil {
		return nil, fmt.Errorf("store: holding the segdir %s: %w", dir, err)
	}
	if !takeover {
		err = lockFile(held, false)
	}
	if err == nil {
		err = lockFile(held, true)
	}
	if err != nil {
		_ = held.Close()
		if errors.Is(err, errHeld) {
			return nil, fmt.Errorf("%w: %s", ErrSegDirHeld, dir)
		}
		return nil, fmt.Errorf("store: holding the segdir %s: %w", dir, err)
	}
	return func() { _ = held.Close() }, nil
}
