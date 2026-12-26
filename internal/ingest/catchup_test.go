package ingest

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// A resumed channel catches up before it goes live (#2520, D-2520-2): where the
// catch-up starts, the clock held back while it runs, and its end. The
// arithmetic rows use frontier_test.go's grid: d = 2 s, T = 2 s, window 60 s,
// so the cap is 6 s and a listing stops counting 12 s after its edge.

// edgeOrigin is edgeAt(0)'s position from the Unix epoch, where Resume counts
// from: a seed is PDT/d.
var edgeOrigin = edgeEpoch.Unix() / int64(edgeD/time.Second)

// TestACatchUpStartsAtTheLatestOfItsThreeBounds is the start rule, one row per
// bound, each with the closed missing span it leaves: the positions the volume
// lacks below where the catch-up starts. The origin's edge is position 120.
func TestACatchUpStartsAtTheLatestOfItsThreeBounds(t *testing.T) {
	for _, row := range []struct {
		name   string
		oldest int64         // the origin's oldest listed position
		window time.Duration // the channel's window
		start  int64         // where the catch-up starts
	}{
		{"the volume's newest + 1 binds: no span", 90, edgeWindow, 100},
		{"2·d after the origin's oldest binds (D-2520-5): span [100, 101)", 99, edgeWindow, 101},
		{"the window before the origin's edge binds (D-2520-6): span [100, 110)", 50, 20 * time.Second, 110},
		{"no window: the margin alone, no span", 50, 0, 100},
	} {
		got := catchUpStart(edgeOrigin+100, edgeD, row.window, edgeAt(row.oldest), edgeAt(120))
		if !got.Equal(edgeAt(row.start)) {
			t.Errorf("%s: the volume holds through 99 and the catch-up starts at %v, want position %d (%v), "+
				"leaving [100, %d) closed", row.name, got, row.start, edgeAt(row.start), row.start)
		}
	}
}

// TestAResumedChannelsClockFollowsWhatItFetchedUntilEveryTrackCaughtUp is the
// PDT hold (D-2520-2, D-2520-7). Two tracks resume 20 positions (40 s) behind an
// origin that lists them: the clock is the lowest track's fetched end, not the
// listings, so it stands the whole 40 s behind with no cap at 6 s, and a
// listing 13 s old still counts. One track catching up holds it. Once both have
// fetched their listed edge the catch-up is over, never starts again, and the
// cap and the drop apply as before.
func TestAResumedChannelsClockFollowsWhatItFetchedUntilEveryTrackCaughtUp(t *testing.T) {
	now := edgeAt(40)
	f := NewFrontier(edgeWindow, edgeD)
	f.Resume(edgeOrigin+20, nil, 0, nil)
	view := f.View()
	for _, track := range []api.TrackID{"v", "a"} {
		f.Listed(track, now, edgeTarget, now)
		if start, ok := f.CatchUp(track, edgeAt(10), now, now); !ok || !start.Equal(edgeAt(20)) {
			t.Fatalf("track %s catches up from %v (%v), want position 20", track, start, ok)
		}
	}
	if got := view.At(now); !got.Equal(edgeAt(20)) {
		t.Errorf("catching up 40 s behind, the sink reads %v, want the fetched edge %v (no 6 s cap)", got, edgeAt(20))
	}
	if lag := f.Lag(now); lag != 40*time.Second {
		t.Errorf("catching up, the follower's lag is %v, want the 40 s to the fetched edge", lag)
	}
	if got := view.AtFor("v", now); !got.Equal(edgeAt(20)) {
		t.Errorf("catching up, a track's stamp is %v, want the fetched edge %v (no floor)", got, edgeAt(20))
	}
	later := now.Add(13 * time.Second)
	if got, want := view.At(later), edgeAt(20).Add(13*time.Second); !got.Equal(want) {
		t.Errorf("catching up, a listing 13 s old reads %v, want %v: the drop yields", got, want)
	}

	f.Fetched("v", now, now)
	if got := view.At(now); !got.Equal(edgeAt(20)) {
		t.Errorf("with a still catching up, the sink reads %v, want a's fetched edge %v", got, edgeAt(20))
	}
	f.Fetched("a", edgeAt(30), now)
	if lag := f.Lag(now); lag != 20*time.Second {
		t.Errorf("a fetched to position 30: the lag is %v, want 20 s", lag)
	}
	f.Fetched("a", now, now)
	if lag := f.Lag(now); lag != 0 {
		t.Errorf("both tracks fetched their listed edge: the lag is %v, want 0", lag)
	}
	if lag := f.Lag(later); lag != 0 {
		t.Errorf("the catch-up over, a listing 13 s old reads %v behind, want the wall clock: the drop is back", lag)
	}
	if _, ok := f.CatchUp("v", edgeAt(10), now, now); ok {
		t.Error("a catch-up started again once it was over")
	}
}

