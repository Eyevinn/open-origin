package store

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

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
// A committed pack is the segments, then the index and the footer inside one
// free box, then the mfra (mfra.go), so the whole file is a run of MP4 boxes
// and the mfra is the last of them. A reader finds the footer by the size field
// of the mfro, which ends the file.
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

// packMagic is "FLXPACK2" read as a little-endian uint64. It is checked before
// anything else in a footer is believed, which is what makes "a file with no
// footer" and "a file whose last 24 bytes happen to be segment media" the same
// answer: not committed.
//
// packMagicV1, "FLXPACK1", is the footer a pack committed with before packs
// carried an mfra: the same 24 bytes, last in the file, with the index right
// after the media. A node upgraded mid-window still reads those packs, and a
// distinct magic is what keeps a new pack whose mfra was cut short from reading
// as an old pack that committed.
const (
	packMagic   uint64 = 0x32_4b_43_41_50_58_4c_46
	packMagicV1 uint64 = 0x31_4b_43_41_50_58_4c_46
)

// packEntrySize and packFooterSize are fixed widths on purpose: a reader finds
// the footer by seeking backwards from the end of the file, and finds an entry
// by index arithmetic rather than by parsing forward through the media. A
// variable-width index would make a reader's cost a function of how many
// segments happen to precede the one it wants. packFreeHeaderSize is the free
// box's header, which precedes the index.
const (
	packEntrySize      = 24 // seg int64, offset int64, length int64
	packFooterSize     = 24 // magic uint64, entries uint32, indexCRC uint32, indexOffset int64
	packFreeHeaderSize = 8
)

// packSuffix is the pack file's extension. It is not ".mp4" or ".m4s": a pack
// is not a playable file and naming it as if it were invites someone to hand
// one to ffmpeg and file a bug.
const packSuffix = ".pack"

// A pack file is named `{partition}.pack`, and a partition that has been
// written by more than one run of this node holds `{partition}.1.pack`,
// `{partition}.2.pack` and so on beside it — one further name per further run.
//
// The second form exists for exactly one event: a node restarted into the
// partition it was killed in, resuming the namespace it left (#116). The
// previous run's pack for that partition is committed, kept by the sweep, and —
// since #119 — advertised, so this run may not reopen it. It writes beside it
// instead (createLocked), the two packs hold disjoint positions because a
// resumed run begins above the previous run's high, and a partition is every
// pack that holds it: Get reads them in turn and EvictPartition unlinks them
// together.
//
// The partition is still the leading component of every name, which is what
// keeps the sweep's own reading of the volume a matter of parsing a file name
// (packFileName) rather than of holding an index.

// ErrPackCorrupt reports a pack that committed — its footer is present and its
// magic matches — and then failed to read back. It is deliberately not
// ErrNotFound: an evicted segment and a broken disk want different operator
// responses, and folding the second into the first is how a failing filesystem
// gets read as a working eviction policy for a week (Decision 13).
var ErrPackCorrupt = errors.New("store: the pack committed but does not read back")

// packError is a read that failed inside one pack file, carrying the path so the
// one WARN Memory.Read writes for it can name the file on the volume (#570).
type packError struct {
	path string
	err  error
}

func (e *packError) Error() string { return fmt.Sprintf("store: pack %s: %v", e.path, e.err) }
func (e *packError) Unwrap() error { return e.err }

// dirError is a read of a track's directory that failed, carrying the directory
// so the one WARN Memory.Read writes for it names the directory and not a pack
// that may not exist. Its text is the wrapped error's, unchanged.
type dirError struct {
	dir string
	err error
}

