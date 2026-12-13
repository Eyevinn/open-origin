package ingest

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/iotest"
	"time"

	"github.com/Eyevinn/mp4ff/bits"
	"github.com/Eyevinn/mp4ff/mp4"
	"golang.org/x/net/http2"
	"golang.org/x/net/http2/hpack"

	"github.com/Eyevinn/open-origin/internal/demux"
	"github.com/Eyevinn/open-origin/internal/testsupport"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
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

	session, err := door.attach(t.Context(), b, normaliseIngestPath(path))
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
		deadline := time.After(testsupport.WaitCap(t))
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
	// one the poster uses.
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
	case <-time.After(testsupport.WaitCap(t)):
		t.Fatal("no unit arrived after the refusal")
	}
}

// TestASegmentPostOverTheBudgetIsTakenWhenEveryFragmentIsInsideIt is #553. The
// budget is per fragment and §6.2 item 3's shape is a POST per segment, so a
// segment POST with a declared Content-Length over the 16 MiB default, carrying
// several CMAF chunks each well inside it, is taken whole — the door used to
// refuse it on the declared length before a body byte. A single fragment over
// the budget is still refused, declared length or not, at its mdat's header.
func TestASegmentPostOverTheBudgetIsTakenWhenEveryFragmentIsInsideIt(t *testing.T) {
	door, refusals, clock := testDoor(t, CMAFIngestAuth{Mode: CMAFIngestAuthNone}, Limits{}, 0)
	_, session := testBranch(t, door, clock, "/live/ch1", "v1080")

	// A 6 s segment as six 1 s chunks of 3 MiB: 18 MiB, about 25 Mbps.
	const chunks, chunkBytes = 6, 3 << 20
	body := encodeInit(t, testAVCInit(t, 90000))
	for i := range chunks {
		body = append(body, testFragment(t, uint32(i+1), uint64(i)*90000,
			testVideoSamples(2, 45000), chunkBytes/2)...)
	}
	if int64(len(body)) <= defaultFragmentBudget {
		t.Fatalf("the segment is %d bytes and the budget %d: it proves nothing", len(body), defaultFragmentBudget)
	}
	request := httptest.NewRequest(http.MethodPost, "/live/ch1/v1080", bytes.NewReader(body))
	request.RemoteAddr = "10.1.2.3:44444"
	request.ContentLength = int64(len(body))
	recorder := httptest.NewRecorder()
	door.ServeHTTP(recorder, request)
	if recorder.Code != 200 {
		t.Fatalf("a %d-byte segment POST of %d-byte chunks was answered %d, want 200",
			len(body), chunkBytes, recorder.Code)
	}
	for i := range 2 * chunks {
		select {
		case <-session.units:
		default:
			t.Fatalf("the segment POST delivered %d units, want %d", i, 2*chunks)
		}
	}

	// One fragment over the budget, with its length declared, is refused.
	oversize := testFragment(t, chunks+1, chunks*90000, testVideoSamples(2, 45000), defaultFragmentBudget/2+1)
	request = httptest.NewRequest(http.MethodPost, "/live/ch1/v1080", bytes.NewReader(oversize))
	request.RemoteAddr = "10.1.2.3:44444"
	request.ContentLength = int64(len(oversize))
	recorder = httptest.NewRecorder()
	door.ServeHTTP(recorder, request)
	if recorder.Code != 400 {
		t.Errorf("a fragment over the budget was answered %d, want 400", recorder.Code)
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
	// A cut, as net/http's server body reports one: io.ErrUnexpectedEOF. A
	// bytes.Reader that merely runs out gives a plain io.EOF, which a door
	// reads as the framing met, a complete body that happens to be short (#1787).
	cut := io.MultiReader(bytes.NewReader(body[:len(body)-200]), iotest.ErrReader(io.ErrUnexpectedEOF))
	request := httptest.NewRequest(http.MethodPost, "/live/ch1/v1080", cut)
	request.RemoteAddr = "10.1.2.3:44444"
	door.ServeHTTP(httptest.NewRecorder(), request)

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
	case <-time.After(testsupport.WaitCap(t)):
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
	case <-time.After(testsupport.WaitCap(t)):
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
	case <-time.After(testsupport.WaitCap(t)):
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

		if _, err := door.attach(t.Context(), b, normaliseIngestPath(overlapping)); err == nil {
			t.Errorf("%q attached beside /live/ch1", overlapping)
		}
	}
	if _, err := door.attach(t.Context(), newBranch(
		CompositeOptions{Channel: "ch2", Clock: clock, Heartbeat: time.Hour},
		InputSpec{
			Name:    "encoder-b",
			Address: Address{Transport: TransportCMAFIngest, Path: "/live/ch10"},
			Tracks:  []demux.TrackBinding{{ID: "v720", Kind: demux.KindVideo}},
		}, slog.New(slog.DiscardHandler), dialCMAFIngest), "/live/ch10"); err != nil {
		t.Errorf("/live/ch10 beside /live/ch1 is not an overlap: %v", err)
	}
}

// A restarted channel's branch takes its publishing point from a predecessor
// whose session has not detached yet (#556, the SRT door's #495 on this door).
// When a drain overruns its deadline the hub cancels the old run and starts the
// next without waiting, and the old session detaches on its own branch's
// goroutine, so the successor can attach first. It used to be refused as an
// overlap: a SourceLost and a redial for an encoder that never stopped.
//
// The predecessor's context is cancelled and its session deliberately left open,
// which is the instant the race leaves behind. The table's clauses are
// routetakeover_test.go's, on every door; what stays here is this door's own
// end of it: POSTs reach the restarted branch's session and never the
// predecessor's, and the predecessor's late Close leaves no rebinding mark.
func TestARestartedCMAFBranchTakesItsRouteFromAPredecessorThatHasNotDetached(t *testing.T) {
	door, _, clock := testDoor(t, CMAFIngestAuth{Mode: CMAFIngestAuthNone}, Limits{}, 0)
	input := func() *branch {
		return newBranch(
			CompositeOptions{Channel: "ch1", Clock: clock, Heartbeat: time.Hour},
			InputSpec{
				Name:    "encoder-a",
				Address: Address{Transport: TransportCMAFIngest, Path: "/live/ch1"},
				Tracks:  []demux.TrackBinding{{ID: "v1080", Kind: demux.KindVideo}},
			}, slog.New(slog.DiscardHandler), dialCMAFIngest)
	}
	receive := func(session *cmafSession, want int) {
		t.Helper()
		deadline := time.After(testsupport.WaitCap(t))
		for got := 0; got < want; got++ {
			select {
			case <-session.units:
			case <-deadline:
				t.Fatalf("the restarted branch's session received %d units, want %d", got, want)
			}
		}
	}

	predecessorCtx, cancel := context.WithCancel(t.Context())
	predecessor, err := door.attach(predecessorCtx, input(), "/live/ch1")
	if err != nil {
		t.Fatalf("attaching the predecessor: %v", err)
	}
	cancel()

	successor, err := door.attach(t.Context(), input(), "/live/ch1")
	if err != nil {
		t.Fatalf("the restarted branch was refused its publishing point while its predecessor's "+
			"session had not detached: %v", err)
	}
	t.Cleanup(func() { _ = successor.Close() })

	header := encodeInit(t, testAVCInit(t, 90000))
	first := testFragment(t, 1, 0, testVideoSamples(2, 3600), 64)
	second := testFragment(t, 2, 7200, testVideoSamples(2, 3600), 64)
	if response := post(t, door, "/live/ch1/v1080", append(append([]byte{}, header...), first...), nil); response.StatusCode != 200 {
		t.Fatalf("the first POST after the restart: status = %d, want 200", response.StatusCode)
	}
	receive(successor, 2)

	// The predecessor's late Close does not mark the successor's publishing
	// point as rebinding.
	_ = predecessor.Close()
	door.mu.Lock()
	_, rebinding := door.rebinding["/live/ch1"]
	door.mu.Unlock()
	if rebinding {
		t.Error("the predecessor's late Close marked the successor's publishing point as rebinding")
	}
	if response := post(t, door, "/live/ch1/v1080", second, nil); response.StatusCode != 200 {
		t.Fatalf("a POST after the predecessor's Close: status = %d, want 200", response.StatusCode)
	}
	receive(successor, 2)
	select {
	case <-predecessor.units:
		t.Error("a POST after the restart reached the predecessor's session")
	default:
	}
}

