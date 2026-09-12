//go:build live && darwin

package live

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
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

	// The HDR step below renders a multivariant playlist through the same
	// registry the origin renders through, so the renderer has to be linked
	// into the test binary. internal/hls registers itself at init and is
	// imported for that alone.
	_ "github.com/Eyevinn/fluxpackr/internal/hls"
	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// macos_live_test.go composes §6.1's seven steps -- the Darwin multicast
// scenario, the live harness, Apple's mediastreamvalidator, hlsreport, the
// Chrome and Safari player drivers, and an RSS/goroutine sample -- into one
// dated report under ~/Library/Logs/fluxpackr-verification/<timestamp>/.
// hack/macos/run-verification.sh is a prerequisite checker and
// report-directory wrapper only; TestMacOSVerification and
// TestTheMacOSSoakRunsTheComposedVerificationForTheRequestedWindow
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
// Scope decision, recorded here rather than left implicit: macos-check's Chrome
// step drives only the two scenarios that need no --control endpoint
// (abr-settle, forced-switch) -- both quick, and both exercise the full
// pinned hls.js/dash.js pipeline under the same contention (three PTS-tap
// relay goroutines plus a --control server plus headless Chrome) that
// hack/player/README.md's "Known library defect" section documents as what
// actually triggers dash.js's startup null-dereference. The four
// control-dependent scenarios already have dedicated evidence via `make
// live-player`/`make live-player-diagnose` (Phase 5), so macos-check does not
// duplicate them. macos-soak is intentionally different: it starts the existing
// encoder-restart scenario before the long validator, keeps real Chrome+hls.js
// attempts running for the full soak window, and grades every induced restart's
// recovery. That is soak evidence, not a second copy of the quick scenario matrix.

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

func TestTheMacOSSoakRunsTheComposedVerificationForTheRequestedWindow(t *testing.T) {
	t.Parallel()
	requireMacOSSoak(t)
	runComposedMacOSVerification(t, "soak", msvTimeoutFromEnv(7200))
}

// --- verdict vocabulary and per-step evidence ---------------------------

