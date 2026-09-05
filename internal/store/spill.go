package store

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// Spill is the second tier of ARC-1's chain: completed segments on local disk,
// one file per partition, evicted a whole partition at a time (ARC-2). It is
// what turns window from "how much RAM this node spends" into "how far back a
// viewer can seek" — the PRD's DVR window — while the operator still sizes
// nothing but window (Decision 11).
//
// The unit is a pack, not a segment, and that is the whole reason this tier can
// exist at all. ADR-0009 measured per-segment objects at ~325 creates/s on a
// full ladder, which is untenable against any object store and unpleasant
// against a filesystem; one pack per partition is two creates and two unlinks a
// minute per track at the d = 2s default. The pack boundary is not this file's
// to choose: it is partitionOf(seg, partitionSize(d)), the same arithmetic the
// RAM janitor evicts on (partition.go), read from the same live Retention
// lookup. Two tiers that derived their own boundaries would eventually disagree
// about which pack a segment is in, and the disagreement would show up as a
// segment that is in no pack at all.
//
// The footer is the commit record (Decision 13). Segment bytes are appended as
// they arrive and the index is held in memory, so a pack under construction is
// a file with no footer — indistinguishable, to a reader, from a segment that
// was never written. That is the correct reading rather than a convenient one: a
// pack that has not rolled holds only positions the hot tier still has (the ring
// keeps at least the current partition and the one before it, Decision 11), so
// nothing is lost by a reader treating it as absent, and a crash mid-pack leaves
// a file that needs no repair pass — only an unlink.
//
// What this tier does *not* do, deliberately: it does not fsync per segment
// (only per roll, twice — see commitLocked), it does not cache an index across
// requests, and NewSpill does not scan segdir. The first is the durability
// bargain a live packager wants; the second is measured work nobody has measured
// yet; the third is a split rather than an omission — the walk is here, in
// reclaim.go, and only ReclaimPreviousRuns runs it, from the composition root
// that knows which channels this node is holding (Decision 14).
//
// Which is also why a pack a *previous* process committed is readable by this
// one with nothing to restore: Get holds no cross-run index, it computes
// packPath and parses the footer off the volume on demand. Startup keeps those
// packs where they are and puts their bytes on this tier's books
// (ReclaimPreviousRuns), and from then on they are ordinary depth — served by
// Get, counted by the quota, unlinked when the window passes them.

// spillFileMode and spillDirMode are what a pack and its directories are
// created with. A pack is media a delivery process reads, not a secret, and it
// is written by one process — 0o644/0o755 rather than anything narrower, so an
// operator can ls and hexdump one without sudo.
const (
	spillFileMode os.FileMode = 0o644
	spillDirMode  os.FileMode = 0o755
)

// packMagic is "FLXPACK1" read as a little-endian uint64. It is checked before
// anything else in a footer is believed, which is what makes "a file with no
// footer" and "a file whose last 24 bytes happen to be segment media" the same
// answer: not committed.
const packMagic uint64 = 0x31_4b_43_41_50_58_4c_46

// packEntrySize and packFooterSize are fixed widths on purpose: a reader finds
// the footer by seeking backwards from the end of the file, and finds an entry
// by index arithmetic rather than by parsing forward through the media. A
// variable-width index would make a reader's cost a function of how many
// segments happen to precede the one it wants.
const (
	packEntrySize  = 24 // seg int64, offset int64, length int64
	packFooterSize = 24 // magic uint64, entries uint32, indexCRC uint32, indexOffset int64
)

// packSuffix is the pack file's extension. It is not ".mp4" or ".m4s": a pack
// is not a playable file and naming it as if it were invites someone to hand
// one to ffmpeg and file a bug.
const packSuffix = ".pack"

// ErrPackCorrupt reports a pack that committed — its footer is present and its
// magic matches — and then failed to read back. It is deliberately not
// ErrNotFound: an evicted segment and a broken disk want different operator
// responses, and folding the second into the first is how a failing filesystem
// gets read as a working eviction policy for a week (Decision 13).
var ErrPackCorrupt = errors.New("store: the pack committed but does not read back")

