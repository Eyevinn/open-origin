package channel

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Eyevinn/mp4ff/mp4"

	"github.com/Eyevinn/open-origin/internal/hub"
	"github.com/Eyevinn/open-origin/internal/loss"
	"github.com/Eyevinn/open-origin/internal/monitor"
	"github.com/Eyevinn/open-origin/internal/output"
	"github.com/Eyevinn/open-origin/internal/paramsets"
	"github.com/Eyevinn/open-origin/internal/slate"
	"github.com/Eyevinn/open-origin/internal/store"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// GEN-4 read as tests. Every one of them runs the real Sink over the committed
// capture, kills the ladder by stopping the feed, and moves the injected clock —
// so nothing here is a stub standing in for the generator or the detector, and
// the parameter sets the slate is coded against are the ones ffmpeg wrote.
//
// The metric and timeline assertions are here rather than in the verification
// suite (#11) on purpose. This is the change that can go wrong quietly: a
// switchover that numbers its positions one out, hands a player a second init, or
// leaves channel_state on DEGRADED is a channel that reads healthy in every
// lifecycle indicator while nothing downstream of it works. The assertions are
// what make that visible, so they live in the change that could break them.

// fillTimeout and fillHysteresis are this file's thresholds: the schema's own
// derivation for the timeout — two of this channel's segments — and a shorter
// hysteresis than the schema's five seconds, because these tests assert what a
// recovery does rather than how long an operator waits before believing one.
const (
	fillTimeout    = 2 * sinkSegment
	fillHysteresis = 2 * sinkSegment
)

// filled is the sink declaration these tests run under: GEN-7's thresholds and
// the in-process generator behind them.
func filled(o *SinkOptions) {
	o.Filler = fillerPolicy{Policy: loss.Policy{LossTimeout: fillTimeout, Hysteresis: fillHysteresis}}
	o.Slate = slate.New(slate.Options{})
}

// startFilledLadder puts the four-rendition ladder on air with slate behind it.
func startFilledLadder(t *testing.T) *starvedRun {
	t.Helper()
	return startLadderWith(t, filled)
}

// TestATransportLossFillsWithoutWaitingOutTheLossTimeout is the wiring, measured
// rather than asserted.
//
// loss_test.go proves the detector honours SourceLost outright; this proves the
// event reaches it through a running channel, which until #14 it did not. Both
// arms run the same ladder into the same outage and are measured from the same
// instant — the clock caught up with the last unit, so neither arm starts with a
// gap the timeout has already been running on. They differ only in whether the
// transport said the input was gone.
//
// The told arm fills at that instant exactly, with the clock never advanced
// again: an equality rather than a bound, because "sooner" is only interesting
// if it means no clock reading was consulted at all. The silent arm is the same
// outage with the socket left open, which is every UDP and RTP outage there is,
// and it pays the loss timeout. The state they converge on is
// TestSourceLostAndSilenceReachTheSameState's.
func TestATransportLossFillsWithoutWaitingOutTheLossTimeout(t *testing.T) {
	t.Parallel()
	units := ladderFixture(readFixture(t))
	caught := fixtureSpan(units)

	closed := startFilledLadder(t)
	closed.feed(units)
	closed.starve(caught)
	told := closed.clock.Now()
	closed.say(api.SourceLost)
	if err := closed.stop(); err != nil {
		t.Fatalf("Drain, transport-loss arm: %v", err)
	}

	silent := startFilledLadder(t)
	silent.feed(units)
	silent.starve(caught + 3*fillTimeout)
	if err := silent.stop(); err != nil {
		t.Fatalf("Drain, silence arm: %v", err)
	}

	lostAt, filled := closed.states.enteredAt(monitor.ChannelFiller)
	if !filled {
		t.Fatalf("SourceLost reached a running channel and it never filled; states: %v",
			closed.states.states)
	}
	silentAt, waited := silent.states.enteredAt(monitor.ChannelFiller)
	if !waited {
		t.Fatalf("the silence path never filled, so this measures nothing; states: %v",
			silent.states.states)
	}

	if !lostAt.Equal(told) {
		t.Errorf("the transport said the input was gone at %v and the channel filled at %v; "+
			"it moved the clock %v to reach a decision it had already been handed",
			told.Sub(sinkEpoch), lostAt.Sub(sinkEpoch), lostAt.Sub(told))
	}
	// One poll of slack, and no more: the silence clause is evaluated on the
	// deadline cadence, so its verdict lands on the first poll at or after the
	// timeout rather than on the timeout itself.
	if waitedFor := silentAt.Sub(told); waitedFor < fillTimeout-pollStep {
		t.Errorf("silence alone filled %v after the same instant, inside the %v loss timeout — "+
			"so the two arms differ by something other than the timeout",
			waitedFor, fillTimeout)
	}
}

// fixtureSpan is how far the fixture's arrival stamps run past the instant the
// channel opened, rounded up to the deadline poll the clock is advanced in.
func fixtureSpan(units []fixtureUnit) time.Duration {
	var span time.Duration
	for _, unit := range units {
		if unit.arrivalOffset > span {
			span = unit.arrivalOffset
		}
	}
	return (span/pollStep + 1) * pollStep
}

// TestAFilledTrackEntersTheSinkUnderTheLiveConfiguration is the first acceptance
// criterion and the one every other one rests on: what the generator produced
// reached the store as ordinary segments of the live Configuration, on the grid,
// under the live init.
//
// The three facts are asserted separately because they fail separately. A wrong
// ConfigID writes into a namespace no document advertises; a wrong grid position
// writes a segment whose number names another instant; a second init is a player
// re-initialisation at the switchover, which is the one thing GEN-4 exists to
// avoid.
func TestAFilledTrackEntersTheSinkUnderTheLiveConfiguration(t *testing.T) {
	t.Parallel()
	run := startFilledLadder(t)
	run.feed(ladderFixture(readFixture(t)))
	run.starve(20 * time.Second)
	if err := run.stop(); err != nil {
		t.Fatalf("Drain: %v", err)
	}

	positions := run.states.filled["v720"]
	if len(positions) == 0 {
		t.Fatalf("the ladder stopped for 20s and nothing was filled; states: %v", run.states.states)
	}

	grid := ladderGrid()
	for _, seg := range positions[:len(positions)-1] {
		// The last one is still open when the channel stops, so it is the one
		// position whose bytes are not yet in the store.
		data := readSegment(t, run, "v720", seg)
		if got, want := decodeTime(t, data), uint64(seg*grid.SegmentDuration); got != want {
			t.Errorf("filled position %d of v720 carries tfdt %d, want the grid's own %d (TIME-3)",
				seg, got, want)
		}
	}

	// One init, byte for byte. The generator was handed the live records through
	// api.SlateTarget.ParamSets, so the packager built no second one and the
	// stored init is still the version the Configuration opened with.
	before, err := run.segments.ReadInit(ladderRef("v720"), firstInitVersion)
	if err != nil {
		t.Fatalf("reading v720's init: %v", err)
	}
	if _, err := run.segments.ReadInit(ladderRef("v720"), firstInitVersion+1); err == nil {
		t.Errorf("a filler span stored a second init for v720; a player crossing the "+
			"switchover would have to load it (%d bytes in v1)", len(before))
	}
}

// TestLiveToFillerToLiveIsOneUnbrokenRun is the criterion a player experiences:
// across the whole cycle the numbering never skips a position and never repeats
// one.
//
// Both halves matter and they fail in opposite directions. A skipped position is
// a hole — an EXT-X-GAP in HLS and a 404 in a $Number$ DASH Period — and a
// repeated one is an overlap the archive cannot resolve at harvest (ADR-0004).
func TestLiveToFillerToLiveIsOneUnbrokenRun(t *testing.T) {
	t.Parallel()
	const outage = 20 * time.Second

	units := ladderFixture(readFixture(t))
	run := startFilledLadder(t)
	run.feed(units)
	run.starve(outage)
	run.feed(afterOutage(units, outage))
	run.starve(2 * sinkSegment)
	if err := run.stop(); err != nil {
		t.Fatalf("Drain: %v", err)
	}

	if len(run.states.filled["v720"]) == 0 {
		t.Fatalf("nothing was filled across a %s outage; states: %v", outage, run.states.states)
	}

	for _, track := range ladderTrackIDs() {
		stored := run.segments.SegmentNumbers(ladderRef(track))
		if len(stored) < 2 {
			t.Fatalf("track %s produced %d segments across live→filler→live", track, len(stored))
		}
		for i := 1; i < len(stored); i++ {
			if stored[i] != stored[i-1]+1 {
				t.Errorf("track %s went from position %d to %d — %d positions with no segment in them",
					track, stored[i-1], stored[i], stored[i]-stored[i-1]-1)
			}
		}
	}

	// And in the documents, which is where the criterion is actually stated. The
	// store holding a contiguous run is the mechanism; what a player is handed is
	// a media playlist with no EXT-X-GAP in it and a $Number$ range whose every
	// position answers 200 — the same range both protocols address, so fetching
	// it proves the DASH Period has no hole in it too.
	origin := originOver(t, run)
	for _, track := range ladderTrackIDs() {
		stored := run.segments.SegmentNumbers(ladderRef(track))
		playlist := fetch(t, origin,
			"/channels/ch-a/hls/"+string(track)+".m3u8?nowMS="+decimal(run.clock.Now().UnixMilli()))
		if bytes.Contains(playlist, []byte("#EXT-X-GAP")) {
			t.Errorf("%s's media playlist carries EXT-X-GAP across live→filler→live:\n%s",
				track, playlist)
		}
		for _, seg := range stored {
			fetch(t, origin, "/channels/ch-a/1/"+string(track)+"/"+decimal(seg)+".m4s")
		}
	}
}

// TestTheFillerSpanIsBracketedOnTheTimeline: filler.opened at the first filled
// position and filler.closed at the return, in the frozen shapes, carrying the
// Configuration the span ran under and grid boundaries rather than clock reads.
//
// The instants are the assertion with teeth. A row stamped with the tick that
// decided the switch would be a fraction of a segment away from any position a
// catch-up view could regenerate the span over (ARC-3), and the two would
// disagree by however long the poll interval happens to be.
//
// Every phase of a segment, by ending the feed that much earlier: which tick
// first finds a track awaiting fill, and whether another track has a position
// to deliver on it, moves with where the loss lands against the deadline poll,
// and on one phase the joining track's row passed by luck (#603).
func TestTheFillerSpanIsBracketedOnTheTimeline(t *testing.T) {
	t.Parallel()
	units := ladderFixture(readFixture(t))
	last := units[len(units)-1].arrivalOffset
	const phases = 8
	for phase := range phases {
		end := last - time.Duration(phase)*sinkSegment/phases
		var fed []fixtureUnit
		for _, unit := range units {
			if unit.arrivalOffset <= end {
				fed = append(fed, unit)
			}
		}
		t.Run(fmt.Sprintf("end=%s", end), func(t *testing.T) { fillerSpanIsBracketed(t, fed, units) })
	}
}

func fillerSpanIsBracketed(t *testing.T, fed, units []fixtureUnit) {
	const outage = 20 * time.Second

	run := startFilledLadder(t)
	run.feed(fed)
	run.starve(outage)
	run.feed(afterOutage(units, outage))
	run.starve(fillHysteresis + 2*sinkSegment)
	if err := run.stop(); err != nil {
		t.Fatalf("Drain: %v", err)
	}

	opened, closed := fillerSpans(t, run)
	if len(opened) != 1 || len(closed) != 1 {
		t.Fatalf("one outage recorded %d filler.opened and %d filler.closed rows, want one of each",
			len(opened), len(closed))
	}
	for _, id := range []api.ConfigID{opened[0].ConfigID, closed[0].ConfigID} {
		if id != 1 {
			t.Errorf("a filler row names Configuration %d, want the live 1", id)
		}
	}

	grid := ladderGrid()
	for name, at := range map[string]time.Time{"filler.opened": opened[0].From, "filler.closed": closed[0].To} {
		if !timing.InstantOfSegment(grid, timing.SegmentAt(grid, at)).Equal(at) {
			t.Errorf("%s is stamped %s, which is not a grid boundary", name, at)
		}
	}
	if !closed[0].To.After(opened[0].From) {
		t.Errorf("the span runs from %s to %s, which is not a span", opened[0].From, closed[0].To)
	}

	// The rows name exactly the positions that were filled, which is what makes
	// the pair the instruction a catch-up view regenerates from.
	first := run.states.filled["v720"][0]
	if got := timing.SegmentAt(grid, opened[0].From); got != first {
		t.Errorf("filler.opened names position %d, want the first filled one %d", got, first)
	}
	last := lastFilled(run, ladderTrackIDs())
	if got := timing.SegmentAt(grid, closed[0].To); got != last+1 {
		t.Errorf("filler.closed names position %d, want the boundary after the last filled one, %d",
			got, last+1)
	}

	// And every filled track is named, once, by the row whose From is no later
	// than its first filled position — the opening row, or the row a track
	// joining the open span wrote where it joined (#566). On this fixture audio
	// is declared lost a tick after video, so a-main joins one position late,
	// which is the ordinary shape of a whole loss and not a corner of it.
	named := map[api.TrackID]time.Time{}
	for _, row := range append(opened, fillerJoins(t, run)...) {
		if len(row.Tracks) == 0 {
			t.Errorf("a filler.opened row at %s names no track; a row this build writes names what it fills", row.From)
		}
		for _, track := range row.Tracks {
			if _, twice := named[track]; twice {
				t.Errorf("%s is named by two filler.opened rows of one span", track)
			}
			named[track] = row.From
		}
	}
	for _, track := range ladderTrackIDs() {
		positions := run.states.filled[track]
		at, ok := named[track]
		switch {
		case len(positions) == 0:
			continue
		case !ok:
			t.Errorf("%s was filled at %v and no filler.opened row names it", track, positions)
		case timing.SegmentAt(grid, at) > positions[0]:
			t.Errorf("%s was filled from position %d and named only from position %d", track,
				positions[0], timing.SegmentAt(grid, at))
		}
	}
}

