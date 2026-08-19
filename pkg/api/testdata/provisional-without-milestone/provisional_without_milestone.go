// Package fixture is a freeze-convention fixture; see compliant/.
package fixture

// Provisional budgets a refactor to no particular time, which is how a
// provisional interface becomes a permanent one.
//
// Stability: provisional
//
// Refactor budget: later, once we know more.
type Provisional interface{ Do() }
