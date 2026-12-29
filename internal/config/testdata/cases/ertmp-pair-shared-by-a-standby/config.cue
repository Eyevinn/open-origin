// A primary and a standby on one channel, both on app "live" and the door-wide
// key: one routing pair for two encoders. "backup" sorts first, so the active
// encoder lands on the standby and the standby's encoder is never reached
// (dev-733). Refused at the later input.
listeners: rtmp: {port: 1935, streamKeyRef: file: "/run/secrets/rtmp-key"}
channels: news: inputs: {
	main: {
		address: {transport: "ertmp", app: "live"}
		tracks: [{name: "v1", kind: "video", bandwidth: 5_000_000}]
	}
	backup: {
		role: "standby"
		address: {transport: "ertmp", app: "live"}
		tracks: [{name: "v1", kind: "video", bandwidth: 5_000_000}]
	}
}
