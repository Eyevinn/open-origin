//go:build live

package live

import (
	"bytes"
	"fmt"
	"testing"
	"time"
)

// The lanes of #2446 (coverage gap 13 of epic #2390): three origin shapes the
// feed-trial fixes were proved on only against Go httptest origins, here on
// the poster's HLS origin (-master-redirect, -pdt-every, -segment-fragments).

// pullCounts are a channel's per-track positions produced and lost (filled or
// missed), read after LIVE so a cold start's own fills are not counted.
func pullCounts(t *testing.T, h *Harness, channel string, tracks []string) map[string][2]float64 {
	t.Helper()
	out := map[string][2]float64{}
	for _, track := range tracks {
		series := func(name string) float64 {
			return pullMetricSum(t, h, fmt.Sprintf(`%s{channel=%q,track=%q}`, name, channel, track))
		}
		out[track] = [2]float64{series("open_origin_segments_produced_total"),
			series("open_origin_segments_filled_total") + series("open_origin_segments_missed_deadline_total")}
	}
	return out
}

// assertDeliveredAcross holds every track of the channel to having produced
// positions and lost none across 5·d after LIVE, with nothing refused. As
// TestASlowButInTimeOriginIsDelivered's, the span's positions bar the one in
// flight at each end.
func assertDeliveredAcross(t *testing.T, h *Harness, channel string, tracks []string, d time.Duration) {
	t.Helper()
	span := 5 * d
	want := float64(span/d) - 2
	before := pullCounts(t, h, channel, tracks)
	time.Sleep(span)
	for track, now := range pullCounts(t, h, channel, tracks) {
		produced, lost := now[0]-before[track][0], now[1]-before[track][1]
		t.Logf("%s across %v: %v produced, %v filled or missed", track, span, produced, lost)
		if produced < want {
			t.Errorf("track %s produced %v positions across %v, want at least %v", track, produced, span, want)
		}
		if lost != 0 {
			t.Errorf("track %s lost %v positions, filled or missed, across %v", track, lost, span)
		}
	}
	assertNoPullRefusals(t, h)
	if failed := pullMetricSum(t, h, `open_origin_pull_fetch_failures_total{`); failed != 0 {
		t.Errorf("%v requests to the origin failed", failed)
	}
}

// TestARedirectedMasterIsReadFromWhereItLanded is #2357 live: the master
// answers 307 to /token/master.m3u8 and every object is served under /token/
// only, so the relative rendition URIs resolve only against the URL the
// master's final response came from. The channel goes LIVE and delivers with
// nothing refused or failed; resolved against the URL asked for, every
// rendition is answered 404 and the first read never completes.
func TestARedirectedMasterIsReadFromWhereItLanded(t *testing.T) {
	t.Parallel()
	master := startHLSOrigin(t, "-master-redirect", "token")
	h := pullHarness(t, pullDocument(master, map[string]int{"capped": 2_500_000}))
	tracks := []string{"v2000", "v1000", "a0", "a1"}
	waitForLiveChannel(t, h, "capped", tracks...)
	assertDeliveredAcross(t, h, "capped", tracks, 2*time.Second) // d: the source's EXTINF
	h.Close()
}

// TestASparselyStampedPlaylistIsPlacedOnItsStamps is #2360 live: the origin
// stamps EXT-X-PROGRAM-DATE-TIME on every third segment only, as TV5Monde, NPO
// and S4C do. Each segment listed after a stamp in the same read takes the
// stamp plus the EXTINFs between, so on the PDT anchor nothing is refused
// pdt-missing, no step is told, and every position after LIVE is delivered.
// Refused unstamped, two segments in three are lost on every track.
func TestASparselyStampedPlaylistIsPlacedOnItsStamps(t *testing.T) {
	t.Parallel()
	master := startHLSOrigin(t, "-pdt-every", "3")
	h := pullHarness(t, pullDocument(master, map[string]int{"capped": 2_500_000}))
	tracks := []string{"v2000", "v1000", "a0", "a1"}
	waitForLiveChannel(t, h, "capped", tracks...)
	assertDeliveredAcross(t, h, "capped", tracks, 2*time.Second) // d: the source's EXTINF
	if steps := pdtSteps(t, h, "capped"); len(steps) != 0 {
		t.Errorf("a PDT step was told on an origin whose derived PDTs run on with its stamps: %v", steps)
	}
	h.Close()
}

// TestAnArrivalTimePulledChannelTakesTheSourcesSegmentDuration is #2362 live:
// an arrival-time channel with an hls-pull input and no segmentDuration takes
// the source's EXTINF at its first read. The origin's segments are two of the
// fixture's 2 s fragments (-segment-fragments 2), so the channel publishes 4 s
// positions, where the schema's 2 s default would publish 2 s ones. The
// origin's window is six segments, which a 20 s window over 4 s admits (its
// window/d + 3, ADR-0015).
func TestAnArrivalTimePulledChannelTakesTheSourcesSegmentDuration(t *testing.T) {
	t.Parallel()
	const source = 4 * time.Second
	master := startHLSOrigin(t, "-segment-fragments", "2", "-window", "6")
	document := bytes.Replace(pullDocument(master, map[string]int{"ladder": 2_500_000}),
		[]byte(`anchorSource: "hls-program-date-time"`), []byte(`anchorSource: "arrival-time"`), 1)
	if bytes.Contains(document, []byte("hls-program-date-time")) || bytes.Contains(document, []byte("segmentDuration")) {
		t.Fatalf("the document is not arrival-time with no segmentDuration:\n%s", document)
	}
	h := pullHarness(t, document)
	tracks := []string{"v2000", "v1000", "a0", "a1"}
	waitForLiveChannel(t, h, "ladder", tracks...)
	var positions []Position
	h.WaitFor(60*time.Second, "three published v2000 positions", func() (bool, string, error) {
		listed, body, err := mediaPositions(h, "v2000")
		positions = nil
		for _, position := range listed {
			if !position.Gap {
				positions = append(positions, position)
			}
		}
		return err == nil && len(positions) >= 3, body, err
	})
	// One frame at the fixture's 25 fps: an EXTINF is printed to the ms.
	const frame = 40 * time.Millisecond
	for _, position := range positions {
		if diff := position.Duration - source; diff > frame || diff < -frame {
			t.Errorf("position %d is listed at %v, want the source's %v", position.Number, position.Duration, source)
		}
	}
	h.Close()
}
