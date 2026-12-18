package ingest

import (
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/timing"
)

// bytesPerSecond on CMAF-Ingest bounds a source's average and not one request
// (#492, decided 2026-09-30). A source on that door makes a request per
// fragment, and before this every request was admitted with a full bucket of
// its own, so a source posting back to back was held to nothing but the
// per-fragment body cap.

// TestACMAFIngestSourceIsHeldToItsAverageAcrossItsRequests: each request alone
// is inside one burst, and the second, with no time passed, is what the first
// left of the source's budget, which is nothing. A second later the rate has
// earned the request again, so the bound is an average and not a quota.
func TestACMAFIngestSourceIsHeldToItsAverageAcrossItsRequests(t *testing.T) {
	body := fragmentStream(t)
	// One second's worth of the rate is exactly one request.
	door, refusals, clock := testDoor(t, CMAFIngestAuth{Mode: CMAFIngestAuthNone},
		Limits{BytesPerSecond: len(body)}, 0)
	testBranch(t, door, clock, "/live/ch1", "v1080")

	if got := post(t, door, "/live/ch1/v1080", body, nil).StatusCode; got != http.StatusOK {
		t.Fatalf("the first request, inside one burst, = %d, want %d", got, http.StatusOK)
	}
	if got := post(t, door, "/live/ch1/v1080", body, nil).StatusCode; got != http.StatusTooManyRequests {
		t.Fatalf("a second request at the same instant, twice the source's average, = %d, want %d: "+
			"each request has a budget of its own", got, http.StatusTooManyRequests)
	}
	if got := refusals.count(TransportCMAFIngest, RefusedBytes); got != 1 {
		t.Errorf("the %s counter reads %d, want the one refusal", RefusedBytes, got)
	}

	clock.Advance(time.Second)
	if got := post(t, door, "/live/ch1/v1080", body, nil).StatusCode; got != http.StatusOK {
		t.Fatalf("a request one second of rate later = %d, want %d", got, http.StatusOK)
	}
}

// TestTwoSourcesBehindOneNATDoNotShareABudget: the key is the attempt
// exemption's, peer address and publishing point, so a second encoder behind
// the same address publishing somewhere else spends a budget of its own.
func TestTwoSourcesBehindOneNATDoNotShareABudget(t *testing.T) {
	body := fragmentStream(t)
	door, _, clock := testDoor(t, CMAFIngestAuth{Mode: CMAFIngestAuthNone},
		Limits{BytesPerSecond: len(body)}, 0)
	testBranch(t, door, clock, "/live/ch1", "v1080")
	testBranch(t, door, clock, "/live/ch2", "v1080")

	if got := post(t, door, "/live/ch1/v1080", body, nil).StatusCode; got != http.StatusOK {
		t.Fatalf("the first publishing point's request = %d, want %d", got, http.StatusOK)
	}
	if got := post(t, door, "/live/ch2/v1080", body, nil).StatusCode; got != http.StatusOK {
		t.Fatalf("the second publishing point's request from the same address = %d, want %d: "+
			"two sources behind one NAT shared a budget", got, http.StatusOK)
	}
	// And the first one's budget is still spent, so the two above were two
	// budgets and not a door with no bound.
	if got := post(t, door, "/live/ch1/v1080", body, nil).StatusCode; got != http.StatusTooManyRequests {
		t.Fatalf("the first publishing point's second request = %d, want %d", got, http.StatusTooManyRequests)
	}
}

// TestASourceBudgetIsExpiredOnceIdleAndKeptWhileHeld is the attempt table's
// lifetime applied to the budget table: an entry no connection has held for a
// window goes at the next share, one still held stays however long it is held,
// and above maxTrackedSources a source the table is not tracking is refused and
// counted while a tracked one is not.
func TestASourceBudgetIsExpiredOnceIdleAndKeptWhileHeld(t *testing.T) {
	door := newRecordingDoor()
	clock := timing.NewScriptedClock(epoch)
	limiter, err := NewLimiter(TransportCMAFIngest, Limits{BytesPerSecond: 1000}, clock, door)
	if err != nil {
		t.Fatalf("NewLimiter: %v", err)
	}
	share := func(source string) *Connection {
		t.Helper()
		c, err := limiter.AdmitEstablished(source)
		if err != nil {
			t.Fatalf("admitting %s: %v", source, err)
		}
		if err := c.Share(source); err != nil {
			t.Fatalf("sharing %s's budget: %v", source, err)
		}
		return c
	}
	tracked := func(source string) bool {
		limiter.mu.Lock()
		defer limiter.mu.Unlock()
		_, ok := limiter.budgets[source]
		return ok
	}

	idle, held := share("idle"), share("held")
	idle.Close()
	clock.Advance(attemptWindow - time.Second)
	share("third").Close()
	if !tracked("idle") {
		t.Fatal("an entry idle for less than a window was expired")
	}
	clock.Advance(time.Second)
	share("fourth").Close()
	if tracked("idle") {
		t.Error("an entry no connection held for a whole window was not expired")
	}
	if !tracked("held") {
		t.Error("an entry a connection still holds was expired")
	}
	held.Close()

	// The bound: a full table refuses a source it is not tracking.
	limiter.mu.Lock()
	for i := range maxTrackedSources - len(limiter.budgets) {
		limiter.budgets["flood-"+strconv.Itoa(i)] = &sourceBudget{holders: 1}
	}
	limiter.mu.Unlock()
	c, err := limiter.AdmitEstablished("stranger")
	if err != nil {
		t.Fatalf("admitting: %v", err)
	}
	defer c.Close()
	if err := c.Share("stranger"); err == nil {
		t.Fatal("a full budget table tracked a source it had never seen")
	}
	if got := door.count(TransportCMAFIngest, RefusedBytes); got != 1 {
		t.Errorf("the %s counter reads %d, want the one refusal", RefusedBytes, got)
	}
	share("held").Close()
}

// TestARequestOverItsBudgetIsRefusedWhicheverReadCrossesIt: a refused read
// hands the parser nothing. It handed it the bytes it had read, and mp4ff reads
// a header with io.ReadFull, which drops an error that comes back with a full
// buffer, so a request whose budget ran out on a read that filled a header was
// served: 81 of the 585 rates below answered 200 before the fix, each a request
// over its budget, and every refused read after the first counted again.
func TestARequestOverItsBudgetIsRefusedWhicheverReadCrossesIt(t *testing.T) {
	body := fragmentStream(t)
	for rate := len(body) / 2; rate < len(body); rate++ {
		t.Run(strconv.Itoa(rate), func(t *testing.T) {
			door, refusals, clock := testDoor(t, CMAFIngestAuth{Mode: CMAFIngestAuthNone},
				Limits{BytesPerSecond: rate}, 0)
			testBranch(t, door, clock, "/live/ch1", "v1080")
			if got := post(t, door, "/live/ch1/v1080", body, nil).StatusCode; got != http.StatusTooManyRequests {
				t.Errorf("a %d-byte request on a %d-byte budget = %d, want %d",
					len(body), rate, got, http.StatusTooManyRequests)
			}
			if got := refusals.count(TransportCMAFIngest, RefusedBytes); got != 1 {
				t.Errorf("the %s counter reads %d for one refused request, want 1", RefusedBytes, got)
			}
		})
	}
}
