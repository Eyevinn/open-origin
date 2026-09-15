package hub

import (
	"context"
	"errors"
	"slices"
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

func TestAdmitChecksRoleThenCapacityThenBudget(t *testing.T) {
	cases := []struct {
		name      string
		admission Admission
		running   int
		used      int
		weight    int
		want      error
	}{
		{
			name:      "a packager node with room admits",
			admission: Admission{Role: RolePackager, MaxChannels: 2, MaxUnits: 100},
			running:   1,
			used:      14,
			weight:    14,
		},
		{
			name:      "all-in-one runs channels too",
			admission: Admission{Role: RoleAllInOne, MaxChannels: 1, MaxUnits: 100},
			weight:    14,
		},
		{
			name:      "a view node runs none",
			admission: Admission{Role: RoleView, MaxChannels: 100, MaxUnits: 1000},
			want:      ErrRoleDoesNotRunChannels,
		},
		{
			name:      "a worker node runs none",
			admission: Admission{Role: RoleWorker, MaxChannels: 100, MaxUnits: 1000},
			want:      ErrRoleDoesNotRunChannels,
		},
		{
			name:      "full",
			admission: Admission{Role: RolePackager, MaxChannels: 4, MaxUnits: 1000},
			running:   4,
			weight:    14,
			want:      ErrAtCapacity,
		},
		{
			// The role is checked first on purpose: a view node that also
			// happened to be at capacity should say what it is, not what it is
			// full of.
			name:      "the role is answered before the capacity",
			admission: Admission{Role: RoleView, MaxChannels: 1, MaxUnits: 1000},
			running:   9,
			want:      ErrRoleDoesNotRunChannels,
		},
		{
			// The node has a slot free and cannot afford what would go in it,
			// which is the whole reason the second gate exists: a heavy channel
			// on a node sized by count alone is admitted and then degrades.
			name:      "a slot free and no units to fill it with",
			admission: Admission{Role: RolePackager, MaxChannels: 50, MaxUnits: 100},
			running:   7,
			used:      95,
			weight:    6,
			want:      ErrOverBudget,
		},
		{
			// Exactly filling the budget is admitted: the gate is on what would
			// be over, not on what would be at.
			name:      "a channel that exactly fills the budget fits",
			admission: Admission{Role: RolePackager, MaxChannels: 50, MaxUnits: 100},
			running:   7,
			used:      94,
			weight:    6,
		},
		{
			// The count is answered before the budget for the same reason the
			// role is answered before the count: the operator configured
			// maxChannels, and a node that is both should say so. Every
			// at_capacity assertion written before the cost model existed
			// depends on this.
			name:      "at capacity and over budget answers at_capacity",
			admission: Admission{Role: RolePackager, MaxChannels: 2, MaxUnits: 10},
			running:   2,
			used:      10,
			weight:    14,
			want:      ErrAtCapacity,
		},
		{
			// An empty node whose budget is smaller than one channel refuses
			// honestly rather than admitting the first of something it cannot
			// afford.
			name:      "an empty node too small for one channel refuses it",
			admission: Admission{Role: RolePackager, MaxChannels: 50, MaxUnits: 3},
			weight:    4,
			want:      ErrOverBudget,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := c.admission.Admit(c.running, c.used, c.weight)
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
	err := Admission{Role: RolePackager, MaxChannels: 3, MaxUnits: 100}.Admit(3, 0, 14)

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

// TestAnOverBudgetRejectionCarriesTheThreeNumbers: the sentence is what an
// operator reads in a log line, and the Budget is the same refusal in the shape
// a renderer and a dashboard can use. Rejection.Detail is a dead end for
// everything but the log — NewRejectedChannel keeps only the token — so a
// structured field is the carrier and not a duplicate of one.
func TestAnOverBudgetRejectionCarriesTheThreeNumbers(t *testing.T) {
	err := Admission{Role: RolePackager, MaxChannels: 50, MaxUnits: 100}.Admit(3, 95, 6)

	var rejection *Rejection
	if !errors.As(err, &rejection) {
		t.Fatalf("Admit returned %T, want a *Rejection", err)
	}
	if rejection.Reason != ReasonOverBudget {
		t.Fatalf("reason = %q, want %q", rejection.Reason, ReasonOverBudget)
	}
	if rejection.Budget == nil {
		t.Fatal("an over_budget rejection carries no Budget; the numbers reach nothing but the log")
	}
	if want := (Budget{Weight: 6, Used: 95, Budget: 100}); *rejection.Budget != want {
		t.Errorf("budget = %+v, want %+v", *rejection.Budget, want)
	}
	for _, number := range []string{"6", "95", "100"} {
		if !strings.Contains(rejection.Detail, number) {
			t.Errorf("detail = %q, want it to name %s", rejection.Detail, number)
		}
	}
}

// TestOnlyAnOverBudgetRejectionCarriesNumbers: the other two refusals have no
// units arithmetic behind them, and a Budget on one of them would render an
// object of zeroes into /api/streams that no gate ever computed.
func TestOnlyAnOverBudgetRejectionCarriesNumbers(t *testing.T) {
	for _, c := range []struct {
		name      string
		admission Admission
	}{
		{"role", Admission{Role: RoleView, MaxChannels: 1, MaxUnits: 100}},
		{"capacity", Admission{Role: RolePackager, MaxChannels: 1, MaxUnits: 100}},
	} {
		t.Run(c.name, func(t *testing.T) {
			var rejection *Rejection
			if !errors.As(c.admission.Admit(1, 0, 14), &rejection) {
				t.Fatal("Admit admitted; this case is meant to refuse")
			}
			if rejection.Budget != nil {
				t.Errorf("%s carries %+v, want no budget", rejection.Reason, *rejection.Budget)
			}
		})
	}
}

// TestErrorsIsHoldsForAnOverBudgetRejectionCarryingNumbers is the Is-on-reason
// contract, asserted for the new token: a caller matches the sentinel and gets
// the rejection that carries the numbers.
func TestErrorsIsHoldsForAnOverBudgetRejectionCarryingNumbers(t *testing.T) {
	err := Admission{Role: RolePackager, MaxChannels: 50, MaxUnits: 10}.Admit(1, 8, 4)

	if !errors.Is(err, ErrOverBudget) {
		t.Errorf("errors.Is(%v, ErrOverBudget) is false", err)
	}
	if errors.Is(err, ErrAtCapacity) {
		t.Error("an over_budget rejection matches ErrAtCapacity; the two tokens are not distinguishable")
	}
}

// TestEveryRoleTheSchemaPermitsIsKnownHere closes the drift between the schema's
// role list and the behavior this package attaches to it. A role added to the
// CUE enum and not here would run no channels and give no usable reason, which
// is the quiet failure ADR-0013's split exists to avoid.
func TestEveryRoleTheSchemaPermitsIsKnownHere(t *testing.T) {
	known := []NodeRole{RoleAllInOne, RolePackager, RoleView, RoleWorker}
	runsChannels := 0
	for _, name := range config.NodeRoles() {
		role := NodeRole(name)
		if !slices.Contains(known, role) {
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