// SpillOptions are the disk tier's dependencies.
type SpillOptions struct {
	// Dir is the node's segdir: the root every pack path is built under. It is
	// created if it does not exist, because a node whose spill tier fails to
	// start for a missing directory has failed for no reason.
	Dir string

	// Quota is the ceiling, in bytes, on what this tier will hold across every
	// channel on the node. Zero or negative means unbounded, which is a real
	// operator choice on a dedicated volume. Reaching it refuses the pack
	// being written rather than evicting a resident one: eviction order is the
	// janitor's, derived from window, and a quota that evicted would be a
	// second retention policy competing with the first (Decision 14).
	Quota int64

	// Retention is the same per-channel lookup the RAM janitor reads, and it
	// is required rather than optional: it is where d comes from, and d is
	// what a pack boundary is drawn from. A defaulted d would let this tier
	// draw boundaries the janitor does not evict on, which is the one way the
	// two tiers can disagree about where a segment lives.
	Retention func(api.ChannelID) Retention

	// Reporter is the same narrow interface the janitor writes through
	// (partition.go, Decision 6). Nil means no reporting.
	Reporter Reporter
}

// Spill is the disk tier: the one WriteThrough the ring also reads segments
// back out of and evicts from, so wiring it as
// store.Options.WriteThrough gives the hot tier the read-back and eviction
// halves with nothing further to remember.
type Spill struct {
	dir       string
	quota     int64
	retention func(api.ChannelID) Retention
	reporter  Reporter

	// mu guards the write side only. A Get takes no lock at all: it opens the
	// pack file by name and reads it, so a viewer seeking an hour back cannot
	// stall the packager that is writing the live edge. What it can race with
	// is the roll or the unlink of the pack it is reading, and both of those
	// come out as answers a reader already has to handle — no footer yet, or
	// no file.
	mu sync.Mutex
	// open is the pack currently being appended to, one per namespace. A
	// namespace with no entry has not written since its last roll.
	open map[trackKey]*pack
	// resident is committed bytes per namespace, the SpillResident gauge. It
	// counts what this process wrote and has not unlinked, which is not the
	// same as what is on the volume: a previous run's packs this node kept at
	// startup are on the volume and against the quota, and deliberately not
	// here — see kept below, and reclaim.go's adoptLocked for why a sweep has
	// no honest trackKey to file them under.
	resident map[trackKey]int64
	// total is resident summed across namespaces, plus the bytes of every open
	// pack, plus the bytes of every pack kept from a previous run — because the
	// quota is about the volume, and an open pack and a pack this process
	// inherited occupy it exactly as much as one it committed itself does.
	total int64
	// contiguous is ContiguousFrom's cursor per namespace: the lowest partition
	// from which this tier holds every partition it was handed. It is raised by
	// the two things that punch a hole in that run — an unlink, and a pack that
	// rolled refused — and never lowered.
	contiguous map[trackKey]int64
	// kept is the previous run's committed packs this process took over at
	// startup (reclaim.go), keyed by the channel's segdir directory name —
	// pathComponent(channel), which is what packPath wrote and what
	// EvictPartition can recompute from a TrackRef. It is written once, by
	// ReclaimPreviousRuns before anything else touches this tier, and only
	// shrinks afterwards.
	//
	// It is keyed by channel rather than by track because a partition is a
	// channel-wide interval: gridFor derives K from the channel's Retention, so
	// every track of a channel shares the same boundaries and partition p covers
	// the same seconds on every one of them. That is what lets a kept pack under
	// a track this run never writes — a leg an operator dropped from the ladder
	// — still leave on the first eviction any other leg of that channel takes,
	// instead of pinning its bytes until the process dies.
	kept map[string][]keptPack
}

// pack is one partition's file while it is being written.
type pack struct {
	partition int64
	path      string
	// file is nil once the pack has been refused: the handle is closed and the
	// file unlinked at that moment, and the entry stays in the open map only to
	// remember that this partition is not to be attempted again.
	file *os.File
	// written is how many bytes of segment data are in the file, which is also
	// the offset the next segment starts at and, at roll time, where the index
	// begins.
	written int64
	index   []packEntry
	// refused makes a refusal stick for the rest of the partition, and it has
	// to: a quota fills partway through, and without this the next segment
	// would find no open pack, create the same path again with O_TRUNC, and
	// commit a pack holding the partition's *tail* — fifteen positions' worth
	// of index over four positions of media, all of it addressed as if the
	// missing ones had never existed. A refusal is a property of the partition,
	// not of the one segment that happened to hit the ceiling.
	refused bool
}

// packEntry is one segment's place in a pack.
type packEntry struct {
	seg    int64
	offset int64
	length int64
}

