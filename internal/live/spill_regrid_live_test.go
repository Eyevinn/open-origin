//go:build live

package live

import (
	"bytes"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// This file is dev-602's lane: a spill node restarted over its committed packs,
// resumed, and then reloaded onto a longer segmentDuration. The previous run's
// packs are kept for the resumed Configuration and unlinked when its window
// passes them, and the floor that unlink raised was a partition number on the
// 2 s grid. Read on the 4 s grid of the Configuration the reload minted, it
// stood above every partition that Configuration had, and both renderers
// listed the RAM tail of its window, about half of it, for the life of the
// process.

var spilledTrackSegment = regexp.MustCompile(`/([0-9]+)/v1080/([0-9]+)\.m4s$`)

// TestASpilledWindowKeepsItsDepthAfterARestartAndASegmentDurationReload
// restarts the spill node, reloads it from d = 2 s to 4 s once it has resumed,
// and, after the resumed Configuration's kept packs have left the volume,
// requires the reloaded Configuration's playlist to list its whole window and
// to go on listing it while the live edge moves.
func TestASpilledWindowKeepsItsDepthAfterARestartAndASegmentDurationReload(t *testing.T) {
	t.Parallel()
	const (
		window = 60 * time.Second // the spill scenario's
		before = 2 * time.Second  // its segmentDuration
		after  = 4 * time.Second  // the one the lane reloads onto
		// partition is the spill tier's pack at the first d, max(10 s, 5·d).
		partition = 10 * time.Second
	)
	h := newHarness(t, "spill")
	h.expectsDiscards("sink", "the reload restarts the channel on a new segment duration: units past the old "+
		"generation's stop boundary and below the new one's handover are dropped: 287 units in one full run "+
		"and 0 in the two before it")
	h.expectsDiscards("ts-ingest", "the reload cancels the channel's UDP branch with the feed running, so a "+
		"branch caught holding a datagram's units the trunk had not yet taken counts them on its door (dev-827)")
	waitForLive(t, h, "v1080", "a-main")

	// Committed packs for the restart to keep: two whole partitions, so at
	// least one has rolled whatever the phase of the start.
	var resumed int64
	h.WaitFor(2*window, "v1080.m3u8 listing two partitions of the first run", func() (bool, string, error) {
		positions, body, err := mediaPositions(h, "v1080")
		if err != nil || len(positions) == 0 {
			return false, body, err
		}
		resumed, _ = spilledConfiguration(positions[len(positions)-1].URI)
		return time.Duration(len(positions))*before >= 2*partition+before, body, nil
	})

	h.stopNode(syscall.SIGINT)
	kept, err := filepath.Glob(filepath.Join(h.tmp, "ladder", strconv.FormatInt(resumed, 10), "v1080", "*.pack"))
	if err != nil || len(kept) == 0 {
		t.Fatalf("the first run left no committed v1080 packs under Configuration %d for the restart to keep: %v",
			resumed, err)
	}
	h.restartNode()
	waitForLive(t, h, "v1080", "a-main")
	h.WaitFor(3*before, "the restarted node listing the Configuration it resumed", func() (bool, string, error) {
		positions, body, err := mediaPositions(h, "v1080")
		if err != nil || len(positions) == 0 {
			return false, body, err
		}
		id, _ := spilledConfiguration(positions[len(positions)-1].URI)
		return id == resumed, fmt.Sprintf("newest position under Configuration %d, before the restart %d\n%s",
			id, resumed, body), nil
	})

	document, err := os.ReadFile(h.configPath)
	if err != nil {
		t.Fatalf("reading the scenario document: %v", err)
	}
	stated := fmt.Sprintf("segmentDuration: %q", before.String())
	if !bytes.Contains(document, []byte(stated)) {
		t.Fatalf("the spill scenario no longer declares %s; this lane edits that field:\n%s", stated, document)
	}
	if err = os.WriteFile(h.configPath, bytes.ReplaceAll(document, []byte(stated),
		[]byte(fmt.Sprintf("segmentDuration: %q", after.String()))), 0o600); err != nil {
		t.Fatal(err)
	}
	if err = h.node.cmd.Process.Signal(syscall.SIGHUP); err != nil {
		t.Fatalf("signalling the node: %v", err)
	}
	h.WaitFor(30*time.Second, "a reapply that rebuilds the channel", func() (bool, string, error) {
		log := processText(h.node)
		return strings.Contains(log, "rebuilt=1"), tail(log), nil
	})

	// The reloaded Configuration's listed span, and the newest position it
	// lists: every position above the resumed one is the reload's.
	listed := func() (span time.Duration, newest int64, body string, err error) {
		positions, body, err := mediaPositions(h, "v1080")
		if err != nil {
			return 0, 0, body, err
		}
		for _, position := range positions {
			if id, ok := spilledConfiguration(position.URI); ok && id > resumed && !position.Gap {
				span += after
				newest = position.Number
			}
		}
		return span, newest, body, nil
	}

	// The resumed Configuration's window passes the kept packs about a minute
	// after the restart, on a sweep the reloaded Configuration's rolls run, and
	// the reloaded one needs its whole window to list it. Both have to hold at
	// once: a floor read on the wrong grid collapses the span to the RAM tail
	// the moment the kept packs go, and it never comes back.
	var edge int64
	h.WaitFor(2*window+2*partition, "the kept packs off the volume and the reloaded Configuration "+
		"listing its window", func() (bool, string, error) {
		var left []string
		for _, path := range kept {
			if _, statErr := os.Stat(path); statErr == nil {
				left = append(left, filepath.Base(path))
			}
		}
		span, newest, body, err := listed()
		edge = newest
		return len(left) == 0 && span >= window-after,
			fmt.Sprintf("kept packs still on the volume: %v; reloaded span %s, want at least %s (dev-602)\n%s",
				left, span, window-after, body), err
	})

	// And it stays listed while the live edge moves three positions on.
	var shrank []string
	h.WaitFor(6*after, "the live edge three positions on", func() (bool, string, error) {
		span, newest, body, err := listed()
		if err != nil {
			return false, body, err
		}
		if span < window-after {
			shrank = append(shrank, fmt.Sprintf("%s at position %d", span, newest))
		}
		return newest >= edge+3, fmt.Sprintf("newest %d, from %d", newest, edge), nil
	})
	if len(shrank) > 0 {
		t.Errorf("after the kept packs left, the reloaded Configuration's listed span fell below %s: %v; "+
			"its floor was read on another Configuration's grid (dev-602)", window-after, shrank)
	}
	h.Close()
}

// spilledConfiguration reads the Configuration out of a v1080 segment URI.
func spilledConfiguration(uri string) (int64, bool) {
	parsed, err := url.Parse(uri)
	if err != nil {
		return 0, false
	}
	match := spilledTrackSegment.FindStringSubmatch(parsed.Path)
	if match == nil {
		return 0, false
	}
	id, err := strconv.ParseInt(match[1], 10, 64)
	return id, err == nil
}
