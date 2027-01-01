// Package ads owns what an SCTE-35 cue says: reading a splice_info_section
// (AD-1), and projecting the cues a channel's timeline holds onto the breaks a
// manifest states at an instant.
//
// The projection is one function (Breaks) because both renderers, and the sink
// that decides whether a cue is worth a row, have to agree on which cue ends
// which break, which one repeats another and which one is cancelled. It is a pure
// function of the events and the instant, so two nodes and a replayed log give
// one answer (ARC-3, HA-4).
//
// It does not own how a section arrives (internal/demux delivers it raw), where
// its splice point falls on the grid (internal/channel maps it with the anchor of
// the unit it rode on), or how a protocol writes a break (internal/hls,
// internal/dash). It moves no segment boundary, resolves no ad, and never makes a
// cue: a cue comes from the upstream stream or not at all.
//
// Governed by: AD-1, AD-3, AD-4, ARC-3, HA-4, ING-12, PKG-14.
//
// Vocabulary (CONTEXT.md): a "break" is an out point and its in point. "Program
// Start" and "Program End" are SCTE-35's own names and keep its spelling; an EPG
// entry is a "Programme", which this package does not handle.
package ads
