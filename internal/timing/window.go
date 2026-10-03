package timing

import "time"

// MinimumWindow is the shortest live window a grid of segment duration d may
// have: ceil(3T/d)·d, where T is TargetDuration(d). internal/config refuses a
// channel window below it.
//
// It is not 3T (#607). A media playlist lists whole segments, those between
// SegmentAt(edge − window) and the edge (internal/hls's mediaRuns), so at some
// instant it spans only floor(window/d)·d, and RFC 8216 §6.2.2's three target
// durations hold at every instant exactly when window ≥ ceil(3T/d)·d. Where d
// divides 3T the two agree: 6s at d = 2s or 1.5s. Where it does not, 3T is
// short: at d = 1.6s a 6s window lists three segments, 4.8s, at some instants,
// and the bound is 6.4s; at d = 2.002s it lists two, 4.004s, and the bound is
// 6.006s; at d = 6.006s an 18s window lists two, and the bound is 18.018s.
func MinimumWindow(d time.Duration) time.Duration {
	three := 3 * TargetDuration(d)
	return (three + d - 1) / d * d
}
