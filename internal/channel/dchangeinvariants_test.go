package channel

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/output"
	"github.com/Eyevinn/open-origin/internal/store"
	"github.com/Eyevinn/open-origin/internal/testsupport"
	"github.com/Eyevinn/open-origin/internal/timeline"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// This file is the grid's invariant test (dev-720, dev-760): a
// black-box check of every document a channel serves across a
// segmentDuration (d) change. A grid position is a bare integer, and every
// defect the grid area has had came from a quantity on one Configuration's grid
// used against another's; rather than type the positions, the documents are
// held to invariants at every view instant, every second, from the first run's
// stop until one window past the last handover.
//
// I1–I3 and their exemptions are internal/testsupport's Checker, which
// internal/live's reload lane holds a running node to as well, so the two
// cannot disagree about what a violation is. I4 is this file's: a successor
// anchors near its restart and lists its own segments within three of its d
// (dev-559), which needs the log a view renders from.
//
// The sink runs on a scripted clock frozen through each run, so the rig writes
// nothing past a run's stop. The checks are bounded to what a writer covered:
// a Period's $Number$ positions are read no higher than the last one the
// timeline document lists for it, and the log a view renders from is the log
// as it stood at that instant (asOf), so a view before a successor opened does
// not see rows it appended later.

// dchangeStep is one run of a d-change sequence: the d it declares, when it
// starts after sinkEpoch, and its track set.
type dchangeStep struct {
	d      time.Duration
	at     time.Duration
	tracks []api.TrackID
}

// TestEveryAdvertisedURLHoldsAcrossASegmentDurationChange is the matrix:
// increases and decreases between 2, 4 and 6 s, quick restarts (under one old d
// after the stop) and slow ones, three-Configuration chains, and a same-d
// control that mints a Configuration by changing the track set.
//
// Each cell states, per handover, whether it leaves the retired Configuration a
// tail (dev-721): positions its closed Period implies that nobody wrote. The first
// run stops at 6.026 s with v720 complete through 6 s, so a slow restart always
// leaves one, and a quick one leaves one only where the successor's grid has no
// boundary at 6 s and dev-611 pushes it past the predecessor's last position (2 s
// to 4 s). The other quick cells anchor their successor at 6 s, in the cell the
// predecessor closed in, and have no tail to reach.
func TestEveryAdvertisedURLHoldsAcrossASegmentDurationChange(t *testing.T) {
	t.Parallel()
	both := []api.TrackID{"v720", "a-main"}
	video := []api.TrackID{"v720"}
	run := func(d, at time.Duration) dchangeStep { return dchangeStep{d: d, at: at, tracks: both} }
	s := time.Second
	for _, sequence := range []struct {
		name  string
		steps []dchangeStep
		tails []bool // per handover: whether the Configuration it retires has a tail
	}{
		{"2s_to_4s_slow", []dchangeStep{run(2*s, 0), run(4*s, 20*s)}, []bool{true}},
		{"2s_to_4s_quick", []dchangeStep{run(2*s, 0), run(4*s, 7*s)}, []bool{true}},
		{"2s_to_6s_slow", []dchangeStep{run(2*s, 0), run(6*s, 20*s)}, []bool{true}},
		{"2s_to_6s_quick", []dchangeStep{run(2*s, 0), run(6*s, 6500*time.Millisecond)}, []bool{false}},
		{"4s_to_2s_slow", []dchangeStep{run(4*s, 0), run(2*s, 20*s)}, []bool{true}},
		{"4s_to_2s_quick", []dchangeStep{run(4*s, 0), run(2*s, 7*s)}, []bool{false}},
		{"4s_to_6s_quick", []dchangeStep{run(4*s, 0), run(6*s, 7*s)}, []bool{false}},
		{"6s_to_4s_slow", []dchangeStep{run(6*s, 0), run(4*s, 20*s)}, []bool{true}},
		{"6s_to_2s_quick", []dchangeStep{run(6*s, 0), run(2*s, 7*s)}, []bool{false}},
		{"same_d_new_track_set_slow", []dchangeStep{run(2*s, 0), {d: 2 * s, at: 20 * s, tracks: video}}, []bool{true}},
		{"same_d_new_track_set_quick", []dchangeStep{run(2*s, 0), {d: 2 * s, at: 7 * s, tracks: video}}, []bool{false}},
		{"2s_4s_2s_chain", []dchangeStep{run(2*s, 0), run(4*s, 20*s), run(2*s, 40*s)}, []bool{true, true}},
		{"4s_2s_4s_chain", []dchangeStep{run(4*s, 0), run(2*s, 20*s), run(4*s, 40*s)}, []bool{true, true}},
		{"2s_6s_4s_chain", []dchangeStep{run(2*s, 0), run(6*s, 20*s), run(4*s, 40*s)}, []bool{true, true}},
	} {
		t.Run(sequence.name, func(t *testing.T) {
			if len(sequence.tails) != len(sequence.steps)-1 {
				t.Fatalf("%d handovers and %d tail expectations; state one per handover",
					len(sequence.steps)-1, len(sequence.tails))
			}
			segments := store.NewMemory(store.Options{})
			events := timeline.New()
			t.Cleanup(func() { _ = events.Close() })

			var firstStop time.Time
			tails := map[api.ConfigID]bool{}
			for i, step := range sequence.steps {
				sink, stop := runOnTracks(t, segments, events, sinkEpoch.Add(step.at), step.d, step.tracks)
				if i == 0 {
					firstStop = stop
				}
				if i < len(sequence.tails) {
					tails[sink.ConfigID()] = sequence.tails[i]
				}
			}
			last := sinkEpoch.Add(sequence.steps[len(sequence.steps)-1].at)

			v := newInvariantViewer(t, segments, events, time.Minute)
			for at := firstStop; !at.After(last.Add(time.Minute + 6*time.Second)); at = at.Add(time.Second) {
				v.view(at)
			}
			v.finish(tails)
		})
	}
}

