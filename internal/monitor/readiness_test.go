package monitor

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/config"
	"github.com/Eyevinn/open-origin/internal/hub"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// What /readyz means, under each of the three policies MON-14 leaves to the
// operator. Every channel below is scripted on the same clock the handler reads,
// so a track that last produced 42 seconds ago is 42 seconds stale in the answer
// and no test waits for anything.
//
// The case these tests exist for is the one the lifecycle axis could not see: a
// channel generating slate for a dead input is lifecycle running with segments
// landing on the grid on time, and a node of five such channels used to report
// itself ready while serving nothing but slate.

// onTime is one track that completed a segment well inside the built-in bound.
func onTime() map[api.TrackID]time.Duration {
	return map[api.TrackID]time.Duration{"v1080": time.Second}
}

// offGrid is one track that has not completed a segment for far longer than the
// built-in 10s bound — a channel wedged in whatever state it last published.
func offGrid() map[api.TrackID]time.Duration {
	return map[api.TrackID]time.Duration{"v1080": 42 * time.Second}
}

// onGrid is one scripted channel: what the supervisor says about it, what its
// presence tracking publishes, and how long ago each of its tracks last landed a
// segment. An empty state is a channel no stage has reported on at all.
type onGrid struct {
	id        api.ChannelID
	lifecycle hub.Lifecycle
	state     api.ChannelState
	ages      map[api.TrackID]time.Duration
}

// nodeUnder builds the control handler for one readiness policy over a scripted
// set of channels. The policy arrives through the real configuration loader
// rather than through a field, so a policy these tests can ask for is a policy an
// operator can write.
func nodeUnder(t *testing.T, policy string, channels ...onGrid) (http.Handler, dependencies) {
	t.Helper()

	states := make(scripted, 0, len(channels))
	for _, c := range channels {
		lifecycle := c.lifecycle
		if lifecycle == "" {
			lifecycle = hub.LifecycleRunning
		}
		states = append(states, hub.State{ID: c.id, Lifecycle: lifecycle, Since: stateEpoch})
	}

	handler, deps := control(t, func(sources ...config.Source) (*config.Config, error) {
		return config.Load(append(sources,
			config.FromBytes("config.cue", []byte("readiness: policy: \""+policy+"\"\n")))...)
	}, states)

	for _, c := range channels {
		if c.state != "" {
			producing(deps, c.id, c.state, c.ages)
		}
	}
	return handler, deps
}

func readyz(t *testing.T, handler http.Handler) (int, string) {
	t.Helper()
	response := do(t, handler, http.MethodGet, "/readyz", nil)
	return response.Code, response.Body.String()
}

