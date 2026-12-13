package config

import (
	"encoding/json"
	"fmt"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Eyevinn/open-origin/pkg/api"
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

	// Readiness is what /readyz answers under (MON-14). It is read per request
	// from the current snapshot rather than captured at startup, so a SIGHUP
	// that changes the policy changes the next probe's answer.
	Readiness ReadinessConfig `json:"readiness"`

	// Preview is MON-4's decode budget for /preview.jpg. It is node-scoped
	// because the one decoder that holds every channel's decode permit is
	// (#1604).
	Preview PreviewConfig `json:"preview"`

	// Prometheus is the server the operator console's trends query (MON-16),
	// nil when the document names none. internal/monitor reads it off the
	// current generation per request, so a reload repoints it.
	Prometheus *PrometheusConfig `json:"prometheus,omitempty"`

	// Templates are the reusable ChannelConfigs channels were built from
	// (ADR-0011). They are already applied to Channels below, and what still
	// reads them is load.go's per-channel validation loop, which bounds a
	// template's own body whether or not a channel inherited it — an unused
	// template is a document an operator will use next, so it is refused now
	// rather than at the apply that reaches for it.
	//
	// Exported for the decoder and not for a reader: cue.Value.Decode fills
	// exported fields only, so unexporting this map decodes it into nothing
	// and the loop silently validates nothing. The json tag is the same
	// decoder's, and roundtrip_test.go fails the build without it. Nothing
	// marshals this struct, so none of it is an operator-facing read-back;
	// GET /api/config is the effective CUE rendering below.
	Templates map[string]ChannelConfig `json:"templates"`

	// Channels is the set the hub runs, keyed by the operator's channel id.
	Channels map[api.ChannelID]ChannelConfig `json:"channels"`

	// The effective rendering is produced once, from the validated CUE value, so
	// an operator reading /api/config sees defaults and unified values as CUE
	// resolved them rather than a re-marshaling of the structs above.
	effective     []byte
	effectiveJSON []byte
}

// ListenersConfig is SEC-1 in the type system: two listeners, never one — plus
// the three contribution doors, each of which is a third, fourth and fifth
// (m3-contribution AD-4).
//
// The doors are pointers and nil when the document declared none, which is what
// makes them additive: a node configured before they existed binds exactly the
// pair it bound before. They are node-level rather than per-input because all
// three transports are routed — a connection arrives and says which input it is
// for — so the listener cannot belong to an input that does not exist until the
// connection names it.
type ListenersConfig struct {
	Public  ListenerConfig `json:"public"`
	Control ListenerConfig `json:"control"`

	// SRT, RTMP and CMAFIngest are the contribution doors, nil unless the
	// document declared one. Each embeds IngestDoorConfig, which embeds
	// ListenerConfig, so a caller that binds a door reads
	// Listeners.RTMP.ListenerConfig and hands it to the same bind path the
	// pair goes through.
	SRT        *SRTListenerConfig        `json:"srt,omitempty"`
	RTMP       *RTMPListenerConfig       `json:"rtmp,omitempty"`
	CMAFIngest *CMAFIngestListenerConfig `json:"cmafIngest,omitempty"`

	// DrainTimeout bounds graceful shutdown (NFR-13).
	DrainTimeout Duration `json:"drainTimeout"`
}

// IngestDoorConfig is what the three contribution doors share: a listener and
// the limiter's bounds. The listener is embedded rather than named because the
// door block is flat in the document — a door *is* a listener plus an admission
// rule, and a nested "listener" key would be a level an operator has to type
// for no reason.
type IngestDoorConfig struct {
	ListenerConfig

	// Limits are this door's own bounds (ING-12). Zero on any of them means no
	// limit rather than refuse everything, which is why declaring a door is not
	// a way to break it — see #DoorLimits in schema/listeners.cue.
	Limits DoorLimits `json:"limits"`
}

// DoorLimits is the shared door limiter's bounds, per door.
type DoorLimits struct {
	// Connections is how many connections this door holds at once.
	Connections int `json:"connections"`

	// AttemptsPerMinute is how often one source may try to connect.
	AttemptsPerMinute int `json:"attemptsPerMinute"`

	// BytesPerSecond is how fast one source may deliver on average, measured
	// before the demux. On SRT and Enhanced RTMP a source is its connection;
	// on CMAF-Ingest its requests share one budget. The burst it may deliver
	// at once is not a field: on CMAF-Ingest the composition root sizes it
	// from the channels' segmentDuration (#455, listeners.cue), and the
	// streaming doors' is one second (#492).
	BytesPerSecond int `json:"bytesPerSecond"`
}

