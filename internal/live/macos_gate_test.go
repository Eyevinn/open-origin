package live

import (
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// This file keeps both macOS lanes' exit-status policy -- and the graders that
// decide the verdicts that policy reads -- in the ordinary test suite. The
// Darwin-only composed lane must always finish its report, but a measured
// product or conformance finding must still fail closed; environmental blocks
// remain visible without masquerading as product failures. The graders
// themselves touch nothing Darwin-only, so they live here rather than behind
// `//go:build live && darwin`, where `make check` would never compile a branch
// of them.

type macosVerdict string

const (
	verdictPassed              macosVerdict = "passed"
	verdictMeasuredNotPassed   macosVerdict = "measured-not-passed"
	verdictBlockedNotFailed    macosVerdict = "blocked-not-failed"
	verdictInconclusiveHarness macosVerdict = "inconclusive-harness"
)

// macosVerdictSeverity orders the vocabulary worst-first, and it is also the
// vocabulary check: a word not in the map is unknown, and unknown evidence is
// graded inconclusive rather than trusted.
var macosVerdictSeverity = map[macosVerdict]int{
	verdictMeasuredNotPassed:   3,
	verdictInconclusiveHarness: 2,
	verdictBlockedNotFailed:    1,
	verdictPassed:              0,
}

// macOSLaneFails reads the step verdicts and nothing else, because
// `make macos-check` and `make macos-soak` compose the identical report: a
// measured finding is binding on whichever lane ran it. Until #94 the failure
// sat behind `if kind == "soak"` in writeMacOSReport, and #86 -- a MUST-level
// framerate finding -- was visible on every check run and binding on none.
func macOSLaneFails(verdicts []macosVerdict) bool {
	for _, verdict := range verdicts {
		if verdict == verdictMeasuredNotPassed {
			return true
		}
	}
	return false
}

// gradeSoakSample is step 6's verdict: what hack/tsfeed/sample.py's three
// series did over the run.
//
// It is here rather than inside stopSampler for this file's own stated reason --
// a grader behind `live && darwin` is a grader `make check` never compiles a
// branch of -- and the branch that most needed compiling is the one that did not
// exist. stopSampler took this sample from the start, printed the numbers in its
// Detail and returned verdictPassed unconditionally, so a run whose RSS had
// doubled reported a passed step with the doubling written out inside it.
//
// The bounds are growthSeries' (probe_test.go): the same settled-quarter RSS
// ratio and absolute goroutine delta `filler-soak` argues, rather than a second
// pair invented here.
//
// The three verdicts, and why each is the one it is:
//
//   - no parseable samples at all, or an fd count neither /proc nor lsof would
//     answer -> inconclusive-harness. A series of -1 is perfectly flat and means
//     nothing, and which of them this machine can read is a fact about the
//     machine rather than about the node. macOSLaneFails keys on
//     measured-not-passed alone, so this is visible in the report and binding on
//     neither lane.
//   - a series past a bound -> measured-not-passed, which is binding on whichever
//     lane ran it.
//   - otherwise passed, with the numbers.
func gradeSoakSample(rows []sampleRow) (macosVerdict, string) {
	if len(rows) == 0 {
		return verdictInconclusiveHarness, "hack/tsfeed/sample.py produced no parseable RSS/goroutine/fd samples"
	}
	growth := summariseGrowth(rows)
	if !growth.fdsMeasured() {
		return verdictInconclusiveHarness, fmt.Sprintf(
			"the fd count was unreadable in %d of %d samples, so this run watched two series and not three: %s",
			growth.FDsUnreadable, growth.Samples, growth)
	}
	if findings := growth.findings(); len(findings) != 0 {
		return verdictMeasuredNotPassed, strings.Join(findings, "; ") + " -- " + growth.String()
	}
	return verdictPassed, growth.String()
}

func TestTheSoakSampleStepGradesTheSeriesItAlreadyTook(t *testing.T) {
	flat := make([]sampleRow, 120)
	for i := range flat {
		flat[i] = sampleRow{AtSeconds: float64(i), RSSMB: 200, Goroutines: 140, FDs: 51}
	}
	doubled := append([]sampleRow(nil), flat...)
	for i := len(doubled) / 2; i < len(doubled); i++ {
		doubled[i].RSSMB = 400
	}
	unreadable := append([]sampleRow(nil), flat...)
	for i := range unreadable {
		unreadable[i].FDs = -1
	}
	for _, c := range []struct {
		name string
		rows []sampleRow
		want macosVerdict
	}{
		{"a flat run", flat, verdictPassed},
		{"RSS that doubled", doubled, verdictMeasuredNotPassed},
		{"an fd count nothing would answer", unreadable, verdictInconclusiveHarness},
		{"no samples at all", nil, verdictInconclusiveHarness},
	} {
		verdict, detail := gradeSoakSample(c.rows)
		if verdict != c.want {
			t.Errorf("%s graded %s, want %s (%s)", c.name, verdict, c.want, detail)
		}
		if detail == "" {
			t.Errorf("%s graded %s with no detail", c.name, verdict)
		}
	}
	// And the half that is the point: a doubling is binding on whichever lane
	// ran it, while a machine that cannot count descriptors is not.
	if verdict, _ := gradeSoakSample(doubled); !macOSLaneFails([]macosVerdict{verdict}) {
		t.Error("a run whose RSS doubled does not fail the lane")
	}
	if verdict, _ := gradeSoakSample(unreadable); macOSLaneFails([]macosVerdict{verdict}) {
		t.Error("a machine with no readable fd count fails the lane, which is a fact about the machine")
	}
}

// renderPlayerStepVerdict is a deliberate reporting decision over
// drive.mjs's own JSON, not a change to assertions.mjs's combineVerdicts
// (left untouched -- its severity lattice honestly reports "we did not get
// a full measurement", which is the correct behavior for drive.mjs's own
// exit code and for `make live-player`'s pass/fail gate). combineVerdicts
// reports the *worst* of every per-player, per-attempt slot, so a single
// dash.js-library-blocked slot (the startup getCurrentDVRInfo().range
// null-dereference documented in hack/player/README.md's "Known library
// defect" section -- external, pinned, unmodified dash.js 4.7.4 code, not a
// open-origin defect) keeps the combined verdict off "passed" even when every
// measurement that actually ran was clean. A weekly report that reads
// blocked-not-failed every time for that one third-party reason must not be
// read as a failing lane -- so this report renders its own player-step
// verdict from the per-player, per-attempt breakdown, alongside (never in
// place of) the driver's own combined verdict printed in Evidence:
//
//   - any slot "measured-not-passed"                       -> measured-not-passed
//   - any slot "inconclusive-harness"                      -> inconclusive-harness
//   - every slot "passed"                                  -> passed
//   - every slot "passed" or "blocked-not-failed", and
//     at least one "passed"                                -> blocked-not-failed,
//     naming dash.js's startup defect as the third-party cause
//   - every slot "blocked-not-failed" (nothing measured)    -> inconclusive-harness
//
// The verdict comes from the slots this function parsed, never from `overall`:
// a genuine failure is never softened by this override, however unreadable or
// optimistic the driver's own summary of it turns out to be. drive.mjs derives
// `overall` with combineVerdicts over exactly these slots, so it can only ever
// agree -- but that is drive.mjs's property to keep, not something this side
// gets to assume, and an envelope that loses `overall` entirely (a driver that
// dies after recording a failing slot and emits partial JSON) must still report
// the failure it recorded. `overall` is quoted in the detail for the human
// reading the weekly report, and reconciled in the one direction the slots
// cannot self-check: a driver claiming a measured failure that no slot records
// is itself a finding, and reported as one.
func renderPlayerStepVerdict(report []byte, overall string) (macosVerdict, string) {
	var parsed struct {
		Players  []string `json:"players"`
		Attempts []struct {
			Outcome map[string]struct {
				Verdict string `json:"verdict"`
			} `json:"outcome"`
		} `json:"attempts"`
	}
	if err := json.Unmarshal(report, &parsed); err != nil {
		return verdictInconclusiveHarness, "could not parse drive.mjs's own JSON report: " + err.Error()
	}
	var slots []macosVerdict
	for _, attempt := range parsed.Attempts {
		for _, player := range parsed.Players {
			if outcome, ok := attempt.Outcome[player]; ok && outcome.Verdict != "" {
				verdict := macosVerdict(outcome.Verdict)
				if _, known := macosVerdictSeverity[verdict]; !known {
					return verdictInconclusiveHarness, fmt.Sprintf("player-attempt slot produced unknown verdict %q", outcome.Verdict)
				}
				slots = append(slots, verdict)
			}
		}
	}
	if len(slots) == 0 {
		return verdictInconclusiveHarness, "no player-attempt slot produced a verdict at all"
	}
	names := make([]string, len(slots))
	measured, inconclusive, passedCount, blockedCount := 0, 0, 0, 0
	for i, verdict := range slots {
		names[i] = string(verdict)
		switch verdict {
		case verdictPassed:
			passedCount++
		case verdictBlockedNotFailed:
			blockedCount++
		case verdictMeasuredNotPassed:
			measured++
		case verdictInconclusiveHarness:
			inconclusive++
		}
	}
	breakdown := fmt.Sprintf("%d player-attempt slots: %s (drive.mjs's own combined verdict: %q)",
		len(slots), strings.Join(names, ", "), overall)
	if measured > 0 {
		return verdictMeasuredNotPassed, fmt.Sprintf("%d player-attempt slot(s) measured a failure; %s", measured, breakdown)
	}
	if overall == string(verdictMeasuredNotPassed) {
		return verdictMeasuredNotPassed, "drive.mjs reports a measured failure that no player-attempt slot records; " + breakdown
	}
	if inconclusive > 0 {
		return verdictInconclusiveHarness, fmt.Sprintf("%d player-attempt slot(s) produced no usable measurement; %s", inconclusive, breakdown)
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

// gradeMacOSPlayerSoak reads drive.mjs's durable JSON rather than its process
// status. A passing attempt of the encoder-restart scenario means the control
// mutation completed and hls.js advanced after it without a fatal error or
// freeze; a complete soak means the browser kept opening real playback attempts
// until the requested deadline.
func gradeMacOSPlayerSoak(report []byte) (macosVerdict, string) {
	var parsed struct {
		Scenario        string  `json:"scenario"`
		AttemptCount    int     `json:"attemptCount"`
		DurationSeconds float64 `json:"durationSeconds"`
		Soak            struct {
			Required         bool    `json:"required"`
			Complete         bool    `json:"complete"`
			RequestedSeconds float64 `json:"requestedSeconds"`
			ElapsedSeconds   float64 `json:"elapsedSeconds"`
			Reason           string  `json:"reason"`
		} `json:"soak"`
		Attempts []struct {
			Outcome map[string]struct {
				Verdict string `json:"verdict"`
			} `json:"outcome"`
		} `json:"attempts"`
	}
	if err := json.Unmarshal(report, &parsed); err != nil {
		return verdictInconclusiveHarness, "could not parse the Chrome soak report: " + err.Error()
	}
	if parsed.Scenario != "encoder-restart" {
		return verdictInconclusiveHarness, fmt.Sprintf("Chrome soak ran %q, want encoder-restart", parsed.Scenario)
	}
	if !parsed.Soak.Required || !parsed.Soak.Complete {
		reason := parsed.Soak.Reason
		if reason == "" {
			reason = "driver did not prove the requested soak window"
		}
		return verdictInconclusiveHarness, reason
	}
	// `complete` is drive.mjs's own arithmetic over the same two numbers it
	// reports here, so re-deriving it is the cheap half of the same
	// reconciliation the attempt counts get below. It also closes the gap that
	// matters to the ledger: docs/internal/archive/m1-verification.md names this grader as
	// what pays a row headed `make macos-soak MACOS_SOAK_SECONDS=7200`, while
	// msvTimeoutFromEnv accepts any positive MSV_TIMEOUT -- so without this, a
	// sixty-second run yields the same passed verdict and the same green lane
	// as the two-hour one it claims to be.
	if parsed.Soak.RequestedSeconds > 0 && parsed.Soak.ElapsedSeconds < parsed.Soak.RequestedSeconds {
		return verdictInconclusiveHarness, fmt.Sprintf(
			"Chrome soak ran %.1fs of the requested %.1fs", parsed.Soak.ElapsedSeconds, parsed.Soak.RequestedSeconds)
	}

	if parsed.AttemptCount != len(parsed.Attempts) {
		return verdictInconclusiveHarness, fmt.Sprintf("Chrome soak reports attemptCount=%d but recorded %d attempts", parsed.AttemptCount, len(parsed.Attempts))
	}
	if parsed.AttemptCount == 0 {
		return verdictInconclusiveHarness, "Chrome soak recorded no encoder restart attempts"
	}

	// One pass, keeping the worst slot and the first attempt it happened on.
	// A measured failure outranks everything -- including a slot the grader
	// cannot read -- so unknown evidence can never hide one. A slot with no or
	// an unknown verdict grades as inconclusive-harness.
	passed := 0
	worst, worstAttempt, worstDetail := 0, 0, ""
	record := func(severity, attempt int, detail string) {
		if severity > worst {
			worst, worstAttempt, worstDetail = severity, attempt, detail
		}
	}
	for index, attempt := range parsed.Attempts {
		attemptNumber := index + 1
		hls, present := attempt.Outcome["hls"]
		if !present || hls.Verdict == "" {
			record(macosVerdictSeverity[verdictInconclusiveHarness], attemptNumber,
				fmt.Sprintf("attempt %d has no hls.js verdict", attemptNumber))
			continue
		}
		verdict := macosVerdict(hls.Verdict)
		severity, known := macosVerdictSeverity[verdict]
		if !known {
			record(macosVerdictSeverity[verdictInconclusiveHarness], attemptNumber,
				fmt.Sprintf("attempt %d has unknown hls.js verdict %q", attemptNumber, hls.Verdict))
			continue
		}
		switch verdict {
		case verdictPassed:
			passed++
		case verdictMeasuredNotPassed:
			record(severity, attemptNumber,
				fmt.Sprintf("hls.js encoder restart recovery failed during player soak attempt %d", attemptNumber))
		case verdictInconclusiveHarness:
			record(severity, attemptNumber,
				fmt.Sprintf("hls.js encoder restart attempt %d was inconclusive", attemptNumber))
		case verdictBlockedNotFailed:
			record(severity, attemptNumber, "") // detail needs the final pass count; composed below
		}
	}
	switch worst {
	case macosVerdictSeverity[verdictMeasuredNotPassed]:
		return verdictMeasuredNotPassed, worstDetail
	case macosVerdictSeverity[verdictInconclusiveHarness]:
		return verdictInconclusiveHarness, worstDetail
	case macosVerdictSeverity[verdictBlockedNotFailed]:
		if passed == 0 {
			return verdictBlockedNotFailed, fmt.Sprintf("no encoder restart recovery passed; attempt %d was blocked", worstAttempt)
		}
		return verdictBlockedNotFailed, fmt.Sprintf("attempt %d was blocked; only %d of %d expected hls.js encoder restart recoveries passed", worstAttempt, passed, parsed.AttemptCount)
	}
	duration := parsed.DurationSeconds
	if parsed.Soak.ElapsedSeconds > duration {
		duration = parsed.Soak.ElapsedSeconds
	}
	return verdictPassed, fmt.Sprintf("%d encoder restart recoveries passed in hls.js over %.1fs of real Chrome playback", passed, duration)
}

func TestTheMacOSLaneFailsOnlyForMeasuredFindingsWhicheverLaneRanIt(t *testing.T) {
	// Both lanes compose the identical report, so a verdict binding on one is
	// binding on the other: the kind column is what each row is about, never an
	// input the answer is allowed to turn on.
	for _, kind := range []string{"verification", "soak"} {
		for _, test := range []struct {
			name     string
			verdicts []macosVerdict
			want     bool
		}{
			{name: "all steps passed", verdicts: []macosVerdict{verdictPassed, verdictPassed}, want: false},
			{name: "an environment block remains reportable", verdicts: []macosVerdict{verdictPassed, verdictBlockedNotFailed}, want: false},
			{name: "an inconclusive harness remains reportable", verdicts: []macosVerdict{verdictInconclusiveHarness}, want: false},
			{name: "a must-fix finding fails closed", verdicts: []macosVerdict{verdictPassed, verdictMeasuredNotPassed}, want: true},
		} {
			t.Run(kind+"/"+test.name, func(t *testing.T) {
				if got := macOSLaneFails(test.verdicts); got != test.want {
					t.Errorf("macOSLaneFails(%v) on the %s lane = %t, want %t", test.verdicts, kind, got, test.want)
				}
			})
		}
	}
}

func TestTheMacOSPlayerSoakRequiresACompleteEncoderRestartRecovery(t *testing.T) {
	passed := `{
		"scenario":"encoder-restart",
		"attemptCount":2,
		"durationSeconds":121,
		"soak":{"required":true,"complete":true,"requestedSeconds":120,"elapsedSeconds":121},
		"attempts":[
			{"outcome":{"hls":{"verdict":"passed"}}},
			{"outcome":{"hls":{"verdict":"passed"}}}
		]
	}`
	verdict, detail := gradeMacOSPlayerSoak([]byte(passed))
	if verdict != verdictPassed {
		t.Fatalf("complete player soak verdict = %q, want passed: %s", verdict, detail)
	}
	if !strings.Contains(detail, "2 encoder restart") || !strings.Contains(detail, "121.0s") {
		t.Errorf("complete player soak detail does not state its recovery evidence: %s", detail)
	}

	for _, test := range []struct {
		name       string
		report     string
		want       macosVerdict
		detailPart string
	}{
		{
			name:       "an incomplete window is inconclusive",
			report:     `{"scenario":"encoder-restart","attemptCount":1,"soak":{"required":true,"complete":false,"reason":"stopped early"},"attempts":[{"outcome":{"hls":{"verdict":"passed"}}}]}`,
			want:       verdictInconclusiveHarness,
			detailPart: "stopped early",
		},
		{
			name:       "a short window cannot pay the long one it was asked for",
			report:     `{"scenario":"encoder-restart","attemptCount":1,"soak":{"required":true,"complete":true,"requestedSeconds":7200,"elapsedSeconds":60},"attempts":[{"outcome":{"hls":{"verdict":"passed"}}}]}`,
			want:       verdictInconclusiveHarness,
			detailPart: "ran 60.0s of the requested 7200.0s",
		},
		{
			name:       "a window met exactly is met",
			report:     `{"scenario":"encoder-restart","attemptCount":1,"soak":{"required":true,"complete":true,"requestedSeconds":120,"elapsedSeconds":120},"attempts":[{"outcome":{"hls":{"verdict":"passed"}}}]}`,
			want:       verdictPassed,
			detailPart: "1 encoder restart recoveries passed",
		},
		{
			name:       "a measured recovery failure fails",
			report:     `{"scenario":"encoder-restart","attemptCount":1,"soak":{"required":true,"complete":true},"attempts":[{"outcome":{"hls":{"verdict":"measured-not-passed"}}}]}`,
			want:       verdictMeasuredNotPassed,
			detailPart: "recovery failed",
		},
		{
			name:       "a blocked mutation is not a pass",
			report:     `{"scenario":"encoder-restart","attemptCount":1,"soak":{"required":true,"complete":true},"attempts":[{"outcome":{"hls":{"verdict":"blocked-not-failed"}}}]}`,
			want:       verdictBlockedNotFailed,
			detailPart: "no encoder restart recovery passed",
		},
		{
			name:       "one pass cannot hide a blocked mutation",
			report:     `{"scenario":"encoder-restart","attemptCount":2,"soak":{"required":true,"complete":true},"attempts":[{"outcome":{"hls":{"verdict":"passed"}}},{"outcome":{"hls":{"verdict":"blocked-not-failed"}}}]}`,
			want:       verdictBlockedNotFailed,
			detailPart: "attempt 2 was blocked",
		},
		{
			name:       "a missing hls verdict is inconclusive",
			report:     `{"scenario":"encoder-restart","attemptCount":1,"soak":{"required":true,"complete":true},"attempts":[{"outcome":{}}]}`,
			want:       verdictInconclusiveHarness,
			detailPart: "attempt 1 has no hls.js verdict",
		},
		{
			name:       "an unknown hls verdict is inconclusive",
			report:     `{"scenario":"encoder-restart","attemptCount":1,"soak":{"required":true,"complete":true},"attempts":[{"outcome":{"hls":{"verdict":"surprisingly-fine"}}}]}`,
			want:       verdictInconclusiveHarness,
			detailPart: `unknown hls.js verdict "surprisingly-fine"`,
		},
		{
			name:       "unknown evidence cannot hide a measured failure",
			report:     `{"scenario":"encoder-restart","attemptCount":2,"soak":{"required":true,"complete":true},"attempts":[{"outcome":{"hls":{"verdict":"surprisingly-fine"}}},{"outcome":{"hls":{"verdict":"measured-not-passed"}}}]}`,
			want:       verdictMeasuredNotPassed,
			detailPart: "attempt 2",
		},
		{
			name:       "a missing recorded attempt is inconclusive",
			report:     `{"scenario":"encoder-restart","attemptCount":2,"soak":{"required":true,"complete":true},"attempts":[{"outcome":{"hls":{"verdict":"passed"}}}]}`,
			want:       verdictInconclusiveHarness,
			detailPart: "attemptCount=2 but recorded 1 attempts",
		},
		{
			name:       "an extra recorded attempt is inconclusive",
			report:     `{"scenario":"encoder-restart","attemptCount":1,"soak":{"required":true,"complete":true},"attempts":[{"outcome":{"hls":{"verdict":"passed"}}},{"outcome":{"hls":{"verdict":"passed"}}}]}`,
			want:       verdictInconclusiveHarness,
			detailPart: "attemptCount=1 but recorded 2 attempts",
		},
		{
			name:       "a complete soak with no attempts is inconclusive",
			report:     `{"scenario":"encoder-restart","attemptCount":0,"soak":{"required":true,"complete":true},"attempts":[]}`,
			want:       verdictInconclusiveHarness,
			detailPart: "no encoder restart attempts",
		},
		{
			name:       "the wrong scenario proves no restart",
			report:     `{"scenario":"abr-settle","attemptCount":1,"soak":{"required":true,"complete":true},"attempts":[{"outcome":{"hls":{"verdict":"passed"}}}]}`,
			want:       verdictInconclusiveHarness,
			detailPart: "encoder-restart",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			verdict, detail := gradeMacOSPlayerSoak([]byte(test.report))
			if verdict != test.want || !strings.Contains(detail, test.detailPart) {
				t.Errorf("gradeMacOSPlayerSoak = (%q, %q), want verdict %q and detail containing %q", verdict, detail, test.want, test.detailPart)
			}
		})
	}
}

func TestTheMacOSPlayerStepVerdictComesFromTheSlotsNotTheDriverSummary(t *testing.T) {
	for _, test := range []struct {
		name       string
		report     string
		overall    string
		want       macosVerdict
		detailPart string
	}{
		{
			name:       "a measured failure survives a driver that lost its own summary",
			report:     `{"players":["hls"],"attempts":[{"outcome":{"hls":{"verdict":"measured-not-passed"}}}]}`,
			overall:    "",
			want:       verdictMeasuredNotPassed,
			detailPart: "1 player-attempt slot(s) measured a failure",
		},
		{
			name:       "a measured failure survives an unreadable driver summary",
			report:     `{"players":["hls"],"attempts":[{"outcome":{"hls":{"verdict":"measured-not-passed"}}}]}`,
			overall:    "surprisingly-fine",
			want:       verdictMeasuredNotPassed,
			detailPart: `combined verdict: "surprisingly-fine"`,
		},
		{
			name:       "a driver summary of passed cannot hide a measured failure",
			report:     `{"players":["hls","dash"],"attempts":[{"outcome":{"hls":{"verdict":"passed"},"dash":{"verdict":"measured-not-passed"}}}]}`,
			overall:    "passed",
			want:       verdictMeasuredNotPassed,
			detailPart: "measured a failure",
		},
		{
			name:       "a measured failure no slot records is itself a finding",
			report:     `{"players":["hls"],"attempts":[{"outcome":{"hls":{"verdict":"passed"}}}]}`,
			overall:    "measured-not-passed",
			want:       verdictMeasuredNotPassed,
			detailPart: "no player-attempt slot records",
		},
		{
			name:       "an unmeasurable slot is not softened by a passing driver summary",
			report:     `{"players":["hls","dash"],"attempts":[{"outcome":{"hls":{"verdict":"passed"},"dash":{"verdict":"inconclusive-harness"}}}]}`,
			overall:    "passed",
			want:       verdictInconclusiveHarness,
			detailPart: "1 player-attempt slot(s) produced no usable measurement",
		},
		{
			name:       "an unknown slot verdict names the word it could not read",
			report:     `{"players":["hls"],"attempts":[{"outcome":{"hls":{"verdict":"nearly-passed"}}}]}`,
			overall:    "passed",
			want:       verdictInconclusiveHarness,
			detailPart: `unknown verdict "nearly-passed"`,
		},
		{
			name:       "every slot passing passes",
			report:     `{"players":["hls","dash"],"attempts":[{"outcome":{"hls":{"verdict":"passed"},"dash":{"verdict":"passed"}}},{"outcome":{"hls":{"verdict":"passed"},"dash":{"verdict":"passed"}}}]}`,
			overall:    "passed",
			want:       verdictPassed,
			detailPart: "all 4 player-attempt slots passed",
		},
		{
			name:       "a blocked dash.js slot beside a clean measurement is not a lane failure",
			report:     `{"players":["hls","dash"],"attempts":[{"outcome":{"hls":{"verdict":"passed"},"dash":{"verdict":"blocked-not-failed"}}}]}`,
			overall:    "blocked-not-failed",
			want:       verdictBlockedNotFailed,
			detailPart: "getCurrentDVRInfo().range",
		},
		{
			name:       "every slot blocked measured nothing at all",
			report:     `{"players":["hls","dash"],"attempts":[{"outcome":{"hls":{"verdict":"blocked-not-failed"},"dash":{"verdict":"blocked-not-failed"}}}]}`,
			overall:    "blocked-not-failed",
			want:       verdictInconclusiveHarness,
			detailPart: "no player produced a real measurement",
		},
		{
			name:       "a report with no slots at all proves nothing",
			report:     `{"players":["hls"],"attempts":[{"outcome":{}}]}`,
			overall:    "blocked-not-failed",
			want:       verdictInconclusiveHarness,
			detailPart: "no player-attempt slot produced a verdict at all",
		},
		{
			name:       "an unparseable report is inconclusive",
			report:     `{"players":["hls"],`,
			overall:    "passed",
			want:       verdictInconclusiveHarness,
			detailPart: "could not parse drive.mjs's own JSON report",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			verdict, detail := renderPlayerStepVerdict([]byte(test.report), test.overall)
			if verdict != test.want || !strings.Contains(detail, test.detailPart) {
				t.Errorf("renderPlayerStepVerdict = (%q, %q), want verdict %q and detail containing %q", verdict, detail, test.want, test.detailPart)
			}
		})
	}
}

// --- OUT-10's named exclusions --------------------------------------------

// ladderArtifact is an hlsreport Must Fix that the `ladder` test configuration
// produces and a product would not. OUT-10 does not let the gate be softened
// for these -- "findings that are artifacts of a test ladder are configuration,
// not defects, and are excluded by naming them -- never by softening the gate"
// -- so each one carries the exact text hlsreport renders and the reason it is
// configuration. Both were withdrawn as product findings at the M1 close and
// have been re-measured unchanged in every macOS run since (#95).
//
// Naming them is what makes the exclusion auditable: a finding that is not on
// this list fails the step, an excluded one is still printed in the step's
// detail and kept in its evidence, and an entry here that stops matching is
// reported so it can be deleted rather than rotting.
type ladderArtifact struct {
	Finding string
	Why     string
}

var ladderArtifacts = []ladderArtifact{
	{
		Finding: "Stereo audio in AAC-LC, HE-AAC v1, or HE-AAC v2 format MUST be provided",
		Why: "the ladder declares one mono AAC-LC audio rendition, because what these lanes " +
			"measure is timing, filler and colour, none of which a second channel exercises. " +
			"A product ladder states its own audio layout.",
	},
	{
		Finding: "Multivariant playlists that are delivered over cellular networks MUST contain a " +
			"variant whose peak BANDWIDTH is less than or equal to 192kb/s.",
		Why: "the ladder's rungs exist to make a forced ABR switch observable, so its lowest is " +
			"540p rather than a cellular rung nothing in these lanes would ever select.",
	},
}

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

// hlsreportItemNumber is hlsreport's own numbering, which is not stable: the
// same cellular-bandwidth MUST rendered as "16." in M1's run and as "13." and
// "14." in two runs on 2026-09-11, because the numbers close up as the items
// above them are fixed. Matching on the text without it is the only match that
// survives fixing something else.
var hlsreportItemNumber = regexp.MustCompile(`^\s*\d+\.\s*`)

func hlsreportFindingText(finding string) string {
	return strings.TrimSpace(hlsreportItemNumber.ReplaceAllString(finding, ""))
}

// partitionHLSReportFindings splits hlsreport's Must Fix headings into the ones
// this packager owns, the ones excluded by name above, and any named exclusion
// that matched nothing in this run.
//
// The third return value is the one that keeps the list honest. An exclusion
// matching nothing means the artifact is gone -- someone gave the ladder stereo
// audio, or a cellular rung -- and the entry is now a licence to ignore a
// finding that could come back for a real reason. It does not fail the step,
// because a ladder that improved is not a regression; it is reported so the
// entry gets deleted.
func partitionHLSReportFindings(findings []string) (owned, excluded, unusedExclusions []string) {
	matched := make(map[string]bool, len(ladderArtifacts))
	for _, finding := range findings {
		text := hlsreportFindingText(finding)
		artifact := false
		for _, candidate := range ladderArtifacts {
			if text == candidate.Finding {
				artifact, matched[candidate.Finding] = true, true
				break
			}
		}
		if artifact {
			excluded = append(excluded, text)
			continue
		}
		owned = append(owned, text)
	}
	for _, candidate := range ladderArtifacts {
		if !matched[candidate.Finding] {
			unusedExclusions = append(unusedExclusions, candidate.Finding)
		}
	}
	return owned, excluded, unusedExclusions
}

// composeHLSReportStep turns hlsreport's parsed Must Fix headings into the step's
// verdict, detail and evidence. OUT-10 grades what the packager owns. The
// findings `ladderArtifacts` names are excluded by name, never by softening this
// step: they are still parsed, still printed in the detail, and still in the
// evidence -- they just do not decide the verdict. It lives here, untagged, so
// `make check` runs it.
func composeHLSReportStep(htmlPath string, findings []string) (macosVerdict, string, map[string]any) {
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
	return verdict, detail, map[string]any{
		"htmlPath":         htmlPath,
		"findings":         findings,
		"owned":            owned,
		"excluded":         excluded,
		"unusedExclusions": unusedExclusions,
	}
}

func TestTheLadderArtifactsAreExcludedByNameAndNothingElseIs(t *testing.T) {
	stereo := ladderArtifacts[0].Finding
	cellular := ladderArtifacts[1].Finding
	const iframe = "I-frame playlists ( EXT-X-I-FRAME-STREAM-INF ) MUST be provided to support scrubbing and scanning UI"
	const gzip = "The server MUST deliver playlists using gzip content-encoding"

	tests := []struct {
		name            string
		findings        []string
		wantOwned       []string
		wantExcluded    []string
		wantUnusedCount int
	}{
		{
			name:            "the set measured at the merged tip",
			findings:        []string{"1. " + stereo, "2. " + iframe, "13. " + cellular},
			wantOwned:       []string{iframe},
			wantExcluded:    []string{stereo, cellular},
			wantUnusedCount: 0,
		},
		{
			name: "hlsreport's numbering moves and the match must not",
			// The same two artifacts, numbered as M1 rendered them.
			findings:        []string{"1. " + stereo, "16. " + cellular},
			wantOwned:       nil,
			wantExcluded:    []string{stereo, cellular},
			wantUnusedCount: 0,
		},
		{
			name:            "an unnumbered rendering is the same finding",
			findings:        []string{stereo, cellular},
			wantOwned:       nil,
			wantExcluded:    []string{stereo, cellular},
			wantUnusedCount: 0,
		},
		{
			name:            "a packager-owned finding is never excluded",
			findings:        []string{"4. " + gzip},
			wantOwned:       []string{gzip},
			wantExcluded:    nil,
			wantUnusedCount: 2,
		},
		{
			name:            "a clean run leaves both exclusions unused",
			findings:        nil,
			wantOwned:       nil,
			wantExcluded:    nil,
			wantUnusedCount: 2,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			owned, excluded, unused := partitionHLSReportFindings(test.findings)
			if !slices.Equal(owned, test.wantOwned) {
				t.Errorf("owned = %q, want %q", owned, test.wantOwned)
			}
			if !slices.Equal(excluded, test.wantExcluded) {
				t.Errorf("excluded = %q, want %q", excluded, test.wantExcluded)
			}
			if len(unused) != test.wantUnusedCount {
				t.Errorf("unused exclusions = %q (%d), want %d", unused, len(unused), test.wantUnusedCount)
			}
		})
	}
}