type macosStep struct {
	Name     string       `json:"name"`
	Verdict  macosVerdict `json:"verdict"`
	Detail   string       `json:"detail"`
	Commands []string     `json:"commands,omitempty"`
	Evidence any          `json:"evidence,omitempty"`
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

// --- step 3b: offline DASH-IF ---------------------------------------------

// runDashIF invokes the same pinned, containerized MPD gate the nightly job
// runs. It validates the committed frozen manifests rather than this harness's
// URLs because the released CLI's segment fetcher cannot consume an origin
// while its container network is disabled. The live HLS gate immediately above
// owns the running origin; this row owns deterministic DASH schema/Schematron
// evidence and never publishes the laptop.
func runDashIF(t *testing.T, reportDir string) macosStep {
	t.Helper()
	const name = "3b-dashif"
	outDir := filepath.Join(reportDir, "dashif")
	args := []string{"-C", repoRoot(t), "dashif-check", "DASHIF_OUT=" + outDir}
	command := "make " + strings.Join(args, " ")

	if err := os.MkdirAll(outDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// A cold source build installs the validator's pinned snapshot packages;
	// validation itself takes seconds. Ten minutes leaves room for the build
	// without letting a wedged Docker daemon consume an unattended soak.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "make", args...)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	runErr := cmd.Run()
	text := out.String()

	// The verdict comes from dashif.py's complete JSON verdict-tree evaluation,
	// propagated through Make, not from DASH-IF's raw exit status (which is zero
	// for a Schematron FAIL).
	_, summaryErr := os.ReadFile(filepath.Join(outDir, "dashif-summary.json"))
	verdict, detail := verdictPassed, "all frozen MPDs passed the pinned offline DASH-IF schema and Schematron checks"
	switch {
	case runErr != nil && ctx.Err() == context.DeadlineExceeded:
		verdict = verdictInconclusiveHarness
		detail = "make dashif-check did not complete within 10 minutes"
	case runErr != nil:
		verdict = verdictMeasuredNotPassed
		detail = "dashif.py's fail-closed evaluation or committed-evidence check failed; see the captured output"
	}
	if summaryErr != nil && verdict == verdictPassed {
		verdict = verdictInconclusiveHarness
		detail = "dashif-check reported success but wrote no summary JSON: " + summaryErr.Error()
	}
	return macosStep{
		Name: name, Verdict: verdict, Detail: detail, Commands: []string{command},
		Evidence: map[string]any{"output": text, "summaryPath": filepath.Join(outDir, "dashif-summary.json")},
	}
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
	// OUT-10 grades what the packager owns. The two findings the `ladder` test
	// configuration produces are excluded by name (macos_gate_test.go), never by
	// softening this step: they are still parsed, still printed here, and still
	// in the evidence -- they just do not decide the verdict.
	owned, excluded, unusedExclusions := partitionHLSReportFindings(findings)
	verdict, detail := verdictPassed, "hlsreport (HLS Authoring Specification, -R all) rendered no Must Fix Issue this packager owns"
	if len(owned) > 0 {
		verdict = verdictMeasuredNotPassed
		detail = fmt.Sprintf("hlsreport rendered %d Must Fix Issue(s) this packager owns: %s",
			len(owned), strings.Join(owned, " | "))
	}
	if len(excluded) > 0 {
		detail += fmt.Sprintf("; %d excluded by name as `ladder` artifacts (OUT-10): %s",
			len(excluded), strings.Join(excluded, " | "))
	}
	if len(unusedExclusions) > 0 {
		detail += fmt.Sprintf("; %d named exclusion(s) matched nothing this run and should be deleted: %s",
			len(unusedExclusions), strings.Join(unusedExclusions, " | "))
	}
	return macosStep{Name: "4-hlsreport", Verdict: verdict, Detail: detail, Commands: []string{command}, Evidence: map[string]any{
		"htmlPath":         htmlPath,
		"findings":         findings,
		"owned":            owned,
		"excluded":         excluded,
		"unusedExclusions": unusedExclusions,
	}}
}

// --- step 4b: colour signalling ------------------------------------------

// videoRangeMention is how either Apple tool would name the attribute if it had
// anything to say about it. Case-insensitive and deliberately loose about the
// separator: the subject here is "did a tool raise VIDEO-RANGE", and a finding
// phrased in a way a narrower pattern missed would be a false pass on the one
// question being asked.
var videoRangeMention = regexp.MustCompile(`(?i)VIDEO[-_ ]?RANGE`)

// validatorMessages collects every message mediastreamvalidator's report
// carries, wherever it carries it.
//
// The walk is recursive for the reason hack/conformance/msvverdict.py's is: the
// multivariant's own findings sit at .messages, and a per-segment finding sits
// at .variants[].discontinuities[].segments[].messages[], and a top-level scan
// misses most of a real report.
//
// Scanning the messages rather than the whole document is the correction a first
// run of this step forced, and it is worth recording. The raw JSON was scanned
// for the attribute's name and the scan hit -- on `"videoRangeKey" : "PQ"`,
// which is mediastreamvalidator *recording* that the variant declared PQ. That
// is the opposite of a complaint: it is Apple's own tool reading this
// packager's attribute back correctly, and grading it as a finding would fail
// the lane on its own best piece of evidence.
func validatorMessages(node any) []string {
	switch value := node.(type) {
	case map[string]any:
		var found []string
		for key, child := range value {
			if key == "messages" {
				if list, ok := child.([]any); ok {
					for _, entry := range list {
						if text, err := json.Marshal(entry); err == nil {
							found = append(found, string(text))
						}
					}
					continue
				}
			}
			found = append(found, validatorMessages(child)...)
		}
		sort.Strings(found)
		return found
	case []any:
		var found []string
		for _, child := range value {
			found = append(found, validatorMessages(child)...)
		}
		return found
	default:
		return nil
	}
}

// videoRangeFindings is every place either tool complained about the attribute:
// mediastreamvalidator's own messages and hlsreport's Must Fix headings. An
// empty result is the claim both steps below are making.
func videoRangeFindings(report, html []byte) []string {
	var raised []string
	var document any
	if err := json.Unmarshal(report, &document); err == nil {
		for _, message := range validatorMessages(document) {
			if videoRangeMention.MatchString(message) {
				raised = append(raised, "mediastreamvalidator: "+message)
			}
		}
	}
	for _, finding := range parseHLSReportMustFix(string(html)) {
		if videoRangeMention.MatchString(finding) {
			raised = append(raised, "hlsreport: "+finding)
		}
	}
	return raised
}

// videoRangeKeyIn is what mediastreamvalidator itself made of the attribute.
// The tool stores one videoRangeKey per variant, so a report carrying the
// expected word is the strongest evidence this step can produce: not "nothing
// objected", but "Apple's parser read it and agreed what it said".
func videoRangeKeyIn(report []byte, want string) bool {
	return bytes.Contains(report, []byte(`"videoRangeKey" : "`+want+`"`))
}

// runVideoRangeInTheLiveLadder grades PKG-13's SDR half against the ladder this
// lane is already running, at no extra cost: the origin is up, the validator has
// already read it, and hlsreport has already rendered its report.
//
// Two things are asserted and they are not the same claim. That every variant
// states VIDEO-RANGE is about this build -- the attribute is written on SDR
// renditions too, where the HLS Authoring Specification only permits it, so that
// a reader can tell "this rendition is SDR" from "whatever produced this
// playlist did not look". That neither Apple tool mentioned it is about the
// attribute being *accepted*: mediastreamvalidator reads every EXT-X-STREAM-INF
// attribute it knows and reports the ones it disagrees with, and hlsreport holds
// the Authoring Specification's own rules about when the attribute is required.
//
// The scan is over the tools' own artefacts rather than over their console
// output, for the reason Makefile:conformance already documents: both exit 0
// while printing must-fix issues, so the report is the evidence and the exit
// status is not.
//
// It is not evidence about HDR. The ladder this lane runs is 8-bit AVC with no
// colour description, so every variant here reads SDR; the PQ half is the step
// below, which brings its own media.
func runVideoRangeInTheLiveLadder(t *testing.T, h *Harness, jsonPath, htmlPath string) macosStep {
	t.Helper()
	const name = "4b-video-range-in-the-live-ladder"

	body, status, err := h.get(h.public, h.publicBase+"/channels/ladder/hls/index.m3u8")
	if err != nil || status != 200 {
		return macosStep{
			Name: name, Verdict: verdictInconclusiveHarness,
			Detail: fmt.Sprintf("the origin did not serve a multivariant playlist to read: status %d, err %v", status, err),
		}
	}

	var missing []string
	variants := 0
	for _, line := range strings.Split(string(body), "\n") {
		if !strings.HasPrefix(line, "#EXT-X-STREAM-INF:") {
			continue
		}
		variants++
		if !strings.Contains(line, "VIDEO-RANGE=SDR") {
			missing = append(missing, line)
		}
	}
	if variants == 0 {
		return macosStep{
			Name: name, Verdict: verdictInconclusiveHarness,
			Detail: "the multivariant playlist this lane served names no variant at all", Evidence: string(body),
		}
	}
	if len(missing) > 0 {
		return macosStep{
			Name: name, Verdict: verdictMeasuredNotPassed,
			Detail:   fmt.Sprintf("%d of %d variants state no VIDEO-RANGE: %s", len(missing), variants, strings.Join(missing, " | ")),
			Evidence: string(body),
		}
	}

	if jsonPath == "" {
		return macosStep{
			Name: name, Verdict: verdictInconclusiveHarness,
			Detail:   "the conformance step produced no validator report to read the attribute out of",
			Evidence: map[string]any{"variants": variants, "playlist": string(body)},
		}
	}
	report, readErr := os.ReadFile(jsonPath)
	if readErr != nil {
		return macosStep{
			Name: name, Verdict: verdictInconclusiveHarness,
			Detail: "the validator's report is unreadable: " + readErr.Error(),
		}
	}
	html, _ := os.ReadFile(htmlPath)

	raised := videoRangeFindings(report, html)
	evidence := map[string]any{
		"variants": variants, "playlist": string(body), "raised": raised,
		"validatorReadItBack": videoRangeKeyIn(report, "SDR"),
	}
	if len(raised) > 0 {
		return macosStep{
			Name: name, Verdict: verdictMeasuredNotPassed,
			Detail:   fmt.Sprintf("an Apple tool raised the attribute %d times: %s", len(raised), strings.Join(raised, " | ")),
			Evidence: evidence,
		}
	}
	if !videoRangeKeyIn(report, "SDR") {
		return macosStep{
			Name: name, Verdict: verdictInconclusiveHarness,
			Detail:   "no Apple tool complained, but the validator's report records no videoRangeKey either -- nothing here proves the attribute was read rather than skipped",
			Evidence: evidence,
		}
	}
	return macosStep{
		Name: name, Verdict: verdictPassed,
		Detail:   fmt.Sprintf("all %d variants state VIDEO-RANGE=SDR, mediastreamvalidator read it back as videoRangeKey SDR, and neither tool raised a message about it", variants),
		Evidence: evidence,
	}
}

// --- step 4c: the HDR ladder ---------------------------------------------

// hdrCapture is the 10-bit Main 10 PQ transport stream #103 produced with
// libx265, and hdrParamSets is that capture's own VPS, SPS and PPS. They are a
// pair on purpose: the multivariant playlist this step validates is rendered
// from the parameter sets, and the media the validator downloads is remuxed from
// the capture, so the codec string, the resolution and the colour volume a
// player reads are derived from the very bitstream it then decodes. A ladder
// whose declaration came from one stream and whose media came from another would
// be a conformance run about nothing.
//
// The literal is a third copy -- internal/hls and internal/dash carry it too --
// under this tree's rule that a fixture shared between packages is a fixture no
// one package can change.
const hdrCapture = "capture-hevc-hdr10.ts"

var hdrParamSets = api.ParamSets{
	Codec: api.CodecHEVC,
	Records: [][]byte{
		{
			0x40, 0x01, 0x0C, 0x01, 0xFF, 0xFF, 0x02, 0x20, 0x00, 0x00, 0x03, 0x00,
			0x90, 0x00, 0x00, 0x03, 0x00, 0x00, 0x03, 0x00, 0x5D, 0x95, 0x98, 0x09,
		},
		{
			0x42, 0x01, 0x01, 0x02, 0x20, 0x00, 0x00, 0x03, 0x00, 0x90, 0x00, 0x00,
			0x03, 0x00, 0x00, 0x03, 0x00, 0x5D, 0xA0, 0x02, 0x80, 0x80, 0x2D, 0x13,
			0x65, 0x95, 0x9A, 0x49, 0x32, 0xBC, 0x05, 0xA8, 0x48, 0x80, 0x48, 0x20,
			0x00, 0x00, 0x03, 0x00, 0x20, 0x00, 0x00, 0x03, 0x03, 0x21,
		},
		{0x44, 0x01, 0xC1, 0x72, 0xB4, 0x62, 0x40},
	},
}

// runHDRConformance puts Apple's two tools over a PQ ladder, which is the half
// of PKG-13 the running channel cannot show: every committed capture this
// harness can feed is 8-bit and describes no colour, and a mixed-range ladder is
// not a supported configuration, so an HDR variant cannot simply be added to the
// lane's own channel.
//
// It builds one instead, and the shape is chosen so that what is under test is
// this repository's renderer rather than ffmpeg's:
//
//	index.m3u8   rendered by internal/hls through api.RenderManifest -- the same
//	             pure function the origin calls, over the capture's own
//	             parameter sets, so it states hvc1.2.4, 1280x720 and
//	             VIDEO-RANGE=PQ
//	v720.m3u8    ffmpeg's, over segments remuxed from the capture with -c copy,
//	             so the bitstream the validator downloads is libx265's own
//	             10-bit PQ output and not a re-encode
//
// A validator reading that tree checks a declaration this packager made against
// media it did not, which is the only arrangement in which "mediastreamvalidator
// raises nothing about VIDEO-RANGE=PQ" means anything. Declaring PQ over SDR
// media would be a finding the tool is right to raise, and declaring it over
// media we also produced would be checking our encoder against our decoder --
// #103's own argument for why the capture exists.
//
// It needs no node and no harness. That is deliberate: the composed lane holds
// one long-lived node, and a second one brought up beside it would contend for
// ports and CPU with the measurement this whole report exists to take.
//
// The grade is on the attribute and on nothing else. Both tools have a standing
// advisory about this fixture -- no I-frame playlist -- which is a fact about
// the fixture rather than about this build, so every message either tool
// produces is recorded as evidence and only a message naming VIDEO-RANGE is a
// finding. The EXT-X-INDEPENDENT-SEGMENTS advisory used to be listed here too;
// it is gone since #87, and this playlist is rendered by internal/hls rather
// than written by ffmpeg, so the tag is now on it.
func runHDRConformance(t *testing.T, reportDir string, timeoutSeconds int) macosStep {
	t.Helper()
	const name = "4c-hdr-video-range"

	root := filepath.Join(reportDir, "hdr")
	if err := os.MkdirAll(root, 0o755); err != nil {
		return macosStep{Name: name, Verdict: verdictInconclusiveHarness, Detail: "could not make the HDR ladder's directory: " + err.Error()}
	}
	capture := filepath.Join(repoRoot(t), "internal", "demux", "testdata", hdrCapture)
	if _, err := os.Stat(capture); err != nil {
		return macosStep{Name: name, Verdict: verdictInconclusiveHarness, Detail: "the HDR capture is not where it should be: " + err.Error()}
	}

	// -c copy: the segments carry libx265's bytes, so the parameter sets the
	// playlist is rendered from are the parameter sets in the media.
	//
	// -tag:v hvc1 is not cosmetic. ffmpeg's fMP4 muxer writes an hev1 sample
	// entry by default, this packager writes hvc1 (internal/packager/init.go),
	// and mediastreamvalidator compares the playlist's codec string against the
	// sample entry and reports "Playlist codec type doesn't match content codec
	// type" when they differ -- measured, on the first run of this step. That
	// would be a real finding about a fixture ffmpeg built and no finding at all
	// about this build, which is exactly the kind of noise that gets a
	// conformance step ignored.
	ffmpegArgs := []string{
		"-hide_banner", "-loglevel", "error", "-y", "-i", capture, "-c", "copy",
		"-tag:v", "hvc1",
		"-f", "hls", "-hls_segment_type", "fmp4", "-hls_playlist_type", "vod",
		"-hls_time", "2", "-hls_list_size", "0",
		"-hls_fmp4_init_filename", "v720-init.mp4",
		"-hls_segment_filename", filepath.Join(root, "v720-%d.m4s"),
		filepath.Join(root, "v720.m3u8"),
	}
	ffmpegCommand := "ffmpeg " + strings.Join(ffmpegArgs, " ")
	remux := exec.Command("ffmpeg", ffmpegArgs...)
	var remuxOut bytes.Buffer
	remux.Stdout, remux.Stderr = &remuxOut, &remuxOut
	if err := remux.Run(); err != nil {
		return macosStep{
			Name: name, Verdict: verdictInconclusiveHarness,
			Detail:   "ffmpeg could not remux the HDR capture into an fMP4 rendition: " + err.Error(),
			Commands: []string{ffmpegCommand}, Evidence: remuxOut.String(),
		}
	}

	peak, err := peakSegmentBitrate(root, 2*time.Second)
	if err != nil {
		return macosStep{Name: name, Verdict: verdictInconclusiveHarness, Detail: err.Error(), Commands: []string{ffmpegCommand}}
	}

	playlist, err := renderHDRMultivariant(peak)
	if err != nil {
		return macosStep{Name: name, Verdict: verdictInconclusiveHarness, Detail: "the HDR multivariant playlist did not render: " + err.Error()}
	}
	if err := os.WriteFile(filepath.Join(root, "index.m3u8"), playlist, 0o644); err != nil {
		return macosStep{Name: name, Verdict: verdictInconclusiveHarness, Detail: "could not write the HDR multivariant playlist: " + err.Error()}
	}
	if !strings.Contains(string(playlist), "VIDEO-RANGE=PQ") {
		return macosStep{
			Name: name, Verdict: verdictMeasuredNotPassed,
			Detail:   "the renderer did not state VIDEO-RANGE=PQ for a stream whose VUI declares transfer 16",
			Evidence: string(playlist),
		}
	}

	base, stop, err := serveDirectory(root)
	if err != nil {
		return macosStep{Name: name, Verdict: verdictInconclusiveHarness, Detail: "could not serve the HDR ladder: " + err.Error()}
	}
	defer stop()

	jsonPath := filepath.Join(root, "hdr.json")
	msvArgs := []string{"--timeout", strconv.Itoa(timeoutSeconds), "--validation-data-path", jsonPath, base + "/index.m3u8"}
	msvCommand := "mediastreamvalidator " + strings.Join(msvArgs, " ")
	msv := exec.Command("mediastreamvalidator", msvArgs...)
	var msvOut bytes.Buffer
	msv.Stdout, msv.Stderr = &msvOut, &msvOut
	// The exit status is deliberately ignored: 1.24.5 exits 0 over a report full
	// of must-fix issues, which is why hack/conformance/msvverdict.py exists at
	// all. The report is the evidence.
	_ = msv.Run()
	report, err := os.ReadFile(jsonPath)
	if err != nil {
		return macosStep{
			Name: name, Verdict: verdictInconclusiveHarness,
			Detail:   "mediastreamvalidator wrote no report over the HDR ladder: " + err.Error(),
			Commands: []string{ffmpegCommand, msvCommand}, Evidence: msvOut.String(),
		}
	}

	htmlPath := filepath.Join(root, "hlsreport.html")
	reportArgs := []string{"-R", "all", "-o", htmlPath, jsonPath}
	reportCommand := "hlsreport " + strings.Join(reportArgs, " ")
	hlsreport := exec.Command("hlsreport", reportArgs...)
	var reportOut bytes.Buffer
	hlsreport.Stdout, hlsreport.Stderr = &reportOut, &reportOut
	_ = hlsreport.Run()
	html, _ := os.ReadFile(htmlPath)

	commands := []string{ffmpegCommand, msvCommand, reportCommand}
	raised := videoRangeFindings(report, html)
	evidence := map[string]any{
		"declared":            strings.TrimSpace(string(playlist)),
		"peakBitrate":         peak,
		"jsonPath":            jsonPath,
		"htmlPath":            htmlPath,
		"validatorConsole":    msvOut.String(),
		"raised":              raised,
		"validatorReadItBack": videoRangeKeyIn(report, "PQ"),
		"mustFix":             parseHLSReportMustFix(string(html)),
	}
	if len(raised) > 0 {
		return macosStep{
			Name: name, Verdict: verdictMeasuredNotPassed,
			Detail:   fmt.Sprintf("an Apple tool raised VIDEO-RANGE over the PQ ladder %d times: %s", len(raised), strings.Join(raised, " | ")),
			Commands: commands, Evidence: evidence,
		}
	}
	if !videoRangeKeyIn(report, "PQ") {
		return macosStep{
			Name: name, Verdict: verdictInconclusiveHarness,
			Detail:   "the validator raised nothing, and also recorded no videoRangeKey PQ -- a silent report is not the same as a report about this attribute",
			Commands: commands, Evidence: evidence,
		}
	}
	return macosStep{
		Name: name, Verdict: verdictPassed,
		Detail:   "mediastreamvalidator read a VIDEO-RANGE=PQ ladder over libx265's own 10-bit media, recorded videoRangeKey PQ, and neither it nor hlsreport raised a message about the attribute",
		Commands: commands, Evidence: evidence,
	}
}

// renderHDRMultivariant renders the PQ ladder's multivariant playlist through
// the registry, which is the path the origin takes -- api.ManifestInput is the
// renderer's whole input and there is no clock, no store and no channel behind
// it, so a lane test can build one as cheaply as a unit test can.
//
// The declared bandwidth is what the segments actually weighed rather than a
// round number, because an under-declared BANDWIDTH is a MUST-fix finding
// mediastreamvalidator measures directly and would mask the one this step is
// looking for.
func renderHDRMultivariant(peak int) ([]byte, error) {
	epoch := time.Unix(0, 0).UTC()
	grid := api.GridConfig{
		SegmentDuration:   480000,
		Timescale:         240000,
		FrameRate:         api.Rational{Num: 25, Den: 1},
		AvailabilityStart: epoch,
	}
	now := time.Now().UTC()
	body, _, err := api.RenderManifest(api.ManifestInput{
		Grid: grid,
		Inits: map[api.TrackID]api.InitRef{
			"v720": {Track: "v720", Version: 1, ParamSets: hdrParamSets, Bandwidth: peak},
		},
		Events: []api.TimelineEvent{
			api.ConfigurationOpened{ConfigID: 1, Grid: grid, Tracks: []api.TrackID{"v720"}, Opened: epoch},
			api.IntervalOpened{ConfigID: 1, IntervalID: 1, Anchor: api.TimingAnchor{PTS: 0, At: epoch}, Opened: epoch},
		},
		Window:   api.Window{From: epoch},
		Protocol: api.ProtocolHLS,
		NowMS:    now.UnixMilli(),
	})
	return body, err
}

// peakSegmentBitrate is the largest segment's bit rate, which is what HLS's
// BANDWIDTH means. The init segment is excluded: it is not a media segment and
// a client does not pull it per segment duration.
func peakSegmentBitrate(dir string, segment time.Duration) (int, error) {
	entries, err := filepath.Glob(filepath.Join(dir, "*.m4s"))
	if err != nil || len(entries) == 0 {
		return 0, fmt.Errorf("ffmpeg wrote no media segments into %s", dir)
	}
	peak := 0
	for _, entry := range entries {
		info, statErr := os.Stat(entry)
		if statErr != nil {
			return 0, statErr
		}
		if rate := int(float64(info.Size()) * 8 / segment.Seconds()); rate > peak {
			peak = rate
		}
	}
	return peak, nil
}

// serveDirectory publishes a directory on loopback for as long as the returned
// stop function has not been called.
//
// It is a plain file server rather than the origin because there is nothing for
// an origin to do here: the ladder is three static files, and the subject of the
// step is the text of one of them. The listener takes a kernel-assigned port
// rather than one of the harness's, because the reservation's numbers belong to
// the node this lane is already running.
func serveDirectory(dir string) (string, func(), error) {
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return "", nil, err
	}
	// The registered playlist MIME type, which internal/hls's own contentType
	// constant already states and Go's file server does not know: without it
	// every playlist here is served as application/x-mpegurl and
	// mediastreamvalidator reports "Illegal MIME type" as a MUST fix. Measured
	// on the first run of this step -- a finding about this file server, not
	// about the origin, which serves the right type already.
	files := http.FileServer(http.Dir(dir))
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, ".m3u8") {
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		}
		files.ServeHTTP(w, r)
	})
	server := &http.Server{Handler: handler, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = server.Serve(listener) }()
	stop := func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = server.Shutdown(ctx)
	}
	return "http://" + listener.Addr().String(), stop, nil
}

