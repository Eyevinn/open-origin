// examples/view-node.cue — a node in the view role (ADR-0013).
//
//	fluxpackr serve -config examples/view-node.cue
//
// The same binary, the same configuration file a packager node could run, and
// not one channel starts:
//
//	curl -s localhost:8080/api/streams | jq '{node, channels}'
//
// Every channel is reported as lifecycle "rejected" with reason
// "role_does_not_run_channels", and the log says the same thing per channel at
// startup. /readyz is 200, because a view node with no channels to run has
// nothing that could fail to run.
//
// Why the channels are configured here at all: in a fleet, one document
// describes the channels and every node reads it. A view node serving manifests
// from an externalized timeline (ARC-4) is not being misconfigured when that
// document lists channels — it is being told what the fleet runs. Rejecting them
// visibly, with the role as the reason, is the honest way to say "not mine".
//
// At M0 a view node has nothing to serve either: manifest rendering arrives with
// the pipeline milestones. What is real today is the role's effect on admission.

listeners: {
	public: port:  8081
	control: port: 8080
	drainTimeout: "30s"
}

logging: {
	handler: "text"
	level:   "info"
	utc:     true
}

node: role: "view"

channels: {
	news: heartbeatInterval:   "5s"
	sports: heartbeatInterval: "5s"
}
