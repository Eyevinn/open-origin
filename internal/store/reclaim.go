package store

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// Reclaiming segdir at startup, and why the tier supplies the mechanism while
// the composition root supplies the decision.
//
// A restart leaves the previous run's packs on the volume and nothing unlinks
// them. The janitor cannot: its cursors are per live namespace and start empty,
// so it only ever unlinks what this process wrote. The quota cannot: Spill.total
// starts at zero, so every byte a previous run left is a byte the ceiling does
// not know about. That second half is the sharp edge and it is not "wasted
// disk": the quota is the node's promise about the volume, and orphaned packs
// make the promise false — a node restarted a few times can fill a volume while
// every signal, including segdirQuota's own accounting, reports it comfortably
// inside its ceiling.
//
// Decision 14 parked this on the tier's behalf and it was right to: startup's
// posture toward segdir is a node question, not a channel's. The tier serves one
// channel's configuration and the directory belongs to the node. So NewSpill
// still neither scans nor deletes, this is never called from inside the tier,
// and cmd/fluxpackr decides whether a node reclaims at all — while the walk
// itself lives here, beside packPath, because the shape it matches has to be the
// shape packPath writes and two copies of that shape in two packages is the one
// drift this file cannot survive.

// segDirMarker is the file that says "fluxpackr writes this directory, and
// deletes from it". It is the evidence, and requiring it is the whole of this
// sweep's safety: a path-shape match alone is weak — {a}/{1}/{b}/{2}.pack is a
// shape another program could plausibly produce — and deleting a tree this node
// did not create is the one failure with no recovery.
//
// A dotfile rather than a visible one, for the reason the layout itself exists:
// OUT-8 asks the storage key to mirror the URL, so `ls segdir` reading as a list
// of channel names is a property worth keeping. An operator looking for what
// owns the directory runs `ls -a`, and the marker's own text tells them the
// rest.
const segDirMarker = ".fluxpackr-segdir"

// segDirMarkerText is written into the marker rather than leaving it empty,
// because the person who finds this file is an operator wondering what created
// it, and an empty file answers nothing. It states the layout and the deletion
// so that the sentence an operator needs is in the directory itself and not only
// in this repository.
const segDirMarkerText = `fluxpackr spill directory (node.segdir).

Media below this file is written as {channel}/{configID}/{track}/{partition}.pack
and is deleted at startup once no configured channel can still claim it: a pack
is addressable only through the Configuration that wrote it, so a run that
cannot resume one leaves media nothing can ever ask for, against a quota that
does not count it.

fluxpackr deletes only files matching that layout, and only in a directory
holding this marker. Do not keep anything else here.
`

// Reclamation is what one sweep did, and it is returned even when the sweep
// also failed: a partial reclamation is the normal outcome of a volume with one
// unreadable corner, and a caller that got only an error would have to log "it
// failed" over a sweep that freed most of a window.
type Reclamation struct {
	// Packs and Bytes are what left the volume. Bytes is measured from the
	// files rather than accumulated from the tier's own counters on purpose —
	// the tier has no counters for these bytes, which is the defect.
	Packs int
	Bytes int64

	// Kept is how many channel directories were left alone because a channel
	// that may still resume a prior Configuration owns them. It is zero on
	// every node whose event log does not outlive the process, which today is
	// every node — see cmd/fluxpackr's channelsThatMayResume for why that is a
	// computed answer rather than a constant.
	Kept int

	// Foreign is how many entries did not match the layout and were therefore
	// left strictly alone. A non-zero count is worth an operator's attention
	// in both directions: it is either something they put in segdir, or a
	// layout change that left this walk behind.
	Foreign int

	// Adopted reports that the directory carried no marker, so this run wrote
	// one and deleted nothing at all. See ReclaimPreviousRuns for what that
	// costs.
	Adopted bool
}

