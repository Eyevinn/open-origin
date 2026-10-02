// examples/srt-abr-ladder.cue — one channel, three renditions, all three arriving
// at one SRT door (ING-4, PKG-6).
//
//	fluxpackr serve -config examples/srt-abr-ladder.cue
//
// This is examples/abr-ladder.cue's channel over a contribution door instead of
// three UDP ports. The difference is the whole point of a door: the three legs
// do not arrive at three ports this channel owns — they arrive at one listener
// the node binds, and each leg is routed to its input by the `streamid` it
// presents. `srt-in/hi` reaches the `hi` input and nothing else does, because SRT
// stream IDs are matched exactly: a prefix match would let one leg claim
// another's feed.
//
// It exists because the seven always-on scenarios are re-run over SRT by hand,
// and the first of them is the ABR ladder. Copying examples/contribution-doors.cue
// does not serve that scenario — its `srt-in` channel declares one rendition.
//
// **Write the passphrase before starting the node.** A secret reference is
// resolved once, at bind, so a file that arrives later is a startup failure
// rather than a late success:
//
//	umask 077
//	printf 'a-passphrase-of-at-least-ten-characters' > /tmp/fluxpackr-srt-passphrase
//
// **Feed all three legs from one ffmpeg.** One process and one source, so the
// IDRs are aligned across the renditions — the encoder contract this channel
// depends on and cannot fix (PKG-6). `-f mpegts` goes before each `srt://`
// output, because ffmpeg cannot infer a container for a connection it has not
// made yet; without it the run dies with "Unable to find a suitable output
// format".
//
//	ffmpeg -re -f lavfi -i "testsrc2=size=1920x1080:rate=25" -f lavfi -i "sine=f=1000" \
//	  -map 0:v -map 1:a -s:v 1920x1080 -b:v 6000k -g 50 -keyint_min 50 -sc_threshold 0 \
//	    -c:v libx264 -c:a aac -b:a 128k -f mpegts \
//	    "srt://127.0.0.1:5010?mode=caller&latency=120000&streamid=srt-in/hi&passphrase=a-passphrase-of-at-least-ten-characters&pkt_size=1316" \
//	  -map 0:v -map 1:a -s:v 1280x720  -b:v 3000k -g 50 -keyint_min 50 -sc_threshold 0 \
//	    -c:v libx264 -c:a aac -b:a 128k -f mpegts \
//	    "srt://127.0.0.1:5010?mode=caller&latency=120000&streamid=srt-in/mid&passphrase=a-passphrase-of-at-least-ten-characters&pkt_size=1316" \
//	  -map 0:v -map 1:a -s:v 960x540   -b:v 1200k -g 50 -keyint_min 50 -sc_threshold 0 \
//	    -c:v libx264 -c:a aac -b:a 128k -f mpegts \
//	    "srt://127.0.0.1:5010?mode=caller&latency=120000&streamid=srt-in/lo&passphrase=a-passphrase-of-at-least-ten-characters&pkt_size=1316"
//
// `latency=120000` is microseconds — the protocol's own 120 ms default, stated
// rather than left to the library because it is the number an SRT deployment is
// tuned by. It is the *caller's* half of the negotiation: this door's own TSBPD
// latency is not configurable from any document, which is a missing knob rather
// than a false claim anywhere.
//
// **All three legs must connect inside ten seconds, and a missed deadline is not
// recoverable by reconnecting.** `startPolicy: "strict"` below is the default,
// and a strict channel that misses its start deadline fails, closes its branch
// and **withdraws its route from the door** — after which every later publish on
// that streamid is refused `route` indefinitely, with no restart counter moving,
// while the door goes on accepting connections. Start the node first, then the
// one ffmpeg; if you lose the window, restart the node rather than the feed.
//
// Once it is running, on the public delivery listener:
//
//	curl -s localhost:8081/channels/srt-in/dash/manifest.mpd
//	curl -s localhost:8081/channels/srt-in/hls/index.m3u8
//
// and the two series a ladder needs that a single-track channel does not, plus
// the one this transport adds — a door refusal is counted by reason, so a leg
// that never appears is distinguishable from one that was turned away:
//
//	curl -s localhost:8080/metrics | grep -E 'track_missing|channel_state'
//	curl -s localhost:8080/metrics | grep -E 'ingest_refusals_total'
//
// and what each input actually is, which is the reading that tells a wrong
// streamid from a wrong port:
//
//	curl -s localhost:8080/api/streams | jq '.channels[].inputs'
listeners: {
	control: {
		// Loopback, because this example ships with no credential. A control
		// listener on any other address needs one, and binding it without one is
		// a startup refusal rather than a warning (MON-10).
		host: "127.0.0.1"
		port: 8080
	}
	public: {host: "0.0.0.0", port: 8081}

	srt: {
		host: "0.0.0.0", port: 5010
		// SRT's encryption *is* its admission rule: refusing a connection and
		// encrypting it are the same act, so a door with no passphrase admits
		// unencrypted connections. The loader refuses one off loopback unless
		// every listener input below declares a passphraseRef of its own
		// (#509), so this door on 0.0.0.0 needs this line or those.
		passphraseRef: file: "/tmp/fluxpackr-srt-passphrase"
		// Three legs, so the connection bound is three and not one. Zero would
		// mean no limit rather than "refuse everything" — declaring a door must
		// not be a way to break it — and every refusal is counted under a named
		// reason, so an operator can watch what a bound would have refused
		// before they set it.
		limits: {connections: 3, attemptsPerMinute: 60, bytesPerSecond: 25_000_000}
	}

	drainTimeout: "30s"
}

