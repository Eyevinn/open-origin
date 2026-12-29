//go:build live

package live

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/config"
)

// player_live_test.go composes the Phase 4 live harness with test/player's
// pinned Chrome driver (drive.mjs, see test/player/README.md): it starts a
// real "ladder" channel with newHarness, serves it and test/player's page
// through serve.py on a loopback origin of its own, the players reading the
// harness's public listener straight ("Why no proxy" in README.md),
// answers drive.mjs's --control protocol against this harness's own
// cutLeg/restoreLeg, stopFeed/restartFeed and startFeedWithSizes, runs
// drive.mjs as a child process, and persists its JSON result next to origin
// metrics through h.persistReport.
//
// Not part of default `make live`. Two reasons, both deliberate:
//
//  1. `make live`'s default set is the ~250s Phase 4 phase gate. A
//     race-shaped browser scenario repeats 3x, each attempt polling both
//     players against per-attempt timeouts of 20-45s (assertions.mjs), so
//     the two scenarios below alone cost several more minutes -- real
//     evidence, but not evidence the phase gate needs on every run.
//  2. The plan gives player runs their own cadence and target (`make
//     live-player`, PLAYER_REPEAT etc.) -- the same separation
//     `live-diagnose` already draws between a known-finding reproduction and
//     the green default set.
//
// So every TestPlayers* test below skips unless LIVE_PLAYER=1, which `make
// live-player` sets, and, defensively, skips with the exact install command
// whenever Node or test/player/node_modules is absent -- the same shape as
// multicast_live_test.go:18 and smoke_live_test.go:245, the two explicit
// skips a green `make live` already reports.

// requirePlayerDriver is the shared skip gate every TestPlayers* test calls
// first, for the two reasons above.
func requirePlayerDriver(t *testing.T) {
	t.Helper()
	if os.Getenv("LIVE_PLAYER") != "1" {
		t.Skip("player-driven scenarios run only through make live-player")
	}
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("make live-player needs Node; see test/player/README.md")
	}
	if info, err := os.Stat(playerNodeModules(t)); err != nil || !info.IsDir() {
		t.Skip("test/player/node_modules is missing; run: npm ci --prefix test/player")
	}
}

func playerDir(t *testing.T) string {
	t.Helper()
	abs, err := filepath.Abs(filepath.Join("..", "..", "test", "player"))
	if err != nil {
		t.Fatal(err)
	}
	return abs
}

func playerNodeModules(t *testing.T) string { return filepath.Join(playerDir(t), "node_modules") }

// --- the --control server ---------------------------------------------
//
// This is the Go-side implementation of test/player/README.md's "Driving an
// origin mutation" protocol, the exact, complete specification drive.mjs was
// written against. Every action either mutates the harness and confirms the
// product fact that mutation is supposed to produce (never a sleep) before
// answering 200, or answers a refusal in the documented shape -- a
// non-2xx JSON body with an "error" field -- which drive.mjs always reads as
// blocked-not-failed, never a false pass.

// Only the "lo" leg (track v540 under test/live/ladder.cue.tmpl) is ever
// requested: drive.mjs's kill-rendition targets "lo" and nothing else, so any
// other rendition is refused as 501 (not implemented) rather than papered
// over.
var wxhPattern = regexp.MustCompile(`^\d+x\d+$`)

type playerControl struct {
	h                       *Harness
	mu                      sync.RWMutex
	hiSize, midSize, loSize string
	// tracks is the channel's declared track set, which every mutation waits to
	// see healthy again. It is the channel's and not a constant: the ladder
	// template declares four and the filler template declares two.
	tracks   []string
	listener net.Listener
	server   *http.Server
	base     string
	// restarts counts the encoders restart-encoder started, the events a lane
	// whose driver restarts as often as its window allows bounds its re-anchors
	// by (#1705).
	restarts int
}

func (pc *playerControl) encoderRestarts() int {
	pc.mu.RLock()
	defer pc.mu.RUnlock()
	return pc.restarts
}

// startPlayerControl starts the control HTTP server in-process (no
// subprocess: unlike serve.py, this protocol only this test package
// implements, and only this harness's own unexported verbs can perform it).
// The initial sizes match Harness.startFeed's own default
// startFeedWithSizes("640x360", "480x270", "320x180") -- test/live's ladder
// hi/mid/lo legs are declared v1080/v720/v540 but, under this template,
// actually encode 360p/270p/180p (README.md, "GET /leg-map exists because a
// leg name is nominal").
// startPlayerControlFor is startPlayerControl for a template whose channel is
// not test/live's four-track ladder. The tracks a mutation waits to see healthy
// again are the channel's, not a constant: pointed at the two-track filler
// template, a server waiting for v1080/v540 times out on tracks that were never
// declared and answers 500, and the driver correctly reports
// blocked-not-failed — a refusal that says nothing about the player and is
// indistinguishable, in a table of verdicts, from one that does.
func startPlayerControlFor(t *testing.T, h *Harness, tracks ...string) *playerControl {
	t.Helper()
	pc := startPlayerControl(t, h)
	pc.tracks = tracks
	return pc
}

