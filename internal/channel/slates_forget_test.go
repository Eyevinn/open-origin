package channel

import (
	"testing"

	"github.com/Eyevinn/open-origin/internal/config"
)

// The slate generator table forgets a removed channel (#785, #747 item 3). The
// table kept one generator per channel ID and nothing deleted one, so a node grew
// by a generator per removed channel; hub.Options.Forget now drops it, and the
// other channels' generators stay the objects they were.

// TestARemovedChannelsGeneratorLeavesTheTable is #785 (#747 item 3): the table
// kept one generator per channel ID and nothing deleted one, so an event-style
// node grew by a generator per removed channel until it restarted. A reapply's
// removal or rejection forgets it (hub.Options.Forget), and the other channels'
// entries stay the objects they were.
func TestARemovedChannelsGeneratorLeavesTheTable(t *testing.T) {
	t.Parallel()
	cfg := config.ChannelConfig{}
	cfg.Filler.Appearance = config.FillerAppearance{Pattern: "bars"}

	slates := NewSlates(nil)
	removed := slates.For("c1", cfg)
	kept := slates.For("c2", cfg)

	slates.Forget("c1")

	slates.mu.Lock()
	_, held := slates.built["c1"]
	entries := len(slates.built)
	slates.mu.Unlock()
	if held || entries != 1 {
		t.Errorf("after c1 was forgotten the table holds c1: %v, %d entries; want only c2's", held, entries)
	}
	if again := slates.For("c2", cfg); again != kept {
		t.Error("forgetting c1 rebuilt c2's generator")
	}
	if back := slates.For("c1", cfg); back == removed {
		t.Error("c1, added back after it was forgotten, got the generator the table should have dropped")
	}
}
