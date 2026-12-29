package ingest

import (
	"context"
	"errors"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/demux"
	"github.com/Eyevinn/open-origin/internal/testsupport"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// This file drives the stamp a datagram branch puts on the first unit of each
// track in a session that followed a lost one (dev-471), and the Resumptions
// record that tells the timing stage the stamp from every other discontinuity.
// It is one of three rebind_test.go files (same basename): internal/packager's
// runs a stamped return through the real anchoring stage into the packager,
// and internal/timing's proves every other source of the flag is still judged
// on its own unit.

// scriptedDatagrams is a datagram reader that delivers a fixed run at one
// instant, then either fails — the source went away — or waits to be stopped.
type scriptedDatagrams struct {
	datagrams [][]byte
	at        time.Time
	lost      bool
	next      int
}

func (r *scriptedDatagrams) ReadDatagram(ctx context.Context) ([]byte, time.Time, error) {
	if r.next < len(r.datagrams) {
		r.next++
		return r.datagrams[r.next-1], r.at, nil
	}
	if r.lost {
		return nil, time.Time{}, errors.New("the source went away")
	}
	<-ctx.Done()
	return nil, time.Time{}, nil
}
func (r *scriptedDatagrams) Depth() int   { return 0 }
func (r *scriptedDatagrams) Close() error { return nil }

var _ datagramReader = (*scriptedDatagrams)(nil)

// TestTheFirstUnitAfterARebindThatFollowedALossIsADiscontinuity is dev-471's
// ingest half. A datagram branch builds its demux session fresh per bind, so
// that session's first packet is not an arrival gap and nothing told the timing
// stage that the source had been gone: a source that came back late with its
// timeline intact stepped one frame and was never judged on the anchor. The
// session a loss is followed by stamps each declared track's first unit, and
// nothing else — every later unit carries what the demux said of it, which is
// what keeps a flagged reconnect from being more than one judged unit.
//
// Both sessions carry the same bytes, so the second's flags are the first's
// plus exactly one per track, and the first bind (which follows no loss) adds
// none.
func TestTheFirstUnitAfterARebindThatFollowedALossIsADiscontinuity(t *testing.T) {
	clock := timing.NewScriptedClock(epoch)
	datagrams := captureDatagrams(t)[:sentDatagrams]
	returned := epoch.Add(time.Hour)

	var dials atomic.Int32
	resumptions := &Resumptions{}
	b := newBranch(CompositeOptions{Channel: "one", Clock: clock, Heartbeat: time.Hour,
		Resumptions: resumptions}, InputSpec{
		Name:    "main",
		Address: Address{Transport: TransportUDP, Host: "127.0.0.1", Port: 1},
		Tracks: []demux.TrackBinding{
			{ID: videoTrack, Kind: demux.KindVideo},
			{ID: audioTrack, Kind: demux.KindAudio},
		},
	}, slog.New(slog.DiscardHandler), func(_ context.Context, b *branch) (session, error) {
		if dials.Add(1) == 1 {
			return b.tsSession(&scriptedDatagrams{datagrams: datagrams, at: epoch, lost: true})
		}
		return b.tsSession(&scriptedDatagrams{datagrams: datagrams, at: returned})
	})

	out, err := b.Start(context.Background())
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = b.Close() }()
	go func() {
		for range b.Events() {
		}
	}()
	// The redial waits on the scripted clock, so it is walked until the
	// second session has been dialled.
	go func() {
		for dials.Load() < 2 {
			clock.Advance(redialDelay)
			time.Sleep(time.Millisecond)
		}
	}()

	var first, second []api.MediaUnit
	deadline := time.After(testsupport.WaitCap(t))
	for len(second) == 0 || len(second) < len(first) {
		select {
		case unit := <-out:
			if unit.ArrivalTS.Equal(returned) {
				second = append(second, unit)
			} else {
				first = append(first, unit)
			}
		case <-deadline:
			t.Fatalf("the two sessions produced %d and %d units; want the same count from each",
				len(first), len(second))
		}
	}

	opened := map[api.TrackID]bool{}
	for i := range first {
		track := first[i].TrackID
		if second[i].TrackID != track || second[i].PTS != first[i].PTS {
			t.Fatalf("unit %d differs between two sessions of the same bytes", i)
		}
		if !opened[track] {
			opened[track] = true
			if first[i].Discontinuity || resumptions.Resumed(first[i]) {
				t.Errorf("the first bind's first %s unit is stamped; that bind followed no loss", track)
			}
			if !second[i].Discontinuity {
				t.Errorf("the first %s unit after a rebind that followed a loss is not a discontinuity", track)
			}
			if !resumptions.Resumed(second[i]) {
				t.Errorf("Resumptions does not name the first %s unit after a rebind, so the stage "+
					"would judge its flag as any other", track)
			}
			if resumptions.Resumed(second[i]) {
				t.Errorf("Resumptions named the first %s unit after a rebind twice", track)
			}
			continue
		}
		if second[i].Discontinuity != first[i].Discontinuity {
			t.Errorf("%s unit %d: the rebound session says discontinuity=%t where the demux said %t",
				track, i, second[i].Discontinuity, first[i].Discontinuity)
		}
	}
	for _, track := range []api.TrackID{videoTrack, audioTrack} {
		if !opened[track] {
			t.Errorf("the capture produced no %s unit, so the fixture asks nothing of it", track)
		}
	}
}