// SRTListenerConfig is the SRT door (ING-4). Its admission rule is a passphrase
// and not a token, because in SRT refusing a connection and encrypting it are
// the same act.
type SRTListenerConfig struct {
	IngestDoorConfig

	// PassphraseRef points at the pre-shared key every connection must
	// present, and never carries it (OPS-5). Nil admits unencrypted
	// connections.
	PassphraseRef *SecretRef `json:"passphraseRef,omitempty"`

	// Latency is the door's TSBPD delay, the one number an SRT deployment is
	// tuned by (#201). It is the same knob #Address.Latency is on a caller-mode
	// input's dial, applied to the other direction; the schema defaults both to
	// the protocol's own 120 ms.
	Latency Duration `json:"latency"`

	// ReadTimeout is the door-wide override of each connection's payload
	// clock, and nil when the document wrote none: each connection then takes
	// the lossTimeout of the channel its route admits it to (#2677 row 11).
	// "0s" still switches the clock off. It shadows ListenerConfig's field,
	// which is never decoded for this door, because an absent value and "0s"
	// mean different things here and nowhere else.
	ReadTimeout *Duration `json:"readTimeout,omitempty"`
}

// RTMPListenerConfig is the Enhanced RTMP door (ING-5). RTMPS is the same TLS
// wrap every other listener takes.
type RTMPListenerConfig struct {
	IngestDoorConfig

	// StreamKeyRef is a door-level stream key, nil when admission is left
	// entirely to the per-input one.
	StreamKeyRef *SecretRef `json:"streamKeyRef,omitempty"`
}

// CMAFIngestListenerConfig is the DASH-IF CMAF-Ingest Interface 1 door
// (ING-14): an HTTP door with one handler, routed by URL path.
type CMAFIngestListenerConfig struct {
	IngestDoorConfig

	// SourceIdleTimeout is how long a track of a bound input may deliver
	// nothing before the door counts it idle; the input is reported gone when
	// every track is (#235, #237, #1271). Zero leaves the door without a clock
	// of its own; the schema's default is "8s".
	//
	// It belongs to this door and not to #Listener because it is not a listener
	// timeout: ReadTimeout bounds one request, and this bounds the gap between
	// the fragments of one input, which outlives any request carrying them.
	SourceIdleTimeout Duration `json:"sourceIdleTimeout"`

	Auth IngestAuthConfig `json:"auth"`
}

// Ingest-door auth modes. Interface 1 names bearer and basic; "none" is here
// for the reason #Auth gives on the control listener — a door on a closed
// network — and the loader treats it the same way.
const (
	IngestAuthNone   = "none"
	ingestAuthBearer = "bearer"
	ingestAuthBasic  = "basic"
)

// IngestAuthConfig is how the CMAF-Ingest door is guarded.
type IngestAuthConfig struct {
	Mode string `json:"mode"`

	// CredentialRef points at the expected bearer token, or at the
	// "user:password" a basic credential is compared against. One field and
	// not two, because the modes are exclusive and a second field would be a
	// second thing to leave half-set.
	CredentialRef *SecretRef `json:"credentialRef,omitempty"`
}

// ListenerConfig is one bound HTTP server's address and timeouts.
type ListenerConfig struct {
	Host string `json:"host"`
	Port int    `json:"port"`

	ReadHeaderTimeout Duration `json:"readHeaderTimeout"`
	ReadTimeout       Duration `json:"readTimeout"`
	WriteTimeout      Duration `json:"writeTimeout"`
	IdleTimeout       Duration `json:"idleTimeout"`

	// Auth is the credential guarding this listener, and it is nil on the
	// public one. The schema is what makes that a fact rather than a habit:
	// only #ControlListener declares an auth field, so a document cannot ask
	// for a credential on the delivery origin (SEC-1, MON-10). One Go type
	// still serves both listeners because everything else about them is the
	// same, and internal/output binds them through one function.
	Auth *AuthConfig `json:"auth,omitempty"`

	// TLS is nil when the document set nothing, and that is MON-8's first mode
	// rather than an omission: a delivery origin behind a CDN that terminates
	// TLS is the common deployment, and it binds plaintext. It sits beside Auth
	// and is nil for the same reason — the schema declares the field optional,
	// so an absent block decodes to an absent pointer instead of a zero value
	// that every reader would then have to tell from a real one. Unlike Auth it
	// is declared on #Listener, so both listeners may carry one.
	TLS *TLSConfig `json:"tls,omitempty"`
}