func (e *dirError) Error() string { return e.err.Error() }
func (e *dirError) Unwrap() error { return e.err }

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
	// grids is each Configuration's own grid, which is where a namespace's K
	// comes from (partition.go, #498): the previous Configuration's packs were
	// cut on its d, so reading them back with the live one opens the wrong
	// pack. It has its own lock, so Get stays off mu.
	grids grids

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
	// tails is the index and footer every open pack will write when it
	// commits, which is on no volume yet and so not in total. Put asks the
	// quota about total and tails together, so a roll lands inside the quota
	// rather than past it by every open pack's index and footer (#666).
	tails int64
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
	// channel-wide interval *within one Configuration*: gridFor derives K from
	// a Configuration's d, so every track of it shares the same boundaries and
	// partition p covers the same seconds on every one of them. That is what
	// lets a kept pack under a track this run never writes — a leg an operator
	// dropped from the ladder — still leave on the first eviction any other leg
	// of that Configuration takes, instead of pinning its bytes until the
	// process dies.
	//
	// Across two Configurations it does not hold: partition numbers count from
	// the grids' shared origin, so at one instant a 10 s partition's number is
	// about twice a 20 s partition's. Each pack carries its ConfigID, and an
	// eviction drops it on one of three rules (dropKeptLocked):
	//
	//   - a pack of the evicting Configuration, by partition number, at or
	//     below the evicted partition;
	//   - a pack of another Configuration this run recorded a grid for, by
	//     instant, once the evicted partition ends at or after the end of the
	//     pack's own partition on its own grid;
	//   - a pack of a Configuration this run recorded no grid for, at the first
	//     eviction of the channel. A grid is recorded when this run opens a
	//     Configuration, and only the one the resumption record names can be
	//     opened again, at the channel's start, before anything is written. By
	//     the first eviction one of this run's own Configurations is in force,
	//     so an unrecorded one cannot be resumed now and nothing lists it.
	//
	// Compared by number across Configurations, a live Configuration with the
	// longer partition never reached the older one's packs. The third case was
	// the leak: a restart that minted a new d never opened the older
	// Configuration, nothing swept it, and its packs stayed counted against
	// the quota for the life of the process (#618). A channel that holds no
	// namespace in this run evicts nothing at all, so its packs leave on the
	// node clock instead, one window after it was first seen idle (dropIdleKept,
	// #661).
	kept map[string][]keptPack
	// keptGone is the Configuration-wide half of contiguous: the first
	// partition at or above which a previous run's packs of one Configuration
	// may still be on the volume. dropKeptLocked raises it as it unlinks.
	//
	// It exists because the two halves of an eviction have different scopes and
	// always did. EvictPartition raises contiguous for the one track it was
	// called for, while dropKeptLocked unlinks the kept packs of *every* track
	// of the Configuration at or below that partition — so a second leg's floor
	// went on reporting a depth reaching down into media that had just been
	// removed, until that leg's own janitor happened to run. That was invisible
	// while nothing advertised a resumed window and is a playlist listing bytes
	// the volume no longer has now that something does (#119).
	//
	// It is keyed by Configuration, not by channel, because its value is a
	// partition number and a number is only a position on its own grid: one
	// Configuration's floor read as another's collapsed the next
	// Configuration's window to the RAM tail after a segmentDuration change
	// (#602). Within one, the cost of its scope is one partition of
	// under-reported depth for a leg whose own pack for the partition is still
	// there, which is the direction a floor is allowed to be wrong in and lasts
	// until that leg's next roll.
	keptGone map[keptKey]int64
	// keptOwner is the configured channel each kept name was kept for, and
	// keptIdle is when the node clock first saw that channel holding kept packs
	// and no namespace of this run. Both serve dropIdleKept: a channel that
	// never opens a namespace never evicts, so nothing above reaches its kept
	// packs (#661).
	keptOwner map[string]api.ChannelID
	keptIdle  map[string]time.Time
}

// keptKey is one Configuration of one channel, the channel named the way kept
// names it.
type keptKey struct {
	channel  string
	configID api.ConfigID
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
	// syncs is the mfra's entries, in the order the segments were written.
	syncs []syncSample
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
		keptGone:   make(map[keptKey]int64),
		keptOwner:  make(map[string]api.ChannelID),
		keptIdle:   make(map[string]time.Time),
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
	k, spilling := s.gridFor(track)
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

	syncs := append(current.syncs, syncSamples(data, current.written)...)
	tail := packTail(len(current.index)+1, syncs) - packTail(len(current.index), current.syncs)
	if s.quota > 0 && s.total+s.tails+int64(len(data))+tail > s.quota {
		s.refuseLocked(track, key, current, fmt.Errorf("the %d-byte quota is full", s.quota))
		return nil
	}
	if _, err := current.file.Write(data); err != nil {
		s.refuseLocked(track, key, current, err)
		return nil
	}
	current.syncs = syncs
	current.index = append(current.index, packEntry{seg: seg, offset: current.written, length: int64(len(data))})
	current.written += int64(len(data))
	s.total += int64(len(data))
	s.tails += tail
	return nil
}

// packTail is what a pack of entries segments and syncs mfra entries commits
// with after its media: the free box holding the index and the footer, and the
// mfra.
func packTail(entries int, syncs []syncSample) int64 {
	if entries == 0 {
		return 0
	}
	return int64(packFreeHeaderSize+entries*packEntrySize+packFooterSize) + mfraSize(syncs)
}

