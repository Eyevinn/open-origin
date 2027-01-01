package ingest

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"net"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/demux"
	"github.com/Eyevinn/open-origin/internal/demux/psi"
	"github.com/Eyevinn/open-origin/internal/testsupport"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// epoch is the scripted instant every ingest test starts its clock at.
var epoch = time.Date(2026, time.August, 14, 11, 0, 0, 0, time.UTC)

// These tests bind a real socket on the loopback interface and send the committed
// transport-stream capture at it. That is deliberate: the point is that a socket
// works, and a test that substituted a fake reader would prove the demux is wired
// up and nothing about the transport.
//
// What stays deterministic is everything else. Time comes from a scripted clock, so
// arrival instants and the heartbeat cadence are the test's; the capture is
// committed, so the bytes are; and every test brackets itself with the
// goroutine-count check, because a branch that outlives its socket is the leak this
// topology is most likely to grow.

const (
	capturePath = "../channel/testdata/capture.ts"

	// datagramPackets is 7 × 188, the standard payload size ffmpeg is
	// given as pkt_size=1316.
	datagramPackets = 7

	// sentDatagrams is how much of the capture each test sends: enough for several
	// access units on both tracks, small enough to fit the socket buffer even if
	// the consumer is briefly behind.
	sentDatagrams = 200

	// wantUnits is how many access units a test waits for before it judges.
	wantUnits = 40

	edge      = "ingest-demux"
	trunkEdge = "demux-trunk"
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

	sent := time.Now()
	units, drained := runComposite(t, clock, address, reporter, func(conn net.Conn) {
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
		// The arrival is the scripted clock less the datagram's real wait in the
		// socket's queue (dev-2290), which is no longer than the test has run.
		if at := first[track].ArrivalTS; at.After(epoch) || at.Before(epoch.Add(-residency)) {
			t.Errorf("track %s's first unit is stamped %v, want the scripted clock's %v less at most "+
				"the %v the datagrams can have waited", track, at, epoch, residency)
		}
	}
	if dropped := reporter.dropped(edge); dropped != 0 {
		t.Errorf("%d units were dropped on a loopback socket with nothing to drop", dropped)
	}
}

// A datagram larger than the read buffer is truncated by the kernel, and the
// buffer's own size is what decides whether that is detectable: a cut at a
// multiple of 188 parses as a transport stream that happens to end early, and
// the demuxer resumes mid-stream on the next datagram with nothing counted.
// The refusal has to be visible as exactly one drop (ING-12).
func TestAnOversizedDatagramIsRefusedAsOneRatherThanSilentlyTruncated(t *testing.T) {
	baseline := goroutineBaseline(t)

	clock := timing.NewScriptedClock(epoch)
	address := Address{Transport: TransportUDP, Host: "127.0.0.1", Port: freePort(t)}
	reporter := &recordingReporter{}

	units, drained := runComposite(t, clock, address, reporter, func(conn net.Conn) {
		datagrams := captureDatagrams(t)

		// Five joined datagrams: 35 packets, comfortably past the read buffer.
		oversized := bytes.Join(datagrams[:5], nil)
		if _, err := conn.Write(oversized); err != nil {
			t.Errorf("writing the oversized datagram: %v", err)
			return
		}
		for _, datagram := range datagrams[:sentDatagrams] {
			if _, err := conn.Write(datagram); err != nil {
				t.Errorf("writing a datagram: %v", err)
				return
			}
		}
	})
	<-drained
	assertNoGoroutineGrowth(t, baseline)

	if len(units) == 0 {
		t.Fatal("the well-formed datagrams after the oversized one produced nothing")
	}
	if dropped := reporter.dropped(edge); dropped != 1 {
		t.Errorf("an oversized datagram counted %d drops, want exactly 1", dropped)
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
	// Two: the datagram the window declared lost, and the one frame its
	// missing packets tore, which the demuxer dropped at the continuity break
	// (dev-2279). The swap costs nothing.
	if dropped := reporter.dropped(edge); dropped != 2 {
		t.Errorf("the edge reports %d dropped, want 2: the one datagram that was never sent and "+
			"the one frame it tore", dropped)
	}
	if depth := reporter.maxDepth(edge); depth == 0 {
		t.Error("the edge never reported a queue depth, so the reorder window was never exercised")
	}
}

// TestALoopbackRTPInputFollowsASenderThatRestarts is dev-294 over a real socket.
// A sender restart behind a bound UDP socket is not a redial, so the input's
// reader and its reorder window outlive the sender. The first sender sends a
// few datagrams; the restarted one then begins where encoders do, at a new SSRC
// and a sequence number that here lands behind the first sender's — the case
// that used to have every datagram dropped as late until the new sequence
// caught up, which on this capture is never, and the access units never came.
func TestALoopbackRTPInputFollowsASenderThatRestarts(t *testing.T) {
	baseline := goroutineBaseline(t)

	clock := timing.NewScriptedClock(epoch)
	address := Address{Transport: TransportRTP, Host: "127.0.0.1", Port: freePort(t)}
	reporter := &recordingReporter{}

	units, drained := runComposite(t, clock, address, reporter, func(conn net.Conn) {
		datagrams := captureDatagrams(t)[:sentDatagrams]
		for i, datagram := range datagrams[:5] {
			if _, err := conn.Write(rtpDatagram(40000+uint16(i), datagram)); err != nil {
				t.Errorf("writing a datagram: %v", err)
				return
			}
		}
		for i, datagram := range datagrams {
			packet := rtpDatagram(10000+uint16(i), datagram)
			packet[8], packet[9], packet[10], packet[11] = 0x12, 0x34, 0x56, 0x78
			if _, err := conn.Write(packet); err != nil {
				t.Errorf("writing a datagram: %v", err)
				return
			}
		}
	})
	<-drained
	assertNoGoroutineGrowth(t, baseline)

	if len(units) < wantUnits {
		t.Fatalf("%d access units after the sender restarted, want %d", len(units), wantUnits)
	}
	if dropped := reporter.dropped(edge); dropped != 0 {
		t.Errorf("the edge reports %d dropped across a restart that lost nothing on the wire", dropped)
	}
}

// TestALoopbackUDPInputCannotAccountForTheDatagramItDidNotGet is the negative
// half of the test above, and it exists because that asymmetry is documented to
// operators. open_origin_dropped_units_total's help text tells whoever reads
// /metrics that on a plain-UDP input this series does not see the datagram —
// ING-1 buys no sequence number, so depacketize has nothing to count by and
// returns the datagram untouched. What it does see is the frame the demuxer
// dropped at the continuity break the missing datagram left (dev-2279).
//
// So the assertion is one, over exactly the gap the RTP test counts as two: the
// same capture, the same missing datagram, a different transport. The torn
// frame is counted; the datagram is not.
func TestALoopbackUDPInputCannotAccountForTheDatagramItDidNotGet(t *testing.T) {
	baseline := goroutineBaseline(t)

	clock := timing.NewScriptedClock(epoch)
	address := Address{Transport: TransportUDP, Host: "127.0.0.1", Port: freePort(t)}
	reporter := &recordingReporter{}

	const missing = 20

	units, drained := runComposite(t, clock, address, reporter, func(conn net.Conn) {
		for i, datagram := range captureDatagrams(t)[:sentDatagrams] {
			if i == missing {
				continue
			}
			if _, err := conn.Write(datagram); err != nil {
				t.Errorf("writing a datagram: %v", err)
				return
			}
		}
	})
	<-drained
	assertNoGoroutineGrowth(t, baseline)

	if len(units) == 0 {
		t.Fatal("a UDP input over loopback produced no access units")
	}
	if dropped := reporter.dropped(edge); dropped != 1 {
		t.Errorf("the edge reports %d dropped over a plain-UDP gap, want 1: the frame the gap tore, "+
			"and not the datagram, since plain UDP carries no sequence number", dropped)
	}
	if reordered := reporter.reordered("main"); reordered != 0 {
		t.Errorf("the input reports %d recovered by reordering on a transport with nothing to "+
			"reorder by, want 0", reordered)
	}

	// Without this the zero above would also be satisfied by a gap that never
	// reached the pipeline at all — a capture too short to skip into, say.
	discontinuous := 0
	for _, unit := range units {
		if unit.Discontinuity {
			discontinuous++
		}
	}
	if discontinuous == 0 {
		t.Error("no access unit is marked discontinuous, so the skipped datagram never reached " +
			"the demuxer")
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
	case unit, open := <-units:
		// With no branches, merge returns at once and closes units, so this
		// receive can win with the zero value. Only an open channel carried a unit.
		if open {
			t.Errorf("a source with no inputs produced a unit on track %q", unit.TrackID)
		}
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
			Address: Address{Transport: "moq"},
			Tracks:  []demux.TrackBinding{{ID: videoTrack, Kind: demux.KindVideo}},
		}},
	})

	if _, _, err := source(t.Context()); err == nil {
		t.Fatal("a source declaring a transport with no reader started; the registry is a closed set")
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
		Channel:   "loopback",
		Clock:     clock,
		Heartbeat: 5 * time.Second,
		Report:    reporter,
		Edge:      edge,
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
	limit := time.Now().Add(testsupport.WaitCap(t))
	deadline := time.After(time.Until(limit))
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
	case <-time.After(time.Until(limit)):
		cancel()
		<-drained
		mu.Lock()
		defer mu.Unlock()
		t.Fatalf("%d access units arrived before the test's deadline, want %d", len(collected), wantUnits)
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
		t.Fatalf("reading %s: %v (it is committed; see test/fixtures.md)", capturePath, err)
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
	mu       sync.Mutex
	drops    map[string]int
	depths   map[string]int
	jitter   map[string]time.Duration
	active   map[string]bool
	rates    map[string]rateReading
	formats  map[api.TrackID]int
	reorders map[string]int

	// recurrences is open_origin_ingest_dts_recurrences_total per input and track
	// (dev-1096).
	recurrences map[string]map[api.TrackID]int

	// rejections and latency are the SRT caller's two dev-272 reports: rejected
	// dials per input and reason, and the last negotiated latency per input.
	rejections map[string]map[string]int
	latency    map[string]time.Duration

	// receiveBuffer is the last UDPReceiveBuffer per input (dev-2266).
	receiveBuffer map[string]int

	// fetchFailures is FetchFailed per "input object reason" (dev-1248).
	fetchFailures map[string]int

	// offsets is the last TrackOffset per track (dev-2356).
	offsets map[api.TrackID]time.Duration
	// hedges is Hedged per "input object outcome".
	hedges map[string]int

	// The service-information reports, counted rather than accumulated: what
	// serviceinfo_test.go asks is how often a repeating table is forwarded, and
	// the last one forwarded is what says with what.
	// muxDelays is every MuxDelay reported, per input, in order (MON-17).
	muxDelays map[string][]time.Duration

	// srt is each SRT input's current statistics read, nil once handed back,
	// and srtHandovers the reads handed over (MON-17); oneWay is every
	// OneWayLatency, per input and source, in order.
	srt          map[string]func() SRTStats
	srtHandovers map[string]int
	oneWay       map[string]map[string][]time.Duration

	services int
	service  struct {
		ID             uint16
		Name, Provider string
		At             time.Time
	}
}

