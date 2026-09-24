// The restart policy's other three durations, beside restart-window-not-positive.
// A zero base or cap makes every delay zero, so a failing channel rebuilds in a
// tight loop with the backoff silently gone. A zero stableFor is read as "no run
// is ever stable", so the attempt count never resets however long the channel
// ran — the opposite of what an operator writing 0 meant.
node: restart: {
	base:      "0s"
	cap:       "0s"
	stableFor: "0s"
}
