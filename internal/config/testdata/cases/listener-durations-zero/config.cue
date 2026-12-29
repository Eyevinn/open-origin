// The durations on the listeners whose zero means nothing, each at zero
// (checkDurations). A zero drainTimeout hands context.WithTimeout a deadline
// already passed, so every shutdown reports the overrun NFR-13 exists to make
// exceptional. A zero readHeaderTimeout inherits readTimeout, and on the
// CMAF-Ingest door readTimeout is "0s" — so its header deadline would be none,
// and a connection that sends its headers one byte a minute holds a slot for
// ever (dev-284).
//
// The SRT and RTMP doors' header deadlines are theirs and not net/http's, and a
// zero is no bound on a peer that connects and then says nothing (dev-285). The SRT
// door's idleTimeout is gosrt's peer-idle timer, which the library arms with no
// check: a zero would drop every connection the instant it was made.
listeners: {
	public: readHeaderTimeout:  "0s"
	control: readHeaderTimeout: "0s"
	srt: {port: 6000, readHeaderTimeout: "0s", idleTimeout: "0s"}
	rtmp: {port: 1935, readHeaderTimeout: "0s"}
	cmafIngest: {port: 9000, readHeaderTimeout: "0s"}
	drainTimeout: "0s"
}
