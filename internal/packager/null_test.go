package packager

import (
	"context"
	"testing"
	"time"

	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// The same two properties internal/demux asserts, kept here rather than shared:
// these are two packages that will diverge completely in M1, and a shared helper
// would tie the CMAF fragmenter's contract to the TS demuxer's.
//
// internal/ingest's null_test.go (same basename) asserts the equivalent contract
// for a Source rather than a Transform — heartbeat rate rather than
// close-on-input-close, since a Source has no input channel to close on.

func TestTheNullPackagerClosesItsOutputWhenItsInputCloses(t *testing.T) {
	in := make(chan api.MediaUnit)
	out, err := Null()(t.Context(), in)
	if err != nil {
		t.Fatalf("starting the null packager: %v", err)
	}

	close(in)
	assertClosed(t, out)
}

func TestTheNullPackagerClosesItsOutputOnCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	in := make(chan api.MediaUnit)

	out, err := Null()(ctx, in)
	if err != nil {
		t.Fatalf("starting the null packager: %v", err)
	}

	cancel()
	assertClosed(t, out)
}

func TestTheNullPackagerForwardsNothing(t *testing.T) {
	in := make(chan api.MediaUnit, 1)
	in <- api.MediaUnit{TrackID: "video", RandomAccess: true}
	close(in)

	out, err := Null()(t.Context(), in)
	if err != nil {
		t.Fatalf("starting the null packager: %v", err)
	}

	forwarded := 0
	for range out {
		forwarded++
	}
	if forwarded != 0 {
		t.Errorf("the null packager forwarded %d units, want 0", forwarded)
	}
}

func assertClosed(t *testing.T, out <-chan api.MediaUnit) {
	t.Helper()
	select {
	case _, ok := <-out:
		if ok {
			t.Fatal("the output delivered a unit where a close was expected")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the stage did not close the channel it owns")
	}
}
