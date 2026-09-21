package channel

import (
	"testing"

	"github.com/Eyevinn/fluxpackr/internal/testsupport"
)

// This file is #205: #188's completeness guard, pointed one level below the
// composition root.
//
// #188 measured the class at the root and closed it there — 78 option fields
// across 12 structs, 65 of them guarded by nothing — and the guard it added
// covers `cmd/fluxpackr` and nothing else. This package assembles wires one
// level down, and nothing measured those at all. `Stages` builds the composite
// source and the sink; the sink builds the anchoring stage; a generation builds
// the writer and the packager. Five literals, and the whole hermetic gate was
// silent about every field in them.
//
// The measurement that filed the issue: drop `Refusals: refusals` from
// stages.go — give the local a second reader so the deletion compiles, which is
// exactly the caveat #188 attached to its own four "caught by the compiler"
// cells — and `make check` is **green**. That wire is the path #191 made the two
// transport-stream doors' refusals reach `ingest_refusals_total` by. Breaking it
// silently returns the tree to the state #191 was filed for, and the reason the
// break is silent is local and small: `socket_test.go` builds a `monitor.Health`
// and never reads it.
//
// The issue named an end-to-end channel test as the other way to close it. This
// is the one that closes the class rather than the case: it covers every field
// of all five literals at once, it covers the sixth the day someone adds one,
// and it needs no edit when a value changes. What it cannot do is check that a
// wire carries the right thing — see testsupport.Wiring's header for the whole
// list of what it does not see.

// notWiring is the Options suffix over-reaching, with the reason. See
// testsupport.Wiring.NotWiring.
var notWiring = map[string]string{
	"slate.Options": "the appearance an operator authored, not a set of dependencies: its own " +
		"doc says every field's zero value is the default the filler block states, so a caller " +
		"with nothing to say passes Options{}. slateAppearance sets the two fields a document " +
		"can move and leaves the rest, which is correct and which a completeness rule would " +
		"refuse. It is store.Retention and output.SlateSource wearing a name the suffix reads " +
		"as wiring.",
}

// zeroValue is the one struct this package hands over wholly empty, with the
// reason. See testsupport.Wiring.ZeroValue.
var zeroValue = map[string]string{
	"ingest.CompositeOptions": "DescribeInputs asks a declared input what it is. ingest.Describe " +
		"builds that input's source only to call Describe on it and drops it without starting " +
		"it — a description is valid before Start by contract — so nothing it is handed is read. " +
		"The literal beside it, the one that is the channel's running source, is checked in full.",
}

// deliberatelyZero are the fields this package is not required to set, each with
// the reason. Every one of them is a zero the callee documents as a default, and
// none of them is reachable from a channel document: a field a document *can*
// move and this package drops is the defect this test exists to catch, so the
// distinction is the whole content of the list.
var deliberatelyZero = map[string]string{
	"output.WriterOptions.Term": "zero is the standalone profile (HA-1). Nothing in this build " +
		"elects a leader, so a channel holds no fencing token; the HA profile is what would " +
		"supply one, and it would supply it to this literal.",

	"timing.StageOptions.AvailabilityStart": "zero is the Unix epoch, and the epoch is the " +
		"wall-clock grid itself — segment N covers [d·N, d·(N+1)) since it (CONTEXT.md), which " +
		"is what makes the grid position, the storage key and the MoQ group ID one number. A " +
		"channel that set an origin of its own would be a channel off the grid.",

	"timing.StageOptions.MaxHeld": "zero is timing.DefaultMaxHeld. It is one of the four bounds " +
		"that make hostile input safe (ING-12), and no channel document declares any of them — " +
		"for the reason `inputs` gives about the demux limits: an operator who can lower a " +
		"hardening bound is an operator who can turn the hardening off.",

	"timing.StageOptions.MaxSuspect": "zero is internal/timing's defaultMaxSuspect, on MaxHeld's " +
		"footing exactly: an ING-12 bound with no schema field behind it.",

	"timing.StageOptions.MaxLead": "zero is internal/timing's defaultMaxLead, on MaxHeld's " +
		"footing exactly. It is the thirty seconds #185 measured a legitimate opening-burst " +
		"lead inside, and it is the pacer's hardening bound rather than an operator's knob.",

	// This entry is the guard's first catch, and it is worth saying where it
	// came from: #199 added MaxPaced to timing.StageOptions while this test was
	// being written, and the first run at the rebased base named it. Nothing
	// else in `make check` would have — which is the whole claim this file
	// makes, arriving as a measurement two hours after it was written down.
	"timing.StageOptions.MaxPaced": "zero is internal/timing's defaultMaxPaced, on MaxHeld's " +
		"footing exactly: the memory half of ING-12's bound on the pacing queue (#199), with no " +
		"schema field behind it.",
}

// mustBeWired is the vacuity guard: the structs whose absence means the walk
// stopped working, not that this package stopped building them. All five
// literals are named, because all five were unguarded until this file.
var mustBeWired = []string{
	"ingest.CompositeOptions",
	"SinkOptions",
	"timing.StageOptions",
	"packager.Options",
	"output.WriterOptions",
}

// TestTheStagesWireEveryFieldOfEveryOptionStructTheyBuild is #205.
func TestTheStagesWireEveryFieldOfEveryOptionStructTheyBuild(t *testing.T) {
	testsupport.Wiring{
		Dir:              ".",
		Root:             "../..",
		Module:           "github.com/Eyevinn/fluxpackr/",
		NotWiring:        notWiring,
		ZeroValue:        zeroValue,
		MustBeWired:      mustBeWired,
		DeliberatelyZero: deliberatelyZero,
	}.Check(t)
}
