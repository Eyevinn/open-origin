package channel

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/monitor"
	"github.com/Eyevinn/open-origin/internal/output"
	"github.com/Eyevinn/open-origin/internal/store"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// The coalescing tests. reconfigure_test.go drives a single-video-track channel
// through one paramset change and pins that a lone leg's own epoch mints its own
// Configuration; everything here drives ladderTracks' three video legs through
// the same kind of change and pins the fact a single leg cannot demonstrate: that
// a resolution change touching every leg of a pre-encoded ABR ladder mints
// exactly one Configuration for the whole ladder, not one per leg.
//
// This is not a hypothetical shape. TestAResolutionChangeKeepsBothProtocolsContinuous
// (internal/live/reconfiguration_live_test.go) found it on a real three-leg
// ladder: one resolution change fanned into six ConfigurationOpened rows,
// configID 2 through 7, each closed within a couple of milliseconds of opening
// with reason "reconfigured" — and internal/dash/period.go correctly drops a
// Configuration that ends up owning no positions, which is how a *previously
// rendered* DASH Period disappeared from a live dynamic MPD.

// coalesceVideoLegs are the three video tracks ladderTracks declares, in the
// order a pre-encoded ladder's legs are named.
var coalesceVideoLegs = []api.TrackID{"v1080", "v720", "v540"}

// legIndex is a video leg's position in coalesceVideoLegs, used to stagger the
// arrival of each leg's own restated parameter sets — the property that turned
// one resolution change into six Configurations before this file existed:
// three independently muxed legs never restate their epoch in the very same
// call.
func legIndex(track api.TrackID) int64 {
	for i, leg := range coalesceVideoLegs {
		if leg == track {
			return int64(i)
		}
	}
	return 0
}

// ladderOption varies ladderReconfigureUnits for one call.
type ladderOption int

// restartEveryLeg: see ladderReconfigureUnits.
const restartEveryLeg ladderOption = iota + 1

// ladderReconfigureUnits builds a stream on ladderTracks' four declared tracks —
// three video legs and one audio track — running video frames per leg
// (reconfGOP-aligned) and a matching span of audio frames.
//
// At each frame named in changeAt, every leg named for it restarts: its PTS
// returns to zero (both video and audio's, together — one mux, one restart,
// restartUnits' own pattern) while its arrival stamp carries on, and it
// restates its parameter sets under a new epoch, byte-different from whatever
// it carried before. This is deliberately not a bare inline paramset
// restatement — ADR-0008's own note that "a format change is usually
// interruption-wrapped" — because that is what let the live channel's evidence
// buffer (internal/timing's per-track suspicion) treat it as the discontinuity
// it is, corroborate it, and re-anchor, exactly as a real ffmpeg restart does.
// Without restartEveryLeg, a leg not named for a given frame keeps counting
// from wherever its own last restart left it: independent legs, one of which
// restarts alone.
//
// Each named leg's restart arrives on its own unit, staggered by one source
// tick per leg (legIndex), so that legs named together for the same frame are
// still never seen by the sink in the same call — the one thing a
// synchronized ffmpeg -map fan-out and a live restart both do to three
// independent legs.
//
// restartEveryLeg makes every video leg restart its PTS at each changeAt frame,
// as one mux does, while only the legs named for the frame restate their
// parameter sets.
func ladderReconfigureUnits(video int, changeAt map[int][]api.TrackID, opts ...ladderOption) []fixtureUnit {
	var units []fixtureUnit

	// changeFrames is changeAt's keys, sorted, so successive changes alternate
	// SPS bytes — reconf1080SPS, then back to reconf720SPS, and so on — which is
	// what makes each one a genuine epoch change from whatever the previous one
	// left the leg describing rather than a restatement of the same bytes.
	changeFrames := make([]int, 0, len(changeAt))
	for frame := range changeAt {
		changeFrames = append(changeFrames, frame)
	}
	sort.Ints(changeFrames)
	targetSPS := map[int][]byte{}
	for i, frame := range changeFrames {
		if i%2 == 0 {
			targetSPS[frame] = reconf1080SPS
		} else {
			targetSPS[frame] = reconf720SPS
		}
	}

	for _, leg := range coalesceVideoLegs {
		restarts := restartFramesFor(leg, changeAt, slices.Contains(opts, restartEveryLeg))
		for frame := 0; frame < video; frame++ {
			since := lastRestartAtOrBefore(frame, restarts)
			pts := int64(frame-since) * reconfVideoStep
			unit := fixtureUnit{
				track:         leg,
				pts:           pts,
				dts:           pts,
				arrivalOffset: time.Duration(frame) * reconfVideoStep * time.Second / 90000,
				randomAccess:  (frame-since)%reconfGOP == 0,
				payload:       []byte{0x00, 0x00, 0x00, 0x01, byte(frame)},
			}
			if frame == 0 {
				unit.paramSets = &api.ParamSets{Codec: api.CodecAVC, Records: [][]byte{reconf720SPS, reconfPPS}}
			}
			if legs, changes := changeAt[frame]; changes && contains(legs, leg) {
				unit.arrivalOffset += time.Duration(legIndex(leg)) * time.Second / 90000
				unit.paramSets = &api.ParamSets{Codec: api.CodecAVC, Records: [][]byte{targetSPS[frame], reconfPPS}}
			}
			units = append(units, unit)
		}
	}

	// Audio restarts with whichever legs restart, mirroring restartUnits' own
	// choice: the audio track is never itself named in changeAt (it carries no
	// paramset change here), but its PTS still returns to zero at the same
	// elapsed instant a video restart does, because that is what one mux
	// actually puts on the wire.
	videoTicks := int64(video) * reconfVideoStep
	audioRestarts := audioRestartTicks(changeAt)
	for frame := 0; int64(frame)*reconfAudioStep < videoTicks; frame++ {
		elapsed := int64(frame) * reconfAudioStep
		since := int64(0)
		for _, at := range audioRestarts {
			if at <= elapsed {
				since = at
			}
		}
		unit := fixtureUnit{
			track:         "a-main",
			pts:           elapsed - since,
			dts:           elapsed - since,
			arrivalOffset: time.Duration(elapsed) * time.Second / 90000,
			randomAccess:  true,
			payload:       []byte{0x21, byte(frame)},
		}
		if frame == 0 {
			unit.paramSets = &api.ParamSets{Codec: api.CodecAAC, Records: [][]byte{reconfASC}}
		}
		units = append(units, unit)
	}

	sort.SliceStable(units, func(i, j int) bool { return units[i].arrivalOffset < units[j].arrivalOffset })
	return units
}

