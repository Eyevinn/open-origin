// A chunk target longer than a segment is a target that can never be met: the
// segment closes first, every time. Clamping it would leave the operator reading
// a number the process does not use, so it is a configuration error.
channels: news: {
	segmentDuration: "2s"
	chunkDuration:   "3s"
}
