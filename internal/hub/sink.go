package hub

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"

	"github.com/Eyevinn/fluxpackr/internal/output"
	"github.com/Eyevinn/fluxpackr/internal/timing"
	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// ChannelSink is the last stage of every channel's pipeline, and the head of the
// write chain: sink to OutputWriter to store and timeline, one fenced session
// per pipeline run.
//
// The stage's signature has not moved since the drain-only version — it is still
// a Sink, it still owns nothing, and it still closes nothing. What changed is
// that opening the chain is now part of running it, which is where the two
// facts a channel needs come from: a writer that cannot open is a channel that
// cannot run, and a writer that is fenced out mid-run is a demotion rather than
// a fault to retry.
//
// The session is per pipeline run rather than per channel object because
// supervision rebuilds the whole chain on a restart. Re-opening re-checks the
// term, which is the behaviour worth having: a channel that restarts while
// another node has taken its leadership finds out at once.
type ChannelSink struct {
	options SinkOptions
	units   atomic.Int64
}

// SinkOptions are the write chain's dependencies.
type SinkOptions struct {
	// Channel is the channel this sink belongs to, and the Channel field of its
	// write scope.
	Channel api.ChannelID

	// ConfigID is the media Configuration the run writes under. M0 has one per
	// channel: nothing detects a Configuration change yet, and inventing a
	// sequence would put a number in the storage keys that no stream chose.
	ConfigID api.ConfigID

	// Term is the writer's fencing term. It is 0 in the standalone profile, and
	// the lease's term once Milestone HA has one to give (HA-1, HA-3).
	Term api.Term

	// Store and Timeline are where the write chain lands.
	Store    api.SegmentStore
	Timeline api.Timeline

	// Clock stamps the boundary events.
	Clock timing.Clock
}

// NewSink returns the sink for one channel.
func NewSink(o SinkOptions) *ChannelSink {
	return &ChannelSink{options: o}
}

// Channel reports which channel this sink belongs to.
func (s *ChannelSink) Channel() api.ChannelID { return s.options.Channel }

// Units counts the media units the sink has consumed. With the null stages it
// stays at zero, which is a fact worth asserting: a null pipeline that carried
// units would mean a stage forwarding something, and the M1 swap would then look
// like a no-op when it is not.
func (s *ChannelSink) Units() int64 { return s.units.Load() }

// Drain is the Sink stage: it opens the write chain, consumes until its input
// closes or the context is cancelled, and closes the chain on the way out.
//
// A cancelled stop is not a failure: the supervisor cancels the pipeline context
// to stop a channel, and reporting that as an error would make every deliberate
// stop look like a fault in the logs, the restart counter, and /api/streams.
//
// A stale term is the one error that is not about this run at all. It says
// another writer holds the channel, so it is returned as-is for the supervisor
// to recognize as a demotion — retrying it with backoff would be a node arguing
// with the fence.
func (s *ChannelSink) Drain(ctx context.Context, in <-chan api.MediaUnit) error {
	writer, err := s.open(ctx)
	if err != nil {
		if ctx.Err() != nil {
			// The channel was stopped before the chain came up. That is a
			// deliberate stop, not a write failure, and reporting it as one
			// would make a fast SIGTERM look like a fault in the restart
			// counter.
			return nil
		}
		return err
	}

	consumed := s.consume(ctx, in)
	closed := writer.Close()

	if errors.Is(consumed, api.ErrStaleTerm) {
		return consumed
	}
	return errors.Join(consumed, closed)
}

// open builds the run's writer. The error is wrapped but keeps ErrStaleTerm in
// its chain, so the supervisor's errors.Is check reaches it.
func (s *ChannelSink) open(ctx context.Context) (api.OutputWriter, error) {
	writer, err := output.NewNullWriter(ctx, output.NullWriterOptions{
		Channel:  s.options.Channel,
		ConfigID: s.options.ConfigID,
		Term:     s.options.Term,
		Store:    s.options.Store,
		Timeline: s.options.Timeline,
		Clock:    s.options.Clock,
	})
	if err != nil {
		return nil, fmt.Errorf("hub: opening the write chain for %s: %w", s.options.Channel, err)
	}
	return writer, nil
}

// consume reads the pipeline's last edge. The null stages send nothing, so at M0
// this waits; M1's packager gives it segments to write through the writer above.
func (s *ChannelSink) consume(ctx context.Context, in <-chan api.MediaUnit) error {
	for {
		select {
		case <-ctx.Done():
			return nil
		case _, ok := <-in:
			if !ok {
				return nil
			}
			s.units.Add(1)
		}
	}
}