// TestEveryAdvertisedURLHoldsOverAnUndersizedQuotaAcrossAReconfiguration is the
// refusing-quota variant (dev-723): a spill tier whose quota is below what the
// window needs refuses packs, so each namespace's own retention floor rises
// above the window's bottom, and a retired Configuration must not list what its
// own namespace let go. Written position by position through output.Writer, so
// the store's floors move between views the way they do on a running node.
func TestEveryAdvertisedURLHoldsOverAnUndersizedQuotaAcrossAReconfiguration(t *testing.T) {
	t.Parallel()
	for _, d2 := range []time.Duration{2 * time.Second, 4 * time.Second} {
		t.Run(d2.String(), func(t *testing.T) {
			const window, d1 = 40 * time.Second, 2 * time.Second
			d := d1
			retention := func(api.ChannelID) store.Retention {
				return store.Retention{Window: window, SegmentDuration: d}
			}
			spill, err := store.NewSpill(store.SpillOptions{Dir: t.TempDir(), Quota: 530, Retention: retention})
			if err != nil {
				t.Fatalf("NewSpill: %v", err)
			}
			segments := store.NewMemory(store.Options{WriteThrough: spill, Retention: retention})
			events := timeline.New()
			t.Cleanup(func() { _ = events.Close() })

			v := newInvariantViewer(t, segments, events, window)
			v.checker.FloorsMayRise = true
			handover := sinkEpoch.Add(80 * time.Second)
			first := openPositionWriter(t, segments, events, 1, d1, sinkEpoch)
			for at := sinkEpoch.Add(time.Second); !at.After(handover); at = at.Add(time.Second) {
				first.writeThrough(t, at)
				v.view(at)
			}
			first.close()
			d = d2
			second := openPositionWriter(t, segments, events, 2, d2, handover)
			for at := handover.Add(time.Second); !at.After(handover.Add(window + 4*time.Second)); at = at.Add(time.Second) {
				second.writeThrough(t, at)
				v.view(at)
			}
			v.finish(map[api.ConfigID]bool{1: false}) // the successor opens where its predecessor closed
		})
	}
}

