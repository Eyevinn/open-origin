package store

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/Eyevinn/open-origin/pkg/api"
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

	// Logger is where a durable-tier read that failed for a reason other than
	// a miss is named, once per pack (#570). Nil discards.
	Logger *slog.Logger
}

// Memory is the RAM tier: the always-present first tier of ARC-1's chain.
type Memory struct {
	through WriteThrough
	// durable is through again when through is the local disk tier — the one
	// tier the ring reads segments back out of and evicts from — and nil when
	// through is a write-only tier (an object-store archive) or absent. It is
	// discovered by a type assertion on the one WriteThrough a Memory was
	// given rather than through Options fields of its own: read-back and
	// eviction are always the same object, so a second and third field would
	// only be two more things a composition root can wire inconsistently.
	durable   *Spill
	retention func(api.ChannelID) Retention
	reporter  Reporter
	logger    *slog.Logger
	// grids is each Configuration's own grid, which is where a namespace's d
	// comes from (partition.go, #498). It has its own lock, so RetainedFrom and
	// the write path can both read it with or without m.mu.
	grids grids

	mu sync.Mutex
	// terms is the highest term seen per channel — the fence. It is per channel
	// rather than per store because leadership is per channel (HA-2).
	terms map[api.ChannelID]api.Term
	// tracks holds one namespace per {channel, configID, track}: the
	// monotonicity scope and the segments themselves.
	tracks map[trackKey]*trackState
	// inits holds one init segment per {namespace, version}.
	inits map[initKey][]byte
	// removed is the channels Forget marked and no write session has reopened:
	// the ones SweepRemoved ages out on the node clock (#568).
	removed map[api.ChannelID]struct{}
	// afterRemovedCopy runs in SweepRemoved after it has read removed and let
	// m.mu go, before it seals (#970). Nil outside the store's own tests.
	afterRemovedCopy func()
	// unreadable is the packs and track directories whose read failure has been
	// logged, so a viewer seeking through a broken one is one WARN rather than
	// one per request (#570, #1165). It holds a path per corrupt pack or
	// unreadable directory, which is a handful on a volume that is failing and
	// none on one that is not.
	unreadable map[string]struct{}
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
	// retention is the last evictable Retention this namespace's own writes
	// swept with: the window it last ran with and its own d. SweepRemoved reads it for a
	// channel the live snapshot no longer declares (#568).
	retention Retention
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
		logger:    o.Logger,
		terms:     make(map[api.ChannelID]api.Term),
		tracks:    make(map[trackKey]*trackState),
		inits:     make(map[initKey][]byte),
	}
	if spill, local := o.WriteThrough.(*Spill); local {
		memory.durable = spill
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
	delete(m.removed, scope.Channel)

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
		return found, found.available(), nil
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
			// segment was evicted". The caller answers it 404 like a miss
			// (ADR-0012), so this is where it is counted and named (#570).
			m.readFailed(track, err)
			return nil, 0, fmt.Errorf("store: %s/%d/%s segment %d: reading the durable tier: %w",
				track.Channel, track.ConfigID, track.Track, seg, err)
		}
		// A clean miss: fall through to the same ErrNotFound the hot tier
		// alone would have reported.
	}

	return nil, 0, fmt.Errorf("store: %s/%d/%s segment %d: %w",
		track.Channel, track.ConfigID, track.Track, seg, ErrNotFound)
}

// readFailed counts one durable-tier read that failed for a reason other than a
// miss, and logs it the first time its pack, or the track directory it is in,
// fails.
func (m *Memory) readFailed(track api.TrackRef, err error) {
	if m.reporter != nil {
		m.reporter.SpillReadFailed(track)
	}
	path, what, msg := err.Error(), "pack", "a spill pack does not read back; the positions in it are answered 404"
	var unreadable *packError
	var dir *dirError
	switch {
	case errors.As(err, &unreadable):
		path = unreadable.path
	case errors.As(err, &dir):
		path, what, msg = dir.dir, "dir", "a spill directory does not read; the positions in it that no pack answers are 404"
	}
	m.mu.Lock()
	_, logged := m.unreadable[path]
	if m.unreadable == nil {
		m.unreadable = make(map[string]struct{})
	}
	m.unreadable[path] = struct{}{}
	m.mu.Unlock()
	if !logged && m.logger != nil {
		m.logger.Warn("store: "+msg,
			what, path, "channel", track.Channel, "configID", track.ConfigID, "track", track.Track, "error", err)
	}
}

