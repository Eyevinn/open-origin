package channel

import (
	"fmt"
	"slices"
	"sort"
	"strconv"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/monitor"
	"github.com/Eyevinn/open-origin/internal/slate"
	"github.com/Eyevinn/open-origin/internal/store"
	"github.com/Eyevinn/open-origin/internal/timeline"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// A paramset change is a boundary at once: parameter sets are carried out of
// band only (PKG-1), so a track that states a new SPS/PPS or
// AudioSpecificConfig is stating a fact rather than evidence to corroborate.
// That departs from ADR-0008's Debounce, which asks for a reconfiguration to be
// corroborated before it is a boundary. The departure is accepted, not owed
// work (REQUIREMENTS.md's DEMUX-10 note, ADR-0008's 2026-10-16 note; dev-1065).
// These tests drive that fact straight through the real Sink, with a hand-built
// unit stream rather than the committed capture — the capture carries one
// Configuration by construction, and a resolution change needs a second one
// nobody recorded.
//
// internal/dash, internal/hls, and internal/output's reconfigure_test.go (same
// basename) test the same boundary further downstream: internal/dash proves the
// MPD appends a Period rather than replacing one, internal/hls proves the media
// playlist carries the previous Configuration's tail across a discontinuity and
// second EXT-X-MAP, and internal/output proves the origin actually serves both
// Configurations' segments over HTTP. This file is the layer under all three:
// that the Sink itself opens a new Configuration on a paramset change and
// nothing weaker.

const (
	reconfVideoStep = 3600 // 25 fps on a 90 kHz clock
	reconfAudioStep = 1920 // one 1024-sample AAC frame at 48 kHz, on a 90 kHz clock
	reconfGOP       = 50   // 2 s at 25 fps — exactly the default segment duration
)

// reconf720SPS/PPS and reconf1080SPS/PPS are two distinct, real, parseable AVC
// parameter sets — the same bytes internal/hls's own ladder fixture carries for
// 720p and 1080p, copied rather than imported: each package in this tree keeps
// its own literal fixture bytes rather than coupling to another's test file.
var (
	reconf720SPS = []byte{
		0x67, 0x64, 0x00, 0x1f, 0xac, 0xd9, 0x40, 0x50, 0x05, 0xbb, 0x01, 0x10,
		0x00, 0x00, 0x03, 0x00, 0x10, 0x00, 0x00, 0x03, 0x03, 0x20, 0xf1, 0x83,
		0x19, 0x60,
	}
	reconf1080SPS = []byte{
		0x67, 0x64, 0x00, 0x28, 0xac, 0xd9, 0x40, 0x78, 0x02, 0x27, 0xe5, 0xc0,
		0x44, 0x00, 0x00, 0x03, 0x00, 0x04, 0x00, 0x00, 0x03, 0x00, 0xc8, 0x3c,
		0x60, 0xc6, 0x58,
	}
	reconfPPS = []byte{0x68, 0xeb, 0xe3, 0xcb, 0x22, 0xc0}

	reconfASC = []byte{0x11, 0x90} // AAC-LC, 48 kHz, stereo
)

// reconfigureUnits builds an eight-second stream on the fixture's declared
// track set: 200 video frames (four 2 s GOPs) and 375 audio frames, arriving
// in the order a transport delivers them. The third GOP's IDR (frame 100,
// four seconds in) restates the AVC parameter sets under a different
// resolution; nothing about the audio track changes.
func reconfigureUnits(base time.Time) []api.MediaUnit {
	return reconfigureUnitsChangingAt(base, 2*reconfGOP)
}

// reconfigureUnitsChangingAt is reconfigureUnits with the GOP the change rides
// on chosen by the caller, so a test can ask what moves when the change is
// further into a run — the whole of dev-172's question.
func reconfigureUnitsChangingAt(base time.Time, changeAt int) []api.MediaUnit {
	var units []api.MediaUnit

	for frame := 0; frame < 200; frame++ {
		pts := int64(frame) * reconfVideoStep
		unit := api.MediaUnit{
			TrackID:      "v720",
			Payload:      []byte{0x00, 0x00, 0x00, 0x01, byte(frame)},
			PTS:          pts,
			DTS:          pts,
			ArrivalTS:    base.Add(time.Duration(pts) * time.Second / 90000),
			RandomAccess: frame%reconfGOP == 0,
		}
		switch frame {
		case 0:
			unit.ParamSets = &api.ParamSets{Codec: api.CodecAVC, Records: [][]byte{reconf720SPS, reconfPPS}}
		case changeAt:
			unit.ParamSets = &api.ParamSets{Codec: api.CodecAVC, Records: [][]byte{reconf1080SPS, reconfPPS}}
		}
		units = append(units, unit)
	}

	for frame := 0; frame < 375; frame++ {
		pts := int64(frame) * reconfAudioStep
		unit := api.MediaUnit{
			TrackID:      "a-main",
			Payload:      []byte{0x21, byte(frame)},
			PTS:          pts,
			DTS:          pts,
			ArrivalTS:    base.Add(time.Duration(pts) * time.Second / 90000),
			RandomAccess: true,
		}
		if frame == 0 {
			unit.ParamSets = &api.ParamSets{Codec: api.CodecAAC, Records: [][]byte{reconfASC}}
		}
		units = append(units, unit)
	}

	sort.SliceStable(units, func(i, j int) bool { return units[i].ArrivalTS.Before(units[j].ArrivalTS) })
	return units
}

// runReconfigure drains reconfigureUnits through a real Sink and returns what
// landed in the store and the timeline.
func runReconfigure(t *testing.T) trunkRun {
	t.Helper()

	return runReconfigureChangingAt(t, 2*reconfGOP)
}

func runReconfigureChangingAt(t *testing.T, changeAt int) trunkRun {
	t.Helper()

	segments := store.NewMemory(store.Options{})
	events := timeline.New()
	t.Cleanup(func() { _ = events.Close() })

	sink := NewSink(sinkOptions(segments, events, sinkEpoch))

	in := make(chan api.MediaUnit)
	go func() {
		defer close(in)
		for _, unit := range reconfigureUnitsChangingAt(sinkEpoch, changeAt) {
			in <- unit
		}
	}()

	if err := sink.Drain(t.Context(), in, nil); err != nil {
		t.Fatalf("Drain: %v", err)
	}
	return trunkRun{sink: sink, segments: segments, events: events}
}

// TestAParamsetChangeMintsANewConfiguration is the paramset-change half of the
// rule: a new ConfigID, a new init, and a new DASH Period — which on this log
// is a second ConfigurationOpened row rather than a moved one, since the log is
// append-only (HA-4).
func TestAParamsetChangeMintsANewConfiguration(t *testing.T) {
	t.Parallel()
	run := runReconfigure(t)

	if got := run.ConfigID(); got != 2 {
		t.Fatalf("the sink ended writing under Configuration %d, want 2", got)
	}

	events := run.timelineEvents(t)
	var opened []api.ConfigurationOpened
	for _, event := range events {
		if configOpened, ok := event.(api.ConfigurationOpened); ok {
			opened = append(opened, configOpened)
		}
	}
	if len(opened) != 2 {
		t.Fatalf("the log holds %d ConfigurationOpened rows, want 2 (one per Configuration)", len(opened))
	}
	if opened[0].ConfigID != 1 || opened[1].ConfigID != 2 {
		t.Errorf("the two Configurations are %d and %d, want 1 then 2", opened[0].ConfigID, opened[1].ConfigID)
	}

	// The change breaks no anchor, so the minted Configuration's Interval
	// records the drift the anchor it inherits was set with, which a restart
	// judges the feed against (OUT-8, dev-2260).
	drift := map[api.ConfigID]*int64{}
	for _, event := range events {
		if row, ok := event.(api.IntervalOpened); ok {
			drift[row.ConfigID] = row.Drift
		}
	}
	if drift[1] == nil || drift[2] == nil || *drift[1] != *drift[2] {
		t.Errorf("the Intervals under Configurations 1 and 2 record drift %s and %s, want one value",
			recordedDrift(drift[1]), recordedDrift(drift[2]))
	}

	// The second Configuration's init describes 1080p, not 720p: the change
	// that triggered the reconfiguration is what the new init says.
	var secondInit api.InitRef
	found := false
	for _, ref := range opened[1].Inits {
		if ref.Track == "v720" {
			secondInit, found = ref, true
		}
	}
	if !found {
		t.Fatal("the second Configuration announces no init for v720")
	}
	if len(secondInit.ParamSets.Records) == 0 || string(secondInit.ParamSets.Records[0]) != string(reconf1080SPS) {
		t.Errorf("the second Configuration's v720 init does not carry the 1080p SPS")
	}

	// The audio track's own description never changed, and it still has to be
	// redescribed for the new Configuration's init to be complete.
	for _, ref := range opened[1].Inits {
		if ref.Track == "a-main" && (len(ref.ParamSets.Records) == 0 || string(ref.ParamSets.Records[0]) != string(reconfASC)) {
			t.Errorf("the second Configuration's a-main init does not carry the unchanged ASC")
		}
	}
}

// TestAReconfigurationHandsOverWhereItsOwnContentBegins is dev-172, at the layer
// the defect lives on.
//
// A paramset change spliced into a continuous feed breaks no anchor, so the
// Configuration it mints inherits the one in force — whose At is where the
// *channel* started, not where the change is. Sink.open derives the handover
// from exactly that instant, and timing.PushPast only cleared the predecessor's
// own handover, so every such Configuration used to open one position after the
// channel began, however long ago that was: measured on dev-161's adoption lane as
// a Configuration opened at 12:15:56 announcing a takeover at 12:15:28.
//
// What that costs is not latency, and reading it as latency is what made it
// look like a cost to state rather than a defect to bound. Both renderers floor
// a Configuration's run at the position its earliest Interval anchored to
// (timing.AnchoredAt, which is what this test reads), so the announced takeover
// is a *claim of ownership*: a Period owning a run of positions its own
// namespace holds nothing in, and a predecessor truncated out of content it
// really produced. Hence the two assertions, one per side of the boundary.
//
// The change rides on two different GOPs because the defect's shape is that the
// handover does not move when the change does: under the old floor both runs
// hand over at the same position, one past the channel's own start.
func TestAReconfigurationHandsOverWhereItsOwnContentBegins(t *testing.T) {
	t.Parallel()
	for _, changeAt := range []int{2 * reconfGOP, 3 * reconfGOP} {
		t.Run(fmt.Sprintf("frame-%d", changeAt), func(t *testing.T) {
			run := runReconfigureChangingAt(t, changeAt)
			grid := run.grid(t).Config()

			handover, found := timing.AnchoredAt(run.timelineEvents(t), 2, grid)
			if !found {
				t.Fatal("the reconfigured Configuration opened no Interval to hand over at")
			}

			for _, track := range []api.TrackID{"v720", "a-main"} {
				before := storedSegmentsUnderConfig(t, run.segments, 1, track)
				after := storedSegmentsUnderConfig(t, run.segments, 2, track)
				if len(before) == 0 || len(after) == 0 {
					t.Fatalf("%s produced %d positions before the change and %d after; the"+
						" boundary has to have content on both sides of it to be about",
						track, len(before), len(after))
				}
				// Its own first segment, and not a position earlier: a Period
				// that takes over above content it holds is a run of numbers
				// every client resolves to a 404 under the new namespace.
				if first := slices.Min(after); handover != first {
					t.Errorf("Configuration 2 hands over at %d but its first %s segment is %d"+
						" — %d positions it owns and has nothing in",
						handover, track, first, first-handover)
				}
				// And the predecessor's content runs right up to it. Its Period
				// is bounded by this handover, so a handover below its last
				// segment retires content that exists into a namespace that
				// does not hold it, and one above it leaves a run of positions
				// no Configuration claims — the same defect signed the other
				// way. A paramset epoch rides on an IDR and every position
				// opens on one (PKG-6), so the two sides meet exactly.
				if last := slices.Max(before); last+1 != handover {
					t.Errorf("Configuration 1's last %s segment is %d and Configuration 2"+
						" hands over at %d; the boundary is %d positions wide, want 0",
						track, last, handover, handover-last-1)
				}
			}
		})
	}
}

// TestAnUnpackageableFormatEpochDoesNotRestartOrReplaceTheConfiguration models
// the malformed-stream lane's smallest failure: one flipped ADTS frequency
// index states a valid AAC-LC 88.2 kHz AudioSpecificConfig, which cannot fit the
// mp4a sample entry's 16-bit integer sample-rate field, followed immediately by
// the clean 48 kHz epoch returning. Hostile input must not turn that honest init
// refusal into a stage failure or close the Configuration that is still valid.
func TestAnUnpackageableFormatEpochDoesNotRestartOrReplaceTheConfiguration(t *testing.T) {
	t.Parallel()
	segments := store.NewMemory(store.Options{})
	events := timeline.New()
	t.Cleanup(func() { _ = events.Close() })

	// states holds the output identities to zero (dev-1259): the quarantined
	// audio opens the next position late, and that position's row records it.
	states := &recordingStates{}
	options := sinkOptions(segments, events, sinkEpoch)
	options.Report = states
	sink := NewSink(options)
	units := reconfigureUnits(sinkEpoch)
	badASC := []byte{0x10, 0x90} // AAC-LC, 88.2 kHz, stereo
	corrupted := false
	recovered := false
	for i := range units {
		unit := &units[i]
		if unit.TrackID == "v720" && unit.PTS > 0 {
			unit.ParamSets = nil
		}
		if unit.TrackID != "a-main" || unit.PTS < 4*90000 {
			continue
		}
		switch {
		case !corrupted:
			unit.ParamSets = &api.ParamSets{Codec: api.CodecAAC, Records: [][]byte{badASC}}
			corrupted = true
		case !recovered:
			unit.ParamSets = &api.ParamSets{Codec: api.CodecAAC, Records: [][]byte{reconfASC}}
			recovered = true
		}
	}
	if !corrupted || !recovered {
		t.Fatal("the fixture did not carry both the corrupt epoch and its clean recovery")
	}

	in := make(chan api.MediaUnit)
	go func() {
		defer close(in)
		for _, unit := range units {
			in <- unit
		}
	}()
	if err := sink.Drain(t.Context(), in, nil); err != nil {
		t.Fatalf("an unpackageable format epoch failed the channel: %v", err)
	}
	if got := sink.ConfigID(); got != 1 {
		t.Fatalf("the sink ended under Configuration %d, want the valid Configuration 1", got)
	}
	if len(sink.unpackageable) != 0 {
		t.Fatalf("the clean epoch did not release the track quarantine: %v", sink.unpackageable)
	}

	opened := 0
	for _, event := range (trunkRun{events: events}).timelineEvents(t) {
		if _, ok := event.(api.ConfigurationOpened); ok {
			opened++
		}
	}
	if opened != 1 {
		t.Fatalf("the log contains %d Configurations, want only the valid opening one", opened)
	}
	if got := storedSegmentsUnderConfig(t, segments, 1, "a-main"); len(got) < 2 {
		t.Fatalf("the valid Configuration completed %d audio segments, want media on both sides of the refused epoch", len(got))
	}
	if broken := states.identityViolations(); len(broken) != 0 {
		t.Errorf("output identities broken with no row recording why: %v", broken)
	}
}

// TestEveryUnitAnUnpackageableEpochDropsIsCounted is dev-658 for the sink's two
// quarantine drops: the unit whose epoch cannot be packaged, and every unit of
// that track after it until an epoch that can. Each is real media no viewer
// sees, so each is counted on the sink edge — exactly that many, because the
// fixture knows how many units of the track fall inside the quarantine.
func TestEveryUnitAnUnpackageableEpochDropsIsCounted(t *testing.T) {
	t.Parallel()
	segments := store.NewMemory(store.Options{})
	events := timeline.New()
	t.Cleanup(func() { _ = events.Close() })

	options := sinkOptions(segments, events, sinkEpoch)
	states := &recordingStates{}
	options.Report = states
	sink := NewSink(options)

	const quarantined = 5 // a-main units between the bad epoch and the clean one
	units := reconfigureUnits(sinkEpoch)
	badASC := []byte{0x10, 0x90} // AAC-LC, 88.2 kHz, stereo: no mp4a entry can state it
	seen := -1
	for i := range units {
		unit := &units[i]
		if unit.TrackID == "v720" && unit.PTS > 0 {
			unit.ParamSets = nil
		}
		if unit.TrackID != "a-main" || unit.PTS < 4*90000 {
			continue
		}
		seen++
		switch seen {
		case 0:
			unit.ParamSets = &api.ParamSets{Codec: api.CodecAAC, Records: [][]byte{badASC}}
		case quarantined + 1:
			unit.ParamSets = &api.ParamSets{Codec: api.CodecAAC, Records: [][]byte{reconfASC}}
		default:
			if seen <= quarantined {
				unit.ParamSets = nil
			}
		}
	}
	if seen <= quarantined {
		t.Fatalf("the fixture has %d audio units past 4 s, too few to quarantine %d", seen, quarantined)
	}

	in := make(chan api.MediaUnit)
	go func() {
		defer close(in)
		for _, unit := range units {
			in <- unit
		}
	}()
	if err := sink.Drain(t.Context(), in, nil); err != nil {
		t.Fatalf("an unpackageable format epoch failed the channel: %v", err)
	}
	if got, want := states.droppedOn(monitor.EdgeSink), 1+quarantined; got != want {
		t.Errorf("an unpackageable epoch and the %d units of its track after it were dropped, and %d "+
			"were counted on %q, want %d", quarantined, got, monitor.EdgeSink, want)
	}
	// On the quarantined track's own series and no other (dev-768).
	if got := states.droppedOnTracks(monitor.EdgeSink); len(got) != 1 || got["a-main"] != 1+quarantined {
		t.Errorf("the sink's drops landed on %v, want all %d on a-main", got, 1+quarantined)
	}
	// The dropped audio opens the next position late; its row records the
	// head, so neither output identity counts it (dev-1259).
	if broken := states.identityViolations(); len(broken) != 0 {
		t.Errorf("output identities broken with no row recording why: %v", broken)
	}
}

// TestTheOldConfigurationClosesAsAReconfigurationNotAStop: ADR-0004's
// reconfiguration is not the channel stopping, so the row that ends the old
// Configuration's Interval has to say so, and nothing on this boundary may
// claim the channel went STOPPED — it never did.
func TestTheOldConfigurationClosesAsAReconfigurationNotAStop(t *testing.T) {
	t.Parallel()
	run := runReconfigure(t)

	var closedFirst *api.IntervalClosed
	for _, event := range run.timelineEvents(t) {
		if closed, ok := event.(api.IntervalClosed); ok && closed.ConfigID == 1 {
			c := closed
			closedFirst = &c
		}
	}
	if closedFirst == nil {
		t.Fatal("Configuration 1's Interval never closed")
	}
	if closedFirst.Reason != api.IntervalReconfigured {
		t.Errorf("Configuration 1's Interval closed with reason %q, want %q",
			closedFirst.Reason, api.IntervalReconfigured)
	}

	// The run does eventually stop — draining the fixture to its end closes
	// Configuration 2 the ordinary way, once, for real — so the claim is not
	// "never STOPPED" but "not stamped on Configuration 1's own boundary": the
	// events package is append-only and orders by instant, so a Configuration
	// 1 row's neighbours are exactly what happened around its own close.
	stopped := 0
	for _, event := range run.timelineEvents(t) {
		if change, ok := event.(api.StateChange); ok && change.State == monitor.ChannelStopped {
			stopped++
		}
	}
	if stopped != 1 {
		t.Errorf("the log holds %d StateChange rows to %s, want exactly 1 — the real end of the run, not the reconfiguration",
			stopped, monitor.ChannelStopped)
	}
}

// TestBothTracksCompleteAcrossTheReconfigurationBoundary: the trailing segment
// of the old Configuration closes and the new one opens cleanly — a
// reconfiguration must not lose a track's production on either side of it.
// What that trailing segment's shape is, is the next test's.
func TestBothTracksCompleteAcrossTheReconfigurationBoundary(t *testing.T) {
	t.Parallel()
	run := runReconfigure(t)

	firstConfigSegments := storedSegmentsUnderConfig(t, run.segments, 1, "v720")
	secondConfigSegments := storedSegmentsUnderConfig(t, run.segments, 2, "v720")

	if len(firstConfigSegments) == 0 {
		t.Error("Configuration 1 completed no v720 segments before the reconfiguration")
	}
	if len(secondConfigSegments) == 0 {
		t.Error("Configuration 2 completed no v720 segments after the reconfiguration")
	}
}

// TestTheOldConfigurationsTrailingSegmentFollowsTheGOPPolicy is dev-2172: a
// reconfiguration half a cell in leaves the old Configuration's trailing
// position holding one second of media, and its close is the packager's
// ordinary close, so GEN-8's policy answers the missing second. Under pad
// (the schema's default) and splice the position is concealed to the grid
// boundary; only short publishes it short. ADR-0008 once said this segment is
// never run to the boundary with a concealed tail; its 2026-11-18 note records
// that the tree does, and why.
func TestTheOldConfigurationsTrailingSegmentFollowsTheGOPPolicy(t *testing.T) {
	t.Parallel()
	// Frame 75 is mid-GOP, one second into position 1 = [2 s, 4 s).
	const changeAt = reconfGOP + reconfGOP/2
	for _, tc := range []struct {
		policy string
		want   time.Duration
	}{
		{"short", sinkSegment / 2},
		{"pad", sinkSegment},
		{"splice", sinkSegment},
	} {
		t.Run(tc.policy, func(t *testing.T) {
			t.Parallel()
			segments := store.NewMemory(store.Options{})
			events := timeline.New()
			t.Cleanup(func() { _ = events.Close() })
			options := sinkOptions(segments, events, sinkEpoch)
			filled(&options)
			options.Filler.GOPPolicy = tc.policy
			sink := NewSink(options)

			units := reconfigureUnitsChangingAt(sinkEpoch, changeAt)
			decodableBefore(t, units, changeAt)
			in := make(chan api.MediaUnit)
			go func() {
				defer close(in)
				for _, unit := range units {
					in <- unit
				}
			}()
			if err := sink.Drain(t.Context(), in, nil); err != nil {
				t.Fatalf("Drain: %v", err)
			}
			run := trunkRun{sink: sink, segments: segments, events: events}
			if got := run.ConfigID(); got != 2 {
				t.Fatalf("the sink ended writing under Configuration %d, want 2", got)
			}

			grid := run.grid(t)
			cell := grid.Segment(grid.TicksSince(sinkEpoch.Add(time.Duration(changeAt)*time.Second/25),
				grid.Config().Timescale))
			stored := storedSegmentsUnderConfig(t, segments, 1, "v720")
			if len(stored) == 0 || stored[len(stored)-1] != cell {
				t.Fatalf("Configuration 1 holds v720 positions %v; the case is about a trailing one at %d", stored, cell)
			}

			ref := api.TrackRef{Channel: "ch-a", ConfigID: 1, Track: "v720"}
			var spans uint64
			for _, sample := range segmentSamples(t, readSegmentRef(t, segments, ref, cell)) {
				spans += uint64(sample.Dur)
			}
			if want := uint64(timing.TicksIn(tc.want, timing.VideoTimescale)); spans != want {
				t.Errorf("under %s, Configuration 1's trailing v720 position %d spans %d ticks, want %d (%s)",
					tc.policy, cell, spans, want, tc.want)
			}
		})
	}
}

// decodableBefore puts real 720p AVC pictures, coded by the slate generator
// against reconf720SPS, in place of the fixture's placeholder v720 payloads up
// to the change. Pad continues the last picture's frame_num, so it reads that
// picture's slice header; on a placeholder it declines and the position is
// published short whatever the policy (Sink.padded).
func decodableBefore(t *testing.T, units []api.MediaUnit, changeAt int) {
	t.Helper()

	coded, err := slate.New(slate.Options{}).Generate(api.SlateTarget{
		Track:     "v720",
		Timescale: timing.VideoTimescale,
		Grid: api.GridConfig{
			SegmentDuration: timing.TicksIn(sinkSegment, timing.VideoTimescale),
			Timescale:       timing.VideoTimescale,
			FrameRate:       api.Rational{Num: 25, Den: 1},
		},
		ParamSets: api.ParamSets{Codec: api.CodecAVC, Records: [][]byte{reconf720SPS, reconfPPS}},
	}, api.SlateSpan{Segments: int64((changeAt + reconfGOP - 1) / reconfGOP)})
	if err != nil {
		t.Fatalf("coding the 720p pictures: %v", err)
	}
	frame := 0
	for i := range units {
		if units[i].TrackID != "v720" || frame >= changeAt {
			continue
		}
		if coded[frame].RandomAccess != units[i].RandomAccess {
			t.Fatalf("slate frame %d is random access %v, the fixture's %v", frame, coded[frame].RandomAccess, units[i].RandomAccess)
		}
		units[i].Payload = coded[frame].Payload
		frame++
	}
}

// storedSegmentsUnderConfig is storedSegments narrowed to one Configuration's
// namespace, since a reconfiguration test has more than one to tell apart.
func storedSegmentsUnderConfig(t *testing.T, segments *store.Memory, configID api.ConfigID, track api.TrackID) []int64 {
	t.Helper()

	return segments.SegmentNumbers(api.TrackRef{Channel: "ch-a", ConfigID: configID, Track: track})
}

// recordedDrift is a row's drift as a failure states it.
func recordedDrift(drift *int64) string {
	if drift == nil {
		return "none"
	}
	return strconv.FormatInt(*drift, 10)
}
