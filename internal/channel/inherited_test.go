package channel

import (
	"testing"
	"time"

	"github.com/Eyevinn/fluxpackr/internal/store"
	"github.com/Eyevinn/fluxpackr/internal/timeline"
	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// The trunk on an inherited timeline (ING-14, m3-contribution AD-6): the whole
// chain — stage, packager, writer, store, timeline — run over the committed
// capture with the anchor taken from the encoder's own decode times instead of
// from their arrival.
//
// Two facts are pinned here that no unit test in internal/timing can reach. The
// segment number and the tfdt the *bytes* carry are the encoder's arithmetic,
// d·N with N = tfdt / d; and a feed that goes away and comes back continuing its
// own timeline opens no Interval at all, which is the property the two-node
// byte-identity lane rests on.

// inheritedSourceTicks is the clock the committed fixture's timestamps are
// counted in, and the clock the CMAF-Ingest door delivers every track in.
const inheritedSourceTicks = 90000

// inheritedD is the channel's 2 s segment duration in that clock.
const inheritedD = 2 * inheritedSourceTicks

// audioFrameTicks is one AAC frame of the committed capture in its own
// timescale: 1024 samples at 48 kHz.
const audioFrameTicks = 1024

// inheritedOptions is sinkOptions plus the one declaration that changes the
// anchor: the channel states its rate, and its anchor is the encoder's timeline.
func inheritedOptions(
	segments *store.Memory, events *timeline.InProcess, report *inheritedReport,
) SinkOptions {
	options := sinkOptions(segments, events, sinkEpoch)
	options.InheritedTimeline = true
	options.FrameRate = api.Rational{Num: 25, Den: 1}
	options.AnchorSource = "cmaf-ingest-tfdt"
	options.Report = report
	return options
}

// inheritedReport counts the one thing this test asks of the metrics plane.
type inheritedReport struct {
	*recordingStates
	reanchors int
}

func (r *inheritedReport) Reanchored(uint64) { r.reanchors++ }

func TestATrunkOnAnInheritedTimelineNumbersEverySegmentByItsOwnTfdt(t *testing.T) {
	run, _ := runInherited(t, readFixture(t))

	for _, track := range []api.TrackID{"v720", "a-main"} {
		ref := api.TrackRef{Channel: "ch-a", ConfigID: run.ConfigID(), Track: track}
		numbers := run.segments.SegmentNumbers(ref)
		if len(numbers) == 0 {
			t.Fatalf("track %s stored no segment", track)
		}
		timescale := run.timescale(track)
		trackD := inheritedD * timescale / inheritedSourceTicks

		for _, number := range numbers {
			body, _, err := run.segments.Read(ref, number)
			if err != nil {
				t.Fatalf("reading %s segment %d: %v", track, number, err)
			}
			bytes := make([]byte, 0)
			buffer := make([]byte, 64*1024)
			for at := int64(0); ; {
				n, readErr := body.ReadAt(buffer, at)
				bytes = append(bytes, buffer[:n]...)
				at += int64(n)
				if readErr != nil || n == 0 {
					break
				}
			}
			tfdt, _ := boxTiming(t, bytes)
			boundary := uint64(number * trackD)
			switch {
			case track == "v720" && tfdt != boundary:
				// TIME-3's value, and the one that makes two nodes' bytes
				// comparable: a video segment starts exactly on the boundary,
				// because a segment starts on an IDR and the encoder put its
				// fragment boundary there.
				t.Errorf("%s segment %d declares tfdt %d, want d·N = %d",
					track, number, tfdt, boundary)
			case track != "v720" && (tfdt < boundary || tfdt >= boundary+audioFrameTicks):
				// TIME-4: an audio segment starts at the first frame whose grid
				// time is at or past the boundary, so its tfdt is inside one
				// frame of it rather than on it. What has to hold for
				// byte-identity is that both nodes compute the same number, and
				// this is the rule that number follows.
				t.Errorf("%s segment %d declares tfdt %d, want the first frame at or after %d "+
					"and inside one frame of it", track, number, tfdt, boundary)
			}
		}
		// And the numbering is the encoder's: the capture starts at tfdt 0, so
		// the first position is 0 and they run consecutively from there.
		if numbers[0] != 0 {
			t.Errorf("track %s opens at position %d, want 0 = tfdt / d of the first fragment",
				track, numbers[0])
		}
	}
}

// TestAReconnectingEncoderThatContinuesItsTfdtOpensNoInterval is the criterion
// this task exists for, and it is the one the task file's own text contradicts
// itself about: its prose says "opens no Interval" two lines above a sentence
// asking for one Interval. No Interval is what the code does and what HA-4
// needs — a returning encoder whose tfdt continues has not moved the anchor, so
// there is nothing for a boundary to announce.
//
// The path that opens one on the arrival-time anchor is named in the assertions
// below: a returning feed's step exceeds DriftTolerance *and* its drift exceeds
// d + tolerance, so anomalous holds it, classify returns VerdictReanchored and
// the stage re-establishes the anchor. On an inherited timeline drift is
// unjudgeable — there is no arrival-time claim for the unit to violate — so
// anomalous returns false at its !judgeable arm and the unit is placed where its
// own timestamp says. The gap becomes missing segments, which is the honest
// answer: those positions were never produced.
func TestAReconnectingEncoderThatContinuesItsTfdtOpensNoInterval(t *testing.T) {
	units := readFixture(t)

	// Six positions of nothing — twelve seconds — and then the same encoder
	// again, continuing its own decode times.
	var lastVideo int64
	for _, unit := range units {
		if unit.track == "v720" && unit.pts > lastVideo {
			lastVideo = unit.pts
		}
	}
	const gapPositions = 6
	resume := (lastVideo/inheritedD + 1 + gapPositions) * inheritedD
	if resume%inheritedD != 0 {
		t.Fatalf("the resumed feed starts at %d, which is not a fragment boundary", resume)
	}

	// The arrivals continue almost unbroken while the timestamps jump, which is
	// what a reconnecting encoder that buffered through its outage delivers: the
	// twelve seconds it counted through arrive in a burst rather than in twelve
	// seconds of wall clock. That shape is the one the two anchors disagree
	// about — see the assertion on the arrival-time path below.
	var lastArrival time.Duration
	for _, unit := range units {
		lastArrival = max(lastArrival, unit.arrivalOffset)
	}
	feed := units
	for _, unit := range units {
		unit.pts += resume
		unit.dts += resume
		unit.arrivalOffset += lastArrival + 40*time.Millisecond
		feed = append(feed, unit)
	}

	run, report := runInherited(t, feed)

	configurations, intervals := 0, 0
	var missing []api.SegmentsMissing
	for _, event := range run.timelineEvents(t) {
		switch typed := event.(type) {
		case api.ConfigurationOpened:
			configurations++
		case api.IntervalOpened:
			intervals++
		case api.SegmentsMissing:
			missing = append(missing, typed)
		}
	}
	if configurations != 1 {
		t.Errorf("the run opened %d Configurations, want 1: a returning encoder that continued its "+
			"own tfdt never moved the anchor", configurations)
	}
	if intervals > 1 {
		t.Errorf("the run opened %d Intervals, want only the one the Configuration opened with: "+
			"nothing broke the anchor", intervals)
	}
	if report.reanchors != 0 {
		t.Errorf("fluxpackr_reanchors_total advanced by %d, want 0", report.reanchors)
	}

	// The gap is a SegmentsMissing span over the positions nothing arrived for,
	// which is what makes the claim honest rather than silent.
	from, to := lastVideo/inheritedD+1, resume/inheritedD
	var covered bool
	for _, span := range missing {
		if span.From <= from && span.To >= to {
			covered = true
		}
	}
	if !covered {
		t.Errorf("no SegmentsMissing span covers positions [%d, %d); the run recorded %+v",
			from, to, missing)
	}

	// And the resumed media is numbered by its own tfdt, not from where the
	// closed run stopped.
	ref := api.TrackRef{Channel: "ch-a", ConfigID: run.ConfigID(), Track: "v720"}
	numbers := run.segments.SegmentNumbers(ref)
	if len(numbers) == 0 {
		t.Fatal("the video track stored no segment")
	}
	if last := numbers[len(numbers)-1]; last < to {
		t.Errorf("the highest stored position is %d, want at least %d = the resumed tfdt over d",
			last, to)
	}

	// And the path that opens one today, run rather than described: the same
	// feed on the arrival-time anchor. Its step exceeds DriftTolerance and its
	// drift exceeds d + tolerance, so anomalous holds the run, classify returns
	// VerdictReanchored and the stage re-establishes the anchor — which is a
	// second Configuration and a re-anchor counted.
	arrivalRun, arrivalReport := runArrivalAnchored(t, feed)
	boundaries := 0
	for _, event := range arrivalRun.timelineEvents(t) {
		if _, opens := event.(api.ConfigurationOpened); opens {
			boundaries++
		}
	}
	if arrivalReport.reanchors == 0 && boundaries == 1 {
		t.Errorf("the same feed on the arrival-time anchor opened %d Configurations and re-anchored "+
			"%d times; if it costs nothing there either, this test is not measuring the difference",
			boundaries, arrivalReport.reanchors)
	}
}

// runArrivalAnchored is runInherited's control: the same trunk with the anchor
// this project has always had.
func runArrivalAnchored(t *testing.T, units []fixtureUnit) (trunkRun, *inheritedReport) {
	t.Helper()
	return runTrunkWith(t, units, func(o *SinkOptions) {
		o.InheritedTimeline = false
		o.AnchorSource = "arrival-time"
	})
}

// runInherited runs a feed through a fresh trunk on the inherited timeline.
func runInherited(t *testing.T, units []fixtureUnit) (trunkRun, *inheritedReport) {
	t.Helper()
	return runTrunkWith(t, units, func(*SinkOptions) {})
}

func runTrunkWith(
	t *testing.T, units []fixtureUnit, adjust func(*SinkOptions),
) (trunkRun, *inheritedReport) {
	t.Helper()

	segments := store.NewMemory(store.Options{})
	events := timeline.New()
	t.Cleanup(func() { _ = events.Close() })

	report := &inheritedReport{recordingStates: &recordingStates{}}
	options := inheritedOptions(segments, events, report)
	adjust(&options)
	sink := NewSink(options)
	source := syntheticSource(units, sinkEpoch)

	media, sourceEvents, err := source(t.Context())
	if err != nil {
		t.Fatalf("starting the synthetic source: %v", err)
	}
	go func() {
		for range sourceEvents {
		}
	}()
	if err := sink.Drain(t.Context(), media, nil); err != nil {
		t.Fatalf("Drain: %v", err)
	}
	return trunkRun{sink: sink, segments: segments, events: events}, report
}
