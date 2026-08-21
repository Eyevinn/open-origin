package hub

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/fluxpackr/internal/config"
	"github.com/Eyevinn/fluxpackr/internal/timing"
	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// TestAViewNodeAdmitsNoChannels is ADR-0013's role split as behavior rather than
// as a config field with no effect. A view node's channels: block is
// configuration for the fleet, not work for this node.
func TestAViewNodeAdmitsNoChannels(t *testing.T) {
	baseline := goroutineBaseline(t)

	channels, _ := runningHub(t, `
node: role: "view"
channels: {"ch-a": {}, "ch-b": {}}
`)

	for _, state := range channels.Snapshot() {
		if state.Lifecycle != LifecycleRejected {
			t.Errorf("channel %s is %s on a view node, want %s",
				state.ID, state.Lifecycle, LifecycleRejected)
		}
		if state.Reason != ReasonRoleDoesNotRunChannels {
			t.Errorf("channel %s was rejected for %q, want %q",
				state.ID, state.Reason, ReasonRoleDoesNotRunChannels)
		}
	}
	// The point of rejecting rather than ignoring: the channels are still
	// visible, with a reason, instead of silently absent.
	if got := len(channels.Snapshot()); got != 2 {
		t.Errorf("the snapshot has %d channels, want both configured ones", got)
	}
	// And nothing ran, so nothing is unwinding.
	assertNoGoroutineGrowth(t, baseline)
}

// TestTheExcessChannelsAreRejectedAtCapacity: an operator who configures more
// channels than the node is sized for gets an honest answer, not two hundred
// channels thrashing.
func TestTheExcessChannelsAreRejectedAtCapacity(t *testing.T) {
	channels, _ := runningHub(t, `
node: maxChannels: 2
channels: {"ch-a": {}, "ch-b": {}, "ch-c": {}}
`)

	want := map[api.ChannelID]Lifecycle{
		"ch-a": LifecycleRunning,
		"ch-b": LifecycleRunning,
		"ch-c": LifecycleRejected,
	}
	for _, state := range channels.Snapshot() {
		if state.Lifecycle != want[state.ID] {
			t.Errorf("channel %s is %s, want %s", state.ID, state.Lifecycle, want[state.ID])
		}
	}
	for _, state := range channels.Snapshot() {
		if state.ID == "ch-c" && state.Reason != ReasonAtCapacity {
			t.Errorf("ch-c was rejected for %q, want %q", state.Reason, ReasonAtCapacity)
		}
	}
}

// TestShardingIsAnAttachmentPointThatWorks: M0 owns every channel, so this is
// the only test that exercises the predicate. Its value is that M1+ finds a seam
// with a passing test behind it instead of having to cut one.
func TestShardingIsAnAttachmentPointThatWorks(t *testing.T) {
	channels := New(Options{
		Stages: NullStages,
		Config: mustLoad(t, `channels: {"ch-a": {}, "ch-b": {}}`),
		Clock:  scriptedClock(),
		Logger: discardLogger(),
		Owns:   func(id api.ChannelID) bool { return id == "ch-a" },
	})
	startAndStop(t, channels)

	for _, state := range channels.Snapshot() {
		switch state.ID {
		case "ch-a":
			if state.Lifecycle != LifecycleRunning {
				t.Errorf("the owned channel is %s, want %s", state.Lifecycle, LifecycleRunning)
			}
		case "ch-b":
			if state.Reason != ReasonNotThisShard {
				t.Errorf("the unowned channel was rejected for %q, want %q",
					state.Reason, ReasonNotThisShard)
			}
		}
	}
}