// TestReadyzUnderEachPolicy is the whole of MON-14's decision table. The three
// policies are one per-channel predicate under three quantifiers, and the rows
// that matter are the ones where they disagree: a node half on slate is ready
// under node, not under strict, and ready again under freshness — because slate
// is bytes on the grid and that is the only question freshness asks.
func TestReadyzUnderEachPolicy(t *testing.T) {
	live := onGrid{id: "ch-a", state: ChannelLive, ages: onTime()}
	filler := onGrid{id: "ch-b", state: ChannelFiller, ages: onTime()}
	wedged := onGrid{id: "ch-c", state: ChannelLive, ages: offGrid()}

	cases := []struct {
		name      string
		channels  []onGrid
		node      int
		strict    int
		freshness int
	}{
		{
			name:     "every channel live and on the grid",
			channels: []onGrid{live, {id: "ch-b", state: ChannelLive, ages: onTime()}},
			node:     http.StatusOK, strict: http.StatusOK, freshness: http.StatusOK,
		},
		{
			// The node this task exists for. One live channel among slates is
			// worth traffic; a node whose channels are not interchangeable says
			// strict and gets the other answer.
			name:     "one live channel beside a slate",
			channels: []onGrid{live, filler},
			node:     http.StatusOK, strict: http.StatusServiceUnavailable, freshness: http.StatusOK,
		},
		{
			// The node that used to report 200 while serving nothing but slate
			// for dead inputs, and the reason readiness stopped reading the
			// lifecycle.
			name:     "every channel on slate",
			channels: []onGrid{{id: "ch-a", state: ChannelFiller, ages: onTime()}, filler},
			node:     http.StatusServiceUnavailable, strict: http.StatusServiceUnavailable,
			freshness: http.StatusOK,
		},
		{
			// LIVE and producing nothing is the state the presence tracker
			// cannot correct on its own — the bound is what catches it, and it
			// catches it under every policy including the one that ignores the
			// state.
			name:     "a channel wedged in live with nothing on the grid",
			channels: []onGrid{wedged},
			node:     http.StatusServiceUnavailable, strict: http.StatusServiceUnavailable,
			freshness: http.StatusServiceUnavailable,
		},
		{
			name:     "a live channel that has never produced a segment",
			channels: []onGrid{{id: "ch-a", state: ChannelLive}},
			node:     http.StatusServiceUnavailable, strict: http.StatusServiceUnavailable,
			freshness: http.StatusServiceUnavailable,
		},
		{
			// Nothing to serve is not readiness, whatever the policy.
			name:     "no channels at all",
			channels: nil,
			node:     http.StatusServiceUnavailable, strict: http.StatusServiceUnavailable,
			freshness: http.StatusServiceUnavailable,
		},
	}

	for _, c := range cases {
		for policy, want := range map[string]int{
			config.ReadinessPolicyNode:      c.node,
			config.ReadinessPolicyStrict:    c.strict,
			config.ReadinessPolicyFreshness: c.freshness,
		} {
			t.Run(c.name+"/"+policy, func(t *testing.T) {
				handler, _ := nodeUnder(t, policy, c.channels...)
				if got, body := readyz(t, handler); got != want {
					t.Errorf("/readyz = %d, want %d: %s", got, want, body)
				}
			})
		}
	}
}

// TestReadyzOnASingleChannelNodeFollowsThatChannel is the sizing argument A-1
// makes, asserted from both ends: the node policy is a quantifier and not an
// exemption, so on a node of one it is every bit as strict as strict — and it is
// the node of five where the two part company.
func TestReadyzOnASingleChannelNodeFollowsThatChannel(t *testing.T) {
	alone, _ := nodeUnder(t, config.ReadinessPolicyNode,
		onGrid{id: "ch-a", state: ChannelFiller, ages: onTime()})
	if got, body := readyz(t, alone); got != http.StatusServiceUnavailable {
		t.Errorf("/readyz on a single channel serving slate = %d, want %d: %s",
			got, http.StatusServiceUnavailable, body)
	}

	// One of five on slate is the case the literal per-channel reading was
	// rejected for: steering traffic off this node moves four healthy channels'
	// viewers onto a node that is no better.
	five := []onGrid{{id: "ch-a", state: ChannelFiller, ages: onTime()}}
	for _, id := range []api.ChannelID{"ch-b", "ch-c", "ch-d", "ch-e"} {
		five = append(five, onGrid{id: id, state: ChannelLive, ages: onTime()})
	}
	crowd, _ := nodeUnder(t, config.ReadinessPolicyNode, five...)
	if got, body := readyz(t, crowd); got != http.StatusOK {
		t.Errorf("/readyz with one of five on slate = %d, want %d: %s", got, http.StatusOK, body)
	}
}

// TestReadyzWhenEveryTrackIsDead is the case where the two axes disagree about
// how bad things are. A channel producing on no track reads DEGRADED rather than
// LIVE — reporter.go's deliberate widening — while its freshness climbs on every
// track at once. Readiness has to fail on either reading alone, so this asserts
// it fails under the freshness policy too, which never looks at the state.
func TestReadyzWhenEveryTrackIsDead(t *testing.T) {
	dead := onGrid{id: "ch-a", state: ChannelDegraded, ages: map[api.TrackID]time.Duration{
		"v1080": 30 * time.Second,
		"a-en":  30 * time.Second,
	}}

	for _, policy := range config.ReadinessPolicies() {
		t.Run(policy, func(t *testing.T) {
			handler, _ := nodeUnder(t, policy, dead)
			if got, body := readyz(t, handler); got != http.StatusServiceUnavailable {
				t.Errorf("/readyz with every track dead = %d, want %d: %s",
					got, http.StatusServiceUnavailable, body)
			}
		})
	}

	// And the half of it the state alone carries: a channel that has just gone
	// DEGRADED is still inside its bound for one segment or two, and readiness
	// must already be down. This is the assertion that fails if DEGRADED is ever
	// read as live.
	handler, _ := nodeUnder(t, config.ReadinessPolicyNode,
		onGrid{id: "ch-a", state: ChannelDegraded, ages: onTime()})
	if got, body := readyz(t, handler); got != http.StatusServiceUnavailable {
		t.Errorf("/readyz on a freshly degraded channel = %d, want %d: %s",
			got, http.StatusServiceUnavailable, body)
	}
}

