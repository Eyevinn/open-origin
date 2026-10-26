package ingest

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/Eyevinn/fluxpackr/internal/timing"
)

// TestAFollowersListedEdgeIsTheNewestPDTPlusItsEXTINF is the audit's gap 1 on
// #1369 (probe P8): one load of a playlist whose newest segment starts at P and
// lasts 1 s records the track's edge as P + 1 s (ADR-0015, "Each load records
// the track's newest listed edge"), so the channel's lag read at the load is the
// load's instant less P + 1 s. The edge at P alone would run the channel one
// segment further behind, inside the cap, where no other test sees it.
func TestAFollowersListedEdgeIsTheNewestPDTPlusItsEXTINF(t *testing.T) {
	pdt := time.Now().Add(-3 * time.Second).Truncate(time.Millisecond)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprintf(w, "#EXTM3U\n#EXT-X-VERSION:6\n#EXT-X-TARGETDURATION:2\n#EXT-X-MEDIA-SEQUENCE:7\n"+
			"#EXT-X-MAP:URI=\"init.mp4\"\n#EXT-X-PROGRAM-DATE-TIME:%s\n#EXTINF:1.000,\n7.m4s\n",
			pdt.UTC().Format("2006-01-02T15:04:05.000Z"))
	}))
	defer server.Close()
	s := testPullSession(t, server.URL, &bytes.Buffer{}, &recordingReporter{})
	s.grid = deliveredTimescale
	frontier := NewFrontier(60*time.Second, time.Second)
	s.branch.options.Frontier = frontier
	playlist, _ := url.Parse(server.URL + "/media.m3u8")
	// joined past the listed segment, so the load fetches nothing.
	f := &follower{s: s, track: "v", playlist: playlist, joined: true, next: 8}
	before := time.Now()
	f.step(t.Context())
	after := time.Now()
	edge := pdt.Add(time.Second)
	// The lag is the load's instant less the edge, wherever it is read. Lag
	// mixes a monotonic difference into a wall-clock one, which can differ by
	// a microsecond: a millisecond's slack, against the second P8 moves it.
	const slack = time.Millisecond
	low, high := before.Sub(edge)-slack, after.Sub(edge)+slack
	if lag := frontier.Lag(time.Now()); lag < low || lag > high {
		t.Errorf("the lag after one load is %v, want the load's instant less PDT + EXTINF, in [%v, %v]",
			lag, low, high)
	}
}

// TestOnThePDTAnchorAnOriginBehindTheNodesClockByLessThanTheCapIsDelivered is
// the follower's half of #1342 end to end: an origin whose PDT runs 2 s behind
// the node's clock, a 1 s d, lists each segment 2 s after its PDT says it ended,
// which on the wall clock is the whole 2·d grace and every segment late. Judged
// on the origin's edge (a Frontier, cap min(3·T, window − 2·d) = 3 s), the
// grace counts from that edge and the segments are offered. With no Frontier,
// the same origin offers nothing (the control, which is
// TestOnThePDTAnchorASegmentListedPastItsDeadlineIsCountedLateOnTheEdge's
// case at a smaller skew).
func TestOnThePDTAnchorAnOriginBehindTheNodesClockByLessThanTheCapIsDelivered(t *testing.T) {
	for _, row := range []struct {
		name     string
		frontier *Frontier
		offered  bool
	}{
		{"on the origin's edge", NewFrontier(60*time.Second, time.Second), true},
		{"on the wall clock (no Frontier, the base)", nil, false},
	} {
		t.Run(row.name, func(t *testing.T) {
			origin := newPullOrigin(t)
			origin.skew = 2
			server := httptest.NewServer(origin)
			defer server.Close()
			reporter := &recordingReporter{}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			units, _, err := Composite(CompositeOptions{Channel: "pulled", Clock: timing.SystemClock{},
				Heartbeat: time.Hour, Report: reporter, Inputs: []InputSpec{pulledInput(server.URL)},
				SegmentDuration: time.Second, Timescale: timing.VideoTimescale, Frontier: row.frontier})(ctx)
			if err != nil {
				t.Fatal(err)
			}
			offered := false
			select {
			case <-units:
				offered = true
			case <-time.After(3500 * time.Millisecond):
			}
			cancel()
			if offered != row.offered {
				t.Errorf("a segment of an origin 2 s behind was offered: %v, want %v (hls-pull edge %d)", offered,
					row.offered, reporter.dropped(HLSPullEdge))
			}
		})
	}
}