// At the drain a publisher's next POST is not a new source (#1724): a
// per-fragment encoder opens one per fragment, and its fragments are delivered
// until the channel stops, never cut at an item boundary.
func TestAtTheDrainAPublishersNextPostIsDelivered(t *testing.T) {
	door, refusals, clock := testDoor(t, CMAFIngestAuth{Mode: CMAFIngestAuthNone}, Limits{}, 0)
	_, session := testBranch(t, door, clock, "/live/ch1", "v1080")

	body := encodeInit(t, testAVCInit(t, 90000))
	body = append(body, testFragment(t, 1, 0, testVideoSamples(1, 3600), 64)...)
	post(t, door, "/live/ch1/v1080", body, nil)
	<-session.units

	door.Drain()

	response := post(t, door, "/live/ch1/v1080",
		testFragment(t, 2, 3600, testVideoSamples(3, 3600), 64), nil)
	if response.StatusCode != 200 {
		t.Errorf("status = %d, want 200", response.StatusCode)
	}
	if got := response.Header.Get("Connection"); got == "close" {
		t.Error("the publisher's POST was answered Connection: close at the drain")
	}
	if got := refusals.count(TransportCMAFIngest, RefusedDraining); got != 0 {
		t.Errorf("the publisher's next POST was refused %d times as %s", got, RefusedDraining)
	}
	deadline := time.After(testsupport.WaitCap(t))
	for got := 0; got < 3; got++ {
		select {
		case <-session.units:
		case <-deadline:
			t.Fatalf("the session received %d of the fragment's 3 units after the drain began", got)
		}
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

// An input says whether its channel reads the grid or estimates it, which is the
// field ING-14 says Describe exists for — and it says it from its channel's
// anchor, on every transport, never from the transport itself (#248).
//
// The transport was the answer here for two milestones, and it is the wrong
// question asked on both halves. A cmaf-ingest input on a channel that declared
// no anchorSource is anchored from arrival like any other and used to report the
// opposite of its own timing stage; an input on any other door of a channel that
// *did* declare the anchor is not estimated either, and used to say it was.
//
// It is still answered from a declaration and not from anything the wire said,
// which is the invariant the transport reading was there to keep: an
// anchorSource is static channel configuration, so the answer is settled before
// the first fragment and does not move while the source runs. A field that
// became true when a header arrived would make a channel's answer depend on when
// it was asked, and this one still cannot.
//
// The paired test in internal/channel
// (TestAnInputSaysWhetherItsChannelReadsTheGridOrEstimatesIt) is the same claim
// from a loaded document, and it is where each case is shown to be reachable.
func TestAnInputReportsItsChannelsAnchorAndNotItsOwnTransport(t *testing.T) {
	describe := func(transport string, inherited bool) api.SourceInfo {
		return newBranch(
			CompositeOptions{Channel: "ch1", Clock: timing.NewScriptedClock(time.Now()), Heartbeat: time.Hour},
			InputSpec{
				Name:              "in",
				Address:           Address{Transport: transport, Path: "/live/ch1", Host: "127.0.0.1", Port: 5000},
				Tracks:            []demux.TrackBinding{{ID: "v1080", Kind: demux.KindVideo}},
				InheritedTimeline: inherited,
			}, slog.New(slog.DiscardHandler), dialCMAFIngest).Describe()
	}

	if got := describe(TransportCMAFIngest, false); got.TimelineInherited {
		t.Error("a cmaf-ingest input on a channel anchored from arrival reports that it " +
			"carries its own timeline, which is the door answering for the anchor (#248)")
	}
	if got := describe(TransportCMAFIngest, true); !got.TimelineInherited {
		t.Error("a cmaf-ingest input on the inherited anchor reports that its grid is estimated")
	}
	if got := describe(TransportCMAFIngest, true); got.Transport != TransportCMAFIngest {
		t.Errorf("transport = %q, want %q", got.Transport, TransportCMAFIngest)
	}
	for _, transport := range []string{TransportUDP, TransportRTP, TransportSRT, TransportERTMP} {
		if describe(transport, false).TimelineInherited {
			t.Errorf("a %s input on a channel anchored from arrival reports that it carries "+
				"its own timeline", transport)
		}
		if !describe(transport, true).TimelineInherited {
			t.Errorf("a %s input on a channel anchored on the encoder's timeline reports that "+
				"this node estimates its grid — the door answering for the anchor in the "+
				"other direction (#248)", transport)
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
	deadline := time.After(testsupport.WaitCap(t))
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

// The CMAF-Ingest door's ArrivalTS rule (DS1, #1711): a fragment's units carry
// the instant the fragment was complete, its mdat read, and not the instant its
// moof arrived. On the arrival-time anchor this is the fragment of latency the
// IDR at a fragment's start carries.
func TestAFragmentIsStampedWhenItsMdatHasArrivedNotItsMoof(t *testing.T) {
	door, _, clock := testDoor(t, CMAFIngestAuth{Mode: CMAFIngestAuthNone}, Limits{}, 0)
	_, session := testBranch(t, door, clock, "/live/ch1", "v1080")

	chunks := [][]byte{encodeInit(t, testAVCInit(t, 90000))}
	chunks = append(chunks, topLevelBoxes(t, testFragment(t, 1, 0, testVideoSamples(2, 3600), 64))...)
	last := chunks[len(chunks)-1]
	chunks = append(chunks[:len(chunks)-1], last[:16], last[16:])
	body := &boxPacedReader{chunks: chunks, clock: clock, step: time.Second}
	request := httptest.NewRequest(http.MethodPost, "/live/ch1/v1080", body)
	request.RemoteAddr = "10.1.2.3:44444"
	request.ContentLength = -1
	recorder := httptest.NewRecorder()
	door.ServeHTTP(recorder, request)
	if recorder.Code != 200 {
		t.Fatalf("status = %d, want 200", recorder.Code)
	}

	// The mdat is the fragment's last box, read in two parts: its second part
	// completes the fragment, and the moof came before its first.
	mdat, moof := body.began[len(chunks)-1], body.began[len(chunks)-3]
	deadline := time.After(testsupport.WaitCap(t))
	for i := range 2 {
		select {
		case unit := <-session.units:
			if !unit.ArrivalTS.Equal(mdat) {
				t.Errorf("unit %d is stamped %s; the moof arrived at %s and the mdat completed at %s, "+
					"and a fragment is stamped when it is complete", i, unit.ArrivalTS, moof, mdat)
			}
		case <-deadline:
			t.Fatalf("got %d units, want 2", i)
		}
	}
}

// boxPacedReader hands a body over one chunk at a time, never a read across two,
// and advances a scripted clock as each chunk begins, recording the instant.
type boxPacedReader struct {
	chunks [][]byte
	clock  *timing.ScriptedClock
	step   time.Duration
	next   int
	sent   int
	began  []time.Time
}

func (r *boxPacedReader) Read(p []byte) (int, error) {
	if r.next == len(r.chunks) {
		return 0, io.EOF
	}
	if r.sent == 0 {
		r.clock.Advance(r.step)
		r.began = append(r.began, r.clock.Now())
	}
	n := copy(p, r.chunks[r.next][r.sent:])
	if r.sent += n; r.sent == len(r.chunks[r.next]) {
		r.next, r.sent = r.next+1, 0
	}
	return n, nil
}

// topLevelBoxes splits an encoded stream into its top-level boxes.
func topLevelBoxes(t *testing.T, stream []byte) [][]byte {
	t.Helper()
	var boxes [][]byte
	for len(stream) >= 8 {
		size := int(stream[0])<<24 | int(stream[1])<<16 | int(stream[2])<<8 | int(stream[3])
		if size < 8 || size > len(stream) {
			t.Fatalf("a box declares %d bytes with %d left", size, len(stream))
		}
		boxes = append(boxes, stream[:size])
		stream = stream[size:]
	}
	if n := len(boxes); n < 2 || string(boxes[n-1][4:8]) != "mdat" || string(boxes[n-2][4:8]) != "moof" {
		t.Fatalf("the fragment does not end in a moof and its mdat: %d boxes", n)
	}
	return boxes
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
	case <-time.After(testsupport.WaitCap(t)):
		t.Fatal("no unit arrived after the contained panic")
	}
}

// A panic in a box decoder, before any item reaches deliver, is contained the
// same way: answered, named in the log and counted (#1148). Without the guard
// around the read loop it would leave ServeHTTP for net/http's recover.
//
// mp4ff's decoder table is process-global, so this test is not parallel and
// registers a box type of its own, removed again at its end. The table is
// written twice here (set and remove) without a lock, so a goroutine leaked by
// an earlier test could still be decoding a parameter-set record during those
// two writes; none is named today.
func TestABoxDecoderPanicIsNamedAndCountedAtTheDoor(t *testing.T) {
	door, refusals, clock := testDoor(t, CMAFIngestAuth{Mode: CMAFIngestAuthNone}, Limits{}, 0)
	testBranch(t, door, clock, "/live/ch1", "v1080")
	var logged bytes.Buffer
	door.log = slog.New(slog.NewTextHandler(&logged, nil))

	mp4.SetBoxDecoder("zpnc",
		func(mp4.BoxHeader, uint64, io.Reader) (mp4.Box, error) { panic("a decoder defect") },
		func(mp4.BoxHeader, uint64, bits.SliceReader) (mp4.Box, error) { panic("a decoder defect") })
	t.Cleanup(func() { mp4.RemoveBoxDecoder("zpnc") })

	response := post(t, door, "/live/ch1/v1080", []byte("\x00\x00\x00\x0czpnc\x00\x00\x00\x00"), nil)
	if response.StatusCode != 400 {
		t.Errorf("status = %d, want 400", response.StatusCode)
	}
	if got := refusals.count(TransportCMAFIngest, RefusedFragmentMalformed); got != 1 {
		t.Errorf("%s = %d, want 1", RefusedFragmentMalformed, got)
	}
	if !strings.Contains(logged.String(), "a cmaf-ingest fragment panicked under guard") {
		t.Errorf("the panic was not named in the log:\n%s", logged.String())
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
// open_origin_ingest_refusals_total for an operator to see an encoder that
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
			Timescale:       timing.VideoTimescale, DeadlineBackstop: testBackstop,
		},
		InputSpec{
			Name:    "encoder-a",
			Address: Address{Transport: TransportCMAFIngest, Path: path},
			Tracks:  bindings,
		}, slog.New(slog.DiscardHandler), dialCMAFIngest)

	session, err := door.attach(t.Context(), b, normaliseIngestPath(path))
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
	case <-time.After(testsupport.WaitCap(t)):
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
	case <-time.After(testsupport.WaitCap(t)):
		t.Fatal("a zero-based fragment on an arrival-time channel produced no unit")
	}

	if len(refusals.byWho) != 0 {
		t.Errorf("the controls were refused: %v", refusals.byWho)
	}
}

// testIdleDoor is testDoor with the door's own idle bound set, which is the one
// option no other test in this file varies (#235, #237).
//
// A helper of its own rather than a sixth parameter on testDoor, because a door
// with no idle bound is what every other test here is about and a door with one
// is what these three are: the bound starts a watchdog per session, and a test
// measuring something else should not have one running underneath it.
func testIdleDoor(t *testing.T, idle time.Duration) (
	*CMAFIngestDoor, *recordingRefusals, *timing.ScriptedClock) {

	t.Helper()
	clock := timing.NewScriptedClock(time.Date(2026, 9, 15, 12, 0, 0, 0, time.UTC))
	refusals := &recordingRefusals{}
	handler, err := NewCMAFIngestDoor(CMAFIngestOptions{
		Auth:              CMAFIngestAuth{Mode: CMAFIngestAuthNone},
		Clock:             clock,
		Report:            refusals,
		Logger:            slog.New(slog.DiscardHandler),
		SourceIdleTimeout: idle,
	})
	if err != nil {
		t.Fatalf("building the door: %v", err)
	}
	t.Cleanup(func() { _ = handler.Close() })
	return handler, refusals, clock
}

// firstLoss drains the session the way branch.session does — units first, then
// whatever ends the producer — and returns the error the branch would turn into
// a SourceLost, or nil if none arrived in time.
func firstLoss(t *testing.T, session *cmafSession) error {
	t.Helper()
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
		return err
	case <-time.After(5 * time.Second):
		return nil
	}
}

// A per-fragment encoder that stops posting is reported on the door's own idle
// bound, with no open request to time out (#235).
//
// This is the shape DASH-IF Interface 1 §6.2 item 3 describes and the one
// ffmpeg's dash muxer sends: every POST ends cleanly, thousands of times over a
// channel's life, so nothing is ever truncated and until the bound existed
// nothing was ever reported — the channel starved for the whole written-down
// lossTimeout instead (measured 10.5 s against a 10 s timeout, which is what
// connectionless UDP does).
func TestAnInputThatStopsPostingBetweenFragmentsIsReportedOnTheIdleBound(t *testing.T) {
	const idle = 8 * time.Second
	door, refusals, clock := testIdleDoor(t, idle)
	_, session := testBranch(t, door, clock, "/live/ch1", "v1080")

	// One object per request, each ending where the object does.
	if got := post(t, door, "/live/ch1/v1080",
		encodeInit(t, testAVCInit(t, 90000)), nil).StatusCode; got != 200 {
		t.Fatalf("the CMAF header was answered %d, want 200", got)
	}
	if got := post(t, door, "/live/ch1/v1080",
		testFragment(t, 1, 0, testVideoSamples(2, 3600), 512), nil).StatusCode; got != 200 {
		t.Fatalf("a per-fragment POST was answered %d, want 200", got)
	}

	// And then the encoder dies between two of them. Nothing ends, because
	// nothing is open.
	clock.Advance(idle + idle/4)

	err := firstLoss(t, session)
	if err == nil {
		t.Fatal("an input that stopped posting reported no loss, so the branch would starve")
	}
	if !strings.Contains(err.Error(), "encoder-a") || !strings.Contains(err.Error(), "v1080") {
		t.Errorf("the loss names neither the input nor the quiet track: %v", err)
	}
	if got := refusals.count(TransportCMAFIngest, RefusedIdle); got != 1 {
		t.Errorf("the idle bound was counted %d times under %q, want 1: %v",
			got, RefusedIdle, refusals.byWho)
	}
}

// A healthy per-fragment encoder is not reported: the bound is re-armed by every
// item, so an encoder posting inside it goes on for ever (#235's other half).
func TestAnEncoderThatKeepsPostingIsNeverReportedIdle(t *testing.T) {
	const idle = 8 * time.Second
	door, refusals, clock := testIdleDoor(t, idle)
	_, session := testBranch(t, door, clock, "/live/ch1", "v1080")

	post(t, door, "/live/ch1/v1080", encodeInit(t, testAVCInit(t, 90000)), nil)
	// Six fragments at three quarters of the bound each, which is four and a
	// half bounds of wall clock and no silence longer than one.
	for i := range 6 {
		clock.Advance(idle - idle/4)
		if got := post(t, door, "/live/ch1/v1080",
			testFragment(t, uint32(i+1), uint64(i)*3600, testVideoSamples(2, 3600), 512),
			nil).StatusCode; got != 200 {
			t.Fatalf("fragment %d was answered %d, want 200", i+1, got)
		}
	}
	if got := refusals.count(TransportCMAFIngest, RefusedIdle); got != 0 {
		t.Fatalf("a healthy per-fragment encoder was reported idle %d times", got)
	}
	select {
	case err := <-session.lost:
		t.Fatalf("a healthy per-fragment encoder was reported gone: %v", err)
	default:
	}
}

// wedgedWriter is a request body that hands over what it has and then does what
// a connection whose read deadline has expired does.
type wedgedWriter struct{ from io.Reader }

func (w *wedgedWriter) Read(p []byte) (int, error) {
	n, err := w.from.Read(p)
	if errors.Is(err, io.EOF) {
		return n, os.ErrDeadlineExceeded
	}
	return n, err
}

// deadlineRecorder is an httptest.ResponseRecorder that can carry a read
// deadline, and it records every one the door sets.
//
// A plain recorder cannot: http.ResponseController asks the ResponseWriter for
// SetReadDeadline and a recorder does not have it, so the door's idle bound
// disarms itself and the *arming* half of that bound — the half that is a
// syscall on a real connection and nothing at all here — goes unmeasured. This
// makes it visible, which is what lets a test say the deadline is re-armed per
// read and cleared on the way out.
type deadlineRecorder struct {
	*httptest.ResponseRecorder

	mu        sync.Mutex
	deadlines []time.Time
}

func (d *deadlineRecorder) SetReadDeadline(at time.Time) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.deadlines = append(d.deadlines, at)
	return nil
}

