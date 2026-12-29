package packager

import (
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// The backstop publishing each position it rules as resolved-through (dev-1343).
// internal/channel, internal/output and internal/timeline have a
// resolved_test.go too (same basename): which channel publishes it, the origin
// rendering from it, and the checkpoint's own rules.

// resolvingWriter is recordingWriter that is also a ResolvedRecorder, as
// *output.Writer is: it keeps each ruling the backstop published, and how many
// missing rows had been recorded when it did.
type resolvingWriter struct {
	*recordingWriter
	ruled []ruling
}

type ruling struct {
	track   api.TrackID
	through int64
	rows    int
}

var _ ResolvedRecorder = (*resolvingWriter)(nil)

func (w *resolvingWriter) RecordResolved(track api.TrackID, through int64) {
	w.ruled = append(w.ruled, ruling{track: track, through: through, rows: len(w.missing)})
}

// TestTheBackstopPublishesEachPositionItRules is the resolved-through checkpoint
// at its source (dev-1343): a track that stops is ruled position by position, and
// each poll that rules one publishes the newest, after the span's row, never
// lower than before. It is what an hls-program-date-time channel's renderers
// extend an open span to.
func TestTheBackstopPublishesEachPositionItRules(t *testing.T) {
	written := &resolvingWriter{recordingWriter: newRecordingWriter()}
	reported := &recordingReporter{}
	media, err := New(Options{
		Writer:  written,
		Tracks:  []TrackSpec{videoSpec(), audioSpec()},
		Clock:   frozenClock{at: packagerEpoch},
		Report:  reported,
		Missing: written,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	for _, unit := range fixtureUnits() {
		unit.ConfigID = 3
		if err := media.Push(unit); err != nil {
			t.Fatalf("Push: %v", err)
		}
	}

	openSeg := firstSegment + wholeSegments
	grid := fixtureGrid(t)
	videoGrid, err := grid.Track(timing.VideoTimescale)
	if err != nil {
		t.Fatal(err)
	}
	d := time.Duration(videoGrid.SegmentDuration) * time.Second / time.Duration(videoGrid.Timescale)
	at := grid.InstantOf(videoGrid.PresentationStart(openSeg+1), timing.VideoTimescale).Add(2 * d)
	for range 10 {
		if err := media.CheckDeadlines(at); err != nil {
			t.Fatalf("CheckDeadlines at %s: %v", at, err)
		}
		at = at.Add(d / 2)
	}

	newestMissed := int64(-1)
	for _, m := range reported.missed {
		track, text, _ := strings.Cut(m, "/")
		if seg, err := strconv.ParseInt(text, 10, 64); err == nil && track == "v720" {
			newestMissed = max(newestMissed, seg)
		}
	}
	var published []ruling
	for _, r := range written.ruled {
		if r.track == "v720" {
			published = append(published, r)
		}
	}
	if len(published) < 2 {
		t.Fatalf("v720 published %d rulings over ten polls of a dead track, want one per poll that ruled: %v",
			len(published), written.ruled)
	}
	for i, r := range published {
		if r.rows == 0 {
			t.Errorf("ruling %d (through %d) was published before the span's row was recorded", i, r.through)
		}
		if i > 0 && r.through <= published[i-1].through {
			t.Errorf("ruling %d is through %d, not past the previous %d", i, r.through, published[i-1].through)
		}
	}
	if last := published[len(published)-1].through; last != newestMissed {
		t.Errorf("the newest ruling is through %d, want %d, the newest position the backstop missed", last, newestMissed)
	}
}
