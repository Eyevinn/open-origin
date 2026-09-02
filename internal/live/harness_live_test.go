//go:build live

package live

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// This file is the reusable harness every `//go:build live` scenario builds
// on; it owns no test of its own. Harness owns the temporary runtime
// directory, an isolated set of ports allocated through kernel `:0` binds and
// released just before the owning process starts (retried with freshly
// reserved ports and a freshly rendered config on a startup collision —
// whether the node's bind or a PTS tap's lost the race — never worked around
// by editing a committed port), the feed/node child processes and their captured
// logs, and cleanup: Close terminates every owned process, waits for it, and
// persistReport copies evidence to LIVE_REPORT_DIR/<test>-<timestamp>/ before
// the temporary directory is removed, so a failed or diagnostic run stays
// inspectable after the test process exits.
//
// WaitFor is the harness's central contract: every readiness or mutation wait
// is a poll against an observed product fact (a parsed metric, an HTTP
// response, a log line) on a deadline, never a blind time.Sleep standing in
// for readiness. A caller that cannot express its wait as an observe function
// is missing evidence, not missing a longer sleep.

type Ports struct{ Control, Public, Hi, Mid, Lo, RelayHi, RelayMid, RelayLo int }

type Process struct {
	name string
	cmd  *exec.Cmd
	mu   sync.Mutex
	log  bytes.Buffer
	done chan struct{}
	exit error
}

func (p *Process) text() string { p.mu.Lock(); defer p.mu.Unlock(); return p.log.String() }

func processText(p *Process) string {
	if p == nil {
		return "<not started>"
	}
	return p.text()
}

type lockedWriter struct{ process *Process }

func (w lockedWriter) Write(body []byte) (int, error) {
	w.process.mu.Lock()
	defer w.process.mu.Unlock()
	return w.process.log.Write(body)
}

type Harness struct {
	t                                                  *testing.T
	tmp                                                string
	ports                                              Ports
	feed, node                                         *Process
	retired                                            []*Process
	control, public                                    *http.Client
	controlBase, publicBase                            string
	configPath                                         string
	multicastGroup, multicastLocal, multicastInterface string
	rtp                                                bool
	taps                                               map[string]*udpPTSTap
	closed                                             bool

	// encoder is the feed's -c:v flag set, resolved once per harness by
	// videoEncoder (encoder_test.go holds the choice and its unit tests). It is
	// per-harness rather than per-process so the chosen encoder is named in the
	// log of every scenario that produced evidence, not only the first one.
	encoderOnce sync.Once
	encoder     []string
}

var portAllocation sync.Mutex

func reservePorts(t *testing.T) Ports {
	t.Helper()
	portAllocation.Lock()
	defer portAllocation.Unlock()
	listeners := make([]net.Listener, 0, 2)
	for range 2 {
		listener, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		listeners = append(listeners, listener)
	}
	ports := make([]int, 0, 5)
	for i, listener := range listeners {
		_ = i
		ports = append(ports, listener.Addr().(*net.TCPAddr).Port)
		_ = listener.Close()
	}
	sockets := make([]*net.UDPConn, 0, 6)
	for range 6 {
		socket, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.ParseIP("127.0.0.1")})
		if err != nil {
			t.Fatal(err)
		}
		sockets = append(sockets, socket)
	}
	for _, socket := range sockets {
		ports = append(ports, socket.LocalAddr().(*net.UDPAddr).Port)
		_ = socket.Close()
	}
	return Ports{ports[0], ports[1], ports[2], ports[3], ports[4], ports[5], ports[6], ports[7]}
}

