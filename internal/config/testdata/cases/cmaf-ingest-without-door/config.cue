// A CMAF-Ingest input is reached only through the node's listeners.cmafIngest
// door, which takes the encoder's POSTs and routes them by path. A document that
// declares the input and not the door describes an input no encoder can ever
// reach, so it is refused at load, at the input's transport, naming the block to
// add (dev-776).
channels: news: inputs: main: {
	address: {transport: "cmaf-ingest", path: "/live/news"}
	tracks: [{name: "v1", kind: "video", bandwidth: 5_000_000}]
}
