package store

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"sync"

	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// The hot tier is a map of segments, each one a list of chunks with a condition
// variable on it. That is nearly the whole design, and the two things it gets
// right are the two OUT-7 asks: one writer per segment, and readers that see a
// growing byte range rather than a torn one.
//
// A read past what has arrived blocks on the segment's condition rather than
// returning short. That is what makes chunked transfer of an in-progress segment
// possible without a poll loop (OUT-3), and it is why every path that ends a
// segment — Complete, Remove, an abandoned session — broadcasts: a reader must
// never be left waiting on bytes that are not coming.

// ErrNotFound reports that a segment or init was never written, or has been
// evicted.
var ErrNotFound = errors.New("store: no such segment")

// ErrOutOfOrder reports a segment number that regressed within its namespace.
// Accepting it would let two runs of a Configuration share one key, so the
// numbering error surfaces at the write rather than as bytes an operator later
// cannot explain (ARC-1).
var ErrOutOfOrder error = unwritable{"store: segment numbers are strictly monotonic per configuration and track"}

// ErrConflict reports a rewrite with different bytes. The archive is idempotent
// by construction — same key plus deterministic bytes — so replaying a write is
// fine and changing one is a bug worth naming.
var ErrConflict error = unwritable{"store: this key already holds different bytes"}

// unwritable is the two refusals that are about the bytes rather than about the
// writer, so both answer to api.ErrUnwritable and a caller can drop the unit
// instead of failing the stage.
//
// It is a type rather than a fmt.Errorf wrap so that each sentinel keeps its own
// message exactly: these strings reach an operator through the supervisor's
// reason, and appending the seam's phrasing to the store's would say the same
// thing twice.
type unwritable struct{ msg string }

func (e unwritable) Error() string { return e.msg }
func (e unwritable) Unwrap() error { return api.ErrUnwritable }

// ErrAbandoned reports that a segment ended without completing, because its
// writer's session closed or it was removed. It reaches readers that were
// waiting for more bytes, so a stalled delivery request fails rather than hangs.
var ErrAbandoned = errors.New("store: the segment was abandoned before it completed")

// ErrSessionClosed reports a write through a session that has already ended.
var ErrSessionClosed = errors.New("store: the write session is closed")

// WriteThrough is the seam the durable tiers attach to: a completed segment is
// handed over once, coalesced, under the key it will keep. The spill directory
// and the archive adapter are both implementations of this, which is why the
// hot tier has no knowledge of either (ARC-1).
type WriteThrough interface {
	// Put hands a completed segment to the next tier. It is called once per
	// segment, after coalescing, with the whole segment's bytes.
	Put(track api.TrackRef, seg int64, data []byte) error
}

