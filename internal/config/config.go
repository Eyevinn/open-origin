package config

import (
	"encoding/json"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// Config is one validated, immutable snapshot of the whole configuration
// surface. Nothing mutates it after Load returns: a reapply produces a new
// Config and the process swaps the pointer (see Store), so a component that
// holds a snapshot holds a consistent one for as long as it needs it.
//
// The exported fields mirror the CUE schema field for field. That
// correspondence is not a convention — roundtrip_test.go fails the build when a
// Go field has no CUE counterpart or a CUE field decodes into nothing, which is
// what makes MON-7's "whole config surface under CUE" enforceable.
type Config struct {
	Listeners ListenersConfig `json:"listeners"`
	Logging   LoggingConfig   `json:"logging"`
	Node      NodeConfig      `json:"node"`

	// Templates are the reusable ChannelConfigs channels were built from
	// (ADR-0011). They are already applied to Channels below; they are kept so
	// that GET /api/config can show an operator what a channel inherited.
	Templates map[string]ChannelConfig `json:"templates"`

	// Channels is the set the hub runs, keyed by the operator's channel id.
	Channels map[api.ChannelID]ChannelConfig `json:"channels"`

	// The effective rendering is produced once, from the validated CUE value, so
	// an operator reading /api/config sees defaults and unified values as CUE
	// resolved them rather than a re-marshaling of the structs above.
	effective     []byte
	effectiveJSON []byte
}

// ListenersConfig is SEC-1 in the type system: two listeners, never one.
type ListenersConfig struct {
	Public  ListenerConfig `json:"public"`
	Control ListenerConfig `json:"control"`

	// DrainTimeout bounds graceful shutdown (NFR-13).
	DrainTimeout Duration `json:"drainTimeout"`
}

// ListenerConfig is one bound HTTP server's address and timeouts.
type ListenerConfig struct {
	Host string `json:"host"`
	Port int    `json:"port"`

	ReadHeaderTimeout Duration `json:"readHeaderTimeout"`
	ReadTimeout       Duration `json:"readTimeout"`
	WriteTimeout      Duration `json:"writeTimeout"`
	IdleTimeout       Duration `json:"idleTimeout"`
}

// Address is the host:port form net.Listen takes.
func (l ListenerConfig) Address() string {
	return fmt.Sprintf("%s:%d", l.Host, l.Port)
}

// LoggingConfig is MON-1's posture: stdlib slog, structured, UTC.
type LoggingConfig struct {
	Handler string `json:"handler"`
	Level   string `json:"level"`
	UTC     bool   `json:"utc"`
}

// NodeConfig is ADR-0013's role split, the node's sizing, the supervision
// policy its channels run under, and HA-1's deployment profile.
type NodeConfig struct {
	Role string `json:"role"`

	// MaxChannels is how many channels this node admits; the excess are
	// rejected at_capacity and stay visible rather than running badly.
	MaxChannels int `json:"maxChannels"`

	// Restart is the supervised-restart policy (NFR-4). It is a node-level
	// setting at M0: no requirement has yet asked for one channel to be more
	// patient than another, and a per-channel override would have to be folded
	// into ChannelConfig.Hash to avoid changing silently.
	Restart RestartConfig `json:"restart"`

	// Postgres is nil in the standalone profile. When it is set the node still
	// runs standalone at M0 — see HAProfile.
	Postgres *PostgresConfig `json:"postgres,omitempty"`
}

// NodeRoles lists the roles the schema permits, in schema order (ADR-0013).
//
// It is stated here rather than derived from the CUE value so that a reader —
// and internal/hub, which turns a role into behavior — gets the set without
// evaluating a schema. node_test.go compares it against the schema, so the two
// cannot drift.
func NodeRoles() []string {
	return []string{"all-in-one", "packager", "view", "worker"}
}

// RestartConfig is the operator-facing form of the restart policy. internal/hub
// converts it into its own RestartPolicy, so the supervisor's arithmetic is
// written in time.Duration rather than in this package's string-carried form.
type RestartConfig struct {
	Base      Duration `json:"base"`
	Factor    float64  `json:"factor"`
	Cap       Duration `json:"cap"`
	StableFor Duration `json:"stableFor"`
	MaxIn     int      `json:"maxIn"`
	Window    Duration `json:"window"`
}

// HA profile values reported to operators and to monitoring. They are strings
// rather than a bool because a third profile (an actually-running HA node)
// arrives in Milestone HA, and a bool would have to be reinterpreted then.
const (
	// HAProfileStandalone is a node with no postgres block: ADR-0002 semantics,
	// single writer, WriteScope.Term 0.
	HAProfileStandalone = "standalone"
	// HAProfileConfiguredInert is a node whose configuration asks for HA while
	// this binary still runs standalone. It is a node fact so an alert can fire
	// on it without walking the channel list.
	HAProfileConfiguredInert = "configured_inert"
)

// HAProfile reports which deployment profile this configuration describes
// (HA-1). At M0 the answer never changes what the node does; it changes what the
// node says about itself.
func (n NodeConfig) HAProfile() string {
	if n.Postgres == nil {
		return HAProfileStandalone
	}
	return HAProfileConfiguredInert
}

// PostgresConfig is the HA profile's connection settings: accepted, validated,
// and ignored at M0.
type PostgresConfig struct {
	DSN      SecretRef `json:"dsn"`
	LeaseTTL Duration  `json:"leaseTTL"`
}

// SecretRef points at a secret without carrying it (OPS-5, DRM-8). Exactly one
// field is set; the CUE schema is what enforces that, so nothing downstream has
// to defend against both or neither.
type SecretRef struct {
	Env  string `json:"env,omitempty"`
	File string `json:"file,omitempty"`
}

// String renders the reference, never a value — SecretRef is safe to log.
func (s SecretRef) String() string {
	switch {
	case s.Env != "":
		return "env:" + s.Env
	case s.File != "":
		return "file:" + s.File
	default:
		return "unset"
	}
}

// Duration is a time.Duration carried in CUE's duration-string form, so a
// timeout reads the same in the file, in the effective rendering, and in a log
// line.
type Duration time.Duration

// Duration returns the standard-library value.
func (d Duration) Duration() time.Duration { return time.Duration(d) }

func (d Duration) String() string { return time.Duration(d).String() }

// MarshalJSON is what the CUE round-trip encoder uses; it must produce the same
// string form the schema accepts.
func (d Duration) MarshalJSON() ([]byte, error) {
	b, err := json.Marshal(time.Duration(d).String())
	if err != nil {
		return nil, fmt.Errorf("config: marshaling duration %v: %w", time.Duration(d), err)
	}
	return b, nil
}

// UnmarshalJSON is what cue.Value.Decode reaches for on a duration field.
func (d *Duration) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return fmt.Errorf("config: a duration must be a string such as \"30s\": %w", err)
	}
	parsed, err := time.ParseDuration(s)
	if err != nil {
		return fmt.Errorf("config: %q is not a duration: %w", s, err)
	}
	*d = Duration(parsed)
	return nil
}

