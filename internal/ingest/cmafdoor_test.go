package ingest

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Eyevinn/mp4ff/mp4"

	"github.com/Eyevinn/fluxpackr/internal/demux"
	"github.com/Eyevinn/fluxpackr/internal/timing"
	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// recordingRefusals is the DoorReporter half every door test asserts against.
type recordingRefusals struct {
	mu    sync.Mutex
	byWho map[string]int
}

func (r *recordingRefusals) DoorRefused(door, reason string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.byWho == nil {
		r.byWho = map[string]int{}
	}
	r.byWho[door+"/"+reason]++
}

func (r *recordingRefusals) count(door, reason string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.byWho[door+"/"+reason]
}

// testDoor installs a door for the length of one test and takes it out again.
//
// The door is a package-level singleton because it is a node-level listener
// (cmafingest.go's header), so a test that installed one and left it would make
// the next test's NewCMAFIngestDoor fail. These tests therefore do not run in
// parallel with each other, which is also true of the thing they model: a node
// has one door.
func testDoor(t *testing.T, auth CMAFIngestAuth, limits Limits, budget int64) (
	*CMAFIngestDoor, *recordingRefusals, *timing.ScriptedClock) {

	t.Helper()
	clock := timing.NewScriptedClock(time.Date(2026, 9, 15, 12, 0, 0, 0, time.UTC))
	refusals := &recordingRefusals{}
	handler, err := NewCMAFIngestDoor(CMAFIngestOptions{
		Auth:           auth,
		Limits:         limits,
		Clock:          clock,
		Report:         refusals,
		Logger:         slog.New(slog.DiscardHandler),
		FragmentBudget: budget,
	})
	if err != nil {
		t.Fatalf("building the door: %v", err)
	}
	t.Cleanup(func() { _ = handler.Close() })
	return handler, refusals, clock
}

