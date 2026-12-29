package timing

import "time"

// Clock is the production-time seam (NFR-5). It is constructor-injected at the
// channel boundary so every duration a pipeline observes is scriptable in a test
// without a sleep.
//
// The two methods are deliberately different notions of time:
//
//   - Now reports wall clock (NTP-assumed). Grid anchoring is written against
//     it, so it may step when the host's clock is corrected (TIME-8). The prft
//     each segment carries is not stamped from it but from the grid
//     (availabilityStartTime + tfdt), so two nodes write the same box (dev-1064).
//   - Since reports elapsed time. Durations, timeouts, and restart backoff are
//     written against it, so they survive a clock step (TIME-10).
//
// Implementations must be safe for concurrent use: one Clock is shared by every
// stage of a channel.
type Clock interface {
	// Now returns the current wall-clock time.
	Now() time.Time
	// Since returns the time elapsed since t, measured on the same time source
	// that produced t via Now.
	Since(t time.Time) time.Duration
}

// SystemClock is the real clock. cmd/open-origin constructs exactly one; no
// package under internal/ may construct another (see the package charter).
type SystemClock struct{}

// Now returns time.Now, which carries a monotonic reading that Since then uses.
func (SystemClock) Now() time.Time { return time.Now() }

// Since returns time.Since(t) — monotonic whenever t came from Now.
func (SystemClock) Since(t time.Time) time.Duration { return time.Since(t) }

var _ Clock = SystemClock{}
