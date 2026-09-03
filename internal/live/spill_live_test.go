//go:build live

package live

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// This file is the spill tier's three live scenarios, each asserting a
// filesystem fact directly rather than treating a clean process exit or a
// counted metric alone as evidence: TestSpillReadThroughRestoresIdenticalBytes
// waits for a real RAM-to-disk eviction (a 120 s deadline derived from the
// partition grid's own arithmetic, not tuned by feel — see the comment at its
// call site for the measured runs that set it), hashes the served bytes, renames
// the committed pack away to force a 404, then restores it and requires the
// identical digest back. TestQuotaBelowWindowReportsReducedDepth runs a quota
// deliberately under the configured window long enough to mature 30
// post-baseline segments, and requires the startup warning, a nonzero refusal
// counter, and three samples of visibly reduced advertised depth together — any
// one alone could be a coincidence. TestSIGKILLMidRollDiscardsFooterlessBytes
// AndKeepsCommittedPacks kills the node mid-partition and restarts it against the
// same segdir, then reads pack/footer/segment-range facts back off disk to prove
// the footer-less bytes were discarded and the committed pack survived — this is
// the scenario that found the crash-recovery premise error the Phase 4 closing
// assessment describes (reclaimSegDir deleting every previous run's packs
// because resumability was projected from an in-process log that a restart
// empties).

const livePackMagic uint64 = 0x31_4b_43_41_50_58_4c_46

// livePartitionPositions is the grid's K at these templates' d = 2 s:
// partitionDuration is max(10s, 5·d) (internal/store/partition.go), so a
// partition holds 5 positions and spans 10 s. The deadline arithmetic below
// leans on this number, so it is named once rather than divided inline.
const livePartitionPositions = 5

type packFact struct {
	Path        string  `json:"path"`
	Size        int64   `json:"size"`
	Committed   bool    `json:"committed"`
	FooterValid bool    `json:"footerValid"`
	Segments    []int64 `json:"segments"`
}

func inspectPacks(root string) ([]packFact, error) {
	paths, err := packFiles(root)
	if err != nil {
		return nil, err
	}
	facts := make([]packFact, 0, len(paths))
	for _, path := range paths {
		body, readErr := os.ReadFile(path)
		if readErr != nil {
			return nil, readErr
		}
		fact := packFact{Path: path, Size: int64(len(body))}
		if len(body) >= 24 {
			footer := body[len(body)-24:]
			count := int(binary.LittleEndian.Uint32(footer[8:12]))
			indexCRC := binary.LittleEndian.Uint32(footer[12:16])
			offset := int(binary.LittleEndian.Uint64(footer[16:24]))
			fact.Committed = binary.LittleEndian.Uint64(footer[:8]) == livePackMagic
			if fact.Committed && offset >= 0 && offset+count*24 == len(body)-24 {
				index := body[offset : len(body)-24]
				fact.FooterValid = crc32.Checksum(index, crc32.MakeTable(crc32.Castagnoli)) == indexCRC
				if fact.FooterValid {
					for at := 0; at < len(index); at += 24 {
						fact.Segments = append(fact.Segments, int64(binary.LittleEndian.Uint64(index[at:at+8])))
					}
				}
			}
		}
		facts = append(facts, fact)
	}
	return facts, nil
}

func packFiles(root string) ([]string, error) {
	var packs []string
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err == nil && !entry.IsDir() && strings.HasSuffix(path, ".pack") {
			packs = append(packs, path)
		}
		return err
	})
	return packs, err
}

