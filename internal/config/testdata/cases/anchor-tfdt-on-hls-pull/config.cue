// cmaf-ingest-tfdt is a CMAF-Ingest encoder's own tfdt. A pulled input's tfdt
// is its origin's and reaches wall-clock only through the playlist's PDT, so it
// is refused under that anchor, and the refusal names hls-program-date-time
// (#1247, lead, auto-accepted). Under arrival-time it is admitted.
channels: news: {
	anchorSource: "cmaf-ingest-tfdt"
	frameRate:    "25"
	inputs: svt: {
		address: {transport: "hls-pull", url: "https://origin.example/live/master.m3u8"}
		tracks: [{name: "v720", kind: "video", bandwidth: 3_000_000, resolution: "1280x720", rendition: "720"}]
	}
}
