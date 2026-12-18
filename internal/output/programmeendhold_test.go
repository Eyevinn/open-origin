package output

import (
	"context"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/testsupport"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// TestAPastEndRefusalIsHeldUntilToPlus3d is #1899 (decision, user, 2026-11-11):
// on a programme path a request for a position at or past the programme's end
// is held from To and answered its 404 at To + 2·d + MUP, 3·d with MUP = d,
// the instant every client following manifest.mpd holds its static document.
// Before To, at or past the bound, or with its view time pinned, it is answered
// at once.
func TestAPastEndRefusalIsHeldUntilToPlus3d(t *testing.T) {
	const d = 2 * time.Second // the fixture's grid
	_, written := fixture(t)
	whole := programmeAt(0, 8*time.Second, "Whole")
	appender, err := written.events.OpenAppend(t.Context(), api.WriteScope{Channel: "ch-a", ConfigID: 1})
	if err != nil {
		t.Fatalf("OpenAppend: %v", err)
	}
	if err := appender.Append(whole); err != nil {
		t.Fatalf("Append: %v", err)
	}
	past := firstSegment + 4
	paths := []string{
		programmePath(whole, "1/v720/"+decimal(past)+".m4s"),
		programmePath(whole, "1/a-main/"+decimal(past)+".m4s"),
		programmePath(whole, "1/v720/time/"+decimal(2*timing.VideoTimescale*past)+".m4s"),
	}
	refusedFrom := whole.To.Add(3 * d)

	for _, path := range paths {
		for _, arrival := range []time.Time{whole.To, whole.To.Add(d), refusedFrom.Add(-holdPoll)} {
			origin, clock, _ := heldOrigin(t, written, written.segments, arrival)
			done := serveInBackground(t.Context(), origin, path)
			awaitHold(t, clock, path)

			response, held := stepUntilAnswered(t, clock, path, done)
			if response.Code != http.StatusNotFound || !strings.Contains(response.Body.String(), "in this programme") {
				t.Errorf("GET %s at To%+v = %d, want the past-end 404: %q",
					path, arrival.Sub(whole.To), response.Code, response.Body)
			}
			if want := refusedFrom.Sub(arrival); held != want {
				t.Errorf("GET %s at To%+v was held %s, want %s, to To + 3·d", path, arrival.Sub(whole.To), held, want)
			}
		}

		for _, request := range []struct {
			name string
			at   time.Time
			path string
		}{
			{"before To", whole.To.Add(-holdPoll), path},
			{"at To + 3·d", refusedFrom, path},
			{"with its view time pinned", whole.To.Add(d), path + "?nowMS=" + millis(whole.To.Add(d))},
		} {
			origin, clock, _ := heldOrigin(t, written, written.segments, request.at)
			select {
			case response := <-serveInBackground(t.Context(), origin, request.path):
				if response.Code != http.StatusNotFound {
					t.Errorf("GET %s %s = %d, want 404: %q", request.path, request.name, response.Code, response.Body)
				}
			case <-time.After(testsupport.WaitCap(t)):
				t.Fatalf("GET %s %s was held, want it answered at once", request.path, request.name)
			}
			if clock.Tickers() != 0 {
				t.Errorf("GET %s %s left a ticker running", request.path, request.name)
			}
		}
	}
}

// TestAHeldPastEndRefusalEndsWhenTheClientGoesAway: a held refusal (#1899)
// ends when its request's context does, with no clock step, and stops its
// ticker.
func TestAHeldPastEndRefusalEndsWhenTheClientGoesAway(t *testing.T) {
	_, written := fixture(t)
	whole := programmeAt(0, 8*time.Second, "Whole")
	appender, err := written.events.OpenAppend(t.Context(), api.WriteScope{Channel: "ch-a", ConfigID: 1})
	if err != nil {
		t.Fatalf("OpenAppend: %v", err)
	}
	if err := appender.Append(whole); err != nil {
		t.Fatalf("Append: %v", err)
	}
	path := programmePath(whole, "1/v720/"+decimal(firstSegment+4)+".m4s")
	origin, clock, _ := heldOrigin(t, written, written.segments, whole.To)
	ctx, cancel := context.WithCancel(t.Context())
	done := serveInBackground(ctx, origin, path)
	awaitHold(t, clock, path)
	cancel()
	select {
	case <-done:
	case <-time.After(testsupport.WaitCap(t)):
		t.Fatalf("GET %s stayed held after its client went away", path)
	}
	if clock.Tickers() != 0 {
		t.Errorf("GET %s left its hold's ticker running", path)
	}
}

// TestADeliveryDrainAnswersAHeldPastEndRefusalAtOnce is #1932 (decision, user,
// 2026-11-12): a delivery drain releases every held past-end refusal (#1899)
// with its 404 as it begins, so it never waits on a hold. http.Server.Shutdown
// waits for active handlers and leaves their contexts alone, so without the
// release the drain ran to its deadline and the client got a reset. The
// origin's clock is never stepped: the answer comes at To, well before To + 3·d.
func TestADeliveryDrainAnswersAHeldPastEndRefusalAtOnce(t *testing.T) {
	_, written := fixture(t)
	whole := programmeAt(0, 8*time.Second, "Whole")
	appender, err := written.events.OpenAppend(t.Context(), api.WriteScope{Channel: "ch-a", ConfigID: 1})
	if err != nil {
		t.Fatalf("OpenAppend: %v", err)
	}
	if err := appender.Append(whole); err != nil {
		t.Fatalf("Append: %v", err)
	}
	path := programmePath(whole, "1/v720/"+decimal(firstSegment+4)+".m4s")
	origin, clock, _ := heldOrigin(t, written, written.segments, whole.To)
	listeners, served := bindDoors(t, loopback(t), controlRoutes(), origin)

	answered := make(chan string, 1)
	go func() {
		resp, err := http.Get("http://" + listeners.PublicAddr() + path)
		if err != nil {
			answered <- err.Error()
			return
		}
		defer func() { _ = resp.Body.Close() }()
		body, _ := io.ReadAll(resp.Body)
		answered <- strconv.Itoa(resp.StatusCode) + " " + string(body)
	}()
	awaitHold(t, clock, path)

	ctx, cancel := context.WithTimeout(context.Background(), testsupport.WaitCap(t))
	defer cancel()
	if err := listeners.DrainDelivery(ctx); err != nil {
		t.Errorf("DrainDelivery = %v with a past-end refusal held, want nil: the drain waited on the hold", err)
	}
	if got := <-answered; !strings.HasPrefix(got, "404 ") || !strings.Contains(got, "in this programme") {
		t.Errorf("GET %s during a delivery drain = %q, want the past-end 404", path, got)
	}
	if clock.Tickers() != 0 {
		t.Errorf("GET %s left its hold's ticker running after the drain", path)
	}
	if err := listeners.DrainControl(ctx); err != nil {
		t.Errorf("DrainControl: %v", err)
	}
	if err := <-served; err != nil {
		t.Errorf("Serve returned %v after a clean shutdown", err)
	}
}

// TestAPastEndRefusalOffTheGridIsHeldUntilToPlus3d: with To off the grid
// (#1577) the hold still ends at To + 3·d (#1899), counted from the stated To,
// not from the start of the first position past it, since manifest.mpd turns
// static at To + 2·d.
func TestAPastEndRefusalOffTheGridIsHeldUntilToPlus3d(t *testing.T) {
	const d = 2 * time.Second // the fixture's grid
	_, written := fixture(t)
	offGrid := programmeAt(2*time.Second, 9*time.Second, "Off the grid")
	appender, err := written.events.OpenAppend(t.Context(), api.WriteScope{Channel: "ch-a", ConfigID: 1})
	if err != nil {
		t.Fatalf("OpenAppend: %v", err)
	}
	if err := appender.Append(offGrid); err != nil {
		t.Fatalf("Append: %v", err)
	}
	refusedFrom := offGrid.To.Add(3 * d)
	for _, path := range []string{
		programmePath(offGrid, "1/v720/"+decimal(firstSegment+5)+".m4s"),
		programmePath(offGrid, "1/a-main/"+decimal(firstSegment+5)+".m4s"),
	} {
		for _, arrival := range []time.Time{offGrid.To, offGrid.To.Add(d)} {
			origin, clock, _ := heldOrigin(t, written, written.segments, arrival)
			done := serveInBackground(t.Context(), origin, path)
			awaitHold(t, clock, path)

			response, held := stepUntilAnswered(t, clock, path, done)
			if response.Code != http.StatusNotFound {
				t.Errorf("GET %s at To%+v = %d, want the past-end 404: %q",
					path, arrival.Sub(offGrid.To), response.Code, response.Body)
			}
			if want := refusedFrom.Sub(arrival); held != want {
				t.Errorf("GET %s at To%+v was held %s, want %s, to To + 3·d",
					path, arrival.Sub(offGrid.To), held, want)
			}
		}
	}
}

// TestAPastEndRefusalIsHeldOnTheDInForceWhenItArrives: a Configuration that
// opens near To with another d (here 3 s over the path's 2 s) is the timing
// lock's when the request arrives, and manifest.mpd takes both of its d's from
// that lock (projectedInput's lock.Grid). So the hold (#1899) ends at To + 3·d
// on that d, not on the d of the Configuration the path names.
func TestAPastEndRefusalIsHeldOnTheDInForceWhenItArrives(t *testing.T) {
	_, written := fixture(t)
	whole := programmeAt(0, 8*time.Second, "Whole")
	appender, err := written.events.OpenAppend(t.Context(), api.WriteScope{Channel: "ch-a", ConfigID: 1})
	if err != nil {
		t.Fatalf("OpenAppend: %v", err)
	}
	if err := appender.Append(whole); err != nil {
		t.Fatalf("Append: %v", err)
	}
	const d = 3 * time.Second // the second Configuration's grid
	second, err := written.events.OpenAppend(t.Context(), api.WriteScope{Channel: "ch-a", ConfigID: 2})
	if err != nil {
		t.Fatalf("OpenAppend: %v", err)
	}
	if err := second.Append(api.ConfigurationOpened{
		ConfigID: 2,
		Grid: api.GridConfig{
			SegmentDuration:   3 * timing.VideoTimescale,
			Timescale:         timing.VideoTimescale,
			FrameRate:         api.Rational{Num: 25, Den: 1},
			AvailabilityStart: timing.Epoch(),
		},
		Tracks: []api.TrackID{"a-main", "v720"},
		Inits: []api.InitRef{
			{Track: "v720", Version: 1, ParamSets: videoParamSets},
			{Track: "a-main", Version: 1, ParamSets: audioParamSets},
		},
		Opened: whole.To.Add(-time.Second),
	}); err != nil {
		t.Fatalf("Append: %v", err)
	}

	path := programmePath(whole, "1/v720/"+decimal(firstSegment+4)+".m4s")
	origin, clock, _ := heldOrigin(t, written, written.segments, whole.To)
	done := serveInBackground(t.Context(), origin, path)
	awaitHold(t, clock, path)

	response, held := stepUntilAnswered(t, clock, path, done)
	if response.Code != http.StatusNotFound || !strings.Contains(response.Body.String(), "in this programme") {
		t.Errorf("GET %s at To = %d, want the past-end 404: %q", path, response.Code, response.Body)
	}
	if want := 3 * d; held != want {
		t.Errorf("GET %s at To was held %s, want %s, To + 3·d on the d in force when it arrived", path, held, want)
	}
}
