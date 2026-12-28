//go:build unix

package handoff

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/testsupport"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// The hand-off and the takeover sequence over a real Unix socket (ADR-0017,
// #2263, #2264, #2348): what crosses it, the same-cut gate, the seal and the
// answer, the take-back, and the protocol version. internal/ingest's
// handoff_test.go holds what its udp reader does through a takeover, and
// cmd/open-origin's the same sequence through serve.

// datagramSize is a transport-stream datagram's: seven packets.
const datagramSize = 7 * 188

// handoffPath is a hand-off socket under a short /tmp directory: t.TempDir()
// under a long $TMPDIR and test name passes what sun_path holds (user,
// 2026-11-22).
func handoffPath(t *testing.T) string {
	t.Helper()
	return filepath.Join(testsupport.ShortTempDir(t), "handoff.sock")
}

// serveOffer answers the hand-off socket at path with offer until the test
// ends, each connection held until its taker goes, as a running node holds it:
// a taker answers its version on it (#2348).
func serveOffer(t *testing.T, path string, offer func() Offer) {
	t.Helper()
	listener, err := Listen(path)
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	served := make(chan error, 1)
	go func() { served <- Serve(listener, offer, func(h *Handoff) { <-h.Answered() }) }()
	t.Cleanup(func() {
		_ = listener.Close()
		if err := <-served; err != nil {
			t.Errorf("Serve: %v", err)
		}
	})
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if mode := info.Mode().Perm(); mode != 0o600 {
		t.Errorf("the hand-off socket is mode %o, want 0600 (user, 2026-11-18)", mode)
	}
}

// TestATCPListenerPassedMidAcceptDropsNoQueuedConnection is #2263's criterion
// 2: connections queued on a listener while the old process accepts part of
// them, then hands the listener over and closes its own descriptor, are
// accepted by the new process, as is one arriving after; none is lost.
func TestATCPListenerPassedMidAcceptDropsNoQueuedConnection(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	path := handoffPath(t)
	serveOffer(t, path, func() Offer {
		file, err := listener.(*net.TCPListener).File()
		if err != nil {
			t.Errorf("File: %v", err)
		}
		return Offer{Sockets: map[string]*os.File{"tcp://door": file}}
	})

	const queued, late = 48, 8 // well within a 4096 backlog
	dial := func(i int) {
		conn, err := net.Dial("tcp", listener.Addr().String())
		if err != nil {
			t.Fatalf("dial %d: %v", i, err)
		}
		t.Cleanup(func() { _ = conn.Close() })
		if _, err := conn.Write([]byte(strconv.Itoa(i) + "\n")); err != nil {
			t.Fatal(err)
		}
	}
	seen := map[int]int{}
	accept := func(l net.Listener, n int) {
		_ = l.(*net.TCPListener).SetDeadline(time.Now().Add(testsupport.WaitCap(t)))
		for range n {
			conn, err := l.Accept()
			if err != nil {
				t.Fatalf("accept after %d: %v", len(seen), err)
			}
			buf := make([]byte, 16)
			size, _ := conn.Read(buf)
			i, _ := strconv.Atoi(strings.TrimSpace(string(buf[:size])))
			seen[i]++
			_ = conn.Close()
		}
	}

	for i := range queued {
		dial(i)
	}
	accept(listener, queued/3)

	received, err := Takeover(t.Context(), path)
	if err != nil {
		t.Fatalf("Takeover: %v", err)
	}
	t.Cleanup(func() { _ = received.conn.Close() }) // lets go the running node holding it
	taken, err := net.FileListener(received.Sockets["tcp://door"])
	if err != nil {
		t.Fatalf("FileListener: %v", err)
	}
	_ = received.Sockets["tcp://door"].Close()
	defer func() { _ = taken.Close() }()
	_ = listener.Close() // the old process stops accepting

	for i := queued; i < queued+late; i++ {
		dial(i)
	}
	accept(taken, queued-queued/3+late)
	for i := range queued + late {
		if seen[i] != 1 {
			t.Errorf("connection %d was accepted %d times, want once", i, seen[i])
		}
	}
}

