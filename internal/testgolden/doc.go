// Package testgolden is the byte-oriented golden-file harness every open-origin
// test surface asserts through (NFR-5). It owns the fixture layout, the -update
// discipline, and the diff rendering.
//
// It does not own determinism: a golden test is only reproducible because the
// code under test took an injected timing.Clock and, on view surfaces, an
// explicit NowMS. This package will not freeze time for you.
//
// Two properties are deliberate and load-bearing:
//
//   - Assert takes []byte, never a string or a struct. M1's fMP4 box diffs then
//     need a better renderer, not a different harness.
//   - -update rewrites the fixtures and then fails the run, so a CI job that
//     accidentally passes -update cannot go green against expectations it just
//     rewrote.
//
// Governed by: NFR-5, PKG-15, MON-7; the M0 golden-harness deliverable.
//
// The workflow is: write the fixture directory, run the test, run it once with
// -update, read the diff in the failure output, commit the fixture.
//
// Vocabulary (CONTEXT.md): a fixture name is an identifier. A golden directory
// or file that says "period", "gap", or "profile" where the domain says
// "Interval", "filler span", or "Configuration" spreads the wrong word into
// every failure message and every review of that surface, so the *avoid* lists
// apply here exactly as they do in production code. What this package holds are
// "golden" fixtures — not "snapshots", which names a third-party library's
// workflow this repository deliberately does not use.
package testgolden
