// Package ads owns what a cue means: SCTE-35 decoding over scte35-go with the
// 2023r1 segmentation taxonomy, wrap-aware snapping of a splice PTS to a
// GOP-aligned point on the grid, break scheduling including the wall-clock
// periodic form, server-guided ad insertion — pod selection, session steering,
// impression beacons — the VAST/VMAP client and its creative normalization, the
// FAST scheduler seam that writes a virtual channel's future timeline, and
// blackout and program-boundary enforcement (AD-1..12, ADR-0006).
//
// It does not own how a break is rendered. Whether a break becomes an
// Alternative-MPD replace event, an HLS interstitial, an EventStream entry, or a
// period split is internal/dash's and internal/hls's decision from the cue this
// package resolved; the default is that the main timeline is not split at all
// (PKG-14). It does not own the timeline store — a resolved cue is an event
// internal/timeline appends — and it does not own the media: an ad pod is
// conditioned content in the archive like anything else.
//
// One privacy rule is this package's alone to keep, because it is the only one
// holding a session identity: session IDs, UPIDs, and client addresses are never
// emitted as Prometheus labels, and ad-session and beacon data carry a stated
// retention (MON-12, NFR-12).
//
// Governed by: AD-1..12, PKG-14, ARC-3, ARC-4, DEMUX-7, DEMUX-12, MON-12,
// MON-13, NFR-12; ADR-0006, ADR-0007.
//
// Vocabulary (CONTEXT.md): three senses of "event" meet in this package and must
// stay apart. A CONTEXT.md "Event" is a semantic scheduled span of the channel
// (a football match); an api.TimelineEvent is a record in the log; a DASH
// EventStream entry and an emsg box are manifest constructs. Name which one is
// meant, every time. A "Program" is an EPG entry — never a "show" or an "asset";
// a "Virtual (FAST) channel" is a scheduled timeline presented live — never a
// "playlist channel" or a "loop"; and the span an ad break sits inside is an
// "Interval", never a "period" outside manifest code.
package ads
