//go:build unix

package store

import (
	"errors"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/timeline"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// openTimeline is one process's handle on the segdir's timeline database, the
// file serve opens and fences the spill with (cmd/open-origin/serve.go).
func openTimeline(t *testing.T, dir string) *timeline.InProcess {
	t.Helper()
	events, err := timeline.Open(TimelineDatabase(dir), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = events.Close() })
	return events
}

// TestAStaleTermReadBackFromTheDatabaseFileRefusesTheWriteAndTheCommit is HA-3's
// one-node fence on the real file (#2792, the close-out audit's gap 15): two
// processes, each with its own Spill and its own timeline.Open of the segdir's
// database, so the only place the old writer can learn of the taker's term is
// the file. Once the taker takes the term, the old writer's next Put returns
// api.ErrStaleTerm and its pack grows by no byte, and its commit writes nothing.
func TestAStaleTermReadBackFromTheDatabaseFileRefusesTheWriteAndTheCommit(t *testing.T) {
	for _, refused := range []string{"write", "commit"} {
		t.Run(refused, func(t *testing.T) {
			dir := t.TempDir()
			reporter := newRecordingReporter()
			old := newSpillWith(t, dir, 40*time.Second, 0, reporter)
			old.FenceWith(openTimeline(t, dir))
			put(t, old, 0, 3)
			pack, err := os.Open(packPathIn(dir, 0))
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = pack.Close() }()
			before := fileSize(t, pack)

			taker := newSpillWith(t, dir, 40*time.Second, 0, nil)
			taker.FenceWith(openTimeline(t, dir))
			if err := taker.TakeTerm(channelA); err != nil {
				t.Fatal(err)
			}

			if refused == "write" {
				if err := old.Put(refA, 3, bytesFor(3)); !errors.Is(err, api.ErrStaleTerm) {
					t.Errorf("Put under a stale term = %v, want api.ErrStaleTerm", err)
				}
			}
			if n, _ := old.CommitOpenPacks(t.Context()); n != 0 {
				t.Errorf("CommitOpenPacks committed %d packs under a stale term", n)
			}
			if after := fileSize(t, pack); after != before {
				t.Errorf("the pack went from %d to %d bytes under a stale term", before, after)
			}
			if !slices.Contains(reporter.refused, 0) {
				t.Errorf("the stale writer's pack was not counted refused: %v", reporter.refused)
			}
		})
	}
}