// SegmentNumbers lists the segment numbers one namespace currently holds in
// the ring, ascending. It is a diagnostic for tests: the delivery path
// addresses a segment by its grid position and never enumerates, and the
// harvest seam the frozen surface once kept open for this had no caller.
func (m *Memory) SegmentNumbers(track api.TrackRef) []int64 {
	m.mu.Lock()
	defer m.mu.Unlock()

	state, known := m.tracks[keyOf(track)]
	if !known {
		return nil
	}
	numbers := make([]int64, 0, len(state.segments))
	for number := range state.segments {
		numbers = append(numbers, number)
	}
	slices.Sort(numbers)
	return numbers
}

// ReadInit returns a stored init segment. It is api.SegmentStore's read half for
// what PutInit stored, so a view that renders an init it did not write asks the
// same seam the segment bytes come from rather than a second one.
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

// HighestConfigID hands on the durable tier's answer: the largest ConfigID this
// channel already has a namespace for on the volume. A tier chain with no local
// disk under it answers zero, which is the literal truth rather than a default —
// a RAM-only node loses its bytes with the process, so a restart has no previous
// numbering to collide with.
//
// It reaches through m.durable rather than through a field of its own, for the
// reason NewMemory discovers m.durable in the first place: read-back, eviction
// and this are all statements about the one tier that keeps bytes across a
// process, and a second field would be one more thing a composition root can
// wire inconsistently.
//
// It is deliberately not part of api.SegmentStore. It is a question about how a
// store happens to be composed rather than about a segment, so internal/channel
// asks it through a one-method interface it declares itself — and a store with
// no answer needs no method at all rather than a stub returning a number it
// invented.
func (m *Memory) HighestConfigID(channel api.ChannelID) (api.ConfigID, error) {
	if m.durable == nil {
		return 0, nil
	}
	return m.durable.HighestConfigID(channel)
}

// CommittedPositions hands on the durable tier's answer: every grid position one
// of a Configuration's tracks already has in a committed pack on the volume. A
// tier chain with no local disk under it holds none, which is the literal truth
// HighestConfigID answers zero with — a RAM-only node loses its bytes with the
// process, so a restart inherits nothing to advertise.
//
// It reaches through m.durable and is deliberately not part of api.SegmentStore
// for HighestConfigID's reasons, stated there.
func (m *Memory) CommittedPositions(track api.TrackRef) ([]int64, error) {
	if m.durable == nil {
		return nil, nil
	}
	return m.durable.CommittedPositions(track)
}

// Yielded is Yield's answer per track (#2489).
type Yielded map[api.TrackRef]YieldedTrack

// YieldedTrack is one track's part of Yield's answer: the positions its ring
// gave up, and what it needs to say which positions the taker serves from the
// volume.
type YieldedTrack struct {
	// Dropped is each position the ring gave up, sorted.
	Dropped []int64
	// committed is every position the volume held at Yield, sorted; kept is
	// each of those the ring kept: alike, still growing, or missed on its read.
	committed, kept []int64
}

// FromVolume reports whether the taker serves position seg of ref as the
// volume holds it, the running node's cut, rather than as it cut it: the volume
// held seg at Yield and the ring did not keep it, whether it gave seg up or
// never held it. A position the volume lacks, one the ring kept, and every one
// above the volume's top are the taker's own (#2491's review, blocking 2).
func (y Yielded) FromVolume(ref api.TrackRef, seg int64) bool {
	track := y[ref]
	_, held := slices.BinarySearch(track.committed, seg)
	_, kept := slices.BinarySearch(track.kept, seg)
	return held && !kept
}

