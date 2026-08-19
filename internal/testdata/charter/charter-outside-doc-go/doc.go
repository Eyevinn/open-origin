// Package fixture owns nothing real: it is a charter the rule accepts, kept so
// that "reports nothing, ever" cannot pass for a working checker.
//
// It does not own any behaviour, and it is never compiled — testdata is invisible
// to the go tool.
//
// Governed by: NFR-11, MON-7; ADR-0011.
//
// Vocabulary (CONTEXT.md): "ChannelConfig" is the operator's document — never
// "profile", never "settings".
package fixture
