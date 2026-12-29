//go:build live

package live

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// This file is dev-371's lane: an encoder restart on a channel that declared its
// format, fed the encoder dev-360's rig fed it.
//
// The player pass (dev-275) restarted encoders on channels with no declared
// format, so the init always carried the encoder's own sets and every pad was
// coded against the SPS the decoder had. On a declared channel libx264's sets
// are absorbed — they describe the same init as the declared generator's — so
// the init keeps hi264's SPS while the stream carries libx264's in band. The pad
// that covered the restart's cut was coded against the init's: a 4-bit
// pic_order_cnt_lsb in slice headers the decoder read under
// pic_order_cnt_type 2. dash.js and hls.js both failed with a decode error in 15
// of 15 restarts, and ffmpeg reading the served bytes said "illegal memory
// management control operation" and "QP 253 out of range".
//
// So what this lane reads is the served bytes of the padded position, through
// ffmpeg's own H.264 decoder, from the init a player loads and the samples it
// appends — which is the one reading that failed.

// declaredRestartSize is the coded size test/live/declared-restart.cue.tmpl
// declares, restated because the feed has to match it for the join to be
// absorbed rather than adopted (dev-77).
const declaredRestartSize = "640x360"

// declaredRestartSegment is the position length the template declares,
// restated to number the positions the restart lands in and to count a whole
// one's samples.
const declaredRestartSegment = 2 * time.Second

