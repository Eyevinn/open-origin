// examples/two-channels.cue — a node that actually runs something.
//
//	fluxpackr serve -config examples/two-channels.cue
//
// Both channels come up supervised with the real stage topology
// (ingest -> demux -> packager -> sink, connected by chan MediaUnit) but declare
// no inputs, so their sources carry nothing — the honest state of a node being
// set up. The supervision, the lifecycle, and the observability around them are
// the real ones; add an `inputs` block (see single-track.cue) to carry media.
//
// Once it is running, on the control listener:
//
//	curl localhost:8080/api/streams   # both channels running/ok, heartbeat_age_ms cycling
//	curl localhost:8080/readyz        # 200 while every channel is running
//	curl -s localhost:8080/metrics | grep fluxpackr_channel_
//
// news beats twice as often as sports, so the two heartbeat ages move at
// visibly different rates.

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

// ADR-0013: a node that runs channels.
node: role: "packager"

// ADR-0011: a template is a reusable ChannelConfig. A channel gets the
// template's fields underneath its own, so sports overrides one of them and
// inherits the rest.
templates: {
	broadcast: heartbeatInterval: "5s"
}

channels: {
	news: template: "broadcast"

	sports: {
		template:          "broadcast"
		heartbeatInterval: "2s"
	}
}