// waitForEvictedSpillPosition waits until an advertised position has genuinely
// left RAM for a committed pack on disk, and returns the pack and the position.
//
// It is shared by the two scenarios that need a position the ring no longer
// holds — read-through, and the restart below — because "on disk" is the whole
// premise of both and a position that happened to still be resident would let
// either of them pass on the ring's memory rather than on the volume.
func waitForEvictedSpillPosition(t *testing.T, h *Harness) (string, Position) {
	t.Helper()
	var pack string
	var selected Position
	// 45 s, and the figure is arithmetic rather than taste. The fact this waits
	// on is a RAM eviction, and with a durable tier the ring keeps a two-partition
	// hot tail (internal/store/partition.go, hotTailPartitions), so the first
	// eviction is not the first partition roll — it is the second. Partitions are
	// K=5 segments of 2 s, a 10 s span, and they are cut on absolute grid
	// positions, so their boundaries are wall-clock instants the channel does not
	// get to choose: a channel that comes up just after a boundary waits the full
	// 10 s for its first roll and 20 s for its second. The scenario then needs an
	// advertised position two partitions behind the live one, which the 60 s
	// window this template configures still holds by then. 20 s of worst-case
	// phase, one segment duration for the position to complete, and margin is the
	// honest bound; anything under it is a deadline shorter than the earliest
	// moment the fact can exist, which is a coin flip on the phase and not a test.
	//
	// The 30 s-partition era of this deadline was 120 s, derived the same way
	// (60 + 30 + margin), and it was measured there because its predecessor, a
	// 55 s figure that looked sufficient, failed five consecutive runs on an
	// unlucky phase — the streak, not one flake, is how a phase-dependent
	// deadline presents, because consecutive runs drift only a couple of seconds
	// against the grid. See git history for those numbers. The condition is
	// unchanged: a counted eviction, a committed pack on disk, and an advertised
	// position that resolves into it; a longer deadline cannot make any of those
	// true.
	h.WaitFor(45*time.Second, "an advertised segment evicted from RAM into a committed spill pack", func() (bool, string, error) {
		packs, err := packFiles(h.tmp)
		positions, playlist, listErr := mediaPositions(h, "v1080")
		if listErr != nil {
			return false, playlist, listErr
		}
		evicted, present, metrics, metricErr := h.metric(`fluxpackr_partition_evictions_total{channel="ladder",track="v1080"}`)
		if metricErr != nil || !present || evicted == 0 {
			return false, metrics, metricErr
		}
		if len(positions) == 0 {
			return false, playlist, nil
		}
		livePartition := positions[len(positions)-1].Number / livePartitionPositions
		for _, position := range positions {
			if position.Number/livePartitionPositions > livePartition-2 {
				continue
			}
			for _, candidate := range packs {
				if filepath.Base(filepath.Dir(candidate)) != "v1080" {
					continue
				}
				partition, parseErr := strconv.ParseInt(strings.TrimSuffix(filepath.Base(candidate), ".pack"), 10, 64)
				if parseErr != nil {
					continue
				}
				if position.Number/livePartitionPositions == partition {
					pack = candidate
					selected = position
					return true, candidate, nil
				}
			}
		}
		return false, fmt.Sprintf("livePartition=%d need<=%d positions=%v packs=%v", livePartition, livePartition-2, positionNumbers(positions), packs), err
	})
	return pack, selected
}

func TestSpillReadThroughRestoresIdenticalBytes(t *testing.T) {
	t.Parallel()
	h := newHarness(t, "spill")
	waitForLive(t, h, "v1080", "a-main")
	pack, selected := waitForEvictedSpillPosition(t, h)
	body, status, err := h.get(h.public, selected.URI)
	if err != nil || status != 200 {
		t.Fatalf("baseline spill fetch status=%d err=%v", status, err)
	}
	want := sha256.Sum256(body)
	away := pack + ".away"
	if err := os.Rename(pack, away); err != nil {
		t.Fatal(err)
	}
	h.WaitFor(5*time.Second, "renamed spill pack returns 404", func() (bool, string, error) {
		body, status, err := h.get(h.public, selected.URI)
		return status == 404, fmt.Sprintf("status=%d body=%s", status, body), err
	})
	if err := os.Rename(away, pack); err != nil {
		t.Fatal(err)
	}
	h.WaitFor(5*time.Second, "restored spill pack returns identical bytes", func() (bool, string, error) {
		body, status, err := h.get(h.public, selected.URI)
		got := sha256.Sum256(body)
		return status == 200 && got == want, fmt.Sprintf("status=%d digest=%x want=%x", status, got, want), err
	})
	h.Close()
}

