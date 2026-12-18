package ingest

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/testsupport"
)

// TestAFailedSegmentIsRetriedUntilItsDeadlineAndIsNeverARefusal is #1334: the
// loss rule's retry (decision 4 of #1242: a failed request is repeated every
// T/2 while a retry can still finish before its position's deadline) and its
// classification (a failed request is a fetch failure, never a refusal, so
// open_origin_ingest_refusals_total stays flat). The origin answers 404 twice,
// then serves. T is 200 ms, so a retry waits 100 ms and the third request is
// sent about 200 ms in; the deadline is the test's wait cap (#1876), so no
// timing is tuned: only a loop that gives up early can miss the third.
func TestAFailedSegmentIsRetriedUntilItsDeadlineAndIsNeverARefusal(t *testing.T) {
	const target = 200 * time.Millisecond
	var mu sync.Mutex
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests++
		n := requests
		mu.Unlock()
		if n <= 2 {
			http.NotFound(w, r)
			return
		}
		_, _ = io.WriteString(w, "segment")
	}))
	defer server.Close()
	var logged bytes.Buffer
	reporter := &recordingReporter{}
	refusals := &recordingRefusals{}
	s := testPullSession(t, server.URL, &logged, reporter)
	s.branch.options.Refusals = refusals
	f := &follower{s: s, track: "v", target: target}

	at, _ := url.Parse(server.URL + "/seg.m4s")
	body, ok := f.fetch(t.Context(), at, time.Now().Add(testsupport.WaitCap(t)), false)
	if !ok || string(body) != "segment" {
		t.Errorf("a segment served on its third request inside its deadline: %q, %t", body, ok)
	}
	mu.Lock()
	defer mu.Unlock()
	if requests != 3 {
		t.Errorf("%d requests, want 3: two failed, one served", requests)
	}
	reporter.mu.Lock()
	defer reporter.mu.Unlock()
	if want := map[string]int{"origin segment http-4xx": 2}; fmt.Sprint(reporter.fetchFailures) != fmt.Sprint(want) {
		t.Errorf("fetch failures %v, want %v", reporter.fetchFailures, want)
	}
	refusals.mu.Lock()
	defer refusals.mu.Unlock()
	if len(refusals.byWho) != 0 {
		t.Errorf("a failed request was counted as a refusal: %v", refusals.byWho)
	}
}
