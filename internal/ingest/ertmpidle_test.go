package ingest

import (
	"context"
	"errors"
	"net"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/bluenviron/gortmplib"
	"github.com/bluenviron/gortmplib/pkg/codecs"

	"github.com/Eyevinn/fluxpackr/internal/demux"
	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// The eRTMP door's idle clock (#236).
//
// The defect these cover is one a publisher that *disconnects* can never show:
// every test beside them ends a publish by closing a socket, which this door has
// always reported in milliseconds. A publisher that freezes — SIGSTOP, an
// encoder stalled on a full disk, a capture card that has stopped delivering —
// holds its connection open and says nothing, and until #236 nothing on this
// door had an opinion about that. The channel's own filler.lossTimeout was the
// only clock, and the connection slot was held for as long as the publisher's
// process existed.
//
// Both halves are asserted here because they fail independently: a deadline that
// fires without releasing the slot leaves the door's connection budget spent,
// and a slot released without a reported loss leaves the outage as long as it
// was.

// ertmpIdleBound is the door's patience in these tests. It is milliseconds
// rather than the schema's five seconds because what is under test is the
// deadline's existence and its consequences, not its value — and a unit test
// that waited out a real operator's number would be a soak.
const ertmpIdleBound = 250 * time.Millisecond

// A publisher that holds its connection open and stops sending is ended by the
// door's idle deadline, and the branch learns of it as an ordinary loss.
//
// The wait is bounded well under any other clock in the path — this rig sets no
// handshake deadline and a channel's loss timeout is seconds — so a
// build with no idle deadline does not merely take longer here, it never
// finishes and fails on the bound.
func TestAWedgedPublisherIsEndedByTheDoorsIdleDeadline(t *testing.T) {
	capture := &ertmpLogCapture{}
	rig := newERTMPRigWith(t, ertmpRigOptions{
		app: "live", key: "the-key", republish: "refuse", capture: capture,
		idleTimeout: ertmpIdleBound,
		tracks:      []demux.TrackBinding{{ID: videoTrack, Kind: demux.KindVideo}},
	})

	wedged := publishERTMPAndFreeze(t, rig.listener.Addr(), "live", "the-key")

	open, err := rig.open(t.Context())
	if err != nil {
		t.Fatalf("awaiting the publish: %v", err)
	}
	defer func() { _ = open.close() }()

	// The publish is healthy first: the door must end a publisher that has
	// stopped, not one that is merely between frames.
	drainERTMP(t, open, 10)

	wedged.freeze()
	began := time.Now()
	err = produceUntilERTMPFails(t, open, 10*time.Second)
	waited := time.Since(began)

	if !errors.Is(err, errERTMPIdle) {
		t.Fatalf("a frozen publisher ended the session with %v, want the door's idle timeout; "+
			"an unnamed error means the loss says \"i/o timeout\" in the operator's log", err)
	}
	// A ceiling and not an equality: the deadline is re-armed per read, so the
	// bound is measured from the last byte and not from the freeze. Two of them
	// is generous on a loaded machine, and this rig sets no handshake deadline,
	// so a build with no idle one has no other clock to have hit.
	if waited > 4*ertmpIdleBound {
		t.Errorf("the door took %s to end a publisher frozen with a %s idle timeout", waited, ertmpIdleBound)
	}

	waitForERTMPRefusal(t, rig, TransportERTMP+"/"+RefusedIdle)
	waitForLogLine(t, capture, "reaped a publisher that delivered nothing")

	// Logged distinguishably: a reaped publisher is neither a client that hung
	// up nor one refused for a fault of its own, and an operator reading this
	// line has to be able to tell which of the three happened.
	logged := capture.text()
	if !strings.Contains(logged, "reaped a publisher that delivered nothing") {
		t.Errorf("the door reaped a publisher and said nothing recognisable about it:\n%s", logged)
	}
	if !strings.Contains(logged, "idleTimeout=") {
		t.Errorf("the reaping does not say which bound it was measured against:\n%s", logged)
	}
	if !strings.Contains(logged, "input=one/main") {
		t.Errorf("the reaping does not name the input whose publisher went:\n%s", logged)
	}
}

// A reaped connection gives its door slot back, which is the half of #236 that
// is not a latency difference.
//
// `connections` is the only bound in front of a wedged publisher, and the
// attempt bound never sees one: a source that freezes rather than disconnects
// never reconnects. So a door of one connection is exactly the shape of the
// defect — before the idle deadline, one frozen encoder took the door out of
// service for as long as its process lived, and nothing counted it.
func TestAReapedPublisherGivesItsDoorSlotBack(t *testing.T) {
	rig := newERTMPRigWith(t, ertmpRigOptions{
		app: "live", key: "the-key", republish: "refuse",
		limits:      Limits{Connections: 1},
		idleTimeout: ertmpIdleBound,
		tracks:      []demux.TrackBinding{{ID: videoTrack, Kind: demux.KindVideo}},
	})

	wedged := publishERTMPAndFreeze(t, rig.listener.Addr(), "live", "the-key")
	open, err := rig.open(t.Context())
	if err != nil {
		t.Fatalf("awaiting the first publish: %v", err)
	}
	drainERTMP(t, open, 10)

	wedged.freeze()
	if err := produceUntilERTMPFails(t, open, 10*time.Second); !errors.Is(err, errERTMPIdle) {
		t.Fatalf("the first publisher ended with %v, want the door's idle timeout", err)
	}
	// What the branch does with a lost session, and the only place the slot is
	// released: internal/ingest's branch.session closes the session it opened.
	_ = open.close()

	// The door's one slot is free, so the encoder that replaces the wedged one
	// is admitted rather than refused. On a build without the idle deadline the
	// assertion above has already failed; on one that reaps without releasing,
	// this is what fails.
	publishERTMPAndFreeze(t, rig.listener.Addr(), "live", "the-key")

	// Bounded, because a slot that was never given back is a publisher the door
	// refuses at admission and a route nothing is ever delivered to: without
	// the deadline the branch waits for an arrival that cannot come, and a test
	// that waited with it would hang instead of failing.
	awaiting, stopAwaiting := context.WithTimeout(t.Context(), 20*time.Second)
	defer stopAwaiting()
	second, err := rig.open(awaiting)
	if err != nil {
		t.Fatalf("awaiting the publish that replaces the reaped one: %v (counted %v)",
			err, rig.refusals.counted())
	}
	defer func() { _ = second.close() }()
	drainERTMP(t, second, 10)

	for _, counted := range rig.refusals.counted() {
		if counted == TransportERTMP+"/"+RefusedConnections {
			t.Fatalf("the door refused the replacement for want of a connection slot; the "+
				"reaped publisher never gave its own back (counted %v)", rig.refusals.counted())
		}
	}
}

// A door with no idle timeout holds a frozen publisher exactly as it did before
// #236, which is what "zero is no bound" means on this knob.
//
// It is here so that the knob's off position is a measured fact rather than an
// assumption: an operator who sets `idleTimeout: "0s"` is asking for the old
// behaviour and has to get it, and a default that crept into the door itself
// would take that choice away.
func TestADoorWithNoIdleTimeoutHoldsAFrozenPublisher(t *testing.T) {
	rig := newERTMPRigWith(t, ertmpRigOptions{
		app: "live", key: "the-key", republish: "refuse",
		tracks: []demux.TrackBinding{{ID: videoTrack, Kind: demux.KindVideo}},
	})

	wedged := publishERTMPAndFreeze(t, rig.listener.Addr(), "live", "the-key")
	open, err := rig.open(t.Context())
	if err != nil {
		t.Fatalf("awaiting the publish: %v", err)
	}
	defer func() { _ = open.close() }()
	drainERTMP(t, open, 10)

	wedged.freeze()
	if err := produceUntilERTMPFails(t, open, 4*ertmpIdleBound); err != nil {
		t.Fatalf("a door with no idle timeout ended a frozen publisher with %v; zero is no "+
			"bound on this knob, as it is on every bound under limits", err)
	}
	if counted := rig.refusals.counted(); len(counted) != 0 {
		t.Errorf("a door with no idle timeout counted %v", counted)
	}
}

// produceUntilERTMPFails produces until the session fails or the bound elapses,
// and returns nil when it was still producing at the bound.
//
// The bound is the assertion in the tests above: a session that is never ended
// must not hang the suite, and one that is ended by a clock other than the one
// under test must not pass by taking longer.
func produceUntilERTMPFails(t *testing.T, open session, within time.Duration) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), within)
	defer cancel()

	failed := make(chan error, 1)
	go func() {
		var units []api.MediaUnit
		for {
			units = units[:0]
			if err := open.produce(ctx, &units); err != nil {
				failed <- err
				return
			}
			if ctx.Err() != nil {
				failed <- nil
				return
			}
		}
	}()
	select {
	case err := <-failed:
		return err
	case <-ctx.Done():
		return nil
	}
}

