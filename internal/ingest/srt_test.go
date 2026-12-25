package ingest

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	srt "github.com/datarhei/gosrt"
	"github.com/datarhei/gosrt/circular"
	"github.com/datarhei/gosrt/packet"

	"github.com/Eyevinn/open-origin/internal/demux"
	"github.com/Eyevinn/open-origin/internal/testsupport"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// srtEpoch is the instant every scripted clock in this file starts at.
var srtEpoch = time.Date(2026, 9, 15, 12, 0, 0, 0, time.UTC)

// waitForRefusal polls limits_test.go's recorder, because a refusal is counted
// on the door's accept goroutine while the assertion runs on the test's:
// gosrt's Dial returns as soon as the peer rejects, which can be before the
// door has finished naming why.
func waitForRefusal(t *testing.T, door *recordingDoor, reason string) int {
	t.Helper()
	deadline := time.Now().Add(testsupport.WaitCap(t))
	for time.Now().Before(deadline) {
		if got := door.count(TransportSRT, reason); got > 0 {
			return got
		}
		time.Sleep(5 * time.Millisecond)
	}
	door.mu.Lock()
	defer door.mu.Unlock()
	t.Fatalf("no %q refusal was counted; recorded %v", reason, door.refusals)
	return 0
}

// TestParseStreamIDNamesOneChannelAndOneInput is the parser's table, and every
// refusal in it is one ING-4 asks for by name: the routing decision is made on
// the streamid **at accept**, so a string that is not a route has to be refused
// before a payload byte is read, and each refusal has to be distinguishable.
//
// The accepted rows carry both forms an encoder in the field sends. The refused
// rows name the sentinel rather than the message, so the table asserts which
// rule fired rather than how it was worded.
func TestParseStreamIDNamesOneChannelAndOneInput(t *testing.T) {
	t.Parallel()

	for name, row := range map[string]struct {
		in      string
		want    SRTRoute
		refused error
	}{
		"a bare route": {
			in: "ladder/hi", want: SRTRoute{Channel: "ladder", Input: "hi"},
		},
		"SRT's own access-control wrapper": {
			in: "#!::r=ladder/hi", want: SRTRoute{Channel: "ladder", Input: "hi"},
		},
		"the wrapper with the pairs an encoder adds": {
			in: "#!::m=publish,r=ladder/hi,u=camera", want: SRTRoute{Channel: "ladder", Input: "hi"},
		},
		"the wrapper with the resource last": {
			in: "#!::m=publish,r=news/mid", want: SRTRoute{Channel: "news", Input: "mid"},
		},

		// The six refusals ING-4 names, and the two shapes that reach the same
		// conclusion by a different route.
		"an empty id": {in: "", refused: errStreamIDEmpty},
		"an over-long id": {
			in: strings.Repeat("a", maxStreamID/2) + "/" + strings.Repeat("b", maxStreamID), refused: errStreamIDTooLong,
		},
		"an id carrying a NUL":      {in: "ladder/h\x00i", refused: errStreamIDControl},
		"an id carrying a newline":  {in: "ladder/hi\n", refused: errStreamIDControl},
		"an id carrying a DEL":      {in: "ladder/hi\x7f", refused: errStreamIDControl},
		"an id with no route in it": {in: "ladder", refused: errStreamIDShape},
		"a wrapper with no resource pair": {
			in: "#!::m=publish", refused: errStreamIDShape,
		},
		// The twelve bytes FuzzParseStreamID found: the resource resolves to
		// the access-control marker itself, so the route's own rendering would
		// re-parse as a wrapper rather than as this route. Asserted by name
		// here as well as by its committed seed, because a seed says "this
		// input is handled" and this says which rule handles it.
		"an id whose resource is itself the syntax marker": {
			in: "#!::r=#!::/0", refused: errStreamIDAmbiguous,
		},
		"a bare id that begins with the syntax marker": {
			in: "#!::/0", refused: errStreamIDShape,
		},
		"an id with an empty channel": {in: "/hi", refused: errStreamIDShape},
		"an id with an empty input":   {in: "ladder/", refused: errStreamIDShape},
		"an id naming three things":   {in: "ladder/hi/extra", refused: errStreamIDShape},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			got, err := parseStreamID(row.in)
			if row.refused != nil {
				if !errors.Is(err, row.refused) {
					t.Fatalf("parseStreamID(%q) = %v, %v; want %v", row.in, got, err, row.refused)
				}
				if got != (SRTRoute{}) {
					t.Errorf("a refused streamid yielded the route %s; a refusal routes nothing", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("parseStreamID(%q) = %v", row.in, err)
			}
			if got != row.want {
				t.Errorf("parseStreamID(%q) = %s, want %s", row.in, got, row.want)
			}
		})
	}
}

// TestAStreamIDIsMatchedExactlyAndNeverByPrefix is the rule #Address's own
// streamid comment states and the one a prefix match would break: one input
// claiming another's feed.
func TestAStreamIDIsMatchedExactlyAndNeverByPrefix(t *testing.T) {
	t.Parallel()

	route, err := parseStreamID("ladder/hi")
	if err != nil {
		t.Fatal(err)
	}
	for _, near := range []string{"ladder/hi2", "ladder/h", "ladder2/hi", "#!::r=ladder/hi2"} {
		other, err := parseStreamID(near)
		if err == nil && other == route {
			t.Errorf("%q resolves to the same route as ladder/hi", near)
		}
	}
}

// FuzzParseStreamID is ING-12's continuous lane on the one string an
// unauthenticated peer chooses freely.
//
// The property is not "it parses": it is that the parser is total and its output
// is trustworthy. Either it refuses, or it returns a route whose two halves are
// non-empty, carry no control character and no separator, and — the part that
// matters for routing — re-render to something this parser resolves to the same
// route again. A parser that could produce a route the door then keys a map by
// and that is *not* what the peer asked for is how one input claims another's
// feed.
//
// The committed corpus is the six refusals ING-4 names, so the target starts
// from the shapes the door has to refuse rather than discovering them.
func FuzzParseStreamID(f *testing.F) {
	for _, seed := range []string{
		"ladder/hi", "#!::r=ladder/hi", "#!::m=publish,r=ladder/hi",
		"", "ladder", "/hi", "ladder/", "ladder/hi/extra",
		"ladder/h\x00i", "ladder/hi\n", strings.Repeat("a", maxStreamID+1),
	} {
		f.Add(seed)
	}

	f.Fuzz(func(t *testing.T, raw string) {
		route, err := parseStreamID(raw)
		if err != nil {
			if route != (SRTRoute{}) {
				t.Fatalf("parseStreamID(%q) refused with the route %s", raw, route)
			}
			return
		}

		if route.Channel == "" || route.Input == "" {
			t.Fatalf("parseStreamID(%q) = %#v with an empty half", raw, route)
		}
		if strings.Contains(route.Input, "/") {
			t.Fatalf("parseStreamID(%q) put a separator inside the input name: %#v", raw, route)
		}
		for _, half := range []string{route.Channel, route.Input} {
			for i := range len(half) {
				if half[i] < 0x20 || half[i] == 0x7f {
					t.Fatalf("parseStreamID(%q) admitted 0x%02x into %q", raw, half[i], half)
				}
			}
		}
		// The routing key round-trips: the id the door would log and render is
		// the id that resolves to this route.
		again, err := parseStreamID(route.String())
		if err != nil || again != route {
			t.Fatalf("parseStreamID(%q) = %s, which re-parses to %s, %v", raw, route, again, err)
		}
	})
}

// TestTheSRTConstructorIsRegisteredByItsOwnFile is the registry's promise:
// nothing shared was edited to add this transport, and the loader's two gates
// now answer yes for it.
func TestTheSRTConstructorIsRegisteredByItsOwnFile(t *testing.T) {
	t.Parallel()

	if !Implemented(TransportSRT) {
		t.Fatalf("Implemented(%q) = false; ImplementedTransports() = %v", TransportSRT, ImplementedTransports())
	}
	if refusal := UnimplementedTransport("nothing"); !strings.Contains(refusal, TransportSRT) {
		t.Errorf("the unimplemented-transport refusal does not offer srt as an alternative: %s", refusal)
	}
}

