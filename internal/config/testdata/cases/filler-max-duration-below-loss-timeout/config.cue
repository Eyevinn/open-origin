// The deadline has to outlast the wait that precedes it. A channel that waits
// four seconds to declare the input lost and gives up after one has been
// declared dead before its first filler segment was ever published — which is
// not a tighter deadline but a different feature, and one nobody asked for.
channels: news: {
	segmentDuration: "2s"
	filler: maxDuration: "1s"
}
