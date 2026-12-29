package ingest

import (
	"bytes"
	"encoding/binary"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/mp4ff/mp4"

	"github.com/Eyevinn/open-origin/internal/demux"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// The CMAF-Ingest door's canary conformance table (dev-734, OPS-5): a refusal
// names the request path by its declared parts only and never quotes its query,
// since a path can carry a token or a key. The canary and the every-reason check
// are canary_test.go's.

// cmafCanaryRig is one CMAF-Ingest door whose every line is kept, and what the
// requests a row made got back.
type cmafCanaryRig struct {
	door     *CMAFIngestDoor
	refusals *recordingRefusals
	clock    *timing.ScriptedClock
	lines    *ertmpLogCapture
	sessions []*cmafSession
	answers  []string
}

// bind attaches one input with the track "video" at path, the way a branch
// does, logging into the rig's capture.
func (r *cmafCanaryRig) bind(t *testing.T, path, transport string, inherited bool) *cmafSession {
	t.Helper()
	options := CompositeOptions{Channel: "ch1", Clock: r.clock, Heartbeat: time.Hour}
	if inherited {
		options.SegmentDuration = 2 * time.Second
		options.Timescale, options.DeadlineBackstop = timing.VideoTimescale, testBackstop
	}
	b := newBranch(options, InputSpec{
		Name:    "encoder-a",
		Address: Address{Transport: transport, Path: path},
		Tracks:  []demux.TrackBinding{{ID: "video", Kind: demux.KindVideo}},
	}, slog.New(r.lines.handler()), dialCMAFIngest)
	session, err := r.door.attach(t.Context(), b, normaliseIngestPath(path))
	if err != nil {
		t.Fatalf("attaching a branch at %s: %v", path, err)
	}
	t.Cleanup(func() { _ = session.Close() })
	r.sessions = append(r.sessions, session)
	return session
}

// send makes one request and keeps what came back. A deadline recorder is the
// one a door's idle bound can arm (cmafdoor_test.go's deadlineRecorder).
func (r *cmafCanaryRig) send(t *testing.T, method, target string, body io.Reader, header func(*http.Request),
	deadlines bool) int {
	t.Helper()
	request := httptest.NewRequest(method, target, body)
	request.RemoteAddr = "10.1.2.3:44444"
	if body == nil {
		request.ContentLength = 0
	}
	if header != nil {
		header(request)
	}
	recorder := httptest.NewRecorder()
	var w http.ResponseWriter = recorder
	if deadlines {
		w = &deadlineRecorder{ResponseRecorder: recorder}
	}
	r.door.ServeHTTP(w, request)
	var answer strings.Builder
	_ = recorder.Header().Write(&answer)
	answer.Write(recorder.Body.Bytes())
	r.answers = append(r.answers, answer.String())
	return recorder.Code
}

func (r *cmafCanaryRig) post(t *testing.T, target string, body []byte) int {
	t.Helper()
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	return r.send(t, http.MethodPost, target, reader, nil, false)
}

// TestNoCMAFIngestRefusalWritesAPathItDoesNotDeclare is the CMAF-Ingest door's
// canary conformance table (dev-734, OPS-5).
//
// The request path is the field a peer controls, and an encoder carries a
// credential in it: a token as a path segment or a query, a publishing point
// spelt with a key in it. So a refusal names the path by its declared parts
// only — the publishing point and the track when each is declared,
// "<prefix>/(not a declared track)" under a declared prefix and "(not a
// declared path)" otherwise — for every reason, and the query never. The
// method, the credential and the object name after the track are the other
// fields a peer chooses, and each row carries the canary in every one it can
// reach the refusal with.
func TestNoCMAFIngestRefusalWritesAPathItDoesNotDeclare(t *testing.T) {
	const credential = "the-doors-own-credential"
	object := "/live/ch1/video/" + ingestCanary + ".m4s?token=" + ingestCanary
	header := func(t *testing.T) []byte { return encodeInit(t, testAVCInit(t, 90000)) }
	fragment := func(t *testing.T, tfdt uint64, samples []mp4.Sample) []byte {
		return testFragment(t, 1, tfdt, samples, 64)
	}
	// headerThen binds the input, delivers its CMAF header and posts body.
	headerThen := func(inherited bool, body func(*testing.T, *cmafCanaryRig) []byte) func(*testing.T, *cmafCanaryRig) {
		return func(t *testing.T, r *cmafCanaryRig) {
			r.bind(t, "/live/ch1", TransportCMAFIngest, inherited)
			if got := r.post(t, object, header(t)); got != http.StatusOK {
				t.Fatalf("the CMAF header was answered %d", got)
			}
			r.post(t, object, body(t, r))
		}
	}
	bound := func(body func(*testing.T) []byte) func(*testing.T, *cmafCanaryRig) {
		return func(t *testing.T, r *cmafCanaryRig) {
			r.bind(t, "/live/ch1", TransportCMAFIngest, false)
			r.post(t, object, body(t))
		}
	}
	unbound := func(target string) func(*testing.T, *cmafCanaryRig) {
		return func(t *testing.T, r *cmafCanaryRig) {
			r.bind(t, "/live/ch1", TransportCMAFIngest, false)
			r.post(t, target, nil)
		}
	}
	wedged := func(t *testing.T, r *cmafCanaryRig) {
		r.bind(t, "/live/ch1", TransportCMAFIngest, false)
		body := append(header(t), fragment(t, 0, testVideoSamples(2, 3600))...)
		r.send(t, http.MethodPost, object, &wedgedWriter{from: bytes.NewReader(body[:len(body)-200])}, nil, true)
	}
	onTheWallClock := func(r *cmafCanaryRig) uint64 { return wallclockTfdt(r.clock.Now(), testGridTicks) }

	rows := []struct {
		name   string
		reason string
		shape  func(*CMAFIngestOptions)
		act    func(*testing.T, *cmafCanaryRig)
	}{
		{name: "a method that is not a POST", reason: RefusedMethod, act: func(t *testing.T, r *cmafCanaryRig) {
			r.bind(t, "/live/ch1", TransportCMAFIngest, false)
			r.send(t, ingestCanary, object, nil, nil, false)
		}},
		{name: "a wrong credential", reason: RefusedUnauthorized,
			shape: func(o *CMAFIngestOptions) {
				o.Auth = CMAFIngestAuth{Mode: CMAFIngestAuthBearer, Credential: []byte(credential)}
			},
			act: func(t *testing.T, r *cmafCanaryRig) {
				r.bind(t, "/live/ch1", TransportCMAFIngest, false)
				r.send(t, http.MethodPost, "/live/"+ingestCanary+"/video", nil, func(request *http.Request) {
					request.Header.Set("Authorization", "Bearer "+ingestCanary)
				}, false)
			}},
		{name: "over the attempt bound", reason: RefusedAttempts,
			shape: func(o *CMAFIngestOptions) { o.Limits = Limits{AttemptsPerMinute: 1} },
			act: func(t *testing.T, r *cmafCanaryRig) {
				r.bind(t, "/live/ch1", TransportCMAFIngest, false)
				r.post(t, "/live/ch1", nil)
				r.post(t, "/live/"+ingestCanary+"/video?token="+ingestCanary, nil)
			}},
		{name: "over the connection bound", reason: RefusedConnections,
			shape: func(o *CMAFIngestOptions) { o.Limits = Limits{Connections: 1} },
			act: func(t *testing.T, r *cmafCanaryRig) {
				r.bind(t, "/live/ch1", TransportCMAFIngest, false)
				// One request still arriving holds the door's only slot: its
				// first bytes are taken, so the handler is past admission.
				held, writer := io.Pipe()
				done := make(chan struct{})
				go func() {
					defer close(done)
					request := httptest.NewRequest(http.MethodPost, "/live/ch1/video", held)
					request.RemoteAddr = "10.1.2.3:44444"
					r.door.ServeHTTP(httptest.NewRecorder(), request)
				}()
				if _, err := writer.Write(header(t)[:64]); err != nil {
					t.Fatalf("writing into the held request: %v", err)
				}
				r.post(t, object, nil)
				_ = writer.Close()
				<-done
			}},
		{name: "over the byte bound", reason: RefusedBytes,
			shape: func(o *CMAFIngestOptions) { o.Limits = Limits{BytesPerSecond: 1} },
			act:   bound(header)},

		{name: "the publishing point's root", reason: RefusedPathEmpty, act: unbound("/?token=" + ingestCanary)},
		{name: "a path over the length bound", reason: RefusedPathTooLong,
			act: unbound("/live/ch1/" + strings.Repeat(ingestCanary, maxIngestPath/len(ingestCanary)+1))},
		{name: "a path over the segment bound", reason: RefusedPathTooLong,
			act: unbound("/live/ch1/video/" + ingestCanary + "/" + ingestCanary)},
		{name: "a traversal", reason: RefusedPathTraversal, act: unbound("/live/ch1/../" + ingestCanary)},
		{name: "an undeclared publishing point", reason: RefusedPathUnknownChannel,
			act: unbound("/live/" + ingestCanary + "/stream0/init.mp4")},
		{name: "a bare canary", reason: RefusedPathUnknownChannel, act: unbound("/" + ingestCanary)},
		{name: "an undeclared track", reason: RefusedPathUnknownTrack, act: unbound("/live/ch1/" + ingestCanary)},
		{name: "an undeclared Streams() track", reason: RefusedPathUnknownTrack,
			act: unbound("/live/ch1/Streams(" + ingestCanary + ")")},
		{name: "a body posted to the publishing point", reason: RefusedPathUnknownTrack,
			act: func(t *testing.T, r *cmafCanaryRig) {
				r.bind(t, "/live/ch1", TransportCMAFIngest, false)
				r.post(t, "/live/ch1?token="+ingestCanary, header(t))
			}},
		{name: "a publishing point of another transport", reason: RefusedPathTransport,
			act: func(t *testing.T, r *cmafCanaryRig) {
				r.bind(t, "/live/udp", TransportUDP, false)
				r.post(t, "/live/udp/video/"+ingestCanary, nil)
			}},
		{name: "an input that has not bound", reason: RefusedNotBound, act: func(t *testing.T, r *cmafCanaryRig) {
			r.door.mu.Lock()
			r.door.routes = append(r.door.routes, ingestRoute{
				Prefix: "/live/ch1", Transport: TransportCMAFIngest, Channel: "ch1", Input: "encoder-a",
				Tracks: map[string]api.TrackID{"video": "video"},
			})
			r.door.mu.Unlock()
			r.post(t, object, nil)
		}},
		{name: "a publishing point that is rebinding", reason: RefusedRebinding,
			act: func(t *testing.T, r *cmafCanaryRig) {
				_ = r.bind(t, "/live/ch1", TransportCMAFIngest, false).Close()
				r.post(t, object, header(t))
			}},
		{name: "a new source while the node drains", reason: RefusedDraining,
			act: func(t *testing.T, r *cmafCanaryRig) {
				r.bind(t, "/live/ch1", TransportCMAFIngest, false)
				r.door.Drain()
				r.post(t, object, header(t))
			}},

		{name: "the whole-request deadline", reason: RefusedRequestDeadline, act: wedged},
		{name: "the door's idle bound", reason: RefusedIdle,
			shape: func(o *CMAFIngestOptions) { o.SourceIdleTimeout = 8 * time.Second }, act: wedged},
		{name: "an mdat over the budget", reason: RefusedFragmentTooLarge, act: bound(func(*testing.T) []byte {
			return []byte{0x7f, 0xff, 0xff, 0xff, 'm', 'd', 'a', 't'}
		})},
		{name: "a moof over the box bound", reason: RefusedBoxTooLarge, act: bound(func(*testing.T) []byte {
			return []byte{0x00, 0x40, 0x00, 0x00, 'm', 'o', 'o', 'f'}
		})},
		{name: "an mdat with no moof", reason: RefusedFragmentMalformed, act: bound(func(*testing.T) []byte {
			return testBox("mdat", []byte(ingestCanary))
		})},
		{name: "a fragment before its header", reason: RefusedNoInit, act: bound(func(t *testing.T) []byte {
			return fragment(t, 0, testVideoSamples(1, 3600))
		})},
		{name: "an init the packager cannot describe", reason: RefusedInitUnpackageable,
			act: bound(func(t *testing.T) []byte {
				return encodeInit(t, testAACInitWithConfig(t, 48000, aacConfigWithNoChannelConfiguration))
			})},
		{name: "a codec this build does not package", reason: RefusedUnsupportedCodec,
			act: bound(func(t *testing.T) []byte {
				init := mp4.CreateEmptyInit()
				init.AddEmptyTrack(90000, "video", "und")
				return encodeInit(t, init)
			})},
		{name: "a changed timescale", reason: RefusedTimescaleChanged,
			act: headerThen(false, func(t *testing.T, _ *cmafCanaryRig) []byte {
				return encodeInit(t, testAVCInit(t, 12800))
			})},
		{name: "a timescale of zero", reason: RefusedTimescaleUnusable, act: bound(func(t *testing.T) []byte {
			init := testAVCInit(t, 90000)
			init.Moov.Trak.Mdia.Mdhd.Timescale = 0
			return encodeInit(t, init)
		})},
		{name: "an amplifying box", reason: RefusedBoxNotAllowed, act: bound(func(*testing.T) []byte {
			payload := []byte{0x01, 0x00, 0x00, 0x00, 'a', 'l', 's', 't'}
			payload = binary.BigEndian.AppendUint32(payload, 0)
			payload = binary.BigEndian.AppendUint32(payload, 1)
			payload = binary.BigEndian.AppendUint32(payload, 0xfffffff0)
			payload = append(payload, 0x00, 0x01, 0x00, 0x00)
			return testBox("sgpd", payload)
		})},
		{name: "too many samples", reason: RefusedTooManySamples,
			// At the default sourceIdleTimeout, so the bound is the door's 1500.
			shape: func(o *CMAFIngestOptions) { o.SourceIdleTimeout = 8 * time.Second },
			act: headerThen(false, func(t *testing.T, r *cmafCanaryRig) []byte {
				return testFragment(t, 1, 0, testVideoSamples(fragmentSamples(r.door.idle)+1, 3600), 1)
			})},
		{name: "a boundary off the grid", reason: RefusedOffGrid,
			act: headerThen(true, func(t *testing.T, r *cmafCanaryRig) []byte {
				return fragment(t, onTheWallClock(r)+3600, testVideoSamples(2, 3600))
			})},
		{name: "a zero-based tfdt on an inherited timeline", reason: RefusedTfdtNotWallclock,
			act: headerThen(true, func(t *testing.T, _ *cmafCanaryRig) []byte {
				return fragment(t, 0, testVideoSamples(2, 3600))
			})},
		{name: "a fragment opening on a non-sync sample", reason: RefusedNotSyncStart,
			act: headerThen(true, func(t *testing.T, r *cmafCanaryRig) []byte {
				samples := testVideoSamples(2, 3600)
				samples[0].Flags = nonSyncSample
				return fragment(t, onTheWallClock(r), samples)
			})},

		// Not a refusal: a POST that ends inside a box is a loss, and the loss
		// is what reaches the branch's SourceLost and /api/streams.
		{name: "a POST that ends inside a box", act: func(t *testing.T, r *cmafCanaryRig) {
			r.bind(t, "/live/ch1", TransportCMAFIngest, false)
			body := append(header(t), fragment(t, 0, testVideoSamples(2, 3600))...)
			r.post(t, object, body[:len(body)-200])
		}},
	}

	covered := map[string]bool{}
	for _, row := range rows {
		covered[row.reason] = true
		t.Run(row.name, func(t *testing.T) {
			lines := &ertmpLogCapture{}
			refusals := &recordingRefusals{}
			clock := timing.NewScriptedClock(time.Date(2026, 9, 15, 12, 0, 0, 0, time.UTC))
			options := CMAFIngestOptions{
				Auth:   CMAFIngestAuth{Mode: CMAFIngestAuthNone},
				Clock:  clock,
				Report: refusals,
				Logger: slog.New(lines.handler()),
			}
			if row.shape != nil {
				row.shape(&options)
			}
			door, err := NewCMAFIngestDoor(options)
			if err != nil {
				t.Fatalf("building the door: %v", err)
			}
			t.Cleanup(func() { _ = door.Close() })
			rig := &cmafCanaryRig{door: door, refusals: refusals, clock: clock, lines: lines}

			row.act(t, rig)

			if row.reason != "" && refusals.count(TransportCMAFIngest, row.reason) == 0 {
				refusals.mu.Lock()
				defer refusals.mu.Unlock()
				t.Fatalf("the row never reached a %q refusal; the door counted %v", row.reason, refusals.byWho)
			}
			assertNoCanary(t, "the cmaf-ingest door's log", lines.text())
			for _, answer := range rig.answers {
				assertNoCanary(t, "a response", answer)
			}
			for _, session := range rig.sessions {
				select {
				case lost := <-session.lost:
					assertNoCanary(t, "the loss a branch reports as its SourceLost", lost.Error())
				default:
				}
			}
		})
	}
	delete(covered, "")
	assertEveryReasonHasARow(t, "cmafingest.go", covered, "cmafread.go")
}

// A refusal names the path by its declared parts (dev-734): the publishing point
// and the declared track, a placeholder for an undeclared track under it, and a
// placeholder for anything else.
func TestACMAFIngestRefusalNamesThePathByItsDeclaredParts(t *testing.T) {
	lines := &ertmpLogCapture{}
	clock := timing.NewScriptedClock(time.Date(2026, 9, 15, 12, 0, 0, 0, time.UTC))
	door, err := NewCMAFIngestDoor(CMAFIngestOptions{
		Auth:   CMAFIngestAuth{Mode: CMAFIngestAuthNone},
		Clock:  clock,
		Logger: slog.New(lines.handler()),
	})
	if err != nil {
		t.Fatalf("building the door: %v", err)
	}
	t.Cleanup(func() { _ = door.Close() })
	rig := &cmafCanaryRig{door: door, clock: clock, lines: lines}
	rig.bind(t, "/live/ch1", TransportCMAFIngest, false)

	for _, each := range []struct{ target, want string }{
		{"/live/ch1/video.cmfv/" + ingestCanary + ".m4s?token=" + ingestCanary, "path=/live/ch1/video"},
		{"/live/ch1/" + ingestCanary, `path="/live/ch1/(not a declared track)"`},
		{"/live/" + ingestCanary + "/video", `path="(not a declared path)"`},
	} {
		rig.send(t, http.MethodGet, each.target, nil, nil, false)
		if !strings.Contains(lines.text(), each.want) {
			t.Errorf("a refusal of %s does not name it as %s; the log is:\n%s", each.target, each.want, lines.text())
		}
	}
	assertNoCanary(t, "the cmaf-ingest door's log", lines.text())
}
