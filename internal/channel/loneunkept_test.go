package channel

import (
	"slices"
	"testing"

	"github.com/Eyevinn/open-origin/internal/store"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// TestALoneUnkeptRowIsNotAnOpenSpanToTheResumingRun is #2664 at the resume
// (#2702 review B1). An unkept span is written closed, as two rows, so a lone
// row is a refused second append, closed at its own extent. A run resuming the
// same Configuration over that log reads it so: it adopts no hole from the
// row's From to its handover, and the playlist marks no stored position after
// the row's own as EXT-X-GAP.
func TestALoneUnkeptRowIsNotAnOpenSpanToTheResumingRun(t *testing.T) {
	segments, events := store.NewMemory(store.Options{}), newEvents(t)
	units := readFixture(t)

	first := startTrunkOn(t, sinkEpoch, segments, events)
	first.feed(units)
	first.starve(lastArrival + 4*sinkSegment)
	if err := first.stop(); err != nil {
		t.Fatalf("first run: %v", err)
	}
	firstWrote := storedPositions(first.written(), "v720")
	if len(firstWrote) < 3 {
		t.Fatalf("the first run wrote %v: this fixture needs a stored position after the lone row", firstWrote)
	}

	lonely := firstWrote[1]
	session, err := events.OpenAppend(t.Context(), api.WriteScope{Channel: "ch-a", ConfigID: 1})
	if err != nil {
		t.Fatalf("OpenAppend: %v", err)
	}
	if err = session.Append(api.SegmentsMissing{ConfigID: 1, Track: "v720", From: lonely, To: lonely + 1,
		Detected: first.clock.Now(), Unkept: true}); err != nil {
		t.Fatalf("Append: %v", err)
	}
	if err = session.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	restartAt := restartInstantAfter(first)
	second := startTrunkOn(t, restartAt, segments, events)
	second.feed(afterOutage(units, restartAt.Sub(sinkEpoch)))
	if err = second.stop(); err != nil {
		t.Fatalf("second run: %v", err)
	}
	if got := second.sink.ConfigID(); got != 1 {
		t.Fatalf("the second run opened Configuration %d, want a resume of 1", got)
	}

	for _, row := range missingRows(t, events, 1, "v720") {
		if row.From == lonely && !row.Unkept {
			t.Errorf("the resuming run adopted a hole %+v over the lone unkept row's From", row)
		}
	}

	var secondWrote []int64
	for _, seg := range storedPositions(second.written(), "v720") {
		if seg > slices.Max(firstWrote) {
			secondWrote = append(secondWrote, seg)
		}
	}
	r := resumedRuns{firstWrote: firstWrote, secondWrote: secondWrote, events: events,
		grid: second.written().grid(t).Config(), origin: originOver(t, second)}
	for _, at := range viewInstants(r) {
		modes, body := renderedGaps(t, r, at)
		for _, seg := range append(slices.Clone(firstWrote), secondWrote...) {
			if seg != lonely && modes[seg] {
				t.Errorf("stored position %d is listed EXT-X-GAP at %s:\n%s", seg, at, body)
			}
		}
	}
}
