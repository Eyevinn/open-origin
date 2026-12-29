// A segmentDuration of whole frames that no audio track can end a segment on,
// refused (dev-744). At 30000/1001 a frame is 8008 of 240000's ticks and a 48000
// tick is 5 of them, so a segment of n frames is whole at the audio timescale
// only when n is a multiple of five. 2.1021 s is 63 frames — whole-frames passes
// it — and 504504 ticks, which leaves 4 over a multiple of 5.
//
// Accepted, it built a grid the node's audio restatement then refused, and the
// channel failed at runtime saying its feed carried no video. The reason names
// the segmentDuration to type instead, which is whole at both timescales and in
// frames.
channels: news: {
	frameRate:       "30000/1001"
	segmentDuration: "2.1021s"
	inputs: main: {
		address: {transport: "udp", host: "127.0.0.1", port: 5000}
		tracks: [
			{name: "v1080", kind: "video", codec: "avc", bandwidth: 5_000_000, resolution: "1920x1080"},
			{name: "a-main", kind: "audio", codec: "aac", bandwidth: 128_000, channels: 2},
		]
	}
}
