package monitor

import (
	"net/http"
	"time"

	"github.com/Eyevinn/fluxpackr/internal/hub"
)

// ChannelStates is the read-only view of the running channel set that
// /api/streams, /readyz and the per-channel collectors are built on.
//
// It is an interface rather than *hub.Hub so that this package can only read:
// there is no mutating control endpoint at M0, and the type system is a cheaper
// way to keep it that way than a review habit. It is also what lets the response
// goldens be written against scripted channel states rather than against a
// running pipeline.
type ChannelStates interface {
	// Snapshot returns one consistent picture of every channel, in a stable
	// order.
	Snapshot() []hub.State
}

// streamsResponse is GET /api/streams: node facts, then per-channel state.
//
// The node block is what makes an accepted-but-inert HA profile visible to
// monitoring without walking the channel list, and what lets a load balancer
// steering off this endpoint (MON-14) tell two nodes' generations apart.
type streamsResponse struct {
	Node     nodeFacts      `json:"node"`
	Channels []channelState `json:"channels"`
}

type nodeFacts struct {
	Role       string `json:"role"`
	HAProfile  string `json:"ha_profile"`
	Generation uint64 `json:"generation"`
}

type channelState struct {
	ID        string `json:"id"`
	Lifecycle string `json:"lifecycle"`
	Health    string `json:"health"`

	// Reason is present only for the lifecycles that have one — the admission
	// reason for rejected, the cause for failed.
	Reason string `json:"reason,omitempty"`

	Restarts int `json:"restarts"`

	// HeartbeatAgeMS is absent until the channel's source has reported once,
	// which is a different thing from an age of zero.
	HeartbeatAgeMS *int64 `json:"heartbeat_age_ms,omitempty"`

	ConfigHash string `json:"config_hash"`
	Since      string `json:"since"`
}

func (h *controlHandler) getStreams(w http.ResponseWriter, _ *http.Request) {
	cfg, generation := h.store.Current()
	states := h.channels.Snapshot()

	response := streamsResponse{
		Node: nodeFacts{
			Role:       cfg.Node.Role,
			HAProfile:  cfg.Node.HAProfile(),
			Generation: generation,
		},
		Channels: make([]channelState, 0, len(states)),
	}
	for _, state := range states {
		response.Channels = append(response.Channels, renderChannel(state))
	}

	h.writeJSON(w, http.StatusOK, response)
}

func renderChannel(state hub.State) channelState {
	rendered := channelState{
		ID:         string(state.ID),
		Lifecycle:  string(state.Lifecycle),
		Health:     string(state.Health),
		Reason:     state.Reason,
		Restarts:   state.Restarts,
		ConfigHash: state.ConfigHash,
		Since:      state.Since.UTC().Format(time.RFC3339),
	}
	if state.Beating() {
		age := state.HeartbeatAge.Milliseconds()
		rendered.HeartbeatAgeMS = &age
	}
	return rendered
}

// notReady reports the first channel that is holding readiness down, or an empty
// string when every admitted channel is running.
//
// Only admitted channels are read. A channel rejected for shard ownership —
// normal under HA — or for capacity — an operator sizing error — is not this
// node's to run, so holding readiness down for it would take a healthy node out
// of rotation over a configuration line meant for its neighbour. It shows up as
// a rejected entry with a reason in /api/streams instead.
//
// Zero channels is trivially ready: there is nothing that could fail to run, and
// refusing traffic on that basis would keep a freshly started node out of
// rotation forever.
func notReady(states []hub.State) string {
	for _, state := range states {
		if state.Lifecycle == hub.LifecycleRejected {
			continue
		}
		if state.Lifecycle != hub.LifecycleRunning {
			return string(state.ID) + " is " + string(state.Lifecycle)
		}
	}
	return ""
}
