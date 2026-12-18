package preview

import (
	"sync"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// These are #534: SetLimits is what every generation's install calls, so it runs
// beside requests. A decode already running finishes under the budget it started
// with, and the swap is race-free (go test -race).

// TestADecodeInFlightFinishesOnTheBudgetItStartedWith moves the deadline to 1ms
// while a decode that takes tens of milliseconds is running under a 30s one. The
// decode is answered, and the work was handed the budget of its start.
func TestADecodeInFlightFinishesOnTheBudgetItStartedWith(t *testing.T) {
	inside, release := make(chan struct{}), make(chan struct{})
	finish := sync.OnceFunc(func() { close(release) })
	t.Cleanup(finish)

	var handed Budget
	var once sync.Once
	h := newHarness(t, func(_ *IDR, budget Budget) ([]byte, error) {
		once.Do(func() {
			handed = budget
			close(inside)
		})
		<-release
		return []byte("jpeg"), nil
	})
	h.SetLimits(0, Budget{Deadline: 30 * time.Second, MaxPixels: 1000})
	h.put("ch-a")

	answered := make(chan error, 1)
	go func() {
		_, err := h.JPEG(t.Context(), "ch-a")
		answered <- err
	}()
	<-inside

	h.SetLimits(0, Budget{Deadline: time.Millisecond, MaxPixels: 2000})
	h.clock.Advance(50 * time.Millisecond)
	finish()

	if err := <-answered; err != nil {
		t.Errorf("a decode started under a 30s deadline answered %v after the deadline moved to 1ms", err)
	}
	if handed.MaxPixels != 1000 || handed.Deadline != 30*time.Second {
		t.Errorf("the work was handed %+v, want the budget of its start", handed)
	}
}

// TestSetLimitsMovesTheNextRequestsBounds is the setter's half: a cadence set
// after a picture is cached judges that picture from then on, and zero values
// take the defaults.
func TestSetLimitsMovesTheNextRequestsBounds(t *testing.T) {
	h := newHarness(t, func(*IDR, Budget) ([]byte, error) { return []byte("jpeg"), nil })
	h.put("ch-a")
	if _, err := h.JPEG(t.Context(), "ch-a"); err != nil {
		t.Fatalf("the first decode: %v", err)
	}
	h.put("ch-a")
	h.clock.Advance(20 * time.Second)

	h.SetLimits(30*time.Second, Budget{})
	if _, err := h.JPEG(t.Context(), "ch-a"); err != nil || h.calls.Load() != 1 {
		t.Errorf("20s into a 30s cadence: error %v after %d decodes, want the cached picture after 1", err, h.calls.Load())
	}
	if got := h.limits.Load().budget; got != (Budget{}).withDefaults() {
		t.Errorf("SetLimits with a zero budget holds %+v, want the defaults", got)
	}

	h.SetLimits(0, Budget{})
	if _, err := h.JPEG(t.Context(), "ch-a"); err != nil || h.calls.Load() != 2 {
		t.Errorf("20s into the default 10s cadence: error %v after %d decodes, want a new decode", err, h.calls.Load())
	}
}

// TestSetLimitsBesideRequestsIsRaceFree is for the race detector: a reload's
// install and the preview path's requests, at once.
func TestSetLimitsBesideRequestsIsRaceFree(t *testing.T) {
	h := newHarness(t, func(*IDR, Budget) ([]byte, error) { return []byte("jpeg"), nil })
	var wg sync.WaitGroup
	for i := range 4 {
		channel := api.ChannelID(string(rune('a' + i)))
		wg.Go(func() {
			for range 50 {
				h.put(channel)
				_, _ = h.JPEG(t.Context(), channel)
				_ = h.Status(channel)
			}
		})
	}
	wg.Go(func() {
		for i := range 200 {
			h.SetLimits(time.Duration(i)*time.Millisecond, Budget{MaxPixels: 1000 + i})
		}
	})
	wg.Wait()
}
