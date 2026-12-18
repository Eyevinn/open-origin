package ingest

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/demux"
	"github.com/Eyevinn/open-origin/internal/testsupport"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/datarhei/gosrt"
)

// The three bounds, refusing on each of the three doors, and admitting inside
// themselves (ING-12, NFR-6, m3-contribution AD-9).
//
// This is TestTheDoorsThreeBoundsEachRefuseAndAreCounted carried from one door
// to three. That test wired #155's limiter to the SRT door for the first time
// and drove each bound over the wire; these drive the same three bounds at each
// door's own admission call, which is the only level at which the three doors
// have anything in common — one is a UDP handshake, one a TCP accept and one an
// HTTP request.
//
// Eighteen cases and not nine, because a limiter that refused everything would
// satisfy every over-limit assertion in this file. The inside-limit half is what
// makes the refusals mean something: at the bound, the source is admitted and no
// counter moves at all.
//
// Every case is on a scripted clock. The attempt bound is expressed over a
// minute and the byte bound over a second, and a test that waited for either
// would be a test nobody can run in `make check` — so the window is crossed by
// advancing the clock (NFR-5). ScriptedClock.Advance and not
// AdvanceBetweenTicks: the latter needs a registered ticker and moves halfway to
// the next one, which is the tool for landing a poll off its own grid (#64) and
// not for crossing a window a minute wide.

// limitCase is one (door, bound) cell of the matrix.
type limitCase struct {
	// transport is the door's label value, which is also the closed transport
	// label the refusal is counted under.
	transport string

	// bound is the refusal reason this bound produces, which is the limiter's
	// own constant.
	bound string

	// drive runs one source against this bound. At over=false it goes exactly
	// to the bound and stops; at over=true it goes one past. It reports what
	// the door answered the last attempt with — nil for an admission — and the
	// counter it should have moved.
	//
	// The counter is an interface because the three doors' rigs own different
	// recorders — this file's recordingDoor for the two it builds itself, and
	// #157's ertmpRefusalCounter for the RTMP rig, which is the rig that knows
	// how to route a publish. Adapting is cheaper than a fourth rig, and
	// reusing theirs is what keeps the RTMP byte cell a reading of the door
	// rather than of a door this file assembled.
	drive func(t *testing.T, over bool) (counted refusalCount, last error)
}

// refusalCount is the one thing the matrix asks of a door's recorder: how many
// times this door counted this reason.
type refusalCount interface {
	count(door, reason string) int
}

// ertmpCounts adapts #157's rig recorder, which keeps "door/reason" strings in
// arrival order rather than a tally.
type ertmpCounts struct{ from *ertmpRefusalCounter }

func (c ertmpCounts) count(door, reason string) int {
	times := 0
	for _, each := range c.from.counted() {
		if each == door+"/"+reason {
			times++
		}
	}
	return times
}

var (
	_ refusalCount = (*recordingDoor)(nil)
	_ refusalCount = ertmpCounts{}
)

// nineBounds is the matrix. It is a function rather than a package-level slice
// because every cell builds a door, and a door binds a socket.
func nineBounds() []limitCase {
	return []limitCase{
		{TransportSRT, RefusedConnections, driveSRTConnections},
		{TransportSRT, RefusedAttempts, driveSRTAttempts},
		{TransportSRT, RefusedBytes, driveSRTBytes},
		{TransportERTMP, RefusedConnections, driveERTMPConnections},
		{TransportERTMP, RefusedAttempts, driveERTMPAttempts},
		{TransportERTMP, RefusedBytes, driveERTMPBytes},
		{TransportCMAFIngest, RefusedConnections, driveCMAFConnections},
		{TransportCMAFIngest, RefusedAttempts, driveCMAFAttempts},
		{TransportCMAFIngest, RefusedBytes, driveCMAFBytes},
	}
}

