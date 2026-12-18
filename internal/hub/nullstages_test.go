package hub

import (
	"context"
	"sync/atomic"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// The null topology lives in a test file, and that is the point of it rather than
// an accident of where it ended up: it is the only Stages this package's own
// supervision tests need, a real channel's chain is built by internal/channel,
// and while a null topology lived in the non-test tree it was both the edge that
// made internal/hub import the media stages and a silently mis-wireable default.

// NullStages is the supervision topology: the real stage shape with a null
// implementation in each slot and no write chain behind it. The source produces
// no media and one heartbeat SourceEvent per configured interval, timed on the
// injected scheduler, so the heartbeat trace under a ScriptedClock is
// deterministic; it owns both channels it returns and closes both when it stops
// (NFR-4's single-owner rule). A channel wired this way records nothing on the
// timeline, which is the honest answer: nothing has told it what a
// Configuration is.
func NullStages(o StageOptions) (Source, Sink) {
	source := func(ctx context.Context) (<-chan api.MediaUnit, <-chan api.SourceEvent, error) {
		media := make(chan api.MediaUnit)
		events := make(chan api.SourceEvent)

		ticker := o.Clock.NewTicker(o.Config.HeartbeatInterval.Duration())
		ticks := ticker.Ticks()

		go func() {
			defer close(media)
			defer close(events)
			defer ticker.Stop()

			for {
				select {
				case <-ctx.Done():
					return
				case <-ticks:
					beat := api.SourceEvent{
						Kind:   api.SourceHeartbeat,
						At:     o.Clock.Now(),
						Detail: "null",
					}
					select {
					case <-ctx.Done():
						return
					case events <- beat:
					}
				}
			}
		}()

		return media, events, nil
	}
	return source, NewCountingSink(o.Graceful).Drain
}

// CountingSink is the null topology's sink: it consumes its input and counts what
// it consumed, and owns nothing.
//
// The count is the assertion. A null pipeline that carried units would mean a
// stage forwarding something it was built not to forward, and the swap to real
// media would then look like a no-op when it is not.
type CountingSink struct {
	units atomic.Int64

	// graceful is the channel's request to stop at its next boundary. A sink
	// that holds nothing has no boundary to reach, so it answers by returning —
	// which is the honest null implementation of NFR-13 and not a shortcut:
	// there is nothing here to complete.
	graceful <-chan struct{}
}

// NewCountingSink returns a sink that drains and counts. A nil graceful channel
// is a sink that can only be cancelled, which is every caller that is not
// wiring a supervised channel.
func NewCountingSink(graceful <-chan struct{}) *CountingSink {
	return &CountingSink{graceful: graceful}
}

// Units reports how many media units the sink has consumed.
func (s *CountingSink) Units() int64 { return s.units.Load() }

// Drain is the Sink stage: it consumes until its input closes or the context is
// cancelled.
//
// A cancelled stop is not a failure: the supervisor cancels the pipeline context
// to stop a channel, and reporting that as an error would make every deliberate
// stop look like a fault in the logs, the restart counter, and /api/streams.
func (s *CountingSink) Drain(ctx context.Context, in <-chan api.MediaUnit, events <-chan api.SourceEvent) error {
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-s.graceful:
			return nil
		case <-events:
			// Discarded, and read all the same: the pipeline forks the source's
			// events to whatever sink it wired, and a sink that never took them
			// would hold the tap up behind every one.
		case _, ok := <-in:
			if !ok {
				return nil
			}
			s.units.Add(1)
		}
	}
}
