// The other half of dev-364's rule: a CMAF-Ingest door bound on loopback may leave
// auth at its default, "none", because its audience is already this host — the
// control listener's reason (MON-10). An encoder or a relay on the same machine
// is the deployment this is for.
listeners: cmafIngest: {host: "127.0.0.1", port: 9000}
