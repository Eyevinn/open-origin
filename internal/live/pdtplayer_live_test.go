//go:build live

package live

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

// pdtPlayerStepAt is the media sequence this lane steps the origin's PDT back
// at. It is later than pdtStepAt because the player has to be stably playing
// before the step, and a player starts only once the channel is LIVE with
// playableWindowPositions in every track and Chrome has started it: sequence 30
// ends about 40 s after the origin starts, so sequence 60 ends about 100 s
// after, some 40 s past what that precondition took in the hls-pull lanes'
// arithmetic. A step told before the player was ready is refused by
// await-pdt-step, so a later step costs time and an earlier one a red.
const pdtPlayerStepAt = 60

// TestPlayersRideABackwardPDTStepOnTheSegmentTimeline is dev-1356: dash.js plays
// a PDT channel's manifest.mpd, which dev-1343 made the SegmentTimeline document,
// across a backward PDT step of two segments (TestABackwardPDTStepDropsOnlyTheOverlap's
// origin): it may rebuffer across the step, then plays clean and speeds back
// to its delay with liveCatchup, and neither freezes nor asks for a segment
// the node does not have. The rebuffering is the cost of the 2·d + T delay
// (ADR-0015's 2026-10-31 amendment), which leaves less buffer than the step
// stands the edge still for. On
// $Number$ dash.js addresses positions off its own wall clock, which
// on this anchor runs ahead of what the channel has closed by the origin's
// lag, and further by the step.
//
// Only hls-pull carries this: hls-program-date-time is the anchor of an
// hls-pull input and no other (config's anchor-pdt-mixed-inputs case), so no
// other sender can put a channel on it. dash.js alone is judged because the
// SegmentTimeline-for-PDT decision is DASH's; hls.js plays beside it on the
// page and its requests are held to the same no-404 line.
//
// One attempt, since the origin steps once. The driver's pdt-step scenario
// waits for a stable player, then calls await-pdt-step, which this lane
// answers once every track told its step, and judges the player from there
// (evaluatePDTStepRecovery).
func TestPlayersRideABackwardPDTStepOnTheSegmentTimeline(t *testing.T) {
	t.Parallel()
	requirePlayerDriver(t)
	const d = 2 * time.Second
	master := startHLSOrigin(t, "-fault-pdt-step", "-2", "-fault-pdt-step-at", fmt.Sprint(pdtPlayerStepAt))
	// The channel is named ladder because the player page, serve.py's
	// readiness probe and waitForPlayableWindow all address that name.
	h := pullHarness(t, pullDocument(master, map[string]int{"ladder": 2_500_000}))
	h.expectsWarning("an hls-pull track's PDT stepped against its media",
		"-fault-pdt-step steps every rendition's PDT back (dev-1249)")
	h.expectsWarning("an hls-pull segment repeats media the track already offered",
		"the segments after a backward step land on media each track already offered (dev-1249)")
	h.expectsDiscards("hls-pull", "the backward step's overlap repeats media each track already offered, "+
		"counted on the input's edge (ADR-0015 behaviour 1); TestABackwardPDTStepDropsOnlyTheOverlap sizes it")
	tracks := []string{"v2000", "v1000", "a0", "a1"}
	waitForLiveChannel(t, h, "ladder", tracks...)
	waitForPlayableWindow(t, h, tracks...)
	control := startPDTStepControl(t, h, "ladder", tracks)
	page := startPlayerPage(t, h)

	run := runDriver(t, 6*time.Minute, driveArgs(page, "pdt-step", "--repeat", "1", "--player", "dash",
		"--dash-mpd", "manifest", "--control", control))
	missing := segmentNotFounds(run.Requests, "ladder")
	dir := h.persistReport("player-pdt-step", map[string]any{"driver": run, "segment404s": missing})
	// Every line reports on every run: a verdict that failed must not hide a 404.
	if run.Overall != "passed" {
		t.Errorf("dash.js across a backward PDT step on manifest.mpd: overall verdict %q, want passed; "+
			"evidence in %s\nstderr:\n%s", run.Overall, dir, run.Stderr)
	}
	// Without manifest.mpd the lane cannot see what dev-1343 decided for it.
	manifests := countRequests(run.Requests, "GET /channels/ladder/dash/manifest.mpd")
	timelines := countRequests(run.Requests, "GET /channels/ladder/dash/timeline.mpd")
	if manifests == 0 || timelines != 0 {
		t.Errorf("dash.js loaded manifest.mpd %d times and timeline.mpd %d times, want manifest.mpd only; evidence in %s",
			manifests, timelines, dir)
	}
	if len(missing) != 0 {
		t.Errorf("the players asked for %d segments the node answered 404 on: %v; evidence in %s", len(missing), missing, dir)
	}
	assertOneStepEach(t, pdtSteps(t, h, "ladder"), tracks, -2*d)
	t.Logf("dash.js across the step on manifest.mpd: %s; evidence in %s", run.Overall, dir)
	h.Close()
}

