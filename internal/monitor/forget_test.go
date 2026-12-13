package monitor

import (
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/config"
	"github.com/Eyevinn/open-origin/internal/hub"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// The store forgets at the source (#572): a channel that opens a Configuration
// keeps only the tracks and inputs it declares, and a channel the hub removed is
// forgotten whole. Readiness, /api/streams and the scrape all read this store,
// so each test below reads one of them rather than the maps.

// TestARemovedRenditionDoesNotHoldReadinessDown is the self-review's D4
// measurement: a restart drops v1080 from ch-a's ladder, and the channel that
// then produces every track it declares has to be ready within one bound.
func TestARemovedRenditionDoesNotHoldReadinessDown(t *testing.T) {
	cfg, err := config.Load(config.FromBytes("config.cue", []byte("\n")))
	if err != nil {
		t.Fatal(err)
	}
	bound := cfg.Readiness.FreshnessBound.Duration()

	clock := timing.NewScriptedClock(healthEpoch)
	health := NewHealth(clock)

	first := health.Open("ch-a", []api.TrackID{"v720", "v1080"}, []string{"hi", "mid"}, false)
	first.State(ChannelLive)
	first.SegmentProduced("v720", 1, clock.Now())
	first.SegmentProduced("v1080", 1, clock.Now())
	first.DTSRecurred("mid", "v1080")
	first.GOPOffGrid("v1080") // the refusal that failed it, until the Configuration drops v1080 (#1640)
	// The restart's closeGeneration, then the Configuration without v1080.
	first.State(ChannelStopped)
	second := health.Open("ch-a", []api.TrackID{"v720"}, []string{"mid"}, false)
	second.State(ChannelLive)

	states := []hub.State{{ID: "ch-a", Lifecycle: hub.LifecycleRunning}}
	for i := range 3 * int(bound/time.Second) {
		clock.Advance(time.Second)
		second.SegmentProduced("v720", int64(i+2), clock.Now())
	}
	if got := notReady(cfg.Readiness, states, health.Content()); got != "" {
		t.Errorf("%s past the restart, a channel producing every track it declares is not ready: %s",
			3*bound, got)
	}
	if _, kept := health.Content()["ch-a"].Freshness["v1080"]; kept {
		t.Error("the dropped rendition still has a freshness reading")
	}
	if exported := scrape(t, health); strings.Contains(exported, `track="v1080"`) {
		t.Errorf("the dropped rendition is still exported on the kept input:\n%s", exported)
	}
}

// TestASupervisedRebuildKeepsEveryRemainingSeries is the constraint the fix is
// under: a rebuild of the same Configuration opens the same track and input
// set, and Channel's promise — series continue rather than reset — still holds
// for every series but input_active. Which leg carries is cleared at the
// reopen and absent until the rebuilt stage's arbiter reports its legs, which
// a stage with no standby never does (#2471).
func TestASupervisedRebuildKeepsEveryRemainingSeries(t *testing.T) {
	clock := timing.NewScriptedClock(healthEpoch)
	health := NewHealth(clock)

	tracks, inputs := []api.TrackID{"v720"}, []string{"primary"}
	first := health.Open("ch-a", tracks, inputs, false)
	first.SegmentProduced("v720", 1, healthEpoch)
	first.SegmentProduced("v720", 2, healthEpoch)
	first.InputActive("primary", true)

	health.Open("ch-a", tracks, inputs, false)

	if got := gauge(t, health, "open_origin_segments_produced_total"); got != 2 {
		t.Errorf("segments_produced_total = %v after a rebuild of the same Configuration, want 2", got)
	}
	if exported := scrape(t, health); strings.Contains(exported, "open_origin_input_active{") {
		t.Errorf("input_active is exported after the reopen, before any arbiter reported a leg:\n%s", exported)
	}
}

// TestAForgottenChannelLeavesNoSeries is the second D4 measurement: a channel
// the hub removed exported every series, freshness climbing past A5's line, and
// nothing could remove them.
func TestAForgottenChannelLeavesNoSeries(t *testing.T) {
	clock := timing.NewScriptedClock(healthEpoch)
	health := NewHealth(clock)

	reporter := health.Open("gone", []api.TrackID{"v720"}, []string{"primary", "backup"}, false)
	reporter.SegmentProduced("v720", 1, healthEpoch)
	reporter.State(ChannelLive)
	reporter.InputActive("primary", true)
	reporter.InputActive("backup", false)
	reporter.State(ChannelStopped)

	health.Forget("gone")
	// A stage that outlived its stop writes through a handle onto nothing.
	reporter.SegmentProduced("v720", 2, healthEpoch)

	clock.Advance(2 * time.Minute)
	for line := range strings.SplitSeq(scrape(t, health), "\n") {
		if strings.Contains(line, `channel="gone"`) {
			t.Errorf("a forgotten channel is still exported: %s", line)
		}
	}
	if _, listed := health.Content()["gone"]; listed {
		t.Error("a forgotten channel still has a content reading")
	}
}

// TestAnInputRenamedAcrossARestartIsNotListedUnderItsOldName: the old name was
// listed in /api/streams as an undescribed input with a stale reading, and its
// input_active series stayed at its last value beside the new active leg.
func TestAnInputRenamedAcrossARestartIsNotListedUnderItsOldName(t *testing.T) {
	clock := timing.NewScriptedClock(healthEpoch)
	health := NewHealth(clock)

	first := health.Open("ch-a", []api.TrackID{"v720"}, []string{"primary"}, false)
	first.InputActive("primary", true)
	first.IngestRate("primary", 1e6, 100, healthEpoch)
	first.DTSRecurred("primary", "v720")

	second := health.Open("ch-a", []api.TrackID{"v720"}, []string{"main"}, false)
	second.InputActive("main", true)

	for line := range strings.SplitSeq(scrape(t, health), "\n") {
		if strings.Contains(line, `input="primary"`) {
			t.Errorf("the renamed input is still exported under its old name: %s", line)
		}
	}
	state := hub.State{ID: "ch-a", Inputs: []hub.InputDescription{{Name: "main"}}}
	for _, input := range renderInputs(state, health.Content()["ch-a"], rateStaleAfter(0)) {
		if input.Name == "primary" {
			t.Errorf("/api/streams lists the renamed input under its old name: %+v", input)
		}
	}
}