// TestASixteenSixteenPayloadReachesTheDemuxWithNoNewFramingRule is the byte
// half of the byte-identity claim, asserted where it is decided: a live SRT
// payload is 1316 bytes — seven 188-byte packets — and packets() takes it
// unchanged, exactly as it takes the same payload off a UDP socket.
//
// The non-multiple beside it is the other half of the rule: it is counted as a
// short datagram and never refused as a connection, because one malformed
// payload is one malformed payload (ING-12).
func TestASixteenSixteenPayloadReachesTheDemuxWithNoNewFramingRule(t *testing.T) {
	t.Parallel()

	live := make([]byte, datagramSize)
	for off := 0; off < len(live); off += demux.PacketSize {
		live[off] = 0x47
	}
	split, err := packets(live)
	if err != nil {
		t.Fatalf("packets(a 1316-byte SRT payload) = %v", err)
	}
	if len(split) != datagramSize/demux.PacketSize {
		t.Errorf("packets() returned %d packets from %d bytes, want %d",
			len(split), len(live), datagramSize/demux.PacketSize)
	}

	// One byte short of seven packets: the shape a peer with a mismatched
	// pkt_size produces, and the shape a truncation would.
	if _, err := packets(live[:len(live)-1]); !errors.Is(err, errShortDatagram) {
		t.Errorf("packets(1315 bytes) = %v, want errShortDatagram", err)
	}
}

// droppingConn is a connection that delivers payloads under the sequence
// numbers the test scripts, and reports whatever PktRecvDrop count it scripts,
// which is why the reader takes an interface: on loopback only a relay that
// withholds every copy of a packet makes TSBPD skip one (srtdrop_test.go). No
// sequences is one after another from 0.
type droppingConn struct {
	payloads  [][]byte
	sequences []uint32
	drops     []uint64
	read      int
	closed    bool
}

func (c *droppingConn) ReadPacket() (packet.Packet, error) {
	if c.read >= len(c.payloads) {
		return nil, fmt.Errorf("the peer went away: %w", srt.ErrClientClosed)
	}
	p := packet.NewPacket(nil)
	p.SetData(c.payloads[c.read])
	sequence := uint32(c.read)
	if c.read < len(c.sequences) {
		sequence = c.sequences[c.read]
	}
	p.Header().PacketSequenceNumber = circular.New(sequence, packet.MAX_SEQUENCENUMBER)
	c.read++
	return p, nil
}

func (c *droppingConn) Stats(s *srt.Statistics) {
	at := min(c.read, len(c.drops)) - 1
	if at < 0 {
		return
	}
	s.Accumulated.PktRecvDrop = c.drops[at]
}

func (c *droppingConn) Close() error { c.closed = true; return nil }

// countingReport records what the reader reported on each edge.
type countingReport struct {
	dropped map[string]int
	rates   int

	// tracks is what DroppedOn was handed, per track (#768).
	tracks map[api.TrackID]int
}

func (r *countingReport) Dropped(edge string, n int) {
	if r.dropped == nil {
		r.dropped = map[string]int{}
	}
	r.dropped[edge] += n
}

// DroppedOn records the track as well (#768).
func (r *countingReport) DroppedOn(edge string, track api.TrackID, n int) {
	r.Dropped(edge, n)
	if r.tracks == nil {
		r.tracks = map[api.TrackID]int{}
	}
	r.tracks[track] += n
}

func (r *countingReport) QueueDepth(string, int)                            {}
func (r *countingReport) Reordered(string, int)                             {}
func (r *countingReport) IngestJitter(string, time.Duration)                {}
func (r *countingReport) MuxDelay(string, time.Duration)                    {}
func (r *countingReport) InputActive(string, bool)                          {}
func (r *countingReport) IngestRate(string, float64, float64, time.Time)    { r.rates++ }
func (r *countingReport) FormatChanged(api.TrackID, int)                    {}
func (r *countingReport) TrackOffset(api.TrackID, time.Duration)            {}
func (r *countingReport) DialRejected(string, string)                       {}
func (r *countingReport) FetchFailed(string, string, string)                {}
func (r *countingReport) Hedged(string, string, string)                     {}
func (r *countingReport) SRTLatency(string, time.Duration)                  {}
func (r *countingReport) UDPReceiveBuffer(string, int)                      {}
func (r *countingReport) SRTConnection(string, func() SRTStats) func()      { return func() {} }
func (r *countingReport) OneWayLatency(string, string, time.Duration)       {}
func (r *countingReport) DTSRecurred(string, api.TrackID)                   {}
func (r *countingReport) ServiceObserved(uint16, string, string, time.Time) {}

// TestATooLatePacketIsACountedGapAndNeverAStall is ING-4's loss story below the
// branch. TSBPD gives up on a packet it can no longer deliver inside its latency
// window, delivers what it has, and says so in its statistics; the reader turns
// that into a gap on the ingest-demux edge and **returns to reading**, which is
// the half a stalled reader would fail.
//
// Fixture claim: srt-packet-dropped-mid-position.
func TestATooLatePacketIsACountedGapAndNeverAStall(t *testing.T) {
	t.Parallel()

	payload := make([]byte, datagramSize)
	for off := 0; off < len(payload); off += demux.PacketSize {
		payload[off] = 0x47
	}
	conn := &droppingConn{
		payloads: [][]byte{payload, payload, payload, payload},
		// Three packets given up on between the first two messages: the
		// receiver delivers 10, then 14, and 11 to 13 never arrive.
		sequences: []uint32{10, 14, 15, 16},
		// And the library's PktRecvDrop climbing all the while by a count of
		// its own (#1352): the gap this reader reports is the one it read in
		// the sequence numbers, whatever the library's counter says.
		drops: []uint64{0, 5, 9, 40},
	}
	counting := &countingReport{}
	reader := &srtReader{
		conn:   conn,
		peer:   "10.0.0.4:9000",
		buffer: make([]byte, srt.MAX_PAYLOAD_SIZE),
		clock:  timing.NewScriptedClock(srtEpoch),
		report: report{to: counting},
		input:  "hi",
		edge:   "ingest-demux",
	}

	for i := range 4 {
		got, _, err := reader.ReadDatagram(context.Background())
		if err != nil {
			t.Fatalf("read %d: %v", i, err)
		}
		if len(got) != datagramSize {
			t.Fatalf("read %d returned %d bytes, want %d", i, len(got), datagramSize)
		}
	}
	if got := counting.dropped["ingest-demux"]; got != 3 {
		t.Errorf("the reader reported %d dropped units on ingest-demux, want the 3 TSBPD gave up on", got)
	}
	if reader.Depth() != 0 {
		t.Errorf("Depth() = %d; SRT's receiver has already reordered, so there is no second window (FR-6)",
			reader.Depth())
	}
}

// TestASRTReaderHoldsNoSecondReorderWindow re-asserts #155's FR-6 property at
// the arrival of the first ordered transport, which is the point the property
// could have been quietly spent: a window here would add its own latency in
// front of a protocol whose whole selling point is a tuned one.
func TestASRTReaderHoldsNoSecondReorderWindow(t *testing.T) {
	t.Parallel()

	reader := &srtReader{conn: &droppingConn{}}
	if reader.Depth() != 0 {
		t.Fatalf("Depth() = %d, want 0", reader.Depth())
	}
	// The zero is reported rather than omitted, which is the other half of the
	// rule: open_origin_queue_depth's unit must not change per transport.
	var _ datagramReader = reader
}

// srtRig is a bound, serving door and the recorder its refusals land in.
//
// It is a real socket on loopback rather than a fake listener, because every
// fact the door's tests are about is a property of the handshake: the streamid
// arrives in a handshake extension, IsEncrypted is decided by the key exchange,
// and a rejection is what a peer's Dial returns. A fake would be asserting this
// test's own beliefs about all three.
type srtRig struct {
	door   *SRTDoor
	report *recordingDoor
	clock  *timing.ScriptedClock
	served chan error
}

