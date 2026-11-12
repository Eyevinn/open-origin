// A declared frame rate below 20 fps, refused (#1623). 20 fps is the user's floor
// (decision 2026-11-03): below about 3.12 fps the residual gauges overflow and
// read wrong, and the node supports no rate under 20. The rate is the one thing
// said: 7/3 at 2s is no whole number of frames either, and no segmentDuration
// line follows it.
channels: news: {
	frameRate:       "7/3"
	segmentDuration: "2s"
	inputs: main: {
		address: {transport: "udp", host: "127.0.0.1", port: 5000}
		tracks: [
			{name: "v1080", kind: "video", codec: "avc", bandwidth: 5_000_000, resolution: "1920x1080"},
			{name: "a-main", kind: "audio", codec: "aac", bandwidth: 128_000, channels: 2},
		]
	}
}