// NewSpill opens the disk tier. It creates Dir and nothing else: no scan, no
// cleanup of a previous run's packs (Decision 14).
func NewSpill(o SpillOptions) (*Spill, error) {
	if strings.TrimSpace(o.Dir) == "" {
		return nil, errors.New("store: a spill tier needs a directory")
	}
	if o.Retention == nil {
		return nil, errors.New("store: a spill tier needs a Retention lookup, because a pack boundary is drawn from d")
	}
	if err := os.MkdirAll(o.Dir, spillDirMode); err != nil {
		return nil, fmt.Errorf("store: creating the spill directory %s: %w", o.Dir, err)
	}
	return &Spill{
		dir:        o.Dir,
		quota:      o.Quota,
		retention:  o.Retention,
		reporter:   o.Reporter,
		open:       make(map[trackKey]*pack),
		resident:   make(map[trackKey]int64),
		contiguous: make(map[trackKey]int64),
		kept:       make(map[string][]keptPack),
	}, nil
}

// Put appends one completed segment to its partition's pack, rolling the
// previous pack first if this segment opens a new partition.
//
// It returns nil on every disk failure it can survive, which is the opposite of
// what a Put usually does and is the point: this is called from inside
// CompleteSegment, so an error here fails a segment completion, and a full or
// broken volume must not stop a channel packaging (Decision 14). The failure is
// not swallowed — it is reported as PackRefused, which is the series an
// operator alerts on — but the RAM ring keeps serving the window it can hold
// and the channel stays live.
//
// The one error it does return is a segment arriving for a partition that has
// already rolled, because that is not a disk failure: it means segment numbers
// reached this tier out of order, which the hot tier's own monotonicity fence
// (ErrOutOfOrder) is supposed to make impossible. Reporting it as a refusal
// would file a store invariant violation under "the disk is full".
func (s *Spill) Put(track api.TrackRef, seg int64, data []byte) error {
	k, spilling := s.gridFor(track.Channel)
	if !spilling {
		// No window and no d for this channel: the same "nothing to evict"
		// posture the janitor takes for an unconfigured channel. A tier that
		// guessed a boundary here would be guessing where the janitor will
		// evict, which is the disagreement this file exists to avoid.
		return nil
	}
	partition := partitionOf(seg, k)

	s.mu.Lock()
	defer s.mu.Unlock()

	key := keyOf(track)
	current := s.open[key]
	if current != nil && current.partition != partition {
		if partition < current.partition {
			return fmt.Errorf("store: %s/%d/%s segment %d belongs to partition %d, which has already rolled: %w",
				track.Channel, track.ConfigID, track.Track, seg, partition, ErrOutOfOrder)
		}
		s.commitLocked(track, key, current)
		current = nil
	}
	if current != nil && current.refused {
		// This partition is already lost; nothing is gained by refusing it
		// again, least of all a second entry in the counter.
		return nil
	}
	if current == nil {
		created, err := s.createLocked(track, partition)
		if err != nil {
			s.refuseLocked(track, key, &pack{partition: partition}, err)
			return nil
		}
		current = created
		s.open[key] = created
	}

	if s.quota > 0 && s.total+int64(len(data)) > s.quota {
		s.refuseLocked(track, key, current, fmt.Errorf("the %d-byte quota is full", s.quota))
		return nil
	}
	if _, err := current.file.Write(data); err != nil {
		s.refuseLocked(track, key, current, err)
		return nil
	}
	current.index = append(current.index, packEntry{seg: seg, offset: current.written, length: int64(len(data))})
	current.written += int64(len(data))
	s.total += int64(len(data))
	return nil
}

// Get reads one segment back out of its pack. A pack that is absent, or present
// with no committed footer, is a miss; a pack that committed and then does not
// read back is ErrPackCorrupt (Decision 13).
func (s *Spill) Get(track api.TrackRef, seg int64) ([]byte, error) {
	k, spilling := s.gridFor(track.Channel)
	if !spilling {
		return nil, s.missing(track, seg)
	}
	path := s.packPath(track, partitionOf(seg, k))

	file, err := os.Open(path) //nolint:gosec // the path is built from validated ids, not from a request
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, s.missing(track, seg)
		}
		return nil, fmt.Errorf("store: opening pack %s: %w", path, err)
	}
	defer file.Close() //nolint:errcheck // a read-only handle has nothing to report on close

	index, committed, err := readPackIndex(file)
	switch {
	case err != nil:
		return nil, fmt.Errorf("store: pack %s: %w", path, err)
	case !committed:
		// Still being written, or a crash left it half-done. Either way this
		// position is one the ring still holds or one that is genuinely gone.
		return nil, s.missing(track, seg)
	}

	for _, entry := range index {
		if entry.seg != seg {
			continue
		}
		data := make([]byte, entry.length)
		if _, readErr := file.ReadAt(data, entry.offset); readErr != nil {
			return nil, fmt.Errorf("store: pack %s: segment %d at [%d,+%d): %w: %w",
				path, seg, entry.offset, entry.length, readErr, ErrPackCorrupt)
		}
		return data, nil
	}
	return nil, s.missing(track, seg)
}

