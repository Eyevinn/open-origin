// Package fixture is a freeze-convention fixture; see compliant/.
package fixture

// Provisional is marked provisional with no budget, which makes "provisional"
// mean "unfinished" rather than "planned work".
//
// Stability: provisional
type Provisional interface{ Do() }