// restartFramesFor is the sorted subset of changeAt's keys that name leg (every
// key that names any leg, when every), which is when that leg's own PTS returns
// to zero. Otherwise a leg absent from every entry never restarts and counts
// continuously for the whole fixture, as an independent leg does.
func restartFramesFor(leg api.TrackID, changeAt map[int][]api.TrackID, every bool) []int {
	var restarts []int
	for frame, legs := range changeAt {
		if contains(legs, leg) || (every && len(legs) > 0) {
			restarts = append(restarts, frame)
		}
	}
	sort.Ints(restarts)
	return restarts
}

// lastRestartAtOrBefore is the latest of restarts at or before frame, or 0 —
// the frame this leg's own PTS is currently counting from.
func lastRestartAtOrBefore(frame int, restarts []int) int {
	since := 0
	for _, at := range restarts {
		if at <= frame {
			since = at
		}
	}
	return since
}

// audioRestartTicks is every changeAt frame that names at least one leg,
// converted to the elapsed source-clock instant it falls at — the instants
// audio's own PTS returns to zero alongside whichever video legs are
// restarting.
func audioRestartTicks(changeAt map[int][]api.TrackID) []int64 {
	var ticks []int64
	for frame, legs := range changeAt {
		if len(legs) > 0 {
			ticks = append(ticks, int64(frame)*reconfVideoStep)
		}
	}
	sort.Slice(ticks, func(i, j int) bool { return ticks[i] < ticks[j] })
	return ticks
}

func contains(legs []api.TrackID, track api.TrackID) bool {
	for _, leg := range legs {
		if leg == track {
			return true
		}
	}
	return false
}

// configurationOpenedRows is every ConfigurationOpened row on the run's
// timeline, oldest first — the fact this whole file is about: one row per
// Configuration the channel actually minted, not one per leg that reconfigured
// it.
func configurationOpenedRows(t *testing.T, run trunkRun) []api.ConfigurationOpened {
	t.Helper()

	var opened []api.ConfigurationOpened
	for _, event := range run.timelineEvents(t) {
		if row, ok := event.(api.ConfigurationOpened); ok {
			opened = append(opened, row)
		}
	}
	return opened
}

func initFor(opened api.ConfigurationOpened, track api.TrackID) (api.InitRef, bool) {
	for _, ref := range opened.Inits {
		if ref.Track == track {
			return ref, true
		}
	}
	return api.InitRef{}, false
}

