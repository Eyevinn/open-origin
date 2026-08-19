// Package config owns the operator-authored config plane (ADR-0011): the CUE
// schema, the precedence chain, apply-time validation, the immutable decoded
// snapshot, and the effective-config rendering an operator reads back. It is the
// only package that imports cuelang — the same boundary discipline pkg/api gets,
// for the same reason: one package absorbs a large dependency so the other
// twenty do not (MON-7, NFR-10).
//
// It does not own what the configuration describes. It never binds a listener,
// starts a channel, or decides that a change means a restart: it produces a
// validated snapshot and a generation stamp, and internal/hub and internal/output
// decide what to do about them. It also does not own secret *values* — a secret
// enters as a #SecretRef and stays a reference (OPS-5, DRM-8).
//
// Governed by: MON-7, MON-9, OPS-5, NFR-10, HA-1; ADR-0011, ADR-0013.
//
// Vocabulary (CONTEXT.md): "ChannelConfig" is the operator-authored, control-plane
// document — never "configuration" unqualified, never "profile", never
// "settings". The media-plane "Configuration" (configID, the packaging identity
// of ADR-0004) has no representation in this package at all; ADR-0011's collision
// guard is the reason the two words must not be traded for each other here.
package config
