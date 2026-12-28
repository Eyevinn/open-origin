package ingest

import (
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/ingest/inputclock"
	"github.com/Eyevinn/open-origin/internal/loss"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// The follower and the redundancy arbiter on an hls-program-date-time channel's
// clock. The clock's own arithmetic is held by inputclock's frontier_test.go,
// and the sink that reads it by internal/channel's.

// Every instant is scripted, on inputclock's own tests' grid: d = 2 s, the
// playlist's T = 2 s and the window 60 s, so the cap is min(3·T, window − 2·d)
// = 6 s and a track's edge stops counting 12 s after it.
const (
	edgeD      = 2 * time.Second
	edgeTarget = 2 * time.Second
	edgeWindow = 60 * time.Second
)

// edgeEpoch is a grid boundary, so position p starts at edgeEpoch + p·d.
var edgeEpoch = time.Unix(1_800_000_000, 0).UTC()

func edgeAt(position int64) time.Time { return edgeEpoch.Add(time.Duration(position) * edgeD) }

// TestEachInputsClocksAreItsViewsOfTheChannels is withPDTOf's half of the
// carrying rule (#1342, #2265): an input is built with a view of the channel's
// clocks and never with the clocks, so a standby's listing and a standby's queue
// move neither, and those of the input that carries the channel move both.
func TestEachInputsClocksAreItsViewsOfTheChannels(t *testing.T) {
	for _, standby := range []bool{false, true} {
		frontier, arrivals := inputclock.NewFrontier(edgeWindow, edgeD), inputclock.NewArrivals(edgeWindow, edgeD)
		input := CompositeOptions{Frontier: frontier, Arrivals: arrivals}.
			withPDTOf(InputSpec{Name: "a", Standby: standby}, &atomic.Pointer[arbiter]{})
		if input.Frontier == frontier || input.Arrivals == arrivals {
			t.Fatalf("standby %v: the input is built with the channel's own clock", standby)
		}
		at, want := edgeAt(8), 3*edgeD
		if standby {
			want = 0
		}
		input.Frontier.Listed("v", edgeAt(5), edgeTarget, at)
		if lag := frontier.Lag(at); lag != want {
			t.Errorf("standby %v: its listing 3·d behind left the channel's clock %v behind, want %v", standby, lag, want)
		}
		input.Arrivals.Await(func() (time.Duration, bool) { return 3 * edgeD, true })
		if lag := at.Sub(arrivals.At(at)); lag != want {
			t.Errorf("standby %v: its datagram 3·d in a queue left the channel's clock %v behind, want %v", standby, lag, want)
		}
	}
	none := CompositeOptions{}.withPDTOf(InputSpec{Name: "a"}, &atomic.Pointer[arbiter]{})
	if none.Frontier != nil || none.Arrivals != nil {
		t.Error("an input of a channel with neither clock is built with one")
	}
}

// edgeScript is an origin as the clock sees it: one segment per d, listed
// listing after its end, its PDT stepped back by two segments from stepAt on,
// and nothing listed in [silentFrom, silentTo) — an origin that went away and
// came back, its first segment back listed returnLate later than the rest.
type edgeScript struct {
	listing, returnLate          time.Duration
	stepAt, silentFrom, silentTo int64
	last                         int64
}

// position is the grid position a sequence lands on: its PDT over d.
func (s edgeScript) position(sequence int64) int64 {
	if sequence >= s.stepAt {
		return sequence - 2
	}
	return sequence
}

// listedAt is when a sequence first appears in the playlist.
func (s edgeScript) listedAt(sequence int64) time.Time {
	if sequence == s.silentTo {
		return edgeAt(sequence + 1).Add(s.listing + s.returnLate)
	}
	return edgeAt(sequence + 1).Add(s.listing)
}

func (s edgeScript) silent(sequence int64) bool {
	return sequence >= s.silentFrom && sequence < s.silentTo
}

// newestAt is the newest sequence the playlist lists at t, or -1.
func (s edgeScript) newestAt(t time.Time) int64 {
	newest := int64(-1)
	for sequence := int64(0); sequence <= s.last; sequence++ {
		if !s.silent(sequence) && !s.listedAt(sequence).After(t) {
			newest = sequence
		}
	}
	return newest
}

// edgeVerdicts is what one node made of every position: produced from media,
// filled, or concluded with nothing in it by the backstop.
type edgeVerdicts struct{ produced, filled, missing []int64 }

// judgeScript runs one node over the script: a follower polling every T/2 from
// phase, fetching each new segment in fetch and judging it against its own
// deadline (follower.deadline, on the listings' lag), and a sink ticking every
// d/2 from tick that concludes every position its view has passed by the
// grace: filled when the fill has the channel, which it takes once the media
// has been silent for the 2·d loss timeout on the view, or when the fill held
// it until media came back above it (the fill writes before the backstop
// reads, GEN-4); missed otherwise. The generator's own earlier fill of the
// position the clock is in is left out: whether it beats a fetch is a race the
// wall clock has too. It is
// the follower, the sink's fill and backstop and the packager's
// settled-position rule, reduced to their clocks.
func judgeScript(s edgeScript, phase, tick, fetch time.Duration) edgeVerdicts {
	f := inputclock.NewFrontier(edgeWindow, edgeD)
	view := f.View()
	fl := &follower{track: "v", s: &hlsSession{grid: int64(edgeD/time.Second) * deliveredTimescale,
		branch: &branch{options: CompositeOptions{Frontier: f}}}}
	type arrival struct {
		at, deadline time.Time
		position     int64
	}
	var pending []arrival
	var seen time.Time // the newest media's stamp on the view, for the loss timeout
	// lost is whether the fill has the channel: set once the media has been
	// silent for the loss timeout, cleared by the media's return, which leaves
	// the fill every position below it (filledTo).
	lost, filledTo := false, int64(-1)
	fetched, through, expected := int64(-1), int64(-1), int64(-1)
	produced, filled, missing := map[int64]bool{}, map[int64]bool{}, map[int64]bool{}
	end := s.listedAt(s.last).Add(20 * time.Second)
	for now := edgeEpoch; now.Before(end); now = now.Add(10 * time.Millisecond) {
		since := now.Sub(edgeEpoch)
		if since >= phase && (since-phase)%(edgeTarget/2) == 0 {
			if newest := s.newestAt(now); newest >= 0 {
				f.Listed("v", edgeAt(s.position(newest)+1), edgeTarget, now)
				if fetched < 0 {
					fetched = newest - 1 // joins at the newest listed segment
				}
				for sequence := fetched + 1; sequence <= newest; sequence++ {
					if s.silent(sequence) {
						continue
					}
					p := s.position(sequence)
					pending = append(pending, arrival{at: now.Add(fetch),
						deadline: fl.deadline(edgeAt(p), edgeD, now), position: p})
				}
				fetched = newest
			}
		}
		for len(pending) > 0 && !pending[0].at.After(now) {
			a := pending[0]
			pending = pending[1:]
			switch {
			case a.position <= through: // a repeat, dropped by the follower
			case a.at.After(a.deadline): // late, dropped by the follower
			case expected >= 0 && a.position < expected: // already concluded: the packager refuses it
			default:
				produced[a.position], through = true, a.position
				if expected < 0 {
					expected = a.position
				}
				seen = view.At(a.at)
				if lost {
					lost, filledTo = false, a.position
				}
				view.Handed("v", edgeAt(a.position+1), a.at)
			}
		}
		if expected >= 0 && since >= tick && (since-tick)%(edgeD/2) == 0 {
			at := view.At(now)
			lost = lost || at.Sub(seen) >= 2*edgeD
			for !edgeAt(expected + 3).After(at) {
				switch {
				case produced[expected]:
				case lost || expected < filledTo:
					filled[expected] = true
				default:
					missing[expected] = true
				}
				expected++
			}
		}
	}
	keys := func(set map[int64]bool) []int64 {
		out := slices.Collect(maps.Keys(set))
		slices.Sort(out)
		return out
	}
	return edgeVerdicts{produced: keys(produced), filled: keys(filled), missing: keys(missing)}
}

// TestTwoNodesAtDifferentPollPhasesJudgeEveryPositionAlike is the owed proof of
// the design's SC2 claim (§2 of its review): the clock carries per-node state,
// the instant each node first listed an edge, and two nodes polling one origin
// at different phases must still produce, fill and miss the same positions
// across a backward step of two and an outage.
//
// The rows are where per-node state could show. An outage past the fallback.
// And one whose origin returns between the two nodes' fallbacks as they would
// stand if the fallback were taken from when each node first listed the edge
// (node b's first listing is 0.27 s before a's, and the return is listed
// 0.5 s off its cadence, after b's would-be fallback and before a's poll): one
// node then fills over the return and the other plays it. Taken from the edge
// against the wall clock (B5), both nodes fall back at the same instant, after
// both have listed the return.
//
// A segment's own slack is the same on every node by construction: its
// deadline is moved by the lag at the poll that listed it, so a later poll
// moves the deadline and the arrival alike.
func TestTwoNodesAtDifferentPollPhasesJudgeEveryPositionAlike(t *testing.T) {
	for _, row := range []struct {
		name   string
		script edgeScript
	}{
		{"an outage past the fallback",
			edgeScript{listing: 300 * time.Millisecond, stepAt: 12, silentFrom: 22, silentTo: 34, last: 44}},
		{"a return between the nodes' first-listed fallbacks",
			edgeScript{listing: 300 * time.Millisecond, returnLate: 500 * time.Millisecond,
				stepAt: 12, silentFrom: 22, silentTo: 24, last: 44}},
	} {
		t.Run(row.name, func(t *testing.T) {
			script := row.script
			a := judgeScript(script, 0, 250*time.Millisecond, 120*time.Millisecond)
			b := judgeScript(script, 730*time.Millisecond, 600*time.Millisecond, 340*time.Millisecond)

			// From where the two nodes have both joined (a segment apart at most)
			// to the script's last position: past it the origin is gone for good,
			// and how much of that each node has concluded by the end of the run
			// is only when it stopped.
			from, to := int64(4), script.position(script.last)
			trim := func(positions []int64) []int64 {
				return slices.DeleteFunc(slices.Clone(positions), func(p int64) bool { return p < from || p > to })
			}
			for _, verdict := range []struct {
				name string
				a, b []int64
			}{{"produced", a.produced, b.produced}, {"filled", a.filled, b.filled}, {"missed", a.missing, b.missing}} {
				if fmt.Sprint(trim(verdict.a)) != fmt.Sprint(trim(verdict.b)) {
					t.Errorf("the nodes %s different positions:\n  a %v\n  b %v", verdict.name,
						trim(verdict.a), trim(verdict.b))
				}
			}
			// And the step itself costs nothing: every position before the
			// outage is produced, the two repeats are dropped as overlap and the
			// channel resumes; the outage is filled, never missed.
			for p := from; p < script.position(script.silentFrom); p++ {
				if !slices.Contains(a.produced, p) {
					t.Errorf("position %d, before the outage, was not produced across the backward step: %v",
						p, a.produced)
				}
			}
			if len(trim(a.missing)) > 0 {
				t.Errorf("node a missed %v, want every position produced or filled", trim(a.missing))
			}
		})
	}
}

// TestASteppedLegIsNotFailedOverOnTheRepeatsItDropped is B3 of the design's
// review: the redundancy arbiter judges its legs' silence on the channel's
// clock. A backward step of 2 on the active leg leaves it silent for 3·d on the
// wall clock, while its follower drops the two repeats; on the wall clock that
// is past the 2.5·d silence and the 2·d loss timeout and the channel fails over
// to a standby with nothing wrong. On the channel's clock the leg is quiet for d,
// and the origin's forward step after it fails nothing over either.
func TestASteppedLegIsNotFailedOverOnTheRepeatsItDropped(t *testing.T) {
	for _, row := range []struct {
		name     string
		frontier bool
		switched bool
	}{
		{"on the channel's clock", true, false},
		{"on the wall clock (the base)", false, true},
	} {
		t.Run(row.name, func(t *testing.T) {
			clock := timing.NewScriptedClock(edgeAt(100))
			var frontier *inputclock.Frontier
			if row.frontier {
				frontier = inputclock.NewFrontier(edgeWindow, edgeD)
			}
			events := make(chan api.SourceEvent, 64)
			a := newArbiter(CompositeOptions{
				Inputs: []InputSpec{{Name: "main"}, {Name: "backup", Standby: true}},
				Clock:  clock,
				Redundancy: Redundancy{Loss: loss.Policy{LossTimeout: 2 * edgeD, Hysteresis: 3 * edgeD,
					Silence: 5 * edgeD / 2}},
				Frontier: frontier,
			}, events, slog.New(slog.DiscardHandler))
			// unit is one whole segment's last unit for position p, arriving now.
			unit := func(p int64) api.MediaUnit {
				ticks := edgeAt(p+1).Unix() * deliveredTimescale
				return api.MediaUnit{TrackID: "v", DTS: ticks - 3600, Duration: 3600, ArrivalTS: clock.Now()}
			}
			// step is one segment: half a segment of nothing but the branch's
			// heartbeat, then the listing and each leg's unit. main is the
			// position main delivers, or -1 for a repeat its follower dropped.
			step := func(listed, main, backup int64) {
				clock.Advance(edgeD / 2)
				a.observed("", api.SourceEvent{Kind: api.SourceHeartbeat, At: clock.Now()})
				clock.Advance(edgeD / 2)
				frontier.Listed("v", edgeAt(listed+1), edgeTarget, clock.Now())
				if main >= 0 {
					a.saw("main", unit(main))
				}
				a.saw("backup", unit(backup))
				a.observed("", api.SourceEvent{Kind: api.SourceHeartbeat, At: clock.Now()})
			}
			for p := int64(100); p < 106; p++ {
				step(p, p, p)
			}
			// The backward step of 2: the next two segments repeat positions 104
			// and 105, which the follower drops; the third lands on 106. The
			// standby's origin did not step.
			step(104, -1, 106)
			step(105, -1, 107)
			for p := int64(106); p < 112; p++ {
				step(p, p, p+2)
			}
			// Then the origin's forward step of 2: main's next segment lands on
			// 114, listed on time, and the standby's own segment is in before
			// main's stepped body is fetched. The arbiter's view waits for that
			// body (B1), so the leg is not silent on a clock its media has not
			// reached.
			clock.Advance(edgeD / 2)
			a.observed("", api.SourceEvent{Kind: api.SourceHeartbeat, At: clock.Now()})
			clock.Advance(edgeD / 2)
			frontier.Listed("v", edgeAt(115), edgeTarget, clock.Now())
			a.saw("backup", unit(114))
			clock.Advance(500 * time.Millisecond)
			a.observed("", api.SourceEvent{Kind: api.SourceHeartbeat, At: clock.Now()})
			a.saw("main", unit(114))
			a.observed("", api.SourceEvent{Kind: api.SourceHeartbeat, At: clock.Now()})
			switched := false
			for len(events) > 0 {
				if event := <-events; event.Kind == api.SourceSwitched {
					switched = true
				}
			}
			if switched != row.switched {
				t.Errorf("the channel switched: %v, want %v", switched, row.switched)
			}
		})
	}
}
