package ingest

import (
	"errors"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/testsupport"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// TestASessionClosedUnderAPOSTCountsWhatItDropped is dev-658. A CMAF-Ingest
// fragment in flight to a stopping channel's session is answered 200 with
// Connection: close, and what the session had buffered, with the rest of the
// fragment being delivered, never reaches the channel. Those units are counted
// on CMAFIngestEdge rather than silent.
//
// The buffer is two units and the fragment five, so the POST blocks on its third
// unit with two held: the stop then costs the two held and the three not yet
// handed over, and the counter must say five.
func TestASessionClosedUnderAPOSTCountsWhatItDropped(t *testing.T) {
	const samples, buffered = 5, 2
	arrival := time.Date(2026, 10, 3, 12, 0, 0, 0, time.UTC)

	counting := &countingReport{}
	session := videoSession(CompositeOptions{})
	session.branch.report = report{to: counting}
	session.door = &CMAFIngestDoor{}
	session.units = make(chan api.MediaUnit, buffered)

	body := encodeInit(t, testAVCInit(t, 90000))
	body = append(body, testFragment(t, 1, 0, testVideoSamples(samples, 3600), 48)...)
	items, err := collect(body, defaultFragmentBudget)
	if err != nil || len(items) != 2 {
		t.Fatalf("reading the test stream: %d items, %v", len(items), err)
	}
	if err := session.deliver("v1080", items[0], arrival); err != nil {
		t.Fatalf("delivering the header: %v", err)
	}

	delivered := make(chan error, 1)
	go func() { delivered <- session.deliver("v1080", items[1], arrival) }()
	deadline := time.Now().Add(testsupport.WaitCap(t))
	for len(session.units) < buffered {
		if time.Now().After(deadline) {
			t.Fatalf("the POST never filled the session's buffer; it holds %d", len(session.units))
		}
		time.Sleep(time.Millisecond)
	}

	if err := session.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := <-delivered; !errors.Is(err, errIngestSessionClosed) {
		t.Fatalf("the POST in flight returned %v, want the session closing", err)
	}
	if got := counting.dropped[CMAFIngestEdge]; got != samples {
		t.Errorf("the stop dropped %d buffered units and %d of the fragment, and %d were counted "+
			"on %q, want %d", buffered, samples-buffered, got, CMAFIngestEdge, samples)
	}
	// On the track the units belonged to (dev-768).
	if len(counting.tracks) != 1 || counting.tracks["v1080"] != samples {
		t.Errorf("the stop's drops were counted per track as %v, want all %d on v1080", counting.tracks, samples)
	}
}

// TestAFragmentDeliveredAfterCloseIsCountedWhole is offer's closed-first check. A
// POST that takes the writing lock after Close has emptied the buffer finds the
// buffer with room, and a select with both arms ready picks either: a unit sent
// there is one nobody reads and nobody counts. So the whole fragment must be
// counted and none of it buffered. Twenty rounds, because without the check each
// round puts a unit in the buffer with probability one half.
func TestAFragmentDeliveredAfterCloseIsCountedWhole(t *testing.T) {
	const samples = 8
	arrival := time.Date(2026, 10, 3, 12, 0, 0, 0, time.UTC)
	body := encodeInit(t, testAVCInit(t, 90000))
	body = append(body, testFragment(t, 1, 0, testVideoSamples(samples, 3600), 48)...)
	items, err := collect(body, defaultFragmentBudget)
	if err != nil || len(items) != 2 {
		t.Fatalf("reading the test stream: %d items, %v", len(items), err)
	}

	for round := range 20 {
		counting := &countingReport{}
		session := videoSession(CompositeOptions{})
		session.branch.report = report{to: counting}
		session.door = &CMAFIngestDoor{}
		if err := session.deliver("v1080", items[0], arrival); err != nil {
			t.Fatalf("delivering the header: %v", err)
		}
		if err := session.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if err := session.deliver("v1080", items[1], arrival); !errors.Is(err, errIngestSessionClosed) {
			t.Fatalf("round %d: a POST after Close returned %v, want the session closing", round, err)
		}
		if held, got := len(session.units), counting.dropped[CMAFIngestEdge]; held != 0 || got != samples {
			t.Fatalf("round %d: after Close the buffer took %d units and %d were counted, want 0 and %d",
				round, held, got, samples)
		}
	}
}
