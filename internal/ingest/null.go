package ingest

import (
	"context"
	"time"

	"github.com/Eyevinn/fluxpackr/internal/timing"
	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// The null source holds the ingest slot in a supervised channel until M1 puts a
// transport in it. It carries no media at all — the point is not to simulate a
// feed, it is to prove that the supervised slot, the context chain, the
// channel-close discipline, and the injected clock all work before there is
// media to blame when they do not.
//
// It is the one stage whose behaviour a golden test can see, because it is the
// one that emits events: the heartbeat trace a channel produces under a
// ScriptedClock is deterministic precisely because the cadence and the timestamp
// both come from the injected scheduler.

// NullOptions configures the null source.
type NullOptions struct {
	// Clock supplies both the heartbeat cadence and the timestamps on the events
	// it produces. It is a Scheduler rather than a Clock because this stage
	// sleeps; a test scripts it and the heartbeats follow the script exactly.
	Clock timing.Scheduler

	// Interval is the heartbeat cadence.
	Interval time.Duration

	// Info is what Describe would report. It travels on the source's first
	// event so /api/streams and the logs can name the transport without a
	// second call.
	Info api.SourceInfo
}

// Null returns the M0 ingest stage: a source that produces no media and one
// heartbeat SourceEvent per interval.
//
// The return type is written out rather than named hub.Source because
// internal/hub imports this package; Go's assignability rules make the two the
// same function type at the call site, so hub.BuildPipeline takes the result
// directly.
//
// The returned function owns both channels it hands back and closes both when it
// stops, for any reason. That is NFR-4's single-owner rule in the one place it
// can actually be enforced — a consumer receives read-only channels and so
// cannot close either of them.
func Null(o NullOptions) func(context.Context) (<-chan api.MediaUnit, <-chan api.SourceEvent, error) {
	return func(ctx context.Context) (<-chan api.MediaUnit, <-chan api.SourceEvent, error) {
		media := make(chan api.MediaUnit)
		events := make(chan api.SourceEvent)

		ticker := o.Clock.NewTicker(o.Interval)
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
						Detail: o.Info.Transport,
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
}