// Durable is a WriteThrough that is also a *local* tier: one the hot tier can
// read a segment back out of, and one it evicts from. internal/store/spill.go
// is M1's only implementation (Decision 12).
//
// It is discovered by a type assertion on the one WriteThrough a Memory was
// given, not through Options fields of its own, and that is the point rather
// than a shortcut. The three verbs are always the same object — a tier that
// could be read back from but not evicted, or the reverse, is not a
// composition anyone wants — so a second and third Options field would only be
// two more things a composition root can wire inconsistently. The eviction
// half is the one whose absence is silent: a disk that grows until the volume
// is full, with every metric green.
//
// The split from WriteThrough is still real, because the write-only tier is
// real: an object-store archive takes Put and is never read back through the
// frozen interface — exactly the argument ReadInit's own doc comment already
// makes for inits — so it satisfies WriteThrough and not this, and gets the
// write-through path with no read-back and no eviction.
type Durable interface {
	WriteThrough

	// Get returns one segment's bytes from the tier below the ring. A miss —
	// the tier does not have this segment — must answer to ErrNotFound, the
	// same sentinel a hot-tier miss answers to, so Memory can fall through to
	// "not found anywhere" without caring which tier said no. Anything else —
	// a pack that committed and will not read back, a filesystem error — must
	// not answer to ErrNotFound: that would read a broken disk as an evicted
	// segment, and the two want different operator responses (Decision 13).
	//
	// Unlike Put it is not called from inside a fenced session: a read is a
	// delivery request, and it carries no term because there is no leadership
	// question in handing out bytes that are already written.
	Get(track api.TrackRef, seg int64) ([]byte, error)

	// EvictPartition drops one whole partition (ARC-2), and is called with no
	// store lock held: it is a filesystem operation, and holding m.mu across
	// an unlink would stall every writer on the node behind it. Evicting a
	// partition that was never written, or was already evicted, must succeed —
	// the janitor sweeps a range and does not track which partitions a lower
	// tier happened to hold.
	EvictPartition(track api.TrackRef, partition int64) error

	// ContiguousFrom is the lowest partition from which this tier holds every
	// partition it has been handed — the disk half of the retention floor
	// Memory.RetainedFrom publishes. It is a partition number, not a grid
	// position: the tier's unit is the pack, and converting to positions needs
	// a K only the janitor's Retention lookup has.
	//
	// "Contiguous" rather than "lowest held" is the whole of it. A refused pack
	// (Decision 14) leaves a *hole* rather than a truncation — partitions below
	// it may still be on the volume — and a floor that named the lowest pack
	// present would advertise a span with a 30-second crater in the middle of
	// it, which is the failure this number exists to stop rather than a smaller
	// version of it.
	//
	// It is a cursor the tier advances on eviction and on roll, never a scan:
	// answering this by listing segdir would put a directory walk on every
	// manifest request, which is the one request rate this node has no budget
	// for.
	//
	// A tier that has neither evicted nor refused anything answers zero, which
	// is a true lower bound on what it holds and therefore safe: the floor only
	// ever raises a manifest's lower bound, so under-stating it is exactly
	// today's behaviour and over-stating it is a 404 inside the window.
	ContiguousFrom(track api.TrackRef) int64
}

// Options are the hot tier's dependencies.
type Options struct {
	// WriteThrough is the next tier down. Nil means none, which is M0's
	// standalone answer: the ring is the only tier, and a restart loses the
	// bytes but not the addresses (OUT-8).
	WriteThrough WriteThrough

	// Retention resolves a channel's eviction arithmetic, read at eviction time
	// rather than captured, which is what makes window an operator knob rather
	// than a restart. Nil means no eviction: the ring is unbounded, which is
	// what every test that is not about eviction wants.
	//
	// This is the opposite posture from WriterOptions.Produced, and
	// deliberately so: Produced is required because a nil default there means
	// a manifest silently predicts again, under an outage, which is the one
	// condition no fixture reproduces by accident. An unbounded ring has no
	// such quiet failure mode — it is visibly wrong on a memory graph within
	// minutes, as the ring grows without bound, so defaulting to "do not evict"
	// costs nothing to get wrong and everything to force on a caller that has
	// no channel to size it against yet (every existing
	// store.NewMemory(store.Options{}) test, for one).
	Retention func(api.ChannelID) Retention

	// Reporter is where the janitor's own series go (Decision 6): ring fill,
	// eviction count, and the advertised time-shift depth. Nil discards, which
	// keeps every existing store.NewMemory(store.Options{}) test compiling and
	// behaving unchanged.
	Reporter Reporter
}

// Memory is the RAM tier: the always-present first tier of ARC-1's chain.
type Memory struct {
	through WriteThrough
	// durable is through again when through is a local tier, and nil when it
	// is a write-only one or absent. Resolved once at construction rather than
	// asserted per call, so the read path is a nil check.
	durable   Durable
	retention func(api.ChannelID) Retention
	reporter  Reporter

	mu sync.Mutex
	// terms is the highest term seen per channel — the fence. It is per channel
	// rather than per store because leadership is per channel (HA-2).
	terms map[api.ChannelID]api.Term
	// tracks holds one namespace per {channel, configID, track}: the
	// monotonicity scope and the segments themselves.
	tracks map[trackKey]*trackState
	// inits holds one init segment per {namespace, version}.
	inits map[initKey][]byte
}

