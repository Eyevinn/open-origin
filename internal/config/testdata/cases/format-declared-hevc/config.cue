// The whole of an HEVC channel's media format, declared, so that it goes on air
// on slate before its first ingest (GEN-5).
//
// It is the same document examples/cold-start-hevc.cue ships, reduced to the
// fields the rule is about, and it is here as a case that *loads*: every other
// cold-start case in this directory is a refusal, and a rule with no accepting
// example is a rule nobody can tell apart from "refuse everything".
//
// 1280x720 at 25 fps rather than 1080p, and that is not incidental. hi265 v0.5.0
// writes general_level_idc = 90 — Level 3.0 — at every size and every rate,
// which carries 983,040 luma samples per picture and 33,177,600 per second
// (ISO/IEC 23008-2 A.4.1, Table A.6); 1280x720p25 is the largest ordinary format
// that fits inside both.
channels: news: {
	frameRate:       "25"
	segmentDuration: "2s"
	inputs: main: {
		address: {transport: "udp", host: "127.0.0.1", port: 5000}
		tracks: [
			{name: "v720", kind: "video", codec: "hevc", bandwidth: 3_000_000, resolution: "1280x720"},
			{name: "a-main", kind: "audio", codec: "aac", bandwidth: 128_000, channels: 2},
		]
	}
}