// TestAFillThatGeneratesNothingStillBracketsASpan is #279, on the shape the #271
// investigation measured on the SRT lane: cut at 42.13, the encoder's new IDR at
// 43.54, both inside [42, 44). Here the cut is at 4.13 and the return at 5.54,
// both inside position [4, 6).
//
// The transport reports the loss, so the channel reaches FILLER on the spot, with
// the clock inside a position the old run is still writing. That position is the
// ingest's, and the returning feed is already in it before the clock leaves it, so
// the generator never gets a position of its own. The state machine still went
// LIVE → FILLER → LIVE, and the timeline has to say so: one span, opened and
// closed on the same grid boundary, the one where the fill would have taken over.
// Holding no position, the span gives a catch-up view nothing to regenerate and a
// harvest nothing to elide.
func TestAFillThatGeneratesNothingStillBracketsASpan(t *testing.T) {
	t.Parallel()
	const (
		cut  = 4130 * time.Millisecond
		back = 5540 * time.Millisecond
	)

	units := ladderFixture(readFixture(t))
	var before []fixtureUnit
	for _, unit := range units {
		if unit.arrivalOffset < cut {
			before = append(before, unit)
		}
	}

	run := startFilledLadder(t)
	run.feed(before)
	run.starve(cut - cut%pollStep)
	run.say(api.SourceLost)
	run.feed(restartedAfter(units, back))
	run.starve(fillHysteresis + 2*sinkSegment)
	if err := run.stop(); err != nil {
		t.Fatalf("Drain: %v", err)
	}

	filledAt, filler := run.states.enteredAt(monitor.ChannelFiller)
	if !filler {
		t.Fatalf("the transport reported the loss and the channel never reached FILLER; states: %v",
			run.states.states)
	}
	if _, live := run.states.enteredAtAfter(monitor.ChannelLive, filledAt); !live {
		t.Fatalf("the feed came back and the channel never left FILLER; states: %v", run.states.states)
	}
	for _, track := range ladderTrackIDs() {
		if filled := run.states.filled[track]; len(filled) != 0 {
			t.Fatalf("track %s was filled at %v, so the generator had a position and this measures "+
				"nothing", track, filled)
		}
	}

	opened, closed := fillerSpans(t, run)
	if len(opened) != 1 || len(closed) != 1 {
		t.Fatalf("LIVE → FILLER → LIVE recorded %d filler.opened and %d filler.closed rows, want one "+
			"of each", len(opened), len(closed))
	}
	grid := ladderGrid()
	boundary := timing.InstantOfSegment(grid, timing.SegmentAt(grid, sinkEpoch.Add(cut))+1)
	if !opened[0].From.Equal(boundary) || !closed[0].To.Equal(boundary) {
		t.Errorf("the span runs from %s to %s, want it opened and closed on %s, the boundary after the "+
			"position the ingest held", opened[0].From.Sub(sinkEpoch), closed[0].To.Sub(sinkEpoch),
			boundary.Sub(sinkEpoch))
	}
	for _, id := range []api.ConfigID{opened[0].ConfigID, closed[0].ConfigID} {
		if id != 1 {
			t.Errorf("a filler row names Configuration %d, want the live 1", id)
		}
	}
}

// TestAFillThatGeneratesNothingIsClosedOnShutdown is #279's other half: a channel
// stopped while it is on FILLER and before the generator has written a position
// still leaves a closed span, rather than no span or one a replay reads as
// running.
func TestAFillThatGeneratesNothingIsClosedOnShutdown(t *testing.T) {
	t.Parallel()
	const cut = 4130 * time.Millisecond

	var before []fixtureUnit
	for _, unit := range ladderFixture(readFixture(t)) {
		if unit.arrivalOffset < cut {
			before = append(before, unit)
		}
	}

	run := startFilledLadder(t)
	run.feed(before)
	run.starve(cut - cut%pollStep)
	run.say(api.SourceLost)
	if err := run.stop(); err != nil {
		t.Fatalf("Drain: %v", err)
	}

	if _, filler := run.states.enteredAt(monitor.ChannelFiller); !filler {
		t.Fatalf("the transport reported the loss and the channel never reached FILLER; states: %v",
			run.states.states)
	}
	opened, closed := fillerSpans(t, run)
	if len(opened) != 1 || len(closed) != 1 {
		t.Fatalf("a channel stopped on FILLER recorded %d filler.opened and %d filler.closed rows, "+
			"want one of each", len(opened), len(closed))
	}
	if closed[0].To.Before(opened[0].From) {
		t.Errorf("the span runs from %s to %s", opened[0].From.Sub(sinkEpoch), closed[0].To.Sub(sinkEpoch))
	}
}

// TestRecoveryReanchorsIntoANewIntervalWithoutMovingTheGrid: the input comes back
// on its own clock, the existing TIME-8/DEMUX-10 path opens the next Interval,
// and availabilityStartTime, the ConfigID and the store's numbering all stay
// exactly where they were.
//
// The restart is the encoder's own — timestamps back to where they started,
// arrival carrying on — because that is what re-anchors. An outage where the mux
// kept counting is one continuous timeline with a hole in it and re-anchors
// nothing, which TestAStarvedChannelIsLiveAgainWhenItsInputsComeBack already
// covers.
func TestRecoveryReanchorsIntoANewIntervalWithoutMovingTheGrid(t *testing.T) {
	t.Parallel()
	const outage = 20 * time.Second

	units := ladderFixture(readFixture(t))
	run := startFilledLadder(t)
	run.feed(units)
	run.starve(outage)
	run.feed(restartedAfter(units, outage))
	run.starve(fillHysteresis + 2*sinkSegment)
	if err := run.stop(); err != nil {
		t.Fatalf("Drain: %v", err)
	}

	if len(run.states.filled["v720"]) == 0 {
		t.Fatalf("the input was down for %s and nothing filled it; states: %v",
			outage, run.states.states)
	}

	var intervals []api.IntervalOpened
	var configs []api.ConfigurationOpened
	for _, event := range channelEvents(t, run.events) {
		switch e := event.(type) {
		case api.IntervalOpened:
			intervals = append(intervals, e)
		case api.ConfigurationOpened:
			configs = append(configs, e)
		}
	}

	if len(intervals) < 2 {
		t.Fatalf("recovery from a filled span opened %d Intervals, want the opening one plus the re-anchor",
			len(intervals))
	}
	if len(configs) != 1 {
		t.Fatalf("a re-anchor after a filler span minted %d Configurations, want 1 — nothing about "+
			"the format changed", len(configs))
	}
	if got, want := intervals[len(intervals)-1].ConfigID, configs[0].ConfigID; got != want {
		t.Errorf("the re-anchored Interval belongs to Configuration %d, want %d", got, want)
	}
	if got, want := configs[0].Grid.AvailabilityStart, timing.Epoch(); !got.Equal(want) {
		t.Errorf("availabilityStartTime is %s across live→filler→live, want the immutable %s", got, want)
	}

	// Zero overlapping positions, which is the store's own claim and the one a
	// re-anchor can break: an anchor snapped below what filler already published
	// would try to rewrite it.
	for _, track := range ladderTrackIDs() {
		stored := run.segments.SegmentNumbers(ladderRef(track))
		for i := 1; i < len(stored); i++ {
			if stored[i] <= stored[i-1] {
				t.Errorf("track %s stored position %d after %d — the numbering went backwards "+
					"across the re-anchor", track, stored[i], stored[i-1])
			}
		}
	}
	for _, refusal := range run.states.refused {
		t.Errorf("the archive refused %s position %d across live→filler→live: %v",
			refusal.track, refusal.seg, refusal.cause)
	}
}

// TestATrackIsNamedInASpanFromItsOwnFirstFilledPosition is #692: the transport
// says the input is gone (every track lost on one tick), and the audio had
// reached one position further than the video. The span opens at video's first
// filled position, and audio's fill starts one later, because its ingest
// already wrote the position the span opens at. The opening row named every
// track waiting to be filled, audio included, from the span's start, so a node
// whose store misses audio's real media there regenerated it as slate. Each
// track is now named from its own first filled position: that real position is
// a 404, and every filled position still regenerates byte for byte.
func TestATrackIsNamedInASpanFromItsOwnFirstFilledPosition(t *testing.T) {
	t.Parallel()
	units := ladderFixture(readFixture(t))
	span := fixtureSpan(units)
	for _, video := range []api.TrackID{"v1080", "v720", "v540"} {
		units = silenceBetween(units, video, span-sinkSegment-sinkSegment/2, span+time.Hour)
	}
	run := startFilledLadder(t)
	run.feed(units)
	run.starve(span)
	run.say(api.SourceLost)
	run.starve(3 * sinkSegment)
	if err := run.stop(); err != nil {
		t.Fatalf("Drain: %v", err)
	}

	grid := ladderGrid()
	video, audio := run.states.filled["v720"], run.states.filled["a-main"]
	if len(video) == 0 || len(audio) == 0 || audio[0] <= video[0] {
		t.Fatalf("the fixture is about audio's fill starting after the span opens; video filled %v, audio %v",
			video, audio)
	}
	named := map[api.TrackID]int64{}
	for _, row := range append(fillerSpansOpened(t, run), fillerJoins(t, run)...) {
		for _, track := range row.Tracks {
			named[track] = timing.SegmentAt(grid, row.From)
		}
	}
	for _, track := range ladderTrackIDs() {
		if filled := run.states.filled[track]; len(filled) > 0 && named[track] != filled[0] {
			t.Errorf("%s is named in the span from position %d and was first filled at %d", track,
				named[track], filled[0])
		}
	}

	view := originWithNothingStored(t, run)
	real := audio[0] - 1
	if code := getFrom(t, view, "a-main", real); code != http.StatusNotFound {
		t.Errorf("a-main position %d is real media, below its own first filled position %d, missed by this "+
			"node's store, and answered %d; want 404, not slate", real, audio[0], code)
	}
	requireRegenerated(t, run, ladderTrackIDs()...)
}

// TestATrackNamedButNeverFilledLeavesTheSpanWhereItBegan is #692's other half,
// on #279's shape: the transport reports the loss inside a position the old run
// is still writing, so the span is held open naming every track before the
// generator writes anything. The video comes back inside that position and
// audio does not. Video was named and never filled, so its leaving has nothing
// the generator wrote to date it by; it was once not written at all, and a read
// took video as filled from the span's start to its end. It now leaves where
// its part began, and its real positions are a 404 on a store miss.
func TestATrackNamedButNeverFilledLeavesTheSpanWhereItBegan(t *testing.T) {
	t.Parallel()
	const (
		cut  = 4130 * time.Millisecond
		back = 5540 * time.Millisecond
	)

	units := ladderFixture(readFixture(t))
	var before, video []fixtureUnit
	for _, unit := range units {
		if unit.arrivalOffset < cut {
			before = append(before, unit)
		}
	}
	for _, unit := range restartedAfter(units, back) {
		if unit.track != "a-main" {
			video = append(video, unit)
		}
	}

	run := startFilledLadder(t)
	run.feed(before)
	run.starve(cut - cut%pollStep)
	run.say(api.SourceLost)
	run.feed(video)
	run.starve(fillHysteresis + 2*sinkSegment)
	if err := run.stop(); err != nil {
		t.Fatalf("Drain: %v", err)
	}

	if filled := run.states.filled["v720"]; len(filled) != 0 {
		t.Fatalf("v720 was filled at %v, so this measures a track that delivered", filled)
	}
	if len(run.states.filled["a-main"]) == 0 {
		t.Fatal("audio stayed lost and was never filled, so the span did not stay open")
	}
	view := originWithNothingStored(t, run)
	grid := ladderGrid()
	for _, seg := range run.segments.SegmentNumbers(ladderRef("v720")) {
		if seg <= timing.SegmentAt(grid, sinkEpoch.Add(cut)) {
			continue
		}
		if code := getFrom(t, view, "v720", seg); code != http.StatusNotFound {
			t.Errorf("v720 position %d is real media the generator never wrote, missed by this node's "+
				"store, and answered %d; want 404, not slate", seg, code)
		}
	}
	requireRegenerated(t, run, ladderTrackIDs()...)
}

// TestASpanHeldWhileTheMediaIsAheadOfTheClockNamesOnlyWhatItFills is the #696
// review's case: the whole fixture arrives, its stamps run seconds ahead of
// the channel's clock, and the transport reports the loss. holdFillerSpan holds
// the span on the boundary after the clock's position, where every track's
// ingest has already written, so no track is left to name there. A row naming
// no track is read as naming every track, so a read then regenerated real media
// on every track as slate. The span is now held where the first fill can
// start, naming the tracks that start there. Every position no track was
// filled at is a 404 on a node holding nothing, and every filled one
// regenerates byte for byte.
func TestASpanHeldWhileTheMediaIsAheadOfTheClockNamesOnlyWhatItFills(t *testing.T) {
	t.Parallel()
	for _, early := range []time.Duration{0, time.Second, 2 * time.Second, 3 * time.Second} {
		t.Run(early.String(), func(t *testing.T) {
			run := startFilledLadder(t)
			run.feed(ladderFixture(readFixture(t)))
			run.starve(early)
			run.say(api.SourceLost)
			run.starve(12 * time.Second)
			if err := run.stop(); err != nil {
				t.Fatalf("Drain: %v", err)
			}

			for _, event := range channelEvents(t, run.events) {
				if row, opened := event.(api.FillerOpened); opened && len(row.Tracks) == 0 {
					t.Errorf("a filler.opened row at %s names no track, which every reader takes as every track",
						row.From.Sub(sinkEpoch))
				}
			}
			view := originWithNothingStored(t, run)
			for _, track := range ladderTrackIDs() {
				filled := run.states.filled[track]
				for _, seg := range run.segments.SegmentNumbers(ladderRef(track)) {
					if slices.Contains(filled, seg) {
						continue
					}
					if code := getFrom(t, view, track, seg); code != http.StatusNotFound {
						t.Errorf("%s position %d holds real media, missed by this node's store, and answered %d; "+
							"want 404, not slate", track, seg, code)
					}
				}
			}
			requireRegenerated(t, run, ladderTrackIDs()...)
		})
	}
}

// fillerSpansOpened is the run's span-opening rows.
func fillerSpansOpened(t *testing.T, run *starvedRun) []api.FillerOpened {
	t.Helper()
	opened, _ := fillerSpans(t, run)
	return opened
}

// originWithNothingStored is a node reading the run's log over an empty store,
// at a view instant a segment past the run's clock.
func originWithNothingStored(t *testing.T, run *starvedRun) *output.Origin {
	t.Helper()
	view, err := output.NewOrigin(output.OriginOptions{
		Store:    store.NewMemory(store.Options{}),
		Timeline: run.events,
		Clock:    timing.NewScriptedClock(run.clock.Now().Add(sinkSegment)),
		Window:   func(api.ChannelID) time.Duration { return 60 * time.Second },
		Slate: func(api.ChannelID) output.SlateSource {
			return output.SlateSource{Generator: slate.New(slate.Options{}), Chunk: 500 * time.Millisecond}
		},
	})
	if err != nil {
		t.Fatalf("NewOrigin: %v", err)
	}
	return view
}

// getFrom is one segment request's status.
func getFrom(t *testing.T, view *output.Origin, track api.TrackID, seg int64) int {
	t.Helper()
	request := httptest.NewRequest(http.MethodGet,
		"/channels/ch-a/1/"+string(track)+"/"+strconv.FormatInt(seg, 10)+".m4s", nil)
	response := httptest.NewRecorder()
	view.ServeHTTP(response, request)
	return response.Code
}

