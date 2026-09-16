// A standby is paired with the active it shares track names with, and there is
// no other pairing field — so a standby whose names match no active is a
// standby for nothing, and the arbiter it was written for would never be built.
// The likely typo is the one here: the redundant leg was spelled afresh instead
// of copied.
channels: news: inputs: {
	main: {
		address: {transport: "udp", host: "127.0.0.1", port: 5000}
		tracks: [{name: "v1080", kind: "video", bandwidth: 5_000_000}]
	}
	spare: {
		role:    "standby"
		address: {transport: "udp", host: "127.0.0.1", port: 5002}
		tracks: [{name: "v1080-spare", kind: "video", bandwidth: 5_000_000}]
	}
}
