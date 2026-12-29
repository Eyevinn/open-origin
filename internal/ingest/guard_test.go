package ingest

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/demux"
	"github.com/Eyevinn/open-origin/internal/testsupport"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// Two levels, because the guard and its wiring fail differently.
//
// The unit tests below drive guard directly: a panic becomes ErrSourcePanic, an
// error passes through unchanged, and the stack survives. Those are cheap and
// they are what a mutation check can move.
//
// TestAPanickingReporterDoesNotTakeDownTheNode is the one that proves the wiring,
// and it is deliberately shaped so that a regression is impossible to miss: a
// panic in a goroutine cannot be recovered by the test that started it, so
// without the guard this does not fail an assertion, it kills the test binary and
// takes the package's whole run with it. That is an ugly failure and the right
// one — it is exactly what the defect does to a node, reproduced at the scale of
// a test process.
//
// The Reporter is the injection point because it is a real seam rather than a
// contrived one: CompositeOptions.Report is somebody else's code, called from
// inside the merge goroutine on the media path, and internal/monitor's
// implementation of it is where a cardinality or nil-map bug would live.

func TestGuardTurnsAPanicIntoASourcePanic(t *testing.T) {
	t.Parallel()

	err := guard("the main input", func() error { panic("a nil map write in the ES parser") })

	if !errors.Is(err, ErrSourcePanic) {
		t.Fatalf("guard returned %v, want it to match %v", err, ErrSourcePanic)
	}
	if !strings.Contains(err.Error(), "the main input") {
		t.Errorf("the error does not name which goroutine panicked, so an operator "+
			"cannot tell two legs of a ladder apart: %v", err)
	}
	if !strings.Contains(err.Error(), "a nil map write in the ES parser") {
		t.Errorf("the error does not carry the panic value: %v", err)
	}
	// The stack is the only thing that says where the defect is, and it cannot be
	// recovered later — the frames are gone by the time the caller sees the error.
	if !strings.Contains(err.Error(), "runtime/debug.Stack") &&
		!strings.Contains(err.Error(), "ingest.guard") {
		t.Errorf("the error carries no stack, so it names the branch but not the bug: %v", err)
	}
}

func TestGuardPassesAnOrdinaryErrorThrough(t *testing.T) {
	t.Parallel()

	// The distinction the whole boundary rests on: a stream condition is an
	// error and must stay one. A guard that wrapped every failure as a panic
	// would make a dead socket indistinguishable from a defect.
	sentinel := errors.New("the socket went away")

	err := guard("the main input", func() error { return sentinel })

	if !errors.Is(err, sentinel) {
		t.Fatalf("guard returned %v, want the caller's own error", err)
	}
	if errors.Is(err, ErrSourcePanic) {
		t.Error("an ordinary error was reported as a panic")
	}
}

func TestGuardReportsNothingWhenNothingWentWrong(t *testing.T) {
	t.Parallel()

	if err := guard("the main input", func() error { return nil }); err != nil {
		t.Errorf("guard returned %v for a clean run", err)
	}
	if err := guarded("the heartbeat", func() {}); err != nil {
		t.Errorf("guarded returned %v for a clean run", err)
	}
}

// panickingReporter panics the first time QueueDepth is called with a depth the
// case selected. The depth is the discriminator because it is what tells the
// three call sites apart: the branch reports its own edge from inside the
// session, a forwarder reports a positive depth per unit it carries, and merge
// zeroes the trunk gauge once, from its own goroutine, after the last forwarder
// has stopped.
type panickingReporter struct {
	Reporter
	when  func(edge string, depth int) bool
	fired chan struct{}
	once  sync.Once
}

func (p *panickingReporter) QueueDepth(edge string, depth int) {
	if !p.when(edge, depth) {
		return
	}
	tripped := false
	p.once.Do(func() { tripped = true; close(p.fired) })
	if tripped {
		panic("monitor: a reporter defect on the media path")
	}
}

// MuxDelay is called on the branch for every video frame the feed opens, before
// any unit reaches the edge this reporter watches, so the embedded nil Reporter
// would panic there first.
func (p *panickingReporter) MuxDelay(string, time.Duration) {}

// UDPReceiveBuffer is called at every bind (dev-2266), before the source reports
// SourceConnected, for the same reason.
func (p *panickingReporter) UDPReceiveBuffer(string, int) {}

// safeBuffer is a log sink several goroutines write to at once.
type safeBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *safeBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p) //nolint:wrapcheck // a bytes.Buffer write cannot fail
}

