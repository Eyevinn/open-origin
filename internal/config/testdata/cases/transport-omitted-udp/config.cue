// transport is declared and never sniffed (dev-311). udp and rtp share one
// #Address branch, so a host and a port fit both and say nothing about the
// framing on the wire: the address is refused by the field it leaves out, not
// reported as a transport CUE could not narrow.
channels: news: inputs: in: {
	address: {host: "239.0.0.7", port: 5000}
	tracks: [{name: "v1", kind: "video", bandwidth: 5_000_000}]
}