type trackKey struct {
	channel  api.ChannelID
	configID api.ConfigID
	track    api.TrackID
}

type initKey struct {
	trackKey
	version int
}

type trackState struct {
	highest  int64
	started  bool
	segments map[int64]*segment

	// firstOpened is the first segment number this namespace ever opened, kept
	// only so the janitor's first sweep has a lower bound that costs nothing to
	// establish. Without it, a namespace whose grid began at some large wall-clock
	// position would have its first sweep walk every partition between 0 and the
	// resident window's edge before finding one that ever held a segment.
	firstOpened int64

	// The janitor's own bookkeeping for this namespace — see partition.go. Both
	// fields are seeded lazily, on the first sweep rather than at namespace
	// creation, because the partition size they are seeded against is a
	// function of Retention, and Retention is not read until a sweep runs.
	sweepInitialized bool
	// observedPartition is the partition the highest segment belonged to as of
	// the last sweep. It lets the janitor recognise "nothing has rolled since I
	// last looked" in O(1), rather than recomputing K and resident on every
	// AppendChunk.
	observedPartition int64
	// sweptTo is the first partition this namespace's janitor has not yet
	// evicted from the ring. Everything below it is gone, or was never written.
	sweptTo int64
	// unlinkedTo is the same cursor for the durable tier below the ring, and a
	// separate field rather than a derivation from sweptTo because with a hot
	// tail the two run a whole window apart (partition.go, Decision 11). It is
	// what makes each partition handed to the durable tier exactly once,
	// however many rolls happen between it leaving the ring and leaving the
	// window.
	unlinkedTo int64
}

// NewMemory builds the hot tier.
func NewMemory(o Options) *Memory {
	memory := &Memory{
		through:   o.WriteThrough,
		retention: o.Retention,
		reporter:  o.Reporter,
		terms:     make(map[api.ChannelID]api.Term),
		tracks:    make(map[trackKey]*trackState),
		inits:     make(map[initKey][]byte),
	}
	if durable, local := o.WriteThrough.(Durable); local {
		memory.durable = durable
	}
	return memory
}

var _ api.SegmentStore = (*Memory)(nil)

// OpenWrite begins a fenced session. A term below the highest this store has
// seen for the channel is refused here, before any bytes move; a term that is
// superseded later is refused at the next write.
func (m *Memory) OpenWrite(ctx context.Context, scope api.WriteScope) (api.SegmentWriteSession, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("store: opening a write session for %s: %w", scope.Channel, err)
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	if highest := m.terms[scope.Channel]; scope.Term < highest {
		return nil, fmt.Errorf("store: channel %s is held at term %d, this writer has term %d: %w",
			scope.Channel, highest, scope.Term, api.ErrStaleTerm)
	}
	m.terms[scope.Channel] = scope.Term

	return &session{store: m, scope: scope}, nil
}

// Read returns a reader over one segment and the bytes available now. The length
// is a snapshot: for a segment still being appended to it grows, and a reader
// that runs past it blocks rather than seeing an end that is not there.
//
// The hot tier is checked first, always (Decision 12): it may hold a segment
// still growing, and a completed copy on disk would answer a live-edge request
// with a shorter, stale byte range if it were allowed to win that race.
//
// A durable-tier hit takes a different shape from a hot-tier hit on purpose. A
// segment a lower tier holds is complete, always — nothing spills a segment
// before it completes (spill.go) — so there is nothing to grow and nothing to
// wait for, and wrapping it in the hot tier's blocking *segment machinery
// would be modelling a property the bytes do not have. bytes.NewReader is a
// plain io.ReaderAt over an immutable slice of a known length, which is
// exactly what a completed segment is.
func (m *Memory) Read(track api.TrackRef, seg int64) (io.ReaderAt, int64, error) {
	m.mu.Lock()
	state, known := m.tracks[keyOf(track)]
	var found *segment
	if known {
		found = state.segments[seg]
	}
	m.mu.Unlock()

	if found != nil {
		return &segmentReader{segment: found}, found.available(), nil
	}

	if m.durable != nil {
		data, err := m.durable.Get(track, seg)
		switch {
		case err == nil:
			return bytes.NewReader(data), int64(len(data)), nil
		case !errors.Is(err, ErrNotFound):
			// A broken tier, not an absent segment (Decision 13): surfaced as
			// its own error rather than folded into the ErrNotFound below, so
			// an operator sees "the spill tier is broken" and not "this
			// segment was evicted".
			return nil, 0, fmt.Errorf("store: %s/%d/%s segment %d: reading the durable tier: %w",
				track.Channel, track.ConfigID, track.Track, seg, err)
		}
		// A clean miss: fall through to the same ErrNotFound the hot tier
		// alone would have reported.
	}

	return nil, 0, fmt.Errorf("store: %s/%d/%s segment %d: %w",
		track.Channel, track.ConfigID, track.Track, seg, ErrNotFound)
}

