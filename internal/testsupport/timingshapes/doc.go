// Package timingshapes is the timing oracle's shape generator (epic #1254, task
// #1256): feeds an encoder, or a ladder of them, could send, described as data and
// rendered as the []api.MediaUnit the anchoring stage reads, each unit beside the
// frame it is and its offset from that frame's slot on the lattice.
//
// It owns three things. The bounded families (Bounded): the cut rule's exhaustive
// check of 2026-10-26 (jitter, step and hole, 122,353 shapes), ported unchanged
// from the study's evidence directory by decision 23. The fuzzed families (Fuzz):
// frame rate, GOP, d, grid phase, jitter, steps, holes, ladders and the arrival
// order within one sibling instant, drawn from a seeded math/rand source. And the
// named shapes (Named): one per defect a fixing task proved with its own row, and
// the oracle's own (the RTMP and OBS millisecond clocks, the camera) and the
// shapes of the open defects the oracle carries as expected red. It also owns
// what the three packages that hold laws all read (user, 2026-10-28 and
// 2026-10-29 on #1256): Outside, whether the input contract covers a feed,
// read off what the feed sent, where the domains of laws 1a, 1b, 4, 5 and 8
// start; and the expected-red list
// (ExpectedRed), each class an input predicate tied to its open issue, with
// the Tally every law counts its shapes on.
//
// It does not own the laws, the stage's options or any verdict: the laws live
// beside the code each reads, internal/timing's oracle_test.go over the stage,
// internal/packager's identity_test.go over the fragments and internal/hls's
// extinf_law_test.go over the playlist, and each builds its own options from a
// Feed's numbers. It is a non-test package under internal/testsupport because
// both internal/timing's tests and internal/packager's need it: a package timing
// test cannot import a package that imports internal/timing, and
// internal/packager cannot import internal/timing's _test.go builders. So this
// package imports pkg/api and the standard library, and nothing else.
//
// Governed by: TIME-1, TIME-3, TIME-5, TIME-8 (the laws the shapes feed, as the
// epic's plan traces them); NFR-7 (the 1,000-shape budget runs in `make test`,
// the 100,000-shape one only under ORACLE_SHAPES).
//
// Vocabulary (CONTEXT.md): a Feed is what a source sent, not a Configuration or
// an Interval, which are the stage's to open; a leg is one rendition of a ladder,
// and the reference is the leg declared ReferenceVideo. "Lattice" is the source's
// own frame slots, n frames of the declared rate after its first timestamp; an
// offset is a timestamp's distance from its slot. Jitter, jump, step and gap are
// CONTEXT.md's words, in REQUIREMENTS.md's sense (TIME-8 and the DEMUX-10 note;
// decisions 7, 11, 19): jitter is an offset of no more than half a frame that
// does not last, a jump one under half a frame that does, a step a frame more
// than half a frame off the lattice, and a gap frames never sent while the next
// sits on the lattice. A Feed's Step is a shift that lasts, of any size, so it
// shapes a jump or a step; its Hole is a gap.
package timingshapes
