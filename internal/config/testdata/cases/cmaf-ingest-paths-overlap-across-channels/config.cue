// The CMAF-Ingest door is node-level, so two channels' inputs share its path
// space: /live is a prefix of /live/ch1 at a "/" boundary, and a fragment for
// sports could reach news. Refused at load rather than at attach, where the
// second channel would fail to start (dev-290).
listeners: cmafIngest: {host: "127.0.0.1", port: 9000}
channels: {
	news: inputs: main: {
		address: {transport: "cmaf-ingest", path: "/live"}
		tracks: [{name: "v1080", kind: "video", bandwidth: 5_000_000}]
	}
	sports: inputs: main: {
		address: {transport: "cmaf-ingest", path: "/live/ch1"}
		tracks: [{name: "v1080", kind: "video", bandwidth: 5_000_000}]
	}
}
