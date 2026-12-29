// Two per-input stream keys that name one secret are one key: both inputs on
// app "live" hold one routing pair, and only the first is ever reached (dev-733).
// The door has a key of its own, which neither input takes.
listeners: rtmp: {port: 1935, streamKeyRef: file: "/run/secrets/rtmp-key"}
channels: alpha: inputs: main: {
	address: {transport: "ertmp", app: "live", streamKeyRef: env: "RTMP_KEY"}
	tracks: [{name: "v1", kind: "video", bandwidth: 5_000_000}]
}
channels: beta: inputs: main: {
	address: {transport: "ertmp", app: "live", streamKeyRef: env: "RTMP_KEY"}
	tracks: [{name: "v1", kind: "video", bandwidth: 5_000_000}]
}