// TestEveryAdvertisedURLHoldsAcrossASpillRestartAndASegmentDurationChange is
// the spill-plus-restart variant (dev-602's class): a node with a spill tier
// restarts over the packs its first run committed, resumes that Configuration
// from the volume, and is then reloaded onto 4 s. The resumed Configuration's
// kept packs are unlinked once its window passes them, and the floor that
// raises is a position on the 2 s grid; read as one on the 4 s grid it stood
// above everything the reloaded Configuration held, and the documents dropped
// half its window while every position in it was still served.
func TestEveryAdvertisedURLHoldsAcrossASpillRestartAndASegmentDurationChange(t *testing.T) {
	t.Parallel()
	const window, d1, d2 = time.Minute, 2 * time.Second, 4 * time.Second
	d := d1
	retention := func(api.ChannelID) store.Retention {
		return store.Retention{Window: window, SegmentDuration: d}
	}
	dir := t.TempDir()
	node := func() (*store.Memory, *store.Spill, *timeline.InProcess) {
		spill, err := store.NewSpill(store.SpillOptions{Dir: dir, Retention: retention})
		if err != nil {
			t.Fatalf("NewSpill: %v", err)
		}
		if _, err := spill.ReclaimPreviousRuns([]api.ChannelID{"ch-a"}); err != nil {
			t.Fatalf("ReclaimPreviousRuns: %v", err)
		}
		events := timeline.New()
		t.Cleanup(func() { _ = events.Close() })
		return store.NewMemory(store.Options{WriteThrough: spill, Retention: retention}), spill, events
	}

	// The first process: Configuration 1 for thirty seconds, then a graceful
	// stop that seals its open pack.
	segments, spill, events := node()
	v := newInvariantViewer(t, segments, events, window)
	first := openPositionWriter(t, segments, events, 1, d1, sinkEpoch)
	stop := sinkEpoch.Add(30 * time.Second)
	for at := sinkEpoch.Add(time.Second); !at.After(stop); at = at.Add(time.Second) {
		first.writeThrough(t, at)
		v.view(at)
	}
	first.close()
	if _, err := spill.CommitOpenPacks(t.Context()); err != nil {
		t.Fatalf("CommitOpenPacks: %v", err)
	}

	// The second process, five seconds later: a new ring and an empty log over
	// the same volume. Configuration 1 resumes, its window reaching back over
	// the kept packs with the restart's own outage as a closed span, which is
	// what internal/channel's resumedWindow states for it.
	segments, _, events = node()
	v = newInvariantViewer(t, segments, events, window)
	restart := stop.Add(5 * time.Second)
	held, err := segments.CommittedPositions(api.TrackRef{Channel: "ch-a", ConfigID: 1, Track: "v720"})
	if err != nil || len(held) == 0 {
		t.Fatalf("the volume holds no committed position of Configuration 1 (%v): nothing to resume", err)
	}
	resumed := openResumedWriter(t, segments, events, d1, restart, held)
	reload := restart.Add(25 * time.Second)
	for at := restart.Add(time.Second); !at.After(reload); at = at.Add(time.Second) {
		resumed.writeThrough(t, at)
		v.view(at)
	}
	resumed.close()

	// The reload onto 4 s, run until the kept packs have left and a window more.
	d = d2
	second := openPositionWriter(t, segments, events, 2, d2, reload)
	for at := reload.Add(time.Second); !at.After(reload.Add(2*window + 30*time.Second)); at = at.Add(time.Second) {
		second.writeThrough(t, at)
		v.view(at)
	}
	v.finish(map[api.ConfigID]bool{1: false}) // the reload opens where the resumed run closed
}

// --- the rig a variant writes through ---------------------------------------

// positionWriter is one Configuration's output.Writer on v720, writing every
// position whose end the clock has passed.
type positionWriter struct {
	writer *output.Writer
	grid   api.GridConfig
	next   int64
}

// openPositionWriter opens a Configuration on d at an instant on its grid and
// records it beside the volume, as internal/channel's sink does.
func openPositionWriter(t *testing.T, segments *store.Memory, events *timeline.InProcess, id api.ConfigID,
	d time.Duration, at time.Time) *positionWriter {
	t.Helper()
	return openWriter(t, segments, events, id, d, at, at, output.Resumption{})
}

