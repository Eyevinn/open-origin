// A CMAF-Ingest door binds a track by the POST's path and never reads a pid, so
// two video tracks on one input load without one (#1247, the decision posted
// from #1245's check). On a transport stream the pid rule still holds.
listeners: cmafIngest: {host: "127.0.0.1", port: 9000}
channels: news: inputs: contribution: {
	address: {transport: "cmaf-ingest", path: "/live/news"}
	tracks: [
		{name: "v720", kind: "video", bandwidth: 3_000_000},
		{name: "v360", kind: "video", bandwidth: 800_000},
		{name: "a-main", kind: "audio", bandwidth: 128_000},
	]
}