// TestAHandoffPathLongerThanSunPathIsRefusedByName is the decision of
// 2026-11-22: a path a Unix socket address cannot hold is refused by both
// halves with an error naming it, never bound truncated.
func TestAHandoffPathLongerThanSunPathIsRefusedByName(t *testing.T) {
	path := "/tmp/" + strings.Repeat("a", 120) + "/.state/handoff.sock"
	if _, err := Listen(path); !errors.Is(err, ErrPathTooLong) || !strings.Contains(err.Error(), path) {
		t.Errorf("Listen(%d bytes) = %v, want ErrPathTooLong naming the path", len(path), err)
	}
	if _, err := Takeover(t.Context(), path); !errors.Is(err, ErrPathTooLong) {
		t.Errorf("Takeover(%d bytes) = %v, want ErrPathTooLong", len(path), err)
	}
	if err := CheckPath(handoffPath(t)); err != nil {
		t.Errorf("a short path is refused: %v", err)
	}
}

// takingOver runs one takeover over a fresh hand-off socket offering sockets,
// and returns the running node's half and the taker's. The running node's half
// stays open until the test ends, as a node's does until its takenOver returns.
func takingOver(t *testing.T, sockets func() map[string]*os.File) (*Handoff, *Taking) {
	t.Helper()
	t.Cleanup(func() {
		ceasedReading.Store(false)
		resumeReading()
	})
	path := handoffPath(t)
	listener, err := Listen(path)
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	handed, finish := make(chan *Handoff, 1), make(chan struct{})
	served := make(chan error, 1)
	go func() {
		served <- Serve(listener, func() Offer { return Offer{Sockets: sockets()} },
			func(h *Handoff) { handed <- h; <-finish })
	}()
	t.Cleanup(func() {
		close(finish)
		_ = listener.Close()
		<-served
	})
	taking, err := Takeover(t.Context(), path)
	if err != nil {
		t.Fatalf("Takeover: %v", err)
	}
	t.Cleanup(taking.Close)
	return <-handed, taking
}

// waitFor fails the test unless ch closes within the wait cap.
func waitFor(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(testsupport.WaitCap(t)):
		t.Fatalf("%s never happened", what)
	}
}

// TestTheRunningNodeSealsOnlyWhenTheTakerCutEveryTrackAsItDid is #2264's step 4 (task 002, restored by the user on
// 2026-11-24): the running node seals only once the taker cut a position on
// every track as it did, and a position cut differently ends the takeover
// before the seal, the taker told. The taker's first position per track began
// before the forwarding did, so it is never compared.
func TestTheRunningNodeSealsOnlyWhenTheTakerCutEveryTrackAsItDid(t *testing.T) {
	track := api.TrackRef{Channel: "one", ConfigID: 1, Track: "video"}
	other := api.TrackRef{Channel: "one", ConfigID: 1, Track: "audio"}
	for _, tc := range []struct {
		name   string
		theirs string
		agrees bool
	}{
		{name: "alike", theirs: "second", agrees: true},
		{name: "divergent", theirs: "elsewise", agrees: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			judged := make(chan Cut, 4)
			hook := func(cut Cut) { judged <- cut }
			cutJudged.Store(&hook)
			t.Cleanup(func() { cutJudged.Store(nil) })
			h, taking := takingOver(t, func() map[string]*os.File { return nil })
			taking.Cut(track, 1, []byte("partial"))
			taking.Cut(other, 1, []byte("partial"))
			h.Record(track, 1, []byte("first"))
			h.Record(other, 1, []byte("first"))
			h.Record(track, 2, []byte("second"))
			taking.Cut(track, 2, []byte(tc.theirs))
			if tc.agrees {
				select { // the taker's one cut sent so far, track's position 2, judged
				case <-judged:
				case <-time.After(testsupport.WaitCap(t)):
					t.Fatal("the running node never judged the taker's cut")
				}
				select {
				case <-h.Agreed():
					t.Fatalf("the gate was decided (%v) with one track of two compared", h.GateErr())
				default:
				}
				h.Record(other, 2, []byte("second"))
				taking.Cut(other, 2, []byte("second"))
			}
			waitFor(t, h.Agreed(), "the gate's decision")
			if err := h.GateErr(); (err == nil) != tc.agrees {
				t.Fatalf("the gate decided %v, want agreement %v", err, tc.agrees)
			}
			if tc.agrees {
				// What the running node logs the gate passed on (#2402): each
				// track's first position compared, with both digests.
				second := cutOf(track, 2, []byte("second")).Sum
				want := []Alike{
					{Track: track, Seg: 2, Ours: second, Theirs: second},
					{Track: other, Seg: 2, Ours: second, Theirs: second},
				}
				if got := h.Alike(); !slices.Equal(got, want) {
					t.Errorf("the gate passed on %+v, want %+v", got, want)
				}
				return
			}
			h.Refuse(h.GateErr())
			waitFor(t, taking.Sealed(), "the taker reading the refusal")
			// The refusal names the track cut differently (OUT-8, #2790).
			if err := taking.Outcome(); err == nil || !strings.Contains(err.Error(), "refused") ||
				!strings.Contains(err.Error(), string(track.Track)) {
				t.Errorf("the refused taker read its outcome as %v, want a refusal naming %s", err, track.Track)
			}
		})
	}
}

