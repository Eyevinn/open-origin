// A node as an operator writes one down, for the composition root's own test:
// one channel with its slate authored, and the two knobs a regenerated filler
// segment is a function of — the appearance the picture comes from, and the
// chunk cadence the segment is divided at. Neither is recorded on any timeline
// row, so both have to reach the delivery edge from this file (#15).
//
// overlay is off deliberately. It is the one appearance field a second
// translation of this block would be most likely to disagree about, and the
// disagreement has no symptom: a segment of the right length, showing a
// different picture.
channels: demo: {
	segmentDuration: "2s"
	chunkDuration:   "500ms"
	window:          "1m"
	filler: appearance: {
		pattern: "color"
		color:   "#0000ff"
		overlay: false
	}
}
