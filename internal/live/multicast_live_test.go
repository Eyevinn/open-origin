//go:build live

package live

import (
	"fmt"
	"os"
	"runtime"
	"testing"
	"time"
)

func TestDarwinMulticastServesConsistentPlaylists(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("multicast verification is a macOS lane; run make macos-check")
	}
	if os.Getenv("LIVE_MULTICAST_LOCALADDR") == "" {
		t.Skip("set LIVE_MULTICAST_LOCALADDR for the macOS multicast lane")
	}
	h := newHarness(t, "multicast")
	waitForLive(t, h, "v1080", "a-main")
	var video, audio []Position
	h.WaitFor(20*time.Second, "cross-track multicast playlist consistency", func() (bool, string, error) {
		var videoBody, audioBody string
		var videoErr, audioErr error
		video, videoBody, videoErr = mediaPositions(h, "v1080")
		audio, audioBody, audioErr = mediaPositions(h, "a-main")
		consistent := len(video) > 0 && fmt.Sprint(positionNumbers(video)) == fmt.Sprint(positionNumbers(audio))
		return consistent, fmt.Sprintf("video=%v audio=%v\nvideo playlist:\n%s\naudio playlist:\n%s", positionNumbers(video), positionNumbers(audio), videoBody, audioBody), firstError(videoErr, audioErr)
	})
	for track, positions := range map[string][]Position{"v1080": video, "a-main": audio} {
		report, err := ProbeAvailability(t.Context(), h.public, positions)
		if err != nil || len(positions) == 0 || len(report.Positions) != len(positions) || report.Plain404 != 0 || len(report.Unexpected) != 0 {
			dir := h.persistReport("multicast-mismatch", map[string]any{"track": track, "positions": positions, "availability": report, "error": fmt.Sprint(err)})
			t.Logf("multicast evidence in %s", dir)
		}
		requireCompleteAvailability(t, "multicast "+track, positions, report, err)
	}
	h.Close()
}