// TestTheGateWaitsForEveryTrackItGatesNotOnlyThoseThisNodeHasPackaged is the
// PDT arm of #2402's lane, red in the lead's parallel gate of 75ae7d06: a
// gate on a channel's video and audio passed once the video agreed, at a
// boundary where this node had packaged the video's position and not yet the
// audio's, so the press sealed with the audio never compared. The gate is
// passed only once every track GateOn names has a position both cut alike; a
// taker that cuts none of one is refused when the running node gives up, and
// one that cuts it differently is refused at once.
func TestTheGateWaitsForEveryTrackItGatesNotOnlyThoseThisNodeHasPackaged(t *testing.T) {
	video := api.TrackRef{Channel: "one", ConfigID: 1, Track: "video"}
	audio := api.TrackRef{Channel: "one", ConfigID: 1, Track: "audio"}
	for _, tc := range []struct {
		name   string
		audio  string // what the taker cuts of audio's position 2; empty is nothing
		agrees bool
	}{
		{name: "audio cut alike", audio: "second", agrees: true},
		{name: "audio cut differently", audio: "elsewise"},
		{name: "audio never cut"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			judged := make(chan Cut, 4)
			hook := func(cut Cut) { judged <- cut }
			cutJudged.Store(&hook)
			t.Cleanup(func() { cutJudged.Store(nil) })
			h, taking := takingOver(t, func() map[string]*os.File { return nil })
			h.GateOn(map[api.ChannelID][]api.TrackID{"one": {"video", "audio"}})
			taking.Cut(video, 1, []byte("partial")) // each track's first is never told
			taking.Cut(audio, 1, []byte("partial"))
			h.Record(video, 2, []byte("second"))
			taking.Cut(video, 2, []byte("second"))
			select {
			case <-judged:
			case <-time.After(testsupport.WaitCap(t)):
				t.Fatal("the running node never judged the taker's video cut")
			}
			select {
			case <-h.Agreed():
				t.Fatalf("the gate was decided (%v) on the video alone, the audio it gates not yet packaged "+
					"here: it passed on %+v", h.GateErr(), h.Alike())
			default:
			}
			h.Record(audio, 2, []byte("second"))
			if tc.audio != "" {
				taking.Cut(audio, 2, []byte(tc.audio))
			} else {
				h.GiveUp("the test's bound") // the running node's expiry (sameCutBound)
			}
			waitFor(t, h.Agreed(), "the gate's decision")
			if err := h.GateErr(); (err == nil) != tc.agrees {
				t.Fatalf("the gate decided %v, want agreement %v", err, tc.agrees)
			}
			if got := len(h.Alike()); tc.agrees && got != 2 {
				t.Errorf("the gate passed on %+v, want both tracks", h.Alike())
			}
		})
	}
}