// Address is the host:port form net.Listen takes.
func (l ListenerConfig) Address() string {
	return fmt.Sprintf("%s:%d", l.Host, l.Port)
}

// Loopback reports whether this listener is reachable only from the machine it
// runs on. It is what decides whether an unauthenticated control plane is
// defensible (MON-10): a control listener on 127.0.0.1 is already behind the
// host's own boundary, and one on any other address is not.
//
// The empty host is not loopback: it binds every interface, which is the
// container default and the most exposed answer of all. A name other than
// "localhost" is not loopback either — resolving it would make the answer
// depend on a DNS lookup at startup, and a rule that fails open when the
// resolver is slow is not a rule. The conservative reading is the safe one: an
// address this cannot prove is loopback is treated as public.
func (l ListenerConfig) Loopback() bool {
	if l.Host == "localhost" {
		return true
	}
	ip := net.ParseIP(l.Host)
	return ip != nil && ip.IsLoopback()
}

// AuthModeBearer requires a bearer token on every control route but /healthz,
// and on /readyz for its reason only: its status answers anyone (#798).
// It is named here so that internal/monitor, cmd/open-origin and this package's
// own loader compare against a constant rather than against a string literal
// repeated in three places. The other mode #Auth permits, "none", needs no
// constant: every check is written as a comparison against this one.
const AuthModeBearer = "bearer"

// AuthConfig is the control listener's credential (MON-10).
type AuthConfig struct {
	Mode string `json:"mode"`

	// TokenRef is nil unless the document set one. It points at the expected
	// token and never carries it (OPS-5); the process resolves it once, at
	// startup, so a request never reads an environment variable or a file.
	TokenRef *SecretRef `json:"tokenRef,omitempty"`
}

// TLS mode values, stated here for the same reason the auth-mode block above
// states its own: internal/output and the loader compare against a constant
// rather than against a string literal repeated in two packages.
const (
	// TLSModeStatic terminates TLS at this listener with a certificate and key
	// the deployment manages, loaded once at bind (MON-8 (b)).
	TLSModeStatic = "static"

	// TLSModeACME obtains and renews the certificate itself (MON-8 (c)), at
	// bind in internal/output.
	TLSModeACME = "acme"
)

// TLSConfig is one listener's TLS termination (MON-8). Mode says which of the
// two modes the rest of the struct is about, and the fields of the other mode
// are zero — the schema is a disjunction discriminated on mode, and
// checkListeners is what says, in the operator's words, that one of them is
// half-filled.
//
// There is no third mode for "no TLS": that is a nil *TLSConfig on
// ListenerConfig, which is MON-8 (a) and which is what every listener bound
// before this type existed still does.
type TLSConfig struct {
	Mode string `json:"mode"`

	// Cert is a path to the PEM chain, leaf first, and KeyRef points at the
	// private key without carrying it (OPS-5). KeyRef is the whole SecretRef —
	// env or file — because narrowing it in the schema is what would put a
	// pasted key into a log line; see #TLS in schema/listeners.cue.
	Cert   string     `json:"cert,omitempty"`
	KeyRef *SecretRef `json:"keyRef,omitempty"`

	// The ACME half (MON-8 (c)). Domains and Storage are the two the loader
	// requires: an order with no names is an order for nothing, and a
	// certificate that does not survive a restart is a rate-limited CA
	// reissuing on every deploy.
	Domains   []string `json:"domains,omitempty"`
	Email     string   `json:"email,omitempty"`
	Challenge string   `json:"challenge,omitempty"`
	Storage   string   `json:"storage,omitempty"`
	Directory string   `json:"directory,omitempty"`

	// ChallengePort is the port the HTTP-01 solver listens on, zero meaning
	// 80. It is not the port the CA dials — see #TLS in schema/listeners.cue —
	// and TrustedRoots is a PEM bundle trusted for the directory endpoint
	// alone.
	ChallengePort int    `json:"challengePort,omitempty"`
	TrustedRoots  string `json:"trustedRoots,omitempty"`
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

	// MaxUnits is the same sizing priced rather than counted (OPS-1): the node's
	// budget in the units internal/hub/cost.go weighs a ChannelConfig in. The
	// excess are rejected over_budget and stay visible for the reason the count's
	// excess do. Both gates answer and the count answers first, so a document
	// that never sets this behaves exactly as it did before the field existed.
	MaxUnits int `json:"maxUnits"`

	// Restart is the supervised-restart policy (NFR-4). It is a node-level
	// setting at M0: no requirement has yet asked for one channel to be more
	// patient than another, and a per-channel override would have to be folded
	// into ChannelConfig.Hash to avoid changing silently.
	Restart RestartConfig `json:"restart"`

	// SegDir is the disk spill tier's directory, empty when the node is
	// RAM-only (OPS-7). It is a node field rather than a channel one because a
	// volume is a property of the machine: two channels on one node sharing one
	// quota is the arithmetic an operator can actually reason about against a
	// disk, where per-channel quotas summing past the volume would validate and
	// then fill it.
	SegDir string `json:"segdir,omitempty"`

	// SegDirQuota bounds what the spill tier holds across the node. Zero means
	// no spill tier, which is the same thing an empty SegDir means — the loader
	// refuses a document that sets one without the other, so the two are never
	// separately meaningful.
	SegDirQuota Bytes `json:"segdirQuota,omitempty"`

	// Postgres is nil in the standalone profile. When it is set the node still
	// runs standalone at M0 — see HAProfile.
	Postgres *PostgresConfig `json:"postgres,omitempty"`

	// TimingInvariants turns on the timing stage's invariant check on every
	// channel (#1678): open_origin_timing_invariant_violations_total and one WARN
	// per invariant per Interval, and nothing else changes. On in every live
	// lane and field trial; off by default, in release and in the demo.
	TimingInvariants bool `json:"timingInvariants"`
}

