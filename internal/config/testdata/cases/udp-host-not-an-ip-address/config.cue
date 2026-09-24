// A udp or rtp input binds the address it names and resolves no host name, so
// "localhost" used to validate here and be refused at start. The loader and the
// socket now say the same thing, and the loader says it first (#290).
channels: news: inputs: main: {
	address: {transport: "udp", host: "localhost", port: 5000}
	tracks: [{name: "v1", kind: "video", bandwidth: 5_000_000}]
}
