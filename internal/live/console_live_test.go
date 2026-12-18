//go:build live

package live

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/config"
)

// The operator console's live lane (#1513, epic #1506): a node of two channels,
// a Prometheus in Docker scraping it and real Chrome driven through the console
// by hack/player/console.mjs, with the rig's own gates (Docker, the pinned
// image) and its Prometheus readers beside the one test.

// consolePrometheusImage is the Prometheus the console lane scrapes the node
// with: prom/prometheus v3.15.1, pinned by its index digest (user decision on
// #1513). The lane never pulls it; requireDocker names the pull.
const consolePrometheusImage = "prom/prometheus@sha256:fa3302279710be2f21a8301ec17a8b4f2301fd829bd113839b3b6b02b6f191a2"

// consoleScrape is the scrape interval (user decision on #1513): the shortest
// a lane of a few minutes fills a chart with.
const consoleScrape = 5 * time.Second

// requireDocker is requirePlayerDriver's gate for the lane's Prometheus: skip,
// with the command that fixes it, on each missing prerequisite. It installs and
// pulls nothing itself.
func requireDocker(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("the console lane runs Prometheus in Docker; install Docker Desktop: brew install --cask docker")
	}
	if err := exec.Command("docker", "info").Run(); err != nil {
		t.Skip("the Docker daemon is not answering; start Docker Desktop")
	}
	info, _ := exec.Command("docker", "info", "--format", "{{.OperatingSystem}}").Output()
	if reason := consoleDockerSkip(runtime.GOOS, string(info)); reason != "" {
		t.Skip(reason)
	}
	if err := exec.Command("docker", "image", "inspect", consolePrometheusImage).Run(); err != nil {
		t.Skip("the pinned Prometheus image is not pulled; run: docker pull " + consolePrometheusImage)
	}
}

