package channel

import (
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/loss"
	"github.com/Eyevinn/open-origin/internal/output"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// TestAFillLostAgainAfterItEndsReadsAsFillFromTheLog is #1082: the ingest comes
// back behind the fill, into positions the generator already wrote, and is lost
// again before it climbs past them — told by the transport inside the cell the
// fill ended in, or found silent a loss timeout later.
//
// The fill writes the position the clock is in, so the boundary its end names
// is up to a position ahead of the clock, and the second fill reached back to
// the position after the last the ingest produced, below that boundary. The log
// is ordered by instant, so the row opening the second fill sorted ahead of the
// row ending the first: output.FilledRuns (and the monitor page's join reading)
// took it as a join of the first span and ended it at the first span's end, and
// every position the second fill wrote above that read as the ingest's — a 404
// on a store miss instead of regenerated slate. The generator also wrote the
// position the two fills shared a second time.
//
// The hysteresis is a poll, shorter than a position, so the return is believed
// while the clock is still inside the cell the fill last wrote.
func TestAFillLostAgainAfterItEndsReadsAsFillFromTheLog(t *testing.T) {
	t.Parallel()
	const outage = 20 * time.Second

	for _, arm := range []struct {
		name string
		lose func(run *starvedRun)
	}{
		{"told_inside_the_cell", func(run *starvedRun) {
			run.say(api.SourceLost)
			run.starve(3 * sinkSegment)
		}},
		{"silent_for_the_loss_timeout", func(run *starvedRun) {
			run.starve(fillTimeout + 3*sinkSegment)
		}},
	} {
		t.Run(arm.name, func(t *testing.T) {
			units := ladderFixture(readFixture(t))
			run := startLadderWith(t, func(o *SinkOptions) {
				filled(o)
				o.Filler = fillerPolicy{Policy: loss.Policy{LossTimeout: fillTimeout, Hysteresis: pollStep}}
			})
			run.feed(units)
			run.starve(outage)
			// Two positions of media, every unit of it behind the clock.
			var back []fixtureUnit
			for _, unit := range afterOutage(units, outage-2*sinkSegment) {
				if unit.arrivalOffset < outage {
					back = append(back, unit)
				}
			}
			run.feed(back)
			run.starve(pollStep)
			requireNoFillerRowAhead(t, run)
			arm.lose(run)
			requireNoFillerRowAhead(t, run)
			view := originWithNothingStored(t, run)
			if err := run.stop(); err != nil {
				t.Fatalf("Drain: %v", err)
			}

			returned := timing.SegmentAt(ladderGrid(), sinkEpoch.Add(outage))
			events := channelEvents(t, run.events)
			for _, track := range ladderTrackIDs() {
				filled := run.states.filled[track]
				if !slices.ContainsFunc(filled, func(seg int64) bool { return seg > returned }) {
					t.Fatalf("track %s was not filled again after the return; filled: %v", track, filled)
				}
				for i, seg := range filled {
					if slices.Contains(filled[:i], seg) {
						t.Errorf("track %s: the generator wrote position %d twice; filled: %v", track, seg, filled)
					}
				}
				runs := output.FilledRuns(events, 1, track)
				for _, seg := range filled {
					at := timing.InstantOfSegment(ladderGrid(), seg)
					if !slices.ContainsFunc(runs, func(run output.FilledRun) bool {
						return !at.Before(run.From) && (run.To.IsZero() || at.Before(run.To))
					}) {
						t.Errorf("track %s position %d was filled and the log reads it as the ingest's; "+
							"runs: %+v", track, seg, runs)
					}
					if code := getFrom(t, view, track, seg); code != http.StatusOK {
						t.Errorf("track %s position %d was filled and a store miss on it answers %d, "+
							"not regenerated slate", track, seg, code)
					}
				}
			}
		})
	}
}

// TestALossAfterAnOwedRowsBoundaryKeepsTheIngestsPositions is #1085's review
// B1: a row owed at a boundary the clock has passed is written before a loss
// can resume what it ends.
//
// The polls run half a poll off the grid and the hysteresis is half a poll, so
// the return is believed at 21.5 s, inside the cell the fill last wrote, and
// its row is owed at 22 s. The ingest then writes the next position, and the
// transport says it is gone at 22.2 s, before the 22.5 s poll. A loss that
// resumed the fill there, the row unwritten, kept the track in the span across
// the position the ingest wrote, and a store miss on that real media answered
// slate. Whole: every track returns, so the span's close is owed. Per track:
// the video returns while audio stays lost, so each video leg's leaving row is
// owed (#664). Ingest ahead: the loss is told at 21.8 s, still inside the cell,
// but the ingest has already written the next position (its stamps run ahead
// of the clock), so the row is not yet due and resuming would still cover it.
// Stalled loop: the loop stalls from 22.2 s, so the 22.5 s tick is stale and a
// loss told at 24.3 s is taken first (review r2 B2). That evaluation's fill
// writes above the owed boundary before anything asks whether the row is due.
func TestALossAfterAnOwedRowsBoundaryKeepsTheIngestsPositions(t *testing.T) {
	t.Parallel()
	const outage = 20 * time.Second

	for _, arm := range []struct {
		name       string
		video      bool
		hysteresis time.Duration
		told       time.Duration
		stalled    time.Duration
	}{
		{"whole_span_close", false, pollStep / 2, 700 * time.Millisecond, 0},
		{"per_track_leave", true, pollStep / 2, 700 * time.Millisecond, 0},
		{"ingest_ahead_inside_the_cell", false, pollStep / 4, 300 * time.Millisecond, 0},
		{"loss_taken_before_a_stale_tick", false, pollStep / 2, 700 * time.Millisecond, sinkSegment + pollStep/5},
	} {
		t.Run(arm.name, func(t *testing.T) {
			units := ladderFixture(readFixture(t))
			run := startLadderPhased(t, pollStep/2, func(o *SinkOptions) {
				filled(o)
				o.Filler = fillerPolicy{Policy: loss.Policy{LossTimeout: fillTimeout, Hysteresis: arm.hysteresis}}
			})
			run.feed(units)
			run.starve(outage)
			returning := afterOutage(units, outage)
			if arm.video {
				returning = ofKind(returning, false)
			}
			var first, second []fixtureUnit
			for _, unit := range returning {
				switch {
				case unit.arrivalOffset >= outage+600*time.Millisecond && unit.arrivalOffset < outage+1500*time.Millisecond:
					first = append(first, unit)
				case unit.arrivalOffset >= outage+1500*time.Millisecond && unit.arrivalOffset < outage+2200*time.Millisecond:
					second = append(second, unit)
				}
			}
			run.feed(first)
			run.starve(pollStep)
			run.feed(second)
			run.clock.Advance(arm.told)
			if arm.stalled == 0 {
				run.say(api.SourceLost)
			} else {
				// The event is handled before the tick: the send returns once
				// the sink took it, and the tick below waits on the same loop.
				lost := run.clock.Now().Add(arm.stalled)
				run.said <- api.SourceEvent{Kind: api.SourceLost, At: lost, Detail: "test"}
				run.clock.Advance(arm.stalled)
				if !awaitPoll(t, run.clock, run.drained) {
					t.Fatal("the sink did not finish the stale poll before the test's deadline")
				}
			}
			run.starve(3 * sinkSegment)
			view := originWithNothingStored(t, run)
			if err := run.stop(); err != nil {
				t.Fatalf("Drain: %v", err)
			}

			events := channelEvents(t, run.events)
			owed := timing.SegmentAt(ladderGrid(), sinkEpoch.Add(outage+sinkSegment))
			stored := 0
			for _, track := range ladderTrackIDs() {
				if _, _, err := run.segments.Read(ladderRef(track), owed); err != nil ||
					slices.Contains(run.states.filled[track], owed) {
					continue
				}
				stored++
				at := timing.InstantOfSegment(ladderGrid(), owed)
				if slices.ContainsFunc(output.FilledRuns(events, 1, track), func(run output.FilledRun) bool {
					return !at.Before(run.From) && (run.To.IsZero() || at.Before(run.To))
				}) {
					t.Errorf("track %s: position %d holds the ingest's media and the log reads it as filler",
						track, owed)
				}
				if code := getFrom(t, view, track, owed); code != http.StatusNotFound {
					t.Errorf("track %s: a store miss on position %d, the ingest's, answers %d, not 404",
						track, owed, code)
				}
			}
			if stored == 0 {
				t.Fatalf("no track holds the ingest's media at position %d, so this measures nothing", owed)
			}
		})
	}
}

// TestALaggingTrackLostAgainAfterTheSpanClosesLeavesNoGap is #1085's review
// N1: a span is closed at the end of the furthest track's fill, and a track
// whose own part ended below that, its ingest still behind it, is lost again
// after the close. Starting the new fill at the closed span's end left that
// track's positions in between to nobody, a gap a player is told to skip; the
// fill starts after the track's own last generated position instead, and only
// the new span's row is kept off the closed span's end.
//
// Audio comes back behind the fill and leaves the span at 22 s while the
// video stays lost; the video comes back later and the span closes at 24 s;
// audio, which never got past 22 s, is found silent a loss timeout later.
func TestALaggingTrackLostAgainAfterTheSpanClosesLeavesNoGap(t *testing.T) {
	t.Parallel()
	const outage = 20 * time.Second

	units := ladderFixture(readFixture(t))
	run := startLadderWith(t, func(o *SinkOptions) {
		filled(o)
		o.Filler = fillerPolicy{Policy: loss.Policy{LossTimeout: fillTimeout, Hysteresis: pollStep}}
	})
	run.feed(units)
	run.starve(outage)
	var audio, video []fixtureUnit
	for _, unit := range afterOutage(units, outage-2*sinkSegment) {
		if unit.track == "a-main" && unit.arrivalOffset < outage+sinkSegment/2 {
			audio = append(audio, unit)
		}
	}
	run.feed(audio)
	run.starve(3 * pollStep)
	for _, unit := range afterOutage(units, outage+sinkSegment/2) {
		if unit.track != "a-main" && unit.arrivalOffset < outage+3*sinkSegment/2 {
			video = append(video, unit)
		}
	}
	run.feed(video)
	run.starve(fillTimeout + 3*sinkSegment)
	requireNoFillerRowAhead(t, run)
	if err := run.stop(); err != nil {
		t.Fatalf("Drain: %v", err)
	}

	for _, missing := range missingSpansOf(t, run) {
		t.Errorf("track %s positions [%d, %d) were left to nobody across the re-loss", missing.Track,
			missing.From, missing.To)
	}
	events := channelEvents(t, run.events)
	var closedAt time.Time
	reopened := false
	for _, event := range events {
		switch row := event.(type) {
		case api.FillerClosed:
			if len(row.Tracks) == 0 && !reopened {
				closedAt = row.To
			}
		case api.FillerOpened:
			reopened = reopened || !closedAt.IsZero()
		}
	}
	if !reopened {
		t.Fatal("no span opened after the first one closed, so this measures nothing")
	}
	for _, track := range ladderTrackIDs() {
		filled := run.states.filled[track]
		runs := output.FilledRuns(events, 1, track)
		for i, seg := range filled {
			if slices.Contains(filled[:i], seg) {
				t.Errorf("track %s: the generator wrote position %d twice", track, seg)
			}
			at := timing.InstantOfSegment(ladderGrid(), seg)
			if at.Before(closedAt) {
				continue
			}
			if !slices.ContainsFunc(runs, func(run output.FilledRun) bool {
				return !at.Before(run.From) && (run.To.IsZero() || at.Before(run.To))
			}) {
				t.Errorf("track %s position %d was filled after the close and the log reads it as the "+
					"ingest's; runs: %+v", track, seg, runs)
			}
		}
	}
}

// requireNoFillerRowAhead fails on a filler row dated after the clock it was
// appended by: the log is ordered by instant, so such a row sorts behind every
// row appended at the clock until the clock reaches it (#1082, #222's class).
func requireNoFillerRowAhead(t *testing.T, run *starvedRun) {
	t.Helper()
	now := run.clock.Now()
	for _, event := range channelEvents(t, run.events) {
		if closed, is := event.(api.FillerClosed); is && closed.To.After(now) {
			t.Errorf("a FillerClosed is dated %s with the clock at %s: %+v",
				closed.To.Sub(sinkEpoch), now.Sub(sinkEpoch), closed)
		}
	}
}
