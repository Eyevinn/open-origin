// Every door limit is zero for "no limit", and a negative one is not a
// tighter limit but no number at all. Each bound on each door, because the
// three doors each carry their own #DoorLimits.
listeners: {
	srt: {port: 6000, limits: {connections: -1, attemptsPerMinute: -1, bytesPerSecond: -1}}
	rtmp: {port: 1935, limits: {connections: -1, attemptsPerMinute: -1, bytesPerSecond: -1}}
	cmafIngest: {port: 9000, limits: {connections: -1, attemptsPerMinute: -1, bytesPerSecond: -1}}
}