// EvictPartition unlinks one partition's pack — the disk half of ARC-2's whole
// unit, and the reason this tier's eviction cost does not scale with the number
// of segments in the window. Evicting a partition that was never written, or
// was already evicted, succeeds: the janitor is idempotent and a tier that has
// already dropped it agrees about the outcome (RemoveSegment takes the same
// posture).
func (s *Spill) EvictPartition(track api.TrackRef, partition int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	key := keyOf(track)
	// An unlink is the other thing that ends the tier's contiguous run, and it
	// is raised before the early returns below rather than after them: a
	// partition that was never on the volume is exactly as unretrievable as one
	// that has just left it, and the floor is a statement about what can be
	// served rather than about what was deleted.
	s.raiseContiguousLocked(key, partition+1)

	// The previous run's packs age out here and nowhere else, which is the half
	// that keeps startup's keep-what-is-committed rule from being a slow leak.
	// The janitor's cursors start at the first partition *this* process wrote
	// (partition.go's unlinkedTo), so it never names an older one, and a kept
	// pack would otherwise sit below every EvictPartition this tier is ever
	// asked for and hold its bytes against the quota until the process died.
	// The first ordinary eviction is the correct moment for them: it arrives
	// when diskKeepFrom passes the partition this run opened at, and everything
	// kept is at or below that, so a pack going here is a pack a whole window
	// older than the oldest one the policy is still keeping.
	s.dropKeptLocked(track.Channel, partition)

	// The janitor never evicts the partition being written — it sweeps well
	// below the current one — but if it ever did, closing the handle before
	// unlinking is the difference between freeing the bytes and leaking them
	// until the process exits.
	if current, isOpen := s.open[key]; isOpen && current.partition == partition {
		delete(s.open, key)
		s.discardFileLocked(current)
		s.report(track)
		return nil
	}

	path := s.packPath(track, partition)
	info, err := os.Stat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("store: measuring pack %s before evicting it: %w", path, err)
	}
	if removeErr := os.Remove(path); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
		return fmt.Errorf("store: evicting pack %s: %w", path, removeErr)
	}
	s.credit(key, -info.Size())
	s.report(track)
	return nil
}

// CommitOpenPacks writes the index and footer of every pack this tier still has
// open and reports how many it sealed. It is what a process calls on its way
// out, and it is the writer's half of the startup sweep's first rule.
//
// The rule reclaim.go states is that a pack with no commit footer is unlinked,
// because it is provably unreadable. That is true of the file and used to be
// read as true of the run: a footerless pack meant a crash. It did not. A pack
// rolls when a segment arrives for the *next* partition, so a process that stops
// deliberately leaves exactly one open pack per track — never rolled, never
// footered — and the next process's sweep, which can only see the file, cannot
// tell it from one a SIGKILL abandoned mid-write. It unlinks it, and a partition
// of spilled media per track goes with it on every rolling deploy, at the newest
// end of the window (#57). Only the writer knows it is exiting on purpose, so
// only the writer can say so, and the footer is the sentence it says it in.
//
// **A partition that is not full commits exactly as a full one does**, and that
// is a property of the format rather than a concession made here. The footer is
// {magic, entries, indexCRC, indexOffset} — a commit record over the entries
// that are present, with no expected count and no statement about the partition
// it covers — and Get answers a position the index does not list with the same
// ErrNotFound it answers a position that was never written with. So an early
// footer needs no second representation: this is commitLocked, the same call a
// partition roll makes, reached one segment earlier.
//
// **It is bounded, and by a context rather than by a count of packs**, because
// the hazard is one stalled fsync rather than many slow ones: commitLocked syncs
// twice and neither sync can be interrupted, so the only thing a drain can bound
// is how long it *waits*. The work therefore runs on its own goroutine and this
// returns when the deadline says so, leaving the volume to finish or not — a
// pack whose footer never lands is a pack the next sweep reclaims, which is
// where this started and is a cost paid in depth, never in a drain that will not
// end (Decision 14).
//
// **It must not be called while a channel is still writing.** A sealed pack is
// closed and out of the open map, so the next Put for that partition creates the
// path again with O_TRUNC and destroys what was just committed. The composition
// root calls this only after the channels have stopped, which is the one moment
// the statement it makes — nobody is going to write here again — is true.
func (s *Spill) CommitOpenPacks(ctx context.Context) (int, error) {
	var sealed atomic.Int64
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.mu.Lock()
		defer s.mu.Unlock()

		// The keys are taken first because commitLocked deletes from the map it
		// would otherwise be iterating, and refuseLocked puts one back.
		keys := make([]trackKey, 0, len(s.open))
		for key := range s.open {
			keys = append(keys, key)
		}
		for _, key := range keys {
			if ctx.Err() != nil {
				return
			}
			open := s.open[key]
			if open == nil {
				continue
			}
			track := api.TrackRef{Channel: key.channel, ConfigID: key.configID, Track: key.track}
			s.commitLocked(track, key, open)
			// A refused pack has no file to seal — commitLocked only admits the
			// hole — so counting it would report media kept that was already
			// gone before the signal arrived.
			if !open.refused {
				sealed.Add(1)
			}
		}
	}()

	select {
	case <-done:
		return int(sealed.Load()), nil
	case <-ctx.Done():
		return int(sealed.Load()), fmt.Errorf("store: sealing the open packs in %s: %w", s.dir, ctx.Err())
	}
}