func startPlayerControl(t *testing.T, h *Harness) *playerControl {
	t.Helper()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	pc := &playerControl{h: h, hiSize: "640x360", midSize: "480x270", loSize: "320x180",
		tracks: []string{"v1080", "v720", "v540", "a-main"}, listener: listener}
	pc.base = fmt.Sprintf("http://127.0.0.1:%d", listener.Addr().(*net.TCPAddr).Port)
	mux := http.NewServeMux()
	mux.HandleFunc("/actions/cut-rendition", pc.handleCutRendition)
	mux.HandleFunc("/actions/restore-rendition", pc.handleRestoreRendition)
	mux.HandleFunc("/actions/stop-encoder", pc.handleStopEncoder)
	mux.HandleFunc("/actions/restart-encoder", pc.handleRestartEncoder)
	mux.HandleFunc("/actions/reconfigure-encoder", pc.handleReconfigureEncoder)
	mux.HandleFunc("/leg-map", pc.handleLegMap)
	pc.server = &http.Server{Handler: mux}
	go func() { _ = pc.server.Serve(listener) }()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = pc.server.Shutdown(ctx)
	})
	return pc
}

type controlResponse struct {
	OK        bool              `json:"ok"`
	Action    string            `json:"action"`
	Error     string            `json:"error,omitempty"`
	Rendition string            `json:"rendition,omitempty"`
	Sizes     map[string]string `json:"sizes,omitempty"`
}

func writeControlJSON(w http.ResponseWriter, status int, resp controlResponse) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(resp)
}

func refuse(w http.ResponseWriter, status int, action, reason string) {
	writeControlJSON(w, status, controlResponse{OK: false, Action: action, Error: reason})
}

type renditionRequest struct {
	Rendition string `json:"rendition"`
}

func (pc *playerControl) handleCutRendition(w http.ResponseWriter, r *http.Request) {
	var req renditionRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		refuse(w, http.StatusUnprocessableEntity, "cut-rendition", "malformed JSON body: "+err.Error())
		return
	}
	if req.Rendition != "lo" {
		refuse(w, http.StatusNotImplemented, "cut-rendition", fmt.Sprintf("this control server only cuts the lo leg; %q is not implemented", req.Rendition))
		return
	}
	pc.mu.Lock()
	pc.h.cutLeg("lo")
	err := waitForTrackMissingNonFatal(pc.h, 10*time.Second, "v540", true)
	pc.mu.Unlock()
	if err != nil {
		refuse(w, http.StatusInternalServerError, "cut-rendition", err.Error())
		return
	}
	writeControlJSON(w, http.StatusOK, controlResponse{OK: true, Action: "cut-rendition", Rendition: req.Rendition})
}

func (pc *playerControl) handleRestoreRendition(w http.ResponseWriter, r *http.Request) {
	var req renditionRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		refuse(w, http.StatusUnprocessableEntity, "restore-rendition", "malformed JSON body: "+err.Error())
		return
	}
	if req.Rendition != "lo" {
		refuse(w, http.StatusNotImplemented, "restore-rendition", fmt.Sprintf("this control server only restores the lo leg; %q is not implemented", req.Rendition))
		return
	}
	pc.mu.Lock()
	pc.h.restoreLeg("lo")
	err := waitForLiveNonFatal(pc.h, 15*time.Second, pc.tracks...)
	pc.mu.Unlock()
	if err != nil {
		refuse(w, http.StatusInternalServerError, "restore-rendition", err.Error())
		return
	}
	writeControlJSON(w, http.StatusOK, controlResponse{OK: true, Action: "restore-rendition", Rendition: req.Rendition})
}

func (pc *playerControl) handleStopEncoder(w http.ResponseWriter, r *http.Request) {
	pc.mu.Lock()
	pc.h.stopFeed()
	pc.mu.Unlock()
	writeControlJSON(w, http.StatusOK, controlResponse{OK: true, Action: "stop-encoder"})
}

// handleRestartEncoder answers README.md's table entry "Maps to
// h.restartFeed()" with startFeedWithSizes(pc.hiSize, pc.midSize, pc.loSize)
// rather than a literal restartFeed() call. restartFeed() -> startFeed()
// hardcodes the harness's original default sizes (see harness_live_test.go),
// which is indistinguishable from this for every scenario that never calls
// reconfigure-encoder first -- both of Phase 5's committed encoder-restart
// runs do -- but would silently discard a prior reconfigure-encoder's sizes
// for any scenario that combines the two. Using the sizes this control
// server itself last set is correct in both cases and is what makes GET
// /leg-map's answer stay true after a reconfigure-encoder call, which
// README.md's own "GET /leg-map exists because..." section requires.
func (pc *playerControl) handleRestartEncoder(w http.ResponseWriter, r *http.Request) {
	pc.mu.Lock()
	pc.h.startFeedWithSizes(pc.hiSize, pc.midSize, pc.loSize)
	pc.restarts++
	err := waitForProcessLog(pc.h.feed, 15*time.Second, "frame=")
	if err == nil {
		err = waitForLiveNonFatal(pc.h, 20*time.Second, pc.tracks...)
	}
	pc.mu.Unlock()
	if err != nil {
		refuse(w, http.StatusInternalServerError, "restart-encoder", err.Error())
		return
	}
	writeControlJSON(w, http.StatusOK, controlResponse{OK: true, Action: "restart-encoder"})
}

type reconfigureRequest struct {
	Sizes map[string]string `json:"sizes"`
}

