//go:build live

package live

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Eyevinn/hls-m3u8/m3u8"
	"github.com/Eyevinn/mp4ff/bits"
	"github.com/Eyevinn/mp4ff/mp4"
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
// the footer-less pack's whole segments were recovered and committed, its torn
// tail discarded, and the committed pack left byte for byte (dev-2261) — this is
// the scenario that found a crash-recovery premise error (reclaimSegDir
// deleting every previous run's packs because resumability was projected from
// an in-process log that a restart empties).

// livePackMagic is "FLXPACK3". A committed pack is its segments, each behind a
// marker, a free box holding the index and this footer, and an mfra last, whose
// mfro's final four bytes give the mfra's size (internal/store/mfra.go).
const livePackMagic uint64 = 0x33_4b_43_41_50_58_4c_46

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
	// MfraEntries is the tfra entries in the pack's mfra, and SyncSamples how
	// many of them point at a moof whose named sample is flagged sync.
	MfraEntries int `json:"mfraEntries"`
	SyncSamples int `json:"syncSamples"`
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
		mfraAt := len(body)
		if len(body) >= 16 && string(body[len(body)-12:len(body)-8]) == "mfro" {
			mfraAt -= int(binary.BigEndian.Uint32(body[len(body)-4:]))
		}
		if footerAt := mfraAt - 24; mfraAt < len(body) && footerAt >= 0 {
			footer := body[footerAt:mfraAt]
			count := int(binary.LittleEndian.Uint32(footer[8:12]))
			indexCRC := binary.LittleEndian.Uint32(footer[12:16])
			offset := int(binary.LittleEndian.Uint64(footer[16:24]))
			fact.Committed = binary.LittleEndian.Uint64(footer[:8]) == livePackMagic
			if fact.Committed && offset >= 8 && offset+count*24 == footerAt {
				index := body[offset:footerAt]
				fact.FooterValid = crc32.Checksum(index, crc32.MakeTable(crc32.Castagnoli)) == indexCRC
				if fact.FooterValid {
					for at := 0; at < len(index); at += 24 {
						fact.Segments = append(fact.Segments, int64(binary.LittleEndian.Uint64(index[at:at+8])))
					}
					fact.MfraEntries, fact.SyncSamples = mfraFacts(body[:offset-8], body[mfraAt:])
				}
			}
		}
		facts = append(facts, fact)
	}
	return facts, nil
}

