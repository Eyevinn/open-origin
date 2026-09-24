// An input's own vocabulary and bounds. An input with no tracks contributes
// nothing to the channel; role is active or standby; a UDP port is a TCP-range
// port; an SRT input's mode is listener or caller; and an eRTMP input's
// republish is refuse or replace.
channels: news: inputs: {
	empty: {
		address: {transport: "udp", host: "239.0.0.7", port: 5000}
		tracks: []
	}
	odd: {
		role: "backup"
		address: {transport: "udp", host: "239.0.0.7", port: 5001}
		tracks: [{name: "v1", kind: "video", bandwidth: 5_000_000}]
	}
	wide: {
		address: {transport: "udp", host: "239.0.0.7", port: 70000}
		tracks: [{name: "v2", kind: "video", bandwidth: 5_000_000}]
	}
	srt: {
		address: {transport: "srt", mode: "rendezvous"}
		tracks: [{name: "v3", kind: "video", bandwidth: 5_000_000}]
	}
	rtmp: {
		address: {transport: "ertmp", app: "live", streamKeyRef: env: "KEY", republish: "steal"}
		tracks: [{name: "v4", kind: "video", bandwidth: 5_000_000}]
	}
}
