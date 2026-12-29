// A udp or rtp input binds an IPv4 socket (internal/ingest's listen), so every
// datagram it reads arrives from an IPv4 address, and the read compares each
// with the allowlist (dev-826). An IPv6 entry, zoned or not, would match no sender
// and drop the encoder it was written for; refused here by entry instead, on a
// unicast input and on a multicast group alike. An IPv4-mapped IPv6 address is
// the IPv4 address it maps, and loads.
channels: a: inputs: main: {
	address: {
		transport: "udp", host: "10.0.0.9", port: 5000
		allowSources: ["2001:db8::4", "fe80::1%en0", "[2001:db8::5]:5000", "::ffff:10.0.0.1"]
	}
	tracks: [{name: "v1", kind: "video", bandwidth: 5_000_000}]
}
channels: b: inputs: main: {
	address: {transport: "rtp", host: "239.0.0.9", port: 5002, allowSources: ["2001:db8::6", "10.0.0.2"]}
	tracks: [{name: "v1", kind: "video", bandwidth: 5_000_000}]
}