// ContiguousFrom is the lowest partition this tier still holds every partition
// from — the disk half of the retention floor (see ContiguousFrom for
// why a floor rather than a lowest-held, and why a cursor rather than a scan).
//
// Unlike Get this takes s.mu, and the difference is worth stating because Get's
// lock-freedom is a documented property of this file. It is one map read per
// manifest request rather than per segment byte, so it cannot stall a delivery
// stream the way a locked Get could; what it can do is wait behind the packager
// writing the live edge, which is bounded by one pack append.
func (s *Spill) ContiguousFrom(track api.TrackRef) int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.contiguous[keyOf(track)]
}

// raiseContiguousLocked moves the cursor up and never down. Monotonic because
// the thing it describes is: a partition this tier has stopped being able to
// serve does not come back, and a floor that regressed would re-advertise
// positions a client has already been told are gone — the same argument the
// produced-through watermark makes for never regressing, at the other end of
// the window.
func (s *Spill) raiseContiguousLocked(key trackKey, partition int64) {
	if partition > s.contiguous[key] {
		s.contiguous[key] = partition
	}
}

// dropKeptLocked unlinks every pack this tier kept from a previous run for one
// channel at or below a partition, and takes their bytes back out of the quota.
//
// At or below, rather than exactly at, and across every track of the channel
// rather than the one being evicted: partition p is the same interval of
// seconds on every track of a channel (see the kept field), so one leg's
// eviction of p is the whole channel's statement that p has left the window. A
// kept pack that only its own track's janitor could reach would be pinned
// forever whenever the previous run wrote a leg this run does not.
//
// Only s.total moves. These bytes were never in s.resident — reclaim.go's
// adoptLocked says why the sweep has no trackKey to put them under — so
// subtracting them from a namespace's gauge would drive an honest number
// negative over bytes it never held.
func (s *Spill) dropKeptLocked(channel api.ChannelID, through int64) {
	name := pathComponent(string(channel))
	packs := s.kept[name]
	if len(packs) == 0 {
		return
	}

	remaining := packs[:0]
	for _, p := range packs {
		if p.partition > through {
			remaining = append(remaining, p)
			continue
		}
		// A pack that is already gone is still credited back: the bytes left
		// the volume either way, and an unlink this tier lost the race for is
		// not a reason to keep counting them.
		if err := os.Remove(p.path); err != nil && !errors.Is(err, os.ErrNotExist) {
			// The same posture EvictPartition takes for its own packs one level
			// down would be to return the error, but there is no caller for it
			// here: this is a side effect of evicting a different pack, and a
			// previous run's file that will not unlink must not fail the
			// eviction of this run's. It stays on the books so the next sweep
			// past this partition tries again.
			remaining = append(remaining, p)
			continue
		}
		s.creditTotalLocked(-p.bytes)
	}
	if len(remaining) == 0 {
		delete(s.kept, name)
		return
	}
	s.kept[name] = remaining
}