// TestALadderWideResolutionChangeMintsExactlyOneConfiguration is the coalescing
// fix's headline: three legs that all restate their parameter sets for the same
// change — staggered, never in the same call — settle into one new
// Configuration rather than the six the live channel produced.
func TestALadderWideResolutionChangeMintsExactlyOneConfiguration(t *testing.T) {
	t.Parallel()
	units := ladderReconfigureUnits(200, map[int][]api.TrackID{2 * reconfGOP: coalesceVideoLegs})
	run := runLadder(t, units, ladderTracks())

	if got := run.ConfigID(); got != 2 {
		t.Fatalf("the sink ended writing under Configuration %d, want 2", got)
	}

	opened := configurationOpenedRows(t, run)
	if len(opened) != 2 {
		t.Fatalf("the log holds %d ConfigurationOpened rows, want 2 — one for the ladder's start "+
			"and exactly one for the resolution change that touched every leg", len(opened))
	}
	if opened[0].ConfigID != 1 || opened[1].ConfigID != 2 {
		t.Errorf("the two Configurations are %d and %d, want 1 then 2", opened[0].ConfigID, opened[1].ConfigID)
	}

	for _, leg := range coalesceVideoLegs {
		ref, found := initFor(opened[1], leg)
		if !found {
			t.Errorf("Configuration 2 announces no init for %s", leg)
			continue
		}
		if len(ref.ParamSets.Records) == 0 || string(ref.ParamSets.Records[0]) != string(reconf1080SPS) {
			t.Errorf("Configuration 2's %s init does not carry the changed SPS", leg)
		}
	}
	if ref, found := initFor(opened[1], "a-main"); !found ||
		len(ref.ParamSets.Records) == 0 || string(ref.ParamSets.Records[0]) != string(reconfASC) {
		t.Errorf("Configuration 2's a-main init does not carry the unchanged ASC")
	}

	for _, leg := range coalesceVideoLegs {
		before := storedSegmentsUnderConfig(t, run.segments, 1, leg)
		after := storedSegmentsUnderConfig(t, run.segments, 2, leg)
		if len(before) == 0 {
			t.Errorf("Configuration 1 completed no %s segments before the reconfiguration", leg)
		}
		if len(after) == 0 {
			t.Errorf("Configuration 2 completed no %s segments after the reconfiguration", leg)
		}
	}
}

// TestASingleLadderLegChangingAloneStillReconfigures is the coalescing fix's
// other half: nothing here waits forever. Only v1080 restates its parameter
// sets; v720 and v540 never do. The wait is bounded by grid position (see
// pendingReconfigure.opened), so the reconfiguration still lands — merging
// v1080's new epoch with v720 and v540's carried-forward, unchanged ones —
// rather than wedging the channel behind two legs that were never going to
// speak. As in the all-leg case every leg's PTS restarts, as one mux restarts
// them; the only difference is that just v1080 restates its parameter sets.
func TestASingleLadderLegChangingAloneStillReconfigures(t *testing.T) {
	t.Parallel()
	units := ladderReconfigureUnits(200, map[int][]api.TrackID{2 * reconfGOP: {"v1080"}}, restartEveryLeg)
	run := runLadder(t, units, ladderTracks())

	if got := run.ConfigID(); got != 2 {
		t.Fatalf("the sink ended writing under Configuration %d, want 2", got)
	}

	opened := configurationOpenedRows(t, run)
	if len(opened) != 2 {
		t.Fatalf("the log holds %d ConfigurationOpened rows, want 2", len(opened))
	}

	if ref, found := initFor(opened[1], "v1080"); !found ||
		len(ref.ParamSets.Records) == 0 || string(ref.ParamSets.Records[0]) != string(reconf1080SPS) {
		t.Errorf("Configuration 2's v1080 init does not carry the changed SPS")
	}
	for _, leg := range []api.TrackID{"v720", "v540"} {
		ref, found := initFor(opened[1], leg)
		if !found || len(ref.ParamSets.Records) == 0 || string(ref.ParamSets.Records[0]) != string(reconf720SPS) {
			t.Errorf("Configuration 2's %s init does not carry the unchanged SPS — "+
				"a leg that never restated its epoch must still be describable", leg)
		}
	}

	// v1080 ends where the input ends, so its Configuration-2 segments are the
	// input's own span. Every leg restarted, so v720 and v540 must hold exactly
	// those positions: no segment past the span, as when their units were released
	// only at end-of-input flush onto the reference's new map. This checks where
	// the segments sit, not when they were produced.
	want := storedSegmentsUnderConfig(t, run.segments, 2, "v1080")
	if len(want) == 0 {
		t.Fatal("Configuration 2 completed no v1080 segments after the reconfiguration")
	}
	for _, leg := range []api.TrackID{"v720", "v540"} {
		if got := storedSegmentsUnderConfig(t, run.segments, 2, leg); !slices.Equal(got, want) {
			t.Errorf("Configuration 2's %s segments are %v, want v1080's %v (the input's span)", leg, got, want)
		}
	}
}

