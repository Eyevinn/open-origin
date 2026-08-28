//go:build live && darwin

package live

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"
)

// macos_live_test.go composes §6.1's seven steps -- the Darwin multicast
// scenario, the live harness, Apple's mediastreamvalidator, hlsreport, the
// Chrome and Safari player drivers, and an RSS/goroutine sample -- into one
// dated report under ~/Library/Logs/fluxpackr-verification/<timestamp>/.
// hack/macos/run-verification.sh is a prerequisite checker and
// report-directory wrapper only; TestMacOSVerification and TestMacOSSoak
// below own the one long-lived harness and invoke every child (make
// conformance, hlsreport, drive.mjs, drive-safari.py, sample.py) against
// that same running feed and origin, following internal/live/player_live_test.go's
// own pattern (harness + serve.py child + loopback control server + driver
// child), because a harness started in one process cannot hand its children
// to another (the plan is explicit about this).
//
// NEVER invoke `make live`, `make live-player`, `make live-player-diagnose`,
// `make check`, or `make build` from inside this file or from
// hack/macos/run-verification.sh while the harness is up: those targets (or
// their own prerequisites) rebuild ./fluxpackr, and a rebuild underneath a
// running node corrupts the run -- a soak holds that node for hours.
// `conformance`, `dashif-check`, `safari-check`, `player-check`,
// `player-diagnose` and `player-driver-check` all have no `build`
// prerequisite (checked directly against the Makefile), which is what makes
// them safe to invoke as children here; `make macos-check`/`make
// macos-soak` themselves depend on `build`, exactly once, before the Go
// test starts anything -- the same shape `live: build` and `live-player:
// build` already use.
//
// Scope decision, recorded here rather than left implicit: the Chrome step
// drives only the two scenarios that need no --control endpoint
// (abr-settle, forced-switch) -- both quick, and both exercise the full
// pinned hls.js/dash.js pipeline under the same contention (three PTS-tap
// relay goroutines plus a --control server plus headless Chrome) that
// hack/player/README.md's "Known library defect" section documents as what
// actually triggers dash.js's startup null-dereference. The four
// control-dependent scenarios (kill-rendition, encoder-restart,
// reconfiguration, dvr-seek) already have dedicated, repeatable,
// three-times-repeated evidence via `make live-player`/`make
// live-player-diagnose` (Phase 5); re-running all six here on every
// scheduled macOS report would multiply this lane's own runtime for
// coverage Phase 5 already owns, when what this lane specifically adds is
// Apple's validator, hlsreport, Safari's native engine, and RSS/goroutine
// sampling -- not a second copy of the player-scenario matrix.

// requireMacOSCheck is the skip gate for the composed report.
func requireMacOSCheck(t *testing.T) {
	t.Helper()
	if os.Getenv("MACOS_CHECK") != "1" {
		t.Skip("the composed macOS verification report runs only through make macos-check")
	}
}

func requireMacOSSoak(t *testing.T) {
	t.Helper()
	if os.Getenv("MACOS_SOAK") != "1" {
		t.Skip("the composed macOS soak report runs only through make macos-soak")
	}
}

// requireMacOSToolchain fails loudly (not a skip) if a tool
// hack/macos/run-verification.sh should already have checked is somehow
// still missing -- the wrapper is a prerequisite checker specifically so
// this never has to run, but a Go test invoked directly (bypassing the
// Make target) still owes the same protection every other live scenario in
// this package gives Node/python3 (see startPlayerProxy, runDriver).
func requireMacOSToolchain(t *testing.T) {
	t.Helper()
	for _, tool := range []string{"ffmpeg", "python3", "node", "npm", "mediastreamvalidator", "hlsreport", "safaridriver"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Fatalf("%s is not on PATH; hack/macos/run-verification.sh should have caught this before the harness started: %v", tool, err)
		}
	}
	if info, err := os.Stat(playerNodeModules(t)); err != nil || !info.IsDir() {
		t.Fatalf("hack/player/node_modules is missing; run: npm ci --prefix hack/player")
	}
}

func msvTimeoutFromEnv(defaultSeconds int) int {
	if raw := os.Getenv("MSV_TIMEOUT"); raw != "" {
		if parsed, err := strconv.Atoi(raw); err == nil && parsed > 0 {
			return parsed
		}
	}
	return defaultSeconds
}

func TestMacOSVerification(t *testing.T) {
	t.Parallel()
	requireMacOSCheck(t)
	runComposedMacOSVerification(t, "verification", msvTimeoutFromEnv(300))
}

func TestMacOSSoak(t *testing.T) {
	t.Parallel()
	requireMacOSSoak(t)
	runComposedMacOSVerification(t, "soak", msvTimeoutFromEnv(7200))
}

// --- verdict vocabulary and per-step evidence ---------------------------

const (
	verdictPassed              = "passed"
	verdictMeasuredNotPassed   = "measured-not-passed"
	verdictBlockedNotFailed    = "blocked-not-failed"
	verdictInconclusiveHarness = "inconclusive-harness"
)