// openResumedWriter reopens Configuration 1 at restart over the positions the
// volume held: its anchor reaches back to the oldest of them, its watermark is
// the newest, and every position in between that the volume does not hold,
// with the restart's own outage, is a closed missing span.
func openResumedWriter(t *testing.T, segments *store.Memory, events *timeline.InProcess, d time.Duration,
	restart time.Time, held []int64) *positionWriter {
	t.Helper()

	grid := dchangeGrid(d)
	live := timing.SegmentAt(grid, restart)
	resumed := output.Resumption{PackagedThrough: map[api.TrackID]int64{"v720": held[len(held)-1]}}
	at := held[0]
	for _, position := range append(slices.Clone(held), live) {
		if position > at {
			resumed.Holes = append(resumed.Holes, output.Hole{Track: "v720", From: at, To: position})
		}
		at = position + 1
	}
	w := openWriter(t, segments, events, 1, d, timing.InstantOfSegment(grid, held[0]), restart, resumed)
	w.next = live
	return w
}

func openWriter(t *testing.T, segments *store.Memory, events *timeline.InProcess, id api.ConfigID,
	d time.Duration, anchor, opened time.Time, resumed output.Resumption) *positionWriter {
	t.Helper()

	grid := dchangeGrid(d)
	// The fixture's own parameter sets, so every document can state a codec.
	var sets api.ParamSets
	for _, unit := range readFixture(t) {
		if unit.track == "v720" && unit.paramSets != nil {
			sets = *unit.paramSets
			break
		}
	}
	writer, err := output.NewWriter(t.Context(), output.WriterOptions{
		Channel:     "ch-a",
		ConfigID:    id,
		Store:       segments,
		Timeline:    events,
		Checkpoints: events,
		Clock:       timing.NewScriptedClock(opened),
		Grid:        grid,
		Tracks:      []api.TrackID{"v720"},
		Inits: []output.Init{{
			Ref:  api.InitRef{Track: "v720", Version: 1, ParamSets: sets},
			Data: []byte(fmt.Sprintf("init-of-configuration-%d", id)),
		}},
		Classification: api.ClassificationPolicy{JudgeFrames: 1, DriftTolerance: time.Second, Debounce: 8},
		Anchor:         api.TimingAnchor{PTS: 0, At: anchor},
		Resumed:        resumed,
	})
	if err != nil {
		t.Fatalf("NewWriter for Configuration %d: %v", id, err)
	}
	t.Cleanup(func() { _ = writer.Close() })
	if err := segments.RecordConfiguration("ch-a", writer.Configuration()); err != nil {
		t.Fatalf("RecordConfiguration(%d): %v", id, err)
	}
	return &positionWriter{writer: writer, grid: grid, next: timing.SegmentAt(grid, opened)}
}

// writeThrough writes every position that ends at or before at.
func (w *positionWriter) writeThrough(t *testing.T, at time.Time) {
	t.Helper()
	for ; !timing.InstantOfSegment(w.grid, w.next+1).After(at); w.next++ {
		segment, err := w.writer.BeginSegment("v720", w.next)
		if err != nil {
			t.Fatalf("BeginSegment(%d): %v", w.next, err)
		}
		if err := segment.Append([]byte(fmt.Sprintf("segment-%d-bytes", w.next))); err != nil {
			t.Fatalf("Append(%d): %v", w.next, err)
		}
		if err := segment.Complete(); err != nil {
			t.Fatalf("Complete(%d): %v", w.next, err)
		}
	}
}

func (w *positionWriter) close() { _ = w.writer.Close() }

// dchangeGrid is the sink's grid on d: the video timescale, from the epoch.
func dchangeGrid(d time.Duration) api.GridConfig {
	return api.GridConfig{
		SegmentDuration:   int64(d/time.Second) * timing.VideoTimescale,
		Timescale:         timing.VideoTimescale,
		FrameRate:         api.Rational{Num: 25, Den: 1},
		AvailabilityStart: timing.Epoch(),
	}
}

// --- the invariants -----------------------------------------------------------

