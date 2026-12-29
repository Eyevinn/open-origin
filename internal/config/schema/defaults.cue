// The built-in layer of ADR-0011's precedence chain (built-in < file < flag).
//
// This is a data document, not a definition: it carries no `package` clause and
// no constraints, and the loader merges it underneath the operator's sources
// before validating the result against #Config. Keeping the defaults out of the
// definitions is what lets a constraint violation report itself plainly —
// "invalid value 70000 (out of bound <=65535)" rather than as a failed
// disjunction against the default the operator was replacing.
//
// Every field #Config requires appears here, so `open-origin serve` with no
// configuration file at all is a valid run.

listeners: {
	public: {
		host: ""
		port: 8081

		readHeaderTimeout: "10s"
		readTimeout:       "30s"
		// Unbounded on purpose: a low-latency segment response is written over
		// the length of the segment (OUT-3).
		writeTimeout: "0s"
		idleTimeout:  "120s"
	}
	control: {
		// Loopback, because the listener below is unauthenticated by default
		// and a loopback bind is the only place that is defensible: binding
		// this listener anywhere else without a token is a startup refusal
		// (MON-10).
		//
		// Every interface was the other candidate and it was what shipped first
		// (dev-29). It is fail-closed in the same sense — a node keeping both
		// defaults refuses to start rather than opening an unguarded control
		// plane — and it lost on which act it asks for the credential (dev-44).
		// Under it, *doing nothing* is the error and the fix for the error is
		// precisely the value written here; under this one, *binding wide* is
		// the deliberate act, which is the direction the risk runs: an operator
		// who types "0.0.0.0" is making a choice and an operator who types
		// nothing is not. The price is that an operator who did mean every
		// interface meets the refusal when they set the bind rather than when
		// they keep the default — later, but also the moment they are thinking
		// about it. `open-origin serve` with no arguments starts, which is the
		// smallest smoke test there is (dev-43, dev-44).
		host: "127.0.0.1"
		port: 8080

		auth: mode: "none"

		readHeaderTimeout: "10s"
		readTimeout:       "30s"
		writeTimeout:      "30s"
		idleTimeout:       "120s"
	}
	drainTimeout: "30s"
}

logging: {
	handler: "text"
	level:   "info"
	utc:     true
}

node: {
	role: "all-in-one"

	// Tens of HD channels per node is NFR-2's target, so fifty is the honest
	// default sizing. An operator with more capacity raises it deliberately;
	// one who configures two hundred channels here learns so from
	// /api/streams instead of from the load average.
	maxChannels: 50

	// Fifty reference channels, priced by internal/hub/cost.go: one HD video
	// rendition, one audio track and one UDP input each, plus the per-channel
	// floor — fourteen units apiece. So a node of the shape maxChannels above is
	// sized for meets both gates at the same channel, and a node of heavier ones
	// — ladders, several inputs — meets this gate first, which is the whole
	// point of pricing a channel rather than counting it (OPS-1).
	//
	// This number is derived and not chosen: the weights are cost.go's
	// (calibrated in dev-147), and TestTheDefaultBudgetIsFiftyReferenceChannels
	// in internal/hub fails if this line and cost.go stop agreeing.
	maxUnits: 700

	// The invariant check is for the lanes and the trials, which turn it on
	// (node.cue's timingInvariants, dev-1678).
	timingInvariants: false

	// The numbers matter less than the two properties: the delay is a pure
	// function of the attempt count (no jitter), and the storm limit is
	// terminal.
	restart: {
		base:      "1s"
		factor:    2.0
		cap:       "60s"
		stableFor: "5m"
		maxIn:     5
		window:    "10m"
	}
}

// policy is not restated here: its default is the `*` in the disjunction that
// defines it, because which branch is the default is part of what the enum says
// and splitting the two would put the meaning of "node" in one file and the fact
// that it is the default in another. The bound has no such statement to belong
// to, so it lives here with the rest of the built-in layer.
//
// Five segments at the 2s default grid. It has to clear one segment's assembly
// plus the filler's own loss timeout (twice the grid), or an ordinary hiccup the
// slate covered would flip readiness on a node reading the freshness policy; and
// it has to stay short enough that a channel wedged in LIVE while producing
// nothing is caught inside a deploy's patience. An operator running a longer grid
// raises it — the loader refuses a bound below any channel's segmentDuration.
readiness: freshnessBound: "10s"

// MON-4's decode budget. The two durations and the pixel ceiling are all
// justified against a measurement rather than chosen: internal/preview/budget.go
// states what a 1080p IDR costs on the reference machine, commits the benchmarks
// that produce the number, and derives the deadline from it as a stated multiple.
// The cadence is ADR-0010's own ~10 s.
preview: {
	cadence:   "10s"
	deadline:  "2s"
	maxPixels: 8912896 // 4096x2176, DCI 4K rounded up to whole macroblocks
}

// A node with no channels is a valid node: it binds both listeners and waits for
// a configuration that gives it work. It does not report itself ready while it
// waits — nothing to serve is not readiness (MON-14) — so a node started with an
// empty channel set stays out of rotation until one arrives, which is the same
// answer it gives while its first channel is still coming up. Per-channel
// defaults cannot live here — see #ChannelConfig for why.
templates: {}
channels: {}
