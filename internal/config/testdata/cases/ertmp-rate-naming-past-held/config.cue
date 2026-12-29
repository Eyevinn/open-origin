// A ladder of three eRTMP renditions and four AAC tracks, one publish per
// video and audio pair as the door takes them, that declares no
// format is refused at load (dev-1873): on a millisecond clock a 23.976 fps
// source is named only after maxRateSteps frames, and the stage holds every
// unit until then, more than DefaultMaxHeld, so the channel would never start.
listeners: rtmp: {port: 1935, streamKeyRef: file: "/run/secrets/rtmp-key"}
channels: news: inputs: {
	hi: {
		address: {transport: "ertmp", app: "hi"}
		tracks: [
			{name: "v1080", kind: "video", bandwidth: 6_000_000},
			{name: "en", kind: "audio", bandwidth: 128_000},
		]
	}
	mid: {
		address: {transport: "ertmp", app: "mid"}
		tracks: [
			{name: "v720", kind: "video", bandwidth: 3_000_000},
			{name: "sv", kind: "audio", bandwidth: 128_000},
		]
	}
	lo: {
		address: {transport: "ertmp", app: "lo"}
		tracks: [
			{name: "v540", kind: "video", bandwidth: 1_500_000},
			{name: "fi", kind: "audio", bandwidth: 128_000},
		]
	}
	commentary: {
		address: {transport: "ertmp", app: "commentary"}
		tracks: [{name: "no", kind: "audio", bandwidth: 128_000}]
	}
}
