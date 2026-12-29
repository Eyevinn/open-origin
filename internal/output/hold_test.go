package output

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/monitor"
	"github.com/Eyevinn/open-origin/internal/testsupport"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// A manifest request that reads the clock, arriving while its document has
// nothing to list, is held and re-rendered every holdPoll until there is
// something, for at most holdBound (dev-338). These tests step
// the origin's own scripted clock through that hold, so what they assert is the
// scripted instant the answer arrives at, not a wall-clock race.

// heldDocuments are the five documents a channel serves, each with a string
// only a document that lists a segment carries.
var heldDocuments = map[string]string{
	"/dash/timeline.mpd": "<S ", "/dash/manifest.mpd": "<SegmentTemplate",
	"/hls/index.m3u8": "#EXT-X-STREAM-INF", "/hls/v720.m3u8": "#EXTINF", "/hls/a-main.m3u8": "#EXTINF",
}

// heldOrigin is an origin over the fixture's log and the given store, on a
// clock the test steps, starting at at, with request metrics.
func heldOrigin(t *testing.T, written writtenChannel, segments api.SegmentStore, at time.Time) (
	*Origin, *timing.ScriptedClock, *monitor.Metrics,
) {
	t.Helper()

	clock := timing.NewScriptedClock(at)
	metrics := monitor.NewMetrics()
	origin, err := NewOrigin(OriginOptions{
		Store:    segments,
		Timeline: written.events,
		Clock:    clock,
		Window:   func(api.ChannelID) time.Duration { return 60 * time.Second },
		Metrics:  metrics,
	})
	if err != nil {
		t.Fatalf("NewOrigin: %v", err)
	}
	return origin, clock, metrics
}

// serveInBackground sends one request and delivers its response when the
// handler returns.
func serveInBackground(ctx context.Context, origin *Origin, path string) <-chan *httptest.ResponseRecorder {
	done := make(chan *httptest.ResponseRecorder, 1)
	request := httptest.NewRequest(http.MethodGet, path, nil).WithContext(ctx)
	go func() {
		response := httptest.NewRecorder()
		origin.ServeHTTP(response, request)
		done <- response
	}()
	return done
}

// awaitHold waits, in real time, for the request to have started its hold: the
// hold's ticker is the only one this origin's clock hands out.
func awaitHold(t *testing.T, clock *timing.ScriptedClock, path string) {
	t.Helper()
	for deadline := time.Now().Add(testsupport.WaitCap(t)); clock.Tickers() == 0; {
		if time.Now().After(deadline) {
			t.Fatalf("GET %s was never held", path)
		}
		time.Sleep(time.Millisecond)
	}
}

// stepUntilAnswered advances the clock one poll at a time until the held
// request answers, and returns the answer and how much scripted time it was
// held for. It gives up well past any bound a hold may have.
//
// A settled hold whose ticker is gone has ended, and its answer is on its way:
// the hold stops its ticker before it returns, and the response reaches done
// only after the handler does. So the clock stays put until that answer
// arrives; stepping on, with no ticker left to settle, would run scripted time
// past the instant it was answered at (dev-1050).
func stepUntilAnswered(t *testing.T, clock *timing.ScriptedClock, path string,
	done <-chan *httptest.ResponseRecorder,
) (*httptest.ResponseRecorder, time.Duration) {
	t.Helper()

	started := clock.Now()
	for range 100 {
		clock.Advance(holdPoll)
		if !clock.SettleTicks(testsupport.WaitCap(t)) {
			t.Fatalf("GET %s: the hold did not take its tick at %s", path, clock.Now().Sub(started))
		}
		if clock.Tickers() > 0 {
			continue
		}
		select {
		case response := <-done:
			return response, clock.Now().Sub(started)
		case <-time.After(testsupport.WaitCap(t)):
			t.Fatalf("GET %s ended its hold at %s and never answered", path, clock.Now().Sub(started))
		}
	}
	t.Fatalf("GET %s was still held %s after it began", path, clock.Now().Sub(started))
	return nil, 0
}

// holds is the value of open_origin_delivery_manifest_holds_total for one outcome,
// summed over protocols.
func holds(t *testing.T, metrics *monitor.Metrics, outcome string) float64 {
	t.Helper()

	total := 0.0
	for _, family := range gather(t, metrics) {
		if family.GetName() != "open_origin_delivery_manifest_holds_total" {
			continue
		}
		for _, series := range family.GetMetric() {
			for _, label := range series.GetLabel() {
				if label.GetName() == "outcome" && label.GetValue() == outcome {
					total += series.GetCounter().GetValue()
				}
			}
		}
	}
	return total
}