// TestACatchUpAnOriginOutrunsEndsOnceItsFetchIsTheWindowBehindItsListing is
// D-2520-8: the origin lists one d per d and the fetch reaches half a d per d,
// so the fetched end falls behind the listed edge by 40 s and 2 s more per 2·d.
// At exactly the window behind (60 s) the clock is still held; past it the
// catch-up is over, never starts again, and the cap applies, so the positions
// below it are ruled on the normal clock and what left the playlist is the
// follower's "left" skip. The window is measured against the listing, not the
// wall clock: a start the window bound (D-2520-6) behind an origin a second
// late is the window behind its listing and 61 s behind the wall, and goes on.
func TestACatchUpAnOriginOutrunsEndsOnceItsFetchIsTheWindowBehindItsListing(t *testing.T) {
	f := NewFrontier(edgeWindow, edgeD)
	f.Resume(edgeOrigin+20, nil, 0, nil)
	start := edgeAt(40)
	f.Listed("v", start, edgeTarget, start)
	if _, ok := f.CatchUp("v", edgeAt(10), start, start); !ok {
		t.Fatal("no catch-up")
	}
	for k := int64(1); k <= 11; k++ {
		now := edgeAt(40 + 2*k)
		f.Listed("v", now, edgeTarget, now)
		f.Fetched("v", edgeAt(20+k), now)
		lag, held := f.Lag(now), (40+2*k-20-k)*int64(edgeD/time.Second)
		switch {
		case held <= 60 && lag != time.Duration(held)*time.Second:
			t.Fatalf("fetch %d s behind its listing: the lag is %v, want the %d s held", held, lag, held)
		case held > 60 && lag > 6*time.Second:
			t.Fatalf("fetch %d s behind its listing, past the 60 s window: the lag is %v, want the cap's "+
				"6 s at most (D-2520-8)", held, lag)
		}
	}
	if _, ok := f.CatchUp("v", edgeAt(10), edgeAt(62), edgeAt(62)); ok {
		t.Error("a catch-up started again after the window ended it")
	}

	late := NewFrontier(edgeWindow, edgeD)
	late.Resume(edgeOrigin, nil, 0, nil)
	seen := edgeAt(40).Add(time.Second)
	late.Listed("v", edgeAt(40), edgeTarget, seen)
	if begin, ok := late.CatchUp("v", edgeAt(5), edgeAt(40), seen); !ok || !begin.Equal(edgeAt(10)) {
		t.Fatalf("the window binds: the catch-up starts at %v (%v), want position 10", begin, ok)
	}
	if lag := late.Lag(seen); lag != 61*time.Second {
		t.Errorf("a start the window bound, the origin a second late: the lag is %v, want 61 s, still held", lag)
	}
}

