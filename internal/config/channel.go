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
	digest := sha256.New()
	// A hash.Hash never fails a write; the results are discarded explicitly
	// rather than silently.
	_, _ = fmt.Fprintf(digest, "template=%s\n", c.Template)
	_, _ = fmt.Fprintf(digest, "heartbeatInterval=%s\n", c.HeartbeatInterval)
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
