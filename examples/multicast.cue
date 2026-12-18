// examples/multicast.cue — the single-track channel, contributed over UDP
// multicast instead of unicast. This is the shape a broadcast facility delivers:
// one sender on a group address, any number of receivers joining it.
//
//	open-origin serve -config examples/multicast.cue
//
// Only the input's address block differs from examples/single-track.cue. Everything
// downstream — the grid, the tracks, the window, both listeners — is unchanged,
// because multicast is a property of how the contribution arrives and of nothing
// else.
//
// Feed it with ffmpeg, naming the source interface explicitly. localaddr= is not
// optional here in the way it is for unicast: with more than one route on the host
// the kernel's default choice is usually the wrong one.
//
//	ffmpeg -re -f lavfi -i "testsrc2=size=1280x720:rate=25" \
//	  -f lavfi -i "sine=frequency=1000:sample_rate=48000" \
//	  -c:v libx264 -g 50 -keyint_min 50 -sc_threshold 0 -c:a aac -b:a 128k \
//	  -f mpegts "udp://239.192.0.1:5000?pkt_size=1316&localaddr=$(ipconfig getifaddr en0)"
//
// If nothing arrives, the host's own routing is the first thing to check rather
// than the configuration — `netstat -rn -f inet | grep 224.0.0/4`. A reject route
// there means the kernel will not send the feed at all, which looks from here
// exactly like a channel with a wrong port.

listeners: {
	public: port: 8081
	control: {
		// Loopback, because this example ships with no credential. A control
		// listener on any other address needs one, and binding it without one is
		// a startup refusal rather than a warning (MON-10) — see ha-profile.cue
		// for the configuration a real deployment uses.
		host: "127.0.0.1"
		port: 8080
	}
	drainTimeout: "30s"
}

logging: {
	handler: "text"
	level:   "info"
	utc:     true
}

node: role: "all-in-one"

channels: demo: {
	inputs: main: {
		address: {
			transport: "udp"

			// An administratively scoped group (239.0.0.0/8, RFC 2365) — the range
			// reserved for use inside one organization, which is what a contribution
			// feed is. It is a destination the channel joins, not an address anything
			// binds.
			host: "239.192.0.1"
			port: 5000

			// The field unicast does not have, and the reason this file exists.
			// A group address cannot be resolved to an interface by a routing-table
			// lookup the way a unicast peer can, so the interface the IGMP join
			// happens on is stated rather than inferred (ING-3). On a multi-homed
			// host — a VPN counts, and most laptops have one — leaving this to the
			// default picks the wrong leg and the join silently succeeds against an
			// interface no traffic is on.
			interface: "en0"

			// Optional, and worth setting in production. Anyone on the segment can
			// send to a group, so a source that can be named should be: this is the
			// SSM/ACL allowlist, and without it the channel accepts whatever arrives
			// on the group.
			// allowSources: ["10.0.0.5"]
		}

		tracks: [
			{name: "v720", kind: "video", bandwidth: 4_000_000},
			{name: "a-main", kind: "audio", bandwidth: 128_000},
		]
	}

	segmentDuration: "2s"
	chunkDuration:   "500ms"
	window:          "60s"
}
