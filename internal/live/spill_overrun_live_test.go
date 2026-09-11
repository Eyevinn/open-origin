//go:build live

package live

import (
	"fmt"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// This file is #52's overrun path, and it is the lane the restart/drain
// verification (A10, A11) found nothing in the suite producing: a drain whose
// *channels* phase runs out of time. TestADrainThatOverrunsItsDeadlineSaysSo
// AndStillExitsZero holds the control listener open and overruns with
// phase=control; nothing has ever held the channels past the deadline, so the
// two things supervise.drain does on that branch were observed by hand and
// measured by nothing — it skips sealOpenPacks, because a channels phase that
// overran has not established that nobody is writing, and the next start then
// reads this run's open packs as a crash's and reclaims them.
//
// What is pinned is what that costs and how it is listed, the paragraph the
// runbook's "Watching a drain" states under "size drainTimeout against that":
//
//   - (a) the overrun is a WARN naming phase=channels and the channel's own
//     error, and the process still exits 0 — a busy shutdown is not a crash;
//   - (b) `sealed this run's open spill packs` is not logged, and every pack
//     that was open at the signal is still footerless on the volume once the
//     process is gone;
//   - (c) the next start with the same declaration reclaims them and says so,
//     and the resumed run lists that partition's positions as EXT-X-GAP
//     *inside* its window: below them the positions the previous run committed
//     are listed and served, so the gap is a break in the window and not its
//     edge.
//
// The deadline is 1 s against d = 2 s, and the value is arithmetic rather than
// taste: half a segment is long enough that the delivery phase, with nothing in
// flight, cannot be the one that spends it, and short of the boundary a channel
// asked to finish its position has to reach. The signal lands just after the
// live edge turns, the way TestADrainCompletesTheSegmentItWasWriting lands it —
// and then the channel's input is cut in the same breath, because the turn
// alone is not the whole of a segment of margin: publication and arrival are
// both lumpy, and one run measured the next boundary 339 ms after the turn, a
// drain finished inside the deadline, and a seal that ran. With no media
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

func TestAChannelsPhaseOverrunSkipsTheSealAndTheNextRunListsThatPartitionAsGaps(t *testing.T) {
	t.Parallel()
	h := newHarness(t, "spill-overrun")
	h.expectsWarning("drain deadline expired",
		"a one-second deadline against a two-second grid is what this lane configures, and the overrun is the outcome it measures")
	h.expectsWarning("a previous run left spill packs with no commit footer",
		"the retiring run skipped its seal by design, so the restarted node finding footerless packs is the outcome this lane asserts")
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

	// The edge must not be the first position of its partition: a turn onto a
	// fresh partition is the roll, the previous pack has just been committed, and
	// the new one is being created as the edge is written through — so the volume
	// may not show it yet, which would leave (b) with no open pack to find
	// footerless and (c) with nothing to reclaim. One more turn is two seconds,
	// and it is needed in one run of five.
	edge := requireTheLiveEdgeJustTurned(t, h, "v1080")
	for edge%livePartitionPositions == 0 {
		edge = requireTheLiveEdgeJustTurned(t, h, "v1080")
	}
	partition := edge / livePartitionPositions
	listedBefore, playlistBefore, err := mediaPositions(h, "v1080")
	if err != nil || len(listedBefore) == 0 {
		t.Fatalf("no media playlist at the signal: %v\n%s", err, playlistBefore)
	}
	atSignal, err := inspectPacks(h.tmp)
	if err != nil {
		t.Fatal(err)
	}
	var open []string
	for _, fact := range atSignal {
		if !fact.Committed && fact.Size > 0 {
			open = append(open, fact.Path)
		}
	}
	if len(open) == 0 {
		t.Fatalf("no pack is open at the signal, so there is nothing for the overrun to leave unsealed: %+v", atSignal)
	}

	// The cut and the signal together, with nothing between them: see this
	// file's own comment on why the turn alone is not enough margin.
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
	var sealed, gone []string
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
		}
		if !found {
			gone = append(gone, path)
		}
	}
	if len(sealed) > 0 || len(gone) > 0 {
		dir := h.persistReport("overrun-touched-the-open-packs", map[string]any{
			"openAtSignal": open, "afterExit": afterExit, "sealed": sealed, "gone": gone, "drainLog": log,
		})
		t.Errorf("after a channels-phase overrun %d of %d open packs carry a footer (%v) and %d are gone "+
			"(%v); an overrunning drain leaves its open packs exactly as the cancellation found them, "+
			"footerless, for the next start to reclaim (#52); evidence in %s",
			len(sealed), len(open), sealed, len(gone), gone, dir)
	}

	// (c) The next start, with the same declaration, and its input back — the
	// taps-then-node order newHarness itself brings a node up in.
	h.restoreLeg("hi")
	h.restartNode()
	waitForLive(t, h, "v1080", "a-main")
	startup := processText(h.node)
	if !strings.Contains(startup, reclaimedOnStart) {
		t.Errorf("the restarted node never logged %q; the packs above were footerless on the volume, "+
			"and a start that did not reclaim them kept unreadable media against its quota (#52, #57)\n%s",
			reclaimedOnStart, startup)
	}
	if !strings.Contains(startup, unfinishedOnStart) {
		t.Errorf("the restarted node never warned that its predecessor did not finish draining; that "+
			"line is what tells an operator a footerless pack was left by a drain that ran out of time "+
			"rather than by routine (#57)\n%s", startup)
	}

	// The reclaimed positions are the ones the previous run advertised in the
	// partition it was writing: the open pack held every one it had completed,
	// and the live edge itself was cancelled mid-write and written nowhere. What
	// it committed sits below that partition. The playlist is waited for until
	// the resumed run has *served* media past the previous edge — the outage
	// cell between the two runs is listed as a gap too, and a wait that stopped
	// at it would read the sweep's first draft of the window rather than the
	// resumed run — and every listed position answers, so the reclaimed gaps
	// are read with served positions on both sides of them.
	var reclaimed, committed []int64
	for _, position := range listedBefore {
		if position.Number/livePartitionPositions == partition {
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
			return probeErr == nil && last.Number > edge && !last.Gap && probe.Plain404 == 0 && len(probe.Unexpected) == 0,
				fmt.Sprintf("%v probe=%+v\n%s", positionNumbers(listed), probe, body), probeErr
		})
	requireCompleteAvailability(t, "post-overrun spill v1080", listedAfter, report, nil)

	after := make(map[int64]Position, len(listedAfter))
	for _, position := range listedAfter {
		after[position.Number] = position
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
			"liveEdgeAtSignal": edge, "openPartition": partition, "reclaimedPositions": reclaimed,
			"committedBefore": committed, "windowAfter": positionNumbers(listedAfter),
			"unlisted": unlisted, "listedAsMedia": asMedia, "floorLost": floorLost, "floorGapped": floorGapped,
			"playlistBefore": playlistBefore, "playlistAfter": playlistAfter, "startupLog": startup,
		})
		t.Errorf("the resumed run lists partition %d's reclaimed positions %v with %v missing from the "+
			"window and %v listed as media, and below them the previous run's committed positions %v "+
			"with %v missing and %v listed as gaps; a reclaimed partition is listed as EXT-X-GAP inside the "+
			"window the resumed run advertises — counted in the depth, no longer served — over a floor the "+
			"committed packs still hold (#52, #119); evidence in %s\n%s",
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
		"liveEdgeAtSignal":   edge,
		"openPartition":      partition,
		"openAtSignal":       open,
		"reclaimedPositions": reclaimed,
		"committedBefore":    committed,
		"windowAfter":        positionNumbers(listedAfter),
		"gapPositionsAfter":  gaps,
		"availability":       report,
	})
	h.Close()
}