func newHarness(t *testing.T, template string) *Harness {
	t.Helper()
	h := &Harness{t: t, tmp: t.TempDir(), control: &http.Client{Timeout: 2 * time.Second}, public: &http.Client{Timeout: 2 * time.Second}}
	h.rtp = template == "rtp"
	if template == "multicast" {
		h.multicastLocal = os.Getenv("LIVE_MULTICAST_LOCALADDR")
		var resolveErr error
		h.multicastInterface, resolveErr = interfaceNameForIP(h.multicastLocal)
		if resolveErr != nil {
			t.Fatal(resolveErr)
		}
		h.multicastGroup = fmt.Sprintf("239.192.%d.%d", time.Now().UnixNano()>>8&255, time.Now().UnixNano()&255)
	}
	t.Cleanup(h.Close)
	body, err := os.ReadFile(filepath.Join("..", "..", "hack", "live", template+".cue.tmpl"))
	if err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(h.tmp, "scenario.cue")
	h.configPath = configPath
	for attempt := 1; attempt <= 3; attempt++ {
		h.ports = reservePorts(t)
		h.controlBase = fmt.Sprintf("http://127.0.0.1:%d", h.ports.Control)
		h.publicBase = fmt.Sprintf("http://127.0.0.1:%d", h.ports.Public)
		replacements := map[string]string{"CONTROL_PORT": fmt.Sprint(h.ports.Control), "PUBLIC_PORT": fmt.Sprint(h.ports.Public), "INPUT_HI_PORT": fmt.Sprint(h.ports.Hi), "INPUT_MID_PORT": fmt.Sprint(h.ports.Mid), "INPUT_LO_PORT": fmt.Sprint(h.ports.Lo), "SEGDIR": strconv.Quote(h.tmp), "MULTICAST_GROUP": h.multicastGroup, "MULTICAST_INTERFACE": h.multicastInterface}
		rendered, renderErr := RenderTemplate(body, replacements)
		if renderErr != nil {
			t.Fatal(renderErr)
		}
		if err := os.WriteFile(configPath, rendered, 0o600); err != nil {
			t.Fatal(err)
		}
		if template != "multicast" && !h.rtp {
			if err := h.startTaps(); err != nil {
				if attempt == 3 {
					t.Fatalf("PTS taps did not bind on attempt %d: %v", attempt, err)
				}
				h.stopTaps()
				continue
			}
		}
		h.startFeed()
		h.WaitFor(15*time.Second, "feed progress", func() (bool, string, error) {
			log := processText(h.feed)
			return strings.Contains(log, "frame=") || h.rtp && strings.Contains(log, "-> clean"), log, nil
		})
		h.startNode()
		if h.waitForNodeStartup(10 * time.Second) {
			return h
		}
		log := processText(h.node)
		if !strings.Contains(log, "address already in use") || attempt == 3 {
			t.Fatalf("fluxpackr did not start on attempt %d\n%s", attempt, h.diagnostics("startup", nil))
		}
		stopProcess(h.node)
		stopProcess(h.feed)
		h.stopTaps()
		h.node, h.feed = nil, nil
	}
	t.Fatal("unreachable")
	return nil
}

func (h *Harness) startNode() {
	h.node = startProcess(h.t, "fluxpackr", os.Getenv("FLUXPACKR_BIN"), "serve", "-config", h.configPath)
}

func (h *Harness) restartNode() {
	h.startNode()
	if !h.waitForNodeStartup(10 * time.Second) {
		h.t.Fatalf("restarted fluxpackr did not become ready\n%s", h.diagnostics("restart", nil))
	}
}

func (h *Harness) waitForNodeStartup(timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		log := processText(h.node)
		if strings.Contains(log, "fluxpackr serving") {
			return true
		}
		if strings.Contains(log, "address already in use") {
			return false
		}
		time.Sleep(50 * time.Millisecond)
	}
	return false
}

func startProcess(t *testing.T, name, command string, args ...string) *Process {
	t.Helper()
	if command == "" {
		t.Fatalf("%s command is empty", name)
	}
	p := &Process{name: name, done: make(chan struct{})}
	p.cmd = exec.Command(command, args...)
	p.cmd.Stdout, p.cmd.Stderr = lockedWriter{p}, lockedWriter{p}
	if err := p.cmd.Start(); err != nil {
		t.Fatalf("starting %s: %v", name, err)
	}
	go func() {
		err := p.cmd.Wait()
		p.mu.Lock()
		p.exit = err
		p.mu.Unlock()
		close(p.done)
	}()
	return p
}

func (p *Process) exitStatus() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.exit
}

func (p *Process) hasExited() bool {
	if p == nil {
		return true
	}
	select {
	case <-p.done:
		return true
	default:
		return false
	}
}

// videoEncoder is the encoder half of this harness's feed command, resolved on
// first use and logged, so a scenario's persisted evidence names the encoder
// that produced it rather than leaving it to be inferred from the machine.
//
// A machine with neither encoder fails here, at the point the choice is made
// and with both names in the message. The alternative is what an unresolvable
// choice used to look like: ffmpeg exits immediately on an option it does not
// know, the harness waits out its full 15 s feed-progress deadline, and the
// scenario reports a timeout — a symptom that names neither the cause nor the
// fix.
func (h *Harness) videoEncoder() []string {
	h.encoderOnce.Do(func() {
		chosen, err := chooseVideoEncoder(os.Getenv(videoEncoderVar), func(name string) bool {
			return ffmpegEncoders()[name]
		})
		if err != nil {
			h.t.Fatalf("choosing the feed's video encoder: %v", err)
		}
		h.t.Logf("feed video encoder: %s", chosen)
		h.encoder = videoEncoderArgs(chosen)
	})
	return h.encoder
}