// TestALadderReferenceRestartingAloneLeavesItsSiblingsOffConfigurationTwo pins
// the shape the test above no longer reaches (#2042): ReferenceVideo (v1080)
// restarts its PTS and moves its SPS while v720 and v540 keep counting, which one
// mux never does and separate encoders per leg can. Under ADR-0012's #1262 note
// only the reference moves the channel's map, so the siblings now sit two
// positions ahead of it and their corroborated run cannot move it: missing data,
// not media placed under Configuration 2. The lead decided on 2026-11-15 (#2042,
// shown to the user at close) that this is intended, so the test asserts the shape
// and the operator's signal for it: A26's counter moves for each sibling and for
// no other track, and the log names each once, with the reference.
//
// The refusal comes from the evidence buffer: the siblings' run is refused once
// it has been held to its bound (defaultMaxSuspect, 256 units, about 10 s at 25
// fps), and this run is 300 units past the restart. A feed that ends before that
// is refused at end of input the same way, counted and named (#2090):
// TestALadderReferenceRestartingAloneUnderTheBoundIsRefusedWhenTheInputEnds.
func TestALadderReferenceRestartingAloneLeavesItsSiblingsOffConfigurationTwo(t *testing.T) {
	t.Parallel()
	run, report, logged := referenceRestartingAlone(t, 400)

	if got := run.ConfigID(); got != 2 {
		t.Fatalf("the sink ended writing under Configuration %d, want 2: the reference's own epoch opens it", got)
	}
	if got := storedSegmentsUnderConfig(t, run.segments, 2, "v1080"); len(got) == 0 {
		t.Fatal("Configuration 2 completed no v1080 segments, so the reference did not move the map")
	}

	for _, leg := range []api.TrackID{"v720", "v540"} {
		if got := storedSegmentsUnderConfig(t, run.segments, 2, leg); len(got) != 0 {
			t.Errorf("Configuration 2 holds %s segments %v, want none: a sibling the reference's restart "+
				"leaves off the map is missing data (ADR-0012, #1262)", leg, got)
		}
		if report.refused[leg] == 0 {
			t.Errorf("A26 refused none of %s's units: the drop is not visible on open_origin_units_unanchorable_total", leg)
		}
		if got := strings.Count(logged, "track="+string(leg)+" reference=v1080"); got != 1 {
			t.Errorf("the log names %s left out of the band %d times, want once:\n%s", leg, got, logged)
		}
	}
	for _, leg := range []api.TrackID{"v1080", "a-main"} {
		if report.refused[leg] != 0 {
			t.Errorf("A26 refused %d of %s's units, want none: it restarted with the reference", report.refused[leg], leg)
		}
	}
}

// TestALadderReferenceRestartingAloneUnderTheBoundIsRefusedWhenTheInputEnds is
// #2090 in the shape it was reported in: the test above with the input ending 75
// units after the reference's restart, short of the evidence buffer's bound. The
// siblings' run was judged refused, and the input's end refuses it as the bound
// would have; before #2090 it was concealed onto Configuration 2, uncounted and
// unnamed. Every check is an Errorf, so a regression shows all three.
func TestALadderReferenceRestartingAloneUnderTheBoundIsRefusedWhenTheInputEnds(t *testing.T) {
	t.Parallel()
	const frames, restartAt = 175, 2 * reconfGOP
	run, report, logged := referenceRestartingAlone(t, frames)

	for _, leg := range []api.TrackID{"v720", "v540"} {
		if got := storedSegmentsUnderConfig(t, run.segments, 2, leg); len(got) != 0 {
			t.Errorf("Configuration 2 holds %s segments %v, want none: its refused run was concealed at the "+
				"input's end", leg, got)
		}
		if got := report.refused[leg]; got != frames-restartAt {
			t.Errorf("A26 refused %d of %s's units, want the %d after the reference's restart", got, leg, frames-restartAt)
		}
		if got := strings.Count(logged, "track="+string(leg)+" reference=v1080"); got != 1 {
			t.Errorf("the log names %s left out of the band %d times, want once:\n%s", leg, got, logged)
		}
	}
}

