package main

import (
	"fmt"
	"testing"

	"github.com/Eyevinn/open-origin/internal/config"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// periodPolicyNode is two channels, "news" writing periodPolicy and "sport"
// on the default, so a lookup that read another channel's entry, or none,
// answers the wrong one.
const periodPolicyNode = `
channels: news: periodPolicy: %q
channels: sport: {}
`

// TestEachChannelReadsItsOwnPeriodPolicyFromTheLiveSnapshot is serve's half of
// dev-1063's live field (dev-1113): the lookup channel.Options.PeriodPolicy is given
// answers each channel with its own entry, and after a reload with the edited
// one, which is what the writer records on the next Interval it opens
// (internal/channel's TestAPeriodPolicyEditAppliesFromTheNextInterval reads
// that Interval back off the MPD).
func TestEachChannelReadsItsOwnPeriodPolicyFromTheLiveSnapshot(t *testing.T) {
	load := func(policy string) *config.Config {
		t.Helper()
		cfg, err := config.Load(config.FromBytes("config.cue", fmt.Appendf(nil, periodPolicyNode, policy)))
		if err != nil {
			t.Fatalf("loading the document: %v", err)
		}
		return cfg
	}
	configs := config.NewStore(load(api.PeriodPerInterval))
	policy := channelPeriodPolicy(configs)

	for _, want := range []struct {
		channel api.ChannelID
		policy  string
	}{
		{"news", api.PeriodPerInterval},
		{"sport", api.PeriodPerConfiguration},
	} {
		if got := policy(want.channel); got != want.policy {
			t.Errorf("channel %s's periodPolicy = %q, want its own %q", want.channel, got, want.policy)
		}
	}

	configs.Swap(load(api.PeriodPerConfiguration))
	if got := policy("news"); got != api.PeriodPerConfiguration {
		t.Errorf("after the reload, channel news's periodPolicy = %q, want the edited %q",
			got, api.PeriodPerConfiguration)
	}
}
