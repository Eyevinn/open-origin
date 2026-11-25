//go:build live

package live

import (
	"bytes"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

// This file is #1660: an hls-pull channel keeps its window through a graceful
// restart of a node with a spill directory.

// TestAnHLSPullChannelKeepsItsWindowThroughAGracefulRestart is #1660's lane: a
// node with a spill directory and an hls-pull channel that leaves d to its
// source is stopped with SIGTERM and started again, and its HLS playlist goes
// on listing a position the previous run produced, with the same bytes. The
// startup sweep used to delete such a channel's packs and resumption record,
// because its d is unknown until the first playlist read, so the restarted
// playlist began at the live edge.
func TestAnHLSPullChannelKeepsItsWindowThroughAGracefulRestart(t *testing.T) {
	t.Parallel()
	master := startHLSOrigin(t)
	body := string(pullDocument(master, map[string]int{"uncapped": 0}))
	// A spill directory, so there is a volume to keep, and a window wide
	// enough that the restart's downtime leaves the previous run inside it.
	body = strings.Replace(body, `node: role: "all-in-one"`, `node: {role: "all-in-one", segdir: @SEGDIR@, segdirQuota: "1GiB"}`, 1)
	// hlsWindow too: unset, a playlist lists only 15·d = 30 s of the window.
	body = strings.Replace(body, `window:      "20s"`, `window:      "60s"
	hlsWindow:   "60s"`, 1)
	h := pullHarness(t, []byte(body))
	// The user's decision of 2026-11-23 on #2271: the restarted run rejoins the
	// origin inside a cell the volume holds, keeps that position's served bytes,
	// and drops the returning feed's units there, counted on the sink edge.
	h.expectsDiscards("sink", "the restarted run rejoins the origin inside the newest position the "+
		"volume holds, which keeps its served bytes, so the feed's units there are dropped (#2271)")
	tracks := []string{"v4000", "v2000", "v1000", "a0", "a1"}
	waitForLiveChannel(t, h, "uncapped", tracks...)

	trackPlaylist := func(track string) ([]Position, string, error) {
		target := h.publicBase + "/channels/uncapped/hls/" + track + ".m3u8"
		raw, status, err := h.get(h.public, target)
		if err != nil {
			return nil, "", err
		}
		if status != 200 {
			return nil, string(raw), fmt.Errorf("playlist status %d", status)
		}
		base, _ := url.Parse(target)
		positions, err := ParseMediaPlaylist(base, raw)
		return positions, string(raw), err
	}
	// The claim is the oldest position every track listed with media, once it
	// is at least `behind` positions below v1000's newest. Every track, because
	// the MPD's depth is floored by its worst track. The restarted run joins the
	// origin at its newest listed segment, at or above the newest here, and its
	// PDT puts it at the same position (ADR-0015). So a restarted playlist lists
	// the claim only if it inherited it from the volume; the newest position
	// would be re-produced by the restarted run itself and proves nothing.
	const behind = 5
	var claim Position
	h.WaitFor(40*time.Second, fmt.Sprintf("a position every track lists, %d below the newest", behind),
		func() (bool, string, error) {
			var oldest int64 = -1
			for _, track := range tracks {
				positions, text, err := trackPlaylist(track)
				if err != nil {
					return false, text, err
				}
				first := slices.IndexFunc(positions, func(p Position) bool { return !p.Gap })
				if first < 0 {
					return false, track + " lists no media yet:\n" + text, nil
				}
				oldest = max(oldest, positions[first].Number)
			}
			positions, text, err := trackPlaylist("v1000")
			if err != nil || len(positions) == 0 {
				return false, text, err
			}
			at := slices.IndexFunc(positions, func(p Position) bool { return p.Number == oldest && !p.Gap })
			if at < 0 {
				return false, fmt.Sprintf("v1000 does not list %d with media:\n%s", oldest, text), nil
			}
			claim = positions[at]
			return positions[len(positions)-1].Number-claim.Number >= behind, text, nil
		})
	want, status, err := h.get(h.public, claim.URI)
	if err != nil || status != 200 || len(want) == 0 {
		t.Fatalf("position %d before the stop: status=%d bytes=%d err=%v", claim.Number, status, len(want), err)
	}

	// The drain is waited out to its deadline, as a supervisor does, so the run
	// is sealed. stopNode kills at 3 s, and in this lane's first gate the
	// channel took 3.0 s from stopping to stopped, so the node was killed
	// before it sealed its packs; the next start found them footerless and
	// reclaimed them, which since #2261 is a recovery of their whole segments
	// that still loses the positions a crash loses, whatever this lane is about
	// (#57).
	signalled := time.Now()
	_ = h.node.cmd.Process.Signal(syscall.SIGTERM)
	requireExit(t, h, signalled, schemaDrainDefault+5*time.Second)
	h.stopNode(syscall.SIGTERM)
	if log := processText(h.retired[len(h.retired)-1]); !strings.Contains(log, sealedOnDrain) {
		t.Fatalf("the stopped node never logged %q, so the volume holds no sealed run to keep:\n%s",
			sealedOnDrain, log)
	}
	h.restartNode()
	waitForLiveChannel(t, h, "uncapped", tracks...)

	h.WaitFor(20*time.Second, fmt.Sprintf("position %d, the previous run's, listed after the restart", claim.Number),
		func() (bool, string, error) {
			positions, text, err := trackPlaylist("v1000")
			if err != nil {
				return false, text, err
			}
			return slices.ContainsFunc(positions, func(p Position) bool { return p.Number == claim.Number && !p.Gap }), text, nil
		})
	served, status, err := h.get(h.public, claim.URI)
	if err != nil || status != 200 || !bytes.Equal(served, want) {
		t.Errorf("position %d, listed again after the restart, served status=%d bytes=%d (want the %d "+
			"bytes served before the stop) err=%v", claim.Number, status, len(served), len(want), err)
	}

	// DASH's half: @timeShiftBufferDepth reaches back to the claim. Positions
	// are wall clock from the epoch, d apart (the claim's EXTINF), and the
	// depth is truncated to whole positions, so it is at least the claim's
	// age less one d. A fresh window begins at or above the pre-stop newest,
	// `behind` positions above the claim, and cannot reach it.
	d := claim.Duration
	age := time.Since(time.Unix(0, 0).Add(time.Duration(claim.Number) * d))
	document, status, err := h.get(h.public, h.publicBase+"/channels/uncapped/dash/manifest.mpd")
	if err != nil || status != 200 {
		t.Fatalf("the MPD after the restart: status=%d err=%v", status, err)
	}
	if depth := advertisedDepth(t, document); depth < age-d {
		t.Errorf("the MPD after the restart advertises timeShiftBufferDepth %v, and position %d, "+
			"the previous run's, is %v old: the window restarted rather than resumed (#1660)\n%s",
			depth, claim.Number, age, document)
	}
	h.Close()
}