// referenceRestartingAlone drains ladderReconfigureUnits(frames) with only
// ReferenceVideo (v1080) restarting, at frame 2·reconfGOP, and returns the run,
// its A26 counts per track and its WARN lines.
func referenceRestartingAlone(t *testing.T, frames int) (trunkRun, *bandReport, string) {
	t.Helper()
	segments, events := store.NewMemory(store.Options{}), newTimeline(t)
	options := sinkOptions(segments, events, sinkEpoch)
	options.Tracks = ladderTracks()
	var logged strings.Builder
	options.Logger = slog.New(slog.NewTextHandler(&logged, &slog.HandlerOptions{Level: slog.LevelWarn}))
	report := &bandReport{Reporter: monitor.NewHealth(timing.NewScriptedClock(sinkEpoch)).Channel("ch-a")}
	options.Report = report
	sink := NewSink(options)
	if err := drainInto(t, sink, ladderReconfigureUnits(frames, map[int][]api.TrackID{2 * reconfGOP: {"v1080"}})); err != nil {
		t.Fatalf("Drain: %v", err)
	}
	return trunkRun{sink: sink, segments: segments, events: events}, report, logged.String()
}

// TestAPriorLadderPeriodSurvivesASecondLadderWideReconfiguration is the
// document-level consequence of the coalescing fix: internal/dash/period.go
// drops a Configuration once it owns no positions relative to the one that
// follows it (handovers, ADR-0004's "a client fetching that instant should get
// the later Configuration's segments"), which is correct when two boundaries
// truly land on the same grid position — but was reached for the *wrong*
// reason before this fix, because the six-Configuration churn a single
// ladder-wide change produced left the settled Configuration's own real
// content squeezed into a fraction of what it should have owned. Two
// well-separated, cleanly coalesced reconfigurations must not reproduce that:
// the first one's Period has to survive the second while it is still in the
// window, the same fact TestAResolutionChangeKeepsBothProtocolsContinuous
// checks against a live channel.
func TestAPriorLadderPeriodSurvivesASecondLadderWideReconfiguration(t *testing.T) {
	t.Parallel()
	units := ladderReconfigureUnits(700, map[int][]api.TrackID{
		2 * reconfGOP: coalesceVideoLegs,
		8 * reconfGOP: coalesceVideoLegs,
	})
	run := runLadder(t, units, ladderTracks())

	if got := run.ConfigID(); got != 3 {
		t.Fatalf("the sink ended writing under Configuration %d, want 3", got)
	}
	opened := configurationOpenedRows(t, run)
	if len(opened) != 3 {
		t.Fatalf("the log holds %d ConfigurationOpened rows, want 3 — one per ladder-wide change", len(opened))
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

	// A view instant after the second reconfiguration has settled, with both
	// boundaries still well inside the 60 s window.
	nowMS := decimal(sinkEpoch.Add(26 * time.Second).UnixMilli())
	mpd := string(fetch(t, origin, "/channels/ch-a/dash/manifest.mpd?nowMS="+nowMS))

	for _, id := range []string{"cfg-1", "cfg-2", "cfg-3"} {
		if !strings.Contains(mpd, `id="`+id+`"`) {
			t.Errorf("the manifest does not carry a Period for %s, which is still inside the window:\n%s", id, mpd)
		}
	}
}

// intervalHandovers is each Configuration's handover as the log states it: the
// grid position its *earliest* IntervalOpened row anchored to, in ConfigID
// order. It is the same reading internal/dash/period.go and
// internal/hls/configuration.go take of the same rows, which is what makes it
// the number to assert on — a Period's start, a playlist's floor and the sink's
// own write rule are one fact or they are a defect.
func intervalHandovers(t *testing.T, run trunkRun) map[api.ConfigID]int64 {
	t.Helper()

	grids := map[api.ConfigID]api.GridConfig{}
	handovers := map[api.ConfigID]int64{}
	for _, event := range run.timelineEvents(t) {
		switch row := event.(type) {
		case api.ConfigurationOpened:
			if _, seen := grids[row.ConfigID]; !seen {
				grids[row.ConfigID] = row.Grid
			}
		case api.IntervalOpened:
			if _, seen := handovers[row.ConfigID]; seen {
				continue
			}
			handovers[row.ConfigID] = timing.SegmentAt(grids[row.ConfigID], row.Anchor.At)
		}
	}
	return handovers
}

// TestTwoReconfigurationsInsideOneGridCellEachOwnAPosition is the second half of
// the live defect TestAResolutionChangeKeepsBothProtocolsContinuous found, and
// the half coalescing does not reach.
//
// Both changes here are real and both are ladder-wide, so the fix above already
// mints exactly one Configuration for each — and they land 12 frames apart, well
// inside one 2 s cell. That is not a contrived interval: the live scenario's two
// ffmpeg restarts landed 0.7 s apart, and chunkDuration=500ms makes a position
// advertisable long before its segment closes, so the earlier Configuration had
// been rendered as a `<Period>` in a dynamic MPD before the later one existed.
//
// The second change needs no re-anchor to be minted, which is what puts the two
// on one position: its timestamps step back by less than DriftTolerance, so
// internal/timing keeps the anchor in force and the sink mints the Configuration
// against it — the same anchor its predecessor opened on, `{"pts":341120,
// "at":"…T14:45:38Z"}` on every one of the live run's rows. Two Configurations
// handing over at one position is one Period too many for a document that can
// only order them by that position, so internal/dash/period.go truncates the
// earlier one to nothing and drops it, and a client holding that Period is
// holding a Period the next update does not have.
//
// So the assertion is the invariant rather than the symptom: every Configuration
// that opens takes its numbering over strictly after the one before it, writes
// into the positions it owns, and is still described by the document once its
// successor exists.
func TestTwoReconfigurationsInsideOneGridCellEachOwnAPosition(t *testing.T) {
	t.Parallel()
	units := ladderReconfigureUnits(700, map[int][]api.TrackID{
		2 * reconfGOP:    coalesceVideoLegs,
		2*reconfGOP + 12: coalesceVideoLegs,
	})
	run := runLadder(t, units, ladderTracks())

	opened := configurationOpenedRows(t, run)
	if len(opened) != 3 {
		t.Fatalf("the log holds %d ConfigurationOpened rows, want 3 — one per ladder-wide change, "+
			"whether or not the two changes shared a grid cell", len(opened))
	}

	handovers := intervalHandovers(t, run)
	for _, row := range opened {
		if _, stated := handovers[row.ConfigID]; !stated {
			t.Fatalf("Configuration %d opened no Interval, so the log states no handover for it", row.ConfigID)
		}
	}
	for i := 1; i < len(opened); i++ {
		previous, current := opened[i-1].ConfigID, opened[i].ConfigID
		if handovers[current] <= handovers[previous] {
			t.Errorf("Configuration %d hands over at position %d and %d at %d: a Configuration that "+
				"opens at or before its predecessor's handover owns no position, and the predecessor's "+
				"Period is erased from a document that already published it",
				previous, handovers[previous], current, handovers[current])
		}
	}

	// Owning a position and writing into it are two claims, and only the second
	// one a client can fetch. The middle Configuration is the one at risk: it
	// exists for a fraction of a segment, so its single position is the whole of
	// what it ever produced.
	for _, leg := range coalesceVideoLegs {
		for _, configID := range []api.ConfigID{1, 2, 3} {
			stored := storedSegmentsUnderConfig(t, run.segments, configID, leg)
			if len(stored) == 0 {
				t.Errorf("Configuration %d completed no %s segments", configID, leg)
				continue
			}
			if stored[0] < handovers[configID] {
				t.Errorf("Configuration %d wrote %s segment %d below its own handover %d, which no "+
					"manifest it appears in can advertise", configID, leg, stored[0], handovers[configID])
			}
		}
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

	// A view instant after both boundaries have settled, with all three
	// Configurations still well inside the 60 s window — the state the live test
	// polls for and the state its evidence caught cfg-4 missing from.
	nowMS := decimal(sinkEpoch.Add(26 * time.Second).UnixMilli())
	mpd := string(fetch(t, origin, "/channels/ch-a/dash/manifest.mpd?nowMS="+nowMS))
	for _, id := range []string{"cfg-1", "cfg-2", "cfg-3"} {
		if !strings.Contains(mpd, `id="`+id+`"`) {
			t.Errorf("the manifest carries no Period for %s, which is still inside the window:\n%s", id, mpd)
		}
	}
}

// advertisedPositions is every segment a media playlist lists, as the origin
// path a client would fetch: the relative URIs resolved against the playlist's
// own directory, which is how a player reads them and how the live availability
// probe (internal/live's ProbeAvailability) reads them too.
var playlistBase = &url.URL{Path: "/channels/ch-a/hls/"}

func advertisedPositions(playlist string) []string {
	var uris []string
	for _, line := range strings.Split(playlist, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		reference, err := url.Parse(line)
		if err != nil {
			continue
		}
		uris = append(uris, playlistBase.ResolveReference(reference).Path)
	}
	return uris
}

// TestAConfigurationSupersededBeforeItWroteReservesNoPosition is the cascade
// half of the same defect, and the bound on the push above.
//
// Three ladder-wide epochs inside one grid cell is not a fixture's idea: it is
// what the live channel produced on one ffmpeg restart, because the legs restate
// their old parameter sets as the relay drains and their new ones after it —
// node.log for cycle 1 of the 17:10:02Z run holds epoch 2 on all three legs at
// 17:10:00.11 and epoch 3 on all three at 17:10:01.85, both inside the cell that
// opened at 17:10:00.
//
// The middle Configuration of such a run is stillborn: every unit it could have
// written belongs to a position its predecessor already owns, so it is closed
// before it places one. Pushing the *next* Configuration past its handover
// reserves a position for a Configuration that will never fill it, and a closed
// Configuration's run is listed from its handover with no watermark to stop it
// (internal/hls/media.go) — so the reserved position is advertised and 404s,
// which is how the live test read it back: "reconfiguration cycle 2 availability
// incomplete: positions=2 rows=2 plain404=1".
//
// So the rule this pins is the one that makes the push terminate: a
// Configuration that wrote nothing hands its own floor on unchanged, is
// truncated out of both documents exactly as internal/dash/period.go intends,
// and everything still advertised is something a client can fetch.
func TestAConfigurationSupersededBeforeItWroteReservesNoPosition(t *testing.T) {
	t.Parallel()
	units := ladderReconfigureUnits(700, map[int][]api.TrackID{
		2 * reconfGOP:    coalesceVideoLegs,
		2*reconfGOP + 12: coalesceVideoLegs,
		2*reconfGOP + 24: coalesceVideoLegs,
	})
	run := runLadder(t, units, ladderTracks())

	opened := configurationOpenedRows(t, run)
	if len(opened) != 4 {
		t.Fatalf("the log holds %d ConfigurationOpened rows, want 4 — one per epoch the ladder "+
			"stated, whether or not three of them shared a grid cell", len(opened))
	}

	handovers := intervalHandovers(t, run)
	wrote := map[api.ConfigID]bool{}
	for _, row := range opened {
		for _, leg := range coalesceVideoLegs {
			if len(storedSegmentsUnderConfig(t, run.segments, row.ConfigID, leg)) > 0 {
				wrote[row.ConfigID] = true
			}
		}
	}
	if !wrote[opened[len(opened)-1].ConfigID] {
		t.Fatalf("the Configuration the run settled on wrote nothing, so the channel stopped " +
			"producing across the boundary rather than recovering across it")
	}

	// The push terminates: nothing is reserved beyond one position past the last
	// Configuration that actually produced. Stated as the bound rather than as an
	// equality because which of the stillborn Configurations exists at all is the
	// stream's business, not this rule's.
	for _, row := range opened {
		if wrote[row.ConfigID] {
			continue
		}
		for _, other := range opened {
			if other.ConfigID <= row.ConfigID || handovers[other.ConfigID] <= handovers[row.ConfigID] {
				continue
			}
			t.Errorf("Configuration %d wrote nothing and still pushed Configuration %d past its "+
				"handover (%d then %d): a position no Configuration will ever fill is a position "+
				"a closed run advertises and a client 404s",
				row.ConfigID, other.ConfigID, handovers[row.ConfigID], handovers[other.ConfigID])
		}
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
	nowMS := decimal(sinkEpoch.Add(26 * time.Second).UnixMilli())

	// Every position the ladder advertises resolves to bytes, which is the
	// hermetic form of the live availability probe and the assertion the reserved
	// position failed.
	for _, leg := range coalesceVideoLegs {
		playlist := string(fetch(t, origin, "/channels/ch-a/hls/"+string(leg)+".m3u8?nowMS="+nowMS))
		listed := advertisedPositions(playlist)
		if len(listed) == 0 {
			t.Errorf("%s advertises no position at all:\n%s", leg, playlist)
		}
		for _, uri := range listed {
			request := httptest.NewRequest(http.MethodGet, uri+"?nowMS="+nowMS, nil)
			response := httptest.NewRecorder()
			origin.ServeHTTP(response, request)
			if response.Code != http.StatusOK {
				t.Errorf("%s advertises %s, which the origin answers %d — an advertised position "+
					"with no bytes behind it:\n%s", leg, uri, response.Code, playlist)
			}
		}
	}

	// And the two Configurations that did produce are both still described.
	mpd := string(fetch(t, origin, "/channels/ch-a/dash/manifest.mpd?nowMS="+nowMS))
	for _, row := range opened {
		id := "cfg-" + decimal(int64(row.ConfigID))
		switch {
		case wrote[row.ConfigID] && !strings.Contains(mpd, `id="`+id+`"`):
			t.Errorf("the manifest carries no Period for %s, which wrote real content inside the window:\n%s", id, mpd)
		case !wrote[row.ConfigID] && strings.Contains(mpd, `id="`+id+`"`):
			t.Errorf("the manifest carries a Period for %s, which never wrote a segment:\n%s", id, mpd)
		}
	}
}

// withoutAudioAfter drops every a-main unit that arrives at or after a video
// frame, which is how a fixture expresses one track's units not reaching the
// packager while the video legs' do. On the live ladder that state is produced
// by the coalescing wait rather than by a dead input — the units are held, not
// lost — but what the Configuration can describe at its handover is the same
// either way, and it is that which decides whether the position is one a
// successor must hand over after.
func withoutAudioAfter(units []fixtureUnit, frame int) []fixtureUnit {
	cutoff := time.Duration(int64(frame)*reconfVideoStep) * time.Second / 90000
	kept := make([]fixtureUnit, 0, len(units))
	for _, unit := range units {
		if unit.track == "a-main" && unit.arrivalOffset >= cutoff {
			continue
		}
		kept = append(kept, unit)
	}
	return kept
}

// TestAConfigurationThatDescribedOnlySomeTracksDoesNotHoldItsPosition is the
// second bound on the push, and the one that says what a handover is a claim
// about.
//
// A Period is rendered over a whole track set — internal/dash/period.go gives
// every track an AdaptationSet across the Period's extent, and
// internal/hls/media.go lists a closed Configuration's run for every track from
// its handover — so a position held by a Configuration that wrote it on the
// video legs and never on the audio track is a position advertised on a-main
// with nothing behind it. That is not a hypothetical either: the live ladder's
// coalescing wait committed on one leg's new epoch while the other legs' units
// were still held, and the Configuration it minted covered a grid position it
// never wrote v1080 into ("reconfiguration cycle 2 availability incomplete:
// positions=2 rows=2 plain404=1").
//
// So such a Configuration does not hold its position against the next one:
// internal/dash/period.go truncates it away, which is what that truncation is
// for, and the document keeps only Configurations a client can fetch through.
func TestAConfigurationThatDescribedOnlySomeTracksDoesNotHoldItsPosition(t *testing.T) {
	t.Parallel()
	units := withoutAudioAfter(ladderReconfigureUnits(700, map[int][]api.TrackID{
		2 * reconfGOP:    coalesceVideoLegs,
		2*reconfGOP + 12: coalesceVideoLegs,
	}), 2*reconfGOP)
	run := runLadder(t, units, ladderTracks())

	opened := configurationOpenedRows(t, run)
	if len(opened) != 3 {
		t.Fatalf("the log holds %d ConfigurationOpened rows, want 3", len(opened))
	}
	handovers := intervalHandovers(t, run)
	if handovers[2] != handovers[3] {
		t.Errorf("Configuration 2 hands over at %d and 3 at %d: a Configuration that never described "+
			"its own track set at its handover has no position to hold, and holding one leaves it "+
			"advertised on the tracks it could not describe", handovers[2], handovers[3])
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
	nowMS := decimal(sinkEpoch.Add(26 * time.Second).UnixMilli())

	for _, track := range []api.TrackID{"v1080", "v720", "v540", "a-main"} {
		playlist := string(fetch(t, origin, "/channels/ch-a/hls/"+string(track)+".m3u8?nowMS="+nowMS))
		for _, uri := range advertisedPositions(playlist) {
			request := httptest.NewRequest(http.MethodGet, uri+"?nowMS="+nowMS, nil)
			response := httptest.NewRecorder()
			origin.ServeHTTP(response, request)
			if response.Code != http.StatusOK {
				t.Errorf("%s advertises %s, which the origin answers %d:\n%s",
					track, uri, response.Code, playlist)
			}
		}
	}
}
