// A channel declares the whole of its media format or none of it (GEN-5).
//
// Declaring it is what lets a channel open a Configuration and be on air on
// slate before its first ingest, and that is only defensible when the ladder is
// written down: a frame rate with a rendition's resolution missing is precisely
// the "ladder nobody knows is thin" the start deadline exists to refuse. Every
// leaf that would complete the declaration is named, because an operator who
// forgot two of them wants one edit rather than two restarts.
channels: news: {
	frameRate: "25"
	inputs: main: {
		address: {transport: "udp", host: "127.0.0.1", port: 5000}
		tracks: [
			{name: "v720", kind: "video", bandwidth: 3_000_000},
			{name: "a-main", kind: "audio", bandwidth: 128_000},
		]
	}
}