func (pc *playerControl) handleReconfigureEncoder(w http.ResponseWriter, r *http.Request) {
	var req reconfigureRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		refuse(w, http.StatusUnprocessableEntity, "reconfigure-encoder", "malformed JSON body: "+err.Error())
		return
	}
	hi, mid, lo := req.Sizes["hi"], req.Sizes["mid"], req.Sizes["lo"]
	for name, size := range map[string]string{"hi": hi, "mid": mid, "lo": lo} {
		if !wxhPattern.MatchString(size) {
			refuse(w, http.StatusUnprocessableEntity, "reconfigure-encoder", fmt.Sprintf("sizes.%s must be WxH, got %q", name, size))
			return
		}
	}
	pc.mu.Lock()
	pc.h.stopFeed()
	pc.h.startFeedWithSizes(hi, mid, lo)
	err := waitForProcessLog(pc.h.feed, 15*time.Second, "frame=")
	if err == nil {
		err = waitForLiveNonFatal(pc.h, 20*time.Second, pc.tracks...)
	}
	if err == nil {
		pc.hiSize, pc.midSize, pc.loSize = hi, mid, lo
	}
	pc.mu.Unlock()
	if err != nil {
		refuse(w, http.StatusInternalServerError, "reconfigure-encoder", err.Error())
		return
	}
	writeControlJSON(w, http.StatusOK, controlResponse{OK: true, Action: "reconfigure-encoder", Sizes: map[string]string{"hi": hi, "mid": mid, "lo": lo}})
}

// handleLegMap is metadata, not a mutation (README.md, "GET /leg-map is
// metadata, not a mutation"), and reports the height the feed is *currently*
// encoding -- including after a reconfigure-encoder call moved it -- by
// reading the sizes this control server itself last set rather than a
// constant. A stale answer here would silently turn kill-rendition into its
// own control case.
func (pc *playerControl) handleLegMap(w http.ResponseWriter, r *http.Request) {
	pc.mu.RLock()
	hi, mid, lo := pc.hiSize, pc.midSize, pc.loSize
	pc.mu.RUnlock()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]int{"hi": heightOfSize(hi), "mid": heightOfSize(mid), "lo": heightOfSize(lo)})
}

func heightOfSize(size string) int {
	parts := strings.SplitN(size, "x", 2)
	if len(parts) != 2 {
		return 0
	}
	height, _ := strconv.Atoi(parts[1])
	return height
}

// waitForProcessLog and waitFor*NonFatal poll a product fact and return an
// error rather than calling (*testing.T).Fatal like Harness.WaitFor does.
// They run from an HTTP handler goroutine answering drive.mjs's --control
// request, not the goroutine running the test function -- and
// (*testing.T)'s own contract is that FailNow (which Fatal calls) must only
// ever be called from that one goroutine. A timeout here becomes a control
// refusal (a non-2xx response with the polling evidence as its reason),
// which is exactly what a mutation the harness could not confirm should be.
func waitForProcessLog(p *Process, timeout time.Duration, substr string) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if strings.Contains(processText(p), substr) {
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	return fmt.Errorf("timed out after %s waiting for %q in process output:\n%s", timeout, substr, processText(p))
}

