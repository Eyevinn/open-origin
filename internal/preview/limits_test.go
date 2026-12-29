package preview

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// These are dev-534: SetLimits is what every generation's install calls, so it runs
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
	h.SetLimits(defaultCadence, Budget{Deadline: 30 * time.Second, MaxPixels: 1000})
	h.put("ch-a")

	answered := make(chan error, 1)
	go func() {
		_, err := h.JPEG(t.Context(), "ch-a")
		answered <- err
	}()
	<-inside

	h.SetLimits(defaultCadence, Budget{Deadline: time.Millisecond, MaxPixels: 2000})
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
// after a picture is cached judges that picture from then on.
func TestSetLimitsMovesTheNextRequestsBounds(t *testing.T) {
	h := newHarness(t, func(*IDR, Budget) ([]byte, error) { return []byte("jpeg"), nil })
	h.put("ch-a")
	if _, err := h.JPEG(t.Context(), "ch-a"); err != nil {
		t.Fatalf("the first decode: %v", err)
	}
	h.put("ch-a")
	h.clock.Advance(20 * time.Second)

	h.SetLimits(30*time.Second, defaultBudget())
	if _, err := h.JPEG(t.Context(), "ch-a"); err != nil || h.calls.Load() != 1 {
		t.Errorf("20s into a 30s cadence: error %v after %d decodes, want the cached picture after 1", err, h.calls.Load())
	}

	h.SetLimits(defaultCadence, defaultBudget())
	if _, err := h.JPEG(t.Context(), "ch-a"); err != nil || h.calls.Load() != 2 {
		t.Errorf("20s into a 10s cadence: error %v after %d decodes, want a new decode", err, h.calls.Load())
	}
}

// TestAZeroBoundIsRefused is dev-2675: none of the three bounds has a value that
// means "no limit", and a zero cadence would make every request a decode, so a
// zero is a caller that passed no preview block. New and a reload's SetLimits
// refuse it rather than fill in a default.
func TestAZeroBoundIsRefused(t *testing.T) {
	for name, build := range map[string]func(){
		"cadence": func() { New(Options{Cells: NewCells(), Budget: defaultBudget()}) },
		"deadline": func() {
			New(Options{Cells: NewCells(), Cadence: defaultCadence, Budget: Budget{MaxPixels: defaultMaxPixels}})
		},
		"maxPixels": func() {
			New(Options{Cells: NewCells(), Cadence: defaultCadence, Budget: defaultBudget()}).
				SetLimits(defaultCadence, Budget{Deadline: defaultDeadline})
		},
	} {
		t.Run(name, func(t *testing.T) {
			defer func() {
				if got := fmt.Sprint(recover()); !strings.Contains(got, "must all be positive") {
					t.Errorf("a zero %s panicked with %q, want the refusal of a bound that is not positive", name, got)
				}
			}()
			build()
		})
	}
}

// TestASideNoBudgetCoversIsRefusedByThatBound is dev-2675: 16888 is a side HEVC
// level 6.2 reaches, so the refusal names the bound fits applies, the side of
// the largest preview.maxPixels, rather than saying no level reaches it.
func TestASideNoBudgetCoversIsRefusedByThatBound(t *testing.T) {
	err := Budget{Deadline: defaultDeadline, MaxPixels: 16384 * 16384}.fits(16888, 16)
	var failure *Failure
	if !errors.As(err, &failure) || failure.Reason != ReasonBudget || !strings.Contains(err.Error(), "preview.maxPixels") {
		t.Errorf("a 16888x16 picture answered %v, want the budget's refusal naming preview.maxPixels", err)
	}
}

// defaultCadence, defaultDeadline and defaultMaxPixels are defaults.cue's
// preview block (budget.go says why they are these numbers), the values this
// package's tests build their decoders with.
const (
	defaultCadence   = 10 * time.Second
	defaultDeadline  = 2 * time.Second
	defaultMaxPixels = 4096 * 2176
)

// defaultBudget is defaults.cue's preview budget.
func defaultBudget() Budget { return Budget{Deadline: defaultDeadline, MaxPixels: defaultMaxPixels} }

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
			h.SetLimits(time.Duration(i+1)*time.Millisecond, Budget{Deadline: time.Second, MaxPixels: 1000 + i})
		}
	})
	wg.Wait()
}