func (d *deadlineRecorder) armed() []time.Time {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Clone(d.deadlines)
}

// A read deadline this door armed is its own clock running out, and it is
// answered, counted and reported as one (#237).
//
// Before the bound existed it arrived here as RefusedFragmentMalformed with the
// detail "reading a box header: ... i/o timeout" — the same reason and the same
// counter a genuinely bad fragment earns, so an operator was told their encoder
// sent garbage when this receiver had given up waiting. And it was a refusal
// and not a loss, so cutting the request bought the channel nothing: it still
// reached FILLER by starvation.
func TestAReadDeadlineUnderAnOpenPostIsAnIdleLossAndNotAMalformedFragment(t *testing.T) {
	const idle = 8 * time.Second
	door, refusals, clock := testIdleDoor(t, idle)
	_, session := testBranch(t, door, clock, "/live/ch1", "v1080")

	body := encodeInit(t, testAVCInit(t, 90000))
	body = append(body, testFragment(t, 1, 0, testVideoSamples(2, 3600), 512)...)

	request := httptest.NewRequest(http.MethodPost, "/live/ch1/v1080",
		&wedgedWriter{from: bytes.NewReader(body[:len(body)-200])})
	request.RemoteAddr = "10.1.2.3:44444"
	recorder := &deadlineRecorder{ResponseRecorder: httptest.NewRecorder()}
	door.ServeHTTP(recorder, request)

	if recorder.Code != http.StatusRequestTimeout {
		t.Errorf("a receiver-side read deadline was answered %d, want %d",
			recorder.Code, http.StatusRequestTimeout)
	}
	if got := refusals.count(TransportCMAFIngest, RefusedIdle); got != 1 {
		t.Errorf("the deadline was counted %d times under %q, want 1: %v",
			got, RefusedIdle, refusals.byWho)
	}
	if got := refusals.count(TransportCMAFIngest, RefusedFragmentMalformed); got != 0 {
		t.Errorf("a receiver-side deadline was counted %d times under %q, which is the reason a "+
			"genuinely bad fragment earns", got, RefusedFragmentMalformed)
	}
	if err := firstLoss(t, session); err == nil {
		t.Error("the door ended its own request and reported no loss, so the channel would still " +
			"reach filler by starvation")
	}

	// The arming half, which no other test reaches. It is re-armed per read
	// rather than set once — that is the whole difference between an idle
	// bound and the whole-request deadline it replaces — and it is cleared on
	// the way out, because this connection is kept alive for the next fragment
	// of a per-fragment encoder and a deadline left armed on it would cut that
	// encoder between two perfectly healthy requests.
	armed := recorder.armed()
	if len(armed) < 3 {
		t.Fatalf("the door armed a read deadline %d times over a body it read in several reads; "+
			"a deadline set once is a whole-request deadline, which is what #237 was about",
			len(armed))
	}
	if last := armed[len(armed)-1]; !last.IsZero() {
		t.Errorf("the door left a read deadline of %s armed on the connection when the handler "+
			"returned; the next request on it would be cut on that", last)
	}
	for _, at := range armed[:len(armed)-1] {
		if at.IsZero() {
			t.Error("the door armed a zero read deadline mid-request, which is no deadline at all")
			break
		}
	}
}

// A request arriving while its branch rebinds is held until the route is back
// and then served, rather than being refused at all (#232).
//
// **The refusal this replaced was measured doing real harm.** Answering the
// window 503 rather than 404 told the truth and was not enough: on the live
// matrix's per-fragment arm, ffmpeg's dash muxer posted its two init objects
// 259 ms into the window, took the 503 and the Connection: close with it, and
// died of a broken pipe without retrying — so a channel that had just reported
// a loss never came back. The door knows the rebind is in flight and knows it
// takes about a second, so it waits.
func TestAnEncoderRetryingWhileTheBranchRebindsIsHeldAndThenServed(t *testing.T) {
	door, refusals, clock := testDoor(t, CMAFIngestAuth{Mode: CMAFIngestAuthNone}, Limits{}, 0)
	_, session := testBranch(t, door, clock, "/live/ch1", "v1080")

	// The loss: the branch tears its session down and will bind again. This is
	// the window.
	_ = session.Close()

	answered := make(chan answer, 1)
	go func() {
		answered <- post(t, door, "/live/ch1/v1080", encodeInit(t, testAVCInit(t, 90000)), nil)
	}()

	// The request is in the door and has not been answered: a door that
	// refused it would have done so long before this.
	select {
	case got := <-answered:
		t.Fatalf("a request arriving while the branch rebound was answered %d straight away; it "+
			"is held for the second the rebind takes", got.StatusCode)
	case <-time.After(200 * time.Millisecond):
	}

	// And the branch comes back.
	_, rebound := testBranch(t, door, clock, "/live/ch1", "v1080")
	select {
	case got := <-answered:
		if got.StatusCode != 200 {
			t.Errorf("the held request was answered %d once the branch was back, want 200", got.StatusCode)
		}
	case <-time.After(testsupport.WaitCap(t)):
		t.Fatal("the held request was never answered after the branch bound again")
	}
	if len(refusals.byWho) != 0 {
		t.Errorf("an encoder that came back during a rebind was refused: %v", refusals.byWho)
	}
	select {
	case <-rebound.connected:
	default:
		t.Error("the held request was served without the new session seeing its encoder arrive")
	}
}

