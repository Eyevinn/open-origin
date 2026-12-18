//go:build live

package live

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestOneQuietCMAFTrackFillsAloneAndTheInputIsNotRebound is #1271's live guard:
// the CMAF-Ingest door's idle bound is per track.
//
// **The case.** One of a two-track encoder's tracks goes quiet past the door's
// sourceIdleTimeout while the other goes on delivering: on a pulled ladder, one
// rendition's late segment (the bridge spike, #1245). Before #1271 the door
// reported the whole input gone on that one track's bound, so the branch rebound,
// the fresh session refused every track's next fragment `no-init`, and the track
// that never stopped filled too. The user's decision on #1246: an idle track
// goes to filler alone, and the input is gone only when every track is idle.
//
// **The claim, by kind:** the track that kept delivering fills nothing, the
// branch never reports the input gone, no fragment is refused for a missing
// header, and the channel returns to LIVE once the quiet track is back. The
// door's idle count moving is asserted too, because a stall shorter than the
// bound would pass every other reading by measuring nothing.
func TestOneQuietCMAFTrackFillsAloneAndTheInputIsNotRebound(t *testing.T) {
	t.Parallel()
	// The bound is written down rather than inherited, so the stall below is
	// derived from the bound this lane declared: half a bound past it, which
	// is more than the door's watchdog cadence (a quarter of the bound) on
	// top of it.
	const bound = 8 * time.Second
	const quiet = bound + bound/2
	// The sender is cmafposter, the one feeder that can hold one track quiet
	// on demand, and the run is labelled so.
	r := startMatrix(t, scenarioSpec{Transport: "cmaf-ingest", SourceIdleTimeout: bound.String()},
		"cmafposter")
	r.expectsWarning("a cmaf-ingest input delivered nothing for the door's idle bound on one track",
		"the lane holds one track quiet past the door's bound on purpose; this is the door "+
			"counting that track idle and keeping the input (#1271)")
	r.expectsFillerReturnDiscards(boundedByEvents, "the quiet track fills alone, and its media "+
		"for the positions the fill already wrote when it returns is dropped")

	// The stall waits out the start: waitForLive's own 30 s budget, then real
	// segments on both tracks: eight of the scenario's 2 s segments, room for
	// each track to close a real one after the channel turns LIVE on slate. It
	// is checked below rather than assumed: a stall that begins before the
	// readings stops the lane as a rig error, never a pass.
	const (
		liveBudget = 30 * time.Second
		segment    = 2 * time.Second
		stallAfter = liveBudget + 8*segment
	)
	r.waitForDoor()
	poster := buildThePoster(r.Harness)
	r.feed = startProcess(t, "cmafposter", poster,
		"-url", fmt.Sprintf("http://127.0.0.1:%d%s", r.ports.CMAFIngest, matrixIngestPath),
		"-fixture", filepath.Join("..", "..", "hack", "cmafposter", "testdata"),
		"-shape", "per-fragment",
		"-stall-track", r.audio, "-stall-after", stallAfter.String(), "-stall-for", quiet.String())
	waitForLive(t, r.Harness, r.tracks()...)
	r.WaitFor(stallAfter, "both tracks producing real segments before the stall",
		func() (bool, string, error) {
			values := ParseMetrics(mustScrape(t, r.Harness))
			video, audio := realSegments(values, r.video), realSegments(values, r.audio)
			return video > 0 && audio > 0, fmt.Sprintf("real segments: %s=%.0f %s=%.0f",
				r.video, video, r.audio, audio), nil
		})
	before := ParseMetrics(mustScrape(t, r.Harness))
	logFrom := len(processText(r.node))
	if strings.Contains(processText(r.feed), "going quiet") {
		t.Fatalf("the poster went quiet before the channel was producing on both tracks, so "+
			"the readings below would straddle the stall; the start took longer than %s",
			stallAfter)
	}

	r.WaitFor(stallAfter+60*time.Second, "the poster to hold "+r.audio+" quiet",
		func() (bool, string, error) {
			log := processText(r.feed)
			return strings.Contains(log, "going quiet"), log, nil
		})
	stalled := time.Now()
	r.WaitFor(quiet+30*time.Second, "the channel back to LIVE after "+r.audio+" returns",
		func() (bool, string, error) {
			body := mustScrape(t, r.Harness)
			live := strings.Contains(string(body), `open_origin_channel_state{channel="ladder",state="LIVE"} 1`)
			return live && time.Since(stalled) > quiet, channelStates(string(body)), nil
		})
	after := ParseMetrics(mustScrape(t, r.Harness))
	window := processText(r.node)[logFrom:]

	refusals := func(reason string) float64 {
		key := fmt.Sprintf(`open_origin_ingest_refusals_total{reason=%q,transport="cmaf-ingest"}`, reason)
		return after[key] - before[key]
	}
	if got := refusals("idle"); got < 1 {
		t.Fatalf("the door counted no idle track across a %s stall against its %s bound, so this "+
			"lane measured nothing", quiet, bound)
	}
	filled := func(track string) float64 {
		key := fmt.Sprintf(`open_origin_segments_filled_total{channel="ladder",track=%q}`, track)
		return after[key] - before[key]
	}
	if got := filled(r.audio); got < 1 {
		t.Errorf("%s was quiet for %s and filled nothing, so this run never showed the quiet "+
			"track going to filler at all", r.audio, quiet)
	}
	if got := filled(r.video); got != 0 {
		t.Errorf("%s, which never stopped delivering, filled %.0f positions while %s was quiet; "+
			"an idle track goes to filler alone (#1271)", r.video, got, r.audio)
	}
	if strings.Contains(window, "the input went away; rebinding") {
		t.Errorf("one quiet track under a live one reported the whole input gone and rebound it; " +
			"the input is gone only when every track is idle (#1271)")
	}
	if got := refusals("no-init"); got != 0 {
		t.Errorf("%.0f fragments were refused for a missing CMAF header, which only a rebound "+
			"session does: the input was rebound for one quiet track (#1271)", got)
	}
	t.Logf("%s quiet for %s against a %s bound: idle counted %.0f, %s filled %.0f, %s filled %.0f",
		r.audio, quiet, bound, refusals("idle"), r.video, filled(r.video), r.audio, filled(r.audio))
	r.Close()
}
