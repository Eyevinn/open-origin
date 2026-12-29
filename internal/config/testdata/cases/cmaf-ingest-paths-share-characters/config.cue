// /live/ch1 is a prefix of /live/ch10 as a string and not as a path. The door
// matches at a "/" boundary, so the two are two publishing points and a
// fragment for one can never reach the other; the loader matches the same way
// (dev-290).
listeners: cmafIngest: {host: "127.0.0.1", port: 9000}
channels: news: inputs: {
	one: {
		address: {transport: "cmaf-ingest", path: "/live/ch1"}
		tracks: [{name: "v1080", kind: "video", bandwidth: 5_000_000}]
	}
	ten: {
		address: {transport: "cmaf-ingest", path: "/live/ch10"}
		tracks: [{name: "v540", kind: "video", bandwidth: 1_200_000}]
	}
}