// A branch that does not come back inside the door's patience gets the 503 and
// the Retry-After after all, and a publishing point nobody rebinds is an
// unknown path again once the grace is out (#232).
func TestAnEncoderIsToldToComeBackWhenTheRebindOutlastsTheDoorsPatience(t *testing.T) {
	door, refusals, clock := testDoor(t, CMAFIngestAuth{Mode: CMAFIngestAuthNone}, Limits{}, 0)
	_, session := testBranch(t, door, clock, "/live/ch1", "v1080")
	_ = session.Close()

	answered := post(t, door, "/live/ch1/v1080", encodeInit(t, testAVCInit(t, 90000)), nil)
	if answered.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("a request that outwaited the door's patience was answered %d, want %d: 404 is "+
			"what a misconfigured encoder earns and is not a status a sensible client retries",
			answered.StatusCode, http.StatusServiceUnavailable)
	}
	if got := answered.Header.Get("Retry-After"); got == "" {
		t.Error("the 503 carried no Retry-After, so an encoder is told to wait and not for how long")
	}
	if got := refusals.count(TransportCMAFIngest, RefusedRebinding); got != 1 {
		t.Errorf("the rebind window was counted %d times under %q, want 1: %v",
			got, RefusedRebinding, refusals.byWho)
	}
	if got := refusals.count(TransportCMAFIngest, RefusedPathUnknownChannel); got != 0 {
		t.Errorf("ordinary loss recovery moved %q %d times, so an alert on it cannot mean "+
			"'somebody is posting to the wrong place'", RefusedPathUnknownChannel, got)
	}

	// And a publishing point nobody rebinds is an unknown path again once the
	// grace is out, because that is then the truth about it — answered at once
	// rather than after the door's patience, since there is no longer anything
	// to be patient for.
	//
	// The hold is on the wall clock (awaitRebind; #1433 keeps it there), so "at
	// once" is asserted as what a hold ends in, not how long it took (#1826): an
	// expired mark held as a rebind answers 503 and counts RefusedRebinding again.
	clock.Advance(rebindGrace)
	if got := post(t, door, "/live/ch1/v1080",
		encodeInit(t, testAVCInit(t, 90000)), nil).StatusCode; got != http.StatusNotFound {
		t.Errorf("a POST %s after the branch went away was answered %d, want 404: the patience is "+
			"a courtesy to an encoder whose receiver is coming back, not a permanent answer",
			rebindGrace, got)
	}
	if got := refusals.count(TransportCMAFIngest, RefusedRebinding); got != 1 {
		t.Errorf("the rebind window was counted %d times under %q once it had expired, want the one "+
			"before: an expired mark is not a rebind: %v", got, RefusedRebinding, refusals.byWho)
	}
	if got := refusals.count(TransportCMAFIngest, RefusedPathUnknownChannel); got != 1 {
		t.Errorf("the expired window was counted %d times under %q, want 1: %v",
			got, RefusedPathUnknownChannel, refusals.byWho)
	}
}

// A whole-request readTimeout expiring is not a loss, and is not the door's own
// idle bound either (#237).
//
// **The split was measured rather than reasoned into.** With the two folded
// together, a wedged arm carrying readTimeout 5s and no idle bound filled 4.3 s
// after the freeze and logged "the input went away" — which reads as an
// improvement and is a healthy chunked encoder's outage in disguise: on this
// door such an encoder's request is *always* five seconds old five seconds in,
// so it would earn a branch rebind on a timer for ever.
func TestAWholeRequestDeadlineIsRefusedAndNotReportedAsALoss(t *testing.T) {
	// No idle bound: the only deadline on this request is the listener's, which
	// is what a door with sourceIdleTimeout "0s" and a positive readTimeout has.
	door, refusals, clock := testIdleDoor(t, 0)
	_, session := testBranch(t, door, clock, "/live/ch1", "v1080")

	body := encodeInit(t, testAVCInit(t, 90000))
	body = append(body, testFragment(t, 1, 0, testVideoSamples(2, 3600), 512)...)

	request := httptest.NewRequest(http.MethodPost, "/live/ch1/v1080",
		&wedgedWriter{from: bytes.NewReader(body[:len(body)-200])})
	request.RemoteAddr = "10.1.2.3:44444"
	recorder := httptest.NewRecorder()
	door.ServeHTTP(recorder, request)

	if recorder.Code != http.StatusRequestTimeout {
		t.Errorf("a whole-request deadline was answered %d, want %d",
			recorder.Code, http.StatusRequestTimeout)
	}
	if got := refusals.count(TransportCMAFIngest, RefusedRequestDeadline); got != 1 {
		t.Errorf("the deadline was counted %d times under %q, want 1: %v",
			got, RefusedRequestDeadline, refusals.byWho)
	}
	if got := refusals.count(TransportCMAFIngest, RefusedFragmentMalformed); got != 0 {
		t.Errorf("a receiver-side deadline was counted %d times under %q, which is the reason a "+
			"genuinely bad fragment earns", got, RefusedFragmentMalformed)
	}
	if got := refusals.count(TransportCMAFIngest, RefusedIdle); got != 0 {
		t.Errorf("a whole-request deadline was counted %d times under %q, which promises the "+
			"input has been reported gone", got, RefusedIdle)
	}
	select {
	case err := <-session.lost:
		t.Fatalf("a whole-request deadline reported the input gone: %v — a healthy chunked "+
			"encoder meets this deadline every readTimeout seconds", err)
	default:
	}
}

// The bound is per track: one track going quiet under a live one is counted
// once, named, and is not an input loss; the input is gone only when every
// track is quiet (#1271, which rewrote #235's whole-input rule).
//
// §6.2 item 8 has an ingest source use a parallel connection per CMAF track, so
// half an encoder failing is a shape this door actually meets. Under #235 it
// was reported as the whole input gone, which on the bridge spike's
// seven-track pulled ladder turned each late segment into a rebind, a no-init
// refusal on every track and three to five positions of filler on every track.
// The user's decision on #1246: the quiet track goes to filler alone, by the
// channel's own starvation rule, and the input is gone only when every track
// is idle.
func TestOneQuietTrackUnderALiveOneIsCountedAndTheInputIsGoneOnlyWhenEveryTrackIs(t *testing.T) {
	const idle = 8 * time.Second
	door, refusals, clock := testIdleDoor(t, idle)
	_, session := testBranch(t, door, clock, "/live/ch1", "v1080", "v720")

	header := encodeInit(t, testAVCInit(t, 90000))
	post(t, door, "/live/ch1/v1080", header, nil)
	post(t, door, "/live/ch1/v720", header, nil)

	// v720 goes on delivering for a bound and a half; v1080 stopped at the
	// header.
	sequence := uint32(0)
	deliver := func(track string) {
		t.Helper()
		sequence++
		if got := post(t, door, "/live/ch1/"+track,
			testFragment(t, sequence, uint64(sequence)*3600, testVideoSamples(2, 3600), 512),
			nil).StatusCode; got != 200 {
			t.Fatalf("a fragment on %s was answered %d, want 200", track, got)
		}
	}
	for range 3 {
		clock.Advance(idle / 2)
		deliver("v720")
	}

	waitForIdleCount(t, refusals, 1)
	select {
	case err := <-session.lost:
		t.Fatalf("one quiet track under a live one reported the whole input gone: %v", err)
	case <-time.After(200 * time.Millisecond):
	}

	// Still one count however long the same silence goes on: it is one
	// silence, and the next tick does not count it again.
	for range 3 {
		clock.Advance(idle / 2)
		deliver("v720")
	}
	if got := refusals.count(TransportCMAFIngest, RefusedIdle); got != 1 {
		t.Errorf("one track's one silence was counted %d times under %q, want 1: %v",
			got, RefusedIdle, refusals.byWho)
	}

	// v1080 comes back, which re-arms its count, and then the whole encoder
	// stops: now the input is gone, and both tracks' silences are counted.
	deliver("v1080")
	clock.Advance(idle + idle/4)

	err := firstLoss(t, session)
	if err == nil {
		t.Fatal("an input whose every track stopped reported no loss")
	}
	if !strings.Contains(err.Error(), "encoder-a") {
		t.Errorf("the loss does not name the input: %v", err)
	}
	if got := refusals.count(TransportCMAFIngest, RefusedIdle); got != 3 {
		t.Errorf("the idle bound was counted %d times under %q, want 3 (v1080 twice, v720 "+
			"once): %v", got, RefusedIdle, refusals.byWho)
	}
}

// A read deadline on one track's open POST while another track delivers is
// that track's silence alone (#1271): answered 408 and counted once, and not
// counted again when the watchdog sees the same silence. The input is gone
// only once the other track is quiet too.
func TestAReadDeadlineOnOneTrackUnderALiveOneIsNotAnInputLoss(t *testing.T) {
	const idle = 8 * time.Second
	door, refusals, clock := testIdleDoor(t, idle)
	_, session := testBranch(t, door, clock, "/live/ch1", "v1080", "v720")

	header := encodeInit(t, testAVCInit(t, 90000))
	if got := post(t, door, "/live/ch1/v720", header, nil).StatusCode; got != 200 {
		t.Fatalf("the CMAF header on v720 was answered %d, want 200", got)
	}

	body := append(append([]byte{}, header...),
		testFragment(t, 1, 0, testVideoSamples(2, 3600), 512)...)
	request := httptest.NewRequest(http.MethodPost, "/live/ch1/v1080",
		&wedgedWriter{from: bytes.NewReader(body[:len(body)-200])})
	request.RemoteAddr = "10.1.2.3:44444"
	recorder := &deadlineRecorder{ResponseRecorder: httptest.NewRecorder()}
	door.ServeHTTP(recorder, request)

	if recorder.Code != http.StatusRequestTimeout {
		t.Errorf("a read deadline on one track was answered %d, want %d",
			recorder.Code, http.StatusRequestTimeout)
	}
	if got := refusals.count(TransportCMAFIngest, RefusedIdle); got != 1 {
		t.Errorf("the deadline was counted %d times under %q, want 1: %v",
			got, RefusedIdle, refusals.byWho)
	}
	select {
	case err := <-session.lost:
		t.Fatalf("a read deadline on one track under a live one reported the whole input gone: %v",
			err)
	default:
	}

	// And then v720 goes quiet as well: the input is gone, v720's silence is
	// counted, and v1080's, which the read deadline already counted, is not.
	clock.Advance(idle + idle/4)
	if err := firstLoss(t, session); err == nil {
		t.Fatal("an input whose every track stopped reported no loss")
	}
	if got := refusals.count(TransportCMAFIngest, RefusedIdle); got != 2 {
		t.Errorf("the idle bound was counted %d times under %q, want 2 (one per track's "+
			"silence): %v", got, RefusedIdle, refusals.byWho)
	}
}

