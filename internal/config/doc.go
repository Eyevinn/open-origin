// Package config owns the operator-authored config plane (ADR-0011): the CUE
// schema, the precedence chain, apply-time validation, the immutable decoded
// snapshot, the effective-config rendering an operator reads back, and the one
// file a node is allowed to write that rendering's source back to. It is the
// only package that imports cuelang — the same boundary discipline pkg/api gets,
// for the same reason: one package absorbs a large dependency so the other
// twenty do not (MON-7, NFR-10).
//
// The write half is a Document (document.go), and it owns three things the read
// half does not: which source in a precedence chain a node may write — a
// chain-level fact and deliberately not a schema field — what bytes go into it
// (the operator's own document with an edit staged into it, never the effective
// rendering, which has every default materialised and every template already
// merged into the channels that named it), and how those bytes reach the disk
// without a torn read. Staging is text in and text out, so no cue/ast type
// reaches an exported signature and cuelang stays inside this package.
//
// It does not own what the configuration describes. It never binds a listener,
// starts a channel, or decides that a change means a restart: it produces a
// validated snapshot and a generation stamp, and internal/hub and internal/output
// decide what to do about them. It also does not own secret *values* — a secret
// enters as a #SecretRef and stays a reference (OPS-5, DRM-8). Nor does it own
// the transaction around a write: it hands back a rendered document and the
// chain to validate it through, and internal/monitor decides what an If-Match
// means and when to call WriteDocument. Load itself never writes.
//
// Governed by: MON-7, MON-9, MON-16, OPS-5, NFR-10, HA-1; ADR-0011, ADR-0013.
//
// Vocabulary (CONTEXT.md): "ChannelConfig" is the operator-authored, control-plane
// document — never "configuration" unqualified, never "profile", never
// "settings". The media-plane "Configuration" (configID, the packaging identity
// of ADR-0004) has no representation in this package at all; ADR-0011's collision
// guard is the reason the two words must not be traded for each other here.
package config
