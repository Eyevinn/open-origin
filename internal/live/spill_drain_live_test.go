//go:build live

package live

import (
	"crypto/sha256"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// This file is dev-57, and it is one scenario because the defect is one sentence:
// a process that stopped on purpose used to leave its open packs footerless, and
// the next process could not tell them from packs a SIGKILL abandoned, so it
// reclaimed them. One partition of spilled media per track, thrown away on every
// rolling deploy, at the newest end of the window — the part a player is most
// likely to still want.
//
// **It was invisible, and the reason it was invisible is what this scenario is
// shaped around.** The two restart scenarios that already exist both hold their
// claim on a position in a *committed* pack: TestASpilledWindowSurvivesANodeRestart
// takes one four partitions inside the retention floor (dev-55), and
// TestSIGKILLMidRollDiscardsFooterlessBytesAndKeepsCommittedPacks requires
// precisely that the footerless bytes go. Neither can see this. And a manifest
// cannot either: the positions in the last open pack are re-produced by the new
// process a few seconds after it comes up, so a playlist read late enough to be
// stable never shows the hole. The only thing that can see it is a *direct fetch
// of a position in the pack that was open at the signal*, taken before the stop
// and repeated after the restart — which is exactly the fetch a CDN or a player
// holding a pre-restart URL makes (OUT-8).
//
// **The claim is taken early in a partition, and that is arithmetic rather than
// taste.** A pack rolls — and is committed on the way — when a segment arrives
// for the next partition. If this scenario signalled late in a partition, the
// roll could beat the signal by milliseconds and the pack would be committed by
// the ordinary path, which is the mechanism that already works: the scenario
// would pass without ever exercising the drain. So it waits for a partition with
// one or two advertised positions in it — K = 5 at d = 2 s, so that is the first
// four seconds of a ten-second span — and signals there, six seconds clear of
// the roll it must not race.

// sealedOnDrain is the line supervise.drain writes when it has finished the
// packs the channels left open. It is required of the *retiring* process rather
// than inferred from the volume, because "the footers are there" and "this
// process put them there" are different claims and only the second one is dev-57.
const sealedOnDrain = "sealed this run's open spill packs"

// reclaimedOnStart is the line the next process writes when it unlinks a
// previous run's footerless packs. Its *absence* is half of this scenario's
// verdict — packs=2 on every restart is the defect's own signature — so it is
// named here beside the line whose presence proves the sweep ran at all.
const (
	reclaimedOnStart  = "reclaimed a previous run's unusable packs"
	keptOnStart       = "kept a previous run's committed packs"
	unfinishedOnStart = "did not finish draining"
)

func TestAGracefulDrainSealsItsOpenPacksSoTheNextRunKeepsTheirMedia(t *testing.T) {
	t.Parallel()
	h := newHarness(t, "spill")
	waitForLive(t, h, "v1080", "a-main")

	// Every pack that is open at the signal, across both tracks — because
	// "packs=2" was one per track, and a fix that sealed the video and left the
	// audio would report a passing video assertion over a channel that is still
	// losing ten seconds of sound per deploy. This list is the weaker of the two
	// guards on that, because a track whose pack happens to roll between the
	// claim and the signal satisfies it for free; the one that cannot be
	// satisfied for free is the reclaimed-packs count after the restart, which is
	// zero only if every track's last pack was sealed.
	var open []string
	var selected Position
	var openVideoPack string
	h.WaitFor(60*time.Second, "an open v1080 pack early in its partition, with an advertised position in it",
		func() (bool, string, error) {
			positions, playlist, err := mediaPositions(h, "v1080")
			if err != nil || len(positions) == 0 {
				return false, playlist, err
			}
			facts, inspectErr := inspectPacks(h.tmp)
			if inspectErr != nil {
				return false, playlist, inspectErr
			}
			edge := positions[len(positions)-1].Number
			partition := edge / livePartitionPositions
			// The live edge must be the first or second position of its
			// partition, which is the margin rather than the count: three
			// positions still to come is six seconds before the roll that would
			// commit this pack by the ordinary path. Counting the advertised
			// positions instead would admit the one case with no margin at all —
			// a node that came up on the last position of a partition advertises
			// exactly one and rolls two seconds later.
			if edge%livePartitionPositions > 1 {
				return false, fmt.Sprintf("the live edge %d is %d positions into partition %d, "+
					"too close to the roll: %v", edge, edge%livePartitionPositions, partition,
					positionNumbers(positions)), nil
			}
			var inPartition []Position
			for _, position := range positions {
				if position.Number/livePartitionPositions == partition {
					inPartition = append(inPartition, position)
				}
			}
			if len(inPartition) == 0 {
				return false, fmt.Sprintf("partition=%d has no advertised position yet: %v",
					partition, positionNumbers(positions)), nil
			}
			open, openVideoPack = nil, ""
			for _, fact := range facts {
				if fact.Committed || fact.Size == 0 {
					continue
				}
				open = append(open, fact.Path)
				if filepath.Base(filepath.Dir(fact.Path)) == "v1080" &&
					filepath.Base(fact.Path) == strconv.FormatInt(partition, 10)+".pack" {
					openVideoPack = fact.Path
				}
			}
			// Both tracks, because "packs=2" was one per track: a fix that sealed
			// the video and left the audio would report a passing video assertion
			// over a channel still losing ten seconds of sound per deploy. The
			// audio pack is required by track rather than by partition number —
			// K is the channel's, so both tracks cut on the same boundaries, but
			// the audio grid's own position at this instant is the packager's
			// business and not this scenario's.
			if openVideoPack == "" || !holdsTrack(open, "a-main") {
				return false, fmt.Sprintf("open packs %v do not yet cover v1080 partition %d and a-main",
					open, partition), nil
			}
			selected = inPartition[0]
			return true, fmt.Sprintf("open=%v claim=%d", open, selected.Number), nil
		})

	body, status, err := h.get(h.public, selected.URI)
	if err != nil || status != 200 || len(body) == 0 {
		t.Fatalf("baseline fetch of position %d in the open pack: status=%d bytes=%d err=%v",
			selected.Number, status, len(body), err)
	}
	want := sha256.Sum256(body)

	// Nothing may wait between the claim and the signal: see the partition-roll
	// argument in this file's own comment.
	h.stopNode(syscall.SIGINT)
	retired := h.retired[len(h.retired)-1]

	// The volume, before anything is restarted. This is the assertion the fix
	// itself is measured by, and it is a filesystem fact rather than a served
	// one: the drain either wrote those footers or it did not.
	sealedFacts, err := inspectPacks(h.tmp)
	if err != nil {
		t.Fatal(err)
	}
	var unsealed []string
	var claimHeld bool
	for _, path := range open {
		found := false
		for _, fact := range sealedFacts {
			if fact.Path != path {
				continue
			}
			found = true
			if !fact.FooterValid {
				unsealed = append(unsealed, path)
			}
			if path == openVideoPack {
				for _, segment := range fact.Segments {
					if segment == selected.Number {
						claimHeld = true
					}
				}
			}
		}
		if !found {
			unsealed = append(unsealed, path+" (gone)")
		}
	}
	if len(unsealed) > 0 || !claimHeld {
		dir := h.persistReport("drain-left-packs-unsealed", map[string]any{
			"openAtSignal": open, "afterDrain": sealedFacts, "claim": selected,
			"videoPack": openVideoPack, "drainLog": processText(retired),
		})
		// Errorf and not Fatalf: the three failures this scenario can report —
		// no footer on the volume, the next start reclaiming, and the position
		// no longer served — are one defect seen from three sides, and a run
		// that stopped at the first would leave a reader guessing whether the
		// other two followed.
		t.Errorf("after a graceful drain %d of %d open packs carry no footer (%v) and the claimed "+
			"position %d is held=%t; a drained process must finish its own packs or the next start "+
			"reads them as a crash and reclaims them (dev-57); evidence in %s",
			len(unsealed), len(open), unsealed, selected.Number, claimHeld, dir)
	}
	if log := processText(retired); !strings.Contains(log, sealedOnDrain) {
		t.Errorf("the retiring process never logged %q, so the footers above arrived by some route "+
			"the drain did not take:\n%s", sealedOnDrain, log)
	}

	h.restartNode()
	waitForLive(t, h, "v1080", "a-main")

	// packs=2 on every restart was the defect's signature. The kept line is
	// required beside it so that "nothing was reclaimed" cannot pass by the
	// sweep never having run.
	log := processText(h.node)
	if strings.Contains(log, reclaimedOnStart) {
		t.Errorf("the restarted node still reclaimed a previous run's packs as unusable; a drained "+
			"process leaves none:\n%s", log)
	}
	if strings.Contains(log, unfinishedOnStart) {
		t.Errorf("the restarted node reported its predecessor as not having finished draining, over a "+
			"SIGINT the predecessor drained on:\n%s", log)
	}
	if !strings.Contains(log, keptOnStart) {
		t.Errorf("the restarted node never logged %q, so nothing above proves the startup sweep ran "+
			"at all:\n%s", keptOnStart, log)
	}

	// And the media, which is what the partition was worth. The digest rather
	// than the status, because a 200 carrying the new run's re-produced bytes for
	// the same grid position would be a pass a status check would hand out.
	restored, restoredStatus, restoredErr := h.get(h.public, selected.URI)
	restoredDigest := sha256.Sum256(restored)
	if restoredErr != nil || restoredStatus != 200 || restoredDigest != want {
		dir := h.persistReport("drain-lost-the-open-partition", map[string]any{
			"claim": selected, "status": restoredStatus, "videoPack": openVideoPack,
			"digestBefore": fmt.Sprintf("%x", want), "digestAfter": fmt.Sprintf("%x", restoredDigest),
			"error": fmt.Sprint(restoredErr), "startupLog": log,
		})
		t.Fatalf("position %d, which was in the pack this node had open when it was told to stop, "+
			"served status=%d digestEqual=%t err=%v after the restart; that is one partition of "+
			"depth per track lost on every rolling deploy (dev-57); evidence in %s",
			selected.Number, restoredStatus, restoredDigest == want, restoredErr, dir)
	}

	h.persistReport("drain-sealed-open-packs", map[string]any{
		"claim": selected, "openAtSignal": open, "digest": fmt.Sprintf("%x", want),
	})
	h.Close()
}

// holdsTrack reports whether any of these pack paths sits under one track's
// directory. The layout is segdir/{channel}/{configID}/{track}/{partition}.pack,
// so the track is the parent directory's name.
func holdsTrack(packs []string, track string) bool {
	for _, path := range packs {
		if filepath.Base(filepath.Dir(path)) == track {
			return true
		}
	}
	return false
}