// The other order of the same silence: the watchdog counts a quiet track
// first, and then a POST on that track that never completes an item meets its
// read deadline. It is one silence, so it is counted once (#1271). A chunked
// track that stalls after part of its next fragment arrives this way.
func TestAQuietTrackTheWatchdogCountedIsNotCountedAgainByItsReadDeadline(t *testing.T) {
	const idle = 8 * time.Second
	door, refusals, clock := testIdleDoor(t, idle)
	_, session := testBranch(t, door, clock, "/live/ch1", "v1080", "v720")

	header := encodeInit(t, testAVCInit(t, 90000))
	post(t, door, "/live/ch1/v1080", header, nil)
	post(t, door, "/live/ch1/v720", header, nil)
	for i := range 3 {
		clock.Advance(idle / 2)
		if got := post(t, door, "/live/ch1/v720",
			testFragment(t, uint32(i+1), uint64(i)*3600, testVideoSamples(2, 3600), 512),
			nil).StatusCode; got != 200 {
			t.Fatalf("a fragment on the live track was answered %d, want 200", got)
		}
	}
	waitForIdleCount(t, refusals, 1)

	// Part of v1080's next fragment, and then nothing: no item completes, so
	// the silence the watchdog counted is still the one this deadline ends.
	fragment := testFragment(t, 1, 0, testVideoSamples(2, 3600), 512)
	request := httptest.NewRequest(http.MethodPost, "/live/ch1/v1080",
		&wedgedWriter{from: bytes.NewReader(fragment[:len(fragment)-200])})
	request.RemoteAddr = "10.1.2.3:44444"
	recorder := &deadlineRecorder{ResponseRecorder: httptest.NewRecorder()}
	door.ServeHTTP(recorder, request)

	if recorder.Code != http.StatusRequestTimeout {
		t.Errorf("the read deadline was answered %d, want %d", recorder.Code, http.StatusRequestTimeout)
	}
	if got := refusals.count(TransportCMAFIngest, RefusedIdle); got != 1 {
		t.Errorf("one silence seen by both clocks was counted %d times under %q, want 1: %v",
			got, RefusedIdle, refusals.byWho)
	}
	select {
	case err := <-session.lost:
		t.Fatalf("a read deadline on one track under a live one reported the whole input gone: %v",
			err)
	default:
	}
}