// TestATrackThatRecoversInsideAnOpenSpanIsNotSlateOnAStoreMiss is #664: the
// whole ladder is lost, the video legs come back while audio stays lost, so the
// span stays open. Each video leg's leaving is a row (a FillerClosed naming it,
// at the position after the last one the generator wrote for it), and a node
// whose store misses that leg's real positions (a refused or corrupt pack, a
// RAM-only node past its ring; here a node holding nothing) answers 404 for
// them rather than slate cached for an hour over live picture. Its filled
// positions before the return still regenerate, and audio's still do.
func TestATrackThatRecoversInsideAnOpenSpanIsNotSlateOnAStoreMiss(t *testing.T) {
	t.Parallel()
	const outage = 20 * time.Second

	units := ladderFixture(readFixture(t))
	var video []fixtureUnit
	for _, unit := range restartedAfter(units, outage) {
		if unit.track != "a-main" {
			video = append(video, unit)
		}
	}
	run := startFilledLadder(t)
	run.feed(units)
	run.starve(outage)
	run.feed(video)
	run.starve(fillHysteresis + 2*sinkSegment)

	grid := ladderGrid()
	left := map[api.TrackID]int64{}
	open := false
	for _, event := range channelEvents(t, run.events) {
		switch e := event.(type) {
		case api.FillerOpened:
			open = true
		case api.FillerClosed:
			if len(e.Tracks) == 0 {
				open = false
			}
			for _, track := range e.Tracks {
				left[track] = timing.SegmentAt(grid, e.To)
			}
		}
	}
	if !open {
		t.Fatal("the span closed with audio still lost; this fixture is about a span that stays open")
	}
	// Everything below reads what the sink recorded (states.filled, the store),
	// so the run stops first: reading it while Drain still writes is the race the
	// -race build is right to fail (the recordingStates comment says the same).
	if err := run.stop(); err != nil {
		t.Fatalf("Drain: %v", err)
	}

	view, err := output.NewOrigin(output.OriginOptions{
		Store:    store.NewMemory(store.Options{}),
		Timeline: run.events,
		Clock:    timing.NewScriptedClock(run.clock.Now().Add(sinkSegment)),
		Window:   func(api.ChannelID) time.Duration { return 60 * time.Second },
		Slate: func(api.ChannelID) output.SlateSource {
			return output.SlateSource{Generator: slate.New(slate.Options{}), Chunk: 500 * time.Millisecond}
		},
	})
	if err != nil {
		t.Fatalf("NewOrigin: %v", err)
	}
	get := func(track api.TrackID, seg int64) int {
		request := httptest.NewRequest(http.MethodGet,
			"/channels/ch-a/1/"+string(track)+"/"+strconv.FormatInt(seg, 10)+".m4s", nil)
		response := httptest.NewRecorder()
		view.ServeHTTP(response, request)
		return response.Code
	}

	for _, track := range []api.TrackID{"v1080", "v720", "v540"} {
		filled := run.states.filled[track]
		if len(filled) == 0 {
			t.Fatalf("%s was never filled across a %s outage", track, outage)
		}
		at := filled[len(filled)-1] + 1
		switch recorded, named := left[track]; {
		case !named:
			t.Errorf("%s came back inside the open span and no filler.closed row names it", track)
		case recorded != at:
			t.Errorf("%s left the span at position %d, want the one after the last it was filled, %d",
				track, recorded, at)
		}
		stored := run.segments.SegmentNumbers(ladderRef(track))
		var real []int64
		for _, seg := range stored {
			if seg >= at {
				real = append(real, seg)
			}
		}
		if len(real) == 0 {
			t.Fatalf("%s stored nothing after it came back", track)
		}
		for _, seg := range real {
			if code := get(track, seg); code != http.StatusNotFound {
				t.Errorf("%s position %d is real media, missed by this node's store, and answered %d; want 404, "+
					"not slate over live picture", track, seg, code)
			}
		}
		if code := get(track, filled[len(filled)-1]); code != http.StatusOK {
			t.Errorf("%s position %d was filled and answered %d; want it regenerated", track, filled[len(filled)-1], code)
		}
	}
	if audio := run.states.filled["a-main"]; len(audio) == 0 || get("a-main", audio[len(audio)-1]) != http.StatusOK {
		t.Errorf("audio is still filled and its last filled position is not regenerated: %v", audio)
	}
}

// TestTheLastFilledPositionBeforeRealMediaRegeneratesByteForByte is #693: the
// last filled position of a track ends on the slate's own cadence, so the bytes
// that went out live are the bytes a node holding none of the span regenerates.
// Audio is the case that differed: a 2 s position holds 93.75 AAC frames, so the
// step from the slate's last frame to the returning feed's first depends on the
// feed's phase, and the packager measured the held sample to it (1280 ticks
// live, 1024 regenerated). Video, a whole 50 frames a position, never differed.
// Two shapes: the whole ladder returning, and video returning first and then
// audio while the span stays open for it.
func TestTheLastFilledPositionBeforeRealMediaRegeneratesByteForByte(t *testing.T) {
	t.Parallel()
	const outage = 20 * time.Second
	units := ladderFixture(readFixture(t))
	span := fixtureSpan(units)
	videoAfter := func(by time.Duration) []fixtureUnit {
		var video []fixtureUnit
		for _, unit := range restartedAfter(units, by) {
			if unit.track != "a-main" {
				video = append(video, unit)
			}
		}
		return video
	}

	t.Run("whole ladder returns", func(t *testing.T) {
		run := startFilledLadder(t)
		run.feed(units)
		run.starve(outage)
		run.feed(restartedAfter(units, outage))
		run.starve(fillHysteresis + 2*sinkSegment)
		if err := run.stop(); err != nil {
			t.Fatalf("Drain: %v", err)
		}
		requireRealMediaAfterTheFill(t, run, "a-main")
		requireRegenerated(t, run, ladderTrackIDs()...)
	})
	t.Run("audio returns after video", func(t *testing.T) {
		run := startFilledLadder(t)
		run.feed(units)
		run.starve(outage)
		run.feed(videoAfter(outage))
		run.starve(fillHysteresis + 2*sinkSegment)
		run.starve(span + outage - fillHysteresis - 2*sinkSegment)
		run.feed(restartedAfter(units, 2*outage+span))
		run.starve(fillHysteresis + 2*sinkSegment)
		if err := run.stop(); err != nil {
			t.Fatalf("Drain: %v", err)
		}
		requireRealMediaAfterTheFill(t, run, "a-main")
		requireRegenerated(t, run, ladderTrackIDs()...)
	})
}

// requireRealMediaAfterTheFill fails a run whose track was not filled or whose
// real media did not resume right after its last filled position: the boundary
// #693 is about.
func requireRealMediaAfterTheFill(t *testing.T, run *starvedRun, track api.TrackID) {
	t.Helper()
	filled := run.states.filled[track]
	if len(filled) == 0 {
		t.Fatalf("%s was never filled", track)
	}
	last := filled[len(filled)-1]
	if !slices.Contains(run.segments.SegmentNumbers(ladderRef(track)), last+1) {
		t.Fatalf("%s's real media did not resume at %d, after its last filled position", track, last+1)
	}
}

// TestARealUnitBeatsAGeneratedOneForTheSameGridPosition is "live is preferred"
// where it is actually decidable: the positions the returning feed reaches while
// the fill is still open on them.
//
// Every one of those is a position both producers could serve, and the rule is
// that the generator does not serve it — the slate for it is discarded at the
// moment it would have been produced rather than queued behind media that is
// already published. So the assertion is that no position the ingest reached was
// also filled.
//
// # Where the overlap is, and why it is not a race
//
// It is on the unit path and not on a tick. Each returning unit runs the open
// fill up to the position before its own (fillToMeet), so the feed's first unit
// for 611 offers the generator 610 — which the feed's own earlier units have
// already published — and the first for 612 offers it 611. Both producers are
// therefore standing on one position, on one goroutine, in a fixed order, once
// per position of the returning run. The hysteresis is what keeps the fill open
// across them.
//
// # Where the outage ends, and why it is a poll short of the resume
//
// The media comes back one poll before the clock enters the position it comes
// back into, and that is the whole difference between a rule and a coin flip
// (#20). A fill covers every position up to and including the one the clock is
// in — that is what keeps a slate channel's freshness under d, see
// TestASlateChannelStaysFresh — so the instant the clock enters a position with
// nothing arriving on it, the generator takes it, and it is right to: it cannot
// prefer media that has not arrived. A run that let the clock reach the resume
// position first was therefore not measuring the rule at all. It was measuring
// which of a feed and a tick got there first, and it passed only while the
// harness was dropping the tick — which is why it began failing the moment the
// barriers stopped dropping any.
//
// filledThrough below is what keeps the rest honest: the generator's cursor has
// to have reached the position immediately below the resume, because that is
// what makes every position from the resume on one it was about to write. A run
// whose fill had stopped short would have nothing to discard, and would pass by
// measuring nothing.
func TestARealUnitBeatsAGeneratedOneForTheSameGridPosition(t *testing.T) {
	t.Parallel()
	const outage = 20 * time.Second

	units := ladderFixture(readFixture(t))
	run := startFilledLadder(t)
	run.feed(units)
	run.starve(outage - pollStep)

	// The media comes back and the fill stays open for a whole hysteresis window
	// after it, which is the overlap this test is about. Without it there is no
	// instant at which both producers can serve one position, and the rule would
	// be unfalsifiable.
	run.feed(afterOutage(units, outage))
	run.starve(pollStep + fillHysteresis)
	if err := run.stop(); err != nil {
		t.Fatalf("Drain: %v", err)
	}

	grid := ladderGrid()
	live := timing.SegmentAt(grid, sinkEpoch.Add(outage))

	overlap := false
	for _, track := range ladderTrackIDs() {
		// The fill abutted the position the ingest resumed at, which is what
		// makes every position from there on contested: the generator's cursor
		// stood at live and the clock walked past it with media already
		// published there.
		if !filledThrough(run, track, live-1) {
			t.Errorf("track %s was never filled up to position %d, so the ingest resumed at a "+
				"position no generator was about to serve and this measures nothing; filled: %v",
				track, live-1, run.states.filled[track])
		}
		for _, seg := range run.states.filled[track] {
			if seg < live {
				continue
			}
			overlap = true
			t.Errorf("track %s was filled at position %d, which the ingest had already reached — "+
				"the generated unit should have been discarded there, not written", track, seg)
		}
	}
	if overlap {
		t.Logf("the ingest resumed at %s, position %d", sinkEpoch.Add(outage), live)
	}
}

// filledThrough reports whether a track's fill reached a position.
func filledThrough(run *starvedRun, track api.TrackID, seg int64) bool {
	for _, filled := range run.states.filled[track] {
		if filled == seg {
			return true
		}
	}
	return false
}

// TestAFilledChannelReportsFillerPerTrackAndPerChannel is the MON-11 half: the
// channel reaches FILLER, it is entered once so the state's own time-in-state
// series measures the whole span, and every rendition has its own fill counter.
//
// The per-track counters are not a duplicate of the channel state. FILLER says
// every track is on slate right now; the counters say which tracks and over which
// positions, which is the only shape a partial loss has — and the only thing a
// reconciliation against the archive can be run against, since a filled segment
// is never stored (ARC-2).
func TestAFilledChannelReportsFillerPerTrackAndPerChannel(t *testing.T) {
	t.Parallel()
	run := startFilledLadder(t)
	run.feed(ladderFixture(readFixture(t)))
	run.starve(20 * time.Second)
	if err := run.stop(); err != nil {
		t.Fatalf("Drain: %v", err)
	}

	if !run.states.sawState(monitor.ChannelFiller) {
		t.Fatalf("a channel serving slate on every rendition never reported FILLER; states: %v",
			run.states.states)
	}

	// Entered once. The time-in-state gauge is derived from the instant the state
	// was last entered, so a state re-reported every tick would restart its own
	// clock and never show an outage as long as it was.
	entries := 0
	for i, state := range run.states.states {
		if state == monitor.ChannelFiller && (i == 0 || run.states.states[i-1] != monitor.ChannelFiller) {
			entries++
		}
	}
	if entries != 1 {
		t.Errorf("the channel entered FILLER %d times during one outage, want 1; states: %v",
			entries, run.states.states)
	}

	for _, track := range ladderTrackIDs() {
		if len(run.states.filled[track]) == 0 {
			t.Errorf("track %s has no fill counter after a whole-channel outage; counters: %v",
				track, run.states.filled)
		}
	}

	// The log says it too, for presence.go's reason: a dashboard that knew the
	// channel was on slate while the archive did not would leave a view service
	// replaying the log unable to say when.
	if !loggedState(t, run.events, monitor.ChannelFiller) {
		t.Errorf("the timeline records no %s row for a channel that served slate", monitor.ChannelFiller)
	}
}

// TestAnUnfillableLadderStillReachesTheDeadlineBackstop is the other half of what
// MON-11's missed-deadline counter means since GEN-4. The fill runs before the
// packager's backstop on the same tick, so an outage the generator can cover is
// written before the backstop can give up on any of it but the position the
// loss landed in, and the counter moves by at most that one per track
// (TestAFillableOutageMissesAtMostOnePositionPerTrack). What is left in the
// counter is the positions the fill could not cover, and this is the reachable
// one: a Configuration whose tracks the generator refuses when it opens — which
// is what fill.go's fillable map is for, and which since GEN-2's HEVC backend is
// a narrower set than "a codec with no arm in the switch". The sibling below
// states the other outcome on a codec that used to be only this one.
//
// Four claims, and the last of them used to be a finding. The counter moves, so
// a channel slate cannot answer for still has a series; nothing was filled and
// the generator was asked only once, so the refusal was categorical rather than
// slow; and the state this channel publishes is DEGRADED and never FILLER.
//
// That last assertion is the news #22 said would come. It read the other way
// round here — FILLER, deliberately asserted so that a change to it would be
// seen — because presence.fill recorded the *detector's* verdict, which names a
// track before fillTracks discovers the generator will not take it, and so
// channel_state said a channel was serving slate while nothing here could
// produce any. #24 made presence.fill take what fill.go covered instead, and the
// word this channel publishes moved with it.
//
// The claim about the counter is unchanged and is why the pair still matters:
// segments_missed_deadline_total is what separates an unfillable channel from a
// filled one, because the state alone no longer distinguishes DEGRADED-with-
// audio-filled from DEGRADED-with-nothing-filled. It is the series MON-11 sends
// an operator to for this case, and on an outage the generator can cover it
// moves by at most one per track, the landed position.
func TestAnUnfillableLadderStillReachesTheDeadlineBackstop(t *testing.T) {
	t.Parallel()
	refusing := &unfillableSlate{}
	run := startLadderWith(t, func(o *SinkOptions) {
		filled(o)
		o.Slate = refusing
	})
	run.feed(ladderFixture(readFixture(t)))
	run.starve(4 * lastArrival)
	if err := run.stop(); err != nil {
		t.Fatalf("Drain: %v", err)
	}

	if run.states.firstMissed.IsZero() {
		t.Errorf("nothing reached the deadline backstop on a channel no generator could fill, " +
			"so segments_missed_deadline_total is flat for every outage there is")
	}
	if len(run.states.filled) != 0 {
		t.Errorf("a generator that refuses every target still filled: %v", run.states.filled)
	}
	// Refused once when the Configuration opened, and never asked again — the
	// per-Configuration question fill.go's fillable map is there to answer. A
	// generator asked on every tick of an outage it has already declined is a
	// subprocess started twice a segment once TRANS-2 puts one behind the seam.
	if refusing.generated != 0 {
		t.Errorf("the generator was asked to fill %d times after refusing the "+
			"Configuration's own Supports call", refusing.generated)
	}
	if run.states.sawState(monitor.ChannelFiller) {
		t.Errorf("the channel reported %s with nothing filled; states: %v — a state that names "+
			"what is being served must not be published by a channel serving nothing",
			monitor.ChannelFiller, run.states.states)
	}
	if !run.states.sawState(monitor.ChannelDegraded) {
		t.Errorf("a channel whose whole ladder is starved and unfillable never reported %s; "+
			"states: %v", monitor.ChannelDegraded, run.states.states)
	}
}

