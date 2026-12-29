// A listener-mode SRT input has no socket of its own: connections arrive on the
// node's listeners.srt door and are routed by streamid. A document that declares
// the input and not the door describes an input no encoder can ever reach, whose
// channel would wait out its input timeout and fail naming no door, so it is
// refused at load, at the input's transport, naming the block to add (dev-776).
channels: news: inputs: main: {
	address: {transport: "srt", mode: "listener", streamid: "news/main"}
	tracks: [{name: "v1", kind: "video", bandwidth: 5_000_000}]
}
