// transport is declared and never sniffed (dev-311). #Address is a disjunction
// discriminated on transport, and a mode and a streamid fit its SRT branch
// alone, so without this refusal the address would load as the SRT listener
// CUE inferred from them.
listeners: srt: port: 6000
channels: news: inputs: in: {
	address: {mode: "listener", streamid: "news/in"}
	tracks: [{name: "v1", kind: "video", bandwidth: 5_000_000}]
}