func (r *recordingReporter) ServiceObserved(id uint16, name, provider string, at time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.services++
	r.service.ID, r.service.Name, r.service.Provider, r.service.At = id, name, provider, at
}

func (r *recordingReporter) Reordered(input string, n int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.reorders == nil {
		r.reorders = map[string]int{}
	}
	r.reorders[input] += n
}

func (r *recordingReporter) Dropped(edge string, n int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.drops == nil {
		r.drops = map[string]int{}
	}
	r.drops[edge] += n
}

func (r *recordingReporter) DroppedOn(edge string, _ api.TrackID, n int) { r.Dropped(edge, n) }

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

// active is the last open_origin_input_active reading per input, which is how the
// redundancy tests read the gauge without a registry.
func (r *recordingReporter) InputActive(input string, active bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.active == nil {
		r.active = map[string]bool{}
	}
	r.active[input] = active
}

func (r *recordingReporter) DTSRecurred(input string, track api.TrackID) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.recurrences == nil {
		r.recurrences = map[string]map[api.TrackID]int{}
	}
	if r.recurrences[input] == nil {
		r.recurrences[input] = map[api.TrackID]int{}
	}
	r.recurrences[input][track]++
}

func (r *recordingReporter) IngestJitter(input string, jitter time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.jitter == nil {
		r.jitter = map[string]time.Duration{}
	}
	r.jitter[input] = jitter
}

