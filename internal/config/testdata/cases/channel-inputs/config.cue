// A channel binding N single-program transport streams (ADR-0012): two video
// renditions and an audio track, which is the shape a pre-encoded ABR ladder
// arrives in. Addresses are structured fields rather than URL strings, so a
// typo'd key is a validation error and not a runtime surprise.
//
// Everything the stream states — codec, resolution, framerate — is discovered. The
// operator declares the three things it cannot: the track names, which are
// storage key components, the per-track bandwidth a manifest requires, and the
// audio track's language — optional, because an operator who does not know one
// gets a manifest with no LANGUAGE rather than a placeholder.
channels: news: {
	inputs: {
		hi: {
			address: {transport: "udp", host: "239.0.0.7", port: 5000, interface: "en0"}
			tracks: [{name: "v1080", kind: "video", bandwidth: 5_000_000}]
		}
		lo: {
			address: {transport: "rtp", host: "239.0.0.7", port: 5001, allowSources: ["10.0.0.1"]}
			tracks: [{name: "v540", kind: "video", bandwidth: 1_200_000, codec: "avc"}]
		}
		aud: {
			address: {transport: "udp", host: "239.0.0.7", port: 5002}
			tracks: [{name: "a-main", kind: "audio", bandwidth: 128_000, language: "sv", pid: 257}]
		}
	}
	segmentDuration: "4s"
	chunkDuration:   "1s"
	window:          "5m"
}