// ReadRange iterates the segments present in [from, to), ascending. Numbers with
// no segment — evicted, or never written — are skipped: eviction is coarse, so a
// harvest compares what it received against what it asked for rather than
// expecting the store to remember what it dropped.
//
// It reads the hot tier only, which is deliberate and is a difference from Read
// worth stating rather than discovering. Nothing in M1 calls it — it is the
// harvest seam the outline keeps open with no route using it yet — and serving
// a range from the durable tier is not the same operation as serving a point:
// it would walk a pack's index rather than look one entry up in it, and a range
// spanning a partition boundary would have to stitch two packs together. Doing
// that speculatively, with no caller to state what it needs, is how a seam ends
// up with semantics nobody chose.
func (m *Memory) ReadRange(track api.TrackRef, from, to int64) (api.SegmentIter, error) {
	if to < from {
		return nil, fmt.Errorf("store: range [%d, %d) runs backwards", from, to)
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	state, known := m.tracks[keyOf(track)]
	if !known {
		return &segmentIter{}, nil
	}

	numbers := make([]int64, 0, len(state.segments))
	for number := range state.segments {
		if number >= from && number < to {
			numbers = append(numbers, number)
		}
	}
	slices.Sort(numbers)

	segments := make([]*segment, 0, len(numbers))
	for _, number := range numbers {
		segments = append(segments, state.segments[number])
	}
	return &segmentIter{numbers: numbers, segments: segments, index: -1}, nil
}

// ReadInit returns a stored init segment. It is not part of api.SegmentStore:
// the frozen read side addresses segments, and PutInit has no read verb beside it
// because the only reader an init has is the delivery origin — which is in this
// process, on this side of the seam. An external archive adapter stores what
// PutInit hands it and is never asked to hand it back through the frozen
// interface.
func (m *Memory) ReadInit(track api.TrackRef, version int) ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	data, known := m.inits[initKey{trackKey: keyOf(track), version: version}]
	if !known {
		return nil, fmt.Errorf("store: %s/%d/%s init v%d: %w",
			track.Channel, track.ConfigID, track.Track, version, ErrNotFound)
	}
	return bytes.Clone(data), nil
}

// namespace returns the track's state, creating it on first write.
func (m *Memory) namespace(key trackKey) *trackState {
	state, known := m.tracks[key]
	if !known {
		state = &trackState{segments: make(map[int64]*segment)}
		m.tracks[key] = state
	}
	return state
}

func keyOf(track api.TrackRef) trackKey {
	return trackKey{channel: track.Channel, configID: track.ConfigID, track: track.Track}
}

// session is one writer's fenced session over one {channel, configID}
// namespace.
type session struct {
	store *Memory
	scope api.WriteScope

	mu     sync.Mutex
	closed bool
	// open holds the segments this session started and has not finished, so
	// Close can release readers waiting on the ones it never completed.
	//
	// A segment leaves the set as soon as it completes or is removed. Keeping
	// every segment the session ever opened would pin its coalesced bytes for as
	// long as the session lives — which is a channel's pipeline run — so
	// eviction would drop a segment from the tier and free nothing.
	open map[openKey]*segment
}

