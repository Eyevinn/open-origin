// SRT's latency is the TSBPD delay, and gosrt reads a zero as "use my
// default": "0s" would not be no delay but the library's number, silently. The
// bound is on both directions a node takes a connection in — the door every
// listener-mode connection arrives at, and a caller-mode input's own dial.
listeners: srt: {port: 6000, latency: "-120ms"}
channels: news: inputs: main: {
	address: {transport: "srt", mode: "caller", host: "10.0.0.9", port: 6000, latency: "0s"}
	tracks: [{name: "v1", kind: "video", bandwidth: 5_000_000}]
}
