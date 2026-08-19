// examples/ha-profile.cue — the HA profile, accepted and inert (HA-1).
//
//	fluxpackr serve -config examples/ha-profile.cue
//
// This validates and runs today. It also warns, on the first log line, that HA
// mechanisms land in Milestone HA and that the node is running standalone, and
// it reports itself as ha_profile "configured_inert" so an alert can fire on the
// degradation without anyone reading the log.
//
// The point of shipping it now is forward compatibility: a config repository
// written for the eventual cluster deployment does not have to be rewritten when
// leader election arrives.

listeners: {
	public: port:  8081
	control: port: 8080
	drainTimeout: "30s"
}

logging: {
	handler: "json"
	level:   "info"
	utc:     true
}

node: {
	// ADR-0013: this node runs channels; view nodes serve manifests and run none.
	role: "packager"

	postgres: {
		// OPS-5: a reference, never a literal. The process does not resolve it at
		// M0 — it does not connect to anything.
		dsn: env: "FLUXPACKR_POSTGRES_DSN"

		// HA-2: failover takes about one lease TTL.
		leaseTTL: "15s"
	}
}
