package channel

import (
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/monitor"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// presence's head comment states this file's subject: DEGRADED is broad because
// it names no more than that something is missing, and FILLER narrows it once
// something can say what is being served. These tests are the narrowing, stated
// as the two things that could go wrong with it — claiming FILLER for a channel
// that is merely starved, and losing it again the moment slate starts arriving
// through the same path real media used to.
//
// They drive the tracker directly rather than through a running sink. The
// switch that makes the units real is dev-7; what is assertable here is the word
// the channel publishes, and that is presence's alone either way.

// fillProbe is a presence tracker over two tracks with a scripted clock and a
// recorder on it.
type fillProbe struct {
	t        *testing.T
	clock    *timing.ScriptedClock
	report   *recordingStates
	presence *presence
	seg      int64
}

func newFillProbe(t *testing.T) *fillProbe {
	t.Helper()
	clock := timing.NewScriptedClock(sinkEpoch)
	report := &recordingStates{clk: clock}
	tracks := []trackSpec{
		{id: "v1", kind: kindOf("video"), timescale: timing.VideoTimescale},
		{id: "a1", kind: kindOf("audio"), timescale: timing.AudioTimescale},
	}
	probe := &fillProbe{t: t, clock: clock, report: report, presence: newPresence(report, tracks, nil, nil, clock.Now(), false, 0, 0)}
	probe.saw("v1", "a1")
	return probe
}

// saw hands each named track a unit at the current instant, on a segment number
// shared across the tracks so the relative clause stays out of the way: these
// tests are about the fill decision and not about the leading edge.
func (p *fillProbe) saw(tracks ...api.TrackID) {
	p.seg++
	for _, track := range tracks {
		p.presence.saw(track, p.seg, p.clock.Now())
	}
}

// starve moves the clock past the silence threshold and applies it.
//
// On the sink's own cadence and not in one jump, because the absolute clause
// reads the polls and not only the clock: a track delivered to since the
// previous poll is producing whatever its arrival stamps say (presence.delivered,
// dev-185), so a probe that advanced a whole segment and polled once would be
// asking the first poll after a delivery for a verdict the sink asks the second
// one for.
func (p *fillProbe) starve() {
	for elapsed := time.Duration(0); elapsed < sinkSegment; elapsed += pollStep {
		p.clock.Advance(pollStep)
		p.presence.checkStarvation(p.clock.Now(), sinkSegment-pollStep)
	}
}

func (p *fillProbe) fill(tracks ...api.TrackID) {
	filled := map[api.TrackID]bool{}
	for _, track := range tracks {
		filled[track] = true
	}
	p.presence.fill(filled)
}

// TestAStarvedChannelIsDegradedUntilSomethingFillsIt is the condition on FILLER,
// and it is the whole of what presence.go argued when it declined to report the
// state early: a word that names what is being served must not be published by a
// channel that is serving nothing. Starvation is evidence about the input; only
// the fill decision is a statement about the output.
func TestAStarvedChannelIsDegradedUntilSomethingFillsIt(t *testing.T) {
	t.Parallel()
	probe := newFillProbe(t)
	if state := probe.presence.State(); state != monitor.ChannelLive {
		t.Fatalf("state = %q on a channel with both tracks producing, want LIVE", state)
	}

	probe.starve()
	if state := probe.presence.State(); state != monitor.ChannelDegraded {
		t.Fatalf("state = %q with both tracks starved and nothing filling them, want DEGRADED", state)
	}

	probe.fill("v1", "a1")
	if state := probe.presence.State(); state != monitor.ChannelFiller {
		t.Fatalf("state = %q with the generator on every track, want FILLER", state)
	}
}

// TestOneFilledTrackIsDegradedAndNotFiller is the per-track fill seen from the
// channel. Video live and audio filled is a channel serving real media, and
// calling it FILLER would tell an operator the programme is off air while most
// of it is on.
func TestOneFilledTrackIsDegradedAndNotFiller(t *testing.T) {
	t.Parallel()
	probe := newFillProbe(t)

	for range 4 {
		probe.clock.Advance(pollStep)
		probe.saw("v1")
		probe.presence.checkStarvation(probe.clock.Now(), sinkSegment-pollStep)
	}
	probe.fill("a1")

	if state := probe.presence.State(); state != monitor.ChannelDegraded {
		t.Fatalf("state = %q with audio filled and video live, want DEGRADED", state)
	}

	probe.fill("a1", "v1")
	if state := probe.presence.State(); state != monitor.ChannelFiller {
		t.Fatalf("state = %q once video is filled too, want FILLER", state)
	}
}

// TestAFilledTrackStaysMissingWhileSlateFlows is the property that keeps FILLER
// stable, and the one a reader would most reasonably expect to be wrong: the
// generator's units reach saw through exactly the path the ingest's did, so
// every starvation clause clears on the first slate unit. Without the fill flag
// ORed into the verdict, the channel would walk back to LIVE on the next tick
// while nothing real had returned — reporting a healthy channel to an operator
// on the strength of media it produced itself.
//
// It is also what keeps the per-track gauge answering the question it exists for.
// A filled track is producing; its *input* is not, and "which of my renditions
// lost its feed" is the next thing asked after DEGRADED.
func TestAFilledTrackStaysMissingWhileSlateFlows(t *testing.T) {
	t.Parallel()
	probe := newFillProbe(t)
	probe.starve()
	probe.fill("v1", "a1")

	// Slate now arrives on both tracks, on the grid, for a while.
	for range 8 {
		probe.clock.Advance(pollStep)
		probe.saw("v1", "a1")
		probe.presence.checkStarvation(probe.clock.Now(), sinkSegment-pollStep)
		probe.fill("v1", "a1")
		if state := probe.presence.State(); state != monitor.ChannelFiller {
			t.Fatalf("state = %q while the generator was feeding both tracks, want FILLER", state)
		}
	}

	for _, flag := range probe.report.missing {
		if flag.track == "v1" && !flag.missing {
			t.Fatal("a filled track was reported present; the per-track gauge can no longer say which input died")
		}
	}

	// The detector ends the fill, which is dev-7's cue and the last thing that has
	// to happen for the channel to read live again.
	probe.clock.Advance(pollStep)
	probe.saw("v1", "a1")
	probe.fill()
	if state := probe.presence.State(); state != monitor.ChannelLive {
		t.Fatalf("state = %q once the fill ended over real media, want LIVE", state)
	}
}

// TestFillIgnoresTracksTheConfigurationDoesNotDeclare is the same guard
// missedDeadline has, for the same reason: the verdict map comes from another
// object, and a generation's track set is the Configuration's to define.
func TestFillIgnoresTracksTheConfigurationDoesNotDeclare(t *testing.T) {
	t.Parallel()
	probe := newFillProbe(t)
	probe.starve()
	probe.presence.fill(map[api.TrackID]bool{"v1": true, "a1": true, "v-ghost": true})

	if state := probe.presence.State(); state != monitor.ChannelFiller {
		t.Fatalf("state = %q, want FILLER — a track nobody declared must not hold the count open", state)
	}
	for _, flag := range probe.report.missing {
		if flag.track == "v-ghost" {
			t.Fatal("reported a track the Configuration never declared")
		}
	}
}

// TestTheChannelStateSurvivesAClockThatNeverAdvances is presence.go's own
// property, re-asserted over the code path this issue added to it. The relative
// clause needs no clock, so neither may the fill decision layered on top of it:
// the moment either does, every deterministic test in this package that outlives
// a frozen clock is one refactor from silently becoming a timing test.
func TestTheChannelStateSurvivesAClockThatNeverAdvances(t *testing.T) {
	t.Parallel()
	probe := newFillProbe(t)

	// Video runs two whole segments ahead on the grid while the clock stands
	// still, which is the relative clause and nothing else.
	for range missingLag + 1 {
		probe.saw("v1")
	}
	if probe.clock.Now() != sinkEpoch {
		t.Fatalf("the clock moved to %s", probe.clock.Now())
	}
	if state := probe.presence.State(); state != monitor.ChannelDegraded {
		t.Fatalf("state = %q with audio a whole segment behind, want DEGRADED", state)
	}

	probe.fill("a1")
	if state := probe.presence.State(); state != monitor.ChannelDegraded {
		t.Fatalf("state = %q with only audio filled, want DEGRADED", state)
	}
	probe.fill("a1", "v1")
	if state := probe.presence.State(); state != monitor.ChannelFiller {
		t.Fatalf("state = %q with both filled, want FILLER", state)
	}
	if probe.clock.Now() != sinkEpoch {
		t.Fatalf("reaching FILLER moved the clock to %s", probe.clock.Now())
	}
}

// TestAMissedDeadlineIsAnsweredByACompletedSegmentAndNotByAUnit is dev-372. A UDP
// link cut for 500 ms in every second, with the boundary IDR landing in the
// closed half, loses the head of every video position: the packager drops every
// unit of such a position inside Push, without an error, so units keep reaching
// presence.saw while nothing of the track is published. The backstop then gives
// up on each position in turn. Withdrawn by the next arriving unit, each of
// those verdicts lasted until the next unit arrived, a few milliseconds later,
// and the channel read DEGRADED at every other poll and LIVE between, three to
// five times over twelve seconds of flap on a track behind one open
// SegmentsMissing span.
//
// Driven through stallWatch, the tee the packager actually reports to, so what
// is asserted is the pairing of the two packager facts and not a method call
// the sink never makes.
func TestAMissedDeadlineIsAnsweredByACompletedSegmentAndNotByAUnit(t *testing.T) {
	t.Parallel()
	probe := newFillProbe(t)
	watch := stallWatch{to: probe.presence}

	// Four positions of the flap. Both tracks keep delivering on the sink's
	// cadence and audio completes its positions; every video position is lost
	// at its head, so the backstop gives up on one video position per segment
	// and video completes nothing.
	for position := range 4 {
		for range 2 {
			probe.clock.Advance(pollStep)
			probe.saw("v1", "a1")
			probe.presence.checkStarvation(probe.clock.Now(), sinkSegment-pollStep)
		}
		watch.SegmentProduced("a1", probe.seg-1, probe.clock.Now())
		watch.SegmentMissed("v1", probe.seg-2)
		// The next unit of the next dropped position.
		probe.saw("v1", "a1")
		if state := probe.presence.State(); state != monitor.ChannelDegraded {
			t.Fatalf("position %d: state = %q on a video track the backstop gave up on, whose "+
				"units are still arriving and none of them published; want DEGRADED", position, state)
		}
	}

	// The link stops flapping and the packager completes a video position.
	watch.SegmentProduced("v1", probe.seg, probe.clock.Now())
	if state := probe.presence.State(); state != monitor.ChannelLive {
		t.Fatalf("state = %q once the video track completed a segment again, want LIVE", state)
	}

	degraded := 0
	for _, state := range probe.report.states {
		if state == monitor.ChannelDegraded {
			degraded++
		}
	}
	if degraded != 1 {
		t.Fatalf("the channel reported DEGRADED %d times over one run of missed video positions "+
			"(%v), want once", degraded, probe.report.states)
	}
}