// TestReadyzFollowsAChannelWithinOnePoll pins the transition in both directions
// on a scripted clock. The answer is computed from a snapshot at request time
// and nothing is cached, so the poll after the change carries it — there is no
// window in which a drained node still reports ready or a recovered one still
// reports 503.
func TestReadyzFollowsAChannelWithinOnePoll(t *testing.T) {
	handler, deps := nodeUnder(t, config.ReadinessPolicyNode,
		onGrid{id: "ch-a", state: ChannelLive, ages: onTime()})
	if got, body := readyz(t, handler); got != http.StatusOK {
		t.Fatalf("/readyz on a live channel = %d, want %d: %s", got, http.StatusOK, body)
	}

	// The input dies and the generator takes over: the state changes, and the
	// slate keeps segments landing on the grid, so freshness says nothing is
	// wrong. The very next poll is 503 all the same.
	deps.Health.Channel("ch-a").State(ChannelFiller)
	deps.Clock.Advance(time.Second)
	deps.Health.Channel("ch-a").SegmentProduced("v1080", 2, deps.Clock.Now())
	if got, body := readyz(t, handler); got != http.StatusServiceUnavailable {
		t.Errorf("/readyz one poll after the last channel entered FILLER = %d, want %d: %s",
			got, http.StatusServiceUnavailable, body)
	}

	// The input comes back. One poll later the node is ready again.
	deps.Clock.Advance(time.Second)
	deps.Health.Channel("ch-a").State(ChannelLive)
	deps.Health.Channel("ch-a").SegmentProduced("v1080", 3, deps.Clock.Now())
	if got, body := readyz(t, handler); got != http.StatusOK {
		t.Errorf("/readyz one poll after the channel returned to LIVE = %d, want %d: %s",
			got, http.StatusOK, body)
	}
}

// TestReadyzFailsOnTheBoundAsTheClockMoves is the same transition driven by time
// alone: nothing about the channel changes except that it stops producing, which
// is precisely the failure a state-only readiness could not see.
func TestReadyzFailsOnTheBoundAsTheClockMoves(t *testing.T) {
	handler, deps := nodeUnder(t, config.ReadinessPolicyNode,
		onGrid{id: "ch-a", state: ChannelLive, ages: map[api.TrackID]time.Duration{"v1080": 0}})

	bound := 10 * time.Second
	deps.Clock.Advance(bound)
	if got, body := readyz(t, handler); got != http.StatusOK {
		t.Errorf("/readyz at exactly the bound = %d, want %d — the bound is inclusive: %s",
			got, http.StatusOK, body)
	}

	deps.Clock.Advance(time.Millisecond)
	if got, body := readyz(t, handler); got != http.StatusServiceUnavailable {
		t.Errorf("/readyz one millisecond past the bound = %d, want %d: %s",
			got, http.StatusServiceUnavailable, body)
	}
}

// TestReadyzHoldsTheBoundTheDocumentDeclares is the transition above at an
// operator's bound rather than the built-in one (#287): under a loaded
// freshnessBound of 30s a channel twenty seconds off the grid is still ready,
// which the 10s default would already have answered 503.
func TestReadyzHoldsTheBoundTheDocumentDeclares(t *testing.T) {
	handler, deps := control(t, func(sources ...config.Source) (*config.Config, error) {
		return config.Load(append(sources,
			config.FromBytes("config.cue", []byte("readiness: freshnessBound: \"30s\"\n")))...)
	}, scripted{{ID: "ch-a", Lifecycle: hub.LifecycleRunning, Since: stateEpoch}})
	producing(deps, "ch-a", ChannelLive, map[api.TrackID]time.Duration{"v1080": 0})

	deps.Clock.Advance(20 * time.Second)
	if got, body := readyz(t, handler); got != http.StatusOK {
		t.Errorf("/readyz 20s after the last segment under a 30s bound = %d, want %d: %s",
			got, http.StatusOK, body)
	}

	deps.Clock.Advance(10*time.Second + time.Millisecond)
	if got, body := readyz(t, handler); got != http.StatusServiceUnavailable ||
		!strings.Contains(body, "bound 30s") {
		t.Errorf("/readyz past a 30s bound = %d, want %d naming the bound: %s",
			got, http.StatusServiceUnavailable, body)
	}
}