// waitForIdleCount waits for the door's idle count to reach want: the watchdog
// reads the scripted clock's tick on its own goroutine.
func waitForIdleCount(t *testing.T, refusals *recordingRefusals, want int) {
	t.Helper()
	deadline := time.Now().Add(testsupport.WaitCap(t))
	for refusals.count(TransportCMAFIngest, RefusedIdle) < want {
		if time.Now().After(deadline) {
			t.Fatalf("the idle bound was counted %d times, want %d: %v",
				refusals.count(TransportCMAFIngest, RefusedIdle), want, refusals.byWho)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// A two-track encoder is never left with one track live and the other refused
// under the attempt bound (#249).
//
// **The bound this door had was per request, and an encoder is not a request.**
// §6.2 item 8 has an ingest source open a connection per CMAF track and §6.2
// item 3's shape opens one per fragment, all from one address — so a two-track
// encoder spent its own attempt budget on itself. The observed failure was one
// track declaring its format while the other went on being refused under
// `attempts` until that feeder gave up, leaving the channel running on audio
// alone: the shape #233's media loss is reached through, manufactured by the
// door out of an ordinary reconnect.
//
// The budget here is one. Under the old rule the second track could not be
// admitted at all; under this one it rides in on the first track's session,
// and every fragment after it does too.
func TestATwoTrackEncoderIsNeverLeftHalfAdmittedByTheAttemptBound(t *testing.T) {
	door, refusals, clock := testDoor(t, CMAFIngestAuth{Mode: CMAFIngestAuthNone},
		Limits{AttemptsPerMinute: 1}, 0)
	_, session := testBranch(t, door, clock, "/live/ch1", "v1080", "a-main")

	header := encodeInit(t, testAVCInit(t, 90000))
	// The whole encoder, in the order a source that opens a connection per
	// track produces it: both headers, then fragments on both, all from one
	// peer and all well inside one minute.
	for _, track := range []string{"v1080", "a-main"} {
		if got := post(t, door, "/live/ch1/"+track, header, nil).StatusCode; got != 200 {
			t.Fatalf("the CMAF header for track %s was answered %d, want 200: a two-track "+
				"encoder must not spend its attempt budget on itself", track, got)
		}
	}
	for i := range 4 {
		for _, track := range []string{"v1080", "a-main"} {
			fragment := testFragment(t, uint32(i+1), uint64(i)*3600, testVideoSamples(2, 3600), 512)
			if got := post(t, door, "/live/ch1/"+track, fragment, nil).StatusCode; got != 200 {
				t.Fatalf("fragment %d on track %s was answered %d, want 200: a per-fragment "+
					"encoder must not spend an attempt per fragment", i+1, track, got)
			}
		}
	}

	if got := refusals.count(TransportCMAFIngest, RefusedAttempts); got != 0 {
		t.Errorf("one encoder was refused under %q %d times by its own budget: %v",
			RefusedAttempts, got, refusals.byWho)
	}
	// And the half-admitted state itself: both declared tracks have state, so
	// neither is the one that gave up.
	for _, track := range []api.TrackID{"v1080", "a-main"} {
		if session.tracks[track].timescale == 0 {
			t.Errorf("track %s never declared its format, so this channel is running on the "+
				"other one alone — which is what #249 is about", track)
		}
	}
}

// And the bound still bites a source that is arriving rather than publishing:
// the exemption is for an encoder already being served, not for everyone who
// shares its address (#249).
func TestTheAttemptBoundStillRefusesASourceThatIsOnlyArriving(t *testing.T) {
	door, refusals, clock := testDoor(t, CMAFIngestAuth{Mode: CMAFIngestAuthNone},
		Limits{AttemptsPerMinute: 2}, 0)
	testBranch(t, door, clock, "/live/ch1", "v1080")

	// §6.2 item 2's manifest is routed and dropped without opening a session,
	// so a peer posting them is a source turning up over and over.
	manifest := []byte(`<?xml version="1.0"?><MPD xmlns="urn:mpeg:dash:schema:mpd:2011"/>`)
	for attempt := range 2 {
		if got := post(t, door, "/live/ch1/manifest.mpd", manifest, nil).StatusCode; got != 200 {
			t.Fatalf("attempt %d, inside the bound, was answered %d", attempt+1, got)
		}
	}
	if got := post(t, door, "/live/ch1/manifest.mpd", manifest, nil).StatusCode; got != 429 {
		t.Errorf("the attempt past the bound was answered %d, want 429: a source that is not "+
			"publishing is still counted", got)
	}
	if got := refusals.count(TransportCMAFIngest, RefusedAttempts); got != 1 {
		t.Errorf("%s = %d, want 1: %v", RefusedAttempts, got, refusals.byWho)
	}
}

// The attempt exemption is the publishing point's and not the address's, so a
// second client sharing a peer address gets nothing from a publisher's session
// unless it is posting into the same publishing point (#250).
//
// **This is the NAT case, and the door cannot tell it from the encoder's own
// second track.** "One peer address" and "one encoder" are not the same thing
// in a great many deployments — every client behind one NAT is one address to
// this door — so an exemption keyed on the address alone hands
// `attemptsPerMinute` to whoever shares it. Keyed on the publishing point as
// well, the co-located client is exempt only where it is already being served,
// which is exactly the case #249 is about.
func TestTheAttemptExemptionIsThePublishingPointsAndNotTheAddresss(t *testing.T) {
	door, refusals, clock := testDoor(t, CMAFIngestAuth{Mode: CMAFIngestAuthNone},
		Limits{AttemptsPerMinute: 1}, 0)
	testBranch(t, door, clock, "/live/ch1", "v1080")
	testBranch(t, door, clock, "/live/ch2", "v1080")

	// The publisher turns up on ch1 and spends the whole budget doing it.
	header := encodeInit(t, testAVCInit(t, 90000))
	if got := post(t, door, "/live/ch1/v1080", header, nil).StatusCode; got != 200 {
		t.Fatalf("the publisher's first request was answered %d, want 200", got)
	}
	// Its own next request into the same publishing point rides on that
	// session, which is #249 and must go on being true.
	if got := post(t, door, "/live/ch1/v1080",
		testFragment(t, 1, 0, testVideoSamples(2, 3600), 512), nil).StatusCode; got != 200 {
		t.Fatalf("the publisher's own second request into its publishing point was answered %d, "+
			"want 200: one encoder must not spend its budget on itself (#249)", got)
	}

	// And the client next to it behind the same NAT, posting somewhere else,
	// is charged like anyone else — the budget is gone, so it is refused.
	if got := post(t, door, "/live/ch2/v1080", header, nil).StatusCode; got != 429 {
		t.Errorf("a request from the publisher's address to a *different* publishing point was "+
			"answered %d, want 429: the exemption is the publishing point's, not the address's "+
			"(#250)", got)
	}
	if got := refusals.count(TransportCMAFIngest, RefusedAttempts); got != 1 {
		t.Errorf("%s = %d, want 1: %v", RefusedAttempts, got, refusals.byWho)
	}
}

// And an unauthenticated request is never exempt, whatever address it comes
// from, so the timing of a 429 says nothing about which publishing points are
// live (#250).
//
// That is the same property this door's gate order already buys for the status
// codes — authentication is answered before the routing table so that an
// unauthenticated peer learns nothing about which publishing points exist — and
// the attempt bound would have been a way round it: a co-located peer that was
// exempt on one path and charged on another could read the door's routing table
// off the *absence* of a refusal, without ever presenting a credential.
func TestAnUnauthenticatedRequestIsNeverExemptFromTheAttemptBound(t *testing.T) {
	door, refusals, clock := testDoor(t,
		CMAFIngestAuth{Mode: CMAFIngestAuthBearer, Credential: []byte("token")},
		Limits{AttemptsPerMinute: 2}, 0)
	testBranch(t, door, clock, "/live/ch1", "v1080")

	bearer := func(r *http.Request) { r.Header.Set("Authorization", "Bearer token") }
	header := encodeInit(t, testAVCInit(t, 90000))

	// The publisher turns up, spending one attempt, and its next request into
	// the same publishing point is free.
	if got := post(t, door, "/live/ch1/v1080", header, bearer).StatusCode; got != 200 {
		t.Fatalf("the publisher's first request was answered %d, want 200", got)
	}
	if got := post(t, door, "/live/ch1/v1080",
		testFragment(t, 1, 0, testVideoSamples(2, 3600), 512), bearer).StatusCode; got != 200 {
		t.Fatalf("an established publisher's next request was answered %d, want 200", got)
	}

	// Now the same address with no credential, onto the same publishing point.
	// It is charged, so the second of them is past the bound — where an
	// exemption that did not read the credential would have let it post for
	// ever and learn that this path is live.
	if got := post(t, door, "/live/ch1/v1080", header, nil).StatusCode; got != 401 {
		t.Fatalf("an unauthenticated request was answered %d, want 401", got)
	}
	if got := post(t, door, "/live/ch1/v1080", header, nil).StatusCode; got != 429 {
		t.Errorf("an unauthenticated request from an established publisher's address was answered "+
			"%d, want 429: nothing is exempt before it has presented a credential (#250)", got)
	}
	if got := refusals.count(TransportCMAFIngest, RefusedAttempts); got != 1 {
		t.Errorf("%s = %d, want 1: %v", RefusedAttempts, got, refusals.byWho)
	}
}

// A chunked POST cut inside a chunk surfaces as io.ErrUnexpectedEOF from
// net/http, not io.EOF; it is a truncation, the same as a plain EOF (#1491).
func TestChunkedCutInsideMdatIsTruncated(t *testing.T) {
	box := make([]byte, 8, 108)
	binary.BigEndian.PutUint32(box, 1000) // the mdat declares more than arrives
	copy(box[4:], "mdat")
	box = append(box, bytes.Repeat([]byte{7}, 100)...)
	body := httputil.NewChunkedReader(strings.NewReader("200\r\n" + string(box)))
	err := readIngestBoxes(body, 1<<20, nil, func(ingestItem) error { return nil })
	if !errors.Is(err, errIngestTruncated) {
		t.Fatalf("a chunked body cut inside an mdat: got %v, want errIngestTruncated", err)
	}
}

// The same cut through the door itself, over a request body that is net/http's
// chunked reader: no fragment-malformed is counted and the branch is told the
// input went away (#1491).
func TestAChunkedPostCutInsideAnMdatIsALossAndNotARefusal(t *testing.T) {
	door, refusals, clock := testDoor(t, CMAFIngestAuth{Mode: CMAFIngestAuthNone}, Limits{}, 0)
	_, session := testBranch(t, door, clock, "/live/ch1", "v1080")

	body := encodeInit(t, testAVCInit(t, 90000))
	body = append(body, testFragment(t, 1, 0, testVideoSamples(2, 3600), 512)...)
	cut := body[:len(body)-200]
	// One chunk declared longer than what arrives: the connection closed inside it.
	wire := fmt.Sprintf("%x\r\n%s", len(cut)+200, cut)
	request := httptest.NewRequest(http.MethodPost, "/live/ch1/v1080",
		io.NopCloser(httputil.NewChunkedReader(strings.NewReader(wire))))
	request.RemoteAddr = "10.1.2.3:44444"
	door.ServeHTTP(httptest.NewRecorder(), request)

	if got := refusals.count(TransportCMAFIngest, RefusedFragmentMalformed); got != 0 {
		t.Errorf("%s = %d, want 0: a cut connection is not a malformed fragment: %v",
			RefusedFragmentMalformed, got, refusals.byWho)
	}
	done := make(chan error, 1)
	go func() {
		var units []api.MediaUnit
		for {
			units = units[:0]
			if err := session.Produce(context.Background(), &units); err != nil || len(units) == 0 {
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
	case <-time.After(testsupport.WaitCap(t)):
		t.Fatal("a chunked POST cut inside an mdat reported no loss")
	}
}

// What the door makes of a body, over a real connection. The door reads its
// body's plain io.EOF as the framing met (Content-Length reached, or the
// terminating zero chunk read) and a cut as io.ErrUnexpectedEOF, so:
//   - a body cut short is the input going away: a loss and no refusal (#1491);
//   - a reset connection is the same (#1787 O1);
//   - a body complete by its framing that still ends inside a box, a box header,
//     after a moof, or after a styp with only prft or emsg boxes since, is the
//     peer's malformed fragment: refused, and no loss (#1784, #1787, #1790 O-b,
//     #1951);
//   - a body complete by its framing that ends between whole fragments is a
//     success.
func TestTheDoorTellsACutBodyFromACompleteMalformedOne(t *testing.T) {
	init := encodeInit(t, testAVCInit(t, 90000))
	fragment := testFragment(t, 1, 0, testVideoSamples(2, 3600), 512)
	moofLen := int(binary.BigEndian.Uint32(fragment))
	good := append(append([]byte{}, init...), fragment...)
	cut := good[:len(good)-200]
	// A moof whose payload is not boxes, sized as it says.
	badMoof := []byte{0, 0, 0, 16, 'm', 'o', 'o', 'f', 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff}
	malformed := append(append([]byte{}, init...), badMoof...)
	partialHeader := append(append([]byte{}, init...), fragment[:5]...)       // 5 bytes of a moof header
	moofOnly := append(append([]byte{}, init...), fragment[:moofLen]...)      // a moof, no mdat
	partialMdat := append(append([]byte{}, init...), fragment[:moofLen+5]...) // a moof, 5 bytes of an mdat header
	largesize := []byte{0, 0, 0, 1, 'm', 'd', 'a', 't'}                       // the first 8 bytes of a largesize mdat header
	// A fragment that opened with its styp and never started its media (#1790 O-b).
	styp := []byte{0, 0, 0, 16, 's', 't', 'y', 'p', 'c', 'm', 'f', 's', 0, 0, 0, 0}
	stypOnly := append(append([]byte{}, init...), styp...)
	// The same, with a prft, an emsg or both after the styp: they reset the
	// fragment's position and still leave it begun (#1951).
	encode := func(box mp4.Box) []byte {
		var out bytes.Buffer
		if err := box.Encode(&out); err != nil {
			t.Fatal(err)
		}
		return out.Bytes()
	}
	prft := encode(mp4.CreatePrftBox(1, 0, 1, mp4.NTP64(1<<32), 0))
	emsg := encode(&mp4.EmsgBox{Version: 1, TimeScale: 90000, ID: 1, SchemeIDURI: "urn:open-origin:test", Value: "1"})
	concat := func(parts ...[]byte) []byte { return bytes.Join(parts, nil) }
	stypPrft := concat(init, styp, prft)
	stypEmsg := concat(init, styp, emsg)
	stypPrftEmsg := concat(init, styp, prft, emsg)
	// A whole fragment led by all three: a per-fragment POST ending between
	// fragments, which stays a success.
	ledFragment := concat(init, styp, prft, emsg, fragment)
	// Any other box after a styp ends the item, as before #1951: not widened.
	stypPrftFree := concat(init, styp, prft, []byte{0, 0, 0, 8, 'f', 'r', 'e', 'e'})

	const head = "POST /live/ch1/v1080 HTTP/1.1\r\nHost: x\r\n"
	chunk := func(b []byte, declared int) string { return fmt.Sprintf("%x\r\n%s", declared, b) }
	// exact is a Content-Length body that carries what it says; whole is a
	// chunked body ended by its zero chunk.
	exact := func(b []byte) string { return head + fmt.Sprintf("Content-Length: %d\r\n\r\n", len(b)) + string(b) }
	whole := func(b []byte) string {
		return head + "Transfer-Encoding: chunked\r\n\r\n" + chunk(b, len(b)) + "\r\n0\r\n\r\n"
	}
	const (
		loss     = iota // a cut: reported as a loss, nothing refused
		refused         // the peer's malformed fragment: counted, no loss
		reset           // the connection reset mid-body: a loss, nothing refused
		accepted        // a body that ends between whole items: 200, no loss, nothing refused
	)
	for _, tc := range []struct {
		name string
		wire string
		want int
	}{
		{"chunked cut mid-chunk inside an mdat",
			head + "Transfer-Encoding: chunked\r\n\r\n" + chunk(cut, len(cut)+200), loss},
		{"chunked cut at a chunk boundary inside an mdat",
			head + "Transfer-Encoding: chunked\r\n\r\n" + chunk(cut, len(cut)) + "\r\n", loss},
		{"content-length short inside an mdat",
			head + fmt.Sprintf("Content-Length: %d\r\n\r\n", len(cut)+200) + string(cut), loss},

		{"content-length exact, last box malformed", exact(malformed), refused},
		{"chunked complete, last box malformed", whole(malformed), refused},

		{"content-length exact, last mdat declares more than it carries", exact(cut), refused},
		{"chunked complete, last mdat declares more than it carries", whole(cut), refused},
		{"content-length exact, ends in a partial box header", exact(partialHeader), refused},
		{"chunked complete, ends in a partial box header", whole(partialHeader), refused},
		{"content-length exact, ends in a partial mdat header after a moof", exact(partialMdat), refused},
		{"chunked complete, ends in a partial mdat header after a moof", whole(partialMdat), refused},
		{"content-length exact, a moof with no mdat", exact(moofOnly), refused},
		{"chunked complete, a moof with no mdat", whole(moofOnly), refused},
		{"content-length exact, the start of a largesize mdat header alone", exact(largesize), refused},
		{"chunked complete, the start of a largesize mdat header alone", whole(largesize), refused},
		{"content-length exact, ends right after a styp", exact(stypOnly), refused},
		{"chunked complete, ends right after a styp", whole(stypOnly), refused},
		{"content-length exact, ends after a styp and a prft", exact(stypPrft), refused},
		{"chunked complete, ends after a styp and a prft", whole(stypPrft), refused},
		{"content-length exact, ends after a styp and an emsg", exact(stypEmsg), refused},
		{"chunked complete, ends after a styp and an emsg", whole(stypEmsg), refused},
		{"content-length exact, ends after a styp, a prft and an emsg", exact(stypPrftEmsg), refused},
		{"chunked complete, ends after a styp, a prft and an emsg", whole(stypPrftEmsg), refused},

		{"content-length exact, a fragment led by styp, prft and emsg", exact(ledFragment), accepted},
		{"chunked complete, a fragment led by styp, prft and emsg", whole(ledFragment), accepted},
		{"content-length exact, a styp, a prft and a free box", exact(stypPrftFree), accepted},
		{"chunked complete, a styp, a prft and a free box", whole(stypPrftFree), accepted},

		{"content-length reset inside an mdat",
			head + fmt.Sprintf("Content-Length: %d\r\n\r\n", len(cut)+200) + string(cut), reset},
		{"chunked reset inside an mdat",
			head + "Transfer-Encoding: chunked\r\n\r\n" + chunk(cut, len(cut)+200), reset},
	} {
		t.Run(tc.name, func(t *testing.T) {
			door, refusals, clock := testDoor(t, CMAFIngestAuth{Mode: CMAFIngestAuthNone}, Limits{}, 0)
			_, session := testBranch(t, door, clock, "/live/ch1", "v1080")
			server := httptest.NewServer(door)
			defer server.Close()

			conn, err := net.Dial("tcp", server.Listener.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = conn.Close() }()
			if _, err := io.WriteString(conn, tc.wire); err != nil {
				t.Fatal(err)
			}
			var answer []byte
			if tc.want == reset {
				// RST and not FIN: a zero linger makes Close reset the connection.
				if err := conn.(*net.TCPConn).SetLinger(0); err != nil {
					t.Fatal(err)
				}
				if err := conn.Close(); err != nil {
					t.Fatal(err)
				}
			} else {
				if err := conn.(*net.TCPConn).CloseWrite(); err != nil {
					t.Fatal(err)
				}
				answer, _ = io.ReadAll(conn) // the door has answered when it has read the body
			}
			done := make(chan error, 1)
			go func() {
				var units []api.MediaUnit
				for {
					units = units[:0]
					if err := session.Produce(context.Background(), &units); err != nil || len(units) == 0 {
						done <- err
						return
					}
				}
			}()
			if tc.want == refused || tc.want == accepted {
				// Neither a refusal nor a success is a loss: the branch is told
				// nothing beyond any units, so this wait is for an event that
				// must not come. A loss is answered 200 with nothing refused
				// too (the peer is gone, so nothing is written), and this wait
				// is what tells a success from it.
				select {
				case err := <-done:
					t.Errorf("the body was also reported as a loss: %v", err)
				case <-time.After(500 * time.Millisecond):
				}
				if tc.want == accepted {
					if !bytes.HasPrefix(answer, []byte("HTTP/1.1 200 ")) {
						t.Errorf("the door answered %q, want 200: a body that ends between whole items is a success", answer)
					}
					if len(refusals.byWho) != 0 {
						t.Errorf("refusals %v, want none", refusals.byWho)
					}
					return
				}
				if got := refusals.count(TransportCMAFIngest, RefusedFragmentMalformed); got != 1 {
					t.Errorf("%s = %d, want 1: a body complete by its framing that ends inside a box is a malformed fragment: %v",
						RefusedFragmentMalformed, got, refusals.byWho)
				}
				if !bytes.HasPrefix(answer, []byte("HTTP/1.1 400 ")) {
					t.Errorf("the door answered %q, want 400", answer)
				}
				return
			}
			select {
			case err := <-done:
				if err == nil {
					t.Fatal("Produce returned no error, so the branch would report no SourceLost")
				}
			case <-time.After(testsupport.WaitCap(t)):
				t.Fatal("a cut body reported no loss")
			}
			if got := refusals.count(TransportCMAFIngest, RefusedFragmentMalformed); got != 0 {
				t.Errorf("%s = %d, want 0: a cut body is not a malformed fragment: %v",
					RefusedFragmentMalformed, got, refusals.byWho)
			}
		})
	}
}

// watchedBody is a request body that says when the door has read a given number
// of its bytes, and keeps the error its last read returned for the log.
type watchedBody struct {
	io.ReadCloser
	mu      sync.Mutex
	read    int
	at      int
	reached chan struct{}
	err     error
}

func (b *watchedBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	b.mu.Lock()
	defer b.mu.Unlock()
	b.read += n
	if b.read >= b.at && b.reached != nil {
		close(b.reached)
		b.reached = nil
	}
	if err != nil {
		b.err = err
	}
	return n, err
}

// cutMidFragment POSTs a CMAF header and most of a fragment to the door over a
// real connection — HTTP/2 on TLS, or HTTP/1 — and, once the door has read every
// byte sent, ends the request with end: by cancelling it, by dropping the
// connection it rides on, by ending its body, or by closing the server. It returns when the door's
// handler has returned, with the error the door's last body read saw.
func cutMidFragment(t *testing.T, door *CMAFIngestDoor, h2 bool, declared bool,
	end func(server *httptest.Server, cancel context.CancelFunc, conn net.Conn, body *io.PipeWriter)) error {

	t.Helper()
	good := append(encodeInit(t, testAVCInit(t, 90000)), testFragment(t, 1, 0, testVideoSamples(2, 3600), 512)...)
	cut := good[:len(good)-200]

	reached := make(chan struct{})
	served := make(chan struct{})
	var body *watchedBody
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(served)
		if want := map[bool]int{true: 2, false: 1}[h2]; r.ProtoMajor != want {
			t.Errorf("the request arrived over HTTP/%d, want HTTP/%d", r.ProtoMajor, want)
		}
		body = &watchedBody{ReadCloser: r.Body, at: len(cut), reached: reached}
		r.Body = body
		door.ServeHTTP(w, r)
	}))
	server.EnableHTTP2 = h2
	dialed := make(chan net.Conn, 1)
	var transport *http.Transport
	if h2 {
		server.StartTLS()
		transport = server.Client().Transport.(*http.Transport).Clone()
		config := transport.TLSClientConfig.Clone()
		config.NextProtos = []string{"h2"}
		config.ServerName = "127.0.0.1"
		transport.DialTLSContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
			raw, err := (&net.Dialer{}).DialContext(ctx, network, addr)
			if err != nil {
				return nil, err
			}
			dialed <- raw
			conn := tls.Client(raw, config)
			return conn, conn.HandshakeContext(ctx)
		}
	} else {
		server.Start()
		transport = &http.Transport{DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			raw, err := (&net.Dialer{}).DialContext(ctx, network, addr)
			if err == nil {
				dialed <- raw
			}
			return raw, err
		}}
	}
	defer server.Close()
	defer transport.CloseIdleConnections()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	reader, writer := io.Pipe()
	defer func() { _ = writer.Close() }()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, server.URL+"/live/ch1/v1080", reader)
	if err != nil {
		t.Fatal(err)
	}
	request.ContentLength = -1
	if declared {
		request.ContentLength = int64(len(good))
	}
	go func() {
		if response, err := transport.RoundTrip(request); err == nil {
			_ = response.Body.Close()
		}
	}()
	go func() { _, _ = writer.Write(cut) }()

	select {
	case <-reached:
	case <-time.After(testsupport.WaitCap(t)):
		t.Fatal("the door never read the bytes sent")
	}
	end(server, cancel, <-dialed, writer)
	select {
	case <-served:
	case <-time.After(testsupport.WaitCap(t)):
		t.Fatal("the door's handler never returned")
	}
	body.mu.Lock()
	defer body.mu.Unlock()
	return body.err
}