func TestQuotaBelowWindowReportsReducedDepth(t *testing.T) {
	t.Parallel()
	h := newHarness(t, "quota")
	waitForLive(t, h, "v1080", "a-main")
	key := `fluxpackr_spill_packs_refused_total{channel="ladder",track="v1080"}`
	var beforePositions []Position
	var beforePlaylist string
	h.WaitFor(10*time.Second, "quota client-visible baseline", func() (bool, string, error) {
		var err error
		beforePositions, beforePlaylist, err = mediaPositions(h, "v1080")
		return len(beforePositions) > 0, beforePlaylist, err
	})
	producedKey := `fluxpackr_segments_produced_total{channel="ladder",track="v1080"}`
	var baselineProduced float64
	h.WaitFor(10*time.Second, "quota production baseline", func() (bool, string, error) {
		produced, present, body, err := h.metric(producedKey)
		if present {
			baselineProduced = produced
		}
		return present, body, err
	})
	h.WaitFor(50*time.Second, "spill quota refusal", func() (bool, string, error) {
		value, present, body, err := h.metric(key)
		return present && value > 0, body, err
	})
	h.WaitFor(90*time.Second, "30 post-baseline segment completions mature the configured window", func() (bool, string, error) {
		produced, present, body, err := h.metric(producedKey)
		return present && produced-baselineProduced >= 30, fmt.Sprintf("produced=%.0f baseline=%.0f completed=%.0f\n%s", produced, baselineProduced, produced-baselineProduced, body), err
	})
	var positions []Position
	var playlist string
	var report AvailabilityReport
	var err error
	depths := make([]int, 0, 3)
	for sample := 0; sample < 3; sample++ {
		positions, playlist, err = mediaPositions(h, "v1080")
		if err != nil {
			t.Fatal(err)
		}
		report, err = ProbeAvailability(t.Context(), h.public, positions)
		requireCompleteAvailability(t, fmt.Sprintf("quota v1080 mature sample %d", sample+1), positions, report, err)
		depths = append(depths, len(positions))
		if sample < 2 {
			time.Sleep(2 * time.Second)
		}
	}
	refused, refusedPresent, metrics, metricErr := h.metric(key)
	reduced := depths[0] < 30 && depths[1] < 30 && depths[2] < 30
	if report.Plain404 != 0 || !strings.Contains(processText(h.node), "packs will be refused") || !reduced || metricErr != nil || !refusedPresent || refused <= 0 {
		dir := h.persistReport("quota-mismatch", map[string]any{"beforePlaylist": beforePlaylist, "beforePositions": beforePositions, "maturePlaylist": playlist, "maturePositions": positions, "matureDepthSamples": depths, "postBaselineCompletions": 30, "availability": report, "advertisedPositions": len(positions), "configuredPositions": 30, "refusedPacks": refused, "metrics": metrics})
		t.Fatalf("quota evidence warning=%t plain404=%d advertised=%d configured=30 reduced=%t refused=%.0f present=%t err=%v; evidence in %s", strings.Contains(processText(h.node), "packs will be refused"), report.Plain404, len(positions), reduced, refused, refusedPresent, metricErr, dir)
	}
	h.Close()
}

