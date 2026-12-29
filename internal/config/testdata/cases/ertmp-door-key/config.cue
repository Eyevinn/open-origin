// A door-wide stream key admits every eRTMP input that declares none of its own,
// for a deployment that would rather rotate one secret than one per input
// (dev-285). The input's key is optional so that this document can be written.
listeners: rtmp: {port: 1935, streamKeyRef: file: "/run/secrets/rtmp-key"}
channels: news: inputs: main: {
	address: {transport: "ertmp", app: "live"}
	tracks: [{name: "v1", kind: "video", bandwidth: 5_000_000}]
}
