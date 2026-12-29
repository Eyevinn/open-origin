package hub

import (
	"io"
	"log/slog"
	"testing"

	"github.com/Eyevinn/open-origin/internal/config"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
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
func testSink(_ api.ChannelID) *CountingSink { return NewCountingSink(nil) }

// TestAHubWithNoTopologyRefusesToBeBuilt: Options.Stages used to default to the
// null topology, which is the most expensive default there is — a channel wired
// that way reports liveness, publishes a lifecycle, and serves no media, so every
// signal the node exports reads healthy. Now that internal/channel builds a real
// chain there is nothing sensible to default to, and a nil Stages can only be a
// wiring mistake at the one call site that composes the node.
func TestAHubWithNoTopologyRefusesToBeBuilt(t *testing.T) {
	defer func() {
		if recovered := recover(); recovered == nil {
			t.Error("a hub with no Stages was built; a channel it started would look alive and carry nothing")
		}
	}()

	New(Options{
		Config: mustLoad(t, `channels: "ch-a": heartbeatInterval: "1h"`),
		Clock:  scriptedClock(),
		Logger: discardLogger(),
	})
}

// TestEveryInstalledChannelPublishesItsInputDescriptions is the plumbing dev-166
// needed: a description of each declared input, from the package that builds the
// stages, onto the state /api/streams renders.
//
// The rejected channel is the half that would be easy to lose. It is described
// on the way in and keeps the description after the gate refuses it, because
// "which routing key was that channel declared on" is asked most often about a
// channel that never started — and because the description is a fact about the
// document rather than about a pipeline.
func TestEveryInstalledChannelPublishesItsInputDescriptions(t *testing.T) {
	description := InputDescription{Name: "main", SourceInfo: api.SourceInfo{
		Transport: "cmaf-ingest", Endpoint: "cmaf-ingest:///live", TimelineInherited: true}}

	var asked int
	channels := New(Options{
		Stages: NullStages,
		Config: mustLoad(t, `
node: maxChannels: 2
channels: {"ch-a": {}, "ch-b": {}, "ch-c": {}}
`),
		// The hub cannot name a transport, so the describer is handed in beside
		// the stages exactly as the composition root hands internal/channel's.
		Describe: func(config.ChannelConfig) []InputDescription {
			asked++
			return []InputDescription{description}
		},
		Clock:  scriptedClock(),
		Logger: discardLogger(),
	})
	startAndStop(t, channels)

	states := channels.Snapshot()
	if len(states) != 3 {
		t.Fatalf("the snapshot has %d channels, want 3", len(states))
	}
	// Once per installed channel, admitted or not — and never per state read,
	// which would build a source per scrape of /api/streams.
	if asked != 3 {
		t.Errorf("the describer was asked %d times for 3 installed channels", asked)
	}

	refused := false
	for _, state := range states {
		if len(state.Inputs) != 1 {
			t.Errorf("%s (%s) publishes %d input descriptions, want 1",
				state.ID, state.Lifecycle, len(state.Inputs))
			continue
		}
		input := state.Inputs[0]
		if input.Name != description.Name || input.Transport != description.Transport ||
			input.Endpoint != description.Endpoint ||
			input.TimelineInherited != description.TimelineInherited {
			t.Errorf("%s publishes %+v, want %+v", state.ID, input, description)
		}
		refused = refused || state.Lifecycle == LifecycleRejected
	}
	// The third channel is over maxChannels, and it is the one that matters
	// here: without it this test would say nothing a running channel does not.
	if !refused {
		t.Fatal("no channel was refused; this test needs the third one over maxChannels")
	}
}

// TestAHubWiredWithoutADescriberStillSupervises: the describer is optional, and
// the failure of a missing one is a body that says less rather than a node that
// does not run. It is the opposite posture to Stages above, and deliberately:
// a missing topology is a channel that looks alive and serves nothing, while a
// missing description is a rendering.
func TestAHubWiredWithoutADescriberStillSupervises(t *testing.T) {
	channels, _ := runningHub(t, `channels: "ch-a": {}`)

	states := channels.Snapshot()
	if len(states) != 1 || states[0].Lifecycle != LifecycleRunning {
		t.Fatalf("the channel is %+v, want one running channel", states)
	}
	if states[0].Inputs != nil {
		t.Errorf("a hub with no describer published %+v", states[0].Inputs)
	}
}