// invariantViewer renders every document at a sequence of view instants,
// holds it to I1–I3 through testsupport.Checker and to I4 itself.
type invariantViewer struct {
	t        *testing.T
	segments api.SegmentStore
	events   *timeline.InProcess
	checker  *testsupport.Checker

	successors []successor
	failures   map[string]int
	// retired counts, by Configuration, the listings read after a successor
	// took over from it.
	retired map[api.ConfigID]int
}

// successor is a Configuration that took over from another: when its row says
// it opened, and its grid.
type successor struct {
	config  api.ConfigID
	opened  time.Time
	grid    api.GridConfig
	checked bool
}

func newInvariantViewer(t *testing.T, segments api.SegmentStore, events *timeline.InProcess,
	window time.Duration) *invariantViewer {
	v := &invariantViewer{t: t, segments: segments, events: events, failures: map[string]int{},
		retired: map[api.ConfigID]int{}}
	v.checker = &testsupport.Checker{Base: "/channels/ch-a/", Window: window,
		Fail: func(invariant string, at time.Time, message string) { v.fail(invariant, at, "%s", message) }}
	return v
}

// fail reports one violation, the first ten of each invariant in full.
func (v *invariantViewer) fail(invariant string, at time.Time, format string, args ...any) {
	v.t.Helper()
	v.failures[invariant]++
	if v.failures[invariant] <= 10 {
		v.t.Errorf("%s at %s: %s", invariant, at.UTC().Format("15:04:05"), fmt.Sprintf(format, args...))
	}
}

// finish states how many violations each invariant had beyond the ones shown,
// and that every successor was checked at all. tails is every Configuration the
// run retires and whether its handover leaves it a tail (dev-721), so a run that
// stops reaching the case it exists for fails rather than checking less: each
// retired Configuration is listed and read after its successor opened, and the
// closed-Period sweep reads its tail where it has one and none where it has
// none.
func (v *invariantViewer) finish(tails map[api.ConfigID]bool) {
	v.t.Helper()
	for config, tailed := range tails {
		if v.retired[config] == 0 {
			v.t.Errorf("no view read a listing of Configuration %d after its successor opened, so nothing here "+
				"reached its retired Period", config)
		}
		switch read := v.checker.Tail[uint64(config)]; {
		case tailed && read == 0:
			v.t.Errorf("Configuration %d's handover is meant to leave it a tail, and the closed-Period sweep read "+
				"none: the rig no longer reaches dev-721's case", config)
		case !tailed && read > 0:
			v.t.Errorf("the closed-Period sweep read %d positions of a tail Configuration %d is stated to have none "+
				"of; restate the cell", read, config)
		}
	}
	for config := range v.retired {
		if _, stated := tails[config]; !stated {
			v.t.Errorf("Configuration %d was retired and the run states no tail for it", config)
		}
	}
	if v.checker.Listed == 0 {
		v.t.Errorf("no document listed any position at any view, so nothing here was checked")
	}
	if len(v.successors) == 0 {
		v.t.Errorf("I4: no Configuration took over from another, so nothing here changed anything")
	}
	for _, s := range v.successors {
		if !s.checked {
			v.t.Errorf("I4: no view came three of its d after Configuration %d opened", s.config)
		}
	}
	for _, invariant := range []string{"I1", "I2", "I3", "I4"} {
		if n := v.failures[invariant]; n > 10 {
			v.t.Errorf("%s: %d violations in all", invariant, n)
		}
	}
}

// asOf is the log as it stood at one instant: rows stamped after it had not
// been appended yet.
type asOf struct {
	*timeline.InProcess
	at time.Time
}

func (a asOf) QueryChannel(channel api.ChannelID, from, to time.Time) ([]api.TimelineEvent, error) {
	events, err := a.InProcess.QueryChannel(channel, from, to)
	var kept []api.TimelineEvent
	for _, event := range events {
		if !event.At().After(a.at) {
			kept = append(kept, event)
		}
	}
	return kept, err
}

