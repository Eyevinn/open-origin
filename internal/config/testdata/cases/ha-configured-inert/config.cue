// HA-1: a configuration written for the eventual HA deployment validates and
// runs today. The postgres block is accepted here and ignored by the process;
// the node reports ha_profile "configured_inert" so the degradation is visible.
node: {
	role: "packager"
	postgres: {
		dsn: env: "OPEN_ORIGIN_POSTGRES_DSN"
		leaseTTL: "12s"
	}
}
