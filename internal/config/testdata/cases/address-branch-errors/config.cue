// A mistake inside an address is reported at the field that is wrong, for every
// transport (dev-300). #Address is a disjunction discriminated on transport, and
// CUE's own report of a failed one says why every branch failed — so each of
// these also read as its transport being none of the others', and an enum
// mistake such as mode could lose the line naming it altogether. The loader
// reports each block against the branch its transport selects, one line each.
channels: news: inputs: {
	udp: {
		address: {transport: "udp", host: "239.0.0.7", port: "5000"}
		tracks: [{name: "v1", kind: "video", bandwidth: 5_000_000}]
	}
	rtp: {
		address: {transport: "rtp", host: "239.0.0.7", port: 5001, streamid: "news"}
		tracks: [{name: "v2", kind: "video", bandwidth: 5_000_000}]
	}
	srt: {
		address: {transport: "srt", mode: "caller", host: "10.0.0.9", port: 6000, latency: 120}
		tracks: [{name: "v3", kind: "video", bandwidth: 5_000_000}]
	}
	rtmp: {
		address: {transport: "ertmp", app: "live", streamKeyRef: env: "KEY", port: 1935}
		tracks: [{name: "v4", kind: "video", bandwidth: 5_000_000}]
	}
	cmaf: {
		address: {transport: "cmaf-ingest", path: ["/live/news"]}
		tracks: [{name: "v5", kind: "video", bandwidth: 5_000_000}]
	}
}
