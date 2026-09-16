// Two standbys claiming one name that no active declares. The storage-key
// argument is unchanged one level along: whichever of them the arbiter switches
// to writes under that key, and the other one is waiting to write under it too.
channels: news: inputs: {
	main: {
		address: {transport: "udp", host: "127.0.0.1", port: 5000}
		tracks: [{name: "v1080", kind: "video", bandwidth: 5_000_000}]
	}
	spareA: {
		role:    "standby"
		address: {transport: "udp", host: "127.0.0.1", port: 5002}
		tracks: [
			{name: "v1080", kind: "video", bandwidth: 5_000_000},
			{name: "aud", kind: "audio", bandwidth: 128_000},
		]
	}
	spareB: {
		role:    "standby"
		address: {transport: "udp", host: "127.0.0.1", port: 5003}
		tracks: [
			{name: "v1080", kind: "video", bandwidth: 5_000_000},
			{name: "aud", kind: "audio", bandwidth: 128_000},
		]
	}
}
