// The two non-HTTP doors read the timeouts as connection deadlines, and a timeout
// with no deadline to map onto is refused by name rather than carried (dev-285). The
// SRT door writes nothing to a peer, so it has no write to bound; the RTMP door's
// read deadline is idleTimeout, so a readTimeout beside it would be a second
// value on one clock. A negative one on a clock that does exist would arm it in
// the past.
listeners: {
	srt: {port: 6000, writeTimeout: "1s", readTimeout: "-1s"}
	rtmp: {port: 1935, readTimeout: "30s", writeTimeout: "-1s"}
}