// TestAnEncoderRestartOnADeclaredChannelPadsWhatTheDecoderCanRead is dev-371.
func TestAnEncoderRestartOnADeclaredChannelPadsWhatTheDecoderCanRead(t *testing.T) {
	t.Parallel()
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Fatalf("ffmpeg is not on PATH, and this lane's verdict is its decoder's: %v", err)
	}
	ffprobe, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Fatalf("ffprobe is not on PATH: %v", err)
	}
	// libx264 by name: the scenario is the sets it writes at -preset ultrafast,
	// and another encoder would be a different pair of SPSs.
	h := newHarnessWith(t, "declared-restart", feedChoice{videoEncoder: encoderX264, coldStart: true})
	h.expectsFillerReturnDiscards(boundedByEvents, "the restart goes to filler, and the restarted encoder's media for the filled positions is "+
		"dropped: 144 units in the run that first counted it")
	h.expectsTruncationDiscards(boundedByEvents, "the restarted encoder's first IDR can land inside the position its predecessor left open: "+
		"50 units in the run that first counted it")
	h.expectsReanchors("ladder", 1, "encoder restart", requiredAtEvents, "the restarted encoder begins a timeline of "+
		"its own: one re-anchor in each of the four archived runs (dev-1674)")
	h.expectsReanchorDiscards(boundedByEvents, "the restart is re-anchored, and the units of the new session that no Interval can place, "+
		"ahead of its first IDR or below its boundary, are discarded: 1 unit in the run that first "+
		"counted it (dev-645)")
	tracks := []string{"v720", "a-main"}

	// On air on slate before the first packet, as dev-360's channel was.
	waitForFillerState(t, h)
	waitForFilledSegments(t, h, tracks...)

	// --- the join, absorbed ----------------------------------------------------
	h.startColdStartFeed(declaredRestartSize, feedVideoFrameRate)
	waitForLive(t, h, tracks...)
	absorbed := `open_origin_format_adoptions_total{channel="ladder",outcome="absorbed",track="v720"}`
	h.WaitFor(15*time.Second, "libx264's video sets absorbed into the declared Configuration",
		func() (bool, string, error) {
			value, present, body, err := h.metric(absorbed)
			return present && value >= 1, body, err
		})
	if opened := recordsOfType(timelineRecords(t, h), "configuration.opened"); len(opened) != 1 {
		t.Fatalf("the join opened %d Configurations, want the declared one alone: libx264's sets were adopted "+
			"rather than absorbed, so the init carries them and this lane measures nothing (dev-371)", len(opened))
	}

	// Two positions of the encoder's own media, so the cut lands inside a GOP
	// that opened on libx264's IDR rather than on the join — watched rather than
	// slept through, so a channel that gapped under the absorbed sets says so.
	if live := observeAcrossSpan(t, h, 2*2*time.Second, tracks...); live.gaps != 0 {
		t.Fatalf("%d of %d polls read an EXT-X-GAP with libx264 live on the declared channel: %s",
			live.gaps, live.polls, live.gappedTracks())
	}

	// --- the restart -----------------------------------------------------------
	//
	// Stopped and started again at once, which is dev-360's 0.02-0.4 s gap. The
	// re-anchor places the new encoder's first IDR on a position start, and the
	// predecessor's tail ends in that position or the one before it, mostly
	// short of its end, and the rest of that position is the pad. A tail that
	// ends on the boundary leaves nothing cut and nothing padded (dev-2719). So the lane reads both positions' served bytes,
	// whichever was cut: whole, and decoding, is the pad covering the cut, and
	// a cut left short has fewer samples whether or not a row says so.
	padsBefore := len(padRows(timelineRecords(t, h), "v720"))
	intervalsBefore := len(recordsOfType(timelineRecords(t, h), "interval.opened"))
	h.expectsDiscards("ingest-demux", feedRestartedOnItsSession)
	h.stopFeed()
	h.startColdStartFeed(declaredRestartSize, feedVideoFrameRate)
	var reanchor timelineRecord
	h.WaitFor(20*time.Second, "the restarted encoder re-anchored", func() (bool, string, error) {
		opened := recordsOfType(timelineRecords(t, h), "interval.opened")
		if len(opened) > intervalsBefore {
			reanchor = opened[intervalsBefore]
		}
		return len(opened) > intervalsBefore, fmt.Sprintf("interval.opened rows before=%d now=%d", intervalsBefore, len(opened)), nil
	})
	anchor, _ := reanchor.Payload["anchor"].(map[string]any)
	at, err := time.Parse(time.RFC3339Nano, fmt.Sprint(anchor["at"]))
	if err != nil {
		t.Fatalf("interval.opened carries no anchor instant (%v): %v", err, reanchor.Payload)
	}
	first := at.UnixNano() / int64(declaredRestartSegment)
	numbers := []int64{first - 1, first}
	var positions []Position
	var playlist string
	h.WaitFor(20*time.Second, "v720 publishes the positions either side of the re-anchor", func() (bool, string, error) {
		positions, playlist, err = mediaPositions(h, "v720")
		_, before := positionNumbered(positions, numbers[0])
		_, after := positionNumbered(positions, numbers[1])
		return before && after, playlist, err
	})
	waitForLive(t, h, tracks...)

	rows := padRows(timelineRecords(t, h), "v720")
	padded := map[int64]bool{}
	for _, row := range rows[padsBefore:] {
		number, _ := row.Payload["position"].(float64)
		padded[int64(number)] = true
	}
	decoded, whole := 0, true
	for _, number := range numbers {
		position, listed := positionNumbered(positions, number)
		if !listed || !stillServed(h, position) {
			t.Fatalf("position %d is not served, so the lane read nothing:\n%s", number, playlist)
		}
		probe := probeSegment(t, h, ffprobe, position)
		passed := true
		if want := int(declaredRestartSegment.Seconds() * feedVideoFrameRate); probe.samples != want {
			passed, whole = false, false
			t.Errorf("position %d holds %d samples, want %d: the restart cut it and no pad covered the cut "+
				"(padded per the timeline: %v)", number, probe.samples, want, padded[number])
		}
		if complaint := decodeServed(t, h, ffmpeg, position); complaint != "" {
			passed = false
			t.Errorf("ffmpeg decoding position %d (padded per the timeline: %v) from its init (%s) complained — "+
				"a pad is coded against a parameter set the decoder is not using (dev-371):\n%s",
				number, padded[number], position.Init, complaint)
		}
		if passed {
			decoded++
			t.Logf("position %d (padded: %v): %d samples, decoded cleanly from %s", number, padded[number], probe.samples, position.Init)
		}
	}
	if whole && len(rows) == padsBefore {
		t.Logf("the predecessor's tail ended on position %d's start: nothing was cut, and nothing padded (dev-2719)", first)
	}

	dir := h.persistReport("declared-restart", map[string]any{
		"padRowsBefore": padsBefore, "padRowsAfter": len(rows), "decodedPositions": decoded,
	})
	t.Logf("declared channel → libx264 absorbed → restart → %d position(s) either side of the re-anchor decoded; evidence in %s", decoded, dir)
	h.Close()
}

// padRows is every segment.concealed row a track was padded under.
func padRows(records []timelineRecord, track string) []timelineRecord {
	var rows []timelineRecord
	for _, row := range recordsOfType(records, "segment.concealed") {
		if row.Payload["track"] == track && row.Payload["policy"] == "pad" {
			rows = append(rows, row)
		}
	}
	return rows
}

// decodeServed decodes one served position behind its init with ffmpeg's H.264
// decoder, and returns whatever the decoder said at error level: nothing, for a
// position every slice of which parsed against the parameter sets in force.
func decodeServed(t *testing.T, h *Harness, ffmpeg string, position Position) string {
	t.Helper()
	var media []byte
	for _, target := range []string{position.Init, position.URI} {
		body, status, err := h.get(h.public, target)
		if err != nil || status != 200 {
			t.Fatalf("fetching %s: status=%d err=%v", target, status, err)
		}
		media = append(media, body...)
	}
	file := filepath.Join(t.TempDir(), fmt.Sprintf("decode-%d.mp4", position.Number))
	if err := os.WriteFile(file, media, 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(ffmpeg, "-hide_banner", "-v", "error", "-i", file, "-f", "null", "-").CombinedOutput()
	if err != nil {
		return fmt.Sprintf("ffmpeg exited %v\n%s", err, out)
	}
	return strings.TrimSpace(string(out))
}
