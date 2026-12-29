//go:build live

package live

import (
	"crypto/sha256"
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// This file is dev-120: the seeded-hole → EXT-X-GAP path, end to end, against a
// real node and a real playlist.
//
// dev-119 makes a resumed run hand its numbering over where the volume's media
// begins and record every hole as a closed SegmentsMissing span, so both
// documents list the surviving window with the outage marked rather than
// restarting at the live edge (OUT-8). That rendering is proved in
// internal/hls, internal/dash, internal/channel and internal/output fixtures,
// and until this lane it was proved by no run of the product.
//
// The reason it was not is structural, and it is worth stating because it is
// what decides the *shape* of this scenario rather than its assertions. Two
// restart lanes already stop a node with spill configured, and neither can
// produce the fact:
//
//   - TestASpilledWindowSurvivesANodeRestart stops gracefully, and since dev-57 a
//     drain seals the packs the channels left open — so nothing is lost, the
//     outage is zero positions on every run, and there is no hole to render.
//   - TestSIGKILLMidRollDiscardsFooterlessBytesAndKeepsCommittedPacks kills the
//     node mid-partition, which *does* lose the open pack, and then reads the
//     volume: a footerless pack unlinked, a committed pack kept, one position's
//     bytes identical. Every one of those claims is about bytes on a disk. What
//     a client is told afterwards — whether the lost positions are listed at
//     all, listed as media, or listed as gaps — it does not look at.
//
// So this is the second half of that kill: the same crash, measured at the
// playlist. A SIGKILL leaves the partition the channel was writing unsealed.
// Until dev-2261 the next start unlinked it and the resumed run listed its
// positions as gaps; now it recovers the pack's whole segments and commits
// them, so a crash loses at most two positions a track — the one being built,
// and one listed but not yet written — and only at the killed run's live edge.
// The resumed run therefore has to advertise a window with no gap inside it:
// the committed floor and the recovered positions served with the bytes they
// had, the lost positions above them listed and marked EXT-X-GAP, and this
// run's own positions above those — and the depth has to still reach past the
// hole, because a hole that truncates the window is dev-39's defect wearing dev-119's
// clothes.
//
// The one thing a gap must never be is paint over media that is there: ADR-0004
// and dev-21's failure. requireCompleteAvailability and the Gap404 rows below are
// that direction of the claim — every position the playlist lists either
// answers with bytes or is flagged, and every flagged one really is a 404.
//
// ## Landing the kill
//
// Determinism here is not a matter of sleeping long enough, and the overrun
// lane beside this one is where that was learned. What has to be true at the
// instant the signal lands is a conjunction:
//
//  1. a *committed* pack below the live partition, or the resumed run has no
//     floor and the reclaimed positions are simply absent rather than gapped;
//  2. the live partition's pack open, non-empty and footerless, or there is
//     nothing for the next start to reclaim;
//  3. the partition must not roll between the last check and the signal — a
//     roll commits the pack (Spill.Put), and a committed pack is a lane that
//     passes while measuring nothing.
//
// (1) is waited for outright. (2) and (3) are bought with grid arithmetic
// rather than with a timer: requireTheLiveEdgeJustTurned returns the moment a
// new position is published, and the position's offset inside its partition
// says exactly how much of the partition is left. K = 5 at d = 2 s, so an edge
// at offset 1..3 has at least two positions — four seconds — before the roll,
// and at least one position already written into the open pack. An edge at
// offset 0 has just rolled (the pack may not exist yet) and one at offset 4 has
// a single position of margin; both are declined and the next turn is taken.
// Three of five offsets qualify, so the loop below usually lands on its first
// or second turn and is bounded either way.
//
// Inside those four seconds the scenario does its reading — the window digest,
// the playlist, the pack facts — and the footerless check is deliberately the
// *last* of them, immediately before the signal, so what is asserted about the
// kill is a fact established microseconds earlier rather than four seconds
// earlier. It is then established again from the other side: once the process
// is gone, the same pack is read off the volume a second time and must still
// carry no footer. That is the assertion dev-120 asks for first — that the kill
// really was mid-partition — and a post-mortem read of a dead process's file
// cannot be racing anything.

// killedPartitionMargin is how many grid positions of the live partition must
// still be unwritten when the signal lands, counted from the offset
// requireTheLiveEdgeJustTurned hands back. Two positions is four seconds on
// this template's grid, against a few hundred milliseconds of reading; one
// position would make the roll a coin flip against a window digest.
const killedPartitionMargin = 2

// packPartitionOf reads the grid partition a spill pack holds off its own path,
// which is where the tier states it: {channel}/{configID}/{track}/{N}.pack.
// Anything that does not spell that way for the track asked about — the other
// track's packs, a pack written beside an occupied path — is declined rather
// than guessed at.
func packPartitionOf(path, track string) (int64, bool) {
	if filepath.Base(filepath.Dir(path)) != track {
		return 0, false
	}
	partition, err := strconv.ParseInt(strings.TrimSuffix(filepath.Base(path), ".pack"), 10, 64)
	if err != nil {
		return 0, false
	}
	return partition, true
}

func TestASIGKILLMidPartitionLeavesNoGapInsideTheResumedWindow(t *testing.T) {
	t.Parallel()
	h := newHarness(t, "spill")
	h.expectsWarning("a previous run left spill packs with no commit footer",
		"this lane SIGKILLs the node mid-partition on purpose, so the restarted node finding a footerless pack is the outcome it measures")
	waitForLive(t, h, "v1080", "a-main")

	// (1) The floor, and *two* committed packs rather than one. Without any
	// committed pack below the one the channel is writing there is nothing for
	// the resumed run to hand its numbering over to, and a run that begins at its
	// own first position has the reclaimed positions simply absent — a different
	// outcome that would pass a weaker reading of this test. One pack is enough
	// for that and not enough for the assertions: a node comes up somewhere
	// inside a partition, so its first pack holds whatever was left of one —
	// measured, a single position — and a floor one position deep makes "the hole
	// is inside the window" a statement about a window four positions wide. The
	// second pack is the first *whole* one: K = 5 positions, ten seconds of
	// committed media under the hole, still far inside this template's
	// sixty-second window. The deadline is two rolls plus the phase of the first,
	// which is what a node that came up just after a boundary spends.
	h.WaitFor(4*livePartitionPositions*ladderSegmentDuration, "two committed v1080 packs on the volume",
		func() (bool, string, error) {
			facts, err := inspectPacks(h.tmp)
			if err != nil {
				return false, "", err
			}
			var found []string
			for _, fact := range facts {
				if _, ok := packPartitionOf(fact.Path, "v1080"); ok && fact.FooterValid && len(fact.Segments) > 0 {
					found = append(found, fmt.Sprintf("%s segments=%v", fact.Path, fact.Segments))
				}
			}
			return len(found) >= 2, fmt.Sprintf("committed=%v of %+v", found, facts), nil
		})

	// (2) and (3): the landing. See this file's comment for why the offset
	// inside the partition is the signal and a timer is not.
	var edge, killedPartition int64
	var digestsBefore map[int64][32]byte
	var listedBefore []Position
	var playlistBefore string
	var openPack packFact
	for attempt := 1; attempt <= 12 && openPack.Path == ""; attempt++ {
		edge = requireTheLiveEdgeJustTurned(t, h, "v1080")
		offset := edge % livePartitionPositions
		if offset == 0 || offset > livePartitionPositions-killedPartitionMargin {
			continue
		}
		killedPartition = edge / livePartitionPositions

		// The window as it stands, so that the positions below the hole can be
		// held to the same bytes afterwards. A resumed run that served
		// *different* media for the floor — a namespace reused over the grid,
		// a pack rebuilt under the URL a player is holding — satisfies every
		// status check in this file.
		digestsBefore = digestWindow(t, h, "v1080")

		var err error
		listedBefore, playlistBefore, err = mediaPositions(h, "v1080")
		if err != nil || len(listedBefore) == 0 {
			t.Fatalf("no media playlist at the signal: %v\n%s", err, playlistBefore)
		}
		facts, err := inspectPacks(h.tmp)
		if err != nil {
			t.Fatal(err)
		}
		for _, fact := range facts {
			partition, ok := packPartitionOf(fact.Path, "v1080")
			if ok && partition == killedPartition && !fact.Committed && fact.Size > 0 {
				openPack = fact
			}
		}
	}
	if openPack.Path == "" {
		t.Fatalf("no open, non-empty, footerless v1080 pack for a live partition in eight turns of the " +
			"grid; a kill with the partition already sealed loses nothing and this scenario would " +
			"measure a restart that has no hole in it (dev-120)")
	}
	var killed, committed []int64
	for _, position := range listedBefore {
		if position.Number/livePartitionPositions == killedPartition {
			killed = append(killed, position.Number)
		} else {
			committed = append(committed, position.Number)
		}
	}
	if len(killed) == 0 || len(committed) < livePartitionPositions {
		t.Fatalf("at the signal the playlist lists %v, which splits into %v inside partition %d and %v "+
			"below it; this scenario needs the positions the kill takes and a floor of at least a whole "+
			"partition (%d positions) for them to be a hole in, which the two-committed-packs wait above "+
			"is there to guarantee\n%s", positionNumbers(listedBefore), killed, killedPartition,
			committed, livePartitionPositions, playlistBefore)
	}

	h.stopNode(syscall.SIGKILL)

	// The first thing dev-120 asks to be asserted, read back off the volume with
	// the process gone rather than inferred from the signal that was sent: the
	// partition the channel was writing carries no commit footer. A pack that
	// had rolled and sealed a moment before the kill would be a scenario that
	// lost nothing, and every assertion below it would be about an ordinary
	// restart.
	atDeath, err := inspectPacks(h.tmp)
	if err != nil {
		t.Fatal(err)
	}
	var unsealed *packFact
	for i, fact := range atDeath {
		if fact.Path == openPack.Path {
			unsealed = &atDeath[i]
		}
	}
	switch {
	case unsealed == nil:
		t.Fatalf("the pack %s the channel was writing is not on the volume after the kill; there is "+
			"nothing for the next start to reclaim and no hole for it to render\n%+v", openPack.Path, atDeath)
	case unsealed.Committed:
		t.Fatalf("the pack %s carries a commit footer after the kill, so nothing was lost and this run "+
			"is measuring an ordinary restart rather than a crash mid-partition (dev-120). Two things "+
			"spell this way: the partition rolled between the last check and the signal, which the "+
			"offset guard above is there to make improbable, or the stop was one that seals — a "+
			"graceful drain commits the packs it had open (dev-57) and is structurally unable to leave a "+
			"hole, which is why this lane exists beside the one that drains", openPack.Path)
	}

	h.restartNode()
	waitForLive(t, h, "v1080", "a-main")
	startup := processText(h.node)
	if !strings.Contains(startup, "segments_recovered=") || strings.Contains(startup, "segments_recovered=0 ") {
		t.Errorf("the restarted node never said it recovered segments from the footerless pack above "+
			"(dev-2261)\n%s", startup)
	}
	if !strings.Contains(startup, unfinishedOnStart) {
		t.Errorf("the restarted node never warned that its predecessor did not finish draining; that "+
			"line is what tells an operator the depth it is missing was lost to a kill rather than to "+
			"routine (dev-57)\n%s", startup)
	}
	if !strings.Contains(startup, keptOnStart) {
		t.Errorf("the restarted node never logged %q, so the floor the assertions below stand on "+
			"survived by some route the startup sweep did not take\n%s", keptOnStart, startup)
	}

	// The resumed window, waited for until this run has published a position of
	// its own past the killed run's edge. A wait that stopped at the first
	// playlist would read the sweep's opening draft — the adopted window with
	// none of this run's own media in it — rather than the settled one, and the
	// "this run's positions above the hole" half of the claim would be about
	// nothing.
	//
	// The wait asks for that and deliberately not for a clean availability probe
	// beside it. The *shape* of the window is what this lane is for, and a
	// condition that folded the probe in turns every way of getting the shape
	// wrong into the same verdict: with dev-119's seeded spans removed the
	// reclaimed positions are listed as ordinary media that 404, the probe never
	// comes back clean, and a run that has just measured a real defect reports
	// "timed out waiting". Measured — that is exactly what it reported. So the
	// window is settled here, the shape is stated against it by name below, and
	// the probe is a second wait with its own sentence.
	var listedAfter []Position
	var playlistAfter string
	h.WaitFor(3*ladderSegmentDuration+15*time.Second, "the resumed run listing a position of its own past the killed run's live edge",
		func() (bool, string, error) {
			listed, body, listErr := mediaPositions(h, "v1080")
			if listErr != nil || len(listed) == 0 {
				return false, body, listErr
			}
			listedAfter, playlistAfter = listed, body
			last := listed[len(listed)-1]
			return last.Number > edge && !last.Gap, fmt.Sprintf("%v\n%s", positionNumbers(listed), body), nil
		})
	after := make(map[int64]Position, len(listedAfter))
	for _, position := range listedAfter {
		after[position.Number] = position
	}

	// What the start recovered, off the pack's own index: the killed run's
	// listed positions it kept join the floor, and the hole is what it lost.
	recoveredPacks, err := inspectPacks(h.tmp)
	if err != nil {
		t.Fatal(err)
	}
	var recovered packFact
	for _, fact := range recoveredPacks {
		if fact.Path == openPack.Path {
			recovered = fact
		}
	}
	lost, bounded := lostToTheKill(listedBefore, killedPartition, recovered.Segments)
	if !recovered.FooterValid || len(recovered.Segments) == 0 || !bounded {
		t.Fatalf("the start left the killed partition's pack committed=%t with %v; of its listed positions %v "+
			"it lost %v, and a crash loses at most the highest of them (dev-2261)",
			recovered.FooterValid, recovered.Segments, killed, lost)
	}
	committed = slices.DeleteFunc(slices.Clone(positionNumbers(listedBefore)), func(n int64) bool {
		return slices.Contains(lost, n)
	})

	// The window has to be one run of grid positions for a media sequence
	// number to mean a grid position at all: the floor the volume kept, the
	// hole the kill took, and this run's own positions, numbered end to end.
	for i, position := range listedAfter {
		if want := listedAfter[0].Number + int64(i); position.Number != want {
			t.Fatalf("the resumed playlist lists position %d where %d belongs; the kept window, the "+
				"hole and this run are one contiguous run or the media sequence stops meaning the "+
				"grid position (dev-119)\n%s", position.Number, want, playlistAfter)
		}
	}

	// The hole itself: every position the kill took is listed, and every one of
	// them is marked EXT-X-GAP.
	var unlisted, asMedia []int64
	for _, number := range lost {
		position, listed := after[number]
		switch {
		case !listed:
			unlisted = append(unlisted, number)
		case !position.Gap:
			asMedia = append(asMedia, number)
		}
	}

	// And the floor under it. The position immediately below the hole is
	// singled out because it is the sharpest form of "the gap is at the edge":
	// it is the last thing the start recovered, it is one position from the
	// hole, and a window truncated at the hole would not list it. Everything
	// else that was digested and is still listed is held to the same bytes
	// further down, because the window slid under none of it.
	belowHole := slices.Max(recovered.Segments)
	var inside []int64
	for _, position := range listedAfter {
		if position.Gap && position.Number < belowHole {
			inside = append(inside, position.Number)
		}
	}
	if len(inside) > 0 {
		t.Errorf("the resumed window lists %v as gaps below %d, the last position the start recovered; a "+
			"crash loses only the live edge, so no gap lands inside the window (dev-2261)\n%s",
			inside, belowHole, playlistAfter)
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
	if position, listed := after[belowHole]; !listed || position.Gap {
		t.Errorf("the position immediately below the hole, %d, is listed=%t gap=%t in a window of %v; "+
			"the start recovered it and kept its pack, so a resumed window that stops "+
			"at the hole or paints over it has truncated the depth rather than described it "+
			"(dev-39, dev-119)\n%s", belowHole, listed, position.Gap, positionNumbers(listedAfter), playlistAfter)
	}
	if len(unlisted) > 0 || len(asMedia) > 0 || len(floorGapped) > 0 {
		dir := h.persistReport("sigkill-window-misdescribed", map[string]any{
			"liveEdgeAtKill": edge, "killedPartition": killedPartition, "lostPositions": lost,
			"recovered": recovered.Segments, "committedBefore": committed, "windowAfter": positionNumbers(listedAfter),
			"unlisted": unlisted, "listedAsMedia": asMedia,
			"floorLost": floorLost, "floorGapped": floorGapped,
			"playlistBefore": playlistBefore, "playlistAfter": playlistAfter, "startupLog": startup,
		})
		t.Fatalf("after a SIGKILL inside partition %d the resumed run describes the window wrongly: of "+
			"the positions the kill took, %v are missing from the playlist and %v are listed as "+
			"ordinary media; of the floor below them, %v are listed as gaps. A lost position is "+
			"listed at the edge of the advertised window and marked EXT-X-GAP — counted in the depth, never "+
			"served — over a floor the committed and recovered packs hold (OUT-8, dev-119, dev-2261); evidence in "+
			"%s\n%s", killedPartition, unlisted, asMedia, floorGapped, dir, playlistAfter)
	}

	// The other direction of the same claim, and the one ADR-0004 calls dev-21's
	// failure: a gap must never be paint over media that is there, and a listed
	// non-gap must never be a 404. requireCompleteAvailability states the second
	// half; the loop under it states the first, because a seeded span whose
	// extent is one position too wide paints EXT-X-GAP over a position the
	// volume still serves and every count in the report stays clean.
	var probed []Position
	var report AvailabilityReport
	h.WaitFor(3*ladderSegmentDuration+10*time.Second, "every position the resumed window lists answering with bytes or flagged as a gap",
		func() (bool, string, error) {
			listed, body, listErr := mediaPositions(h, "v1080")
			if listErr != nil || len(listed) == 0 {
				return false, body, listErr
			}
			probe, probeErr := ProbeAvailability(t.Context(), h.public, listed)
			probed, report = listed, probe
			return probeErr == nil && probe.Plain404 == 0 && len(probe.Unexpected) == 0,
				fmt.Sprintf("%v probe=%+v\n%s", positionNumbers(listed), probe, body), probeErr
		})
	requireCompleteAvailability(t, "post-kill spill v1080", probed, report, nil)
	answered := make(map[int64]int, len(report.Positions))
	for _, row := range report.Positions {
		answered[row.Number] = row.Status
	}
	var servedAnyway []int64
	for _, number := range lost {
		if code, wasProbed := answered[number]; wasProbed && code != 404 {
			servedAnyway = append(servedAnyway, number)
		}
	}
	if len(servedAnyway) > 0 {
		dir := h.persistReport("sigkill-gap-over-served-media", map[string]any{
			"killedPartition": killedPartition, "lostPositions": lost,
			"gapsThatServed": servedAnyway, "availability": report, "playlistAfter": playlistAfter,
		})
		t.Errorf("positions %v are flagged EXT-X-GAP by the resumed run and served anyway; a gap over "+
			"media that is there tells every client to skip a rendition it could have played, which is "+
			"the failure a seeded span one position too wide produces (ADR-0004, dev-21); evidence in %s",
			servedAnyway, dir)
	}

	// Byte-identity over the floor. "It still serves" and "it serves what it
	// served" are different claims, and only the second one is what a CDN and a
	// player holding these URLs are entitled to.
	compared := 0
	for _, position := range probed {
		want, held := digestsBefore[position.Number]
		if !held || position.Gap {
			continue
		}
		body, gotStatus, getErr := h.get(h.public, position.URI)
		digest := sha256.Sum256(body)
		if getErr != nil || gotStatus != 200 || len(body) == 0 || digest != want {
			dir := h.persistReport("sigkill-changed-bytes", map[string]any{
				"position": position, "status": gotStatus, "bytes": len(body),
				"digestBefore": fmt.Sprintf("%x", want), "digestAfter": fmt.Sprintf("%x", digest),
				"error": fmt.Sprint(getErr), "killedPartition": killedPartition,
			})
			t.Fatalf("position %d served status=%d bytes=%d digestEqual=%t err=%v after the kill; every "+
				"position the resumed playlist lists off the volume is the media the previous run "+
				"committed there, or the window is advertised over bytes that changed under a URL "+
				"already in flight (OUT-8); evidence in %s",
				position.Number, gotStatus, len(body), digest == want, getErr, dir)
		}
		compared++
	}
	if compared == 0 {
		t.Errorf("none of the %d positions digested before the kill was still listed after it; the "+
			"floor assertions above covered nothing", len(digestsBefore))
	}

	// The depth, which is the difference between a hole in a window and a
	// window that ends at a hole. The MPD has to reach back past the gap to the
	// floor, and it has to agree with the playlist beside it about where the
	// window starts — two documents, one segment set (dev-39).
	attribute, mpd := publishedGrid(t, h, "post-kill")
	if attribute != epochGridAvailabilityStartTime {
		t.Errorf("availabilityStartTime is %s after the kill, want the epoch literal %s; the grid is "+
			"recomputed from epoch and config and a crash does not move it (OUT-8)\n%s",
			attribute, epochGridAvailabilityStartTime, mpd)
	}
	depth := advertisedDepth(t, mpd)
	edgeAfter := probed[len(probed)-1].Number
	reach := edgeAfter + 1 - int64((depth+ladderSegmentDuration-1)/ladderSegmentDuration)
	if depth < ladderSegmentDuration || reach > belowHole {
		t.Errorf("the resumed MPD advertises %v of depth, which reaches back to position %d, and the "+
			"playlist beside it lists position %d off a pack the sweep kept; the hole the kill left is "+
			"inside the advertised window, so the depth has to cover what is under it and not stop at "+
			"it (dev-39, dev-119)\n%s", depth, reach, belowHole, mpd)
	}
	requireOneAdvertisedWindow(t, h, "post-kill")

	gaps := 0
	for _, position := range listedAfter {
		if position.Gap {
			gaps++
		}
	}
	h.persistReport("sigkill-mid-partition-gap", map[string]any{
		"liveEdgeAtKill":          edge,
		"killedPartition":         killedPartition,
		"killedPartitionOffset":   edge % livePartitionPositions,
		"unsealedPack":            openPack,
		"lostPositions":           lost,
		"recoveredPositions":      recovered.Segments,
		"committedBefore":         committed,
		"positionBelowTheHole":    belowHole,
		"windowAfter":             positionNumbers(listedAfter),
		"gapPositionsAfter":       gaps,
		"gapSecondsAfter":         (time.Duration(gaps) * ladderSegmentDuration).String(),
		"depthAfterKill":          depth.String(),
		"reachesBackTo":           reach,
		"positionsDigestedBefore": len(digestsBefore),
		"positionsByteIdentical":  compared,
		"availability":            report,
	})
	h.Close()
}