// startPDTStepControl serves the one --control action pdt-step calls.
// await-pdt-step answers 200 once every track has told a pdt.offset-changed,
// and refuses if one had already been told when it was called: the player
// was then not yet stably playing across the step, and the attempt is
// blocked, never judged on a step it did not see. It reads the node's log
// itself rather than through timelineRecords, since an HTTP handler must not
// call t.Fatal.
func startPDTStepControl(t *testing.T, h *Harness, channel string, tracks []string) string {
	t.Helper()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	const action = "await-pdt-step"
	mux := http.NewServeMux()
	mux.HandleFunc("/actions/"+action, func(w http.ResponseWriter, r *http.Request) {
		if told := toldPDTSteps(h, channel); len(told) != 0 {
			refuse(w, http.StatusConflict, action, fmt.Sprintf("the step was told before the player was ready: %v", told))
			return
		}
		deadline := time.Now().Add(150 * time.Second)
		for time.Now().Before(deadline) {
			told := toldPDTSteps(h, channel)
			all := true
			for _, track := range tracks {
				all = all && told[track]
			}
			if all {
				writeControlJSON(w, http.StatusOK, controlResponse{OK: true, Action: action})
				return
			}
			time.Sleep(100 * time.Millisecond)
		}
		refuse(w, http.StatusInternalServerError, action, fmt.Sprintf("tracks %v never all told a PDT step: %v",
			tracks, toldPDTSteps(h, channel)))
	})
	server := &http.Server{Handler: mux}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = server.Shutdown(ctx)
	})
	return fmt.Sprintf("http://127.0.0.1:%d", listener.Addr().(*net.TCPAddr).Port)
}

// toldPDTSteps is the set of the channel's tracks that told a pdt.offset-changed.
// A line that does not parse is skipped here; pdtSteps fails the lane on it.
func toldPDTSteps(h *Harness, channel string) map[string]bool {
	told := map[string]bool{}
	for _, line := range strings.Split(processText(h.node), "\n") {
		fields := timelineLine.FindStringSubmatch(strings.TrimRight(line, "\r"))
		if fields == nil || fields[2] != channel || fields[5] != "pdt.offset-changed" {
			continue
		}
		payload, err := strconv.Unquote(fields[6])
		var event struct {
			Track string `json:"track"`
		}
		if err == nil && json.Unmarshal([]byte(payload), &event) == nil {
			told[event.Track] = true
		}
	}
	return told
}

// countRequests counts the recorded requests ("METHOD path status", see driverRun)
// that begin with prefix, whether the path has a query or not.
func countRequests(requests []string, prefix string) int {
	n := 0
	for _, request := range requests {
		if strings.HasPrefix(request, prefix+" ") || strings.HasPrefix(request, prefix+"?") {
			n++
		}
	}
	return n
}

// notFoundRequest is one recorded request answered 404 on a channel path.
var notFoundRequest = regexp.MustCompile(`^GET (/channels/(\S+?)/\S+) 404$`)

// segmentNotFounds are the segment and init requests (no playlist, no MPD) of
// the channel that the node answered 404, as their paths.
func segmentNotFounds(requests []string, channel string) []string {
	var paths []string
	for _, request := range requests {
		match := notFoundRequest.FindStringSubmatch(request)
		if match == nil {
			continue
		}
		path := match[1]
		if match[2] != channel || strings.HasSuffix(path, ".m3u8") || strings.HasSuffix(path, ".mpd") {
			continue
		}
		paths = append(paths, path)
	}
	return paths
}

// TestTheRequestCountsReadTheRecordedShape holds countRequests and segmentNotFounds to what
// drive.mjs --log-requests records: "METHOD path status", the method first (dev-2750: a prefix
// without it matched nothing).
func TestTheRequestCountsReadTheRecordedShape(t *testing.T) {
	requests := []string{
		"GET /channels/ladder/hls/" + thumbnailTrack + ".m3u8 200",
		"GET /channels/ladder/hls/" + thumbnailTrack + ".m3u8?_HLS_msn=3 200",
		"HEAD /channels/ladder/hls/" + thumbnailTrack + ".m3u8 200",
		"GET /channels/ladder/hls/v720.m3u8 200",
		"GET /channels/ladder/dash/manifest.mpd 200",
		"GET /channels/ladder/1/v720/7.m4s 404",
		"GET /channels/ladder/hls/v720.m3u8 404",
		"GET /channels/other/1/v720/7.m4s 404",
	}
	if got := countRequests(requests, imagePlaylistGet); got != 2 {
		t.Errorf("image playlist GETs = %d, want 2", got)
	}
	if got := countRequests(requests, "GET /channels/ladder/dash/manifest.mpd"); got != 1 {
		t.Errorf("manifest GETs = %d, want 1", got)
	}
	if got := segmentNotFounds(requests, "ladder"); len(got) != 1 || got[0] != "/channels/ladder/1/v720/7.m4s" {
		t.Errorf("segment 404s = %v, want the one ladder segment", got)
	}
}