// TestAFrontierThatWasNotResumedHasNoCatchUp is a fresh channel and a taker:
// the stage build sets no Resume, so a first join is at the newest listed.
func TestAFrontierThatWasNotResumedHasNoCatchUp(t *testing.T) {
	f := NewFrontier(edgeWindow, edgeD)
	if _, ok := f.CatchUp("v", edgeAt(10), edgeAt(40), edgeAt(40)); ok {
		t.Error("a Frontier with no Resume started a catch-up")
	}
	var none *Frontier
	if _, ok := none.CatchUp("v", edgeAt(10), edgeAt(40), edgeAt(40)); ok {
		t.Error("a nil Frontier, every other anchor's, started a catch-up")
	}
}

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
	frontier := NewFrontier(60*time.Second, catchUpD)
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
		frontier, arrivals := NewFrontier(60*time.Second, catchUpD), NewArrivals(60*time.Second, catchUpD)
		behind := func() time.Duration { return clock.Now().Sub(arrivals.At(clock.Now())) }
		over := func() bool { return arrivals.over }
		if pdt {
			s.grid = int64(catchUpD/time.Millisecond) * deliveredTimescale / 1000
			frontier.Resume(newest-7, nil, 0, nil)
			s.branch.options.Frontier = frontier
			behind = func() time.Duration { return frontier.Lag(clock.Now()) }
			over = func() bool { return frontier.over }
		} else {
			arrivals.Resume(newest-7, nil, 0, nil)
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

// The arrival-time catch-up (#2520, D-2520-10): the rows below are Arrivals'
// own, on the same grid. Its listings carry no PDT, so a segment's instant is
// read back from the load: the newest ends where it was loaded, each one d
// before the next.

// arrivalListing is a listing of positions oldest through newest at d each,
// loaded as the newest's end, and the Arrivals of a channel resumed at from.
func arrivalListing(oldest, newest int64) (extinfs []time.Duration, loaded time.Time) {
	for range newest - oldest + 1 {
		extinfs = append(extinfs, edgeD)
	}
	return extinfs, edgeAt(newest + 1)
}

func resumedArrivals(window time.Duration, from int64) *Arrivals {
	a := NewArrivals(window, edgeD)
	a.Resume(edgeOrigin+from, nil, 0, nil)
	return a
}

// TestAnArrivalTimeCatchUpStartsAtTheLatestOfItsThreeBounds is the start rule
// on the arrival-time anchor, the PDT row's bounds read off the load. The volume
// holds through 99 and the origin lists through 119. With no PDT the start is
// the newest segment the volume reaches, 99, which the sink drops as held.
func TestAnArrivalTimeCatchUpStartsAtTheLatestOfItsThreeBounds(t *testing.T) {
	for _, row := range []struct {
		name   string
		oldest int64
		window time.Duration
		start  int64
	}{
		{"the volume's newest binds: no span", 90, edgeWindow, 99},
		{"2·d after the origin's oldest binds (D-2520-5): span [100, 101)", 99, edgeWindow, 101},
		{"the window before the origin's edge binds (D-2520-6): span [100, 110)", 50, 20 * time.Second, 110},
		{"no window: the margin alone, no span", 50, 0, 99},
	} {
		extinfs, loaded := arrivalListing(row.oldest, 119)
		i, ok := resumedArrivals(row.window, 100).CatchUp("v", extinfs, loaded)
		if !ok || row.oldest+int64(i) != row.start {
			t.Errorf("%s: the catch-up starts at position %d (%v), want %d", row.name, row.oldest+int64(i), ok,
				row.start)
		}
	}
}

// TestAResumedArrivalTimeChannelsClockIsHeldUntilEveryTrackFetchedItsListedEdge
// is the arrival-time hold (D-2520-10 (3)) and its end against the listing
// (D-2520-8, D-2520-12). Two tracks resume 30 positions (60 s) behind the
// origin's listed edge: the clock is held by those 60 s, past the 56 s limit a
// push channel's queue is capped at, and the follower's deadline moves with it.
// A fetch a second after its load stands 61 s behind the wall and 60 s behind
// the listing: still held. One track catching up holds it; once both fetched
// their listed edge the catch-up is over, never starts again, and the clock is
// the wall's.
func TestAResumedArrivalTimeChannelsClockIsHeldUntilEveryTrackFetchedItsListedEdge(t *testing.T) {
	a := resumedArrivals(edgeWindow, 90)
	extinfs, loaded := arrivalListing(50, 119)
	for _, track := range []api.TrackID{"v", "a"} {
		if i, ok := a.CatchUp(track, extinfs, loaded); !ok || 50+i != 90 {
			t.Fatalf("track %s catches up from position %d (%v), want 90", track, 50+i, ok)
		}
	}
	if lag := a.Lag(); lag != 60*time.Second {
		t.Errorf("catching up 60 s behind the listed edge, the lag is %v, want 60 s", lag)
	}
	now := loaded.Add(5 * time.Second)
	if got, want := a.At(now), now.Add(-60*time.Second); !got.Equal(want) {
		t.Errorf("catching up, the clock reads %v, want %v: held 60 s, past the 56 s limit", got, want)
	}
	if !a.CatchingUp(now) {
		t.Error("two tracks catching up, the stage is told none is")
	}
	f := &follower{s: &hlsSession{branch: &branch{options: CompositeOptions{Arrivals: a}}}}
	if got, want := f.deadline(time.Time{}, edgeD, loaded), loaded.Add(2*edgeD+60*time.Second); !got.Equal(want) {
		t.Errorf("catching up, a segment's deadline is %v, want first listed + 2·EXTINF + the 60 s held, %v",
			got, want)
	}

	relisted := loaded.Add(edgeD) // the origin listed 120 meanwhile
	fetched := relisted.Add(time.Second)
	a.Fetched("v", 30*time.Second, relisted, fetched)
	if lag := a.Lag(); lag != 60*time.Second {
		t.Errorf("with a still at its start, the lag is %v, want a's 60 s", lag)
	}
	a.Fetched("a", edgeWindow, relisted, fetched)
	if lag := a.Lag(); lag != 61*time.Second || !a.CatchingUp(fetched) {
		t.Errorf("a fetch the window behind its listing, a second after the load: the lag is %v, catching up "+
			"%v, want 61 s, still held (the end is against the listing, not the wall)", lag, a.CatchingUp(fetched))
	}
	a.Fetched("v", 0, relisted, fetched)
	if !a.CatchingUp(fetched) {
		t.Error("v fetched its listed edge and the catch-up ended with a still behind")
	}
	// The end is the latest instant reported, in whatever order.
	last := fetched.Add(time.Second)
	a.Fetched("v", 0, relisted, last)
	a.Fetched("a", 0, relisted, fetched)
	if lag := a.Lag(); lag != 0 || a.CatchingUp(last.Add(1)) {
		t.Errorf("both tracks fetched their listed edge: the lag is %v, a unit that arrives next is the "+
			"catch-up's %v, want 0, over", lag, a.CatchingUp(last.Add(1)))
	}
	for _, arrival := range []time.Time{loaded, last} {
		if !a.CatchingUp(arrival) {
			t.Errorf("the catch-up over at %v, a unit of it that arrived at %v is read as live media", last, arrival)
		}
	}
	if got := a.At(now); !got.Equal(now) {
		t.Errorf("the catch-up over, the clock reads %v, want the wall's %v", got, now)
	}
	if got, want := f.deadline(time.Time{}, edgeD, loaded), loaded.Add(2*edgeD); !got.Equal(want) {
		t.Errorf("the catch-up over, a segment's deadline is %v, want first listed + 2·EXTINF, %v", got, want)
	}
	if _, ok := a.CatchUp("v", extinfs, loaded); ok {
		t.Error("a catch-up started again once it was over")
	}
}

// TestAnArrivalTimeCatchUpTheOriginOutrunsEndsPastTheWindowBehindItsListing is
// D-2520-8 on the arrival-time anchor: a track whose fetch stands more than the
// window behind its listing ends the catch-up for every track, and the clock is
// the wall's again.
func TestAnArrivalTimeCatchUpTheOriginOutrunsEndsPastTheWindowBehindItsListing(t *testing.T) {
	a := resumedArrivals(edgeWindow, 90)
	extinfs, loaded := arrivalListing(50, 119)
	_, _ = a.CatchUp("v", extinfs, loaded)
	_, _ = a.CatchUp("a", extinfs, loaded)
	later := loaded.Add(30 * time.Second)
	a.Fetched("v", edgeWindow+edgeD, later, later)
	if lag := a.Lag(); lag != 0 || a.CatchingUp(later.Add(1)) {
		t.Errorf("v stands 62 s behind its listing: the lag is %v, catching up %v, want 0, over", lag,
			a.CatchingUp(later.Add(1)))
	}
	if _, ok := a.CatchUp("a", extinfs, later); ok {
		t.Error("a catch-up started again after the window ended it")
	}
}

// TestOnlyAResumedArrivalsOnACarryingInputCatchesUp: a push channel, a fresh
// channel and a taker set no Resume, so no follower catches up and the clock
// is the wall's; a hot standby's view neither starts a catch-up nor holds the
// clock, and the carrying input's view does both.
func TestOnlyAResumedArrivalsOnACarryingInputCatchesUp(t *testing.T) {
	extinfs, loaded := arrivalListing(50, 119)
	fresh := NewArrivals(edgeWindow, edgeD)
	if _, ok := fresh.CatchUp("v", extinfs, loaded); ok || fresh.Lag() != 0 || !fresh.At(loaded).Equal(loaded) ||
		fresh.CatchingUp(loaded) || fresh.CatchingUp(time.Time{}) {
		t.Error("an Arrivals with no Resume caught up or held its clock")
	}
	var none *Arrivals
	if _, ok := none.CatchUp("v", extinfs, loaded); ok || none.Lag() != 0 || none.CatchingUp(loaded) {
		t.Error("a nil Arrivals caught up")
	}
	channel := resumedArrivals(edgeWindow, 90)
	standby := &Arrivals{to: channel, carrying: func() bool { return false }}
	if _, ok := standby.CatchUp("v", extinfs, loaded); ok || channel.Lag() != 0 {
		t.Error("a hot standby's view started a catch-up")
	}
	carrying := &Arrivals{to: channel, carrying: func() bool { return true }}
	if _, ok := carrying.CatchUp("v", extinfs, loaded); !ok || carrying.Lag() != 60*time.Second {
		t.Errorf("the carrying input's view: the lag is %v, want the channel's 60 s", carrying.Lag())
	}
	if standby.Lag() != 0 || standby.CatchingUp(loaded) || !carrying.CatchingUp(loaded) {
		t.Error("a hot standby's view reads the catch-up's lag")
	}
	standby.Fetched("v", 0, loaded, loaded)
	if channel.Lag() != 60*time.Second {
		t.Error("a hot standby's fetch moved the channel's catch-up")
	}
}

// catchUpLoss is the rows' lossTimeout, the schema's default 2·d.
const catchUpLoss = 2 * edgeD

// TestAResumedPDTChannelWaitsForAConfiguredTrackUpToItsLossTimeout is
// D-2520-14 on the PDT anchor. v and a are configured and resume 20 positions
// (40 s) behind; v is read and fetches its listed edge before a's first read.
// A configured track that has not joined holds the clock where v started, so a
// read a second inside lossTimeout still catches up from there. A track that
// never lists holds it until lossTimeout after v reached its edge, and the
// catch-up is then over.
func TestAResumedPDTChannelWaitsForAConfiguredTrackUpToItsLossTimeout(t *testing.T) {
	now := edgeAt(40)
	resumed := func() *Frontier {
		f := NewFrontier(edgeWindow, edgeD)
		f.Resume(edgeOrigin+20, []api.TrackID{"v", "a"}, catchUpLoss, nil)
		f.Listed("v", now, edgeTarget, now)
		_, _ = f.CatchUp("v", edgeAt(10), now, now)
		f.Fetched("v", now, now)
		return f
	}

	f := resumed()
	if lag := f.Lag(now); lag != 40*time.Second {
		t.Errorf("v at its edge and a not read yet: the lag is %v, want the 40 s a's start holds", lag)
	}
	late := now.Add(catchUpLoss - time.Second)
	f.Listed("a", now, edgeTarget, late)
	if start, ok := f.CatchUp("a", edgeAt(10), now, late); !ok || !start.Equal(edgeAt(20)) {
		t.Errorf("a's first read %v after v caught up catches up from %v (%v), want position 20",
			catchUpLoss-time.Second, start, ok)
	}
	f.Fetched("a", now, late)
	if lag := f.Lag(late); lag != 0 {
		t.Errorf("both configured tracks fetched their edge: the lag is %v, want 0, over", lag)
	}

	f = resumed()
	if lag := f.Lag(now.Add(catchUpLoss - time.Millisecond)); lag != 40*time.Second {
		t.Errorf("a never read, just inside lossTimeout: the lag is %v, want the 40 s a's start holds", lag)
	}
	ended := now.Add(catchUpLoss)
	if lag := f.Lag(ended); lag != 0 {
		t.Errorf("a never read, lossTimeout after v reached its edge: the lag is %v, want 0, over", lag)
	}
	if _, ok := f.CatchUp("a", edgeAt(10), now, ended); ok {
		t.Error("a track read after lossTimeout started a catch-up that was over")
	}
}

// TestAResumedArrivalTimeChannelWaitsForAConfiguredTrackUpToItsLossTimeout is
// D-2520-14 on the arrival-time anchor: the row above on Arrivals, with a's
// first read a segment after v's, inside lossTimeout. The window bound
// (D-2520-6) is taken at each track's own read, so a's starts a position later
// than v's: [90, 91) stays a span on a.
func TestAResumedArrivalTimeChannelWaitsForAConfiguredTrackUpToItsLossTimeout(t *testing.T) {
	extinfs, loaded := arrivalListing(50, 119)
	resumed := func() *Arrivals {
		a := NewArrivals(edgeWindow, edgeD)
		a.Resume(edgeOrigin+90, []api.TrackID{"v", "a"}, catchUpLoss, nil)
		_, _ = a.CatchUp("v", extinfs, loaded)
		a.Fetched("v", 0, loaded, loaded)
		return a
	}

	a := resumed()
	if lag := a.Lag(); lag != 60*time.Second || !a.CatchingUp(loaded) {
		t.Errorf("v at its edge and a not read yet: the lag is %v, catching up %v, want a's 60 s held",
			lag, a.CatchingUp(loaded))
	}
	later, read := arrivalListing(51, 120)
	if i, ok := a.CatchUp("a", later, read); !ok || 51+i != 91 {
		t.Errorf("a's first read a segment after v's catches up from position %d (%v), want 91, the window "+
			"before its own read's edge", 51+i, ok)
	}
	a.Fetched("a", 0, read, read)
	if a.Lag() != 0 || a.CatchingUp(read.Add(1)) {
		t.Errorf("both configured tracks fetched their edge: the lag is %v, catching up %v, want over",
			a.Lag(), a.CatchingUp(read.Add(1)))
	}

	a = resumed()
	just := loaded.Add(catchUpLoss - time.Millisecond)
	if got, want := a.At(just), just.Add(-60*time.Second); !got.Equal(want) {
		t.Errorf("a never read, just inside lossTimeout: the clock reads %v, want %v, a's 60 s held", got, want)
	}
	ended := loaded.Add(catchUpLoss)
	if got := a.At(ended); !got.Equal(ended) || a.CatchingUp(ended.Add(1)) {
		t.Errorf("a never read, lossTimeout after v reached its edge: the clock reads %v, catching up %v, "+
			"want the wall's %v, over", got, a.CatchingUp(ended.Add(1)), ended)
	}
	if _, ok := a.CatchUp("a", later, ended); ok {
		t.Error("a track read after lossTimeout started a catch-up that was over")
	}
}

// TestACatchUpNoTrackJoinedBeforeTheChannelOpenedNeverStarts is the disarm
// (#2520): once the channel has opened on anything else (another input, or
// slate after its lossTimeout), a session that joins later does not catch up
// from the resume's seed, on either clock; a catch-up already running goes on.
func TestACatchUpNoTrackJoinedBeforeTheChannelOpenedNeverStarts(t *testing.T) {
	now := edgeAt(40)
	f := NewFrontier(edgeWindow, edgeD)
	f.Resume(edgeOrigin+20, nil, 0, nil)
	f.Disarm()
	if _, ok := f.CatchUp("v", edgeAt(10), now, now); ok {
		t.Error("PDT: a track joining after the channel opened caught up from the resume's seed")
	}
	a := resumedArrivals(edgeWindow, 90)
	a.Disarm()
	extinfs, loaded := arrivalListing(50, 119)
	if _, ok := a.CatchUp("v", extinfs, loaded); ok || a.Lag() != 0 {
		t.Error("arrival-time: a track joining after the channel opened caught up from the resume's seed")
	}

	running := resumedArrivals(edgeWindow, 90)
	_, _ = running.CatchUp("v", extinfs, loaded)
	running.Disarm()
	if _, ok := running.CatchUp("a", extinfs, loaded); !ok || !running.CatchingUp(loaded) {
		t.Error("the channel opening on a running catch-up's media ended it, or refused a track joining it")
	}
}

// TestACatchUpsEndIsLoggedWithItsReason is #2665 (3) (the user, 2026-12-10):
// each of a catch-up's four ends is one INFO naming it, on either clock, and a
// Disarm with no catch-up armed, or with one running, tells nothing.
func TestACatchUpsEndIsLoggedWithItsReason(t *testing.T) {
	now := edgeAt(40)
	extinfs, loaded := arrivalListing(50, 119)
	pdt := func(log *slog.Logger, tracks ...api.TrackID) *Frontier {
		f := NewFrontier(edgeWindow, edgeD)
		f.Resume(edgeOrigin+20, tracks, catchUpLoss, log)
		f.Listed("v", now, edgeTarget, now)
		return f
	}
	arrival := func(log *slog.Logger, tracks ...api.TrackID) *Arrivals {
		a := NewArrivals(edgeWindow, edgeD)
		a.Resume(edgeOrigin+90, tracks, catchUpLoss, log)
		return a
	}
	for _, row := range []struct {
		name, reason string
		run          func(log *slog.Logger)
	}{
		{"PDT, every track fetched its listed edge", "caught-up", func(log *slog.Logger) {
			f := pdt(log)
			_, _ = f.CatchUp("v", edgeAt(10), now, now)
			f.Fetched("v", now, now)
		}},
		{"PDT, the origin outran the fetch", "outrun", func(log *slog.Logger) {
			f := pdt(log)
			_, _ = f.CatchUp("v", edgeAt(10), now, now)
			f.Listed("v", edgeAt(62), edgeTarget, edgeAt(62))
			f.Fetched("v", edgeAt(31), edgeAt(62))
			f.Lag(edgeAt(62))
		}},
		{"PDT, a configured track never joined", "track-never-joined", func(log *slog.Logger) {
			f := pdt(log, "v", "a")
			_, _ = f.CatchUp("v", edgeAt(10), now, now)
			f.Fetched("v", now, now)
			f.Lag(now.Add(catchUpLoss))
		}},
		{"PDT, the channel opened on something else", "disarmed", func(log *slog.Logger) { pdt(log).Disarm() }},
		{"arrival time, every track fetched its listed edge", "caught-up", func(log *slog.Logger) {
			a := arrival(log)
			_, _ = a.CatchUp("v", extinfs, loaded)
			a.Fetched("v", 0, loaded, loaded)
		}},
		{"arrival time, the origin outran the fetch", "outrun", func(log *slog.Logger) {
			a := arrival(log)
			_, _ = a.CatchUp("v", extinfs, loaded)
			a.Fetched("v", edgeWindow+edgeD, loaded.Add(30*time.Second), loaded.Add(30*time.Second))
		}},
		{"arrival time, a configured track never joined", "track-never-joined", func(log *slog.Logger) {
			a := arrival(log, "v", "a")
			_, _ = a.CatchUp("v", extinfs, loaded)
			a.Fetched("v", 0, loaded, loaded)
			a.At(loaded.Add(catchUpLoss))
		}},
		{"arrival time, the channel opened on something else", "disarmed", func(log *slog.Logger) {
			arrival(log).Disarm()
		}},
		{"PDT, the channel reopens after its catch-up ended", "caught-up", func(log *slog.Logger) {
			f := pdt(log)
			_, _ = f.CatchUp("v", edgeAt(10), now, now)
			f.Fetched("v", now, now)
			f.Disarm() // a reconfigure's open (sink.go, openWithHeld)
		}},
		{"arrival time, the channel reopens after its catch-up ended", "caught-up", func(log *slog.Logger) {
			a := arrival(log)
			_, _ = a.CatchUp("v", extinfs, loaded)
			a.Fetched("v", 0, loaded, loaded)
			a.Disarm()
		}},
		{"no resume, then the channel opened", "", func(log *slog.Logger) {
			NewFrontier(edgeWindow, edgeD).Disarm()
			NewArrivals(edgeWindow, edgeD).Disarm()
		}},
		{"the channel opened on a running catch-up", "", func(log *slog.Logger) {
			f, a := pdt(log), arrival(log)
			_, _ = f.CatchUp("v", edgeAt(10), now, now)
			_, _ = a.CatchUp("v", extinfs, loaded)
			f.Disarm()
			a.Disarm()
		}},
	} {
		var logged bytes.Buffer
		log := slog.New(slog.NewTextHandler(&logged, nil))
		row.run(log)
		want, lines := 0, strings.Count(logged.String(), "\n")
		if row.reason != "" {
			want = 1
		}
		line := `level=INFO msg="the resumed channel's catch-up ended" reason=` + row.reason + "\n"
		if lines != want || want == 1 && !strings.HasSuffix(logged.String(), line) {
			t.Errorf("%s: logged %d lines, want %d ending %q:\n%s", row.name, lines, want, line, logged.String())
		}
	}
}