func TestSIGKILLMidRollDiscardsFooterlessBytesAndKeepsCommittedPacks(t *testing.T) {
	t.Parallel()
	h := newHarness(t, "spill")
	waitForLive(t, h, "v1080", "a-main")
	var before []packFact
	var committed packFact
	var openPath string
	openSizes := map[string]int64{}
	h.WaitFor(55*time.Second, "a footer-valid committed pack plus a growing footerless pack", func() (bool, string, error) {
		facts, err := inspectPacks(h.tmp)
		before = facts
		for _, fact := range facts {
			if filepath.Base(filepath.Dir(fact.Path)) != "v1080" {
				continue
			}
			if fact.FooterValid && len(fact.Segments) > 0 {
				committed = fact
			}
			if !fact.Committed && fact.Size > 0 {
				previous := openSizes[fact.Path]
				if previous > 0 && fact.Size > previous && committed.Path != "" {
					openPath = fact.Path
					return true, fmt.Sprintf("committed=%+v growing=%s %d->%d", committed, fact.Path, previous, fact.Size), nil
				}
				openSizes[fact.Path] = fact.Size
			}
		}
		return false, fmt.Sprintf("facts=%+v openSizes=%v", facts, openSizes), err
	})
	positions, _, _ := mediaPositions(h, "v1080")
	var selected Position
	for _, position := range positions {
		for _, segment := range committed.Segments {
			if position.Number == segment {
				selected = position
			}
		}
	}
	if selected.URI == "" {
		t.Fatalf("committed pack segment not advertised: pack=%+v positions=%v", committed, positionNumbers(positions))
	}
	body, status, err := h.get(h.public, selected.URI)
	if err != nil || status != 200 {
		t.Fatalf("committed baseline fetch status=%d err=%v", status, err)
	}
	digest := sha256.Sum256(body)
	h.stopNode(syscall.SIGKILL)
	h.restartNode()
	waitForLive(t, h, "v1080", "a-main")
	after, err := inspectPacks(h.tmp)
	if err != nil {
		t.Fatal(err)
	}
	footerlessGone := true
	committedPresent := false
	for _, fact := range after {
		if fact.Path == openPath {
			footerlessGone = false
		}
		if fact.Path == committed.Path && fact.FooterValid {
			committedPresent = true
		}
	}
	restored, restoredStatus, restoredErr := h.get(h.public, selected.URI)
	restoredDigest := sha256.Sum256(restored)
	if !footerlessGone || !committedPresent || restoredErr != nil || restoredStatus != 200 || restoredDigest != digest {
		dir := h.persistReport("crash-recovery-mismatch", map[string]any{"before": before, "after": after, "openPath": openPath, "committed": committed, "segment": selected, "digestBefore": fmt.Sprintf("%x", digest), "digestAfter": fmt.Sprintf("%x", restoredDigest), "statusAfter": restoredStatus, "errorAfter": fmt.Sprint(restoredErr)})
		t.Fatalf("crash recovery footerlessGone=%t committedPresent=%t status=%d digestEqual=%t err=%v; evidence in %s", footerlessGone, committedPresent, restoredStatus, restoredDigest == digest, restoredErr, dir)
	}
	h.Close()
}

