package hub

import (
	"io"
	"log/slog"
	"testing"

	"github.com/Eyevinn/fluxpackr/internal/config"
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

// testSink is the sink this package's tests run on: it consumes and counts, and
// nothing else. The write chain moved to internal/channel when the media stages
// became real, so what is left to prove here is the pipeline's ownership rules —
// who closes which channel, and that nothing outlives Run — which is exactly what
// a counting sink shows and a write chain would only obscure.
func testSink(_ api.ChannelID) *CountingSink { return NewCountingSink() }
