// A node as an operator writes one down, for the composition root's own test:
// one channel with its slate authored, and the two knobs a regenerated filler
// segment is a function of — the appearance the picture comes from, and the
// chunk cadence the segment is divided at. Neither is recorded on any timeline
// row, so both have to reach the delivery edge from this file (dev-15).
//
// overlay is off deliberately. It is the one appearance field a second
// translation of this block would be most likely to disagree about, and the
// disagreement has no symptom: a segment of the right length, showing a
// different picture.
//
// chunkDuration and window are off their defaults (500ms, 60s), so that a copy
// site replaced by its default fails a test here (dev-288).
channels: demo: {
	segmentDuration: "2s"
	chunkDuration:   "1s"
	window:          "2m"
	filler: appearance: {
		pattern: "color"
		color:   "#0000ff"
		overlay: false
	}
}