// Get reads one segment back out of its pack. A pack that is absent, or present
// with no committed footer, is a miss; a pack that committed and then does not
// read back is ErrPackCorrupt (Decision 13).
func (s *Spill) Get(track api.TrackRef, seg int64) ([]byte, error) {
	k, spilling := s.gridFor(track)
	if grid, recorded := s.grids.lookup(track.Channel, track.ConfigID); !spilling && recorded {
		// A channel the live snapshot no longer declares still has its packs
		// until the ring releases them one window later (#568), and they were
		// cut on this Configuration's own d. Reading needs only K, not the
		// window that Put is gated on.
		k, spilling = partitionSize(gridDuration(grid)), true
	}
	if !spilling {
		return nil, s.missing(track, seg)
	}
	partition := partitionOf(seg, k)
	path := s.packPath(track, partition)

	data, found, err := segmentFromPack(path, seg)
	if found || err != nil {
		return data, err
	}

	// The partition's own name did not answer, so this is either a genuine miss
	// or a partition a resumed run wrote a second pack for (#119). The
	// directory is read only on that path, which keeps the cost of every
	// ordinary read exactly what it was — one open and one footer — and pays a
	// ReadDir of one track's directory, tens of entries wide, on a miss.
	beside, err := besidePacks(filepath.Dir(path), partition)
	if err != nil {
		return nil, err
	}
	for _, other := range beside {
		data, found, err = segmentFromPack(other, seg)
		if found || err != nil {
			return data, err
		}
	}
	return nil, s.missing(track, seg)
}

// segmentFromPack reads one position out of one pack file, and reports whether
// that pack held it. A pack that is absent, or present with no committed
// footer, or committed without this position in its index, is "not here" rather
// than an error: each is a position the caller should look for elsewhere or
// answer ErrNotFound for. A pack that committed and then does not read back is
// ErrPackCorrupt (Decision 13).
func segmentFromPack(path string, seg int64) ([]byte, bool, error) {
	file, err := os.Open(path) //nolint:gosec // the path is built from validated ids, not from a request
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, false, nil
		}
		// A name that does not even stat is not this pack's failure: a file's
		// own mode never stops a stat, its directory's search permission does
		// (#1190).
		if _, statErr := os.Lstat(path); statErr != nil {
			dir := filepath.Dir(path)
			return nil, false, &dirError{dir: dir, err: fmt.Errorf("store: searching %s for %s: %w", dir, filepath.Base(path), err)}
		}
		return nil, false, &packError{path: path, err: fmt.Errorf("opening: %w", err)}
	}
	defer file.Close() //nolint:errcheck // a read-only handle has nothing to report on close

	index, committed, err := readPackIndex(file)
	switch {
	case err != nil:
		return nil, false, &packError{path: path, err: err}
	case !committed:
		// Still being written, or a crash left it half-done. Either way this
		// position is one the ring still holds or one that is genuinely gone.
		return nil, false, nil
	}

	for _, entry := range index {
		if entry.seg != seg {
			continue
		}
		data := make([]byte, entry.length)
		if _, readErr := file.ReadAt(data, entry.offset); readErr != nil {
			return nil, false, &packError{path: path, err: fmt.Errorf("segment %d at [%d,+%d): %w: %w",
				seg, entry.offset, entry.length, readErr, ErrPackCorrupt)}
		}
		return data, true, nil
	}
	return nil, false, nil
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
	// when diskKeepFrom passes the partition this namespace opened at, and
	// every kept pack of the same Configuration is at or below that, so a pack
	// going here is a pack a whole window older than the oldest one the policy
	// is still keeping. Across Configurations the partition numbers say nothing
	// about each other, and dropKeptLocked places another Configuration's packs
	// by instant instead.
	s.dropKeptLocked(track, partition)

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

	// Every pack that holds the partition, not only the one at its own name: a
	// run that resumed into a partition a previous run had committed wrote a
	// second pack beside it (#119), and a partition leaves the window whole
	// (ARC-2). dropKeptLocked above has already taken the previous run's packs;
	// what is left here is this run's.
	path := s.packPath(track, partition)
	beside, err := besidePacks(filepath.Dir(path), partition)
	if err != nil {
		return err
	}
	for _, victim := range append([]string{path}, beside...) {
		if s.keptAtLocked(track.Channel, victim) {
			// Still on the kept books, which means dropKeptLocked could not
			// unlink it. Crediting it here as well would take its bytes off the
			// total twice; the next sweep past this partition tries again.
			continue
		}
		info, statErr := os.Stat(victim)
		if statErr != nil {
			if errors.Is(statErr, os.ErrNotExist) {
				continue
			}
			return fmt.Errorf("store: measuring pack %s before evicting it: %w", victim, statErr)
		}
		if removeErr := os.Remove(victim); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
			return fmt.Errorf("store: evicting pack %s: %w", victim, removeErr)
		}
		s.credit(key, -info.Size())
	}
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
// closed and out of the open map, so the next Put for that partition opens a
// pack beside it — the sealed one is committed, so createLocked steps past it
// (#119) and leaves it byte for byte — and that beside pack is left footerless,
// media the seal does not cover and the next start reclaims (#586). The
// composition root calls this only after the channels have stopped, which is
// the one moment the statement it makes — nobody is going to write here again
// — is true.
func (s *Spill) CommitOpenPacks(ctx context.Context) (int, error) {
	var sealed atomic.Int64
	done := make(chan struct{})
	// stopped is the context's error at the early return, read only after done
	// closes: a seal the deadline cut short must not answer nil whichever select
	// case reports it (#779).
	var stopped error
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
			if err := ctx.Err(); err != nil {
				stopped = err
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
		if stopped != nil {
			return int(sealed.Load()), fmt.Errorf("store: sealing the open packs in %s: %w", s.dir, stopped)
		}
		return int(sealed.Load()), nil
	case <-ctx.Done():
		return int(sealed.Load()), fmt.Errorf("store: sealing the open packs in %s: %w", s.dir, ctx.Err())
	}
}

