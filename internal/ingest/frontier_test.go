package ingest

import (
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/loss"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// ingest.Frontier, the origin-edge clock of an hls-program-date-time channel.
// internal/channel's frontier_test.go (same basename) proves the sink that
// reads it.

// The channel clock's own arithmetic (#1342), with every instant scripted. The
// grid is d = 2 s, the playlist's T = 2 s and the window 60 s, so the cap is
// min(3·T, window − 2·d) = 6 s and a track's edge stops counting 12 s after it.
const (
	edgeD      = 2 * time.Second
	edgeTarget = 2 * time.Second
	edgeWindow = 60 * time.Second
)

// edgeEpoch is a grid boundary, so position p starts at edgeEpoch + p·d.
var edgeEpoch = time.Unix(1_800_000_000, 0).UTC()

func edgeAt(position int64) time.Time { return edgeEpoch.Add(time.Duration(position) * edgeD) }

// TestAFrontierWithNothingCountingIsTheWallClock is what every other
// transport, and this one before its first load, is judged on: no Frontier, a
// Frontier nothing was listed to, and a view of either all read the wall clock.
func TestAFrontierWithNothingCountingIsTheWallClock(t *testing.T) {
	now := edgeAt(10)
	var none *Frontier
	if got := none.View().At(now); !got.Equal(now) {
		t.Errorf("a nil Frontier reads %v at %v, want the wall clock", got, now)
	}
	if lag := none.Lag(now); lag != 0 {
		t.Errorf("a nil Frontier lags %v, want none", lag)
	}
	empty := NewFrontier(edgeWindow, edgeD)
	if got := empty.View().At(now); !got.Equal(now) {
		t.Errorf("a Frontier nothing was listed to reads %v at %v, want the wall clock", got, now)
	}
}

// TestTheFrontierExtrapolatesAnEdgeFromWhenItWasFirstListed is the clock's
// rule: the newest listed edge plus the time since it was first listed, so a
// playlist that stopped moving is extrapolated one d per d rather than frozen,
// and a load that lists the same edge again moves nothing.
func TestTheFrontierExtrapolatesAnEdgeFromWhenItWasFirstListed(t *testing.T) {
	f := NewFrontier(edgeWindow, edgeD)
	listedAt := edgeAt(10).Add(700 * time.Millisecond)
	f.Listed("v", edgeAt(10), edgeTarget, listedAt)
	f.Listed("v", edgeAt(10), edgeTarget, listedAt.Add(time.Second)) // the same edge, a load later
	view := f.View()
	for _, after := range []time.Duration{0, time.Second, 3 * time.Second} {
		want := edgeAt(10).Add(after)
		if got := view.At(listedAt.Add(after)); !got.Equal(want) {
			t.Errorf("%v after the listing the clock reads %v, want %v", after, got, want)
		}
		if lag := f.Lag(listedAt.Add(after)); lag != 700*time.Millisecond {
			t.Errorf("%v after the listing the lag is %v, want the listing's 700ms", after, lag)
		}
	}
}

// TestTheFrontierIsNeverAheadOfTheWallClockNorMoreThanTheCapBehind is the
// clamp: an origin whose PDT runs ahead is judged on the wall clock, as before,
// and one standing further behind than min(3·T, window − 2·d) at that cap.
func TestTheFrontierIsNeverAheadOfTheWallClockNorMoreThanTheCapBehind(t *testing.T) {
	now := edgeAt(20)
	ahead := NewFrontier(edgeWindow, edgeD)
	ahead.Listed("v", now.Add(3*time.Second), edgeTarget, now)
	if got := ahead.View().At(now); !got.Equal(now) {
		t.Errorf("an origin 3s ahead reads %v, want the wall clock %v", got, now)
	}
	for _, row := range []struct {
		name   string
		window time.Duration
		want   time.Duration
	}{
		{"3·T binds", edgeWindow, 3 * edgeTarget},
		{"window − 2·d binds", 9 * time.Second, 9*time.Second - 2*edgeD},
	} {
		behind := NewFrontier(row.window, edgeD)
		behind.Listed("v", now.Add(-10*time.Second), edgeTarget, now)
		if lag := now.Sub(behind.View().At(now)); lag != row.want {
			t.Errorf("%s: an origin 10s behind is judged %v behind, want the cap %v", row.name, lag, row.want)
		}
		if lag := behind.Lag(now); lag != row.want {
			t.Errorf("%s: the follower's lag is %v, want the cap %v", row.name, lag, row.want)
		}
	}
}

// TestTheFrontiersTargetIsTheLargestOverItsListedTracks is what a PDT channel's
// SegmentTimeline document adds to its 2·d delay (the user, 2026-10-31): zero
// before any listing, then the largest T over the tracks listed, whatever the
// lag and however narrow the window.
func TestTheFrontiersTargetIsTheLargestOverItsListedTracks(t *testing.T) {
	var none *Frontier
	if got := none.Target(); got != 0 {
		t.Errorf("a nil Frontier's T is %v, want 0", got)
	}
	f := NewFrontier(edgeWindow, edgeD)
	if got := f.Target(); got != 0 {
		t.Errorf("before any listing T is %v, want 0", got)
	}
	now := edgeAt(20)
	f.Listed("a", now, edgeTarget, now)
	f.Listed("v", now.Add(-10*time.Second), 4*time.Second, now)
	if got, want := f.Target(), 4*time.Second; got != want {
		t.Errorf("with T = 2s and 4s listed T is %v, want %v", got, want)
	}
	narrow := NewFrontier(3*time.Second, edgeD)
	narrow.Listed("v", now, 4*time.Second, now)
	if got, want := narrow.Target(), 4*time.Second; got != want {
		t.Errorf("in a 3s window T is %v, want %v: the window does not bound it", got, want)
	}
}

// TestTheFallbackIsTheEdgeAgainstTheWallClockOnEveryNode is B5 of the design's
// review: a track's edge stops counting once the wall clock is the cap plus 3·T
// past it, whenever a node first listed it, so two nodes that hold the same
// newest playlist return to the wall clock at one instant, and so does a node
// that loaded that stale playlist only now.
func TestTheFallbackIsTheEdgeAgainstTheWallClockOnEveryNode(t *testing.T) {
	edge := edgeAt(30)
	fallback := edge.Add(3*edgeTarget + 3*edgeTarget) // cap + 3·T
	var nodes []*Frontier
	for _, seen := range []time.Duration{100 * time.Millisecond, 900 * time.Millisecond, 11 * time.Second} {
		f := NewFrontier(edgeWindow, edgeD)
		f.Listed("v", edge, edgeTarget, edge.Add(seen))
		nodes = append(nodes, f)
	}
	for i, f := range nodes {
		view := f.View()
		before := fallback.Add(-time.Millisecond)
		if got := view.At(before); got.Equal(before) {
			t.Errorf("node %d is on the wall clock before the fallback", i)
		}
		if got := view.At(fallback); !got.Equal(fallback) {
			t.Errorf("node %d reads %v at the fallback, want the wall clock %v", i, got, fallback)
		}
	}
}

// TestABackwardStepMovesTheClockBackAtItsListing is the half of the clock that
// has to come from the playlist: the repeats a backward step announces are
// dropped before anything downstream sees them, so the listing is the only
// thing that can tell the channel to wait k·d.
func TestABackwardStepMovesTheClockBackAtItsListing(t *testing.T) {
	f := NewFrontier(edgeWindow, edgeD)
	view := f.View()
	f.Listed("v", edgeAt(10), edgeTarget, edgeAt(10))
	view.Handed("v", edgeAt(10), edgeAt(10))
	// The next segment, its PDT two segments back: it ends at position 9's end.
	f.Listed("v", edgeAt(9), edgeTarget, edgeAt(11))
	if got, want := view.At(edgeAt(11)), edgeAt(9); !got.Equal(want) {
		t.Errorf("after a backward step of 2 the clock reads %v, want %v (2·d behind)", got, want)
	}
	if lag := f.Lag(edgeAt(11)); lag != 2*edgeD {
		t.Errorf("after a backward step of 2 the follower's lag is %v, want 2·d", lag)
	}
}

// TestAForwardMoveReachesAViewOnlyBehindTheUnitThatCarriesIt is B1 of the
// design's review at the clock. A channel runs prompt, then its origin steps
// its PDT 2·d back (so the channel runs 2·d behind), then 2·d forward. The
// listing moves at once, and the view the backstop and fillStep read waits
// until that track's stepped unit has been handed to it, so the positions the
// step skipped are not concluded before the unit that skipped them arrives.
// The prompt period comes first, as on every real channel: a view that kept a
// track's best-ever lag would still read the prompt lag at the forward
// listing. Two tracks: the view waits for both.
func TestAForwardMoveReachesAViewOnlyBehindTheUnitThatCarriesIt(t *testing.T) {
	f := NewFrontier(edgeWindow, edgeD)
	view := f.View()
	tracks := []api.TrackID{"v", "a"}
	const listed, handed = 300 * time.Millisecond, 500 * time.Millisecond
	// Prompt: position p's media, ending at edgeAt(p+1), is listed 0.3 s and
	// handed 0.5 s after its end.
	for p := int64(0); p < 8; p++ {
		for _, track := range tracks {
			f.Listed(track, edgeAt(p+1), edgeTarget, edgeAt(p+1).Add(listed))
			view.Handed(track, edgeAt(p+1), edgeAt(p+1).Add(handed))
		}
	}
	// The backward step of 2: the next two segments repeat positions 6 and 7
	// and are dropped, so nothing is handed for them; from position 8 on the
	// channel runs 2·d behind.
	for _, track := range tracks {
		f.Listed(track, edgeAt(7), edgeTarget, edgeAt(9).Add(listed))
		f.Listed(track, edgeAt(8), edgeTarget, edgeAt(10).Add(listed))
	}
	for p := int64(8); p <= 10; p++ {
		for _, track := range tracks {
			f.Listed(track, edgeAt(p+1), edgeTarget, edgeAt(p+3).Add(listed))
			view.Handed(track, edgeAt(p+1), edgeAt(p+3).Add(handed))
		}
	}
	// The forward step: the next segment is position 13 (11 and 12 skipped),
	// listed 0.3 s after its end. At its first unit, 0.5 s after its end, the
	// view still reads position 10's end handed 0.5 s after edgeAt(13): 2·d
	// behind, so the backstop has not concluded position 11 and fillStep's
	// floor, two below the view's position, reaches it.
	for _, track := range tracks {
		f.Listed(track, edgeAt(14), edgeTarget, edgeAt(14).Add(listed))
	}
	at := edgeAt(14).Add(handed)
	if got, want := view.At(at), edgeAt(12); !got.Equal(want) {
		t.Errorf("before the stepped unit is handed the view reads %v, want %v (2·d behind)",
			got.Sub(edgeEpoch), want.Sub(edgeEpoch))
	}
	if floor := int64(view.At(at).Sub(edgeEpoch)/edgeD) - 2; floor > 11 {
		t.Errorf("fillStep's floor at the stepped unit is position %d, above the first skipped position 11", floor)
	}
	view.Handed("v", edgeAt(13).Add(40*time.Millisecond), at)
	if got, want := view.At(at), edgeAt(12); !got.Equal(want) {
		t.Errorf("with one track's stepped unit handed the view reads %v, want %v (the other's)",
			got.Sub(edgeEpoch), want.Sub(edgeEpoch))
	}
	view.Handed("a", edgeAt(13).Add(20*time.Millisecond), at)
	if got, want := view.At(at), edgeAt(13).Add(20*time.Millisecond); !got.Equal(want) {
		t.Errorf("with both stepped units handed the view reads %v, want %v", got.Sub(edgeEpoch), want.Sub(edgeEpoch))
	}
}

// TestAHandedRecordGoesWithItsTracksListing is the record's expiry: a track
// that died 2·d behind holds the view back only while its own listing counts.
// Once that listing is the cap plus 3·T old, the view reads the live tracks.
func TestAHandedRecordGoesWithItsTracksListing(t *testing.T) {
	f := NewFrontier(edgeWindow, edgeD)
	view := f.View()
	f.Listed("dead", edgeAt(10), edgeTarget, edgeAt(12))
	view.Handed("dead", edgeAt(10), edgeAt(12))
	live := func(from, to int64) {
		for p := from; p < to; p++ {
			f.Listed("live", edgeAt(p+1), edgeTarget, edgeAt(p+1))
			view.Handed("live", edgeAt(p+1), edgeAt(p+1))
		}
	}
	live(10, 14)
	// The dead track's listing counts until edgeAt(10) + 6 s + 6 s = edgeAt(16).
	if got, want := view.At(edgeAt(15)), edgeAt(13); !got.Equal(want) {
		t.Errorf("while its listing counts the dead track holds the view at %v, want %v",
			got.Sub(edgeEpoch), want.Sub(edgeEpoch))
	}
	live(14, 19)
	if got, want := view.At(edgeAt(20)), edgeAt(20); !got.Equal(want) {
		t.Errorf("after its listing stopped counting the view reads %v, want the live track's %v",
			got.Sub(edgeEpoch), want.Sub(edgeEpoch))
	}
}

// TestAStandbysViewSetsNoClock is the carrying rule: an input that does not
// carry the channel records nothing, so a standby's origin, at whatever lag it
// stands, never moves the clock the carried media is judged on.
func TestAStandbysViewSetsNoClock(t *testing.T) {
	channel := NewFrontier(edgeWindow, edgeD)
	carrying := false
	standby := &Frontier{to: channel, carrying: func() bool { return carrying }}
	standby.Listed("v", edgeAt(5), edgeTarget, edgeAt(8))
	if got := channel.View().At(edgeAt(8)); !got.Equal(edgeAt(8)) {
		t.Errorf("a standby's listing moved the channel's clock to %v", got)
	}
	carrying = true
	standby.Listed("v", edgeAt(5), edgeTarget, edgeAt(8))
	if got := channel.View().At(edgeAt(8)); !got.Equal(edgeAt(5)) {
		t.Errorf("the carrying input's listing set the clock to %v, want %v", got, edgeAt(5))
	}
	if lag := standby.Lag(edgeAt(8)); lag != 3*edgeD {
		t.Errorf("an input's view lags %v, want the channel's 3·d", lag)
	}
}

// TestAnInputsViewAnswersTheChannelsCountsAndTarget is ING-7 of #1613: a branch's
// view, as withPDTOf builds it, forwards counts and Target to its channel's
// Frontier as it does read and Listed, and does not answer from the empty map
// of its own.
func TestAnInputsViewAnswersTheChannelsCountsAndTarget(t *testing.T) {
	channel := NewFrontier(edgeWindow, edgeD)
	view := CompositeOptions{Frontier: channel}.withPDTOf(InputSpec{Name: "a"}, &atomic.Pointer[arbiter]{}).Frontier
	if view == channel || view.to != channel {
		t.Fatalf("withPDTOf built %p, want a view of the channel's Frontier %p", view, channel)
	}
	channel.Listed("v", edgeAt(5), 4*time.Second, edgeAt(8))
	if !view.counts("v", edgeAt(8)) {
		t.Error("the view says a track listed on the channel does not count")
	}
	if view.counts("a", edgeAt(8)) {
		t.Error("the view says a track never listed counts")
	}
	if got, want := view.Target(), 4*time.Second; got != want {
		t.Errorf("the view's T is %v, want the channel's %v", got, want)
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
	f := NewFrontier(edgeWindow, edgeD)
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

// TestASegmentInTimeForItsFollowerIsNeverOneTheBackstopConcluded is the pair of
// readers projection.go's DeadlineGraceSegments makes meet, the follower's
// deadline and the packager's backstop, on one scripted clock: across a
// backward step, a forward one after it and a slow listing, every segment the
// follower delivers by its deadline lands on a position the sink's view has
// not yet concluded.
func TestASegmentInTimeForItsFollowerIsNeverOneTheBackstopConcluded(t *testing.T) {
	f := NewFrontier(edgeWindow, edgeD)
	view := f.View()
	newest := int64(9) // the newest position handed before the first row
	// Each row is one listing: the position its segment lands on, when it is
	// listed, and when its body is in. The lag runs 0.3 s, then 2·d + 0.3 s
	// after a backward step of 2, then 0.3 s again after the forward step.
	for i, row := range []struct {
		position         int64
		listed, received time.Duration
	}{
		{10, 22300 * time.Millisecond, 22500 * time.Millisecond},
		{11, 24300 * time.Millisecond, 25900 * time.Millisecond}, // a slow body, 1.6 s
		{10, 26300 * time.Millisecond, 26400 * time.Millisecond}, // the step: a repeat
		{11, 28300 * time.Millisecond, 28400 * time.Millisecond}, // a repeat
		{12, 30300 * time.Millisecond, 31800 * time.Millisecond},
		{13, 32300 * time.Millisecond, 32400 * time.Millisecond},
		{16, 34300 * time.Millisecond, 34900 * time.Millisecond}, // the forward step of 2
		{17, 36300 * time.Millisecond, 36400 * time.Millisecond},
	} {
		listed, received := edgeEpoch.Add(row.listed), edgeEpoch.Add(row.received)
		f.Listed("v", edgeAt(row.position+1), edgeTarget, listed)
		deadline := edgeAt(row.position + 3).Add(f.Lag(listed))
		if received.After(deadline) {
			t.Errorf("row %d: position %d's body at %v is past its follower deadline %v", i, row.position,
				received.Sub(edgeEpoch), deadline.Sub(edgeEpoch))
			continue
		}
		// The backstop concludes a position once the view reaches its end plus
		// the grace; at the body's arrival it must not have.
		if at := view.At(received); !at.Before(edgeAt(row.position + 3)) {
			t.Errorf("row %d: position %d, in time for its follower, was concluded at %v by the backstop",
				i, row.position, at.Sub(edgeEpoch))
		}
		// Nor the first position a forward step skipped: it is the stepped
		// segment's fillStep's, which runs at this body, not the backstop's.
		if skipped := newest + 1; row.position > skipped {
			if at := view.At(received); !at.Before(edgeAt(skipped + 3)) {
				t.Errorf("row %d: position %d, skipped by the step, was concluded at %v before its stepped body",
					i, skipped, at.Sub(edgeEpoch))
			}
		}
		view.Handed("v", edgeAt(row.position+1), received)
		newest = max(newest, row.position)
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
			var frontier *Frontier
			if row.frontier {
				frontier = NewFrontier(edgeWindow, edgeD)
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

// TestArrivalsLagTheWallClockByTheOldestWaitAndNoMoreThanWindowLessTwoD is
// Arrivals' arithmetic (#2265): the clock is the wall clock less the longest
// wait any socket reports, nothing waiting is no lag whatever age a socket
// states, and a wait past window − 2·d (the user's bound of 2026-11-21) is
// judged at that bound.
func TestArrivalsLagTheWallClockByTheOldestWaitAndNoMoreThanWindowLessTwoD(t *testing.T) {
	t.Parallel()
	type report struct {
		age   time.Duration
		waits bool
	}
	at := time.Unix(1_800_000_000, 0)
	for _, row := range []struct {
		name    string
		reports []report
		want    time.Duration
	}{
		{"nothing reports", nil, 0},
		{"nothing waits", []report{{3 * time.Second, false}}, 0},
		{"the oldest wait", []report{{time.Second, true}, {3 * time.Second, true}, {9 * time.Second, false}},
			3 * time.Second},
		{"a wait past the bound", []report{{time.Minute, true}}, 60*time.Second - 2*2*time.Second},
	} {
		t.Run(row.name, func(t *testing.T) {
			arrivals := NewArrivals(60*time.Second, 2*time.Second)
			for _, r := range row.reports {
				arrivals.Await(func() (time.Duration, bool) { return r.age, r.waits })
			}
			if got := at.Sub(arrivals.At(at)); got != row.want {
				t.Errorf("the clock ran %v behind, want %v", got, row.want)
			}
		})
	}
	var none *Arrivals
	if got := none.At(at); !got.Equal(at) {
		t.Errorf("a nil Arrivals read %v at %v, want the wall clock", got, at)
	}
	arrivals := NewArrivals(60*time.Second, 2*time.Second)
	remove := arrivals.Await(func() (time.Duration, bool) { return time.Second, true })
	remove()
	if got := arrivals.At(at); !got.Equal(at) {
		t.Errorf("a removed socket still held the clock back to %v at %v", got, at)
	}
}
