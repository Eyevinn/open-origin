// The inherited anchor needs a declared format, because the grid is built from
// frameRate before the first fragment arrives (ING-14, m3-contribution AD-6).
//
// On this anchor the position of a fragment is its own tfdt over d, so nothing
// estimates a frame rate from the stream — and a grid needs one. The rate has
// to come from the document, and the loader's all-or-nothing rule means asking
// for it asks for the whole declaration: this is the refusal that says so,
// naming the field and the two ways out.
listeners: cmafIngest: {host: "127.0.0.1", port: 9000}
channels: news: {
	anchorSource: "cmaf-ingest-tfdt"
	inputs: contribution: {
		address: {transport: "cmaf-ingest", path: "/live/news"}
		tracks: [
			{name: "v720", kind: "video", bandwidth: 3_000_000},
			{name: "a-main", kind: "audio", bandwidth: 128_000},
		]
	}
}