// The HEVC parameter sets adoptFills is asked about below. They are one real
// x265 stream's, in hexadecimal, copied here rather than imported from
// internal/slate's tests: each package in this tree keeps its own literal
// fixture bytes, and the recipe that produced these is in the comment above
// internal/slate/hevc_test.go's copies.
//
// The two picture parameter sets differ in one bit, weighted_pred_flag, which
// x265 sets from the veryfast preset upward — only ultrafast escapes it, and
// ffmpeg's own default medium has it set. Until hi265 v0.6.0 a P-skip run could
// not carry the pred_weight_table it then owes (ISO 23008-2 7.3.6.1), and that
// bit was the whole distance between a track that fills and one that is
// DEGRADED (#111). The interlaced pair is x265's interlace=tff, which still is.
const (
	hevcFixtureVPS    = "40010c01ffff01600000030090000003000003005d959809"
	hevcFixtureSPS    = "42010101600000030090000003000003005da00280802d165959a4932bc05a020000030002000003003210"
	hevcFixturePPS    = "4401c172b06240"
	hevcWeightedPPS   = "4401c172b46240"
	hevcInterlacedVPS = "40010c01ffff01600000030040000003000003005d959809"
	hevcInterlacedSPS = "42010101600000030040000003000003005da00280802d165959a4932bc05a1a0000030002000003003210"
)

// TestAnHEVCConfigurationIsFillable is the sibling of the unfillable ladder
// above, and it is the same question asked of the answer that changed: since
// GEN-2's backend landed, an HEVC Configuration is one the generator takes, so
// the map fill.go consults says so and an outage on it produces slate rather
// than a missed deadline.
//
// It is asserted at adoptFills rather than through a starved run, so that the
// answer is seen to come from the parameter sets: x265's sets with weighted
// prediction off and on both fill since hi265 v0.6.0 (#111), and the same
// stream coded interlaced is a channel that will not.
func TestAnHEVCConfigurationIsFillable(t *testing.T) {
	t.Parallel()
	grid, err := timing.NewGrid(ladderGrid(), 500*time.Millisecond)
	if err != nil {
		t.Fatalf("building the grid: %v", err)
	}
	const track api.TrackID = "v-main"

	for name, expected := range map[string]struct {
		vps, sps, pps string
		fillable      bool
	}{
		"weighted prediction off": {hevcFixtureVPS, hevcFixtureSPS, hevcFixturePPS, true},
		"weighted prediction on":  {hevcFixtureVPS, hevcFixtureSPS, hevcWeightedPPS, true},
		"interlaced":              {hevcInterlacedVPS, hevcInterlacedSPS, hevcFixturePPS, false},
	} {
		t.Run(name, func(t *testing.T) {
			sink := NewSink(SinkOptions{
				SegmentDuration: sinkSegment,
				Tracks:          []trackSpec{{id: track, kind: paramsets.KindVideo}},
				Slate:           slate.New(slate.Options{}),
			})
			sink.current = &generation{grid: grid}
			sink.observed.sets[track] = api.ParamSets{
				Codec:   api.CodecHEVC,
				Records: hevcFixtureRecords(t, expected.vps, expected.sps, expected.pps),
			}

			sink.adoptFills()
			if got := sink.slate.fillable[track]; got != expected.fillable {
				t.Errorf("adoptFills marked the HEVC video track fillable=%v, want %v", got, expected.fillable)
			}
		})
	}
}

// TestAGridThatHoldsNoWholeFrameNeverOpensAConfiguration is what #179's
// diagnostic became when #189 decided the argument under it.
//
// #179 put a line here — "this channel's grid can hold no filler", said once as
// the Configuration opened — because a 29.97 fps channel on a two-second grid has
// no filler at all: 480000 ticks is 59.94 frames of 8008, so the generator has no
// frame position to lay a frame on. What that line could not say is that the same
// arithmetic leaves the *programme* nowhere to land either — an IDR is a frame, so
// no encoder cadence divides such a d (PKG-6) — which makes a warning the wrong
// shape for it. #189 moved the refusal into timing.NewGrid, so the grid this
// channel would have warned about is one no Configuration can be opened on.
//
// The declaring channel is where it is visible from here: GEN-5 says such a
// channel may go on air before its first ingest, and this is the one that must
// not. It fails by name, permanently, with the segmentDuration to type — rather
// than opening a Configuration, going on air, and serving an empty ladder under a
// grid nothing could ever have been packaged on.
func TestAGridThatHoldsNoWholeFrameNeverOpensAConfiguration(t *testing.T) {
	t.Parallel()
	run := startDeclaredOn(t, store.NewMemory(store.Options{}), newEvents(t), func(o *SinkOptions) {
		o.FrameRate = api.Rational{Num: 30000, Den: 1001}
	})

	run.starve(4 * defaultStartGrace(sinkSegment))
	err := run.stop()

	if !errors.Is(err, hub.ErrPermanentDefect) {
		t.Fatalf("Drain returned %v for a 29.97 fps channel on a 2 s grid, want "+
			"hub.ErrPermanentDefect: no encoder cadence divides that d, so waiting for media "+
			"cannot help it", err)
	}
	// The reason is only worth having if it carries the number to type — the
	// operator's fix is arithmetic in their own document, and this sentence is
	// where they read it.
	for _, want := range []string{"30000/1001", "2.002s", "60 whole frames"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the reason %q does not name %q", err, want)
		}
	}
	if len(run.states.states) != 0 {
		t.Errorf("the channel reported %v; a grid no Configuration can be built on must produce "+
			"no Configuration and no state at all", run.states.states)
	}
}

// hevcFixtureRecords decodes the hexadecimal fixtures above into an epoch.
func hevcFixtureRecords(t *testing.T, encoded ...string) [][]byte {
	t.Helper()
	records := make([][]byte, 0, len(encoded))
	for _, one := range encoded {
		record, err := hex.DecodeString(one)
		if err != nil {
			t.Fatalf("the fixture %q is not hexadecimal: %v", one, err)
		}
		records = append(records, record)
	}
	return records
}

// unfillableSlate refuses every target it is asked about. It is a stub, which the
// rest of this file deliberately is not, because the refusal is the subject:
// internal/slate answers for every codec the committed captures carry, so no
// capture reaches this path — the AVC and AAC the ladder is built from, and now
// HEVC and Dolby beside them.
type unfillableSlate struct {
	// generated counts the Generate calls that got past Supports. It is read
	// once Drain has returned, which is the same barrier every other reading in
	// this file is taken behind.
	generated int
}

func (*unfillableSlate) Supports(api.SlateTarget) bool { return false }

func (u *unfillableSlate) Generate(api.SlateTarget, api.SlateSpan) ([]api.MediaUnit, error) {
	u.generated++
	return nil, api.ErrUnsupportedCodec
}

// TestAPartlyUnfillableLadderReportsBothHalves is the case that decides whether
// #24's rule is a rule or a special case for the ladder nothing can fill.
//
// One track is refused and the rest are not, which is not a contrivance: the
// refusals internal/slate actually makes are per track and mostly not about the
// codec — an object type, a channel configuration, a sampling frequency against
// the track's timescale — so an AVC/AAC channel with one 44.1 kHz audio
// rendition is exactly this shape, and adding a codec backend would not change
// it.
//
// The channel is DEGRADED, which it would also be with the audio *filled*, and
// that is the point rather than a weakness: the channel-level word is one word
// and AD-5 already spends it on the partial case. What separates the two
// channels is everything beside it — three renditions producing slate and one
// producing nothing, every one of them flagged missing, and the missed-deadline
// counter moving for the one the generator would not take. FILLER is the only
// reading that would be flatly false, and it is what the old rule published.
func TestAPartlyUnfillableLadderReportsBothHalves(t *testing.T) {
	t.Parallel()
	const refused api.TrackID = "a-main"

	run := startLadderWith(t, func(o *SinkOptions) {
		filled(o)
		o.Slate = partialSlate{SlateGenerator: o.Slate, refuse: refused}
	})
	run.feed(ladderFixture(readFixture(t)))
	// Waiting for each tick to be taken rather than on a fixed barrier: three
	// renditions are encoding slate here, and a run that let the scripted clock
	// outrun the sink would stop before the backstop had ruled on anything.
	run.starve(4 * lastArrival)
	if err := run.stop(); err != nil {
		t.Fatalf("Drain: %v", err)
	}

	if run.states.sawState(monitor.ChannelFiller) {
		t.Errorf("a ladder with one rendition no generator will take reported %s; states: %v — "+
			"%s is the whole-channel word and this channel is not wholly on slate",
			monitor.ChannelFiller, run.states.states, monitor.ChannelFiller)
	}
	if !run.states.sawState(monitor.ChannelDegraded) {
		t.Errorf("a ladder with one rendition on slate and one on nothing never reported %s; "+
			"states: %v", monitor.ChannelDegraded, run.states.states)
	}

	if len(run.states.filled[refused]) != 0 {
		t.Errorf("the refused track %s was filled at %v; a Supports that said no is the one "+
			"answer fill.go asks for per Configuration", refused, run.states.filled[refused])
	}
	for _, track := range ladderTrackIDs() {
		if track == refused {
			continue
		}
		if len(run.states.filled[track]) == 0 {
			t.Errorf("track %s produced no slate while %s was refused; one rendition the "+
				"generator declines must not take the rest of the ladder off air", track, refused)
		}
	}
	if run.states.firstMissed.IsZero() {
		t.Errorf("nothing reached the deadline backstop while %s was starved and unfillable, so "+
			"segments_missed_deadline_total cannot separate this channel from a filled one",
			refused)
	}
}

// TestAFillIsNamedBeforeItsFirstUnitIsDelivered is the ordering inside fillLost,
// and it is invisible in every other test here because it only shows when a
// whole ladder fills on one pass.
//
// A generated unit reaches the packager by the same deliver call an ingested one
// does (AD-1), and deliver tells presence that track produced — so the pass that
// fills the last starved track clears the last starvation clause on the channel.
// A state not already told the generator is standing in therefore reads LIVE for
// the instant between the last slate unit and the verdict that explains it, and
// publishState writes that instant to the timeline: a channel that went live
// while nothing real had arrived, in the durable log a view service replays.
//
// A transport loss is what makes it reachable. SourceLost is authoritative for
// every track at once, so all four fill on one tick rather than one tick apart,
// which is the case that has nobody left still starved to hold the channel
// degraded while the rest are covered.
func TestAFillIsNamedBeforeItsFirstUnitIsDelivered(t *testing.T) {
	t.Parallel()
	units := ladderFixture(readFixture(t))
	run := startFilledLadder(t)
	run.feed(units)
	run.starve(fixtureSpan(units))
	run.say(api.SourceLost)
	run.starve(2 * lastArrival)
	if err := run.stop(); err != nil {
		t.Fatalf("Drain: %v", err)
	}

	if !run.states.sawState(monitor.ChannelFiller) {
		t.Fatalf("the ladder never reached %s after a transport loss; states: %v",
			monitor.ChannelFiller, run.states.states)
	}
	for i, state := range run.states.states {
		if i > 0 && state == monitor.ChannelLive {
			t.Errorf("the channel read %s again while nothing real was arriving; states: %v — a "+
				"fill named after its own units are delivered walks the channel through it",
				monitor.ChannelLive, run.states.states)
		}
	}
}

// partialSlate is the real generator with one track hidden from it. Everything
// but the named track is answered by internal/slate over the capture's own
// parameter sets, so what this stub contributes is one refusal and nothing else
// — and it refuses at Supports, which is where every refusal internal/slate
// makes about a Configuration is made.
type partialSlate struct {
	api.SlateGenerator
	refuse api.TrackID
}

func (p partialSlate) Supports(target api.SlateTarget) bool {
	return target.Track != p.refuse && p.SlateGenerator.Supports(target)
}

func (p partialSlate) Generate(target api.SlateTarget, span api.SlateSpan) ([]api.MediaUnit, error) {
	if target.Track == p.refuse {
		return nil, api.ErrUnsupportedCodec
	}
	return p.SlateGenerator.Generate(target, span)
}

// TestASlateChannelStaysFresh is the criterion that says what filler is *for*. A
// channel on slate is producing, so segment_freshness_seconds — MON-11's primary
// liveness SLI — must stay under one segment duration for every track throughout
// the span. A channel that filled correctly but let freshness climb would page
// whoever is on call for a channel that is working.
//
// It measures the gap between consecutive completions rather than re-deriving the
// gauge, because the gap *is* the gauge: the collector reports now minus the
// instant the track last completed a segment, so the worst that series ever reads
// is the longest gap between two of them.
//
// The bound is one segment duration and not something under it, which is the
// exact claim and not a weakened one. A position completes when the next one's
// first unit arrives, so a *healthy live* channel completes one every d and its
// freshness gauge reads d at the instant before each completion — the criterion
// is that a channel on slate reads what a channel on its ingest reads, and a
// bound below d would be asserting something no live channel satisfies either.
// What it catches is the failure that matters: a fill that produces every other
// position, or stops, moves this to 2d and upwards immediately.
func TestASlateChannelStaysFresh(t *testing.T) {
	t.Parallel()
	const span = 30 * time.Second

	watch := &freshnessWatch{produced: map[api.TrackID][]time.Time{}}
	run := startLadderWith(t, func(o *SinkOptions) {
		filled(o)
		watch.Reporter = o.Report
		o.Report = watch
	})
	run.feed(ladderFixture(readFixture(t)))

	// Measured from the point the fill is established: the span between the input
	// dying and the loss timeout expiring is the wait GEN-7 is configured to take,
	// and filler does not claim to cover it.
	run.starve(fillTimeout + 2*sinkSegment)
	watch.armedAt = run.clock.Now()
	run.starve(span)
	until := run.clock.Now()
	if err := run.stop(); err != nil {
		t.Fatalf("Drain: %v", err)
	}

	for _, track := range ladderTrackIDs() {
		worst, measured := watch.worstGap(track, until)
		if !measured {
			t.Errorf("track %s completed no segment during a %s filler span", track, span)
			continue
		}
		if worst > sinkSegment {
			t.Errorf("track %s let segment_freshness_seconds reach %s during a filler span, want "+
				"no more than one segment duration (%s)", track, worst, sinkSegment)
		}
	}
}

