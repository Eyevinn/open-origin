// A listener-mode input is reached by the streamid <channel>/<input> and nothing
// else: the door keys its route table by the parsed streamid, and the input
// registers its own route (dev-505). "studio-a" is not a route at all, and
// "news/other" routes to another input; both loaded before and failed on every
// redial of a channel the node had accepted. Refused here, naming the value.
listeners: srt: {host: "127.0.0.1", port: 6000}
channels: news: inputs: {
	main: {
		address: {transport: "srt", mode: "listener", streamid: "studio-a"}
		tracks: [{name: "v1", kind: "video", bandwidth: 5_000_000}]
	}
	backup: {
		address: {transport: "srt", mode: "listener", streamid: "news/other"}
		tracks: [{name: "v2", kind: "video", bandwidth: 1_000_000}]
	}
}