// TestEveryDoorRefusesEveryBoundItIsGivenAndNamesWhichOne is the nine
// over-limit cases.
func TestEveryDoorRefusesEveryBoundItIsGivenAndNamesWhichOne(t *testing.T) {
	for _, each := range nineBounds() {
		t.Run(each.transport+"/"+each.bound, func(t *testing.T) {
			counted, last := each.drive(t, true)
			if counted == nil {
				// The cell reported a gap rather than a reading; drive said
				// why through t.Skip or t.Error.
				return
			}

			// One: the source is refused.
			if last == nil {
				t.Fatalf("the %s door admitted a source past its %s bound", each.transport, each.bound)
			}
			// Two and three: the refusal names which bound it hit, and the
			// counter moved — which are one assertion, because the counter is
			// the only place the name lives.
			//
			// A refused peer is told a status and never a reason: SRT answers
			// REJECT, RTMP closes the connection before a handshake, and the
			// HTTP door answers 429 with an empty body, because a detail here
			// would be a fact about the document reaching an unauthenticated
			// peer (OPS-5). So "the refusal's reason names which limit it hit"
			// is a claim about open_origin_ingest_refusals_total{transport,reason}
			// and not about anything on the wire. The limiter's own error does
			// name the bound, and that is asserted where it is reachable:
			// TestAnOverLimitSourcesBytesNeverReachTheDemuxOrTheProducer below
			// and TestTheLimitersReasonIsReadBackFromItsError next door.
			if got := counted.count(each.transport, each.bound); got < 1 {
				t.Errorf("open_origin_ingest_refusals_total{transport=%q,reason=%q} = %d, want at least 1",
					each.transport, each.bound, got)
			}
			for _, other := range []string{RefusedConnections, RefusedAttempts, RefusedBytes} {
				if other == each.bound {
					continue
				}
				if got := counted.count(each.transport, other); got != 0 {
					t.Errorf("the %s refusal also counted %d under %s", each.bound, got, other)
				}
			}
		})
	}
}

// TestASourceInsideEveryBoundIsAdmittedWithNoCounterMoving is the nine that
// keep the nine above honest.
func TestASourceInsideEveryBoundIsAdmittedWithNoCounterMoving(t *testing.T) {
	for _, each := range nineBounds() {
		t.Run(each.transport+"/"+each.bound, func(t *testing.T) {
			counted, last := each.drive(t, false)
			if counted == nil {
				return
			}
			if last != nil {
				t.Fatalf("a source inside the %s door's %s bound was refused: %v",
					each.transport, each.bound, last)
			}
			for _, reason := range []string{RefusedConnections, RefusedAttempts, RefusedBytes} {
				if got := counted.count(each.transport, reason); got != 0 {
					t.Errorf("a source inside every bound moved %s by %d", reason, got)
				}
			}
		})
	}
}

