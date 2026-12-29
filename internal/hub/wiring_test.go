package hub

import (
	"testing"

	"github.com/Eyevinn/open-origin/internal/testsupport"
)

// This file is dev-212 over internal/hub — the supervision layer between the
// composition root (dev-188) and the stages (dev-205).
//
// What the walk found: the two Options literals this package builds,
// `ChannelOptions` in hub.go and `StageOptions` in supervise.go, are both
// already complete, and every dependency of the three values the constructors
// return is set. **No dropped wire.** The thirty-two fields the first run named
// across five literals are seventeen, and all of them are zero on purpose —
// locks, `sync.Once`s, the lifecycle state a channel has before it has been
// started, and one field a fluent setter assigns after construction.
//
// The alsoWired rule is internal/ingest's: a type is here when it bundles values
// that came from outside its constructor, so a dropped one is silent at compile
// time and silent in the gate. `Hub` carries the clock, the logger, the topology
// and the describe hook; `Channel` carries all of those plus the restart policy;
// `Pipeline` carries the two stages. `ReconcileStep`, `Rejection`, `Admission`
// and `TraceEvent` are not here: they are results this package computes and
// hands out, and a completeness rule over a result asserts that every branch
// fills in every field, which is what the tests that read them are for.

// alsoWired names the wiring-shaped literals this package builds that do not
// carry the Options suffix.
var alsoWired = map[string]bool{
	"Hub":      true,
	"Channel":  true,
	"Pipeline": true,
}

// mustBeWired is the vacuity guard: discovery finding none of these means the
// walk stopped working, not that this package stopped supervising.
var mustBeWired = []string{
	"ChannelOptions",
	"StageOptions",
	"Hub",
	"Channel",
	"Pipeline",
}

// deliberatelyZero are the fields these literals are not required to set, each
// with the reason.
var deliberatelyZero = map[string]string{
	// --- Hub (hub.go) --------------------------------------------------------

	"Hub.mu": "a sync.RWMutex's zero value is an unlocked mutex.",
	"Hub.order": "a nil slice is \"no channel has been admitted\", and order is the admission " +
		"order itself — installChannel appends to it. A hub built with an order would name " +
		"channels the map beside it does not hold, which is what /api/streams iterates.",
	"Hub.closed": "false is \"Stop has not run\", which a hub that has not started has not. Stop " +
		"sets it, under mu, and nothing clears it (dev-573).",
	"Hub.betweenPutAndStart": "nil is \"nothing runs between put and Channel.Start\", which is production; " +
		"only the test that puts a Stop there sets it (dev-619).",
	"Hub.betweenLeftoverEndAndForget": "nil is \"nothing runs between a leftover's end and its Forget\", " +
		"which is production; only the test that re-installs the id there sets it (dev-771).",

	// --- Channel (channel.go) ------------------------------------------------

	"Channel.mu": "a sync.Mutex's zero value is an unlocked mutex.",
	"Channel.lifecycle": "the zero Lifecycle is the state a channel has before Start or " +
		"NewRejectedChannel publishes its first one through enter, which both do. A channel " +
		"constructed into a lifecycle would be one that reported a state it had not entered.",
	"Channel.reason": "the empty string, on lifecycle's footing: enter sets the two together, " +
		"and a reason without the state it belongs to is a sentence about nothing.",
	"Channel.terminal": "false is \"this channel may still be restarted\", which is what a " +
		"channel that has not run yet is. It is the supervisor that makes a channel terminal.",
	"Channel.restartCount": "zero restarts, which is what a channel that has not been restarted " +
		"has had. It is the number /api/streams reports and the supervisor increments.",
	"Channel.since":         "the zero instant: nothing has happened to this channel to date from.",
	"Channel.lastHeartbeat": "the zero instant: no heartbeat has arrived from a chain that does not exist yet.",
	"Channel.budget": "nil for every channel but an over_budget refusal, which is what its own " +
		"doc says. NewRejectedChannel assigns it from the Rejection, before enter, so the reader " +
		"that sees the rejected state sees its numbers with it.",
	"Channel.cancel": "assigned by Start, which is where the channel's lifetime context is " +
		"derived — there is nothing to cancel before then. Listed here because the walk sees " +
		"composite literals only (testsupport.Wiring's header).",
	"Channel.done": "assigned by Start beside cancel, for the same reason: it is the running " +
		"supervisor's completion, and an unstarted channel has no supervisor to wait for.",
	"Channel.graceful": "assigned by Start. A nil channel is never ready, which stopSignal's own " +
		"doc calls exactly right for a channel that was never started.",
	"Channel.stopping": "false is \"this channel has not been asked to stop\", set by Stop in the " +
		"same critical section as graceful so supervise can never read a channel that returned " +
		"because it was asked to stop as one that failed.",
	"Channel.reapplied": "false is \"no reapply has stopped this channel\", set by stopChannel " +
		"under Hub.mu before it stops the channel (dev-785).",
	"Channel.pipelineEnded": "false is \"this channel's pipeline has not ended\", set by " +
		"Hub.channelEnded under Hub.mu once supervise has returned (dev-785).",

	// --- Pipeline (pipeline.go) ----------------------------------------------

	"Pipeline.onEvent": "nil is no tap, which is what buildPipeline promises: WatchSourceEvents " +
		"is a separate call so a caller can build and subscribe in one expression, and a " +
		"pipeline nobody taps runs with no observer rather than with a broken one.",
	"Pipeline.discarded": "nil is no count, on onEvent's footing: WatchDiscards sets it, which " +
		"runOnce calls with what the stage builder registered through StageOptions.OnDiscard, " +
		"and a pipeline with none still drains, uncounted (dev-885).",
	"Pipeline.startOnce": "a sync.Once's zero value is an Once that has not run; it is what makes " +
		"Run's handshake fire once however many times Started is read.",
	"Pipeline.wired": "an atomic.Bool's zero value is false, which is what a pipeline whose " +
		"stages have not come up is. Run sets it, and the supervisor reads it to tell a failed " +
		"wiring from a chain that ran and stopped.",
}

// TestTheSupervisorWiresEveryFieldOfEveryOptionStructItBuilds is dev-212 over
// internal/hub.
func TestTheSupervisorWiresEveryFieldOfEveryOptionStructItBuilds(t *testing.T) {
	testsupport.Wiring{
		AlsoWired:        alsoWired,
		MustBeWired:      mustBeWired,
		DeliberatelyZero: deliberatelyZero,
	}.Check(t)
}