func (h *Harness) startFeed() {
	if h.rtp {
		h.feed = startProcess(h.t, "tsfeed RTP", "python3", filepath.Join("..", "..", "hack", "tsfeed", "tsfeed.py"),
			"--file", filepath.Join("..", "channel", "testdata", "capture.ts"), "--host", "127.0.0.1", "--port", fmt.Sprint(h.ports.Hi),
			"--transport", "rtp", "--rtp-loss-every", "503", "--rtp-reorder-every", "11", "--plan", "clean:300", "--loop")
		return
	}
	if h.multicastGroup != "" {
		args := []string{"-hide_banner", "-loglevel", "error", "-re", "-f", "lavfi", "-i", "testsrc2=size=640x360:rate=25", "-f", "lavfi", "-i", "sine=frequency=1000:sample_rate=48000", "-map", "0:v", "-map", "1:a"}
		args = append(args, h.videoEncoder()...)
		args = append(args, "-c:a", "aac", "-f", "mpegts", fmt.Sprintf("udp://%s:%d?pkt_size=1316&localaddr=%s", h.multicastGroup, h.ports.Hi, h.multicastLocal), "-progress", "pipe:1", "-nostats")
		h.feed = startProcess(h.t, "ffmpeg multicast", "ffmpeg", args...)
		return
	}
	h.startFeedWithSizes("640x360", "480x270", "320x180")
}

func (h *Harness) startFeedWithSizes(hi, mid, lo string) {
	encoder := h.videoEncoder()
	leg := func(size string, port int) []string {
		args := []string{"-map", "0:v", "-map", "1:a", "-s:v", size}
		args = append(args, encoder...)
		return append(args, "-c:a", "aac", "-b:a", "96k", "-f", "mpegts",
			fmt.Sprintf("udp://127.0.0.1:%d?pkt_size=1316", port))
	}
	args := []string{"-hide_banner", "-loglevel", "error", "-re", "-f", "lavfi", "-i", "testsrc2=size=640x360:rate=25", "-f", "lavfi", "-i", "sine=frequency=1000:sample_rate=48000"}
	args = append(args, leg(hi, h.ports.RelayHi)...)
	args = append(args, leg(mid, h.ports.RelayMid)...)
	args = append(args, leg(lo, h.ports.RelayLo)...)
	args = append(args, "-progress", "pipe:1", "-nostats")
	h.feed = startProcess(h.t, "ffmpeg", "ffmpeg", args...)
}

func (h *Harness) stopFeed() {
	stopProcess(h.feed)
	h.retired = append(h.retired, h.feed)
	h.feed = nil
}

func (h *Harness) restartFeed() {
	h.startFeed()
	h.WaitFor(15*time.Second, "restarted ffmpeg frame progress", func() (bool, string, error) {
		log := processText(h.feed)
		return strings.Contains(log, "frame="), log, nil
	})
}

func (h *Harness) stopNode(signal os.Signal) {
	if h.node == nil {
		return
	}
	_ = h.node.cmd.Process.Signal(signal)
	select {
	case <-h.node.done:
	case <-time.After(3 * time.Second):
		_ = h.node.cmd.Process.Kill()
		<-h.node.done
	}
	h.retired = append(h.retired, h.node)
	h.node = nil
}

// legPorts is the port pair one leg's PTS tap bridges: the port ffmpeg sends
// to, and the port the rendered configuration tells the node to read.
func (h *Harness) legPorts(leg string) (relay, input int) {
	switch leg {
	case "hi":
		return h.ports.RelayHi, h.ports.Hi
	case "mid":
		return h.ports.RelayMid, h.ports.Mid
	case "lo":
		return h.ports.RelayLo, h.ports.Lo
	}
	h.t.Fatalf("no such leg %q: the harness bridges hi, mid and lo", leg)
	return 0, 0
}