func TestAdmitChecksRoleThenShardThenCapacity(t *testing.T) {
	cases := []struct {
		name      string
		admission Admission
		running   int
		want      error
	}{
		{
			name:      "a packager node with room admits",
			admission: Admission{Role: RolePackager, Owns: OwnsEverything, MaxChannels: 2},
			running:   1,
		},
		{
			name:      "all-in-one runs channels too",
			admission: Admission{Role: RoleAllInOne, MaxChannels: 1},
		},
		{
			name:      "a view node runs none",
			admission: Admission{Role: RoleView, MaxChannels: 100},
			want:      ErrRoleDoesNotRunChannels,
		},
		{
			name:      "a worker node runs none",
			admission: Admission{Role: RoleWorker, MaxChannels: 100},
			want:      ErrRoleDoesNotRunChannels,
		},
		{
			name:      "another node's shard",
			admission: Admission{Role: RolePackager, Owns: func(api.ChannelID) bool { return false }, MaxChannels: 100},
			want:      ErrNotThisShard,
		},
		{
			name:      "full",
			admission: Admission{Role: RolePackager, MaxChannels: 4},
			running:   4,
			want:      ErrAtCapacity,
		},
		{
			// The role is checked first on purpose: a view node that also
			// happened to be at capacity should say what it is, not what it is
			// full of.
			name:      "the role is answered before the capacity",
			admission: Admission{Role: RoleView, MaxChannels: 1},
			running:   9,
			want:      ErrRoleDoesNotRunChannels,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := c.admission.Admit("ch-a", config.ChannelConfig{}, c.running)
			if c.want == nil {
				if err != nil {
					t.Fatalf("Admit = %v, want admitted", err)
				}
				return
			}
			if !errors.Is(err, c.want) {
				t.Fatalf("Admit = %v, want %v", err, c.want)
			}
		})
	}
}

// TestARejectionSaysWhatTheNumbersWere: the token is for machines, the detail is
// for the operator who has to decide whether to raise maxChannels or move a
// channel.
func TestARejectionSaysWhatTheNumbersWere(t *testing.T) {
	err := Admission{Role: RolePackager, MaxChannels: 3}.Admit("ch-a", config.ChannelConfig{}, 3)

	var rejection *Rejection
	if !errors.As(err, &rejection) {
		t.Fatalf("Admit returned %T, want a *Rejection", err)
	}
	if rejection.Reason != ReasonAtCapacity {
		t.Errorf("reason = %q, want %q", rejection.Reason, ReasonAtCapacity)
	}
	if !strings.Contains(rejection.Detail, "3") {
		t.Errorf("detail = %q, want it to name the limit", rejection.Detail)
	}
}

// TestEveryRoleTheSchemaPermitsIsKnownHere closes the drift between the schema's
// role list and the behavior this package attaches to it. A role added to the
// CUE enum and not here would run no channels and give no usable reason, which
// is the quiet failure ADR-0013's split exists to avoid.
func TestEveryRoleTheSchemaPermitsIsKnownHere(t *testing.T) {
	runsChannels := 0
	for _, name := range config.NodeRoles() {
		role := NodeRole(name)
		if !role.Known() {
			t.Errorf("the schema permits role %q and this package does not know it", name)
		}
		if role.RunsChannels() {
			runsChannels++
		}
	}
	if runsChannels == 0 {
		t.Error("no permitted role runs channels, so no configuration could ever start one")
	}
}

// --- fixtures -------------------------------------------------------------

// runningHub starts a hub over a configuration fragment and stops it when the
// test ends. It returns the hub and its clock, so a test can advance time
// without reconstructing the wiring.
func runningHub(t *testing.T, document string) (*Hub, *timing.ScriptedClock) {
	t.Helper()

	clock := scriptedClock()
	channels := New(Options{
		Stages: NullStages,
		Config: mustLoad(t, document),
		Clock:  clock,
		Logger: discardLogger(),
	})
	startAndStop(t, channels)
	return channels, clock
}

func startAndStop(t *testing.T, channels *Hub) {
	t.Helper()

	ctx, cancel := context.WithCancel(t.Context())
	channels.Start(ctx)
	t.Cleanup(func() {
		stop, release := context.WithTimeout(context.Background(), 5*time.Second)
		defer release()
		if err := channels.Stop(stop); err != nil {
			t.Errorf("Stop: %v", err)
		}
		cancel()
	})
}