func (b *safeBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// Each case names one source-owned goroutine and panics only where that
// goroutine calls the Reporter. Running them together against one wiring would
// prove whichever fires first — the trap the first version of this test fell
// into, which passed against an unguarded merge because the branch fired
// instead.
func TestAPanickingReporterDoesNotTakeDownTheNode(t *testing.T) {
	for _, tc := range []struct {
		name        string
		edge, trunk string
		when        func(edge string, depth int) bool
		feed        bool
	}{
		{
			// b.report.QueueDepth, inside b.session — the ING-12 surface, where
			// the read loop and the whole demuxer run.
			name: "the branch, where the demuxer runs",
			edge: edge,
			feed: true,
			when: func(label string, _ int) bool { return label == edge },
		},
		{
			// forwardBranch's own increment, once per unit it carries. Only the
			// increment: the matching decrement can read zero with one branch in
			// flight, and merge's own call reads zero too, so a predicate on the
			// depth alone cannot tell those two apart.
			name:  "a trunk-edge forwarder",
			trunk: trunkEdge,
			feed:  true,
			when:  func(label string, depth int) bool { return label == trunkEdge && depth > 0 },
		},
		{
			// merge itself, zeroing the gauge after forwarding.Wait, on the
			// goroutine that owns close(units) — an unguarded panic here is the
			// tidiest possible way to lose the node. Nothing is fed, so no
			// forwarder ever reports a depth and this is the only call that can
			// arrive on the trunk label.
			name:  "the merge goroutine, after the forwarders stop",
			trunk: trunkEdge,
			when:  func(label string, _ int) bool { return label == trunkEdge },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reporter := &panickingReporter{when: tc.when, fired: make(chan struct{})}
			address := Address{Transport: TransportUDP, Host: "127.0.0.1", Port: freePort(t)}
			logs := &safeBuffer{}

			source := Composite(CompositeOptions{
				Channel:   "guarded",
				Clock:     timing.NewScriptedClock(epoch),
				Heartbeat: 5 * time.Second,
				Report:    reporter,
				Edge:      tc.edge,
				TrunkEdge: tc.trunk,
				Logger:    slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
				Inputs: []InputSpec{{
					Name:    "main",
					Address: address,
					Tracks: []demux.TrackBinding{
						{ID: videoTrack, Kind: demux.KindVideo},
						{ID: audioTrack, Kind: demux.KindAudio},
					},
				}},
			})

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			units, events, err := source(ctx)
			if err != nil {
				t.Fatalf("starting the source: %v", err)
			}
			// Wait for the source's own SourceConnected before feeding, exactly
			// as runComposite does and for the reason its comment gives: a test
			// that sends before the bind is a test that passes or fails on
			// scheduling. This one did — it was green on macOS and raced away on
			// a Linux runner, where the datagrams reached a socket that was not
			// listening yet, so nothing was demuxed and the reporter was never
			// called.
			bound := false
			for !bound {
				select {
				case <-time.After(testsupport.WaitCap(t)):
					t.Fatal("the source never reported that it bound its input")
				case event, open := <-events:
					if !open {
						t.Fatal("the source's event channel closed before it bound")
					}
					bound = event.Kind == api.SourceConnected
				}
			}
			go func() {
				for range events {
				}
			}()
			drained := make(chan struct{})
			go func() {
				defer close(drained)
				for range units {
				}
			}()

			// awaitContainment polls for the guard's own report. Polled rather
			// than sampled once because a guard returns the error to its caller,
			// which reports it a few statements later.
			awaitContainment := func() {
				t.Helper()
				deadline := time.After(testsupport.WaitCap(t))
				for {
					if strings.Contains(logs.String(), ErrSourcePanic.Error()) {
						return
					}
					select {
					case <-deadline:
						t.Fatalf("nothing in the log says a panic was contained, so this run "+
							"cannot tell containment from a panic that had not happened yet; "+
							"log:\n%s", logs.String())
					case <-time.After(10 * time.Millisecond):
					}
				}
			}

			if tc.feed {
				conn, dialErr := net.Dial("udp", net.JoinHostPort(address.Host, strconv.Itoa(address.Port)))
				if dialErr != nil {
					t.Fatalf("dialling the input: %v", dialErr)
				}
				for _, datagram := range captureDatagrams(t) {
					if _, writeErr := conn.Write(datagram); writeErr != nil {
						break
					}
				}
				_ = conn.Close()

				select {
				case <-reporter.fired:
				case <-time.After(testsupport.WaitCap(t)):
					t.Fatal("the reporter was never called, so this run proves nothing about containment")
				}
				// Before the cancel, deliberately. A branch that has been told to
				// stop returns on ctx.Err() without reporting, which is right —
				// a shutdown is not a fault — and would race this assertion away.
				awaitContainment()
			}

			cancel()

			// Reaching here is most of the assertion: the panic ran on a
			// goroutine this test does not own, and an unguarded one would have
			// ended the process rather than failed a case. What is left is that
			// containment is not a wedge — the source still has to close its
			// output, which a recover that simply returned would get wrong,
			// because something upstream is still sending into a receive that
			// stopped.
			select {
			case <-drained:
			case <-time.After(testsupport.WaitCap(t)):
				t.Fatal("the source never closed its output after the contained panic: something " +
					"upstream is blocked on a send nobody receives, which is a wedged channel " +
					"rather than a dead one")
			}

			select {
			case <-reporter.fired:
			default:
				t.Fatal("the reporter was never called, so this run proves nothing about containment")
			}

			// The merge goroutine only reports at shutdown, so its containment
			// can only be observed here. Not crashing is necessary and not
			// sufficient: a panic races the end of the test process, so a lost
			// guard could let the binary exit before the runtime printed
			// anything.
			if !tc.feed {
				awaitContainment()
			}
		})
	}
}