// tweak, if given, runs after the door has bound and **before** Serve starts,
// which is the only race-free moment to substitute one of the door's own
// functions: after Serve, the accept goroutine is already reading them.
func newSRTRig(t *testing.T, shape func(*SRTDoorOptions), tweak ...func(*SRTDoor)) *srtRig {
	t.Helper()

	report := newRecordingDoor()
	clock := timing.NewScriptedClock(srtEpoch)
	options := SRTDoorOptions{Host: "127.0.0.1", Clock: clock, Report: report}
	if shape != nil {
		shape(&options)
	}
	door, err := NewSRTDoor(options)
	if err != nil {
		t.Fatalf("binding the srt door: %v", err)
	}

	for _, each := range tweak {
		each(door)
	}

	rig := &srtRig{door: door, report: report, clock: clock, served: make(chan error, 1)}
	go func() { rig.served <- door.Serve() }()
	t.Cleanup(func() {
		_ = door.Close()
		select {
		case err := <-rig.served:
			// A closed listener is a deliberate stop and not a failure — the
			// rule internal/output's AcceptLoop contract states for
			// net.ErrClosed, and the floor test pins gosrt's half of it.
			if err != nil {
				t.Errorf("Serve returned %v after a deliberate Close, want nil", err)
			}
		case <-time.After(testsupport.WaitCap(t)):
			t.Error("Serve did not return after the door was closed")
		}
	})
	return rig
}

// dial connects to the rig's door with the streamid and key a peer would send.
func (r *srtRig) dial(streamID, passphrase string) (srt.Conn, error) {
	config := srt.DefaultConfig()
	config.StreamId = streamID
	config.Passphrase = passphrase
	return srt.Dial("srt", r.door.Addr(), config)
}

