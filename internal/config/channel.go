package config

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"

	"cuelang.org/go/cue/ast"
	"cuelang.org/go/cue/literal"
	"cuelang.org/go/cue/token"

	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// configHashLength is how much of the digest a ChannelConfig's hash keeps. It is
// short because its readers are humans reading a reconcile trace and an
// /api/streams body, and long enough that two of an operator's channel
// configurations colliding is not something anyone will meet.
const configHashLength = 8

// ChannelConfig is the operator-authored, declarative setup of one channel — the
// control plane, ADR-0011's naming guard included. It is never a
// "Configuration": that word names the media-plane packaging identity of
// ADR-0004, which is derived from the stream and lives in pkg/api as ConfigID.
//
// The M0 field set is what the shell consumes. Later milestones add ingest, DRM,
// ad and FAST fields under the same schema, precedence, and transactionality
// rules — and, because of Hash below, under the same restart semantics.
type ChannelConfig struct {
	// Template names the #ChannelTemplate this channel was built from, or is
	// empty. It survives into the snapshot rather than being consumed at load
	// time so an operator reading /api/config can see where a value came from.
	Template string `json:"template,omitempty"`

	// HeartbeatInterval is the cadence the channel's source reports liveness at.
	HeartbeatInterval Duration `json:"heartbeatInterval"`

	// Inputs are the single-program transport streams the channel binds, keyed by
	// the name the operator chose (ADR-0012).
	Inputs map[string]Input `json:"inputs,omitempty"`

	// SegmentDuration is the grid's d (TIME-1). Editing it is a new
	// Configuration and a restart.
	SegmentDuration Duration `json:"segmentDuration"`

	// ChunkDuration is the CMAF chunk target, delivery-only (PKG-2).
	ChunkDuration Duration `json:"chunkDuration"`

	// Window is the live window the manifests advertise, and the number that
	// sizes the ring behind it.
	Window Duration `json:"window"`

	// StartPolicy is what a declared track whose input never arrives does to the
	// channel at start.
	StartPolicy string `json:"startPolicy"`

	// AnchorSource is how the channel establishes its PTS-to-grid map
	// (ADR-0002).
	AnchorSource string `json:"anchorSource"`
}

// Input is one single-program transport stream and the tracks it contributes.
type Input struct {
	Address Address `json:"address"`
	Tracks  []Track `json:"tracks"`
}

// Address is where an input is read from. It is structured fields rather than a
// URL for the reason the schema states: a URL is one opaque leaf CUE cannot
// constrain.
type Address struct {
	Transport string `json:"transport"`
	Host      string `json:"host"`
	Port      int    `json:"port"`

	// Interface is the interface the IGMP join happens on (ING-3).
	Interface string `json:"interface,omitempty"`

	// AllowSources is an optional SSM or ACL allowlist.
	AllowSources []string `json:"allowSources,omitempty"`
}

// Track is one declared elementary stream: the name it is stored and served
// under, what it carries, and the bandwidth a manifest states for it.
type Track struct {
	Name      string `json:"name"`
	Kind      string `json:"kind"`
	Bandwidth int    `json:"bandwidth"`

	// Language is the RFC 5646 tag a manifest states for this track, or empty.
	// Empty is rendered by omitting the attribute rather than by substituting
	// one: HLS's LANGUAGE and DASH's @lang are both optional, and a placeholder
	// standing in for a fact nobody has is what made a conformance run fail.
	Language string `json:"language,omitempty"`

	// PID disambiguates two streams of one kind within one input.
	PID *int `json:"pid,omitempty"`

	// Codec is an optional expectation, validated and never required.
	Codec string `json:"codec,omitempty"`
}

// Codecs lists the codecs a track may declare an expectation of, in schema order,
// paired with the kind each one carries. The pairing is what makes a declaration
// checkable: an operator who writes kind "video" and codec "aac" has made a typo,
// and a build that accepted it would alarm at runtime about a mismatch the
// document itself already contradicts.
//
// It is a function rather than a map variable for the reason AnchorSources is a
// function: a package-level map is one any caller can write to.
func Codecs() map[string]string {
	return map[string]string{
		"avc":  "video",
		"hevc": "video",
		"aac":  "audio",
		"ac3":  "audio",
		"eac3": "audio",
	}
}

// AnchorSources lists the anchor sources the schema permits, in schema order
// (ADR-0002). The vocabulary ships whole so a later source needs no schema
// change; SupportedAnchorSource says which of them this build implements.
func AnchorSources() []string {
	return []string{"arrival-time", "cmaf-ingest-tfdt", "temi", "smpte-timecode", "coordinated-external"}
}

// AnchorArrivalTime is ADR-0002's fallback: the anchor is a GOP-start IDR's
// wall-clock arrival, snapped to a grid boundary. It is the only source in the
// hierarchy that is not reproducible on another node — two NTP-synced packagers
// agree unless their arrival of the same IDR straddles a boundary, and then they
// differ by exactly one segment for the life of the anchor.
const AnchorArrivalTime = "arrival-time"