// TestReadyzIgnoresRejectedChannels: a channel refused for shard ownership —
// normal under HA — or for capacity — an operator sizing error — is not this
// node's to run. Holding readiness down for it would take a healthy node out of
// rotation over a configuration line meant for its neighbour. It is ignored
// under every policy, including the two that quantify over every channel.
func TestReadyzIgnoresRejectedChannels(t *testing.T) {
	for _, policy := range config.ReadinessPolicies() {
		t.Run(policy, func(t *testing.T) {
			handler, _ := nodeUnder(t, policy,
				onGrid{id: "ch-a", state: ChannelLive, ages: onTime()},
				onGrid{id: "ch-z", lifecycle: hub.LifecycleRejected})

			if got, body := readyz(t, handler); got != http.StatusOK {
				t.Errorf("/readyz with one rejected channel = %d, want %d: %s",
					got, http.StatusOK, body)
			}
		})
	}

	// A node whose only channel is rejected has nothing to serve, which is the
	// other half of the rule: ignored is not counted.
	empty, _ := nodeUnder(t, config.ReadinessPolicyNode,
		onGrid{id: "ch-z", lifecycle: hub.LifecycleRejected})
	if got, body := readyz(t, empty); got != http.StatusServiceUnavailable {
		t.Errorf("/readyz on a node whose only channel is rejected = %d, want %d: %s",
			got, http.StatusServiceUnavailable, body)
	}
}

// TestReadyzNamesThePolicyAndWhatIsHoldingItDown: a probe that only says 503
// sends an operator to the logs for something the response could have told them
// — and with the policy configurable, "what is holding it" is unreadable without
// knowing which rule was applied.
func TestReadyzNamesThePolicyAndWhatIsHoldingItDown(t *testing.T) {
	t.Run("node", func(t *testing.T) {
		handler, _ := nodeUnder(t, config.ReadinessPolicyNode,
			onGrid{id: "ch-a", state: ChannelFiller, ages: onTime()},
			onGrid{id: "ch-b", state: ChannelLive, ages: offGrid()})

		_, body := readyz(t, handler)
		// Every admitted channel, because any one of them returning would make
		// the node ready and an operator has to know which to chase.
		for _, want := range []string{`policy "node"`, "ch-a is FILLER", "ch-b is LIVE", "42s ago", "bound 10s"} {
			if !strings.Contains(body, want) {
				t.Errorf("/readyz body = %q, want it to carry %q", body, want)
			}
		}
	})

	t.Run("strict", func(t *testing.T) {
		handler, _ := nodeUnder(t, config.ReadinessPolicyStrict,
			onGrid{id: "ch-a", state: ChannelLive, ages: onTime()},
			onGrid{id: "ch-b", state: ChannelFiller, ages: onTime()})

		_, body := readyz(t, handler)
		for _, want := range []string{`policy "strict"`, "ch-b is FILLER"} {
			if !strings.Contains(body, want) {
				t.Errorf("/readyz body = %q, want it to carry %q", body, want)
			}
		}
		if strings.Contains(body, "ch-a") {
			t.Errorf("/readyz body names the healthy channel: %q", body)
		}
	})

	t.Run("nothing admitted", func(t *testing.T) {
		handler, _ := nodeUnder(t, config.ReadinessPolicyNode)

		_, body := readyz(t, handler)
		for _, want := range []string{`policy "node"`, "no admitted channel"} {
			if !strings.Contains(body, want) {
				t.Errorf("/readyz body = %q, want it to carry %q", body, want)
			}
		}
	})
}

