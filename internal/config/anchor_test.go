package config

import (
	"strings"
	"testing"
)

// The anchor vocabulary is two words now (ING-14, m3-contribution AD-6). What
// these tests hold is the pair of rules that go with the second one: a channel
// asking for it must have written its format down, and a channel asking for a
// third word is told both of the two it may have, in the schema's order.

// inheritedChannel is a contribution channel on the deterministic anchor, with
// the whole of its media format declared.
const inheritedChannel = `
listeners: cmafIngest: {host: "127.0.0.1", port: 9000}
channels: news: {
	anchorSource: "cmaf-ingest-tfdt"
	frameRate:    "25"
	inputs: contribution: {
		address: {transport: "cmaf-ingest", path: "/live/news"}
		tracks: [
			{name: "v720", kind: "video", bandwidth: 3_000_000, resolution: "1280x720"},
			{name: "a-main", kind: "audio", bandwidth: 128_000, channels: 2},
		]
	}
}
`

func TestAChannelMayDeclareTheInheritedAnchorWhenItDeclaresItsFormat(t *testing.T) {
	cfg, err := Load(FromBytes("config.cue", []byte(inheritedChannel)))
	if err != nil {
		t.Fatalf("a cmaf-ingest-tfdt channel that declared its format: %v", err)
	}
	channel := cfg.Channels["news"]
	if channel.AnchorSource != AnchorCMAFIngestTfdt {
		t.Errorf("the channel loaded with anchorSource %q, want %q",
			channel.AnchorSource, AnchorCMAFIngestTfdt)
	}
	if !channel.DeclaresFormat() {
		t.Error("the channel does not declare its format, so the rule below is not the one under test")
	}
}

// TestTheRefusalOffersEverySupportedAnchorSourceInTheSchemasOrder: an operator
// who asked for a source this build does not implement is told which ones it
// does, and the set is not a list this message keeps its own copy of.
func TestTheRefusalOffersEverySupportedAnchorSourceInTheSchemasOrder(t *testing.T) {
	_, err := Load(FromBytes("config.cue", []byte(`channels: news: anchorSource: "temi"`)))
	if err == nil {
		t.Fatal("a channel asking for temi loaded")
	}
	want := strings.Join(SupportedAnchorSources, ", ")
	if !strings.Contains(err.Error(), want) {
		t.Errorf("the refusal %q does not offer %q", err, want)
	}
	if len(SupportedAnchorSources) != 3 || SupportedAnchorSources[0] != AnchorArrivalTime ||
		SupportedAnchorSources[1] != AnchorCMAFIngestTfdt || SupportedAnchorSources[2] != AnchorHLSProgramDateTime {
		t.Errorf("the supported set is %v, want the schema's order: the default first",
			SupportedAnchorSources)
	}
}

// TestTheInheritedAnchorIsRefusedOnAChannelThatDeclaredHalfItsFormat: the
// all-or-nothing rule is the loader's and this refusal defers to it rather than
// restating it — a channel with a frame rate and a track missing its resolution
// hears the format rule, not the anchor rule, because that is the edit to make.
func TestTheInheritedAnchorIsRefusedOnAChannelThatDeclaredHalfItsFormat(t *testing.T) {
	half := strings.Replace(inheritedChannel, `, resolution: "1280x720"`, "", 1)

	_, err := Load(FromBytes("config.cue", []byte(half)))
	if err == nil {
		t.Fatal("a half-declared format loaded")
	}
	if !strings.Contains(err.Error(), "tracks[0].resolution") {
		t.Errorf("the refusal %q does not name the missing leaf", err)
	}
}