// TestASpilledWindowSurvivesANodeRestart is OUT-8's other half, and it is the
// one an operator planning a rolling deploy is actually asking about:
// TestANodeRestartRepublishesTheSameGrid measured a RAM-only node losing its
// DVR window across a restart, and this is the same restart with `segdir`
// configured, where it must not.
//
// The position it holds the claim on is one the ring has already evicted, so
// "it still serves" cannot be the ring answering. The bytes are compared by
// digest rather than by status, because a 200 carrying something else is the
// failure a status check would call a pass. And the MPD's advertised
// timeShiftBufferDepth is checked alongside, because the node's claim about its
// depth and its ability to answer that claim are two facts and a restart could
// break either: a node still advertising a minute of DVR it cannot serve is the
// defect the retention floor exists to prevent, and one that quietly advertises
// less has lost the window in the only sense a player can observe.
//
// The kept-packs log line is required too. Without it the digest could match
// because the eviction had not actually happened, or because some future
// startup path re-derived the media rather than adopting what was on the
// volume; requiring the sentence names the sweep as the mechanism.
func TestASpilledWindowSurvivesANodeRestart(t *testing.T) {
	t.Parallel()
	h := newHarness(t, "spill")
	waitForLive(t, h, "v1080", "a-main")
	_, selected := waitForEvictedSpillPosition(t, h)

	body, status, err := h.get(h.public, selected.URI)
	if err != nil || status != 200 || len(body) == 0 {
		t.Fatalf("baseline spill fetch status=%d err=%v", status, err)
	}
	want := sha256.Sum256(body)
	beforeAttribute, beforeMPD := publishedGrid(t, h, "pre-restart")
	// The window spill.cue.tmpl configures, as the MPD spells it.
	const configuredDepth = `timeShiftBufferDepth="PT1M"`
	if !strings.Contains(string(beforeMPD), configuredDepth) {
		t.Fatalf("the pre-restart MPD does not advertise the configured %s\n%s", configuredDepth, beforeMPD)
	}

	h.stopNode(syscall.SIGINT)
	h.restartNode()
	waitForLive(t, h, "v1080", "a-main")

	afterAttribute, afterMPD := publishedGrid(t, h, "post-restart")
	if afterAttribute != beforeAttribute || afterAttribute != epochGridAvailabilityStartTime {
		t.Fatalf("availabilityStartTime is %s after the restart, was %s before it, want the epoch "+
			"literal %s\n%s", afterAttribute, beforeAttribute, epochGridAvailabilityStartTime, afterMPD)
	}

	restored, restoredStatus, restoredErr := h.get(h.public, selected.URI)
	restoredDigest := sha256.Sum256(restored)
	if restoredErr != nil || restoredStatus != 200 || restoredDigest != want {
		dir := h.persistReport("spill-restart-lost-window", map[string]any{
			"position": selected, "status": restoredStatus,
			"digestBefore": fmt.Sprintf("%x", want), "digestAfter": fmt.Sprintf("%x", restoredDigest),
			"error": fmt.Sprint(restoredErr), "mpd": string(afterMPD),
		})
		t.Fatalf("position %d served status=%d digestEqual=%t err=%v after a restart with segdir "+
			"configured; the committed packs are on the volume and the window must not shrink to "+
			"the live edge; evidence in %s",
			selected.Number, restoredStatus, restoredDigest == want, restoredErr, dir)
	}
	if !strings.Contains(string(afterMPD), configuredDepth) {
		t.Errorf("the post-restart MPD no longer advertises the configured %s; a node that can "+
			"still serve the depth must still claim it\n%s", configuredDepth, afterMPD)
	}
	if kept := "kept a previous run's committed packs"; !strings.Contains(processText(h.node), kept) {
		t.Errorf("the restarted node never logged %q, so the window above survived by some route "+
			"the startup sweep did not take:\n%s", kept, processText(h.node))
	}

	// And the live edge, because a node that serves its history and stopped
	// producing is not a restart anyone would accept.
	var positions []Position
	var report AvailabilityReport
	h.WaitFor(3*ladderSegmentDuration+10*time.Second, "post-restart positions that serve",
		func() (bool, string, error) {
			listed, playlist, listErr := mediaPositions(h, "v1080")
			if listErr != nil || len(listed) == 0 {
				return false, playlist, listErr
			}
			probe, probeErr := ProbeAvailability(t.Context(), h.public, listed)
			positions, report = listed, probe
			return probeErr == nil && probe.Plain404 == 0 && len(probe.Unexpected) == 0,
				fmt.Sprintf("%v probe=%+v\n%s", positionNumbers(listed), probe, playlist), probeErr
		})
	requireCompleteAvailability(t, "post-restart spill v1080", positions, report, nil)

	h.persistReport("spill-restart", map[string]any{
		"position": selected, "digest": fmt.Sprintf("%x", want),
		"availabilityStartTime": afterAttribute, "windowAfter": positionNumbers(positions),
		"availability": report,
	})
	h.Close()
}
