//go:build live

package live

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// This file's one scenario shells out to the committed, seeded
// hack/tsfeed/corruption-plan.txt over hack/tsfeed/tsfeed.py, replaying a
// deliberately malformed transport stream against a running channel.

// TestACommittedCorruptionPlanNeverRestartsTheChannel proves the channel
// survives every phase the plan declares: the feeder must complete through a
// final clean phase while production, freshness, and track-missing all recover
// with the feeder still active (not merely absent), the node process must not
// exit or log a panic, the restart counter must not move, and refusal/drop/PTS-
// implausibility accounting must actually have moved — a plan that corrupted
// nothing and passed anyway would prove nothing about the channel's tolerance
// for it.
func TestACommittedCorruptionPlanNeverRestartsTheChannel(t *testing.T) {
	t.Parallel()
	h := newHarness(t, "spill")
	h.expectsFillerReturnDiscards("the corruption plan takes the feed down long enough to fill, and its return lands in " +
		"filled positions: 593 units in the run that first counted it")
	h.expectsTruncationDiscards("a corrupted packet is a hole inside a position: 43 units in the run that first counted it")
	// This lane is the one place the zero-tolerance counters are meant to move:
	// the assertion below is that they *did*, because a plan that corrupted
	// nothing and passed would prove nothing. Declaring all three rather than the
	// ones a given seed happens to reach — the report-only pass moved only
	// dropped units — keeps the declaration a statement about the plan rather
	// than about one run of it.
	for _, counter := range quietCounters {
		h.expectsCounterToMove(counter, "the committed corruption plan replays a deliberately malformed stream, and this lane asserts the accounting moved")
	}
	h.expectsReanchorDiscards("a corrupted timestamp the plan corroborates is re-anchored on, and the units no Interval " +
		"can place are discarded: 3 units in the run that first counted it (#645)")
	h.expectsWarning("a datagram on this input is not a transport stream",
		"the plan's sync-loss phases send bytes that are not transport packets")
	h.expectsWarning("a transport packet on this input could not be demuxed",
		"the plan's PSI and PES corruption phases send packets the demux cannot read")
	// The pts phase is the one whose damage passes the demuxer, and these two
	// lines are where it lands: a timestamp stepped back a few seconds inside an
	// intact header is a unit for a position the channel has already closed,
	// refused by the packager where it arrives and by the store where it would
	// have rewritten completed bytes (A7). Both are the fault being absorbed
	// (ING-12), and the lane asserts the counter beside them moved.
	h.expectsWarning("packager: refusing a unit for a position already settled",
		"the plan's pts phase steps a PTS back onto a position the packager has already closed")
	h.expectsWarning("the archive refused this track's segment",
		"the plan's pts phase steps a PTS back onto a position the store has already completed, and the refusal is segments_refused_total's own log line")
	waitForLive(t, h, "v1080", "a-main")
	key := `fluxpackr_channel_restarts_total{channel="ladder"}`
	before, _, _, _ := h.metric(key)
	h.stopFeed()
	planBody, err := os.ReadFile(filepath.Join("..", "..", "hack", "tsfeed", "corruption-plan.txt"))
	if err != nil {
		t.Fatal(err)
	}
	var plans []string
	for _, line := range strings.Split(string(planBody), "\n") {
		if line != "" && !strings.HasPrefix(line, "#") {
			plans = append(plans, line)
		}
	}
	if len(plans) != 1 {
		t.Fatalf("corruption plan contains %d executable lines, want exactly one", len(plans))
	}
	plan := plans[0]
	duration := os.Getenv("LIVE_CORRUPTION_SECONDS")
	if duration == "" {
		duration = "48"
	}
	durationSeconds, err := strconv.ParseFloat(duration, 64)
	if err != nil || durationSeconds <= 0 {
		t.Fatalf("LIVE_CORRUPTION_SECONDS must be a positive number, got %q", duration)
	}
	planDeadline := time.Duration(durationSeconds*float64(time.Second)) + 30*time.Second
	h.feed = startProcess(t, "tsfeed corruption", "python3", filepath.Join("..", "..", "hack", "tsfeed", "tsfeed.py"),
		"--file", filepath.Join("..", "channel", "testdata", "capture.ts"), "--host", "127.0.0.1", "--port", fmt.Sprint(h.ports.Hi), "--plan", plan, "--duration", duration, "--seed", "20260820", "--loop")
	waitForLive(t, h, "v1080", "a-main")
	baselineBody, _ := h.metrics()
	baseline := ParseMetrics(baselineBody)
	producedKey := `fluxpackr_segments_produced_total{channel="ladder",track="v1080"}`
	freshnessKey := `fluxpackr_segment_freshness_seconds{channel="ladder",track="v1080"}`
	missingKey := `fluxpackr_track_missing{channel="ladder",track="v1080"}`
	liveKey := `fluxpackr_channel_state{channel="ladder",state="LIVE"}`
	type phaseObservation struct {
		At           time.Time `json:"at"`
		Produced     float64   `json:"produced"`
		Freshness    float64   `json:"freshness"`
		Missing      float64   `json:"trackMissing"`
		Live         float64   `json:"live"`
		FeederActive bool      `json:"feederActive"`
		Metrics      string    `json:"metrics"`
	}
	var phaseEntry, recovery phaseObservation
	h.WaitFor(planDeadline, "final-clean phase recovers production, freshness, and track state before feeder exit", func() (bool, string, error) {
		feedLog := processText(h.feed)
		if strings.Count(feedLog, "-> clean") < 2 {
			return false, feedLog, nil
		}
		if h.feed.hasExited() {
			return false, "feeder exited before final-clean recovery was observed\n" + feedLog, nil
		}
		body, err := h.metrics()
		values := ParseMetrics(body)
		produced, producedOK := values[producedKey]
		freshness, freshnessOK := values[freshnessKey]
		missing, missingOK := values[missingKey]
		live, liveOK := values[liveKey]
		observed := phaseObservation{At: time.Now().UTC(), Produced: produced, Freshness: freshness, Missing: missing, Live: live, FeederActive: !h.feed.hasExited(), Metrics: string(body)}
		if phaseEntry.Metrics == "" {
			if !producedOK || !observed.FeederActive {
				return false, string(body), err
			}
			phaseEntry = observed
			return false, fmt.Sprintf("captured final-clean entry production=%.0f\n%s", produced, body), err
		}
		recovered := phaseEntry.FeederActive && observed.FeederActive && producedOK && produced > phaseEntry.Produced && freshnessOK && freshness < 4 && missingOK && missing == 0 && liveOK && live == 1
		if recovered {
			recovery = observed
		}
		return recovered, fmt.Sprintf("final-clean produced=%.0f->%.0f freshness=%v missing=%v live=%v feederExited=%t\n%s", phaseEntry.Produced, produced, freshness, missing, live, h.feed.hasExited(), body), err
	})
	if !phaseEntry.FeederActive || !recovery.FeederActive {
		t.Fatalf("final-clean evidence must retain an active feeder: entry=%+v recovery=%+v", phaseEntry, recovery)
	}
	h.WaitFor(planDeadline, "committed corruption plan completion", func() (bool, string, error) {
		return h.feed.hasExited(), processText(h.feed), nil
	})
	feedLog := processText(h.feed)
	exitErr := h.feed.exitStatus()
	if exitErr != nil {
		dir := h.persistReport("corruption-feeder-exit", map[string]any{"plan": plan, "finalCleanPhaseEntry": phaseEntry, "finalCleanRecovery": recovery, "feedLog": feedLog, "exitError": exitErr.Error()})
		t.Fatalf("tsfeed exited unsuccessfully: %v; evidence in %s", exitErr, dir)
	}
	for _, phase := range strings.Split(plan, ",") {
		mode := strings.SplitN(phase, ":", 2)[0]
		if !strings.Contains(feedLog, "-> "+mode) {
			t.Fatalf("tsfeed did not report committed phase %s\n%s", mode, feedLog)
		}
	}
	if !strings.Contains(feedLog, "done:") || !strings.Contains(feedLog, "-> clean") {
		t.Fatalf("tsfeed did not complete through final clean phase\n%s", feedLog)
	}
	after, ok, metrics, err := h.metric(key)
	values := ParseMetrics([]byte(metrics))
	// Each family the plan reaches deterministically, on its own, rather than
	// "any of the three". Every wire-shaped phase lands on the ingest-demux
	// edge. The pts phase — a timestamp damaged inside an intact PES header, the
	// one damage that passes the demuxer — is refused by the timing stage's
	// plausibility clamp when it steps far (pts_implausible_total, 14 units per
	// run on 2026-09-21, the same 14 in seven runs) and by the packager's
	// settled-position guard when it steps back a few seconds. That guard is a
	// WARN line, declared above, and no counter — by design: the same guard
	// refuses a retired encoder's trailing audio at a resolution change (#186),
	// and a counter there would ticket A7 on healthy operation.
	// segments_refused_total, the *store* refusing a span, is therefore reached
	// by this plan only when the deadline backstop's re-arm admits a
	// stepped-back unit for a position the store already completed: three runs
	// in seven. It stays declared, so the sweep permits it, and it is not required,
	// so the lane does not flake on a race. Under the eight wire-shaped phases
	// alone, drops moved by 1759 and neither downstream counter ever appeared,
	// and this check — then reading "any" — was green (#223).
	required := []string{"fluxpackr_dropped_units_total", "fluxpackr_pts_implausible_total"}
	var unmoved []string
	for _, family := range required {
		moved := false
		for metric, value := range values {
			if strings.HasPrefix(metric, family+"{") && value > baseline[metric] {
				moved = true
			}
		}
		if !moved {
			unmoved = append(unmoved, family)
		}
	}
	changed := len(unmoved) == 0
	if err != nil || !ok || after != before || !changed || h.node.hasExited() || strings.Contains(strings.ToLower(processText(h.node)), "panic") {
		dir := h.persistReport("corruption-mismatch", map[string]any{"before": before, "after": after, "baselineMetrics": string(baselineBody), "finalCleanPhaseEntry": phaseEntry, "finalCleanRecovery": recovery, "metrics": metrics, "plan": plan, "feedLog": feedLog, "exitError": fmt.Sprint(exitErr), "unmoved": unmoved})
		t.Fatalf("corruption contract: restart %.0f->%.0f present=%t accountingChanged=%t (unmoved: %v) nodeExited=%t err=%v; evidence in %s", before, after, ok, changed, unmoved, h.node.hasExited(), err, dir)
	}
	dir := h.persistReport("corruption-success", map[string]any{"before": before, "after": after, "baselineMetrics": string(baselineBody), "finalCleanPhaseEntry": phaseEntry, "finalCleanRecovery": recovery, "metrics": metrics, "plan": plan, "feedLog": feedLog, "exitError": fmt.Sprint(exitErr)})
	t.Logf("final-clean production advanced %.0f -> %.0f while feeder remained active; evidence in %s", phaseEntry.Produced, recovery.Produced, dir)
	h.Close()
}
