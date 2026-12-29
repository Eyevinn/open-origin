// A door key closes the door wherever it binds (dev-509): every connection must
// present it, so an input with no key of its own is guarded by the door's.
listeners: srt: {host: "0.0.0.0", port: 6000, passphraseRef: env: "SRT_DOOR_KEY"}
channels: news: inputs: open: {
	address: {transport: "srt", mode: "listener", streamid: "news/open"}
	tracks: [{name: "v1", kind: "video", bandwidth: 5_000_000}]
}
