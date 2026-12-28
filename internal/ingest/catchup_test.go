package ingest

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/ingest/inputclock"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// A resumed hls-pull channel catches up before it goes live (#2520, D-2520-2),
// from an origin over HTTP: what its follower fetches, and when the clock is
// told of it. The clocks' own rules are held by inputclock's catchup_test.go.

// catchUpOrigin lists media sequences from oldest to newest at d = 3.2 s and T
// = 4 s, segment n's PDT n·d from the Unix epoch and its tfdt the same instant,
// and counts each segment requested.
type catchUpOrigin struct {
	t              *testing.T
	oldest, newest int64
	mu             sync.Mutex
	requested      []int64
}

const catchUpD = 3200 * time.Millisecond

func (o *catchUpOrigin) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch path := r.URL.Path; path {
	case "/v/media.m3u8":
		var b strings.Builder
		fmt.Fprintf(&b, "#EXTM3U\n#EXT-X-VERSION:6\n#EXT-X-TARGETDURATION:4\n#EXT-X-MEDIA-SEQUENCE:%d\n"+
			"#EXT-X-MAP:URI=\"init.mp4\"\n", o.oldest)
		for n := o.oldest; n <= o.newest; n++ {
			fmt.Fprintf(&b, "#EXT-X-PROGRAM-DATE-TIME:%s\n#EXTINF:3.200,\n%d.m4s\n",
				time.Unix(0, 0).Add(time.Duration(n)*catchUpD).UTC().Format("2006-01-02T15:04:05.000Z"), n)
		}
		_, _ = w.Write([]byte(b.String()))
	case "/v/init.mp4":
		_, _ = w.Write(encodeInit(o.t, testAVCInit(o.t, uint32(deliveredTimescale))))
	default:
		var n int64
		if _, err := fmt.Sscanf(strings.TrimPrefix(path, "/v/"), "%d.m4s", &n); err != nil {
			http.NotFound(w, r)
			return
		}
		o.mu.Lock()
		o.requested = append(o.requested, n)
		o.mu.Unlock()
		tfdt := uint64(n) * uint64(catchUpD/time.Millisecond) * uint64(deliveredTimescale) / 1000
		_, _ = w.Write(testFragment(o.t, uint32(n), tfdt, testVideoSamples(80, uint32(deliveredTimescale/25)), 64))
	}
}

// TestAResumedPDTChannelFetchesALongDowntimeTheOriginStillListsAndCountsNothingLate
// is the long-downtime PDT row (review E, step 3): d = 3.2 s, T = 4 s, so the
// cap is 12 s, and the node was down 8·d = 25.6 s, more than 2·d + the cap,
// inside the 20 segments the origin lists. The volume holds through newest − 8.
// The first load joins at newest − 7 and fetches every segment from there to
// the newest, one load back to back, and not one unit is counted late, so every
// position the volume lacks is offered from the very segments an uninterrupted
// run fetched. The catch-up is over once the branch has passed that load on.
func TestAResumedPDTChannelFetchesALongDowntimeTheOriginStillListsAndCountsNothingLate(t *testing.T) {
	const newest = 600_000_000
	origin := &catchUpOrigin{t: t, oldest: newest - 19, newest: newest}
	server := httptest.NewServer(origin)
	defer server.Close()
	reporter := &recordingReporter{}
	s := testPullSession(t, server.URL, &bytes.Buffer{}, reporter)
	s.grid = int64(catchUpD/time.Millisecond) * deliveredTimescale / 1000
	s.branch.options.SegmentDuration, s.branch.options.Timescale = catchUpD, timing.VideoTimescale
	clock := timing.NewScriptedClock(time.Unix(0, 0).Add((newest+1)*catchUpD + 500*time.Millisecond))
	s.branch.options.Clock, s.opened = clock, clock.Now()
	frontier := inputclock.NewFrontier(60*time.Second, catchUpD)
	frontier.Resume(newest-7, nil, 0, nil)
	s.branch.options.Frontier = frontier
	playlist, _ := url.Parse(server.URL + "/v/media.m3u8")
	f := &follower{s: s, track: "v", playlist: playlist}
	f.step(t.Context())

	var want []int64
	for n := int64(newest - 7); n <= newest; n++ {
		want = append(want, n)
	}
	if fmt.Sprint(origin.requested) != fmt.Sprint(want) {
		t.Errorf("the resumed track fetched %v, want every segment the volume lacks, %v", origin.requested, want)
	}
	if late := reporter.dropped(HLSPullEdge); late != 0 {
		t.Errorf("%d units were counted late on %s, want none: a catch-up's segment falls due as it is "+
			"fetched", late, HLSPullEdge)
	}
	if offered := len(s.units); offered != 80*len(want) {
		t.Errorf("%d units were offered, want the %d of %d segments", offered, 80*len(want), len(want))
	}
	passOn(t, s)
	if lag := frontier.Lag(clock.Now()); lag > 12*time.Second {
		t.Errorf("the load that fetched the listed edge passed on, the lag is %v: the catch-up did not end", lag)
	}
}

// passOn has the branch take what the session holds and pass it on, as
// branch.produce does: the call after a batch is what says it was passed on.
func passOn(t *testing.T, s *hlsSession) {
	t.Helper()
	var units []api.MediaUnit
	stopped, stop := context.WithCancel(t.Context())
	stop()
	for _, ctx := range []context.Context{t.Context(), stopped} {
		if err := s.Produce(ctx, &units); err != nil {
			t.Fatalf("Produce: %v", err)
		}
	}
	if len(units) == 0 || len(s.units) != 0 {
		t.Fatalf("the branch took %d units and left %d", len(units), len(s.units))
	}
}