// TestReadyzAnswersTheDrainBeforeConsultingAnyChannel is NFR-13's ordering,
// asserted rather than described. The channel set below fails the test if it is
// read at all: a draining node is not ready however healthy its content is, and
// an implementation that consulted the channels first would be one whose answer
// could take longer than the flag it already has.
func TestReadyzAnswersTheDrainBeforeConsultingAnyChannel(t *testing.T) {
	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("loading the built-in configuration: %v", err)
	}
	clock := timing.NewScriptedClock(stateEpoch)
	drain := &Readiness{}
	channels := &refusedStates{t: t}

	handler := NewControlHandler(Options{
		Store:     config.NewStore(cfg),
		Channels:  channels,
		Health:    NewHealth(clock),
		Readiness: drain,
		Metrics:   NewMetrics(),
		Clock:     clock,
		Logger:    slog.New(slog.NewTextHandler(io.Discard, nil)),
		Auth:      unguardedAuth(t, io.Discard),
		Reconcile: noReconcile,
	})

	drain.BeginDrain()
	code, body := readyz(t, handler)
	if code != http.StatusServiceUnavailable {
		t.Errorf("/readyz while draining = %d, want %d", code, http.StatusServiceUnavailable)
	}
	if !strings.Contains(body, "draining") {
		t.Errorf("/readyz body = %q, want it to say the node is draining", body)
	}
}

// refusedStates fails the test if the channel set is read. It stands in for the
// hub on the one path that must not reach it.
type refusedStates struct{ t *testing.T }

func (r *refusedStates) Snapshot() []hub.State {
	r.t.Helper()
	r.t.Error("a draining node consulted its channels before answering /readyz (NFR-13)")
	return nil
}

// TestTheNodeAnswerIsTheQuantifierOverThePerChannelFlags is the agreement MON-14
// asks for in as many words: a load balancer steering per channel off
// /api/streams and one steering per node off /readyz must not disagree about
// what ready means. The two surfaces share a predicate in the code, and this is
// what fails if they ever stop sharing it — computed from the published flags
// rather than from the predicate, so an implementation that answered /readyz any
// other way would be caught here even while both endpoints looked reasonable.
func TestTheNodeAnswerIsTheQuantifierOverThePerChannelFlags(t *testing.T) {
	mixed := []onGrid{
		{id: "ch-a", state: ChannelLive, ages: onTime()},
		{id: "ch-b", state: ChannelFiller, ages: onTime()},
		{id: "ch-c", state: ChannelLive, ages: offGrid()},
		{id: "ch-d", state: ChannelDegraded, ages: onTime()},
		{id: "ch-z", lifecycle: hub.LifecycleRejected},
	}

	for _, policy := range config.ReadinessPolicies() {
		t.Run(policy, func(t *testing.T) {
			handler, _ := nodeUnder(t, policy, mixed...)

			var streams struct {
				Channels []struct {
					ID        string `json:"id"`
					Lifecycle string `json:"lifecycle"`
					Healthy   bool   `json:"healthy"`
				} `json:"channels"`
			}
			body := do(t, handler, http.MethodGet, "/api/streams", nil).Body.Bytes()
			if err := json.Unmarshal(body, &streams); err != nil {
				t.Fatalf("decoding /api/streams: %v\n%s", err, body)
			}

			admitted, healthy := 0, 0
			for _, channel := range streams.Channels {
				if channel.Lifecycle == string(hub.LifecycleRejected) {
					continue
				}
				admitted++
				if channel.Healthy {
					healthy++
				}
			}
			if admitted == 0 {
				t.Fatal("the fixture admits no channel, so this asserts nothing")
			}

			// node takes any, the other two take every. Both are false on a node
			// with nothing admitted, which the guard above keeps out of this.
			want := http.StatusServiceUnavailable
			if (policy == config.ReadinessPolicyNode && healthy > 0) || healthy == admitted {
				want = http.StatusOK
			}
			if got, answer := readyz(t, handler); got != want {
				t.Errorf("/readyz = %d but /api/streams reports %d of %d admitted channels healthy, "+
					"which under policy %q is %d: %s", got, healthy, admitted, policy, want, answer)
			}
		})
	}
}