// SupportedAnchorSource is the one anchor source M1 implements. The others are
// declared, validated, and refused — a channel that asked for TEMI and silently
// got arrival-time anchoring would be a channel whose determinism claim is false.
//
// That the supported one is also the non-deterministic one is the whole reason
// ADR-0002 asks for a metric flagging it: every M1 channel carries the ±1-segment
// risk, so the series exists to say which channels stop carrying it as the
// in-stream sources land.
const SupportedAnchorSource = AnchorArrivalTime

// DeterministicAnchor reports whether an anchor source pins the grid to the same
// place on every node (ADR-0002), which is what decides whether a channel can
// participate in a byte-identical or dual-writer scenario.
//
// It is here rather than in internal/monitor because this package owns the anchor
// vocabulary, and a copy of the list there would be a second one to keep equal by
// eye. An unset source is not deterministic: nothing has said what pins the grid.
func DeterministicAnchor(source string) bool {
	return source != "" && source != AnchorArrivalTime
}

// InputNames lists a channel's inputs in a stable order, so a track set, a trace
// and a log line all agree about which input comes first.
func (c ChannelConfig) InputNames() []string {
	names := make([]string, 0, len(c.Inputs))
	for name := range c.Inputs {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

// ProjectedWindowBytes is roughly how much media one window of this channel is,
// summed over every declared track: the ladder's declared bandwidth times the
// window. It is what turns "a large window on a RAM-only node" from a mystery
// OOM into a startup warning (OPS-7).
//
// It is a projection and not a measurement, and the distinction is the reason it
// is safe to compute here at all. bandwidth is what the operator who built the
// ladder declared, not what the encoder is sending — the manifest already treats
// it that way — so this number is wrong by however wrong that declaration is.
// That is fine for the one thing it is for: an operator who has asked a node
// with 8 GiB to hold 40 GiB of ring does not need the estimate to be within 10%
// to want to know.
//
// Zero is returned for a channel with no declared tracks, which is a channel
// whose ring size nothing can be said about rather than a channel that needs no
// RAM.
func (c ChannelConfig) ProjectedWindowBytes() int64 {
	var bitsPerSecond int64
	for _, name := range c.InputNames() {
		for _, track := range c.Inputs[name].Tracks {
			bitsPerSecond += int64(track.Bandwidth)
		}
	}
	if bitsPerSecond <= 0 {
		return 0
	}
	return bitsPerSecond / 8 * int64(c.Window.Duration().Seconds())
}

// Hash is the whole restart decision. Reconcile compares the hash of a channel's
// old and new configuration: equal means untouched and unnotified, different
// means restart that channel and only that channel — which is how NFR-4's
// isolation claim becomes a diff rather than care.
//
// Every field is folded in explicitly, with its name, so that adding a field and
// forgetting to hash it is caught by the reflective test beside this file rather
// than by a channel that quietly ignores a configuration change.
func (c ChannelConfig) Hash() string {
	return c.hash(true)
}

// RestartHash is the same digest with the fields a running channel reads *live*
// left out, so that reconcile can tell "this edit needs the pipeline rebuilt"
// from "this edit is already in effect". Equal RestartHash with a changed Hash
// is the update case: nothing is torn down, and the channel's own record picks
// up the new snapshot.
//
// LiveFields is the whole difference and it is one field today — window. A field
// belongs there only if every consumer resolves it from config.Store per use;
// window qualifies because both of its consumers do (internal/output's
// channelWindow per request, internal/store's Retention per sweep) and it is
// the knob Phase 5 exists to make turnable.
//
// **The name is not MediaHash**, which is what the structure outline asked for,
// and the rename is the point rather than a preference. The question this
// answers is "does this edit need the pipeline rebuilt", and heartbeatInterval
// is not a media property but does need one — internal/channel's stages capture
// it at construction (stages.go), so an edit treated as an update would be an
// edit that silently did nothing. A hash named for media invites exactly that
// mistake, the same way ProducedThrough invited it against SegmentProduced: one
// word for two facts is how the next reader derives the wrong conclusion. What
// keeps this honest is not the name, though — it is that a new field is
// *restart-affecting by default*, because hash() folds everything in unless it
// is named in LiveFields, and the reflective test beside this file fails on a
// field neither hash covers.
func (c ChannelConfig) RestartHash() string {
	return c.hash(false)
}

// LiveFields names the ChannelConfig fields a running channel re-reads from the
// live snapshot, in the JSON spelling an operator sees. It is exported so the
// test that pins RestartHash against Hash can state the difference as data
// rather than as a second copy of the list.
func LiveFields() []string { return []string{"window"} }

func (c ChannelConfig) hash(includeLive bool) string {
	digest := sha256.New()
	// A hash.Hash never fails a write; the results are discarded explicitly
	// rather than silently.
	_, _ = fmt.Fprintf(digest, "template=%s\n", c.Template)
	_, _ = fmt.Fprintf(digest, "heartbeatInterval=%s\n", c.HeartbeatInterval)
	_, _ = fmt.Fprintf(digest, "segmentDuration=%s\n", c.SegmentDuration)
	_, _ = fmt.Fprintf(digest, "chunkDuration=%s\n", c.ChunkDuration)
	if includeLive {
		_, _ = fmt.Fprintf(digest, "window=%s\n", c.Window)
	}
	_, _ = fmt.Fprintf(digest, "startPolicy=%s\n", c.StartPolicy)
	_, _ = fmt.Fprintf(digest, "anchorSource=%s\n", c.AnchorSource)

	// The inputs are folded in name order, and every leaf of every one of them:
	// an address the hash ignored would be an operator moving a channel to a new
	// multicast group and watching nothing happen.
	for _, name := range c.InputNames() {
		input := c.Inputs[name]
		_, _ = fmt.Fprintf(digest, "input=%s transport=%s host=%s port=%d interface=%s sources=%v\n",
			name, input.Address.Transport, input.Address.Host, input.Address.Port,
			input.Address.Interface, input.Address.AllowSources)
		for _, track := range input.Tracks {
			pid := "any"
			if track.PID != nil {
				pid = fmt.Sprintf("%d", *track.PID)
			}
			_, _ = fmt.Fprintf(digest, "  track=%s kind=%s bandwidth=%d pid=%s codec=%s language=%s\n",
				track.Name, track.Kind, track.Bandwidth, pid, track.Codec, track.Language)
		}
	}
	return hex.EncodeToString(digest.Sum(nil))[:configHashLength]
}

// ChannelIDs lists the configured channels in a stable order, so that a
// snapshot, a trace, and an API body all agree about which channel comes first.
func (c *Config) ChannelIDs() []api.ChannelID {
	ids := make([]api.ChannelID, 0, len(c.Channels))
	for id := range c.Channels {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids
}

// applyTemplates resolves ADR-0011's template layer, in place, on the merged
// document and before validation: a channel that names a template gets the
// template's fields underneath its own.
//
// This is the same leaf-wise merge the precedence chain uses, one layer lower,
// rather than a CUE unification — for the same reason. Unification is
// commutative, so a template saying heartbeatInterval: "2s" and a channel saying
// "1s" would be a conflict instead of an override, and "a ChannelConfig is a
// template with overrides" would be false for every field a template made
// concrete. Resolving precedence first leaves CUE the job it is good at:
// checking one finished document.
func applyTemplates(document *ast.File) error {
	channels, ok := structAt(document.Decls, "channels")
	if !ok {
		return nil
	}
	templates, _ := structAt(document.Decls, "templates")

	var missing []FieldError
	for _, decl := range channels.Elts {
		field, ok := decl.(*ast.Field)
		if !ok {
			continue
		}
		name, ok := fieldKey(field)
		if !ok {
			continue
		}
		body, ok := field.Value.(*ast.StructLit)
		if !ok {
			continue
		}
		template, ok := templateName(body)
		if !ok {
			continue
		}

		definition, found := structAt(templates.Elts, template)
		if !found {
			missing = append(missing, FieldError{
				Path: "channels." + name + ".template",
				Msg:  fmt.Sprintf("no template named %q is defined", template),
			})
			continue
		}
		body.Elts = mergeDecls(definition.Elts, body.Elts)
	}

	if len(missing) > 0 {
		return &Error{Fields: missing}
	}
	return nil
}

// structAt finds the struct value of a named field among decls. A missing field,
// or one whose value is not a struct, reports false — the schema will say so far
// more clearly than this function could.
func structAt(decls []ast.Decl, name string) (*ast.StructLit, bool) {
	idx := indexOfField(decls, name)
	if idx < 0 {
		return &ast.StructLit{}, false
	}
	field, ok := decls[idx].(*ast.Field)
	if !ok {
		return &ast.StructLit{}, false
	}
	body, ok := field.Value.(*ast.StructLit)
	if !ok {
		return &ast.StructLit{}, false
	}
	return body, true
}

// templateName reads a channel's template: field, if it names one literally.
// Anything else — an expression, an interpolation — is left to the schema, which
// requires a concrete string.
func templateName(body *ast.StructLit) (string, bool) {
	idx := indexOfField(body.Elts, "template")
	if idx < 0 {
		return "", false
	}
	field, ok := body.Elts[idx].(*ast.Field)
	if !ok {
		return "", false
	}
	value, ok := field.Value.(*ast.BasicLit)
	if !ok || value.Kind != token.STRING {
		return "", false
	}
	name, err := literal.Unquote(value.Value)
	if err != nil {
		return "", false
	}
	return name, true
}
