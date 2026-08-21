// An input carrying two streams of one kind is how a muxed ladder arrives, and it
// is the one case where the operator has to name PIDs. Matching by kind alone pairs
// the declarations against the PMT's PIDs in order, which is deterministic and
// arbitrary: the 5 Mbps bandwidth would attach to whichever video PID happened to
// come first. A player then switches *down* to the higher bitrate while every
// signal the node exports stays green, so the selector is required rather than
// recommended.
channels: news: inputs: muxed: {
	address: {transport: "udp", host: "239.0.0.7", port: 5000}
	tracks: [
		{name: "v1080", kind: "video", bandwidth: 5_000_000},
		{name: "v540", kind: "video", bandwidth: 1_200_000},
		{name: "a-main", kind: "audio", bandwidth: 128_000},
	]
}