// TestAFillCrossesAConfigurationBoundary is the criterion that makes the fill
// state the sink's rather than the generation's.
//
// A reconfiguration that arrives while the input is down is the interruption
// GEN-4 names: the old Configuration serves slate, a leg comes back in a new
// format, the boundary is taken — and the tracks that are still down are still
// down. A fill scoped to the generation would end at the boundary and re-open a
// tick later, which is two timeline spans, two state transitions and, for a
// player, a channel that went live for an instant while its audio was gone.
//
// So the two assertions are the join: slate was produced under the new
// Configuration as well as under the old one, and the channel never read LIVE in
// between.
func TestAFillCrossesAConfigurationBoundary(t *testing.T) {
	t.Parallel()
	run := startLadderWith(t, func(o *SinkOptions) {
		filled(o)
		o.Tracks = declaredFixtureTracks()
	})

	// Six seconds of 720p and audio, then both inputs stop and the channel fills.
	run.feedUnits(reconfigureUnits(sinkEpoch)[:reconfigureBoundary])
	run.starve(fillTimeout + 3*sinkSegment)

	if !run.states.sawState(monitor.ChannelFiller) {
		t.Fatalf("both inputs stopped and the channel never reached FILLER; states: %v",
			run.states.states)
	}
	beforeBoundary := len(run.states.states)

	// The video leg comes back in a new resolution while the audio stays gone.
	run.feedUnits(reconfigureResume(run.clock.Now()))
	run.starve(fillHysteresis + 3*sinkSegment)
	if err := run.stop(); err != nil {
		t.Fatalf("Drain: %v", err)
	}

	configs := configurations(t, run)
	if len(configs) != 2 {
		t.Fatalf("a resolution change during an outage minted %d Configurations, want 2", len(configs))
	}

	// Audio never came back, so it must still be on slate under the Configuration
	// the video leg's new epoch minted.
	handover := timing.SegmentAt(ladderGrid(), configs[1].Opened)
	after := 0
	for _, seg := range run.states.filled["a-main"] {
		if seg >= handover {
			after++
		}
	}
	if after == 0 {
		t.Errorf("a-main was filled at %v and none of it is at or past Configuration %d's "+
			"boundary (position %d) — the fill did not survive the Configuration change",
			run.states.filled["a-main"], configs[1].ConfigID, handover)
	}

	for _, state := range run.states.states[beforeBoundary:] {
		if state == monitor.ChannelLive {
			t.Errorf("the channel reported LIVE across the Configuration boundary while its audio "+
				"input was still down; states after the boundary: %v",
				run.states.states[beforeBoundary:])
			break
		}
	}
}

// TestA441kHzTrackIsNotFilledAndSaysSoWhenEachConfigurationOpens is TIME-4's
// 44.1 kHz note on a running channel, with the real generator behind it: the
// track is accepted, gets no slate, and on input loss is not filled; the node
// says so once per track when a Configuration opens, not at the loss (#738
// option (b′), recorded by decision 2026-11-18 in #2174).
//
// It is TestAFillCrossesAConfigurationBoundary's run with the audio at 44.1 kHz,
// because that run opens two Configurations and has a loss under each, so the
// WARN is counted at the three instants that separate the clauses: once the first
// Configuration has opened and before anything is lost, after the loss, and after
// the second Configuration has opened and lost too. The video leg is the run's
// own control: it is filled across the same loss, so the loss was one the channel
// filled where it could.
func TestA441kHzTrackIsNotFilledAndSaysSoWhenEachConfigurationOpens(t *testing.T) {
	t.Parallel()
	warnings := &a441kNoFillerWarnings{}
	run := startLadderWith(t, func(o *SinkOptions) {
		filled(o)
		o.Tracks = declaredFixtureTracks()
		o.Slate = slate.New(slate.Options{Logger: slog.New(warnings)})
	})

	units := a441kReconfigureUnits(sinkEpoch)
	run.feedUnits(units[:a441kReconfigureBoundary(units)])
	if got := len(configurations(t, run)); got != 1 {
		t.Fatalf("the first six seconds opened %d Configurations, want 1", got)
	}
	atOpen := warnings.count("a-main")
	run.starve(fillTimeout + 3*sinkSegment)
	throughLoss := warnings.count("a-main")

	run.feedUnits(reconfigureResume(run.clock.Now()))
	run.starve(fillHysteresis + 3*sinkSegment)
	if err := run.stop(); err != nil {
		t.Fatalf("Drain: %v", err)
	}
	configs := configurations(t, run)
	if len(configs) != 2 {
		t.Fatalf("a resolution change during an outage minted %d Configurations, want 2", len(configs))
	}

	if filled := run.states.filled["a-main"]; len(filled) != 0 {
		t.Errorf("the 44.1 kHz track was filled at %v; the AAC slate's silence is 48 kHz, "+
			"so TIME-4 leaves the track unfilled on input loss", filled)
	}
	if len(run.states.filled["v720"]) == 0 {
		t.Fatalf("the video leg was never filled either, so this run had no loss the channel "+
			"filled and its audio's says nothing; states: %v", run.states.states)
	}

	if atOpen != 1 {
		t.Errorf("the no-filler WARN was said %d times for a-main once Configuration %d had "+
			"opened and before any loss, want once", atOpen, configs[0].ConfigID)
	}
	if throughLoss != atOpen {
		t.Errorf("the no-filler WARN was said %d times for a-main across the loss, after %d at "+
			"the open; it is said when a Configuration opens, not at the loss",
			throughLoss-atOpen, atOpen)
	}
	if got := warnings.count("a-main"); got != len(configs) {
		t.Errorf("the no-filler WARN was said %d times for a-main over %d Configurations, "+
			"want once per Configuration open", got, len(configs))
	}
	if got := warnings.count("v720"); got != 0 {
		t.Errorf("the no-filler WARN was said %d times for v720, which the slate fills", got)
	}
}

// a441kASC is an AAC-LC AudioSpecificConfig for 44.1 kHz stereo: reconfASC at
// the one rate TIME-4 accepts beside TIME-2's 48000.
var a441kASC = []byte{0x12, 0x10}

// a441kReconfigureUnits is reconfigureUnits with its audio leg at 44.1 kHz:
// eight seconds of 1024-sample frames, stamped in the demux's 90 kHz clock the
// way a transport stream carries them (2089.8 ticks a frame, floored), and
// interleaved with the same video by arrival.
func a441kReconfigureUnits(base time.Time) []api.MediaUnit {
	units := slices.DeleteFunc(reconfigureUnits(base), func(unit api.MediaUnit) bool {
		return unit.TrackID == "a-main"
	})
	for frame := int64(0); frame*1024 < 8*44100; frame++ {
		pts := frame * 1024 * timing.MPEG2TSTimescale / 44100
		unit := api.MediaUnit{
			TrackID:      "a-main",
			Payload:      []byte{0x21, byte(frame)},
			PTS:          pts,
			DTS:          pts,
			ArrivalTS:    base.Add(time.Duration(pts) * time.Second / time.Duration(timing.MPEG2TSTimescale)),
			RandomAccess: true,
		}
		if frame == 0 {
			unit.ParamSets = &api.ParamSets{Codec: api.CodecAAC, Records: [][]byte{a441kASC}}
		}
		units = append(units, unit)
	}
	slices.SortStableFunc(units, func(a, b api.MediaUnit) int { return a.ArrivalTS.Compare(b.ArrivalTS) })
	return units
}

// a441kReconfigureBoundary is reconfigureBoundary over a441kReconfigureUnits:
// everything before the frame that restates the video's parameter sets.
func a441kReconfigureBoundary(units []api.MediaUnit) int {
	for i, unit := range units {
		if unit.TrackID == "v720" && unit.ParamSets != nil && i > 0 {
			return i
		}
	}
	return len(units)
}

// a441kNoFillerWarnings counts, per track, the WARN the slate generator says
// when it refuses a track ("slate: no filler for this track", Supports). It is
// read while the sink runs, so it is locked.
type a441kNoFillerWarnings struct {
	mu      sync.Mutex
	byTrack map[string]int
}

func (*a441kNoFillerWarnings) Enabled(context.Context, slog.Level) bool { return true }

func (w *a441kNoFillerWarnings) Handle(_ context.Context, record slog.Record) error {
	if record.Level != slog.LevelWarn || record.Message != "slate: no filler for this track" {
		return nil
	}
	record.Attrs(func(attr slog.Attr) bool {
		if attr.Key != "track" {
			return true
		}
		w.mu.Lock()
		defer w.mu.Unlock()
		if w.byTrack == nil {
			w.byTrack = map[string]int{}
		}
		w.byTrack[attr.Value.String()]++
		return false
	})
	return nil
}

func (w *a441kNoFillerWarnings) WithAttrs([]slog.Attr) slog.Handler { return w }
func (w *a441kNoFillerWarnings) WithGroup(string) slog.Handler      { return w }

func (w *a441kNoFillerWarnings) count(track api.TrackID) int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.byTrack[string(track)]
}

// --- helpers -----------------------------------------------------------------

// originOver serves what a run wrote, so a test can read the documents a player
// would rather than the store a test can see.
//
// Wired with the same generator the run filled with, because a node without one
// is a node that answers 404 for every past filler position and would leave the
// regeneration path — the one place the origin materialises rather than fetches
// (internal/output's filler.go) — untested by every scenario in this package.
// The chunk cadence is the sink's own, so a regenerated position is divided the
// way the live one was.
func originOver(t *testing.T, run *starvedRun) *output.Origin {
	t.Helper()

	origin, err := output.NewOrigin(output.OriginOptions{
		Store:    run.segments,
		Timeline: run.events,
		Clock:    run.clock,
		Window:   func(api.ChannelID) time.Duration { return 60 * time.Second },
		Slate: func(api.ChannelID) output.SlateSource {
			return output.SlateSource{Generator: slate.New(slate.Options{}), Chunk: 500 * time.Millisecond}
		},
	})
	if err != nil {
		t.Fatalf("NewOrigin: %v", err)
	}
	return origin
}

// requireRegenerated asks a node that holds none of a run's media for every
// position the run filled on each of tracks, and requires the segment served
// live back byte for byte. That node answers from the log alone, which is what
// every node does for a filled position once it has left the RAM tail: filler
// is never written through to spill (AD-6, ARC-3).
func requireRegenerated(t *testing.T, run *starvedRun, tracks ...api.TrackID) {
	t.Helper()

	view, err := output.NewOrigin(output.OriginOptions{
		Store:    store.NewMemory(store.Options{}),
		Timeline: run.events,
		// A segment on, because the fill writes the position the clock is in and
		// a read answers only up to the last complete one (#566).
		Clock:  timing.NewScriptedClock(run.clock.Now().Add(sinkSegment)),
		Window: func(api.ChannelID) time.Duration { return 60 * time.Second },
		Slate: func(api.ChannelID) output.SlateSource {
			return output.SlateSource{Generator: slate.New(slate.Options{}), Chunk: 500 * time.Millisecond}
		},
	})
	if err != nil {
		t.Fatalf("NewOrigin: %v", err)
	}
	for _, track := range tracks {
		for _, seg := range run.states.filled[track] {
			want := readSegment(t, run, track, seg)
			request := httptest.NewRequest(http.MethodGet,
				"/channels/ch-a/1/"+string(track)+"/"+strconv.FormatInt(seg, 10)+".m4s", nil)
			response := httptest.NewRecorder()
			view.ServeHTTP(response, request)
			got, _ := io.ReadAll(response.Body)
			if response.Code != http.StatusOK {
				t.Errorf("a node holding none of the span answered %s position %d with %d: %s",
					track, seg, response.Code, got)
				continue
			}
			if !bytes.Equal(got, want) {
				t.Errorf("%s position %d: the regenerated segment (%d bytes) is not the one served live (%d bytes)",
					track, seg, len(got), len(want))
			}
		}
	}
}

// ladderTrackIDs is ladderTracks' names.
func ladderTrackIDs() []api.TrackID {
	ids := make([]api.TrackID, 0, len(ladderTracks()))
	for _, track := range ladderTracks() {
		ids = append(ids, track.id)
	}
	return ids
}

// ladderRef addresses one of the run's tracks in the store. Every test here
// opens Configuration 1 and only TestAFillCrossesAConfigurationBoundary opens a
// second, which reads the log instead.
func ladderRef(track api.TrackID) api.TrackRef {
	return api.TrackRef{Channel: "ch-a", ConfigID: 1, Track: track}
}

// ladderGrid is the grid every run in this file publishes: the fixture's 25 fps
// on TIME-2's timescale, two seconds a segment, anchored at the epoch.
func ladderGrid() api.GridConfig {
	return api.GridConfig{
		Timescale:         timing.VideoTimescale,
		SegmentDuration:   int64(sinkSegment) * timing.VideoTimescale / int64(time.Second),
		FrameRate:         api.Rational{Num: 25, Den: 1},
		AvailabilityStart: timing.Epoch(),
	}
}

// readSegment reads one stored segment whole.
func readSegment(t *testing.T, run *starvedRun, track api.TrackID, seg int64) []byte {
	t.Helper()

	reader, size, err := run.segments.Read(ladderRef(track), seg)
	if err != nil {
		t.Fatalf("reading %s position %d, which was reported filled: %v", track, seg, err)
	}
	body := make([]byte, size)
	if _, err := reader.ReadAt(body, 0); err != nil && !errors.Is(err, io.EOF) {
		t.Fatalf("reading %s position %d: %v", track, seg, err)
	}
	return body
}

// decodeTime is a segment's first fragment's tfdt.
func decodeTime(t *testing.T, body []byte) uint64 {
	t.Helper()

	parsed, err := mp4.DecodeFile(bytes.NewReader(body))
	if err != nil {
		t.Fatalf("re-parsing a filled segment: %v", err)
	}
	if len(parsed.Segments) != 1 || len(parsed.Segments[0].Fragments) == 0 {
		t.Fatalf("a filled segment parsed as %d segments", len(parsed.Segments))
	}
	return parsed.Segments[0].Fragments[0].Moof.Traf.Tfdt.BaseMediaDecodeTime()
}

// fillerSpans is the run's filler spans, in order: the row that opened each and
// the row that closed it. A FillerOpened written while its Configuration's span
// is already open is a track joining that span (#566), not a span of its own,
// and fillerJoins returns those.
func fillerSpans(t *testing.T, run *starvedRun) ([]api.FillerOpened, []api.FillerClosed) {
	t.Helper()
	opened, _, closed := fillerRows(t, run)
	return opened, closed
}

// fillerJoins is the run's join rows: each FillerOpened written while a span of
// its Configuration was open.
func fillerJoins(t *testing.T, run *starvedRun) []api.FillerOpened {
	t.Helper()
	_, joins, _ := fillerRows(t, run)
	return joins
}

