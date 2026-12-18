package channel

import (
	"bytes"
	"errors"
	"io"
	"math"
	"slices"
	"testing"
	"time"

	"github.com/Eyevinn/dash-mpd/mpd"
	"github.com/Eyevinn/mp4ff/mp4"

	"github.com/Eyevinn/open-origin/internal/output"
	"github.com/Eyevinn/open-origin/internal/store"
	"github.com/Eyevinn/open-origin/internal/timeline"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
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

func (r *inheritedReport) Reanchored(uint64, timing.ReanchorCause) { r.reanchors++ }

func TestATrunkOnAnInheritedTimelineNumbersEverySegmentByItsOwnTfdt(t *testing.T) {
	t.Parallel()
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
	t.Parallel()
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
		t.Errorf("open_origin_reanchors_total advanced by %d, want 0", report.reanchors)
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

// TestAnInheritedReorderedChannelServesWhatItsManifestsSay is the second half of
// #317, read through the origin the way a player reads it. The encoder is the one
// the test below feeds — IDR decoding at d·N, presenting two frames later — and
// its tfdt is wall-clock, as the door requires on this anchor. It is cut on a GOP
// boundary, the channel fills with slate, and the encoder comes back continuing
// its own timeline, so the ladder has a live → slate seam and a slate → live one.
//
// Kept verbatim, the offset made every live position present over
// [d·N + 2f, d·(N+1) + 2f): the packager read each one as a head lost by two
// frames and recorded a SegmentConcealed row, HLS listed it at 1.920, the MPD
// started it two frames before its first picture, and each slate seam overlapped
// or gapped by two frames. The offset is normalised to the IDR's (the packager's
// normOf, the user decision of 2026-09-24), so every one of those agrees with the
// grid: every stored position decodes and presents over exactly [d·N, d·(N+1)),
// the DASH template starts it at the same instant, HLS lists it at 2.000, and no
// video position is recorded concealed.
func TestAnInheritedReorderedChannelServesWhatItsManifestsSay(t *testing.T) {
	t.Parallel()
	const (
		cut  = 4 * time.Second // the arrival of position 2's IDR: positions 0 and 1 are whole
		back = 10 * time.Second
	)
	units := ladderFixture(readFixtureFile(t, "testdata/units-bframes.fixture"))
	wallclock := sinkEpoch.Unix() / 2 * inheritedD
	var before []fixtureUnit
	for i := range units {
		units[i].pts += wallclock
		units[i].dts += wallclock
		if units[i].arrivalOffset < cut {
			before = append(before, units[i])
		}
	}

	run := startLadderWith(t, func(o *SinkOptions) {
		filled(o)
		o.InheritedTimeline = true
		o.FrameRate = api.Rational{Num: 25, Den: 1}
		o.AnchorSource = "cmaf-ingest-tfdt"
	})
	run.feed(before)
	run.starve(cut)
	run.say(api.SourceLost)
	run.starve(back - cut - pollStep)
	run.feed(afterOutage(units, back))
	run.starve(fillHysteresis + 3*sinkSegment)
	if err := run.stop(); err != nil {
		t.Fatalf("Drain: %v", err)
	}

	origin, err := output.NewOrigin(output.OriginOptions{
		Store:    run.segments,
		Timeline: run.events,
		Clock:    timing.NewScriptedClock(sinkEpoch),
		Window:   func(api.ChannelID) time.Duration { return 60 * time.Second },
	})
	if err != nil {
		t.Fatalf("NewOrigin: %v", err)
	}
	now := decimal(run.clock.Now().UnixMilli())
	manifest, err := mpd.MPDFromBytes(fetch(t, origin, "/channels/ch-a/dash/manifest.mpd?nowMS="+now))
	if err != nil {
		t.Fatalf("parsing the MPD: %v", err)
	}

	for _, event := range run.written().timelineEvents(t) {
		if concealed, is := event.(api.SegmentConcealed); is && concealed.Track != "a-main" {
			t.Errorf("video position %d of %s is recorded concealed short by %v; it holds the whole GOP",
				concealed.Position, concealed.Track, concealed.Shortfall)
		}
	}

	d := ladderGrid().SegmentDuration
	for _, track := range []api.TrackID{"v1080", "v720", "v540"} {
		filled := run.states.filled[track]
		stored := run.segments.SegmentNumbers(ladderRef(track))
		var live, intoSlate, outOfSlate int
		for _, seg := range stored {
			if !slices.Contains(filled, seg) {
				live++
				intoSlate += boolCount(slices.Contains(filled, seg+1))
				outOfSlate += boolCount(slices.Contains(filled, seg-1))
			}
		}
		if live < 4 || intoSlate == 0 || outOfSlate == 0 {
			t.Fatalf("track %s stored %v with %v filled: %d live positions, %d live → slate and %d "+
				"slate → live seams, so this measures nothing", track, stored, filled, live, intoSlate, outOfSlate)
		}

		// The boxes: every position decodes and presents over exactly its own
		// cell, which is also what makes every seam meet with no overlap and no
		// gap.
		for _, seg := range stored {
			samples := storedSamples(t, run, track, seg)
			earliest, latest := int64(math.MaxInt64), int64(math.MinInt64)
			for _, sample := range samples {
				presents := int64(sample.DecodeTime) + int64(sample.CompositionTimeOffset)
				earliest, latest = min(earliest, presents), max(latest, presents+int64(sample.Dur))
			}
			last := samples[len(samples)-1]
			decodes := [2]int64{int64(samples[0].DecodeTime), int64(last.DecodeTime) + int64(last.Dur)}
			if want := [2]int64{seg * d, (seg + 1) * d}; decodes != want || [2]int64{earliest, latest} != want {
				t.Errorf("track %s position %d (filled %t) decodes over %v and presents over [%d, %d), "+
					"want both [d·N, d·(N+1)) = %v", track, seg, slices.Contains(filled, seg),
					decodes, earliest, latest, want)
			}

			// The DASH template states that same instant: $Number$ seg starts at
			// (seg − startNumber)·@duration in the Period, and a media time maps
			// there by subtracting @presentationTimeOffset.
			template := representationTemplate(t, manifest, track)
			start := (seg - int64(*template.StartNumber)) * int64(*template.Duration)
			if offset := int64(ptrValue(template.PresentationTimeOffset)); earliest-offset != start {
				t.Errorf("track %s position %d presents from media time %d, which the MPD places %d ticks "+
					"into its Period; the template starts $Number$ %d at %d", track, seg, earliest,
					earliest-offset, seg, start)
			}
		}

		// HLS: every stored position is listed as a whole segment. The feed's
		// own end leaves positions nothing produced before the filler's timeout,
		// and those are gaps, rightly.
		listed := 0
		for _, row := range listedPositions(string(fetch(t, origin,
			"/channels/ch-a/hls/"+string(track)+".m3u8?nowMS="+now))) {
			if !slices.Contains(stored, row.seg) {
				continue
			}
			listed++
			if row.gap || row.extinf != 2.0 {
				t.Errorf("track %s position %d is listed at EXTINF %.3f (gap %t), want 2.000",
					track, row.seg, row.extinf, row.gap)
			}
		}
		if listed < live {
			t.Errorf("track %s: the playlist lists %d of its %d stored positions", track, listed, len(stored))
		}
	}
}

// representationTemplate is the SegmentTemplate the MPD states for one track.
func representationTemplate(t *testing.T, manifest *mpd.MPD, track api.TrackID) *mpd.SegmentTemplateType {
	t.Helper()
	for _, period := range manifest.Periods {
		for _, set := range period.AdaptationSets {
			for _, representation := range set.Representations {
				if representation.Id == string(track) && representation.SegmentTemplate != nil {
					return representation.SegmentTemplate
				}
			}
		}
	}
	t.Fatalf("the MPD states no SegmentTemplate for %s", track)
	return nil
}

func ptrValue(p *uint64) uint64 {
	if p == nil {
		return 0
	}
	return *p
}

func boolCount(b bool) int {
	if b {
		return 1
	}
	return 0
}

// TestAnInheritedTimelineKeepsAReorderedEncodersWholeGOPInItsOwnPosition is #317.
// A CMAF-Ingest encoder on this anchor that gives its IDR a positive composition
// offset — tfdt is the IDR's decode time, d·N, and the IDR presents two frames
// later — presents each GOP over [d·N + 2 frames, d·(N+1) + 2 frames). Placed by
// presentation time, the GOP's last two pictures belong to position N+1 and open
// it on a non-sync sample as a lost head, and no position after the first
// completes.
//
// units-bframes.fixture is that encoder as it stands: libx264 -bf 3 at 25 fps
// with a 50-frame GOP, every IDR decoding on a 2 s boundary (0, 180000 and 360000
// of 90 kHz) and presenting 7200 ticks later. So every position must hold exactly
// the encoder's fragment: its own 50 samples, decoding over [d·N, d·(N+1)) from
// the encoder's own tfdt, with its IDR offset normalised to 0 (the packager's
// normOf; TestAnInheritedReorderedChannelServesWhatItsManifestsSay is why).
func TestAnInheritedTimelineKeepsAReorderedEncodersWholeGOPInItsOwnPosition(t *testing.T) {
	t.Parallel()
	units := readFixtureFile(t, "testdata/units-bframes.fixture")
	const (
		frames = 50
		frame  = timing.VideoTimescale / 25
		d      = frames * frame
	)
	var gops int64
	for _, unit := range units {
		if unit.track == "v720" && unit.randomAccess {
			if unit.dts%inheritedD != 0 || unit.pts-unit.dts != 2*inheritedSourceTicks/25 {
				t.Fatalf("the fixture's IDR at dts %d presents at %d; this test's premise is an IDR "+
					"decoding on the grid with a positive offset of two frames", unit.dts, unit.pts)
			}
			gops++
		}
	}

	run, _ := runInherited(t, units)
	ref := api.TrackRef{Channel: "ch-a", ConfigID: run.ConfigID(), Track: "v720"}
	if numbers := run.segments.SegmentNumbers(ref); int64(len(numbers)) != gops {
		t.Errorf("the video track stored positions %v, want one per GOP of the %d the encoder sent",
			numbers, gops)
	}
	for position := range gops {
		reader, size, err := run.segments.Read(ref, position)
		if err != nil {
			t.Errorf("position %d was never stored: %v", position, err)
			continue
		}
		body := make([]byte, size)
		if _, err := reader.ReadAt(body, 0); err != nil && !errors.Is(err, io.EOF) {
			t.Fatalf("reading position %d: %v", position, err)
		}
		parsed, err := mp4.DecodeFile(bytes.NewReader(body))
		if err != nil || len(parsed.Segments) != 1 {
			t.Fatalf("position %d does not parse as one segment: %v", position, err)
		}
		var samples []mp4.FullSample
		for _, fragment := range parsed.Segments[0].Fragments {
			got, err := fragment.GetFullSamples(nil)
			if err != nil {
				t.Fatalf("position %d: reading its samples: %v", position, err)
			}
			samples = append(samples, got...)
		}
		if len(samples) != frames {
			t.Errorf("position %d holds %d samples, want the encoder's whole GOP of %d",
				position, len(samples), frames)
			continue
		}
		start := position * d
		if int64(samples[0].DecodeTime) != start || samples[0].CompositionTimeOffset != 0 {
			t.Errorf("position %d opens decoding at %d with offset %d, want the encoder's tfdt d·N = %d "+
				"and the IDR offset normalised to 0", position, samples[0].DecodeTime,
				samples[0].CompositionTimeOffset, start)
		}
		last := samples[len(samples)-1]
		if end := int64(last.DecodeTime) + int64(last.Dur); end != start+d {
			t.Errorf("position %d decodes to %d, want d·(N+1) = %d", position, end, start+d)
		}
	}
}