// Yield drops from the ring each completed position, at or below the newest one
// the durable tier has committed on its track, whose bytes are not the committed
// ones, and answers them per track. It is a taker's rule (c) on the read side
// (ADR-0017, #2489): Read answers from the ring first, so without it the taker
// would serve its own cut of a position the running node committed, where the
// volume holds that node's. A position whose bytes are the volume's, one still
// growing, one the volume does not hold, and every one above the newest
// committed keep their ring copy. A read of the volume that fails other than as
// a miss is answered before anything is dropped, so the ring is left as it was
// (#2491's review F5).
func (m *Memory) Yield() (Yielded, error) {
	if m.durable == nil {
		return nil, nil
	}
	m.mu.Lock()
	refs := make([]api.TrackRef, 0, len(m.tracks))
	for key := range m.tracks {
		refs = append(refs, api.TrackRef{Channel: key.channel, ConfigID: key.configID, Track: key.track})
	}
	m.mu.Unlock()

	type unlike struct {
		ref   api.TrackRef
		seg   int64
		found *segment
	}
	var drops []unlike
	var errs []error
	yielded := Yielded{}
	for _, ref := range refs {
		committed, err := m.durable.committedSwept(ref)
		if err != nil || len(committed) == 0 {
			errs = append(errs, err)
			continue
		}
		top := committed[len(committed)-1]
		m.mu.Lock()
		state, ok := m.tracks[keyOf(ref)]
		if !ok { // swept since the refs were listed (#2491's review F3)
			m.mu.Unlock()
			continue
		}
		below := map[int64]*segment{}
		for seg, found := range state.segments {
			if seg <= top {
				below[seg] = found
			}
		}
		m.mu.Unlock()
		track := YieldedTrack{committed: committed}
		for seg, found := range below {
			found.mu.Lock()
			ours, done := found.data, found.completed
			found.mu.Unlock()
			theirs, err := m.durable.Get(ref, seg)
			// A miss keeps the taker's copy, even of a position the volume
			// listed: a sweep at the window's tail removes packs between the
			// two reads (#2491's review r2 N1).
			if !done || errors.Is(err, ErrNotFound) || (err == nil && bytes.Equal(ours, theirs)) {
				track.kept = append(track.kept, seg)
				continue
			}
			if err != nil {
				errs = append(errs, err)
				continue
			}
			drops = append(drops, unlike{ref: ref, seg: seg, found: found})
		}
		slices.Sort(track.kept)
		yielded[ref] = track
	}
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}

	m.mu.Lock()
	for _, drop := range drops {
		if state, ok := m.tracks[keyOf(drop.ref)]; ok && state.segments[drop.seg] == drop.found {
			delete(state.segments, drop.seg)
		}
		track := yielded[drop.ref]
		track.Dropped = append(track.Dropped, drop.seg)
		yielded[drop.ref] = track
	}
	m.mu.Unlock()
	for _, track := range yielded {
		slices.Sort(track.Dropped)
	}
	return yielded, nil
}

// RecordConfiguration and ConfigurationRecord carry the resumption record
// (resumption.go) through to the tier that has a volume to keep it on, and reach
// through m.durable for HighestConfigID's reason: all three are statements about
// the one tier whose bytes outlive the process.
//
// A chain with no local disk under it writes nothing and finds nothing, and
// neither is a failure. A RAM-only node loses its media with the process, so
// there is no previous window to resume into and nothing a record could save —
// the same literal truth HighestConfigID answers zero with.
//
// The grid is kept here whatever the tier chain, because a RAM-only ring is
// partitioned on it too: it is the d this Configuration's namespaces are swept
// with, rather than the live snapshot's (#498).
func (m *Memory) RecordConfiguration(channel api.ChannelID, opened api.ConfigurationOpened) error {
	m.grids.record(channel, opened)
	if m.durable == nil {
		return nil
	}
	return m.durable.RecordConfiguration(channel, opened)
}

