// An eRTMP input is reached only through the node's listeners.rtmp door. One with
// a stream key of its own passes the key rule, so before dev-776 a document that
// forgot the door loaded, and the channel waited for a publish nothing could
// deliver and failed naming no door at all. It is refused at load, at the
// input's transport, naming the block to add.
channels: news: inputs: main: {
	address: {transport: "ertmp", app: "live", streamKeyRef: env: "NEWS_KEY"}
	tracks: [{name: "v1", kind: "video", bandwidth: 5_000_000}]
}