// TestATakerThatGoesAwayAfterTheSealLeavesTheRunningNodeToTakeBack is #2264's
// rule f at the hand-off: a taker that closes after the seal without
// answering is read as gone, the running node's cue to take the writer role
// back.
func TestATakerThatGoesAwayAfterTheSealLeavesTheRunningNodeToTakeBack(t *testing.T) {
	h, taking := takingOver(t, func() map[string]*os.File { return nil })
	if err := h.Seal(nil); err != nil {
		t.Fatal(err)
	}
	waitFor(t, taking.Sealed(), "the taker reading the seal")
	if err := taking.Outcome(); err != nil {
		t.Fatalf("the taker read the seal as %v", err)
	}
	taking.Close() // without an answer
	waitFor(t, h.Answered(), "the running node reading the taker's end")
	if h.Err() == nil {
		t.Fatal("a taker that went away was read as having answered")
	}
}

// pausedTakeover is takingOver to a taker that reads nothing the running node
// sends until the test starts its receive: one stopped, as a descheduled or
// stopped process is. Its connection's buffers are sized as a taker's.
func pausedTakeover(t *testing.T, sockets func() map[string]*os.File) (*Handoff, *Taking) {
	t.Helper()
	t.Cleanup(func() {
		ceasedReading.Store(false)
		resumeReading()
	})
	path := handoffPath(t)
	listener, err := Listen(path)
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	handed, finish := make(chan *Handoff, 1), make(chan struct{})
	served := make(chan error, 1)
	go func() {
		served <- Serve(listener, func() Offer { return Offer{Sockets: sockets()} },
			func(h *Handoff) { handed <- h; <-finish })
	}()
	t.Cleanup(func() {
		close(finish)
		_ = listener.Close()
		<-served
	})
	conn, err := net.DialUnix("unix", nil, &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	taking, err := receiveOffer(conn)
	if err != nil {
		_ = conn.Close()
		t.Fatalf("receiveOffer: %v", err)
	}
	t.Cleanup(taking.Close) // the first cleanup to run: lets go a running node blocked on it
	return <-handed, taking
}

// onlySocket is the node's datagram sockets, all but key's closed: another
// test's.
func onlySocket(key string) func() map[string]*os.File {
	return func() map[string]*os.File {
		sockets := DatagramSockets()
		for k, file := range sockets {
			if k != key {
				_ = file.Close()
				delete(sockets, k)
			}
		}
		return sockets
	}
}

// boundSocket is a datagram socket this node reads, bound and registered as an
// input's is, and its key.
func boundSocket(t *testing.T) (key string, conn *net.UDPConn) {
	t.Helper()
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	key = "udp://" + conn.LocalAddr().String()
	Register(key, conn)
	return key, conn
}

// TestAStallAfterTheAnswerEndsWithTheReadsStopped is decision (3) of #2314
// (the user, 2026-11-24): a taker that stopped reading after it answered is
// not waited for. End stops this node's reads, then closes the connection
// rather than send 'E', and the taker reads that end after the seal as its cue
// to read its sockets.
func TestAStallAfterTheAnswerEndsWithTheReadsStopped(t *testing.T) {
	key, _ := boundSocket(t)
	h, taking := pausedTakeover(t, onlySocket(key))
	if err := h.Seal(nil); err != nil {
		t.Fatal(err)
	}
	taking.Answer()
	waitFor(t, h.Answered(), "the running node reading the answer")
	if err := h.Err(); err != nil {
		t.Fatalf("the answer read as %v", err)
	}

	ended := make(chan error, 1)
	go func() {
		payload := make([]byte, datagramSize)
		for range 1 << 16 {
			if paused.Load() != nil {
				break
			}
			Forward(key, time.Now(), payload)
		}
		ended <- h.End(h.Newest())
	}()
	select {
	case err := <-ended:
		if !errors.Is(err, ErrTakerStalled) {
			t.Fatalf("End returned %v, want %v", err, ErrTakerStalled)
		}
	case <-time.After(testsupport.WaitCap(t)):
		t.Fatal("the running node waited on a taker that stopped reading after it answered")
	}
	if !ceasedReading.Load() {
		t.Error("End returned with this node still reading its sockets")
	}

	go taking.receive()
	waitFor(t, taking.Gone(), "the taker reading the connection's end")
	if err := taking.Outcome(); err != nil {
		t.Errorf("the sealed taker's outcome is %v", err)
	}
	taking.Hand() // as takeOverWrites does once its terms are still its own (#2347)
	if q := taking.queues[key]; !q.done || !q.handed {
		t.Errorf("the taker's queue ended=%v handed=%v, want ended and handed: its socket is its own to read",
			q.done, q.handed)
	}
}

// TestEndSizesTheDatagramsItDiscards is #2689's decision (the user,
// 2026-12-10): End sizes what a stall after the seal kept and the taker was
// not sent, counting only the datagrams whose frames the connection did not
// take whole, since a short write delivers its head. The taker frees a little
// of the connection, so End's write is short, and every datagram forwarded is
// either read whole by the taker or counted.
func TestEndSizesTheDatagramsItDiscards(t *testing.T) {
	key, _ := boundSocket(t)
	h, taking := pausedTakeover(t, onlySocket(key))
	if err := h.Seal(nil); err != nil {
		t.Fatal(err)
	}
	taking.Answer()
	waitFor(t, h.Answered(), "the running node reading the answer")

	payload := make([]byte, datagramSize)
	forwarded := 0
	for paused.Load() == nil {
		if forwarded == 1<<16 {
			t.Fatal("the hand-off connection never stalled")
		}
		Forward(key, time.Now(), payload)
		forwarded++
	}
	stalled := forwarded // the frame the stall cut, the first kept
	// Reads under way are kept whole: more than the connection's buffer, so
	// End's write cannot take them all.
	_, granted := h.Buffer()
	for range granted/datagramSize + 1 {
		Forward(key, time.Now(), payload)
		forwarded++
	}
	frame := 15 + len(key) + datagramSize
	head := make([]byte, 16*frame)
	if _, err := io.ReadFull(taking.conn, head); err != nil {
		t.Fatal(err)
	}

	if err := h.End(h.Newest()); !errors.Is(err, ErrTakerStalled) {
		t.Fatalf("End returned %v, want %v", err, ErrTakerStalled)
	}
	rest, err := io.ReadAll(taking.conn)
	if err != nil {
		t.Fatal(err)
	}
	whole := 0
	in := bufio.NewReader(bytes.NewReader(append(head, rest...)))
	for kind, err := in.ReadByte(); err == nil; kind, err = in.ReadByte() {
		if kind != frameDatagram {
			err = readBody(in, new(any))
		} else if _, _, err = readDatagram(in); err == nil {
			whole++
		}
		if err != nil {
			break
		}
	}
	if whole <= stalled {
		t.Fatalf("the taker read %d datagrams whole, the stall at the %dth: End's write took none it kept whole",
			whole, stalled)
	}
	t.Logf("%d datagrams forwarded, the stall at the %dth, %d read whole", forwarded, stalled, whole)
	if datagrams, size := h.Discarded(); datagrams != forwarded-whole || size != datagrams*datagramSize {
		t.Errorf("End discarded %d datagrams of %d bytes, want %d of %d", datagrams, size,
			forwarded-whole, (forwarded-whole)*datagramSize)
	}
}

// TestEndCountsAFrameItsShortWriteEndsOnAsSent is #2689's boundary, which a
// kernel's short write does not land on at will: a write ending exactly where
// a kept datagram's frame ends delivered that frame whole, so only the frames
// after it are discarded. A kept frame that is not a datagram is never counted.
func TestEndCountsAFrameItsShortWriteEndsOnAsSent(t *testing.T) {
	h := &Handoff{}
	h.keep(datagramFrame("udp://in", time.Now(), make([]byte, 10)), 4) // the stall's, its head sent
	h.keep(datagramFrame("udp://in", time.Now(), make([]byte, 20)), 0)
	boundary := len(h.kept)
	refused, err := encodeFrame(frameRefused, "a reason")
	if err != nil {
		t.Fatal(err)
	}
	h.keep(refused, 0) // past the write too, and no datagram
	h.keep(datagramFrame("udp://in", time.Now(), make([]byte, 30)), 0)

	h.discard(boundary)
	if datagrams, size := h.Discarded(); datagrams != 1 || size != 30 {
		t.Errorf("a write of %d bytes, ending on the second datagram's frame, discarded %d datagrams of %d "+
			"bytes, want the third alone, 1 of 30", boundary, datagrams, size)
	}
}

// TestATakeoverOfAnotherProtocolVersionIsRefusedBeforeTheSeal is #2348 (the
// user, 2026-11-24) on the running node's half: the header carries its
// version, and a taker that answers another, or none (one from before
// versions, whose first frame is a cut), has the same-cut gate decided against
// the takeover, with an error naming both versions, so the node refuses it
// before the seal and runs on. With no track to gate, the gate waits for the
// version rather than passing at once.
func TestATakeoverOfAnotherProtocolVersionIsRefusedBeforeTheSeal(t *testing.T) {
	cut := mustFrame(t, frameCut, Cut{Track: api.TrackRef{Channel: "one", Track: "video"}, Seg: 1})
	for _, tc := range []struct {
		name  string
		first []byte
		names string // "" agrees
	}{
		{name: "this version", first: mustFrame(t, frameVersion, Version)},
		{name: "another version", first: mustFrame(t, frameVersion, Version+1),
			names: fmt.Sprintf("version %d, the taker version %d", Version, Version+1)},
		{name: "none sent", first: cut, names: fmt.Sprintf("version %d, the taker version 0 (none sent", Version)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := handoffPath(t)
			listener, err := Listen(path)
			if err != nil {
				t.Fatalf("Listen: %v", err)
			}
			handed, finish, served := make(chan *Handoff, 1), make(chan struct{}), make(chan error, 1)
			go func() {
				served <- Serve(listener, func() Offer { return Offer{} },
					func(h *Handoff) { h.GateOn(nil); handed <- h; <-finish })
			}()
			t.Cleanup(func() {
				close(finish)
				_ = listener.Close()
				<-served
			})
			conn, err := net.Dial("unix", path)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = conn.Close() })
			var head header
			if err := readBody(conn, &head); err != nil || head.Version != Version {
				t.Fatalf("the header read %+v (%v), want version %d", head, err, Version)
			}
			h := <-handed
			select {
			case <-h.Agreed():
				t.Fatalf("the gate was decided (%v) before the taker's version arrived", h.GateErr())
			default:
			}
			if _, err := conn.Write(tc.first); err != nil {
				t.Fatal(err)
			}
			waitFor(t, h.Agreed(), "the gate's decision")
			err = h.GateErr()
			if tc.names == "" {
				if err != nil {
					t.Fatalf("a taker of this version was refused: %v", err)
				}
				return
			}
			if !errors.Is(err, ErrVersion) || !strings.Contains(err.Error(), tc.names) {
				t.Fatalf("the gate decided %v, want ErrVersion naming %q", err, tc.names)
			}
		})
	}
}