func fillerRows(t *testing.T, run *starvedRun) (opened, joins []api.FillerOpened, closed []api.FillerClosed) {
	t.Helper()

	open := map[api.ConfigID]bool{}
	for _, event := range channelEvents(t, run.events) {
		switch e := event.(type) {
		case api.FillerOpened:
			if open[e.ConfigID] {
				joins = append(joins, e)
				continue
			}
			open[e.ConfigID] = true
			opened = append(opened, e)
		case api.FillerClosed:
			if len(e.Tracks) > 0 {
				// Tracks leaving a span that stays open (#664), not its close.
				continue
			}
			open[e.ConfigID] = false
			closed = append(closed, e)
		}
	}
	return opened, joins, closed
}

// configurations is the run's ConfigurationOpened rows, in order.
func configurations(t *testing.T, run *starvedRun) []api.ConfigurationOpened {
	t.Helper()

	var out []api.ConfigurationOpened
	for _, event := range channelEvents(t, run.events) {
		if opened, ok := event.(api.ConfigurationOpened); ok {
			out = append(out, opened)
		}
	}
	return out
}

// lastFilled is the highest position any of the tracks was filled at.
func lastFilled(run *starvedRun, tracks []api.TrackID) int64 {
	last := int64(0)
	for _, track := range tracks {
		for _, seg := range run.states.filled[track] {
			if seg > last {
				last = seg
			}
		}
	}
	return last
}

// restartedAfter shifts a fixture's arrival stamps forward and leaves its
// timestamps where they were, which is an encoder that died and came back on the
// same command: the media restarts at zero while the wall clock did not.
//
// It is afterOutage's opposite half, and the difference is the whole of what a
// re-anchor is. afterOutage moves both, so the resumed feed lands on the anchor
// already in force and nothing breaks; this moves one, so the anchor can no
// longer place the media anywhere near its arrival and ADR-0008 classifies the
// run as a break.
func restartedAfter(units []fixtureUnit, by time.Duration) []fixtureUnit {
	out := make([]fixtureUnit, 0, len(units))
	for _, unit := range units {
		unit.arrivalOffset += by
		out = append(out, unit)
	}
	return out
}

// reconfigureBoundary is how much of reconfigureUnits is fed before the outage:
// everything up to, and not including, the frame that restates the parameter
// sets. Slicing by arrival keeps the audio interleaved with it.
var reconfigureBoundary = func() int {
	units := reconfigureUnits(sinkEpoch)
	for i, unit := range units {
		if unit.TrackID == "v720" && unit.ParamSets != nil && i > 0 {
			return i
		}
	}
	return len(units)
}()

// reconfigureResume is the video leg coming back in a new resolution, from an
// instant of the caller's choosing, with no audio at all: the interruption GEN-4
// says a fill has to survive.
func reconfigureResume(at time.Time) []api.MediaUnit {
	sets := &api.ParamSets{Codec: api.CodecAVC, Records: [][]byte{reconf1080SPS, reconfPPS}}

	var units []api.MediaUnit
	for frame := range 4 * reconfGOP {
		pts := int64(frame) * reconfVideoStep
		unit := api.MediaUnit{
			TrackID:      "v720",
			Payload:      []byte{0x00, 0x00, 0x00, 0x01, byte(frame)},
			PTS:          pts,
			DTS:          pts,
			ArrivalTS:    at.Add(time.Duration(pts) * time.Second / 90000),
			RandomAccess: frame%reconfGOP == 0,
		}
		if frame == 0 {
			unit.ParamSets = sets
		}
		units = append(units, unit)
	}
	return units
}

// freshnessWatch records when each track completed a segment, which is the
// series segment_freshness_seconds is computed from.
type freshnessWatch struct {
	monitor.Reporter

	armedAt  time.Time
	produced map[api.TrackID][]time.Time
}

func (w *freshnessWatch) SegmentProduced(track api.TrackID, seg int64, at time.Time) {
	if w.Reporter != nil {
		w.Reporter.SegmentProduced(track, seg, at)
	}
	w.produced[track] = append(w.produced[track], at)
}

// worstGap is the longest the gauge ever read for a track once the fill was
// running: the widest interval between two completions that both happened after
// the watch was armed, and the tail out to the instant the measurement ended.
//
// Both ends after the arming instant, deliberately. The interval that straddles
// it is the switchover itself — the loss timeout the channel is configured to
// wait out before it reaches for the generator — and charging that to filler
// would be measuring GEN-7's threshold rather than GEN-4's cadence. The tail is
// kept, because a fill that quietly stopped half way through the span would
// otherwise pass on the completions it managed before it did.
func (w *freshnessWatch) worstGap(track api.TrackID, until time.Time) (time.Duration, bool) {
	var during []time.Time
	for _, at := range w.produced[track] {
		if !at.Before(w.armedAt) {
			during = append(during, at)
		}
	}
	if len(during) < 2 {
		return 0, false
	}

	worst := until.Sub(during[len(during)-1])
	for i := 1; i < len(during); i++ {
		if gap := during[i].Sub(during[i-1]); gap > worst {
			worst = gap
		}
	}
	return worst, true
}

// GEN-8's half of this file, and it is here rather than beside the packager's
// because what it proves is the wiring rather than the policy.
//
// internal/packager/gop_test.go owns the arithmetic: which sample a damaged
// position stops at, what covers the rest of it, and that the frames covering it
// decode. What no test there can reach is the path a channel document's
// `filler.gopPolicy` actually takes — stages.go's translation, the sink's
// options, generation.go's packager, and back out through Conceal to the
// generator the sink already holds. That path is four hand-offs long and every
// one of them is silent when it is wrong: a policy that never arrives behaves
// exactly like `short`, which is the default, which is what a channel that was
// never wired would also do.

// damagedLadder is the ladder fed the damaged capture: the same three renditions
// every other test here uses, with ffmpeg's three dropped runs in the video.
func damagedLadder(t *testing.T) []fixtureUnit {
	t.Helper()
	return ladderFixture(readFixtureFile(t, "testdata/units-damaged.fixture"))
}

// TestTheChannelsGOPPolicyReachesTheSegmentsItPublishes runs the damaged capture
// through the whole sink under each policy and reads the answer out of the store.
//
// The frame counts are the assertion because they are the one number the three
// policies disagree about, and they disagree about it by a lot: thirty, ten and
// twenty-five frames survive the capture's three damaged positions, so a `short`
// channel publishes those and a `pad` or `splice` channel publishes fifty. A
// policy that failed to arrive would read as `short` on every one of them.
func TestTheChannelsGOPPolicyReachesTheSegmentsItPublishes(t *testing.T) {
	t.Parallel()
	for _, policy := range []struct {
		name  string
		frame []int
	}{
		{"short", []int{30, 10, 25}},
		{"pad", []int{50, 50, 50}},
		{"splice", []int{50, 50, 50}},
	} {
		t.Run(policy.name, func(t *testing.T) {
			run := startLadderWith(t, func(o *SinkOptions) {
				filled(o)
				o.Filler.GOPPolicy = policy.name
			})
			run.feed(damagedLadder(t))
			if err := run.stop(); err != nil {
				t.Fatalf("Drain: %v", err)
			}

			produced := storedSegments(t, run.segments, "v720")
			if len(produced) < 3 {
				t.Fatalf("the damaged capture produced %d complete positions on v720, want at least three",
					len(produced))
			}
			for i, want := range policy.frame {
				seg := produced[i]
				if got := len(segmentSamples(t, readSegment(t, run, "v720", seg))); got != want {
					t.Errorf("position %d holds %d frames under %s, want %d",
						seg, got, policy.name, want)
				}
			}
		})
	}
}

// TestAPaddedRemainderIsNotSomethingAPlayerCanSeekTo and its splice counterpart
// are the one structural difference between the two filling policies, asserted
// through the real sink because it is the sink that chooses which of the two
// producers answers.
//
// A pad continues a picture, so nothing in its run is a random access point; a
// splice starts a new one, so its first frame is. Getting them the wrong way
// round is a segment that still has fifty frames and still spans two seconds and
// which a player either cannot seek into or seeks into and sees nothing.
func TestAPaddedRemainderIsNotSomethingAPlayerCanSeekTo(t *testing.T) {
	t.Parallel()
	for _, policy := range []struct {
		name string
		sync bool
	}{{"pad", false}, {"splice", true}} {
		t.Run(policy.name, func(t *testing.T) {
			run := startLadderWith(t, func(o *SinkOptions) {
				filled(o)
				o.Filler.GOPPolicy = policy.name
			})
			run.feed(damagedLadder(t))
			if err := run.stop(); err != nil {
				t.Fatalf("Drain: %v", err)
			}

			// The capture's second damaged position keeps ten of its fifty
			// frames, so the eleventh is the first one the policy supplied.
			seg := storedSegments(t, run.segments, "v720")[1]
			samples := segmentSamples(t, readSegment(t, run, "v720", seg))
			if len(samples) != 50 {
				t.Fatalf("position %d holds %d frames under %s, want a full fifty",
					seg, len(samples), policy.name)
			}
			if got := samples[10].Flags == mp4.SyncSampleFlags; got != policy.sync {
				t.Errorf("the first frame %s supplied is a random access point: %t, want %t",
					policy.name, got, policy.sync)
			}
			for i, sample := range samples[11:] {
				if sample.Flags == mp4.SyncSampleFlags {
					t.Errorf("frame %d of the supplied remainder is a second random access point",
						i+11)
				}
			}
		})
	}
}

// segmentSamples is every sample of a stored segment, in decode order.
func segmentSamples(t *testing.T, body []byte) []mp4.Sample {
	t.Helper()

	parsed, err := mp4.DecodeFile(bytes.NewReader(body))
	if err != nil {
		t.Fatalf("re-parsing a published segment: %v", err)
	}
	var samples []mp4.Sample
	for _, fragment := range parsed.Segments[0].Fragments {
		samples = append(samples, fragment.Moof.Traf.Trun.Samples...)
	}
	return samples
}

// TestADamagedPositionIsNeverAdvertisedAbsent is the timeline half of GEN-8, and
// it is a negative assertion because the failure it guards against is one this
// tree has already paid for once.
//
// A published position that also carries a SegmentsMissing row is what both
// renderers turn into an advertised hole — EXT-X-GAP in a media playlist, a break
// in a SegmentTimeline run — over bytes the origin serves 200 for. The packager's
// own closeSegment comment records the live encoder restart that produced exactly
// that, and hls.js's response to it. A damaged position is short, or filled, but
// it is *there*, so nothing about GEN-8 may put one in a missing span.
//
// The other half is the truncation boundary itself (ADR-0008): the capture stops
// mid-position, and what the log has to say about the positions the Configuration
// never reached is that they are missing. That row is the packager's existing
// backstop rather than anything this policy added, which is the point — the
// boundary is recorded the same way whichever policy published the segment
// before it.
func TestADamagedPositionIsNeverAdvertisedAbsent(t *testing.T) {
	t.Parallel()
	for _, policy := range []string{"short", "pad", "splice"} {
		t.Run(policy, func(t *testing.T) {
			run := startLadderWith(t, func(o *SinkOptions) {
				filled(o)
				o.Filler.GOPPolicy = policy
			})
			run.feed(damagedLadder(t))
			// Past the truncation boundary, because that is where the second
			// half of this test looks: the capture stops mid-position and the
			// channel has to go on saying something about the positions after it.
			run.starve(10 * time.Second)
			if err := run.stop(); err != nil {
				t.Fatalf("Drain: %v", err)
			}

			published := storedSegments(t, run.segments, "v720")
			var spans []api.SegmentsMissing
			for _, event := range channelEvents(t, run.events) {
				if missing, ok := event.(api.SegmentsMissing); ok && missing.Track == "v720" {
					spans = append(spans, missing)
				}
			}
			for _, span := range spans {
				for _, seg := range published {
					if seg >= span.From && seg < span.To {
						t.Errorf("position %d was published and is also inside the missing"+
							" span [%d, %d); every renderer advertises that as a hole over"+
							" bytes the origin serves", seg, span.From, span.To)
					}
				}
			}

			// And the boundary is on the timeline. What names it is not GEN-8's
			// to choose: the trailing partial position is published by whichever
			// policy is in force, and everything past it belongs to GEN-7 —
			// which fills it and records a filler span. Either row is a reader
			// being told where the real media stopped; a log with neither is one
			// where a truncated feed and a healthy one look the same.
			opened, _ := fillerSpans(t, run)
			if len(opened) == 0 {
				t.Errorf("the capture stopped inside position %d and the log records no"+
					" filler span past it; the truncation boundary is invisible",
					published[len(published)-1])
			}
		})
	}
}

// TestMediaReturningIntoAFilledPositionIsTheFillersToKeep is the other half of
// live-wins, and it is the half the rig reaches: the fill has already written the
// position the feed comes back into.
//
// The fill writes the position the clock is in, on the tick. Returning media
// lands at the position its own timestamps map to, which lags the clock by
// ADR-0002's snap residual plus the pipeline — up to a whole d. So on every
// recovery there is a position both producers have reached, and the fill got
// there first. internal/store's filler.go states the rule the store is built on:
// "a position is never half filler ... no marked position is ever completed with
// live media in it". Before #79 nothing upheld it. Media returning into a
// position the fill had completed was refused by the archive — a corruption
// signal (runbook A7) on a healthy input, once per outage, on every always-on
// channel — and media returning into the position the fill still held open was
// appended behind the slate: one hundred frames in a fifty-frame position, and
// no counter, row or log line said so. Measured on the rig as 30 refusals over
// four ordinary cut/restore cycles, and here as two arms.
//
// The rule: a position the generator wrote is the generator's. Returning media
// for it is dropped, and the live run begins at the first position the fill did
// not reach — whole positions, one producer each, which is what keeps every
// filled position regenerable from the log (ARC-3) and the archive free of slate
// (AD-6).
//
// Fixture claim: media-returns-behind-the-clock.
func TestMediaReturningIntoAFilledPositionIsTheFillersToKeep(t *testing.T) {
	t.Parallel()
	const outage = 20 * time.Second

	for _, arm := range []struct {
		name   string
		behind time.Duration
	}{
		// The clock is a whole position past where the media comes back, so the
		// fill has written that position and the one after it: the archive
		// holds it complete, and a rewrite is what the store refuses.
		{"a_position_the_fill_completed", sinkSegment},
		// The media comes back into the very position the fill is in the middle
		// of: open in the packager, its last sample held. Nothing refuses a
		// second producer appending to it.
		{"the_position_the_fill_still_holds_open", 0},
	} {
		t.Run(arm.name, func(t *testing.T) {
			units := ladderFixture(readFixture(t))
			run := startFilledLadder(t)
			run.feed(units)
			run.starve(outage)
			run.feed(afterOutage(units, outage-arm.behind))
			run.starve(fillHysteresis + 2*sinkSegment)
			if err := run.stop(); err != nil {
				t.Fatalf("Drain: %v", err)
			}

			for _, refusal := range run.states.refused {
				t.Errorf("the archive refused %s position %d when the feed returned into a filled "+
					"position: %v — a healthy input tripping runbook A7", refusal.track, refusal.seg, refusal.cause)
			}

			resumed := timing.SegmentAt(ladderGrid(), sinkEpoch.Add(outage-arm.behind))
			for _, track := range ladderTrackIDs() {
				filled := run.states.filled[track]
				if len(filled) == 0 {
					t.Fatalf("track %s was never filled across a %s outage", track, outage)
				}
				if !filledThrough(run, track, resumed) {
					t.Errorf("track %s: the feed returned into position %d and the fill had not written "+
						"it, so this arm measures nothing; filled: %v", track, resumed, filled)
				}

				// Every filled position holds what the generator laid in it and
				// nothing else — asked of the generator per position, because the
				// audio's frame count alternates to stay on the grid.
				for _, seg := range filled {
					want := slateSamples(t, units, track, seg)
					if got := len(segmentSamples(t, readSegment(t, run, track, seg))); got != want {
						t.Errorf("track %s position %d was filled and holds %d samples where the "+
							"generator laid %d — a second producer's media is in it", track, seg, got, want)
					}
				}

				stored := run.segments.SegmentNumbers(ladderRef(track))
				for i := 1; i < len(stored); i++ {
					if stored[i] != stored[i-1]+1 {
						t.Errorf("track %s went from position %d to %d across the return", track,
							stored[i-1], stored[i])
					}
				}
				if last := filled[len(filled)-1]; stored[len(stored)-1] <= last {
					t.Errorf("track %s never produced a live position above its last filled one (%d); "+
						"stored: %v", track, last, stored)
				}
			}

			// The returning media the fill's positions kept out is real media
			// no viewer sees, so it is counted rather than silent (#658).
			if got := run.states.droppedOn(monitor.EdgeSink); got == 0 {
				t.Errorf("the feed returned into a filled position and nothing was counted on %q; "+
					"the media live-wins dropped is silent", monitor.EdgeSink)
			}
		})
	}
}

