// The three readings of "ready" are node, strict and freshness (MON-14). "any"
// is what node already is, spelt the way a load-balancer manual spells it, and
// accepting it would make the one setting that decides whether this node stays
// in rotation depend on the schema guessing what an operator meant.
readiness: policy: "any"
