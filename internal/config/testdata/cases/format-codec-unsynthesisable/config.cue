// Slate has to be coded as something, and this build codes AVC video, HEVC video
// and AAC audio. A channel that declares its format so that it can be on air
// before its first ingest, and declares a codec no backend can produce, would be
// serving bytes under its own Configuration that no client can decode — so the
// declaration is refused where the operator can read why, rather than at the
// first outage.
//
// The video track here is the other half of the same rule and is deliberately
// not an error: `hevc` was refused until GEN-2's hi265 landed a backend for it,
// and this case is where that stops being true. The vocabulary the schema ships
// has not changed; what this build can synthesise from it has.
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