// openKey identifies a segment within a session. The track is part of the key
// because each track carries its own numbering.
type openKey struct {
	track api.TrackID
	seg   int64
}

var _ api.SegmentWriteSession = (*session)(nil)

// PutInit stores an init segment. Re-putting identical bytes is a no-op, because
// a restarted writer replays what it knows; different bytes under one version
// are a conflict, because a changed init is a new version.
func (s *session) PutInit(track api.TrackID, version int, data []byte) error {
	s.store.mu.Lock()
	defer s.store.mu.Unlock()

	if err := s.checkLocked(); err != nil {
		return err
	}

	key := initKey{trackKey: s.trackKey(track), version: version}
	if existing, known := s.store.inits[key]; known {
		if !bytes.Equal(existing, data) {
			return fmt.Errorf("store: init %s v%d already holds %d different bytes: %w",
				track, version, len(existing), ErrConflict)
		}
		return nil
	}
	s.store.inits[key] = bytes.Clone(data)
	return nil
}

// AppendChunk appends to a segment, opening it on the first chunk. The bytes are
// copied: the caller owns its buffer and is free to reuse it, which a packager
// writing from a pool will.
//
// Opening a segment is also where a partition can roll (partition.go), so this
// is where a stale partition's segments — if any fell out of the ring on this
// open — are abandoned, and where the partitions that have left the window are
// unlinked from the durable tier below. Both happen after the store's lock is
// released, never under it. A reader a sweep just evicted is blocked on the
// segment's own condition variable rather than on m.mu, but releasing it while
// still holding m.mu is the discipline RemoveSegment already keeps and the
// janitor has no reason to keep a second one; an unlink is a filesystem call,
// and holding the store's lock across one would stall every writer on the node
// behind a volume that is slow for reasons of its own.
func (s *session) AppendChunk(track api.TrackID, seg int64, chunk []byte) error {
	s.store.mu.Lock()
	target, swept, err := s.segmentForWrite(track, seg)
	s.store.mu.Unlock()

	for _, victim := range swept.segments {
		victim.abandon()
	}
	s.store.unlinkPartitions(swept.ref, swept.partitions)
	if err != nil {
		return err
	}
	return target.append(chunk)
}

// unlinkPartitions hands the janitor's disk victims to the durable tier, one
// whole partition at a time (ARC-2). It is called with no lock held.
//
// A tier that refuses to unlink is not a reason to fail the append that
// triggered the sweep: the bytes the caller is writing are unaffected, and the
// alternative — failing a live segment because a stale partition would not
// delete — trades a full volume for a dead channel. It is not silent either:
// the durable tier reports its own refusals through the same Reporter (spill.go
// reports PackRefused), and a volume that stops accepting unlinks is a volume
// that will start refusing packs.
func (m *Memory) unlinkPartitions(ref api.TrackRef, partitions []int64) {
	if m.durable == nil {
		return
	}
	for _, partition := range partitions {
		_ = m.durable.EvictPartition(ref, partition)
	}
}

// CompleteSegment coalesces the chunks into one buffer and hands it to the next
// tier.
//
// It is idempotent, which the frozen contract states as "a retry after a partial
// failure must not need a repair path": completing a segment that is already
// complete succeeds, and hands the bytes down only if nothing has handed them
// down yet. That is what makes a failed handover recoverable by the call that
// failed, rather than by removing the segment and writing it again from chunks
// the caller may no longer hold.
//
// A replay is the other way a completed segment is completed again, and it keeps
// its own rule: bytes re-written after completion must cover the segment
// exactly, because a short or divergent replay says the writer and the tier
// disagree about what the segment is.
func (s *session) CompleteSegment(track api.TrackID, seg int64) error {
	s.store.mu.Lock()
	target, ref, err := s.segmentForComplete(track, seg)
	s.store.mu.Unlock()
	if err != nil {
		return err
	}

	data, owed, err := target.complete()
	if err != nil {
		return err
	}
	// Completed, so there is nothing left to abandon: the session stops holding
	// it, and the tier's own eviction decides when the bytes go. That is true
	// whether or not the handover below succeeds — a completed segment is
	// readable, so abandoning it would release readers from bytes that are
	// there.
	s.finished(track, seg)

	if !owed || s.store.through == nil {
		return nil
	}
	if writeErr := s.store.through.Put(ref, seg, data); writeErr != nil {
		// The segment stays owed, so the next CompleteSegment tries again.
		return fmt.Errorf("store: writing %s/%d/%s segment %d through: %w",
			ref.Channel, ref.ConfigID, ref.Track, seg, writeErr)
	}
	// Recorded after the handover rather than before it, so a failure is
	// retryable. Nothing can slip through the gap between the two: a segment has
	// one writer (OUT-7), so there is no second completer to see the segment as
	// still owed while this one is handing it over.
	target.wroteThrough()
	return nil
}

