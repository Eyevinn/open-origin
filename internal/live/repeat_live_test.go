//go:build live

package live

import (
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// This file's one scenario is the repeat-the-start regression: it keeps one
// continuous three-muxer feed running and restarts only the origin
// LIVE_REPEAT times (default 12), which is the shape the defect actually
// recurred in — a fresh origin process re-deriving a frame rate from PES
// timing that a live feed does not hand it identically every time.

var hlsFrameRate = regexp.MustCompile(`FRAME-RATE=([^,\r\n]+)`)

// TestTwelveStartsDeclareOneFrameRate requires byte-identical FRAME-RATE
// declarations across every start and persists per-leg first-video-PES PTS and
// cross-leg timestamp offsets on any mismatch, so a recurrence is immediately
// diagnosable from the evidence rather than only from a failing assertion.
func TestTwelveStartsDeclareOneFrameRate(t *testing.T) {
	t.Parallel()
	repeat := 12
	if raw := os.Getenv("LIVE_REPEAT"); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 1 {
			t.Fatalf("LIVE_REPEAT=%q must be a positive integer", raw)
		}
		repeat = parsed
	}
	h := newHarness(t, "ladder")
	values := make([]string, 0, repeat)
	anchors := make([]string, 0, repeat)
	perStartMedia := make([]map[string]mediaPESObservation, 0, repeat)
	perStartOffsets := make([]map[string]int64, 0, repeat)
	for attempt := 0; attempt < repeat; attempt++ {
		marks := map[string]int{}
		if attempt == 0 {
			for _, leg := range []string{"hi", "mid", "lo"} {
				marks[leg] = 0
			}
		} else {
			h.stopNode(syscall.SIGTERM)
			for _, leg := range []string{"hi", "mid", "lo"} {
				marks[leg] = h.taps[leg].mark()
			}
			h.restartNode()
		}
		waitForLive(t, h, "v1080", "v720", "v540", "a-main")
		var value string
		var declarations []string
		h.WaitFor(15*time.Second, fmt.Sprintf("frame rate manifest on start %d", attempt+1), func() (bool, string, error) {
			body, status, err := h.get(h.public, h.publicBase+"/channels/ladder/hls/index.m3u8")
			matches := hlsFrameRate.FindAllSubmatch(body, -1)
			declarations = make([]string, 0, len(matches))
			for _, match := range matches {
				declarations = append(declarations, string(match[1]))
			}
			if len(declarations) == 3 {
				value = strings.Join(declarations, ",")
			}
			return status == 200 && value != "", fmt.Sprintf("status=%d frameRate=%q\n%s", status, value, body), err
		})
		values = append(values, value)
		measured := map[string]mediaPESObservation{}
		h.WaitFor(15*time.Second, fmt.Sprintf("first video PES PTS on every leg for start %d", attempt+1), func() (bool, string, error) {
			for _, leg := range []string{"hi", "mid", "lo"} {
				observation, ok := h.taps[leg].firstVideoAfter(marks[leg])
				if !ok {
					return false, fmt.Sprintf("hi=%s mid=%s lo=%s", h.taps["hi"], h.taps["mid"], h.taps["lo"]), nil
				}
				measured[leg] = observation
			}
			return true, fmt.Sprint(measured), nil
		})
		offsets := map[string]int64{"hi": 0, "mid": int64(measured["mid"].PTS90k) - int64(measured["hi"].PTS90k), "lo": int64(measured["lo"].PTS90k) - int64(measured["hi"].PTS90k)}
		perStartMedia = append(perStartMedia, measured)
		perStartOffsets = append(perStartOffsets, offsets)
		log := processText(h.node)
		anchor := "<missing>"
		if matches := regexp.MustCompile(`event="\{[^\n]*anchor[^\n]*`).FindAllString(log, -1); len(matches) > 0 {
			anchor = matches[len(matches)-1]
		}
		anchors = append(anchors, anchor)
		if value != values[0] {
			dir := h.persistReport("repeat-frame-rate-mismatch", map[string]any{"attempt": attempt + 1, "variantDeclarations": values, "currentDeclarations": declarations, "anchorOffsets": anchors, "measuredFirstMediaPES": perStartMedia, "measuredPTSOffsets90k": perStartOffsets, "ports": h.ports, "feedProgress": processText(h.feed)})
			t.Fatalf("start %d frame rate %q differs from first %q; all=%v anchorOffsets=%v ports=%+v; evidence in %s", attempt+1, value, values[0], values, anchors, h.ports, dir)
		}
	}
	t.Logf("%d starts declared byte-identical variant frame rates %s; first video PES=%v measured offsets/90k=%v anchor evidence=%v", repeat, values[0], perStartMedia, perStartOffsets, anchors)
	h.Close()
}
