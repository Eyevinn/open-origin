// The default combination of the two most ordinary values in broadcast, refused
// (dev-179). 29.97 fps is what most of North American television runs at and two
// seconds is the segmentDuration every example in this repository uses — and at
// 240000 units a second a 30000/1001 frame is 8008 units, a two-second segment is
// 480000, and 480000 = 59·8008 + 7528.
//
// A channel that declares its frame rate is a channel that opens a Configuration
// before its first ingest and goes on air on slate (GEN-5). This grid gives the
// generator no frame positions to fill, so that channel would go on air in order
// to serve nothing — and no encoder cadence can land on its boundaries either
// (PKG-6), so the live media it is waiting for could not be packaged on it. The
// reason names both and names the segmentDuration to type instead.
channels: news: {
	frameRate:       "30000/1001"
	segmentDuration: "2s"
	inputs: main: {
		address: {transport: "udp", host: "127.0.0.1", port: 5000}
		tracks: [
			{name: "v1080", kind: "video", codec: "avc", bandwidth: 5_000_000, resolution: "1920x1080"},
			{name: "a-main", kind: "audio", codec: "aac", bandwidth: 128_000, channels: 2},
		]
	}
}
