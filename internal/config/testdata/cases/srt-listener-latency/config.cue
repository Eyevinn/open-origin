// A listener-mode SRT connection negotiates the door's latency: gosrt's accept
// path has no per-connection setting, so a latency on a listener input would be
// carried into the effective document and applied to nothing (dev-285). Refused
// wherever it is written — "0s" included, which the decoded field cannot tell
// from an absent one — and absent on a listener input it is not defaulted.
listeners: srt: {host: "127.0.0.1", port: 6000}
channels: news: inputs: {
	hi: {
		address: {transport: "srt", mode: "listener", streamid: "news/hi", latency: "400ms"}
		tracks: [{name: "v1", kind: "video", bandwidth: 5_000_000}]
	}
	lo: {
		address: {transport: "srt", mode: "listener", streamid: "news/lo", latency: "0s"}
		tracks: [{name: "v2", kind: "video", bandwidth: 1_000_000}]
	}
	quiet: {
		address: {transport: "srt", mode: "listener", streamid: "news/quiet"}
		tracks: [{name: "v3", kind: "video", bandwidth: 500_000}]
	}
}
