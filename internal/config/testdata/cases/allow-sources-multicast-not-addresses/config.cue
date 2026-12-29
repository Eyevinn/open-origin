// On a multicast group each allowSources entry is a source-specific join, which
// names the sender's address and no port, and the join refuses at start an entry
// that is not one. It is the same field as the SRT allowlist (dev-513), so the same
// mistake, a prefix or a host name, is refused at load here too, by entry, on the
// join's own reading: an address, no port. The last entry is one that loads.
channels: news: inputs: main: {
	address: {
		transport: "udp", host: "239.0.0.1", port: 5000
		allowSources: ["10.0.0.0/24", "sender.example.com", "10.0.0.4:5000", "10.0.0.4"]
	}
	tracks: [{name: "v1", kind: "video", bandwidth: 5_000_000}]
}