// TestAnExcludedFindingStillHasToBeTheWholeFinding guards the exclusion against
// the way it would most plausibly go wrong: a substring match, which would let
// a real finding that merely quoted one of these texts disappear.
func TestAnExcludedFindingStillHasToBeTheWholeFinding(t *testing.T) {
	near := []string{
		ladderArtifacts[0].Finding + " in every Media Playlist",
		"Contrary to " + ladderArtifacts[1].Finding,
		strings.ToUpper(ladderArtifacts[0].Finding),
	}
	owned, excluded, _ := partitionHLSReportFindings(near)
	if len(excluded) != 0 {
		t.Errorf("excluded %q; a near miss is a finding, not an artifact", excluded)
	}
	if len(owned) != len(near) {
		t.Errorf("owned %d of %d near misses, want all of them", len(owned), len(near))
	}
}

func TestEveryLadderArtifactSaysWhy(t *testing.T) {
	for _, a := range ladderArtifacts {
		if strings.TrimSpace(a.Why) == "" {
			t.Errorf("ladderArtifacts entry %q has no Why", a.Finding)
		}
	}
}

func TestParseHLSReportMustFixReadsEveryHeading(t *testing.T) {
	html := `<h3>Must Fix Issues</h3><h4>1. <b>First</b> finding</h4><h4> </h4><h4>2. Second</h4>
<h3>Should Fix Issues</h3><h4>3. Not a must</h4>
<h3>Must Fix Issues</h3><h4>4. Third</h4></body>`
	want := []string{"1. First finding", "2. Second", "4. Third"}
	if got := parseHLSReportMustFix(html); !slices.Equal(got, want) {
		t.Errorf("parseHLSReportMustFix = %q, want %q", got, want)
	}
}

