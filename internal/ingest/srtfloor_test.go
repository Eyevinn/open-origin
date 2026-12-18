package ingest

import (
	"bytes"
	"errors"
	"net"
	"syscall"
	"testing"
	"time"

	srt "github.com/datarhei/gosrt"

	"github.com/Eyevinn/open-origin/internal/demux"
	"github.com/Eyevinn/open-origin/internal/testsupport"
)

// The SRT floor this package reads against, asserted at compile time and then
// measured.
//
// github.com/datarhei/gosrt entered go.mod at v0.11.0 with this file as its
// importer, on internal/slate/hi265floor_test.go's model and for its reason: a
// module nothing imports is a module `go mod tidy` deletes, and rather than
// import the library for nothing, this pins the exact surface the SRT task was
// planned against. So it is not a test of gosrt. It is a test of the
// assumptions the plan rests on, in the package that would have to change if
// one of them moved.
//
// **It is datarhei/gosrt and not Eyevinn/gosrt.** The fork named in
// REQUIREMENTS.md's dependency table is v0.4.1 and stale; the upstream this
// pins is v0.13.0 and is where the protocol work happens. ING-4's departure
// paragraph in REQUIREMENTS.md records the choice, and docs/internal/reuse-risks.md
// R-4 says why the fork's name cannot be imported.
//
// The compile-time half is the signatures. The measured half is the answers,
// because a bump that keeps a signature and changes what it returns is the
// failure a var _ cannot see — an admission decision that stopped being able to
// read the streamid, a TLPKTDROP default that flipped, a payload size that no
// longer holds seven transport packets.
//
// **No rendezvous and no bonding.** The library implements neither and this
// epic builds neither, which the ConnType assertion below states as a fact
// about the vocabulary rather than as a comment: three connection outcomes,
// none of them a rendezvous.
var (
	_ func(string, string, srt.Config) (srt.Listener, error) = srt.Listen
	_ func(string, string, srt.Config) (srt.Conn, error)     = srt.Dial
	_ func() srt.Config                                      = srt.DefaultConfig

	// The door sizes its UDP socket through this hook, new in v0.12.0: it runs
	// on the raw socket before the bind (#1359).
	_ func(string, string, syscall.RawConn) error = srt.Config{}.ListenerControl
)

// The two interfaces, method by method, so that a shape change fails here
// rather than at the one call site in srt.go.
//
// Accept2 and not the AcceptFunc-taking Accept: the callback form is deprecated
// in this version, staticcheck refuses a deprecated call, and the shape is
// better for this door anyway — the admission decision runs on the accept
// goroutine this package owns, so the guard around it is one this package can
// place (see srt.go's listener).
type srtListenerFloor interface {
	Accept2() (srt.ConnRequest, error)
	Close()
	Addr() net.Addr
}

// The request is where every admission decision this door makes reads its
// evidence: the streamid that routes it, whether the peer encrypted, the
// passphrase setter that is the only way to decrypt it, and the peer address
// the allowlist and the attempt bound name it by.
type srtRequestFloor interface {
	StreamId() string
	IsEncrypted() bool
	SetPassphrase(string) error
	RemoteAddr() net.Addr
	Accept() (srt.Conn, error)
	Reject(srt.RejectionReason)
}

type srtConnFloor interface {
	Read([]byte) (int, error)
	Stats(*srt.Statistics)
	RemoteAddr() net.Addr
	StreamId() string
	Close() error
}

var (
	_ srtListenerFloor = (srt.Listener)(nil)
	_ srtRequestFloor  = (srt.ConnRequest)(nil)
	_ srtConnFloor     = (srt.Conn)(nil)
)