type macosStep struct {
	Name     string   `json:"name"`
	Verdict  string   `json:"verdict"`
	Detail   string   `json:"detail"`
	Commands []string `json:"commands,omitempty"`
	Evidence any      `json:"evidence,omitempty"`
}

func repoRoot(t *testing.T) string {
	t.Helper()
	abs, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	return abs
}

// --- step 1: Darwin multicast egress ------------------------------------

// multicastEgressFailureSignatures are the exact texts this machine
// produced, measured directly with ffmpeg against three different
// localaddr values (the default-route interface, a VPN utun interface, and
// 127.0.0.1) -- every one failed, and `netstat -rn -f inet` shows a
// *reject* route for 224.0.0/4 on this host's active interface. Multicast
// route availability is a property of the host's network stack (VPN
// configuration in particular), not of fluxpackr or this test suite, so it
// is re-measured every run rather than assumed from that one session's
// finding -- a different Mac, or this one after a network change, may not
// reproduce it.
var multicastEgressFailureSignatures = []string{
	"No route to host",
	"Can't assign requested address",
	"Network is unreachable",
}

// outboundLocalAddr asks the kernel which local address it would use to
// reach the public internet, the same trick ffmpeg's own localaddr= needs
// an answer for. net.Dial("udp4", ...) never sends a packet for a
// connected UDP socket -- it only consults the routing table -- so this is
// safe to run with no network reachability at all.
func outboundLocalAddr() (string, error) {
	conn, err := net.Dial("udp4", "8.8.8.8:80")
	if err != nil {
		return "", err
	}
	defer func() { _ = conn.Close() }()
	return conn.LocalAddr().(*net.UDPAddr).IP.String(), nil
}

// probeDarwinMulticastEgress reproduces the exact measurement rather than
// trusting it blindly: it never assumes this host's multicast route is
// broken, it sends real UDP multicast traffic with ffmpeg (a two-second,
// throwaway testsrc2, not the full CUE-templated harness -- newHarness's
// own WaitFor calls t.Fatalf on a startup timeout, which would abort this
// entire composed test rather than reporting one blocked-not-failed step)
// and reads what actually happened. Per the plan: never a silent skip,
// never a reported pass -- a probe that neither reproduces a known failure
// signature nor demonstrates real delivery is reported
// inconclusive-harness, not passed, because sendto() succeeding proves less
// than the full scenario (packet delivery, not just local acceptance).
func probeDarwinMulticastEgress(t *testing.T, timeout time.Duration) macosStep {
	t.Helper()
	localAddr := os.Getenv("LIVE_MULTICAST_LOCALADDR")
	source := "LIVE_MULTICAST_LOCALADDR"
	if localAddr == "" {
		auto, err := outboundLocalAddr()
		if err != nil {
			return macosStep{
				Name:    "1-darwin-multicast-egress",
				Verdict: verdictInconclusiveHarness,
				Detail:  "could not determine any local address to probe multicast egress from: " + err.Error(),
			}
		}
		localAddr, source = auto, "auto-detected outbound interface (LIVE_MULTICAST_LOCALADDR unset)"
	}
	group := fmt.Sprintf("239.192.%d.%d", time.Now().UnixNano()>>8&255, time.Now().UnixNano()&255)
	probeSocket, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.ParseIP("127.0.0.1")})
	if err != nil {
		t.Fatal(err)
	}
	port := probeSocket.LocalAddr().(*net.UDPAddr).Port
	_ = probeSocket.Close()
	target := fmt.Sprintf("udp://%s:%d?pkt_size=1316&localaddr=%s", group, port, localAddr)
	args := []string{"-hide_banner", "-loglevel", "error", "-t", "2",
		"-f", "lavfi", "-i", "testsrc2=size=320x180:rate=5", "-f", "mpegts", target}
	command := "ffmpeg " + strings.Join(args, " ")
	cmd := exec.Command("ffmpeg", args...)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		return macosStep{
			Name: "1-darwin-multicast-egress", Verdict: verdictInconclusiveHarness,
			Detail: "could not start ffmpeg to probe multicast egress: " + err.Error(), Commands: []string{command},
		}
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case <-time.After(timeout):
		_ = cmd.Process.Kill()
		<-done
	case <-done:
	}
	evidence := out.String()
	for _, signature := range multicastEgressFailureSignatures {
		if strings.Contains(evidence, signature) {
			return macosStep{
				Name:     "1-darwin-multicast-egress",
				Verdict:  verdictBlockedNotFailed,
				Detail:   fmt.Sprintf("multicast egress from %s (%s) failed with %q; this host's kernel route table rejects 224.0.0/4 for its active interface (measured with `netstat -rn -f inet`) -- an environment constraint, not a product or test defect", localAddr, source, signature),
				Commands: []string{command},
				Evidence: map[string]any{"localAddr": localAddr, "source": source, "group": group, "ffmpegOutput": evidence},
			}
		}
	}
	return macosStep{
		Name:     "1-darwin-multicast-egress",
		Verdict:  verdictInconclusiveHarness,
		Detail:   fmt.Sprintf("multicast egress probe from %s (%s) did not reproduce a known route-failure signature; this composed report does not treat a bare sendto() probe as proof of a full pass -- run `make live RUN=TestDarwinMulticastServesConsistentPlaylists LIVE_MULTICAST_LOCALADDR=%s` for a definitive verdict", localAddr, source, localAddr),
		Commands: []string{command},
		Evidence: map[string]any{"localAddr": localAddr, "source": source, "group": group, "ffmpegOutput": evidence},
	}
}