// ConfigurationRecord is the read half. The bool is "there is a record", which
// is a different answer from the error: see Spill.ConfigurationRecord for why a
// record this tier cannot decode is absent rather than broken.
func (m *Memory) ConfigurationRecord(channel api.ChannelID) (api.ConfigurationOpened, bool, error) {
	if m.durable == nil {
		return api.ConfigurationOpened{}, false, nil
	}
	return m.durable.ConfigurationRecord(channel)
}

// RecordProgramme keeps one Programme row on the durable tier's journal
// (Spill.RecordProgramme). A chain with no disk under it keeps none, which is
// no failure, for RecordConfiguration's reason.
func (m *Memory) RecordProgramme(channel api.ChannelID, entry api.ProgrammeEntry) error {
	if m.durable == nil {
		return nil
	}
	return m.durable.RecordProgramme(channel, entry)
}

// Programmes is the read half: the journal's rows still in the window, and
// none on a chain with no disk under it.
func (m *Memory) Programmes(channel api.ChannelID, floor time.Time) ([]api.ProgrammeEntry, error) {
	if m.durable == nil {
		return nil, nil
	}
	return m.durable.Programmes(channel, floor)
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
	// filler holds the positions MarkFiller has been told about and whose
	// segments have not opened yet — see filler.go, which owns both halves of
	// the mark and the argument for why the refusal it feeds sits where it
	// does.
	filler map[openKey]struct{}
	// unwritten is what this session's sweeps let go of that no pack holds,
	// until Unwritten hands it over (#2523).
	unwritten []Unwritten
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
	target, sweeps, err := s.segmentForWrite(track, seg)
	s.store.mu.Unlock()

	if unwritten := s.store.finishSweeps(sweeps); len(unwritten) > 0 {
		s.mu.Lock()
		s.unwritten = append(s.unwritten, unwritten...)
		s.mu.Unlock()
	}
	if err != nil {
		return err
	}
	return target.append(chunk)
}

// Unwritten hands over, once, the positions this session's sweeps let go of
// that no pack holds though the ring was answered "written" for them: the
// volume refused them (Decision 14), a pack's commit failed, or a takeover's
// Release could not write them (#2523). The ring served them until now, which
// is why they are handed over here and not at the refusal (D-2523-2). The
// session's writer logs them; this tier writes no timeline.
func (s *session) Unwritten() []Unwritten {
	s.mu.Lock()
	defer s.mu.Unlock()
	unwritten := s.unwritten
	s.unwritten = nil
	return unwritten
}

