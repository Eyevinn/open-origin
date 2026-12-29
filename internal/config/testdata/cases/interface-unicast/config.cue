// The interface is where the IGMP join happens (ING-3), and a unicast input
// joins nothing: its socket binds host, which already names the address it
// receives on. Carried, the field would change nothing, so it is refused by name
// on both datagram transports (dev-285).
channels: news: inputs: {
	hi: {
		address: {transport: "udp", host: "10.0.0.9", port: 5000, interface: "en0"}
		tracks: [{name: "v1", kind: "video", bandwidth: 5_000_000}]
	}
	lo: {
		address: {transport: "rtp", host: "0.0.0.0", port: 5002, interface: "eth1"}
		tracks: [{name: "v2", kind: "video", bandwidth: 1_000_000}]
	}
}
