// examples/redundant-inputs.cue — one channel, one piece of content, two feeds.
// Hot/standby input redundancy (ING-13, m3-contribution AD-5): the active
// carries the channel, the standby is connected and metered continuously, and a
// failover is a decision rather than a connection setup.
//
//	open-origin serve -config examples/redundant-inputs.cue
//
// Feed it from **two independent encoders**, not one fanned out to two ports.
// That is the whole of what this example is for, and the reason is worth reading
// before the configuration: one feed relayed to two ports returns the same PTS
// on both, so a switch continues the anchor already in force and opens no new
// Interval at all. That is a perfectly good deployment — a redundant *network
// path* to one encoder — and it is not what these two commands build. Two
// encoders have two clocks, so a switch is a genuine re-anchor: one new Interval
// on the same Configuration, with no segment number reused and
// availabilityStartTime unmoved (TIME-8).
//
//	ffmpeg -re -f lavfi -i "testsrc2=size=1280x720:rate=25" -f lavfi -i "sine=f=1000" \
//	  -map 0:v -map 1:a -c:v libx264 -b:v 3000k -g 50 -keyint_min 50 -sc_threshold 0 \
//	  -c:a aac -b:a 128k -f mpegts "udp://127.0.0.1:5000?pkt_size=1316"
//
//	ffmpeg -re -f lavfi -i "testsrc2=size=1280x720:rate=25" -f lavfi -i "sine=f=440" \
//	  -map 0:v -map 1:a -c:v libx264 -b:v 3000k -g 50 -keyint_min 50 -sc_threshold 0 \
//	  -c:a aac -b:a 128k -f mpegts "udp://127.0.0.1:5001?pkt_size=1316"
//
// Cut the first one and watch the switch. Under switchBack: "preferred" below,
// starting it again returns the channel to it once it has delivered for the
// filler hysteresis window:
//
//	curl -s localhost:8080/metrics | grep -E 'input_active|reanchors_total'
//	curl -s localhost:8080/api/streams | jq '.streams[].sources'
//
// open_origin_input_active{channel="backup-fed",input="..."} is which leg is live,
// one series per input. It is watched and not alarmed: the fact worth paging on
// is the loss that caused the switch, and the freshness and channel-state alarms
// already carry that.

listeners: {
	public: port: 8081
	control: {
		// Loopback, because this example ships with no credential (MON-10).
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

channels: "backup-fed": {
	inputs: {
		main: {
			// The default, stated here because this is the file where the field
			// means something: an input with no role is active, which is why
			// every other example in this directory needs no edit.
			role: "active"
			address: {
				transport: "udp"
				host:      "127.0.0.1"
				port:      5000
			}
			tracks: [
				{name: "v720", kind: "video", bandwidth: 3_000_000},
				{name: "a-main", kind: "audio", bandwidth: 128_000},
			]
		}
		backup: {
			role: "standby"

			// The same track names as the active, which is not a duplicate and
			// is the one pairing the storage-key rule admits: only one of the
			// two legs is ever forwarded, so at every instant exactly one
			// stream of bytes is competing for the key. It is also how the two
			// are paired — the track set is what says which active a standby
			// stands in for, and there is no pairing field.
			//
			// The **whole** video track set, not a subset. A standby for one
			// rung of a multi-rung ladder is refused at load, because a switch
			// on one video track while the others still agreed with the anchor
			// in force is refused by the re-anchor rule: the rung would produce
			// nothing instead of failing over (checkTrackNames says so by
			// name).
			address: {
				transport: "udp"
				host:      "127.0.0.1"
				port:      5001
			}
			tracks: [
				{name: "v720", kind: "video", bandwidth: 3_000_000},
				{name: "a-main", kind: "audio", bandwidth: 128_000},
			]
		}
	}

	// "preferred" returns to the active once it has been healthy for
	// filler.hysteresis below; the default "manual" stays on the standby until
	// an operator moves it. There is no second threshold for the return: the
	// hysteresis window is already "how long real media must be sustained
	// before a recovery is believed", and a switch-back is that question asked
	// about an input instead of a track.
	switchBack: "preferred"

	segmentDuration: "2s"
	chunkDuration:   "500ms"
	window:          "60s"

	filler: {
		// The window both the fill's recovery and the switch-back are believed
		// on. Six seconds is three segments: long enough that a feed flapping
		// once a second moves the audience once, short enough that a real
		// recovery is picked up inside a live window.
		hysteresis: "6s"
	}

	// A standby whose feed has not started yet is an input that never arrived,
	// and "strict" rejects the channel at start and names it — which is the
	// right answer while the likeliest cause is a wrong port. Once running, a
	// leg lost mid-stream is not a start failure: that is what the standby is
	// for.
	startPolicy: "strict"
}
