package ingest

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/timing"
)

// TestTheNextReloadAimsAtTheNextSegmentsEndAndIsClampedToT is ADR-0015's reload
// pacing (#1336, the coverage audit's gaps 5 and 15), one load at a time on a
// scripted clock, so each wait is exact: a load that fetched a new segment
// waits until the next segment's expected end, the newest listed PDT plus two
// EXTINF, clamped to [0, T]; a load that fetched nothing waits T/2. Before T is
// known a request is bounded by the 8 s of sourceIdleTimeout's schema default.
func TestTheNextReloadAimsAtTheNextSegmentsEndAndIsClampedToT(t *testing.T) {
	const target = 4 * time.Second
	for _, each := range []struct {
		name   string
		pdt    time.Duration // the newest segment's PDT from the clock's now
		next   uint64        // the next sequence the track fetches; 7 is listed
		wanted time.Duration
	}{
		{"a new segment, aimed at the next one's end", -1500 * time.Millisecond, 7, 500 * time.Millisecond},
		{"a new segment whose next end has passed", -3 * time.Second, 7, 0},
		{"a new segment on an origin clock running ahead", 10 * time.Second, 7, target},
		{"an unchanged load", -1500 * time.Millisecond, 8, target / 2},
	} {
		t.Run(each.name, func(t *testing.T) {
			clock := timing.NewScriptedClock(time.Now().Truncate(time.Millisecond)) // the PDT is printed to it
			origin := newPullOrigin(t)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/media.m3u8":
					_, _ = fmt.Fprintf(w, "#EXTM3U\n#EXT-X-VERSION:6\n#EXT-X-TARGETDURATION:%d\n"+
						"#EXT-X-MEDIA-SEQUENCE:7\n#EXT-X-MAP:URI=\"init.mp4\"\n"+
						"#EXT-X-PROGRAM-DATE-TIME:%s\n#EXTINF:1.000,\n7.m4s\n", int(target/time.Second),
						clock.Now().Add(each.pdt).UTC().Format("2006-01-02T15:04:05.000Z"))
				case "/init.mp4":
					_, _ = w.Write(origin.init)
				case "/7.m4s":
					_, _ = w.Write(origin.segment(7))
				default:
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			s := testPullSession(t, server.URL, &bytes.Buffer{}, &recordingReporter{})
			s.branch.options.Clock = clock
			s.tracks["v"].lastItem = clock.Now()
			playlist, _ := url.Parse(server.URL + "/media.m3u8")
			f := &follower{s: s, track: "v", playlist: playlist, joined: true, next: each.next}
			if got := f.step(t.Context()); got != each.wanted {
				t.Errorf("the next load is due %v after this one began, want %v", got, each.wanted)
			}
		})
	}

	unread := &follower{s: &hlsSession{branch: &branch{}}}
	if headers, whole := unread.bounds(); headers != 8*time.Second || whole != 8*time.Second {
		t.Errorf("before T is known a request is bounded %v for its headers and %v whole, want 8s each",
			headers, whole)
	}
}