// RemoveSegment drops a segment. Removing one that is not there succeeds:
// eviction is idempotent, and a tier that had already dropped it agrees with the
// caller about the outcome.
func (s *session) RemoveSegment(track api.TrackID, seg int64) error {
	s.store.mu.Lock()

	if err := s.checkLocked(); err != nil {
		s.store.mu.Unlock()
		return err
	}
	state, known := s.store.tracks[s.trackKey(track)]
	if !known {
		s.store.mu.Unlock()
		return nil
	}
	removed := state.segments[seg]
	delete(state.segments, seg)
	s.store.mu.Unlock()

	s.finished(track, seg)

	if removed != nil {
		// A reader waiting on a segment that has just been evicted has to be
		// told, or it waits for bytes no writer will ever produce.
		removed.abandon()
	}
	return nil
}

// Close ends the session and abandons whatever it left open.
func (s *session) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	open := s.open
	s.open = nil
	s.mu.Unlock()

	for _, target := range open {
		target.abandon()
	}
	return nil
}

// segmentForWrite resolves the segment a chunk belongs to, enforcing
// monotonicity. It runs under the store's lock.
//
// It is also where a partition roll is detected (Decision 4 of the Phase 5
// structure outline): state.highest is the fence's own out-of-order high-water
// mark, advanced here on open rather than on completion, and the janitor reads
// this number rather than the produced-through watermark for exactly that
// reason — a partition holding a segment still being written must not be
// dropped, and "opened" is the number that is never behind the segment in
// flight (Decision 9). The evicted segments are returned rather than abandoned
// here, because this call runs under s.store.mu and abandoning under the lock
// is not this package's discipline (see AppendChunk).
func (s *session) segmentForWrite(track api.TrackID, seg int64) (*segment, sweepResult, error) {
	if err := s.checkLocked(); err != nil {
		return nil, sweepResult{}, err
	}

	key := s.trackKey(track)
	state := s.store.namespace(key)
	if existing := state.segments[seg]; existing != nil {
		return existing, sweepResult{}, nil
	}
	if state.started && seg <= state.highest {
		return nil, sweepResult{}, fmt.Errorf("store: %s/%d/%s segment %d follows %d: %w",
			s.scope.Channel, s.scope.ConfigID, track, seg, state.highest, ErrOutOfOrder)
	}

	if !state.started {
		state.firstOpened = seg
	}
	opened := newSegment()
	state.segments[seg] = opened
	state.highest = seg
	state.started = true

	s.mu.Lock()
	if s.open == nil {
		s.open = make(map[openKey]*segment)
	}
	s.open[openKey{track: track, seg: seg}] = opened
	s.mu.Unlock()

	var swept sweepResult
	if s.store.retention != nil {
		swept.ref = api.TrackRef{Channel: s.scope.Channel, ConfigID: s.scope.ConfigID, Track: track}
		swept.segments, swept.partitions = s.store.sweepLocked(
			swept.ref, state, s.store.retention(s.scope.Channel), seg)
	}

	return opened, swept, nil
}