// TestAHeldManifestAnswers200WhenItsFirstSegmentCompletes: a request that
// arrives a second after the Configuration opened is held, and answered — with
// a document listing the first segment — on the poll at which that segment
// completes, +2 s, and not a poll earlier.
func TestAHeldManifestAnswers200WhenItsFirstSegmentCompletes(t *testing.T) {
	_, written := fixture(t)
	for path, lists := range heldDocuments {
		origin, clock, metrics := heldOrigin(t, written, written.segments, originEpoch.Add(time.Second))
		done := serveInBackground(t.Context(), origin, "/channels/ch-a"+path)
		awaitHold(t, clock, path)

		response, held := stepUntilAnswered(t, clock, path, done)
		if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), lists) {
			t.Errorf("GET %s once its first segment completed = %d, want 200 carrying %q:\n%s",
				path, response.Code, lists, response.Body)
		}
		if held != time.Second {
			t.Errorf("GET %s was held %s, want the 1s until its first segment completes", path, held)
		}
		if got := holds(t, metrics, "listed"); got != 1 {
			t.Errorf("GET %s counted %v listed holds, want 1", path, got)
		}
	}
}

// floorPastTheEdge is a store that has let go of everything below a position
// far past the live edge, so no document ever has anything to list.
type floorPastTheEdge struct{ api.SegmentStore }

func (floorPastTheEdge) RetainedFrom(api.ChannelID, api.ConfigID) map[api.TrackID]int64 {
	return map[api.TrackID]int64{"v720": firstSegment + 500, "a-main": firstSegment + 500}
}

// TestAHeldManifestAnswers404AtItsBound: a document that never gets anything to
// list — here a retention floor past the live edge — is held for holdBound,
// 3.5 s on this 2 s grid, and then answered the nothing-listed
// 404 an unheld request is answered at once.
func TestAHeldManifestAnswers404AtItsBound(t *testing.T) {
	_, written := fixture(t)
	for path := range heldDocuments {
		at := originEpoch.Add(10 * time.Second)
		origin, clock, metrics := heldOrigin(t, written, floorPastTheEdge{written.segments}, at)
		done := serveInBackground(t.Context(), origin, "/channels/ch-a"+path)
		awaitHold(t, clock, path)

		response, held := stepUntilAnswered(t, clock, path, done)
		if response.Code != http.StatusNotFound || !strings.Contains(response.Body.String(), "nothing is complete yet") {
			t.Errorf("GET %s at its bound = %d, want the nothing-listed 404:\n%s", path, response.Code, response.Body)
		}
		if want := 3*time.Second + defaultChunk; held != want {
			t.Errorf("GET %s was held %s, want its bound, %s", path, held, want)
		}
		if got := holds(t, metrics, "expired"); got != 1 {
			t.Errorf("GET %s counted %v expired holds, want 1", path, got)
		}
		if clock.Tickers() != 0 {
			t.Errorf("GET %s left its hold's ticker running", path)
		}
	}
}

// TestTheHoldBoundFollowsTheRunsChunkDuration: the margin a hold allows past
// 1.5·d is the chunkDuration the run in force states on its ConfigurationOpened
// row, not a constant (dev-2677). Off the 500 ms default, at 1 s and at 200 ms, a
// document that never lists is held 1.5·d plus that chunk, so the bound moves
// with what an operator configured.
func TestTheHoldBoundFollowsTheRunsChunkDuration(t *testing.T) {
	for _, chunk := range []time.Duration{time.Second, 200 * time.Millisecond} {
		_, written := chunkedFixture(t, chunk)
		path := "/channels/ch-a/hls/v720.m3u8"
		origin, clock, _ := heldOrigin(t, written, floorPastTheEdge{written.segments}, originEpoch.Add(10*time.Second))
		done := serveInBackground(t.Context(), origin, path)
		awaitHold(t, clock, path)

		response, held := stepUntilAnswered(t, clock, path, done)
		if response.Code != http.StatusNotFound {
			t.Errorf("chunk %s: GET %s at its bound = %d, want the nothing-listed 404", chunk, path, response.Code)
		}
		if want := 3*time.Second + chunk; held != want {
			t.Errorf("chunk %s: GET %s was held %s, want 1.5·d + chunkDuration, %s", chunk, path, held, want)
		}
	}
}

