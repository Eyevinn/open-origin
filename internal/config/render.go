package config

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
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
//
// There is no redaction pass here, and that is a property of the schema rather
// than an oversight: a secret can only enter as a #SecretRef (OPS-5), so the
// effective rendering shows where a secret comes from and never holds a value
// to hide. The first field a later milestone accepts inline is where a
// redaction walk comes back.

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

// ETag is a strong entity tag over both values GET /api/config returns — the
// generation, and the effective configuration under it. Those are the two
// members of internal/monitor's configResponse, and hashing both is what makes
// it impossible for the tag and the body to describe different values.
//
// An earlier draft hashed EffectiveJSON() alone and its comment called those
// "the exact bytes GET /api/config returns". They are one member of an
// envelope, so a reload that moved only the generation produced a second
// representation under the same strong tag — which is the one thing a strong
// tag promises cannot happen.
//
// The pair is hashed rather than the encoded response body, which keeps the
// encoder's indentation out of the resource's identity while preserving the
// property that matters: the body is a pure function of the pair, so the tag
// moves exactly when the body moves. The generation goes first as eight
// big-endian bytes, so no pair can collide with another by where its members
// meet.
//
// It is strong (no W/ prefix) because it is byte-exact: the JSON comes from one
// validated CUE value through one encoder, so two loads of the same document at
// the same generation produce the same bytes and therefore the same tag, and a
// one-field edit produces a different one.
//
// It is a fact about the *loaded* generation, not about the file on disk. An
// out-of-band edit that no one has reapplied moves neither member, so it does
// not move the tag. That is the correct meaning for an If-Match on a
// transaction against the running node, and it is deliberately not a guard
// against a file someone edited behind the process's back; closing that hole is
// a separate comparison against Document.Original().
func (c *Config) ETag(generation uint64) string {
	sum := sha256.New()
	var member [8]byte
	binary.BigEndian.PutUint64(member[:], generation)
	sum.Write(member[:])
	sum.Write(c.effectiveJSON)
	return `"` + hex.EncodeToString(sum.Sum(nil)) + `"`
}
