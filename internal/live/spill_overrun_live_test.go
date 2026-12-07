//go:build live

package live

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/timing"
)

// This file is #52's overrun path, and it is the lane the restart/drain
// verification (A10, A11) found nothing in the suite producing: a drain whose
// *channels* phase runs out of time. TestADrainThatOverrunsItsDeadlineSaysSo
// AndStillExitsZero holds the control listener open and overruns with
// phase=control; nothing has ever held the channels past the deadline, so the
// two things supervise.drain does on that branch were observed by hand and
// measured by nothing — it skips sealOpenPacks, because a channels phase that
// overran has not established that nobody is writing, and the next start then
// reads this run's open packs as a crash's and recovers them (#2261).
//
// What is pinned is what that costs and how it is listed, the paragraph the
// runbook's "Watching a drain" states under "size drainTimeout against that":
//
//   - (a) the overrun is a WARN naming phase=channels and the channel's own
//     error, and the process still exits 0 — a busy shutdown is not a crash;
//   - (b) `sealed this run's open spill packs` is not logged, and every pack
//     that was open at the signal is still footerless on the volume once the
//     process is gone;
//   - (c) the next start with the same declaration recovers their whole
//     segments and says so, and the resumed run lists that partition's
//     positions as media inside its window over the positions the previous run
//     committed; what the overrun cost is at most the one position it had
//     listed and not yet written, the highest, listed as EXT-X-GAP (#2261);
//   - (d) the position the overrun could not finish, the one every track was
//     writing at the signal, is a gap on every track, never served half-built;
//     every other gap lies between it and the restarted node's first anchored
//     position, which is stored and served (#2293, #2315, #2318).
//
// The deadline is 1 s against d = 2 s, and the value is arithmetic rather than
// taste: half a segment is long enough that the delivery phase, with nothing in
// flight, cannot be the one that spends it, and short of the boundary a channel
// asked to finish its position has to reach. The signal lands just after every
// track's packager has opened one position, off the packagers' own counters
// (everyTrackJustOpenedOnePosition) rather than off the playlist edge: a
// playlist lists a position only once its nominal end has passed, so its edge
// turning says nothing of whether each track has closed it yet, and the tracks
// close one boundary at different instants (#2574) — and then the channel's
// input is cut in the same breath, because the landing alone is not the whole
// of a segment of margin: publication and arrival are both lumpy, and one run
// measured the next boundary 339 ms after the turn, a drain finished inside
// the deadline, and a seal that ran. With no media
// arriving no boundary can, so the graceful wait rides on the deadline backstop
// (three segment durations, internal/channel) and the one-second deadline has
// nothing to race. It is also the runbook's own stated cause of
// phase=channels: a track whose input died during the drain. Unlike the
// graceful lane beside this one, nothing here has to beat the partition roll —
// a channel that receives nothing rolls nothing, so the pack open at the
// signal is the pack the deadline leaves behind.

// overrunDrainDeadline must match hack/live/spill-overrun.cue.tmpl's
// listeners.drainTimeout; the lane reads the running node's effective value
// back before it signals and fails if the two have drifted apart.
const overrunDrainDeadline = time.Second

// channelsOverrunLine is the WARN supervise.drain writes when the channels
// phase spent the deadline, with hub.Channel.stop's own error carried on it. It
// is matched whole so that an overrun attributed to another phase, or explained
// by another error, is not mistaken for this one — with three phases able to
// spend one deadline, the phase is what points an operator at the right setting.
const channelsOverrunLine = `msg="drain deadline expired" phase=channels ` +
	`error="hub: channel ladder did not finish draining: context deadline exceeded"`

// sealRanOnDrain is the phrase both of sealOpenPacks' lines carry — the sealed
// line the graceful lane requires, and the WARN it writes when the volume or
// the deadline refused it. Matching the phrase rather than either line asserts
// that the seal did not *run*, which is the guard in supervise.drain: a seal
// that ran and failed on an expired deadline leaves the same footerless packs
// a skipped one does, and only the log can tell the two apart.
const sealRanOnDrain = "this run's open spill packs"

