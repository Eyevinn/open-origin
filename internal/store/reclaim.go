package store

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// Startup's posture toward segdir, and why the tier supplies the mechanism
// while the composition root supplies the decision.
//
// A restart leaves the previous run's packs on the volume and nothing here
// looks at them. The janitor cannot: its cursors are per live namespace and
// start empty, so it only ever unlinks what this process wrote. The quota
// cannot: Spill.total starts at zero, so every byte a previous run left is a
// byte the ceiling does not know about. That second half is the sharp edge and
// it is not "wasted disk": the quota is the node's promise about the volume, and
// packs nobody counts make the promise false — a node restarted a few times can
// fill a volume while every signal, including segdirQuota's own accounting,
// reports it comfortably inside its ceiling. That is the defect b35d61f and
// 455d1f7 were written for, and it is the one this file must not reintroduce
// from the other side.
//
// **The first version of this file closed that hole by deleting everything, and
// deleting was the wrong half of the answer.** Its premise was that a pack is
// addressable only through the Configuration that wrote it, so a run that
// cannot resume one leaves media nothing can ever ask for. Measured against a
// running node, that premise is false for exactly the packs a crash leaves
// behind, and false in the direction that costs media:
// TestSIGKILLMidRollDiscardsFooterlessBytesAndKeepsCommittedPacks killed a node
// mid-roll, restarted it against the same segdir, and re-fetched a segment URI
// the committed pack held and the manifest had already advertised — and got a
// 404 over a log line reading `reclaimed a previous run's packs ... packs=4
// bytes=8326677 channels_kept_for_resume=0`. Spill.Get holds no cross-run index:
// it computes packPath, opens the file, and parses the footer and index off the
// volume on demand, so a committed pack written by a previous process is fully
// readable by this one. And because a restart whose stream is unchanged resumes
// the Configuration the volume's resumption record names (resumption.go; any
// other restart mints above every ConfigID the volume holds) and segment numbers
// are derived from wall clock, the previous run's packs sit at *the exact paths
// a resumed run addresses*, holding positions just below the new run's live
// edge — inside the time-shift window a client is being told it can seek into.
//
// So the rule is narrower than "delete what the log cannot vouch for", and it
// is three rules rather than one:
//
//   - a pack with **no commit footer** is recovered: every whole segment
//     behind its marker is kept, the torn tail after the last one is cut, and
//     the pack is committed and kept as the next rule keeps it (recoverPack,
//     #2261). One that holds no whole segment, a FLXPACK2 one among them, is
//     unlinked. Since #57 a draining process seals its own open packs
//     (Spill.CommitOpenPacks), so a footerless pack here is a run that did not
//     finish draining rather than the ordinary residue of a clean stop —
//     counted apart as Reclamation.Unfinished, and said out loud by the
//     composition root.
//   - a **committed** pack under a channel this node **still has configured** is
//     kept: left on the volume so its positions keep serving, and its bytes
//     credited to Spill.total so the ceiling stays true. It is then evicted by
//     the ordinary window policy — the janitor's EvictPartition, which spill.go
//     teaches to reach a kept pack — rather than by a guillotine at startup.
//   - a pack under a channel that is **no longer configured** is deleted
//     whatever its footer says. An operator who removed a channel from the file
//     has said its media is finished, and nothing will ever run to claim it.
//
// Resumability does not appear in that list any more, and its absence is the
// point rather than an omission. The first version conditioned the sweep on
// whether api.TimingLockAt could still project a Configuration for a channel
// (cmd/open-origin's channelsThatMayResume, now gone), because under a
// delete-everything rule that projection was the only thing standing between a
// restart and a resumed channel's DVR window. Keeping every committed pack of
// every configured channel is strictly the safer answer in the same future: a
// channel that resumes ConfigID 4 finds its ConfigID 4 packs where it left
// them, and a channel that starts again at 1 finds its ConfigID 1 packs. The
// projection had nothing left to decide, and a condition that decides nothing
// is a condition the next reader has to disprove.
//
// Decision 14 parked all of this on the tier's behalf and it was right to:
// startup's posture toward segdir is a node question, not a channel's. The tier
// serves one channel's configuration and the directory belongs to the node. So
// NewSpill still neither scans nor deletes, this is never called from inside the
// tier, and cmd/open-origin decides whether a node sweeps at all and which
// channels it is holding — while the walk itself lives here, beside packPath,
// because the shape it matches has to be the shape packPath writes and two
// copies of that shape in two packages is the one drift this file cannot
// survive.

// segDirMarker is the file that says "open-origin writes this directory, and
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
const segDirMarker = ".open-origin-segdir"

// stateDir is the dot-directory under segdir that holds the node's state rather
// than media, and timelineDatabase the timeline's file in it (HA-1, #2259; user,
// 2026-11-21). A dotfile for the marker's reason. A channel whose id is ".state"
// writes to the same directory, and no file clashes: its namespaces are decimal
// directories and its records are dotfiles, so the sweep walks the directory as
// the channel's and leaves the database's three files alone (isTimelineDatabase).
const (
	stateDir         = ".state"
	timelineDatabase = "timeline.db"
	handoffSocket    = "handoff.sock"
)

// TimelineDatabase is where the timeline's database lives under a segdir.
func TimelineDatabase(segdir string) string {
	return filepath.Join(segdir, stateDir, timelineDatabase)
}