// forgetKeptLocked takes one kept pack off the books without unlinking it,
// because the caller is about to destroy its bytes by another route — O_TRUNC on
// the same path. It is a no-op for every path this tier did not keep, which is
// every path on a node that started on an empty volume.
func (s *Spill) forgetKeptLocked(channel api.ChannelID, path string) {
	name := pathComponent(string(channel))
	packs := s.kept[name]
	for i, p := range packs {
		if p.path != path {
			continue
		}
		s.creditTotalLocked(-p.bytes)
		packs = append(packs[:i], packs[i+1:]...)
		if len(packs) == 0 {
			delete(s.kept, name)
			return
		}
		s.kept[name] = packs
		return
	}
}

// creditTotalLocked moves the node total on its own, for the bytes that have no
// namespace to belong to. The clamp is credit's, for credit's reason: a total
// that went negative would make the quota generous exactly when the accounting
// had stopped being trustworthy.
func (s *Spill) creditTotalLocked(delta int64) {
	s.total += delta
	if s.total < 0 {
		s.total = 0
	}
}

// gridFor resolves the channel's partition size, and reports whether this tier
// should hold anything for the channel at all. It is the same evictable() gate
// the janitor uses rather than a looser "is d set" one: spilling for a channel
// whose ring never evicts would grow the volume with no reader and nothing to
// unlink it.
func (s *Spill) gridFor(channel api.ChannelID) (int64, bool) {
	ret := s.retention(channel)
	if !ret.evictable() {
		return 0, false
	}
	return partitionSize(ret.SegmentDuration), true
}

// createLocked opens a new pack file, creating its namespace directories. It
// truncates: a file already at this path is a previous run's pack under a
// namespace this run has reused, and appending this run's segments after it
// would produce a pack whose index disagrees with its bytes.
//
// Which means the truncate can land on a pack startup kept and counted — the
// partition that was open when the node was killed rolls into a committed one
// under the same path if the restart is quick enough — so the books are settled
// before the handle is opened. Without that, O_TRUNC would free the bytes on the
// volume while the quota went on counting them, which is the untracked-bytes
// defect run backwards: a ceiling that overstates until the process exits, and a
// node refusing packs over a volume that has room.
func (s *Spill) createLocked(track api.TrackRef, partition int64) (*pack, error) {
	path := s.packPath(track, partition)
	if err := os.MkdirAll(filepath.Dir(path), spillDirMode); err != nil {
		return nil, fmt.Errorf("creating %s: %w", filepath.Dir(path), err)
	}
	s.forgetKeptLocked(track.Channel, path)
	file, err := os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, spillFileMode) //nolint:gosec // see Get
	if err != nil {
		return nil, fmt.Errorf("creating %s: %w", path, err)
	}
	return &pack{partition: partition, path: path, file: file}, nil
}

// commitLocked writes the index and the footer and closes the pack, which is
// what makes every segment in it readable.
//
// It syncs twice, and the order is the property rather than the durability. The
// first sync puts the data and the index on the volume; only then is the footer
// written and synced. A crash between the two leaves a pack with no footer,
// which Get already reads as absent — whereas a footer that reached the volume
// ahead of the index it points at would be a pack that claims to be committed
// and is not, and that is the one failure Get cannot tell from corruption.
func (s *Spill) commitLocked(track api.TrackRef, key trackKey, p *pack) {
	delete(s.open, key)

	index := encodePackIndex(p.index)
	footer := encodePackFooter(len(p.index), crc32.Checksum(index, crc32.MakeTable(crc32.Castagnoli)), p.written)

	if p.refused {
		// Refused partway through: the file is already closed and unlinked and
		// the counter already ticked. What is left to do is admit the hole.
		//
		// The cursor is raised *here*, on the roll, and not in refuseLocked
		// where the refusal happened — which is not a detail, it is the whole
		// reason a refusal costs seekable depth and never liveness (Decision
		// 14). A pack is refused while its partition is the one being written,
		// so at that instant every position in it is in the hot tail and
		// perfectly retrievable; raising the floor then would withdraw
		// positions a client can fetch right now.
		//
		// From the roll onwards the floor Memory computes is the ring's own,
		// because min(sweptTo, this cursor) is sweptTo while the cursor is
		// above it — the hole is real but the ring is still covering it. It
		// re-opens downwards to the disk as packs accumulate above the hole,
		// and it never opens back down *through* it. Advertising the packs
		// below the hole for the one partition the ring still covers it would
		// be advertising a depth that is about to grow a crater in the middle,
		// which is a worse thing to tell a client than a depth that only
		// shrinks.
		s.raiseContiguousLocked(key, p.partition+1)
		return
	}

	if err := writeAndSync(p.file, index); err != nil {
		s.refuseLocked(track, key, p, err)
		return
	}
	if err := writeAndSync(p.file, footer); err != nil {
		s.refuseLocked(track, key, p, err)
		return
	}
	if err := p.file.Close(); err != nil {
		s.refuseLocked(track, key, p, err)
		return
	}

	size := p.written + int64(len(index)+len(footer))
	// The segment bytes were already counted as they were written; only the
	// index and the footer are new to the total here.
	s.total += int64(len(index) + len(footer))
	s.resident[key] += size
	if s.reporter != nil {
		s.reporter.PackWritten(track, p.partition, size)
		s.reporter.SpillResident(track, s.resident[key])
	}
}

