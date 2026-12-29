package channel

import (
	"slices"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/monitor"
	"github.com/Eyevinn/open-origin/internal/store"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// Where a run that resumes the same ConfigID over a surviving log may begin
// writing: past every position its predecessor settled in the store (dev-923).
// The two runs share one store and one in-process timeline, the shape a hub
// reapply that leaves `window` alone has.

// TestAResumedRunDoesNotRewriteThePositionItsPredecessorSettled is dev-923. A
// channel restarted under a running encoder resumes the same ConfigID over the
// log it ran on, and its returning feed can snap into the cell its predecessor's
// stop had just completed. Before the fix nothing kept the successor out of that
// cell: it wrote the position again, the store refused the replay (ErrConflict),
// and an A7 refusal fired on a healthy channel. The successor now takes over at
// the position after the last one its predecessor settled, and its media below
// that is counted on the sink edge as below a handover (dev-611's drop).
func TestAResumedRunDoesNotRewriteThePositionItsPredecessorSettled(t *testing.T) {
	t.Parallel()
	segments, events := store.NewMemory(store.Options{}), newEvents(t)
	units := readFixture(t)

	first := startTrunkOn(t, sinkEpoch, segments, events)
	first.feed(units)
	if err := first.stop(); err != nil {
		t.Fatalf("the first run: %v", err)
	}
	grid := first.written().grid(t).Config()
	video, audio := storedPositions(first.written(), "v720"), storedPositions(first.written(), "a-main")
	if len(video) == 0 || len(audio) == 0 {
		t.Fatalf("the first run stored v720 %v and a-main %v; the case needs both", video, audio)
	}
	settled := max(slices.Max(video), slices.Max(audio))

	// Restarted inside the cell the first run last completed on v720: the
	// returning feed's first unit anchors at that cell's start (ADR-0002).
	restartAt := timing.InstantOfSegment(grid, slices.Max(video)).Add(100 * time.Millisecond)
	second := startTrunkOn(t, restartAt, segments, events)
	second.feed(afterOutage(units, restartAt.Sub(sinkEpoch)))
	if err := second.stop(); err != nil {
		t.Fatalf("the second run: %v", err)
	}
	if got := second.sink.ConfigID(); got != 1 {
		t.Fatalf("the restarted run opened Configuration %d, want the same 1; this test is about a resumption", got)
	}

	for _, refused := range second.states.refused {
		t.Errorf("the archive refused %s position %d (the predecessor settled through %d): %v",
			refused.track, refused.seg, settled, refused.cause)
	}
	dropped := second.states.droppedOnTracks(monitor.EdgeSink)
	for _, track := range []api.TrackID{"v720", "a-main"} {
		if dropped[track] == 0 {
			t.Errorf("no %s unit of the successor was counted on %q; its media below the handover "+
				"past position %d is dropped silently", track, monitor.EdgeSink, settled)
		}
	}
	if after := storedPositions(second.written(), "v720"); slices.Max(after) <= settled {
		t.Fatalf("the restarted run stored no v720 position above %d (%v)", settled, after)
	}
}
