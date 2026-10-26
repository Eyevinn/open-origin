// maxBandwidth is a cap in b/s on a video rendition's BANDWIDTH (ADR-0015), so
// it is positive: a negative one is refused by the schema, naming the field.
channels: news: inputs: svt: {
	address: {transport: "hls-pull", url: "https://origin.example/live/master.m3u8", maxBandwidth: -1}
	tracks: [{name: "v720", kind: "video", bandwidth: 3_000_000, rendition: "720"}]
}
