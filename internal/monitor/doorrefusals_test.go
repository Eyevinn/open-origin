package monitor

import (
	"strings"
	"testing"

	"github.com/Eyevinn/open-origin/internal/timing"
)

// open_origin_ingest_refusals_total is the one refusal counter the three
// contribution doors share (ING-12, m3-contribution AD-9), and these are the
// three facts about it that a later transport must not quietly change: it is
// absent until something is refused, it is node-level rather than per-channel,
// and its two labels are the closed vocabularies and not anything the peer
// chose (MON-12).
//
// These tests go straight to Health's method rather than through Channel(id),
// for janitor_test.go's reason: *Health satisfies ingest.DoorReporter directly,
// which is how cmd/open-origin hands it to the door limiter.

// TestADoorThatHasRefusedNothingExportsNoRefusalSeries: absent beats zero here,
// and the reason is the label set rather than the usual one. The reason
// vocabulary is the union of every transport's, so a node with one SRT door
// that exports a zero for every cell would export a wall of zeroes about
// transports it does not even have a listener for.
func TestADoorThatHasRefusedNothingExportsNoRefusalSeries(t *testing.T) {
	health := NewHealth(timing.NewScriptedClock(healthEpoch))
	health.Channel("ch-a")

	if exported := scrape(t, health); strings.Contains(exported, "open_origin_ingest_refusals_total") {
		t.Errorf("a node that has refused nothing exports a refusal series:\n%s", exported)
	}
}

// TestEachDoorRefusalIsCountedUnderItsTransportAndReason is the series' whole
// contract: one counter, two labels, one cell per pair.
func TestEachDoorRefusalIsCountedUnderItsTransportAndReason(t *testing.T) {
	health := NewHealth(timing.NewScriptedClock(healthEpoch))

	health.DoorRefused("srt", "connections")
	health.DoorRefused("srt", "connections")
	health.DoorRefused("srt", "streamid")
	health.DoorRefused("ertmp", "attempts")

	exported := scrape(t, health)
	for _, want := range []string{
		`open_origin_ingest_refusals_total{reason="connections",transport="srt"} 2`,
		`open_origin_ingest_refusals_total{reason="streamid",transport="srt"} 1`,
		`open_origin_ingest_refusals_total{reason="attempts",transport="ertmp"} 1`,
	} {
		if !strings.Contains(exported, want) {
			t.Errorf("missing %s\n%s", want, exported)
		}
	}
}

// TestADoorRefusalIsCountedWithNoChannelOnTheNode is the node-level half, and
// it is the one that would regress silently if the counter were ever moved onto
// the per-channel Reporter: channelReporter.edit is a no-op for a channel this
// store has never heard of, so a refusal routed through a channel handle would
// be discarded on exactly the connection that matters most — one that named no
// channel, or named one that is not running.
func TestADoorRefusalIsCountedWithNoChannelOnTheNode(t *testing.T) {
	health := NewHealth(timing.NewScriptedClock(healthEpoch))

	health.DoorRefused("srt", "channel")

	exported := scrape(t, health)
	want := `open_origin_ingest_refusals_total{reason="channel",transport="srt"} 1`
	if !strings.Contains(exported, want) {
		t.Errorf("a refusal on a node with no channels at all was not counted; want %s\n%s", want, exported)
	}
	if strings.Contains(exported, `open_origin_ingest_refusals_total{channel=`) {
		t.Errorf("the refusal series carries a channel label; it is a node fact:\n%s", exported)
	}
}

// TestTheRefusalHelpTextNamesTheLimitersThreeReasonsAndSaysTheSetIsClosed
// pins the help text, because the text is the contract between three parallel
// tasks: each adds reasons of its own in its own file and none of them edits
// this description, so the description has to say that the set is closed and
// declared elsewhere rather than enumerate it.
func TestTheRefusalHelpTextNamesTheLimitersThreeReasonsAndSaysTheSetIsClosed(t *testing.T) {
	health := NewHealth(timing.NewScriptedClock(healthEpoch))
	health.DoorRefused("srt", "connections")

	exported := scrape(t, health)
	help := ""
	for _, line := range strings.Split(exported, "\n") {
		if strings.HasPrefix(line, "# HELP open_origin_ingest_refusals_total") {
			help = line
		}
	}
	if help == "" {
		t.Fatalf("no HELP line for the refusal series:\n%s", exported)
	}
	for _, want := range []string{
		"connections", "attempts", "bytes",
		"closed set internal/ingest declares",
	} {
		if !strings.Contains(help, want) {
			t.Errorf("the help text does not mention %q:\n%s", want, help)
		}
	}
}