logging: {handler: "text", level: "info", utc: true}
node: role: "all-in-one"

channels: "srt-in": {
	inputs: {
		hi: {
			address: {
				transport: "srt", mode: "listener", streamid: "srt-in/hi"
				// A peer allowlist this node compares in the accept path, before
				// a connection is admitted and before a payload byte is read. On
				// a multicast group the same field name is a kernel join; here it
				// is this process's own comparison, which is why it filters
				// exactly what it says on any host.
				allowSources: ["127.0.0.1"]
			}
			// The audio track is declared here and nowhere else. A track name is
			// a storage-key component, so it belongs to one input by
			// construction, and declaring the same name on two inputs would be
			// two streams of bytes competing for one key.
			//
			// The other two legs carry audio too — the ffmpeg command above maps
			// it into all three — and those PIDs are streams no declared track
			// claims: named once in the log and otherwise untouched, the same
			// posture an SCTE-35 or teletext PID riding a feed gets.
			//
			// No language, deliberately: the feed above is a 1 kHz sine and has
			// none. An operator who knows adds language: "sv" here and the
			// manifests state it.
			tracks: [
				{name: "v1080", kind: "video", bandwidth: 6_000_000},
				{name: "a-main", kind: "audio", bandwidth: 128_000},
			]
		}
		mid: {
			address: {
				transport: "srt", mode: "listener", streamid: "srt-in/mid"
				allowSources: ["127.0.0.1"]
			}
			tracks: [
				{name: "v720", kind: "video", bandwidth: 3_000_000},
			]
		}
		lo: {
			address: {
				transport: "srt", mode: "listener", streamid: "srt-in/lo"
				allowSources: ["127.0.0.1"]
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
	// this feed runs a few percent over its -b:v targets, as x264 does.

	// The grid's d. Every leg above is -g 50 at 25 fps, so the IDR cadence is
	// exactly 2 s and an IDR lands on every grid boundary.
	//
	// **It must also hold a whole number of frames, and at some rates no
	// whole-second duration does.** A 30000/1001 frame is 8008 ticks of the
	// 240000 grid and a two-second segment is 480000, which holds 59 of them and
	// leaves 7528 over — so a 29.97 fps feed needs "2.002s" here. Such a channel
	// is refused at load with the duration to type instead, rather than going on
	// air with no filler and no IDR cadence that divides d.
	segmentDuration: "2s"

	chunkDuration: "500ms"

	// Sixty seconds of time-shift. A DVR seek is played from this window, so a
	// walkthrough that wants to seek further back raises it here rather than
	// discovering the edge mid-sitting.
	window: "60s"

	// The default, stated because a ladder is where it matters — and see the note
	// above about what a missed deadline costs on a door. At start, a declared
	// track whose input never arrives rejects the channel and names the track: at
	// that moment the likeliest cause is a wrong streamid, and going on air with a
	// silently thinner ladder hides it. Once running the rule is the opposite and
	// is not configurable — a rendition lost mid-stream continues degraded on the
	// rest (ADR-0012), which is scenario 6's subject.
	startPolicy: "strict"
}
