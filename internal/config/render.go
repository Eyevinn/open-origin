package config

import (
	"bytes"
	"encoding/json"
	"fmt"

	"cuelang.org/go/cue"
	"cuelang.org/go/cue/ast"
	cueformat "cuelang.org/go/cue/format"
)

// The effective configuration is rendered from the validated CUE value rather
// than re-marshaled from the Go structs. That is the whole point of keeping CUE
// in the process: what an operator reads back is what the evaluator resolved —
// built-in defaults, every layer of the precedence chain, and (from the next
// milestone) template unification — instead of a second rendering that can
// disagree with the first.

// redactedPlaceholder is what a secret-bearing field renders as. It is not a
// value a schema would accept, so a redacted rendering cannot be fed back in and
// mistaken for the real document.
const redactedPlaceholder = "<redacted>"

// secretAttribute marks a field whose value must never leave the process
// (OPS-5). At M0 nothing carries it: a secret enters as a #SecretRef, so the
// effective rendering shows the reference and there is no value to hide. The
// marker exists for the first field that cannot be a reference — a DRM or
// archive credential a later milestone accepts inline — so that redaction is a
// property of the config boundary rather than a rule each new field remembers.
const secretAttribute = "secret"

// syntaxOptions are the options every rendering uses. They are listed in one
// place because the CUE text and the JSON must describe the same value: a
// difference here would be a difference between what an operator reads and what
// the control API reports.
func syntaxOptions() []cue.Option {
	return []cue.Option{
		cue.Final(),            // defaults resolved: show what the process runs
		cue.Concrete(true),     // no constraints left over
		cue.Definitions(false), // #Config itself is not configuration
		cue.Hidden(false),
		cue.Optional(false),
		cue.Docs(false),
		cue.Attributes(false),
	}
}

// redact returns v with every @secret()-marked field replaced by a placeholder.
// The context is passed in rather than taken from v: a value does not reliably
// know which context it belongs to once values have been combined.
func redact(ctx *cue.Context, v cue.Value) (cue.Value, error) {
	options := append(syntaxOptions(), cue.Attributes(true))
	node := v.Syntax(options...)

	expr, ok := node.(ast.Expr)
	if !ok {
		return cue.Value{}, fmt.Errorf("config: rendering: expected an expression, got %T", node)
	}
	ast.Walk(expr, redactField, nil)

	redacted := ctx.BuildExpr(expr)
	if err := redacted.Err(); err != nil {
		return cue.Value{}, fmt.Errorf("config: rebuilding the redacted configuration: %w", err)
	}
	return redacted, nil
}

// redactField is the ast.Walk callback: it replaces the value of any field
// carrying @secret() and keeps walking, since a secret may sit at any depth.
func redactField(n ast.Node) bool {
	field, ok := n.(*ast.Field)
	if !ok {
		return true
	}
	for _, attr := range field.Attrs {
		if key, _ := attr.Split(); key == secretAttribute {
			field.Value = ast.NewString(redactedPlaceholder)
			field.Attrs = nil
			return false
		}
	}
	return true
}

// format renders a value as CUE text: the operator-facing effective
// configuration, and the golden surface the config test cases assert on.
func format(v cue.Value) ([]byte, error) {
	node := v.Syntax(syntaxOptions()...)

	// A struct renders as a file, not as a braced literal: the effective
	// configuration should read like a configuration file, because that is what
	// an operator would paste back.
	if s, ok := node.(*ast.StructLit); ok {
		node = &ast.File{Decls: s.Elts}
	}

	out, err := cueformat.Node(node, cueformat.Simplify())
	if err != nil {
		return nil, fmt.Errorf("config: formatting the effective configuration: %w", err)
	}
	return out, nil
}

// marshalJSON renders the same value as compact JSON for the control API. The
// caller indents the whole response, so the embedded document indents with it.
func marshalJSON(v cue.Value) ([]byte, error) {
	out, err := v.MarshalJSON()
	if err != nil {
		return nil, fmt.Errorf("config: encoding the effective configuration as JSON: %w", err)
	}
	// MarshalJSON already emits compact JSON; compacting again costs nothing and
	// makes the guarantee local rather than inherited.
	var buf bytes.Buffer
	if err := json.Compact(&buf, out); err != nil {
		return nil, fmt.Errorf("config: compacting the effective configuration: %w", err)
	}
	return buf.Bytes(), nil
}
