// examples/cold-start.cue — a channel that goes on air on slate before its
// first packet ever arrives (GEN-5).
//
//	open-origin serve -config examples/cold-start.cue
//
// Then, deliberately, *do not start a feed*. Every other example in this
// directory is written to be fed; this one is written to be watched while it is
// not. Within ten seconds the channel is serving:
//
//	curl -s localhost:8081/channels/demo/hls/index.m3u8
//	curl -s localhost:8080/metrics | grep channel_state
//
// and `channel_state{state="FILLER"}` is 1 while `state="LIVE"` never has been.
// Point a player at the multivariant playlist and it plays colour bars with the
// outage clock burnt in. When a feed does start, the parameter sets either match
// what was synthesised — and the media is adopted with no Configuration
// boundary at all, the playlist carrying on across the join — or they do not,
// and a second Configuration opens through the ordinary path.
//
// **Expect the second one for video.** Matching means byte-identical parameter
// sets, and the synthesised ones are this build's own encoder's: slate is coded
// AVC Baseline and x264 defaults to High, so any ordinary feed differs in its
// SPS and opens a boundary — `EXT-X-DISCONTINUITY` and a new init, and a
// visible re-initialisation in a player. The audio half genuinely can match,
// which is why the channel count below is worth getting right: the feed command
// above is mono, so this file declares one channel and the records come out
// identical. Declaring two against that feed would open a boundary for the
// audio alone as well.
//
// The same feed the other examples use, for when you want the second half:
//
//	ffmpeg -re -f lavfi -i "testsrc2=size=1280x720:rate=25" \
//	  -f lavfi -i "sine=frequency=1000:sample_rate=48000" \
//	  -c:v libx264 -g 50 -keyint_min 50 -sc_threshold 0 -c:a aac -b:a 128k \
//	  -f mpegts "udp://127.0.0.1:5000?pkt_size=1316"
//
// **What makes this channel different is the declaration, and nothing else.**
// There is no cold-start switch. A channel may open a Configuration before its
// first ingest exactly when it has said what that Configuration is: the
// channel's frameRate, because a grid has one frame rate and not one per
// rendition, plus every video track's resolution and every audio track's
// channels. Take any one of those three away and this file stops being a
// cold-start channel — it becomes a document the loader refuses, naming the leaf
// that would complete it, because a channel that has described most of a format
// is not something to go on air with.
//
// Declaring none of it is the other legal shape, and it is what every other
// example does: those channels are relying on discovery, and a channel relying
// on discovery whose input never arrives still fails by name at its ten-second
// start deadline, exactly as it did before this feature existed. There is no
// third state that limps.
//
// The declaration is a starting point and not a constraint. Codec, resolution
// and frame rate are discovered for a channel that is receiving media — a
// Configuration is what the stream said it was — and that is unchanged here.
// These values are what the channel synthesises from while there is nothing to
// ask.
//
// One limit worth knowing before relying on it: slate is coded, so a declaring
// channel may only declare a codec this build can code. That is AVC video and
// AAC audio (internal/slate); a channel that declared HEVC would be refused at
// load time rather than serving bytes no client can decode. The codec fields
// below are therefore stating what is already the only possibility, which is
// why they are the one part of this file you could delete without changing what
// the channel does.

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
}

logging: {
	handler: "text"
	level:   "info"
	utc:     true
}

node: role: "all-in-one"

channels: demo: {
	// The grid's frame rate, as an exact ratio. "25" here; "30000/1001" is the
	// spelling for 29.97, and it is a ratio rather than a float because a grid
	// that counted in 29.97 would drift against the wall clock it is anchored
	// to.
	frameRate: "25"

	segmentDuration: "2s"
	chunkDuration:   "500ms"
	window:          "60s"

	inputs: main: {
		address: {
			transport: "udp"
			host:      "127.0.0.1"
			port:      5000
		}
		tracks: [
			{
				name:      "v720"
				kind:      "video"
				bandwidth: 4_000_000
				codec:     "avc"

				// The coded size the slate is drawn and coded at, and the size
				// the synthesised init segment describes. A feed that arrives at
				// a different size is a different Configuration, which is the
				// ordinary boundary and not an error.
				resolution: "1280x720"
			},
			{
				name:      "a-main"
				kind:      "audio"
				bandwidth: 128_000
				codec:     "aac"

				// The audio half of the same declaration. It decides which
				// committed silence frame the filler uses — there is one per
				// channel count — so a stereo channel filled with the mono frame
				// would be a track whose samples do not describe themselves.
				//
				// One, not two, because the feed command in this file's header is
				// a mono sine: the declaration and the feed have to agree, or the
				// arriving audio is a Configuration boundary of its own. A stereo
				// contribution feed declares 2 here.
				channels: 1
			},
		]
	}

	// Nothing about the filler block is required for cold start; it is here
	// because a channel that will be *seen* on slate before it is seen on air is
	// the one channel whose slate appearance is worth choosing deliberately.
	filler: appearance: {
		pattern: "bars"

		// Left on, which is the default, and for this channel it is the point:
		// the overlay's clock is how an operator tells a channel that has never
		// received a packet from one that lost its feed a minute ago. A
		// consumer-facing channel would turn it off.
		overlay: true
	}
}
