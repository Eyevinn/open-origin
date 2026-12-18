// examples/contribution-doors.cue — the three contribution transports on their
// three doors, side by side (ING-4, ING-5, ING-14).
//
//	open-origin serve -config examples/contribution-doors.cue
//
// One node, three channels, one door each. It is the example that answers the
// question every other example leaves open: a contribution feed does not arrive
// at a port a channel owns — it arrives at a *door* the node binds, and the
// channel is chosen by what the connection presents. All three doors below are
// node-level listeners, and all three channels are routed to by a key:
//
//   - SRT by `streamid`, matched exactly. A prefix match would let one input
//     claim another's feed, so "srt-in/main" reaches that input and nothing else
//     does.
//   - Enhanced RTMP by the pair (`app`, stream key). The app is the half that is
//     not a secret; the key is a bearer credential and so is a `#SecretRef`.
//   - CMAF-Ingest by URL path, matched as a **prefix** — Interface 1 appends the
//     track and the fragment to it, which is also why two inputs whose paths are
//     prefixes of one another is refused at load rather than raced at runtime.
//
// **The three credentials are file references and never values.** Write them
// before starting the node: a secret reference is resolved once, at bind, so a
// file that arrives later is a startup failure rather than a late success. The
// values below are placeholders for this walkthrough; make your own with
// `openssl rand -hex 16` (docs/runbook.md §10). Each door refuses one shorter
// than 10 bytes, and length is not randomness: a dictionary word is guessed
// first.
//
//	umask 077
//	printf '1d670d3fbbc3684c3a0734100580581c' > /tmp/open-origin-srt-passphrase
//	printf '794fadb1dda6cdb161ef1b915b7b4d1c' > /tmp/open-origin-rtmp-stream-key
//	printf 'f3307f8cf644c0da2c1dfb68cc3c5e64' > /tmp/open-origin-cmaf-ingest-token
//
// Then feed any one of them. SRT, as a caller dialling the door — note
// `-f mpegts` before an `srt://` output, which ffmpeg cannot infer from a scheme
// it has not connected yet:
//
//	ffmpeg -re -f lavfi -i "testsrc2=size=1280x720:rate=25" -f lavfi -i "sine=f=1000" \
//	  -map 0:v -map 1:a -c:v libx264 -b:v 3000k -g 50 -keyint_min 50 -sc_threshold 0 \
//	  -c:a aac -b:a 128k -f mpegts \
//	  "srt://127.0.0.1:5010?mode=caller&latency=120000&streamid=srt-in/main&passphrase=1d670d3fbbc3684c3a0734100580581c&pkt_size=1316"
//
// Enhanced RTMP, as a publisher — `-f flv` before an `rtmp://` output, for the
// same reason:
//
//	ffmpeg -re -f lavfi -i "testsrc2=size=1280x720:rate=25" -f lavfi -i "sine=f=1000" \
//	  -map 0:v -map 1:a -c:v libx264 -b:v 3000k -g 50 -keyint_min 50 -sc_threshold 0 \
//	  -c:a aac -b:a 128k -f flv "rtmp://127.0.0.1:5011/live/794fadb1dda6cdb161ef1b915b7b4d1c"
//
// CMAF-Ingest, as chunked POSTs of CMAF fragments — the one door whose feeder
// this repository ships, presenting the door's bearer token:
//
//	go run ./hack/cmafposter -url http://127.0.0.1:5012/live/cmaf-in \
//	  -auth "Bearer $(cat /tmp/open-origin-cmaf-ingest-token)" \
//	  -fixture ./hack/cmafposter/testdata -wallclock
//
// **A 29.97 fps publisher over Enhanced RTMP is worth knowing about before you
// deploy one.** The transport counts in milliseconds, so a 30000/1001 source
// steps 33 and 34 ms alternately and no two consecutive steps are ever equal.
// The grid is still 30000/1001 — the rate is fitted over a window rather than
// read off two steps — but the first eight steps are what the fit is taken over,
// so such a channel reaches its locked rate a little later than a 25 fps one.
//
// **The door limits are the hostile-input bound, and they are off by default.**
// Zero means no limit rather than "refuse everything", because declaring a door
// must not be a way to break it. The numbers below are a starting point for a
// door reachable from anything but a private contribution VLAN, and every
// refusal is counted under a named reason —
// `open_origin_ingest_refusals_total{transport,reason}`, where the limiter's three
// reasons are `connections`, `attempts` and `bytes` — so an operator can watch
// what a bound would have refused before they set it.
listeners: {
	control: {host: "127.0.0.1", port: 8080}
	public: {host: "0.0.0.0", port: 8081}

	srt: {
		host: "0.0.0.0", port: 5010
		// SRT's encryption *is* its admission rule: refusing a connection and
		// encrypting it are the same act, so a door with no passphrase admits
		// unencrypted connections. The loader refuses one off loopback unless
		// every listener input below declares a passphraseRef of its own
		// (#509), so this door on 0.0.0.0 needs this line or those.
		passphraseRef: file: "/tmp/open-origin-srt-passphrase"
		// The TSBPD delay every connection arriving here negotiates — the one
		// number an SRT deployment is tuned by, and the rule of thumb is about
		// four times the contribution RTT. 120ms is the protocol's own default
		// and what this line would leave it at; raise it for a long or lossy
		// path, at the cost of that much more latency to air.
		latency: "120ms"
		limits: {connections: 8, attemptsPerMinute: 60, bytesPerSecond: 12_500_000}
	}

	rtmp: {
		host: "0.0.0.0", port: 5011
		// How long an admitted publisher may deliver nothing before this door
		// lets go of it. A publisher that freezes rather than disconnects — an
		// encoder wedged on a full disk, a stalled capture card — would
		// otherwise hold this connection slot for as long as its process lived,
		// and the channel would have to starve through the whole of its own
		// lossTimeout. 5s is the default and is the patience SRT's library
		// gives that door for free; "0s" switches the clock off.
		idleTimeout: "5s"
		limits: {connections: 8, attemptsPerMinute: 60, bytesPerSecond: 12_500_000}
	}

	cmafIngest: {
		host: "0.0.0.0", port: 5012
		// A chunked POST per track runs for the length of the contribution, so
		// a deadline on the whole request is the wrong tool on this door: 0s
		// turns it off and lets the connection live as long as the encoder
		// does.
		readTimeout: "0s"
		// The door's own idle clock, which is the field readTimeout looks like
		// and is not: how long this input may deliver nothing before the door
		// reports it gone. It covers both POST shapes — a chunked encoder that
		// goes quiet inside its request, and a per-fragment one that stops
		// opening them — and 8s sits above the longest fragment a conforming
		// encoder sends. Raise it above your own fragment duration; "0s"
		// leaves this door with no clock and the channel's lossTimeout as the
		// only one.
		sourceIdleTimeout: "8s"
		// Every POST presents this token as "Authorization: Bearer ...";
		// "basic" compares a "user:password" instead. "none" is refused at
		// load on any bind but loopback, this one included: anyone who can
		// reach an unguarded door can POST media into a channel (MON-10).
		auth: {mode: "bearer", credentialRef: file: "/tmp/open-origin-cmaf-ingest-token"}
		limits: {connections: 8, attemptsPerMinute: 60, bytesPerSecond: 12_500_000}
	}
}