// TestAnExcludedFindingIsStillPrintedAndKept pins the clause the verdict test
// cannot see: the excluded finding stays in the step's detail and evidence.
func TestAnExcludedFindingIsStillPrintedAndKept(t *testing.T) {
	excluded := "13. " + ladderArtifacts[0].Finding
	verdict, detail, evidence := composeHLSReportStep("r.html", []string{excluded, "1. Something owned"})
	if verdict != verdictMeasuredNotPassed {
		t.Errorf("verdict = %q, want an owned finding to fail the step", verdict)
	}
	if !strings.Contains(detail, "excluded by name") || !strings.Contains(detail, ladderArtifacts[0].Finding) {
		t.Errorf("detail %q does not print the excluded finding", detail)
	}
	if got, _ := evidence["excluded"].([]string); !slices.Equal(got, []string{ladderArtifacts[0].Finding}) {
		t.Errorf("evidence[excluded] = %q, want the excluded finding", got)
	}
	if got, _ := evidence["findings"].([]string); len(got) != 2 {
		t.Errorf("evidence[findings] = %q, want both parsed findings", got)
	}
	verdict, _, _ = composeHLSReportStep("r.html", []string{excluded})
	if verdict != verdictPassed {
		t.Errorf("verdict = %q, want an excluded-only run to pass", verdict)
	}
}
