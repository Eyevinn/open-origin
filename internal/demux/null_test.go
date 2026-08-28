package demux

import (
	"context"
	"testing"
	"time"

	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// The two properties below are the whole contract a Transform has, and the two
// M1's real demuxer must not lose: it closes the channel it owns exactly when it
// is done with it, on either of the two ways a pipeline ends.
//
// internal/packager's null_test.go (same basename) asserts the identical two
// properties for its own Transform, kept separate rather than shared because the
// two packages diverge completely in M1. internal/ingest's null_test.go asserts
// the equivalent contract for a Source instead of a Transform — heartbeat rate
// rather than close-on-input-close — since a Source has no input channel to
// close on.

func TestTheNullDemuxClosesItsOutputWhenItsInputCloses(t *testing.T) {
	in := make(chan api.MediaUnit)
	out, err := Null()(t.Context(), in)
	if err != nil {
		t.Fatalf("starting the null demux: %v", err)
	}

	close(in)
	assertClosed(t, out)
}

func TestTheNullDemuxClosesItsOutputOnCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	in := make(chan api.MediaUnit)

	out, err := Null()(ctx, in)
	if err != nil {
		t.Fatalf("starting the null demux: %v", err)
	}

	cancel()
	assertClosed(t, out)
}

func TestTheNullDemuxForwardsNothing(t *testing.T) {
	in := make(chan api.MediaUnit, 2)
	in <- api.MediaUnit{TrackID: "video"}
	in <- api.MediaUnit{TrackID: "audio"}
	close(in)

	out, err := Null()(t.Context(), in)
	if err != nil {
		t.Fatalf("starting the null demux: %v", err)
	}

	forwarded := 0
	for range out {
		forwarded++
	}
	if forwarded != 0 {
		t.Errorf("the null demux forwarded %d units; a stage that quietly passed media through\n"+
			"would make M1's swap look like a no-op when it is not", forwarded)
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
