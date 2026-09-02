// Package output owns the delivery edge: the two HTTP listeners, their timeouts
// and graceful drain, and the OutputWriter implementations that decide protocol
// shape. It is where chunked transfer, LL availability, and abuse protection
// live (OUT-3, OUT-4, NFR-13, SEC-1).
//
// It is also where a renderer registers itself. api.RenderManifest is a
// dispatcher in a package that may not import internal/dash or internal/hls, so
// a renderer package names it from an init instead, and this package holds the
// routes that dispatch through it. Which renderers a build answers for is
// therefore a property of the composition root's imports rather than of this
// package, and cmd/fluxpackr goldens the list for that reason.
//
// It does not own where bytes live. The writer decides when a segment begins and
// what a boundary means; internal/store decides keys, tiers, and eviction. The
// one position it materialises rather than fetches is a past filler span, which
// nothing stored (ARC-2) and which filler.go regenerates from the log the same
// way a manifest is rendered from it. Nor
// does it own the control surface: /healthz, /readyz, /metrics and /api/* belong
// to internal/monitor, and this package's contribution to SEC-1 is structural —
// it hands each server its own handler, so a control route cannot reach the
// public port by being registered in the wrong place.
//
// Nor does it own view time. A manifest is rendered at an instant the caller
// states — api.ManifestInput.NowMS — and a renderer here reads no clock, which
// is what makes the live tail and a catch-up window over the same Interval
// byte-identical by construction (ARC-3, OUT-6, NFR-5).
//
// Governed by: OUT-1..9, SEC-1, NFR-13, MON-2, ARC-4; ADR-0004, ADR-0009.
//
// Vocabulary (CONTEXT.md): a DASH "period" is a *rendering* of a media
// Configuration and belongs only to manifest code — the underlying span is an
// "Interval", never a "period", "session", or "segment". "Filler span" — never
// "gap" (it is filled, not a hole) and never "slate" (slate is the content).
// The two listeners are "public delivery" and "control"; neither is "the server".
package output
