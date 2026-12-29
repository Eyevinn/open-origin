package timing

import (
	"encoding/binary"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// This file is dev-945 (dev-718): one black-box invariant over every
// path where the stage declines a unit. The stage keeps a track's parameter
// sets right by a convention: a path that declines a unit calls drop, and
// carry hands what drop kept to the next unit of the track placed. dev-562 was a
// path that skipped it, and nothing failed. Here each path the stage can reach
// is driven once with an epoch change on the unit it declines, and for every
// unit emitted the epoch in force at the output (the last ParamSets on its
// track up to and including it) must be the epoch in force for it at the
// input. Each case also asserts its own path was taken, through its counter or
// its dropped-units edge, so a case that stops reaching it fails rather than
// passing on nothing.
//
// Not driven, because nothing is emitted after them: the end of a stream and a
// stop (flush, abandon, unsent), and a fault on MaxHeld. Not reachable: a unit
// of an undeclared or unbuilt track (forward, send, place), and drainTrack's
// backstop refusal, whose comment in pacing.go says why.
//
// drop and carry are right only where no earlier unit of the declined one's
// track is still waiting to be placed. Two paths decline a unit while one is,
// and handed its sets to that earlier unit until this test found them (dev-945):
// forward's refusal before the grid (dev-727) now hands them to the next unit
// after it, as dropHeld does.

// epochCase is one decline path: a feed that reaches it, the unit in that
// feed the path declines, and whether the run took the path.
type epochCase struct {
	name    string
	options func() StageOptions
	feed    func(t *testing.T) []api.MediaUnit

	// declined is the index in feed of the unit the path declines, which
	// is the one given the epoch change.
	declined func(t *testing.T, feed []api.MediaUnit) int

	// path names what took checks, for the failure message.
	path string
	took func(t *testing.T, r epochRun) bool

	// lost releases the stage's queue by the wall clock once the feed is in,
	// as a lost session's is (releaseLost), before the input closes.
	lost bool

	// kept says the path declines nothing and the unit given the change is
	// emitted: lostBefore reads a run from past a loss and leaves the units
	// before it held, unread.
	kept bool
}

// epochRun is one case's run, for its took.
type epochRun struct {
	feed    []api.MediaUnit
	options StageOptions
	report  *recordingReporter
	placed  []GridUnit
	track   api.TrackID

	// carrier is the index in feed of the first unit emitted with the
	// change in force at the input.
	carrier int
}

func onEdge(edge string) func(*testing.T, epochRun) bool {
	return func(_ *testing.T, r epochRun) bool { return r.report.droppedTracks[edge][r.track] > 0 }
}

// counted reports whether the run's track was counted on one of the
// Reporter's per-segment series, at a segment at for which holds.
func counted(series func(*recordingReporter) []struct {
	track api.TrackID
	seg   int64
}, at func(seg int64) bool,
) func(*testing.T, epochRun) bool {
	return func(_ *testing.T, r epochRun) bool {
		return slices.ContainsFunc(series(r.report), func(c struct {
			track api.TrackID
			seg   int64
		}) bool {
			return c.track == r.track && at(c.seg)
		})
	}
}

func implausible(r *recordingReporter) []struct {
	track api.TrackID
	seg   int64
} {
	return r.implausible
}

func anySegment(int64) bool { return true }

var countedImplausible = counted(implausible, anySegment)

// epochTag marks a unit with its index in the feed, in a field the stage never
// reads, so that what came out can be matched to what went in whatever its
// timestamps.
func epochTag(i int) []byte { return binary.BigEndian.AppendUint64(nil, uint64(i)) }

func epochIndex(t *testing.T, unit api.MediaUnit) int {
	t.Helper()
	if len(unit.Payload) != 8 {
		t.Fatalf("an emitted unit on %s at DTS %d carries no tag", unit.TrackID, unit.DTS)
	}
	return int(binary.BigEndian.Uint64(unit.Payload))
}

// runEpochStage runs the stage over units. With lost it is on a scripted
// clock that, once every unit is in, moves on by three seconds a cadence at a
// time with nothing arriving, before the input closes.
func runEpochStage(t *testing.T, units []api.MediaUnit, options StageOptions, lost bool) []GridUnit {
	t.Helper()
	if !lost {
		return runStage(t, units, options)
	}
	var last time.Time
	for _, u := range units {
		if u.ArrivalTS.After(last) {
			last = u.ArrivalTS
		}
	}
	clock := NewScriptedClock(last)
	options.Clock = clock
	in := make(chan api.MediaUnit)
	out, err := Stage(t.Context(), in, options)
	if err != nil {
		t.Fatalf("Stage: %v", err)
	}
	var placed []GridUnit
	done := make(chan struct{})
	go func() {
		defer close(done)
		for unit := range out {
			placed = append(placed, unit)
		}
	}()
	for _, unit := range units {
		in <- unit
	}
	// Read the loss timeout from a stage that reports nothing: newStage writes
	// the noise gauge, and the running stage writes it to the same reporter.
	options.Report = nil
	shape, err := newStage(options)
	if err != nil {
		t.Fatalf("newStage: %v", err)
	}
	for end := last.Add(3 * time.Second); clock.Now().Before(end); {
		clock.Advance(shape.lostAfter())
		if !clock.SettleTicks(5 * time.Second) {
			t.Fatal("the stage did not take its tick")
		}
	}
	close(in)
	<-done
	return placed
}

func (c epochCase) run(t *testing.T) {
	feed := slices.Clone(c.feed(t))
	at := c.declined(t, feed)
	if at < 0 || at >= len(feed) {
		t.Fatalf("the fixture has no unit for the path to decline (index %d)", at)
	}
	track := feed[at].TrackID

	// Every track opens on an epoch of its own, so the change under test
	// replaces one: a lost change then reads as the old epoch, not as none.
	epochs := 0
	epoch := func() *api.ParamSets {
		epochs++
		return &api.ParamSets{Codec: api.CodecAVC, Records: [][]byte{{0x67, byte(epochs)}, {0x68, 0xee}}}
	}
	opened := map[api.TrackID]bool{}
	for i := range feed {
		if !opened[feed[i].TrackID] {
			opened[feed[i].TrackID] = true
			feed[i].ParamSets = epoch()
		}
		feed[i].Payload = epochTag(i)
	}
	changed := epoch()
	feed[at].ParamSets = changed

	report := &recordingReporter{}
	options := c.options()
	options.Report = report
	placed := runEpochStage(t, feed, options, c.lost)

	// The epoch in force for each unit at the input.
	in := make([]*api.ParamSets, len(feed))
	last := map[api.TrackID]*api.ParamSets{}
	for i, unit := range feed {
		if unit.ParamSets != nil {
			last[unit.TrackID] = unit.ParamSets
		}
		in[i] = last[unit.TrackID]
	}

	out := map[api.TrackID]*api.ParamSets{}
	wrong := map[api.TrackID]int{}
	carrier, emitted := -1, false
	for _, p := range placed {
		i := epochIndex(t, p.Unit)
		emitted = emitted || i == at
		if i == at && !c.kept {
			t.Errorf("the unit given the epoch change (%s DTS %d) was emitted, so %s did not decline it",
				track, feed[at].DTS, c.path)
		}
		id := p.Unit.TrackID
		if p.Unit.ParamSets != nil {
			out[id] = p.Unit.ParamSets
		}
		if carrier < 0 && in[i] == changed {
			carrier = i
		}
		if out[id] != in[i] {
			if wrong[id]++; wrong[id] == 1 {
				t.Errorf("%s DTS %d (input %d) went out under %s, want %s: an epoch was lost or moved",
					id, p.Unit.DTS, i, describeEpoch(out[id]), describeEpoch(in[i]))
			}
		}
	}
	for id, n := range wrong {
		if n > 1 {
			t.Errorf("%s: %d units went out under the wrong epoch in all", id, n)
		}
	}
	if c.kept && !emitted {
		t.Errorf("the unit given the epoch change (%s DTS %d) was not emitted, and %s declines nothing",
			track, feed[at].DTS, c.path)
	}
	if carrier < 0 {
		t.Errorf("no unit emitted on %s had the change in force, so this case asserts nothing", track)
	}
	run := epochRun{feed: feed, options: c.options(), report: report, placed: placed, track: track, carrier: carrier}
	if !c.took(t, run) {
		t.Errorf("the run did not take its path (%s), so this case asserts nothing about it", c.path)
	}
}

func describeEpoch(sets *api.ParamSets) string {
	if sets == nil {
		return "no epoch"
	}
	return fmt.Sprintf("epoch %d", sets.Records[0][1])
}

// unitAt is the index of the first unit of track at DTS dts.
func unitAt(feed []api.MediaUnit, track api.TrackID, dts int64) int {
	return slices.IndexFunc(feed, func(u api.MediaUnit) bool { return u.TrackID == track && u.DTS == dts })
}

// inband is options under in-band carriage, where an epoch on a held unit
// does not by itself decide its run (classify's Reconfigured) and so leaves
// the path the case drives as it is.
func inband(options func() StageOptions) func() StageOptions {
	return func() StageOptions {
		o := options()
		o.Classification.InbandParamSets = true
		return o
	}
}

// avFeed is plainVideo's 300 frames with AAC alongside, in arrival order.
func avFeed() []api.MediaUnit {
	units := plainVideo(0, 300)
	for frame := range 300 * videoStep / audioStep {
		units = append(units, audioUnit(frame))
	}
	sortByArrival(units)
	return units
}

// lastAudioBefore is the index of the last audio unit before video frame n.
func lastAudioBefore(feed []api.MediaUnit, n int) int {
	before := unitAt(feed, "v720", int64(n)*videoStep)
	for i := before - 1; i >= 0; i-- {
		if feed[i].TrackID == "a-main" {
			return i
		}
	}
	return -1
}

func plainVideo(from, to int) []api.MediaUnit {
	var units []api.MediaUnit
	for frame := from; frame < to; frame++ {
		units = append(units, videoUnit(frame, frame%ladderGOP == 0))
	}
	return units
}

// TestEveryDeclinedUnitHandsItsParameterSetsOn is the invariant, one subtest
// per decline path.
func TestEveryDeclinedUnitHandsItsParameterSetsOn(t *testing.T) {
	t.Parallel()
	for _, c := range epochCases() {
		t.Run(c.name, c.run)
	}
}

func epochCases() []epochCase {
	return []epochCase{
		{
			name:    "replay/video-before-the-anchoring-IDR",
			options: videoOnly,
			feed:    func(*testing.T) []api.MediaUnit { return plainVideo(40, 300) },
			declined: func(_ *testing.T, feed []api.MediaUnit) int {
				return unitAt(feed, "v720", 45*videoStep)
			},
			path: "edge " + StageEdge,
			took: onEdge(StageEdge),
		},
		{
			name:    "forward/held-timestamps-a-segment-apart",
			options: videoOnly,
			feed: func(*testing.T) []api.MediaUnit {
				units := plainVideo(0, 300)
				units[1].PTS += 3 * MPEG2TSTimescale
				return units
			},
			declined: func(*testing.T, []api.MediaUnit) int { return 1 },
			path:     "implausible at segment 0, before the grid",
			took:     counted(implausible, func(seg int64) bool { return seg == 0 }),
		},
		{
			// The audio unit refused is the last its track holds before the
			// video builds the grid, so no later one is held to take its sets.
			name:    "forward/held-timestamps-a-segment-apart/the-last-held",
			options: twoTracks,
			feed: func(*testing.T) []api.MediaUnit {
				units := avFeed()
				units[lastAudioBefore(units, 2)].PTS += 3 * MPEG2TSTimescale
				return units
			},
			declined: func(_ *testing.T, feed []api.MediaUnit) int { return lastAudioBefore(feed, 2) },
			path:     "implausible at segment 0, before the grid",
			took:     counted(implausible, func(seg int64) bool { return seg == 0 }),
		},
		{
			name:    "send/timestamps-a-segment-apart",
			options: videoOnly,
			feed: func(*testing.T) []api.MediaUnit {
				units := plainVideo(0, 300)
				units[140].PTS += 3 * MPEG2TSTimescale
				return units
			},
			declined: func(*testing.T, []api.MediaUnit) int { return 140 },
			path:     "implausible",
			took:     counted(implausible, func(seg int64) bool { return seg != 0 }),
		},
		{
			name: "releaseScreened/a-lone-outlier",
			options: func() StageOptions {
				o := videoOnly()
				o.Classification = issue233Policy()
				return o
			},
			feed: func(*testing.T) []api.MediaUnit {
				units := plainVideo(0, 300)
				units[140].PTS += 1 << 17
				units[140].DTS = units[140].PTS
				return units
			},
			declined: func(*testing.T, []api.MediaUnit) int { return 140 },
			path:     "implausible",
			took:     countedImplausible,
		},
		{
			name:    "place/plausibility-clamp",
			options: videoOnly,
			feed: func(*testing.T) []api.MediaUnit {
				units := plainVideo(0, 300)
				for i := 140; i < 143; i++ {
					units[i].PTS += 6*3600*MPEG2TSTimescale + 36*60*MPEG2TSTimescale
					units[i].DTS = units[i].PTS
				}
				return units
			},
			declined: func(*testing.T, []api.MediaUnit) int { return 140 },
			path:     "implausible, three units",
			took: func(t *testing.T, r epochRun) bool {
				return countedImplausible(t, r) && len(r.report.implausible) == 3
			},
		},
		{
			name:    "place/below-the-Interval",
			options: twoTracks,
			feed: func(*testing.T) []api.MediaUnit {
				var units []api.MediaUnit
				for _, u := range plainVideo(0, 300) {
					u.PTS += 25 * videoStep
					u.DTS = u.PTS
					u.ArrivalTS = u.ArrivalTS.Add(time.Second)
					units = append(units, u)
				}
				for frame := range 325 * videoStep / audioStep {
					units = append(units, audioUnit(frame))
				}
				sortByArrival(units)
				return units
			},
			declined: func(_ *testing.T, feed []api.MediaUnit) int { return unitAt(feed, "a-main", 5*audioStep) },
			path:     "edge " + StageEdge,
			took:     onEdge(StageEdge),
		},
		{
			name:    "place/stranded",
			options: inband(ladderTracks),
			feed:    func(*testing.T) []api.MediaUnit { return strandingLadder(100, 200, 12, 6) },
			declined: func(_ *testing.T, feed []api.MediaUnit) int {
				late := stageEpoch.Add(time.Duration(112*videoStep) * time.Second / time.Duration(MPEG2TSTimescale))
				return slices.IndexFunc(feed, func(u api.MediaUnit) bool {
					return u.TrackID == legAud && u.DTS == 100*videoStep && u.ArrivalTS.Equal(late)
				})
			},
			path: "edge " + ReanchorEdge,
			took: onEdge(ReanchorEdge),
		},
		{
			name: "hold/refuse",
			options: func() StageOptions {
				o := ladderTracks()
				o.MaxSuspect = 16
				return o
			},
			feed: refusedLegFeed,
			declined: func(_ *testing.T, feed []api.MediaUnit) int {
				return slices.IndexFunc(feed, func(u api.MediaUnit) bool {
					return u.TrackID == legLo && u.PTS == 0 && u.ArrivalTS.After(stageEpoch)
				})
			},
			path: "units unanchorable",
			took: counted(func(r *recordingReporter) []struct {
				track api.TrackID
				seg   int64
			} {
				return r.unanchorable
			}, anySegment),
		},
		{
			name: "breakAnchor/the-pacers-queue",
			options: func() StageOptions {
				o := videoOnly()
				o.Classification = ladderPolicy()
				o.PaceToArrival = true
				return o
			},
			feed:     func(*testing.T) []api.MediaUnit { return burstRestartFeed(550, 400, 4) },
			declined: func(*testing.T, []api.MediaUnit) int { return 399 },
			path:     "edge " + ReanchorEdge,
			took:     onEdge(ReanchorEdge),
		},
		{
			name: "breakAnchor/the-run-before-its-IDR",
			options: func() StageOptions {
				o := videoOnly()
				o.Classification = ladderPolicy()
				return o
			},
			feed: func(*testing.T) []api.MediaUnit {
				units := burstRestartFeed(550, 400, 1)
				units[400].RandomAccess = false
				units[403].RandomAccess = true
				return units
			},
			declined: func(*testing.T, []api.MediaUnit) int { return 400 },
			path:     "edge " + ReanchorEdge,
			took:     onEdge(ReanchorEdge),
		},
		{
			name: "emit/over-the-lead",
			options: func() StageOptions {
				o := videoOnly()
				o.PaceToArrival = true
				o.MaxLead = time.Second
				return o
			},
			feed:     func(*testing.T) []api.MediaUnit { return burstThenOnTime(300, 100, 4) },
			declined: func(*testing.T, []api.MediaUnit) int { return 70 },
			path:     "implausible",
			took:     countedImplausible,
		},
		{
			name: "emit/the-pacer-full",
			options: func() StageOptions {
				o := videoOnly()
				o.PaceToArrival = true
				o.MaxPaced = 3
				return o
			},
			feed: func(*testing.T) []api.MediaUnit { return burstThenOnTime(300, 100, 2) },
			declined: func(t *testing.T, feed []api.MediaUnit) int {
				o := videoOnly()
				o.PaceToArrival = true
				o.MaxPaced = 3
				return firstDeclined(t, feed, o, 40)
			},
			path: "implausible",
			took: countedImplausible,
		},
		{
			name:    "screenHeld/dropHeld/an-outlier-in-a-restarts-debounce",
			options: inband(restartOptions),
			feed: func(*testing.T) []api.MediaUnit {
				units := restartFeed(false)
				at := restartUnit(units, "a-main", 3)
				units[at].PTS += 1 << 17
				units[at].DTS = units[at].PTS
				return units
			},
			declined: func(_ *testing.T, feed []api.MediaUnit) int { return restartUnit(feed, "a-main", 3) },
			path:     "implausible",
			took:     countedImplausible,
		},
		{
			name:    "lostBefore/a-unit-lost-in-a-restarts-debounce",
			options: inband(restartOptions),
			feed: func(*testing.T) []api.MediaUnit {
				units := restartFeed(true)
				lost := restartUnit(units, "v720", 3)
				return slices.Delete(units, lost, lost+1)
			},
			declined: func(_ *testing.T, feed []api.MediaUnit) int { return restartUnit(feed, "v720", 1) },
			kept:     true,
			path:     "the Interval opening on the restart's own IDR",
			took: func(_ *testing.T, r epochRun) bool {
				seam := stageEpoch.Add(30 * time.Second)
				b := boundaryUnits(r.placed)
				return len(b) > 0 && b[0].Unit.TrackID == r.track && b[0].Unit.DTS == 0 && !b[0].Unit.ArrivalTS.Before(seam)
			},
		},
		{
			name: "releaseLost/a-lost-sessions-queue",
			options: func() StageOptions {
				o := videoOnly()
				o.Classification = ladderPolicy()
				o.PaceToArrival = true
				return o
			},
			feed: func(*testing.T) []api.MediaUnit {
				const replay = 50 // the eRTMP door's analysis replay, stamped at bind
				units := plainVideo(0, 150)
				for i := range units {
					units[i].ArrivalTS = stageEpoch.Add(time.Duration(max(i-replay, 0)) * 40 * time.Millisecond)
				}
				units[140].PTS += 3 * MPEG2TSTimescale
				return units
			},
			declined: func(*testing.T, []api.MediaUnit) int { return 140 },
			lost:     true,
			path:     "implausible, and the unit carrying the change out only on the wall clock",
			took: func(t *testing.T, r epochRun) bool {
				if !countedImplausible(t, r) {
					return false
				}
				for _, p := range runEpochStage(t, r.feed, r.options, false) {
					if epochIndex(t, p.Unit) == r.carrier {
						return false
					}
				}
				return true
			},
		},
	}
}

func restartOptions() StageOptions {
	o := twoTracks()
	o.PaceToArrival = true
	o.Classification = issue233Policy()
	return o
}

// restartFeed is dev-822's and dev-914's restart: 20 s, a 10 s outage, and 20 s on
// timestamps begun again at zero, with the video or without it.
func restartFeed(video bool) []api.MediaUnit {
	return restartFixture{before: 20 * time.Second, gap: 10 * time.Second, after: 20 * time.Second,
		videoReturns: video}.units()
}

// restartUnit is the index of the nth unit of track after restartFeed's outage.
func restartUnit(feed []api.MediaUnit, track api.TrackID, nth int) int {
	seam := stageEpoch.Add(30 * time.Second)
	k := -1
	return slices.IndexFunc(feed, func(u api.MediaUnit) bool {
		if u.TrackID == track && !u.ArrivalTS.Before(seam) {
			k++
		}
		return k == nth
	})
}

// refusedLegFeed is TestARefusedRunHandsItsParameterSetsToTheLegsNextUnit's
// feed (dev-562): a ladder whose low leg's encoder restarts alone at frame
// restartAt, refused while its siblings agree, and the siblings' encoder
// restarting onto the leg's clock at frame siblingsGone, as the audio's feed
// ends. The reference's re-anchors then place the leg's new timeline from its
// first keyframe that opens its position (band, dev-1450). With its siblings
// simply gone, nothing moves the map and the leg stays refused: only the
// reference moves it (dev-1262).
func refusedLegFeed(*testing.T) []api.MediaUnit {
	gone := stageEpoch.Add(time.Duration(int64(refusedLegSiblingsGone)*videoStep) * time.Second /
		time.Duration(MPEG2TSTimescale))
	var units []api.MediaUnit
	for _, unit := range restartLadder(refusedLegRestartAt, 400, legLo) {
		if unit.TrackID == legAud && !unit.ArrivalTS.Before(gone) {
			continue
		}
		if unit.TrackID != legLo && !unit.ArrivalTS.Before(gone) {
			unit.PTS -= refusedLegRestartAt * videoStep
			unit.DTS = unit.PTS
			unit.RandomAccess = unit.RandomAccess || unit.ArrivalTS.Equal(gone)
		}
		units = append(units, unit)
	}
	// The leg's own mux delivers each picture a moment after its siblings'
	// do. An out-of-band epoch is Reconfigured on its first held unit
	// (classify), and the order no longer decides whether it may move the map
	// (canBreakAnchor, dev-1262).
	slices.SortStableFunc(units, func(a, b api.MediaUnit) int {
		if c := a.ArrivalTS.Compare(b.ArrivalTS); c != 0 {
			return c
		}
		return boolOrder(a.TrackID == legLo) - boolOrder(b.TrackID == legLo)
	})
	return units
}

// refusedLegFeed's frames: where its low leg's encoder restarts, and where its
// siblings' restarts onto the leg's clock.
const refusedLegRestartAt, refusedLegSiblingsGone = 100, 160

// burstThenOnTime is one video track whose first burst frames arrive factor
// times faster than they play and the rest at their own instant, so a paced
// stage's queue runs ahead and then drains.
func burstThenOnTime(frames, burst int, factor int64) []api.MediaUnit {
	units := plainVideo(0, frames)
	for i := range units[:burst] {
		units[i].ArrivalTS = stageEpoch.Add(time.Duration(units[i].PTS) * time.Second /
			time.Duration(MPEG2TSTimescale*factor))
	}
	return units
}

// firstDeclined is the index of the first unit from on that the stage, run
// over feed as it is, does not emit.
func firstDeclined(t *testing.T, feed []api.MediaUnit, options StageOptions, from int) int {
	t.Helper()
	tagged := slices.Clone(feed)
	for i := range tagged {
		tagged[i].Payload = epochTag(i)
	}
	emitted := map[int]bool{}
	for _, p := range runStage(t, tagged, options) {
		emitted[epochIndex(t, p.Unit)] = true
	}
	for i := from; i < len(feed); i++ {
		if !emitted[i] {
			return i
		}
	}
	return -1
}
