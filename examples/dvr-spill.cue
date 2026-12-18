// examples/dvr-spill.cue — the disk spill tier and a window long enough to
// time-shift into. `examples/single-track.cue` with exactly two changes: a
// `segdir`/`segdirQuota` pair on the node, and a ten-minute window instead of
// sixty seconds.
//
//	open-origin serve -config examples/dvr-spill.cue
//
// Feed it with the same baseline command single-track.cue names, unchanged —
// this file differs in what the node does with the segments, not in what the
// encoder sends:
//
//	ffmpeg -re -f lavfi -i "testsrc2=size=1280x720:rate=25" \
//	  -f lavfi -i "sine=frequency=1000:sample_rate=48000" \
//	  -c:v libx264 -g 50 -keyint_min 50 -sc_threshold 0 -c:a aac -b:a 128k \
//	  -f mpegts "udp://127.0.0.1:5000?pkt_size=1316"
//
// What to watch, once it has been running longer than a pack boundary:
//
//	curl -s localhost:8080/metrics | grep -E \
//	  'spill_packs_total|spill_resident_bytes|partition_resident_segments|time_shift_depth'
//
// `spill_packs_total` climbs — one per partition roll, not one per segment.
// **`partition_resident_segments` sits at a small number — around 6 per track —
// and that is correct, not a shortfall.** With a spill tier configured the
// memory ring keeps only a hot tail; the rest of the ten-minute window lives in
// packs on disk and is served from there. Reading that small number as "the
// window is not being retained" is the mistake this example exists to pre-empt.
// The series that does answer for the window is
// `open_origin_time_shift_depth_seconds`, which is the node's depth across both
// tiers and should reach 600 or a little over; the manifest agrees:
//
//	curl -s localhost:8081/channels/demo/dash/manifest.mpd | grep timeShiftBufferDepth
//
// A seek backwards into that depth is what actually exercises the tier: the
// segments near the trailing edge are no longer in RAM, so serving them is a
// pack read.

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

node: {
	role: "all-in-one"

	// A scratch path, deliberately. It is under /tmp because a committed
	// example cannot know this machine's volumes, and naming a plausible-
	// looking production path would be the worse lie: an operator who copies
	// this file gets a directory that is obviously temporary rather than one
	// that quietly survives a reboot it was never sized for. Change it to a
	// real volume before this shape is anything but a demonstration.
	//
	// Nothing stats this at load time — the tier creates it on the way up
	// (store.NewSpill's MkdirAll), and a directory it cannot create fails
	// startup rather than degrading to RAM-only.
	segdir: "/tmp/open-origin-spill"

	// segdir and segdirQuota are one decision written as two fields; setting
	// either alone is a validation error. 1 GiB is far more than this single
	// 4 Mbps rendition needs for ten minutes (~300 MiB with audio), which is
	// the point — the quota here bounds the volume, it is not the thing under
	// test. Lower it below the window's byte size and the janitor starts
	// refusing packs instead, which is examples/capacity-limited.cue's shape
	// applied to disk.
	segdirQuota: "1GiB"
}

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

	// The one channel-level change from single-track.cue. Sixty seconds is a
	// live edge with nowhere to go; ten minutes is a DVR window a player can
	// seek into, and it is long enough that the memory ring alone would be an
	// unreasonable place to keep it — which is what makes the spill tier above
	// load-bearing rather than decorative.
	window: "10m"
}
