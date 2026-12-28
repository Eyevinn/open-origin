package channel

import (
	"cmp"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/config"
	"github.com/Eyevinn/open-origin/internal/ingest"
	"github.com/Eyevinn/open-origin/internal/ingest/inputclock"
	"github.com/Eyevinn/open-origin/internal/monitor"
	"github.com/Eyevinn/open-origin/internal/output"
	"github.com/Eyevinn/open-origin/internal/testsupport"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// #2515 is an hls-pull ladder on the hls-program-date-time anchor whose origin
// lists one rendition after its siblings, and this file is that delivery shape:
// every track's segments delivered whole a reload after their end, the lagging
// one's later still, each playlist read at its delivery, on a scripted clock.
//
// It was found on a live lane, not here: a takeover gate refused after the two
// nodes filled a lagging rendition differently. On this anchor a segment's fate
// is its own PDT on the channel clock, so the user decided (2026-12-03) that a
// rendition's position against its siblings' does not make it missing there.
// The tests below are the head-against-base table that decision was taken on:
// how far behind a rendition still plays its own media, what happens past that,
// what a stopped one costs, and that the other anchors keep the relative clause.

// lagged is the rendition these tests list behind its siblings or stop.
const lagged = api.TrackID("v720")

// TestARenditionListedASegmentBehindItsSiblingsIsNotFilledOnThePDTAnchor is
// #2515 at unit level: an hls-pull ladder on the PDT anchor whose origin lists
// v720 one segment after v1080, v540 and the audio. Every v720 segment arrives
// d plus a reload after its siblings', inside its deadline and with its PDT
// where it belongs, so the stateless anchor (PDT/d within R, else a gap) has
// no gap to write. The audio's EXTINF overhangs the grid boundary by one frame,
// which puts the audio's newest unit one position ahead of the leaders'.
//
// With the overhang and v720's reload landing after a tick, presence's
// relative clause (lag 3) called v720 starving while it waited, and the loss
// detector's edge, moved by the siblings' own stamps (Detector.Saw → Advance),
// stood 2·d past v720's last stamp, so Down held and fillLost back-dated
// filler over positions v720's media was on its way to. On the PDT anchor the
// relative clause no longer applies (the user, 2026-12-03). The other two rows
// are the controls the root cause names: neither condition alone fills.
func TestARenditionListedASegmentBehindItsSiblingsIsNotFilledOnThePDTAnchor(t *testing.T) {
	t.Parallel()
	for _, row := range []struct {
		name     string
		overhang bool
		reload   time.Duration // after its siblings' next segment
	}{
		{"audio overhangs, the lagging reload after a tick", true, pollStep},
		{"no overhang, the lagging reload after a tick", false, pollStep},
		{"audio overhangs, the lagging reload with its siblings", true, 0},
	} {
		t.Run(row.name, func(t *testing.T) {
			t.Parallel()
			got := runLagged(t, laggedRow{anchor: config.AnchorHLSProgramDateTime, behind: 1,
				overhang: row.overhang, reload: row.reload, stopAfter: -1})
			if len(got.inside) > 0 || got.dropped > 0 {
				t.Errorf("%s, listed a segment behind its siblings with every segment in time, was filled "+
					"over %v and lost %d units to the sink; its media reached position %d",
					lagged, got.inside, got.dropped, got.lastVideo)
			}
		})
	}
}

// TestARenditionListedSeveralSegmentsBehindStaysLiveOnThePDTAnchor is the
// head-against-base table's lagging rows (#2515, the user's option B,
// 2026-12-03). While its lag is inside the Frontier's cap plus one d (6 s + 2 s
// here, d = T = 2 s) a rendition listed k segments after its siblings plays
// its own media and the channel reads LIVE. Past that (4 behind is 8 s plus a
// reload) its segments complete after their deadline, so it is ruled missing
// exactly as before the change: at 4 behind its late units are dropped and its
// positions filled; at 5 behind the packager refuses its late units and its
// positions are gapped, never filled. The bound is in seconds, not segments: 3
// behind with a reload about d late behaves as 4 behind does.
func TestARenditionListedSeveralSegmentsBehindStaysLiveOnThePDTAnchor(t *testing.T) {
	t.Parallel()
	for _, row := range []struct {
		behind int
		live   bool
		gapped bool // its units refused and its positions gapped rather than filled
	}{
		{1, true, false}, {2, true, false}, {3, true, false}, {4, false, false}, {5, false, true},
	} {
		t.Run(fmt.Sprintf("%d behind", row.behind), func(t *testing.T) {
			t.Parallel()
			got := runLagged(t, laggedRow{anchor: config.AnchorHLSProgramDateTime, behind: row.behind,
				overhang: true, reload: pollStep, stopAfter: -1})
			t.Logf("%d behind: missing=%v DEGRADED=%v filled=%v dropped=%d refused=%d of %d gapped=%v",
				row.behind, got.missing, got.degraded, got.inside, got.dropped, got.refused, got.fed, got.gaps)
			if row.live {
				if got.missing || got.degraded || len(got.inside) > 0 || got.dropped > 0 {
					t.Errorf("%s listed %d segments behind its siblings, every segment inside its deadline: "+
						"missing=%v, DEGRADED=%v, filled over %v, %d units dropped; want its own media and LIVE",
						lagged, row.behind, got.missing, got.degraded, got.inside, got.dropped)
				}
				return
			}
			if !got.missing || !got.degraded {
				t.Errorf("%s listed %d segments behind, past the cap and a d: missing=%v, "+
					"DEGRADED=%v; want it missing and the channel DEGRADED, as before #2515",
					lagged, row.behind, got.missing, got.degraded)
			}
			if row.gapped {
				if got.refused == 0 || len(got.gaps) == 0 || len(got.inside) > 0 || got.dropped > 0 {
					t.Errorf("%s listed %d segments behind: the packager refused %d of its %d units, gapped %v, "+
						"filled %v, the sink dropped %d; want its units refused and its positions gapped, "+
						"never filled, as before #2515", lagged, row.behind, got.refused, got.fed, got.gaps,
						got.inside, got.dropped)
				}
				return
			}
			if len(got.inside) == 0 || got.dropped == 0 {
				t.Errorf("%s listed %d segments behind: filled %v and the sink dropped %d of its units; "+
					"want filler over its positions and its late units dropped, as before #2515",
					lagged, row.behind, got.inside, got.dropped)
			}
		})
	}
}

// TestARenditionListedBehindIsStillMissingOnTheOtherAnchors is the scope of
// #2515's change: only the PDT anchor drops the relative clause. On the
// cmaf-ingest-tfdt and arrival-time anchors a rendition one segment behind
// its siblings, the row the PDT anchor now reads LIVE, is still ruled missing
// and the channel DEGRADED.
func TestARenditionListedBehindIsStillMissingOnTheOtherAnchors(t *testing.T) {
	t.Parallel()
	for _, anchor := range []string{config.AnchorCMAFIngestTfdt, config.AnchorArrivalTime} {
		t.Run(anchor, func(t *testing.T) {
			t.Parallel()
			got := runLagged(t, laggedRow{anchor: anchor, behind: 1, overhang: true, reload: pollStep,
				stopAfter: -1})
			t.Logf("%s: missing=%v DEGRADED=%v filled=%v dropped=%d", anchor, got.missing, got.degraded,
				got.inside, got.dropped)
			if !got.missing || !got.degraded {
				t.Errorf("on the %s anchor, %s a segment behind its siblings was missing=%v and "+
					"the channel DEGRADED=%v; the relative clause is the PDT anchor's alone to drop",
					anchor, lagged, got.missing, got.degraded)
			}
		})
	}
}

// TestARenditionThatStopsIsFilledOnThePDTAnchor is the table's stopped row.
// With no relative clause a rendition the origin stops listing is ruled by its
// own silence: DEGRADED and filler still come, from the position after its
// last media, inside the silence threshold plus one poll of its last arrival,
// and not before that threshold less the poll that samples it. The relative
// clause ruled it a poll (0.5·d) earlier, 3.9 s after its last arrival here.
func TestARenditionThatStopsIsFilledOnThePDTAnchor(t *testing.T) {
	t.Parallel()
	const stopAfter = 6
	got := runLagged(t, laggedRow{anchor: config.AnchorHLSProgramDateTime, overhang: true,
		reload: 0, stopAfter: stopAfter})
	t.Logf("%s stopped after position %d (last arrival %s): missing at %s, filler from position %d at %s",
		lagged, stopAfter, got.lastArrival, got.missingAt, got.firstFilled, got.filledAt)
	if !got.missing || !got.degraded || got.filledAt == 0 {
		t.Fatalf("%s stopped after position %d: missing=%v, DEGRADED=%v, filled=%v; want DEGRADED and filler",
			lagged, stopAfter, got.missing, got.degraded, got.filledAt != 0)
	}
	if got.firstFilled != stopAfter+1 {
		t.Errorf("the fill began at position %d, want %d: the one after the stopped rendition's last media",
			got.firstFilled, stopAfter+1)
	}
	silence := starvationThreshold(sinkSegment, pollStep, true, 0)
	if got.missingAt-got.lastArrival <= silence-pollStep {
		t.Errorf("it went missing at %s, %s after its last arrival at %s: before its own silence "+
			"(%s, less a poll) could rule it, so a sibling's position did",
			got.missingAt, got.missingAt-got.lastArrival, got.lastArrival, silence)
	}
	bound := got.lastArrival + silence + pollStep
	if got.filledAt > bound {
		t.Errorf("the fill came at %s, past %s: the silence threshold plus a poll after the last arrival at %s",
			got.filledAt, bound, got.lastArrival)
	}
}

// laggedRow is one ladder run: on which anchor, how many segments the origin
// lists v720 after its siblings, how long after its siblings' reload v720's
// lands, whether the audio overhangs the grid boundary, and the last position
// v720 delivers (negative: all of them).
type laggedRow struct {
	anchor    string
	behind    int
	reload    time.Duration
	overhang  bool
	stopAfter int64
}

// laggedOutcome is what an operator would see of v720, each instant measured
// from the grid's epoch on the scripted clock.
type laggedOutcome struct {
	inside      []string // filled runs below the ladder's last video position
	dropped     int      // v720 units the sink dropped
	fed         int      // v720 units fed
	refused     int      // v720 units the packager refused
	gaps        []string // v720 missing spans (gaps) below the ladder's last video position
	missing     bool     // v720 was ever flagged missing
	degraded    bool     // the channel ever read DEGRADED
	lastVideo   int64
	lastArrival time.Duration // v720's last delivery
	missingAt   time.Duration // v720 first flagged missing
	filledAt    time.Duration // v720's first position filled
	firstFilled int64
}

// stampedFlags records when v720 was first flagged missing and first filled.
type stampedFlags struct {
	*recordingStates
	missingAt, filledAt time.Time
	firstFilled         int64
}

func (s *stampedFlags) TrackMissing(track api.TrackID, missing bool) {
	s.recordingStates.TrackMissing(track, missing)
	if track == lagged && missing && s.missingAt.IsZero() {
		s.missingAt = s.clk.Now()
	}
}

func (s *stampedFlags) SegmentFilled(track api.TrackID, seg int64) {
	s.recordingStates.SegmentFilled(track, seg)
	if track == lagged && s.filledAt.IsZero() {
		s.filledAt, s.firstFilled = s.clk.Now(), seg
	}
}

// runLagged feeds the ladder as an hls-pull origin serves it: each track's
// segments delivered whole a reload after their end, v720's row.behind
// segments (plus row.reload) later still, each playlist read at its delivery.
func runLagged(t *testing.T, row laggedRow) laggedOutcome {
	t.Helper()
	epoch := time.Unix(0, 0)
	var frontier *inputclock.Frontier
	var flags *stampedFlags
	run := startLadderPhased(t, epoch.Sub(sinkEpoch), func(o *SinkOptions) {
		filled(o)
		// A follower joining an origin takes each rendition's newest listed
		// segment at once, so a rendition listed behind is not late to start;
		// fed from position 0, it is, and the start grace is not this row's.
		o.StartGrace = 30 * time.Second
		o.AnchorSource = row.anchor
		o.SegmentGranular = true
		if row.anchor != config.AnchorArrivalTime {
			o.InheritedTimeline, o.FrameRate = true, api.Rational{Num: 25, Den: 1}
		}
		if row.anchor == config.AnchorHLSProgramDateTime {
			frontier = inputclock.NewFrontier(60*time.Second, sinkSegment)
			o.PDT, o.Frontier = &ingest.PDTFacts{}, frontier
		}
		flags = &stampedFlags{recordingStates: o.Report.(*recordingStates)}
		o.Report = flags
	})

	// Each track's segments as its origin serves them. An overhanging audio
	// segment ends on the first frame at or past the boundary.
	units := repeated(ladderFixture(readFixture(t)), 4)
	var frame int64
	for i, unit := range units[1:] {
		if unit.track == "a-main" && units[i].track == "a-main" && frame == 0 {
			frame = unit.pts - units[i].pts
		}
	}
	type delivery struct {
		at    time.Duration
		track api.TrackID
		seg   int64
		units []api.MediaUnit
	}
	byKey := map[[2]any]*delivery{}
	var deliveries []*delivery
	var out laggedOutcome
	for _, unit := range units {
		seg := unit.pts / inheritedD
		if unit.track == "a-main" && row.overhang {
			seg = max(unit.pts-frame, 0) / inheritedD
		}
		if unit.track == lagged && row.stopAfter >= 0 && seg > row.stopAfter {
			continue
		}
		if unit.track != "a-main" {
			out.lastVideo = max(out.lastVideo, seg)
		}
		key := [2]any{unit.track, seg}
		d, ok := byKey[key]
		if !ok {
			at := time.Duration(seg+1)*sinkSegment + 100*time.Millisecond
			if unit.track == lagged {
				at += time.Duration(row.behind)*sinkSegment + row.reload
				out.lastArrival = max(out.lastArrival, at)
			}
			d = &delivery{at: at, track: unit.track, seg: seg}
			byKey[key] = d
			deliveries = append(deliveries, d)
		}
		d.units = append(d.units, unit.mediaUnit(epoch))
		if unit.track == lagged {
			out.fed++
		}
	}
	slices.SortStableFunc(deliveries, func(a, b *delivery) int { return cmp.Compare(a.at, b.at) })

	// Each delivery goes in before the first tick past its arrival, its
	// playlist read at that arrival and listing its segment's end; the
	// deliveries of one tick's window go in together, since the stage places
	// nothing before the reference video's first unit.
	for next := 0; next < len(deliveries) && len(run.drained) == 0; {
		for len(run.drained) == 0 && run.clock.Now().Sub(epoch)+pollStep < deliveries[next].at {
			run.starve(pollStep)
		}
		var window []api.MediaUnit
		for ; next < len(deliveries) && deliveries[next].at <= run.clock.Now().Sub(epoch)+pollStep; next++ {
			d := deliveries[next]
			at := epoch.Add(d.at)
			frontier.Listed(d.track, epoch.Add(time.Duration(d.seg+1)*sinkSegment), sinkSegment, at)
			for i := range d.units {
				d.units[i].ArrivalTS = at
			}
			window = append(window, d.units...)
		}
		feedOrDropped(run, window)
	}
	out.dropped = run.states.droppedOnTracks(monitor.EdgeSink)[lagged]
	out.refused = run.states.droppedOnTracks(monitor.EdgePackager)[lagged]
	// Logged once stop has returned: the stages write both from their own
	// goroutines until then (#2524).
	err := run.stop()
	run.t.Logf("dropped per edge %v; v720 filled positions %v", run.states.dropped, run.states.filled[lagged])
	if err != nil {
		t.Fatal(err)
	}
	events := publishedBy(t, run.events, "ch-a")
	for _, event := range events {
		if gap, ok := event.(api.SegmentsMissing); ok && gap.Track == lagged && gap.From < out.lastVideo {
			out.gaps = append(out.gaps, fmt.Sprintf("[%d,%d)", gap.From, gap.To))
		}
	}

	for _, fill := range output.FilledRuns(events, run.sink.ConfigID(), lagged) {
		if from := fill.From.Sub(epoch) / sinkSegment; int64(from) < out.lastVideo {
			out.inside = append(out.inside, fmt.Sprintf("[%d,%d)", from, fill.To.Sub(epoch)/sinkSegment))
		}
	}
	for _, flag := range run.states.missing {
		out.missing = out.missing || (flag.track == lagged && flag.missing)
	}
	out.degraded = run.states.sawState(monitor.ChannelDegraded)
	if !flags.missingAt.IsZero() {
		out.missingAt = flags.missingAt.Sub(epoch)
	}
	if !flags.filledAt.IsZero() {
		out.filledAt, out.firstFilled = flags.filledAt.Sub(epoch), flags.firstFilled
	}
	return out
}

// feedOrDropped is feedUnits for a run whose sink may drop units a rendition
// delivered past their deadline: it waits for every unit to be placed or
// dropped at the sink, since a dropped one is never placed.
func feedOrDropped(run *starvedRun, units []api.MediaUnit) {
	run.t.Helper()
	before := run.sink.Units() + int64(run.states.droppedOn(monitor.EdgeSink))
	for _, unit := range units {
		select {
		case run.in <- unit:
		case err := <-run.drained:
			run.drained <- err
			return
		}
	}
	for deadline := time.Now().Add(testsupport.WaitCap(run.t)); ; time.Sleep(time.Millisecond) {
		done := run.sink.Units() + int64(run.states.droppedOn(monitor.EdgeSink))
		if done >= before+int64(len(units)) || len(run.drained) > 0 {
			return
		}
		if !time.Now().Before(deadline) {
			run.t.Fatalf("the sink placed or dropped %d of %d fed units before the test's deadline",
				done-before, len(units))
		}
	}
}