func TestAChannelsPhaseOverrunSkipsTheSealAndTheNextRunKeepsThatPartition(t *testing.T) {
	t.Parallel()
	h := newHarness(t, "spill-overrun")
	h.expectsWarning("drain deadline expired",
		"a one-second deadline against a two-second grid is what this lane configures, and the overrun is the outcome it measures")
	h.expectsWarning("a previous run left spill packs with no commit footer",
		"the retiring run skipped its seal by design, so the restarted node finding footerless packs is the outcome this lane asserts")
	// The overrun abandons the position it was building and leaves the newest
	// Interval open, so the restarted node holds that position and lists it as
	// a gap (the user's decisions of 2026-11-23 on #2293 and of 2026-11-24 on
	// #2315, which extends it to this SIGTERM overrun; #2318; asserted as (d)
	// below). When the restart lands inside a held position, the returning
	// feed's units for it are dropped and counted on sink, once per restart
	// (the user's decision of 2026-11-23 on #2271): media for a position
	// already lost, not more of it. The count stays unbounded here because (d)
	// bounds the positions it is the media of. The retiring node's own sink
	// count for the units it abandoned (#2318) is not swept: the sweep scrapes
	// the node running at teardown.
	h.expectsDiscards("sink", "the restarted run rejoins the feed inside a position the overrun "+
		"could not finish, which is held and listed as a gap, so the feed's units there are dropped (#2271, #2293)")
	waitForLive(t, h, "v1080", "a-main")
	if configured := effectiveDrainTimeout(t, h); configured != overrunDrainDeadline {
		t.Fatalf("the node is running drainTimeout %s but this scenario asserts against %s; "+
			"hack/live/spill-overrun.cue.tmpl and overrunDrainDeadline have drifted apart",
			configured, overrunDrainDeadline)
	}

	// A committed pack below the one the channel is writing, before anything is
	// signalled. Without it (c) has no window to be inside: a run whose every
	// pack is reclaimed leaves the next one nothing to adopt, and a resumed run
	// with nothing on the volume begins at its own first position, where the
	// reclaimed positions are simply absent rather than listed as gaps. The wait
	// is one partition roll at most — K = 5 at d = 2 s, a ten-second span.
	h.WaitFor(3*livePartitionPositions*ladderSegmentDuration, "a committed v1080 pack on the volume",
		func() (bool, string, error) {
			facts, err := inspectPacks(h.tmp)
			if err != nil {
				return false, "", err
			}
			for _, fact := range facts {
				if fact.FooterValid && len(fact.Segments) > 0 && filepath.Base(filepath.Dir(fact.Path)) == "v1080" {
					return true, fmt.Sprintf("committed=%s segments=%v", fact.Path, fact.Segments), nil
				}
			}
			return false, fmt.Sprintf("packs=%+v", facts), nil
		})

	// The signal is aimed at the moment every track has just opened one
	// position, and the playlist and the volume are read there. If any track
	// moves on while they are read, the aim is taken again: a signal that lands
	// after a track closed the position the others are writing leaves a
	// different position unfinished on each, and (d) could not name one (#2574).
	// The partition is the open v1080 pack's own: the store appends a segment
	// when it completes and rolls on the first completion past a partition, so
	// the newest open pack holds the position before the one being written. A
	// playlist edge past that partition is the first position of a fresh one,
	// listed while it is written, with no pack to recover it from, and (c) would
	// count it as committed; that is another try two seconds on. So is a track
	// holding two open packs: the roll's commit of the older one is still in
	// flight (#2307), and it would land after the aim and read as a seal in (b).
	// The packs read here are the aim's snapshot, which (b) holds the volume to.
	var (
		partition                int64
		listedBefore             []Position
		playlistBefore, notAimed string
		open                     []string
		atSignal                 []packFact
		cutAt                    time.Time
		err                      error
	)
	aimDeadline := time.Now().Add(3 * livePartitionPositions * ladderSegmentDuration)
	for {
		if time.Now().After(aimDeadline) {
			t.Fatalf("no signal could be aimed inside one position every track was writing: %s", notAimed)
		}
		produced := everyTrackJustOpenedOnePosition(t, h, "v1080", "a-main")
		listedBefore, playlistBefore, err = mediaPositions(h, "v1080")
		if err != nil || len(listedBefore) == 0 {
			t.Fatalf("no media playlist at the signal: %v\n%s", err, playlistBefore)
		}
		if atSignal, err = inspectPacks(h.tmp); err != nil {
			t.Fatal(err)
		}
		open, partition = nil, -1
		openIn := map[string]int{}
		for _, fact := range atSignal {
			if !fact.Committed && fact.Size > 0 {
				open = append(open, fact.Path)
				openIn[filepath.Dir(fact.Path)]++
				if at, ok := packPartitionOf(fact.Path, "v1080"); ok && at > partition {
					partition = at
				}
			}
		}
		rolling := false
		for _, count := range openIn {
			rolling = rolling || count > 1
		}
		if listed := listedBefore[len(listedBefore)-1].Number; partition < 0 || rolling ||
			listed/livePartitionPositions > partition {
			notAimed = fmt.Sprintf("the playlist lists %d, the newest open v1080 pack is partition %d, and a "+
				"track holds more than one open pack (a roll still committing: %t): %+v",
				listed, partition, rolling, atSignal)
			t.Logf("re-aiming: %s", notAimed)
			continue
		}
		if moved := producedMovedFrom(h, produced); moved != "" {
			notAimed = moved
			t.Logf("re-aiming: %s", notAimed)
			continue
		}
		cutAt = time.Now()
		break
	}

	// The cut and the signal together, with nothing between them: see this
	// file's own comment on why the landing alone is not enough margin.
	h.cutLeg("hi")
	signalled := time.Now()
	h.stopNode(syscall.SIGTERM)
	elapsed := time.Since(signalled)
	retired := h.retired[len(h.retired)-1]
	log := processText(retired)

	// (a) The overrun, named, and a zero exit under it.
	if elapsed < overrunDrainDeadline {
		t.Fatalf("the node exited %s after SIGTERM, inside its %s deadline; the channel reached a "+
			"boundary with its input cut and nothing overran, so this scenario is not measuring the "+
			"overrun path\n%s", elapsed, overrunDrainDeadline, log)
	}
	if err := retired.exitStatus(); err != nil {
		t.Errorf("a drain whose channels phase overran exited %v, %s after the signal; the process did "+
			"what it was asked and a busy shutdown must not look like a crash to a supervisor (NFR-13, #52)\n%s",
			err, elapsed, log)
	}
	if !strings.Contains(log, channelsOverrunLine) {
		t.Errorf("the retiring process never logged %s; an overrun that does not name the channels "+
			"phase and the channel's own error sends an operator to lengthen a deadline that was not "+
			"the problem (#50, #52)\n%s", channelsOverrunLine, log)
	}
	if strings.Contains(log, "msg=drained") {
		t.Errorf("an overrunning drain also logged the finished outcome\n%s", log)
	}

	// (b) No seal, and the packs to prove it. The guard in supervise.drain — seal
	// only if the channels stopped — is asserted from both sides, because either
	// alone can pass for the wrong reason: a seal that ran and failed on the
	// spent deadline leaves the same footerless packs a skipped one does, and a
	// seal that ran with time left would footer packs a cancelled channel may
	// still have been writing and then read as a clean stop.
	if strings.Contains(log, sealRanOnDrain) {
		t.Errorf("the retiring process ran its seal after the channels phase overran (%q); sealOpenPacks "+
			"runs only when the channels stopped, because a channel the deadline cancelled has not "+
			"established that nobody is writing, and a seal under a writer destroys the pack it means to "+
			"keep (#52, #57)\n%s", sealRanOnDrain, log)
	}
	afterExit, err := inspectPacks(h.tmp)
	if err != nil {
		t.Fatal(err)
	}
	// Nor did anything complete after the aim, which is what lets (d) take its
	// name from the recovered pack. The store appends a segment only once it
	// completes, and the abandon an overrun ends in writes nothing to a pack, so
	// a pack that grew, or one that appeared, after the aim is a position the
	// retiring node concluded after it — the position the overrun could not
	// finish, served half-built (#2318) — in every run and on every track.
	sizeAtAim := make(map[string]int64, len(atSignal))
	for _, fact := range atSignal {
		sizeAtAim[fact.Path] = fact.Size
	}
	var sealed, gone, grown, appeared []string
	for _, path := range open {
		found := false
		for _, fact := range afterExit {
			if fact.Path != path {
				continue
			}
			found = true
			if fact.Committed {
				sealed = append(sealed, path)
			}
			if fact.Size != sizeAtAim[path] {
				grown = append(grown, fmt.Sprintf("%s %d->%d", path, sizeAtAim[path], fact.Size))
			}
		}
		if !found {
			gone = append(gone, path)
		}
	}
	for _, fact := range afterExit {
		if _, known := sizeAtAim[fact.Path]; !known {
			appeared = append(appeared, fact.Path)
		}
	}
	if len(sealed) > 0 || len(gone) > 0 || len(grown) > 0 || len(appeared) > 0 {
		dir := h.persistReport("overrun-touched-the-open-packs", map[string]any{
			"openAtSignal": open, "atAim": atSignal, "afterExit": afterExit, "sealed": sealed, "gone": gone,
			"grown": grown, "appeared": appeared, "drainLog": log,
		})
		t.Errorf("after a channels-phase overrun %d of %d open packs carry a footer (%v), %d are gone (%v), "+
			"%d grew after the aim (%v) and %d packs appeared after it (%v); an overrunning drain leaves its "+
			"open packs exactly as the cancellation found them, footerless, for the next start to reclaim, "+
			"and completes nothing after the aim, so the position it could not finish is never served "+
			"half-built (#52, #2318); evidence in %s",
			len(sealed), len(open), sealed, len(gone), gone, len(grown), grown, len(appeared), appeared, dir)
	}

	// (c) The next start, with the same declaration, and its input back — the
	// taps-then-node order newHarness itself brings a node up in.
	h.restoreLeg("hi")
	h.restartNode()
	waitForLive(t, h, "v1080", "a-main")
	startup := processText(h.node)
	if !strings.Contains(startup, "segments_recovered=") || strings.Contains(startup, "segments_recovered=0 ") {
		t.Errorf("the restarted node never said it recovered segments from the footerless packs above "+
			"(#2261)\n%s", startup)
	}
	if !strings.Contains(startup, unfinishedOnStart) {
		t.Errorf("the restarted node never warned that its predecessor did not finish draining; that "+
			"line is what tells an operator a footerless pack was left by a drain that ran out of time "+
			"rather than by routine (#57)\n%s", startup)
	}

	// The open pack held every position the previous run had completed in the
	// partition it was writing, and the position being written was cancelled
	// mid-write and written nowhere. The start recovers what the pack holds, off
	// its own index, and what the overrun lost is the rest of what it listed: at
	// most the highest. The playlist is waited for until the resumed run has
	// *served* media past the previous edge — the outage cell between the two
	// runs is listed as a gap, and a wait that stopped at it would read the
	// sweep's first draft of the window rather than the resumed run — and every
	// listed position answers.
	afterStart, err := inspectPacks(h.tmp)
	if err != nil {
		t.Fatal(err)
	}
	var recovered packFact
	for _, fact := range afterStart {
		if at, ok := packPartitionOf(fact.Path, "v1080"); ok && at == partition && slices.Contains(open, fact.Path) {
			recovered = fact
		}
	}
	lost, bounded := lostToTheKill(listedBefore, partition, recovered.Segments)
	if !recovered.FooterValid || len(recovered.Segments) == 0 || !bounded {
		t.Fatalf("the start left partition %d's open v1080 pack committed=%t with %v; of the positions the "+
			"previous run listed there it lost %v, and an overrun loses at most the highest (#2261)\n%+v",
			partition, recovered.FooterValid, recovered.Segments, lost, afterStart)
	}
	var reclaimed, committed []int64
	for _, position := range listedBefore {
		if slices.Contains(lost, position.Number) {
			reclaimed = append(reclaimed, position.Number)
		} else {
			committed = append(committed, position.Number)
		}
	}
	var listedAfter []Position
	var playlistAfter string
	var report AvailabilityReport
	h.WaitFor(3*ladderSegmentDuration+10*time.Second, "the resumed run serving a position past the previous run's live edge",
		func() (bool, string, error) {
			listed, body, listErr := mediaPositions(h, "v1080")
			if listErr != nil || len(listed) == 0 {
				return false, body, listErr
			}
			probe, probeErr := ProbeAvailability(t.Context(), h.public, listed)
			listedAfter, playlistAfter, report = listed, body, probe
			last := listed[len(listed)-1]
			return probeErr == nil && last.Number > listedBefore[len(listedBefore)-1].Number && !last.Gap && probe.Plain404 == 0 && len(probe.Unexpected) == 0,
				fmt.Sprintf("%v probe=%+v\n%s", positionNumbers(listed), probe, body), probeErr
		})
	requireCompleteAvailability(t, "post-overrun spill v1080", listedAfter, report, nil)

	after := make(map[int64]Position, len(listedAfter))
	for _, position := range listedAfter {
		after[position.Number] = position
	}

	// (d) The position the overrun could not finish is a gap, never served
	// half-built (the user's decisions of 2026-11-23 on #2293 and 2026-11-24 on
	// #2315; #2318). That position is the one every track was writing at the
	// signal, which the deadline cut mid-write. The aim above put every track
	// inside one position at the cut, and the retiring node's own bytes name it:
	// the position after the last one in the v1080 pack the start recovered.
	// The store appends a segment only once it completes, the aim read that
	// pack as the newest open one with no track moving after, and (b) holds
	// that no pack grew or appeared after the aim, so it ends with the position
	// before the one being written: a retiring node that concluded that
	// position short is red there, not green here. The name owes nothing to the
	// clock, whose anchor phase cannot tell the cut's position from the one
	// before (ADR-0002), nor to the restarted node under test. It is asserted
	// by identity, not by a count. The restart's own downtime costs the positions
	// between it and the restarted node's first anchored position as well, as a
	// clean restart's does, and how many there are depends on when the new node
	// joins against the next IDR. So (i) it is a gap on every track — a track
	// that lost the one before it, or kept it, fails here (#2574) — (ii) every
	// other gap lies strictly between it and that first anchored position, and
	// (iii) that position is stored and served, held with the rest of the
	// window by requireCompleteAvailability above.
	opened := recordsOfType(timelineRecords(t, h), "interval.opened")
	if len(opened) == 0 {
		t.Fatalf("the restarted node logged no interval.opened, so it anchored nowhere\n%s", startup)
	}
	anchor, _ := opened[0].Payload["anchor"].(map[string]any)
	anchoredAt, err := time.Parse(time.RFC3339Nano, fmt.Sprint(anchor["at"]))
	if err != nil {
		t.Fatalf("the restarted node's interval.opened carries no anchor instant (%v): %v", err, opened[0].Payload)
	}
	grid := ladderGrid()
	grid.AvailabilityStart = time.Unix(0, 0).UTC() // the ladder's grid is epoch-anchored
	firstAnchored := timing.SegmentAt(grid, anchoredAt)
	spans := missingSpans(h)
	stopped := slices.Max(recovered.Segments) + 1
	between := func(position int64) bool { return stopped < position && position < firstAnchored }
	var offTracks, strayMissing []string
	for _, track := range []string{"v1080", "a-main"} {
		stoppedMissing := false
		for _, span := range spans {
			if span.Track != track {
				continue
			}
			for position := span.From; position < span.To; position++ {
				switch {
				case position == stopped:
					stoppedMissing = true
				case !between(position):
					strayMissing = append(strayMissing, fmt.Sprintf("%s:%d", track, position))
				}
			}
		}
		if !stoppedMissing {
			offTracks = append(offTracks, track)
		}
	}
	var strayGaps []int64
	for _, position := range listedAfter {
		if position.Gap && position.Number != stopped && !between(position.Number) {
			strayGaps = append(strayGaps, position.Number)
		}
	}
	stoppedAt, stoppedListed := after[stopped]
	resumed, resumedListed := after[firstAnchored]
	if firstAnchored <= stopped || len(offTracks) > 0 || len(strayMissing) > 0 || len(strayGaps) > 0 ||
		!stoppedListed || !stoppedAt.Gap || !resumedListed || resumed.Gap {
		t.Errorf("the recovered v1080 pack ends at %d, so the position every track was writing at the cut "+
			"(%s) is %d; the restarted node anchored at %d (%s); that position is missing on no row for %v, "+
			"listed=%t gap=%t; missing outside (%d, %d): %v; gaps outside it: %v; position %d listed=%t gap=%t. "+
			"The position the overrun could not finish is a gap on every track, never served half-built, "+
			"every other gap is the restart's downtime between it and the first anchored position, and that "+
			"position is served (#2293, #2315, #2318, #2574)\n%s",
			stopped-1, cutAt.Format(time.RFC3339Nano), stopped, firstAnchored, anchoredAt.Format(time.RFC3339Nano),
			offTracks, stoppedListed, stoppedAt.Gap, stopped, firstAnchored, strayMissing, strayGaps,
			firstAnchored, resumedListed, resumed.Gap, playlistAfter)
	}
	var unlisted, asMedia []int64
	for _, number := range reclaimed {
		position, listed := after[number]
		switch {
		case !listed:
			unlisted = append(unlisted, number)
		case !position.Gap:
			asMedia = append(asMedia, number)
		}
	}
	var floorLost, floorGapped []int64
	for _, number := range committed {
		position, listed := after[number]
		switch {
		case !listed:
			floorLost = append(floorLost, number)
		case position.Gap:
			floorGapped = append(floorGapped, number)
		}
	}
	if len(unlisted) > 0 || len(asMedia) > 0 || len(floorLost) > 0 || len(floorGapped) > 0 {
		dir := h.persistReport("overrun-window-misdescribed", map[string]any{
			"unfinishedAtSignal": stopped, "openPartition": partition, "lostPositions": reclaimed,
			"committedBefore": committed, "windowAfter": positionNumbers(listedAfter),
			"unlisted": unlisted, "listedAsMedia": asMedia, "floorLost": floorLost, "floorGapped": floorGapped,
			"playlistBefore": playlistBefore, "playlistAfter": playlistAfter, "startupLog": startup,
		})
		t.Errorf("the resumed run lists partition %d's lost positions %v with %v missing from the "+
			"window and %v listed as media, and below them the previous run's committed and recovered "+
			"positions %v with %v missing and %v listed as gaps; a lost position is listed as EXT-X-GAP at "+
			"the edge of the window the resumed run advertises — counted in the depth, never served — over "+
			"a floor the committed and recovered packs hold (#52, #119, #2261); evidence in %s\n%s",
			partition, reclaimed, unlisted, asMedia, committed, floorLost, floorGapped, dir, playlistAfter)
	}

	gaps := 0
	for _, position := range listedAfter {
		if position.Gap {
			gaps++
		}
	}
	h.persistReport("channels-overrun-skips-the-seal", map[string]any{
		"drainTimeout":       overrunDrainDeadline.String(),
		"exitedAfter":        elapsed.String(),
		"unfinishedAtSignal": stopped,
		"cutAt":              cutAt.Format(time.RFC3339Nano),
		"openPartition":      partition,
		"openAtSignal":       open,
		"lostPositions":      reclaimed,
		"committedBefore":    committed,
		"windowAfter":        positionNumbers(listedAfter),
		"gapPositionsAfter":  gaps,
		"availability":       report,
	})
	h.Close()
}

