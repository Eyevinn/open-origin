package monitor

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/store"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// The resident ring and spill gauges per {channel, track} through a
// reconfiguration (dev-786, dev-748 decision (a)): they are the sum over every
// namespace the track has, at every completion, and the last namespace's
// release on a forgotten channel (dev-785) takes both away rather than freezing
// them.

// namespaces is the store's Reporter for the test below: Health itself, plus
// the last figure each namespace reported for the two resident gauges, kept per
// ConfigID — what the store knows and the scrape has to sum (dev-748 decision (a)).
type namespaces struct {
	*Health
	ring, disk map[api.TrackRef]int64
}

func (n *namespaces) Resident(ref api.TrackRef, segments int) {
	n.ring[ref] = int64(segments)
	n.Health.Resident(ref, segments)
}

func (n *namespaces) SpillResident(ref api.TrackRef, bytes int64) {
	n.disk[ref] = bytes
	n.Health.SpillResident(ref, bytes)
}

func (n *namespaces) Released(ref api.TrackRef) {
	delete(n.ring, ref)
	delete(n.disk, ref)
	n.Health.Released(ref)
}

func sum(byNamespace map[api.TrackRef]int64) (total int64) {
	for _, value := range byNamespace {
		total += value
	}
	return total
}

// gaugeOf is one {channel="ch-a",track="v0"} series' value in a scrape, and
// whether it is there at all.
func gaugeOf(t *testing.T, exported, family string) (int64, bool) {
	t.Helper()
	prefix := family + `{channel="ch-a",track="v0"} `
	for _, line := range strings.Split(exported, "\n") {
		if value, found := strings.CutPrefix(line, prefix); found {
			var n int64
			if _, err := fmt.Sscanf(value, "%d", &n); err != nil {
				t.Fatalf("%s: %v", line, err)
			}
			return n, true
		}
	}
	return 0, false
}

// TestTheResidentGaugesSumATracksNamespacesThroughAReconfiguration is dev-786. A
// SIGHUP that keeps a track's id leaves two namespaces under one {channel,
// track} for a window, the retired one ageing out while the live one fills, and
// each roll sweeps both. The two resident gauges are their sum, at every
// completion, so a memory or volume graph reads what the node holds. When the
// channel is then forgotten while its Configuration still declares the track —
// a failed or stopped channel (dev-785) — the last namespace's release takes both
// gauges with it rather than freezing them.
func TestTheResidentGaugesSumATracksNamespacesThroughAReconfiguration(t *testing.T) {
	const (
		d      = 2 * time.Second
		window = 60 * time.Second
	)
	grid := api.GridConfig{SegmentDuration: 2 * 90000, Timescale: 90000,
		FrameRate: api.Rational{Num: 25, Den: 1}, AvailabilityStart: time.Unix(0, 0).UTC()}
	retention := func(api.ChannelID) store.Retention {
		return store.Retention{Window: window, SegmentDuration: d}
	}
	for _, spilled := range []bool{false, true} {
		t.Run(map[bool]string{false: "ring", true: "spill"}[spilled], func(t *testing.T) {
			health := NewHealth(timing.NewScriptedClock(healthEpoch))
			health.Open("ch-a", []api.TrackID{"v0"}, nil, false)
			reporter := &namespaces{Health: health, ring: map[api.TrackRef]int64{}, disk: map[api.TrackRef]int64{}}
			options := store.Options{Retention: retention, Reporter: reporter}
			var spill *store.Spill
			if spilled {
				var err error
				spill, err = store.NewSpill(store.SpillOptions{Dir: t.TempDir(), Retention: retention, Reporter: reporter})
				if err != nil {
					t.Fatal(err)
				}
				options.WriteThrough = spill
			}
			memory := store.NewMemory(options)

			write := func(configID api.ConfigID, from, to int64, check bool) {
				t.Helper()
				if err := memory.RecordConfiguration("ch-a", api.ConfigurationOpened{
					ConfigID: configID, Grid: grid, Tracks: []api.TrackID{"v0"}}); err != nil {
					t.Fatal(err)
				}
				session, err := memory.OpenWrite(t.Context(), api.WriteScope{Channel: "ch-a", ConfigID: configID})
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = session.Close() }()
				wrong := 0
				for seg := from; seg < to; seg++ {
					if err := session.AppendChunk("v0", seg, []byte{byte(seg)}); err != nil {
						t.Fatal(err)
					}
					if err := session.CompleteSegment("v0", seg); err != nil {
						t.Fatal(err)
					}
					if !check {
						continue
					}
					if spill != nil {
						// A roll's commit lands off the sink goroutine (dev-2267).
						spill.Settle()
					}
					exported := scrape(t, health)
					ring, _ := gaugeOf(t, exported, "open_origin_partition_resident_segments")
					disk, _ := gaugeOf(t, exported, "open_origin_spill_resident_bytes")
					if ring != sum(reporter.ring) || disk != sum(reporter.disk) {
						wrong++
						t.Logf("segment %d: ring gauge %d, namespaces %v; disk gauge %d, namespaces %v",
							seg, ring, reporter.ring, disk, reporter.disk)
					}
				}
				if wrong > 0 {
					t.Errorf("the resident gauges are not the sum of the track's namespaces at %d of %d completions",
						wrong, to-from)
				}
			}
			write(1, 0, 30, false)
			write(2, 30, 75, true)

			// The channel fails and is forgotten while v0 is still declared.
			memory.Forget("ch-a")
			memory.SweepRemoved(time.Unix(0, 0).Add(75*d + 4*window))
			if len(reporter.ring) != 0 {
				t.Fatalf("the store released no namespace, so this proves nothing: %v", reporter.ring)
			}
			exported := scrape(t, health)
			for _, family := range []string{"open_origin_partition_resident_segments", "open_origin_spill_resident_bytes",
				"open_origin_partition_held_by_commit"} {
				if value, present := gaugeOf(t, exported, family); present {
					t.Errorf("%s outlived the release of the track's last namespace at %d", family, value)
				}
			}
		})
	}
}