// TestTheHoldBoundFollowsTheLatestRunsChunkDuration: a chunkDuration change
// resumes the same Configuration and the resumed run writes a row of its own
// (dev-499), so the run in force is the latest row, not the first. A run at the
// default 500 ms, resumed at 1 s before the request, holds it 1.5·d + 1 s.
func TestTheHoldBoundFollowsTheLatestRunsChunkDuration(t *testing.T) {
	_, written := fixture(t)
	events, err := written.events.QueryChannel("ch-a", time.Time{}, time.Time{})
	if err != nil {
		t.Fatalf("QueryChannel: %v", err)
	}
	resumed, found := events[0].(api.ConfigurationOpened)
	if !found || resumed.ChunkDuration != defaultChunk {
		t.Fatalf("the fixture's first event is %#v, want its run's row at %s", events[0], defaultChunk)
	}
	resumed.ChunkDuration, resumed.Opened = time.Second, originEpoch.Add(8*time.Second)
	appender, err := written.events.OpenAppend(t.Context(), api.WriteScope{Channel: "ch-a", ConfigID: resumed.ConfigID})
	if err != nil {
		t.Fatalf("OpenAppend: %v", err)
	}
	if err := appender.Append(resumed); err != nil {
		t.Fatalf("Append: %v", err)
	}

	path := "/channels/ch-a/hls/v720.m3u8"
	origin, clock, _ := heldOrigin(t, written, floorPastTheEdge{written.segments}, originEpoch.Add(10*time.Second))
	done := serveInBackground(t.Context(), origin, path)
	awaitHold(t, clock, path)

	response, held := stepUntilAnswered(t, clock, path, done)
	if response.Code != http.StatusNotFound {
		t.Errorf("GET %s at its bound = %d, want the nothing-listed 404", path, response.Code)
	}
	if want := 3*time.Second + time.Second; held != want {
		t.Errorf("GET %s was held %s, want 1.5·d + the resumed run's 1 s, %s", path, held, want)
	}
}

// TestAManifestWithSomethingToListIsNotHeld: the ordinary path pays nothing. A
// document that lists a segment is answered at once, with no ticker started and
// no hold counted — and so is a request that pins its view instant, whose answer
// cannot change by waiting.
func TestAManifestWithSomethingToListIsNotHeld(t *testing.T) {
	_, written := fixture(t)
	for path, lists := range heldDocuments {
		for _, request := range []struct {
			at   time.Duration
			pin  string
			want int
		}{
			{at: 4 * time.Second, want: http.StatusOK},
			{at: time.Second, pin: "?nowMS=" + millis(originEpoch.Add(time.Second)), want: http.StatusNotFound},
		} {
			origin, clock, metrics := heldOrigin(t, written, written.segments, originEpoch.Add(request.at))
			select {
			case response := <-serveInBackground(t.Context(), origin, "/channels/ch-a"+path+request.pin):
				if response.Code != request.want {
					t.Errorf("GET %s%s = %d, want %d:\n%s", path, request.pin, response.Code, request.want, response.Body)
				}
				if request.want == http.StatusOK && !strings.Contains(response.Body.String(), lists) {
					t.Errorf("GET %s lists nothing:\n%s", path, response.Body)
				}
			case <-time.After(testsupport.WaitCap(t)):
				t.Fatalf("GET %s%s at +%s was held; nothing advances this clock", path, request.pin, request.at)
			}
			if clock.Tickers() != 0 || holds(t, metrics, "listed")+holds(t, metrics, "expired") != 0 {
				t.Errorf("GET %s%s at +%s started a hold", path, request.pin, request.at)
			}
		}
	}
}

// TestAClientThatGoesAwayEndsItsHold: a held request whose client disconnects
// is released at once, without the clock moving, and stops its ticker.
func TestAClientThatGoesAwayEndsItsHold(t *testing.T) {
	_, written := fixture(t)
	for path := range heldDocuments {
		origin, clock, metrics := heldOrigin(t, written, written.segments, originEpoch.Add(time.Second))
		ctx, cancel := context.WithCancel(t.Context())
		done := serveInBackground(ctx, origin, "/channels/ch-a"+path)
		awaitHold(t, clock, path)

		cancel()
		select {
		case <-done:
		case <-time.After(testsupport.WaitCap(t)):
			t.Fatalf("GET %s was still held after its client went away", path)
		}
		if clock.Tickers() != 0 {
			t.Errorf("GET %s left its hold's ticker running", path)
		}
		if got := holds(t, metrics, "cancelled"); got != 1 {
			t.Errorf("GET %s counted %v cancelled holds, want 1", path, got)
		}
	}
}

// TestAHoldPastTheCapIsRefused: an origin already holding maxHolds requests
// answers the next one the nothing-listed 404 at once, as an unheld request is
// answered, and counts it refused.
func TestAHoldPastTheCapIsRefused(t *testing.T) {
	_, written := fixture(t)
	origin, clock, metrics := heldOrigin(t, written, written.segments, originEpoch.Add(time.Second))
	origin.held.Store(maxHolds)

	select {
	case response := <-serveInBackground(t.Context(), origin, "/channels/ch-a/hls/index.m3u8"):
		if response.Code != http.StatusNotFound {
			t.Errorf("GET past the cap = %d, want the nothing-listed 404:\n%s", response.Code, response.Body)
		}
	case <-time.After(testsupport.WaitCap(t)):
		t.Fatal("GET past the cap was held")
	}
	if clock.Tickers() != 0 || holds(t, metrics, "refused") != 1 || origin.held.Load() != maxHolds {
		t.Errorf("GET past the cap: tickers=%d refused=%v held=%d, want 0, 1 and %d",
			clock.Tickers(), holds(t, metrics, "refused"), origin.held.Load(), maxHolds)
	}
}
