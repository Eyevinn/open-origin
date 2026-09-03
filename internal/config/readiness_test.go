package config

import (
	"slices"
	"testing"

	"cuelang.org/go/cue"
	"cuelang.org/go/cue/cuecontext"
)

// TestReadinessPoliciesMatchTheSchema closes the drift this package can create
// for internal/monitor, which turns a policy into a quantifier over the channel
// set. A policy added to the schema and not to ReadinessPolicies would validate,
// load, and then be read by a handler that has never heard of it — and the
// failure would be a node answering /readyz under a rule nobody chose.
func TestReadinessPoliciesMatchTheSchema(t *testing.T) {
	ctx := cuecontext.New()
	schema, err := loadSchema(ctx)
	if err != nil {
		t.Fatalf("loading the schema: %v", err)
	}

	policy := schema.LookupPath(cue.ParsePath("readiness.policy"))
	if err := policy.Err(); err != nil {
		t.Fatalf("the schema has no readiness.policy: %v", err)
	}
	op, branches := policy.Expr()
	if op != cue.OrOp {
		t.Fatalf("readiness.policy is a %v, not a disjunction of the permitted policies", op)
	}

	fromSchema := make([]string, 0, len(branches))
	for _, branch := range branches {
		name, strErr := branch.String()
		if strErr != nil {
			t.Fatalf("readiness.policy has a non-string branch %v: %v", branch, strErr)
		}
		fromSchema = append(fromSchema, name)
	}

	if got := ReadinessPolicies(); !slices.Equal(got, fromSchema) {
		t.Errorf("ReadinessPolicies() = %v, but the schema permits %v;\n"+
			"update whichever is wrong — internal/monitor decides what /readyz means from this list",
			got, fromSchema)
	}
}

// TestEveryPermittedPolicyLoads keeps the list above from being right about
// names and wrong about acceptance.
func TestEveryPermittedPolicyLoads(t *testing.T) {
	for _, policy := range ReadinessPolicies() {
		t.Run(policy, func(t *testing.T) {
			cfg, err := Load(FromBytes("config.cue", []byte("readiness: policy: \""+policy+"\"\n")))
			if err != nil {
				t.Fatalf("policy %q does not load: %v", policy, err)
			}
			if cfg.Readiness.Policy != policy {
				t.Errorf("decoded policy = %q, want %q", cfg.Readiness.Policy, policy)
			}
		})
	}
}

// TestReadinessHasBuiltInValues: a node whose operator never heard of a
// readiness policy still has to answer /readyz, and it has to answer it under
// the reading A-1 argues for rather than under a zero value.
func TestReadinessHasBuiltInValues(t *testing.T) {
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got := cfg.Readiness.Policy; got != ReadinessPolicyNode {
		t.Errorf("built-in readiness.policy = %q, want %q", got, ReadinessPolicyNode)
	}
	if got := cfg.Readiness.FreshnessBound.Duration(); got <= 0 {
		t.Errorf("built-in readiness.freshnessBound = %s, want a positive bound", got)
	}
}
