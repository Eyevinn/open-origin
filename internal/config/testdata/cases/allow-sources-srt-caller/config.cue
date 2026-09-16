// The other half of allow-sources-unicast beside it, and the pair is the point:
// `allowSources` is one field name meaning two mechanisms, so the two cases
// read together.
//
// On a multicast group it is a source-specific join and the *kernel* filters
// senders, which is why the case beside this one refuses it on a unicast host.
// On an SRT **listener** it is a comparison the node makes in its accept path
// before a connection is admitted, so it filters exactly what it says on a host
// that is not a group — and a listener-mode input has no host at all. That
// shape loads (see TestAnSRTListenerInputMayNameItsPeers).
//
// On an SRT **caller** it is neither. A caller dials one peer and accepts
// nothing, so there is no accept path to compare anything in: the list would be
// addresses nothing is ever held against. Refused by name, in the operator's
// words rather than as CUE's "field not allowed", because the rule is a
// relation between `mode` and this field and the loader is where those live.
channels: news: inputs: main: {
	address: {
		transport: "srt", mode: "caller", host: "10.0.0.9", port: 6000
		allowSources: ["10.0.0.4"]
	}
	tracks: [{name: "v1", kind: "video", bandwidth: 5_000_000}]
}
