// The third way out of dev-509's rule: a door off loopback with no key of its own
// is not an open door when every listener-mode input routed through it declares
// its own passphraseRef, because each route then refuses an unencrypted
// connection. A caller-mode input is not routed through the door and needs none.
listeners: srt: {host: "0.0.0.0", port: 6000}
channels: news: inputs: {
	hi: {
		address: {transport: "srt", mode: "listener", streamid: "news/hi", passphraseRef: env: "NEWS_HI_KEY"}
		tracks: [{name: "v1", kind: "video", bandwidth: 5_000_000}]
	}
	lo: {
		address: {transport: "srt", mode: "listener", streamid: "news/lo", passphraseRef: env: "NEWS_LO_KEY"}
		tracks: [{name: "v2", kind: "video", bandwidth: 1_000_000}]
	}
	out: {
		address: {transport: "srt", mode: "caller", host: "10.0.0.9", port: 6000}
		tracks: [{name: "v3", kind: "video", bandwidth: 500_000}]
	}
}
