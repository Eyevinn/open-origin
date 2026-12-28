//go:build linux || darwin

package ingest

import (
	"bytes"
	"context"
	"log/slog"
	"net"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/demux"
	"github.com/Eyevinn/open-origin/internal/ingest/inputclock"
	"github.com/Eyevinn/open-origin/internal/testsupport"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// TestASocketTheKernelDoesNotStampIsNamedOncePerInput is the user's decision
// of 2026-11-21 on #2265: an input whose kernel refuses SO_TIMESTAMP logs one
// WARN saying its position deadline falls back to the read instant, once per
// input however often it redials, and a stamped socket logs nothing. The
// refused socket is one bound without the option, which is what a refusal
// leaves.
func TestASocketTheKernelDoesNotStampIsNamedOncePerInput(t *testing.T) {
	t.Parallel()
	warnings := func(raw func() *net.UDPConn) []string {
		var lines bytes.Buffer
		b := &branch{log: slog.New(slog.NewTextHandler(&lines, nil)), said: map[string]bool{}}
		for range 2 {
			conn := raw()
			sys, err := conn.SyscallConn()
			if err != nil {
				t.Fatal(err)
			}
			b.warnUnstamped(sys)
			_ = conn.Close()
		}
		var out []string
		for _, line := range strings.Split(strings.TrimSpace(lines.String()), "\n") {
			if strings.Contains(line, "level=WARN") {
				out = append(out, line)
			}
		}
		return out
	}

	refused := warnings(func() *net.UDPConn {
		conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			t.Fatal(err)
		}
		return conn
	})
	if len(refused) != 1 || !strings.Contains(refused[0], "SO_TIMESTAMP") ||
		!strings.Contains(refused[0], "falls back to the read instant") {
		t.Errorf("an input whose socket is not stamped, bound twice, logged %q; want one WARN naming "+
			"SO_TIMESTAMP and the read instant", refused)
	}
	stamped := warnings(func() *net.UDPConn {
		conn, err := listen(t.Context(), Address{Transport: TransportUDP, Host: "127.0.0.1"})
		if err != nil {
			t.Fatal(err)
		}
		return conn
	})
	if len(stamped) != 0 {
		t.Errorf("a stamped input logged %q, want nothing", stamped)
	}
}

// TestAnUnstampedDatagramArrivesAtItsRead is the arrival stamp's fallback (#2787):
// where the kernel refuses SO_TIMESTAMP a datagram's age is taken from the
// read instant, so its arrival is the injected clock's reading at the read and
// not earlier. The refused socket is one bound without the option, as above.
func TestAnUnstampedDatagramArrivesAtItsRead(t *testing.T) {
	t.Parallel()
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	raw, err := conn.SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	if stamping(raw) {
		t.Fatal("a socket bound without SO_TIMESTAMP is stamped: the fixture is not a refused socket")
	}
	read := time.Unix(1_800_000_000, 0)
	socket := &datagramSocket{
		conn: conn, raw: raw, buffer: make([]byte, readBufferSize), oob: make([]byte, stampSpace),
		clock: timing.NewScriptedClock(read), wall: time.Now, report: report{to: &recordingReporter{}},
		key: conn.LocalAddr().String(),
	}
	sender, err := net.DialUDP("udp4", nil, conn.LocalAddr().(*net.UDPAddr))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sender.Close() }()
	if _, err := sender.Write(nullPacket()); err != nil {
		t.Fatal(err)
	}
	if _, arrival, err := socket.receive(t.Context()); err != nil || !arrival.Equal(read) {
		t.Errorf("an unstamped datagram read at %v arrived at %v (%v), want its read instant", read, arrival, err)
	}
}

