package config

import (
	"bytes"
	"slices"
	"strconv"
	"strings"

	"cuelang.org/go/cue/ast"
	cueformat "cuelang.org/go/cue/format"
	"cuelang.org/go/cue/parser"
	"cuelang.org/go/cue/token"
)

// Expression is one field of a member's declaration whose text is not a
// literal: where it sits in the member, and the text declared there.
type Expression struct {
	// Path is the field's keys from the member down; an element of a list is
	// its index, in decimal.
	Path []string
	Text string
}

// Expressions lists the fields of a member's declared body, the text
// DeclaredChannel or DeclaredTemplate returns, whose value is an expression
// rather than a literal (dev-1547): a reference, an interpolation, arithmetic, a
// disjunction. The node runs what such a field evaluates to, and the declared
// text does not show it. A struct or a list is walked into, so a literal within
// one is not listed. A hidden field or a definition is not configuration and
// has no value the node runs, so it is skipped with what it holds.
func Expressions(body []byte) ([]Expression, error) {
	member, err := parser.ParseExpr("member", body)
	if err != nil {
		return nil, validationError(err)
	}
	var out []Expression
	var walk func(path []string, value ast.Expr) error
	walk = func(path []string, value ast.Expr) error {
		switch v := value.(type) {
		case *ast.StructLit:
			for _, decl := range v.Elts {
				field, ok := decl.(*ast.Field)
				if !ok {
					continue
				}
				name, ident, err := ast.LabelName(field.Label)
				if err != nil || ident && (strings.HasPrefix(name, "_") || strings.HasPrefix(name, "#")) {
					continue
				}
				if err := walk(append(slices.Clip(path), name), field.Value); err != nil {
					return err
				}
			}
			return nil
		case *ast.ListLit:
			for i, element := range v.Elts {
				if err := walk(append(slices.Clip(path), strconv.Itoa(i)), element); err != nil {
					return err
				}
			}
			return nil
		case *ast.BasicLit:
			return nil
		case *ast.UnaryExpr:
			if _, literal := v.X.(*ast.BasicLit); literal && (v.Op == token.SUB || v.Op == token.ADD) {
				return nil
			}
		}
		text, err := cueformat.Node(value)
		if err != nil {
			return err
		}
		out = append(out, Expression{Path: path, Text: string(bytes.TrimSpace(text))})
		return nil
	}
	return out, walk(nil, member)
}
