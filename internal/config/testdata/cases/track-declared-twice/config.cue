// The shape a copy-pasted input block has. Left to run, the second input's bytes
// reach the same storage key as the first's, the archive refuses the rewrite, and
// the packager drops the span — so the symptom is one counter climbing on a channel
// whose lifecycle, heartbeat and freshness all read healthy.
channels: news: inputs: {
	hi: {
		address: {transport: "udp", host: "127.0.0.1", port: 5000}
		tracks: [{name: "v1080", kind: "video", bandwidth: 5_000_000}]
	}
	lo: {
		address: {transport: "udp", host: "127.0.0.1", port: 5001}
		tracks: [{name: "v1080", kind: "video", bandwidth: 1_200_000}]
	}
}