// TestTheRefusalCountersTransportLabelIsClosedAndCarriesNoIdentity is MON-12.
//
// Ten thousand malformed streamids is ten thousand distinct strings, and a
// counter labelled with any of them is the cardinality leak the requirement is
// about. Two things keep it bounded and both are asserted here: the transport
// label is one of a fixed list of door names, and the reason is one of the
// package's own Refused* constants rather than anything off the wire.
func TestTheRefusalCountersTransportLabelIsClosedAndCarriesNoIdentity(t *testing.T) {
	t.Parallel()

	// The doors that have a limiter, and therefore the only transports that
	// can report one of its three reasons. udp and rtp are inputs a node dials
	// or joins rather than doors a source connects to, so they admit nobody
	// and appear in no refusal — asserted rather than assumed, because the
	// task file's own premise listed them.
	doors := []string{TransportSRT, TransportERTMP, TransportCMAFIngest}
	for _, transport := range []string{TransportUDP, TransportRTP} {
		if slices.Contains(doors, transport) {
			t.Errorf("%s is listed as a door and it is an input", transport)
		}
	}

	counted := newRecordingDoor()
	clock := timing.NewScriptedClock(srtEpoch)
	for _, door := range doors {
		limiter, err := NewLimiter(door, Limits{Connections: 1, AttemptsPerMinute: 1}, clock, counted)
		if err != nil {
			t.Fatal(err)
		}
		// One admission, then one refusal per bound, from a source named by
		// its host. Ten different hostile identities produce the same one
		// label pair, which is the property.
		held, err := limiter.Admit("10.0.0.4")
		if err != nil {
			t.Fatal(err)
		}
		// Ten distinct hostile identities against a bound of one connection.
		// Ten refusals, and they must land in one series.
		for identity := range 10 {
			if _, err := limiter.Admit(fmt.Sprintf("10.0.0.%d", identity+5)); err == nil {
				t.Fatalf("the %s door admitted past a bound of one connection", door)
			}
		}
		held.Close()
		// And ten more against the attempt bound, each admitted once and
		// released so the connection bound is not what refuses them, then
		// refused on its second try inside the same minute.
		for identity := range 10 {
			source := fmt.Sprintf("10.0.1.%d", identity)
			admitted, err := limiter.Admit(source)
			if err != nil {
				t.Fatalf("the %s door refused %s inside its bounds: %v", door, source, err)
			}
			admitted.Close()
			if _, err := limiter.Admit(source); err == nil {
				t.Fatalf("the %s door admitted %s past a bound of one attempt a minute", door, source)
			}
		}
	}

	counted.mu.Lock()
	defer counted.mu.Unlock()
	if len(counted.refusals) == 0 {
		t.Fatal("this gate counted nothing")
	}
	reasons := []string{RefusedConnections, RefusedAttempts, RefusedBytes}
	for series, times := range counted.refusals {
		transport, reason, split := strings.Cut(series, "/")
		if !split {
			t.Fatalf("%q is not a transport and a reason", series)
		}
		if !slices.Contains(doors, transport) {
			t.Errorf("the transport label took the value %q, which is not one of %v", transport, doors)
		}
		if !slices.Contains(reasons, reason) {
			t.Errorf("the reason label took the value %q, which is not one of %v", reason, reasons)
		}
		// The identity is what a hostile source controls, so no part of a
		// series may hold one.
		for _, identity := range []string{"10.0.0.", "10.0.1.", ":", "streamid", "Bearer"} {
			if strings.Contains(reason, identity) {
				t.Errorf("the reason %q carries something off the wire", reason)
			}
		}
		if times <= 0 {
			t.Errorf("%s was counted %d times", series, times)
		}
	}
	// Thirty refusals across three doors and two bounds, and exactly six
	// series: the cardinality is the code's and not the wire's.
	if got := len(counted.refusals); got != 6 {
		t.Errorf("the refusals landed in %d series, want 6 (three doors × two bounds); %v",
			got, counted.refusals)
	}
}