// HandoffSocket is where a running node answers the process taking it over
// (ADR-0017, #2263; user, 2026-11-21), mode 0600, beside the timeline's database.
func HandoffSocket(segdir string) string {
	return filepath.Join(segdir, stateDir, handoffSocket)
}

// isTimelineDatabase reports whether one entry under stateDir is one of the
// database's files: the database, the -wal and -shm SQLite keeps beside it, the
// marker a failed write leaves, or a file set aside after one (internal/timeline).
func isTimelineDatabase(entry os.DirEntry) bool {
	return entry.Type().IsRegular() && strings.HasPrefix(entry.Name(), timelineDatabase)
}

// segDirMarkerText is written into the marker rather than leaving it empty,
// because the person who finds this file is an operator wondering what created
// it, and an empty file answers nothing. It states the layout, what survives a
// restart and what does not, so that the sentences an operator needs are in the
// directory itself and not only in this repository.
const segDirMarkerText = `open-origin spill directory (node.segdir).

Media below this file is written as {channel}/{configID}/{track}/{partition}.pack.

At startup open-origin keeps every pack that carries a commit footer and belongs to
a channel this node still has configured: those packs go on being served, their
bytes are counted against node.segdirQuota, and they leave later on the ordinary
live-window policy. A pack with no footer under such a channel is cut after its
last whole segment and committed, and kept the same way; one with no whole
segment is deleted, and so is any pack under a channel that is no longer in the
configuration.

Inside each channel directory, beside its {configID} namespaces, sits
.configuration: a hidden file holding the latest Configuration that channel
opened, so that a restart whose declaration still matches it carries on in the
namespace the previous run was writing instead of starting a new one. The same
startup sweep keeps that file under a channel this node still has configured and
deletes it with the rest of a channel that is no longer in the configuration.
Beside it, .programmes.jsonl holds, a JSON line each, the programmes the channel
recorded that are still in its window, so a restart lists them again; the sweep
treats it as it treats .configuration.

.state/timeline.db is the channels' timeline (their Configurations, Intervals,
filler spans and programmes), an SQLite database a restart reads back to carry
on where the previous run left off; SQLite keeps timeline.db-wal and
timeline.db-shm beside it. A database that stopped taking rows is set aside at
the next start as timeline.db.broken-<time>, kept for whoever looks into it. The
sweep never deletes any of them. Removing them while open-origin is stopped costs
the next start that history, which it then rebuilds from .configuration and the
packs.

A process that drains on SIGTERM or SIGINT writes the footers of the packs it
still had open, so a footerless pack under a configured channel means the
previous run did not finish draining: it was killed, it crashed, or this volume
refused the write. That is logged as a warning at the next start, with the
segments it kept and the bytes it dropped.

open-origin deletes only files matching that layout, and only in a directory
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

	// Kept and KeptBytes are the previous run's committed packs this sweep left
	// where they were, under a channel this node still has configured. They are
	// media, not debris: Spill.Get reads them back at the paths this run
	// addresses, and KeptBytes has been credited to the tier's quota total by
	// the time this is returned, so the ceiling counts them from the first
	// segment this run writes rather than from the first partition it rolls.
	Kept      int
	KeptBytes int64

	// Unfinished is the packs found with no commit footer under a channel this
	// node still has configured, and UnfinishedBytes their size as found — as
	// against the packs of a channel that has left the configuration, which say
	// nothing about how the previous run ended. Each was recovered, and is then
	// in Kept, or held no whole segment and is in Packs (#2261).
	//
	// It is counted apart because since #57 the two mean different things. A
	// draining process seals its open packs (Spill.CommitOpenPacks), so a
	// footerless pack is no longer the ordinary residue of a clean stop: it is
	// evidence that the previous run did not reach the end of its drain — a
	// SIGKILL, an OOM kill, a panic, or a volume that would not take a footer.
	// That is worth saying out loud, and it is worth saying *only* about these
	// packs; folded into Packs it would be said on every start that dropped a
	// removed channel's media, which is an operator doing exactly what they
	// meant to.
	Unfinished      int
	UnfinishedBytes int64

	// Recovered is the whole segments those packs kept, and Dropped the bytes
	// of them that were not kept: each torn tail, and every pack that kept
	// nothing.
	Recovered int
	Dropped   int64

	// Foreign is how many entries did not match the layout and were therefore
	// left strictly alone. A non-zero count is worth an operator's attention
	// in both directions: it is either something they put in segdir, or a
	// layout change that left this walk behind.
	Foreign int

	// Adopted reports that the directory carried no marker, so this run wrote
	// one and neither deleted nor counted anything at all. See
	// ReclaimPreviousRuns for what that costs.
	Adopted bool
}

// ReclaimPreviousRuns settles this tier's account with whatever a previous run
// of this node left on its volume, and does it before this tier has written a
// byte. Every committed pack of a configured channel is kept and counted, and so
// is every footer-less one once its whole segments are recovered and committed;
// a footer-less pack with none, and everything under a channel that is no longer
// configured, is unlinked.
//
// **It deletes, rather than refusing to start or warning and continuing**, and
// that is the load-bearing choice for the two categories above because deleting
// media is the destructive option. The argument is not "these bytes are
// probably stale". A pack with no footer and no whole segment behind a marker is
// provably unreadable — Get finds no magic and answers ErrNotFound, so no client
// can ever be served a byte of it (Decision 13) — and a pack under a channel that
// has left the configuration is
// provably unclaimable, because no session will ever open that namespace. The
// two alternatives both fail on something concrete: refusing to start turns a
// disk condition into lost liveness, which is the one trade Decision 14 forbids
// outright and which would also make a node unrestartable without a manual rm;
// warning and continuing leaves the quota understating the volume forever,
// which is the defect, not a mitigation of it.
//
// **It keeps, rather than deleting, the one category a client can still ask
// for**, and keeping is destructive in the other direction, so it is paid for
// twice over. The bytes are credited here — under the same lock, in the same
// call — because a kept pack that the quota did not count would be the
// untracked-bytes defect wearing this function's own name. And the packs are
// handed to the tier as evictable (Spill.adoptLocked), because a kept pack that
// no cursor ever reaches would pin its bytes until the process died, turning a
// startup guillotine into a slow one. Neither half is optional: keeping without
// counting understates the volume, and counting without evicting fills it.
//
// **What is in scope is what this node can prove it wrote**: a directory
// holding segDirMarker, entries whose shape is exactly what packPath produces,
// and regular files rather than symlinks at every level. Both halves are
// required — the shape alone would let a sweep loose in whatever directory an
// operator pointed segdir at, and an operator can point it at a shared volume.
// A directory with no marker is adopted rather than emptied: the marker is
// written, nothing is deleted and nothing is counted, and the next start
// reclaims. That costs one run's worth of orphans exactly once per volume — on
// the first start of a build that has this code, and on a volume open-origin has
// used before — and buys the guarantee that this function's first act on an
// unfamiliar directory is never a delete.
//
// **It must run before the tier writes**, and that is checked here rather than
// left to the call site's ordering, because a sweep that ran after a channel
// started would be deleting the media it is serving, and a second sweep would
// count the same kept bytes twice. The check is that this tier has neither
// written nor kept anything at all, which is a stronger statement than "no
// channel is live" and is the one this object can actually make.
//
// Failures are collected and returned joined; the Reclamation says what did
// happen. Nothing here returns an error a caller should stop for — a disk
// problem costs depth, never liveness — but the caller must be loud, because a
// silent failure is the quota-understates-forever case arriving by the road
// this function exists to close.
func (s *Spill) ReclaimPreviousRuns(configured []api.ChannelID) (Reclamation, error) {
	return s.ReclaimPreviousRunsKeeping(configured, nil)
}

// ReclaimPreviousRunsKeeping is ReclaimPreviousRuns with pending: configured
// channels whose d is still to come, an hls-pull channel before its first
// playlist read, which this sweep always precedes. A pending channel keeps its
// committed media, resumption record and programme journal whatever its
// window reads. That changes nothing for a config that loads: the loader
// refuses a window that is not positive, and the gate below reads the window
// alone, so such a channel is kept without being named. Kept from upstream so
// later syncs do not conflict (#2201).
func (s *Spill) ReclaimPreviousRunsKeeping(configured, pending []api.ChannelID) (Reclamation, error) {
	taker := s.holds()
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.total != 0 || len(s.open) != 0 || len(s.resident) != 0 || len(s.contiguous) != 0 ||
		len(s.kept) != 0 || len(s.keptGone) != 0 {
		return Reclamation{}, fmt.Errorf(
			"store: refusing to reclaim %s: this tier has already written to it, "+
				"so a sweep here would unlink media a channel is serving", s.dir)
	}

	marker := filepath.Join(s.dir, segDirMarker)
	_, err := os.Lstat(marker)
	switch {
	case err == nil:
	case errors.Is(err, os.ErrNotExist):
		return s.adoptUnmarkedLocked(marker)
	default:
		return Reclamation{}, fmt.Errorf("store: reading %s: %w", marker, err)
	}

	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return Reclamation{}, fmt.Errorf("store: reading %s: %w", s.dir, err)
	}

	// The channels whose committed media may stay, by the directory name
	// packPath wrote it under. Configured *and* windowed, rather than a looser
	// reading of "configured": a channel with no window is one this tier
	// declines to spill for and declines to read back, so keeping its packs
	// would keep bytes against the quota that Get answers ErrNotFound for and
	// that no janitor sweep will ever name. Deleting them is the same answer an
	// operator who removed the channel outright gets, for the same reason —
	// nothing will run to claim them.
	//
	// Not evictable(), which also asks for a d (#1660). An hls-pull channel on
	// hls-program-date-time may leave d to its source, and at startup its first
	// playlist read has not stated it yet (ADR-0015). Once the read does, the
	// channel spills, reads back and evicts like any other, at positions its
	// source's PDT puts exactly where the kept packs are. A read that never
	// comes leaves the packs to dropIdleKept, one window later (#661). A channel
	// the caller names pending keeps its media whatever its retention reads.
	live := make(map[string]api.ChannelID, len(configured))
	for _, id := range configured {
		if s.retention(id).Window <= 0 && !slices.Contains(pending, id) {
			continue
		}
		live[pathComponent(string(id))] = id
	}

	run := &sweep{booking: taker, live: live}
	for _, entry := range entries {
		if entry.Name() == segDirMarker || entry.Name() == segDirLock {
			continue
		}
		if !isLayoutDir(entry, channelLevel) {
			run.result.Foreign++
			continue
		}
		_, run.keepCommitted = live[entry.Name()]
		run.channel = entry.Name()
		child := filepath.Join(s.dir, entry.Name())
		if run.directory(child, configLevel) {
			run.removeDir(child)
		}
	}
	s.adoptLocked(run.kept)
	if taker {
		s.booked = run
		s.swept = map[string][]int64{}
		for track, positions := range run.positions {
			if positions != nil {
				slices.Sort(positions)
				s.swept[track] = positions
			}
		}
	}
	for name := range s.kept {
		s.keptOwner[name] = live[name]
	}
	if counter, counts := s.reporter.(RecoveryReporter); counts && run.result.Recovered > 0 {
		counter.SpillSegmentsRecovered(run.result.Recovered)
	}
	return run.result, errors.Join(run.failures...)
}

// reclaimBookedLocked makes the removals and recoveries a held sweep booked,
// in the order it booked them, once the tier releases (#2683). Nothing writes
// the volume between the sweep and the release (the running node sealed and
// holds), so each file is as the sweep found it; the lock the sweep took on a
// pack was let go with the sweep, and nothing else writes it now. What they
// did is kept on s.booked for Reclaimed.
func (s *Spill) reclaimBookedLocked() {
	run := s.booked
	if run == nil {
		return
	}
	booked := run.booked
	run.booked, run.kept, run.failures, run.result = nil, nil, nil, Reclamation{}
	for _, do := range booked {
		do()
	}
	s.adoptLocked(run.kept)
	for _, p := range run.kept {
		s.keptOwner[p.channel] = run.live[p.channel]
	}
	if counter, counts := s.reporter.(RecoveryReporter); counts && run.result.Recovered > 0 {
		counter.SpillSegmentsRecovered(run.result.Recovered)
	}
}

// Reclaimed hands over, once, what Release made of a held sweep's bookings
// (#2683): the Reclamation a sweep of a tier not held answers, of the removals
// and recoveries alone, and their failures. It answers nothing while the tier
// is held or when nothing was booked.
func (s *Spill) Reclaimed() (Reclamation, error) {
	if s.holds() {
		return Reclamation{}, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	run := s.booked
	s.booked = nil
	if run == nil {
		return Reclamation{}, nil
	}
	return run.result, errors.Join(run.failures...)
}

// RecoveryReporter is the one series the sweep feeds,
// open_origin_spill_segments_recovered_total (#2261), asked of the tier's Reporter
// rather than added to it: Reporter is per track and a sweep knows directory
// names, not TrackRefs, so the count is the node's.
type RecoveryReporter interface {
	SpillSegmentsRecovered(segments int)
}

// adoptLocked takes the previous run's committed packs onto this tier's books:
// their bytes count against the quota from now on, and EvictPartition can find
// them when the window moves past them.
//
// The bytes go to s.total and not to s.resident, and that split is the honest
// one rather than a shortcut. s.resident is the SpillResident gauge, keyed by
// trackKey — the channel, ConfigID and TrackID this process is serving — and it
// has always meant "what this process wrote and has not unlinked". A sweep
// knows none of those three: it has directory names, which packPath produced by
// running each id through pathComponent, and pathComponent is not injective.
// Reversing it to invent a trackKey would put a guessed identity into the one
// series an operator reads per track. s.total needs no identity — it is the
// volume — and the volume is what the quota is a promise about.
func (s *Spill) adoptLocked(packs []keptPack) {
	for _, p := range packs {
		s.kept[p.channel] = append(s.kept[p.channel], p)
		s.total += p.bytes
	}
}

// adoptUnmarkedLocked writes the marker into a directory that had none and
// reclaims nothing. Whatever is already there is counted as left alone, so a
// caller can tell the two adoptions apart: a fresh volume, which is silent, and
// a directory with content this node has just declined to touch, which is worth
// saying out loud once.
func (s *Spill) adoptUnmarkedLocked(marker string) (Reclamation, error) {
	out := Reclamation{Adopted: true}

	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return out, fmt.Errorf("store: reading %s: %w", s.dir, err)
	}
	// The lock HoldSegDir took before the sweep is this node's, not content.
	for _, entry := range entries {
		if entry.Name() != segDirLock {
			out.Foreign++
		}
	}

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
// has kept, what it has left, and what went wrong on the way. It exists so the
// walk below can be recursive without threading six return values through every
// level.
type sweep struct {
	result Reclamation
	// channel and keepCommitted are the current channel subtree's verdict, set
	// once per channel directory by the caller rather than recomputed at every
	// level: whether a pack may be claimed again is a fact about the channel,
	// and the walk below is about shape.
	channel       string
	keepCommitted bool
	// configID is the namespace directory the walk is inside, set as it
	// descends into one: a kept pack's partition is a number on its own
	// Configuration's grid and means nothing without it (#602).
	configID api.ConfigID

	kept     []keptPack
	failures []error
	// booking is that the tier is held: each removal and recovery is booked
	// in booked rather than made, for Release to make (act, #2683).
	booking bool
	booked  []func() bool
	// live is the configured channels by directory name, for the owners of
	// the packs a booked recovery keeps.
	live map[string]api.ChannelID
	// positions is each track directory's committed positions, from the
	// indexes this walk read; nil where a pack it left is one it did not read.
	positions map[string][]int64
}

// keptPack is one of the previous run's committed packs, as the tier will hold
// it until the window moves past it.
//
// channel is the segdir directory name rather than an api.ChannelID, and
// EvictPartition looks it up by running its own TrackRef through the same
// pathComponent. That keeps the identity on both sides derived from packPath —
// the one function that decides where a pack lives — instead of from a reverse
// mapping that pathComponent does not have.
type keptPack struct {
	channel   string
	configID  api.ConfigID
	path      string
	partition int64
	bytes     int64

	// unfinished is that the pack had no footer when the sweep found it and was
	// recovered: the one sign of a SIGKILL a restart with no surviving timeline
	// log has, per track (#2296). Recovery commits the pack, so the volume
	// cannot say it afterwards.
	unfinished bool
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
			partition, _, isPack := packFileName(entry)
			if !isPack {
				w.result.Foreign++
				emptied = false
				continue
			}
			if !w.pack(child, entry, partition) {
				emptied = false
			}
		case level == configLevel && isConfigurationRecord(entry):
			if !w.record(child) {
				emptied = false
			}
		case level == configLevel && isConfigurationRecordTemp(entry):
			if !w.abandonedRecord(child) {
				emptied = false
			}
		// The programme journal (programmes.go) is kept and dropped as the
		// record is, and a rewrite's abandoned temp is unlinked as a record's is.
		case level == configLevel && isProgrammeJournal(entry):
			if !w.record(child) {
				emptied = false
			}
		case level == configLevel && isProgrammeJournalTemp(entry):
			if !w.abandonedRecord(child) {
				emptied = false
			}
		// The timeline's database is the node's, never a channel's: kept
		// whatever the channel directory it shares is (#2259).
		case level == configLevel && w.channel == stateDir && isTimelineDatabase(entry):
			emptied = false
		// The hand-off socket is the running node's, or a stopped one's the
		// next start replaces (#2263).
		case level == configLevel && w.channel == stateDir && entry.Name() == handoffSocket &&
			entry.Type()&os.ModeSocket != 0:
			emptied = false
		case !isLayoutDir(entry, level):
			w.result.Foreign++
			emptied = false
		case !w.within(entry, level).directory(child, level+1):
			emptied = false
		default:
			if !w.removeDir(child) {
				emptied = false
			}
		}
	}
	return emptied
}

// within notes the namespace a walk is entering. isLayoutDir has already
// accepted a configLevel name as exactly what %d writes, so it parses.
func (w *sweep) within(entry os.DirEntry, level int) *sweep {
	if level == configLevel {
		id, _ := strconv.ParseUint(entry.Name(), 10, 64)
		w.configID = api.ConfigID(id)
	}
	return w
}

// sweepOpened runs between the sweep's open of a pack and its lock: nothing in
// production, the writer's unlink and re-create in the test that races them.
var sweepOpened = func(string) {}

// pack decides one pack's fate and reports whether the file is gone.
//
// The size is measured before anything else because it is the only moment it
// can be measured for a pack that is about to be unlinked: those bytes were
// never in Spill.resident, which is precisely why the quota did not know about
// them. It is the same number either way — freed, or credited.
func (w *sweep) pack(path string, entry os.DirEntry, partition int64) (gone bool) {
	var index []packEntry
	defer func() {
		if !gone {
			w.book(filepath.Dir(path), index)
		}
	}()
	info, err := entry.Info()
	if err != nil {
		// A pack that cannot be measured is neither removed nor kept.
		// Unlinking it anyway would report a reclamation of zero bytes over a
		// file whose state nobody could establish, and crediting it would put a
		// zero into the quota over bytes that are really on the volume. This
		// walk's whole posture is that it acts only on what it can see.
		w.fail(fmt.Errorf("store: measuring %s before reclaiming it: %w", path, err))
		return false
	}
	// A pack another process holds is one it is still writing (ADR-0017 rule (a),
	// #2262): neither recovered nor unlinked. The lock taken here is held
	// through what follows, so that process cannot start writing it meanwhile.
	// What follows acts by path, so the locked file must still be the one
	// there: a writer can unlink the pack between the open and the lock and
	// create the path again, locked, as a new file.
	if held, openErr := os.Open(path); openErr == nil { //nolint:gosec // the path came from ReadDir under segdir
		defer held.Close() //nolint:errcheck // a read-only handle has nothing to report on close
		sweepOpened(path)
		if errors.Is(lockFile(held, true), errHeld) {
			return false
		}
		locked, lockedErr := held.Stat()
		there, thereErr := os.Lstat(path)
		if lockedErr != nil || thereErr != nil || !os.SameFile(locked, there) {
			return false
		}
	}

	// Whether this pack is evidence of a run that never finished draining, or
	// merely media of a channel an operator removed. Only the first is a
	// statement about the previous process, and only a channel this node still
	// has configured can make it: under a removed channel every pack is unlinked
	// whatever its footer says, so a footerless one there says nothing.
	size := info.Size()
	if w.keepCommitted {
		read, committed, commitErr := packCommitted(path)
		if commitErr != nil {
			// The footer could not be read at all — not "there is no footer",
			// which readPackIndex reports without an error, but a volume that
			// would not answer. Leaving the file alone is the only answer that
			// cannot destroy media, and it is loud.
			w.fail(fmt.Errorf("store: reading the footer of %s before reclaiming it: %w", path, commitErr))
			return false
		}
		if committed {
			index = read
			w.keep(path, partition, size)
			return false
		}
		// Booked, it is still on the volume, and so is its directory: one it
		// then unlinks at Release leaves that directory empty, which reads as no
		// packs, and the next start's sweep removes it. A booked recovery runs
		// once the walk has moved on, so it keeps the pack under the channel and
		// Configuration it was found under (#2697 review B1).
		channel, configID := w.channel, w.configID
		return w.act(func() bool {
			w.channel, w.configID = channel, configID
			return w.recover(path, partition, size)
		}, false)
	}
	return w.act(func() bool { return w.unlink(path, size, false) }, true)
}

// recover commits a footerless pack's whole segments and keeps it, or unlinks
// a pack holding none, and reports whether the file is gone.
func (w *sweep) recover(path string, partition, size int64) bool {
	w.result.Unfinished++
	w.result.UnfinishedBytes += size
	segments, media, recovered, err := recoverPack(path)
	if err != nil {
		// The footer read's answer, for its reason: the file is left as it
		// is, and the failure is loud.
		w.fail(fmt.Errorf("store: recovering %s: %w", path, err))
		return false
	}
	if segments > 0 {
		w.result.Recovered += segments
		w.result.Dropped += size - media
		w.keep(path, partition, recovered)
		w.kept[len(w.kept)-1].unfinished = true
		return false
	}
	return w.unlink(path, size, true)
}

// unlink removes one pack the sweep does not keep and reports whether it is gone.
func (w *sweep) unlink(path string, size int64, unfinished bool) bool {
	if err := os.Remove(path); err != nil {
		w.fail(fmt.Errorf("store: reclaiming %s: %w", path, err))
		return false
	}
	w.result.Packs++
	w.result.Bytes += size
	if unfinished {
		w.result.Dropped += size
	}
	return true
}

// act runs one removal or recovery and reports whether its file is gone, or,
// on a held tier, books it for Release and reports booked (#2683, user
// 2026-12-10): the process the tier is held for may still serve the file, and
// a take-back finds it in place. A walk books in the order it would act, so a
// directory's removal comes after its files'.
func (w *sweep) act(do func() bool, booked bool) bool {
	if w.booking {
		w.booked = append(w.booked, do)
		return booked
	}
	return do()
}

// recoverPack commits a footerless pack's whole segments where it lies: the file
// is cut where the last one ends (recoverPackIndex), and the index, footer and
// mfra are written in commitLocked's two syncs, so a crash inside this leaves a
// footerless pack the next start recovers again. It reports the segments kept,
// the bytes of them and their markers, and the committed size; a pack with none
// is left as it was, for the caller to unlink.
func recoverPack(path string) (segments int, media, size int64, err error) {
	file, err := os.OpenFile(path, os.O_RDWR, 0) //nolint:gosec // the path came from ReadDir under segdir
	if err != nil {
		return 0, 0, 0, err
	}
	defer file.Close() //nolint:errcheck // closed explicitly on the path that wrote

	index, syncs, media, err := recoverPackIndex(file)
	if err != nil || len(index) == 0 {
		return 0, 0, 0, err
	}
	tail, commit := encodePackTail(index, media, syncs)
	if err = file.Truncate(media); err != nil {
		return 0, 0, 0, err
	}
	if _, err = file.Seek(media, io.SeekStart); err != nil {
		return 0, 0, 0, err
	}
	if err = writeAndSync(file, tail); err != nil {
		return 0, 0, 0, err
	}
	if err = writeAndSync(file, commit); err != nil {
		return 0, 0, 0, err
	}
	return len(index), media, media + int64(len(tail)+len(commit)), file.Close()
}

// keep records one committed pack the tier is taking over. The partition comes
// from the file name — packFileName read it on the way in, which is where
// packPath put it and the one reading of the name this file has — because a
// pack the tier could not place on the grid is one no cursor could ever evict.
func (w *sweep) keep(path string, partition, size int64) {
	w.kept = append(w.kept, keptPack{channel: w.channel, configID: w.configID, path: path, partition: partition,
		bytes: size})
	w.result.Kept++
	w.result.KeptBytes += size
}

// record decides the resumption record's fate, and reports whether the file is
// gone — which at the ConfigID level is what tells the caller whether the
// channel's own directory may be removed.
//
// It is the one entry at this level that is neither a namespace nor a stranger,
// so it is neither descended into nor counted Foreign: the tier wrote it, and an
// operator reading a non-zero Foreign is being sent to look at something they
// put there themselves.
//
// The two halves pull in opposite directions and both are load-bearing. Under a
// channel this node still has configured the record stays, because this sweep
// runs before any channel opens and it is the only thing a restart has to tell a
// resumption from a mint (resumption.go). Under a channel the operator removed
// it goes, with that channel's packs and for the same reason — nothing will ever
// run to claim it — and concretely because removeDir is os.Remove: a record left
// behind would hold its channel's directory on the volume for the life of the
// node and be counted at every start thereafter.
func (w *sweep) record(path string) bool {
	if w.keepCommitted {
		return false
	}
	return w.act(func() bool {
		if err := os.Remove(path); err != nil {
			w.fail(fmt.Errorf("store: reclaiming the resumption record %s: %w", path, err))
			return false
		}
		return true
	}, true)
}

// abandonedRecord unlinks the half-written side of a resumption record whose
// process died between the write and the rename, and reports whether the file is
// gone.
//
// Under any channel, configured or not, which is the one place this walk's
// "keep what a live channel may claim again" rule does not apply — because
// nothing can ever claim it. A temp is not the record: no reader looks at the
// name, no run comes back to finish it, and the rename that would have made it
// the record happened in a process that is gone. Leaving it costs exactly what
// sweep.record's own argument says a leftover file costs — a Foreign count at
// every start for ever, and a deconfigured channel's directory pinned on the
// volume because os.Remove refuses a directory holding one.
func (w *sweep) abandonedRecord(path string) bool {
	return w.act(func() bool {
		if err := os.Remove(path); err != nil {
			w.fail(fmt.Errorf("store: reclaiming the abandoned resumption record %s: %w", path, err))
			return false
		}
		return true
	}, true)
}

// removeDir drops a directory the sweep has just emptied. os.Remove and not
// RemoveAll, at every level: Remove refuses a directory that is not empty, so
// the "leave anything I did not write" rule is enforced by the system call
// rather than by this walk remembering to.
func (w *sweep) removeDir(path string) bool {
	return w.act(func() bool {
		if err := os.Remove(path); err != nil {
			w.fail(fmt.Errorf("store: reclaiming the empty directory %s: %w", path, err))
			return false
		}
		return true
	}, true)
}

// book adds what one pack left on the volume tells of its track: the positions
// of an index read whole, or that only the volume can say (a nil index).
func (w *sweep) book(track string, index []packEntry) {
	if w.positions == nil {
		w.positions = map[string][]int64{}
	}
	positions, known := w.positions[track]
	if index == nil || (known && positions == nil) {
		w.positions[track] = nil
		return
	}
	for _, held := range index {
		positions = append(positions, held.seg)
	}
	w.positions[track] = positions
}

func (w *sweep) fail(err error) {
	w.failures = append(w.failures, err)
}

// packCommitted reports whether one pack on the volume carries the commit
// record, using the same reader Get uses rather than a second footer parser —
// the sweep's answer and a client's answer about the same file must be the same
// answer, and two parsers is one place for them to differ.
//
// A footer whose magic is there and whose index does not check out reports
// *committed*, which is deliberate and is Decision 13 read the way it was
// written: once the magic is present the pack claimed to be complete, so this
// is a broken tier rather than an absent segment, and Get says so with
// ErrPackCorrupt. Unlinking it here would replace that sentence with a 404 and
// take the evidence with it — a failing volume reading as a working eviction
// policy, which is the exact confusion ErrPackCorrupt exists to prevent.
//
// The index is the pack's when it read whole, and nil for a corrupt one.
func packCommitted(path string) ([]packEntry, bool, error) {
	index, committed, err := readPackAt(path)
	switch {
	case errors.Is(err, ErrPackCorrupt):
		return nil, true, nil
	case err != nil:
		return nil, false, err
	}
	return index, committed, nil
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

// HighestConfigID is the largest ConfigID this channel has a directory for
// under segdir, or zero when it has none.
//
// It exists because the directory names are the only record of ADR-0004's
// numbering that outlives the process. internal/timeline's standalone log is
// in-process, so a restarted node projects an empty log, concludes the channel
// has never run, and mints ConfigID 1 again — over a segdir that already holds
// the previous run's packs under `1/`. If the declaration was edited across the
// restart, that one namespace then holds two formats: a player holding a
// pre-restart URL is served bytes, and they are the wrong bytes for that
// position. internal/channel's nextConfigID reads this and mints strictly above
// it, so the two runs never share a namespace.
//
// **Reading a ConfigID back out of a directory name is exact**, and that is
// worth saying here because adoptLocked warns a few lines above that
// "pathComponent is not injective". That warning is about channel and track
// ids, which are operator free text. A ConfigID is not: packPath writes it with
// %d and isLayoutDir accepts at this level only the names strconv.FormatInt
// produces, so name -> ConfigID -> name is the identity on every entry this
// answers for.
//
// **The floor is per channel**, never per node — another channel's numbering
// says nothing about this one's, which is the same reason the projection queries
// one channel's rows. The channel directory is found through pathComponent,
// which *is* the non-injective half, so two channels whose ids differ only in
// characters pathComponent folds would share a floor. config.Load refuses such a
// pair, and the direction it would fail in is the safe one: a shared floor mints
// too high, never too low.
//
// **It stays true after the packs age out.** EvictPartition and dropKeptLocked
// unlink pack files and never their directories, so `{channel}/{configID}/`
// survives an emptied window and goes on being read here. The sweep above is
// what eventually removes it, at the next start, once every pack under it is
// gone — and a namespace with no bytes left on the volume is exactly the one
// there is nothing to collide with, so the floor may forget it. That is the
// property the whole mechanism rests on: **the guard is as durable as the
// hazard, and no more.**
//
// A channel with no directory at all answers zero and no error: a fresh volume,
// which is every node that has never spilled for it. Any other read failure is
// returned rather than swallowed — a floor this tier could not establish is not
// a floor, and minting over an unreadable segdir is the collision this exists to
// close.
//
// It takes no lock, for Get's reason rather than by omission: s.dir is fixed at
// construction and the answer is a fact about the volume, not about this tier's
// books, so there is nothing here that s.mu protects.
func (s *Spill) HighestConfigID(channel api.ChannelID) (api.ConfigID, error) {
	dir := filepath.Join(s.dir, pathComponent(string(channel)))
	entries, err := os.ReadDir(dir)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return 0, nil
	case err != nil:
		return 0, fmt.Errorf("store: reading %s for the ConfigIDs it already holds: %w", dir, err)
	}

	var highest api.ConfigID
	for _, entry := range entries {
		// A name that is not a decimal integer is not this scheme's business,
		// and is left exactly as the sweep leaves a foreign entry.
		if !isLayoutDir(entry, configLevel) {
			continue
		}
		value, parseErr := strconv.ParseUint(entry.Name(), 10, 64)
		if parseErr != nil {
			// Unreachable behind isLayoutDir, which parses the same name, and
			// stated rather than ignored: a ConfigID above math.MaxInt64 is one
			// isLayoutDir rejects and this would otherwise silently floor at 0.
			continue
		}
		if api.ConfigID(value) > highest {
			highest = api.ConfigID(value)
		}
	}
	return highest, nil
}

// CommittedPositions is every grid position one namespace has committed on this
// volume, in ascending order: the union of the indexes of the packs under
// segdir/{channel}/{configID}/{track}, read off their footers and nothing else.
//
// It exists because a restart that resumes a namespace (#116) has the previous
// run's media under the live ConfigID and no way to say what is in it. #39
// rejected rebuilding the advertised window from disk on the grounds that a
// *depth* could not say "this much, but only for the positions the sweep
// found" — and that objection is about a number. A list of positions is exactly
// the statement the objection says cannot be made, and it is already on the
// volume: every committed pack carries its own index, so nothing is derived,
// estimated, or counted (#119).
//
// **Committed, and not merely present.** A pack with no footer is one no reader
// can address a position out of, which is Get's rule and the sweep's rule and is
// this one too — it contributes nothing rather than the positions its bytes
// happen to hold. That is what makes the answer exactly the set of positions
// this tier will serve.
//
// **Per track, addressed by the TrackRef the caller holds.** The directory name
// is pathComponent(track) and pathComponent is not injective, so a reader that
// walked the track level would be inventing TrackIDs (adoptLocked says the same
// about the sweep's own bytes). Running the caller's own id through the same
// packPath the writer used keeps the identity derived in the one direction it is
// exact.
//
// A namespace with no directory answers nothing and no error: that is every
// channel on a fresh volume. A pack that will not read is returned as an error
// rather than skipped — a position silently missing here is a window with a hole
// nobody can explain, and the caller's response is to seed nothing and say so,
// which costs one restart's depth (resumption.go's posture).
//
// It takes no lock, for HighestConfigID's reason: s.dir is fixed at
// construction and this is a fact about the volume rather than about this
// tier's books.
func (s *Spill) CommittedPositions(track api.TrackRef) ([]int64, error) {
	dir := s.trackDir(track)
	entries, err := os.ReadDir(dir)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return nil, nil
	case err != nil:
		return nil, fmt.Errorf("store: reading %s for the positions it holds: %w", dir, err)
	}

	var positions []int64
	for _, entry := range entries {
		if _, _, isPack := packFileName(entry); !isPack {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		index, committed, indexErr := readPackAt(path)
		if indexErr != nil {
			return nil, fmt.Errorf("store: reading the index of %s: %w", path, indexErr)
		}
		if !committed {
			continue
		}
		for _, held := range index {
			positions = append(positions, held.seg)
		}
	}
	slices.Sort(positions)
	return positions, nil
}

// committedSwept is CommittedPositions answered from a taker's sweep where it
// read every pack of the track it left, and from the volume elsewhere: from the
// sweep to Release a held tier writes and unlinks nothing, and the running node
// is sealed until its drainTimeout; an answer later than that is #2516 (#2514).
func (s *Spill) committedSwept(track api.TrackRef) ([]int64, error) {
	s.mu.Lock()
	positions, swept := s.swept[s.trackDir(track)]
	s.mu.Unlock()
	if swept {
		return slices.Clone(positions), nil
	}
	return s.CommittedPositions(track)
}

// Unfinished reports whether this start's sweep recovered a footerless pack of
// track: the previous run was killed while that track had a pack open, so it
// was building the position after the newest one the pack holds (#2296).
// Reclamation.Unfinished counts these packs for the node; this asks it of one
// track, from the kept books, which name a pack by the path packPath gave it.
func (s *Spill) Unfinished(track api.TrackRef) bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	dir := s.trackDir(track)
	for _, p := range s.kept[pathComponent(string(track.Channel))] {
		if p.unfinished && p.configID == track.ConfigID && filepath.Dir(p.path) == dir {
			return true
		}
	}
	return false
}

// Unfinished hands on the durable tier's answer; a chain with no local disk
// under it found no pack at all.
func (m *Memory) Unfinished(track api.TrackRef) bool {
	return m.durable != nil && m.durable.Unfinished(track)
}

// indexRead runs at each pack readPackAt opens: nothing in production, a count where a test
// holds a takeover to one read of each pack after the seal (#2514).
var indexRead = func(string) {}

// readPackAt opens one pack by path and reads its index, which is what
// CommittedPositions and packCommitted both want and neither should write a
// second open-defer-close for.
func readPackAt(path string) ([]packEntry, bool, error) {
	file, err := os.Open(path) //nolint:gosec // the path came from ReadDir under segdir, not from a request
	if err != nil {
		return nil, false, err
	}
	defer file.Close() //nolint:errcheck // a read-only handle has nothing to report on close
	indexRead(path)

	return readPackIndex(file)
}
