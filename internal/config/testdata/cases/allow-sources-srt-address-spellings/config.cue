// The spellings of an exact address the SRT allowlist accepts (dev-513): IPv4 with
// and without a port, IPv6 in either case, bracketed or not, with a port, and
// IPv4-in-IPv6. internal/ingest's allowsPeer compares them parsed, so
// "2001:DB8::1" admits a peer at [2001:db8::1]:5000.
listeners: srt: {host: "127.0.0.1", port: 6000}
channels: news: inputs: main: {
	address: {
		transport: "srt", mode: "listener", streamid: "news/main"
		allowSources: ["10.0.0.4", "10.0.0.5:9000", "2001:DB8::1", "[2001:db8::2]", "[2001:db8::3]:5000", "::ffff:10.0.0.6"]
	}
	tracks: [{name: "v1", kind: "video", bandwidth: 5_000_000}]
}
