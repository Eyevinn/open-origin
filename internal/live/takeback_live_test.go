//go:build live

package live

import (
	"bytes"
	"fmt"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"
)

// A concern file: a takeover that does not complete: a taker gone before it
// answers leaves the running node serving with no gap, and a channel the running
// node forwards nothing of ends the takeover with a line (ADR-0017).

// TestATakerGoneBeforeItAnswersLeavesTheRunningNodeServingWithNoGap is #2264's
// take-back with the taker alive until it is stopped: serve --takeover starts
// beside the running node and is sent SIGTERM before it answers, once before
// the running node sealed and once after. The running node never stopped
// reading or packaging (rule b), so it runs on either way: it keeps serving,
// after the seal it takes its writer terms back and writes what it held, and the
// positions it lists across the attempt carry no gap and no discontinuity.
func TestATakerGoneBeforeItAnswersLeavesTheRunningNodeServingWithNoGap(t *testing.T) {
	t.Parallel()
	for _, arm := range []struct {
		name string
		// at is the running node's line the taker is signalled on, and gone
		// the WARN the running node then writes.
		at, gone string
	}{
		{
			name: "before-the-seal",
			at:   "passed this node's listening sockets and anchors to the process taking it over",
			gone: "the process taking this node over went away before it sealed",
		},
		{
			name: "after-the-seal",
			at:   "sealed for the process taking this node over",
			gone: "the process taking this node over went away before it answered; this node takes its writer terms back",
		},
	} {
		t.Run(arm.name, func(t *testing.T) {
			t.Parallel()
			takeBack(t, arm.at, arm.gone)
		})
	}
}

func takeBack(t *testing.T, at, gone string) {
	h := newHarness(t, "spill")
	waitForLive(t, h, "v1080", "a-main")
	h.expectsWarning(gone, "the lane stops the taker before it answers, so the running node runs on (#2264)")

	before, playlist, err := mediaPositions(h, "v1080")
	if err != nil || len(before) == 0 {
		t.Fatalf("no media playlist before the attempt: %v\n%s", err, playlist)
	}
	first := before[len(before)-1].Number

	running := h.node
	taker := startProcess(t, "open-origin", os.Getenv("OPEN_ORIGIN_BIN"), "serve", "--takeover", "-config", h.configPath)
	h.retired = append(h.retired, taker)
	// The seal's line is written before the taker is told, and the taker then
	// sweeps the volume, takes every writer term and writes what it held before
	// it answers: watched at a millisecond, not WaitFor's poll, the signal lands
	// inside that span.
	if !awaitLine(running, at, 30*time.Second) {
		t.Fatalf("the running node never logged %q\n%s\n%s", at, processText(running), processText(taker))
	}
	signalGroup(taker, syscall.SIGTERM)
	select {
	case <-taker.done:
	case <-time.After(30 * time.Second):
		t.Fatalf("the taker did not exit on SIGTERM\n%s", processText(taker))
	}
	if strings.Contains(processText(taker), "this node answered: it writes from here on") {
		t.Fatalf("the taker answered before SIGTERM reached it, so this run measured a completed takeover, "+
			"not a take-back (inconclusive-harness)\n%s", processText(taker))
	}
	h.WaitFor(10*time.Second, "the running node reading the taker's end", func() (bool, string, error) {
		return strings.Contains(processText(running), gone), processText(running), nil
	})
	if running.hasExited() {
		t.Fatalf("the running node exited with its taker gone; it takes back and runs on\n%s", processText(running))
	}

	var positions []Position
	var report AvailabilityReport
	h.WaitFor(3*ladderSegmentDuration+10*time.Second, "three positions past the attempt that serve",
		func() (bool, string, error) {
			listed, body, listErr := mediaPositions(h, "v1080")
			if listErr != nil || len(listed) == 0 {
				return false, body, listErr
			}
			probe, probeErr := ProbeAvailability(t.Context(), h.public, listed)
			positions, report, playlist = listed, probe, body
			return probeErr == nil && listed[len(listed)-1].Number >= first+3 && probe.Plain404 == 0 &&
					len(probe.Unexpected) == 0,
				fmt.Sprintf("%v probe=%+v\n%s", positionNumbers(listed), probe, body), probeErr
		})
	requireCompleteAvailability(t, "spill v1080 across the take-back", positions, report, nil)
	if gapped := gapNumbers(positions); len(gapped) != 0 {
		t.Errorf("positions %v are gaps across the take-back; the running node read and packaged "+
			"through it, so none is lost (#2264)\n%s", gapped, playlist)
	}
	if marks := strings.Count(playlist, "#EXT-X-DISCONTINUITY\n"); marks != 0 {
		t.Errorf("the playlist lists %d EXT-X-DISCONTINUITY across the take-back; the running node's "+
			"Interval never ended (#2264)\n%s", marks, playlist)
	}
}