// startPrometheus runs consolePrometheusImage scraping this node's control port
// every consoleScrape, published on the port the template's prometheus.url
// names, and removes the container at cleanup. It returns the container's name.
//
// Docker Desktop's host.docker.internal reaches the Mac's loopback, which every
// template binds the control plane to (measured on #1513). On any other Docker,
// which requireDocker admits only off macOS (#1549), the container shares the
// host's network instead and listens on the loopback port itself.
func startPrometheus(t *testing.T, h *Harness) string {
	t.Helper()
	name := fmt.Sprintf("open-origin-live-prometheus-%d-%d", os.Getpid(), h.ports.Prometheus)
	info, _ := exec.Command("docker", "info", "--format", "{{.OperatingSystem}}").Output()
	target := fmt.Sprintf("127.0.0.1:%d", h.ports.Control)
	run := []string{"create", "--name", name, "--network", "host", consolePrometheusImage,
		"--config.file=/etc/prometheus/prometheus.yml", fmt.Sprintf("--web.listen-address=127.0.0.1:%d", h.ports.Prometheus)}
	if strings.Contains(string(info), "Docker Desktop") {
		target = fmt.Sprintf("host.docker.internal:%d", h.ports.Control)
		run = []string{"create", "--name", name, "-p", fmt.Sprintf("127.0.0.1:%d:9090", h.ports.Prometheus),
			consolePrometheusImage, "--config.file=/etc/prometheus/prometheus.yml"}
	}
	yml := filepath.Join(h.tmp, "prometheus.yml")
	body := fmt.Sprintf("global:\n  scrape_interval: %s\nscrape_configs:\n  - job_name: open-origin\n    static_configs:\n      - targets: [%q]\n",
		consoleScrape, target)
	if err := os.WriteFile(yml, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	docker := func(args ...string) {
		t.Helper()
		if out, err := exec.Command("docker", args...).CombinedOutput(); err != nil {
			t.Fatalf("docker %s: %v\n%s", strings.Join(args, " "), err, out)
		}
	}
	t.Cleanup(func() { _ = exec.Command("docker", "rm", "-f", name).Run() })
	docker(run...)
	// Copied in rather than bind-mounted, so no file-sharing setting decides it.
	docker("cp", yml, name+":/etc/prometheus/prometheus.yml")
	// The reservation hands the port to Docker as startNode hands the node its own.
	func() {
		portHandover.RLock()
		defer portHandover.RUnlock()
		h.reservation.yield(h.ports.Prometheus)
		docker("start", name)
	}()
	return name
}

// prometheusSamples is how many samples of query's first series Prometheus
// holds, through its own HTTP API.
func prometheusSamples(h *Harness, query string) (int, string, error) {
	target := fmt.Sprintf("http://127.0.0.1:%d/api/v1/query?query=%s", h.ports.Prometheus, url.QueryEscape(query))
	body, status, err := h.get(h.control, target)
	if err != nil || status != http.StatusOK {
		return 0, string(body), err
	}
	var answer struct {
		Data struct {
			Result []struct {
				Value [2]any `json:"value"`
			} `json:"result"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &answer); err != nil || len(answer.Data.Result) == 0 {
		return 0, string(body), err
	}
	text, _ := answer.Data.Result[0].Value[1].(string)
	n, err := strconv.Atoi(text)
	return n, string(body), err
}

// TestPlayersDriveTheOperatorConsole is the operator console driven in real
// Chrome against a node of two channels, one cut to filler, and a real
// Prometheus (#1513, epic #1506, PRD SC-1 to SC-6; redesigned in #1550):
// hack/player/console.mjs checks the overview and its fleet line, the channel
// page's layout and its folded sections, the trends, the player over HLS and
// then DASH, each bar spanning its own window, the programme table's catch-up
// programmes with their health, a recorded programme caught up on from its
// start over HLS and over DASH with Back to live returning to the edge
// (#1551), the timeline's filler span, and the edit drawer: the player playing
// on under it, an expression's evaluated value, an edit applied, one
// refused as stale and one refused per field. Named TestPlayers* so `make live-player` runs it
// (lead decision on #1513).
//
// The sender is the harness's own ffmpeg ladder over UDP, as every player
// lane's: the lane is about the page, not about ingest.
func TestPlayersDriveTheOperatorConsole(t *testing.T) {
	t.Parallel()
	requirePlayerDriver(t)
	requireDocker(t)
	h := newConsoleHarness(t)
	h.expectsWarning("outcome=refused status=412",
		"the drive saves the cut channel's declaration through the editor against a tag another save has moved, and the node logs the refused transaction")
	h.expectsWarning("outcome=refused status=422",
		"the drive's last step saves an invalid window through the editor, and the node logs the refused transaction")
	container := startPrometheus(t, h)
	waitForLive(t, h, "v1080", "v720", "a-main")
	if err := waitForMetricTextNonFatal(h, waitForLiveBound, "cut LIVE", func(text string) bool {
		return strings.Contains(text, `open_origin_channel_state{channel="cut",state="LIVE"} 1`)
	}); err != nil {
		t.Fatal(err)
	}
	// The trends route needs two samples to learn the scrape interval from
	// (series.go); three is one more than that, so a chart has a line to draw.
	h.WaitFor(time.Minute, "Prometheus holding three scrapes of the node", func() (bool, string, error) {
		n, body, err := prometheusSamples(h, `count_over_time(open_origin_channel_state{channel="ladder",state="LIVE"}[5m])`)
		return n >= 3, body, err
	})

	h.cutLeg("lo")
	if err := waitForMetricTextNonFatal(h, 30*time.Second, "cut on FILLER", func(text string) bool {
		return strings.Contains(text, `open_origin_channel_state{channel="cut",state="FILLER"} 1`)
	}); err != nil {
		t.Fatal(err)
	}

	cfg, err := config.Load(config.FromFile(h.configPath))
	if err != nil {
		t.Fatal(err)
	}
	ladder := cfg.Channels["ladder"]
	screens := filepath.Join(h.tmp, "screens")
	run := runConsoleDriver(t, 8*time.Minute, "--base-url", h.controlBase, "--live-channel", "ladder", "--cut-channel", "cut",
		"--hls-window", fmt.Sprint(ladder.EffectiveHLSWindow().Seconds()),
		"--segment", fmt.Sprint(ladder.SegmentDuration.Duration().Seconds()), "--out", screens)
	logs, _ := exec.Command("docker", "logs", container).CombinedOutput()
	dir := h.persistReport("player-console", map[string]any{"driver": run, "prometheus": container, "prometheusLog": string(logs)})
	if dir != "" {
		_ = os.CopyFS(filepath.Join(dir, "screens"), os.DirFS(screens))
	}
	if run.Overall != "passed" {
		t.Fatalf("the console drive: overall %q, want passed; evidence in %s\n%s\nstderr:\n%s", run.Overall, dir, run.Report, run.Stderr)
	}
	t.Logf("the console drive passed; evidence in %s", dir)
	h.Close()
}

// consoleProgrammeLength is the ladder's programmes in the console lane
// (#1551): back to back, so a programme is recorded within a minute of LIVE
// and the next airs. The driver picks the newest recorded one for each
// protocol, which began at most two lengths and the table's 5 s refresh
// before it is clicked, 37 s; it plays for under 15 s (a startup and
// hack/player/console.mjs's plays), so 8·d leaves the pick inside the
// ladder's 120 s window, where its documents are served, while they are read,
// and long enough to play on for those seconds from its start.
const consoleProgrammeLength = 8 * matrixSegment

// newConsoleHarness is newHarness on the console template with the ladder
// given a schedule of consoleProgrammeLength programmes, written into its own
// member: the editor reads a member from the one field that declares it (#1544).
func newConsoleHarness(t *testing.T) *Harness {
	t.Helper()
	body, err := os.ReadFile(filepath.Join("..", "..", "hack", "live", "console.cue.tmpl"))
	if err != nil {
		t.Fatal(err)
	}
	window := []byte(`window:          "120s"`)
	if n := bytes.Count(body, window); n != 1 {
		t.Fatalf("the console template declares %s %d times, want once, the ladder's", window, n)
	}
	body = bytes.Replace(body, window,
		fmt.Appendf(nil, "%s\n\t\t%s", window, scheduleField(writeShortProgrammes(t, consoleProgrammeLength, 0))), 1)
	return newHarnessFromBody(t, "console", body, feedChoice{})
}

// runConsoleDriver is runDriver for hack/player/console.mjs.
func runConsoleDriver(t *testing.T, timeout time.Duration, args ...string) driverRun {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "node", append([]string{filepath.Join(playerDir(t), "console.mjs")}, args...)...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	runErr := cmd.Run()
	run := driverRun{Args: args, Stderr: stderr.String(), Report: json.RawMessage(bytes.TrimSpace(stdout.Bytes()))}
	var exitErr *exec.ExitError
	if errors.As(runErr, &exitErr) {
		run.ExitCode = exitErr.ExitCode()
	} else if runErr != nil {
		t.Fatalf("running console.mjs: %v\nstderr:\n%s", runErr, stderr.String())
	}
	var parsed struct {
		Overall string `json:"overall"`
	}
	if err := json.Unmarshal(run.Report, &parsed); err != nil {
		t.Fatalf("console.mjs stdout was not JSON: %v\nstdout:\n%s\nstderr:\n%s", err, stdout.String(), stderr.String())
	}
	run.Overall = parsed.Overall
	return run
}
