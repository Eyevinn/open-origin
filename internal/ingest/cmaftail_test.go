package ingest

import (
	"context"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/testsupport"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// The CMAF-Ingest ledger at a stop under backpressure (dev-766, dev-768): what the
// encoder delivered balances as forwarded plus counted on CMAFIngestEdge, and a
// stop never counts on the branch's ingest-demux edge, which A10 pages on.

// TestAStopUnderBackpressureBalancesTheCMAFIngestLedger is dev-766's. A channel
// stops while the trunk below a CMAF-Ingest branch is not reading: Produce has
// already moved the session's whole buffer into the branch's batch, and the
// branch forwards part of it before the cancelled context ends its loop. What
// the encoder delivered must balance, so buffered = forwarded + counted on
// CMAFIngestEdge, with nothing counted on the branch's own ingest-demux edge,
// which A10 pages on and a stop must never trip.
//
// The two sizes are the issue's measured cases: 300 units with ten taken, and a
// full buffer with one taken.
func TestAStopUnderBackpressureBalancesTheCMAFIngestLedger(t *testing.T) {
	for _, tc := range []struct{ samples, forwarded int }{{300, 10}, {ingestUnitBuffer, 1}} {
		arrival := time.Date(2026, 10, 8, 12, 0, 0, 0, time.UTC)
		counting := &countingReport{}
		session := videoSession(CompositeOptions{Edge: "ingest-demux"})
		session.branch.report = report{to: counting}
		session.branch.out = make(chan api.MediaUnit, tc.forwarded)
		session.door = &CMAFIngestDoor{}

		body := encodeInit(t, testAVCInit(t, 90000))
		body = append(body, testFragment(t, 1, 0, testVideoSamples(tc.samples, 3600), 48)...)
		if accepted, reason := deliverBody(t, session, body, arrival); reason != "" || accepted != 2 {
			t.Fatalf("delivering the stream: %d items taken, refused %q", accepted, reason)
		}
		if held := len(session.units); held != tc.samples {
			t.Fatalf("the session buffered %d units, want %d", held, tc.samples)
		}

		ctx, cancel := context.WithCancel(context.Background())
		produced := make(chan error, 1)
		go func() {
			produced <- session.branch.produce(ctx, &unitSession{branch: session.branch, producer: session})
		}()
		deadline := time.Now().Add(testsupport.WaitCap(t))
		for len(session.branch.out) < tc.forwarded || len(session.units) > 0 {
			if time.Now().After(deadline) {
				t.Fatalf("the branch never blocked on the trunk: %d forwarded, %d still buffered",
					len(session.branch.out), len(session.units))
			}
			time.Sleep(time.Millisecond)
		}
		cancel()
		if err := <-produced; err != nil {
			t.Fatalf("a cancelled produce returned %v, want nil", err)
		}
		if err := session.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}

		forwarded, counted := len(session.branch.out), counting.dropped[CMAFIngestEdge]
		if forwarded+counted != tc.samples {
			t.Errorf("%d buffered: %d forwarded and %d counted on %q, so %d are unaccounted",
				tc.samples, forwarded, counted, CMAFIngestEdge, tc.samples-forwarded-counted)
		}
		// The tail is the session's track's, never a track-less count (dev-768).
		if len(counting.tracks) != 1 || counting.tracks["v1080"] != counted {
			t.Errorf("%d buffered: the drops were counted per track as %v, want all %d on v1080",
				tc.samples, counting.tracks, counted)
		}
		if got := counting.dropped["ingest-demux"]; got != 0 {
			t.Errorf("%d buffered: a stop counted %d on ingest-demux, want 0", tc.samples, got)
		}
	}
}
