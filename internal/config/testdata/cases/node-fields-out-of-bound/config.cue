// The node's vocabulary and the restart policy's numeric bounds. "edge" is no
// role this binary has; a factor below 1 is a backoff that shrinks; and a maxIn
// of zero is a storm limit reached by the first restart.
node: {
	role: "edge"
	restart: {
		factor: 0.5
		maxIn:  0
	}
}