logging: {handler: "text", level: "info", utc: true}
node: role: "all-in-one"

channels: {
	"srt-in": {
		inputs: main: {
			address: {
				transport: "srt", mode: "listener", streamid: "srt-in/main"
				// A peer allowlist this node compares in the accept path,
				// before a connection is admitted and before a payload byte is
				// read. On a multicast group the same field name is a kernel
				// join; here it is this process's own comparison, which is why
				// it filters exactly what it says on any host.
				allowSources: ["127.0.0.1"]
			}
			tracks: [
				{name: "v720", kind: "video", bandwidth: 3_000_000},
				{name: "a-main", kind: "audio", bandwidth: 128_000, language: "en"},
			]
		}
		segmentDuration: "4s"
		window: "60s"
	}

	"rtmp-in": {
		inputs: main: {
			address: {
				// The app and the key are the pair a publish is routed by, and
				// one pair reaches one input. A second eRTMP input copied from
				// this one needs an app or a key of its own: two inputs on
				// "live" whose keys are one value would both route to the first,
				// so the node refuses them (#733).
				transport: "ertmp", app: "live"
				streamKeyRef: file: "/tmp/open-origin-rtmp-stream-key"
				// What happens when a second publisher arrives with the same
				// app and key while the first is live. "refuse" keeps the
				// incumbent, which is what a contribution feed with one encoder
				// wants; "replace" hands the channel over and emits a republish
				// event, which is what an operator switching encoders by hand
				// wants. A stolen key must not be able to take a live channel
				// off air, so the default is the conservative one.
				republish: "refuse"
			}
			tracks: [
				{name: "v720", kind: "video", bandwidth: 3_000_000},
				{name: "a-main", kind: "audio", bandwidth: 128_000, language: "en"},
			]
		}
		segmentDuration: "4s"
		window: "60s"
	}

	"cmaf-in": {
		inputs: main: {
			address: {transport: "cmaf-ingest", path: "/live/cmaf-in"}
			// The track names are the *encoder's*, not this operator's: the
			// path a fragment is POSTed to carries the track, and a declared
			// name that does not match the posted one receives nothing.
			// hack/cmafposter posts stream0 and stream1.
			tracks: [
				{name: "stream0", kind: "video", bandwidth: 3_000_000, resolution: "1280x720"},
				{name: "stream1", kind: "audio", bandwidth: 128_000, language: "en", channels: 2},
			]
		}
		// **Two seconds, and it must match the encoder's fragment duration —
		// this is the field to get right before anything else on this
		// transport.** On the inherited anchor a fragment's position is its own
		// `tfdt` over `d`, so a fragment boundary that is not a multiple of `d`
		// is not on the grid at all and the door refuses it, `off-grid`, 400,
		// with the arithmetic in the line: "a fragment at tfdt N is 180000 ticks
		// past position P of a 360000-tick grid". hack/cmafposter's fixture
		// fragments are two seconds, so a four-second grid refuses every second
		// one — measured, on this file, before this comment existed.
		//
		// `segmentDuration` may be a whole multiple of the fragment duration
		// (2 s fragments into a 4 s grid would work if the encoder emitted them
		// on 4 s boundaries); what it may not be is unrelated to it.
		segmentDuration: "2s"
		window: "60s"
		// The one anchor that is not arrival-time (ADR-0002). A CMAF-Ingest
		// source carries its own timeline in every fragment's `tfdt`, so two
		// nodes fed the same bytes anchor to the same instant and produce the
		// same segment boundaries — which is what makes this the transport HA's
		// byte-identity gate is measured over.
		//
		// It is the one anchor that costs a declaration: the grid is built from
		// frameRate before the first fragment arrives and nothing is estimated
		// from the stream, so this channel declares the *whole* of its media
		// format — the frame rate, and every track's resolution or channel
		// count. That is all or nothing, and the loader says so in those words.
		anchorSource: "cmaf-ingest-tfdt"
		frameRate: "25"
	}
}