// TestTheTickLeavesAPositionToMediaThatIsFlowingIntoIt is live-wins at the
// cadence the rig runs at, and the reason a recovery is one boundary rather than
// one per position.
//
// Once the feed is back, its units for a position arrive after the clock enters
// it — the residual, again — and the tick gets there first. A tick that filled
// the position the clock is in would take every position of the hysteresis
// window from the media that is returning into it, on whichever channels drew
// a residual larger than the tick's phase; with the boundary rule above that is
// a window of slate over a live feed, and without it a window of refusals and
// mixed segments. Neither is what "the hysteresis keeps a track filled for a
// window after its media returns" was written to mean: the fill stays *open*
// across the window so a feed that dies again resumes it without a second span,
// while the media that is flowing owns the positions it flows into.
//
// So while real media is arriving on a track — a run in progress, by the
// detector's own reading — the tick does not fill it. fillToMeet still covers
// any position the feed skips, on the unit path, at the instant the skip is
// known.
func TestTheTickLeavesAPositionToMediaThatIsFlowingIntoIt(t *testing.T) {
	t.Parallel()
	const outage = 20 * time.Second

	units := ladderFixture(readFixture(t))
	run := startFilledLadder(t)
	run.feed(units)
	run.starve(outage - pollStep)

	// The feed comes back one poll before the clock enters its first position,
	// exactly as TestARealUnitBeatsAGeneratedOneForTheSameGridPosition arranges
	// it — and then the clock walks into the *next* position before the media
	// for it has arrived, which is what the rig does on every position.
	back := afterOutage(units, outage)
	grid := ladderGrid()
	resumed := timing.SegmentAt(grid, sinkEpoch.Add(outage))
	contested := resumed + 1
	split := len(back)
	for i, unit := range back {
		if unit.pts >= timing.TicksIn(outage+sinkSegment-sinkSegment/4, timing.MPEG2TSTimescale) {
			split = i
			break
		}
	}
	run.feed(back[:split])
	run.starve(3 * pollStep)
	if got := timing.SegmentAt(grid, run.clock.Now()); got != contested {
		t.Fatalf("the clock is in position %d, want %d — the arrangement is wrong", got, contested)
	}
	run.feed(back[split:])
	run.starve(pollStep + fillHysteresis)
	if err := run.stop(); err != nil {
		t.Fatalf("Drain: %v", err)
	}

	for _, refusal := range run.states.refused {
		t.Errorf("the archive refused %s position %d: %v", refusal.track, refusal.seg, refusal.cause)
	}
	for _, track := range ladderTrackIDs() {
		if !filledThrough(run, track, resumed-1) {
			t.Errorf("track %s was never filled up to position %d, so no fill was open when the "+
				"media returned and this measures nothing; filled: %v", track, resumed-1,
				run.states.filled[track])
		}
		for _, seg := range run.states.filled[track] {
			if seg >= resumed {
				t.Errorf("track %s was filled at position %d while its media was flowing; the tick "+
					"took a position the feed was about to deliver", track, seg)
			}
		}
	}
}

// TestAHeartbeatDoesNotBreakARecoveryWhoseStampsTrailTheClock is #268.
//
// A returning feed's arrival stamps trail the sink's clock by the pacer's lead
// (#185), drawn once per run and measured at about a second on the eRTMP lane,
// and the tick's decision still sees the track delivering on every poll. A
// heartbeat that arrived between two ticks moved the detector's edge and was
// then decided on as well: a second decision inside the poll, with the delivery
// evidence the tick had already spent and the stamps now further behind the
// edge than Silence, so the track read as quiet and its run was broken. At the
// default heartbeat interval and hysteresis, both five seconds, the run was
// broken short of the window every time: the track stayed filled, and the
// channel DEGRADED, for as long as the feed kept running.
//
// Here the lead is half a poll, inside Silence on every tick, and the heartbeat
// lands six tenths of a poll after the tick, which puts the same stamps past it.
func TestAHeartbeatDoesNotBreakARecoveryWhoseStampsTrailTheClock(t *testing.T) {
	t.Parallel()
	const (
		outage = 20 * time.Second
		lead   = pollStep / 2
		beat   = 3 * pollStep / 5
	)

	units := ladderFixture(readFixture(t))
	run := startFilledLadder(t)
	run.feed(units)
	run.starve(outage)
	returned := run.clock.Now()

	back := afterOutage(units, outage)
	for next := 0; next < len(back); {
		due := next
		tick := run.clock.Now().Add(pollStep)
		for due < len(back) && !sinkEpoch.Add(back[due].arrivalOffset).Add(lead).After(tick) {
			due++
		}
		run.feed(back[next:due])
		next = due
		run.starve(pollStep)
		run.said <- api.SourceEvent{Kind: api.SourceHeartbeat, At: tick.Add(beat), Detail: "test"}
	}
	if err := run.stop(); err != nil {
		t.Fatalf("Drain: %v", err)
	}

	filledAt, filled := run.states.enteredAt(monitor.ChannelFiller)
	if !filled {
		t.Fatalf("the outage never filled, so this measures nothing; states: %v", run.states.states)
	}
	if elapsed := run.clock.Now().Sub(returned); elapsed < fillHysteresis+2*pollStep {
		t.Fatalf("the feed ran for %s after the outage, too little past the %s hysteresis to "+
			"measure a recovery", elapsed, fillHysteresis)
	}
	if _, recovered := run.states.enteredAtAfter(monitor.ChannelLive, filledAt); !recovered {
		t.Errorf("the feed ran for %s after the outage, past the %s hysteresis, and the channel "+
			"never came back to LIVE; states: %v",
			run.clock.Now().Sub(returned), fillHysteresis, run.states.states)
	}
}

// slateSamples is how many samples the generator lays in one position of a
// track under the ladder's Configuration: the reference a filled position is
// compared against sample for sample.
func slateSamples(t *testing.T, units []fixtureUnit, track api.TrackID, seg int64) int {
	t.Helper()

	var sets *api.ParamSets
	for _, unit := range units {
		if unit.track == track && unit.paramSets != nil {
			sets = unit.paramSets
			break
		}
	}
	if sets == nil {
		t.Fatalf("the fixture states no parameter sets for %s", track)
	}
	grid := ladderGrid()
	timescale := grid.Timescale
	if track == "a-main" {
		timescale = timing.AudioTimescale
	}
	generated, err := slate.New(slate.Options{}).Generate(
		api.SlateTarget{Track: track, Timescale: timescale, Grid: grid, ParamSets: *sets},
		api.SlateSpan{FirstSegment: seg, Segments: 1})
	if err != nil {
		t.Fatalf("generating the reference slate for %s position %d: %v", track, seg, err)
	}
	return len(generated)
}

// TestAChannelThatFailsOverFasterThanTheDefaultStillFillsWhatItIsBehindBy is
// #176's half of GEN-7: how far back a fill reaches is the backstop's frontier
// and not the loss timeout, so a channel configured to decide faster than the
// schema's derived default does not pay for it with a hole.
//
// The shape is a second outage rather than a first, because the first one never
// reaches the bound: a track that stops while nothing else has happened is one
// position behind the live edge when its fill opens, and every timeout covers
// one. It takes a track that stopped *just after it was believed back* — the
// hysteresis holds the next verdict off for its own window — to be three
// positions behind when the fill opens, and that is the failover shape: a leg
// returns, the channel re-anchors on it, and it goes away again.
//
// Measured on the twenty-cycle failover lane (`test/live/redundancy.cue.tmpl`,
// a one-segment loss timeout on a two-second grid): on every one of the twenty
// switch-backs `a-main` was three positions behind the live edge, the timeout
// let the fill reach one, and the position between became an `EXT-X-GAP` an
// operator saw once per failover. Audio rather than video because the anchor is
// pinned to the first video IDR after the break (ADR-0002) and audio needs no
// random-access point to resume, so the audio that arrives while the anchor is
// waiting maps below it and is dropped — see fillBacklog. Nothing here
// reproduces that asymmetry, and nothing needs to: the hole was the bound's,
// and the bound is one number for every track.
func TestAChannelThatFailsOverFasterThanTheDefaultStillFillsWhatItIsBehindBy(t *testing.T) {
	t.Parallel()
	units := ladderFixture(readFixture(t))
	run := startLadderWith(t, func(o *SinkOptions) {
		filled(o)
		// Half the schema's derived default, which is what a channel that wants
		// to fail over inside one segment configures.
		o.Filler = fillerPolicy{Policy: loss.Policy{LossTimeout: sinkSegment, Hysteresis: fillHysteresis}}
	})

	run.feed(units)
	run.starve(12 * time.Second)
	// Back for longer than the hysteresis, so every track's fill closes, and
	// then gone again — the leg that returned and was cut.
	run.feed(afterOutage(units, 18*time.Second))
	run.starve(20 * time.Second)
	if err := run.stop(); err != nil {
		t.Fatalf("Drain: %v", err)
	}

	for _, span := range missingSpansOf(t, run) {
		t.Errorf("the log records %s missing over [%d, %d); the media for those positions never "+
			"existed and nothing but the fill was ever going to write them",
			span.Track, span.From, span.To)
	}
	for _, track := range ladderTrackIDs() {
		published := storedSegments(t, run.segments, track)
		if len(published) == 0 {
			t.Fatalf("%s published nothing at all, so this measures nothing", track)
		}
		for i := 1; i < len(published); i++ {
			if published[i] != published[i-1]+1 {
				t.Errorf("%s published position %d and then %d, leaving %d unwritten by either "+
					"producer", track, published[i-1], published[i], published[i-1]+1)
			}
		}
	}
}

// TestASilencePastTheLossTimeoutThatEndsBetweenTwoTicksIsFilled is #2230: a
// track silent for longer than the loss timeout, whose media comes back before
// the next tick has judged it, still has the whole positions it skipped filled.
//
// The loss is otherwise judged only on the tick, every half segment here. The
// audio stops at 7.94 s and is back at 10.03 s, a silence of 2.09 s against a
// one-segment timeout, while the ticks at 9.5 s and 10.5 s see 1.56 s of it and
// a track flowing again. No fill ever opened, so position [8 s, 10 s), which
// the audio's media skipped whole, went to the packager's gap path. That is the
// failover lane's shape: audio is remapped on the switch before the video
// re-anchors, and a silence just past the timeout lands between two ticks
// about half the time.
func TestASilencePastTheLossTimeoutThatEndsBetweenTwoTicksIsFilled(t *testing.T) {
	t.Parallel()
	units := silenceBetween(ladderFixture(repeated(readFixture(t), 3)), "a-main",
		7950*time.Millisecond, 10020*time.Millisecond)
	run := startLadderPhased(t, pollStep/2, func(o *SinkOptions) {
		filled(o)
		o.Filler = fillerPolicy{Policy: loss.Policy{LossTimeout: sinkSegment, Hysteresis: fillHysteresis}}
	})

	run.feedPaced(units)
	run.starve(6 * time.Second)
	if err := run.stop(); err != nil {
		t.Fatalf("Drain: %v", err)
	}

	for _, span := range missingSpansOf(t, run) {
		t.Errorf("the log records %s missing over [%d, %d): a silence past the loss timeout "+
			"skipped it, and the fill never ran over it", span.Track, span.From, span.To)
	}
	published := storedSegments(t, run.segments, "a-main")
	if len(published) == 0 {
		t.Fatal("a-main published nothing at all, so this measures nothing")
	}
	for i := 1; i < len(published); i++ {
		if published[i] != published[i-1]+1 {
			t.Errorf("a-main published position %d and then %d, leaving %d unwritten by either "+
				"producer", published[i-1], published[i], published[i-1]+1)
		}
	}
}

// TestASilenceTheDebounceHeldOffIsFilled is the edge of #2230's fill: a
// silence past the loss timeout that a tick did judge down, but inside the
// debounce of the track's last transition, so Decide opened no fill, is filled
// as its media returns. The debounce spaces the verdict's transitions, and this
// fill moves no verdict (the user's decision on #2300, 2026-11-23, which
// reverses the lead's option a on #2230 of 2026-11-19).
//
// The first silence, 4 s to 8 s, is filled by the tick and the verdict comes
// back up at about 12.5 s; the second, 13 s to 16.2 s, is seen down by the tick
// at 15.5 s while Hysteresis holds every transition off until about 16.5 s, and
// its media is back at 16.2 s, between the two ticks. Position [14 s, 16 s) is
// the one it skipped whole.
func TestASilenceTheDebounceHeldOffIsFilled(t *testing.T) {
	t.Parallel()
	units := ladderFixture(repeated(readFixture(t), 4))
	units = silenceBetween(units, "a-main", 4000*time.Millisecond, 8000*time.Millisecond)
	units = silenceBetween(units, "a-main", 13000*time.Millisecond, 16200*time.Millisecond)
	run := startLadderPhased(t, pollStep/2, func(o *SinkOptions) {
		filled(o)
		o.Filler = fillerPolicy{Policy: loss.Policy{LossTimeout: sinkSegment, Hysteresis: fillHysteresis}}
	})

	run.feedPaced(units)
	run.starve(6 * time.Second)
	if err := run.stop(); err != nil {
		t.Fatalf("Drain: %v", err)
	}

	video := storedSegments(t, run.segments, "v720")
	if len(video) == 0 {
		t.Fatal("v720 published nothing at all, so this measures nothing")
	}
	held := video[0] + 7
	for _, span := range missingSpansOf(t, run) {
		if span.Track == "a-main" && span.From <= held && held < span.To {
			t.Errorf("the log records a-main missing over [%d, %d): the debounce held the verdict "+
				"off, and the fill never ran over the position the silence skipped", span.From, span.To)
		}
	}
	if !slices.Contains(storedSegments(t, run.segments, "a-main"), held) {
		t.Errorf("a-main did not publish position %d, which the silence skipped whole", held)
	}
}

