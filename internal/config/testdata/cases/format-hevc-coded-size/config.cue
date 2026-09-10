// An HEVC coded size is a multiple of 8 in both dimensions.
//
// pic_width_in_luma_samples and pic_height_in_luma_samples are each an integer
// multiple of MinCbSizeY, whose smallest legal value is 8 (ISO/IEC 23008-2
// 7.4.3.2.1), and hi265's generator writes no conformance window to make up the
// difference — so 1366x768, which is a laptop panel and the one non-multiple an
// operator actually types, cannot be coded at all.
//
// It is refused here rather than by the encoder because of where the two
// failures land. The encoder's refusal is a channel defect one loss timeout
// after the node came up, naming a track; this is a line in the same report as
// every other mistake in the document, before anything has started, naming the
// field and the number to type instead.
//
// The AVC track beside it is the control: hi264 crops a size that is not a
// multiple of a macroblock instead of refusing it, so the same 1366x768 is
// nobody's error there and this rule must not reach it.
channels: news: {
	frameRate: "25"
	inputs: {
		hd: {
			address: {transport: "udp", host: "127.0.0.1", port: 5000}
			tracks: [
				{name: "v-hevc", kind: "video", codec: "hevc", bandwidth: 3_000_000, resolution: "1366x768"},
			]
		}
		sd: {
			address: {transport: "udp", host: "127.0.0.1", port: 5001}
			tracks: [
				{name: "v-avc", kind: "video", codec: "avc", bandwidth: 1_000_000, resolution: "1366x768"},
				{name: "a-main", kind: "audio", codec: "aac", bandwidth: 128_000, channels: 2},
			]
		}
	}
}
