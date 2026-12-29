// The other half of srt-door-unkeyed-public: an SRT door bound on loopback may
// leave passphraseRef out, because its audience is already this host — the
// CMAF-Ingest door's reason and the control listener's (dev-509, MON-10).
listeners: srt: {host: "127.0.0.1", port: 6000}
channels: news: inputs: open: {
	address: {transport: "srt", mode: "listener", streamid: "news/open"}
	tracks: [{name: "v1", kind: "video", bandwidth: 5_000_000}]
}