func waitForMetricTextNonFatal(h *Harness, timeout time.Duration, description string, want func(text string) bool) error {
	deadline := time.Now().Add(timeout)
	var last string
	for time.Now().Before(deadline) {
		body, err := h.metrics()
		last = string(body)
		if err == nil && want(last) {
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	return fmt.Errorf("timed out after %s waiting for %s\n%s", timeout, description, last)
}

// playableWindowPositions is how much DVR every declared track owes a player
// before this lane will start one against it.
//
// It is a lookback budget and not a round number. Both players join a live
// stream some distance *behind* the live edge and then need that distance to
// still be inside the window: hls.js starts three target durations back, and
// dash.js starts at the MPD's suggestedPresentationDelay, which for a
// two-second grid lands within about four. Eight is double the deeper of the
// two, which leaves a player room to be wrong about the edge without falling
// off the start of the window.
const playableWindowPositions = 8

// waitForPlayableWindow polls until every declared track advertises at least
// playableWindowPositions, and it is the precondition this lane owes a player
// before it asks one to start.
//
// waitForLive is not that precondition and waitForPublishedHLSPlaylists is not
// either. The first reads metrics — channel_state LIVE plus track_missing 0 —
// and the second waits for one advertised position per playlist. Both are true
// within a second or so of a channel starting, and a channel that has been live
// for one second has a two-second DVR window: a player joining it is asked to
// find a start position inside a window that holds barely one segment, which is
// not a thing any deployment does and not what these scenarios are testing.
//
// It was measured, across the twenty-four retained reconfiguration bundles in
// /tmp/open-origin-live. Every attempt this lane runs is repeat 1, 2 or 3 of one
// driver run against one harness, and repeats 2 and 3 begin some twenty seconds
// after the channel started while repeat 1 begins three or four seconds after —
// so repeat 1 sees a two-second window and its siblings see twenty. Every
// failure in the corpus is on repeat 1 and no failure is on repeat 2 or 3.
// Under the driver as it stands today the split is:
//
//   - "dashjs failed to initialize: Cannot read properties of null (reading
//     'range')", five bundles, always repeat 1, always against a 2.0 s window —
//     dash.js resolving a start position that is not in the window it was given.
//   - the origin's own re-anchor overlap, one bundle
//     (…-reconfiguration-20260826T204043.306161000Z), where the archive refused
//     a span of a-main because a resuming Interval landed on positions already
//     published. That one was never a harness defect and this precondition does
//     not cover it: a restart can put a resuming Interval behind the high-water
//     at any age, and waiting for a deeper window only makes the arrival that
//     triggers it less likely on repeat 1. It is fixed in the origin instead, by
//     pacing a live ingest so its grid cannot run ahead of the wall clock — see
//     internal/channel's TestARestartBehindWhatWasPublishedRefusesNoSegment,
//     which reproduces it deterministically. What this removes is the *harness*
//     half of the corpus's failures, which is the other five bundles.
//
// The wait is per declared track rather than channel-wide because a player
// stalls on whichever track is thinnest, and audio publishes its first position
// later than video does on this tree (see waitForPublishedHLSPlaylists).
func waitForPlayableWindow(t *testing.T, h *Harness, tracks ...string) {
	t.Helper()
	h.WaitFor(60*time.Second, fmt.Sprintf("%d advertised positions in every declared track", playableWindowPositions),
		func() (bool, string, error) {
			ready := true
			observed := make([]string, 0, len(tracks))
			for _, track := range tracks {
				positions, body, err := mediaPositions(h, track)
				if err != nil {
					return false, body, nil
				}
				ready = ready && len(positions) >= playableWindowPositions
				observed = append(observed, fmt.Sprintf("%s=%d", track, len(positions)))
			}
			return ready, strings.Join(observed, " "), nil
		})
}

func waitForLiveNonFatal(h *Harness, timeout time.Duration, tracks ...string) error {
	return waitForMetricTextNonFatal(h, timeout, "channel LIVE with tracks "+strings.Join(tracks, ","), func(text string) bool {
		if !strings.Contains(text, `open_origin_channel_state{channel="ladder",state="LIVE"} 1`) {
			return false
		}
		for _, track := range tracks {
			if !strings.Contains(text, `open_origin_track_missing{channel="ladder",track="`+track+`"} 0`) {
				return false
			}
		}
		return true
	})
}

func waitForTrackMissingNonFatal(h *Harness, timeout time.Duration, track string, missing bool) error {
	want := "0"
	if missing {
		want = "1"
	}
	return waitForMetricTextNonFatal(h, timeout, fmt.Sprintf("track_missing{track=%q}=%s", track, want), func(text string) bool {
		return strings.Contains(text, fmt.Sprintf(`open_origin_track_missing{channel="ladder",track="%s"} %s`, track, want))
	})
}

// --- serve.py: the player page -------------------------------------------

// playerPage is test/player/serve.py's page and the delivery origin its
// players fetch from, straight: the origin's answers carry CORS headers
// (#2690), so nothing proxies between them.
type playerPage struct {
	base, origin string
	proc         *Process
}

// startPlayerPage starts test/player/serve.py as a child process (the same
// startProcess/stopProcess/processText plumbing the harness itself uses for
// ffmpeg and open-origin) on a port reserved the same way reservePorts reserves
// the harness's own ports: probe-then-close, then hand the number to the
// child. It is ready when it actually answers an HTTP request -- never after
// a fixed sleep.
func startPlayerPage(t *testing.T, h *Harness) *playerPage {
	t.Helper()
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Fatalf("python3 not found: %v", err)
	}
	probe, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := probe.Addr().(*net.TCPAddr).Port
	_ = probe.Close()
	servePy := filepath.Join(playerDir(t), "serve.py")
	proc := startProcess(t, "serve.py", python, servePy, "--port", strconv.Itoa(port))
	t.Cleanup(func() { stopProcess(proc) })
	base := fmt.Sprintf("http://127.0.0.1:%d", port)
	client := &http.Client{Timeout: 2 * time.Second}
	h.WaitFor(10*time.Second, "serve.py answering at "+base, func() (bool, string, error) {
		resp, getErr := client.Get(base + "/?channel=ladder")
		if getErr != nil {
			return false, processText(proc), getErr
		}
		defer func() { _ = resp.Body.Close() }()
		return true, fmt.Sprintf("status=%d", resp.StatusCode), nil
	})
	return &playerPage{base: base, origin: h.publicBase, proc: proc}
}

// --- drive.mjs as a child process ----------------------------------------

type driverRun struct {
	Args     []string        `json:"args"`
	ExitCode int             `json:"exitCode"`
	Report   json.RawMessage `json:"report"`
	Stderr   string          `json:"stderr"`
	Overall  string          `json:"overall"`
	// Requests are what the page asked for, "METHOD path status" each, which
	// drive.mjs --log-requests puts in its report: the players read the origin
	// straight, so no proxy's log has them.
	Requests []string `json:"-"`
}

// runDriver runs test/player/drive.mjs to completion and parses its one
// JSON object off stdout. drive.mjs's own contract (see its header comment)
// is that a run always prints that JSON before deciding its exit code, so a
// missing or unparsable stdout is a driver plumbing failure and fails the Go
// test outright with both streams attached -- everything else (an
// unexpected verdict) is left to the caller, which has the parsed report to
// act on.
func runDriver(t *testing.T, timeout time.Duration, args []string) driverRun {
	t.Helper()
	node, err := exec.LookPath("node")
	if err != nil {
		t.Fatalf("node not found: %v", err)
	}
	driveMjs := filepath.Join(playerDir(t), "drive.mjs")
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, node, append([]string{driveMjs}, args...)...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	runErr := cmd.Run()
	run := driverRun{Args: args, Stderr: stderr.String()}
	var exitErr *exec.ExitError
	if errors.As(runErr, &exitErr) {
		run.ExitCode = exitErr.ExitCode()
	} else if runErr != nil {
		t.Fatalf("running drive.mjs: %v\nargs=%v\nstderr:\n%s", runErr, args, stderr.String())
	}
	trimmed := bytes.TrimSpace(stdout.Bytes())
	if len(trimmed) == 0 {
		t.Fatalf("drive.mjs produced no stdout JSON (exitCode=%d)\nargs=%v\nstderr:\n%s", run.ExitCode, args, stderr.String())
	}
	run.Report = json.RawMessage(trimmed)
	var parsed struct {
		Overall  string   `json:"overall"`
		Requests []string `json:"requests"`
	}
	if err := json.Unmarshal(trimmed, &parsed); err != nil {
		t.Fatalf("drive.mjs stdout was not valid JSON: %v\nargs=%v\nstdout:\n%s\nstderr:\n%s", err, args, stdout.String(), stderr.String())
	}
	run.Overall = parsed.Overall
	run.Requests = parsed.Requests
	return run
}

func driveArgs(page *playerPage, scenario string, extra ...string) []string {
	args := []string{"--base-url", page.base, "--origin", page.origin, "--channel", "ladder", "--scenario", scenario, "--repeat", "3", "--log-requests"}
	return append(args, extra...)
}

// newIntervalHarness is newHarness on the committed template with periodPolicy
// "interval" written on its channel, which every template the player lanes run
// on names ladder. The dash.js lanes run with a Period per Interval because
// Period transitions are dash.js's recorded weak spot (#316, #788/#745, #992),
// so a re-anchor has to be a Period boundary somewhere a player crosses it
// (#1063). Every other lane on these templates keeps the default.
func newIntervalHarness(t *testing.T, template string) *Harness {
	t.Helper()
	body, err := os.ReadFile(filepath.Join("..", "..", "test", "live", template+".cue.tmpl"))
	if err != nil {
		t.Fatal(err)
	}
	body = append(body, "\nchannels: ladder: periodPolicy: \"interval\"\n"...)
	return newHarnessFromBody(t, template, body, feedChoice{})
}

// requireAPeriodPerReanchor is what keeps encoder-restart's pass from being
// vacuous under periodPolicy "interval": every re-anchor's Interval recorded
// the policy, and the MPD the players were last handed lists the live
// Interval's own Period, cfg-<C>-i<I>.
func requireAPeriodPerReanchor(t *testing.T, h *Harness, restarts int) {
	t.Helper()
	var reanchors int
	for _, record := range recordsOfType(timelineRecords(t, h), "interval.opened") {
		if id, _ := record.Payload["intervalID"].(float64); id < 2 {
			continue
		}
		reanchors++
		if policy := record.Payload["periodPolicy"]; policy != "interval" {
			t.Errorf("a re-anchor's Interval recorded periodPolicy %v, want \"interval\": %v", policy, record.Payload)
		}
	}
	if reanchors < restarts {
		t.Errorf("%d encoder restarts opened %d re-anchored Intervals, want at least one each", restarts, reanchors)
	}
	body, status, err := h.get(h.public, h.publicBase+"/channels/ladder/dash/manifest.mpd")
	if err != nil || status != http.StatusOK {
		t.Fatalf("GET manifest.mpd = %d, %v", status, err)
	}
	if !regexp.MustCompile(`<Period id="cfg-\d+-i\d+"`).Match(body) {
		t.Errorf("after %d re-anchors the MPD lists no Interval's Period:\n%s", reanchors, body)
	}
}

// --- the two committed scenarios ------------------------------------------

// TestPlayersSettleAndSwitchWithoutNewStalls drives real Chrome (hls.js and
// dash.js both, via drive.mjs -- see test/player/README.md, "Pinned
// dependencies") through abr-settle (auto ABR settles below the top
// rendition and holds) and forced-switch (hls.nextLevel/setQualityFor switch
// without a new stall), each repeated three times. Neither scenario needs
// --control -- both drive the players' own APIs against a channel that is
// simply running.
func TestPlayersSettleAndSwitchWithoutNewStalls(t *testing.T) {
	t.Parallel()
	requirePlayerDriver(t)
	h := newIntervalHarness(t, "ladder")
	waitForLive(t, h, "v1080", "v720", "v540", "a-main")
	waitForPlayableWindow(t, h, "v1080", "v720", "v540", "a-main")
	page := startPlayerPage(t, h)

	evidence := map[string]driverRun{}
	for _, scenario := range []string{"abr-settle", "forced-switch"} {
		run := runDriver(t, 6*time.Minute, driveArgs(page, scenario))
		evidence[scenario] = run
		if run.Overall != "passed" {
			dir := h.persistReport("player-"+scenario, map[string]any{"driver": run})
			t.Fatalf("%s: overall verdict %q, want passed; evidence in %s\nstderr:\n%s", scenario, run.Overall, dir, run.Stderr)
		}
	}
	dir := h.persistReport("players-settle-and-switch", map[string]any{"scenarios": evidence})
	t.Logf("abr-settle and forced-switch both passed x3; evidence in %s", dir)
	h.Close()
}

// TestPlayersDvrSeekRetiresInconclusiveHarness drives dvr-seek through the
// composed lane -- the plan's own words for what this scenario owes:
// "using player.seek() plus observed requests must retire the
// inconclusive-harness state one way or the other." dvr-seek needs no
// --control (it is not in assertions.mjs's CONTROL_SCENARIOS), so this only
// needs the harness and the page, matching
// TestPlayersSettleAndSwitchWithoutNewStalls's shape.
func TestPlayersDvrSeekRetiresInconclusiveHarness(t *testing.T) {
	t.Parallel()
	requirePlayerDriver(t)
	h := newIntervalHarness(t, "ladder")
	waitForLive(t, h, "v1080", "v720", "v540", "a-main")
	waitForPlayableWindow(t, h, "v1080", "v720", "v540", "a-main")
	page := startPlayerPage(t, h)

	run := runDriver(t, 6*time.Minute, driveArgs(page, "dvr-seek"))
	dir := h.persistReport("player-dvr-seek", map[string]any{"driver": run})
	if run.Overall != "passed" {
		t.Fatalf("dvr-seek: overall verdict %q, want passed; evidence in %s\nstderr:\n%s", run.Overall, dir, run.Stderr)
	}
	t.Logf("dvr-seek: overall passed x3; evidence in %s", dir)
	h.Close()
}

// TestPlayersSurviveEncoderRestartAndReconfiguration drives encoder-restart
// (stop-encoder, a pause, restart-encoder) and reconfiguration
// (reconfigure-encoder to a new ladder), each on its own fresh harness and
// its own --control server so one scenario's mutation can never leak into
// the other's baseline, each repeated three times. Every mutation the
// --control server performs is confirmed against a harness metric before it
// answers 2xx (waitForProcessLog / waitFor*NonFatal above) -- the driver
// never has to guess whether stop-encoder or reconfigure-encoder actually
// happened.
func TestPlayersSurviveEncoderRestartAndReconfiguration(t *testing.T) {
	t.Parallel()
	requirePlayerDriver(t)
	for _, scenario := range []string{"encoder-restart", "reconfiguration"} {
		t.Run(scenario, func(t *testing.T) {
			h := newIntervalHarness(t, "ladder")
			// Both scenarios stop the encoder three times and start it again, and
			// each start is a new session the channel re-anchors on. The ladder
			// template leaves filler at its defaults, so encoder-restart's six-second
			// pause outlasts the loss timeout and each restart returns into filled
			// positions; reconfigure-encoder starts at once, so its new IDR can land
			// inside the position the old run left open instead.
			h.expectsDiscards("ingest-demux", feedRestartedOnItsSession)
			if scenario == "encoder-restart" {
				h.expectsFillerReturnDiscards(boundedByEvents, "each of the three restarts goes to filler, and the restarted "+
					"encoder's media for the filled positions is dropped: 150 units of each video track and 282 of "+
					"a-main in each of the three runs that first counted it (#1003)")
			} else {
				h.expectsTruncationDiscards(boundedByEvents, "each reconfigure-encoder's first IDR can land inside the position "+
					"the old run left open: 100 units of each video track and 31 to 42 of a-main in the three runs "+
					"that first counted it (#1003)")
			}
			h.expectsReanchors("ladder", 3, "encoder start", boundedByEvents, "each new session begins a timeline of "+
				"its own: three on encoder-restart and two on reconfiguration in the one archived run, of 2026-11-03 (#1674)")
			h.expectsReanchorDiscards(boundedByEvents, "each of the three encoder starts is re-anchored on, and the units of "+
				"the new session that no Interval can place are discarded: 3 units of a-main in each of the three "+
				"runs that first counted it (#645, #1003)")
			waitForLive(t, h, "v1080", "v720", "v540", "a-main")
			waitForPlayableWindow(t, h, "v1080", "v720", "v540", "a-main")
			pc := startPlayerControl(t, h)
			page := startPlayerPage(t, h)

			run := runDriver(t, 8*time.Minute, driveArgs(page, scenario, "--control", pc.base))
			dir := h.persistReport("player-"+scenario, map[string]any{"driver": run})
			if run.Overall != "passed" {
				t.Fatalf("%s: overall verdict %q, want passed; evidence in %s\nstderr:\n%s", scenario, run.Overall, dir, run.Stderr)
			}
			if scenario == "encoder-restart" {
				requireAPeriodPerReanchor(t, h, 3)
			}
			t.Logf("%s: overall passed x3; evidence in %s", scenario, dir)
			h.Close()
		})
	}
}

// TestPlayersStayContinuousAcrossAFillerSpan is M2's player criterion, and it
// reuses encoder-restart rather than adding a scenario because encoder-restart
// already *is* this outage on a channel with filler configured: the driver stops
// the encoder, waits six seconds, and restarts it, and the filler template's
// loss timeout is 2·d = 4 s. Since GEN-4 the ladder template fills that outage
// too; this one carries video and audio on inputs of their own, the always-on
// channel's shape, and the player is asked the same question of either channel's
// filler span — did playback continue, without a
// re-initialisation, an error event, or a manual seek.
//
// The channel reaching FILLER is asserted afterwards and not assumed. Six
// seconds is only two seconds past the timeout, and a driver whose stop-encoder
// was refused, or a template whose timeout had drifted, would produce a green
// player verdict over a channel that never went to slate — a pass that measured
// nothing. The timeline is read for the span, and one span is required, not at
// least one: a run that flapped across the restart would also satisfy "at least
// one" while being the thing hysteresis exists to prevent.
func TestPlayersStayContinuousAcrossAFillerSpan(t *testing.T) {
	t.Parallel()
	requirePlayerDriver(t)
	h := newIntervalHarness(t, "filler")
	h.expectsDiscards("ingest-demux", "each restart follows a six-second pause on the same session, and the "+
		"arrival gap drops the frame each track still held from the old run (#2286)")
	h.expectsFillerReturnDiscards(boundedByEvents, "each of the three restarts returns into positions the fill wrote: 150 "+
		"units of v720 and 282 of a-main in each of the three runs that first counted it (#1003)")
	h.expectsReanchors("ladder", 3, "encoder restart", boundedByEvents, "each restarted encoder begins a timeline of "+
		"its own: three in the one archived run, of 2026-11-03 (#1674)")
	h.expectsReanchorDiscards(boundedByEvents, "each restarted encoder is re-anchored on, and the units of the new "+
		"session that no Interval can place are discarded: 3 units of a-main in each of the three runs that "+
		"first counted it (#645, #1003)")
	waitForLive(t, h, "v720", "a-main")
	waitForPlayableWindow(t, h, "v720", "a-main")
	pc := startPlayerControlFor(t, h, "v720", "a-main")
	page := startPlayerPage(t, h)

	run := runDriver(t, 8*time.Minute, driveArgs(page, "encoder-restart", "--control", pc.base))
	records := timelineRecords(t, h)
	opened := recordsOfType(withoutFillerJoins(records), "filler.opened")
	closed := recordsOfType(withoutFillerJoins(records), "filler.closed")
	into, outOf, states := fillerTransitions(records)
	dir := h.persistReport("player-filler-span", map[string]any{
		"driver":       run,
		"fillerOpened": len(opened), "fillerClosed": len(closed),
		"intoFiller": into, "outOfFiller": outOf, "states": states,
	})
	if run.Overall != "passed" {
		t.Fatalf("a player across a filler span: overall verdict %q, want passed; evidence in %s\nstderr:\n%s",
			run.Overall, dir, run.Stderr)
	}
	if len(opened) != 3 || len(closed) != 3 {
		t.Fatalf("three encoder restarts produced %d filler.opened and %d filler.closed, want one span each; "+
			"states %v; evidence in %s", len(opened), len(closed), states, dir)
	}
	t.Logf("player passed x3 across %d filler spans (%d into FILLER, %d out); states %v; evidence in %s",
		len(opened), into, outOf, states, dir)
	h.Close()
}

// TestPlayersAnswerThumbnailsBesideTheLadder is PKG-12's player half (#485): on
// a ladder whose multivariant playlist carries an EXT-X-IMAGE-STREAM-INF and
// whose MPD carries an image AdaptationSet, the existing hls.js and dash.js
// scenarios still pass (#484 criterion 4), and dash.js answers thumbnails with
// the right tile at three points of the window and across a reconfiguration
// (criterion 5, #992's measurement; drive.mjs's thumbnails scenario).
//
// The players load after the first sheet exists (#992): a Period whose image
// set dash.js has not seen when it first reads the Period gets no thumbnails
// until a reload, which is the accepted limit the reconfiguration half
// measures rather than the precondition the points half is about. The two
// player-only scenarios run first, and the thumbnails driver then waits for the
// whole configured window the three points are spread across (#1127).
func TestPlayersAnswerThumbnailsBesideTheLadder(t *testing.T) {
	t.Parallel()
	requirePlayerDriver(t)
	h := newIntervalHarness(t, "thumbnails")
	waitForLive(t, h, "v1080", "v720", "v540", "a-main")
	waitForPlayableWindow(t, h, "v1080", "v720", "v540", "a-main")
	waitForSheets(t, h, 1)
	// The thumbnails scenario reconfigures the encoder three times through
	// --control (a stop and a start at other sizes), and each is a new session
	// the channel re-anchors on.
	h.expectsReanchors("ladder", 3, "reconfigure-encoder", boundedByEvents, "a size change is a new Configuration, "+
		"which closes its Interval reconfigured rather than anchor-broken: 0 re-anchors and 3 reconfigured closes in "+
		"the one archived run, of 2026-11-03; at most one at each of its three events (#1674)")
	h.expectsReanchorDiscards(boundedByEvents, "each reconfigure-encoder restarts the encoder, which is re-anchored "+
		"on, and the units of the new session that no Interval can place are discarded")
	h.expectsDiscards("ingest-demux", feedRestartedOnItsSession)
	pc := startPlayerControl(t, h)
	page := startPlayerPage(t, h)

	evidence := map[string]driverRun{}
	for _, scenario := range []string{"abr-settle", "forced-switch"} {
		run := runDriver(t, 6*time.Minute, driveArgs(page, scenario))
		evidence[scenario] = run
		if run.Overall != "passed" {
			dir := h.persistReport("player-thumbnails-"+scenario, map[string]any{"driver": run})
			t.Fatalf("%s beside an image stream: overall verdict %q, want passed; evidence in %s\nstderr:\n%s",
				scenario, run.Overall, dir, run.Stderr)
		}
	}
	requireTheConfiguredWindow(t, h)
	run := runDriver(t, 15*time.Minute, driveArgs(page, "thumbnails", "--control", pc.base, "--player", "dash"))
	evidence["thumbnails"] = run
	// #994: whether either player reads the image playlist at all, which is
	// what would make its discontinuity count matter to it.
	imagePlaylistRequests := 0
	for _, r := range evidence {
		imagePlaylistRequests += countRequests(r.Requests, imagePlaylistGet)
	}
	dir := h.persistReport("player-thumbnails", map[string]any{
		"scenarios": evidence, "imagePlaylistRequests": imagePlaylistRequests,
	})
	if run.Overall != "passed" {
		t.Fatalf("thumbnails: overall verdict %q, want passed; evidence in %s\nstderr:\n%s", run.Overall, dir, run.Stderr)
	}
	t.Logf("abr-settle, forced-switch and thumbnails passed x3 beside an image stream; %s.m3u8 requested %d times "+
		"by the page; evidence in %s", thumbnailTrack, imagePlaylistRequests, dir)
	h.Close()
}

// imagePlaylistGet is how a recorded request for the image stream's playlist begins.
const imagePlaylistGet = "GET /channels/ladder/hls/" + thumbnailTrack + ".m3u8"

// requireTheConfiguredWindow is the precondition the thumbnails driver's three
// points stand on (#1127): drive.mjs spreads them over the DVR window, a sheet
// clear of its live end, and only a whole window has room for three cadences
// whatever phase the channel started at. abr-settle and forced-switch take
// about a minute, so on the 120 s window attempt 1 loaded on 70 s and fit three
// points only when the window's start fell in the second half of a cadence.
//
// The depth is @timeShiftBufferDepth, which climbs at the wall clock's rate and
// stops at the window (TestASpilledWindowSurvivesANodeRestart waits on the same
// fact), truncated to whole positions, so from any depth it gets there within one
// window and one segment. The window is read off the scenario's own document, as
// scenarioHLSWindow reads it. The depth is then asserted on a read of its own,
// so the lane states the precondition rather than trusting the wait: without
// the wait it fails every run, not on the channel's start phase.
func requireTheConfiguredWindow(t *testing.T, h *Harness) {
	t.Helper()
	cfg, err := config.Load(config.FromFile(h.configPath))
	if err != nil {
		t.Fatalf("loading the scenario's own document %s: %v", h.configPath, err)
	}
	ladder := cfg.Channels["ladder"]
	window := ladder.Window.Duration()
	depth := func() (time.Duration, []byte) {
		_, document := publishedGrid(t, h, "thumbnails window")
		return advertisedDepth(t, document), document
	}
	h.WaitFor(window+ladder.SegmentDuration.Duration(), fmt.Sprintf("the MPD advertising the configured %v window", window),
		func() (bool, string, error) {
			advertised, document := depth()
			return advertised >= window, fmt.Sprintf("timeShiftBufferDepth %v\n%s", advertised, document), nil
		})
	if advertised, document := depth(); advertised < window {
		t.Fatalf("the thumbnails driver would load on %v of the configured %v window, too short for three "+
			"points a cadence apart and a sheet clear of the live end (#1127)\n%s", advertised, window, document)
	}
}

// TestPlayersKillRenditionAgainstTheKnownFinding is a diagnostic, not a
// committed pass/fail gate: 23-manual-verification-players-phase-6.md
// records FAIL for kill-rendition on both players (the ladder's lo leg
// stayed dead and both players froze), which is why the plan's ledger
// expects kill-rendition's verdict to still be measured-not-passed. It
// skips unless LIVE_PLAYER_DIAGNOSE=1 -- the same shape as
// TestReproducesOpenEveryPositionMarkedFinding above -- specifically
// because, run against this session's harness and ladder, the precondition
// settles and the recovery evaluator now reports passed instead, which
// --expect-verdict makes this test fail loudly on rather than silently
// accept: a superseded finding is news, and Phase 7 §7.1 owns updating the
// ledger, not this test quietly agreeing with it.
func TestPlayersKillRenditionAgainstTheKnownFinding(t *testing.T) {
	t.Parallel()
	if os.Getenv("LIVE_PLAYER_DIAGNOSE") != "1" {
		t.Skip("known-finding diagnostic runs only through make live-player-diagnose")
	}
	requirePlayerDriver(t)
	h := newIntervalHarness(t, "ladder")
	waitForLive(t, h, "v1080", "v720", "v540", "a-main")
	waitForPlayableWindow(t, h, "v1080", "v720", "v540", "a-main")
	pc := startPlayerControl(t, h)
	page := startPlayerPage(t, h)

	// 8 minutes rather than 6, matching the other control-scenario driver
	// above, because each of the three repeats got longer for two deliberate
	// reasons: a pin step between the settle and the cut, and a pass floor
	// that moved from 34s to 40s when the onset allowance was named
	// (drive.mjs's maxOnsetSeconds). A window long enough to outlast a
	// player coasting on buffer costs wall clock; that is the price of it
	// meaning anything.
	run := runDriver(t, 8*time.Minute, driveArgs(page, "kill-rendition", "--control", pc.base, "--expect-verdict", "measured-not-passed"))

	dir := h.persistReport("player-kill-rendition-diagnostic", map[string]any{"driver": run})
	if run.Overall == "measured-not-passed" {
		t.Logf("kill-rendition measured measured-not-passed, matching the ledger; evidence in %s", dir)
		h.Close()
		return
	}
	t.Fatalf("kill-rendition measured %q, not the ledger's measured-not-passed -- this is the live contradiction Phase 7 §7.1 owns to resolve, not a mystery failure; evidence in %s\nstderr:\n%s", run.Overall, dir, run.Stderr)
}
