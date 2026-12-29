package main

import (
	"testing"

	"github.com/Eyevinn/open-origin/internal/testsupport"
)

// This file is the composition root's guard on itself, and it exists because
// the hermetic gate did not describe the root at all.
//
// The exposure was measured before it was chosen (dev-188). At that time serve and
// the helpers it calls assemble **78 option fields across 12 structs**. Each
// one was dropped in turn and the whole suite re-run: 9 were caught by a test,
// 4 by nothing but an unused-variable compile error — which is not a guard but
// the accident that the local had no second reader, and goes away the day it
// gets one — and **65 by nothing at all**. `Describe: channel.DescribeInputs`,
// the line dev-166 added so /api/streams reports what a channel actually ingests,
// was one of the 65, and removing it is still what filed this issue.
//
// The nine that were covered all came from the two places an earlier instance
// of this same class had already forced open: newOrigin, extracted for dev-15, and
// the three contribution doors, extracted so their credentials could be tested.
// That is the argument against closing this by decomposing further. Two rounds
// of decomposition, each written to close a real defect, bought coverage of
// nine fields out of seventy-eight, and left holes inside the very helpers they
// created (OriginOptions.Window, SRTDoorOptions.Declares). A third round would
// buy a third handful and rot at the same rate, because a value assertion has
// to be written once per field and rewritten whenever the field's meaning moves.
//
// So this is a **completeness** guard rather than a value guard, and it is the
// third shape the issue named. It asserts that the root sets every field of
// every option struct it builds — not that it sets them correctly. That is a
// weaker claim about each field and a much stronger claim about the set: it
// covers all 78 at once, it covers a 79th the day someone adds a field to
// hub.Options and forgets the root, and it needs no edit when a field's value
// changes. What it deliberately does not do is guess at meaning; the fields it
// cannot require are listed in deliberatelyZero with the reason, so an
// exception is a sentence a reviewer reads rather than a silence.
//
// The walk itself is testsupport.Wiring, and it is there rather than here
// because dev-205 measured the same class one level below this file's reach: the
// guard covered cmd/open-origin only, and internal/channel assembles the source,
// the sink, the anchoring stage, the packager and the writer with nothing
// watching any of it. The lists below are this package's; everything that reads
// source is shared. testsupport.Wiring's own header is where the machinery's
// limits are written down.

// alsoWired names the wiring-shaped literals the root builds that do not carry
// the Options suffix. They are written down because the suffix rule is what
// keeps this test from also demanding every field of every value type the root
// ever constructs — store.Retention, output.SlateSource, ingest.ERTMPKey — most
// of which are deliberately partial and none of which are wiring.
//
//   - supervision is the drain's half of the root: eleven fields, none of them
//     covered by anything before this test, and a dropped one is a phase of
//     NFR-13's shutdown that silently does not run.
//   - preview.Budget, ingest.Limits and ingest.CMAFIngestAuth are option
//     structs nested inside the three above them; a field lost there is lost
//     exactly as quietly.
var alsoWired = map[string]bool{
	"supervision":           true,
	"preview.Budget":        true,
	"ingest.Limits":         true,
	"ingest.CMAFIngestAuth": true,
}

// mustBeWired is the vacuity guard. Discovery is what makes this test outlive
// the shape of serve.go, and discovery that silently finds nothing is a green
// test that asserts nothing — the exact failure mode this file was written
// about. These are the structs whose absence means the walk stopped working,
// not that the root stopped building them.
var mustBeWired = []string{
	"hub.Options",
	"channel.Options",
	"monitor.Options",
	"output.BindOptions",
	"output.OriginOptions",
	"store.Options",
	"preview.Options",
	"supervision",
}

// deliberatelyZero are the fields the root is not required to set, each with the
// reason. An entry is a claim and is checked as one: a field named here that the
// root does set, or that no longer exists, fails this test too, so the list
// cannot quietly grow stale around a field that came back.
var deliberatelyZero = map[string]string{
	"ingest.ERTMPDoorOptions.Routes": "nil is the node's own rendezvous table, which is what the " +
		"root wants; only a test supplies one.",
	"ingest.CMAFIngestOptions.FragmentBudget": "zero is internal/ingest's own defaultFragmentBudget; " +
		"no document declares a per-fragment budget.",
	"ingest.SRTDoorOptions@srtDoorOptions.BindLater": "srtDoor sets it on the next line, for " +
		"serve --takeover's door alone (dev-2264).",
	"monitor.Options.Prometheus": "nil is http.DefaultClient, which is the root's client; the " +
		"server is prometheus.url, read per request, and only a test supplies a client of its own.",
	"supervision@serve.reloadOwed": "serve sets it from start.end() after the literal, which is built " +
		"before a taker waits for the seal so its first reads' re-apply exists (dev-2402); " +
		"TestASIGHUPBeforeTheSignalLoopIsItsFirstReapply runs serve itself and holds it wired.",
	"supervision@serve.interrupted": "serve sets it from start.end() after the literal, as reloadOwed " +
		"(dev-2402); TestASIGTERMBeforeTheSignalLoopDrainsAndExitsCleanly runs serve itself and holds it wired.",
}

// TestTheRootWiresEveryFieldOfEveryOptionStructItBuilds is dev-188.
//
// It reads the composition root's own source, finds every option struct it
// assembles, and requires the literal to name every field the struct declares.
// A field the root forgets is a dependency the running node does not get, and
// until this test there was nothing in `make check` that noticed.
func TestTheRootWiresEveryFieldOfEveryOptionStructItBuilds(t *testing.T) {
	testsupport.Wiring{
		AlsoWired:        alsoWired,
		MustBeWired:      mustBeWired,
		DeliberatelyZero: deliberatelyZero,
	}.Check(t)
}