// testBranch is one input bound to a door, with the session its POSTs deliver
// into.
func testBranch(t *testing.T, door *CMAFIngestDoor, clock timing.Scheduler, path string,
	tracks ...api.TrackID) (*branch, *cmafSession) {

	t.Helper()
	bindings := make([]demux.TrackBinding, 0, len(tracks))
	for _, id := range tracks {
		bindings = append(bindings, demux.TrackBinding{ID: id, Kind: demux.KindVideo})
	}
	b := newBranch(
		CompositeOptions{Channel: "ch1", Clock: clock, Heartbeat: time.Hour},
		InputSpec{
			Name:    "encoder-a",
			Address: Address{Transport: TransportCMAFIngest, Path: path},
			Tracks:  bindings,
		}, slog.New(slog.DiscardHandler), dialCMAFIngest)

	session, err := door.attach(b, normaliseIngestPath(path))
	if err != nil {
		t.Fatalf("attaching a branch: %v", err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return b, session
}

// answer is what one POST got back, read out so no *http.Response outlives the
// call.
type answer struct {
	StatusCode int
	Header     http.Header
	Body       []byte
}

func post(t *testing.T, door *CMAFIngestDoor, path string, body []byte, header func(*http.Request)) answer {
	t.Helper()
	request := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
	request.RemoteAddr = "10.1.2.3:44444"
	if body == nil {
		request.ContentLength = 0
	}
	if header != nil {
		header(request)
	}
	recorder := httptest.NewRecorder()
	door.ServeHTTP(recorder, request)
	return answer{
		StatusCode: recorder.Code,
		Header:     recorder.Header(),
		Body:       recorder.Body.Bytes(),
	}
}

// Both POST shapes reach the same units through the door: a long-running body
// carrying a CMAF header and two fragments, and three separate requests
// carrying the same bytes.
func TestBothPostShapesReachTheSameUnitsThroughTheDoor(t *testing.T) {
	header := encodeInit(t, testAVCInit(t, 90000))
	first := testFragment(t, 1, 0, testVideoSamples(2, 3600), 64)
	second := testFragment(t, 2, 7200, testVideoSamples(2, 3600), 64)

	drain := func(session *cmafSession, want int) []api.MediaUnit {
		t.Helper()
		var units []api.MediaUnit
		deadline := time.After(5 * time.Second)
		for len(units) < want {
			select {
			case unit := <-session.units:
				units = append(units, unit)
			case <-deadline:
				t.Fatalf("got %d units, want %d", len(units), want)
			}
		}
		return units
	}

	t.Run("one long-running POST", func(t *testing.T) {
		door, _, clock := testDoor(t, CMAFIngestAuth{Mode: CMAFIngestAuthNone}, Limits{}, 0)
		_, session := testBranch(t, door, clock, "/live/ch1", "v1080")

		body := append(append(append([]byte{}, header...), first...), second...)
		if response := post(t, door, "/live/ch1/v1080", body, nil); response.StatusCode != 200 {
			t.Fatalf("status = %d, want 200", response.StatusCode)
		}
		units := drain(session, 4)
		if units[0].DTS != 0 || units[2].DTS != 7200 {
			t.Errorf("DTS values are %d and %d, want 0 and 7200", units[0].DTS, units[2].DTS)
		}
	})

	t.Run("one POST per fragment to the same track URL", func(t *testing.T) {
		door, _, clock := testDoor(t, CMAFIngestAuth{Mode: CMAFIngestAuthNone}, Limits{}, 0)
		_, session := testBranch(t, door, clock, "/live/ch1", "v1080")

		for _, body := range [][]byte{header, first, second} {
			if response := post(t, door, "/live/ch1/v1080.cmfv", body, nil); response.StatusCode != 200 {
				t.Fatalf("status = %d, want 200", response.StatusCode)
			}
		}
		units := drain(session, 4)
		if units[0].DTS != 0 || units[2].DTS != 7200 {
			t.Errorf("DTS values are %d and %d, want 0 and 7200", units[0].DTS, units[2].DTS)
		}
	})

	t.Run("ffmpeg's templated object names", func(t *testing.T) {
		door, _, clock := testDoor(t, CMAFIngestAuth{Mode: CMAFIngestAuthNone}, Limits{}, 0)
		_, session := testBranch(t, door, clock, "/live/ch1", "stream0")

		// In order: the CMAF header before the fragment, which is §6.2 items
		// 2 and 3's own order and the order a map range would not keep.
		for _, each := range []struct {
			path string
			body []byte
		}{
			{path: "/live/ch1/stream0/init.m4s", body: header},
			{path: "/live/ch1/stream0/00001.m4s", body: first},
		} {
			if response := post(t, door, each.path, each.body, nil); response.StatusCode != 200 {
				t.Fatalf("%s: status = %d, want 200", each.path, response.StatusCode)
			}
		}
		if units := drain(session, 2); len(units) != 2 {
			t.Fatalf("got %d units", len(units))
		}
	})
}

// The credential is answered before a single body byte is read, and the refusal
// says nothing about which half was wrong.
func TestTheCredentialIsAnsweredBeforeABodyByteIsRead(t *testing.T) {
	for _, mode := range []struct {
		name       string
		auth       CMAFIngestAuth
		good, bad  func(*http.Request)
		challenge  string
		credential string
	}{
		{
			name:      "bearer",
			auth:      CMAFIngestAuth{Mode: CMAFIngestAuthBearer, Credential: []byte("s3cret-token")},
			good:      func(r *http.Request) { r.Header.Set("Authorization", "Bearer s3cret-token") },
			bad:       func(r *http.Request) { r.Header.Set("Authorization", "Bearer s3cret-toker") },
			challenge: `Bearer realm="cmaf-ingest"`,
		},
		{
			name: "basic",
			auth: CMAFIngestAuth{Mode: CMAFIngestAuthBasic, Credential: []byte("encoder:hunter2")},
			good: func(r *http.Request) {
				r.Header.Set("Authorization",
					"Basic "+base64.StdEncoding.EncodeToString([]byte("encoder:hunter2")))
			},
			bad: func(r *http.Request) {
				r.Header.Set("Authorization",
					"Basic "+base64.StdEncoding.EncodeToString([]byte("encoder:hunter3")))
			},
			challenge: `Basic realm="cmaf-ingest"`,
		},
	} {
		t.Run(mode.name, func(t *testing.T) {
			door, refusals, clock := testDoor(t, mode.auth, Limits{}, 0)
			testBranch(t, door, clock, "/live/ch1", "v1080")
			body := encodeInit(t, testAVCInit(t, 90000))

			for _, each := range []struct {
				name   string
				header func(*http.Request)
			}{
				{name: "no credential at all", header: nil},
				{name: "a malformed header", header: func(r *http.Request) {
					r.Header.Set("Authorization", "Basi")
				}},
				{name: "the wrong scheme", header: func(r *http.Request) {
					r.Header.Set("Authorization", "Digest nonce=1")
				}},
				{name: "the wrong credential", header: mode.bad},
			} {
				t.Run(each.name, func(t *testing.T) {
					before := refusals.count(TransportCMAFIngest, RefusedUnauthorized)
					counting := &byteCountingReader{from: bytes.NewReader(body)}
					request := httptest.NewRequest(http.MethodPost, "/live/ch1/v1080", counting)
					request.RemoteAddr = "10.1.2.3:44444"
					if each.header != nil {
						each.header(request)
					}
					recorder := httptest.NewRecorder()
					door.ServeHTTP(recorder, request)

					if recorder.Code != 401 {
						t.Errorf("status = %d, want 401", recorder.Code)
					}
					if got := recorder.Header().Get("WWW-Authenticate"); got != mode.challenge {
						t.Errorf("WWW-Authenticate = %q, want %q", got, mode.challenge)
					}
					if counting.n != 0 {
						t.Errorf("%d body bytes were read before the credential was answered", counting.n)
					}
					if payload := recorder.Body.Bytes(); len(payload) != 0 {
						t.Errorf("the refusal carried a body: %q", payload)
					}
					if after := refusals.count(TransportCMAFIngest, RefusedUnauthorized); after != before+1 {
						t.Errorf("the refusal counter went %d to %d", before, after)
					}
				})
			}

			if response := post(t, door, "/live/ch1/v1080", body, mode.good); response.StatusCode != 200 {
				t.Errorf("the right credential was answered %d", response.StatusCode)
			}

			// Authentication comes before the routing table, so an
			// unauthenticated peer learns nothing about which publishing points
			// this node holds: an unknown path with no credential is a 401 and
			// not the 404 it would earn once authenticated.
			before := refusals.count(TransportCMAFIngest, RefusedPathUnknownChannel)
			if got := post(t, door, "/no/such/point", nil, nil).StatusCode; got != 401 {
				t.Errorf("an unknown path with no credential was answered %d, want 401", got)
			}
			if after := refusals.count(TransportCMAFIngest, RefusedPathUnknownChannel); after != before {
				t.Error("an unauthenticated request reached the routing table")
			}
		})
	}
}

// No log line and no response carries the credential (OPS-5).
func TestNoLineAboutARefusedCredentialCarriesTheCredential(t *testing.T) {
	var lines bytes.Buffer
	clock := timing.NewScriptedClock(time.Date(2026, 9, 15, 12, 0, 0, 0, time.UTC))
	handler, err := NewCMAFIngestDoor(CMAFIngestOptions{
		Auth:   CMAFIngestAuth{Mode: CMAFIngestAuthBearer, Credential: []byte("expected-token")},
		Clock:  clock,
		Logger: slog.New(slog.NewTextHandler(&lines, nil)),
	})
	if err != nil {
		t.Fatalf("building the door: %v", err)
	}
	t.Cleanup(func() { _ = handler.Close() })

	request := httptest.NewRequest(http.MethodPost, "/live/ch1/v1080", nil)
	request.RemoteAddr = "10.1.2.3:44444"
	request.Header.Set("Authorization", "Bearer presented-token")
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)

	for _, secret := range []string{"expected-token", "presented-token"} {
		if strings.Contains(lines.String(), secret) {
			t.Errorf("the log carries %q:\n%s", secret, lines.String())
		}
	}
	if !strings.Contains(lines.String(), RefusedUnauthorized) {
		t.Errorf("the log does not name the refusal:\n%s", lines.String())
	}
}

// Every path refusal is answered with the status its reason earns, counted, and
// reached before the body is read.
func TestEveryPathRefusalIsAnsweredAndCountedBeforeTheBodyIsRead(t *testing.T) {
	door, refusals, clock := testDoor(t, CMAFIngestAuth{Mode: CMAFIngestAuthNone}, Limits{}, 0)
	testBranch(t, door, clock, "/live/ch1", "v1080")
	body := encodeInit(t, testAVCInit(t, 90000))

	for _, each := range []struct {
		name   string
		path   string
		reason string
		status int
	}{
		{name: "an unknown publishing point", path: "/live/ch9/v1080",
			reason: RefusedPathUnknownChannel, status: 404},
		{name: "an unknown track", path: "/live/ch1/v720",
			reason: RefusedPathUnknownTrack, status: 403},
		{name: "a traversal segment", path: "/live/ch1/../ch2/v1080",
			reason: RefusedPathTraversal, status: 400},
		{name: "a path with too many segments", path: "/live/ch1/v1080/a/b",
			reason: RefusedPathTooLong, status: 400},
		{name: "a path past the length bound",
			path:   "/live/ch1/" + strings.Repeat("x", maxIngestPath),
			reason: RefusedPathTooLong, status: 400},
	} {
		t.Run(each.name, func(t *testing.T) {
			before := refusals.count(TransportCMAFIngest, each.reason)
			counting := &byteCountingReader{from: bytes.NewReader(body)}
			request := httptest.NewRequest(http.MethodPost, each.path, counting)
			request.RemoteAddr = "10.1.2.3:44444"
			recorder := httptest.NewRecorder()
			door.ServeHTTP(recorder, request)

			if recorder.Code != each.status {
				t.Errorf("status = %d, want %d", recorder.Code, each.status)
			}
			if counting.n != 0 {
				t.Errorf("%d body bytes were read before the path was refused", counting.n)
			}
			if after := refusals.count(TransportCMAFIngest, each.reason); after != before+1 {
				t.Errorf("%s went %d to %d", each.reason, before, after)
			}
			if got := recorder.Header().Get("Connection"); got != "close" {
				t.Errorf("Connection = %q, want close", got)
			}
		})
	}
}

// The publishing point itself is §6.2 item 1's liveness probe.
func TestThePublishingPointItselfIsTheLivenessProbe(t *testing.T) {
	door, _, clock := testDoor(t, CMAFIngestAuth{Mode: CMAFIngestAuthNone}, Limits{}, 0)
	testBranch(t, door, clock, "/live/ch1", "v1080")

	if response := post(t, door, "/live/ch1", nil, nil); response.StatusCode != 200 {
		t.Errorf("an empty probe was answered %d, want 200", response.StatusCode)
	}
	if response := post(t, door, "/live/ch1", []byte("body"), nil); response.StatusCode != 403 {
		t.Errorf("a body posted to the publishing point was answered %d, want 403",
			response.StatusCode)
	}
}

// Anything but a POST or a PUT is a 405; both of those are served, because
// §5.2's NOTE makes them interchangeable throughout.
func TestOnlyAPostOrAPutIsServed(t *testing.T) {
	door, _, clock := testDoor(t, CMAFIngestAuth{Mode: CMAFIngestAuthNone}, Limits{}, 0)
	testBranch(t, door, clock, "/live/ch1", "v1080")
	body := encodeInit(t, testAVCInit(t, 90000))

	for method, want := range map[string]int{
		http.MethodPost:   200,
		http.MethodPut:    200,
		http.MethodGet:    405,
		http.MethodDelete: 405,
	} {
		request := httptest.NewRequest(method, "/live/ch1/v1080", bytes.NewReader(body))
		request.RemoteAddr = "10.1.2.3:44444"
		recorder := httptest.NewRecorder()
		door.ServeHTTP(recorder, request)
		if recorder.Code != want {
			t.Errorf("%s was answered %d, want %d", method, recorder.Code, want)
		}
	}
}

// An oversize fragment is refused with its own reason and counter, the
// connection is closed, and the session keeps working: the next fragment on the
// next POST arrives.
func TestAnOversizeFragmentIsRefusedAndTheSessionKeepsGoing(t *testing.T) {
	const budget = 4096
	door, refusals, clock := testDoor(t, CMAFIngestAuth{Mode: CMAFIngestAuthNone}, Limits{}, budget)
	_, session := testBranch(t, door, clock, "/live/ch1", "v1080")

	if response := post(t, door, "/live/ch1/v1080",
		encodeInit(t, testAVCInit(t, 90000)), nil); response.StatusCode != 200 {
		t.Fatalf("the CMAF header was answered %d", response.StatusCode)
	}

	// Chunked, with no declared length: the shape §6.2 item 4 permits and the
	// one the poster uses, so it is the bounded *reader* that refuses here and
	// not the declared-length check above it.
	oversize := testFragment(t, 1, 0, testVideoSamples(2, 3600), budget)
	response := post(t, door, "/live/ch1/v1080", oversize, func(r *http.Request) {
		r.ContentLength = -1
		r.TransferEncoding = []string{"chunked"}
	})
	if response.StatusCode != 400 {
		t.Errorf("an oversize fragment was answered %d, want 400 (§5.3 item 5e)", response.StatusCode)
	}
	if response.Header.Get("Connection") != "close" {
		t.Error("an oversize fragment's refusal did not close the connection")
	}
	if got := refusals.count(TransportCMAFIngest, RefusedFragmentTooLarge); got != 1 {
		t.Errorf("%s = %d, want exactly 1", RefusedFragmentTooLarge, got)
	}

	// And the channel continues: the next fragment, inside the budget, arrives.
	if response := post(t, door, "/live/ch1/v1080",
		testFragment(t, 2, 7200, testVideoSamples(1, 3600), 64), nil); response.StatusCode != 200 {
		t.Fatalf("the fragment after the refusal was answered %d", response.StatusCode)
	}
	select {
	case unit := <-session.units:
		if unit.DTS != 7200 {
			t.Errorf("the unit after the refusal has DTS %d, want 7200", unit.DTS)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no unit arrived after the refusal")
	}
}

// A declared Content-Length over the budget is refused before the body is read,
// and the same bytes would still have been read through the bounded reader.
func TestADeclaredLengthOverTheBudgetIsRefusedBeforeTheBodyIsRead(t *testing.T) {
	const budget = 4096
	door, refusals, clock := testDoor(t, CMAFIngestAuth{Mode: CMAFIngestAuthNone}, Limits{}, budget)
	testBranch(t, door, clock, "/live/ch1", "v1080")

	counting := &byteCountingReader{from: bytes.NewReader(make([]byte, budget*2))}
	request := httptest.NewRequest(http.MethodPost, "/live/ch1/v1080", counting)
	request.RemoteAddr = "10.1.2.3:44444"
	request.ContentLength = budget * 2
	recorder := httptest.NewRecorder()
	door.ServeHTTP(recorder, request)

	if recorder.Code != 400 {
		t.Errorf("status = %d, want 400", recorder.Code)
	}
	if counting.n != 0 {
		t.Errorf("%d body bytes were read before the declared length was refused", counting.n)
	}
	if got := refusals.count(TransportCMAFIngest, RefusedFragmentTooLarge); got != 1 {
		t.Errorf("%s = %d, want 1", RefusedFragmentTooLarge, got)
	}
}

// The door limiter is asked before authentication, because its attempt bound
// exists for a source that costs this node a handshake whether or not it is
// ever admitted.
func TestTheDoorLimiterIsAskedBeforeAuthentication(t *testing.T) {
	door, refusals, clock := testDoor(t,
		CMAFIngestAuth{Mode: CMAFIngestAuthBearer, Credential: []byte("token")},
		Limits{AttemptsPerMinute: 2}, 0)
	testBranch(t, door, clock, "/live/ch1", "v1080")

	// Two attempts with no credential: refused 401, but they are attempts.
	for range 2 {
		if got := post(t, door, "/live/ch1/v1080", nil, nil).StatusCode; got != 401 {
			t.Fatalf("status = %d, want 401", got)
		}
	}
	// The third is refused by the bound rather than by the credential, and the
	// limiter counted it — the door does not count it again.
	response := post(t, door, "/live/ch1/v1080", nil, func(r *http.Request) {
		r.Header.Set("Authorization", "Bearer token")
	})
	if response.StatusCode != 429 {
		t.Errorf("status = %d, want 429", response.StatusCode)
	}
	if got := refusals.count(TransportCMAFIngest, RefusedAttempts); got != 1 {
		t.Errorf("%s = %d, want exactly 1 — the limiter counts it and the door must not",
			RefusedAttempts, got)
	}
}

// A POST that ends inside a box is reported to the branch at once, which is
// what makes SourceLost immediate rather than a starvation timeout.
func TestAPostThatEndsInsideABoxIsReportedAsALossAtOnce(t *testing.T) {
	door, _, clock := testDoor(t, CMAFIngestAuth{Mode: CMAFIngestAuthNone}, Limits{}, 0)
	_, session := testBranch(t, door, clock, "/live/ch1", "v1080")

	body := encodeInit(t, testAVCInit(t, 90000))
	body = append(body, testFragment(t, 1, 0, testVideoSamples(2, 3600), 512)...)
	post(t, door, "/live/ch1/v1080", body[:len(body)-200], nil)

	// Read through Produce and not off the channel, because that is the path
	// the branch takes: the loss has to come *out of the producer* for
	// branch.session to turn it into a SourceLost and a redial. Reading
	// session.lost directly would assert that the session noticed and leave
	// the half that reaches an operator untested.
	//
	// Produce drains any units that arrived before the truncation first, which
	// is right — those fragments were whole — so the loss is taken from the
	// call that has nothing left to hand over.
	done := make(chan error, 1)
	go func() {
		var units []api.MediaUnit
		for {
			units = units[:0]
			err := session.Produce(context.Background(), &units)
			if err != nil || len(units) == 0 {
				done <- err
				return
			}
		}
	}()

	select {
	case err := <-done:
		if err == nil {
			t.Fatal("Produce returned no error, so the branch would report no SourceLost")
		}
		if !strings.Contains(err.Error(), "v1080") {
			t.Errorf("the loss does not name the track: %v", err)
		}
		if !strings.Contains(err.Error(), "encoder-a") {
			t.Errorf("the loss does not name the input: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a POST that ended inside a box reported no loss")
	}
}

// A resumed POST carries the encoder's own continuing tfdt rather than a
// restarted one, and the first POST of a session is what the dial waits for —
// which is what makes the branch's connected edge the instant the encoder
// appeared.
func TestAResumedPostContinuesTheEncodersOwnTimeline(t *testing.T) {
	door, _, clock := testDoor(t, CMAFIngestAuth{Mode: CMAFIngestAuthNone}, Limits{}, 0)
	_, first := testBranch(t, door, clock, "/live/ch1", "v1080")

	select {
	case <-first.connected:
		t.Fatal("the session reported a connection before any POST arrived")
	default:
	}

	body := encodeInit(t, testAVCInit(t, 90000))
	body = append(body, testFragment(t, 1, 90000, testVideoSamples(1, 3600), 64)...)
	post(t, door, "/live/ch1/v1080", body, nil)

	select {
	case <-first.connected:
	case <-time.After(5 * time.Second):
		t.Fatal("the first POST did not report a connection")
	}
	if unit := <-first.units; unit.DTS != 90000 {
		t.Fatalf("the first unit's DTS is %d, want the encoder's 90000", unit.DTS)
	}

	// The branch tears the session down and redials, which is a fresh session
	// on the same route.
	if err := first.Close(); err != nil {
		t.Fatalf("closing the first session: %v", err)
	}
	b2, second := testBranch(t, door, clock, "/live/ch1", "v1080")
	_ = b2

	// The encoder retransmits its CMAF header (§6.2 item 6) and carries on from
	// where its own clock had reached.
	resumed := encodeInit(t, testAVCInit(t, 90000))
	resumed = append(resumed, testFragment(t, 9, 900000, testVideoSamples(1, 3600), 64)...)
	post(t, door, "/live/ch1/v1080", resumed, nil)

	select {
	case <-second.connected:
	case <-time.After(5 * time.Second):
		t.Fatal("the resumed POST did not report a connection")
	}
	if unit := <-second.units; unit.DTS != 900000 {
		t.Errorf("the unit after the resume has DTS %d, want the encoder's continuing 900000", unit.DTS)
	}
}

// A fragment arriving before the branch has bound is §5.3 item 5a's
// "publishing point not available", not a crash.
func TestAFragmentBeforeTheBranchHasBoundIsRefused(t *testing.T) {
	door, refusals, _ := testDoor(t, CMAFIngestAuth{Mode: CMAFIngestAuthNone}, Limits{}, 0)

	if got := post(t, door, "/live/ch1/v1080", nil, nil).StatusCode; got != 404 {
		t.Errorf("status = %d, want 404", got)
	}
	if got := refusals.count(TransportCMAFIngest, RefusedPathUnknownChannel); got != 1 {
		t.Errorf("%s = %d, want 1", RefusedPathUnknownChannel, got)
	}
}

// Two inputs whose publishing points are prefixes of one another are refused at
// attach, which is the hole internal/config cannot close: it validates one
// channel document at a time, so an overlap across two channels reaches here.
func TestTwoInputsOnOverlappingPublishingPointsAreRefusedAtBind(t *testing.T) {
	door, _, clock := testDoor(t, CMAFIngestAuth{Mode: CMAFIngestAuthNone}, Limits{}, 0)
	testBranch(t, door, clock, "/live/ch1", "v1080")

	for _, overlapping := range []string{"/live/ch1", "/live/ch1/deeper", "/live"} {
		b := newBranch(
			CompositeOptions{Channel: "ch2", Clock: clock, Heartbeat: time.Hour},
			InputSpec{
				Name:    "encoder-b",
				Address: Address{Transport: TransportCMAFIngest, Path: overlapping},
				Tracks:  []demux.TrackBinding{{ID: "v720", Kind: demux.KindVideo}},
			}, slog.New(slog.DiscardHandler), dialCMAFIngest)

		if _, err := door.attach(b, normaliseIngestPath(overlapping)); err == nil {
			t.Errorf("%q attached beside /live/ch1", overlapping)
		}
	}
	if _, err := door.attach(newBranch(
		CompositeOptions{Channel: "ch2", Clock: clock, Heartbeat: time.Hour},
		InputSpec{
			Name:    "encoder-b",
			Address: Address{Transport: TransportCMAFIngest, Path: "/live/ch10"},
			Tracks:  []demux.TrackBinding{{ID: "v720", Kind: demux.KindVideo}},
		}, slog.New(slog.DiscardHandler), dialCMAFIngest), "/live/ch10"); err != nil {
		t.Errorf("/live/ch10 beside /live/ch1 is not an overlap: %v", err)
	}
}

// At the drain the POST in flight is ended after the fragment in progress, with
// Connection: close, and never inside a box.
func TestAtTheDrainAPostIsEndedAtAFragmentBoundary(t *testing.T) {
	door, _, clock := testDoor(t, CMAFIngestAuth{Mode: CMAFIngestAuthNone}, Limits{}, 0)
	_, session := testBranch(t, door, clock, "/live/ch1", "v1080")

	body := encodeInit(t, testAVCInit(t, 90000))
	body = append(body, testFragment(t, 1, 0, testVideoSamples(1, 3600), 64)...)
	post(t, door, "/live/ch1/v1080", body, nil)
	<-session.units

	door.Drain()

	// A second POST arrives after the drain began: it is answered at once, at
	// an item boundary, with the connection closed, and nothing of it reaches
	// the session.
	response := post(t, door, "/live/ch1/v1080",
		testFragment(t, 2, 7200, testVideoSamples(1, 3600), 64), nil)
	if response.StatusCode != 200 {
		t.Errorf("status = %d, want 200", response.StatusCode)
	}
	if got := response.Header.Get("Connection"); got != "close" {
		t.Errorf("Connection = %q, want close", got)
	}
	select {
	case unit := <-session.units:
		t.Errorf("a unit with DTS %d reached the session after the drain began", unit.DTS)
	default:
	}
}

// A door is built once per process, and the modes the schema does not allow are
// refused at construction rather than read as "none".
func TestTheDoorIsBuiltOnceAndItsModeIsChecked(t *testing.T) {
	clock := timing.NewScriptedClock(time.Now())
	var built *CMAFIngestDoor
	build := func(auth CMAFIngestAuth) error {
		door, err := NewCMAFIngestDoor(CMAFIngestOptions{Auth: auth, Clock: clock})
		if door != nil {
			built = door
		}
		return err
	}
	t.Cleanup(func() {
		if built != nil {
			_ = built.Close()
		}
	})

	for _, each := range []struct {
		name string
		auth CMAFIngestAuth
	}{
		{name: "an unknown mode", auth: CMAFIngestAuth{Mode: "digest"}},
		{name: "an empty mode", auth: CMAFIngestAuth{}},
		{name: "bearer with no credential", auth: CMAFIngestAuth{Mode: CMAFIngestAuthBearer}},
		{name: "none with a credential",
			auth: CMAFIngestAuth{Mode: CMAFIngestAuthNone, Credential: []byte("x")}},
	} {
		if err := build(each.auth); err == nil {
			t.Errorf("%s was accepted", each.name)
		}
	}
	if err := build(CMAFIngestAuth{Mode: CMAFIngestAuthNone}); err != nil {
		t.Fatalf("a plaintext door: %v", err)
	}
	if err := build(CMAFIngestAuth{Mode: CMAFIngestAuthNone}); err == nil {
		t.Error("a second door was installed in one process")
	}
	// And Close gives the process back, so the next door installs.
	if err := built.Close(); err != nil {
		t.Fatalf("closing the door: %v", err)
	}
	if err := build(CMAFIngestAuth{Mode: CMAFIngestAuthNone}); err != nil {
		t.Errorf("a door did not install after the first one was closed: %v", err)
	}
}

// The limiter's error names which bound it was, and the door reads that rather
// than carrying a second error type for a value the limiter already reported.
func TestTheLimitersReasonIsReadBackFromItsError(t *testing.T) {
	for reason, err := range map[string]error{
		RefusedConnections: fmt.Errorf("%w: door x refused y on %s", ErrDoorLimit, RefusedConnections),
		RefusedAttempts:    fmt.Errorf("%w: door x refused y on %s", ErrDoorLimit, RefusedAttempts),
		RefusedBytes:       fmt.Errorf("%w: door x refused 1 bytes on %s", ErrDoorLimit, RefusedBytes),
	} {
		if got := limiterReason(err); got != reason {
			t.Errorf("limiterReason(%v) = %q, want %q", err, got, reason)
		}
	}
}

// A CMAF-Ingest input says it carries its own timeline, which is the field
// ING-14 says Describe exists for — and every other transport says it does not.
//
// It is answered from the declared transport and not from anything the wire
// said, because SourceInfo's rule is that this is known before the first
// fragment: a field that became true when a header arrived would make a
// channel's answer depend on when it was asked.
func TestACMAFIngestInputReportsThatItCarriesItsOwnTimeline(t *testing.T) {
	describe := func(transport string) api.SourceInfo {
		return newBranch(
			CompositeOptions{Channel: "ch1", Clock: timing.NewScriptedClock(time.Now()), Heartbeat: time.Hour},
			InputSpec{
				Name:    "in",
				Address: Address{Transport: transport, Path: "/live/ch1", Host: "127.0.0.1", Port: 5000},
				Tracks:  []demux.TrackBinding{{ID: "v1080", Kind: demux.KindVideo}},
			}, slog.New(slog.DiscardHandler), dialCMAFIngest).Describe()
	}

	if got := describe(TransportCMAFIngest); !got.TimelineInherited {
		t.Error("a cmaf-ingest input reports that its grid is estimated from arrival")
	}
	if got := describe(TransportCMAFIngest); got.Transport != TransportCMAFIngest {
		t.Errorf("transport = %q, want %q", got.Transport, TransportCMAFIngest)
	}
	for _, transport := range []string{TransportUDP, TransportRTP, TransportSRT, TransportERTMP} {
		if describe(transport).TimelineInherited {
			t.Errorf("a %s input reports that it carries its own timeline", transport)
		}
	}
}

// Each fragment of a long-running POST carries its own arrival instant, not the
// instant the POST began.
//
// This is the defect the lane found on its first run and the reason it is a
// lane. A long-running chunked POST is one request for the life of the channel,
// so a stamp taken once per request puts every unit at the instant the encoder
// connected — and api.MediaUnit.ArrivalTS is what the timing stage snaps an
// anchor from, so a channel anchored by arrival time places its whole stream at
// one instant, never advances its grid, and produces no segments at all. The
// node said "no input after 10s" while its own log showed both tracks declaring
// their format.
func TestEachFragmentOfALongRunningPostCarriesItsOwnArrivalInstant(t *testing.T) {
	door, _, clock := testDoor(t, CMAFIngestAuth{Mode: CMAFIngestAuthNone}, Limits{}, 0)
	_, session := testBranch(t, door, clock, "/live/ch1", "v1080")

	// The clock advances a second per read, which is what a paced encoder looks
	// like from inside the handler.
	body := &tickingReader{
		from:  bytes.NewReader(fragmentStream(t)),
		clock: clock,
		step:  time.Second,
	}
	request := httptest.NewRequest(http.MethodPost, "/live/ch1/v1080", body)
	request.RemoteAddr = "10.1.2.3:44444"
	request.ContentLength = -1
	recorder := httptest.NewRecorder()
	door.ServeHTTP(recorder, request)
	if recorder.Code != 200 {
		t.Fatalf("status = %d, want 200", recorder.Code)
	}

	var arrivals []time.Time
	deadline := time.After(5 * time.Second)
	for range 4 {
		select {
		case unit := <-session.units:
			arrivals = append(arrivals, unit.ArrivalTS)
		case <-deadline:
			t.Fatalf("got %d units, want 4", len(arrivals))
		}
	}
	if arrivals[0].Equal(arrivals[len(arrivals)-1]) {
		t.Fatalf("every unit of a long-running POST carries the same arrival instant %v, "+
			"so a channel anchored by arrival time would never advance its grid", arrivals[0])
	}
	if !arrivals[2].After(arrivals[0]) {
		t.Errorf("the second fragment's units arrived at %v and the first's at %v",
			arrivals[2], arrivals[0])
	}
	// Within one fragment the instant is the same, which is correct: the
	// fragment is what arrived.
	if !arrivals[0].Equal(arrivals[1]) || !arrivals[2].Equal(arrivals[3]) {
		t.Error("two units of one fragment carry different arrival instants")
	}
}

// fragmentStream is a CMAF header and two fragments, as one body.
func fragmentStream(t *testing.T) []byte {
	t.Helper()
	body := encodeInit(t, testAVCInit(t, 90000))
	body = append(body, testFragment(t, 1, 0, testVideoSamples(2, 3600), 64)...)
	return append(body, testFragment(t, 2, 7200, testVideoSamples(2, 3600), 64)...)
}

// tickingReader advances a scripted clock on every read, so a test can see
// which instant the handler stamped a unit with.
type tickingReader struct {
	from  io.Reader
	clock *timing.ScriptedClock
	step  time.Duration
}

func (r *tickingReader) Read(p []byte) (int, error) {
	r.clock.Advance(r.step)
	return r.from.Read(p)
}

// The DASH manifest of §6.2 item 2 is accepted, read and dropped.
//
// ffmpeg's dash muxer posts it every time it refreshes — measured on the lane,
// once a fragment for the length of the stream — and refusing it produced a 403
// per refresh and a channel that was live while its door warned every two
// seconds. It is read rather than ignored because a body left unread is a
// connection Go's server cannot reuse and §5.2 item 19 asks the source to keep
// one, and it is dropped because this node derives its manifests from its own
// grid.
func TestTheDashManifestIsAcceptedAndDropped(t *testing.T) {
	door, refusals, clock := testDoor(t, CMAFIngestAuth{Mode: CMAFIngestAuthNone}, Limits{}, 0)
	_, session := testBranch(t, door, clock, "/live/ch1", "v1080")

	manifest := []byte(`<?xml version="1.0"?><MPD xmlns="urn:mpeg:dash:schema:mpd:2011"/>`)
	if response := post(t, door, "/live/ch1/manifest.mpd", manifest, nil); response.StatusCode != 200 {
		t.Errorf("a manifest POST was answered %d, want 200", response.StatusCode)
	}
	if len(refusals.byWho) != 0 {
		t.Errorf("a manifest POST was counted as a refusal: %v", refusals.byWho)
	}
	select {
	case unit := <-session.units:
		t.Errorf("a manifest POST produced a unit on track %s", unit.TrackID)
	default:
	}

	// An HLS playlist is not Interface 1's manifest: that is Interface 2, and
	// this door serves Interface 1.
	if response := post(t, door, "/live/ch1/index.m3u8", manifest, nil); response.StatusCode != 403 {
		t.Errorf("an HLS playlist POST was answered %d, want 403", response.StatusCode)
	}
}

// A fragment that panics the decoder costs one request, is named, is counted,
// and the door goes on accepting (AD-9, NFR-4).
//
// The body is the exact input FuzzCMAFIngestFragment found — a moov whose boxes
// are valid headers around the letter "0" — and it is committed as a corpus seed
// under the name of what it is. Before the nil guards it dereferenced a nil
// tkhd on the request goroutine, where net/http would have recovered it: the
// connection would have died with a stack in the node's log and no name, no
// counter and no status. The guard is what turns that into a refusal an operator
// can act on.
func TestAFragmentThatPanicsTheDecoderCostsOneRequestAndTheDoorGoesOnAccepting(t *testing.T) {
	door, refusals, clock := testDoor(t, CMAFIngestAuth{Mode: CMAFIngestAuthNone}, Limits{}, 0)
	_, session := testBranch(t, door, clock, "/live/ch1", "v1080")

	seed, err := os.ReadFile(
		filepath.Join("testdata", "fuzz", "FuzzCMAFIngestFragment", "moov-trak-with-no-tkhd"))
	if err != nil {
		t.Fatalf("reading the seed: %v", err)
	}
	body, err := corpusBytes(string(seed))
	if err != nil {
		t.Fatalf("decoding the seed: %v", err)
	}

	response := post(t, door, "/live/ch1/v1080", body, nil)
	if response.StatusCode != 400 {
		t.Errorf("status = %d, want 400", response.StatusCode)
	}
	if got := refusals.count(TransportCMAFIngest, RefusedFragmentMalformed); got != 1 {
		t.Errorf("%s = %d, want 1", RefusedFragmentMalformed, got)
	}

	// And the door goes on accepting: a good header and fragment after it
	// produce units.
	good := encodeInit(t, testAVCInit(t, 90000))
	good = append(good, testFragment(t, 1, 0, testVideoSamples(1, 3600), 64)...)
	if response := post(t, door, "/live/ch1/v1080", good, nil); response.StatusCode != 200 {
		t.Fatalf("the request after the panic was answered %d", response.StatusCode)
	}
	select {
	case <-session.units:
	case <-time.After(5 * time.Second):
		t.Fatal("no unit arrived after the contained panic")
	}
}

// corpusBytes reads the one []byte value out of a Go fuzz corpus file, so a
// regression seed and the test that pins it are the same bytes rather than two
// copies of them.
func corpusBytes(file string) ([]byte, error) {
	for _, line := range strings.Split(file, "\n") {
		if !strings.HasPrefix(line, "[]byte(") {
			continue
		}
		quoted := strings.TrimSuffix(strings.TrimPrefix(line, "[]byte("), ")")
		unquoted, err := strconv.Unquote(quoted)
		if err != nil {
			return nil, err
		}
		return []byte(unquoted), nil
	}
	return nil, errors.New("the corpus file carries no []byte value")
}

// A mid-stream timescale change is refused by name *and counted*, which is the
// half a track-level test cannot show: the reason has to reach
// fluxpackr_ingest_refusals_total for an operator to see an encoder that
// re-declared its clock.
func TestAMidStreamTimescaleChangeIsCountedAtTheDoor(t *testing.T) {
	door, refusals, clock := testDoor(t, CMAFIngestAuth{Mode: CMAFIngestAuthNone}, Limits{}, 0)
	testBranch(t, door, clock, "/live/ch1", "v1080")

	first := encodeInit(t, testAVCInit(t, 90000))
	if response := post(t, door, "/live/ch1/v1080", first, nil); response.StatusCode != 200 {
		t.Fatalf("the first CMAF header was answered %d", response.StatusCode)
	}

	second := encodeInit(t, testAVCInit(t, 12800))
	response := post(t, door, "/live/ch1/v1080", second, nil)
	if response.StatusCode != 400 {
		t.Errorf("a second CMAF header with a different timescale was answered %d, want 400",
			response.StatusCode)
	}
	if got := refusals.count(TransportCMAFIngest, RefusedTimescaleChanged); got != 1 {
		t.Errorf("%s = %d, want 1", RefusedTimescaleChanged, got)
	}
}

// The authentication scheme is compared case-insensitively, which RFC 9110
// §11.1 requires — found by FuzzCMAFIngestPathAndAuth in a third of a second on
// "BAsiC", against a target assertion that had restated the implementation
// rather than the rule.
func TestTheAuthenticationSchemeIsComparedCaseInsensitively(t *testing.T) {
	credential := base64.StdEncoding.EncodeToString([]byte("encoder:hunter2"))
	door, _, clock := testDoor(t,
		CMAFIngestAuth{Mode: CMAFIngestAuthBasic, Credential: []byte("encoder:hunter2")},
		Limits{}, 0)
	testBranch(t, door, clock, "/live/ch1", "v1080")

	for _, scheme := range []string{"Basic", "basic", "BASIC", "BAsiC"} {
		response := post(t, door, "/live/ch1", nil, func(r *http.Request) {
			r.Header.Set("Authorization", scheme+" "+credential)
		})
		if response.StatusCode != 200 {
			t.Errorf("the scheme %q was answered %d, want 200", scheme, response.StatusCode)
		}
	}
	// The credential itself is not: it is a bearer secret compared byte for
	// byte, and a door that folded its case would accept a credential the
	// operator did not configure.
	response := post(t, door, "/live/ch1", nil, func(r *http.Request) {
		r.Header.Set("Authorization", "Basic "+strings.ToUpper(credential))
	})
	if response.StatusCode != 401 {
		t.Errorf("an upper-cased credential was answered %d, want 401", response.StatusCode)
	}
}

// The same refusal at the door: counted, answered, and no unit reaches the
// branch (#178).
//
// The counter and the silence are the two halves that matter. Before this, such
// an init was accepted here and the track's units were quarantined two packages
// later by the sink's s.unpackageable — no counter anywhere, no log at that
// site, and a channel running without its audio for a reason nothing stated. A
// refusal at the door is the same outcome for the media and the opposite one for
// the operator.
func TestAnInitThePackagerCannotDescribeIsCountedAndDeliversNothing(t *testing.T) {
	door, refusals, clock := testDoor(t, CMAFIngestAuth{Mode: CMAFIngestAuthNone}, Limits{}, 0)
	_, session := testBranch(t, door, clock, "/live/ch1", "a-main")

	header := encodeInit(t, testAACInitWithConfig(t, 48000, aacConfigWithNoChannelConfiguration))
	response := post(t, door, "/live/ch1/a-main", header, nil)
	if response.StatusCode != 415 {
		t.Errorf("status = %d, want 415 (§5.3 item 5b)", response.StatusCode)
	}
	if got := refusals.count(TransportCMAFIngest, RefusedInitUnpackageable); got != 1 {
		t.Errorf("%s = %d, want exactly 1", RefusedInitUnpackageable, got)
	}
	if got := response.Header.Get("Connection"); got != "close" {
		t.Errorf("Connection = %q, want close", got)
	}

	// Nothing reached the branch: not a unit, and not an epoch on a unit. A
	// fragment posted after the refused header is refused in its turn, because
	// the track has no header — which is the existing no-init rule doing its
	// job rather than a second thing to assert.
	fragment := testFragment(t, 1, 0, []mp4.Sample{{Flags: syncSample, Dur: 1024}}, 200)
	if got := post(t, door, "/live/ch1/a-main", fragment, nil).StatusCode; got != 412 {
		t.Errorf("a fragment after the refused header was answered %d, want 412", got)
	}
	select {
	case unit := <-session.units:
		t.Fatalf("a unit reached the branch on track %s from an init the packager cannot describe",
			unit.TrackID)
	default:
	}

	// And Produce hands the branch nothing rather than an error: a refused
	// header is the peer's problem and not a lost transport, so the branch must
	// not report a SourceLost and redial over it.
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	var units []api.MediaUnit
	if err := session.Produce(ctx, &units); err != nil {
		t.Errorf("Produce returned %v, so the branch would report a loss over a refused header", err)
	}
	if len(units) != 0 {
		t.Errorf("Produce handed over %d units", len(units))
	}
}

// testInheritedBranch is testBranch for a channel on the inherited anchor: the
// grid reaches the door on CompositeOptions, which is the only thing that tells
// this door its anchor source (see cmafingest.go's header).
func testInheritedBranch(t *testing.T, door *CMAFIngestDoor, clock timing.Scheduler, path string,
	tracks ...api.TrackID) (*branch, *cmafSession) {

	t.Helper()
	bindings := make([]demux.TrackBinding, 0, len(tracks))
	for _, id := range tracks {
		bindings = append(bindings, demux.TrackBinding{ID: id, Kind: demux.KindVideo})
	}
	b := newBranch(
		CompositeOptions{
			Channel: "ch1", Clock: clock, Heartbeat: time.Hour,
			SegmentDuration: 2 * time.Second,
			Timescale:       timing.VideoTimescale,
		},
		InputSpec{
			Name:    "encoder-a",
			Address: Address{Transport: TransportCMAFIngest, Path: path},
			Tracks:  bindings,
		}, slog.New(slog.DiscardHandler), dialCMAFIngest)

	session, err := door.attach(b, normaliseIngestPath(path))
	if err != nil {
		t.Fatalf("attaching a branch: %v", err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return b, session
}

// wallclockTfdt is the decode time an encoder that puts a channel at the live
// edge sends at that instant: ticks since the Unix epoch in the timescale this
// door delivers in, snapped down to a grid boundary so the off-grid rule is not
// what a test about wall-clock proximity trips over.
func wallclockTfdt(at time.Time, grid int64) uint64 {
	ticks := at.Unix()*deliveredTimescale +
		int64(at.Nanosecond())*deliveredTimescale/int64(time.Second)
	return uint64(ticks - ticks%grid)
}

// **The grid reaches the track, which is what makes every inherited-timeline
// rule in this file live at all.**
//
// It is asserted before the rule that needs it because it was missing: the two
// checks #159 wrote — the off-grid boundary and the non-sync start — read
// `cmafTrack.grid`, and nothing outside their own unit tests ever set it.
// CompositeOptions carried d to the door and the door never took it off, so
// both refusals were inert in production and the lane that covers them asserts
// an *absence* of refusals, which passes either way (#173).
func TestTheChannelsGridReachesTheTrackThatEnforcesIt(t *testing.T) {
	door, _, clock := testDoor(t, CMAFIngestAuth{Mode: CMAFIngestAuthNone}, Limits{}, 0)
	_, inherited := testInheritedBranch(t, door, clock, "/live/ch1", "v1080")
	_, arrival := testBranch(t, door, clock, "/live/ch2", "v1080")

	post(t, door, "/live/ch1/v1080", encodeInit(t, testAVCInit(t, 90000)), nil)
	post(t, door, "/live/ch2/v1080", encodeInit(t, testAVCInit(t, 90000)), nil)

	if got := inherited.tracks["v1080"].grid; got != testGridTicks {
		t.Errorf("an inherited-timeline track's grid is %d, want the channel's %d — so every rule "+
			"that reads it is inert", got, testGridTicks)
	}
	if got := arrival.tracks["v1080"].grid; got != 0 {
		t.Errorf("an arrival-time track's grid is %d, want 0: that channel states no grid", got)
	}
}

// A zero-based tfdt on an inherited-timeline channel is refused at the door
// (#173).
//
// On `anchorSource: cmaf-ingest-tfdt` the segment number is tfdt / d against a
// grid whose origin is the Unix epoch, so an encoder counting from zero is
// perfectly **on** the grid and refused by nothing: #159's off-grid rule does
// not fire and `place`'s 60 s plausibility clamp is deliberately off on this
// path. The channel's live edge lands in 1970, the packager's deadline backstop
// fails the stage, and the only symptom is a restart every ~8 s. #159 measured
// exactly that before its poster gained -wallclock; runbook A25 documents it as
// the first thing to check.
func TestAZeroBasedTfdtOnAnInheritedTimelineIsRefusedAndCounted(t *testing.T) {
	door, refusals, clock := testDoor(t, CMAFIngestAuth{Mode: CMAFIngestAuthNone}, Limits{}, 0)
	_, session := testInheritedBranch(t, door, clock, "/live/ch1", "v1080")

	if got := post(t, door, "/live/ch1/v1080",
		encodeInit(t, testAVCInit(t, 90000)), nil).StatusCode; got != 200 {
		t.Fatalf("the CMAF header was answered %d", got)
	}

	// tfdt 0, on the grid, and 1970.
	zeroBased := testFragment(t, 1, 0, testVideoSamples(2, 3600), 64)
	response := post(t, door, "/live/ch1/v1080", zeroBased, nil)
	if response.StatusCode != 400 {
		t.Errorf("status = %d, want 400 (§5.3 item 5e, as the off-grid refusal beside it)",
			response.StatusCode)
	}
	if got := refusals.count(TransportCMAFIngest, RefusedTfdtNotWallclock); got != 1 {
		t.Errorf("%s = %d, want exactly 1", RefusedTfdtNotWallclock, got)
	}
	if got := response.Header.Get("Connection"); got != "close" {
		t.Errorf("Connection = %q, want close", got)
	}

	select {
	case unit := <-session.units:
		t.Fatalf("a unit at DTS %d reached the branch from a 1970 timeline", unit.DTS)
	default:
	}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	var units []api.MediaUnit
	if err := session.Produce(ctx, &units); err != nil {
		t.Errorf("Produce returned %v, so the branch would report a loss over a refused fragment", err)
	}
	if len(units) != 0 {
		t.Errorf("Produce handed over %d units", len(units))
	}
}

// The two controls, because a bound that refused either of these would be worse
// than no bound: a conforming encoder on the inherited anchor, and a zero-based
// encoder on a channel where the tfdt is not the timeline.
func TestAWallclockTfdtPassesAndAZeroBasedOneIsFineOnArrivalTime(t *testing.T) {
	door, refusals, clock := testDoor(t, CMAFIngestAuth{Mode: CMAFIngestAuthNone}, Limits{}, 0)
	_, inherited := testInheritedBranch(t, door, clock, "/live/ch1", "v1080")
	_, byArrival := testBranch(t, door, clock, "/live/ch2", "v1080")

	header := encodeInit(t, testAVCInit(t, 90000))
	post(t, door, "/live/ch1/v1080", header, nil)
	post(t, door, "/live/ch2/v1080", header, nil)

	// A wall-clock tfdt on the inherited channel: accepted, and its units carry
	// the encoder's own number.
	at := clock.Now()
	live := wallclockTfdt(at, testGridTicks)
	if got := post(t, door, "/live/ch1/v1080",
		testFragment(t, 1, live, testVideoSamples(2, 3600), 64), nil).StatusCode; got != 200 {
		t.Errorf("a wall-clock tfdt was answered %d, want 200", got)
	}
	select {
	case unit := <-inherited.units:
		if unit.DTS != int64(live) {
			t.Errorf("the unit's DTS is %d, want the encoder's own %d", unit.DTS, live)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a wall-clock fragment produced no unit")
	}

	// And a zero-based tfdt where the tfdt is not the timeline: accepted, since
	// that channel's anchor is snapped from arrival and 1970 means nothing to
	// it.
	if got := post(t, door, "/live/ch2/v1080",
		testFragment(t, 1, 0, testVideoSamples(2, 3600), 64), nil).StatusCode; got != 200 {
		t.Errorf("a zero-based tfdt on an arrival-time channel was answered %d, want 200", got)
	}
	select {
	case <-byArrival.units:
	case <-time.After(5 * time.Second):
		t.Fatal("a zero-based fragment on an arrival-time channel produced no unit")
	}

	if len(refusals.byWho) != 0 {
		t.Errorf("the controls were refused: %v", refusals.byWho)
	}
}
