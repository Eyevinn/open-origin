// A udp or rtp input's unicast bind is UDP, and so is the SRT door, so the
// input may not take the door's port on one interface (dev-524). An input bound
// to 0.0.0.0 collides with a door on a specific address, and an rtp input is
// checked the same way. A multicast input binds the group's port on every
// interface before it joins, so it collides with the door whatever the door's
// host (dev-529); inputs still share ports among themselves (ING-3).
listeners: srt: {host: "127.0.0.1", port: 6000}
channels: news: inputs: main: {
	address: {transport: "udp", host: "0.0.0.0", port: 6000}
	tracks: [{name: "v1", kind: "video", bandwidth: 5_000_000}]
}
channels: sports: inputs: main: {
	address: {transport: "rtp", host: "127.0.0.1", port: 6000}
	tracks: [{name: "v1", kind: "video", bandwidth: 5_000_000}]
}
channels: weather: inputs: main: {
	address: {transport: "udp", host: "239.1.1.1", port: 6000}
	tracks: [{name: "v1", kind: "video", bandwidth: 5_000_000}]
}
