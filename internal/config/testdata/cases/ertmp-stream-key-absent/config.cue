// An eRTMP publish is admitted by its stream key: the input's own, or else the
// door-wide listeners.rtmp.streamKeyRef. An input with neither is one no publish
// could ever match, so it is refused at load rather than at start.
listeners: rtmp: port: 1935
channels: news: inputs: main: {
	address: {transport: "ertmp", app: "live"}
	tracks: [{name: "v1", kind: "video", bandwidth: 5_000_000}]
}
