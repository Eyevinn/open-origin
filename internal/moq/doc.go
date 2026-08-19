// Package moq owns the Media over QUIC edge: publishing CMAF chunks as CMSF
// objects, the MSF JSON catalog and its track bindings, LOCMAF alternate tracks
// with their shared init list, and — later — the subscribe path that makes MoQ
// an ingest transport as well as an output (MOQ-1..5, ING-9).
//
// The mapping it rests on is already in the domain rather than in this package:
// track maps to track, group to segment, object to chunk, and a group ID is the
// grid position that is also the segment number and the storage key. That is why
// MoQ is additive to Architecture B rather than a second pipeline — the internal
// naming was chosen MoQ-shaped from the start (ADR-0001, TIME-1, TIME-7).
//
// It does not own a second media time model. A group ID is computed from the
// same grid arithmetic internal/timing owns; a formula reimplemented here would
// be a second source of truth for the one number the whole design turns on. It
// does not own the segments either — a published object is a read of
// internal/store's bytes, never a re-fragmentation — and encryption survives the
// CMAF-to-LOCMAF round trip untouched, so nothing here decrypts or re-encrypts
// (MOQ-3).
//
// The transport dependencies live here and nowhere else. quic-go, moqtransport,
// and the webtransport fork are volatile enough that NFR-10's wrap rule applies
// with force: their types must not reach past this package's boundary.
//
// Governed by: MOQ-1..5, ING-9, TIME-1, TIME-7, ARC-1, NFR-7, NFR-10; ADR-0001,
// ADR-0004.
//
// Vocabulary (CONTEXT.md): a group ID is a position on the "wall-clock grid" —
// never a "segment index" and never a "sequence number", even though the MoQ
// specifications use the latter for their own counters. A "Configuration" is the
// media one (configID); a catalog update at a configuration change is not a
// "profile" change. The published format is "Conditioned CMAF" — never "our
// fMP4" and never a "mezzanine".
package moq
