// Package fixture is a freeze-convention fixture; see compliant/. It holds one
// type of each posture, so the checker must accept both, and the signature pin
// and the generated page must tell them apart.
package fixture

// Frozen is a well-formed frozen type.
//
// Stability: frozen
//
// Designed against: OUT-4 (chunk-append + segment-complete).
type Frozen struct{ Bytes []byte }

// Provisional is a well-formed provisional type, one a later milestone may
// still reshape.
//
// Stability: provisional
//
// Designed against: ARC-1 (tiered store).
type Provisional struct{ Tier string }
