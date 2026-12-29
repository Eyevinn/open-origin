package channel

import (
	"sync/atomic"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/store"
	"github.com/Eyevinn/open-origin/internal/timeline"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// A generation whose packager panics while it closes still closes its Interval.
// The writer's close appends IntervalClosed; a panic in the packager's close used
// to skip it, and a successor then had no row to read the predecessor's last
// complete position off, which loses dev-611's floor (dev-724's case). Covered on both
// teardowns: the input ending, and a parameter-set change closing the
// Configuration as reconfigured.

// panicsOnProduce is a reporter that panics on every completed segment once
// armed: what a defect in the packager's own close looks like from outside.
type panicsOnProduce struct {
	*recordingStates
	armed *atomic.Bool
}

func (p panicsOnProduce) SegmentProduced(track api.TrackID, seg int64, at time.Time) {
	if p.armed.Load() {
		panic("the packager panics while the generation closes")
	}
	p.recordingStates.SegmentProduced(track, seg, at)
}

// TestAGenerationWhosePackagerPanicsOnCloseStillClosesItsInterval: closing a
// generation closes the packager and then the writer, and the writer's close is
// what appends IntervalClosed. A panic in the packager's close used to skip
// it, and a successor then found no row to read the predecessor's last
// complete position off, which is dev-611's floor lost (dev-724's case, reachable in
// standalone). The writer closes whatever the packager does.
func TestAGenerationWhosePackagerPanicsOnCloseStillClosesItsInterval(t *testing.T) {
	t.Parallel()
	segments := store.NewMemory(store.Options{})
	events := timeline.New()
	t.Cleanup(func() { _ = events.Close() })

	units := readFixture(t)
	options := sinkOptions(segments, events, sinkEpoch)
	clock := timing.NewScriptedClock(sinkEpoch)
	options.Clock = clock
	armed := &atomic.Bool{}
	options.Report = panicsOnProduce{recordingStates: &recordingStates{}, armed: armed}
	sink := NewSink(options)
	media, sourceEvents, err := syntheticSource(units, sinkEpoch)(t.Context())
	if err != nil {
		t.Fatalf("starting the synthetic source: %v", err)
	}
	go func() {
		for range sourceEvents {
		}
	}()
	relayed := make(chan api.MediaUnit)
	go func() {
		defer close(relayed)
		for unit := range media {
			relayed <- unit
		}
		clock.Advance(6 * time.Second)
		armed.Store(true)
	}()

	panicked := func() (recovered any) {
		defer func() { recovered = recover() }()
		_ = sink.Drain(t.Context(), relayed, nil)
		return nil
	}()
	if panicked == nil {
		t.Fatal("the reporter never panicked, so the packager's close was not exercised")
	}
	for _, event := range publishedBy(t, events, "ch-a") {
		if closed, ok := event.(api.IntervalClosed); ok && closed.ConfigID == sink.ConfigID() {
			return
		}
	}
	t.Fatalf("Configuration %d has no IntervalClosed after its packager panicked on close", sink.ConfigID())
}

// panicsOnSecondVideoSegment is a reporter that panics when the second v720
// segment completes: in reconfigureUnits that is the old Configuration's 2–4 s
// segment, which the frame-100 parameter-set change leaves to the old
// packager's close.
type panicsOnSecondVideoSegment struct {
	*recordingStates
	video *atomic.Int64
}

func (p panicsOnSecondVideoSegment) SegmentProduced(track api.TrackID, seg int64, at time.Time) {
	if track == "v720" && p.video.Add(1) == 2 {
		panic("the packager panics while the generation closes for a reconfiguration")
	}
	p.recordingStates.SegmentProduced(track, seg, at)
}

// TestAGenerationWhosePackagerPanicsOnAReconfigureStillClosesItsInterval is the
// same guarantee on the other teardown: a Configuration ended by a parameter-set
// change closes its writer as a reconfiguration, and a panic in the packager's
// close must not skip the IntervalClosed that close appends.
func TestAGenerationWhosePackagerPanicsOnAReconfigureStillClosesItsInterval(t *testing.T) {
	t.Parallel()
	segments := store.NewMemory(store.Options{})
	events := timeline.New()
	t.Cleanup(func() { _ = events.Close() })

	options := sinkOptions(segments, events, sinkEpoch)
	options.Report = panicsOnSecondVideoSegment{recordingStates: &recordingStates{}, video: &atomic.Int64{}}
	sink := NewSink(options)
	in := make(chan api.MediaUnit)
	go func() {
		defer close(in)
		for _, unit := range reconfigureUnits(sinkEpoch) {
			select {
			case in <- unit:
			case <-t.Context().Done():
				return
			}
		}
	}()

	panicked := func() (recovered any) {
		defer func() { recovered = recover() }()
		_ = sink.Drain(t.Context(), in, nil)
		return nil
	}()
	if panicked == nil {
		t.Fatal("the reporter never panicked, so the packager's close was not exercised")
	}
	for _, event := range publishedBy(t, events, "ch-a") {
		if closed, ok := event.(api.IntervalClosed); ok && closed.ConfigID == 1 {
			if closed.Reason != api.IntervalReconfigured {
				t.Fatalf("Configuration 1 closed as %q, want %q", closed.Reason, api.IntervalReconfigured)
			}
			return
		}
	}
	t.Fatal("Configuration 1 has no IntervalClosed after its packager panicked closing for a reconfiguration")
}