// TestTheHandoffProtocolIsVersion1 is #2402-S2: the header a running node
// sends says version 1. A build at another version refuses every takeover by,
// or of, a build at 1, so moving it is a protocol change made on purpose, here,
// not a constant that drifted.
func TestTheHandoffProtocolIsVersion1(t *testing.T) {
	path := handoffPath(t)
	listener, err := Listen(path)
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	finish, served := make(chan struct{}), make(chan error, 1)
	go func() { served <- Serve(listener, func() Offer { return Offer{} }, func(*Handoff) { <-finish }) }()
	t.Cleanup(func() {
		close(finish)
		_ = listener.Close()
		<-served
	})
	conn, err := net.Dial("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	var head header
	if err := readBody(conn, &head); err != nil || head.Version != 1 {
		t.Fatalf("the running node's header read %+v (%v), want version 1", head, err)
	}
}

func mustFrame(t *testing.T, kind byte, body any) []byte {
	t.Helper()
	frame, err := encodeFrame(kind, body)
	if err != nil {
		t.Fatal(err)
	}
	return frame
}

// TestATakerRefusesARunningNodeOfAnotherProtocolVersion is #2348's taker
// half: a header of another version, or none (a running node from before
// versions), ends Takeover with ErrVersion naming both, before any
// seal, and the taker still answers with its own version for the running node
// to refuse by.
func TestATakerRefusesARunningNodeOfAnotherProtocolVersion(t *testing.T) {
	for _, tc := range []struct {
		name   string
		header string
		names  string
	}{
		{name: "none sent", header: `{"sockets":null,"anchors":null,"forwarded":0}`,
			names: fmt.Sprintf("version 0 (none sent: a build from before versions), the taker version %d", Version)},
		{name: "another version", header: fmt.Sprintf(`{"version":%d}`, Version+1),
			names: fmt.Sprintf("version %d, the taker version %d", Version+1, Version)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := handoffPath(t)
			listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = listener.Close() })
			answered := make(chan string, 1)
			go func() {
				conn, err := listener.Accept()
				if err != nil {
					answered <- err.Error()
					return
				}
				defer func() { _ = conn.Close() }()
				frame := binary.BigEndian.AppendUint32(nil, uint32(len(tc.header))) //nolint:gosec // a short test header
				_, _ = conn.Write(append(frame, tc.header...))
				var kind [1]byte
				var version int
				if _, err := io.ReadFull(conn, kind[:]); err != nil || kind[0] != frameVersion {
					answered <- fmt.Sprintf("frame %q (%v)", kind[0], err)
					return
				}
				if err := readBody(conn, &version); err != nil {
					answered <- err.Error()
					return
				}
				answered <- strconv.Itoa(version)
			}()
			taking, err := Takeover(t.Context(), path)
			if err == nil {
				taking.Close()
			}
			if !errors.Is(err, ErrVersion) || !strings.Contains(err.Error(), tc.names) {
				t.Fatalf("Takeover = %v, want ErrVersion naming %q", err, tc.names)
			}
			if got := <-answered; got != strconv.Itoa(Version) {
				t.Errorf("the taker answered %s, want version %d", got, Version)
			}
		})
	}
}