// sweepResult is the work one sweep left for the caller to do once it has let
// go of m.mu — the segments to abandon and the partitions to unlink, plus the
// track they belong to. It is one struct rather than three return values
// because the two lists are always empty or non-empty together with a ref that
// means something, and a bare []int64 travelling beside a []*segment is the
// kind of pair that eventually gets passed in the wrong order.
type sweepResult struct {
	ref        api.TrackRef
	segments   []*segment
	partitions []int64
}

// finished drops a segment from the session's open set, which is what keeps the
// set the size of the work in flight rather than of everything the session has
// ever written.
func (s *session) finished(track api.TrackID, seg int64) {
	s.mu.Lock()
	delete(s.open, openKey{track: track, seg: seg})
	s.mu.Unlock()
}

// segmentForComplete resolves a segment being completed, and the reference the
// write-through tier stores it under. It runs under the store's lock.
func (s *session) segmentForComplete(track api.TrackID, seg int64) (*segment, api.TrackRef, error) {
	ref := api.TrackRef{Channel: s.scope.Channel, ConfigID: s.scope.ConfigID, Track: track}

	if err := s.checkLocked(); err != nil {
		return nil, ref, err
	}
	state, known := s.store.tracks[s.trackKey(track)]
	if !known || state.segments[seg] == nil {
		return nil, ref, fmt.Errorf("store: completing %s/%d/%s segment %d: %w",
			s.scope.Channel, s.scope.ConfigID, track, seg, ErrNotFound)
	}
	return state.segments[seg], ref, nil
}

// checkLocked reports whether this session may still write: it must be open, and
// its term must not have been superseded. It runs under the store's lock.
func (s *session) checkLocked() error {
	s.mu.Lock()
	closed := s.closed
	s.mu.Unlock()
	if closed {
		return ErrSessionClosed
	}

	if highest := s.store.terms[s.scope.Channel]; highest > s.scope.Term {
		return fmt.Errorf("store: channel %s has moved to term %d, this writer holds %d: %w",
			s.scope.Channel, highest, s.scope.Term, api.ErrStaleTerm)
	}
	return nil
}

func (s *session) trackKey(track api.TrackID) trackKey {
	return trackKey{channel: s.scope.Channel, configID: s.scope.ConfigID, track: track}
}

// segment is one segment's bytes and the condition readers wait on.
//
// While it is open the chunks are kept apart, because a chunk is the low-latency
// publication unit and the tier below wants the coalesced whole. Completing
// joins them once.
type segment struct {
	mu    sync.Mutex
	ready *sync.Cond

	parts     [][]byte
	length    int
	data      []byte
	completed bool
	abandoned bool
	// through is whether the next tier has these bytes. It is a fact about the
	// segment rather than about the call that completed it, which is the whole
	// of what makes a failed handover retryable: "this call coalesced the
	// chunks" is true exactly once, and the once it was true may be the once the
	// tier below was unavailable.
	through bool
	// replaying is whether bytes have been re-written since the segment
	// completed, and replayed is how far that re-write has been verified.
	//
	// The two are separate from a bare retry of CompleteSegment on purpose: a
	// replay has a whole segment to cover and is a conflict if it falls short,
	// while a retry has nothing to cover and must not be judged as a replay that
	// covered nothing.
	replaying bool
	replayed  int
}

func newSegment() *segment {
	s := &segment{}
	s.ready = sync.NewCond(&s.mu)
	return s
}

// append adds a chunk, or verifies one against a completed segment.
func (s *segment) append(chunk []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.abandoned {
		return ErrAbandoned
	}
	if s.completed {
		return s.verifyReplayLocked(chunk)
	}

	s.parts = append(s.parts, bytes.Clone(chunk))
	s.length += len(chunk)
	s.ready.Broadcast()
	return nil
}

