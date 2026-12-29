package channel

import (
	"bytes"
	"encoding/binary"
	"io"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/monitor"
	"github.com/Eyevinn/open-origin/internal/testsupport"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// The conservation balance (dev-729, dev-764): every unit that enters a channel
// either reaches a published segment or is dropped on purpose and counted on
// open_origin_dropped_units_total under the edge of the stage that dropped it.
//
//	fed = published + Σ dropped_units over every edge
//
// Every fed unit carries a unique tag as its payload — nothing below the door
// reads a payload as media — so the stored segments say exactly which units were
// published. Each event shape is one subtest. A shape fails when the balance is
// off in either direction — more units fed than published and counted, or more
// counted than were left unpublished — and when a stored segment holds a tag
// that was never fed or holds one tag twice. The balance is net: a unit counted
// twice and a unit lost in the same shape cancel, and this test cannot see them.

var conservationMagic = []byte("FXPK")

// conservationTags hands out the tags, each tag's track, and which were fed.
type conservationTags struct {
	track map[uint32]api.TrackID
	fed   map[uint32]bool
}

func newConservationTags() *conservationTags {
	return &conservationTags{track: map[uint32]api.TrackID{}, fed: map[uint32]bool{}}
}

func (c *conservationTags) tag(track api.TrackID) []byte {
	tag := uint32(len(c.track) + 1)
	c.track[tag] = track
	return binary.BigEndian.AppendUint32(slices.Clone(conservationMagic), tag)
}

func (c *conservationTags) fixture(units []fixtureUnit) []fixtureUnit {
	out := slices.Clone(units)
	for i := range out {
		out[i].payload = c.tag(out[i].track)
	}
	return out
}

func (c *conservationTags) media(units []api.MediaUnit) []api.MediaUnit {
	out := slices.Clone(units)
	for i := range out {
		out[i].Payload = c.tag(out[i].TrackID)
	}
	return out
}

func tagOf(payload []byte) uint32 { return binary.BigEndian.Uint32(payload[len(conservationMagic):]) }

// send hands units to the running sink one at a time, recording each the stage
// took, and stops once Drain has returned — a refused channel stops taking them.
func (c *conservationTags) send(run *starvedRun, units []api.MediaUnit) {
	for _, unit := range units {
		select {
		case run.in <- unit:
			c.fed[tagOf(unit.Payload)] = true
		case err := <-run.drained:
			run.drained <- err
			return
		}
	}
}

func (c *conservationTags) sendFixture(run *starvedRun, units []fixtureUnit) {
	media := make([]api.MediaUnit, len(units))
	for i, unit := range units {
		media[i] = unit.mediaUnit(sinkEpoch)
	}
	c.send(run, media)
}

// settle waits until every fed unit has reached the sink or been dropped by the
// stage in front of it: the barrier feedPlaced is, for a feed some of which the
// stage drops.
func (c *conservationTags) settle(run *starvedRun) {
	run.t.Helper()
	for deadline := time.Now().Add(testsupport.WaitCap(run.t)); ; {
		reached := run.sink.Units() + int64(run.states.droppedOn("timing")+run.states.droppedOn("timing-reanchor"))
		if reached >= int64(len(c.fed)) || len(run.drained) > 0 {
			return
		}
		if !time.Now().Before(deadline) {
			run.t.Fatalf("%d of %d fed units reached the sink or a stage drop before the test's deadline",
				reached, len(c.fed))
		}
		time.Sleep(time.Millisecond)
	}
}

// published is every tag found in a stored segment of any Configuration the run
// opened, with how many times each was seen.
func (c *conservationTags) published(run *starvedRun) map[uint32]int {
	tracks := map[api.TrackID]bool{}
	for _, track := range c.track {
		tracks[track] = true
	}
	seen := map[uint32]int{}
	for config := api.ConfigID(1); config <= run.sink.ConfigID(); config++ {
		for track := range tracks {
			ref := api.TrackRef{Channel: "ch-a", ConfigID: config, Track: track}
			for _, seg := range run.segments.SegmentNumbers(ref) {
				r, size, err := run.segments.Read(ref, seg)
				if err != nil {
					continue
				}
				body, _ := io.ReadAll(io.NewSectionReader(r, 0, size))
				for {
					at := bytes.Index(body, conservationMagic)
					if at < 0 || at+len(conservationMagic)+4 > len(body) {
						break
					}
					seen[tagOf(body[at:])]++
					body = body[at+len(conservationMagic)+4:]
				}
			}
		}
	}
	return seen
}

// balance asserts the balance of a run whose Drain has returned. The context is
// cancelled first,
// so a unit the anchoring stage still held when Drain returned is counted where
// the stage drops it; the balance is then read until it holds or a barrier
// passes, since the stage counts on its own goroutine.
func (c *conservationTags) balance(run *starvedRun) {
	run.t.Helper()
	run.cancel()
	if len(c.fed) == 0 {
		run.t.Fatal("the stage took no unit, so the balance would hold of nothing")
	}

	var (
		seen                               map[uint32]int
		dropped                            map[string]int
		published, droppedAll, unaccounted int
	)
	for deadline := time.Now().Add(testsupport.WaitCap(run.t)); ; {
		seen, dropped, published, droppedAll = c.published(run), map[string]int{}, 0, 0
		for _, edge := range monitor.AllEdges() {
			if n := run.states.droppedOn(edge); n != 0 {
				dropped[edge] = n
				droppedAll += n
			}
		}
		for tag := range seen {
			if c.fed[tag] {
				published++
			}
		}
		unaccounted = len(c.fed) - published - droppedAll
		if unaccounted == 0 || !time.Now().Before(deadline) {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	for _, tag := range slices.Sorted(maps.Keys(seen)) {
		if !c.fed[tag] {
			run.t.Errorf("a stored segment holds tag %d, which was never fed", tag)
		}
		if seen[tag] > 1 {
			run.t.Errorf("tag %d is published %d times", tag, seen[tag])
		}
	}
	if unaccounted != 0 {
		unpublished := map[api.TrackID]int{}
		for tag := range c.fed {
			if seen[tag] == 0 {
				unpublished[c.track[tag]]++
			}
		}
		run.t.Errorf("fed %d units, published %d, dropped %v: %d neither published nor counted "+
			"(negative: counted twice); not published, by track: %v",
			len(c.fed), published, dropped, unaccounted, unpublished)
	}
}

func TestEveryFedUnitIsPublishedOrCounted(t *testing.T) {
	t.Parallel()
	single := func(o *SinkOptions) { o.Tracks = declaredFixtureTracks() }

	t.Run("plain ladder", func(t *testing.T) {
		c := newConservationTags()
		run := startLadder(t)
		c.sendFixture(run, c.fixture(ladderFixture(readFixture(t))))
		_ = run.stop()
		c.balance(run)
	})

	t.Run("join mid-GOP, the stream ends before the Configuration opens", func(t *testing.T) {
		c := newConservationTags()
		_, after := splitAtArrival(ladderFixture(readFixture(t)), 700*time.Millisecond)
		run := startLadder(t)
		c.sendFixture(run, c.fixture(after))
		_ = run.stop()
		c.balance(run)
	})

	t.Run("live paced, stream end", func(t *testing.T) {
		c := newConservationTags()
		units := c.fixture(ladderFixture(readFixture(t)))
		for _, unit := range units {
			c.fed[tagOf(unit.payload)] = true
		}
		run := startLadderWith(t, func(o *SinkOptions) { o.Live = true })
		run.feedPaced(units)
		_ = run.stop()
		c.balance(run)
	})

	t.Run("filler return after 20s", func(t *testing.T) {
		const outage = 20 * time.Second
		c := newConservationTags()
		first := c.fixture(ladderFixture(readFixture(t)))
		second := c.fixture(afterOutage(ladderFixture(readFixture(t)), outage))
		run := startFilledLadder(t)
		c.sendFixture(run, first)
		c.settle(run)
		run.starve(outage)
		c.sendFixture(run, second)
		c.settle(run)
		run.starve(2 * sinkSegment)
		_ = run.stop()
		c.balance(run)
	})

	t.Run("damaged capture (GEN-8)", func(t *testing.T) {
		c := newConservationTags()
		run := startLadderWith(t, single)
		c.sendFixture(run, c.fixture(readFixtureFile(t, "testdata/units-damaged.fixture")))
		_ = run.stop()
		c.balance(run)
	})

	t.Run("graceful stop mid-position", func(t *testing.T) {
		c := newConservationTags()
		run, graceful := startStoppableLadder(t, func(*SinkOptions) {})
		before, after := splitAtArrival(c.fixture(ladderFixture(readFixture(t))), midPosition)
		c.sendFixture(run, before)
		c.settle(run)
		close(graceful)
		c.sendFixture(run, after)
		_ = run.awaitDrain()
		c.balance(run)
	})

	t.Run("cancelled mid-stream", func(t *testing.T) {
		c := newConservationTags()
		run := startLadder(t)
		before, _ := splitAtArrival(c.fixture(ladderFixture(readFixture(t))), midPosition)
		c.sendFixture(run, before)
		c.settle(run)
		run.cancel()
		<-run.drained
		c.balance(run)
	})

	// A declared track that never states its parameter sets: three captures back
	// to back, so the start grace expires with media still arriving.
	withoutAudioSets := func(t *testing.T) []fixtureUnit {
		var units []fixtureUnit
		for k := range 3 {
			units = append(units, afterOutage(ladderFixture(readFixture(t)), time.Duration(k)*6*time.Second)...)
		}
		for i := range units {
			if units[i].track == "a-main" {
				units[i].paramSets = nil
			}
		}
		return units
	}

	t.Run("degraded start, a track never described", func(t *testing.T) {
		c := newConservationTags()
		run := startLadderWith(t, func(o *SinkOptions) { o.StartPolicy = startPolicyDegraded })
		c.sendFixture(run, c.fixture(withoutAudioSets(t)))
		_ = run.stop()
		c.balance(run)
		// The balance holds whichever edge counts a drop, so the edge is read
		// on its own (dev-1167 C4): the undescribed track's units are the sink's
		// (sink.go's absent branch, dev-764), every one of them, as the runbook's
		// A28 reading of edge="sink" says.
		fedAbsent := 0
		for tag := range c.fed {
			if c.track[tag] == "a-main" {
				fedAbsent++
			}
		}
		if onSink := run.states.droppedOnTracks(monitor.EdgeSink)["a-main"]; fedAbsent == 0 || onSink != fedAbsent {
			t.Errorf("a-main: %d units fed, %d dropped on edge=%q; an undescribed track's units are all the sink's",
				fedAbsent, onSink, monitor.EdgeSink)
		}
		// The runbook's reading of the sink count: it climbs beside
		// open_origin_track_missing = 1 for the track it is dropping.
		var flags []bool
		for _, flag := range run.states.missing {
			if flag.track == "a-main" {
				flags = append(flags, flag.missing)
			}
		}
		if len(flags) == 0 || slices.Contains(flags, false) {
			t.Errorf("a-main's track_missing went %v; the track was never described, so it is missing throughout", flags)
		}
	})

	t.Run("strict start refused", func(t *testing.T) {
		c := newConservationTags()
		run := startLadderWith(t, func(o *SinkOptions) { o.StartPolicy = startPolicyStrict })
		c.sendFixture(run, c.fixture(withoutAudioSets(t)))
		if err := run.stop(); err == nil {
			t.Fatal("a strict start with a declared track never described drained without a refusal")
		}
		c.balance(run)
	})

	generated := []struct {
		name  string
		units func() []api.MediaUnit
		live  bool
	}{
		{"encoder restart", func() []api.MediaUnit { return restartUnits(sinkEpoch, 100, nil) }, false},
		{"restart mid-GOP", func() []api.MediaUnit { return restartUnits(sinkEpoch, 105, nil) }, false},
		{"resolution change", func() []api.MediaUnit { return reconfigureUnits(sinkEpoch) }, false},
		{"reconfigure inside the opening cell", func() []api.MediaUnit { return reconfigureInsideTheOpeningCell(sinkEpoch) }, false},
		{"reconfigure then recover", func() []api.MediaUnit { return reconfigureThenRecover(sinkEpoch) }, false},
		{"frame-rate change", func() []api.MediaUnit { return rerateUnits(sinkEpoch) }, false},
		{"restart after outage", func() []api.MediaUnit { return restartAfterOutage(sinkEpoch, 100, 50, reconfAudioStep) }, false},
		// An encoder down for 0.2 s inside a position: the new run's anchor snaps
		// down to the cell its IDR arrived in, so its first audio decodes behind
		// the old run's held frame and the packager drops it (dev-264, dev-765).
		{"quick restart inside a position", func() []api.MediaUnit { return restartAfterOutage(sinkEpoch, 105, 5, 0) }, false},
		{"burst then restart, paced", func() []api.MediaUnit {
			return burstThenRestart(sinkEpoch, burstRestart, burstFactor)
		}, true},
		// Unpaced, the resumed units reach the packager for positions already
		// settled, and it refuses each there (dev-869).
		{"burst then restart, unpaced", func() []api.MediaUnit {
			return burstThenRestart(sinkEpoch, burstRestart, burstFactor)
		}, false},
	}
	for _, g := range generated {
		t.Run(g.name, func(t *testing.T) {
			c := newConservationTags()
			run := startLadderWith(t, func(o *SinkOptions) { single(o); o.Live = g.live })
			c.send(run, c.media(g.units()))
			_ = run.stop()
			c.balance(run)
		})
	}
}