// view renders every document at one instant and checks it.
func (v *invariantViewer) view(at time.Time) {
	v.t.Helper()

	logged, err := (asOf{v.events, at}).QueryChannel("ch-a", time.Time{}, time.Time{})
	if err != nil {
		v.t.Fatalf("QueryChannel: %v", err)
	}
	if _, err := api.TimingLockAt(logged, at); err != nil {
		return
	}
	v.noteSuccessors(logged)

	origin, err := output.NewOrigin(output.OriginOptions{
		Store:    v.segments,
		Timeline: asOf{v.events, at},
		Clock:    timing.NewScriptedClock(at),
		Window:   func(api.ChannelID) time.Duration { return v.checker.Window },
	})
	if err != nil {
		v.t.Fatalf("NewOrigin: %v", err)
	}
	request := func(path string) *httptest.ResponseRecorder {
		response := httptest.NewRecorder()
		origin.ServeHTTP(response, httptest.NewRequest(http.MethodGet, path, nil))
		return response
	}
	query := "?nowMS=" + strconv.FormatInt(at.UnixMilli(), 10)
	current := v.checker.Check(at, at, testsupport.Node{
		Get: func(path string) []byte {
			if response := request(path + query); response.Code == http.StatusOK {
				return response.Body.Bytes()
			}
			return nil
		},
		Status: func(path string) int { return request(path).Code },
		Missing: func() []testsupport.MissingSpan {
			var spans []testsupport.MissingSpan
			for _, event := range logged {
				if missing, ok := event.(api.SegmentsMissing); ok {
					spans = append(spans, testsupport.MissingSpan{Config: uint64(missing.ConfigID),
						Track: string(missing.Track), From: missing.From, To: missing.To})
				}
			}
			return spans
		},
		BelowOwnFloor: func(config uint64, track string, position int64) bool {
			floor, claimed := v.segments.RetainedFrom("ch-a", api.ConfigID(config))[api.TrackID(track)]
			return claimed && position < floor
		},
	})

	for l := range current {
		if slices.ContainsFunc(v.successors, func(s successor) bool {
			return uint64(s.config) > l.Config && !at.Before(s.opened)
		}) {
			v.retired[api.ConfigID(l.Config)]++
		}
	}

	// I4: a successor anchors near its restart and is listed within 3·d.
	for i := range v.successors {
		next := &v.successors[i]
		d := timing.SegmentDuration(next.grid)
		if next.checked || at.Before(next.opened.Add(3*d)) {
			continue
		}
		next.checked = true
		if anchored, found := timing.AnchoredAt(logged, next.config, next.grid); !found ||
			timing.InstantOfSegment(next.grid, anchored).Before(next.opened.Add(-d)) ||
			timing.InstantOfSegment(next.grid, anchored).After(next.opened.Add(2*d)) {
			v.fail("I4", at, "Configuration %d opened at %s and anchors at position %d (%s)", next.config,
				next.opened.UTC().Format("15:04:05"), anchored,
				timing.InstantOfSegment(next.grid, anchored).UTC().Format(time.RFC3339))
		}
		for _, document := range []string{"timeline.mpd", "v720.m3u8"} {
			if !slices.ContainsFunc(listedBy(current), func(l testsupport.Listing) bool {
				return l.Document == document && l.Config == uint64(next.config)
			}) {
				v.fail("I4", at, "%s lists no segment of Configuration %d, %s after it opened",
					document, next.config, at.Sub(next.opened))
			}
		}
	}
}

// listedBy is a view's listings as a slice.
func listedBy(current map[testsupport.Listing]bool) []testsupport.Listing {
	out := make([]testsupport.Listing, 0, len(current))
	for l := range current {
		out = append(out, l)
	}
	return out
}

// noteSuccessors records every Configuration the log opened after its first.
func (v *invariantViewer) noteSuccessors(logged []api.TimelineEvent) {
	seen := map[api.ConfigID]bool{}
	for _, s := range v.successors {
		seen[s.config] = true
	}
	first := true
	for _, event := range logged {
		opened, ok := event.(api.ConfigurationOpened)
		if !ok {
			continue
		}
		if first {
			first = false
			seen[opened.ConfigID] = true
			continue
		}
		if !seen[opened.ConfigID] {
			seen[opened.ConfigID] = true
			v.successors = append(v.successors, successor{config: opened.ConfigID, opened: opened.Opened,
				grid: opened.Grid})
		}
	}
}