// ReclaimPreviousRuns unlinks the packs on this tier's volume that no channel
// can claim any more, and does it before this tier has written a byte.
//
// **It deletes, rather than refusing to start or warning and continuing**, and
// that is the load-bearing choice here because deleting media is the
// destructive option. The argument is not "these bytes are probably stale". A
// pack is reachable only through the {channel, ConfigID, track} it was written
// under, and a ConfigID is projected from the channel's event log
// (internal/channel/generation.go) — so a run that cannot see a prior
// Configuration cannot mint the ConfigID that addresses an old pack, and the
// bytes are garbage with a proof rather than a cache entry with a guess. The
// two alternatives both fail on something concrete: refusing to start turns a
// disk condition into lost liveness, which is the one trade Decision 14 forbids
// outright and which would also make a node unrestartable without a manual rm;
// warning and continuing leaves the quota understating the volume forever,
// which is the defect, not a mitigation of it.
//
// **The proof is conditional, and the condition is the caller's to supply.**
// "Every run mints a new ConfigID" is *not* true of this codebase and assuming
// it would be the dangerous direction to be wrong in: nextConfigID reuses the
// prior ConfigID when the stream matches what the log already holds, and its
// own comment says reusing one across a restart "is the point, not an
// optimization" (ADR-0004: two runs separated by an outage are one
// Configuration). What makes today's packs provably dead is narrower and it is
// a property of the node rather than of the tier — the event log does not
// outlive the process, so the projection finds nothing and every channel starts
// again at ConfigID 1. resumable is where that reasoning enters: it lists the
// channels whose log *can* still produce a prior Configuration, and their trees
// are left untouched. On the day internal/timeline gains a durable backend the
// list stops being empty and this sweep narrows by itself, rather than
// silently deleting a resumed channel's DVR window.
//
// **What is in scope is what this node can prove it wrote**: a directory
// holding segDirMarker, entries whose shape is exactly what packPath produces,
// and regular files rather than symlinks at every level. Both halves are
// required — the shape alone would let a sweep loose in whatever directory an
// operator pointed segdir at, and an operator can point it at a shared volume.
// A directory with no marker is adopted rather than emptied: the marker is
// written, nothing is deleted, and the next start reclaims. That costs one
// run's worth of orphans exactly once per volume — on the first start of a
// build that has this code, and on a volume fluxpackr has used before — and
// buys the guarantee that this function's first act on an unfamiliar directory
// is never a delete.
//
// **It must run before the tier writes**, and that is checked here rather than
// left to the call site's ordering, because a sweep that ran after a channel
// started would be deleting the media it is serving. The check is that this
// tier has written nothing at all, which is a stronger statement than "no
// channel is live" and is the one this object can actually make.
//
// Failures are collected and returned joined; the Reclamation says what did
// happen. Nothing here returns an error a caller should stop for — a disk
// problem costs depth, never liveness — but the caller must be loud, because a
// silent failure is the quota-understates-forever case arriving by the road
// this function exists to close.
func (s *Spill) ReclaimPreviousRuns(resumable []api.ChannelID) (Reclamation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.total != 0 || len(s.open) != 0 || len(s.resident) != 0 || len(s.contiguous) != 0 {
		return Reclamation{}, fmt.Errorf(
			"store: refusing to reclaim %s: this tier has already written to it, "+
				"so a sweep here would unlink media a channel is serving", s.dir)
	}

	marker := filepath.Join(s.dir, segDirMarker)
	_, err := os.Lstat(marker)
	switch {
	case err == nil:
	case errors.Is(err, os.ErrNotExist):
		return s.adoptLocked(marker)
	default:
		return Reclamation{}, fmt.Errorf("store: reading %s: %w", marker, err)
	}

	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return Reclamation{}, fmt.Errorf("store: reading %s: %w", s.dir, err)
	}

	keep := make(map[string]struct{}, len(resumable))
	for _, id := range resumable {
		keep[pathComponent(string(id))] = struct{}{}
	}

	run := &sweep{}
	for _, entry := range entries {
		if entry.Name() == segDirMarker {
			continue
		}
		if !isLayoutDir(entry, channelLevel) {
			run.result.Foreign++
			continue
		}
		if _, resumes := keep[entry.Name()]; resumes {
			run.result.Kept++
			continue
		}
		child := filepath.Join(s.dir, entry.Name())
		if run.directory(child, configLevel) {
			run.removeDir(child)
		}
	}
	return run.result, errors.Join(run.failures...)
}

// adoptLocked writes the marker into a directory that had none and reclaims
// nothing. Whatever is already there is counted as left alone, so a caller can
// tell the two adoptions apart: a fresh volume, which is silent, and a
// directory with content this node has just declined to touch, which is worth
// saying out loud once.
func (s *Spill) adoptLocked(marker string) (Reclamation, error) {
	out := Reclamation{Adopted: true}

	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return out, fmt.Errorf("store: reading %s: %w", s.dir, err)
	}
	out.Foreign = len(entries)

	if err = os.WriteFile(marker, []byte(segDirMarkerText), spillFileMode); err != nil {
		return out, fmt.Errorf("store: claiming %s as a spill directory: %w", s.dir, err)
	}
	return out, nil
}

// The four levels of segdir/{channel}/{configID}/{track}/{partition}.pack, named
// for what a directory at that level *contains* — so channelLevel is segdir
// itself, whose children are channel directories.
const (
	channelLevel = iota
	configLevel
	trackLevel
	packLevel
)

