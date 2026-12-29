// A listener-mode input is reached by the streamid <channel>/<input>, which the
// door splits at its one '/', so an input whose name holds a '/', or whose
// channel's does, is one no streamid reaches (dev-616). Each streamid here is the
// one the refusal used to ask for, "news/a/b" and "a/b/main", which is the one
// the operator wrote: the refusal is of the name, and says which.
listeners: srt: {host: "127.0.0.1", port: 6000}
channels: news: inputs: "a/b": {
	address: {transport: "srt", mode: "listener", streamid: "news/a/b"}
	tracks: [{name: "v1", kind: "video", bandwidth: 5_000_000}]
}
channels: "a/b": inputs: main: {
	address: {transport: "srt", mode: "listener", streamid: "a/b/main"}
	tracks: [{name: "v1", kind: "video", bandwidth: 5_000_000}]
}

// A route the door refuses for another reason, here a channel named like
// the access-control marker, is no '/' in a name and keeps the streamid
// rule's own message.
channels: "#!::x": inputs: main: {
	address: {transport: "srt", mode: "listener", streamid: "#!::x/main"}
	tracks: [{name: "v1", kind: "video", bandwidth: 5_000_000}]
}
