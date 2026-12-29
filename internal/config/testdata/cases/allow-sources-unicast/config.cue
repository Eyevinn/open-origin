// On a unicast input the source allowlist is a comparison the read makes
// (dev-826): a datagram from an address the list does not name is dropped and
// counted. Entries are parsed as SRT's are (ingest.PeerAddr), so each must be
// an exact IP address, with or without a port. A CIDR prefix and a host name
// match no sender at all, and would drop the encoder they were written for with
// nothing at load to say why; refused here by entry instead. The third and
// fourth entries load.
channels: news: inputs: main: {
	address: {
		transport: "udp", host: "10.0.0.9", port: 5000
		allowSources: ["10.0.0.0/24", "encoder.example.com", "10.0.0.1", "10.0.0.2:5004"]
	}
	tracks: [{name: "v1", kind: "video", bandwidth: 5_000_000}]
}
