// Two channels copied from one example: each input says app "live" and takes
// the door-wide key, so both hold the routing pair (live, the door's key). The
// door routes a publish to the first input that matches, so every encoder lands
// on alpha and beta is never reached (dev-733). Refused at the later input.
listeners: rtmp: {port: 1935, streamKeyRef: file: "/run/secrets/rtmp-key"}
channels: alpha: inputs: main: {
	address: {transport: "ertmp", app: "live"}
	tracks: [{name: "v1", kind: "video", bandwidth: 5_000_000}]
}
channels: beta: inputs: main: {
	address: {transport: "ertmp", app: "live"}
	tracks: [{name: "v1", kind: "video", bandwidth: 5_000_000}]
}
