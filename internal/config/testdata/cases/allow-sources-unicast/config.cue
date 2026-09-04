// The source allowlist is a source-specific multicast join: the kernel filters
// senders on the group (ING-3). A unicast input performs no join, so the field
// would be accepted and silently filter nothing — an operator reading it back
// would believe in protection the socket does not have (ING-12). Refused by
// name at load time instead.
channels: news: inputs: main: {
	address: {transport: "udp", host: "10.0.0.9", port: 5000, allowSources: ["10.0.0.1"]}
	tracks: [{name: "v1", kind: "video", bandwidth: 5_000_000}]
}
