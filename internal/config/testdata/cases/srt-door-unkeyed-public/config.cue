// An SRT door on every interface with no passphraseRef admits unencrypted
// publishes from anyone who can reach it (dev-509). The loader refuses it by the
// rule the CMAF-Ingest door's "none" is under (dev-364, MON-10), on the same
// Loopback: an open door is defensible only on loopback, or where every route
// through it takes a key of its own. Here one input has a key and the other does
// not, so the refusal names the one that does not.
listeners: srt: {host: "0.0.0.0", port: 6000}
channels: news: inputs: {
	keyed: {
		address: {transport: "srt", mode: "listener", streamid: "news/keyed", passphraseRef: env: "NEWS_KEYED_KEY"}
		tracks: [{name: "v1", kind: "video", bandwidth: 5_000_000}]
	}
	open: {
		address: {transport: "srt", mode: "listener", streamid: "news/open"}
		tracks: [{name: "v2", kind: "video", bandwidth: 1_000_000}]
	}
}