// sweep is one ReclaimPreviousRuns in progress: what it has removed, what it
// has left, and what went wrong on the way. It exists so the walk below can be
// recursive without threading five return values through every level.
type sweep struct {
	result   Reclamation
	failures []error
}

// directory sweeps one directory of the layout and reports whether it is now
// empty — which is what tells the caller it may remove the directory itself.
//
// One recursive function with a level rather than three near-identical ones, and
// that is a deliberate reversal of this package's usual preference for two
// explicit functions over one generic one. The three levels are not three rules:
// they are one rule — a child either has exactly the shape packPath writes at
// this depth or it is left strictly alone — applied to three names. Three copies
// of it would be three places to drift from packPath, and drifting toward
// *matching more* is how this function deletes something it did not write.
func (w *sweep) directory(path string, level int) bool {
	entries, err := os.ReadDir(path)
	if err != nil {
		w.fail(fmt.Errorf("store: reading %s: %w", path, err))
		return false
	}

	emptied := true
	for _, entry := range entries {
		child := filepath.Join(path, entry.Name())
		switch {
		case level == packLevel:
			if !isPackFile(entry) {
				w.result.Foreign++
				emptied = false
				continue
			}
			if !w.removePack(child, entry) {
				emptied = false
			}
		case !isLayoutDir(entry, level):
			w.result.Foreign++
			emptied = false
		case !w.directory(child, level+1):
			emptied = false
		default:
			if !w.removeDir(child) {
				emptied = false
			}
		}
	}
	return emptied
}

// removePack unlinks one pack and counts what it freed. The size is measured
// before the unlink because it is the only moment it can be: these bytes were
// never in Spill.resident, which is precisely why the quota did not know about
// them.
func (w *sweep) removePack(path string, entry os.DirEntry) bool {
	info, err := entry.Info()
	if err != nil {
		// A pack that cannot be measured is not removed. Unlinking it anyway
		// would report a reclamation of zero bytes over a file whose state
		// nobody could establish, and this walk's whole posture is that it acts
		// only on what it can see.
		w.fail(fmt.Errorf("store: measuring %s before reclaiming it: %w", path, err))
		return false
	}
	if err = os.Remove(path); err != nil {
		w.fail(fmt.Errorf("store: reclaiming %s: %w", path, err))
		return false
	}
	w.result.Packs++
	w.result.Bytes += info.Size()
	return true
}

// removeDir drops a directory the sweep has just emptied. os.Remove and not
// RemoveAll, at every level: Remove refuses a directory that is not empty, so
// the "leave anything I did not write" rule is enforced by the system call
// rather than by this walk remembering to.
func (w *sweep) removeDir(path string) bool {
	if err := os.Remove(path); err != nil {
		w.fail(fmt.Errorf("store: reclaiming the empty directory %s: %w", path, err))
		return false
	}
	return true
}

func (w *sweep) fail(err error) {
	w.failures = append(w.failures, err)
}

// isLayoutDir reports whether one entry is a directory this tier could have
// created at this level.
//
// A symlink is not a directory here — os.ReadDir reports the link itself, not
// its target — and that is worth stating rather than inheriting: following one
// is how a sweep bounded to segdir deletes something outside it.
func isLayoutDir(entry os.DirEntry, level int) bool {
	if !entry.IsDir() {
		return false
	}
	name := entry.Name()
	if level == configLevel {
		// A ConfigID is written with %d, so anything else at this level is not
		// a namespace this tier addressed.
		return isDecimalName(name)
	}
	// A channel or a track directory: packPath writes pathComponent(id), so a
	// name that is not already its own pathComponent cannot be one this tier
	// produced.
	return name == pathComponent(name)
}

// isPackFile reports whether one entry is a pack this tier could have written:
// a regular file — not a symlink, not a device, not a directory ending in
// ".pack" — named for its partition.
//
// It deliberately does not require a committed footer. A pack with no footer is
// a crash mid-partition (Decision 13), which is exactly the debris this sweep
// exists to remove; requiring the commit record would leave behind the one file
// a crash reliably produces.
func isPackFile(entry os.DirEntry) bool {
	if !entry.Type().IsRegular() {
		return false
	}
	name := entry.Name()
	if !strings.HasSuffix(name, packSuffix) {
		return false
	}
	return isDecimalName(strings.TrimSuffix(name, packSuffix))
}

// isDecimalName reports whether a path element is exactly how this tier
// renders a non-negative integer. The round trip is the check: it rejects "01",
// "+1" and "-0", which parse but are not names anything here writes.
func isDecimalName(name string) bool {
	value, err := strconv.ParseInt(name, 10, 64)
	if err != nil || value < 0 {
		return false
	}
	return strconv.FormatInt(value, 10) == name
}