// register claims a route on the rig's door for the life of one test.
func (r *srtRig) register(t *testing.T, route string, allow ...string) <-chan srtConnection {
	t.Helper()

	parsed, err := parseStreamID(route)
	if err != nil {
		t.Fatalf("the test's own route %q is not a route: %v", route, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	arriving, err := r.door.register(ctx, parsed, allow, 0, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatalf("registering %s: %v", route, err)
	}
	return arriving
}

// declaring is a Declares function built from a table, which is what the
// composition root builds from the live document.
func declaring(verdicts map[string]RouteDeclaration) func(string, string) RouteDeclaration {
	return func(channel, input string) RouteDeclaration {
		if verdict, known := verdicts[channel+"/"+input]; known {
			return verdict
		}
		return RouteUnknownChannel
	}
}

// TestAStreamIDThatIsNotARouteIsRefusedAtAcceptAndCounted is ING-4's own
// wording made a test: each of these is refused **at accept**, with a named
// reason and a counter, and never by reading the payload.
//
// The peer's Dial failing is what says no payload was read: the connection never
// reached a state it could send on.
func TestAStreamIDThatIsNotARouteIsRefusedAtAcceptAndCounted(t *testing.T) {
	rig := newSRTRig(t, nil)
	rig.register(t, "ladder/hi")

	// The shapes a gosrt peer can actually present. Two of ING-4's six cannot
	// travel through one at all — an over-long id fails that peer's own
	// Config.Validate and a NUL does not survive its handshake marshalling —
	// so they are asserted below, against the same function the door calls,
	// rather than dressed up as wire tests that would pass on the peer's
	// refusal instead of the door's.
	for name, streamID := range map[string]string{
		"an empty id":               "",
		"an id carrying a newline":  "ladder/hi\n",
		"an id with no route in it": "ladder",
		"an id with an empty input": "ladder/",
		"an id naming three things": "ladder/hi/extra",
	} {
		t.Run(name, func(t *testing.T) {
			before := rig.report.count(TransportSRT, RefusedStreamID)
			conn, err := rig.dial(streamID, "")
			if err == nil {
				_ = conn.Close()
				t.Fatalf("the door admitted the streamid %q", streamID)
			}
			if after := waitForRefusal(t, rig.report, RefusedStreamID); after <= before {
				t.Errorf("the refusal was not counted: %d then %d", before, after)
			}
		})
	}

	// The two that cannot travel, through the door's own parser field — which
	// is the function admit calls, so this is the door's verdict and not a
	// second copy of the parser's.
	if _, err := rig.door.parse("ladder/h\x00i"); !errors.Is(err, errStreamIDControl) {
		t.Errorf("the door's parser on a NUL = %v, want errStreamIDControl", err)
	}
	long := strings.Repeat("z", maxStreamID+1)
	if _, err := rig.door.parse(long); !errors.Is(err, errStreamIDTooLong) {
		t.Errorf("the door's parser on a %d-byte id = %v, want errStreamIDTooLong", len(long), err)
	}
}

// TestAConnectionForARouteThisNodeDoesNotRunIsRefusedByItsOwnReason is the
// node-level listener's own problem: the door outlives a channel and predates
// it, so a connection can arrive for a channel that never existed, one that
// declares no such input, one whose input is not an SRT input, and one that is
// all three and simply is not running. An operator does a different thing about
// each, so each earns its own reason.
func TestAConnectionForARouteThisNodeDoesNotRunIsRefusedByItsOwnReason(t *testing.T) {
	rig := newSRTRig(t, func(o *SRTDoorOptions) {
		o.Declares = declaring(map[string]RouteDeclaration{
			"ladder/hi":  RouteDeclaredSRT,
			"ladder/mid": RouteUnknownInput,
			"ladder/udp": RouteNotSRT,
			"news/hi":    RouteUnknownChannel,
		})
	})

	for name, each := range map[string]struct {
		streamID string
		reason   string
	}{
		"a channel this node does not declare":     {"news/hi", RefusedChannel},
		"a channel that declares no such input":    {"ladder/mid", RefusedInput},
		"an input that is not an SRT input":        {"ladder/udp", RefusedTransport},
		"a declared SRT input that is not running": {"ladder/hi", RefusedStopped},
	} {
		t.Run(name, func(t *testing.T) {
			conn, err := rig.dial(each.streamID, "")
			if err == nil {
				_ = conn.Close()
				t.Fatalf("the door admitted %q with nothing registered for it", each.streamID)
			}
			waitForRefusal(t, rig.report, each.reason)
		})
	}
}

// TestAConnectionIsRoutedToTheInputItsStreamIDNames is the happy path, end to
// end through the reader: the payload a peer writes reaches the reader the
// branch would have wrapped in a demux session, unchanged.
func TestAConnectionIsRoutedToTheInputItsStreamIDNames(t *testing.T) {
	rig := newSRTRig(t, nil)
	arriving := rig.register(t, "ladder/hi")

	conn, err := rig.dial("#!::r=ladder/hi", "")
	if err != nil {
		t.Fatalf("dialling a registered route: %v", err)
	}
	defer func() { _ = conn.Close() }()

	payload := make([]byte, datagramSize)
	for off := 0; off < len(payload); off += demux.PacketSize {
		payload[off] = 0x47
	}
	if _, err := conn.Write(payload); err != nil {
		t.Fatalf("writing: %v", err)
	}

	var taken srtConnection
	select {
	case taken = <-arriving:
	case <-time.After(testsupport.WaitCap(t)):
		t.Fatal("no connection reached the registered route")
	}
	if taken.held == nil {
		t.Error("the connection carries no limiter hold; the door's connection count would never be released")
	}

	reader := &srtReader{
		conn: taken.conn, peer: taken.peer, buffer: make([]byte, srt.MAX_PAYLOAD_SIZE),
		clock: rig.clock, input: "hi", edge: "ingest-demux", admitted: taken.held,
	}
	defer func() { _ = reader.Close() }()

	got, arrival, err := reader.ReadDatagram(context.Background())
	if err != nil {
		t.Fatalf("reading the routed payload: %v", err)
	}
	if len(got) != datagramSize {
		t.Errorf("the reader saw %d bytes, want the %d written", len(got), datagramSize)
	}
	if !arrival.Equal(srtEpoch) {
		t.Errorf("the arrival stamp is %s, want the injected clock's %s (NFR-5)", arrival, srtEpoch)
	}
	if _, err := packets(got); err != nil {
		t.Errorf("the routed payload is not a whole number of transport packets: %v", err)
	}
}

// TestAnUnencryptedPeerOnAnInputWithAPassphraseIsRefusedBeforeAnyKeyComparison:
// SRT's encryption *is* its admission rule — refusing a connection and
// encrypting it are the same act — so a peer that negotiated no keying material
// at all cannot be admitted to an input that expects one. It is refused before
// SetPassphrase, because there is no key to apply it to.
func TestAnUnencryptedPeerOnAnInputWithAPassphraseIsRefusedBeforeAnyKeyComparison(t *testing.T) {
	rig := newSRTRig(t, func(o *SRTDoorOptions) {
		o.Passphrase = []byte("the-doors-own-pre-shared-key")
	})
	rig.register(t, "ladder/hi")

	conn, err := rig.dial("ladder/hi", "")
	if err == nil {
		_ = conn.Close()
		t.Fatal("the door admitted an unencrypted connection to an input that expects a passphrase")
	}
	waitForRefusal(t, rig.report, RefusedEncryption)

	// The same door admits the same route once the peer encrypts, which is what
	// makes the refusal about encryption rather than about the route.
	good, err := rig.dial("ladder/hi", "the-doors-own-pre-shared-key")
	if err != nil {
		t.Fatalf("the door refused a correctly encrypted connection: %v", err)
	}
	_ = good.Close()
}

// TestTheInputsOwnKeyBeatsTheDoorsForItsOwnRoute is what
// #Address.passphraseRef describes — "a listener input that wants a key of its
// own rather than the door's" — and it is the direction that makes a per-tenant
// key possible on one shared door: the input's key admits its own route, and the
// door's key no longer does.
func TestTheInputsOwnKeyBeatsTheDoorsForItsOwnRoute(t *testing.T) {
	restore := InstallSRT(&SRTSettings{Passphrases: map[SRTRoute][]byte{
		{Channel: "ladder", Input: "hi"}: []byte("this-inputs-own-pre-shared-key"),
	}})
	t.Cleanup(func() { InstallSRT(restore) })

	rig := newSRTRig(t, func(o *SRTDoorOptions) {
		o.Passphrase = []byte("the-doors-own-pre-shared-key")
	})
	rig.register(t, "ladder/hi")
	rig.register(t, "ladder/mid")

	mine, err := rig.dial("ladder/hi", "this-inputs-own-pre-shared-key")
	if err != nil {
		t.Fatalf("the input's own key was refused for its own route: %v", err)
	}
	_ = mine.Close()

	if conn, err := rig.dial("ladder/hi", "the-doors-own-pre-shared-key"); err == nil {
		_ = conn.Close()
		t.Error("the door's key still admits a route whose input declares one of its own")
	}

	// And the door's key is still what an input without one of its own uses, so
	// the override is per route rather than a replacement.
	theirs, err := rig.dial("ladder/mid", "the-doors-own-pre-shared-key")
	if err != nil {
		t.Fatalf("the door's key was refused for an input with no key of its own: %v", err)
	}
	_ = theirs.Close()
}

// TestAPeerTheAllowlistDoesNotNameIsRefusedInAccept is the SRT reading of
// allowSources, and the reading is what makes it a different feature from the
// UDP one: on a multicast group it is a source-specific join the kernel filters,
// and here it is a comparison this process makes before the connection is
// accepted.
//
// It is driven through the registration, so it is the comparison alone. A
// document can declare the list (internal/config's
// TestAnSRTListenerInputMayNameItsPeers), and the path from a loaded document to
// this refusal is TestAnSRTListenersDocumentedAllowlistRefusesAPeerItDoesNotName.
func TestAPeerTheAllowlistDoesNotNameIsRefusedInAccept(t *testing.T) {
	rig := newSRTRig(t, nil)

	t.Run("a peer the list does not name", func(t *testing.T) {
		rig.register(t, "ladder/hi", "10.99.99.99")
		conn, err := rig.dial("ladder/hi", "")
		if err == nil {
			_ = conn.Close()
			t.Fatal("the door admitted a peer the allowlist does not name")
		}
		waitForRefusal(t, rig.report, RefusedPeer)
	})

	t.Run("a peer the list names, with the port ignored", func(t *testing.T) {
		// The port is the peer's ephemeral choice, so an entry written with one
		// is matched on its address half rather than silently never matched.
		rig.register(t, "ladder/mid", "192.0.2.7", "127.0.0.1:9000")
		conn, err := rig.dial("ladder/mid", "")
		if err != nil {
			t.Fatalf("the door refused a peer its allowlist names: %v", err)
		}
		_ = conn.Close()
	})

	// The comparison itself, over the shapes an operator writes.
	for _, each := range []struct {
		allow []string
		peer  string
		want  bool
	}{
		{[]string{"10.0.0.4"}, "10.0.0.4:51234", true},
		{[]string{"10.0.0.4:9000"}, "10.0.0.4:51234", true},
		{[]string{"10.0.0.4"}, "10.0.0.5:51234", false},
		{[]string{"10.0.0.4", "10.0.0.5"}, "10.0.0.5:1", true},
		// Parsed, not compared as strings (#513): one address written two
		// ways is one address, and an IPv4 peer is the same peer spelt
		// IPv4-in-IPv6 on either side.
		{[]string{"2001:DB8::1"}, "[2001:db8::1]:5000", true},
		{[]string{"[2001:db8::1]"}, "[2001:db8::1]:5000", true},
		{[]string{"[2001:db8::1]:9000"}, "[2001:db8::1]:5000", true},
		{[]string{"::ffff:10.0.0.1"}, "10.0.0.1:5000", true},
		{[]string{"10.0.0.1"}, "[::ffff:10.0.0.1]:5000", true},
		{[]string{"2001:db8::1"}, "[2001:db8::2]:5000", false},
		// Exact addresses only: the loader refuses these, and here they match
		// nothing rather than a prefix's worth of peers.
		{[]string{"10.0.0.0/24"}, "10.0.0.4:5000", false},
		{[]string{"localhost"}, "127.0.0.1:5000", false},
	} {
		if got := allowsPeer(each.allow, each.peer); got != each.want {
			t.Errorf("allowsPeer(%v, %q) = %v, want %v", each.allow, each.peer, got, each.want)
		}
	}
}

// TestTheDoorsThreeBoundsEachRefuseAndAreCounted wires #155's limiter at a door
// for the first time and demonstrates every bound it has (ING-12,
// m3-contribution AD-9). Each refusal lands under transport="srt" with the
// limiter's own reason, which is the closed label set MON-12 asks for.
func TestTheDoorsThreeBoundsEachRefuseAndAreCounted(t *testing.T) {
	t.Run("connections per listener", func(t *testing.T) {
		rig := newSRTRig(t, func(o *SRTDoorOptions) { o.Limits = Limits{Connections: 1} })
		rig.register(t, "ladder/hi")
		rig.register(t, "ladder/mid")

		first, err := rig.dial("ladder/hi", "")
		if err != nil {
			t.Fatalf("the first connection was refused: %v", err)
		}
		defer func() { _ = first.Close() }()

		if second, err := rig.dial("ladder/mid", ""); err == nil {
			_ = second.Close()
			t.Fatal("a door bounded at one connection admitted a second")
		}
		waitForRefusal(t, rig.report, RefusedConnections)
	})

	t.Run("attempts per source per minute", func(t *testing.T) {
		rig := newSRTRig(t, func(o *SRTDoorOptions) { o.Limits = Limits{AttemptsPerMinute: 1} })
		rig.register(t, "ladder/hi")

		first, err := rig.dial("ladder/hi", "")
		if err != nil {
			t.Fatalf("the first attempt was refused: %v", err)
		}
		_ = first.Close()

		// The clock does not move, so the first attempt is still inside the
		// window: a scripted clock is what makes this a bound and not a race.
		if second, err := rig.dial("ladder/hi", ""); err == nil {
			_ = second.Close()
			t.Fatal("a source bounded at one attempt a minute made a second")
		}
		waitForRefusal(t, rig.report, RefusedAttempts)
	})

	t.Run("bytes per second per connection, before the demux", func(t *testing.T) {
		// Driven through the reader against a scripted clock rather than over
		// the wire, because the bound is per connection and measured *before*
		// the demux: what it refuses is a payload this process has already
		// taken off the socket, and a wire test would be measuring loopback
		// throughput instead.
		clock := timing.NewScriptedClock(srtEpoch)
		door := newRecordingDoor()
		limiter, err := NewLimiter(TransportSRT, Limits{BytesPerSecond: datagramSize}, clock, door)
		if err != nil {
			t.Fatal(err)
		}
		held, err := limiter.Admit("10.0.0.4")
		if err != nil {
			t.Fatal(err)
		}

		payload := make([]byte, datagramSize)
		for off := 0; off < len(payload); off += demux.PacketSize {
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
			t.Fatalf("the first payload, which fills a full bucket, was refused: %v", err)
		}
		_, _, err = reader.ReadDatagram(context.Background())
		if !errors.Is(err, ErrDoorLimit) {
			t.Fatalf("the second payload inside one second = %v, want ErrDoorLimit", err)
		}
		if got := door.count(TransportSRT, RefusedBytes); got != 1 {
			t.Errorf("the byte refusal was counted %d times, want 1", got)
		}
		// The peer is in the error and the passphrase is not (OPS-5).
		if !strings.Contains(err.Error(), "10.0.0.4:9000") {
			t.Errorf("the refusal does not name the peer: %v", err)
		}
	})
}

// TestAPanicInTheStreamIDParserCostsOneConnectionAndTheDoorGoesOnAccepting is
// NFR-4 at the one place guard.go did not already reach.
//
// The admission decision runs on the door's own accept goroutine, which is
// neither the branch's session nor the heartbeat nor a trunk forwarder. Without
// the guard, a parser panic here takes the node's whole SRT door down and with
// it every channel fed through it — a blast radius two orders of magnitude wider
// than "one connection on one leg of one channel".
func TestAPanicInTheStreamIDParserCostsOneConnectionAndTheDoorGoesOnAccepting(t *testing.T) {
	var poison atomic.Bool
	poison.Store(true)
	// One connection at a time: a panic that leaked its limiter slot would
	// close the door to the next connection until the node restarted (#780).
	rig := newSRTRig(t, func(o *SRTDoorOptions) { o.Limits = Limits{Connections: 1} }, func(door *SRTDoor) {
		door.parse = func(raw string) (SRTRoute, error) {
			if poison.Load() {
				panic("a defect in the streamid parser")
			}
			return parseStreamID(raw)
		}
	})
	arriving := rig.register(t, "ladder/hi")

	if conn, err := rig.dial("ladder/hi", ""); err == nil {
		_ = conn.Close()
		t.Fatal("a connection whose admission panicked was admitted")
	}

	// The door is still accepting, which is the whole assertion: the same
	// listener, the same socket, the next connection, and its slot.
	poison.Store(false)
	conn, err := rig.dial("ladder/hi", "")
	if err != nil {
		t.Fatalf("the door stopped admitting after a contained panic: %v", err)
	}
	_ = conn.Close()
	select {
	case taken := <-arriving:
		_ = taken.conn.Close()
		taken.held.Close()
	case <-time.After(testsupport.WaitCap(t)):
		t.Fatal("the connection after the panic was never routed")
	}

	select {
	case err := <-rig.served:
		t.Fatalf("Serve returned after a contained panic: %v", err)
	default:
	}
}

// statsPanicConn is a connection whose Stats panics, which is dialSRT's first
// call on a connection it has just taken.
type statsPanicConn struct{ srtCloseSignal }

func (*statsPanicConn) Stats(*srt.Statistics) {
	panic("a defect between taking a connection and the session owning it")
}

// TestAPanicAfterABranchTakesAnSRTConnectionReleasesItAndTheNextIsAdmitted is
// #610 on SRT: the branch's guard recovers the panic further up, so only a
// defer in dialSRT closes the connection and its door hold. Left open, the
// reconnecting encoder is refused as a republish of the dead one.
func TestAPanicAfterABranchTakesAnSRTConnectionReleasesItAndTheNextIsAdmitted(t *testing.T) {
	rig := newSRTRig(t, func(o *SRTDoorOptions) { o.Limits = Limits{Connections: 2} })
	restore := InstallSRT(&SRTSettings{Door: rig.door})
	t.Cleanup(func() { InstallSRT(restore) })

	b := newBranch(CompositeOptions{Channel: "ladder", Clock: rig.clock}, InputSpec{
		Name:      "hi",
		Address:   Address{Transport: TransportSRT, Mode: SRTModeListener, StreamID: "ladder/hi"},
		Tracks:    []demux.TrackBinding{{ID: "v1080", Kind: demux.KindVideo}},
		Timescale: SourceTimescale(TransportSRT),
	}, nil, dialSRT)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	panicked := make(chan any, 1)
	go func() {
		defer func() { panicked <- recover() }()
		_, _ = dialSRT(ctx, b)
	}()

	// What admit does for a connection it routes: hold it, make it the route's
	// live one, queue it. The branch registers on its own goroutine.
	held, err := rig.door.limiter.Admit("127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	conn := &statsPanicConn{srtCloseSignal{closed: make(chan struct{})}}
	route := routeOf(b)
	for deadline := time.Now().Add(testsupport.WaitCap(t)); ; time.Sleep(10 * time.Millisecond) {
		rig.door.mu.Lock()
		registration := rig.door.routes[route]
		if registration != nil {
			registration.live = held
			registration.arriving <- srtConnection{conn: conn, peer: "127.0.0.1:1", held: held}
		}
		rig.door.mu.Unlock()
		if registration != nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the branch never registered its route")
		}
	}

	if got := <-panicked; got == nil {
		t.Fatal("dialSRT did not panic: the test's fake no longer reaches Stats")
	}
	select {
	case <-conn.closed:
	case <-time.After(testsupport.WaitCap(t)):
		t.Fatal("the connection a panicking dialSRT had taken was left open")
	}
	if held.open() {
		t.Fatal("the door hold of the connection a panicking dialSRT had taken was left held")
	}

	// The same route, the same branch registration: a reconnecting encoder is
	// admitted and not refused as a republish of the dead one.
	peer, err := rig.dial("ladder/hi", "")
	if err != nil {
		t.Fatalf("the reconnecting encoder was refused after a contained panic: %v", err)
	}
	_ = peer.Close()
}

// TestAChannelStoppingRemovesItsRouteAndLeavesEveryOtherChannelConnected is the
// node-level listener's other lifetime problem. A UDP input's socket and its
// branch have one lifetime; this door's does not, so a channel going away has to
// take exactly its own routes with it.
func TestAChannelStoppingRemovesItsRouteAndLeavesEveryOtherChannelConnected(t *testing.T) {
	rig := newSRTRig(t, func(o *SRTDoorOptions) {
		o.Declares = declaring(map[string]RouteDeclaration{
			"stopping/hi": RouteDeclaredSRT, "staying/hi": RouteDeclaredSRT,
		})
	})

	stopping, cancel := context.WithCancel(context.Background())
	if _, err := rig.door.register(stopping, SRTRoute{Channel: "stopping", Input: "hi"}, nil, 0, slog.New(slog.DiscardHandler)); err != nil {
		t.Fatal(err)
	}
	staying := rig.register(t, "staying/hi")

	// The staying channel's own connection, made before the other stops and
	// asserted to be still routed after.
	held, err := rig.dial("staying/hi", "")
	if err != nil {
		t.Fatalf("dialling the staying channel: %v", err)
	}
	defer func() { _ = held.Close() }()
	select {
	case <-staying:
	case <-time.After(testsupport.WaitCap(t)):
		t.Fatal("the staying channel never received its connection")
	}

	cancel()

	// The stopped channel's route is gone, and a connection for it is refused
	// as a stopped one rather than accepted into a queue nobody reads.
	deadline := time.Now().Add(testsupport.WaitCap(t))
	for {
		conn, err := rig.dial("stopping/hi", "")
		if err != nil {
			break
		}
		_ = conn.Close()
		if time.Now().After(deadline) {
			t.Fatal("a stopped channel's route is still accepting connections")
		}
		time.Sleep(10 * time.Millisecond)
	}
	waitForRefusal(t, rig.report, RefusedStopped)

	// The staying channel's connection is untouched by its neighbour's
	// teardown: its route is still registered and still held by that
	// connection, so a new caller for it is refused as a republish (#347) —
	// and not as a stopped channel, which is what a dropped route would say.
	if fresh, err := rig.dial("staying/hi", ""); err == nil {
		_ = fresh.Close()
		t.Fatal("a second caller on the staying channel's held route was admitted")
	}
	waitForRefusal(t, rig.report, RefusedRepublish)
}

// stoppingRequest is a real gosrt request whose Accept is followed, before admit
// sees the connection, by the channel stopping: the window between lookup and
// the send, which no dial can be timed to hit.
type stoppingRequest struct {
	srt.ConnRequest
	stop func()
}

func (r stoppingRequest) Accept() (srt.Conn, error) {
	conn, err := r.ConnRequest.Accept()
	r.stop()
	return conn, err
}

// TestAConnectionAdmittedWhileItsChannelStopsIsClosedAndReturnsItsSlot is #454:
// admit found the route registered, released the lock to accept, and the channel
// stopped in between — its deregistration deleted the route and drained a slot
// that was still empty. The connection then went into that slot, nothing ever
// read it, and it and its limiter hold were never released.
//
// A channel stops for two reasons, and the refusal is counted under the reason
// lookup would have given a moment later: `stopped` for one the document still
// declares, and `channel` for one a reload removed from it.
//
// The request and the connection are gosrt's own, and so is the peer: only the
// moment the channel stops is placed, by driving the door's admission from this
// test's accept loop instead of Serve's.
func TestAConnectionAdmittedWhileItsChannelStopsIsClosedAndReturnsItsSlot(t *testing.T) {
	for _, row := range []struct {
		name    string
		removed bool
		want    string
	}{
		{name: "stopped", want: RefusedStopped},
		{name: "removed-by-a-reload", removed: true, want: RefusedChannel},
	} {
		t.Run(row.name, func(t *testing.T) {
			// The document the door reads: the channel is declared until the
			// stop, and on the removed row the stop is a reload that drops it.
			var removed atomic.Bool
			report := newRecordingDoor()
			door, err := NewSRTDoor(SRTDoorOptions{
				Host: "127.0.0.1", Clock: timing.NewScriptedClock(srtEpoch), Report: report,
				Declares: func(channel, input string) RouteDeclaration {
					if channel == "stopping" && input == "hi" && !removed.Load() {
						return RouteDeclaredSRT
					}
					return RouteUnknownChannel
				},
			})
			if err != nil {
				t.Fatalf("binding the srt door: %v", err)
			}
			t.Cleanup(func() { _ = door.Close() })

			route := SRTRoute{Channel: "stopping", Input: "hi"}
			ctx, cancel := context.WithCancel(context.Background())
			t.Cleanup(cancel)
			if _, err := door.register(ctx, route, nil, 0, slog.New(slog.DiscardHandler)); err != nil {
				t.Fatal(err)
			}

			stop := func() {
				removed.Store(row.removed)
				cancel()
				deadline := time.Now().Add(testsupport.WaitCap(t))
				for {
					door.mu.Lock()
					_, still := door.routes[route]
					door.mu.Unlock()
					if !still {
						break
					}
					if time.Now().After(deadline) {
						t.Error("the stopped channel's route was never removed")
						return
					}
					time.Sleep(time.Millisecond)
				}
				// The deregistration drains the slot just after it deletes the
				// route, outside the lock. Letting it finish first is the order
				// the leak needs; the fix holds in either order.
				time.Sleep(100 * time.Millisecond)
			}
			go func() {
				for {
					request, err := door.listener.Accept2()
					if err != nil {
						return
					}
					answered := false
					door.admit(stoppingRequest{ConnRequest: request, stop: stop}, &answered)
				}
			}()

			config := srt.DefaultConfig()
			config.StreamId = "stopping/hi"
			peer, err := srt.Dial("srt", door.Addr(), config)
			if err != nil {
				t.Fatalf("the handshake was refused, want it accepted and then closed: %v", err)
			}
			t.Cleanup(func() { _ = peer.Close() })

			ended := make(chan error, 1)
			go func() {
				_, err := peer.Read(make([]byte, srt.MAX_PAYLOAD_SIZE))
				ended <- err
			}()
			select {
			case <-ended:
			case <-time.After(testsupport.WaitCap(t)):
				t.Error("the connection admitted into a stopped channel was never closed")
			}

			deadline := time.Now().Add(testsupport.WaitCap(t))
			for {
				door.limiter.mu.Lock()
				held := door.limiter.held
				door.limiter.mu.Unlock()
				if held == 0 {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("the door still holds %d connection(s); the stopped channel's slot was never returned", held)
				}
				time.Sleep(5 * time.Millisecond)
			}
			waitForRefusal(t, report, row.want)
			for _, other := range []string{RefusedStopped, RefusedChannel} {
				if got := report.count(TransportSRT, other); other != row.want && got != 0 {
					t.Errorf("%d refusal(s) counted as %q, want every one as %q", got, other, row.want)
				}
			}
		})
	}
}

// TestASecondConnectionForOneRouteKeepsTheIncumbent: SRT declares no republish
// policy of its own, so MEDIA-2's conservative default holds — a stolen streamid
// must not be able to take a live channel off air.
//
// Nothing reads the registration's channel here, so the first connection stays
// queued in the route's single slot: an incumbent the branch has not come back
// round to take yet. That is *not* the state of an input with a live encoder —
// a running branch empties the slot when it binds, and
// TestASecondCallerWhileTheInputIsBoundIsRefusedAndNotParked is that state.
func TestASecondConnectionForOneRouteKeepsTheIncumbent(t *testing.T) {
	rig := newSRTRig(t, nil)
	rig.register(t, "ladder/hi")

	first, err := rig.dial("ladder/hi", "")
	if err != nil {
		t.Fatalf("the first connection was refused: %v", err)
	}
	defer func() { _ = first.Close() }()

	// The slot fills on the door's goroutine, so the second dial has to come
	// after it: poll on the refusal rather than on a sleep.
	deadline := time.Now().Add(testsupport.WaitCap(t))
	for time.Now().Before(deadline) {
		second, err := rig.dial("ladder/hi", "")
		if err != nil {
			break
		}
		_ = second.Close()
		time.Sleep(10 * time.Millisecond)
	}
	waitForRefusal(t, rig.report, RefusedRepublish)
}

// TestASecondCallerWhileTheInputIsBoundIsRefusedAndNotParked is #347, in the
// state a running node is in: the branch has taken the first connection off the
// route's slot and bound it, so the slot is empty while the encoder is live.
//
// Until #347 the second caller then filled the slot and was admitted — its
// handshake accepted, nothing read from it and nothing counted — and it took
// the channel over the moment the incumbent dropped. Only a third caller met a
// full slot and was refused. The second is the one refused now, and once the
// incumbent's session ends the slot is back to what it is for: the next
// connection, which the branch takes when it comes back round its redial loop.
func TestASecondCallerWhileTheInputIsBoundIsRefusedAndNotParked(t *testing.T) {
	rig := newSRTRig(t, nil)
	arriving := rig.register(t, "ladder/hi")

	// The branch's side of acceptSRTListener: take what arrives, as a running
	// branch does the instant it binds.
	bound := make(chan srtConnection, 2)
	go func() {
		for {
			select {
			case <-t.Context().Done():
				return
			case taken := <-arriving:
				bound <- taken
			}
		}
	}()

	first, err := rig.dial("ladder/hi", "")
	if err != nil {
		t.Fatalf("the first connection was refused: %v", err)
	}
	defer func() { _ = first.Close() }()
	var incumbent srtConnection
	select {
	case incumbent = <-bound:
	case <-time.After(testsupport.WaitCap(t)):
		t.Fatal("the first connection never reached the input")
	}

	// The slot is empty now, which is the premise the old test could not
	// reach. The second dial is refused at its handshake, not admitted and
	// left waiting.
	if second, err := rig.dial("ladder/hi", ""); err == nil {
		_ = second.Close()
		t.Fatal("a second caller on a bound input was admitted; it is parked behind the incumbent " +
			"and takes the channel over when the incumbent drops (#347)")
	}
	if got := waitForRefusal(t, rig.report, RefusedRepublish); got != 1 {
		t.Errorf("counted %d republish refusals for one second caller, want 1", got)
	}

	// The incumbent's session ends the way srtReader.Close ends it, and the
	// route admits the next connection rather than refusing it as a contender.
	_ = incumbent.conn.Close()
	incumbent.held.Close()
	next, err := rig.dial("ladder/hi", "")
	if err != nil {
		t.Fatalf("the input's connection ended and the next caller was still refused: %v", err)
	}
	defer func() { _ = next.Close() }()
	select {
	case <-bound:
	case <-time.After(testsupport.WaitCap(t)):
		t.Fatal("the next connection never reached the input")
	}
}

// TestASRTInputDescribesItselfByItsStreamIDAndNeverBySrtColonSlashSlashZero is
// #155's Address.String() trap, asserted at the transport that sets it: a
// listener-mode input has no host and no port, so a single rendering would have
// had it logging "srt://:0" for the life of the channel and serving that on
// /api/streams as its endpoint. The routing key is what it has, so the routing
// key is what it says.
func TestASRTInputDescribesItselfByItsStreamIDAndNeverBySrtColonSlashSlashZero(t *testing.T) {
	t.Parallel()

	for name, each := range map[string]struct {
		address Address
		want    string
	}{
		"a listener input": {
			Address{Transport: TransportSRT, Mode: SRTModeListener, StreamID: "ladder/hi"},
			"srt://ladder/hi",
		},
		"a caller input": {
			Address{Transport: TransportSRT, Mode: SRTModeCaller, Host: "10.0.0.9", Port: 6000},
			"srt://10.0.0.9:6000",
		},
	} {
		t.Run(name, func(t *testing.T) {
			branch := newBranch(
				CompositeOptions{Channel: "ladder", Clock: timing.NewScriptedClock(srtEpoch), Heartbeat: time.Second},
				InputSpec{Name: "hi", Address: each.address, Tracks: []demux.TrackBinding{{ID: "v1080", Kind: demux.KindVideo}}},
				slog.New(slog.DiscardHandler), dialSRT,
			)
			info := branch.Describe()
			if info.Transport != TransportSRT {
				t.Errorf("SourceInfo.Transport = %q, want %q", info.Transport, TransportSRT)
			}
			if info.Endpoint != each.want {
				t.Errorf("SourceInfo.Endpoint = %q, want %q", info.Endpoint, each.want)
			}
			if strings.Contains(info.Endpoint, "passphrase") || strings.Contains(info.Endpoint, ":0") {
				t.Errorf("SourceInfo.Endpoint = %q; it must carry no credential and no placeholder address", info.Endpoint)
			}
			if info.TimelineInherited {
				t.Error("an SRT input estimates its grid from arrival, like every other transport in this build")
			}
		})
	}
}

// TestADisconnectIsASourceLostCarryingThePeerAndNoCredential is ING-4's whole
// operational value, and the reason this transport changes what the filler sees.
//
// lossDetector.observe reacts to SourceLost and on UDP that fires only when the
// socket itself fails — which is why the user guide says it almost never does.
// A disconnect *is* the loss here, so the event arrives at the instant the
// connection dies rather than after a starvation timeout, and the fill decision
// is made seconds earlier.
//
// "Within one heartbeat" is asserted as **without advancing the clock at all**,
// which is the strongest form of it available: the scripted clock only ticks
// when a test advances it, so an event that arrives before any tick arrived in
// less than a heartbeat by construction.
func TestADisconnectIsASourceLostCarryingThePeerAndNoCredential(t *testing.T) {
	const passphrase = "a-key-that-must-not-reach-any-event"

	rig := newSRTRig(t, func(o *SRTDoorOptions) { o.Passphrase = []byte(passphrase) })
	restore := InstallSRT(&SRTSettings{Door: rig.door})
	t.Cleanup(func() { InstallSRT(restore) })

	clock := timing.NewScriptedClock(srtEpoch)
	source := Composite(CompositeOptions{
		Channel:   "ladder",
		Clock:     clock,
		Heartbeat: time.Hour,
		Inputs: []InputSpec{{
			Name:      "hi",
			Address:   Address{Transport: TransportSRT, Mode: SRTModeListener, StreamID: "ladder/hi"},
			Tracks:    []demux.TrackBinding{{ID: "v1080", Kind: demux.KindVideo}},
			Timescale: SourceTimescale(TransportSRT),
		}},
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	units, events, err := source(ctx)
	if err != nil {
		t.Fatalf("starting an SRT listener-mode source: %v", err)
	}
	// The trunk has to be drained or the branch blocks on its send; nothing in
	// this test is about the media.
	go func() {
		for range units {
		}
	}()

	// A listener-mode branch registers its route and waits, so the peer can
	// dial as soon as the source has started. The registration happens on the
	// branch's own goroutine, so the dial is retried rather than raced.
	var peer srt.Conn
	deadline := time.Now().Add(testsupport.WaitCap(t))
	for {
		peer, err = rig.dial("ladder/hi", passphrase)
		if err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the branch never registered its route: %v", err)
		}
		time.Sleep(20 * time.Millisecond)
	}

	connected := awaitEvent(t, events, api.SourceConnected)
	if connected.Detail != "srt://ladder/hi" {
		t.Errorf("SourceConnected detail = %q, want the routing key", connected.Detail)
	}

	// The disconnect. Closing the peer is what a killed encoder does, and the
	// read on this side fails with it.
	_ = peer.Close()

	lost := awaitEvent(t, events, api.SourceLost)
	if lost.Err == nil {
		t.Fatal("SourceLost carries no reason; a disconnect has one and a starvation timeout does not")
	}
	// The peer, because an operator's next question is which encoder went away
	// — and on a node-level listener the document does not say.
	if !strings.Contains(lost.Err.Error(), "127.0.0.1") {
		t.Errorf("SourceLost does not name the peer: %v", lost.Err)
	}
	// And no credential, anywhere in it (OPS-5).
	for _, rendered := range []string{lost.Detail, lost.Err.Error()} {
		if strings.Contains(rendered, passphrase) {
			t.Errorf("a SourceLost carries the passphrase: %q", rendered)
		}
	}
	if pending := clock.PendingTicks(); pending != 0 {
		t.Errorf("the heartbeat ticked %d times before the loss was reported; the event must not wait for one",
			pending)
	}

	// A re-accept is a reconnection and not a first connection, which is what
	// keeps GEN-7's recovery hysteresis reading the same edge it reads on every
	// other transport.
	//
	// The route survived the disconnect — it is registered for the branch's
	// lifetime and not per session, so a reconnecting encoder is not refused as
	// a stopped channel for the second it takes the branch to come back round —
	// so the dial succeeds at once and what has to be driven is the branch's
	// own wait on the injected clock.
	peer, err = rig.dial("ladder/hi", passphrase)
	if err != nil {
		t.Fatalf("the route did not survive the disconnect: %v", err)
	}
	defer func() { _ = peer.Close() }()

	pumping := make(chan struct{})
	go func() {
		for {
			select {
			case <-pumping:
				return
			default:
			}
			// redialDelay at a time, so the branch rounds its loop and the
			// hour-long heartbeat still never ticks.
			clock.Advance(redialDelay)
			time.Sleep(10 * time.Millisecond)
		}
	}()
	defer close(pumping)

	if reconnected := awaitEvent(t, events, api.SourceReconnected); reconnected.Detail != "srt://ladder/hi" {
		t.Errorf("SourceReconnected detail = %q, want the routing key", reconnected.Detail)
	}
}

// awaitEvent takes events off the source until the named kind arrives.
func awaitEvent(t *testing.T, events <-chan api.SourceEvent, want api.SourceEventKind) api.SourceEvent {
	t.Helper()

	deadline := time.After(testsupport.WaitCap(t))
	for {
		select {
		case event, open := <-events:
			if !open {
				t.Fatalf("the source's events closed before a %s arrived", want)
			}
			if event.Kind == want {
				return event
			}
		case <-deadline:
			t.Fatalf("no %s arrived", want)
		}
	}
}

// TestEveryRouteThisParserAcceptsItsRendererCanReproduce is FuzzParseStreamID's
// round-trip property as a plain test, over the shapes that reach it.
//
// The fuzz target owns the general case; this owns the regression. The property
// is the one that makes the routing key trustworthy: SRTRoute.String() keys the
// door's route table and is what a log line, a SourceEvent.Detail and
// api.SourceInfo.Endpoint render, so a route whose rendering this parser
// resolves differently would be a route the door and the operator disagree
// about.
func TestEveryRouteThisParserAcceptsItsRendererCanReproduce(t *testing.T) {
	t.Parallel()

	for _, raw := range []string{
		"ladder/hi", "#!::r=ladder/hi", "#!::m=publish,r=ladder/hi,u=camera",
		"news/mid", "#x/y", "a,r=b/c", "ladder/hi-2", "#!::r=a/b",
		// The twelve bytes the fuzzer found, and its neighbours: each is either
		// refused or round-trips, and never accepted-and-unrenderable.
		"#!::r=#!::/0", "#!::/0", "#!::r=#!::x/0", "#!::r=/0",
	} {
		route, err := parseStreamID(raw)
		if err != nil {
			continue
		}
		again, reErr := parseStreamID(route.String())
		if reErr != nil || again != route {
			t.Errorf("parseStreamID(%q) = %s, which re-parses to %s, %v", raw, route, again, reErr)
		}
	}
}

// TestTheDoorsDeclaredLatencyIsWhatAnAdmittedPeerNegotiates is #201's half
// inside this package: SRTDoorOptions.Latency is not merely stored, it is the
// TSBPD delay the handshake settles on.
//
// The assertion is taken off the *peer*, which is what makes it a statement
// about the wire rather than about the struct. A caller dials with gosrt's own
// 120 ms and SRT negotiates the larger of the two ends' delays, so a peer that
// reports the door's number can only have been told it in the handshake.
func TestTheDoorsDeclaredLatencyIsWhatAnAdmittedPeerNegotiates(t *testing.T) {
	const declared = 900 * time.Millisecond

	rig := newSRTRig(t, func(o *SRTDoorOptions) { o.Latency = declared })
	arriving := rig.register(t, "ladder/hi")

	conn, err := rig.dial("ladder/hi", "")
	if err != nil {
		t.Fatalf("dialling a registered route: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	select {
	case <-arriving:
	case <-time.After(testsupport.WaitCap(t)):
		t.Fatal("the connection never reached the registered input")
	}

	var stats srt.Statistics
	conn.Stats(&stats)
	if got := time.Duration(stats.Instantaneous.MsRecvTsbPdDelay) * time.Millisecond; got != declared {
		t.Errorf("the peer negotiated a TSBPD delay of %s, want the door's declared %s "+
			"(gosrt's own default is 120ms, which is what an unapplied option looks like)", got, declared)
	}
	if got := rig.door.Latency(); got != declared {
		t.Errorf("the door reports a latency of %s, want %s", got, declared)
	}
}

// TestAGosrtPeerWithNoMediaOutlivesThePeerIdleTimeout holds the liveness the
// door's payload bounds are written against (srtdeadline_test.go's header): a
// gosrt caller that never writes stays connected through the door's peer-idle
// timeout on acknowledgements alone, so the clock that ends it is the door's
// readHeaderTimeout, and the loss names it. gosrt v0.12.0 broke that: it
// dropped every periodic ACK the peer had confirmed, both ends went silent,
// and the peer ended at the idle timeout with a bare EOF (#1359 review r1, B1).
// v0.13.0 (datarhei/gosrt fc7ea45c9a) repeats a confirmed ACK once a second,
// which is why the idle timeout here is above a second.
//
// Not parallel: InstallSRT swaps the package's one door, as in every test
// that installs one.
func TestAGosrtPeerWithNoMediaOutlivesThePeerIdleTimeout(t *testing.T) {
	const idle, header = 2500 * time.Millisecond, 4 * time.Second
	rig := newSRTRig(t, func(o *SRTDoorOptions) { o.IdleTimeout, o.ReadHeaderTimeout = idle, header })
	restore := InstallSRT(&SRTSettings{Door: rig.door})
	t.Cleanup(func() { InstallSRT(restore) })

	source := Composite(CompositeOptions{
		Channel:   "ladder",
		Clock:     timing.NewScriptedClock(srtEpoch),
		Heartbeat: time.Hour,
		Inputs: []InputSpec{{
			Name:      "hi",
			Address:   Address{Transport: TransportSRT, Mode: SRTModeListener, StreamID: "ladder/hi"},
			Tracks:    []demux.TrackBinding{{ID: "v1080", Kind: demux.KindVideo}},
			Timescale: SourceTimescale(TransportSRT),
		}},
	})
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	units, events, err := source(ctx)
	if err != nil {
		t.Fatalf("starting an SRT listener-mode source: %v", err)
	}
	go func() {
		for range units {
		}
	}()

	for registered := time.Now().Add(testsupport.WaitCap(t)); ; time.Sleep(20 * time.Millisecond) {
		peer, err := rig.dial("ladder/hi", "")
		if err == nil {
			t.Cleanup(func() { _ = peer.Close() })
			break
		}
		if time.Now().After(registered) {
			t.Fatalf("the branch never registered its route: %v", err)
		}
	}
	awaitEvent(t, events, api.SourceConnected)
	began := time.Now()

	timeout := time.After(header + 3*time.Second)
	for {
		select {
		case event := <-events:
			if event.Kind != api.SourceLost {
				continue
			}
			if event.Err == nil || !strings.Contains(event.Err.Error(), "readHeaderTimeout") {
				t.Fatalf("a gosrt peer with no media was lost after %s with %v; it must outlive the %s "+
					"peer-idle timeout and be ended by the %s readHeaderTimeout",
					time.Since(began).Round(100*time.Millisecond), event.Err, idle, header)
			}
			return
		case <-timeout:
			t.Fatalf("no SourceLost within %s of a %s readHeaderTimeout", header+3*time.Second, header)
		}
	}
}

// statsConn is a connection whose statistics are the test's: what the reader
// makes of them is the whole of what MON-17 exports for SRT.
type statsConn struct {
	droppingConn
	stats srt.Statistics
}

func (c *statsConn) Stats(s *srt.Statistics) { *s = c.stats }

// TestTheSRTStatisticsReadIsTheConnectionsRTTDropsAndLosses is MON-17 on SRT
// (#1663): the smoothed RTT, the receiver's drops as the holes TSBPD skipped
// (PktRecvLost, #2239) and not PktRecvDrop, which adds what arrived and was not
// delivered, and its losses as libsrt counts them (PktRecvLoss, recovered or not).
func TestTheSRTStatisticsReadIsTheConnectionsRTTDropsAndLosses(t *testing.T) {
	t.Parallel()

	conn := &statsConn{}
	conn.stats.Instantaneous.MsRTT = 12.5
	conn.stats.Accumulated.PktRecvDrop = 3
	conn.stats.Accumulated.PktRecvLoss = 7
	conn.stats.Accumulated.PktRecvLost = 1
	reader := &srtReader{conn: conn}

	want := SRTStats{RTT: 12500 * time.Microsecond, Dropped: 1, Lost: 7}
	if got := reader.stats(); got != want {
		t.Errorf("stats() = %+v, want %+v", got, want)
	}
}

// TestAnSRTInputHandsOverItsConnectionsStatisticsUntilItCloses is the scrape
// read's wiring (#1663's decision: read at each scrape): a dial hands the
// reporter the live connection's read, the read answers from the connection,
// and the session's close takes it back.
func TestAnSRTInputHandsOverItsConnectionsStatisticsUntilItCloses(t *testing.T) {
	t.Parallel()

	recorder := &recordingReporter{}
	open, err := dialSRT(context.Background(), callerBranch(acceptingPeer(t, 0), 0, recorder))
	if err != nil {
		t.Fatalf("dialling an accepting peer: %v", err)
	}

	recorder.mu.Lock()
	read, handovers := recorder.srt["hi"], recorder.srtHandovers["hi"]
	recorder.mu.Unlock()
	if read == nil || handovers != 1 {
		_ = open.close()
		t.Fatalf("an open connection handed over %d reads (current nil: %t), want one", handovers, read == nil)
	}
	if got := read(); got.RTT <= 0 {
		t.Errorf("the live connection's read gave an RTT of %s, want the library's estimate", got.RTT)
	}

	_ = open.close()
	recorder.mu.Lock()
	defer recorder.mu.Unlock()
	if recorder.srt["hi"] != nil {
		t.Error("the closed connection's read was not taken back")
	}
}