// unreadable is a frame of kind whose body is framed but is not JSON.
func unreadable(kind byte) []byte { return []byte{kind, 0, 0, 0, 1, '{'} }

// servedHandoff is the running node's half of a takeover whose taker the test
// writes raw frames as, the header read. The gate judges every track, so only
// a frame decides it.
func servedHandoff(t *testing.T) (*Handoff, net.Conn) {
	t.Helper()
	path := handoffPath(t)
	listener, err := Listen(path)
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	handed, finish, served := make(chan *Handoff, 1), make(chan struct{}), make(chan error, 1)
	go func() {
		served <- Serve(listener, func() Offer { return Offer{} }, func(h *Handoff) { handed <- h; <-finish })
	}()
	t.Cleanup(func() {
		close(finish)
		_ = listener.Close()
		<-served
	})
	conn, err := net.Dial("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	var head header
	if err := readBody(conn, &head); err != nil {
		t.Fatalf("reading the header: %v", err)
	}
	return <-handed, conn
}

// TestABadFrameFromTheTakerDecidesTheGateWithItsError is SM5.A9 (#2666): an
// unknown frame, or a 'V' or 'C' whose body does not read, ends the running
// node's wait for the answer with the gate decided by that error, which its
// caller logs as a refusal before the seal, not as a taker gone away. The taker
// closes after the frame, so a reader that skipped it reads the taker gone.
func TestABadFrameFromTheTakerDecidesTheGateWithItsError(t *testing.T) {
	version := mustFrame(t, frameVersion, Version)
	for _, tc := range []struct {
		name string
		sent []byte
		says string
	}{
		{name: "unknown frame", sent: append(slices.Clone(version), 'X'), says: "the taker sent an unknown frame 'X'"},
		{name: "unreadable V", sent: unreadable(frameVersion), says: "reading the taker's hand-off protocol version"},
		{name: "unreadable C", sent: append(slices.Clone(version), unreadable(frameCut)...),
			says: "reading the taker's cut"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, conn := servedHandoff(t)
			if _, err := conn.Write(tc.sent); err != nil {
				t.Fatal(err)
			}
			_ = conn.Close()
			waitFor(t, h.Answered(), "the running node reading the taker's frames")
			if err := h.GateErr(); err == nil || errors.Is(err, ErrTakerGone) || !strings.Contains(err.Error(), tc.says) {
				t.Fatalf("the gate was decided by %v, want the error %q, not the taker gone", err, tc.says)
			}
		})
	}
}

