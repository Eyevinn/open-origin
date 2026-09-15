// A declared track spelt the way the packager spells the I-frame track it derives
// from every video rendition (PKG-12, AD-3). Left to run, the operator's bytes and
// the derived track's bytes reach one storage key, the archive refuses whichever
// arrives second, and the symptom is a counter climbing on a channel that reads
// healthy — the same failure a copy-pasted input block has, arriving without
// anybody having copied anything.
channels: news: inputs: hi: {
	address: {transport: "udp", host: "127.0.0.1", port: 5000}
	tracks: [{name: "v1080-iframe", kind: "video", bandwidth: 5_000_000}]
}