func (r *recordingReporter) MuxDelay(input string, delay time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.muxDelays == nil {
		r.muxDelays = map[string][]time.Duration{}
	}
	r.muxDelays[input] = append(r.muxDelays[input], delay)
}

func (r *recordingReporter) IngestRate(input string, bits, packets float64, at time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.rates == nil {
		r.rates = map[string]rateReading{}
	}
	r.rates[input] = rateReading{bits: bits, packets: packets, at: at}
}

// rateReading is one published arrival reading, kept whole: the two numbers and
// the instant belong together, and a test that asserted on a rate without the
// instant it was measured at would be asserting on half the fact.
type rateReading struct {
	bits, packets float64
	at            time.Time
}

func (r *recordingReporter) FetchFailed(input, object, reason string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.fetchFailures == nil {
		r.fetchFailures = map[string]int{}
	}
	r.fetchFailures[input+" "+object+" "+reason]++
}

func (r *recordingReporter) Hedged(input, object, outcome string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.hedges == nil {
		r.hedges = map[string]int{}
	}
	r.hedges[input+" "+object+" "+outcome]++
}

func (r *recordingReporter) DialRejected(input, reason string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.rejections == nil {
		r.rejections = map[string]map[string]int{}
	}
	if r.rejections[input] == nil {
		r.rejections[input] = map[string]int{}
	}
	r.rejections[input][reason]++
}

func (r *recordingReporter) SRTConnection(input string, read func() SRTStats) (closed func()) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.srt == nil {
		r.srt, r.srtHandovers = map[string]func() SRTStats{}, map[string]int{}
	}
	r.srt[input] = read
	r.srtHandovers[input]++
	return func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.srt[input] = nil
	}
}

func (r *recordingReporter) OneWayLatency(input, source string, latency time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.oneWay == nil {
		r.oneWay = map[string]map[string][]time.Duration{}
	}
	if r.oneWay[input] == nil {
		r.oneWay[input] = map[string][]time.Duration{}
	}
	r.oneWay[input][source] = append(r.oneWay[input][source], latency)
}

func (r *recordingReporter) SRTLatency(input string, latency time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.latency == nil {
		r.latency = map[string]time.Duration{}
	}
	r.latency[input] = latency
}

func (r *recordingReporter) UDPReceiveBuffer(input string, granted int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.receiveBuffer == nil {
		r.receiveBuffer = map[string]int{}
	}
	r.receiveBuffer[input] = granted
}

func (r *recordingReporter) TrackOffset(track api.TrackID, offset time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.offsets == nil {
		r.offsets = map[api.TrackID]time.Duration{}
	}
	r.offsets[track] = offset
}

func (r *recordingReporter) FormatChanged(track api.TrackID, n int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.formats == nil {
		r.formats = map[api.TrackID]int{}
	}
	r.formats[track] += n
}

func TestRTPJitterUsesTheRTPClockAndHandlesTimestampWrap(t *testing.T) {
	recorder := &recordingReporter{}
	r := testRTPReader(recorder, 4)
	start := epoch

	r.observeJitter(^uint32(0)-449, start)
	r.observeJitter(450, start.Add(11*time.Millisecond))

	recorder.mu.Lock()
	got := recorder.jitter["hi"]
	recorder.mu.Unlock()
	if want := time.Millisecond / 16; got < want-time.Nanosecond || got > want+time.Nanosecond {
		t.Fatalf("jitter = %s, want %s", got, want)
	}
}

// TestANewRTPSenderRestartsTheJitterEstimate: the restarted sender's RTP clock
// has nothing to do with the old one's, so the jump between them is not jitter.
// Neither the datagram held on probation nor the one that confirms the new
// sender may be read against the old sender's timestamps.
func TestANewRTPSenderRestartsTheJitterEstimate(t *testing.T) {
	recorder := &recordingReporter{}
	r := testRTPReader(recorder, 4)
	datagram := func(ssrc uint32, sequence uint16, timestamp uint32) []byte {
		packet := rtpDatagram(sequence, []byte{0x47})
		packet[4], packet[5], packet[6], packet[7] = byte(timestamp>>24), byte(timestamp>>16), byte(timestamp>>8), byte(timestamp)
		packet[8], packet[9], packet[10], packet[11] = byte(ssrc>>24), byte(ssrc>>16), byte(ssrc>>8), byte(ssrc)
		return packet
	}
	// 40 ms apart on the wall and on the RTP clock: no jitter at all.
	at := epoch
	for i := range 3 {
		r.depacketize(datagram(1, uint16(100+i), uint32(i)*3600), at)
		at = at.Add(40 * time.Millisecond)
	}
	// The restarted sender, on a clock a billion ticks away.
	for i := range 3 {
		r.depacketize(datagram(2, uint16(9000+i), 1_000_000_000+uint32(i)*3600), at)
		at = at.Add(40 * time.Millisecond)
	}
	if r.window.resyncs != 1 {
		t.Fatalf("the reader followed a new sender %d times, want once", r.window.resyncs)
	}
	recorder.mu.Lock()
	got := recorder.jitter["hi"]
	recorder.mu.Unlock()
	if got > time.Millisecond {
		t.Fatalf("jitter = %s after a sender restart on a perfectly paced feed; the jump between two "+
			"senders' clocks was read as jitter", got)
	}
}

func TestAnUnexpectedRTPPayloadTypeIsDroppedBeforeTheReorderWindow(t *testing.T) {
	recorder := &recordingReporter{}
	r := testRTPReader(recorder, 4)
	datagram := rtpDatagram(7, []byte{0x47})
	datagram[1] = 96

	if released := r.depacketize(datagram, epoch); len(released) != 0 {
		t.Fatalf("unexpected payload type released %d datagrams, want none", len(released))
	}
	if got := recorder.dropped(""); got != 1 {
		t.Fatalf("dropped packets = %d, want 1", got)
	}
	if r.window.started || r.haveTransit {
		t.Fatal("unexpected payload type changed reorder or jitter state")
	}
}

// testRTPReader is an RTP reader with no socket behind it, for the two decisions
// that happen entirely above one: the jitter estimate and the payload-type
// refusal. Both are the reader's now rather than the branch's, which is the
// whole of the seam — the window and the estimator moved with the transport that
// numbers its packets.
func testRTPReader(recorder Reporter, size int) *rtpReader {
	said := map[string]bool{}
	log := slog.New(slog.DiscardHandler)
	return &rtpReader{
		datagramSocket: &datagramSocket{report: report{to: recorder}, input: "hi"},
		window:         newWindow(size),
		log:            log,
		once: func(key, message string, args ...any) {
			if said[key] {
				return
			}
			said[key] = true
			log.Warn(message, args...)
		},
	}
}

