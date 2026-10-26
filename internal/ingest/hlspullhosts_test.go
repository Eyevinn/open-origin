package ingest

import (
	"context"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Eyevinn/fluxpackr/internal/timing"
)

// TestASegmentListedOnAForeignHostIsRefusedAndNeverRequested is #1333: the host
// rule holds a URI a media playlist names directly, not only a redirect hop. A
// playlist whose segments sit on another host name (a second server, reached as
// "localhost" where the origin is "127.0.0.1") is refused host-not-allowed,
// counted under the door's reason, and not one request reaches that server.
func TestASegmentListedOnAForeignHostIsRefusedAndNeverRequested(t *testing.T) {
	var reached atomic.Int64
	foreign := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reached.Add(1)
		http.NotFound(w, r)
	}))
	defer foreign.Close()
	elsewhere := strings.Replace(foreign.URL, "127.0.0.1", "localhost", 1)

	origin := newPullOrigin(t)
	segments := regexp.MustCompile(`(?m)^(\d+\.m4s)$`)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/media.m3u8") {
			_, _ = w.Write([]byte(segments.ReplaceAllString(origin.media(), elsewhere+"/$1")))
			return
		}
		origin.ServeHTTP(w, r)
	}))
	defer server.Close()

	refusals := &recordingRefusals{}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	units, events, err := Composite(CompositeOptions{
		Channel: "pulled", Clock: timing.SystemClock{}, Heartbeat: time.Hour, Report: &recordingReporter{},
		Refusals: refusals, Inputs: []InputSpec{pulledInput(server.URL)},
	})(ctx)
	if err != nil {
		t.Fatal(err)
	}

	deadline := time.After(20 * time.Second)
	for refusals.count(TransportHLSPull, RefusedHostNotAllowed) == 0 && reached.Load() == 0 {
		select {
		case <-units:
		case <-events:
		case <-time.After(10 * time.Millisecond):
		case <-deadline:
			t.Fatalf("neither a %s refusal nor a request to the foreign host within the deadline",
				RefusedHostNotAllowed)
		}
	}
	if refusals.count(TransportHLSPull, RefusedHostNotAllowed) == 0 {
		t.Errorf("no %s refusal for a segment on a foreign host", RefusedHostNotAllowed)
	}
	if n := reached.Load(); n != 0 {
		t.Errorf("%d requests reached the host the rule does not admit, want 0", n)
	}
}
