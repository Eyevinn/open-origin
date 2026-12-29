// A lease with no time to live is not a lease. The field is inert until
// HA is built, and it is bounded now so that HA inherits the bound rather than
// meeting it.
node: postgres: {
	dsn: file: "/run/secrets/open-origin-dsn"
	leaseTTL: "0s"
}