type scriptedFormatChanges map[api.TrackID]int

func (s scriptedFormatChanges) FormatChanges(track api.TrackID) int { return s[track] }

func TestOnlyNewFormatChangesAreForwardedAtTrackScope(t *testing.T) {
	recorder := &recordingReporter{}
	b := &branch{
		input:  InputSpec{Tracks: []demux.TrackBinding{{ID: videoTrack}, {ID: audioTrack}}},
		report: report{to: recorder}, reportedFormatChanges: map[api.TrackID]int{},
	}

	b.reportFormatChanges(scriptedFormatChanges{videoTrack: 1})
	b.reportFormatChanges(scriptedFormatChanges{videoTrack: 1})
	b.reportFormatChanges(scriptedFormatChanges{videoTrack: 3, audioTrack: 1})

	recorder.mu.Lock()
	defer recorder.mu.Unlock()
	if got := recorder.formats[videoTrack]; got != 3 {
		t.Errorf("video format changes = %d, want 3 without recounting snapshots", got)
	}
	if got := recorder.formats[audioTrack]; got != 1 {
		t.Errorf("audio format changes = %d, want 1 at its own track scope", got)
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

func (r *recordingReporter) reordered(input string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.reorders[input]
}

var _ Reporter = (*recordingReporter)(nil)

// The goroutine-count check, the same shape internal/hub's is, now shared
// through internal/testsupport rather than copied: internal/hub imports this
// package, so a helper declared in either package's test files and reused by
// the other would be an import cycle in the test binary the moment it tried
// to reuse it. internal/testsupport imports nothing from this module, so it
// sits above both, and this package's own share of the concern is this
// wrapper — this package's settle window, poll interval, and failure
// sentence, declared once, beside the tests that use them.
const (
	goroutineSettleWindow   = testsupport.DefaultSettleWindow
	goroutineSettleInterval = testsupport.DefaultPollInterval

	// goroutineLeakMessage is this package's own sentence naming what a
	// goroutine still running past baseline means in this package's topology.
	goroutineLeakMessage = "a branch outliving its socket is the leak this topology grows first"
)

var goroutineOptions = testsupport.GoroutineOptions{
	SettleWindow: goroutineSettleWindow,
	PollInterval: goroutineSettleInterval,
	LeakMessage:  goroutineLeakMessage,
}

func goroutineBaseline(t *testing.T) int {
	t.Helper()
	return settledGoroutines(t)
}

// settledGoroutines is the count once it has stopped climbing, so it can still
// include a goroutine on its way out. That is enough for a leak check, which only
// asks that the count does not grow.
func settledGoroutines(t *testing.T) int {
	t.Helper()
	return testsupport.SettledGoroutineCount(t, goroutineOptions)
}

// restingGoroutines is the count once several readings in a row agree, the rule
// internal/channel uses. It is the same reading whether it is taken before a source
// starts or while one is running, which is what lets the budget test subtract one
// from the other: a goroutine of an earlier test still leaving at the first reading
// and gone at the second would make the source one cheaper than it is.
func restingGoroutines(t *testing.T) int {
	t.Helper()
	options := goroutineOptions
	options.PollInterval, options.StableSamples = 10*time.Millisecond, 3
	return testsupport.SettledGoroutineCount(t, options)
}

func assertNoGoroutineGrowth(t *testing.T, baseline int) {
	t.Helper()
	testsupport.AssertNoGoroutineGrowth(t, baseline, goroutineOptions)
}

// The ladder tests below are the N-input case, and three inputs is the smallest N
// that is genuinely N rather than "one, twice": it has two video renditions to
// align and one audio track that belongs to neither, which is the shape a
// pre-encoded ABR ladder actually arrives in (ADR-0012) and the shape
// testdata/cases/channel-inputs declares.

// ladderTracks is one declared track per input, the way a pre-encoded ladder is
// configured: each input carries one rendition, and the demux session for that
// input maps the one elementary stream of that kind it announces. The other PIDs in
// the capture are unmapped, logged once, and otherwise untouched.
func ladderTracks() []InputSpec {
	return []InputSpec{
		{Name: "hi", Tracks: []demux.TrackBinding{{ID: "v1080", Kind: demux.KindVideo}}},
		{Name: "lo", Tracks: []demux.TrackBinding{{ID: "v540", Kind: demux.KindVideo}}},
		{Name: "aud", Tracks: []demux.TrackBinding{{ID: "a-main", Kind: demux.KindAudio}}},
	}
}

// TestThreeInputsBecomeOneStreamWithNothingDroppedBelowTheMerge is NFR-3's
// asymmetry as an assertion. Above the merge a bounded window drops with gap
// accounting and a non-zero count is ordinary operation on a lossy network; below
// it there is no code path that could discard a unit, so a non-zero count on the
// trunk edge is a bug in merge and nothing else.
func TestThreeInputsBecomeOneStreamWithNothingDroppedBelowTheMerge(t *testing.T) {
	baseline := goroutineBaseline(t)

	inputs := ladderTracks()
	for i := range inputs {
		inputs[i].Address = Address{Transport: TransportUDP, Host: "127.0.0.1", Port: freePort(t)}
	}
	reporter := &recordingReporter{}
	expect := []api.TrackID{"v1080", "v540", "a-main"}

	units, drained := runLadder(t, inputs, expect, reporter, func(conns []net.Conn) {
		// Every input gets the same capture. What differs is what each one's
		// configuration claims from it, which is exactly how a ladder of separate
		// single-program streams is declared.
		for _, datagram := range captureDatagrams(t)[:sentDatagrams] {
			for _, conn := range conns {
				if _, err := conn.Write(datagram); err != nil {
					t.Errorf("writing a datagram: %v", err)
					return
				}
			}
		}
	})
	<-drained
	assertNoGoroutineGrowth(t, baseline)

	byTrack := map[api.TrackID]int{}
	for _, unit := range units {
		byTrack[unit.TrackID]++
	}
	for _, track := range expect {
		if byTrack[track] == 0 {
			t.Errorf("track %s produced no access units; three inputs did not merge into one stream", track)
		}
	}
	if got := len(byTrack); got != 3 {
		t.Errorf("the merged stream carries %d tracks, want the three declared ones: %v", got, byTrack)
	}

	if dropped := reporter.dropped(trunkEdge); dropped != 0 {
		t.Errorf("%d units were dropped below the merge; NFR-3 forbids dropping on this edge at all", dropped)
	}
	if depth := reporter.maxDepth(trunkEdge); depth == 0 {
		t.Error("the trunk edge never reported a queue depth, so nothing is watching the edge that must not drop")
	}
}

// TestOneBranchDyingLeavesTheChannelRunningOnTheRest is ADR-0012's mid-stream
// posture, and the reason the fan-in is inside the source rather than in the hub.
// A branch that cannot bind reconnects on its own; had it been a hub-visible stage,
// one dead input would have restarted the whole channel and taken the healthy
// renditions down with it — the wrong blast radius.
func TestOneBranchDyingLeavesTheChannelRunningOnTheRest(t *testing.T) {
	baseline := goroutineBaseline(t)

	inputs := ladderTracks()
	inputs[0].Address = Address{Transport: TransportUDP, Host: "127.0.0.1", Port: freePort(t)}
	inputs[1].Address = Address{Transport: TransportUDP, Host: "127.0.0.1", Port: freePort(t)}
	// A multicast group joined on an interface this host does not have. The bind
	// fails every time and for the same reason, which is what a mistyped interface
	// or a group with no route looks like — and unlike a silent socket it is a
	// failure the branch reports rather than one only the freshness SLI can see.
	inputs[2].Address = Address{
		Transport: TransportUDP, Host: "239.0.0.7", Port: freePort(t), Interface: "nope0",
	}

	reporter := &recordingReporter{}
	expect := []api.TrackID{"v1080", "v540"}
	units, drained := runLadder(t, inputs, expect, reporter, func(conns []net.Conn) {
		// Only the two healthy inputs are fed. Nothing is listening on the third
		// port, so writing to it would fail the send rather than the branch, which
		// is the opposite of what this test is about.
		for _, datagram := range captureDatagrams(t)[:sentDatagrams] {
			for _, conn := range conns[:2] {
				if _, err := conn.Write(datagram); err != nil {
					t.Errorf("writing a datagram: %v", err)
					return
				}
			}
		}
	})
	<-drained
	assertNoGoroutineGrowth(t, baseline)

	byTrack := map[api.TrackID]int{}
	for _, unit := range units {
		byTrack[unit.TrackID]++
	}
	for _, track := range expect {
		if byTrack[track] == 0 {
			t.Errorf("track %s stopped producing because a different input died", track)
		}
	}
	if byTrack["a-main"] != 0 {
		t.Errorf("the dead branch produced %d units", byTrack["a-main"])
	}
}

// TestTheGoroutineBudgetIsFourPerBranchPlusOne holds the number in this
// package's own charter comment to account. It is asserted exactly rather than as
// an upper bound: a fifth goroutine per branch added without a thought is the way
// a per-channel cost becomes a per-node problem at fifty channels, and an
// inequality would let it through.
//
// It was three per branch plus two until the branch became an
// api.IngestSource. The frozen contract says Start closes both of its channels
// when it stops, so a branch owns its event channel rather than sharing the
// source's — which buys an event relay per branch and gives back the single
// closer. The number is asserted here and argued in the package comment.
func TestTheGoroutineBudgetIsFourPerBranchPlusOne(t *testing.T) {
	inputs := ladderTracks()
	for i := range inputs {
		inputs[i].Address = Address{Transport: TransportUDP, Host: "127.0.0.1", Port: freePort(t)}
	}

	baseline := restingGoroutines(t)

	source := Composite(CompositeOptions{
		Channel: "ladder",
		Clock:   timing.NewScriptedClock(epoch),
		// A cadence longer than the test, so no heartbeat fires and the count is
		// about the topology rather than about timing.
		Heartbeat: time.Hour,
		Inputs:    inputs,
	})

	ctx, cancel := context.WithCancel(t.Context())
	units, events, err := source(ctx)
	if err != nil {
		cancel()
		t.Fatalf("starting the source: %v", err)
	}

	// The connect events are read on this goroutine, so nothing the test itself
	// starts is inside the measurement below.
	for range inputs {
		select {
		case <-events:
		case <-time.After(testsupport.WaitCap(t)):
			cancel()
			t.Fatal("the source never reported that it bound all three inputs")
		}
	}

	const perBranch, fixed = 4, 1
	want := baseline + perBranch*len(inputs) + fixed
	if got := restingGoroutines(t); got != want {
		t.Errorf("three branches cost %d goroutines against a baseline of %d, want %d "+
			"(%d per branch — producer loop, heartbeat, unit forwarder, event relay — plus %d: "+
			"the merge, which also closes both of the source's channels)",
			got, baseline, want, perBranch, fixed)
	}

	cancel()
	for range units {
	}
	for range events {
	}
	assertNoGoroutineGrowth(t, baseline)
}

// runLadder starts an N-input source, waits for every branch to have tried its
// address once, runs send against one connection per input, and returns the merged
// access units.
//
// It waits for one event per input rather than for N SourceConnected events, so a
// branch that cannot bind at all is a case this helper covers rather than a
// deadlock: a bind failure reports SourceLost, which is still that branch saying it
// has tried.
//
// It judges once wantUnits have arrived and every track in expect has delivered at
// least one, not on the count alone. Three branches feed one unbuffered trunk, and
// a Linux runner under the race detector will let two of them carry forty units
// before the third has forwarded any; a helper that cancelled on the count would
// then judge a merge that had not finished starting. expect is the tracks the test
// feeds, so a branch that is meant to stay silent is still a case this covers.
func runLadder(
	t *testing.T, inputs []InputSpec, expect []api.TrackID, reporter Reporter, send func([]net.Conn),
) ([]api.MediaUnit, <-chan struct{}) {
	t.Helper()

	source := Composite(CompositeOptions{
		Channel:   "ladder",
		Clock:     timing.NewScriptedClock(epoch),
		Heartbeat: time.Hour,
		Report:    reporter,
		Edge:      edge,
		TrunkEdge: trunkEdge,
		Inputs:    inputs,
	})

	ctx, cancel := context.WithCancel(t.Context())
	units, events, err := source(ctx)
	if err != nil {
		cancel()
		t.Fatalf("starting the source: %v", err)
	}

	tried := map[string]bool{}
	limit := time.Now().Add(testsupport.WaitCap(t))
	deadline := time.After(time.Until(limit))
	for len(tried) < len(inputs) {
		select {
		case <-deadline:
			cancel()
			t.Fatalf("only %d of %d inputs reported binding", len(tried), len(inputs))
		case event, open := <-events:
			if !open {
				cancel()
				t.Fatal("the source's event channel closed before every input had tried")
			}
			tried[event.Detail] = true
		}
	}
	go func() {
		for range events {
		}
	}()

	var (
		mu        sync.Mutex
		collected []api.MediaUnit
		seen      = map[api.TrackID]int{}
		enough    = make(chan struct{})
		once      sync.Once
	)
	represented := func() bool {
		for _, track := range expect {
			if seen[track] == 0 {
				return false
			}
		}
		return true
	}
	drained := make(chan struct{})
	go func() {
		defer close(drained)
		for unit := range units {
			mu.Lock()
			collected = append(collected, unit)
			seen[unit.TrackID]++
			if len(collected) >= wantUnits && represented() {
				once.Do(func() { close(enough) })
			}
			mu.Unlock()
		}
	}()

	conns := make([]net.Conn, 0, len(inputs))
	for _, input := range inputs {
		conn, dialErr := net.Dial("udp", net.JoinHostPort("127.0.0.1", strconv.Itoa(input.Address.Port)))
		if dialErr != nil {
			cancel()
			t.Fatalf("dialling %s: %v", input.Name, dialErr)
		}
		conns = append(conns, conn)
	}
	send(conns)
	for _, conn := range conns {
		_ = conn.Close()
	}

	select {
	case <-enough:
	case <-time.After(time.Until(limit)):
		cancel()
		<-drained
		mu.Lock()
		defer mu.Unlock()
		t.Fatalf("%d access units arrived before the test's deadline as %v, want %d with every one of %v represented",
			len(collected), seen, wantUnits, expect)
	}

	cancel()

	mu.Lock()
	defer mu.Unlock()
	return append([]api.MediaUnit(nil), collected...), drained
}

type scriptedUnsupported struct{ dropped int }

func (s *scriptedUnsupported) UnsupportedCodecs() int { return s.dropped }

// TestACodecTheDemuxCannotPackageIsCountedOnItsOwnTransport is dev-191: the
// transport-stream doors move open_origin_ingest_refusals_total for the fact the
// eRTMP and CMAF-Ingest doors already counted, under the label dev-180 settled for
// it — unsupported-codec is "a codec this build does not package", at every
// door.
//
// Three assertions in one, and the middle one is the one worth having: each
// dropped stream is counted once however often the session is polled, because
// the branch polls it after every datagram and a counter that recounted the
// snapshot would report a rate of datagrams.
func TestACodecTheDemuxCannotPackageIsCountedOnItsOwnTransport(t *testing.T) {
	for _, transport := range []string{TransportSRT, TransportUDP, TransportRTP} {
		t.Run(transport, func(t *testing.T) {
			refusals := newRecordingDoor()
			b := &branch{
				input:   InputSpec{Address: Address{Transport: transport}},
				options: CompositeOptions{Refusals: refusals},
			}

			session := &scriptedUnsupported{}
			b.reportUnsupportedCodecs(session)
			if got := refusals.count(transport, RefusedUnsupportedCodec); got != 0 {
				t.Fatalf("a session that dropped nothing counted %d refusals", got)
			}

			session.dropped = 1
			b.reportUnsupportedCodecs(session)
			b.reportUnsupportedCodecs(session)
			if got := refusals.count(transport, RefusedUnsupportedCodec); got != 1 {
				t.Errorf("one dropped stream polled twice counted %d, want 1", got)
			}

			session.dropped = 3
			b.reportUnsupportedCodecs(session)
			if got := refusals.count(transport, RefusedUnsupportedCodec); got != 3 {
				t.Errorf("three dropped streams counted %d, want one each", got)
			}

			// And nothing was spent on the other door's label, which is what
			// makes the reason answerable across transports rather than a word
			// each door uses its own way (dev-180).
			if got := refusals.count(transport, RefusedInitUnpackageable); got != 0 {
				t.Errorf("a dropped codec counted %d init-unpackageable refusals, want 0", got)
			}
		})
	}
}

// TestABranchWithNoRefusalCounterStillDropsTheTrack is the nil arm: a composite
// built without the node's Health — every test in this package that only cares
// about media — must neither panic nor recount the streams it did not report
// once a counter appears.
func TestABranchWithNoRefusalCounterStillDropsTheTrack(t *testing.T) {
	b := &branch{input: InputSpec{Address: Address{Transport: TransportUDP}}}
	session := &scriptedUnsupported{dropped: 2}
	b.reportUnsupportedCodecs(session)

	refusals := newRecordingDoor()
	b.options.Refusals = refusals
	b.reportUnsupportedCodecs(session)
	if got := refusals.count(TransportUDP, RefusedUnsupportedCodec); got != 0 {
		t.Errorf("a counter attached after the drop counted %d, want the backlog left alone", got)
	}
}

// The two PSI sections an unpackaged codec needs to exist at all: a PAT naming
// one program and a PMT announcing one elementary stream this build has no
// parser for. They are built here rather than committed as a capture, for
// internal/demux/craft_test.go's reason — a blob nobody can regenerate is the
// unreproducible fixture — and built here rather than imported from that file
// because Go test helpers do not cross a package boundary. It is the section
// checksum that makes this more than two byte slices, and psi.CRC32 is exported
// so the two builders cannot disagree about it.
func tsSection(tableID byte, body []byte) []byte {
	out := append([]byte{tableID, 0xB0 | byte(len(body)>>8), byte(len(body))}, body...)
	crc := psi.CRC32(out[:len(out)-4])
	copy(out[len(out)-4:], []byte{byte(crc >> 24), byte(crc >> 16), byte(crc >> 8), byte(crc)})
	return out
}

func tsPSIPacket(pid int, section []byte) []byte {
	pkt := make([]byte, demux.PacketSize)
	pkt[0] = 0x47
	pkt[1] = 0x40 | byte(pid>>8) // payload_unit_start_indicator
	pkt[2] = byte(pid)
	pkt[3] = 0x10 // payload only, continuity counter 0
	pkt[4] = 0x00 // the pointer field: this section starts here
	copy(pkt[5:], section)
	for i := 5 + len(section); i < demux.PacketSize; i++ {
		pkt[i] = 0xFF
	}
	return pkt
}

// mpeg2VideoDatagram is one datagram carrying a PAT and a PMT that announces
// MPEG-2 video — named in the stream-type table, unpackaged for good.
func mpeg2VideoDatagram() []byte {
	const pmtPID, videoPID = 0x1000, 0x100

	pmtHi, pmtLo := byte(pmtPID>>8), byte(pmtPID&0xFF)
	vidHi, vidLo := byte(videoPID>>8), byte(videoPID&0xFF)

	pat := tsSection(0x00, []byte{
		0x00, 0x01, // transport_stream_id
		0xC1, 0x00, 0x00, // version 0, current, section 0 of 0
		0x00, 0x01, // program_number 1
		0xE0 | pmtHi, pmtLo,
		0x00, 0x00, 0x00, 0x00, // CRC_32
	})
	pmt := tsSection(0x02, []byte{
		0x00, 0x01, // program_number 1
		0xC1, 0x00, 0x00, // version 0, current, section 0 of 0
		0xE0 | vidHi, vidLo, // PCR_PID
		0xF0, 0x00, // program_info_length 0
		0x02, 0xE0 | vidHi, vidLo, 0xF0, 0x00, // MPEG-2 video
		0x00, 0x00, 0x00, 0x00, // CRC_32
	})
	return append(tsPSIPacket(0, pat), tsPSIPacket(pmtPID, pmt)...)
}

// TestADatagramCarryingAnUnpackagedCodecMovesTheDoorsCounter is dev-191 end to
// end: one datagram in at the branch, one refusal out on the transport it
// arrived on, with a real demux session in between.
//
// It is the test that holds the wire. The unit test above drives
// reportUnsupportedCodecs directly, so it says nothing about whether the branch
// still calls it after a datagram — which is the half of dev-191 that was missing
// in the first place: the demux knew, and nothing asked it.
func TestADatagramCarryingAnUnpackagedCodecMovesTheDoorsCounter(t *testing.T) {
	refusals := newRecordingDoor()
	b := &branch{
		input: InputSpec{
			Name:    "main",
			Address: Address{Transport: TransportUDP},
			Tracks:  []demux.TrackBinding{{ID: videoTrack, Kind: demux.KindVideo}},
		},
		options:               CompositeOptions{Refusals: refusals},
		log:                   slog.New(slog.DiscardHandler),
		said:                  map[string]bool{},
		reportedFormatChanges: map[api.TrackID]int{},
	}

	session, err := demux.New(demux.Options{
		Input:  "main",
		Tracks: b.input.Tracks,
	})
	if err != nil {
		t.Fatalf("building the session: %v", err)
	}

	// Twice, as a real multiplex repeats its program information: the stream is
	// dropped once and counted once.
	var units []api.MediaUnit
	datagram := mpeg2VideoDatagram()
	b.demuxDatagram(session, datagram, time.Unix(0, 0).UTC(), &units)
	b.demuxDatagram(session, datagram, time.Unix(0, 0).UTC(), &units)

	if got := refusals.count(TransportUDP, RefusedUnsupportedCodec); got != 1 {
		t.Errorf("the branch counted %d %s refusals on %s, want 1 — the demux dropped the "+
			"stream either way, and dev-191 is whether anything asked it",
			got, RefusedUnsupportedCodec, TransportUDP)
	}
	if len(units) != 0 {
		t.Errorf("an unpackaged codec produced %d access units, want none", len(units))
	}
}

// TestALegRestatesItsParameterSetsEveryTimeItRegainsTheChannel is dev-605. A demuxer
// announces a track's parameter sets once per session, so a leg that stalls with
// its socket up and resumes on the same session never announces them again. The
// channel heard the other leg's sets in between, and the returning leg's media
// would go on being described by them. Each time a leg regains the channel, its
// first forwarded unit per track restates the sets it last announced — the
// active's on the second return exactly as on the first, and the standby's on
// the second failover exactly as on the first.
//
// At a zero hysteresis too (dev-651), which checkFiller admits: the active is then
// believed back on its first unit after the stall, so none of its units is ever
// discarded, and it is the switch away from it that owes its sets.
func TestALegRestatesItsParameterSetsEveryTimeItRegainsTheChannel(t *testing.T) {
	for _, hysteresis := range []time.Duration{switchWindow, 0} {
		t.Run(fmt.Sprint("hysteresis=", hysteresis), func(t *testing.T) {
			g := newColdGroup(t, SwitchBackPreferred)
			g.arbiter.thresholds.Hysteresis = hysteresis
			g.deliver("main")
			g.deliver("backup")

			// Both halves of the merge, driven directly, each announcing its own sets
			// once, on its first unit.
			cont := newContinuity(g.arbiter.window())
			main := startForwarding(t, g, cont, "main",
				&api.ParamSets{Codec: api.CodecAVC, Records: [][]byte{{0x67, 0x64}, {0x68, 0xeb}}})
			backup := startForwarding(t, g, cont, "backup",
				&api.ParamSets{Codec: api.CodecAVC, Records: [][]byte{{0x67, 0x4d}, {0x68, 0xee}}})

			step := func(mainDelivers bool) {
				g.clock.Advance(switchInterval)
				backup.send()
				g.arbiter.observed("", api.SourceEvent{Kind: api.SourceHeartbeat, At: g.clock.Now()})
				if mainDelivers {
					main.send()
				}
			}
			steps := func(d time.Duration, mainDelivers bool) {
				for elapsed := time.Duration(0); elapsed < d; elapsed += switchInterval {
					step(mainDelivers)
				}
			}

			// The active carries the channel, then stalls with its socket up, resumes
			// on the same session, and is returned to — twice. The standby announces
			// its sets while discarded and takes the channel at each stall.
			steps(2*time.Second, true)
			var failovers, returns []int64
			for range 2 {
				failovers = append(failovers, backup.sent)
				steps(switchTimeout+2*switchInterval, false)
				if got := g.live(); got != "backup" {
					t.Fatalf("live leg is %s after the active's stall, want backup", got)
				}
				returns = append(returns, main.sent)
				steps(switchWindow+4*switchInterval, true)
				if got := g.live(); got != "main" {
					t.Fatalf("live leg is %s a window past the active's resumption, want main", got)
				}
			}
			// One more unit each, whose send returning means the last has been decided.
			steps(switchInterval, true)

			main.assertRestated(t, "return", returns)
			backup.assertRestated(t, "failover", failovers)
		})
	}
}

// forwarding is one leg's forwardLeg driven by hand: the units it is sent and
// the ones it forwarded.
type forwarding struct {
	g     *group
	units chan api.MediaUnit
	out   chan api.MediaUnit
	done  chan struct{}
	sets  *api.ParamSets
	sent  int64
	// clock is where the leg's DTS start: an encoder per leg, so no DTS of one
	// is the other's (continuity).
	clock int64
}

// startForwarding starts a leg over cont, which the legs of one pair share, as
// merge has them do.
func startForwarding(t *testing.T, g *group, cont *continuity, name string, sets *api.ParamSets) *forwarding {
	t.Helper()
	f := &forwarding{
		g: g, units: make(chan api.MediaUnit), out: make(chan api.MediaUnit, 256),
		done: make(chan struct{}), sets: sets,
	}
	if name == "backup" {
		f.clock = 1 << 40
	}
	go func() {
		defer close(f.done)
		forwardLeg(t.Context(), leg{units: f.units, name: name, log: slog.New(slog.DiscardHandler)}, f.out,
			report{to: g.reporter}, "", new(atomic.Int64), g.arbiter, cont)
	}()
	return f
}

// send offers one video unit, carrying the leg's sets if it is the first.
func (f *forwarding) send() {
	unit := api.MediaUnit{TrackID: "v720", DTS: f.clock + f.sent, PTS: f.sent, ArrivalTS: f.g.clock.Now()}
	if f.sent == 0 {
		unit.ParamSets = f.sets
	}
	f.sent++
	f.units <- unit
	// A second track's unit at the same instant, whose send returning means
	// the video unit has been decided before the clock moves again:
	// forwardLeg takes one unit at a time.
	f.units <- api.MediaUnit{TrackID: "a128", DTS: unit.DTS, ArrivalTS: unit.ArrivalTS}
}

// assertRestated closes the leg and checks that its first video unit
// forwarded from each of the given points carries its sets, and the one
// after it does not.
func (f *forwarding) assertRestated(t *testing.T, what string, from []int64) {
	t.Helper()
	close(f.units)
	<-f.done
	close(f.out)

	var forwarded []api.MediaUnit
	for unit := range f.out {
		if unit.TrackID == "v720" {
			forwarded = append(forwarded, unit)
		}
	}
	for i, at := range from {
		first := -1
		for j, unit := range forwarded {
			if unit.PTS >= at {
				first = j
				break
			}
		}
		if first < 0 {
			t.Fatalf("%s %d: nothing forwarded after it", what, i+1)
		}
		if forwarded[first].ParamSets != f.sets {
			t.Errorf("%s %d: the leg's first forwarded unit (PTS %d) does not restate its parameter sets",
				what, i+1, forwarded[first].PTS)
		}
		if next := first + 1; next < len(forwarded) && forwarded[next].ParamSets != nil {
			t.Errorf("%s %d: the restated sets rode on more than one unit", what, i+1)
		}
	}
}

// sendIDR is send with the video unit a random-access one.
func (f *forwarding) sendIDR() {
	unit := api.MediaUnit{
		TrackID: "v720", DTS: f.clock + f.sent, PTS: f.sent, ArrivalTS: f.g.clock.Now(), RandomAccess: true,
	}
	f.sent++
	f.units <- unit
	f.units <- api.MediaUnit{TrackID: "a128", DTS: unit.DTS, ArrivalTS: unit.ArrivalTS}
}

// drain closes the leg and returns the video units it forwarded.
func (f *forwarding) drain() []api.MediaUnit {
	close(f.units)
	<-f.done
	close(f.out)
	var forwarded []api.MediaUnit
	for unit := range f.out {
		if unit.TrackID == "v720" {
			forwarded = append(forwarded, unit)
		}
	}
	return forwarded
}

// TestASwitchBackOpensOnTheReturningLegsIDRCarryingItsSets is dev-825 through
// forwardLeg: once the active is believed back, none of its P-frames is
// forwarded; its IDR is, carrying the sets the channel has to hear again
// (dev-605), and is the first unit the channel hears from it; and no unit the
// standby delivers from that instant on is forwarded.
func TestASwitchBackOpensOnTheReturningLegsIDRCarryingItsSets(t *testing.T) {
	g := newColdGroup(t, SwitchBackPreferred, pair("v720", "a128")...)
	g.deliver("main")
	g.deliver("backup")
	mainSets := &api.ParamSets{Codec: api.CodecAVC, Records: [][]byte{{0x67, 0x64}, {0x68, 0xeb}}}
	cont := newContinuity(g.arbiter.window())
	main := startForwarding(t, g, cont, "main", mainSets)
	backup := startForwarding(t, g, cont, "backup",
		&api.ParamSets{Codec: api.CodecAVC, Records: [][]byte{{0x67, 0x4d}, {0x68, 0xee}}})
	main.send()
	backup.send()

	g.arbiter.observed("main", api.SourceEvent{Kind: api.SourceLost, At: g.clock.Now()})
	away := main.sent
	for elapsed := time.Duration(0); elapsed < switchWindow+2*switchInterval; elapsed += switchInterval {
		g.clock.Advance(switchInterval)
		backup.send()
		g.arbiter.observed("", api.SourceEvent{Kind: api.SourceHeartbeat, At: g.clock.Now()})
		main.send()
	}
	if got := g.live(); got != "backup" || !g.returning() {
		t.Fatalf("live leg is %s, pending switch-back %v: want the standby kept until the active's IDR",
			got, g.returning())
	}

	g.clock.Advance(switchInterval)
	idr := main.sent
	main.sendIDR()
	switched := backup.sent
	backup.send()
	g.clock.Advance(switchInterval)
	main.send()
	backup.send()

	var back []api.MediaUnit
	for _, unit := range main.drain() {
		if unit.PTS >= away {
			back = append(back, unit)
		}
	}
	if len(back) == 0 || back[0].PTS != idr || !back[0].RandomAccess {
		t.Fatalf("the active's first unit forwarded after the failover is %+v, want its IDR at PTS %d", back, idr)
	}
	if back[0].ParamSets != mainSets {
		t.Error("the IDR the switch-back was made on does not carry the active's parameter sets")
	}
	for _, unit := range backup.drain() {
		if unit.PTS >= switched {
			t.Errorf("the standby's unit at PTS %d, delivered at or after the switch-back, was forwarded", unit.PTS)
		}
	}
}