// finishSweeps does the work the sweeps returned, with no lock held: it
// releases the evicted segments' readers, unlinks the partitions that left the
// window, and forgets a released namespace in the durable tier and then in the
// reporter (#525, #579), in that order, so the reporter's is the last word. It
// returns the positions the ring let go of that no pack holds (#2523).
func (m *Memory) finishSweeps(sweeps []sweepResult) []Unwritten {
	var unwritten []Unwritten
	for _, swept := range sweeps {
		for _, victim := range swept.segments {
			victim.abandon()
		}
		if m.durable != nil && swept.ringFrom > 0 {
			unwritten = append(unwritten, m.durable.takeUnwritten(swept.ref, swept.ringFrom)...)
		}
		m.unlinkPartitions(swept.ref, swept.partitions)
		if m.durable != nil && swept.keepFrom > 0 {
			m.durable.ageKept(swept.ref, swept.keepFrom)
		}
		if !swept.released {
			continue
		}
		if m.durable != nil {
			m.durable.release(swept.ref)
		}
		if m.reporter != nil {
			m.reporter.Released(swept.ref)
		}
	}
	return unwritten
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

	if !owed || s.store.through == nil || target.generated() {
		// A generated position is written to the ring and to nothing below it
		// (AD-6): the archive holds real content only, and a read regenerates
		// this span from the Configuration rather than fetching it back
		// (ARC-2, ARC-3). See filler.go.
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
// this number rather than the packaged-through watermark for exactly that
// reason — a partition holding a segment still being written must not be
// dropped, and "opened" is the number that is never behind the segment in
// flight (Decision 9). The evicted segments are returned rather than abandoned
// here, because this call runs under s.store.mu and abandoning under the lock
// is not this package's discipline (see AppendChunk).
func (s *session) segmentForWrite(track api.TrackID, seg int64) (*segment, []sweepResult, error) {
	if err := s.checkLocked(); err != nil {
		return nil, nil, err
	}

	key := s.trackKey(track)
	state := s.store.namespace(key)
	if existing := state.segments[seg]; existing != nil {
		return existing, nil, nil
	}
	if state.started && seg <= state.highest {
		return nil, nil, fmt.Errorf("store: %s/%d/%s segment %d follows %d: %w",
			s.scope.Channel, s.scope.ConfigID, track, seg, state.highest, ErrOutOfOrder)
	}

	if !state.started {
		state.firstOpened = seg
	}
	opened := newSegment()
	opened.filler = s.claimFiller(track, seg)
	state.segments[seg] = opened
	state.highest = seg
	state.started = true

	s.mu.Lock()
	if s.open == nil {
		s.open = make(map[openKey]*segment)
	}
	s.open[openKey{track: track, seg: seg}] = opened
	s.mu.Unlock()

	if s.store.retention == nil {
		return opened, nil, nil
	}
	swept := sweepResult{ref: api.TrackRef{Channel: s.scope.Channel, ConfigID: s.scope.ConfigID, Track: track}}
	rolledFrom := state.observedPartition
	ret := s.store.grids.resolve(s.store.retention, s.scope.Channel, s.scope.ConfigID)
	if ret.evictable() {
		// Only a window the namespace ran with: a reapply installs the
		// snapshot without a removed channel before it stops it, so the
		// segment the stop completes opens under a zero Retention (#568).
		state.retention = ret
	}
	swept.segments, swept.partitions, swept.keepFrom, _ = s.store.sweepLocked(swept.ref, state, ret, seg, false)
	sweeps := []sweepResult{swept}
	if state.observedPartition != rolledFrom {
		sweeps[0].ringFrom = state.sweptTo * partitionSize(ret.SegmentDuration)
		// A roll of the live namespace is the clock every namespace this one's
		// Configuration took over from has lost (partition.go, #498).
		sweeps = append(sweeps, s.store.sweepStaleLocked(swept.ref, seg)...)
	}
	return opened, sweeps, nil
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
	// keepFrom is the live namespace's disk edge on a roll, zero otherwise: a
	// previous run's kept packs below it leave the volume (#2500).
	keepFrom int64
	// ringFrom is the ring's first position after a roll, zero otherwise: the
	// positions below it that no pack holds are marked missing (#2523).
	ringFrom int64
	// released reports that the namespace is gone from the ring, so once its
	// last partitions are unlinked the durable tier forgets it too (#525).
	released bool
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
	// filler is whether this position was generated rather than received. It is
	// set once, when the segment opens, and read once, when it completes — so
	// it needs no lock of its own and is stated here beside through, which is
	// the field it decides.
	filler bool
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

// generated reports whether this position carries slate rather than ingested
// media, which is what the durable tiers refuse (AD-6). It takes the segment's
// lock for the same reason every other reader of these fields does, rather than
// because the field can change under it.
func (s *segment) generated() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.filler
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

// ReadAt fills p from off, waiting for bytes that have not arrived yet. It
// returns io.EOF once the segment is complete and there is nothing more, which
// is what tells a chunked-transfer writer to stop. It is what makes a *segment
// the io.ReaderAt handed to a delivery path: the reader holds the segment
// rather than a snapshot of its bytes, so a reader opened at the first chunk
// follows the segment to completion (OUT-3).
func (s *segment) ReadAt(p []byte, off int64) (int, error) {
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