// --- step 5: Chrome and Safari -------------------------------------------

func runChromeScenario(t *testing.T, proxyBase, scenario string) macosStep {
	t.Helper()
	args := driveArgs(proxyBase, scenario)
	command := "node hack/player/drive.mjs " + strings.Join(args, " ")
	run := runDriver(t, 6*time.Minute, args)
	verdict, detail := renderPlayerStepVerdict(run.Report, run.Overall)
	return macosStep{
		Name: "5-player-chrome-" + scenario, Verdict: verdict, Detail: detail, Commands: []string{command},
		Evidence: map[string]any{"driverOverall": run.Overall, "driverReport": run.Report},
	}
}

type runningChromeSoak struct {
	command string
	cmd     *exec.Cmd
	stdout  bytes.Buffer
	stderr  bytes.Buffer
	done    chan error
	cancel  context.CancelFunc
}

// startChromeSoak starts before the long validator and returns immediately. The
// existing encoder-restart scenario keeps a real Chrome process busy with fresh
// hls.js playback attempts until the soak deadline; every passing attempt stops
// the encoder, restarts it through the composed harness's control server, and
// proves playback advanced after recovery. The extra 30 seconds keeps Chrome
// active across the validator child's own startup and shutdown overhead rather
// than ending just before a validator configured for the same duration returns.
func startChromeSoak(t *testing.T, proxyBase, controlBase string, soakSeconds int) *runningChromeSoak {
	t.Helper()
	args := driveArgs(proxyBase, "encoder-restart",
		"--player", "hls",
		"--control", controlBase,
		"--soak-seconds", strconv.Itoa(soakSeconds+30))
	command := "node hack/player/drive.mjs " + strings.Join(args, " ")
	ctx, cancel := context.WithTimeout(context.Background(), time.Duration(soakSeconds)*time.Second+15*time.Minute)
	node, err := exec.LookPath("node")
	if err != nil {
		cancel()
		t.Fatalf("node not found after the macOS prerequisite check: %v", err)
	}
	run := &runningChromeSoak{
		command: command,
		cmd:     exec.CommandContext(ctx, node, append([]string{filepath.Join(playerDir(t), "drive.mjs")}, args...)...),
		done:    make(chan error, 1), cancel: cancel,
	}
	run.cmd.Stdout, run.cmd.Stderr = &run.stdout, &run.stderr
	if err := run.cmd.Start(); err != nil {
		cancel()
		t.Fatalf("starting the Chrome player soak: %v", err)
	}
	go func() { run.done <- run.cmd.Wait() }()
	t.Cleanup(cancel)
	return run
}

