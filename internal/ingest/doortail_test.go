package ingest

import (
	"bytes"
	"context"
	"log/slog"
	"maps"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/demux"
	"github.com/Eyevinn/open-origin/internal/testsupport"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// This file is dev-827's: dev-766's ledger for the doors that are not CMAF-Ingest. A
// channel stops while the trunk below a branch is not reading, so the branch
// holds a batch it has forwarded part of when the cancelled context ends its
// loop. The batch has left the transport, so nothing else can count its tail:
// what the transport produced must balance, buffered = forwarded + counted on
// the door's own edge, with nothing counted on ingest-demux, which A10 pages
// on and a stop must never trip.

// stopMidBatch runs the branch's loop over open until it has forwarded
// forwarded units of a larger batch and is blocked on the trunk, then stops it
// the way a channel stop does.
func stopMidBatch(t *testing.T, b *branch, open session, forwarded int) {
	t.Helper()
	b.out = make(chan api.MediaUnit, forwarded)
	ctx, cancel := context.WithCancel(context.Background())
	produced := make(chan error, 1)
	go func() { produced <- b.produce(ctx, open) }()
	deadline := time.Now().Add(testsupport.WaitCap(t))
	for len(b.out) < forwarded {
		if time.Now().After(deadline) {
			t.Fatalf("the branch never blocked on the trunk: %d forwarded", len(b.out))
		}
		time.Sleep(time.Millisecond)
	}
	// The trunk is full and nobody reads it, so the loop is parked on the
	// send of the next unit, and the cancellation is the only case it can
	// take.
	cancel()
	if err := <-produced; err != nil {
		t.Fatalf("a cancelled produce returned %v, want nil", err)
	}
	if err := open.close(); err != nil {
		t.Fatalf("close: %v", err)
	}
}

// balanced is the ledger's three assertions, shared by every door.
func balanced(t *testing.T, door string, b *branch, counting *countingReport, edge string, batch []api.MediaUnit) {
	t.Helper()
	forwarded, counted := len(b.out), counting.dropped[edge]
	if forwarded+counted != len(batch) {
		t.Errorf("%s: %d in the batch: %d forwarded and %d counted on %q, so %d are unaccounted",
			door, len(batch), forwarded, counted, edge, len(batch)-forwarded-counted)
	}
	// The tail is counted per track, as the units' own tracks (dev-768), and is
	// the batch's tail exactly: a unit already forwarded is not counted.
	want := map[api.TrackID]int{}
	for _, unit := range batch[forwarded:] {
		want[unit.TrackID]++
	}
	if !maps.Equal(counting.tracks, want) {
		t.Errorf("%s: the tail was counted per track as %v, want %v", door, counting.tracks, want)
	}
	if got := counting.dropped[edge]; got != len(batch)-forwarded {
		t.Errorf("%s: %d counted on %q, want the %d unforwarded", door, got, edge, len(batch)-forwarded)
	}
	if got := counting.dropped["ingest-demux"]; got != 0 {
		t.Errorf("%s: a stop counted %d on ingest-demux, want 0", door, got)
	}
}

// TestAStopUnderBackpressureBalancesTheERTMPLedger: an eRTMP publish's
// producer hands its whole queue over in one Produce, and the branch forwards
// part of it before the stop.
func TestAStopUnderBackpressureBalancesTheERTMPLedger(t *testing.T) {
	var batch []api.MediaUnit
	for i := range 50 {
		track := videoTrack
		if i%3 == 2 {
			track = audioTrack
		}
		batch = append(batch, api.MediaUnit{TrackID: track, PTS: int64(i) * 40, ArrivalTS: epoch})
	}
	counting := &countingReport{}
	b := newBranch(CompositeOptions{Edge: "ingest-demux", Report: counting}, InputSpec{Name: "main"}, nil, nil)
	producer := &ertmpProducer{branch: b, queue: append([]api.MediaUnit(nil), batch...)}
	// The producer's own Close hangs up a publish this test does not have, so
	// the session is closed through one that releases nothing: what is under
	// test is that Close has nothing to count, which the ledger shows.
	stopMidBatch(t, b, &unitSession{branch: b, producer: queueOnly{producer}}, 10)
	balanced(t, TransportERTMP, b, counting, ERTMPIngestEdge, batch)
}

// queueOnly is an ertmpProducer whose Close releases nothing.
type queueOnly struct{ *ertmpProducer }

func (queueOnly) Close() error { return nil }

// TestAStopUnderBackpressureBalancesTheTSDoorsLedger: a datagram transport's
// session demuxes one datagram into a batch, and the branch forwards part of it
// before the stop. The three transports share the session that holds the
// batch and differ only in the reader beneath it, so each runs over the same
// scripted reader. The capture is delivered as one datagram so that the batch
// is long.
func TestAStopUnderBackpressureBalancesTheTSDoorsLedger(t *testing.T) {
	datagram := bytes.Join(captureDatagrams(t)[:sentDatagrams], nil)
	tracks := []demux.TrackBinding{{ID: videoTrack, Kind: demux.KindVideo}, {ID: audioTrack, Kind: demux.KindAudio}}
	for _, transport := range []string{TransportUDP, TransportRTP, TransportSRT} {
		input := InputSpec{Name: "main", Address: Address{Transport: transport, Host: "127.0.0.1", Port: 1}, Tracks: tracks}

		// The batch, as a reference session demuxes it.
		reference := newBranch(CompositeOptions{}, input, nil, nil)
		ref, err := reference.tsSession(&scriptedDatagrams{datagrams: [][]byte{datagram}, at: epoch})
		if err != nil {
			t.Fatalf("%s: %v", transport, err)
		}
		var batch []api.MediaUnit
		if err := ref.produce(context.Background(), &batch); err != nil || len(batch) < 20 {
			t.Fatalf("%s: the datagram demuxed into %d units (%v), want a batch of at least 20", transport, len(batch), err)
		}

		counting := &countingReport{}
		b := newBranch(CompositeOptions{Edge: "ingest-demux", Report: counting}, input, slog.New(slog.DiscardHandler), nil)
		open, err := b.tsSession(&scriptedDatagrams{datagrams: [][]byte{datagram}, at: epoch})
		if err != nil {
			t.Fatalf("%s: %v", transport, err)
		}
		stopMidBatch(t, b, open, 10)
		balanced(t, transport, b, counting, TSIngestEdge, batch)
	}
}