// cutLeg and restoreLeg interrupt one named leg.
//
// An earlier lo-only shape was not a decision so much as the only leg anything had
// needed to cut, and it quietly bounded what the harness could measure: on
// hack/live/ladder.cue.tmpl the audio track `a-main` rides the *hi* leg beside
// v1080, so for as long as "lo" was the only interruptible leg, **no test could
// interrupt the audio path at all**. A reproducer that expected missing audio
// positions therefore could not produce one, and read the healthy feed it was
// actually watching as a changed signature.
func (h *Harness) cutLeg(leg string) {
	if tap := h.taps[leg]; tap != nil {
		tap.Close()
		delete(h.taps, leg)
	}
}

func (h *Harness) restoreLeg(leg string) {
	// The listen port was owned by this harness and released by cutLeg, so
	// a bind failure here is a transient thief: under t.Parallel() another
	// harness's reservePorts can hold this number for the moment between its
	// kernel `:0` bind and the Close right after. That socket is gone within
	// milliseconds, so a brief retry is the honest response; a port still
	// taken after two seconds is a real defect and fails by name.
	relay, input := h.legPorts(leg)
	var err error
	for attempt := 0; attempt < 20; attempt++ {
		if err = h.startTap(leg, relay, input); err == nil {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	h.t.Fatalf("%v", err)
}

// startTaps binds the three PTS taps and reports the first failure instead of
// ending the test: a tap bind lost the same release-then-bind race the node's
// "address already in use" retry in newHarness already covers, and the caller
// there retries with freshly reserved ports rather than treating one loser of
// that race differently from the other.
func (h *Harness) startTaps() error {
	h.taps = make(map[string]*udpPTSTap)
	if err := h.startTap("hi", h.ports.RelayHi, h.ports.Hi); err != nil {
		return err
	}
	if err := h.startTap("mid", h.ports.RelayMid, h.ports.Mid); err != nil {
		return err
	}
	return h.startTap("lo", h.ports.RelayLo, h.ports.Lo)
}

func (h *Harness) startTap(name string, listen, target int) error {
	tap, err := newUDPPTSTap(listen, target)
	if err != nil {
		return fmt.Errorf("start %s PTS tap: %w", name, err)
	}
	h.taps[name] = tap
	return nil
}

func (h *Harness) stopTaps() {
	for _, tap := range h.taps {
		tap.Close()
	}
	h.taps = nil
}

func (h *Harness) metric(name string) (float64, bool, string, error) {
	body, err := h.metrics()
	if err != nil {
		return 0, false, string(body), err
	}
	value, ok := ParseMetrics(body)[name]
	return value, ok, string(body), nil
}

func (h *Harness) WaitFor(timeout time.Duration, description string, observe func() (bool, string, error)) {
	h.t.Helper()
	deadline := time.Now().Add(timeout)
	var last string
	var lastErr error
	for time.Now().Before(deadline) {
		ok, observation, err := observe()
		last, lastErr = observation, err
		if err == nil && ok {
			return
		}
		select {
		case <-time.After(100 * time.Millisecond):
		case <-h.t.Context().Done():
			h.t.Fatalf("%s\n%s", description, h.diagnostics(last, lastErr))
		}
	}
	h.t.Fatalf("timed out waiting for %s\n%s", description, h.diagnostics(last, lastErr))
}

func (h *Harness) get(client *http.Client, target string) ([]byte, int, error) {
	response, err := client.Get(target)
	if err != nil {
		return nil, 0, err
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	return body, response.StatusCode, err
}

func (h *Harness) metrics() ([]byte, error) {
	body, status, err := h.get(h.control, h.controlBase+"/metrics")
	if err == nil && status != 200 {
		err = fmt.Errorf("metrics status %d", status)
	}
	return body, err
}

func (h *Harness) diagnostics(last string, err error) string {
	return fmt.Sprintf("last=%q error=%v\nfeed:\n%s\nnode:\n%s", last, err, processText(h.feed), processText(h.node))
}

func stopProcess(p *Process) {
	if p == nil || p.cmd == nil || p.cmd.Process == nil {
		return
	}
	_ = p.cmd.Process.Signal(os.Interrupt)
	select {
	case <-p.done:
	case <-time.After(3 * time.Second):
		_ = p.cmd.Process.Kill()
		<-p.done
	}
}

func (h *Harness) Close() {
	if h.closed {
		return
	}
	h.closed = true
	stopProcess(h.node)
	stopProcess(h.feed)
	h.stopTaps()
	for _, port := range []int{h.ports.Control, h.ports.Public} {
		if port == 0 {
			continue
		}
		listener, err := net.Listen("tcp4", fmt.Sprintf("127.0.0.1:%d", port))
		if err != nil {
			h.t.Errorf("owned port %d remains bound: %v", port, err)
			continue
		}
		_ = listener.Close()
	}
	for _, port := range []int{h.ports.Hi, h.ports.Mid, h.ports.Lo, h.ports.RelayHi, h.ports.RelayMid, h.ports.RelayLo} {
		if port == 0 {
			continue
		}
		socket, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: port})
		if err != nil {
			h.t.Errorf("owned UDP port %d remains bound: %v", port, err)
			continue
		}
		_ = socket.Close()
	}
	if h.t.Failed() {
		h.persistReport("failure", nil)
	}
}

func (h *Harness) persistReport(kind string, evidence any) string {
	root := os.Getenv("LIVE_REPORT_DIR")
	if root == "" {
		root = filepath.Join(h.tmp, "reports")
	}
	dir := filepath.Join(root, strings.ReplaceAll(h.t.Name(), "/", "-")+"-"+time.Now().UTC().Format("20060102T150405.000000000Z"))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		h.t.Errorf("creating report: %v", err)
		return ""
	}
	sha, _ := exec.Command("git", "rev-parse", "HEAD").Output()
	ffmpeg, _ := exec.Command("ffmpeg", "-version").Output()
	report := map[string]any{"kind": kind, "test": h.t.Name(), "at": time.Now().UTC(), "sha": strings.TrimSpace(string(sha)), "go": runtime.Version(), "ffmpeg": strings.SplitN(string(ffmpeg), "\n", 2)[0], "evidence": evidence}
	body, _ := json.MarshalIndent(report, "", "  ")
	_ = os.WriteFile(filepath.Join(dir, "report.json"), body, 0o644)
	_ = os.WriteFile(filepath.Join(dir, "feed.log"), []byte(processText(h.feed)), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "node.log"), []byte(processText(h.node)), 0o644)
	for i, process := range h.retired {
		_ = os.WriteFile(filepath.Join(dir, fmt.Sprintf("retired-%02d-%s.log", i, strings.ReplaceAll(process.name, " ", "-"))), []byte(processText(process)), 0o644)
	}
	return dir
}

