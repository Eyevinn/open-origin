package output

import (
	"testing"

	"github.com/Eyevinn/open-origin/internal/testsupport"
)

// This file is dev-212 over internal/output — the delivery side: the origin, the
// listeners, and the writer a generation packages through.
//
// **The one find worth reporting is `packager.Options` in filler.go.** Six of
// its ten fields are unset there, which is more than any other literal in the
// three packages this issue reached, and all six turn out to be right: that
// packager is built and dropped inside one call to regenerate one evicted
// filler position on a catch-up read. It is a *read* path, and the six fields
// are the ones that would make it write — the SLI, the two timeline recorders,
// and the concealment machinery. `segmentBuffer`'s own doc already says this in
// prose ("a regenerated position is not a write, and a regeneration that
// appended an Interval or stored an init would be a read request editing the log
// it was rendered from"); what this list adds is that the prose is now checked,
// field by field, and that a tenth field added to packager.Options tomorrow has
// to be decided about here rather than defaulted silently.
//
// No dropped wire was found in this package either. The other two literals'
// unset fields are locks, per-session state, and two the constructor assigns
// below the literal.
//
// **`boundServer` is in alsoWired under dev-215's per-literal keys, and is the
// reason those keys exist.** It is built at two sites — `bind` for the HTTP pair
// and `bindDoor` for a contribution door — and the type's own invariant is that
// at most one of `server` and `accept` is ever set, so each literal is missing
// exactly the field the other sets. An exception keyed by struct alone would
// have exempted each field in the literal that is supposed to set it; keyed
// `boundServer@bind` and `boundServer@bindDoor`, the two entries below say what
// each literal leaves and why, and dropping `server` from bind's literal is red
// again (testsupport.Wiring's header).
//
// The alsoWired rule is internal/ingest's. `certmagic.CacheOptions`,
// `certmagic.Config`, `tls.Config` and `http.Server` are outside the module
// prefix and are none of this guard's business — what a hermetic gate cannot see
// is our own wiring, not somebody else's.

// alsoWired names the wiring-shaped literals this package builds that do not
// carry the Options suffix.
var alsoWired = map[string]bool{
	"Origin":      true,
	"Writer":      true,
	"boundServer": true,
}

// mustBeWired is the vacuity guard.
var mustBeWired = []string{
	"packager.Options",
	"Origin",
	"Writer",
	"boundServer",
}

// deliberatelyZero are the fields these literals are not required to set, each
// with the reason.
var deliberatelyZero = map[string]string{
	// --- packager.Options (filler.go): one regenerated filler position -------
	//
	// Eight entries, and they are one claim said eight ways: this packager serves a
	// read. It is built and dropped inside repackage, writing into a
	// segmentBuffer that is explicitly not a store session and not a timeline.

	"packager.Options.Report": "nil reports nothing, which is what a regeneration must do: the " +
		"segment-production SLI is about a channel packaging its own media, and a catch-up read " +
		"of an evicted filler position would add a production event for a segment nothing stored.",
	"packager.Options.Missing": "nil leaves the deadline backstop's timeline row unwritten, which " +
		"is the only correct answer here — CheckDeadlines is the caller's to invoke and this path " +
		"never does, and a read request that appended to the timeline would be editing the log it " +
		"was rendered from (segmentBuffer's doc).",
	"packager.Options.Concealed": "nil on Missing's footing exactly, for GEN-8's concealment row.",
	"packager.Options.GOPPolicy": "zero is PolicyShort, and there is nothing for a policy to " +
		"decide: the units handed to this packager are the generator's own output for exactly " +
		"this position, so no segment reaches its boundary short. Stating the channel's declared " +
		"policy here would also state it with no Concealer to act on it, which is PolicyShort " +
		"again by the field below.",
	"packager.Options.Conceal": "nil makes every policy behave as PolicyShort. A regeneration has " +
		"no upstream frame to conceal with — the position is generated, not received — and a " +
		"concealer that invented one would put bytes in a catch-up read that the live edge never " +
		"served.",
	"packager.Options.Logger": "nil discards, and there is nothing here to discard from: the one " +
		"thing internal/packager logs is a unit arriving for a position at or below the one " +
		"already open, and this packager is handed one position's units in order. The Origin's " +
		"own logger names manifests it could not project (dev-222), which is not this packager's " +
		"business.",
	"packager.Options.Handover": "nil leaves no position before the one regenerated for the " +
		"track to rule on (dev-859): this packager is handed one position's units and no row it " +
		"could record would be written anyway (Missing is nil).",
	"packager.Options.Window": "zero bounds the deadline backstop's catch-up by nothing, and there " +
		"is no catch-up here to bound: CheckDeadlines is the caller's to invoke and this path never " +
		"does (dev-2677).",

	// And one that is not about the read, but about what is being read.
	"packager.Options.InheritedTimeline": "false, and it would change nothing if it were true: it " +
		"normalises a position's composition offsets to its IDR's (dev-317), and every unit handed to " +
		"this packager is the generator's slate, PTS == DTS, whose IDR offset is zero on either " +
		"anchor — so the regenerated position is the one the live channel wrote, byte for byte.",

	// --- Origin (origin.go) --------------------------------------------------

	"Origin.handler": "assigned below the literal, as `origin.handler = router`, because the routes " +
		"are registered against methods of the struct being built. It is here because the walk " +
		"sees composite literals only (testsupport.Wiring's header).",
	"Origin.mu":   "a sync.Mutex's zero value is an unlocked mutex.",
	"Origin.held": "an atomic.Int64's zero value is no request held, which is what a new origin holds.",

	// --- Writer (writer.go): one Configuration's writes ----------------------

	"Writer.mu":     "a sync.Mutex's zero value is an unlocked mutex.",
	"Writer.opened": "the zero instant: this writer has opened no segment yet.",
	"Writer.closed": "false is an open writer, which is what a writer the constructor is still " +
		"returning is. Close sets it.",
	"Writer.configuration": "assigned by w.open, on the next statement, which is what appends the " +
		"ConfigurationOpened this field then keeps verbatim. It could not be in the literal: the " +
		"event is not built until the writer exists to append it.",
	"Writer.staleWarned":  "false: no failed Programme append of this kind has been logged yet (dev-1422).",
	"Writer.appendWarned": "false: no failed Programme append of this kind has been logged yet (dev-1422).",

	// --- boundServer (listeners.go): one literal per way of answering --------

	"boundServer@bind.accept": "an accept loop is the non-HTTP shape of a contribution door, and " +
		"bind builds the origin's public and control listeners, which answer through server. At " +
		"most one of the two is ever set (the type's doc), and this is the literal that sets server.",
	"boundServer@bindDoor.server": "assigned below the literal, and only when the door has a " +
		"Handler: an HTTP door gets the http.Server the pair gets, a TCP door gets its accept " +
		"loop and no server at all (bindDoor's doc). The walk sees composite literals only, and " +
		"a conditional assignment is outside it either way.",
	"boundServer@bindDoor.draining": "a door is closed, not drained (DrainDelivery's doc), so " +
		"nothing ever closes it; only the pair's requests carry one (drainingOf, dev-1932).",
}

// TestDeliveryWiresEveryFieldOfEveryOptionStructItBuilds is dev-212 over
// internal/output.
func TestDeliveryWiresEveryFieldOfEveryOptionStructItBuilds(t *testing.T) {
	testsupport.Wiring{
		AlsoWired:        alsoWired,
		MustBeWired:      mustBeWired,
		DeliberatelyZero: deliberatelyZero,
	}.Check(t)
}
