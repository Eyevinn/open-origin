// kind is how demuxed PIDs are matched to a declared track; codec is an
// expectation to be alarmed on rather than a value to be used. When the two
// contradict each other there is nothing sensible downstream can do — the track
// would be matched to a video PID and then alarm about the codec forever, on a
// document that already disagrees with itself.
channels: news: inputs: main: {
	address: {transport: "udp", host: "127.0.0.1", port: 5000}
	tracks: [
		{name: "v720", kind: "video", codec: "aac", bandwidth: 4_000_000},
		{name: "a-main", kind: "audio", codec: "hevc", bandwidth: 128_000},
	]
}