// rawTaking is a taker on a hand-off connection whose running node the test
// writes raw frames as, with one queue under key.
func rawTaking(t *testing.T, key string) (*Taking, net.Conn) {
	t.Helper()
	path := handoffPath(t)
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	conn, err := net.DialUnix("unix", nil, &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	running, err := listener.Accept()
	if err != nil {
		_ = conn.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = running.Close() })
	taking := newTaking(Offer{Sockets: map[string]*os.File{key: nil}}, conn)
	t.Cleanup(taking.Close)
	return taking, running
}

// TestABadFrameFromTheRunningNodeEndsTheTakeover is SM6.B5 and SM6.B16
// (#2666): before the seal an unknown frame, or an 'S' whose body does not
// read, is the takeover's outcome and ends the queues unhanded, so the taker
// reads no socket. After the seal an unknown frame reads as the connection's
// end with no 'E': no outcome, the queues open until Hand hands them, and no
// line says a frame was bad, which this pins. The running node stays
// connected, so a reader that skipped the frame never ends.
func TestABadFrameFromTheRunningNodeEndsTheTakeover(t *testing.T) {
	const key = "udp://127.0.0.1:1"
	sealed := mustFrame(t, frameSealed, map[api.ChannelID]api.Term{})
	for _, tc := range []struct {
		name string
		sent []byte
		says string // "" is after the seal
	}{
		{name: "unknown frame before the seal", sent: []byte{'X'}, says: "the running node sent an unknown frame 'X'"},
		{name: "unreadable S", sent: unreadable(frameSealed), says: "reading the running node's seal"},
		{name: "unknown frame after the seal", sent: append(slices.Clone(sealed), 'X')},
	} {
		t.Run(tc.name, func(t *testing.T) {
			taking, running := rawTaking(t, key)
			if _, err := running.Write(tc.sent); err != nil {
				t.Fatal(err)
			}
			go taking.receive()
			waitFor(t, taking.Gone(), "the taker reading the bad frame")
			q := taking.queues[key]
			if tc.says != "" {
				if err := taking.Outcome(); err == nil || !strings.Contains(err.Error(), tc.says) {
					t.Fatalf("the takeover's outcome is %v, want the error %q", err, tc.says)
				}
				if !q.done || q.handed {
					t.Errorf("the queue ended=%v handed=%v, want ended unhanded", q.done, q.handed)
				}
				return
			}
			if err := taking.Outcome(); err != nil {
				t.Fatalf("the sealed takeover's outcome is %v", err)
			}
			if q.done {
				t.Fatalf("the queue ended handed=%v before Hand, want it open as at an end with no 'E'", q.handed)
			}
			taking.Hand()
			if !q.done || !q.handed {
				t.Errorf("after Hand the queue ended=%v handed=%v, want ended handed", q.done, q.handed)
			}
		})
	}
}
