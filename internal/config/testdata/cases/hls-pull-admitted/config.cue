// An hls-pull input on the hls-program-date-time anchor that every rule admits
// (ING-15, ADR-0015, dev-1247): a master URL, a cap, an allowHosts entry, a
// rendition per track, two video tracks with no pid, the format declared and
// segmentDuration left to the source. It loads: dev-1248 registers the reader,
// and the effective document keeps segmentDuration unset until the first read.
channels: news: {
	anchorSource: "hls-program-date-time"
	frameRate:    "25"
	inputs: svt: {
		address: {
			transport:    "hls-pull"
			url:          "https://origin.example/live/master.m3u8"
			maxBandwidth: 3_000_000
			allowHosts: ["cdn.example"]
		}
		tracks: [
			{name: "v720", kind: "video", bandwidth: 3_000_000, resolution: "1280x720", rendition: "720"},
			{name: "v360", kind: "video", bandwidth: 800_000, resolution: "640x360", rendition: "360"},
			{name: "a-main", kind: "audio", bandwidth: 128_000, channels: 2, rendition: "audio"},
		]
	}
}
