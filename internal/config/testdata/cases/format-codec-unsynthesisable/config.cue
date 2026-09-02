// Slate has to be coded as something, and this build codes AVC and AAC. A
// channel that declares its format so that it can be on air before its first
// ingest, and declares a codec no backend can produce, would be serving bytes
// under its own Configuration that no client can decode — so the declaration is
// refused where the operator can read why, rather than at the first outage.
channels: news: {
	frameRate: "25"
	inputs: main: {
		address: {transport: "udp", host: "127.0.0.1", port: 5000}
		tracks: [
			{name: "v720", kind: "video", codec: "hevc", bandwidth: 3_000_000, resolution: "1280x720"},
			{name: "a-main", kind: "audio", codec: "eac3", bandwidth: 128_000, channels: 2},
		]
	}
}
