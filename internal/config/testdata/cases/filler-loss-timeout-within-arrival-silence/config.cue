// A transport-stream demux marks a tear only after 1 s of silence on its input
// (demux.MaxArrivalSilence, twice TR 101 290's 500 ms PAT interval), so a loss
// timeout no longer than that declares the input lost before the tear can be
// stamped on the media that resumes (dev-2677). No default reaches it: the default
// is twice the grid, and the grid is at least 1 s.
channels: news: {
	filler: lossTimeout: "1s"
	inputs: main: {
		address: {transport: "udp", host: "239.0.0.1", port: 5000}
		tracks: [{name: "v1", kind: "video", bandwidth: 2_000_000, pid: 256}]
	}
}
