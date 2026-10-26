// The hls-program-date-time anchor reads each segment's EXT-X-PROGRAM-DATE-TIME,
// which only a pulled playlist carries (PRD F5, F8): a channel with a pushed
// input beside the pulled one is refused, and the refusal names both ways out.
channels: news: {
	anchorSource:    "hls-program-date-time"
	frameRate:       "25"
	segmentDuration: "3.2s"
	inputs: {
		svt: {
			address: {transport: "hls-pull", url: "https://origin.example/live/master.m3u8"}
			tracks: [{name: "v720", kind: "video", bandwidth: 3_000_000, resolution: "1280x720", rendition: "720"}]
		}
		backup: {
			address: {transport: "udp", host: "239.0.0.1", port: 5000}
			tracks: [{name: "v1080", kind: "video", bandwidth: 5_000_000, resolution: "1920x1080"}]
		}
	}
}