// everyTrackJustOpenedOnePosition waits until every named track's packager has
// closed one grid boundary, and returns each track's produced count
// (producedKey, the packager's own count, which moves at the instant it closes
// one position and opens the next: #192) at the moment the last of those
// closes is seen. Every track is then writing the same position, and none has
// closed it.
//
// It is requireThePackagerJustClosedAPosition over several tracks at once, and
// what it adds is the pairing. The tracks close one boundary at different
// instants — #2574's run had v1080 past it and a-main not — so one track's move
// says nothing of another's. Each track's latest move is kept, and the moves
// are one boundary's when they lie within d/2 of each other: one track's closes
// are d apart, so a close nearer than half that to another track's is the same
// boundary's and not the next one's. That rests on a premise: the tracks
// close one boundary less than d/2 apart. With a skew past d/2, the early
// track's next close pairs with the late track's close of the boundary before,
// so the cut lands with the two a position apart. That is red at (d), never
// green, and a gate red where the late track misses the position below the
// asserted one is this premise failing, not the node. One scrape reads every
// track, so closes
// inside one scrape gap pair as they should, and a close first seen across a
// scrape gap past landingBound starts the pairing again rather than hand back
// a landing it saw late.
func everyTrackJustOpenedOnePosition(t *testing.T, h *Harness, tracks ...string) map[string]float64 {
	t.Helper()

	var held map[string]float64
	movedAt := map[string]time.Time{}
	var lastRead time.Time
	var last string
	deadline := time.Now().Add(6 * ladderSegmentDuration)
	for time.Now().Before(deadline) {
		body, err := h.metrics()
		read := time.Now()
		gap := read.Sub(lastRead)
		lastRead = read
		values := ParseMetrics(body)
		current := make(map[string]float64, len(tracks))
		for _, track := range tracks {
			value, ok := values[producedKey(track)]
			if !ok && err == nil {
				err = fmt.Errorf("%s is absent; the track has completed no position yet", producedKey(track))
			}
			current[track] = value
		}
		switch {
		case err != nil:
			held, last = nil, fmt.Sprintf("scraping /metrics: %v", err)
			clear(movedAt)
		case held == nil:
			held, last = current, fmt.Sprintf("produced=%v, waiting for every track to close a position", current)
		default:
			var moved []string
			for _, track := range tracks {
				if current[track] != held[track] {
					moved = append(moved, track)
				}
			}
			held = current
			if gap > landingBound && len(moved) > 0 {
				clear(movedAt)
				last = fmt.Sprintf("produced=%v, %v closed a position %s after the previous scrape, past the %s "+
					"landing bound; pairing again", current, moved, gap, landingBound)
				break
			}
			for _, track := range moved {
				movedAt[track] = read
			}
			if len(movedAt) == len(tracks) {
				earliest := read
				for _, at := range movedAt {
					if at.Before(earliest) {
						earliest = at
					}
				}
				if read.Sub(earliest) < ladderSegmentDuration/2 {
					return held
				}
			}
			last = fmt.Sprintf("produced=%v, latest closes at %v", current, movedAt)
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for every one of %v to close one boundary, seen inside the %s landing bound\n%s",
		tracks, landingBound, h.diagnostics(last, nil))
	return nil
}

// producedMovedFrom names the tracks whose produced count is no longer the one
// everyTrackJustOpenedOnePosition handed back, or returns "" when none has
// moved: a track that moved has closed the position the others may still be
// writing.
func producedMovedFrom(h *Harness, produced map[string]float64) string {
	body, err := h.metrics()
	if err != nil {
		return fmt.Sprintf("scraping /metrics: %v", err)
	}
	values := ParseMetrics(body)
	var moved []string
	for track, value := range produced {
		if now := values[producedKey(track)]; now != value {
			moved = append(moved, fmt.Sprintf("%s %v->%v", track, value, now))
		}
	}
	if len(moved) == 0 {
		return ""
	}
	slices.Sort(moved)
	return "a track closed the position while the playlist and the volume were read: " + strings.Join(moved, ", ")
}
