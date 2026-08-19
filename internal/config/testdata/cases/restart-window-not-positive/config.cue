// The quietest of the restart-policy footguns: a zero window prunes the whole
// restart history on every failure, so the attempt count never passes maxIn and
// the channel retries forever — the behaviour #RestartPolicy names as rejected,
// reachable from one line of configuration and visible in no signal we export.
node: restart: window: "0s"