// TestACatchUpHoldsTheClockUntilItsMediaIsPassedOn is the catch-up's end when
// the origin serves the downtime faster than the channel takes it. One load
// fetches every segment the volume lacks, and all of it waits in the session's
// buffer: the clock stands where it stood before the first was fetched, moves a
// d per segment the branch passes on, and the catch-up ends with the last. Told
// of each segment at its fetch, the clock went to the wall with the whole
// downtime still to be packaged, and the next tick of the deadline backstop
// ruled its positions missing. On both anchors, whose clocks differ.
func TestACatchUpHoldsTheClockUntilItsMediaIsPassedOn(t *testing.T) {
	const newest = 600_000_000
	for _, pdt := range []bool{true, false} {
		origin := &catchUpOrigin{t: t, oldest: newest - 19, newest: newest}
		server := httptest.NewServer(origin)
		s := testPullSession(t, server.URL, &bytes.Buffer{}, &recordingReporter{})
		s.branch.options.SegmentDuration, s.branch.options.Timescale = catchUpD, timing.VideoTimescale
		clock := timing.NewScriptedClock(time.Unix(0, 0).Add((newest + 1) * catchUpD))
		s.branch.options.Clock, s.opened = clock, clock.Now()
		frontier, arrivals := inputclock.NewFrontier(60*time.Second, catchUpD), inputclock.NewArrivals(60*time.Second, catchUpD)
		var told bytes.Buffer // the catch-up's one line is its end (TestACatchUpsEndIsLoggedWithItsReason)
		log := slog.New(slog.NewTextHandler(&told, nil))
		over := func() bool { return strings.Contains(told.String(), "catch-up ended") }
		behind := func() time.Duration { return clock.Now().Sub(arrivals.At(clock.Now())) }
		if pdt {
			s.grid = int64(catchUpD/time.Millisecond) * deliveredTimescale / 1000
			frontier.Resume(newest-7, nil, 0, log)
			s.branch.options.Frontier = frontier
			behind = func() time.Duration { return frontier.Lag(clock.Now()) }
		} else {
			arrivals.Resume(newest-7, nil, 0, log)
			s.branch.options.Arrivals = arrivals
		}
		playlist, _ := url.Parse(server.URL + "/v/media.m3u8")
		f := &follower{s: s, track: "v", playlist: playlist}
		f.step(t.Context())
		server.Close()

		fetched := len(origin.requested)
		if fetched < 8 || origin.requested[fetched-1] != newest || len(s.units) != 80*fetched {
			t.Fatalf("PDT %v: one load fetched %v and left %d units waiting, want the downtime to the newest",
				pdt, origin.requested, len(s.units))
		}
		for passed := 0; ; passed++ {
			if got, want := behind(), time.Duration(fetched-passed)*catchUpD; got != want || over() != (passed == fetched) {
				t.Errorf("PDT %v: %d of %d fetched segments passed on, the clock stands %v behind (over %v), "+
					"want %v", pdt, passed, fetched, got, over(), want)
			}
			if passed == fetched {
				break
			}
			var units []api.MediaUnit
			for range 80 {
				units = append(units, <-s.units)
			}
			s.handed(units)
			if got, want := behind(), time.Duration(fetched-passed)*catchUpD; got != want {
				t.Errorf("PDT %v: the branch still holds segment %d and the clock stands %v behind, want %v",
					pdt, passed, got, want)
			}
			s.passedOn()
		}
	}
}

// TestAResumedArrivalTimeFollowersDeadlineMovesWithTheHeldClock is the follower's
// half of the arrival-time hold (D-2520-10 (3)): two tracks resumed 30 positions
// (60 s) behind the listed edge hold the clock by those 60 s, and a segment falls
// due that much later until both have fetched that edge.
func TestAResumedArrivalTimeFollowersDeadlineMovesWithTheHeldClock(t *testing.T) {
	arrivals := inputclock.NewArrivals(edgeWindow, edgeD)
	arrivals.Resume(edgeEpoch.Unix()/int64(edgeD/time.Second)+90, nil, 0, nil) // a seed counts from the Unix epoch
	loaded := edgeAt(120)
	extinfs := slices.Repeat([]time.Duration{edgeD}, 70) // positions 50 through 119
	for _, track := range []api.TrackID{"v", "a"} {
		if _, ok := arrivals.CatchUp(track, extinfs, loaded); !ok {
			t.Fatalf("track %s does not catch up", track)
		}
	}
	f := &follower{s: &hlsSession{branch: &branch{options: CompositeOptions{Arrivals: arrivals}}}}
	if got, want := f.deadline(time.Time{}, edgeD, loaded), loaded.Add(2*edgeD+60*time.Second); !got.Equal(want) {
		t.Errorf("catching up, a segment's deadline is %v, want first listed + 2·EXTINF + the 60 s held, %v",
			got, want)
	}
	for _, track := range []api.TrackID{"v", "a"} {
		arrivals.Fetched(track, 0, loaded, loaded)
	}
	if got, want := f.deadline(time.Time{}, edgeD, loaded), loaded.Add(2*edgeD); !got.Equal(want) {
		t.Errorf("the catch-up over, a segment's deadline is %v, want first listed + 2·EXTINF, %v", got, want)
	}
}