// refuseLocked gives up on one partition's pack: the handle is closed, the
// partial file is unlinked, the bytes stop counting against the quota, and the
// pack stays in the open map marked refused so the rest of the partition is not
// attempted again.
//
// Every segment it held is still in the RAM ring — nothing spills a segment the
// ring has evicted — so what this costs is seekable depth once the hot tail
// passes those positions, and no bytes a client can ask for right now
// (Decision 14).
//
// The cause is not handed to the Reporter: the interface counts refusals per
// partition and a monitoring package has nowhere to put a sentence. It stays in
// the signature because a refusal with no cause in view is a call nobody can
// review, and because the day this tier logs, this is where it logs from.
func (s *Spill) refuseLocked(track api.TrackRef, key trackKey, p *pack, _ error) {
	s.discardFileLocked(p)
	p.refused = true
	s.open[key] = p
	if s.reporter != nil {
		s.reporter.PackRefused(track, p.partition)
	}
}

// discardFileLocked closes and unlinks a pack's file, and takes its bytes back
// out of the quota. It is idempotent on a pack whose file is already gone,
// which is what lets a refused pack be swept a second time by EvictPartition
// without a nil dereference.
func (s *Spill) discardFileLocked(p *pack) {
	if p.file == nil {
		return
	}
	s.total -= p.written
	_ = p.file.Close()
	_ = os.Remove(p.path)
	p.file = nil
	p.written = 0
	p.index = nil
}

// credit moves a namespace's resident total and the node total together, which
// is the only way the two can be read against each other and mean anything.
func (s *Spill) credit(key trackKey, delta int64) {
	s.resident[key] += delta
	s.total += delta
	if s.resident[key] < 0 {
		s.resident[key] = 0
	}
	if s.total < 0 {
		s.total = 0
	}
}

func (s *Spill) report(track api.TrackRef) {
	if s.reporter != nil {
		s.reporter.SpillResident(track, s.resident[keyOf(track)])
	}
}

// missing is the miss every absent-segment path answers with, phrased the way
// the hot tier phrases it so a caller comparing the two sees one sentence.
func (s *Spill) missing(track api.TrackRef, seg int64) error {
	return fmt.Errorf("store: %s/%d/%s segment %d is not in the spill tier: %w",
		track.Channel, track.ConfigID, track.Track, seg, ErrNotFound)
}

// packPath is segdir/{channel}/{configID}/{track}/{partition}.pack — the
// storage key OUT-8 asks the URL to mirror, one directory level per component
// of the TrackRef so an operator can du one channel or one Configuration
// without a glob.
//
// The two id components are sanitised rather than trusted. They are validated
// config, not request input, so this is not the boundary that stops a traversal
// — but it is the boundary that makes a traversal impossible to reach *through*
// this tier even if config validation ever loosens, and it costs one function.
func (s *Spill) packPath(track api.TrackRef, partition int64) string {
	return filepath.Join(
		s.dir,
		pathComponent(string(track.Channel)),
		fmt.Sprintf("%d", track.ConfigID),
		pathComponent(string(track.Track)),
		fmt.Sprintf("%d%s", partition, packSuffix),
	)
}

// pathComponent reduces one id to a single safe path element. Anything that is
// not an unreserved URL character becomes an underscore, which can collide —
// two channels named "a/b" and "a_b" would share a directory — so the id keeps
// its own characters wherever they are already safe, and the collision is
// bounded by config validation refusing ids that are not.
func pathComponent(id string) string {
	if id == "" {
		return "_"
	}
	cleaned := strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9',
			r == '-', r == '_', r == '.':
			return r
		default:
			return '_'
		}
	}, id)
	// "." and ".." are the two components that would mean something other than
	// a name to the filesystem, and both survive the map above untouched.
	if cleaned == "." || cleaned == ".." {
		return strings.ReplaceAll(cleaned, ".", "_")
	}
	return cleaned
}

