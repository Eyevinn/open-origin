// The streamids that load (dev-505). A listener input's must route to itself, in
// either spelling the door parses: the bare <channel>/<input>, or the SRT
// access-control form with it as the resource. A caller's streamid is what the
// peer it dials expects, so it stays free text.
listeners: srt: {host: "127.0.0.1", port: 6000}
channels: news: inputs: {
	bare: {
		address: {transport: "srt", mode: "listener", streamid: "news/bare"}
		tracks: [{name: "v1", kind: "video", bandwidth: 5_000_000}]
	}
	wrapped: {
		address: {transport: "srt", mode: "listener", streamid: "#!::r=news/wrapped,m=publish"}
		tracks: [{name: "v2", kind: "video", bandwidth: 1_000_000}]
	}
	out: {
		address: {transport: "srt", mode: "caller", host: "10.0.0.9", port: 6000, streamid: "studio-a"}
		tracks: [{name: "v3", kind: "video", bandwidth: 500_000}]
	}
}