// TestADatagramSocketHoldsItsChannelsClockAtItsQueuesOldestArrival is the
// socket's half of #2265 on a real loopback socket: datagrams left in the
// queue hold the channel's Arrivals at least as far back as they have waited,
// a read datagram's kernel stamp and not its read is what the rest are counted
// from, and an emptied queue, a silent sender's, gives the wall clock back.
//
// held is real time because the kernel's stamps are: it is the age measured,
// not a wait for something to happen. The age is a wall-clock difference (the
// stamps have no monotonic reading), so the bounds it is held to are read from
// the wall clock too: a monotonic bound drifts from it by any step or slew of
// the wall clock (#2298).
func TestADatagramSocketHoldsItsChannelsClockAtItsQueuesOldestArrival(t *testing.T) {
	const held = 200 * time.Millisecond
	grantReceiveBufferShort(t) // as a stock Linux rmem_max grants, on every host (#2787)
	wall := func() time.Time { return time.Now().Round(0) }
	arrivals := inputclock.NewArrivals(60*time.Second, 2*time.Second)
	b := &branch{
		input: InputSpec{Name: "main", Address: Address{
			Transport: TransportUDP, Host: "127.0.0.1", Port: freePort(t),
		}},
		options: CompositeOptions{Clock: timing.SystemClock{}, Edge: "ingest-demux", Arrivals: arrivals},
		report:  report{to: &recordingReporter{}},
		log:     slog.New(slog.DiscardHandler),
		said:    map[string]bool{},
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	socket, err := dialSocket(ctx, b)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = socket.Close() }()
	lag := func() time.Duration {
		now := time.Now()
		return now.Sub(arrivals.At(now))
	}

	if got := lag(); got != 0 {
		t.Fatalf("an empty queue held the clock %v back, want the wall clock", got)
	}
	sender, err := net.Dial("udp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(b.input.Address.Port)))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sender.Close() }()
	deadline := time.Now().Add(testsupport.WaitCap(t))
	send := func(n int) {
		t.Helper()
		for range n {
			if _, err := sender.Write(nullPacket()); err != nil {
				t.Fatal(err)
			}
		}
		for !queued(socket.raw) {
			if !time.Now().Before(deadline) {
				t.Fatal("a datagram sent to the socket never reached its queue")
			}
			time.Sleep(time.Millisecond)
		}
	}
	awaitArrivalStamps(ctx, t, socket, send)

	before := wall()
	if got := lag(); got != 0 {
		t.Fatalf("an emptied queue held the clock %v back, want the wall clock", got)
	}
	send(3)
	sent := wall()
	time.Sleep(held)

	waited := wall().Sub(sent)
	if got, most := lag(), wall().Sub(before); got < waited || got > most {
		t.Errorf("three datagrams queued for %v held the clock %v back, want %v to %v", held, got, waited, most)
	}
	if _, _, err := socket.read(ctx); err != nil {
		t.Fatal(err)
	}
	if got := lag(); got < waited {
		t.Errorf("with two datagrams still queued after one was read the clock was %v back, want at least "+
			"%v: the rest are counted from the read one's kernel stamp, not from its read", got, waited)
	}
	for range 2 {
		if _, _, err := socket.read(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if got := lag(); got != 0 {
		t.Errorf("an emptied queue, a silent sender's, held the clock %v back, want the wall clock", got)
	}

	// A standby's queue is its own and not the channel's (withPDTOf).
	standby := arrivals.While(func() bool { return false })
	remove := standby.Await(func() (time.Duration, bool) { return time.Minute, true })
	defer remove()
	if got := lag(); got != 0 {
		t.Errorf("a standby's waiting queue held the channel's clock %v back, want the wall clock", got)
	}
}

// awaitArrivalStamps returns once the kernel stamps socket's datagrams. Linux
// switches stamping on for the host a moment after the first socket asks for
// it (a deferred static key), and a datagram queued before then is stamped at
// its read. One read datagram that kept its wait says it is on; the key flips
// on one run of the kernel's work queue, so a hundred tries (a second) that
// never see it say the read does not take the stamp. send queues n datagrams.
func awaitArrivalStamps(ctx context.Context, t *testing.T, socket *datagramSocket, send func(n int)) {
	t.Helper()
	for try := 0; ; try++ {
		if try == 100 {
			t.Fatal("no datagram read kept its 10ms wait: the read does not take the kernel's arrival stamp")
		}
		send(1)
		time.Sleep(10 * time.Millisecond)
		if _, _, err := socket.read(ctx); err != nil {
			t.Fatal(err)
		}
		if time.Since(time.Unix(0, socket.since.Load())) >= 10*time.Millisecond {
			return
		}
	}
}

// TestAReaderStallIsNotReadAsAnInputGap is #2290 on a real loopback socket: a
// reader that stalls for twice the demux's silence bound with the feed's rest
// queued drops no frame and logs no arrival-gap WARN, since the arrival is the
// kernel's stamp and not the read's. The control is a sender that goes silent
// for the same time at the same datagram, which still tears, counts and WARNs
// as #2286 has it.
//
// The stall is real time because the kernel's stamps are: a scripted clock's
// advance is not a datagram's wait in the queue. Only the tail is queued across
// it, small enough for a default Linux receive buffer (#2266).
//
// A wall clock stepped forward by the same time while one datagram waits reads
// that datagram's wait the step longer (#2290 review). Its arrival is still not
// handed out before the one read ahead of it, in any case: no ArrivalTS steps
// back. The step is the socket's wall clock moved for that one read.
func TestAReaderStallIsNotReadAsAnInputGap(t *testing.T) {
	const fed, stallAt, stall = 140, 100, 2 * time.Second
	for _, tc := range []struct {
		name         string
		silent, step bool
	}{
		{"the reader stalls with the rest queued", false, false},
		{"the wall clock steps forward under a queued datagram", false, true},
		{"control: the sender goes silent", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var logged bytes.Buffer
			recorder := &recordingReporter{}
			b := &branch{
				input: InputSpec{
					Name:    "main",
					Address: Address{Transport: TransportUDP, Host: "127.0.0.1", Port: freePort(t)},
					Tracks: []demux.TrackBinding{
						{ID: videoTrack, Kind: demux.KindVideo},
						{ID: audioTrack, Kind: demux.KindAudio},
					},
				},
				options:               CompositeOptions{Clock: timing.SystemClock{}, Edge: "ingest-demux"},
				report:                report{to: recorder},
				log:                   slog.New(slog.NewTextHandler(&logged, nil)),
				said:                  map[string]bool{},
				reportedFormatChanges: map[api.TrackID]int{},
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			socket, err := dialSocket(ctx, b)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = socket.Close() }()
			sender, err := net.Dial("udp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(b.input.Address.Port)))
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = sender.Close() }()
			write := func(datagrams ...[]byte) {
				t.Helper()
				for _, datagram := range datagrams {
					if _, err := sender.Write(datagram); err != nil {
						t.Fatal(err)
					}
				}
			}
			awaitArrivalStamps(ctx, t, socket, func(n int) {
				for range n {
					write(nullPacket())
				}
			})
			session, err := demux.New(demux.Options{Input: "main", Tracks: b.input.Tracks})
			if err != nil {
				t.Fatalf("building the session: %v", err)
			}
			var units []api.MediaUnit
			var previous time.Time
			var back time.Duration
			demuxNext := func() {
				t.Helper()
				datagram, arrival, err := socket.read(ctx)
				if err != nil {
					t.Fatal(err)
				}
				back = max(back, previous.Sub(arrival))
				previous = arrival
				b.demuxDatagram(session, datagram, arrival, &units)
			}

			datagrams := captureDatagrams(t)[:fed]
			for _, datagram := range datagrams[:stallAt] {
				write(datagram)
				demuxNext()
			}
			switch {
			case tc.step:
				socket.wall = func() time.Time { return time.Now().Add(stall) }
				write(datagrams[stallAt])
				demuxNext()
				socket.wall = time.Now
				for _, datagram := range datagrams[stallAt+1:] {
					write(datagram)
					demuxNext()
				}
			case tc.silent:
				time.Sleep(stall)
				write(datagrams[stallAt:]...)
			default:
				write(datagrams[stallAt:]...)
				time.Sleep(stall)
			}
			if !tc.step {
				for range datagrams[stallAt:] {
					demuxNext()
				}
			}

			recorder.mu.Lock()
			drops := recorder.drops["ingest-demux"]
			recorder.mu.Unlock()
			warnings := strings.Count(logged.String(), tearWarning)
			if back > 0 {
				t.Errorf("%s: an arrival was handed out %v before the one read ahead of it", tc.name, back)
			}
			if !tc.silent {
				if drops != 0 || warnings != 0 {
					t.Errorf("%s for %v counted %d drops on ingest-demux and logged %d arrival-gap WARNs, "+
						"want 0 and 0: the input never went silent", tc.name, stall, drops, warnings)
				}
				return
			}
			if drops < 1 || warnings != 1 {
				t.Errorf("a sender silent for %v counted %d drops on ingest-demux and logged %d arrival-gap "+
					"WARNs, want at least 1 and exactly 1", stall, drops, warnings)
			}
		})
	}
}