// TestAnOverLimitSourcesBytesNeverReachTheDemuxOrTheProducer is "enforced, not
// metered" as a property.
//
// It is the whole of what separates #155's limiter from rateMeter
// (`rate.go:5-10`), which accumulates arrivals and publishes a number for
// MON-3: a meter's refusal is a count taken after the work was done, and a
// limiter's is a decision taken before it. So the assertion is not that a
// counter moved — every case above asserts that — but that the payload the
// bound refused was never handed on: no packet into the demux session, no
// access unit out of the producer.
func TestAnOverLimitSourcesBytesNeverReachTheDemuxOrTheProducer(t *testing.T) {
	t.Parallel()

	clock := timing.NewScriptedClock(srtEpoch)
	counted := newRecordingDoor()
	limiter, err := NewLimiter(TransportSRT, Limits{BytesPerSecond: datagramSize}, clock, counted)
	if err != nil {
		t.Fatal(err)
	}
	held, err := limiter.Admit("10.0.0.4")
	if err != nil {
		t.Fatal(err)
	}

	// Two payloads on the wire and a bucket that holds one. The reader takes
	// both off the socket — it has to, the refusal is measured *before the
	// demux* and after the read — and only the first may leave it.
	payload := make([]byte, datagramSize)
	for off := 0; off < len(payload); off += 188 {
		payload[off] = 0x47
	}
	conn := &droppingConn{payloads: [][]byte{payload, payload}}
	reader := &srtReader{
		conn:     conn,
		peer:     "10.0.0.4:9000",
		buffer:   make([]byte, srt.MAX_PAYLOAD_SIZE),
		clock:    clock,
		input:    "hi",
		edge:     "ingest-demux",
		admitted: held,
	}

	delivered := 0
	first, _, err := reader.ReadDatagram(context.Background())
	if err != nil {
		t.Fatalf("the payload that fills a full bucket was refused: %v", err)
	}
	delivered += len(first)

	second, _, err := reader.ReadDatagram(context.Background())
	if !errors.Is(err, ErrDoorLimit) {
		t.Fatalf("the payload past the bound = %v, want ErrDoorLimit", err)
	}
	// The refused read delivers nothing. A meter would have returned the
	// packets and incremented a number.
	if len(second) != 0 {
		t.Errorf("the refused read handed %d packets on towards the demux, want 0", len(second))
	}
	if got := counted.count(TransportSRT, RefusedBytes); got != 1 {
		t.Errorf("the byte refusal was counted %d times, want 1", got)
	}
	if delivered == 0 {
		t.Fatal("this test delivered nothing at all, so it is not comparing anything")
	}
}

// The SRT door: a UDP socket whose handshake carries the streamid.

func driveSRTConnections(t *testing.T, over bool) (refusalCount, error) {
	rig := newSRTRig(t, func(o *SRTDoorOptions) { o.Limits = Limits{Connections: 1} })
	rig.register(t, "ladder/hi")
	rig.register(t, "ladder/mid")

	first, err := rig.dial("ladder/hi", "")
	if err != nil {
		return rig.report, fmt.Errorf("the connection at the bound was refused: %w", err)
	}
	t.Cleanup(func() { _ = first.Close() })
	if !over {
		return rig.report, nil
	}

	second, err := rig.dial("ladder/mid", "")
	if err == nil {
		_ = second.Close()
		return rig.report, nil
	}
	waitForRefusal(t, rig.report, RefusedConnections)
	return rig.report, err
}

func driveSRTAttempts(t *testing.T, over bool) (refusalCount, error) {
	rig := newSRTRig(t, func(o *SRTDoorOptions) { o.Limits = Limits{AttemptsPerMinute: 1} })
	rig.register(t, "ladder/hi")

	first, err := rig.dial("ladder/hi", "")
	if err != nil {
		return rig.report, fmt.Errorf("the attempt at the bound was refused: %w", err)
	}
	_ = first.Close()
	if !over {
		// One attempt against a bound of one is inside it. The window has not
		// moved and neither has the clock, which is the point: the bound is a
		// count inside a window, not a delay.
		return rig.report, nil
	}

	// The second attempt inside the same minute. The scripted clock has not
	// advanced, so the first attempt is still in the window.
	second, err := rig.dial("ladder/hi", "")
	if err == nil {
		_ = second.Close()
		return rig.report, nil
	}
	waitForRefusal(t, rig.report, RefusedAttempts)
	return rig.report, err
}

