package hub

import (
	"io"
	"log/slog"
	"testing"

	"github.com/Eyevinn/fluxpackr/internal/config"
	"github.com/Eyevinn/fluxpackr/internal/store"
	"github.com/Eyevinn/fluxpackr/internal/timeline"
	"github.com/Eyevinn/fluxpackr/internal/timing"
	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// mustLoad builds a configuration snapshot from a CUE fragment, through the same
// loader the process uses. Constructing a config.Config by hand would let a test
// describe a channel the schema would reject.
func mustLoad(t *testing.T, document string) *config.Config {
	t.Helper()

	cfg, err := config.Load(config.FromBytes("config.cue", []byte(document+"\n")))
	if err != nil {
		t.Fatalf("loading the fixture configuration:\n%v", err)
	}
	return cfg
}

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// scriptedClock is the clock every test in this package runs on. Production time
// never appears here: a supervision test that waited for a real second would be
// a test of the machine's load as much as of the policy.
func scriptedClock() *timing.ScriptedClock {
	return timing.NewScriptedClock(traceEpoch)
}

// testSink builds a sink over the real write chain — the M0 hot tier and an
// in-process timeline. Tests use it rather than a drain-only double because the
// chain is what the stage now is: a sink that skipped it would prove the
// pipeline's ownership rules against something the process does not run.
func testSink(id api.ChannelID) *ChannelSink {
	return NewSink(SinkOptions{
		Channel:  id,
		ConfigID: channelConfigID,
		Store:    store.NewMemory(store.Options{}),
		Timeline: timeline.New(),
		Clock:    scriptedClock(),
	})
}