// verifyReplayLocked compares a chunk against the completed bytes at the replay
// cursor. Rejecting at the first differing chunk, rather than at the end, names
// the offset where the writer diverged.
func (s *segment) verifyReplayLocked(chunk []byte) error {
	// Set before the comparison, not after it: a first chunk that already
	// diverges still means a re-write was attempted, and the segment must not
	// then accept a bare completion as if nothing had been written.
	s.replaying = true

	end := s.replayed + len(chunk)
	if end > len(s.data) || !bytes.Equal(s.data[s.replayed:end], chunk) {
		return fmt.Errorf("store: replayed bytes differ from the completed segment at offset %d: %w",
			s.replayed, ErrConflict)
	}
	s.replayed = end
	return nil
}

// complete joins the chunks and reports whether the next tier is still owed the
// segment's bytes, so a handover happens once however many times the segment is
// completed — and happens at all if the first attempt failed.
func (s *segment) complete() ([]byte, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.abandoned {
		return nil, false, ErrAbandoned
	}
	if s.completed {
		if s.replaying {
			if s.replayed != len(s.data) {
				return nil, false, fmt.Errorf(
					"store: the replay covered %d of %d bytes before completing: %w",
					s.replayed, len(s.data), ErrConflict)
			}
			s.replaying = false
			s.replayed = 0
		}
		return s.data, !s.through, nil
	}

	joined := make([]byte, 0, s.length)
	for _, part := range s.parts {
		joined = append(joined, part...)
	}
	s.data = joined
	s.parts = nil
	s.completed = true
	s.ready.Broadcast()
	return s.data, true, nil
}

// wroteThrough records that the next tier has the segment's bytes, so completing
// the segment again does not hand them over a second time.
func (s *segment) wroteThrough() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.through = true
}

// abandon ends a segment that will never complete and releases its readers.
func (s *segment) abandon() {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.completed || s.abandoned {
		return
	}
	s.abandoned = true
	s.ready.Broadcast()
}

func (s *segment) available() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return int64(s.length)
}

// readAt fills p from off, waiting for bytes that have not arrived yet. It
// returns io.EOF once the segment is complete and there is nothing more, which
// is what tells a chunked-transfer writer to stop.
func (s *segment) readAt(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, fmt.Errorf("store: negative read offset %d", off)
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	read := 0
	for read < len(p) {
		if copied := s.copyLocked(p[read:], off+int64(read)); copied > 0 {
			read += copied
			continue
		}
		switch {
		case s.completed:
			return read, io.EOF
		case s.abandoned:
			return read, ErrAbandoned
		}
		s.ready.Wait()
	}
	return read, nil
}

// copyLocked copies whatever is already available at off. It walks the chunks
// because a segment that is still open has not been coalesced yet.
func (s *segment) copyLocked(p []byte, off int64) int {
	if off >= int64(s.length) {
		return 0
	}
	if s.completed {
		return copy(p, s.data[off:])
	}

	copied := 0
	position := int64(0)
	for _, part := range s.parts {
		partEnd := position + int64(len(part))
		if off < partEnd {
			from := max(off-position, 0)
			n := copy(p[copied:], part[from:])
			copied += n
			off += int64(n)
			if copied == len(p) {
				return copied
			}
		}
		position = partEnd
	}
	return copied
}

// segmentReader is the io.ReaderAt handed to a delivery path. It holds the
// segment rather than a snapshot of its bytes, which is what makes a reader
// opened at the first chunk able to follow the segment to completion (OUT-3).
type segmentReader struct{ segment *segment }

func (r *segmentReader) ReadAt(p []byte, off int64) (int, error) { return r.segment.readAt(p, off) }

// segmentIter walks the segments a range read resolved.
type segmentIter struct {
	numbers  []int64
	segments []*segment
	index    int
}

func (i *segmentIter) Next() bool {
	if i.index+1 >= len(i.numbers) {
		return false
	}
	i.index++
	return true
}

func (i *segmentIter) Segment() (int64, io.ReaderAt, int64) {
	if i.index < 0 || i.index >= len(i.numbers) {
		return 0, nil, 0
	}
	current := i.segments[i.index]
	return i.numbers[i.index], &segmentReader{segment: current}, current.available()
}

func (i *segmentIter) Err() error { return nil }

func (i *segmentIter) Close() error { return nil }
