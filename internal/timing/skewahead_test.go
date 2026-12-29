package timing

import (
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// skewTrace is recordingReporter with the order of what it was told kept: every
// skew reading, and how many refusals had been counted when it was taken.
type skewTrace struct {
	recordingReporter
	readings []skewReading
}

type skewReading struct {
	skew    time.Duration
	refused int // refusals counted before this reading
}

func (r *skewTrace) IngestClockSkew(track api.TrackID, skew time.Duration) {
	r.recordingReporter.IngestClockSkew(track, skew)
	r.readings = append(r.readings, skewReading{skew: skew, refused: len(r.implausible)})
}

// fastClockFeed is one video track whose source clock runs ppm fast: its media
// arrives in 1/(1+ppm·10⁻⁶) of the time it plays.
func fastClockFeed(frames int, ppm int64) []api.MediaUnit {
	units := make([]api.MediaUnit, 0, frames)
	for frame := range frames {
		pts := int64(frame) * videoStep
		plays := time.Duration(pts) * time.Second / time.Duration(MPEG2TSTimescale)
		units = append(units, api.MediaUnit{
			TrackID:      "v720",
			PTS:          pts,
			DTS:          pts,
			ArrivalTS:    stageEpoch.Add(plays - plays*time.Duration(ppm)/time.Duration(1_000_000+ppm)),
			RandomAccess: frame%ladderGOP == 0,
		})
	}
	return units
}

// TestAFastClockIsRefusedAtTheLeadBoundAndThenReanchored is what A16 reads on
// the ahead side (dev-984, dev-1031), and why its page reads only the other side.
//
// The skew a track reports is the last unit it *placed*: a unit the pacer refuses
// returns before the report (emit's carried result) and moves only
// open_origin_pts_implausible_total. A source clock running fast walks the gauge up
// to the pacer's bound, defaultMaxLead, and on this one-track feed never past it
// (the bound is measured from the newest arrival on any track, so on a channel a
// track whose arrivals trail that one reads past it by the spread). What follows
// is not an output that stays stopped: the refusals open a gap in the track's timestamps
// from the last unit placed, and once that gap is DriftTolerance wide the
// evidence buffer corroborates the next units as a timeline shift and the stage
// re-anchors, discarding what the pacer held ahead of the clock. The gauge
// restarts near zero and the cycle repeats every MaxLead/ε. A page waiting for
// the gauge to pass 30 s on that side cannot fire, and one on the gauge beside
// the refusals would be true for half a segment of media.
//
// The clock is 1 % fast, so the bound is reached about 3000 s in, and the policy
// is the one internal/channel's classificationPolicy derives for a 2 s grid
// (ladderPolicy: half a segment of drift tolerance, a debounce of eight).
func TestAFastClockIsRefusedAtTheLeadBoundAndThenReanchored(t *testing.T) {
	t.Parallel()
	const frames = 3200 * 25 // 3200 s of media at 25 fps

	report := &skewTrace{}
	options := videoOnly()
	options.Classification = ladderPolicy()
	options.PaceToArrival = true
	options.Report = report

	placed := runStage(t, fastClockFeed(frames, 10_000), options)

	if len(report.implausible) == 0 {
		t.Fatal("the pacer refused nothing on a clock whose lead passes defaultMaxLead; " +
			"the fixture never reached the state A16 is about")
	}
	for _, refused := range report.implausible {
		if refused.track != "v720" {
			t.Errorf("a refusal was counted on %q, want v720, the track that ran ahead", refused.track)
		}
	}

	// Up to the first refusal the gauge follows the clock to the bound, and no
	// further: a unit past it is refused before it is reported.
	var before, after []skewReading
	for _, reading := range report.readings {
		if reading.refused == 0 {
			before = append(before, reading)
		} else {
			after = append(after, reading)
		}
	}
	if len(before) == 0 || len(after) == 0 {
		t.Fatalf("%d readings before the first refusal and %d after; want both", len(before), len(after))
	}
	peak := before[len(before)-1].skew
	if floor := defaultMaxLead - time.Second; peak < floor || peak > defaultMaxLead {
		t.Errorf("the gauge read %s when the pacer began refusing, want within a second under "+
			"defaultMaxLead (%s): the clock walked the lead to the bound", peak, defaultMaxLead)
	}
	for _, reading := range report.readings {
		if reading.skew > defaultMaxLead {
			t.Fatalf("the gauge read %s, past defaultMaxLead (%s); a unit that far ahead is "+
				"refused before it is reported", reading.skew, defaultMaxLead)
		}
	}

	// The refusals are one burst of at most DriftTolerance of media, all counted
	// before the gauge moves again: while they last it holds the last carried unit.
	burst := after[0].refused
	if burst != len(report.implausible) {
		t.Errorf("%d refusals came before the gauge moved again and %d in all; want one burst",
			burst, len(report.implausible))
	}
	frame := time.Second * time.Duration(videoStep) / time.Duration(MPEG2TSTimescale)
	if limit := int(ladderPolicy().DriftTolerance / frame); burst > limit {
		t.Errorf("the pacer refused %d units, want at most %d: DriftTolerance of media opens "+
			"the gap the evidence buffer re-anchors on", burst, limit)
	}

	// Then the stage re-anchors on its own, and the gauge restarts below the ticket.
	reanchored := false
	for _, unit := range placed {
		reanchored = reanchored || unit.Cause == CauseTimeline
	}
	if !reanchored {
		t.Error("no placed unit opened a timeline re-anchor after the refusals")
	}
	if got := after[0].skew; got >= 5*time.Second {
		t.Errorf("the first reading after the refusals is %s, want under the ticket's 5 s: "+
			"the re-anchor snaps the grid back to arrival", got)
	}
	if got := report.dropped["timing-reanchor"]; got == 0 {
		t.Error("the re-anchor discarded nothing on timing-reanchor; the pacer was holding " +
			"MaxLead of media ahead of the clock (dev-1045)")
	}

	// The skip is its size (dev-1479, runbook A16's "about 30 s"): the re-anchor
	// discards what the pacer held, defaultMaxLead of media less what it
	// released while it refused the burst, which is DriftTolerance at most.
	// The burst and the discard are defaultMaxLead to a frame, while what the
	// pacer released during the burst is the burst's media to within
	// burst·ε/(1+ε) for a clock ε fast, and that is at most a frame: with a
	// DriftTolerance of 1 s and 40 ms frames, ε up to about 4 %. The row runs at 1 %.
	discarded := time.Duration(report.dropped["timing-reanchor"]) * frame
	if floor := defaultMaxLead - ladderPolicy().DriftTolerance - frame; discarded < floor || discarded > defaultMaxLead {
		t.Errorf("the re-anchor discarded %s of media, want within %s of defaultMaxLead (%s): what the pacer held",
			discarded, ladderPolicy().DriftTolerance, defaultMaxLead)
	}
	if skip := discarded + time.Duration(burst)*frame; skip < defaultMaxLead-frame || skip > defaultMaxLead+frame {
		t.Errorf("the programme skipped %s, %d units refused and %s discarded, want defaultMaxLead (%s) to a frame",
			skip, burst, discarded, defaultMaxLead)
	}
}