// The ends cutMidFragment cuts a POST with.
var (
	cutByReset = func(_ *httptest.Server, cancel context.CancelFunc, _ net.Conn, _ *io.PipeWriter) { cancel() }
	cutByDrop  = func(_ *httptest.Server, _ context.CancelFunc, conn net.Conn, _ *io.PipeWriter) { _ = conn.Close() }
	// END_STREAM, or HTTP/1's end of body, short of the declared Content-Length.
	cutShort = func(_ *httptest.Server, _ context.CancelFunc, _ net.Conn, body *io.PipeWriter) { _ = body.Close() }
	// The node closing every connection under the door, as CloseIngest does.
	cutByTheNode = func(server *httptest.Server, _ context.CancelFunc, _ net.Conn, _ *io.PipeWriter) {
		_ = server.Config.Close()
	}
)

// refusedAndNotLost is the user's answer on #1960 for a POST cut inside a
// fragment by an HTTP/2 reset or drop, by the node's own close, or by the peer
// while the node drains: refused fragment-malformed once, which is deny's WARN
// "a cmaf-ingest request was refused", and nothing told to the branch.
func refusedAndNotLost(t *testing.T, refusals *recordingRefusals, session *cmafSession, err error) {
	t.Helper()
	t.Logf("the body's last read error: %T: %v", err, err)
	if got := refusals.count(TransportCMAFIngest, RefusedFragmentMalformed); got != 1 {
		refusals.mu.Lock()
		defer refusals.mu.Unlock()
		t.Errorf("%s = %d, want 1 (user, 2026-11-12, #1960): %v", RefusedFragmentMalformed, got, refusals.byWho)
	}
	select {
	case lost := <-session.lost:
		t.Errorf("a loss was reported (%v), want the refusal alone (user, 2026-11-12, #1960)", lost)
	default:
	}
}

