// Each #Track bound on a track of its own, so each message is about one
// field. A name is a storage-key component and cannot be empty; kind is video
// or audio; bandwidth is what a manifest advertises and zero advertises
// nothing; a PID is thirteen bits; and this build fills one or two audio
// channels.
channels: news: inputs: main: {
	address: {transport: "udp", host: "239.0.0.7", port: 5000}
	tracks: [
		{name: "", kind: "video", bandwidth: 5_000_000},
		{name: "subs", kind: "subtitle", bandwidth: 10_000},
		{name: "v540", kind: "video", bandwidth: 0},
		{name: "v360", kind: "video", bandwidth: 800_000, pid: 8192},
		{name: "a-main", kind: "audio", bandwidth: 128_000, channels: 6},
	]
}