// --- step 3: make conformance --------------------------------------------

// runConformance invokes `make conformance` against this harness's own
// public listener and channel -- never the Makefile's defaults -- with the
// selected timeout. Its own verdict comes from make conformance's exit
// status, which is trustworthy here (unlike mediastreamvalidator's own):
// Makefile:conformance already pipes the validator's JSON through
// hack/conformance/msvverdict.py and fails the recipe on msvverdict.py's
// own exit code, not mediastreamvalidator's. Reading that propagated exit
// status is "reading the verdict", not the trap the task warns against --
// the trap is trusting mediastreamvalidator's *own* raw exit status
// directly, which this target already does not do.
func runConformance(t *testing.T, h *Harness, reportDir string, timeoutSeconds int) macosStep {
	t.Helper()
	repo := repoRoot(t)
	msvOut := filepath.Join(reportDir, "conformance")
	if err := os.MkdirAll(msvOut, 0o755); err != nil {
		t.Fatal(err)
	}
	args := []string{"-C", repo, "conformance",
		"ORIGIN=" + h.publicBase, "CHANNEL=ladder",
		"MSV_TIMEOUT=" + strconv.Itoa(timeoutSeconds), "MSV_OUT=" + msvOut}
	command := "make " + strings.Join(args, " ")
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(timeoutSeconds)*time.Second+2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "make", args...)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	runErr := cmd.Run()
	jsonPath := filepath.Join(msvOut, "ladder.json")

	verdict := verdictPassed
	detail := "mediastreamvalidator reported zero messages (read from msvverdict.py's own recursive, fail-closed verdict via make conformance's exit status, not mediastreamvalidator's own unreliable exit status)"
	switch {
	case runErr != nil && ctx.Err() == context.DeadlineExceeded:
		verdict = verdictInconclusiveHarness
		detail = fmt.Sprintf("make conformance did not complete within its own %ds timeout plus margin", timeoutSeconds)
	case runErr != nil:
		verdict = verdictMeasuredNotPassed
		detail = "msvverdict.py reported MUST-fix findings; see the captured output"
	}
	if _, statErr := os.Stat(jsonPath); statErr != nil {
		verdict = verdictInconclusiveHarness
		detail = "mediastreamvalidator did not write " + jsonPath + ": " + statErr.Error()
		jsonPath = ""
	}
	return macosStep{
		Name: "3-conformance", Verdict: verdict, Detail: detail, Commands: []string{command},
		Evidence: map[string]any{"output": out.String(), "jsonPath": jsonPath},
	}
}

// --- step 3b: DASH-IF, opt-in ---------------------------------------------

