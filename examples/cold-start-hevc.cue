// examples/cold-start-hevc.cue — cold-start.cue's HEVC sibling: a channel that
// goes on air on slate before its first packet ever arrives, coded HEVC (GEN-5).
//
//	fluxpackr serve -config examples/cold-start-hevc.cue
//
// Read cold-start.cue first. Everything it says about *why* a channel may open a
// Configuration before its first ingest — the declaration is the whole of it,
// there is no cold-start switch, half a declaration is refused by name — is true
// here word for word and is not repeated. What follows is only what changes when
// the declared codec is `hevc`, and all of it was measured rather than reasoned
// about (issue #107, docs/user-guide.md section 6.5).
//
// # The feed, and what it does to this channel
//
//	ffmpeg -re -f lavfi -i "testsrc2=size=1280x720:rate=25" \
//	  -f lavfi -i "sine=frequency=1000:sample_rate=48000" \
//	  -c:v libx265 -preset medium -pix_fmt yuv420p \
//	  -x265-params "keyint=50:min-keyint=50:scenecut=0:open-gop=0:weightp=0:log-level=none" \
//	  -c:a aac -b:a 128k \
//	  -f mpegts "udp://127.0.0.1:5000?pkt_size=1316"
//
// That command produces exactly what this file declares — 1280x720, 25 fps,
// HEVC, one channel of AAC at 48 kHz — and a declaration that contradicts its
// own feed is the mistake #77 was filed for, so change both or neither.
//
// **Expect a Configuration boundary at the join.** Matching means byte-identical
// parameter sets and the synthesised ones are hi265's: they carry a BT.709 VUI,
// a fixed Level 3.0 and a 16-sample coding tree block where x265 writes its own
// colour description, a level it computes and a 64-sample one. Every ordinary
// HEVC feed therefore opens a second Configuration — `EXT-X-DISCONTINUITY`, a
// new `EXT-X-MAP`, and a visible re-initialisation in a player. The audio half
// genuinely can match, which is why the channel count below is worth getting
// right: the feed above is a mono sine, so this file declares one channel and
// the records come out identical.
//
// # weightp=0, and why it is not optional here
//
// x265 enables weighted prediction from the `medium` preset upward, which is
// ffmpeg's default. hi265 v0.5.0 cannot write the `pred_weight_table` a P slice
// then owes (ISO/IEC 23008-2 7.3.6.1), so it refuses to code a P-skip at all —
// and with no P-skip there is no filler run. Leave `weightp=0` out of the
// command above and this channel goes on air fillable, adopts the encoder's
// Configuration at the join, and is **unfillable from that moment on**: the next
// input loss is `DEGRADED` with no slate rather than `FILLER` (#24, #111). The
// flag costs a little compression efficiency and buys the channel its filler
// back.
//
// # What the slate looks like, before and after
//
// Before the feed, bars with the outage clock burnt in. After it, a flat mid-grey
// picture with no legend. That is not a regression and it is not configurable:
// hi265's pattern encoder draws one flat colour per 16-sample coding tree block
// and x265 writes 64-sample blocks at every preset, so the bars are reachable
// only against hi265's own synthesised sets — which is to say, only before a real
// encoder has ever joined. The position is still filled, the grid is still whole,
// and the init is still shared (AD-3).
//
// # What this file cannot say
//
// There is no bit-depth field, no profile field and no transfer characteristic in
// the schema, so there is no such thing as a declared 10-bit or HDR cold start.
// A channel declaring `codec: hevc` synthesises 8-bit 4:2:0 BT.709 and nothing
// else. A Main 10 HDR encoder joining it is an ordinary Configuration boundary,
// after which the channel carries the encoder's colour volume correctly and its
// slate is the grey degrade above.
//
// And a size ceiling worth knowing before scaling this up: hi265 v0.5.0 writes
// `general_level_idc = 90` — Level 3.0 — at every size and every rate, which
// carries 983,040 luma samples per picture and 33,177,600 per second (ISO/IEC
// 23008-2 A.4.1, Table A.6). 1280x720p25 fits inside both. 1920x1080 does not,
// and neither does 1280x720p50: those synthesise and serve, but the codec string
// the manifests advertise — `hvc1.1.6.L90.90` — understates what the pictures
// need until the real encoder joins and replaces it.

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

				// The codec is what makes this file different from
				// cold-start.cue, and it is the one place in either where the
				// field is load-bearing rather than an expectation to alarm on:
				// it decides which of internal/slate's backends synthesises this
				// track's parameter sets.
				codec: "hevc"

				// The coded size the slate is drawn and coded at, and the size
				// the synthesised init segment describes. Both dimensions must
				// be multiples of 8 — an HEVC picture is an integer number of
				// minimum coding blocks and the smallest legal one is 8 samples
				// (ISO/IEC 23008-2 7.4.3.2.1) — so a declaration like 1366x768
				// is refused at load, with the nearest usable size named. AVC
				// has no such rule, because hi264 crops instead of refusing.
				resolution: "1280x720"
			},
			{
				name:      "a-main"
				kind:      "audio"
				bandwidth: 128_000
				codec:     "aac"

				// One, not two, because the feed command in this file's header
				// is a mono sine: the declaration and the feed have to agree, or
				// the arriving audio is a Configuration boundary of its own. A
				// stereo contribution feed declares 2 here.
				//
				// It is also the half of this channel that adopts cleanly. The
				// synthesised AudioSpecificConfig for one channel at 48 kHz is
				// byte-identical to what ffmpeg's AAC encoder produces, so the
				// audio track crosses the join with no boundary while the video
				// track opens one.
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
		// received a packet from one that lost its feed a minute ago. Both are
		// visible only until the first real encoder joins — see the note about
		// coding tree blocks above.
		overlay: true
	}
}