// Effective returns the redacted effective configuration as CUE text: every
// field the process actually uses, with built-in defaults and every layer of the
// precedence chain already resolved. It is a golden surface and the body of
// GET /api/config.
func (c *Config) Effective() []byte { return slices.Clone(c.effective) }

// EffectiveJSON returns the same redacted value, JSON-encoded. Both renderings
// come from one redacted CUE value, so the control API and the operator-facing
// text cannot disagree about what the node is running.
func (c *Config) EffectiveJSON() []byte { return slices.Clone(c.effectiveJSON) }

// Store holds the live snapshot and owns the generation stamp. The snapshot is
// immutable, so the only mutation in the whole config plane is this pointer
// swap — which is what makes ADR-0011's apply atomic without rollback
// machinery: nothing is swapped until the entire resulting document validated.
//
// Reconciling the running channel set against a new generation is
// internal/hub's job, not this type's; Store answers "what is live, and which
// generation is it".
type Store struct {
	mu         sync.RWMutex
	current    *Config
	generation uint64
}

// NewStore takes the configuration the process started with as generation 1.
// Generation 0 therefore never appears in a log line or an API body, so "no
// configuration has been applied" is not representable.
func NewStore(initial *Config) *Store {
	return &Store{current: initial, generation: 1}
}

// Current returns the live snapshot and its generation together, so a caller
// cannot report a snapshot under the wrong generation.
func (s *Store) Current() (*Config, uint64) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.current, s.generation
}

// Generation reports the live generation.
func (s *Store) Generation() uint64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.generation
}

// Swap installs an already-validated snapshot as generation N+1 and returns the
// new generation. Swap does not validate: validation happens in Load, before
// there is anything to install, which is the ordering that makes an invalid
// document unable to touch a running process.
func (s *Store) Swap(next *Config) uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.current = next
	s.generation++
	return s.generation
}
