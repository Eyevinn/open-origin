package timing

import "time"

// MinimumWindow is the shortest live window a grid of segment duration d may
// have: (ceil(3T/d) + DeadlineGraceSegments)·d, where T is TargetDuration(d).
// internal/config refuses a channel window below it.
//
// It is not 3T (#607). A media playlist lists whole segments, those between
// SegmentAt(edge − window) and the edge (internal/hls's mediaRuns), so at some
// instant it spans only floor(window/d)·d, and RFC 8216 §6.2.2's three target
// durations hold at every instant only when the listed run is ceil(3T/d)
// segments long. Where d divides 3T the two agree: 6s at d = 2s or 1.5s. Where
// it does not, 3T is short: at d = 1.6s a 6s window lists three segments, 4.8s,
// at some instants; at d = 2.002s it lists two, 4.004s.
//
// Nor is it ceil(3T/d)·d (#662). The playlist's top is not the clock's edge but
// the packaged-through watermark (PackagedThrough), while its bottom slides on
// the clock. After every boundary the segment that just ended is listed only
// once its completion is published, and during an outage the watermark stays
// behind until the backstop rules, which is up to DeadlineGraceSegments
// positions. The bottom has dropped those segments already, so the window
// carries them on top of the ceil(3T/d) a playlist has to list: 10.01s at
// d = 2.002s, 10s at d = 2s, 30.03s at d = 6.006s.
func MinimumWindow(d time.Duration) time.Duration {
	three := 3 * TargetDuration(d)
	return ((three+d-1)/d + time.Duration(DeadlineGraceSegments)) * d
}
