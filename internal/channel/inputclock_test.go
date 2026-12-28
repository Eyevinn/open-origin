package channel

import (
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/config"
	"github.com/Eyevinn/open-origin/internal/hub"
	"github.com/Eyevinn/open-origin/internal/ingest/inputclock"
	"github.com/Eyevinn/open-origin/internal/loss"
	"github.com/Eyevinn/open-origin/internal/monitor"
	"github.com/Eyevinn/open-origin/internal/slate"
	"github.com/Eyevinn/open-origin/internal/store"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// The sink on a push channel's input clock (#2265): while a datagram waits in
// an input's socket queue, every verdict on a position is taken at the oldest
// waiting datagram's arrival rather than at the wall clock, and at the wall
// clock once nothing waits (inputclock.Arrivals). internal/ingest's
// arrivalstamp_unix_test.go proves a socket's report; these prove the sink that
// reads it, on a scripted clock.

// pausedD is the grid these runs keep. A position is given up its end plus
// timing.DeadlineGraceSegments·d after its start, so a pause that begins x into
// position N loses it once the pause is longer than 3·d − x: at the fixture's
// 2 s grid neither a 1 s nor a 3 s pause can, and at 0.24 s both lose wherever
// the pause begins. It is six of the capture's 25 fps frames, and the epoch is
// a whole number of 6 s, so the grid lies on it.
const pausedD = 240 * time.Millisecond

// pausedAt is where in the feed its reader pauses or its sender goes silent.
const pausedAt = 7 * time.Second

// pausedRun is the single-rendition capture on a pausedD grid, with a keyframe
// opening every position, on the input clock its one socket reports into.
type pausedRun struct {
	*starvedRun
	feed []fixtureUnit

	// since is the instant the socket's queue holds a datagram from, nil while
	// nothing waits; queued is whether the socket says one waits.
	since  atomic.Pointer[time.Time]
	queued atomic.Bool
}

// startPausedRun is the run, on the input clock when clocked and on the wall
// clock, with no Arrivals, when not, with each adjust applied to its options.
func startPausedRun(t *testing.T, clocked bool, adjust ...func(*SinkOptions)) *pausedRun {
	t.Helper()
	run := &pausedRun{feed: gopFeed(t, every(int(pausedD/(40*time.Millisecond))))}
	run.starvedRun = startLadderPhased(t, 0, func(o *SinkOptions) {
		o.Tracks = declaredFixtureTracks()
		o.SegmentDuration, o.ChunkDuration = pausedD, pausedD/2
		for _, adjust := range adjust {
			adjust(o)
		}
		if !clocked {
			return
		}
		clock := o.Clock
		o.Arrivals = inputclock.NewArrivals(60*time.Second, pausedD)
		o.Arrivals.Await(func() (time.Duration, bool) {
			since := run.since.Load()
			if since == nil {
				return 0, false
			}
			return clock.Now().Sub(*since), run.queued.Load()
		})
	})
	run.step = run.sink.deadlineCheckInterval()
	return run
}

// split is the feed as the sink sees it around a pause of pause at pausedAt:
// what arrived before it, what waited through it, read and so stamped once it
// ended (datagramSocket.receive), and what arrived after it. A sender silent
// for silence at pausedAt never sends what it would have in that span, so the
// queue holds from pausedAt+silence.
func (r *pausedRun) split(silence, pause time.Duration) (before, held, after []api.MediaUnit) {
	resumed := sinkEpoch.Add(pausedAt + pause)
	for _, unit := range r.feed {
		media := unit.mediaUnit(sinkEpoch)
		switch {
		case unit.arrivalOffset <= pausedAt:
			before = append(before, media)
		case unit.arrivalOffset <= pausedAt+silence:
		case unit.arrivalOffset <= pausedAt+pause:
			media.ArrivalTS = resumed
			held = append(held, media)
		default:
			after = append(after, media)
		}
	}
	return before, held, after
}

// TestAUDPReaderPausedLosesNoPositionOnTheInputsClock is #2265's first
// criterion: a reader paused 1 s and 3 s, its input waiting in the socket's
// queue all the while, loses no position on the input clock. The base row is
// the same run on the wall clock, which gives positions up while their media
// waits.
func TestAUDPReaderPausedLosesNoPositionOnTheInputsClock(t *testing.T) {
	t.Parallel()
	for _, pause := range []time.Duration{time.Second, 3 * time.Second} {
		for _, row := range []struct {
			name    string
			clocked bool
		}{
			{"on the input clock", true},
			{"on the wall clock (no Arrivals, the base)", false},
		} {
			t.Run(pause.String()+" "+row.name, func(t *testing.T) {
				t.Parallel()
				run := startPausedRun(t, row.clocked)
				before, held, after := run.split(0, pause)
				run.feedUnits(before)
				run.starve(pausedAt)
				since := sinkEpoch.Add(pausedAt)
				run.since.Store(&since)
				run.queued.Store(true)
				run.starve(pause)
				run.feedUnits(held)
				run.queued.Store(false)
				run.feedUnits(after)
				run.starve(4 * pausedD)
				if err := run.stop(); err != nil {
					t.Fatal(err)
				}

				var lost int
				for _, positions := range run.states.missed {
					lost += len(positions)
				}
				switch {
				case row.clocked && lost != 0:
					t.Errorf("a reader paused %v on the input clock gave up %v, want none", pause, run.states.missed)
				case !row.clocked && lost == 0:
					t.Errorf("a reader paused %v on the wall clock gave up nothing: the case needs it to", pause)
				}
				if !row.clocked {
					return
				}
				for _, track := range []api.TrackID{"v720", "a-main"} {
					stored := storedPositions(run.written(), track)
					if len(stored) == 0 || stored[len(stored)-1]-stored[0] != int64(len(stored)-1) {
						t.Errorf("track %s: a reader paused %v on the input clock stored %v, want one "+
							"unbroken run", track, pause, stored)
					}
				}
			})
		}
	}
}

// TestAReaderPausedPastTheLossTimeoutFillsNothingOnTheInputsClock is TIME-11's
// fill and loss detector (#2786): the instant that decides when a position is
// due also decides when an input has gone silent. A reader paused 1 s and 3 s,
// past a loss timeout of two of its segments (the schema's derivation), its
// input waiting in the socket's queue all the while, neither fills nor reads as
// lost on the input clock. The base row is the same run on the wall clock,
// which fills over the media that waits.
//
// The detector concludes nothing presence has not said first (lossDetector's
// evaluate), and presence is on the input clock already, so a pause alone
// cannot tell the detector's instant from presence's. The sender is first
// silent for one segment, past the starvation threshold of d − d/2 and short
// of the loss timeout, and the reader pauses with the next datagram queued:
// on the input clock presence says starved and the loss timeout has not
// elapsed, and on the wall clock it has.
func TestAReaderPausedPastTheLossTimeoutFillsNothingOnTheInputsClock(t *testing.T) {
	t.Parallel()
	filler := func(o *SinkOptions) {
		o.Filler = fillerPolicy{Policy: loss.Policy{LossTimeout: 2 * pausedD, Hysteresis: fillHysteresis}}
		o.Slate = slate.New(slate.Options{})
	}
	for _, pause := range []time.Duration{time.Second, 3 * time.Second} {
		for _, row := range []struct {
			name    string
			clocked bool
		}{
			{"on the input clock", true},
			{"on the wall clock (no Arrivals, the base)", false},
		} {
			t.Run(pause.String()+" "+row.name, func(t *testing.T) {
				t.Parallel()
				run := startPausedRun(t, row.clocked, filler)
				before, held, after := run.split(pausedD, pause)
				run.feedUnits(before)
				run.starve(pausedAt + pausedD)
				since := sinkEpoch.Add(pausedAt + pausedD)
				run.since.Store(&since)
				run.queued.Store(true)
				run.starve(pause)
				run.feedUnits(held)
				run.queued.Store(false)
				run.feedUnits(after)
				run.starve(4 * pausedD)
				if err := run.stop(); err != nil {
					t.Fatal(err)
				}

				lost := run.states.sawState(monitor.ChannelFiller)
				switch {
				case row.clocked && (lost || len(run.states.filled) != 0):
					t.Errorf("a reader paused %v past the loss timeout on the input clock filled %v (FILLER: %v), "+
						"want nothing filled and no loss", pause, run.states.filled, lost)
				case !row.clocked && (!lost || len(run.states.filled) == 0):
					t.Errorf("a reader paused %v past the loss timeout on the wall clock filled %v (FILLER: %v): "+
						"the case needs it to fill", pause, run.states.filled, lost)
				}
			})
		}
	}
}

// TestASilentSenderReachesItsDeadlineAtTheSameInstantOnTheInputsClock is
// #2265's second criterion: a sender that goes silent leaves nothing queued,
// so on the input clock its positions are given up at the same instants as on
// the wall clock. The socket still says when it last saw a datagram; nothing
// waiting is what makes that no lag.
func TestASilentSenderReachesItsDeadlineAtTheSameInstantOnTheInputsClock(t *testing.T) {
	t.Parallel()
	type outcome struct {
		missed map[api.TrackID][]int64
		first  time.Time
	}
	silent := func(clocked bool) outcome {
		run := startPausedRun(t, clocked)
		before, _, _ := run.split(0, 0)
		run.feedUnits(before)
		run.starve(pausedAt)
		since := sinkEpoch.Add(pausedAt)
		run.since.Store(&since)
		run.starve(3 * time.Second)
		if err := run.stop(); err != nil {
			t.Fatal(err)
		}
		return outcome{missed: run.states.missed, first: run.states.firstMissed}
	}
	base, clocked := silent(false), silent(true)
	if len(base.missed) == 0 {
		t.Fatal("a silent sender's positions were never given up on the wall clock: the case needs them to be")
	}
	if !clocked.first.Equal(base.first) {
		t.Errorf("a silent sender's first position was given up at %s on the input clock, want %s as on the "+
			"wall clock", clocked.first.Sub(sinkEpoch), base.first.Sub(sinkEpoch))
	}
	if !maps.EqualFunc(clocked.missed, base.missed, slices.Equal) {
		t.Errorf("a silent sender gave up %v on the input clock, want %v as on the wall clock",
			clocked.missed, base.missed)
	}
}

// TestThroughTheStageBuildAPausedReaderHoldsTheSinksDeadline is #2367's third
// criterion: the clock a channel's sockets report their queue into
// (inputclock.Arrivals) is the one its own sink judges positions on, as Stages
// builds the two. A reader paused 3 s, its input waiting in the queue, loses
// no position. A sink handed a clock of its own judges on the wall clock, which
// gives them up (the wall-clock row of the first test above).
func TestThroughTheStageBuildAPausedReaderHoldsTheSinksDeadline(t *testing.T) {
	t.Parallel()
	const pause = 3 * time.Second
	cfg := socketConfig(freePort(t))
	cfg.SegmentDuration, cfg.ChunkDuration = config.Duration(pausedD), config.Duration(pausedD/2)

	clock := timing.NewScriptedClock(sinkEpoch)
	health := monitor.NewHealth(clock)
	table := &arrivalsTable{held: map[api.ChannelID]*inputclock.Arrivals{}}
	run := &pausedRun{feed: gopFeed(t, every(int(pausedD/(40*time.Millisecond))))}
	run.starvedRun = &starvedRun{
		events: newEvents(t), segments: store.NewMemory(store.Options{}), clock: clock,
		in: make(chan api.MediaUnit), said: make(chan api.SourceEvent), drained: make(chan error, 1),
		t: t, step: pausedD / 2,
	}
	_, sink := Stages(Options{Store: run.segments, Timeline: run.events, Health: health, arrivals: table})(
		hub.StageOptions{ID: "ch-a", Config: cfg, Clock: clock})
	table.held["ch-a"].Await(func() (time.Duration, bool) {
		since := run.since.Load()
		if since == nil {
			return 0, false
		}
		return clock.Now().Sub(*since), run.queued.Load()
	})
	go func() { run.drained <- sink(t.Context(), run.in, run.said) }()

	send := func(units []api.MediaUnit) {
		for _, unit := range units {
			run.in <- unit
		}
	}
	before, held, after := run.split(0, pause)
	send(before)
	run.starve(pausedAt)
	since := sinkEpoch.Add(pausedAt)
	run.since.Store(&since)
	run.queued.Store(true)
	run.starve(pause)
	send(held)
	run.queued.Store(false)
	send(after)
	run.starve(4 * pausedD)
	if err := run.stop(); err != nil {
		t.Fatal(err)
	}

	if stored := storedSegmentsUnderConfig(t, run.segments, 1, "v720"); len(stored) == 0 {
		t.Fatal("the built sink stored no v720 segment: this run checks nothing")
	}
	var lost float64
	for _, line := range strings.Split(scrapeHealth(t, health), "\n") {
		if strings.HasPrefix(line, "open_origin_segments_missed_deadline_total{") {
			count, err := strconv.ParseFloat(line[strings.LastIndexByte(line, ' ')+1:], 64)
			if err != nil {
				t.Fatalf("reading %q: %v", line, err)
			}
			lost += count
		}
	}
	if lost != 0 {
		t.Errorf("a reader paused %v behind the built stages gave up %v positions, want none: the sink "+
			"judged them on a clock its input's socket does not report into", pause, lost)
	}
}
