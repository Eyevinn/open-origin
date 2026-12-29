package main

import (
	"log/slog"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/config"
	"github.com/Eyevinn/open-origin/internal/monitor"
	"github.com/Eyevinn/open-origin/internal/testsupport"
	"github.com/Eyevinn/open-origin/internal/timeline"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// boundTier is heldTier with its SealBound derived as a spill's is: the
// slowest commit times the packs to seal, never below the floor.
type boundTier struct {
	*heldTier
	perPack time.Duration
	packs   int
}

func (b boundTier) SealBound(floor time.Duration) (time.Duration, time.Duration, int) {
	return max(floor, b.perPack*time.Duration(b.packs)), b.perPack, b.packs
}

// TestATakeoverSealSaysWhereItsBoundCameFrom is dev-2359's seal line on a
// takeover that sealed (dev-2442): the INFO line before the seal is sent says the
// bound and the commit cost, the packs and the drain timeout it came from.
// The bound is the drain timeout when the packs cost less (dev-2462): the
// takeover passes its drain timeout to SealBound as the floor.
func TestATakeoverSealSaysWhereItsBoundCameFrom(t *testing.T) {
	for _, c := range []struct {
		packs int
		want  string
	}{
		{15, "bound=7.5s commit_cost=500ms packs_to_seal=15 drain_timeout=1s"},
		{1, "bound=1s commit_cost=500ms packs_to_seal=1 drain_timeout=1s"},
	} {
		t.Run(strconv.Itoa(c.packs)+"packs", func(t *testing.T) {
			cfg := handoffConfig(t, "news")
			cfg.Listeners.DrainTimeout = config.Duration(time.Second)
			// The configured input is not the one carrying, so the gate has no track
			// to compare and agrees at once (dev-2313).
			health := monitor.NewHealth(timing.SystemClock{})
			health.Open("news", []api.TrackID{newsTrack.Track}, []string{"in", "backup"}, false).InputActive("in", false)
			listeners, served := bindAnswering(t, cfg, "running")
			t.Cleanup(func() { stopServing(t, listeners, served) })
			logs := &lockedLog{}
			tier := boundTier{heldTier: newHeldTier(), perPack: 500 * time.Millisecond, packs: c.packs}
			t.Cleanup(serveHandoff(cfg, slog.New(slog.NewTextHandler(logs, nil)), listeners, timeline.New(),
				config.NewStore(cfg), timing.SystemClock{}, health, nil, tier, make(chan answeredTakeover), nil))
			stoppedTaker(t, cfg)

			const msg = `level=INFO msg="sealed for the process taking this node over`
			var line string
			for deadline := time.Now().Add(testsupport.WaitCap(t)); line == ""; time.Sleep(time.Millisecond) {
				for l := range strings.Lines(logs.String()) {
					if strings.Contains(l, msg) {
						line = l
					}
				}
				if line == "" && time.Now().After(deadline) {
					t.Fatalf("the running node never logged its seal:\n%s", logs)
				}
			}
			if !strings.Contains(line, c.want) {
				t.Errorf("the seal's INFO line does not say where its bound came from (%q):\n%s", c.want, line)
			}
		})
	}
}
