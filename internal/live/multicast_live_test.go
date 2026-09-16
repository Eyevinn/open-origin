//go:build live

package live

import (
	"fmt"
	"os"
	"runtime"
	"testing"
	"time"
)

// This file's one scenario is macOS-only and opt-in by design: it never reports
// a pass off Darwin or without an operator-supplied local address, because a
// silently skipped multicast claim would be indistinguishable from a verified
// one in a green `make live` run.
//
// What a pass here covers, and what it cannot. The harness starts the sender and
// the node as local processes, so the datagrams reach the channel through
// IP_MULTICAST_LOOP -- the kernel's own loopback of a joined group -- and are not
// shown to cross the wire. Measured on this host: same group, same interface,
// loopback on gives 20 sent / 20 received and loopback off gives 20 sent / 0
// received. So this scenario verifies the product path (group address plus
// interface in the input block, the IGMP join, demux, and cross-track playlist
// consistency with complete availability) and does not verify delivery to a
// receiver on another host, which is the half of docs/user-guide.md's multicast
// scenario that reads "many receivers on the network". That is a property of a
// single-host lane on any machine, not of the machine this last ran on, and it
// is why a green run here does not close the network question. It also means a
// pass can coexist with a kernel reject route for 224.0.0/4 still in the table:
// the wire may be blocked while on-host loopback works. Verifying the network
// path needs a second machine; nothing in this repository does it.

// TestDarwinMulticastServesConsistentPlaylists proves the channel plays through
// the same manifest/availability probes as unicast when fed over a uniquely
// generated administratively scoped multicast group, on LIVE_MULTICAST_LOCALADDR's
// resolved interface.
func TestDarwinMulticastServesConsistentPlaylists(t *testing.T) {
	t.Parallel()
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