// mfraFacts counts a pack's tfra entries, and the ones that point at a moof in
// the media whose named sample is flagged sync.
func mfraFacts(media, raw []byte) (entries, syncs int) {
	box, err := mp4.DecodeBoxSR(0, bits.NewFixedSliceReader(raw))
	mfra, isMfra := box.(*mp4.MfraBox)
	if err != nil || !isMfra {
		return 0, 0
	}
	for _, tfra := range mfra.Tfras {
		for _, entry := range tfra.Entries {
			entries++
			at := int(entry.MoofOffset)
			if at < 0 || at+8 > len(media) {
				continue
			}
			decoded, decodeErr := mp4.DecodeBoxSR(0, bits.NewFixedSliceReader(media[at:]))
			parsed, isMoof := decoded.(*mp4.MoofBox)
			if decodeErr != nil || !isMoof || entry.TrafNumber < 1 || int(entry.TrafNumber) > len(parsed.Trafs) {
				continue
			}
			traf := parsed.Trafs[entry.TrafNumber-1]
			if entry.TrunNumber < 1 || int(entry.TrunNumber) > len(traf.Truns) {
				continue
			}
			trun := traf.Truns[entry.TrunNumber-1]
			if n := int(entry.SampleNumber); n >= 1 && n <= len(trun.Samples) && trun.HasSampleFlags() &&
				!mp4.DecodeSampleFlags(trun.Samples[n-1].Flags).SampleIsNonSync {
				syncs++
			}
		}
	}
	return entries, syncs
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
//
// It returns the *newest* position that qualifies, not the oldest; the loop
// below says why.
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
		evicted, present, metrics, metricErr := h.metric(`open_origin_partition_evictions_total{channel="ladder",track="v1080"}`)
		if metricErr != nil || !present || evicted == 0 {
			return false, metrics, metricErr
		}
		if len(positions) == 0 {
			return false, playlist, nil
		}
		livePartition := positions[len(positions)-1].Number / livePartitionPositions
		// Newest-first, so the position returned is the *youngest* one the ring
		// has let go of rather than the oldest one still advertised. Both
		// satisfy "on disk, not in RAM", which is all this helper's callers ask
		// for, but they sit at opposite ends of the disk tier's own window: the
		// oldest advertised position is the one sitting exactly on the
		// retention floor, one partition roll away from being unlinked, and
		// walking the playlist forwards returned precisely that. dev-55 is what
		// that costs — a scenario holding a claim on a floor position has no
		// margin at all, so any delay between taking the claim and using it is
		// a coin flip against the next roll. Newest-first hands back a position
		// two partitions behind the live edge, which is four above the floor.
		for i := len(positions) - 1; i >= 0; i-- {
			position := positions[i]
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
	h.expectsWarning("the spill quota is smaller than the window it has to hold",
		"the quota template configures exactly that, and the reduced depth it warns about is this lane's subject")
	h.expectsCounterToMove("open_origin_spill_packs_refused_total",
		"a 1 MiB quota cannot hold the window, so the disk tier refuses packs, and this lane requires that it did")
	waitForLive(t, h, "v1080", "a-main")
	key := `open_origin_spill_packs_refused_total{channel="ladder",track="v1080"}`
	var beforePositions []Position
	var beforePlaylist string
	h.WaitFor(10*time.Second, "quota client-visible baseline", func() (bool, string, error) {
		var err error
		beforePositions, beforePlaylist, err = mediaPositions(h, "v1080")
		return len(beforePositions) > 0, beforePlaylist, err
	})
	producedKey := `open_origin_segments_produced_total{channel="ladder",track="v1080"}`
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
	h.expectsWarning("a previous run left spill packs with no commit footer",
		"this lane SIGKILLs the node mid-roll and restarts it, so the restarted node finding footerless packs is the outcome it asserts")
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
	// Every segment opens on an IDR (PKG-6), so the mfra of a committed video pack
	// holds at least one entry per segment, and each names a sync sample in the
	// moof it points at: the store's tfra (internal/store/mfra.go) read against
	// the packager's real fragments rather than a test's.
	if committed.SyncSamples < len(committed.Segments) || committed.SyncSamples != committed.MfraEntries {
		dir := h.persistReport("mfra-mismatch", map[string]any{"committed": committed})
		t.Fatalf("committed pack %s: %d of its %d mfra entries name a sync sample at a moof, over %d segments; "+
			"evidence in %s", committed.Path, committed.SyncSamples, committed.MfraEntries, len(committed.Segments), dir)
	}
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
	if _, named := packPartitionOf(openPath, "v1080"); !named {
		t.Fatalf("the open pack %s is not named {partition}.pack under v1080", openPath)
	}
	// The positions each track had listed, read as the last thing before the
	// signal: what the bound below is measured against, on every track the
	// template declares, since a crash costs each track its own open pack.
	tracks := []string{"v1080", "a-main"}
	listedAtKill := map[string][]Position{}
	for _, track := range tracks {
		listed, playlist, listErr := mediaPositions(h, track)
		if listErr != nil {
			t.Fatalf("no %s media playlist at the signal: %v\n%s", track, listErr, playlist)
		}
		listedAtKill[track] = listed
	}
	h.stopNode(syscall.SIGKILL)
	atDeath, err := inspectPacks(h.tmp)
	if err != nil {
		t.Fatal(err)
	}
	digestsAtDeath := map[string][32]byte{}
	for _, fact := range atDeath {
		if fact.Path == openPath && fact.Committed {
			t.Fatalf("the pack %s rolled before the kill landed, so there is no footerless pack to recover", openPath)
		}
		if fact.FooterValid {
			body, readErr := os.ReadFile(fact.Path)
			if readErr != nil {
				t.Fatal(readErr)
			}
			digestsAtDeath[fact.Path] = sha256.Sum256(body)
		}
	}
	h.restartNode()
	waitForLive(t, h, "v1080", "a-main")
	after, err := inspectPacks(h.tmp)
	if err != nil {
		t.Fatal(err)
	}
	byPath := map[string]packFact{}
	for _, fact := range after {
		byPath[fact.Path] = fact
	}

	// Each track's open pack at the kill: committed after the start with every
	// whole segment, or, for a pack the kill caught before its first segment
	// was whole, gone. Either way the track lost at most its highest listed
	// position inside that partition (lostToTheKill). v1080's is the pack this
	// lane watched grow, so it has to have recovered something.
	var failures []string
	measured := 0
	for _, open := range atDeath {
		track := filepath.Base(filepath.Dir(open.Path))
		partition, named := packPartitionOf(open.Path, track)
		if open.Committed || open.Size == 0 || !named || !slices.Contains(tracks, track) {
			continue
		}
		recovered, present := byPath[open.Path]
		lost, bounded := lostToTheKill(listedAtKill[track], partition, recovered.Segments)
		switch {
		case present && !recovered.FooterValid:
			failures = append(failures, fmt.Sprintf("%s is still footerless after the start", open.Path))
		case open.Path == openPath && len(recovered.Segments) == 0:
			failures = append(failures, fmt.Sprintf("%s recovered no segment", open.Path))
		case !bounded:
			failures = append(failures, fmt.Sprintf("%s: of partition %d's listed positions %v the kill lost %v, "+
				"and a crash loses at most the highest", track, partition, positionNumbers(listedAtKill[track]), lost))
		}
		measured++
	}
	// A track always has an open pack once it has written: the previous one
	// stays open until the next partition's first segment rolls it.
	if measured != len(tracks) {
		failures = append(failures, fmt.Sprintf("%d open packs at the kill for the %d tracks %v", measured, len(tracks), tracks))
	}
	// Every committed byte unchanged: each pack that carried a footer at the
	// kill and is still on the volume is the same file.
	for path, want := range digestsAtDeath {
		if _, present := byPath[path]; !present {
			continue
		}
		body, _ := os.ReadFile(path)
		if sha256.Sum256(body) != want {
			failures = append(failures, fmt.Sprintf("the committed pack %s changed across the restart", path))
		}
	}
	if _, present := byPath[committed.Path]; !present {
		failures = append(failures, fmt.Sprintf("the committed pack %s is gone", committed.Path))
	}
	restored, restoredStatus, restoredErr := h.get(h.public, selected.URI)
	restoredDigest := sha256.Sum256(restored)
	if len(failures) > 0 || restoredErr != nil || restoredStatus != 200 || restoredDigest != digest {
		listed := map[string][]int64{}
		for track, positions := range listedAtKill {
			listed[track] = positionNumbers(positions)
		}
		dir := h.persistReport("crash-recovery-mismatch", map[string]any{"before": before, "atDeath": atDeath, "after": after, "openPath": openPath, "listedAtKill": listed, "failures": failures, "committed": committed, "segment": selected, "digestBefore": fmt.Sprintf("%x", digest), "digestAfter": fmt.Sprintf("%x", restoredDigest), "statusAfter": restoredStatus, "errorAfter": fmt.Sprint(restoredErr)})
		t.Fatalf("crash recovery (dev-2261): %v; baseline segment status=%d digestEqual=%t err=%v; evidence in %s",
			failures, restoredStatus, restoredDigest == digest, restoredErr, dir)
	}
	h.Close()
}

// lostToTheKill is the positions a killed run had listed inside one partition
// that the next start's recovery did not keep, against the pack's own index read
// back off the volume. A position is readable once complete and is handed to
// the disk tier a moment later (internal/store/memory.go, CompleteSegment), so a
// kill loses at most one listed position, the highest; the other one a crash
// costs, the position being built, was never listed (dev-2261). bounded says the
// loss is within that.
func lostToTheKill(listed []Position, partition int64, recovered []int64) (lost []int64, bounded bool) {
	var highest int64 = -1
	for _, position := range listed {
		if position.Gap || position.Number/livePartitionPositions != partition {
			continue
		}
		highest = max(highest, position.Number)
		if !slices.Contains(recovered, position.Number) {
			lost = append(lost, position.Number)
		}
	}
	return lost, len(lost) == 0 || len(lost) == 1 && lost[0] == highest
}

// digestWindow fetches every non-gap position a track's media playlist lists and
// returns their content hashes by grid position. It is the baseline the restart
// is measured against: OUT-8's claim is that the bytes behind the URLs already
// in flight still exist, and "exist" means the same bytes, for the whole window
// rather than for a sample of one.
func digestWindow(t *testing.T, h *Harness, track string) map[int64][32]byte {
	t.Helper()

	listed, playlist, err := mediaPositions(h, track)
	if err != nil || len(listed) == 0 {
		t.Fatalf("no media playlist to digest before the restart: %v\n%s", err, playlist)
	}
	digests := make(map[int64][32]byte, len(listed))
	for _, position := range listed {
		if position.Gap {
			continue
		}
		body, status, getErr := h.get(h.public, position.URI)
		if getErr != nil || status != 200 || len(body) == 0 {
			t.Fatalf("position %d of the pre-restart window fetched status=%d err=%v; the baseline "+
				"has to be a window that serves, or the comparison after the restart proves nothing",
				position.Number, status, getErr)
		}
		digests[position.Number] = sha256.Sum256(body)
	}
	return digests
}

// pdtPerPosition is the instant a media playlist dates each position it lists
// at: its EXT-X-PROGRAM-DATE-TIME, or the last one plus the EXTINFs between.
func pdtPerPosition(t *testing.T, playlist string) map[int64]time.Time {
	t.Helper()

	decoded, kind, err := m3u8.DecodeFrom(strings.NewReader(playlist), false)
	if err != nil || kind != m3u8.MEDIA {
		t.Fatalf("parsing a media playlist for its dates: %v\n%s", err, playlist)
	}
	out := map[int64]time.Time{}
	var at time.Time
	for _, segment := range decoded.(*m3u8.MediaPlaylist).Segments {
		if segment == nil {
			continue
		}
		if !segment.ProgramDateTime.IsZero() {
			at = segment.ProgramDateTime
		}
		if !at.IsZero() {
			out[int64(segment.SeqId)] = at
			at = at.Add(time.Duration(math.Round(segment.Duration*1000)) * time.Millisecond)
		}
	}
	return out
}

// TestASpilledWindowSurvivesANodeRestart is OUT-8's other half, and it is the
// one an operator planning a rolling deploy is actually asking about:
// TestANodeRestartRepublishesTheSameGrid measured a RAM-only node losing its
// DVR window across a restart, and this is the same restart with `segdir`
// configured, where the bytes must survive it.
//
// The position it holds the claim on is one the ring has already evicted, so
// "it still serves" cannot be the ring answering. The bytes are compared by
// digest rather than by status, because a 200 carrying something else is the
// failure a status check would call a pass.
//
// What `segdir` guarantees used to be that the bytes survive and not that the
// advertised seekable window does — dev-39's decision, because the depth was real
// only for the positions the startup sweep actually adopted and
// @timeShiftBufferDepth has no way to say "this much, but only here". **dev-119
// reversed that half**: the resumed Configuration's numbering begins at the
// oldest position the volume holds and every hole is a closed missing span, so
// the timeline says the sentence the attribute could not, and both documents
// advertise the window the packs are actually in. So the MPD is measured twice
// here rather than once. Before the restart it must advertise the whole
// configured minute — the node has been up longer than its window, and a clamp
// that cost a running node its DVR would be a worse defect than the one dev-39
// reported. After it, the depth must still reach the position digested below,
// which must serve its identical bytes by URL; the playlist beside it must begin
// at a position the previous run listed, not a gap, and must list the digested
// position too while it is inside hlsWindow (dev-1018); every position it lists
// that was listed before the restart must serve the identical bytes, and the
// two documents must describe one window.
//
// The kept-packs log line is required too. Without it the digest could match
// because the eviction had not actually happened, or because some future
// startup path re-derived the media rather than adopting what was on the
// volume; requiring the sentence names the sweep as the mechanism.
//
// **The claim is taken last, a moment before the stop, and that ordering is the
// scenario rather than a detail of how it is written.** What is being measured
// is a restart, so the interval between "this position serves" and "the node is
// gone" has to be short enough that nothing else can account for a later 404.
// It was not. The claim used to be taken as soon as a position had been evicted
// into a committed pack, which is about twenty seconds in and is always the
// *first* partition the run wrote — and the two depth readings above then hold
// the node up for another forty-odd seconds, which is longer than the sixty
// second window this template configures. The spill tier keeps
// residentPartitions(60s, 2s, 5) = ceil(60/10) + 1 = 7 partitions, so its floor
// is `current - 6` and a pack is unlinked once the live partition stands seven
// above it. Measured over nine runs, the live partition stood exactly six above
// the claimed one in eight of them and seven in the remaining one, decided by
// nothing but where the run happened to start against the wall-clock grid — and
// that one run reported ordinary time-based eviction, in the still-running first
// node, as a restart losing the window (dev-55). Taken here the position is two
// partitions behind the live edge at the stop, four inside the floor, and the
// restart is the only thing standing between the two fetches.
//
// The takeover arm (ADR-0017, dev-2264) replaces the stop and the start with serve
// --takeover beside the running node, and claims more: the running node seals
// at a boundary and the taker carries on from the next position with what was
// forwarded to it, so no position after the takeover is a gap and the MPD
// opens no new Period, on top of everything the restart is held to.
func TestASpilledWindowSurvivesANodeRestart(t *testing.T) {
	t.Parallel()
	for _, arm := range []string{"restart", "takeover"} {
		t.Run(arm, func(t *testing.T) {
			t.Parallel()
			spilledWindowSurvives(t, arm == "takeover")
		})
	}
}

func spilledWindowSurvives(t *testing.T, takeover bool) {
	h := newHarness(t, "spill")
	waitForLive(t, h, "v1080", "a-main")
	// The negative case, and the one that would silently cost every running node
	// its DVR if the clamp below never released: a process that has been up
	// longer than the window it is configured with advertises that window in
	// full. It is waited for rather than asserted outright because this node has
	// only just come up — the depth climbs to the configured minute as the
	// process passes it, and stops there.
	const configuredDepth = `timeShiftBufferDepth="PT1M"`
	h.WaitFor(75*time.Second, "a node older than its configured window advertising all of it",
		func() (bool, string, error) {
			document, status, getErr := h.get(h.public, h.publicBase+"/channels/ladder/dash/manifest.mpd")
			if getErr != nil || status != 200 {
				return false, fmt.Sprintf("mpd status=%d", status), getErr
			}
			return strings.Contains(string(document), configuredDepth), string(document), nil
		})
	// And it stays there, which is a second claim and not a restatement. The
	// configured window is a *ceiling*: a clamp that narrowed the depth to this
	// process's age and never released would sail through the wait above on the
	// single poll where that age happened to be a minute, and go on climbing.
	// Measured: without this second read, that mutation passes. So the depth is
	// read again with the live edge demonstrably moved, which is what tells a
	// ceiling from a coincidence.
	settled, playlist, err := mediaPositions(h, "v1080")
	if err != nil || len(settled) == 0 {
		t.Fatalf("no pre-restart media playlist to time the second reading against: %v\n%s", err, playlist)
	}
	edge := settled[len(settled)-1].Number
	h.WaitFor(3*ladderSegmentDuration+10*time.Second, "three more positions past the configured window",
		func() (bool, string, error) {
			listed, body, listErr := mediaPositions(h, "v1080")
			if listErr != nil || len(listed) == 0 {
				return false, body, listErr
			}
			return listed[len(listed)-1].Number >= edge+3, body, nil
		})
	if _, document := publishedGrid(t, h, "pre-restart-settled"); !strings.Contains(string(document), configuredDepth) {
		t.Fatalf("the depth left the configured %s three positions after reaching it; a configured "+
			"window is a ceiling and this one is still climbing\n%s", configuredDepth, document)
	}

	requireOneAdvertisedWindow(t, h, "pre-restart")

	beforeAttribute, beforeMPD := publishedGrid(t, h, "pre-restart")

	// The claim, on the far side of every reading above rather than before them:
	// see the ordering argument in this test's own comment. Nothing may wait
	// between here and the stop.
	_, selected := waitForEvictedSpillPosition(t, h)
	body, status, err := h.get(h.public, selected.URI)
	if err != nil || status != 200 || len(body) == 0 {
		t.Fatalf("baseline spill fetch of %d status=%d err=%v", selected.Number, status, err)
	}
	want := sha256.Sum256(body)

	// And the whole window beside it, because "the bytes survive" is a claim
	// about every position a client may seek to and not only about the one this
	// test picked. A resumed run that served *different* bytes for the other
	// twenty-nine — a namespace reused for another grid, a pack rebuilt over the
	// one that was there — passes every status check in this file. Thirty local
	// fetches cost a fraction of a second, which is what keeps this inside the
	// window the ordering argument above reserves for the stop.
	digestsBefore := digestWindow(t, h, "v1080")
	_, playlistBefore, err := mediaPositions(h, "v1080")
	if err != nil {
		t.Fatalf("reading the pre-restart media playlist: %v\n%s", err, playlistBefore)
	}

	running, runningLogged := h.node, len(processText(h.node))
	if takeover {
		h.takeOverNode()
	} else {
		h.stopNode(syscall.SIGINT)
		h.restartNode()
	}
	waitForLive(t, h, "v1080", "a-main")
	// The feed is steady across the takeover, so no position is concealed: not
	// the one in flight at the seal, which the taker cuts whole and the
	// exiting node no longer writes or logs once it has handed the log over
	// (dev-2389), nor any the taker packages. Every row either process appends is
	// logged, so the two logs hold every row segments_concealed is counted from.
	const concealedRow = "type=segment.concealed"
	if exiting, taker := processText(running)[runningLogged:], processText(h.node); takeover &&
		(strings.Contains(exiting, concealedRow) || strings.Contains(taker, concealedRow)) {
		t.Errorf("a position was concealed across a takeover of a steady feed: the exiting node logged %d "+
			"segment.concealed rows from the takeover on, the taker %d; the taker cuts the position in "+
			"flight at the seal whole, so segments_concealed does not move (dev-2389)\nexiting node:\n%s\ntaker:\n%s",
			strings.Count(exiting, concealedRow), strings.Count(taker, concealedRow), exiting, taker)
	}

	afterAttribute, afterMPD := publishedGrid(t, h, "post-restart")
	if before, after := strings.Count(string(beforeMPD), "<Period"), strings.Count(string(afterMPD), "<Period"); takeover && after > before {
		t.Errorf("the MPD lists %d Periods after the takeover and %d before it; the taker carries on the "+
			"running node's Interval, so it opens none (dev-2264)\n%s", after, before, afterMPD)
	}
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
	// The namespace, which is what decides whether the bytes above are reachable
	// by anyone who was not already holding a URL. A restart that changed nothing
	// resumes its ConfigID (dev-116), so the init the playlist points a *new* client
	// at is the one the surviving packs were written under — `../1/…`. Before the
	// resumption record this said `../2/…` and the whole of the previous window,
	// still on the volume and still serving, was addressed by nothing any client
	// could be told about.
	listedAfter, playlistAfter, playlistErr := mediaPositions(h, "v1080")
	if playlistErr != nil {
		t.Fatalf("reading the post-restart media playlist: %v\n%s", playlistErr, playlistAfter)
	}
	const resumedMap = `EXT-X-MAP:URI="../1/v1080/init-1.mp4"`
	if !strings.Contains(playlistAfter, resumedMap) {
		t.Errorf("the post-restart playlist does not carry %s; the declaration did not change "+
			"across this restart, so the run continues in the namespace the surviving packs are "+
			"under — a new namespace here is the previous window stranded behind an init nothing "+
			"advertises (dev-116)\n%s", resumedMap, playlistAfter)
	}

	// dev-119, and the reading this test used to make in the opposite direction.
	// The position fetched above is one the ring had already evicted before the
	// stop, so a playlist that lists it is listing media only the volume can
	// serve — which is the whole of the claim: the window is advertised, not
	// merely reachable by a URL somebody kept.
	//
	// Since dev-1018 the playlist lists hlsWindow of the window, and the position
	// above is 6 to 10 behind the edge at the stop, so whether it is still
	// inside the cap afterwards depends on how long the restart took. The claim
	// is therefore carried by the playlist's oldest position: every position the
	// previous run listed is served off the volume after a restart, because the
	// new process's ring holds none of them, so a resumed playlist whose oldest
	// entry is one the previous run listed, not a gap, is the window advertised
	// off the volume (its bytes are held identical by the loop below). The
	// position above is required in the playlist only while it is inside the
	// cap by more than the two positions of slack requireOneAdvertisedWindow
	// allows; past it, the by-URL byte check above is the decision's "older
	// than the cap but inside window is still served by URL".
	if oldest := listedAfter[0]; oldest.Gap {
		t.Errorf("the post-restart playlist begins with a gap at position %d; the oldest position "+
			"it lists is one the previous run listed, and the volume holds it (dev-119)\n%s",
			oldest.Number, playlistAfter)
	} else if _, held := digestsBefore[oldest.Number]; !held {
		t.Errorf("the post-restart playlist begins at position %d, which the previous run never "+
			"listed (it listed %v); a resumed run that begins past the previous window leaves "+
			"it listed by nobody (dev-119)\n%s", oldest.Number, slices.Sorted(maps.Keys(digestsBefore)),
			playlistAfter)
	}
	capAfter := min(advertisedDepth(t, afterMPD), scenarioHLSWindow(t, h))
	capReach := listedAfter[len(listedAfter)-1].Number + 1 -
		int64((capAfter+ladderSegmentDuration-1)/ladderSegmentDuration)
	var adopted Position
	for _, position := range listedAfter {
		if position.Number == selected.Number {
			adopted = position
		}
	}
	switch {
	case selected.Number < capReach+2:
		t.Logf("position %d is past the post-restart playlist's hlsWindow (it reaches back to %d), "+
			"so only its by-URL bytes are held", selected.Number, capReach)
	case adopted.URI == "":
		t.Errorf("the post-restart playlist lists %v and not position %d, which the volume holds "+
			"in a committed pack and which served byte-identical a moment ago; a resumed run that "+
			"begins at the live edge leaves the whole previous window listed by nobody (dev-119)\n%s",
			positionNumbers(listedAfter), selected.Number, playlistAfter)
	case adopted.Gap:
		t.Errorf("the post-restart playlist marks position %d a gap, and it is media the volume "+
			"holds and the origin serves; a gap over bytes that are there tells a client to skip "+
			"a rendition it could have played (dev-119)\n%s", selected.Number, playlistAfter)
	}
	// The outage, which on a graceful restart this fast is often nothing at all:
	// the drain seals the partition it was filling (dev-57), so the previous run's
	// last position is committed and this run's first is the next one. How many
	// positions it costs is a measurement rather than a claim — what is asserted
	// is that whatever it costs is *listed honestly*. The run has to be
	// contiguous, because a media sequence number is a grid position only while
	// it is; and requireCompleteAvailability below requires every listed position
	// to fetch unless it is flagged a gap, which is what would fail if an outage
	// were advertised as media.
	gaps := 0
	for i, position := range listedAfter {
		if position.Gap {
			gaps++
		}
		if want := listedAfter[0].Number + int64(i); position.Number != want {
			t.Fatalf("the post-restart playlist lists position %d where %d belongs; the window the "+
				"volume kept, the outage and this run's own positions are one run, or the media "+
				"sequence stops meaning the grid position (dev-119)\n%s",
				position.Number, want, playlistAfter)
		}
	}
	// Byte-identity across the restart, over every position that was listed
	// before it and is listed still. A position that has left the window in
	// between is not a failure — the window slid — and a position that arrived
	// after the restart has no "before" to be identical to.
	compared := 0
	for _, position := range listedAfter {
		before, held := digestsBefore[position.Number]
		if !held || position.Gap {
			continue
		}
		after, afterStatus, afterErr := h.get(h.public, position.URI)
		digest := sha256.Sum256(after)
		if afterErr != nil || afterStatus != 200 || digest != before {
			dir := h.persistReport("spill-restart-changed-bytes", map[string]any{
				"position": position, "status": afterStatus,
				"digestBefore": fmt.Sprintf("%x", before), "digestAfter": fmt.Sprintf("%x", digest),
				"error": fmt.Sprint(afterErr),
			})
			t.Fatalf("position %d served status=%d digestEqual=%t err=%v after the restart; every "+
				"position this playlist lists off the volume has to be the bytes the previous run "+
				"committed there, or the window is advertised over media that changed under a URL "+
				"a player and a CDN are still holding; evidence in %s",
				position.Number, afterStatus, digest == before, afterErr, dir)
		}
		compared++
	}
	if compared < len(digestsBefore)/2 {
		t.Errorf("only %d of the %d positions digested before the restart were still listed after "+
			"it; this assertion is meant to cover the window the volume kept, and it covered "+
			"almost none of it", compared, len(digestsBefore))
	}

	// A plain restart keeps the anchor (dev-2260). The feeder runs on through
	// the restart, so its timestamps continue, and the restarted node adopts the
	// map its log left rather than snapping a new one. Every position listed on
	// both sides carries the PDT it did, its grid instant. On this epoch grid a
	// PDT is the position's alone (internal/hls/media.go), so a moved map shows
	// as the EXT-X-DISCONTINUITY the renderer draws where the resumed Interval's
	// map is not the one before it (timing.SameMap): there must be none.
	pdtBefore, pdtAfter := pdtPerPosition(t, playlistBefore), pdtPerPosition(t, playlistAfter)
	dated := 0
	for number, after := range pdtAfter {
		grid := time.Unix(0, 0).Add(time.Duration(number) * ladderSegmentDuration)
		if before, listed := pdtBefore[number]; (listed && !before.Equal(after)) || !after.Equal(grid) {
			t.Errorf("position %d is dated %s after the restart and %s before it (listed %t), want its "+
				"grid instant %s\nbefore:\n%s\nafter:\n%s", number, after.UTC(), before.UTC(), listed,
				grid.UTC(), playlistBefore, playlistAfter)
		} else if listed {
			dated++
		}
	}
	if dated < len(digestsBefore)/2 {
		t.Errorf("only %d positions were dated on both sides of the restart, of %d digested before it",
			dated, len(digestsBefore))
	}
	if marks := strings.Count(playlistAfter, "#EXT-X-DISCONTINUITY\n"); marks != 0 {
		t.Errorf("the post-restart playlist lists %d EXT-X-DISCONTINUITY; the feed ran on through the "+
			"restart, so the resumed Interval keeps the map its log left and draws no boundary "+
			"(dev-2260)\n%s", marks, playlistAfter)
	}
	// Neither reading above tells a kept anchor from one derived again: a
	// derivation snaps onto the same map unless the first IDR's arrival crossed
	// into another cell, which a steady feed rarely does (3 of 84 cold starts,
	// dev-2260's draft). So the node's own sentence names the mechanism, as the
	// kept-packs line below does for the window (dev-2260's probe went green
	// without it).
	if kept := "kept the anchor the channel's log left"; !strings.Contains(processText(h.node), kept) {
		t.Errorf("the restarted node never logged %q, so its anchor was derived again rather than "+
			"kept from the log the previous run left (dev-2260):\n%s", kept, processText(h.node))
	}

	depth := advertisedDepth(t, afterMPD)
	edgeAfter := listedAfter[len(listedAfter)-1].Number
	reach := edgeAfter + 1 - int64((depth+ladderSegmentDuration-1)/ladderSegmentDuration)
	if depth < ladderSegmentDuration || reach > selected.Number {
		t.Errorf("the post-restart MPD advertises %v of depth, which reaches back to position %d, "+
			"and the playlist beside it lists position %d off the volume; the two documents "+
			"describe one segment set, so the depth has to cover what the playlist lists "+
			"(dev-39, dev-119)\n%s", depth, reach, selected.Number, afterMPD)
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
	requireOneAdvertisedWindow(t, h, "post-restart")
	if takeover {
		for _, listed := range [][]Position{listedAfter, positions} {
			if gapped := gapNumbers(listed); len(gapped) != 0 {
				t.Errorf("positions %v are gaps after the takeover; the running node sealed at a boundary "+
					"and the taker read on from it with what was forwarded, so none is lost (dev-2264)\n%v",
					gapped, positionNumbers(listed))
			}
		}
	}

	// The measurement dev-119 asks for, written where a controller can read it back
	// off the run rather than off a screenshot of one: how deep the window was
	// before the restart, how deep it is after, and how much of it the outage
	// took — in positions and in seconds, because an operator reads one and the
	// grid is stated in the other.
	beforeDepth := advertisedDepth(t, beforeMPD)
	h.persistReport("spill-restart", map[string]any{
		"position": selected, "digest": fmt.Sprintf("%x", want),
		"availabilityStartTime": afterAttribute, "windowAfter": positionNumbers(positions),
		"availability":            report,
		"depthBeforeRestart":      beforeDepth.String(),
		"depthAfterRestart":       depth.String(),
		"gapPositionsAfter":       gaps,
		"gapSecondsAfter":         (time.Duration(gaps) * ladderSegmentDuration).String(),
		"windowAfterPositions":    len(listedAfter),
		"positionsDigestedBefore": len(digestsBefore),
		"positionsByteIdentical":  compared,
		"adoptedFrom":             listedAfter[0].Number,
		"liveEdgeAfter":           edgeAfter,
	})
	h.Close()
}

// TestARemovedChannelsPacksLeaveTheVolumeOneWindowLater is dev-568 on a real node:
// a channel a reapply removes writes nothing more, and before the fix nothing
// swept its namespaces again, so its packs stayed on the volume — and against
// the quota — until the process exited. Now the node clock sweeps them with the
// window the channel last ran with, so they stay through that window, for a
// view pinned inside it, and leave after it.
//
// The window is first cut to 20 s, a live field, so the lane waits a third of
// what the template's minute would cost: resident is ceil(20/10)+1 = 3
// partitions, so the release lands between 20 and 30 s after the last segment
// ended, plus up to the 10 s sweep cadence.
func TestARemovedChannelsPacksLeaveTheVolumeOneWindowLater(t *testing.T) {
	const window = 20 * time.Second
	h := newHarness(t, "spill")
	waitForLive(t, h, "v1080", "a-main")

	before, err := os.ReadFile(h.configPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(before), `window: "60s"`) {
		t.Fatalf("the spill scenario no longer declares a 60s window; this test edits that field:\n%s", before)
	}
	_, tag, _ := controlConfig(t, h)
	status, body := controlPut(t, h, "/api/config", tag,
		[]byte(strings.ReplaceAll(string(before), `window: "60s"`, `window: "20s"`)))
	if status != 200 || planAction(t, body) != "update" {
		t.Fatalf("PUT /api/config with a 20s window = %d, want 200 and an update: %s", status, body)
	}

	channelPacks := func() ([]string, error) {
		packs, err := packFiles(filepath.Join(h.tmp, "ladder"))
		if os.IsNotExist(err) {
			return nil, nil
		}
		return packs, err
	}
	h.WaitFor(30*time.Second, "a committed pack of the ladder on the volume", func() (bool, string, error) {
		facts, err := inspectPacks(filepath.Join(h.tmp, "ladder"))
		for _, fact := range facts {
			if fact.Committed {
				return true, fact.Path, err
			}
		}
		return false, fmt.Sprintf("%+v", facts), err
	})

	written, err := os.ReadFile(h.configPath)
	if err != nil {
		t.Fatal(err)
	}
	at := strings.Index(string(written), "channels:")
	if at < 0 {
		t.Fatalf("the written document declares no channels:\n%s", written)
	}
	_, tag, _ = controlConfig(t, h)
	status, body = controlPut(t, h, "/api/config", tag, append(written[:at:at], "channels: {}\n"...))
	if status != 200 || planAction(t, body) != "stop" {
		t.Fatalf("PUT /api/config without the channel = %d, want 200 and a stop: %s", status, body)
	}
	removed := time.Now()
	if packs, err := channelPacks(); err != nil || len(packs) == 0 {
		t.Fatalf("the removed channel's packs were gone at once (%v, %v): a view pinned inside the "+
			"window has nothing to read", packs, err)
	}

	var gone time.Duration
	h.WaitFor(window+2*10*time.Second+10*time.Second+15*time.Second,
		"the removed channel's packs leave the volume", func() (bool, string, error) {
			packs, err := channelPacks()
			gone = time.Since(removed)
			return err == nil && len(packs) == 0, fmt.Sprintf("%s after the removal: %v", gone.Round(time.Second), packs), err
		})
	// The last segment ended no later than the removal and at most a segment
	// and the stop's own latency before it, so a release on the channel's own
	// window is at least ~17 s after it. A zero window — the live snapshot's
	// answer for a channel it no longer declares — would release at the first
	// sweep, inside 10 s.
	if gone < 15*time.Second {
		t.Errorf("the removed channel's packs left %s after the removal, inside its %s window", gone, window)
	}
}

// gapNumbers is the positions listed marked a gap.
func gapNumbers(listed []Position) []int64 {
	var gapped []int64
	for _, position := range listed {
		if position.Gap {
			gapped = append(gapped, position.Number)
		}
	}
	return gapped
}
