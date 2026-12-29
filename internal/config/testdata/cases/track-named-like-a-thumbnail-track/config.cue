// A declared track spelt the way the packager spells the thumbnail track it
// derives from a video rendition (ADR-0010, dev-477 O1). The refusal is the I-frame
// one's (track-named-like-an-iframe-track) for a second suffix: the operator's
// bytes and the sheets would reach one storage key, and the message names the
// suffix that was matched rather than the I-frame one.
channels: news: inputs: hi: {
	address: {transport: "udp", host: "127.0.0.1", port: 5000}
	tracks: [{name: "v1080-thumbs", kind: "video", bandwidth: 5_000_000}]
}