// TestTheSRTFloorIsWhatTheTaskPlannedAgainst reads the gosrt facts the task file
// states as given.
func TestTheSRTFloorIsWhatTheTaskPlannedAgainst(t *testing.T) {
	t.Parallel()

	defaults := srt.DefaultConfig()

	// 120 ms is the protocol's own default and is what the schema's
	// `latency: *"120ms"` was written to agree with. A library default that
	// moved would leave a document that says nothing asking for something the
	// schema's comment does not describe.
	if defaults.ReceiverLatency != 120*time.Millisecond {
		t.Errorf("DefaultConfig().ReceiverLatency = %v, want 120ms: the schema's own default is written to match it",
			defaults.ReceiverLatency)
	}

	// TLPKTDROP on is what makes a too-late packet a *gap* rather than a stall,
	// which is the whole of this transport's loss story at the demux edge: the
	// receiver gives up on a retransmission and delivers what it has. With it
	// off, the reader would block behind a packet that is never coming and the
	// counted-gap criterion would be unreachable.
	if !defaults.TooLatePacketDrop {
		t.Error("DefaultConfig().TooLatePacketDrop = false, want true: a too-late packet must be a counted gap, never a stall")
	}

	// EnforcedEncryption on means the library itself refuses a peer whose
	// passphrase disagrees with ours. The door still refuses an *unencrypted*
	// connection to an input that has a passphrase, because that case never
	// reaches a key comparison at all.
	if !defaults.EnforcedEncryption {
		t.Error("DefaultConfig().EnforcedEncryption = false, want true: a peer with the wrong key must not be admitted")
	}

	// The caller's connect timeout, which is what bounds one turn of the
	// branch's redial loop against an SRT peer that is not there.
	if defaults.ConnectionTimeout != 3*time.Second {
		t.Errorf("DefaultConfig().ConnectionTimeout = %v, want 3s", defaults.ConnectionTimeout)
	}

	// "live" and not "file": a contribution feed is paced, and the file-mode
	// congestion controller would buffer rather than drop.
	if defaults.TransmissionType != "live" {
		t.Errorf("DefaultConfig().TransmissionType = %q, want \"live\"", defaults.TransmissionType)
	}

	// The reader's buffer is sized from this and not from a multiple of 188
	// plus one: see srtReader's comment for why the UDP truncation trick is not
	// what protects here.
	if srt.MAX_PAYLOAD_SIZE != srt.MAX_MSS_SIZE-srt.UDP_HEADER_SIZE-srt.SRT_HEADER_SIZE {
		t.Errorf("MAX_PAYLOAD_SIZE = %d, want MSS minus both headers", srt.MAX_PAYLOAD_SIZE)
	}
	if datagramSize > srt.MAX_PAYLOAD_SIZE {
		t.Errorf("the standard %d-byte transport-stream payload does not fit gosrt's %d-byte maximum message",
			datagramSize, srt.MAX_PAYLOAD_SIZE)
	}

	// The streamid bound this file's parser takes from the library. gosrt
	// refuses to send a longer one; the parser refuses to read one, because a
	// peer that is not gosrt is under no such restraint.
	if srt.MAX_STREAMID_SIZE != 512 {
		t.Errorf("MAX_STREAMID_SIZE = %d, want the protocol's 512", srt.MAX_STREAMID_SIZE)
	}

	// Three outcomes and no fourth. A rendezvous connection would be a fourth,
	// and the epic builds none — stated here so a library that grew one is
	// noticed by the task that would have to decide about it.
	if srt.REJECT|srt.PUBLISH|srt.SUBSCRIBE != 0b111 {
		t.Errorf("ConnType vocabulary = {%d, %d, %d}, want the three the plan was written against",
			srt.REJECT, srt.PUBLISH, srt.SUBSCRIBE)
	}
}

// TestGosrtValidateForcesTheLiveFieldsTheDoorNeverSets pins what ING-4's
// departure paragraph leans on: TSBPD, TLPKTDROP and live congestion control
// are not settings, because gosrt's Config.Validate, which Listen and Dial both
// run on their own copy of the config, forces them on, and NAKReport with them.
//
// The door's listener config (NewSRTDoor) and the caller's (dialSRTCaller) both
// start from DefaultConfig, which already carries all four on, so a gosrt whose
// Validate stopped forcing them would change nothing either config holds today
// and would fail no test that dials or listens. So the test starts from that
// same DefaultConfig with the four turned off and asks Validate to turn them
// back on. It does not pin that Listen and Dial call Validate: a gosrt that
// stopped calling it would pass here, and the door would still get the four
// from DefaultConfig.
func TestGosrtValidateForcesTheLiveFieldsTheDoorNeverSets(t *testing.T) {
	t.Parallel()

	config := srt.DefaultConfig()
	config.TSBPDMode = false
	config.TooLatePacketDrop = false
	config.NAKReport = false
	config.Congestion = "file"

	if err := config.Validate(); err != nil {
		t.Fatalf("Validate on DefaultConfig with the forced fields off = %v, want nil: "+
			"the library is meant to force them on, not refuse the config", err)
	}

	if !config.TSBPDMode {
		t.Error("Validate left TSBPDMode off: SRT's reordering is gosrt's TSBPD (ING-6), " +
			"which ING-4 says every Listen and Dial forces")
	}
	if !config.TooLatePacketDrop {
		t.Error("Validate left TooLatePacketDrop off: a too-late packet must be a counted gap, never a stall, " +
			"and ING-4 says every Listen and Dial forces TLPKTDROP")
	}
	if !config.NAKReport {
		t.Error("Validate left NAKReport off: v0.13.0 forces it with the live profile, " +
			"so a version that does not is one whose live profile moved")
	}
	if config.Congestion != "live" {
		t.Errorf("Validate left Congestion = %q, want \"live\": ING-4 says every Listen and Dial forces "+
			"live congestion control", config.Congestion)
	}
}

