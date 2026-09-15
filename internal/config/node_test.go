package config

import (
	"slices"
	"strings"
	"testing"

	"cuelang.org/go/cue"
	"cuelang.org/go/cue/cuecontext"
)

// This file closes two ways a node config can compile clean and still be
// silently wrong at runtime: a role the schema permits but ADR-0013's
// NodeRoles() list has not caught up to (internal/hub then admits nothing for
// it, with no reason anyone can read), and a restart/sizing field an operator
// never set that resolves to a zero value instead of a built-in default. Both
// are "the document is valid CUE, the node just doesn't do anything" gaps,
// which is why they are grouped here rather than left to `Load` succeeding.

// TestNodeRolesMatchTheSchema closes the one drift this package can create for
// internal/hub. The admission gate turns a role into behavior — a view node
// admits no channels — and it does that by matching on the role it was given. A
// role added to the schema and not to NodeRoles would therefore be admitted by
// nobody and refused with no reason anyone can read, which is the failure mode
// ADR-0013's role split exists to prevent.
func TestNodeRolesMatchTheSchema(t *testing.T) {
	ctx := cuecontext.New()
	schema, err := loadSchema(ctx)
	if err != nil {
		t.Fatalf("loading the schema: %v", err)
	}

	role := schema.LookupPath(cue.ParsePath("node.role"))
	if err := role.Err(); err != nil {
		t.Fatalf("the schema has no node.role: %v", err)
	}
	op, branches := role.Expr()
	if op != cue.OrOp {
		t.Fatalf("node.role is a %v, not a disjunction of the permitted roles", op)
	}

	fromSchema := make([]string, 0, len(branches))
	for _, branch := range branches {
		name, strErr := branch.String()
		if strErr != nil {
			t.Fatalf("node.role has a non-string branch %v: %v", branch, strErr)
		}
		fromSchema = append(fromSchema, name)
	}

	if got := NodeRoles(); !slices.Equal(got, fromSchema) {
		t.Errorf("NodeRoles() = %v, but the schema permits %v;\n"+
			"update whichever is wrong — internal/hub decides what a role does from this list",
			got, fromSchema)
	}
}

// TestEveryPermittedRoleLoads keeps the list above from being right about names
// and wrong about acceptance.
func TestEveryPermittedRoleLoads(t *testing.T) {
	for _, role := range NodeRoles() {
		t.Run(role, func(t *testing.T) {
			cfg, err := Load(FromBytes("config.cue", []byte("node: role: \""+role+"\"\n")))
			if err != nil {
				t.Fatalf("role %q does not load: %v", role, err)
			}
			if cfg.Node.Role != role {
				t.Errorf("decoded role = %q, want %q", cfg.Node.Role, role)
			}
		})
	}
}

func TestAnUnknownRoleIsRejectedByName(t *testing.T) {
	_, err := Load(FromBytes("config.cue", []byte("node: role: \"edge\"\n")))
	if err == nil {
		t.Fatal("an unknown node role was accepted")
	}
	if !strings.Contains(err.Error(), "node.role") {
		t.Errorf("the error does not name the field: %v", err)
	}
}

// TestTheRestartPolicyHasBuiltInValues: supervision has to work on a node whose
// operator never heard of a backoff, so every field of the policy is answered by
// the built-in layer.
func TestTheRestartPolicyHasBuiltInValues(t *testing.T) {
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	policy := cfg.Node.Restart
	for name, got := range map[string]string{
		"base":      policy.Base.String(),
		"cap":       policy.Cap.String(),
		"stableFor": policy.StableFor.String(),
		"window":    policy.Window.String(),
	} {
		if got == "0s" {
			t.Errorf("node.restart.%s has no built-in value", name)
		}
	}
	if policy.Factor < 1 {
		t.Errorf("node.restart.factor = %v, want at least 1", policy.Factor)
	}
	if policy.MaxIn <= 0 {
		t.Errorf("node.restart.maxIn = %d, want a positive storm limit", policy.MaxIn)
	}
	if cfg.Node.MaxChannels <= 0 {
		t.Errorf("node.maxChannels = %d, want a positive capacity", cfg.Node.MaxChannels)
	}
	if cfg.Node.MaxUnits <= 0 {
		t.Errorf("node.maxUnits = %d, want a positive budget", cfg.Node.MaxUnits)
	}
}

// TestASizingOfZeroIsRejected: maxChannels: 0 would be a node that admits
// nothing while looking configured, which is the kind of quiet outage the
// schema is there to refuse.
func TestASizingOfZeroIsRejected(t *testing.T) {
	if _, err := Load(FromBytes("config.cue", []byte("node: maxChannels: 0\n"))); err == nil {
		t.Fatal("node.maxChannels: 0 was accepted")
	}
}

// TestABudgetOfZeroIsRejected is the same refusal for the second gate. A
// maxUnits of 0 admits no channel at all — every channel weighs at least the
// per-channel floor — so it is the same quiet outage written in the other
// gate's units.
func TestABudgetOfZeroIsRejected(t *testing.T) {
	if _, err := Load(FromBytes("config.cue", []byte("node: maxUnits: 0\n"))); err == nil {
		t.Fatal("node.maxUnits: 0 was accepted")
	}
}