// Over HTTP/2 a POST reset or dropped inside a fragment, with or without a
// Content-Length, is refused fragment-malformed and is not a loss (row 1, user,
// 2026-11-12, #1960). Go's h2 server body reports a RST_STREAM as an
// http2StreamError and a dropped connection as "client disconnected", neither
// io.ErrUnexpectedEOF nor ECONNRESET. An h2 encoder that dies mid-POST gets no
// immediate SourceLost; the user accepted that.
func TestOverHTTP2APostResetOrDroppedInsideAFragmentIsRefused(t *testing.T) {
	for _, tc := range []struct {
		name     string
		declared bool
		end      func(*httptest.Server, context.CancelFunc, net.Conn, *io.PipeWriter)
	}{
		{"content-length declared, the stream reset", true, cutByReset},
		{"no content-length, the stream reset", false, cutByReset},
		{"content-length declared, the connection dropped", true, cutByDrop},
		{"no content-length, the connection dropped", false, cutByDrop},
	} {
		t.Run(tc.name, func(t *testing.T) {
			door, refusals, clock := testDoor(t, CMAFIngestAuth{Mode: CMAFIngestAuthNone}, Limits{}, 0)
			_, session := testBranch(t, door, clock, "/live/ch1", "v1080")
			refusedAndNotLost(t, refusals, session, cutMidFragment(t, door, true, tc.declared, tc.end))
		})
	}
}

// Over HTTP/2 an END_STREAM short of the declared Content-Length is a loss and
// not a refusal, the HTTP/2 form of HTTP/1's body cut short of it (user,
// 2026-11-12, #1790: "short body = loss"). Go's h2 server ends that body with an
// error that has no type of its own, which doorBody matches by its words; this
// row goes red if Go rewords it.
func TestOverHTTP2ABodyShortOfItsContentLengthIsALoss(t *testing.T) {
	door, refusals, clock := testDoor(t, CMAFIngestAuth{Mode: CMAFIngestAuthNone}, Limits{}, 0)
	_, session := testBranch(t, door, clock, "/live/ch1", "v1080")
	err := cutMidFragment(t, door, true, true, cutShort)
	t.Logf("the body's last read error: %T: %v", err, err)
	if err == nil || !strings.Contains(err.Error(), h2ShortOf) || !strings.Contains(err.Error(), h2ShortWrote) {
		t.Errorf("the body's last read error is %v, want one worded %q…%q: Go reworded it, so doorBody no "+
			"longer tells a short body from a reset", err, h2ShortOf, h2ShortWrote)
	}
	if got := refusals.count(TransportCMAFIngest, RefusedFragmentMalformed); got != 0 {
		t.Errorf("%s = %d, want 0: an h2 body short of its Content-Length is a loss, not a malformed fragment",
			RefusedFragmentMalformed, got)
	}
	select {
	case <-session.lost:
	default:
		t.Error("the door returned and told the branch nothing, so it would report no SourceLost")
	}
}

// Over HTTP/2 a POST whose DATA runs past the Content-Length it declared is the
// peer's malformed request (RFC 9113 §8.1.1), not an input that went away: Go's
// h2 server stops the body with an error of its own and resets the stream
// PROTOCOL_ERROR, and the door refuses it fragment-malformed (decision on #1790:
// only a body short of its Content-Length is a loss).
// Go's client will not send past a declared length, so this row speaks raw
// frames: HEADERS with a content-length, then DATA carrying most of a fragment,
// then DATA with END_STREAM that crosses the declared length.
func TestOverHTTP2ABodyLongerThanItsContentLengthIsRefused(t *testing.T) {
	door, refusals, clock := testDoor(t, CMAFIngestAuth{Mode: CMAFIngestAuthNone}, Limits{}, 0)
	_, session := testBranch(t, door, clock, "/live/ch1", "v1080")
	good := append(encodeInit(t, testAVCInit(t, 90000)), testFragment(t, 1, 0, testVideoSamples(2, 3600), 512)...)
	first := len(good) - 400

	reached := make(chan struct{})
	served := make(chan struct{})
	var body *watchedBody
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(served)
		body = &watchedBody{ReadCloser: r.Body, at: first, reached: reached}
		r.Body = body
		door.ServeHTTP(w, r)
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()

	conn, err := tls.Dial("tcp", server.Listener.Addr().String(),
		&tls.Config{InsecureSkipVerify: true, NextProtos: []string{"h2"}})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	if _, err := io.WriteString(conn, http2.ClientPreface); err != nil {
		t.Fatal(err)
	}
	framer := http2.NewFramer(conn, conn)
	var block bytes.Buffer
	encoder := hpack.NewEncoder(&block)
	for _, field := range [][2]string{{":method", "POST"}, {":scheme", "https"}, {":authority", "127.0.0.1"},
		{":path", "/live/ch1/v1080"}, {"content-length", strconv.Itoa(len(good) - 200)}} {
		if err := encoder.WriteField(hpack.HeaderField{Name: field[0], Value: field[1]}); err != nil {
			t.Fatal(err)
		}
	}
	if err := errors.Join(framer.WriteSettings(),
		framer.WriteHeaders(http2.HeadersFrameParam{StreamID: 1, BlockFragment: block.Bytes(), EndHeaders: true}),
		framer.WriteData(1, false, good[:first])); err != nil {
		t.Fatal(err)
	}
	select {
	case <-reached:
	case <-time.After(testsupport.WaitCap(t)):
		t.Fatal("the door never read the first DATA frame")
	}
	if err := framer.WriteData(1, true, good[first:]); err != nil {
		t.Fatal(err)
	}
	select {
	case <-served:
	case <-time.After(testsupport.WaitCap(t)):
		t.Fatal("the door's handler never returned")
	}
	body.mu.Lock()
	t.Logf("the body's last read error: %T: %v", body.err, body.err)
	body.mu.Unlock()

	if got := refusals.count(TransportCMAFIngest, RefusedFragmentMalformed); got != 1 {
		t.Errorf("%s = %d, want 1: a body longer than its declared Content-Length is the peer's malformed request: %v",
			RefusedFragmentMalformed, got, refusals.byWho)
	}
	select {
	case err := <-session.lost:
		t.Errorf("a loss was reported (%v): the peer sent too much, the source did not go away", err)
	default:
	}
}

// At node shutdown the node closes the door's connections under any POST still
// being read (Drain, then output.Listeners.CloseIngest). That POST is refused
// fragment-malformed and is not a loss, over HTTP/1, where the read sees
// net.ErrClosed, and over HTTP/2 (row 3, user, 2026-11-12, #1960: "Refuse,
// declare WARN"). The drain and restart live lanes declare the WARN.
func TestAPostTheNodeClosesAtShutdownIsRefused(t *testing.T) {
	for _, h2 := range []bool{false, true} {
		t.Run(map[bool]string{false: "HTTP/1", true: "HTTP/2"}[h2], func(t *testing.T) {
			door, refusals, clock := testDoor(t, CMAFIngestAuth{Mode: CMAFIngestAuthNone}, Limits{}, 0)
			_, session := testBranch(t, door, clock, "/live/ch1", "v1080")
			err := cutMidFragment(t, door, h2, true,
				func(server *httptest.Server, cancel context.CancelFunc, conn net.Conn, body *io.PipeWriter) {
					door.Drain()
					cutByTheNode(server, cancel, conn, body)
				})
			if !h2 && !errors.Is(err, net.ErrClosed) {
				t.Errorf("the body's last read error is %v, want net.ErrClosed: the row did not reach its shape", err)
			}
			refusedAndNotLost(t, refusals, session, err)
		})
	}
}

// Outside a drain the node closes a door's connections only on Serve's failure
// path. An HTTP/1 POST it closes there reads net.ErrClosed, and is refused
// fragment-malformed and not a loss (row 4, user, 2026-11-12, #1960), unlike
// the peer's own reset or mid-box EOF, which is a loss (#1491).
func TestOverHTTP1APostTheNodeClosesOutsideADrainIsRefused(t *testing.T) {
	door, refusals, clock := testDoor(t, CMAFIngestAuth{Mode: CMAFIngestAuthNone}, Limits{}, 0)
	_, session := testBranch(t, door, clock, "/live/ch1", "v1080")
	err := cutMidFragment(t, door, false, true, cutByTheNode)
	if !errors.Is(err, net.ErrClosed) {
		t.Errorf("the body's last read error is %v, want net.ErrClosed: the row did not reach its shape", err)
	}
	refusedAndNotLost(t, refusals, session, err)
}

// A peer's cut inside a fragment in the window between Drain and CloseIngest is
// refused fragment-malformed and is not a loss, over HTTP/1 and HTTP/2 alike
// (row 5, user, 2026-11-12, #1960: "Refuse both, declare WARN"). Over HTTP/1 the
// same cut outside a drain is a loss (#1491).
func TestAPeersCutWhileTheNodeDrainsIsRefused(t *testing.T) {
	for _, tc := range []struct {
		name     string
		h2       bool
		declared bool
		end      func(*httptest.Server, context.CancelFunc, net.Conn, *io.PipeWriter)
	}{
		{"HTTP/1, content-length declared, the connection dropped", false, true, cutByDrop},
		{"HTTP/1, chunked, the connection dropped", false, false, cutByDrop},
		{"HTTP/2, content-length declared, the stream reset", true, true, cutByReset},
		{"HTTP/2, no content-length, the connection dropped", true, false, cutByDrop},
		{"HTTP/2, the stream ended short of its content-length", true, true, cutShort},
	} {
		t.Run(tc.name, func(t *testing.T) {
			door, refusals, clock := testDoor(t, CMAFIngestAuth{Mode: CMAFIngestAuthNone}, Limits{}, 0)
			_, session := testBranch(t, door, clock, "/live/ch1", "v1080")
			err := cutMidFragment(t, door, tc.h2, tc.declared,
				func(server *httptest.Server, cancel context.CancelFunc, conn net.Conn, body *io.PipeWriter) {
					door.Drain()
					tc.end(server, cancel, conn, body)
				})
			if errors.Is(err, net.ErrClosed) {
				t.Errorf("the body's last read error is %v: the node closed it, not the peer", err)
			}
			refusedAndNotLost(t, refusals, session, err)
		})
	}
}