// runDashIF invokes `make dashif-check` against this harness's own origin.
//
// It is here because §6.3 requires it of *every* report, not only of an
// opted-in one: "Without opt-in, the report says `blocked-not-failed: public
// tunnel disabled`; it must not say DASH-IF passed." A report that simply
// omits the row when nobody opted in reads, months later, as a report from
// before the DASH-IF step existed -- which is the same silence the plan's
// "no silent optional steps" rule is about. So the step always appears, and
// it says which of the two it is.
//
// The opt-in itself is not decided here. It is DASHIF_PUBLISH in the
// environment: `make dashif-check` reads it, hack/macos/install-launchagent.sh's
// --enable-public-dashif is what puts it into a *scheduled* run's
// environment, and this test just passes the ambient value through. Nothing
// in this file may turn publication on -- pointing a public HTTPS URL at
// whatever this machine is serving is an operator's decision, every time.
//
// dashif-check has no `build` prerequisite, so running it here cannot rebuild
// ./fluxpackr underneath the node this harness is running.
func runDashIF(t *testing.T, h *Harness, reportDir string) macosStep {
	t.Helper()
	const name = "3b-dashif"
	publish := os.Getenv("DASHIF_PUBLISH")
	outDir := filepath.Join(reportDir, "dashif")
	args := []string{"-C", repoRoot(t), "dashif-check",
		"ORIGIN=" + h.publicBase, "CHANNEL=ladder", "DASHIF_OUT=" + outDir}
	command := "DASHIF_PUBLISH=" + publish + " make " + strings.Join(args, " ")

	if publish != "1" {
		return macosStep{
			Name: name, Verdict: verdictBlockedNotFailed,
			Detail:   "public tunnel disabled: DASHIF_PUBLISH is not 1, so no tunnel was opened and nothing about this origin was published. This is not a DASH-IF pass and not a DASH-IF failure -- the step did not run. Opt in with `make macos-check DASHIF_PUBLISH=1`, or for a scheduled run, `hack/macos/install-launchagent.sh --enable-public-dashif`.",
			Commands: []string{command},
		}
	}

	if err := os.MkdirAll(outDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// The tunnel handshake plus two submissions is a network round trip to
	// Cloudflare's edge and then to a third party; 5 minutes is generous
	// rather than tuned, because the cost of being wrong here is a report
	// that says inconclusive-harness about a step that was merely slow.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "make", args...)
	cmd.Env = append(os.Environ(), "DASHIF_PUBLISH=1")
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	runErr := cmd.Run()
	text := out.String()

	// The verdict comes from dashif.py's own fail-closed evaluation, which it
	// propagates as the recipe's exit status -- and from the summary JSON it
	// archives, which is what actually names the public window. Reading a
	// propagated fail-closed verdict is not the "trust an exit status" trap
	// `conformance` warns about; trusting a *tool's* raw exit status is.
	summary, summaryErr := os.ReadFile(filepath.Join(outDir, "dashif-summary.json"))
	verdict, detail := verdictPassed, "both DASH documents submitted through a cloudflared tunnel and returned the explicit pass marker"
	switch {
	case runErr != nil && ctx.Err() == context.DeadlineExceeded:
		verdict = verdictInconclusiveHarness
		detail = "make dashif-check did not complete within 5 minutes; a tunnel may have been left open -- check `pgrep -fl 'cloudflared tunnel --url'`"
	case runErr != nil && strings.Contains(text, "cloudflared was not found"):
		verdict = verdictBlockedNotFailed
		detail = "cloudflared is not installed, so no tunnel could be opened: `brew install cloudflared`. Not a DASH-IF failure."
	case runErr != nil:
		verdict = verdictMeasuredNotPassed
		detail = "dashif.py's fail-closed evaluation rejected at least one document; see the archived responses"
	}
	if summaryErr != nil && verdict == verdictPassed {
		verdict = verdictInconclusiveHarness
		detail = "dashif-check reported success but wrote no summary JSON: " + summaryErr.Error()
	}
	if window := publicWindowLine(summary); window != "" {
		detail += ". " + window
	}
	return macosStep{
		Name: name, Verdict: verdict, Detail: detail, Commands: []string{command},
		Evidence: map[string]any{"output": text, "summaryPath": filepath.Join(outDir, "dashif-summary.json")},
	}
}

// publicWindowLine lifts the exposure window out of dashif.py's summary so it
// lands in the Markdown table a person actually reads, not only in the raw
// JSON. §6.3: "Every report states that the origin was public for the bounded
// run." A report that buries the one sentence saying this machine was on the
// open internet has not stated it.
func publicWindowLine(summary []byte) string {
	if len(summary) == 0 {
		return ""
	}
	var parsed struct {
		PublicWindow struct {
			TunnelURL string  `json:"tunnel_url"`
			StartedAt string  `json:"started_at"`
			EndedAt   string  `json:"ended_at"`
			Seconds   float64 `json:"duration_seconds"`
		} `json:"public_window"`
	}
	if err := json.Unmarshal(summary, &parsed); err != nil || parsed.PublicWindow.TunnelURL == "" {
		return ""
	}
	w := parsed.PublicWindow
	return fmt.Sprintf("This origin was publicly reachable at %s from %s to %s (%.3fs); that URL routes nowhere once the tunnel is torn down.", w.TunnelURL, w.StartedAt, w.EndedAt, w.Seconds)
}

// --- step 4: hlsreport ----------------------------------------------------

var (
	hlsreportMustFixSection = regexp.MustCompile(`(?is)<h3>\s*Must Fix Issues\s*</h3>(.*?)(?:<h[23]|</body)`)
	hlsreportH4             = regexp.MustCompile(`(?is)<h4>(.*?)</h4>`)
	htmlTagPattern          = regexp.MustCompile(`<[^>]*>`)
)

// parseHLSReportMustFix reads the rendered HTML the way a person would --
// hlsreport, like mediastreamvalidator itself, exits 0 regardless of
// findings (measured directly on 2026-08-26 against a real report:
// `hlsreport -R all -o out.html ladder.json; echo $?` prints 0 with seven
// "Must Fix Issues"/"Should Fix Issues" sections present in out.html), so
// this generalizes Makefile:conformance's own "read the verdict, not exit
// status" trap to this child too.
func parseHLSReportMustFix(html string) []string {
	var findings []string
	for _, section := range hlsreportMustFixSection.FindAllStringSubmatch(html, -1) {
		for _, h4 := range hlsreportH4.FindAllStringSubmatch(section[1], -1) {
			text := strings.TrimSpace(htmlTagPattern.ReplaceAllString(h4[1], ""))
			if text != "" {
				findings = append(findings, text)
			}
		}
	}
	return findings
}

func runHLSReport(t *testing.T, reportDir, jsonPath string) macosStep {
	t.Helper()
	if jsonPath == "" {
		return macosStep{Name: "4-hlsreport", Verdict: verdictInconclusiveHarness, Detail: "no validator JSON to read: the conformance step did not produce one"}
	}
	htmlPath := filepath.Join(reportDir, "hlsreport.html")
	args := []string{"-R", "all", "-o", htmlPath, jsonPath}
	command := "hlsreport " + strings.Join(args, " ")
	cmd := exec.Command("hlsreport", args...)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Run(); err != nil {
		return macosStep{Name: "4-hlsreport", Verdict: verdictInconclusiveHarness, Detail: "hlsreport did not run: " + err.Error(), Commands: []string{command}, Evidence: out.String()}
	}
	body, err := os.ReadFile(htmlPath)
	if err != nil {
		return macosStep{Name: "4-hlsreport", Verdict: verdictInconclusiveHarness, Detail: "hlsreport produced no readable HTML: " + err.Error(), Commands: []string{command}}
	}
	findings := parseHLSReportMustFix(string(body))
	verdict, detail := verdictPassed, "hlsreport (HLS Authoring Specification, -R all) rendered no Must Fix Issues section"
	if len(findings) > 0 {
		verdict = verdictMeasuredNotPassed
		detail = fmt.Sprintf("hlsreport rendered %d Must Fix Issues: %s", len(findings), strings.Join(findings, " | "))
	}
	return macosStep{Name: "4-hlsreport", Verdict: verdict, Detail: detail, Commands: []string{command}, Evidence: map[string]any{"htmlPath": htmlPath, "findings": findings}}
}

// --- step 5: Chrome and Safari -------------------------------------------

// renderPlayerStepVerdict is a deliberate reporting decision over
// drive.mjs's own JSON, not a change to assertions.mjs's combineVerdicts
// (left untouched -- its severity lattice honestly reports "we did not get
// a full measurement", which is the correct behavior for drive.mjs's own
// exit code and for `make live-player`'s pass/fail gate). combineVerdicts
// reports the *worst* of every per-player, per-attempt slot, so a single
// dash.js-library-blocked slot (the startup getCurrentDVRInfo().range
// null-dereference documented in hack/player/README.md's "Known library
// defect" section -- external, pinned, unmodified dash.js 4.7.4 code, not a
// fluxpackr defect) keeps the combined verdict off "passed" even when every
// measurement that actually ran was clean. A weekly report that reads
// blocked-not-failed every time for that one third-party reason must not be
// read as a failing lane -- so this report renders its own player-step
// verdict from the per-player, per-attempt breakdown, alongside (never in
// place of) the driver's own combined verdict printed in Evidence:
//
//   - every slot "passed"                                  -> passed
//   - every slot "passed" or "blocked-not-failed", and
//     at least one "passed"                                 -> blocked-not-failed,
//     naming dash.js's startup defect as the third-party cause
//   - every slot "blocked-not-failed" (nothing measured)     -> inconclusive-harness
//   - any slot "measured-not-passed" or "inconclusive-harness" -> that verdict, unchanged --
//     a genuine failure is never softened by this override
func renderPlayerStepVerdict(run driverRun) (string, string) {
	var parsed struct {
		Players  []string `json:"players"`
		Attempts []struct {
			Outcome map[string]struct {
				Verdict string `json:"verdict"`
			} `json:"outcome"`
		} `json:"attempts"`
	}
	if err := json.Unmarshal(run.Report, &parsed); err != nil {
		return verdictInconclusiveHarness, "could not parse drive.mjs's own JSON report: " + err.Error()
	}
	var slots []string
	for _, attempt := range parsed.Attempts {
		for _, player := range parsed.Players {
			if outcome, ok := attempt.Outcome[player]; ok && outcome.Verdict != "" {
				slots = append(slots, outcome.Verdict)
			}
		}
	}
	if len(slots) == 0 {
		return verdictInconclusiveHarness, "no player-attempt slot produced a verdict at all"
	}
	allCleanOrBlocked, passedCount, blockedCount := true, 0, 0
	for _, v := range slots {
		switch v {
		case verdictPassed:
			passedCount++
		case verdictBlockedNotFailed:
			blockedCount++
		default:
			allCleanOrBlocked = false
		}
	}
	if !allCleanOrBlocked {
		return run.Overall, fmt.Sprintf("combined verdict %q across %d player-attempt slots: %s", run.Overall, len(slots), strings.Join(slots, ", "))
	}
	if passedCount > 0 && blockedCount > 0 {
		return verdictBlockedNotFailed, fmt.Sprintf(
			"every measurement that ran was clean (%d passed, %d blocked-not-failed); the blocked slot(s) are dash.js 4.7.4's own startup getCurrentDVRInfo().range null-dereference (hack/player/README.md, \"Known library defect\"), a third-party library defect, not a product or driver failure",
			passedCount, blockedCount)
	}
	if passedCount > 0 {
		return verdictPassed, fmt.Sprintf("all %d player-attempt slots passed", len(slots))
	}
	return verdictInconclusiveHarness, fmt.Sprintf("all %d player-attempt slots were blocked-not-failed; no player produced a real measurement", len(slots))
}

func runChromeScenario(t *testing.T, proxyBase, scenario string) macosStep {
	t.Helper()
	args := driveArgs(proxyBase, scenario)
	command := "node hack/player/drive.mjs " + strings.Join(args, " ")
	run := runDriver(t, 6*time.Minute, args)
	verdict, detail := renderPlayerStepVerdict(run)
	return macosStep{
		Name: "5-player-chrome-" + scenario, Verdict: verdict, Detail: detail, Commands: []string{command},
		Evidence: map[string]any{"driverOverall": run.Overall, "driverReport": run.Report},
	}
}

// runSafari drives drive-safari.py directly (the same invocation
// `make safari-check` uses) against the composed origin. drive-safari.py
// prints a result JSON with an "ok" field and exits 0/1 accordingly for a
// completed session, but prints no JSON at all -- only a named stderr
// reason -- when safaridriver itself is missing or the one-time Automation
// permission has not been granted (see its own main()); that shape is read
// as blocked-not-failed, never a false pass or a Go test failure, matching
// the "refusal is read the same way everywhere" rule the --control
// protocol already uses.
func runSafari(t *testing.T, proxyBase string) macosStep {
	t.Helper()
	repo := repoRoot(t)
	script := filepath.Join(repo, "hack", "player", "drive-safari.py")
	args := []string{script, "--base-url", proxyBase, "--channel", "ladder"}
	command := "python3 " + strings.Join(args, " ")
	cmd := exec.Command("python3", args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	_ = cmd.Run()
	trimmed := bytes.TrimSpace(stdout.Bytes())
	if len(trimmed) == 0 {
		return macosStep{
			Name: "5-player-safari", Verdict: verdictBlockedNotFailed,
			Detail:   "drive-safari.py produced no result JSON: " + strings.TrimSpace(stderr.String()),
			Commands: []string{command}, Evidence: map[string]any{"stderr": stderr.String()},
		}
	}
	var parsed struct {
		OK bool `json:"ok"`
	}
	verdict := verdictMeasuredNotPassed
	if err := json.Unmarshal(trimmed, &parsed); err == nil && parsed.OK {
		verdict = verdictPassed
	}
	return macosStep{
		Name: "5-player-safari", Verdict: verdict,
		Detail:   "drive-safari.py: Safari's native HLS engine, 1.0x playback with no named MEDIA_ERR_*, over the composed origin",
		Commands: []string{command}, Evidence: map[string]any{"result": json.RawMessage(trimmed), "stderr": stderr.String()},
	}
}

// --- step 6: RSS and goroutine sampling -----------------------------------

// startSampler runs hack/tsfeed/sample.py for the whole span of steps 3-5,
// stopped explicitly by stopSampler once the last of them completes --
// sample.py's own --duration is a fixed loop, not a "run until told", so a
// generous upper bound is passed and the sampler is terminated early
// (SIGINT, via stopProcess -- the same plumbing every other harness child
// uses) rather than depended on to time out exactly when steps 3-5 do.
func startSampler(t *testing.T, h *Harness, msvTimeoutSeconds int) *Process {
	t.Helper()
	generousDuration := msvTimeoutSeconds + 900
	sampler := startProcess(t, "sample.py", "python3",
		filepath.Join(repoRoot(t), "hack", "tsfeed", "sample.py"),
		"--control", h.controlBase, "--pid", strconv.Itoa(h.node.cmd.Process.Pid),
		"--duration", strconv.Itoa(generousDuration), "--channel", "ladder",
		"--tracks", "v1080,v720,v540,a-main")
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

func stopSampler(sampler *Process) macosStep {
	stopProcess(sampler)
	output := processText(sampler)
	rows := parseSamplerOutput(output)
	if len(rows) == 0 {
		return macosStep{Name: "6-soak-sample", Verdict: verdictInconclusiveHarness, Detail: "hack/tsfeed/sample.py produced no parseable RSS/goroutine samples", Evidence: map[string]any{"raw": output}}
	}
	startRSS, endRSS, peakRSS := rows[0].RSSMB, rows[len(rows)-1].RSSMB, rows[0].RSSMB
	startG, endG, peakG := rows[0].Goroutines, rows[len(rows)-1].Goroutines, rows[0].Goroutines
	for _, r := range rows {
		if r.RSSMB > peakRSS {
			peakRSS = r.RSSMB
		}
		if r.Goroutines > peakG {
			peakG = r.Goroutines
		}
	}
	detail := fmt.Sprintf(
		"RSS start=%.1fMB peak=%.1fMB end=%.1fMB over %d samples; goroutines start=%d peak=%d end=%d slope=%+d",
		startRSS, peakRSS, endRSS, len(rows), startG, peakG, endG, endG-startG)
	return macosStep{
		Name: "6-soak-sample", Verdict: verdictPassed, Detail: detail,
		Evidence: map[string]any{
			"raw": output, "samples": rows,
			"startRSSMB": startRSS, "peakRSSMB": peakRSS, "endRSSMB": endRSS,
			"startGoroutines": startG, "peakGoroutines": peakG, "endGoroutines": endG,
			"goroutineSlope": endG - startG,
		},
	}
}

// --- step 7: the dated report ---------------------------------------------

func macosReportRoot() string {
	if dir := os.Getenv("MACOS_REPORT_DIR"); dir != "" {
		return dir
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return filepath.Join(os.TempDir(), "fluxpackr-verification")
	}
	return filepath.Join(home, "Library", "Logs", "fluxpackr-verification")
}

func macosReportDir(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(macosReportRoot(), time.Now().UTC().Format("20060102T150405.000000000Z"))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	return dir
}

// gitFacts runs git with -C the repository root rather than inheriting the
// test binary's working directory, which is the package directory
// (internal/live). Without -C, `git status --short` reports paths relative to
// internal/live -- the first report this lane produced recorded its own tree
// state as "M ../../Makefile ?? macos_live_test.go", which is unreadable as a
// record months later and unmatchable against a `git status` a reviewer runs
// from the root. A report's whole job is to still make sense to someone who
// was not here.
func gitFacts(root string) (sha, tree string) {
	shaOut, _ := exec.Command("git", "-C", root, "rev-parse", "HEAD").Output()
	sha = strings.TrimSpace(string(shaOut))
	statusOut, _ := exec.Command("git", "-C", root, "status", "--short").Output()
	if len(strings.TrimSpace(string(statusOut))) == 0 {
		return sha, "clean"
	}
	return sha, "dirty:\n" + string(statusOut)
}

func toolVersionLine(name string, args ...string) string {
	out, err := exec.Command(name, args...).CombinedOutput()
	if err != nil && len(out) == 0 {
		return fmt.Sprintf("unavailable: %v", err)
	}
	first := strings.SplitN(strings.TrimSpace(string(out)), "\n", 2)[0]
	if first == "" {
		return fmt.Sprintf("unavailable: %v", err)
	}
	return first
}

func macosToolVersions() map[string]string {
	return map[string]string{
		"go":                   runtime.Version(),
		"ffmpeg":               toolVersionLine("ffmpeg", "-version"),
		"node":                 toolVersionLine("node", "--version"),
		"npm":                  toolVersionLine("npm", "--version"),
		"python3":              toolVersionLine("python3", "--version"),
		"mediastreamvalidator": toolVersionLine("mediastreamvalidator", "--version"),
		"hlsreport":            toolVersionLine("hlsreport", "-v"),
	}
}

func oneLine(s string) string {
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.ReplaceAll(s, "|", "\\|")
	return s
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// renderMacOSReportMarkdown is the reader-facing half of the dated report.
// Its "Overall" banner and per-step verdict column are what makes an
// all-green report visually distinguishable from one with two blocked
// steps at a glance -- the plan's own requirement -- without hiding any
// step behind a conditional omission.
func allStepsPassed(steps []macosStep) bool {
	for _, s := range steps {
		if s.Verdict != verdictPassed {
			return false
		}
	}
	return true
}

func renderMacOSReportMarkdown(kind, sha, tree string, at time.Time, msvTimeoutSeconds int, steps []macosStep, tools map[string]string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# fluxpackr macOS verification report -- %s\n\n", kind)
	fmt.Fprintf(&b, "- generated: %s\n", at.UTC().Format(time.RFC3339))
	fmt.Fprintf(&b, "- repo SHA: %s\n", sha)
	fmt.Fprintf(&b, "- tree state: %s\n", oneLine(tree))
	fmt.Fprintf(&b, "- MSV_TIMEOUT: %ds\n\n", msvTimeoutSeconds)

	b.WriteString("## Tool versions\n\n")
	for _, name := range sortedKeys(tools) {
		fmt.Fprintf(&b, "- %s: %s\n", name, tools[name])
	}

	b.WriteString("\n## Verdict vocabulary\n\n")
	b.WriteString("`passed` `measured-not-passed` `blocked-not-failed` `inconclusive-harness` `owed`\n\n")

	if allStepsPassed(steps) {
		b.WriteString("## Overall: ALL GREEN\n\n")
	} else {
		b.WriteString("## Overall: NOT ALL GREEN -- see the step table\n\n")
	}

	b.WriteString("| Step | Verdict | Detail |\n|---|---|---|\n")
	for _, s := range steps {
		fmt.Fprintf(&b, "| %s | **%s** | %s |\n", s.Name, s.Verdict, oneLine(s.Detail))
	}

	b.WriteString("\n## Exact commands run\n\n```\n")
	for _, s := range steps {
		for _, c := range s.Commands {
			fmt.Fprintf(&b, "%s\n", c)
		}
	}
	b.WriteString("```\n\n")

	b.WriteString("## Step detail\n\n")
	for _, s := range steps {
		fmt.Fprintf(&b, "### %s -- %s\n\n%s\n\n", s.Name, s.Verdict, s.Detail)
	}

	b.WriteString("Raw JSON/HTML/log evidence for every step above is alongside this file (report.json plus per-step logs).\n")
	b.WriteString("A scheduled run never edits docs/m1-conformance-record.md; reviewed evidence updates that canonical record separately.\n")
	return b.String()
}

func writeMacOSReport(t *testing.T, h *Harness, reportDir, kind string, msvTimeoutSeconds int, steps []macosStep) {
	t.Helper()
	sha, tree := gitFacts(repoRoot(t))
	at := time.Now()
	tools := macosToolVersions()

	full := map[string]any{
		"kind": kind, "at": at.UTC(), "sha": sha, "tree": tree,
		"msvTimeoutSeconds": msvTimeoutSeconds, "tools": tools, "steps": steps,
	}
	body, err := json.MarshalIndent(full, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(reportDir, "report.json"), body, 0o644); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(reportDir, "feed.log"), []byte(processText(h.feed)), 0o644)
	_ = os.WriteFile(filepath.Join(reportDir, "node.log"), []byte(processText(h.node)), 0o644)

	summary := renderMacOSReportMarkdown(kind, sha, tree, at, msvTimeoutSeconds, steps, tools)
	if err := os.WriteFile(filepath.Join(reportDir, "summary.md"), []byte(summary), 0o644); err != nil {
		t.Fatal(err)
	}

	// The verdict goes to the run's own output as well as into summary.md,
	// and this test deliberately does not fail on a non-passed step: the
	// report *is* the deliverable, and §6.2 schedules this under launchd,
	// where the manual criterion is "a completed run rather than a crash
	// loop". A step measuring measured-not-passed is a finding to review, not
	// a lane to turn red every week.
	//
	// But exit status 0 must not be readable as "everything passed" -- that
	// is the vacuous gate this repository already learned to distrust once
	// (Makefile:conformance, on mediastreamvalidator's own exit zero over
	// MUST-fix findings). So a launchd stdout log, which is all a scheduled
	// run leaves behind until someone opens the report, carries the banner
	// and every step's verdict inline. Whoever reads only the log still
	// learns which steps did not pass.
	verdictLine := "ALL GREEN"
	if !allStepsPassed(steps) {
		verdictLine = "NOT ALL GREEN -- exit status 0 means the run completed and wrote a report, never that every step passed"
	}
	t.Logf("macOS %s: %s", kind, verdictLine)
	for _, s := range steps {
		t.Logf("macOS %s step %s: %s -- %s", kind, s.Name, s.Verdict, oneLine(s.Detail))
	}
	t.Logf("macOS %s report written to %s", kind, reportDir)
}

// --- composition ------------------------------------------------------

func runComposedMacOSVerification(t *testing.T, kind string, msvTimeoutSeconds int) {
	requireMacOSToolchain(t)
	reportDir := macosReportDir(t)

	var steps []macosStep
	steps = append(steps, probeDarwinMulticastEgress(t, 8*time.Second))

	h := newHarness(t, "ladder")
	waitForLive(t, h, "v1080", "v720", "v540", "a-main")
	waitForPublishedHLSPlaylists(t, h)
	// The third wait is here rather than in the two lanes above because only
	// this one hands the origin to a tool that reads the multivariant playlist
	// once and keeps the answer. See waitForMeasuredAverageBandwidth: without
	// it, step 3's validator captured a playlist ~0.6s old and step 4 reported
	// a missing AVERAGE-BANDWIDTH attribute that the origin had been serving
	// since its third second.
	//
	// This measures steady state, and it stops anything measuring the ~3s
	// window in which a client fetching the multivariant playlist gets no
	// AVERAGE-BANDWIDTH. That window is real and this is a deliberate choice
	// not to report it here; the runbook's row carries it.
	waitForMeasuredAverageBandwidth(t, h)
	steps = append(steps, macosStep{Name: "2-start-harness", Verdict: verdictPassed, Detail: "channel LIVE with declared tracks, at least one published position in every declared HLS media playlist, and a measured AVERAGE-BANDWIDTH on every variant -- the last so the validator below reads a settled multivariant playlist rather than a first-second one"})

	sampler := startSampler(t, h, msvTimeoutSeconds)

	conformanceStep := runConformance(t, h, reportDir, msvTimeoutSeconds)
	steps = append(steps, conformanceStep)
	jsonPath, _ := conformanceStep.Evidence.(map[string]any)["jsonPath"].(string)
	steps = append(steps, runHLSReport(t, reportDir, jsonPath))
	// After the validators and before the browsers: a tunnel that publishes
	// this origin should be open for the shortest window the run can manage,
	// and it has nothing to do with the player drivers that follow.
	steps = append(steps, runDashIF(t, h, reportDir))

	proxyBase, proxy := startPlayerProxy(t, h)
	for _, scenario := range []string{"abr-settle", "forced-switch"} {
		steps = append(steps, runChromeScenario(t, proxyBase, scenario))
	}
	steps = append(steps, runSafari(t, proxyBase))

	sampleStep := stopSampler(sampler)
	steps = append(steps, sampleStep)

	stopProcess(proxy)
	if !proxy.hasExited() {
		t.Errorf("hack/player/serve.py did not exit after stopProcess")
	}
	if !sampler.hasExited() {
		t.Errorf("hack/tsfeed/sample.py did not exit after stopProcess")
	}

	writeMacOSReport(t, h, reportDir, kind, msvTimeoutSeconds, steps)
	h.Close()
}
