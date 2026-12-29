// An SRT input's latency is defaulted in caller mode only (dev-285). A caller dials
// with its own value, so it renders the protocol's 120 ms; a listener-mode
// connection negotiates listeners.srt.latency, so a listener input renders none
// rather than a number nothing applies.
listeners: srt: {host: "127.0.0.1", port: 6000}
channels: news: inputs: {
	out: {
		address: {transport: "srt", mode: "caller", host: "10.0.0.9", port: 6000}
		tracks: [{name: "v1", kind: "video", bandwidth: 5_000_000}]
	}
	in: {
		address: {transport: "srt", mode: "listener", streamid: "news/in"}
		tracks: [{name: "v2", kind: "video", bandwidth: 1_000_000}]
	}
}