// sealChannel commits every pack one channel still has open: CommitOpenPacks for
// one channel, at the moment the same statement is true of it alone. A channel a
// reapply removed has stopped, and its last pack never rolled — and when the
// segment the stop completed opened a new partition, that segment was never
// handed here at all (the live lookup no longer spills for the channel), so the
// pack of the partition before it is the open one, and its positions would be
// in no tier once the ring let them go (#568). Sealed, they read back until the
// window passes them.
//
// stillRemoved is asked under s.mu, and a channel it answers false for is left
// alone (#970). The caller read the removed set and let m.mu go before calling,
// so a writer may have re-opened the channel since and opened a pack of its
// own; sealing it would split its partition into two packs. Asked here, the
// answer cannot go stale before the seal: a writer's Put needs s.mu, and
// OpenWrite has taken the mark back before its writer can call one. Lock order
// is s.mu then m.mu; nothing takes s.mu under m.mu (finishSweeps).
func (s *Spill) sealChannel(channel api.ChannelID, stillRemoved func(api.ChannelID) bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !stillRemoved(channel) {
		return
	}
	var keys []trackKey
	for key := range s.open {
		if key.channel == channel {
			keys = append(keys, key)
		}
	}
	for _, key := range keys {
		if open := s.open[key]; open != nil {
			s.commitLocked(api.TrackRef{Channel: key.channel, ConfigID: key.configID, Track: key.track}, key, open)
		}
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
	// The higher of this track's own cursor and its Configuration's kept-pack
	// floor: a previous run's packs leave for every track at once (see
	// keptGone), so a track whose own janitor has not run since is not holding
	// what they held.
	return max(s.contiguous[keyOf(track)],
		s.keptGone[keptKey{channel: pathComponent(string(track.Channel)), configID: track.ConfigID}])
}

// release forgets a namespace the ring has released, once its last partitions
// are unlinked (#525): it holds no bytes and no ring namespace asks for its
// floor, so its two book entries would only stay for the life of the process.
func (s *Spill) release(track api.TrackRef) {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := keyOf(track)
	delete(s.resident, key)
	delete(s.contiguous, key)
}

// raiseContiguousLocked moves the cursor up and never down. Monotonic because
// the thing it describes is: a partition this tier has stopped being able to
// serve does not come back, and a floor that regressed would re-advertise
// positions a client has already been told are gone — the same argument the
// packaged-through watermark makes for never regressing, at the other end of
// the window.
func (s *Spill) raiseContiguousLocked(key trackKey, partition int64) {
	if partition > s.contiguous[key] {
		s.contiguous[key] = partition
	}
}

// dropKeptLocked unlinks every pack this tier kept from a previous run that
// one eviction has passed, and takes their bytes back out of the quota.
//
// Of the evicting Configuration, that is every kept pack at or below the
// partition, across every track rather than the one being evicted: partition p
// is the same interval of seconds on every track of a Configuration (see the
// kept field), so one leg's eviction of p is the whole Configuration's
// statement that p has left the window. A kept pack that only its own track's
// janitor could reach would be pinned forever whenever the previous run wrote a
// leg this run does not.
//
// Of another Configuration, a partition number says nothing, so the instants
// are compared: its pack goes once the evicted partition ends at or after the
// instant the pack's own partition does, on each one's own grid. A
// Configuration this run recorded no grid for cannot be resumed now (see the
// kept field), so nothing this run advertises lists it, and every pack of it
// goes: it is older than this run, and no eviction arrives sooner than a whole
// window after this run opened.
//
// Only s.total moves. These bytes were never in s.resident — reclaim.go's
// adoptLocked says why the sweep has no trackKey to put them under — so
// subtracting them from a namespace's gauge would drive an honest number
// negative over bytes it never held.
func (s *Spill) dropKeptLocked(track api.TrackRef, through int64) {
	name := pathComponent(string(track.Channel))
	if len(s.kept[name]) == 0 {
		return
	}

	// Before the unlinks rather than after them, and whether or not each one
	// succeeds: this says what this tier will no longer serve, and a pack whose
	// unlink failed is one whose bytes are leaving on the next sweep past this
	// partition. A floor that waited for the filesystem would advertise media
	// over a file the tier has already stopped standing behind.
	own := keptKey{channel: name, configID: track.ConfigID}
	s.keptGone[own] = max(s.keptGone[own], through+1)
	evicted, timed := s.partitionEnd(track.Channel, track.ConfigID, through)
	s.unlinkKeptLocked(name, func(p keptPack) bool {
		if p.configID != track.ConfigID {
			end, known := s.partitionEnd(track.Channel, p.configID, p.partition)
			return !known || (timed && !end.After(evicted))
		}
		return p.partition <= through
	})
}

// dropIdleKept unlinks the kept packs of every channel that holds no namespace
// in this run once one of its windows has passed on the node clock, counted
// from the first call that found it idle (#661).
//
// EvictPartition is the only other way out of the kept books, and only a
// namespace this run opened ever evicts. A configured channel whose encoder
// never came back, that the hub refused, or that a reapply removed before its
// input arrived never opens one, so its previous run's packs stayed against
// the quota until the next restart, refusing other channels' packs meanwhile.
// One window is enough: every kept pack is older than this process, so once a
// window has passed since a moment after it started, no window this run can
// advertise reaches one, a resumed Configuration's included. The window is the
// live snapshot's, which answers zero for a channel it no longer declares, and
// such a channel's packs go at once: nothing this run lists them.
//
// holds says whether a channel has a namespace in this run. A channel that has
// one is left to its own evictions, which dropKeptLocked already rides on.
func (s *Spill) dropIdleKept(now time.Time, holds func(api.ChannelID) bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for name := range s.kept {
		channel := s.keptOwner[name]
		if holds(channel) {
			delete(s.keptIdle, name)
			continue
		}
		since, seen := s.keptIdle[name]
		if !seen {
			since = now
			s.keptIdle[name] = now
		}
		if now.Sub(since) >= s.retention(channel).Window {
			s.unlinkKeptLocked(name, func(keptPack) bool { return true })
		}
	}
}

// unlinkKeptLocked unlinks the kept packs of one channel that passed says have
// left every window, and takes their bytes back out of the quota.
func (s *Spill) unlinkKeptLocked(name string, passed func(keptPack) bool) {
	packs := s.kept[name]
	remaining := packs[:0]
	for _, p := range packs {
		if !passed(p) {
			remaining = append(remaining, p)
			continue
		}
		other := keptKey{channel: name, configID: p.configID}
		s.keptGone[other] = max(s.keptGone[other], p.partition+1)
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
		delete(s.keptIdle, name)
		return
	}
	s.kept[name] = remaining
}

// partitionEnd is the instant one partition of a Configuration ends at, on that
// Configuration's own grid, and false when this run recorded no grid for it.
func (s *Spill) partitionEnd(channel api.ChannelID, configID api.ConfigID, partition int64) (time.Time, bool) {
	grid, known := s.grids.lookup(channel, configID)
	if !known {
		return time.Time{}, false
	}
	d := gridDuration(grid)
	return grid.AvailabilityStart.Add(time.Duration((partition+1)*partitionSize(d)) * d), true
}

// occupiedLocked reports whether one pack path holds a file this run must step
// past rather than truncate: either the startup sweep kept it, or the file
// itself carries a commit footer.
//
// The second half is what makes createLocked's "debris" true by construction
// rather than by this tier's bookkeeping, and the difference is a whole failure
// mode. A segdir with no marker is adopted and keeps nothing (reclaim.go's
// adoptUnmarkedLocked), while the two readers that decide what a resumed run
// advertises read the volume directly — CommittedPositions walks the track
// directory, and the resumption record is matched off `.configuration`. On such
// a volume the kept books are empty and the window is advertised anyway, so a
// kept-books-only check truncates the pack the manifest has just listed.
//
// A file that will not read at all is not occupied. The OpenFile below fails for
// whatever reason this read did and the partition is refused, which is an answer;
// stepping past an error that repeats at every name would be a loop under s.mu.
func (s *Spill) occupiedLocked(channel api.ChannelID, path string) bool {
	if s.keptAtLocked(channel, path) {
		return true
	}
	committed, err := packCommitted(path)
	return err == nil && committed
}

// keptAtLocked reports whether one path is a pack this tier took over from a
// previous run and has not yet unlinked. It is the one question the write side
// asks of the kept books: a path that answers yes is media this run must leave
// exactly where it is.
func (s *Spill) keptAtLocked(channel api.ChannelID, path string) bool {
	for _, p := range s.kept[pathComponent(string(channel))] {
		if p.path == path {
			return true
		}
	}
	return false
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

// gridFor resolves one namespace's partition size — its own Configuration's d,
// the one the janitor evicts it on (#498) — and reports whether this tier
// should hold anything for it at all. It is the same evictable() gate the
// janitor uses rather than a looser "is d set" one: spilling for a channel
// whose ring never evicts would grow the volume with no reader and nothing to
// unlink it.
func (s *Spill) gridFor(track api.TrackRef) (int64, bool) {
	ret := s.grids.resolve(s.retention, track.Channel, track.ConfigID)
	if !ret.evictable() {
		return 0, false
	}
	return partitionSize(ret.SegmentDuration), true
}

// createLocked opens a new pack file, creating its namespace directories. It
// truncates: a file already at this path is debris — a *footerless* pack, which
// is the only thing a previous run leaves that nothing can read — and appending
// this run's segments after it would produce a pack whose index disagrees with
// its bytes.
//
// **Except a pack that committed**, which is the one file on the volume that
// this run must not destroy. A node killed mid-partition and restarted into the
// same partition lands on exactly that path: the previous run's pack rolled into
// a committed one there, and since #119 the positions in it are advertised by
// both manifests rather than merely fetchable. Truncating would take listed
// media off the volume — measured at 5,220,398 bytes down to 1,613,607 in #116,
// accepted then and not accepted now. So this run writes *beside* it, at the
// next free name for the partition, and the committed pack is left byte for byte
// as the previous run wrote it.
//
// Which is also why nothing is taken off the kept books here any more. The
// truncate used to free bytes the quota went on counting unless they were
// credited back first; a path that is never truncated needs no such settling,
// and the kept pack leaves the books the one way it can now — unlinked by
// dropKeptLocked when the window passes it.
func (s *Spill) createLocked(track api.TrackRef, partition int64) (*pack, error) {
	path := s.packPath(track, partition)
	if err := os.MkdirAll(filepath.Dir(path), spillDirMode); err != nil {
		return nil, fmt.Errorf("creating %s: %w", filepath.Dir(path), err)
	}
	for beside := 1; s.occupiedLocked(track.Channel, path); beside++ {
		path = s.packPathBeside(track, partition, beside)
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, spillFileMode) //nolint:gosec // see Get
	if err != nil {
		return nil, fmt.Errorf("creating %s: %w", path, err)
	}
	return &pack{partition: partition, path: path, file: file}, nil
}

// commitLocked writes the index, the footer and the mfra and closes the pack,
// which is what makes every segment in it readable.
//
// It syncs twice, and the order is the property rather than the durability. The
// first sync puts the data and the index on the volume; only then are the
// footer and the mfra written and synced. A crash between the two leaves a pack
// with no footer, which Get already reads as absent — whereas a footer that
// reached the volume ahead of the index it points at would be a pack that
// claims to be committed and is not, and that is the one failure Get cannot
// tell from corruption. The mfra goes in the second write because its mfro is
// how a reader finds the footer: a pack is committed once its last byte is.
func (s *Spill) commitLocked(track api.TrackRef, key trackKey, p *pack) {
	delete(s.open, key)

	index, commit := encodePackTail(p.index, p.written, p.syncs)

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
	if err := writeAndSync(p.file, commit); err != nil {
		s.refuseLocked(track, key, p, err)
		return
	}
	if err := p.file.Close(); err != nil {
		s.refuseLocked(track, key, p, err)
		return
	}

	s.tails -= packTail(len(p.index), p.syncs)
	size := p.written + int64(len(index)+len(commit))
	// The segment bytes were already counted as they were written; only the
	// index, the footer and the mfra are new to the total here.
	s.total += int64(len(index) + len(commit))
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
	s.tails -= packTail(len(p.index), p.syncs)
	_ = p.file.Close()
	_ = os.Remove(p.path)
	p.file = nil
	p.written = 0
	p.index = nil
	p.syncs = nil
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
	return filepath.Join(s.trackDir(track), fmt.Sprintf("%d%s", partition, packSuffix))
}

// packPathBeside is the name of the beside-th further pack of one partition —
// `{partition}.{beside}.pack`, beside ≥ 1 — which only a run that resumed into a
// partition a previous run had already committed one for ever opens.
func (s *Spill) packPathBeside(track api.TrackRef, partition int64, beside int) string {
	return filepath.Join(s.trackDir(track), fmt.Sprintf("%d.%d%s", partition, beside, packSuffix))
}

// trackDir is the directory every pack of one {channel, configID, track} lives
// in.
func (s *Spill) trackDir(track api.TrackRef) string {
	return filepath.Join(
		s.dir,
		pathComponent(string(track.Channel)),
		fmt.Sprintf("%d", track.ConfigID),
		pathComponent(string(track.Track)),
	)
}

// besidePacks is every further pack of one partition in a track's directory,
// in name order. It is a directory read and is called only where one is
// affordable: a Get the partition's own name did not answer, and an eviction,
// which is already a sequence of unlinks.
//
// A missing directory is no packs and no error, which is every namespace on a
// fresh volume.
func besidePacks(dir string, partition int64) ([]string, error) {
	entries, err := os.ReadDir(dir)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return nil, nil
	case err != nil:
		return nil, &dirError{dir: dir, err: fmt.Errorf("store: reading %s for the packs of partition %d: %w", dir, partition, err)}
	}

	var beside []string
	for _, entry := range entries {
		held, numbered, ok := packFileName(entry)
		if !ok || !numbered || held != partition {
			continue
		}
		beside = append(beside, filepath.Join(dir, entry.Name()))
	}
	return beside, nil
}

// packFileName reads a directory entry as a pack file: the partition it holds,
// whether it is one of the further packs of that partition, and whether it is a
// pack this tier could have written at all.
//
// A pack is a regular file — not a symlink, not a device, not a directory
// ending in ".pack" — named `{partition}.pack` or `{partition}.{beside}.pack`
// with both components rendered exactly as this tier renders an integer.
//
// It deliberately does not require a committed footer, and that is a statement
// about *shape* rather than about fate: whether a pack is unlinked or kept is
// decided by the sweep, which reads the footer, and this function's job is only
// to say whether the file is one packPath could have produced. Folding the
// footer check in here would leave a crash's half-written pack — the one file a
// crash reliably produces — classified as a stranger, which means never
// unlinked and counted as Foreign on every start for the life of the volume.
func packFileName(entry os.DirEntry) (partition int64, numbered, ok bool) {
	if !entry.Type().IsRegular() {
		return 0, false, false
	}
	name := entry.Name()
	if !strings.HasSuffix(name, packSuffix) {
		return 0, false, false
	}
	held, beside, hasBeside := strings.Cut(strings.TrimSuffix(name, packSuffix), ".")
	if !isDecimalName(held) {
		return 0, false, false
	}
	if hasBeside && (!isDecimalName(beside) || beside == "0") {
		return 0, false, false
	}
	value, err := strconv.ParseInt(held, 10, 64)
	if err != nil {
		return 0, false, false
	}
	return value, hasBeside, true
}

// pathComponent reduces one id to a single safe path element. Anything that is
// not an unreserved URL character becomes an underscore, which can collide —
// two channels named "a/b" and "a_b" would share a directory — so the id keeps
// its own characters wherever they are already safe. Nothing refuses the ones
// that are not: the schema keys channels by any string
// (internal/config/schema/config.cue), so the collision is unbounded and is the
// operator's to avoid.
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

// encodePackTail is what commitLocked appends after a pack's media, as its two
// writes: the free box's header and the index, then the footer, which closes
// the free box, and the mfra.
func encodePackTail(entries []packEntry, media int64, syncs []syncSample) (index, commit []byte) {
	encoded := encodePackIndex(entries)
	index = make([]byte, packFreeHeaderSize, packFreeHeaderSize+len(encoded))
	binary.BigEndian.PutUint32(index, uint32(packFreeHeaderSize+len(encoded)+packFooterSize))
	copy(index[4:], "free")
	index = append(index, encoded...)

	crc := crc32.Checksum(encoded, crc32.MakeTable(crc32.Castagnoli))
	commit = append(encodePackFooter(len(entries), crc, media+packFreeHeaderSize), encodeMfra(syncs)...)
	return index, commit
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
//
// It reads both layouts. The last 24 bytes are either a FLXPACK1 footer, or the
// end of an mfra whose mfro, the final 16, gives the mfra's size and so where
// the FLXPACK2 footer before it begins.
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
	footerAt, free, mfra, magic := size-packFooterSize, int64(0), int64(0), packMagicV1
	mfro := footer[packFooterSize-mfroSize:]
	if binary.BigEndian.Uint32(mfro) == mfroSize && string(mfro[4:8]) == "mfro" {
		mfra = int64(binary.BigEndian.Uint32(mfro[12:]))
		footerAt, free, magic = size-mfra-packFooterSize, packFreeHeaderSize, packMagic
		if mfra < mfraHeaderSize+mfroSize || footerAt < 0 {
			return nil, false, nil
		}
		if _, err = file.ReadAt(footer, footerAt); err != nil {
			return nil, false, fmt.Errorf("reading the footer: %w: %w", err, ErrPackCorrupt)
		}
	}
	if binary.LittleEndian.Uint64(footer) != magic {
		return nil, false, nil
	}

	entries := int64(binary.LittleEndian.Uint32(footer[8:]))
	indexCRC := binary.LittleEndian.Uint32(footer[12:])
	indexOffset := int64(binary.LittleEndian.Uint64(footer[16:]))

	// Past this point the footer is this file's own, so an arithmetic
	// disagreement is corruption rather than an uncommitted pack. The check is
	// exact — the file's length is fully determined by the three fields and the
	// mfro — which is what makes a truncated *committed* pack detectable at all.
	if indexOffset < free || entries < 0 || indexOffset+entries*packEntrySize != footerAt {
		return nil, false, fmt.Errorf(
			"footer claims %d entries at offset %d in a %d-byte file: %w", entries, indexOffset, size, ErrPackCorrupt)
	}

	// The free box's header and the mfra's are read with the index, so a
	// committed pack that is not a run of boxes says so here rather than in
	// whichever reader of the mfra trips on it next.
	raw := make([]byte, free+entries*packEntrySize+packFooterSize+min(mfra, mfraHeaderSize))
	if _, err = file.ReadAt(raw, indexOffset-free); err != nil {
		return nil, false, fmt.Errorf("reading %d index entries: %w: %w", entries, err, ErrPackCorrupt)
	}
	if free > 0 {
		box := raw[len(raw)-mfraHeaderSize:]
		freeSize := free + entries*packEntrySize + packFooterSize
		if int64(binary.BigEndian.Uint32(raw)) != freeSize || string(raw[4:8]) != "free" ||
			int64(binary.BigEndian.Uint32(box)) != mfra || string(box[4:8]) != "mfra" {
			return nil, false, fmt.Errorf("the free box or the mfra around the footer is not the one committed: %w",
				ErrPackCorrupt)
		}
	}
	raw = raw[free : free+entries*packEntrySize]
	if got := crc32.Checksum(raw, crc32.MakeTable(crc32.Castagnoli)); got != indexCRC {
		return nil, false, fmt.Errorf("index checksum is %08x, the footer says %08x: %w", got, indexCRC, ErrPackCorrupt)
	}

	media := indexOffset - free
	index := make([]packEntry, entries)
	for i := range index {
		at := int64(i) * packEntrySize
		index[i] = packEntry{
			seg:    int64(binary.LittleEndian.Uint64(raw[at:])),
			offset: int64(binary.LittleEndian.Uint64(raw[at+8:])),
			length: int64(binary.LittleEndian.Uint64(raw[at+16:])),
		}
		if index[i].offset < 0 || index[i].length < 0 || index[i].offset+index[i].length > media {
			return nil, false, fmt.Errorf("index entry %d points at [%d,+%d) past the %d bytes of media: %w",
				i, index[i].offset, index[i].length, media, ErrPackCorrupt)
		}
	}
	return index, true, nil
}
