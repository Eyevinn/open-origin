package channel

// Concern file: a resumed channel's catch-up (#2520): the one channel-wide seed
// it catches up from, and the loss verdicts while it catches up and as it ends,
// which must read neither the catch-up's lag nor its end as silence.

import (
	"bytes"
	"cmp"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/config"
	"github.com/Eyevinn/open-origin/internal/ingest/inputclock"
	"github.com/Eyevinn/open-origin/internal/monitor"
	"github.com/Eyevinn/open-origin/internal/timeline"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// watermarksAs is the log with its packaged watermarks replaced, so a row can
// put the tracks at different positions, or hold one at none.
type watermarksAs struct {
	*timeline.InProcess
	through map[api.TrackID]int64
}

func (w watermarksAs) PackagedThrough(api.ChannelID, api.ConfigID) map[api.TrackID]int64 {
	return maps.Clone(w.through)
}

// TestAResumeOverAVolumeCatchesUpFromTheLowestTrack is the one channel-wide
// seed (#2520, D-2520-2): asked at the stage build, it is the position after the
// lowest track's newest on the volume, so the track furthest behind loses
// nothing; there is none for a taker, which joins at its live edge, for a fresh
// channel, for a track that holds nothing, and for a Configuration this start
// does not resume.
func TestAResumeOverAVolumeCatchesUpFromTheLowestTrack(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	segments, spill := spillingStore(t, dir)
	first := startTrunkOn(t, sinkEpoch, segments, durableEvents(t, dir))
	var before []fixtureUnit
	for _, unit := range readFixture(t) {
		if unit.arrivalOffset < 5*time.Second {
			before = append(before, unit)
		}
	}
	first.feed(before)
	spill.Settle()
	_ = first.stop()

	at := sinkEpoch.Add(30 * time.Second)
	resumed, _ := spillingStore(t, dir)
	events := durableEvents(t, dir)
	for _, row := range []struct {
		name    string
		through map[api.TrackID]int64 // nil: the log's own
		adjust  func(*SinkOptions)
		from    int64
		ok      bool
	}{
		{"the lowest track + 1", map[api.TrackID]int64{"v720": 100, "a-main": 97}, nil, 98, true},
		{"a taker: none", map[api.TrackID]int64{"v720": 100, "a-main": 97},
			func(o *SinkOptions) { o.PredecessorRuns = func() bool { return true } }, 0, false},
		{"a track holds nothing: none", map[api.TrackID]int64{"v720": 100}, nil, 0, false},
		{"a different d: none", map[api.TrackID]int64{"v720": 100, "a-main": 97},
			func(o *SinkOptions) { o.SegmentDuration = 4 * time.Second }, 0, false},
	} {
		options := sinkOptions(resumed, events, at)
		options.Timeline = watermarksAs{InProcess: events, through: row.through}
		if row.adjust != nil {
			row.adjust(&options)
		}
		from, ok := NewSink(options).catchUpFrom()
		if from != row.from || ok != row.ok {
			t.Errorf("%s: the catch-up starts at %d (%v), want %d (%v)", row.name, from, ok, row.from, row.ok)
		}
	}

	fresh, _ := spillingStore(t, t.TempDir())
	if from, ok := NewSink(sinkOptions(fresh, durableEvents(t, t.TempDir()), at)).catchUpFrom(); ok {
		t.Errorf("a fresh channel catches up from %d, want no catch-up", from)
	}
}

// TestALadderThatStopsWhileItCatchesUpIsDegradedADAfterItsLastMedia is the
// sink's half of D-2520-10's third rule (#2520): while a resumed arrival-time
// channel catches up, an arrival is stamped the catch-up's Lag behind the wall
// (Sink.stampAt), as its verdicts are taken (frontierAt). A ladder whose every
// input stops while the clock is held 10·d is DEGRADED within one d of its last
// media, as with no catch-up. Every input, since with a sibling still arriving
// the relative clause rules a silent track a d behind it whatever its stamp;
// stamped at the wall, the absolute clause waited the Lag out as well.
func TestALadderThatStopsWhileItCatchesUpIsDegradedADAfterItsLastMedia(t *testing.T) {
	t.Parallel()
	for _, lag := range []time.Duration{0, 10 * sinkSegment} {
		t.Run(fmt.Sprintf("held %s", lag), func(t *testing.T) {
			t.Parallel()
			run := startLadderWith(t, func(o *SinkOptions) {
				if lag == 0 {
					return
				}
				o.Arrivals = heldArrivals(t, lag, sinkEpoch)
			})
			if got := run.sink.options.Arrivals.Lag(); got != lag {
				t.Fatalf("the catch-up holds the clock %s, want %s", got, lag)
			}
			run.feed(ladderFixture(readFixture(t)))
			run.starve(lastArrival + lag + 2*sinkSegment)
			if err := run.stop(); err != nil {
				t.Fatalf("Drain: %v", err)
			}

			degradedAt, degraded := run.states.enteredAt(monitor.ChannelDegraded)
			earliest := sinkEpoch.Add(lastArrival + sinkSegment - pollStep)
			deadline := sinkEpoch.Add(lastArrival + sinkSegment)
			if !degraded || degradedAt.Before(earliest) || degradedAt.After(deadline) {
				t.Errorf("held %s, a ladder whose inputs all stopped at %s read DEGRADED=%v at %s, "+
					"want within [%s, %s]: one d after its last media, as with no catch-up", lag,
					lastArrival, degraded, degradedAt.Sub(sinkEpoch), earliest.Sub(sinkEpoch),
					deadline.Sub(sinkEpoch))
			}
		})
	}
}

// TestACatchUpThatEndsAtOnceReadsNoSilence is D-2520-16: a healthy arrival-time
// ladder, each segment delivered whole a reload after its end, its clock held
// by the catch-up until it ends at once, its hold let go. The stamps presence
// and the loss detector keep move forward by what was let go, so no track is
// called missing, the channel stays LIVE, and nothing is filled or dropped.
// Taken Lag behind the wall and left there, a hold of 2·d or 3·d read as
// silence: every track missing, DEGRADED, the next position filled on every
// track over its own media.
func TestACatchUpThatEndsAtOnceReadsNoSilence(t *testing.T) {
	t.Parallel()
	for _, held := range []time.Duration{2 * sinkSegment, 3 * sinkSegment} {
		t.Run(fmt.Sprintf("held %s", held), func(t *testing.T) {
			t.Parallel()
			epoch := time.Unix(0, 0)
			var arrivals *inputclock.Arrivals
			run := startLadderPhased(t, epoch.Sub(sinkEpoch), func(o *SinkOptions) {
				filled(o)
				o.StartGrace = 30 * time.Second
				o.AnchorSource = config.AnchorArrivalTime
				o.SegmentGranular = true
				arrivals = heldArrivals(t, held, epoch)
				o.Arrivals = arrivals
			})
			type delivery struct {
				at    time.Duration
				units []api.MediaUnit
			}
			byKey := map[[2]any]*delivery{}
			var deliveries []*delivery
			for _, unit := range repeated(ladderFixture(readFixture(t)), 4) {
				seg := unit.pts / inheritedD
				d, ok := byKey[[2]any{unit.track, seg}]
				if !ok {
					d = &delivery{at: time.Duration(seg+1)*sinkSegment + 100*time.Millisecond}
					byKey[[2]any{unit.track, seg}] = d
					deliveries = append(deliveries, d)
				}
				d.units = append(d.units, unit.mediaUnit(epoch))
			}
			slices.SortStableFunc(deliveries, func(a, b *delivery) int { return cmp.Compare(a.at, b.at) })
			// The catch-up ends just after the deliveries of 20 s went in, a
			// d before the next: the most a stamp can have aged.
			const endAt = 20 * time.Second
			for next, ended := 0, false; next < len(deliveries) && len(run.drained) == 0; {
				for len(run.drained) == 0 && run.clock.Now().Sub(epoch)+pollStep < deliveries[next].at {
					run.starve(pollStep)
				}
				var window []api.MediaUnit
				for ; next < len(deliveries) && deliveries[next].at <= run.clock.Now().Sub(epoch)+pollStep; next++ {
					for i := range deliveries[next].units {
						deliveries[next].units[i].ArrivalTS = epoch.Add(deliveries[next].at)
					}
					window = append(window, deliveries[next].units...)
				}
				feedOrDropped(run, window)
				if now := run.clock.Now(); !ended && now.Sub(epoch) >= endAt {
					arrivals.Fetched("v720", 0, now, now)
					ended = true
				}
			}
			dropped := run.states.droppedOn(monitor.EdgeSink)
			if err := run.stop(); err != nil {
				t.Fatal(err)
			}
			if arrivals.Lag() != 0 {
				t.Fatalf("the catch-up still holds %s: the case needs it ended", arrivals.Lag())
			}
			var missing []api.TrackID
			for _, flag := range run.states.missing {
				if flag.missing {
					missing = append(missing, flag.track)
				}
			}
			if len(missing) > 0 || run.states.sawState(monitor.ChannelDegraded) || len(run.states.filled) > 0 ||
				dropped > 0 {
				t.Errorf("a catch-up held %s ending at once: missing %v, DEGRADED %v, filled %v, %d units "+
					"dropped; want none", held, missing, run.states.sawState(monitor.ChannelDegraded),
					run.states.filled, dropped)
			}
		})
	}
}

// TestALadderThatStopsAsItsCatchUpEndsIsDegradedADAfterItsLastMedia is the other
// half of D-2520-16: what letting the hold go moves is a stamp, not a silence.
// A ladder whose every input stops while the clock is held 10·d, its catch-up
// ending at once as it stops, reads DEGRADED and is filled at the instants a
// ladder with no catch-up is: DEGRADED within one d of its last media.
func TestALadderThatStopsAsItsCatchUpEndsIsDegradedADAfterItsLastMedia(t *testing.T) {
	t.Parallel()
	stops := func(held time.Duration) (degradedAt, filledAt time.Time) {
		var arrivals *inputclock.Arrivals
		var flags *stampedFlags
		run := startLadderWith(t, func(o *SinkOptions) {
			filled(o)
			flags = &stampedFlags{recordingStates: o.Report.(*recordingStates)}
			o.Report = flags
			if held > 0 {
				arrivals = heldArrivals(t, held, sinkEpoch)
				o.Arrivals = arrivals
			}
		})
		run.feed(ladderFixture(readFixture(t)))
		run.starve(lastArrival)
		if now := run.clock.Now(); arrivals != nil {
			arrivals.Fetched("v720", 0, now, now)
		}
		run.starve(3 * sinkSegment)
		if err := run.stop(); err != nil {
			t.Fatalf("Drain: %v", err)
		}
		degradedAt, _ = run.states.enteredAt(monitor.ChannelDegraded)
		return degradedAt, flags.filledAt
	}
	degradedAt, filledAt := stops(10 * sinkSegment)
	wantDegraded, wantFilled := stops(0)
	if wantDegraded.IsZero() || wantFilled.IsZero() {
		t.Fatalf("with no catch-up the stopped ladder read DEGRADED at %s and was filled at %s: the case "+
			"needs both", wantDegraded.Sub(sinkEpoch), wantFilled.Sub(sinkEpoch))
	}
	if !degradedAt.Equal(wantDegraded) || !filledAt.Equal(wantFilled) {
		t.Errorf("a ladder that stopped at %s as its catch-up ended read DEGRADED at %s and was filled at "+
			"%s; want %s and %s, as with no catch-up", lastArrival, degradedAt.Sub(sinkEpoch),
			filledAt.Sub(sinkEpoch), wantDegraded.Sub(sinkEpoch), wantFilled.Sub(sinkEpoch))
	}
}

// heldArrivals is a resumed channel's input clock held by lag, a whole number
// of d: one track joined a listing loaded at loaded whose catch-up starts lag
// behind its edge, the oldest two segments being inside D-2520-5's 2·d.
func heldArrivals(t *testing.T, lag time.Duration, loaded time.Time) *inputclock.Arrivals {
	t.Helper()
	arrivals := inputclock.NewArrivals(60*time.Second, sinkSegment)
	arrivals.Resume(-1<<20, nil, 0, nil)
	extinfs := slices.Repeat([]time.Duration{sinkSegment}, int(lag/sinkSegment)+2)
	if _, ok := arrivals.CatchUp("v720", extinfs, loaded); !ok || arrivals.Lag() != lag {
		t.Fatalf("a resumed Arrivals took the catch-up %v, holding %s; want it, holding %s", ok,
			arrivals.Lag(), lag)
	}
	return arrivals
}

// TestAResumedChannelsCatchUpEndIsToldByTheClockThatHoldsIt is #2665 (3)'s
// stage build: on the PDT anchor the Frontier holds the catch-up, and the
// Arrivals beside it, which no follower joins there, tells nothing, so a
// channel opening before any track joined is one disarm, not two. On the
// arrival-time anchor Arrivals holds it and tells its end.
func TestAResumedChannelsCatchUpEndIsToldByTheClockThatHoldsIt(t *testing.T) {
	t.Parallel()
	for _, row := range []struct {
		name     string
		frontier *inputclock.Frontier
	}{
		{"hls-program-date-time", inputclock.NewFrontier(time.Minute, sinkSegment)},
		{"arrival-time", nil},
	} {
		var logged bytes.Buffer
		arrivals := inputclock.NewArrivals(time.Minute, sinkSegment)
		resumeCatchUp(row.frontier, arrivals, 100, []api.TrackID{"v"}, 2*sinkSegment,
			slog.New(slog.NewTextHandler(&logged, nil)))
		row.frontier.Disarm() // the channel opens on something else, as sink.go's open does
		arrivals.Disarm()
		const disarmed = `level=INFO msg="the resumed channel's catch-up ended" reason=disarmed`
		if got := strings.Count(logged.String(), "\n"); got != 1 || !strings.Contains(logged.String(), disarmed) {
			t.Errorf("%s: a resumed channel opening on something else logged %d lines, want the one disarm:\n%s",
				row.name, got, logged.String())
		}
	}
}