func driveSRTBytes(t *testing.T, over bool) (refusalCount, error) {
	// The byte bound is per connection and measured before the demux, so it is
	// driven through the reader against the scripted clock rather than over the
	// wire: what it refuses is a payload this process has already taken off the
	// socket, and a wire test would be measuring loopback throughput.
	clock := timing.NewScriptedClock(srtEpoch)
	counted := newRecordingDoor()
	limiter, err := NewLimiter(TransportSRT, Limits{BytesPerSecond: datagramSize}, clock, counted)
	if err != nil {
		t.Fatal(err)
	}
	held, err := limiter.Admit("10.0.0.4")
	if err != nil {
		t.Fatal(err)
	}

	payload := make([]byte, datagramSize)
	for off := 0; off < len(payload); off += 188 {
		payload[off] = 0x47
	}
	reader := &srtReader{
		conn:     &droppingConn{payloads: [][]byte{payload, payload}},
		peer:     "10.0.0.4:9000",
		buffer:   make([]byte, srt.MAX_PAYLOAD_SIZE),
		clock:    clock,
		input:    "hi",
		edge:     "ingest-demux",
		admitted: held,
	}
	if _, _, err := reader.ReadDatagram(context.Background()); err != nil {
		return counted, fmt.Errorf("the payload that fills a full bucket was refused: %w", err)
	}
	if !over {
		// Inside the bound is the same connection a second later: the bucket
		// has refilled, so the second payload is admitted. Advancing the clock
		// rather than sleeping is the whole reason the limiter takes one
		// (NFR-5). Advance and not AdvanceBetweenTicks: that method needs a
		// registered ticker and moves halfway to the next tick, which is the
		// tool for landing off a poll grid and cannot cross a window a whole
		// second wide.
		clock.Advance(time.Second)
		if _, _, err := reader.ReadDatagram(context.Background()); err != nil {
			return counted, fmt.Errorf("a payload a whole second later was refused: %w", err)
		}
		return counted, nil
	}
	_, _, err = reader.ReadDatagram(context.Background())
	return counted, err
}

// The Enhanced RTMP door: a TCP accept loop and a handshake.

