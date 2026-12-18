// examples/ha-profile.cue — the HA profile, accepted and inert (HA-1).
//
//	open-origin serve -config examples/ha-profile.cue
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
	public: port: 8081
	control: {
		// A production node's control listener is reachable from a management
		// network, so it carries a credential (MON-10). Separation from the public
		// origin is SEC-1's job and is not authentication: the effective
		// configuration is the most sensitive document this node holds.
		//
		// The token is referenced, never written here (OPS-5). It is resolved once
		// at startup, so a request never reads the environment or the filesystem.
		// Binding a non-loopback address with no token refuses to start.
		host: "0.0.0.0"
		port: 8080
		auth: {
			mode: "bearer"
			tokenRef: env: "OPEN_ORIGIN_CONTROL_TOKEN"
		}
	}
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
		dsn: env: "OPEN_ORIGIN_POSTGRES_DSN"

		// HA-2: failover takes about one lease TTL.
		leaseTTL: "15s"
	}
}
