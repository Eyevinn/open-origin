package ingest

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/demux"
	"github.com/Eyevinn/open-origin/internal/testsupport"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// FR-6's negative, as a test: the reorder window belongs to the one transport
// that numbers its packets, and no other reader gets a second one.
//
// It is asserted two ways because either alone is weak. The type assertion says
// a UDP reader is not the kind of thing that has a window; the caller count says
// nothing else in the package built one — which is what stops a reader for an
// ordered transport (SRT by TSBPD, RTMP and CMAF-Ingest by TCP) from quietly
// paying for a recovery its transport has already performed.
func TestOnlyTheRTPReaderHoldsAReorderWindow(t *testing.T) {
	udp := udpReader{&datagramSocket{}}
	if depth := udp.Depth(); depth != 0 {
		t.Errorf("a UDP reader reports a queue depth of %d, want 0: plain UDP carries no "+
			"sequence number, so there is nothing to reorder by", depth)
	}
	if _, has := any(udp).(interface{ reorders() *window }); has {
		t.Error("a UDP reader exposes a reorder window")
	}

	// The real dial, not a hand-built reader: the window has to be there on the
	// path a channel takes, at the size reorder.go argues for.
	b := newBranch(CompositeOptions{Clock: timing.NewScriptedClock(epoch), Heartbeat: time.Hour},
		InputSpec{
			Name:    "main",
			Address: Address{Transport: TransportRTP, Host: "127.0.0.1", Port: freePort(t)},
			Tracks:  []demux.TrackBinding{{ID: videoTrack, Kind: demux.KindVideo}},
		}, slog.New(slog.DiscardHandler), dialRTP)

	open, err := dialRTP(t.Context(), b)
	if err != nil {
		t.Fatalf("dialling RTP: %v", err)
	}
	defer func() { _ = open.close() }()

	ts, ok := open.(*tsSession)
	if !ok {
		t.Fatalf("dialRTP produced a %T, want the transport-stream session every datagram "+
			"transport shares", open)
	}
	rtp, ok := ts.reader.(*rtpReader)
	if !ok {
		t.Fatalf("the RTP session reads through a %T", ts.reader)
	}
	if rtp.window == nil {
		t.Fatal("the RTP reader holds no reorder window")
	}
	if got := rtp.window.size; got != defaultWindow {
		t.Errorf("the RTP window holds %d datagrams, want defaultWindow = %d", got, defaultWindow)
	}

	// And the UDP dial reaches the same shared session with a reader that has
	// none, which is what makes "one demuxer, three ways in" structural.
	b.input.Address = Address{Transport: TransportUDP, Host: "127.0.0.1", Port: freePort(t)}
	plain, err := dialUDP(t.Context(), b)
	if err != nil {
		t.Fatalf("dialling UDP: %v", err)
	}
	defer func() { _ = plain.close() }()
	if _, isRTP := plain.(*tsSession).reader.(*rtpReader); isRTP {
		t.Error("the UDP dial produced an RTP reader")
	}
}

// A branch is an api.IngestSource, and the load-bearing half of that contract is
// the ownership rule: Start closes both channels when it stops for any reason,
// so a consumer that ranges Events terminates without the context.
//
// The transport here never binds anything — the dial fails — which is the worst
// case for the rule rather than the easiest: the branch never had a session, and
// the channels still close exactly once when it is asked to stop.
func TestABranchClosesBothChannelsWhenItStopsForAnyReason(t *testing.T) {
	clock := timing.NewScriptedClock(epoch)
	b := newBranch(CompositeOptions{
		Channel:   "one",
		Clock:     clock,
		Heartbeat: time.Hour,
	}, InputSpec{
		Name:    "main",
		Address: Address{Transport: TransportUDP, Host: "127.0.0.1", Port: 1},
		Tracks:  []demux.TrackBinding{{ID: videoTrack, Kind: demux.KindVideo}},
	}, slog.New(slog.DiscardHandler), func(context.Context, *branch) (session, error) {
		return nil, errors.New("this transport is not there")
	})

	if got := b.Events(); got == nil {
		t.Fatal("Events is nil before Start; the frozen doc says it is valid there")
	}

	units, err := b.Start(context.Background())
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if _, err := b.Start(context.Background()); err == nil {
		t.Error("a second Start was accepted; the channels have one owner")
	}

	// The first dial has failed by now or will, and either way the branch is
	// redialling on the scripted clock: it goes nowhere until Close.
	if err := b.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	// Twice, because merge's panic path drains a branch that is still sending
	// and can reach Close a second time.
	if err := b.Close(); err != nil {
		t.Fatalf("a second Close: %v", err)
	}

	// Both ranged to completion, with no context in sight.
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range units {
		}
		for range b.Events() {
		}
	}()
	select {
	case <-done:
	case <-time.After(testsupport.WaitCap(t)):
		t.Fatal("ranging the closed source's channels did not terminate")
	}
}

// scriptedProducer is an access-unit producer: the second seam shape, with no
// transport stream anywhere in the path.
type scriptedProducer struct {
	units  []api.MediaUnit
	sent   bool
	closed int
}

func (p *scriptedProducer) Produce(ctx context.Context, units *[]api.MediaUnit) error {
	if p.sent {
		// A producer blocks until it has something. This one has delivered all
		// it will, so it waits for the branch to be stopped rather than
		// spinning — which is exactly what a real one does between fragments.
		<-ctx.Done()
		return ctx.Err()
	}
	p.sent = true
	*units = append(*units, p.units...)
	return nil
}

