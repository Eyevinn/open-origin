package ingest

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	srt "github.com/datarhei/gosrt"

	"github.com/Eyevinn/open-origin/internal/demux"
	"github.com/Eyevinn/open-origin/internal/testsupport"
)

// Every door drains the same way (NFR-13, SM3, #1724): from the drain on, a new
// session is refused as RefusedDraining on the door's own refusal path, and a
// live one keeps delivering until its channel stops. These are the three
// doors' halves of that sentence; the node's order of phases is
// output.Listeners' and cmd/open-origin's.

// A draining SRT door refuses a new caller and keeps the connection it holds.
func TestADrainingSRTDoorRefusesANewCallerAndKeepsItsLiveOne(t *testing.T) {
	rig := newSRTRig(t, nil)
	arriving := rig.register(t, "ladder/hi")

	incumbent, err := rig.dial("#!::r=ladder/hi", "")
	if err != nil {
		t.Fatalf("dialling a registered route: %v", err)
	}
	defer func() { _ = incumbent.Close() }()
	var taken srtConnection
	select {
	case taken = <-arriving:
	case <-time.After(testsupport.WaitCap(t)):
		t.Fatal("no connection reached the registered route")
	}
	reader := &srtReader{
		conn: taken.conn, peer: taken.peer, buffer: make([]byte, srt.MAX_PAYLOAD_SIZE),
		clock: rig.clock, input: "hi", edge: "ingest-demux", admitted: taken.held,
	}
	defer func() { _ = reader.Close() }()

	rig.door.Drain()

	if late, err := rig.dial("#!::r=ladder/hi", ""); err == nil {
		_ = late.Close()
		t.Fatal("a draining door admitted a new caller")
	}
	waitForRefusal(t, rig.report, RefusedDraining)

	payload := make([]byte, datagramSize)
	for off := 0; off < len(payload); off += demux.PacketSize {
		payload[off] = 0x47
	}
	if _, err := incumbent.Write(payload); err != nil {
		t.Fatalf("the live caller's write after the drain began: %v", err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), testsupport.WaitCap(t))
	defer cancel()
	got, _, err := reader.ReadDatagram(ctx)
	if err != nil {
		t.Fatalf("the live connection was not kept through the drain: %v", err)
	}
	if len(got) != datagramSize {
		t.Errorf("the live connection delivered %d bytes after the drain began, want %d", len(got), datagramSize)
	}
}

// A draining eRTMP door refuses a new publish, even with the right key, and
// keeps the publisher it holds.
func TestADrainingERTMPDoorRefusesANewPublishAndKeepsItsLiveOne(t *testing.T) {
	var draining atomic.Bool
	rig := newERTMPRigWith(t, ertmpRigOptions{
		app: "live", key: "the-key", republish: "replace",
		tracks:   []demux.TrackBinding{{ID: videoTrack, Kind: demux.KindVideo}},
		draining: draining.Load,
	})

	go func() {
		_ = publishERTMP(t, rig.listener.Addr(), "live", "the-key", ertmpFeed{frames: 400, stepMS: 40})
	}()
	open, err := rig.open(t.Context())
	if err != nil {
		t.Fatalf("awaiting the first publish: %v", err)
	}
	defer func() { _ = open.close() }()
	before := drainERTMP(t, open, 30)

	draining.Store(true)

	// Under replace the right key would replace the incumbent; at the drain
	// it is a new session, and refused.
	if err := publishERTMP(t, rig.listener.Addr(), "live", "the-key", ertmpFeed{frames: 1, stepMS: 40}); err != nil {
		t.Logf("the late publisher's own error, which is expected: %v", err)
	}
	waitForERTMPRefusal(t, rig, TransportERTMP+"/"+RefusedDraining)

	after := drainERTMP(t, open, 10)
	if after[0].DTS <= before[len(before)-1].DTS {
		t.Errorf("the live publisher's timeline went backwards over the drain: %d then %d",
			before[len(before)-1].DTS, after[0].DTS)
	}
}

// A draining CMAF-Ingest door refuses a new source with 503 and no
// Retry-After, and nothing of it reaches the session.
func TestADrainingCMAFIngestDoorRefusesANewSource(t *testing.T) {
	door, refusals, clock := testDoor(t, CMAFIngestAuth{Mode: CMAFIngestAuthNone}, Limits{}, 0)
	_, session := testBranch(t, door, clock, "/live/ch1", "v1080")
	door.Drain()

	body := encodeInit(t, testAVCInit(t, 90000))
	body = append(body, testFragment(t, 1, 0, testVideoSamples(1, 3600), 64)...)
	response := post(t, door, "/live/ch1/v1080", body, nil)
	if response.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("status = %d, want %d", response.StatusCode, http.StatusServiceUnavailable)
	}
	if got := response.Header.Get("Retry-After"); got != "" {
		t.Errorf("Retry-After = %q: a draining node will not be ready again", got)
	}
	if got := refusals.count(TransportCMAFIngest, RefusedDraining); got != 1 {
		t.Errorf("counted %d %s refusals, want 1", got, RefusedDraining)
	}
	select {
	case unit := <-session.units:
		t.Errorf("a unit with DTS %d of a refused source reached the session", unit.DTS)
	default:
	}
}

// A CMAF POST in flight when the drain begins keeps delivering: it is ended by
// its channel stopping, not by the drain (user, 2026-11-12).
func TestADrainingCMAFIngestDoorKeepsThePostInFlight(t *testing.T) {
	door, refusals, clock := testDoor(t, CMAFIngestAuth{Mode: CMAFIngestAuthNone}, Limits{}, 0)
	_, session := testBranch(t, door, clock, "/live/ch1", "v1080")

	body, writer := io.Pipe()
	request := httptest.NewRequest(http.MethodPost, "/live/ch1/v1080", body)
	request.RemoteAddr = "10.1.2.3:44444"
	request.ContentLength = -1
	recorder := httptest.NewRecorder()
	served := make(chan struct{})
	go func() {
		defer close(served)
		door.ServeHTTP(recorder, request)
	}()

	receive := func(want int) {
		t.Helper()
		deadline := time.After(testsupport.WaitCap(t))
		for got := 0; got < want; got++ {
			select {
			case <-session.units:
			case <-deadline:
				t.Fatalf("the session received %d units, want %d", got, want)
			}
		}
	}
	first := encodeInit(t, testAVCInit(t, 90000))
	first = append(first, testFragment(t, 1, 0, testVideoSamples(1, 3600), 64)...)
	if _, err := writer.Write(first); err != nil {
		t.Fatalf("writing the first fragment: %v", err)
	}
	receive(1)

	door.Drain()

	if _, err := writer.Write(testFragment(t, 2, 3600, testVideoSamples(3, 3600), 64)); err != nil {
		t.Fatalf("the POST in flight was ended by the drain: %v", err)
	}
	receive(3)
	_ = writer.Close()
	select {
	case <-served:
	case <-time.After(testsupport.WaitCap(t)):
		t.Fatal("the POST was not answered after its body ended")
	}
	if recorder.Code != http.StatusOK {
		t.Errorf("status = %d, want 200", recorder.Code)
	}
	if got := refusals.count(TransportCMAFIngest, RefusedDraining); got != 0 {
		t.Errorf("the POST in flight was refused %d times as %s", got, RefusedDraining)
	}
}
