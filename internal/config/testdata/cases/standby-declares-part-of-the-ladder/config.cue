// A two-rung ladder with a standby for one rung. This is the pairing the
// re-anchor cannot serve: a switch on v720 alone leaves v1080 still agreeing
// with the anchor in force, canBreakAnchor refuses the run, and the rung
// produces nothing instead of failing over.
channels: news: inputs: {
	hi: {
		address: {transport: "udp", host: "127.0.0.1", port: 5000}
		tracks: [{name: "v1080", kind: "video", bandwidth: 5_000_000}]
	}
	lo: {
		address: {transport: "udp", host: "127.0.0.1", port: 5001}
		tracks: [{name: "v720", kind: "video", bandwidth: 1_200_000}]
	}
	spare: {
		role:    "standby"
		address: {transport: "udp", host: "127.0.0.1", port: 5002}
		tracks: [{name: "v720", kind: "video", bandwidth: 1_200_000}]
	}
}
