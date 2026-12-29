// An SRT listener's allowSources is compared with the address a connection
// arrives from, parsed (dev-513), so every entry must be an exact IP address, with
// or without a port. A CIDR prefix and a host name match no peer at all, and
// would refuse the encoder they were written for as "peer" with nothing at load
// to say why; refused here by entry instead. The third entry is one that loads.
listeners: srt: {host: "127.0.0.1", port: 6000}
channels: news: inputs: main: {
	address: {
		transport: "srt", mode: "listener", streamid: "news/main"
		allowSources: ["10.0.0.0/24", "encoder.example.com", "10.0.0.4"]
	}
	tracks: [{name: "v1", kind: "video", bandwidth: 5_000_000}]
}