// ertmpLimitedDoor binds a door with one bound set and nothing else, and
// returns its address and its counter.
func ertmpLimitedDoor(t *testing.T, limits Limits) (net.Addr, *recordingDoor) {
	t.Helper()

	counted := newRecordingDoor()
	accept, err := NewERTMPDoor(ERTMPDoorOptions{
		Keys: func() []ERTMPKey {
			return []ERTMPKey{{Channel: "one", Input: "main", App: "live", Key: []byte("the-key"),
				Digest: CredentialDigest([]byte("the-key"))}}
		},
		Limits: limits,
		Clock:  timing.NewScriptedClock(epoch),
		Report: counted,
		Logger: slog.New(slog.DiscardHandler),
		Routes: newERTMPRouter(),
	})
	if err != nil {
		t.Fatalf("building the rtmp door: %v", err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("binding a loopback rtmp door: %v", err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	go func() { _ = accept(listener) }()
	return listener.Addr(), counted
}

// dialAndWaitForRefusal opens a TCP connection to an RTMP door and reports
// whether the door refused it by the given reason.
//
// A refusal on this door is the peer's connection being closed before a
// handshake, which a client sees as EOF on its first read rather than as a
// failed Dial — TCP has already completed by the time the limiter is asked. So
// the observation is the counter plus the closed connection, which is how
// TestTheDoorsConnectionBoundRefusesAndIsCountedByTheLimiter reads it too.
func dialAndWaitForRefusal(t *testing.T, addr net.Addr, counted *recordingDoor, reason string) error {
	t.Helper()

	deadline := time.Now().Add(testsupport.WaitCap(t))
	for time.Now().Before(deadline) {
		conn, err := net.Dial("tcp", addr.String())
		if err == nil {
			t.Cleanup(func() { _ = conn.Close() })
		}
		if counted.count(TransportERTMP, reason) > 0 {
			return fmt.Errorf("the rtmp door refused a connection under %s", reason)
		}
		time.Sleep(10 * time.Millisecond)
	}
	return nil
}

func driveERTMPConnections(t *testing.T, over bool) (refusalCount, error) {
	addr, counted := ertmpLimitedDoor(t, Limits{Connections: 1})

	// One connection that says nothing. It holds its slot for the whole
	// handshake deadline, which is exactly what the bound is protecting
	// against.
	held, err := net.Dial("tcp", addr.String())
	if err != nil {
		t.Fatalf("dialling the door: %v", err)
	}
	t.Cleanup(func() { _ = held.Close() })
	if !over {
		// Inside the bound: give the door a moment to admit the one connection
		// and assert it counted nothing. There is no positive observation a
		// silent TCP client can make — an admitted connection is one the door
		// is waiting on — so the assertion is the absence of a refusal, taken
		// after the door has certainly run its admission.
		if err := waitForNoRefusal(t, counted, TransportERTMP); err != nil {
			return counted, err
		}
		return counted, nil
	}
	return counted, dialAndWaitForRefusal(t, addr, counted, RefusedConnections)
}

func driveERTMPAttempts(t *testing.T, over bool) (refusalCount, error) {
	addr, counted := ertmpLimitedDoor(t, Limits{AttemptsPerMinute: 1})

	// The first attempt from this source, closed at once so it holds no
	// connection slot. Every peer here is 127.0.0.1, and the limiter names a
	// source by host and not by port — a source that could be a thousand by
	// opening a thousand ports would make the bound a suggestion.
	first, err := net.Dial("tcp", addr.String())
	if err != nil {
		t.Fatalf("dialling the door: %v", err)
	}
	_ = first.Close()
	if !over {
		if err := waitForNoRefusal(t, counted, TransportERTMP); err != nil {
			return counted, err
		}
		return counted, nil
	}
	return counted, dialAndWaitForRefusal(t, addr, counted, RefusedAttempts)
}

func driveERTMPBytes(t *testing.T, over bool) (refusalCount, error) {
	// #157 wired this after #163's table found it wired to nothing: the door
	// held the *Connection Admit returned and never called Deliver, so
	// listeners.rtmp.limits.bytesPerSecond refused nobody. The bound is now a
	// reader between the socket and ServerConn's own — ertmpBudget, ertmp.go —
	// which is where srt.go and cmafingest.go put theirs, because the cost it
	// protects is the cost of parsing rather than the cost of the wire.
	//
	// This cell drives it through #157's own rig, which is the rig that knows
	// how to route a publish, and reads its recorder. The wire-level proof is
	// theirs (TestAPublisherOverTheDoorsByteBoundIsCutOffBeforeItIsParsed and
	// its inside-case twin); what this adds is the cell, so the matrix is nine
	// by two with no hole in it.
	//
	// The clock is scripted and never advances, so the bucket never refills:
	// exactly BytesPerSecond bytes pass and the next read is refused, which
	// makes both directions arithmetic rather than timing.
	if !over {
		// Inside the bound needs a *consumer*, which the other eight cells do
		// not: a publish is only admitted for as long as something is reading
		// the branch it was routed to, so a publish with nobody draining it
		// stalls and its connection closes — which arrives here as a refusal
		// that is nothing to do with the bound. Measured: the first version of
		// this cell published synchronously and failed after 30 s with "use of
		// closed network connection". So the shape is #157's own: publish on
		// its own goroutine, open the session, drain.
		rig := newERTMPRigWith(t, ertmpRigOptions{
			app: "live", key: "the-key", republish: "refuse",
			tracks: []demux.TrackBinding{
				{ID: videoTrack, Kind: demux.KindVideo},
				{ID: audioTrack, Kind: demux.KindAudio},
			},
			limits: Limits{BytesPerSecond: 1 << 20},
		})
		counted := ertmpCounts{from: rig.refusals}

		go func() {
			_ = publishERTMP(t, rig.listener.Addr(), "live", "the-key",
				ertmpFeed{frames: 100, stepMS: 40, audio: true})
		}()
		open, err := rig.open(t.Context())
		if err != nil {
			return counted, fmt.Errorf("a publish inside the door's byte bound was not admitted: %w", err)
		}
		defer func() { _ = open.close() }()
		if units := drainERTMP(t, open, 20); len(units) < 20 {
			return counted, fmt.Errorf("a publish inside the bound produced %d units, want 20", len(units))
		}
		return counted, nil
	}

	// A kilobyte does not cover the RTMP handshake, so the refusal lands inside
	// it and no publisher is ever routed — the strongest form of "the bytes
	// never reached the producer", because there was no producer for a callback
	// to fire on. Which is also why this half needs no consumer: nothing is
	// ever handed over to consume.
	rig := newERTMPRigWith(t, ertmpRigOptions{
		app: "live", key: "the-key", republish: "refuse",
		tracks: []demux.TrackBinding{{ID: videoTrack, Kind: demux.KindVideo}},
		limits: Limits{BytesPerSecond: 1024},
	})
	counted := ertmpCounts{from: rig.refusals}

	err := publishERTMP(t, rig.listener.Addr(), "live", "the-key",
		ertmpFeed{frames: 100, stepMS: 40})
	if err == nil {
		return counted, nil
	}
	waitForERTMPRefusal(t, rig, TransportERTMP+"/"+RefusedBytes)
	return counted, err
}

// waitForNoRefusal is the inside-the-bound observation on a door whose
// admission is silent: no refusal under any of the three reasons, taken after
// the door has had time to make the decision.
func waitForNoRefusal(t *testing.T, counted refusalCount, transport string) error {
	t.Helper()

	deadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(deadline) {
		for _, reason := range []string{RefusedConnections, RefusedAttempts, RefusedBytes} {
			if got := counted.count(transport, reason); got > 0 {
				return fmt.Errorf("the %s door counted %d refusals under %s inside its bound",
					transport, got, reason)
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	return nil
}

// The CMAF-Ingest door: one HTTP handler, one request per fragment or one
// long-running request for the life of the channel.

// cmafLimitedDoor is testDoor with this file's own counter, so the nine cells
// read one recorder.
func cmafLimitedDoor(t *testing.T, limits Limits) (*CMAFIngestDoor, *recordingDoor, *timing.ScriptedClock) {
	t.Helper()

	clock := timing.NewScriptedClock(time.Date(2026, 9, 16, 12, 0, 0, 0, time.UTC))
	counted := newRecordingDoor()
	door, err := NewCMAFIngestDoor(CMAFIngestOptions{
		Auth:   CMAFIngestAuth{Mode: CMAFIngestAuthNone},
		Limits: limits,
		Clock:  clock,
		Report: counted,
		Logger: slog.New(slog.DiscardHandler),
	})
	if err != nil {
		t.Fatalf("building the cmaf-ingest door: %v", err)
	}
	t.Cleanup(func() { _ = door.Close() })
	return door, counted, clock
}

// answerOf runs one request against the door and reports a refusal as an error,
// so a cell reads the same way on all three doors.
func answerOf(t *testing.T, door *CMAFIngestDoor, path string, body io.Reader, length int64) error {
	t.Helper()

	request := httptest.NewRequest(http.MethodPost, path, body)
	request.RemoteAddr = "10.1.2.3:44444"
	request.ContentLength = length
	recorder := httptest.NewRecorder()
	door.ServeHTTP(recorder, request)
	if recorder.Code >= 200 && recorder.Code < 300 {
		return nil
	}
	return fmt.Errorf("the door answered %d", recorder.Code)
}

func driveCMAFConnections(t *testing.T, over bool) (refusalCount, error) {
	door, counted, clock := cmafLimitedDoor(t, Limits{Connections: 1})
	testBranch(t, door, clock, "/live/ch1", "v1080")

	// One request that is still arriving. A POST holds its connection slot for
	// as long as its body is open, which is the shape §6.2 calls a
	// long-running POST and the shape the bound exists for: one encoder, one
	// connection, for the life of the channel.
	held, writer := io.Pipe()
	t.Cleanup(func() { _ = writer.Close() })
	body := fragmentStream(t)

	inFlight := make(chan error, 1)
	go func() { inFlight <- answerOf(t, door, "/live/ch1/v1080", held, -1) }()
	// Enough of the body for the handler to be inside its read loop rather
	// than still at the admission call.
	if _, err := writer.Write(body[:64]); err != nil {
		t.Fatalf("writing into the held request: %v", err)
	}

	if !over {
		// Inside the bound: the one held connection finishes normally and
		// nothing was refused.
		if _, err := writer.Write(body[64:]); err != nil {
			t.Fatalf("finishing the held request: %v", err)
		}
		_ = writer.Close()
		if err := <-inFlight; err != nil {
			return counted, err
		}
		return counted, nil
	}

	// The second request, while the first still holds the door's only slot.
	second := answerOf(t, door, "/live/ch1/v1080", nil, 0)
	_ = writer.Close()
	<-inFlight
	if got := counted.count(TransportCMAFIngest, RefusedConnections); got == 0 {
		// The held request may have completed before the second arrived, which
		// would make this a test of nothing rather than a failure of the door.
		t.Fatalf("the held request did not hold its slot, so this cell measured nothing")
	}
	return counted, second
}

func driveCMAFAttempts(t *testing.T, over bool) (refusalCount, error) {
	door, counted, clock := cmafLimitedDoor(t, Limits{AttemptsPerMinute: 2})
	testBranch(t, door, clock, "/live/ch1", "v1080")

	// **The requests are manifests and not fragments, and since #249 that is
	// the difference between this cell and nothing at all.** An attempt on
	// this door is a source *turning up*: a peer already publishing into a
	// bound session opens a request per track and, on the per-fragment shape,
	// a request per fragment, and charging each of those an attempt made a
	// two-track encoder spend its budget on itself. §6.2 item 2's manifest is
	// routed, bounded and dropped without opening a session, so a peer posting
	// them is a source arriving over and over — which is exactly what this
	// bound counts, and exactly what the live flap lane flaps with.
	body := []byte(`<?xml version="1.0"?><MPD xmlns="urn:mpeg:dash:schema:mpd:2011"/>`)
	arrive := func() error {
		return answerOf(t, door, "/live/ch1/manifest.mpd", newBody(body), int64(len(body)))
	}

	// Two attempts, which is the bound. Each is a complete request, so neither
	// holds a connection: the attempt bound is about the cost of arriving and
	// not the cost of staying.
	for attempt := range 2 {
		if err := arrive(); err != nil {
			return counted, fmt.Errorf("attempt %d, inside the bound, was refused: %w", attempt+1, err)
		}
	}
	if !over {
		// And the window is a window: a minute later the budget is back, which
		// is what makes this a rate and not a quota. The clock is advanced
		// rather than waited on (NFR-5).
		clock.Advance(2 * time.Minute)
		if err := arrive(); err != nil {
			return counted, fmt.Errorf("an attempt a whole window later was refused: %w", err)
		}
		return counted, nil
	}
	return counted, arrive()
}

func driveCMAFBytes(t *testing.T, over bool) (refusalCount, error) {
	body := fragmentStream(t)

	// Inside the bound is a bucket that holds the whole body, which a
	// well-behaved encoder's fragment always does: the capacity is one
	// second's worth of the rate and a contribution feed is paced in segments.
	//
	// Over it is a quarter of that. A bound reached on the *last* read of a body
	// used to be answered 200, which was a refused read handing its bytes to
	// io.ReadFull, which drops the error; since #492 a refused read hands over
	// nothing, and TestARequestOverItsBudgetIsRefusedWhicheverReadCrossesIt
	// holds every rate between a half and the whole body.
	rate := len(body)
	if over {
		rate = len(body) / 4
	}
	door, counted, clock := cmafLimitedDoor(t, Limits{BytesPerSecond: rate})
	testBranch(t, door, clock, "/live/ch1", "v1080")

	return counted, answerOf(t, door, "/live/ch1/v1080", newBody(body), int64(len(body)))
}

// newBody is a body a cell can hand the door more than once.
func newBody(body []byte) io.Reader { return &sliceBody{body: body} }

type sliceBody struct {
	body []byte
	at   int
	mu   sync.Mutex
}

func (b *sliceBody) Read(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.at >= len(b.body) {
		return 0, io.EOF
	}
	n := copy(p, b.body[b.at:])
	b.at += n
	return n, nil
}