// TestASilenceNoTickRuledOnInsideTheDebounceIsFilled is #2270: a silence past
// the loss timeout that begins just after the track was believed back, and
// whose media returns before any tick found it down, is filled although it ends
// inside the debounce of that transition. No tick ruled on it, so no verdict
// was held off, and the position it skipped whole is filler rather than a gap
// (the user's decision on #2270, 2026-11-22).
//
// It is the failover lane's timeline at the lane's 2 s loss timeout and 3 s
// hysteresis, with the poll at x.5 s: the first silence, 4 s to 8 s, is filled
// by the tick and the verdict comes back up at 11.5 s, so the debounce runs to
// 14.5 s. The second, 11.7 s to 14.3 s, is the leg cut after the switch-back:
// the tick at 13.5 s sees 1.8 s of it, short of the timeout, and its media is
// back at 14.3 s, before the next. Position [12 s, 14 s) is the one it skipped
// whole. In review-2268-r3's run the same three instants were 19.840, 22.689
// and 22.840, and the tick before the unit saw 1.3 s.
func TestASilenceNoTickRuledOnInsideTheDebounceIsFilled(t *testing.T) {
	t.Parallel()
	units := ladderFixture(repeated(readFixture(t), 4))
	units = silenceBetween(units, "a-main", 4000*time.Millisecond, 8000*time.Millisecond)
	units = silenceBetween(units, "a-main", 11700*time.Millisecond, 14300*time.Millisecond)
	run := startLadderPhased(t, pollStep/2, func(o *SinkOptions) {
		filled(o)
		o.Filler = fillerPolicy{Policy: loss.Policy{LossTimeout: sinkSegment, Hysteresis: 3 * time.Second}}
	})

	run.feedPaced(units)
	run.starve(6 * time.Second)
	if err := run.stop(); err != nil {
		t.Fatalf("Drain: %v", err)
	}

	video := storedSegments(t, run.segments, "v720")
	if len(video) == 0 {
		t.Fatal("v720 published nothing at all, so this measures nothing")
	}
	skipped := video[0] + 6
	for _, span := range missingSpansOf(t, run) {
		if span.Track == "a-main" && span.From <= skipped && skipped < span.To {
			t.Errorf("the log records a-main missing over [%d, %d): no tick judged the silence "+
				"down, so the debounce held nothing off, and the fill never ran over it",
				span.From, span.To)
		}
	}
	if !slices.Contains(storedSegments(t, run.segments, "a-main"), skipped) {
		t.Errorf("a-main did not publish position %d, which the silence skipped whole", skipped)
	}
}

// TestASilenceATickRuledOnInsideTheDebounceIsFilled is #2300: the failover
// lane's silence when a tick does find it down inside the debounce, and the
// media is back before the debounce ends. It is filled, as
// TestASilenceTheDebounceHeldOffIsFilled's is (the user's decision, 2026-11-23).
//
// The lane's timeline at its 2 s loss timeout and 3 s hysteresis, with the poll
// at x.5 s: the first silence, 4 s to 8 s, is filled by the tick and the verdict
// comes back up at 11.5 s, so the debounce runs to 14.5 s. The second, 11.4 s to
// 14.1 s, starts just before that release: the tick at 13.5 s finds it down by
// 2.1 s and Decide holds it off, and the media is back at 14.1 s, before the
// next. Position [12 s, 14 s) is the one it skipped whole. In the red run
// (f56d9119) the three instants were 26.898, 28.898 and 29.360, a-main
// returning early through a map of its own on the switch away.
func TestASilenceATickRuledOnInsideTheDebounceIsFilled(t *testing.T) {
	t.Parallel()
	units := ladderFixture(repeated(readFixture(t), 4))
	units = silenceBetween(units, "a-main", 4000*time.Millisecond, 8000*time.Millisecond)
	units = silenceBetween(units, "a-main", 11400*time.Millisecond, 14100*time.Millisecond)
	run := startLadderPhased(t, pollStep/2, func(o *SinkOptions) {
		filled(o)
		o.Filler = fillerPolicy{Policy: loss.Policy{LossTimeout: sinkSegment, Hysteresis: 3 * time.Second}}
	})

	run.feedPaced(units)
	run.starve(6 * time.Second)
	if err := run.stop(); err != nil {
		t.Fatalf("Drain: %v", err)
	}

	video := storedSegments(t, run.segments, "v720")
	if len(video) == 0 {
		t.Fatal("v720 published nothing at all, so this measures nothing")
	}
	skipped := video[0] + 6
	for _, span := range missingSpansOf(t, run) {
		if span.Track == "a-main" && span.From <= skipped && skipped < span.To {
			t.Errorf("the log records a-main missing over [%d, %d): a tick judged the silence "+
				"down inside the debounce, and the fill never ran over it", span.From, span.To)
		}
	}
	if !slices.Contains(storedSegments(t, run.segments, "a-main"), skipped) {
		t.Errorf("a-main did not publish position %d, which the silence skipped whole", skipped)
	}
}

// TestASilenceAfterARuledOneEndedIsJudgedOnItsOwn: a silence a tick ruled on
// leaves nothing behind it, so a later silence inside the same debounce that no
// tick found down is filled. A ruling that outlived its silence would keep every
// later one on the track a gap, which is #2270 back (#2270's mark, since
// removed by #2300).
//
// A 2 s loss timeout and an 8 s hysteresis, with the poll at x.5 s: the first
// silence, 4 s to 8 s, is filled and the verdict comes back up at 16.5 s, so
// the debounce runs to 24.5 s. The second, 16.7 s to 19.8 s, is found down by
// the tick at 19.5 s and held off: a ruled silence that skips no position whole.
// The third, 21.7 s to 24.3 s, is seen at 1.8 s by the tick at 23.5 s and is
// back before the next. Position [22 s, 24 s) is the one it skipped whole.
func TestASilenceAfterARuledOneEndedIsJudgedOnItsOwn(t *testing.T) {
	t.Parallel()
	units := ladderFixture(repeated(readFixture(t), 5))
	units = silenceBetween(units, "a-main", 4000*time.Millisecond, 8000*time.Millisecond)
	units = silenceBetween(units, "a-main", 16700*time.Millisecond, 19800*time.Millisecond)
	units = silenceBetween(units, "a-main", 21700*time.Millisecond, 24300*time.Millisecond)
	run := startLadderPhased(t, pollStep/2, func(o *SinkOptions) {
		filled(o)
		o.Filler = fillerPolicy{Policy: loss.Policy{LossTimeout: sinkSegment, Hysteresis: 8 * time.Second}}
	})

	run.feedPaced(units)
	run.starve(6 * time.Second)
	if err := run.stop(); err != nil {
		t.Fatalf("Drain: %v", err)
	}

	video := storedSegments(t, run.segments, "v720")
	if len(video) == 0 {
		t.Fatal("v720 published nothing at all, so this measures nothing")
	}
	skipped := video[0] + 11
	for _, span := range missingSpansOf(t, run) {
		if span.Track == "a-main" && span.From <= skipped && skipped < span.To {
			t.Errorf("the log records a-main missing over [%d, %d): no tick judged this silence "+
				"down, and the fill never ran over it", span.From, span.To)
		}
	}
	if !slices.Contains(storedSegments(t, run.segments, "a-main"), skipped) {
		t.Errorf("a-main did not publish position %d, which the silence skipped whole", skipped)
	}
}

// missingSpansOf is every api.SegmentsMissing row the run recorded.
func missingSpansOf(t *testing.T, run *starvedRun) []api.SegmentsMissing {
	t.Helper()

	var spans []api.SegmentsMissing
	for _, event := range channelEvents(t, run.events) {
		if missing, ok := event.(api.SegmentsMissing); ok {
			spans = append(spans, missing)
		}
	}
	return spans
}

// TestAFillableOutageOnALateAnchorLeavesNoPositionMissing is #2303's
// cold-start lane at unit level: an encoder whose units arrive most of a
// segment behind the grid instant they are placed at, stopped late in a
// position.
//
// ADR-0002 snaps the anchoring IDR's arrival down to its boundary, so every
// arrival lags its grid instant by up to one d (the snap residual the
// backstop's grace bounds). The loss timeout runs from the last arrival and the
// backstop's deadline from the grid, so the fill comes due up to one d and one
// poll later against the backstop than it does on a feed placed on its own
// arrival. The landed position holds media and is concealed; the one after it
// held none, and it is the fill's: no tick had ruled on it when the fill came
// due. It was the backstop's on the same tick instead, as an EXT-X-GAP the
// HEVC cold-start lane polled twelve times (OUT-8).
//
// The lag is the fixture shifted later than the boundary its first IDR snaps
// to; the cuts land the last video unit early, mid and late in its position;
// the phases put the deadline poll on and off the boundaries.
func TestAFillableOutageOnALateAnchorLeavesNoPositionMissing(t *testing.T) {
	t.Parallel()
	const lag = 1800 * time.Millisecond
	for _, onGrid := range []time.Duration{2200 * time.Millisecond, 3 * time.Second, 3800 * time.Millisecond} {
		for _, phase := range []time.Duration{0, 250 * time.Millisecond, 650 * time.Millisecond} {
			t.Run(fmt.Sprintf("last unit at %s on the grid, poll at +%s", onGrid, phase), func(t *testing.T) {
				var units []fixtureUnit
				for _, unit := range ladderFixture(readFixture(t)) {
					if unit.arrivalOffset < onGrid {
						unit.arrivalOffset += lag
						units = append(units, unit)
					}
				}
				run := startLadderPhased(t, phase, filled)
				run.feed(units)
				run.starve(20 * time.Second)
				if err := run.stop(); err != nil {
					t.Fatalf("Drain: %v", err)
				}
				for _, track := range ladderTrackIDs() {
					if len(run.states.filled[track]) == 0 {
						t.Fatalf("track %s was never filled, so this is not a fillable outage; filled: %v",
							track, run.states.filled)
					}
				}
				if spans := missingSpansOf(t, run); len(spans) != 0 {
					t.Errorf("a fillable outage on an anchor %s behind its arrivals left %d position spans "+
						"missing, want none: %+v; filled from %v", lag, len(spans), spans, run.states.filled)
				}
			})
		}
	}
}

// refuseOneStore refuses one track's bytes at one position, the way an archive
// refuses a span that contradicts what the key already holds, and writes every
// other span to the real store.
type refuseOneStore struct {
	api.SegmentStore
	track api.TrackID
	seg   int64
}

func (s refuseOneStore) OpenWrite(ctx context.Context, scope api.WriteScope) (api.SegmentWriteSession, error) {
	inner, err := s.SegmentStore.OpenWrite(ctx, scope)
	if err != nil {
		return nil, err
	}
	return refuseOneSession{SegmentWriteSession: inner, track: s.track, seg: s.seg}, nil
}

type refuseOneSession struct {
	api.SegmentWriteSession
	track api.TrackID
	seg   int64
}

func (s refuseOneSession) AppendChunk(track api.TrackID, seg int64, chunk []byte) error {
	if track == s.track && seg == s.seg {
		return fmt.Errorf("segment %d of %s: %w", seg, track, api.ErrUnwritable)
	}
	return s.SegmentWriteSession.AppendChunk(track, seg, chunk)
}

// TestALateFillNeverTakesBackAGapAnOpenSpanAdvertised is #2303's late fill with
// a missing span already open on the track: the archive refuses the landed
// position, so the backstop rules it missing and the span stands open while the
// fill comes due. An open span's renderers extend it to the clock-estimated
// frontier (timing's missingSpans), so a position the backstop has not ruled can
// already be listed as EXT-X-GAP. The fill must not then write it: a mark a
// player was served is never taken back (#21).
//
// It renders the track's gaps off the rows the log held at every 50 ms, and
// asserts no position ever advertised as a gap was later filled.
func TestALateFillNeverTakesBackAGapAnOpenSpanAdvertised(t *testing.T) {
	t.Parallel()
	const (
		lag     = 1800 * time.Millisecond
		onGrid  = 3800 * time.Millisecond
		refused = api.TrackID("v720")
	)
	grid := ladderGrid()
	landed := timing.SegmentAt(grid, sinkEpoch.Add(onGrid-sinkSegment/2))
	for _, phase := range []time.Duration{0, 250 * time.Millisecond, 650 * time.Millisecond} {
		t.Run(fmt.Sprintf("poll at +%s", phase), func(t *testing.T) {
			var units []fixtureUnit
			for _, unit := range ladderFixture(readFixture(t)) {
				if unit.arrivalOffset < onGrid {
					unit.arrivalOffset += lag
					units = append(units, unit)
				}
			}
			run := startLadderPhased(t, phase, func(o *SinkOptions) {
				filled(o)
				o.Store = refuseOneStore{SegmentStore: o.Store, track: refused, seg: landed}
			})
			run.feed(units)
			run.starve(20 * time.Second)
			if err := run.stop(); err != nil {
				t.Fatalf("Drain: %v", err)
			}
			if len(run.states.refused) == 0 || len(run.states.filled[refused]) == 0 {
				t.Fatalf("want %s's position %d refused and the track filled; refused %+v, filled %v",
					refused, landed, run.states.refused, run.states.filled[refused])
			}

			var rows []api.SegmentsMissing
			for _, span := range missingSpansOf(t, run) {
				if span.Track == refused {
					rows = append(rows, span)
				}
			}
			advertised := map[int64]time.Time{}
			for now := sinkEpoch; now.Before(sinkEpoch.Add(20 * time.Second)); now = now.Add(50 * time.Millisecond) {
				var held []api.TimelineEvent
				for _, row := range rows {
					if !row.Detected.After(now) {
						held = append(held, row)
					}
				}
				in := api.ManifestInput{NowMS: now.UnixMilli(), Events: held}
				segs := timing.SegmentRun{First: timing.SegmentAt(grid, sinkEpoch), Last: timing.SegmentAt(grid, now) - 1}
				for seg := range timing.MissingSegments(in, 1, grid, refused, segs) {
					if _, seen := advertised[seg]; !seen {
						advertised[seg] = now
					}
				}
			}
			for _, seg := range run.states.filled[refused] {
				if at, gap := advertised[seg]; gap {
					t.Errorf("%s's position %d was advertised as a gap at %s and then filled: a served gap "+
						"was taken back (#21); rows %+v, filled %v",
						refused, seg, at.Format("15:04:05.000"), rows, run.states.filled[refused])
				}
			}
		})
	}
}