// writeAndSync writes a whole buffer and puts it on the volume, which is two
// calls that are never useful apart in this file.
func writeAndSync(file *os.File, data []byte) error {
	if _, err := file.Write(data); err != nil {
		return err
	}
	return file.Sync()
}

// encodePackIndex lays the index out at packEntrySize bytes an entry, in the
// order the segments were written — which is grid order, because the hot tier
// refuses a segment number that regresses.
func encodePackIndex(entries []packEntry) []byte {
	out := make([]byte, len(entries)*packEntrySize)
	for i, entry := range entries {
		at := i * packEntrySize
		binary.LittleEndian.PutUint64(out[at:], uint64(entry.seg))
		binary.LittleEndian.PutUint64(out[at+8:], uint64(entry.offset))
		binary.LittleEndian.PutUint64(out[at+16:], uint64(entry.length))
	}
	return out
}

// encodePackFooter is the commit record: the magic a reader checks before it
// believes anything else, the entry count and CRC that let it validate the
// index it is about to read, and where that index begins.
func encodePackFooter(entries int, indexCRC uint32, indexOffset int64) []byte {
	out := make([]byte, packFooterSize)
	binary.LittleEndian.PutUint64(out, packMagic)
	binary.LittleEndian.PutUint32(out[8:], uint32(entries))
	binary.LittleEndian.PutUint32(out[12:], indexCRC)
	binary.LittleEndian.PutUint64(out[16:], uint64(indexOffset))
	return out
}

// readPackIndex reads a pack's index if the pack committed. The bool is "this
// pack committed", which is a different answer from the error: a pack with no
// footer is (nil, false, nil) — absent, not broken — while a pack whose footer
// is present and whose index does not match it is ErrPackCorrupt (Decision 13).
func readPackIndex(file *os.File) ([]packEntry, bool, error) {
	info, err := file.Stat()
	if err != nil {
		return nil, false, err
	}
	size := info.Size()
	if size < packFooterSize {
		return nil, false, nil
	}

	footer := make([]byte, packFooterSize)
	if _, err = file.ReadAt(footer, size-packFooterSize); err != nil {
		return nil, false, fmt.Errorf("reading the footer: %w: %w", err, ErrPackCorrupt)
	}
	if binary.LittleEndian.Uint64(footer) != packMagic {
		return nil, false, nil
	}

	entries := int64(binary.LittleEndian.Uint32(footer[8:]))
	indexCRC := binary.LittleEndian.Uint32(footer[12:])
	indexOffset := int64(binary.LittleEndian.Uint64(footer[16:]))

	// Past this point the footer is this file's own, so an arithmetic
	// disagreement is corruption rather than an uncommitted pack. The check is
	// exact — the file's length is fully determined by the three fields — which
	// is what makes a truncated *committed* pack detectable at all.
	if indexOffset < 0 || entries < 0 || indexOffset+entries*packEntrySize+packFooterSize != size {
		return nil, false, fmt.Errorf(
			"footer claims %d entries at offset %d in a %d-byte file: %w", entries, indexOffset, size, ErrPackCorrupt)
	}

	raw := make([]byte, entries*packEntrySize)
	if _, err = file.ReadAt(raw, indexOffset); err != nil {
		return nil, false, fmt.Errorf("reading %d index entries: %w: %w", entries, err, ErrPackCorrupt)
	}
	if got := crc32.Checksum(raw, crc32.MakeTable(crc32.Castagnoli)); got != indexCRC {
		return nil, false, fmt.Errorf("index checksum is %08x, the footer says %08x: %w", got, indexCRC, ErrPackCorrupt)
	}

	index := make([]packEntry, entries)
	for i := range index {
		at := int64(i) * packEntrySize
		index[i] = packEntry{
			seg:    int64(binary.LittleEndian.Uint64(raw[at:])),
			offset: int64(binary.LittleEndian.Uint64(raw[at+8:])),
			length: int64(binary.LittleEndian.Uint64(raw[at+16:])),
		}
		if index[i].offset < 0 || index[i].length < 0 || index[i].offset+index[i].length > indexOffset {
			return nil, false, fmt.Errorf("index entry %d points at [%d,+%d) past the %d bytes of media: %w",
				i, index[i].offset, index[i].length, indexOffset, ErrPackCorrupt)
		}
	}
	return index, true, nil
}
