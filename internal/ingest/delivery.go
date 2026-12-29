package ingest

// How often a transport hands the node something — a static property of the
// transport, like the timescale beside it, and not of the stream.
//
// Every transport this build reads before CMAF-Ingest delivers an access unit at
// a time: a TS feed arrives as 188-byte packets and a PES is complete within a
// frame interval, so a track that is producing at all is producing many times a
// second. Everything downstream that asks "has this track gone quiet" inherited
// that shape without naming it — internal/channel's presence tracker judges
// silence against d minus its poll interval, which on a two-second grid is one
// second, and its comment says outright that "a real encoder delivers video
// every 40 ms and audio about every 21 ms against a 1 s threshold".
//
// CMAF-Ingest is the first transport for which that sentence is false. Interface
// 1 delivers a CMAF *segment* at a time — one object, complete, arriving whole —
// so a healthy track's last accepted unit is on average half a segment old and
// at worst a whole one, before anything the node does is counted. dev-175 is what
// that costs when it is not named: a CMAF-Ingest channel whose encoder never
// missed a fragment flapped LIVE ↔ DEGRADED about once a second for as long as
// it ran, because every second poll landed between two fragments.
//
// So the property is stated here, once, where the transport's other static
// facts are, rather than inferred at each of the two places that need it.

// SegmentGranular reports whether a transport delivers a whole segment at a
// time, so that a track of its is legitimately silent between deliveries.
//
// It is deliberately a boolean and not a duration. How much media one delivery
// carries is the encoder's choice and is only knowable from the wire, but a
// receiver does not have to know it: a CMAF-Ingest object is a CMAF segment
// (Interface 1 §6.2), so the channel's own d is the bound on it, and d is a
// number every caller already holds. A chunked encoder that delivers more often
// than that only makes the caller's threshold more generous than it needed to
// be, which is the safe direction for a liveness rule to be wrong in.
//
// hls-pull is the second: it fetches a whole segment and hands its units over
// at once, so a healthy pulled track is silent for one source segment between
// fetches (dev-1248, whose missing-segment lane measured a fill that never ended
// while this answered false). That segment is the source's EXTINF, not d, and
// is longer than d whenever d is pinned below it or left to arrival-time's
// 2 s default (dev-1285), so the bound is not d there: the first read carries the
// EXTINF to the channel (config.ChannelConfig.SourceSegmentDuration), which
// widens the threshold by k = ceil(EXTINF / d) segments per delivery. The
// boolean stays the transport's fact; the span is the source's.
//
// An unimplemented transport answers false, which is the same answer every
// transport this build reads before CMAF-Ingest gives. The loader refuses one
// long before it reaches here.
func SegmentGranular(transport string) bool {
	return transport == TransportCMAFIngest || transport == TransportHLSPull
}
