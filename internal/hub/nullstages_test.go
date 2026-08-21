package hub

import (
	"context"
	"sync/atomic"

	"github.com/Eyevinn/fluxpackr/internal/demux"
	"github.com/Eyevinn/fluxpackr/internal/ingest"
	"github.com/Eyevinn/fluxpackr/internal/packager"
	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// The null topology lives in a test file, and that is the point of it rather than
// an accident of where it ended up.
//
// It is the only Stages this package has, and the only thing that needs one is
// this package's own supervision tests: a real channel's chain is built by
// internal/channel. While it lived in the non-test file it was also the single
// line that made internal/hub import internal/ingest, internal/demux and
// internal/packager — the edge that closed packager → monitor → hub → packager
// and forced every media stage to declare its own Reporter interface. Moving it
// here cuts that edge outright; the Reporter convention stays, because a stage
// importing internal/monitor would still close the cycle inside this test binary,
// which Go rejects just as firmly.

// NullStages is the supervision topology: the real stage shape with a null
// implementation in every slot, and no write chain behind it.
//
// It is what this package's own tests run on, and that is now its whole purpose.
// The write chain moved to internal/channel when the media stages became real,
// because holding a generation — one ConfigID, one store session, one appender,
// one writer, torn down and rebuilt together — means owning stage
// implementations, which this package's charter forbids. What is left here is
// exactly what supervision needs: a source that reports liveness, two transforms
// that hold their slots, and a sink that consumes.
//
// A channel wired this way records nothing on the timeline, which is the honest
// answer: nothing has told it what a Configuration is.
func NullStages(o StageOptions) (Source, []Transform, Sink) {
	source := ingest.Null(ingest.NullOptions{
		Clock:    o.Clock,
		Interval: o.Config.HeartbeatInterval.Duration(),
		Info: api.SourceInfo{
			Transport: "null",
			Endpoint:  string(o.ID),
		},
	})
	return source, []Transform{demux.Null(), packager.Null()}, NewCountingSink().Drain
}

// CountingSink is the null topology's sink: it consumes its input and counts what
// it consumed, and owns nothing.
//
// The count is the assertion. A null pipeline that carried units would mean a
// stage forwarding something it was built not to forward, and the swap to real
// media would then look like a no-op when it is not.
type CountingSink struct{ units atomic.Int64 }

// NewCountingSink returns a sink that drains and counts.
func NewCountingSink() *CountingSink { return &CountingSink{} }

// Units reports how many media units the sink has consumed.
func (s *CountingSink) Units() int64 { return s.units.Load() }

// Drain is the Sink stage: it consumes until its input closes or the context is
// cancelled.
//
// A cancelled stop is not a failure: the supervisor cancels the pipeline context
// to stop a channel, and reporting that as an error would make every deliberate
// stop look like a fault in the logs, the restart counter, and /api/streams.
func (s *CountingSink) Drain(ctx context.Context, in <-chan api.MediaUnit) error {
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
