// A channel takes at most one hls-pull input: failover across two pulled
// origins is out of scope (ADR-0015, ING-13), so an active and a standby
// that are both pulled are refused at load (dev-1379).
channels: news: {
	frameRate:       "25"
	segmentDuration: "3.2s"
	inputs: {
		main: {
			address: {transport: "hls-pull", url: "https://a.example/live/master.m3u8"}
			tracks: [{name: "v720", kind: "video", bandwidth: 3_000_000, resolution: "1280x720", rendition: "720"}]
		}
		backup: {
			role: "standby"
			address: {transport: "hls-pull", url: "https://b.example/live/master.m3u8"}
			tracks: [{name: "v720", kind: "video", bandwidth: 3_000_000, resolution: "1280x720", rendition: "720"}]
		}
	}
}