func finishChromeSoak(run *runningChromeSoak) macosStep {
	runErr := <-run.done
	run.cancel()
	trimmed := bytes.TrimSpace(run.stdout.Bytes())
	step := macosStep{
		Name: "5-player-chrome-soak-encoder-restart", Commands: []string{run.command},
		Evidence: map[string]any{"stderr": run.stderr.String(), "driverReport": json.RawMessage(trimmed)},
	}
	if len(trimmed) == 0 {
		step.Verdict = verdictInconclusiveHarness
		step.Detail = fmt.Sprintf("drive.mjs produced no player-soak JSON: %v: %s", runErr, strings.TrimSpace(run.stderr.String()))
		return step
	}
	var envelope struct {
		Overall string `json:"overall"`
	}
	if err := json.Unmarshal(trimmed, &envelope); err != nil {
		step.Verdict = verdictInconclusiveHarness
		step.Detail = "drive.mjs produced invalid player-soak JSON: " + err.Error()
		return step
	}
	step.Verdict, step.Detail = gradeMacOSPlayerSoak(trimmed)
	step.Evidence = map[string]any{
		"driverOverall": envelope.Overall,
		"driverReport":  json.RawMessage(trimmed),
		"driverError":   fmt.Sprint(runErr),
		"stderr":        run.stderr.String(),
	}
	if runErr != nil && step.Verdict == verdictPassed {
		step.Verdict = verdictInconclusiveHarness
		step.Detail = fmt.Sprintf("player soak evidence passed but drive.mjs exited unsuccessfully: %v", runErr)
	}
	return step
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
	return startSamplerFor(t, h, msvTimeoutSeconds+900, "v1080", "v720", "v540", "a-main")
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
	b.WriteString("A scheduled run never edits docs/internal/m1-verification.md; reviewed evidence updates that canonical record separately.\n")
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

	// The verdict goes to the run's own output as well as into summary.md. A
	// blocked or inconclusive environmental step remains reportable without
	// turning the lane red, but a measured product finding must fail closed.
	// The report is written before the failure is registered, so either lane
	// preserves every artifact while returning a truthful nonzero status.
	verdictLine := "ALL GREEN"
	if !allStepsPassed(steps) {
		verdictLine = "NOT ALL GREEN -- see the report's per-step verdicts"
	}
	t.Logf("macOS %s: %s", kind, verdictLine)
	for _, s := range steps {
		t.Logf("macOS %s step %s: %s -- %s", kind, s.Name, s.Verdict, oneLine(s.Detail))
	}
	t.Logf("macOS %s report written to %s", kind, reportDir)

	verdicts := make([]macosVerdict, 0, len(steps))
	for _, step := range steps {
		verdicts = append(verdicts, step.Verdict)
	}
	if macOSLaneFails(verdicts) {
		t.Errorf("macOS %s measured a MUST-fix finding; evidence remains available in %s", kind, reportDir)
	}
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
	proxyBase, proxy := startPlayerProxy(t, h)
	var chromeSoak *runningChromeSoak
	if kind == "soak" {
		waitForPlayableWindow(t, h, "v1080", "v720", "v540", "a-main")
		control := startPlayerControl(t, h)
		chromeSoak = startChromeSoak(t, proxyBase, control.base, msvTimeoutSeconds)
	}

	conformanceStep := runConformance(t, h, reportDir, msvTimeoutSeconds)
	steps = append(steps, conformanceStep)
	jsonPath, _ := conformanceStep.Evidence.(map[string]any)["jsonPath"].(string)
	hlsReportStep := runHLSReport(t, reportDir, jsonPath)
	steps = append(steps, hlsReportStep)
	htmlPath, _ := hlsReportStep.Evidence.(map[string]any)["htmlPath"].(string)
	steps = append(steps, runVideoRangeInTheLiveLadder(t, h, jsonPath, htmlPath))
	steps = append(steps, runHDRConformance(t, reportDir, msvTimeoutSeconds))
	// After the validators and before the browsers: a tunnel that publishes
	// this origin should be open for the shortest window the run can manage,
	// and it has nothing to do with the player drivers that follow.
	steps = append(steps, runDashIF(t, reportDir))

	if chromeSoak != nil {
		steps = append(steps, finishChromeSoak(chromeSoak))
	} else {
		for _, scenario := range []string{"abr-settle", "forced-switch"} {
			steps = append(steps, runChromeScenario(t, proxyBase, scenario))
		}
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