func repoRoot(t *testing.T) string {
	t.Helper()
	abs, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	return abs
}

// startSamplerFor runs hack/tsfeed/sample.py against this harness's node for at
// most seconds, and is stopped explicitly by whoever started it: sample.py's own
// --duration is a fixed loop rather than a "run until told", so callers pass a
// generous upper bound and terminate it early through the same SIGINT plumbing
// every other harness child uses.
//
// It lives here rather than beside the composed macOS lane that first needed it
// because RSS and goroutine count are not macOS facts. A soak that watches a
// channel for two hours needs exactly this sampler, and a second copy of it
// would be a second thing to keep honest.
func startSamplerFor(t *testing.T, h *Harness, seconds int, tracks ...string) *Process {
	t.Helper()
	sampler := startProcess(t, "sample.py", "python3",
		filepath.Join(repoRoot(t), "hack", "tsfeed", "sample.py"),
		"--control", h.controlBase, "--pid", strconv.Itoa(h.node.cmd.Process.Pid),
		"--duration", strconv.Itoa(seconds), "--channel", "ladder",
		"--tracks", strings.Join(tracks, ","))
	t.Cleanup(func() { stopProcess(sampler) })
	return sampler
}

type sampleRow struct {
	AtSeconds  float64 `json:"atSeconds"`
	RSSMB      float64 `json:"rssMB"`
	Goroutines int     `json:"goroutines"`
}

// parseSamplerOutput reads sample.py's own printed columns positionally
// (whitespace-split; every column sample.py prints is itself
// whitespace-free -- "fresh(...)" values and the trailing
// "lifecycle/health" column both use "/" rather than a space as their
// internal separator) rather than re-deriving RSS/goroutines from
// /metrics directly, so the evidence in the Markdown report is provably
// the same text sample.py's own stdout carries.
func parseSamplerOutput(text string) []sampleRow {
	var rows []sampleRow
	for _, line := range strings.Split(text, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 8 {
			continue
		}
		at, err := strconv.ParseFloat(fields[0], 64)
		if err != nil {
			continue // the header row, or a line sample.py never printed as data
		}
		rss, rssErr := strconv.ParseFloat(fields[6], 64)
		goroutines, goroutinesErr := strconv.Atoi(fields[7])
		if rssErr != nil || goroutinesErr != nil {
			continue
		}
		rows = append(rows, sampleRow{AtSeconds: at, RSSMB: rss, Goroutines: goroutines})
	}
	return rows
}