// Spills reports whether this node has a disk tier at all. It is one method
// rather than two field checks at every call site, because "segdir set" and
// "quota set" are one fact the loader has already made inseparable.
func (n NodeConfig) Spills() bool {
	return n.SegDir != "" && n.SegDirQuota > 0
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
	// haProfileStandalone is a node with no postgres block: ADR-0002 semantics,
	// single writer, WriteScope.Term 0.
	haProfileStandalone = "standalone"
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
		return haProfileStandalone
	}
	return HAProfileConfiguredInert
}

// Readiness policy values (MON-14, PRD A-1). They are constants here rather
// than string literals in internal/monitor for the reason the auth modes above
// are: the schema names the set, and one package owning the words is what keeps
// a policy from being spelt two ways in two files.
const (
	// ReadinessPolicyNode is ready when any admitted channel is live and on the
	// grid. It is the default: a node serving four of five channels is a node
	// worth sending traffic to, and taking it out of rotation moves the viewers
	// of the four onto a node that is no better.
	ReadinessPolicyNode = "node"

	// ReadinessPolicyStrict is ready only when every admitted channel is live and
	// on the grid — the right reading when a neighbour can serve the channel this
	// node lost, and the wrong one when nobody can.
	ReadinessPolicyStrict = "strict"

	// ReadinessPolicyFreshness reads the grid and not the state: every admitted
	// channel is publishing, whatever is in the segments. It is the only policy
	// under which a channel on slate is ready, because slate is bytes on the
	// grid and this is the delivery-shaped question.
	ReadinessPolicyFreshness = "freshness"
)

// ReadinessPolicies lists the policies the schema permits, in schema order. It
// is stated here rather than derived from the CUE value so a reader gets the set
// without evaluating a schema; readiness_test.go compares the two, so they cannot
// drift.
func ReadinessPolicies() []string {
	return []string{ReadinessPolicyNode, ReadinessPolicyStrict, ReadinessPolicyFreshness}
}

// ReadinessConfig is the operator's answer to what /readyz means here.
type ReadinessConfig struct {
	Policy string `json:"policy"`

	// FreshnessBound is how long a track may go without completing a segment
	// before its channel stops counting as on-grid. Every policy reads it: the
	// content state alone cannot see a channel wedged in LIVE while producing
	// nothing, which is the failure MON-14 exists to catch.
	FreshnessBound Duration `json:"freshnessBound"`
}

// PrometheusConfig is #Prometheus.
type PrometheusConfig struct {
	URL string `json:"url"`
}

