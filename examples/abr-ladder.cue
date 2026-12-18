// examples/abr-ladder.cue — one channel, three single-program inputs, one ladder.
// A pre-encoded ABR ladder is N transport streams and not one: the encoder built
// them, and open-origin packages what it is given (ADR-0012).
//
//	open-origin serve -config examples/abr-ladder.cue
//
// Feed it with the two-rendition command from docs/internal/ffmpeg-references.md, extended
// to three legs. One process and one source, so the IDRs are aligned across the
// renditions — which is the encoder contract this channel depends on and cannot
// fix (PKG-6):
//
//	ffmpeg -re -f lavfi -i "testsrc2=size=1920x1080:rate=25" -f lavfi -i "sine=f=1000" \
//	  -map 0:v -map 1:a -s:v 1920x1080 -b:v 6000k -g 50 -keyint_min 50 -sc_threshold 0 \
//	    -c:v libx264 -c:a aac -b:a 128k -f mpegts "udp://127.0.0.1:5000?pkt_size=1316" \
//	  -map 0:v -map 1:a -s:v 1280x720  -b:v 3000k -g 50 -keyint_min 50 -sc_threshold 0 \
//	    -c:v libx264 -c:a aac -b:a 128k -f mpegts "udp://127.0.0.1:5001?pkt_size=1316" \
//	  -map 0:v -map 1:a -s:v 960x540   -b:v 1200k -g 50 -keyint_min 50 -sc_threshold 0 \
//	    -c:v libx264 -c:a aac -b:a 128k -f mpegts "udp://127.0.0.1:5002?pkt_size=1316"
//
// Every leg carries audio, and exactly one input claims it. The other two legs'
// audio PIDs are streams no declared track claims: they are named once in the log
// and otherwise untouched, which is the same posture an SCTE-35 or teletext PID
// riding a feed gets. Declaring the same track name on two inputs would be two
// streams of bytes competing for one storage key, so the channel refuses it.
//
// Once it is running, on the public delivery listener:
//
//	curl -s localhost:8081/channels/ladder/dash/manifest.mpd
//	curl -s localhost:8081/channels/ladder/hls/index.m3u8
//
// and on the control listener, the two series a ladder needs that a single-track
// channel does not:
//
//	curl -s localhost:8080/metrics | grep -E 'track_missing|channel_state'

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

channels: ladder: {
	inputs: {
		hi: {
			address: {
				transport: "udp"
				host:      "127.0.0.1"
				port:      5000
			}
			// The audio track is declared here and nowhere else. A track name is a
			// storage-key component, so it belongs to one input by construction.
			//
			// No language, deliberately: the feed above is a 1 kHz sine and has
			// none. An operator who knows adds language: "sv" here and the
			// manifests state it; nobody does, so they state nothing — HLS's
			// LANGUAGE and DASH's @lang are both optional, and the placeholder
			// that used to stand in for this ("und") is a MUST-fix finding in
			// Apple's mediastreamvalidator.
			tracks: [
				{name: "v1080", kind: "video", bandwidth: 6_000_000},
				{name: "a-main", kind: "audio", bandwidth: 128_000},
			]
		}
		mid: {
			address: {
				transport: "udp"
				host:      "127.0.0.1"
				port:      5001
			}
			tracks: [
				{name: "v720", kind: "video", bandwidth: 3_000_000},
			]
		}
		lo: {
			address: {
				transport: "udp"
				host:      "127.0.0.1"
				port:      5002
			}
			// codec is an expectation, validated and never used: resolution and
			// framerate are always discovered, and declaring one asks for a
			// mismatch to be alarmed rather than for a value to be trusted.
			tracks: [
				{name: "v540", kind: "video", bandwidth: 1_200_000, codec: "avc"},
			]
		}
	}

	// The bandwidths above are declarations and floors, not the whole answer. HLS
	// requires BANDWIDTH to be the peak a variant actually delivers, so a manifest
	// states the larger of the declaration and what the segments have weighed —
	// this feed runs a few percent over its -b:v targets, as x264 does, and the
	// manifests say so rather than repeating the target. Declaring high is still
	// an operator's choice and survives; declaring low is corrected by the bytes.

	// The grid's d. Every leg above is -g 50 at 25 fps, so the IDR cadence is
	// exactly 2 s and an IDR lands on every grid boundary. A leg with a different
	// -g is refused by name rather than packaged into segments that cannot start
	// on a random-access point (TIME-1, PKG-6).
	segmentDuration: "2s"

	chunkDuration: "500ms"
	window:        "60s"

	// The default, stated because a ladder is where it matters. At start, a
	// declared track whose input never arrives rejects the channel and names the
	// track: at that moment the likeliest cause is a wrong port, and going on air
	// with a silently thinner ladder hides it. Once running, the rule is the
	// opposite and is not configurable — a rendition lost mid-stream continues
	// degraded on the rest (ADR-0012).
	startPolicy: "strict"
}