// awaitLine reports whether p logs line within timeout, looking every
// millisecond.
func awaitLine(p *Process, line string, timeout time.Duration) bool {
	want := []byte(line)
	for deadline := time.Now().Add(timeout); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		p.mu.Lock()
		found := bytes.Contains(p.log.Bytes(), want)
		p.mu.Unlock()
		if found {
			return true
		}
	}
	return false
}

// TestATakeoverOfAChannelItForwardsNothingOfEndsWithALine is #2313's lane: a
// takeover of a node forwarding the taker nothing of a channel's tracks ends,
// sealed or refused, with a line, where the same-cut gate used to wait on a cut
// that never came, with none (the user, 2026-11-24). In the first arm the udp
// active has failed over to an srt standby carrying the same tracks: the gate
// judges only the leg carrying the channel, which is not forwarded, so the
// node seals and hands over. In the second the one udp input is silent and the
// channel is on filler: the taker cuts nothing of a silent input, so the gate
// never agrees and the drain timeout refuses the takeover; the running node
// serves on.
func TestATakeoverOfAChannelItForwardsNothingOfEndsWithALine(t *testing.T) {
	t.Parallel()
	t.Run("udp-active-failed-over-to-srt", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t, "srt-standby")
		waitForLive(t, h, "v1080", "a-main")
		h.expectsWarning("the channel switched input",
			"the lane stops the udp active, so the srt standby carries the channel (#2313)")
		h.expectsWarning("the input went away; rebinding", "a connection's sender stays with the running "+
			"node until the taker answers, and the running node then closes its doors, ending the srt "+
			"standby's connection (ADR-0017)")
		h.standbyFeed = startProcess(t, "ffmpeg srt standby", "ffmpeg", h.srtFeedArgs(
			fmt.Sprintf("srt://127.0.0.1:%d?mode=caller&latency=120000&streamid=ladder/backup&passphrase=%s",
				h.ports.SRT, srtLanePassphrase))...)
		h.WaitFor(20*time.Second, "the srt standby's progress", func() (bool, string, error) {
			log := processText(h.standbyFeed)
			return strings.Contains(log, "frame="), log, nil
		})
		stopProcess(h.feed)
		h.WaitFor(30*time.Second, "the srt standby carrying the channel", func() (bool, string, error) {
			body, err := h.metrics()
			values := ParseMetrics(body)
			hi := values[`open_origin_input_active{channel="ladder",input="hi"}`]
			backup := values[`open_origin_input_active{channel="ladder",input="backup"}`]
			return err == nil && hi == 0 && backup == 1, fmt.Sprintf("input_active hi=%.0f backup=%.0f", hi, backup), err
		})
		running := h.node
		h.takeOverNode()
		if line := "sealed for the process taking this node over"; !strings.Contains(processText(running), line) {
			t.Errorf("the running node handed over without logging %q\n%s", line, processText(running))
		}
	})
	t.Run("udp-silent-on-filler", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t, "spill")
		waitForLive(t, h, "v1080", "a-main")
		stopProcess(h.feed)
		h.WaitFor(30*time.Second, "the channel on filler", func() (bool, string, error) {
			body, err := h.metrics()
			return err == nil && strings.Contains(string(body), `open_origin_channel_state{channel="ladder",state="FILLER"} 1`),
				channelStates(string(body)), err
		})
		h.expectsDiscards("timing", "the lane silences the feed mid-stream, and the channel's stage is "+
			"cancelled with media still held (#658)")
		h.expectsLifecycleFailure("ladder", "the refused taker's channel never sees its silent udp input "+
			"within the first-input deadline, and the taker exits")
		running := h.node
		taker := startProcess(t, "open-origin", os.Getenv("OPEN_ORIGIN_BIN"), "serve", "--takeover", "-config", h.configPath)
		h.retired = append(h.retired, taker)
		// The taker cuts nothing of a silent input, so the gate never agrees: the
		// drain timeout (30 s at the default) refuses the takeover (#2313).
		refused := "the takeover is refused before the seal; this node runs on"
		h.WaitFor(45*time.Second, "the running node refusing the takeover", func() (bool, string, error) {
			text := processText(running)
			return strings.Contains(text, refused), text, nil
		})
		select {
		case <-taker.done:
		case <-time.After(30 * time.Second):
			t.Fatalf("the refused taker did not exit\n%s", processText(taker))
		}
		if running.hasExited() {
			t.Fatalf("the running node exited after refusing the takeover\n%s", processText(running))
		}
	})
}
