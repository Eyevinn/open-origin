// examples/single-track.cue — one channel, one input, one video track and one
// audio track. The simplest thing that is a real channel.
//
//	fluxpackr serve -config examples/single-track.cue
//
// Feed it with the baseline command from docs/internal/ffmpeg-references.md, which produces
// exactly what this file declares: 1280x720 at 25 fps with a fixed 2 s closed GOP,
// so the encoder's IDR cadence lands on the grid the segmentDuration below fixes,
// and AAC at 48 kHz beside it.
//
//	ffmpeg -re -f lavfi -i "testsrc2=size=1280x720:rate=25" \
//	  -f lavfi -i "sine=frequency=1000:sample_rate=48000" \
//	  -c:v libx264 -g 50 -keyint_min 50 -sc_threshold 0 -c:a aac -b:a 128k \
//	  -f mpegts "udp://127.0.0.1:5000?pkt_size=1316"
//
// Once it is running, on the control listener — the read-only operator page is
// at the root, and the channel list links to each channel's own detail:
//
//	open http://localhost:8080/
//
//	curl localhost:8080/api/streams
//	curl -s localhost:8080/metrics | grep -E 'segment_freshness|channel_state'
//
// and on the public delivery listener:
//
//	curl -s localhost:8081/channels/demo/dash/manifest.mpd
//
// The transport is declared and never sniffed, and the address is structured
// fields rather than a URL — a typo'd field name is a validation error here rather
// than a runtime surprise.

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
			host:      "127.0.0.1"
			port:      5000
		}
		// The names are storage-key components: they appear in every segment URL
		// and every store key for this channel, so they are chosen once and never
		// derived from stream contents. The bandwidths are the one manifest value
		// the stream does not state deterministically.
		tracks: [
			{name: "v720", kind: "video", bandwidth: 4_000_000},
			{name: "a-main", kind: "audio", bandwidth: 128_000},
		]
	}

	// The grid's d. 25 fps against a 2 s closed GOP puts an IDR on every boundary,
	// which is the encoder contract the grid does not bend for (TIME-1, PKG-6).
	segmentDuration: "2s"

	// Delivery-only: one moof plus mdat per chunk, each readable at the live edge
	// the moment it is appended (PKG-2, OUT-7).
	chunkDuration: "500ms"

	// What the manifests advertise as seekable, and the number that sizes the ring
	// behind them.
	window: "60s"
}
