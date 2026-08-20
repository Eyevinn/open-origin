package ingest

import (
	"context"
	"net"
	"os"
	"runtime"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/Eyevinn/fluxpackr/internal/demux"
	"github.com/Eyevinn/fluxpackr/internal/timing"
	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// These tests bind a real socket on the loopback interface and send the committed
// transport-stream capture at it. That is deliberate: the point of this phase is
// that a socket works, and a test that substituted a fake reader would prove the
// demux is wired up and nothing about the transport.
//
// What stays deterministic is everything else. Time comes from a scripted clock, so
// arrival instants and the heartbeat cadence are the test's; the capture is
// committed, so the bytes are; and every test brackets itself with the
// goroutine-count check, because a branch that outlives its socket is the leak this
// topology is most likely to grow.

const (
	capturePath = "../channel/testdata/capture.ts"

	// datagramPackets is 7 × 188, the standard payload size docs/ffmpeg-references
	// pins with pkt_size=1316.
	datagramPackets = 7

	// sentDatagrams is how much of the capture each test sends: enough for several
	// access units on both tracks, small enough to fit the socket buffer even if
	// the consumer is briefly behind.
	sentDatagrams = 200

	// wantUnits is how many access units a test waits for before it judges.
	wantUnits = 40

	edge = "ingest-demux"
)

var (
	videoTrack = api.TrackID("v720")
	audioTrack = api.TrackID("a-main")
)

func TestALoopbackUDPInputProducesAccessUnitsOnEveryDeclaredTrack(t *testing.T) {
	baseline := goroutineBaseline(t)

	clock := timing.NewScriptedClock(epoch)
	address := Address{Transport: TransportUDP, Host: "127.0.0.1", Port: freePort(t)}
	reporter := &recordingReporter{}

	units, drained := runComposite(t, clock, address, reporter, func(conn net.Conn) {
		for _, datagram := range captureDatagrams(t)[:sentDatagrams] {
			if _, err := conn.Write(datagram); err != nil {
				t.Errorf("writing a datagram: %v", err)
				return
			}
		}
	})
	<-drained
	assertNoGoroutineGrowth(t, baseline)

	byTrack := map[api.TrackID]int{}
	first := map[api.TrackID]api.MediaUnit{}
	for _, unit := range units {
		byTrack[unit.TrackID]++
		if _, seen := first[unit.TrackID]; !seen {
			first[unit.TrackID] = unit
		}
	}

	for _, track := range []api.TrackID{videoTrack, audioTrack} {
		if byTrack[track] == 0 {
			t.Errorf("track %s produced no access units over a real socket", track)
			continue
		}
		if first[track].ParamSets == nil {
			t.Errorf("track %s's first access unit carries no parameter sets", track)
		}
		if !first[track].ArrivalTS.Equal(epoch) {
			t.Errorf("track %s's first unit is stamped %v, want the scripted clock's %v",
				track, first[track].ArrivalTS, epoch)
		}
	}
	if dropped := reporter.dropped(edge); dropped != 0 {
		t.Errorf("%d units were dropped on a loopback socket with nothing to drop", dropped)
	}
}

// TestALoopbackRTPInputAccountsForEveryDatagramItDidNotGet is ING-11's accounting.
// The sequence numbers are what make it possible: a datagram that never arrived is
// a hole in the sequence, so the drop is a counter rather than a guess.
func TestALoopbackRTPInputAccountsForEveryDatagramItDidNotGet(t *testing.T) {
	baseline := goroutineBaseline(t)

	clock := timing.NewScriptedClock(epoch)
	address := Address{Transport: TransportRTP, Host: "127.0.0.1", Port: freePort(t)}
	reporter := &recordingReporter{}

	// One datagram is never sent and two are swapped. The window has to recover
	// the swap without loss and declare the missing one lost exactly once.
	const (
		missing = 20
		swapped = 40
	)

	units, drained := runComposite(t, clock, address, reporter, func(conn net.Conn) {
		datagrams := captureDatagrams(t)[:sentDatagrams]
		order := make([]int, 0, len(datagrams))
		for i := range datagrams {
			if i == missing {
				continue
			}
			order = append(order, i)
		}
		for i := range order {
			if order[i] == swapped {
				order[i], order[i+1] = order[i+1], order[i]
				break
			}
		}

		for _, i := range order {
			if _, err := conn.Write(rtpDatagram(uint16(i), datagrams[i])); err != nil {
				t.Errorf("writing a datagram: %v", err)
				return
			}
		}
	})
	<-drained
	assertNoGoroutineGrowth(t, baseline)

	if len(units) == 0 {
		t.Fatal("an RTP input over loopback produced no access units")
	}
	if dropped := reporter.dropped(edge); dropped != 1 {
		t.Errorf("the edge reports %d dropped, want exactly the one datagram that was never sent", dropped)
	}
	if depth := reporter.maxDepth(edge); depth == 0 {
		t.Error("the edge never reported a queue depth, so the reorder window was never exercised")
	}
}

func TestASourceWithNoInputsCarriesNothingAndStopsCleanly(t *testing.T) {
	baseline := goroutineBaseline(t)

	clock := timing.NewScriptedClock(epoch)
	source := Composite(CompositeOptions{Channel: "empty", Clock: clock, Heartbeat: time.Second})

	ctx, cancel := context.WithCancel(t.Context())
	units, events, err := source(ctx)
	if err != nil {
		t.Fatalf("starting a source with no inputs: %v", err)
	}

	select {
	case unit := <-units:
		t.Errorf("a source with no inputs produced a unit on track %q", unit.TrackID)
	default:
	}

	cancel()
	for range units {
	}
	for range events {
	}
	assertNoGoroutineGrowth(t, baseline)
}

func TestAnUndeclaredTransportIsRefusedBeforeAnythingBinds(t *testing.T) {
	clock := timing.NewScriptedClock(epoch)
	source := Composite(CompositeOptions{
		Channel:   "bad",
		Clock:     clock,
		Heartbeat: time.Second,
		Inputs: []InputSpec{{
			Name:    "main",
			Address: Address{Transport: "srt", Host: "127.0.0.1", Port: 5000},
			Tracks:  []demux.TrackBinding{{ID: videoTrack, Kind: demux.KindVideo}},
		}},
	})

	if _, _, err := source(t.Context()); err == nil {
		t.Fatal("a source declaring an SRT transport started; the transport is a closed set")
	}
}

// runComposite starts a one-input source, waits for it to bind, runs send, and
// returns the access units it produced.
//
// It waits for the source's own SourceConnected event rather than sleeping. A test
// that sent before the bind would be a test that passed or failed on scheduling.
func runComposite(
	t *testing.T, clock timing.Scheduler, address Address, reporter Reporter, send func(net.Conn),
) ([]api.MediaUnit, <-chan struct{}) {
	t.Helper()

	source := Composite(CompositeOptions{
		Channel:       "loopback",
		Clock:         clock,
		Heartbeat:     5 * time.Second,
		RedialDelay:   time.Second,
		ReorderWindow: 8,
		Report:        reporter,
		Edge:          edge,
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
	units, events, err := source(ctx)
	if err != nil {
		cancel()
		t.Fatalf("starting the source: %v", err)
	}

	bound := false
	deadline := time.After(5 * time.Second)
	for !bound {
		select {
		case <-deadline:
			cancel()
			t.Fatal("the source never reported that it bound its input")
		case event, open := <-events:
			if !open {
				cancel()
				t.Fatal("the source's event channel closed before it bound")
			}
			bound = event.Kind == api.SourceConnected
		}
	}

	// Once the bind is seen, the events are drained in the background: a full
	// buffer must never become the reason a test is flaky.
	go func() {
		for range events {
		}
	}()

	var (
		mu        sync.Mutex
		collected []api.MediaUnit
		enough    = make(chan struct{})
		once      sync.Once
	)
	drained := make(chan struct{})
	go func() {
		defer close(drained)
		for unit := range units {
			mu.Lock()
			collected = append(collected, unit)
			if len(collected) >= wantUnits {
				once.Do(func() { close(enough) })
			}
			mu.Unlock()
		}
	}()

	conn, err := net.Dial("udp", net.JoinHostPort(address.Host, strconv.Itoa(address.Port)))
	if err != nil {
		cancel()
		t.Fatalf("dialling the input: %v", err)
	}
	send(conn)
	_ = conn.Close()

	select {
	case <-enough:
	case <-time.After(10 * time.Second):
		cancel()
		<-drained
		mu.Lock()
		defer mu.Unlock()
		t.Fatalf("%d access units arrived in ten seconds, want %d", len(collected), wantUnits)
	}

	cancel()

	mu.Lock()
	defer mu.Unlock()
	return append([]api.MediaUnit(nil), collected...), drained
}

// captureDatagrams chops the committed capture into the datagrams a muxer would
// have sent: seven transport packets each.
func captureDatagrams(t *testing.T) [][]byte {
	t.Helper()

	raw, err := os.ReadFile(capturePath)
	if err != nil {
		t.Fatalf("reading %s: %v (it is committed; see docs/ffmpeg-references.md)", capturePath, err)
	}

	size := datagramPackets * demux.PacketSize
	out := make([][]byte, 0, len(raw)/size)
	for off := 0; off+size <= len(raw); off += size {
		out = append(out, raw[off:off+size])
	}
	if len(out) < sentDatagrams {
		t.Fatalf("the capture is %d datagrams, fewer than the %d these tests send", len(out), sentDatagrams)
	}
	return out
}

// freePort asks the kernel for a port and gives it straight back.
//
// Binding zero inside the source would be the cleaner thing, but then nothing knows
// where to send: a source's whole job is to bind the address it was configured with.
func freePort(t *testing.T) int {
	t.Helper()

	conn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatalf("asking for a free port: %v", err)
	}
	port := conn.LocalAddr().(*net.UDPAddr).Port
	_ = conn.Close()
	return port
}

// recordingReporter is the hand-written double this package's SLIs are asserted
// through — no mocking framework, per the tree's convention.
type recordingReporter struct {
	mu     sync.Mutex
	drops  map[string]int
	depths map[string]int
}

func (r *recordingReporter) Dropped(edge string, n int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.drops == nil {
		r.drops = map[string]int{}
	}
	r.drops[edge] += n
}

func (r *recordingReporter) QueueDepth(edge string, depth int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.depths == nil {
		r.depths = map[string]int{}
	}
	if depth > r.depths[edge] {
		r.depths[edge] = depth
	}
}

func (r *recordingReporter) dropped(edge string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.drops[edge]
}

func (r *recordingReporter) maxDepth(edge string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.depths[edge]
}

var _ Reporter = (*recordingReporter)(nil)

// The goroutine-count check, the same shape internal/hub's is. It is copied rather
// than exported from there because internal/hub imports this package, and a helper
// that travelled the other way would be an import cycle in the test binary.
const (
	goroutineSettleWindow   = 2 * time.Second
	goroutineSettleInterval = time.Millisecond
)

func goroutineBaseline(t *testing.T) int {
	t.Helper()

	settled := runtime.NumGoroutine()
	deadline := time.Now().Add(goroutineSettleWindow)
	for time.Now().Before(deadline) {
		time.Sleep(goroutineSettleInterval)
		if current := runtime.NumGoroutine(); current <= settled {
			return current
		}
		settled = runtime.NumGoroutine()
	}
	return settled
}

func assertNoGoroutineGrowth(t *testing.T, baseline int) {
	t.Helper()

	deadline := time.Now().Add(goroutineSettleWindow)
	current := runtime.NumGoroutine()
	for current > baseline && time.Now().Before(deadline) {
		time.Sleep(goroutineSettleInterval)
		current = runtime.NumGoroutine()
	}
	if current > baseline {
		buffer := make([]byte, 1<<16)
		buffer = buffer[:runtime.Stack(buffer, true)]
		t.Errorf("%d goroutines are still running against a baseline of %d after %v;\n"+
			"a branch outliving its socket is the leak this topology grows first\n\n%s",
			current, baseline, goroutineSettleWindow, buffer)
	}
}
