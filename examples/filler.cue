// examples/filler.cue — the filler block written out in full, every field away
// from its default (GEN-7, GEN-1, GEN-8).
//
//	open-origin serve -config examples/filler.cue
//
// Feed it with the same baseline command examples/single-track.cue names — this
// file differs in what the channel does when that command *stops*, not in what
// it sends:
//
//	ffmpeg -re -f lavfi -i "testsrc2=size=1280x720:rate=25" \
//	  -f lavfi -i "sine=frequency=1000:sample_rate=48000" \
//	  -c:v libx264 -g 50 -keyint_min 50 -sc_threshold 0 -c:a aac -b:a 128k \
//	  -f mpegts "udp://127.0.0.1:5000?pkt_size=1316"
//
// **Every value here is now acted on.** The block was declared and validated
// before the detector existed — the bargain examples/ha-profile.cue still makes
// for the HA profile — and GEN-7's detector and GEN-4's switchover have since
// landed behind it, so a config repository written for the always-on channel did
// not have to be rewritten. Two limits are worth knowing before trusting it in
// production: filler covers AVC video and AAC audio only (HEVC and AV1 are M3),
// and a closed socket is not yet honoured any faster than silence is, so loss
// always waits out lossTimeout. See docs/user-guide.md section 6.
//
// Nothing here is required. `examples/single-track.cue` declares no filler block
// at all and gets the defaults, which are the values a broadcast channel wants:
// two segments of wait, five seconds of debounce, no deadline, SMPTE bars with
// the clock burnt in, and a short segment for a broken GOP. This file exists to
// show what each of those decisions looks like when an operator disagrees with
// it, and to say why they might.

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
		tracks: [
			{name: "v720", kind: "video", bandwidth: 4_000_000},
			{name: "a-main", kind: "audio", bandwidth: 128_000},
		]
	}

	segmentDuration: "2s"
	chunkDuration:   "500ms"
	window:          "60s"

	filler: {
		// The default is twice segmentDuration — 4 s on this grid — and it is
		// derived rather than written down, so a channel on a 6 s grid waits 12 s
		// instead of inheriting this one's number. Ten seconds is the shape of a
		// contribution feed that is known to hiccup: a satellite receiver
		// reacquiring, or an upstream encoder restarting, is back inside ten
		// seconds often enough that going to slate first would be the more
		// visible event of the two.
		//
		// It is spent per track, not per channel. A feed whose audio encoder dies
		// while video keeps arriving fills audio after ten seconds and leaves the
		// picture alone, and the channel reports DEGRADED rather than FILLER.
		lossTimeout: "10s"

		// Five seconds is the default and is longer than any grid this schema's
		// defaults produce, which is the property that matters — a recovery has to
		// survive a full segment before it is believed. Thirty seconds is for the
		// input that comes back wrong: a receiver that reacquires, delivers two
		// good segments and drops out again would otherwise cost a live→filler
		// transition per attempt, and every transition is a timeline event, a
		// metric edge, and for some players a visible resynchronisation.
		//
		// The cost is paid in the other direction and it is real: the channel
		// stays on slate for thirty seconds after the feed is genuinely healthy.
		// Which of the two is worse is a property of the upstream, which is why
		// this is configuration and not a constant.
		hysteresis: "30s"

		// Zero — the default — means never declare the channel dead, which is what
		// a 24/7 FAST channel wants: slate for a week is a channel that is still
		// on air. An hour is for a channel with an operator on call, where filler
		// past the point of plausible recovery is a fault somebody should be woken
		// for rather than a state to settle into. Reaching it alarms (MON-11); it
		// does not stop the slate.
		//
		// It must be at least lossTimeout, and the loader says so: a deadline
		// shorter than the wait in front of it would declare the channel dead
		// before its first filler segment was ever published.
		maxDuration: "1h"

		appearance: {
			// bars is the default and the broadcast convention for "this is the
			// equipment talking, not the programme". A flat fill is what a channel
			// would rather look off-air than faulty asks for — a consumer-facing
			// FAST channel, typically, where colour bars read as a technical fault
			// to an audience that has no idea what they mean.
			pattern: "color"

			// Read only when pattern is "color", and validated either way: a colour
			// that is a typo is a typo whether or not this channel is currently
			// showing it, and a channel that switches pattern during an incident is
			// a channel that would otherwise discover the typo at the worst moment.
			//
			// Not pure black. #101010 is dark enough to read as "off" and light
			// enough that a monitor wall can tell it apart from a dead SDI input,
			// which is a distinction somebody will need at three in the morning.
			color: "#101010"

			// On by default, because the single most useful fact on a slate is how
			// long it has been up: an operator looking at a wall of monitors can
			// tell a channel that just lost its feed from one that has been down
			// since the small hours without reading a dashboard.
			//
			// Off is for a channel whose slate a viewer sees. "No input 00:41:12"
			// burnt over the picture is an internal diagnostic, and a consumer
			// channel that shows one has published its own incident report.
			overlay: false
		}

		// GEN-8, and deliberately not a clause of the loss detector above: this
		// decision is made at segment completion, on a channel whose input is
		// still live, and the only invariant it serves is that a segment is either
		// valid or not published.
		//
		// short is the default and the only one of the three that publishes
		// nothing the encoder did not send. splice fills the remainder of the
		// broken segment from the slate generator, which is what a channel with a
		// fixed-duration downstream contract wants — an ad server or an affiliate
		// splicer counting segments does not want a short one, and the slate is
		// the only content available that is guaranteed to match the live init.
		// pad, the third option, repeats the last good frame to the boundary; it
		// is the gentlest to look at and the hardest to tell apart from a stalled
		// channel on any signal we export.
		gopPolicy: "splice"
	}
}