// wedgedERTMPPublisher is a publisher that can be frozen: it writes frames until
// freeze is called, and then holds its connection open and sends nothing.
//
// It is what SIGSTOP produces, in process. A test cannot stop a goroutine the
// way a signal stops a process, but it does not need to — what the door sees is
// a connection that is open, whose peer has stopped writing, and that is the
// whole of the input.
type wedgedERTMPPublisher struct {
	frozen  chan struct{}
	release chan struct{}
	done    chan struct{}
}

func (w *wedgedERTMPPublisher) freeze() { close(w.frozen) }

// publishERTMPAndFreeze connects, publishes until frozen, and then holds the
// connection open until the test ends.
func publishERTMPAndFreeze(t *testing.T, addr net.Addr, app, key string) *wedgedERTMPPublisher {
	t.Helper()

	target, err := url.Parse("rtmp://" + addr.String() + "/" + app + "#" + key)
	if err != nil {
		t.Fatalf("parsing the publish target: %v", err)
	}
	wedged := &wedgedERTMPPublisher{
		frozen: make(chan struct{}), release: make(chan struct{}), done: make(chan struct{}),
	}
	// The connection outlives freeze() deliberately: a publisher that closed its
	// socket is the case this door has always handled, and closing it here would
	// prove nothing about the one it did not. It is let go at the end of the
	// test and not before.
	t.Cleanup(func() {
		close(wedged.release)
		<-wedged.done
	})

	go func() {
		defer close(wedged.done)

		client := &gortmplib.Client{URL: target, Publish: true}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := client.Initialize(ctx); err != nil {
			return
		}
		defer client.Close()

		video := &gortmplib.Track{Codec: &codecs.H264{SPS: ertmpTestSPS, PPS: ertmpTestPPS}}
		writer := &gortmplib.Writer{Conn: client, Tracks: []*gortmplib.Track{video}}
		if err := writer.Initialize(); err != nil {
			return
		}

		for frame := 0; ; frame++ {
			select {
			case <-wedged.frozen:
				// Frozen: the connection stays open, nothing more is written,
				// and the deferred Close runs only when the test lets go.
				select {
				case <-wedged.release:
				case <-ctx.Done():
				}
				return
			case <-wedged.release:
				return
			default:
			}
			at := time.Duration(frame) * 40 * time.Millisecond
			au := [][]byte{ertmpSliceNAL(byte(frame))}
			if frame%25 == 0 {
				au = [][]byte{ertmpIDRNAL(byte(frame))}
			}
			if err := writer.WriteH264(video, at, at, au); err != nil {
				return
			}
			// Real time between frames, so that the door sees a publisher
			// delivering at a rate rather than a burst it can outrun.
			time.Sleep(10 * time.Millisecond)
		}
	}()
	return wedged
}