// TestAnEncryptedSRTMessageSurvivesTheHandshakeTheDoorWillPerform is the
// measured half: one round trip through exactly the calls the door makes, so
// that a bump which keeps every signature and changes an answer fails here.
//
// It is a real socket on loopback rather than a fake, because the facts it
// pins — that the streamid reaches the accept decision, that IsEncrypted is
// true before any key has been supplied, that SetPassphrase is what makes the
// payload readable, and that a 1316-byte write arrives as one 1316-byte
// message — are all properties of the handshake and of the message API, and a
// fake would be asserting this test's own beliefs about them.
func TestAnEncryptedSRTMessageSurvivesTheHandshakeTheDoorWillPerform(t *testing.T) {
	t.Parallel()

	const (
		streamID   = "#!::r=ladder/hi"
		passphrase = "a-passphrase-of-at-least-ten-bytes"
	)

	listenConfig := srt.DefaultConfig()
	listener, err := srt.Listen("srt", "127.0.0.1:0", listenConfig)
	if err != nil {
		t.Fatalf("listening: %v", err)
	}
	defer listener.Close()

	type accepted struct {
		id        string
		encrypted bool
		payload   []byte
		err       error
	}
	done := make(chan accepted, 1)
	go func() {
		out := accepted{}
		request, acceptErr := listener.Accept2()
		if acceptErr != nil {
			out.err = acceptErr
			done <- out
			return
		}
		// Exactly the three reads the door's admission decision makes, in the
		// order it makes them, and before any payload byte exists.
		out.id, out.encrypted = request.StreamId(), request.IsEncrypted()
		if setErr := request.SetPassphrase(passphrase); setErr != nil {
			request.Reject(srt.REJ_BADSECRET)
			out.err = setErr
			done <- out
			return
		}
		conn, acceptErr := request.Accept()
		if acceptErr != nil {
			out.err = acceptErr
			done <- out
			return
		}
		defer func() { _ = conn.Close() }()

		buffer := make([]byte, srt.MAX_PAYLOAD_SIZE)
		read, readErr := conn.Read(buffer)
		if readErr != nil {
			out.err = readErr
			done <- out
			return
		}
		out.payload = bytes.Clone(buffer[:read])
		done <- out
	}()

	dialConfig := srt.DefaultConfig()
	dialConfig.StreamId = streamID
	dialConfig.Passphrase = passphrase
	conn, err := srt.Dial("srt", listener.Addr().String(), dialConfig)
	if err != nil {
		t.Fatalf("dialling: %v", err)
	}
	defer func() { _ = conn.Close() }()

	// Seven 188-byte packets with their sync bytes in place: the standard
	// transport-stream-over-SRT payload, and the one packets() has to accept
	// unchanged.
	payload := make([]byte, datagramSize)
	for off := 0; off < len(payload); off += demux.PacketSize {
		payload[off] = 0x47
	}
	if _, err := conn.Write(payload); err != nil {
		t.Fatalf("writing one %d-byte message: %v", len(payload), err)
	}

	select {
	case got := <-done:
		if got.err != nil {
			t.Fatalf("the accept side failed: %v", got.err)
		}
		if got.id != streamID {
			t.Errorf("StreamId() = %q, want %q: the streamid is the whole of what routes a connection",
				got.id, streamID)
		}
		if !got.encrypted {
			t.Error("IsEncrypted() = false on a connection dialled with a passphrase: " +
				"the door refuses an unencrypted peer on this reading")
		}
		if !bytes.Equal(got.payload, payload) {
			t.Errorf("the message arrived as %d bytes, want the %d written unchanged",
				len(got.payload), len(payload))
		}
	case <-time.After(testsupport.WaitCap(t)):
		t.Fatal("no message reached the accept side")
	}
}

// TestAnSRTListenerCloseEndsAcceptWithItsOwnError pins the shutdown fact the
// listener's loop is written against: a closed listener ends Accept2 with
// srt.ErrListenerClosed and not with an arbitrary error, so a deliberate stop
// is distinguishable from a failure — the same distinction internal/output's
// AcceptLoop contract draws with net.ErrClosed.
func TestAnSRTListenerCloseEndsAcceptWithItsOwnError(t *testing.T) {
	t.Parallel()

	listener, err := srt.Listen("srt", "127.0.0.1:0", srt.DefaultConfig())
	if err != nil {
		t.Fatalf("listening: %v", err)
	}

	failed := make(chan error, 1)
	go func() {
		_, acceptErr := listener.Accept2()
		failed <- acceptErr
	}()
	listener.Close()

	select {
	case acceptErr := <-failed:
		if !errors.Is(acceptErr, srt.ErrListenerClosed) {
			t.Errorf("Accept2 after Close = %v, want srt.ErrListenerClosed", acceptErr)
		}
	case <-time.After(testsupport.WaitCap(t)):
		t.Fatal("Accept2 did not return after the listener was closed")
	}
}