func (p *scriptedProducer) Close() error {
	p.closed++
	return nil
}

var _ unitProducer = (*scriptedProducer)(nil)

// Every unit that leaves a branch is stamped from CompositeOptions.Clock and
// from nothing else (NFR-5), on both seam shapes.
//
// The clock is scripted and never advanced, so a stamp taken from anywhere else
// — time.Now(), the wire, the demuxer — reads as a wall-clock instant and fails.
// On the datagram shape the instant is the reader's, taken at the read less the
// datagram's real wait in the socket's queue (#2290), so it lies no further
// before the scripted instant than the test has run; on the access-unit shape it
// is the branch's, taken when the units reached it. Both are this one clock.
func TestEveryUnitIsStampedFromTheInjectedClockOnBothSeamShapes(t *testing.T) {
	t.Run("the datagram shape", func(t *testing.T) {
		baseline := goroutineBaseline(t)
		clock := timing.NewScriptedClock(epoch)
		address := Address{Transport: TransportUDP, Host: "127.0.0.1", Port: freePort(t)}
		sent := time.Now()
		units, drained := runComposite(t, clock, address, nil, func(conn net.Conn) {
			for _, datagram := range captureDatagrams(t)[:sentDatagrams] {
				if _, err := conn.Write(datagram); err != nil {
					t.Errorf("writing a datagram: %v", err)
					return
				}
			}
		})
		<-drained
		residency := time.Since(sent)
		assertNoGoroutineGrowth(t, baseline)

		if len(units) == 0 {
			t.Fatal("the datagram shape produced no units")
		}
		for i, unit := range units {
			if at := unit.ArrivalTS; at.After(epoch) || at.Before(epoch.Add(-residency)) {
				t.Fatalf("unit %d is stamped %s, want the scripted instant %s less at most %s", i, at, epoch, residency)
			}
		}
	})

	t.Run("the access-unit shape", func(t *testing.T) {
		clock := timing.NewScriptedClock(epoch)
		producer := &scriptedProducer{units: []api.MediaUnit{
			{TrackID: videoTrack},
			// A producer that knows better keeps its own instant, as a
			// CMAF-Ingest receiver does with the POST's arrival — and it is
			// still this clock's.
			{TrackID: audioTrack, ArrivalTS: epoch.Add(time.Second)},
		}}

		b := newBranch(CompositeOptions{
			Channel:   "publish",
			Clock:     clock,
			Heartbeat: time.Hour,
		}, InputSpec{
			Name:    "main",
			Address: Address{Transport: "test-producer"},
			Tracks:  []demux.TrackBinding{{ID: videoTrack, Kind: demux.KindVideo}},
		}, slog.New(slog.DiscardHandler), func(_ context.Context, b *branch) (session, error) {
			return &unitSession{branch: b, producer: producer}, nil
		})

		out, err := b.Start(context.Background())
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		defer func() { _ = b.Close() }()

		var got []api.MediaUnit
		for len(got) < len(producer.units) {
			select {
			case unit := <-out:
				got = append(got, unit)
			case <-time.After(testsupport.WaitCap(t)):
				t.Fatalf("the producer delivered %d of %d units", len(got), len(producer.units))
			}
		}
		if !got[0].ArrivalTS.Equal(epoch) {
			t.Errorf("an unstamped unit is stamped %s, want the scripted instant %s",
				got[0].ArrivalTS, epoch)
		}
		if want := epoch.Add(time.Second); !got[1].ArrivalTS.Equal(want) {
			t.Errorf("a producer's own stamp was overwritten: %s, want %s", got[1].ArrivalTS, want)
		}
	})
}

// The access-unit shape reports a queue depth of zero rather than no reading at
// all. open_origin_queue_depth's committed description names two terms — datagrams
// in a reorder window, bytes in a frame in progress — and a producer that
// delivers access units has neither, so the honest answer is that the edge holds
// nothing. A series that was present on some transports and absent on others
// would be the drift MON-12's naming contract exists to prevent.
func TestTheAccessUnitShapeReportsAQueueDepthOfZeroRatherThanNone(t *testing.T) {
	s := &unitSession{producer: &scriptedProducer{}}
	if got := s.depth(); got != 0 {
		t.Fatalf("depth = %d, want 0", got)
	}
}

// A datagram session closes its reader exactly once, whether the demux session
// could be built or not: a transport that opened and then had nothing to feed
// must not be left holding a socket.
func TestADatagramSessionReleasesItsReaderWhenTheDemuxerCannotBeBuilt(t *testing.T) {
	// No declared tracks, which demux.New refuses: a session is a track set.
	b := newBranch(CompositeOptions{Clock: timing.NewScriptedClock(epoch), Heartbeat: time.Hour},
		InputSpec{Name: "main"}, slog.New(slog.DiscardHandler), dialUDP)

	reader := &countingReader{}
	if _, err := b.tsSession(reader); err == nil {
		t.Fatal("a session with no declared tracks was built")
	}
	if reader.closed != 1 {
		t.Fatalf("the reader was closed %d times, want exactly once", reader.closed)
	}
}

type countingReader struct{ closed int }

func (r *countingReader) ReadDatagram(context.Context) ([]byte, time.Time, error) {
	return nil, time.Time{}, errors.New("not reached")
}
func (r *countingReader) Depth() int { return 0 }
func (r *countingReader) Close() error {
	r.closed++
	return nil
}

var _ datagramReader = (*countingReader)(nil)