// PreviewConfig is what /preview.jpg is allowed to cost (MON-4). Every field is a
// bound and none of them is a switch: there is no value here that turns the
// hardening off, only values that move it.
type PreviewConfig struct {
	// Cadence is how often one channel's preview may cost a decode.
	Cadence Duration `json:"cadence"`

	// Deadline bounds one decode end to end on the wall clock.
	Deadline Duration `json:"deadline"`

	// MaxPixels bounds the coded picture a sequence parameter set may ask for,
	// checked before any slice is decoded.
	MaxPixels int `json:"maxPixels"`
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

// String renders the reference, never a value. It is safe to log once the
// reference has resolved, which shows an env one names a variable that is set;
// an unresolved one is never rendered, because an unset variable's name may be a
// credential pasted where the field wants a name (#799). It is also the identity
// two generations' references are compared by (#669).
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

// Bytes is a size carried as int64 and written with its unit ("50GiB"), the
// same bargain Duration makes: one form in the file, in the effective
// rendering, and in a log line.
//
// Binary units only, and the schema's regexp is what refuses everything else
// before this parser is reached. Decimal units are not accepted at all rather
// than accepted-and-converted: an operator who writes GB and gets GiB has been
// silently given 7% more than they asked for, and a quota is the one number
// where that difference is the whole point.
type Bytes int64

// Int64 returns the size in bytes.
func (b Bytes) Int64() int64 { return int64(b) }

// String renders the size in the largest binary unit that divides it exactly,
// which is what makes a round-trip through the effective rendering produce the
// operator's own spelling back rather than a number in a smaller unit.
func (b Bytes) String() string {
	if b == 0 {
		return "0B"
	}
	for _, unit := range byteUnits {
		if int64(b)%unit.scale == 0 {
			return strconv.FormatInt(int64(b)/unit.scale, 10) + unit.suffix
		}
	}
	return strconv.FormatInt(int64(b), 10) + "B"
}

// MarshalJSON is what the CUE round-trip encoder uses; it must produce a string
// the schema's #Bytes accepts.
func (b Bytes) MarshalJSON() ([]byte, error) {
	encoded, err := json.Marshal(b.String())
	if err != nil {
		return nil, fmt.Errorf("config: marshaling size %d: %w", int64(b), err)
	}
	return encoded, nil
}

// UnmarshalJSON is what cue.Value.Decode reaches for on a #Bytes field.
func (b *Bytes) UnmarshalJSON(raw []byte) error {
	var text string
	if err := json.Unmarshal(raw, &text); err != nil {
		return fmt.Errorf("config: a size must be a string such as \"50GiB\": %w", err)
	}
	parsed, err := ParseBytes(text)
	if err != nil {
		return err
	}
	*b = parsed
	return nil
}

// byteUnits are the accepted suffixes, largest first so String picks the
// largest exact one. The order is also the parse order, and TiB has to precede
// nothing and B has to follow everything: "B" is a suffix of every other unit,
// so a shortest-first scan would read "50GiB" as a malformed 50Gi.
var byteUnits = []struct {
	suffix string
	scale  int64
}{
	{"TiB", 1 << 40},
	{"GiB", 1 << 30},
	{"MiB", 1 << 20},
	{"KiB", 1 << 10},
	{"B", 1},
}

// ParseBytes reads a #Bytes string. It is exported because the schema's regexp
// and this parser are two statements of one grammar, and node_test.go compares
// them the way NodeRoles is compared against the schema's role list.
func ParseBytes(text string) (Bytes, error) {
	for _, unit := range byteUnits {
		digits, found := strings.CutSuffix(text, unit.suffix)
		if !found || digits == "" {
			continue
		}
		count, err := strconv.ParseInt(digits, 10, 64)
		if err != nil || count <= 0 {
			return 0, fmt.Errorf("config: %q is not a size: the count must be a positive integer", text)
		}
		// A size that overflows int64 is a size no volume has, and letting it
		// wrap would turn a fat-fingered quota into a negative one — which
		// reads as "no spill tier" rather than as an error.
		if count > (1<<62)/unit.scale {
			return 0, fmt.Errorf("config: %q is larger than any volume this can address", text)
		}
		return Bytes(count * unit.scale), nil
	}
	return 0, fmt.Errorf("config: %q is not a size: it needs a unit — B, KiB, MiB, GiB or TiB", text)
}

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

// Effective returns the effective configuration as CUE text: every field the
// process actually uses, with built-in defaults and every layer of the
// precedence chain already resolved. It is a golden surface and the body of
// GET /api/config. Secrets appear only as the #SecretRef references they
// entered as (OPS-5) — there is no value here to redact.
func (c *Config) Effective() []byte { return slices.Clone(c.effective) }

// EffectiveJSON returns the same value, JSON-encoded. Both renderings come from
// one validated CUE value, so the control API and the operator-facing text
// cannot disagree about what the node is running.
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
