package channel

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/mp4ff/mp4"

	_ "github.com/Eyevinn/open-origin/internal/dash" // registers the DASH renderer
	_ "github.com/Eyevinn/open-origin/internal/hls"  // registers both HLS renderers

	"github.com/Eyevinn/open-origin/internal/iframe"
	"github.com/Eyevinn/open-origin/internal/output"
	"github.com/Eyevinn/open-origin/internal/store"
	"github.com/Eyevinn/open-origin/internal/testgolden"
	"github.com/Eyevinn/open-origin/internal/testsupport"
	"github.com/Eyevinn/open-origin/internal/timeline"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// This is the trunk's golden surface: real units in, segments in the store and
// boundary events on the timeline out, under a scripted clock and bracketed by the
// goroutine-leak check.
//
// It is the write half of what internal/hub's null-pipeline trace used to pin.
// That fixture moved here with the write chain, because the hub supervises a
// channel and no longer opens one — and a timeline golden in a package that opens
// no Configuration would be pinning behaviour that lives somewhere else.

// sinkEpoch is the wall clock the fixture's units arrive on. It is a grid boundary,
// so the segment numbers in the goldens are the arithmetic and not the snap.
var sinkEpoch = time.Date(2026, time.August, 14, 11, 0, 0, 0, time.UTC)

// TestASinkWithNoSegmentDurationIsRefused is #2675: every channel a stage is
// built for has a d, so a sink built without one is a caller's mistake, and it
// is refused rather than run on a d the channel never declared.
func TestASinkWithNoSegmentDurationIsRefused(t *testing.T) {
	for _, d := range []time.Duration{0, -time.Second} {
		func() {
			defer func() {
				if got := fmt.Sprint(recover()); !strings.Contains(got, "segment duration must be positive") {
					t.Errorf("a sink on d %s panicked with %q, want the refusal of a d that is not positive", d, got)
				}
			}()
			NewSink(SinkOptions{SegmentDuration: d})
		}()
	}
}

func TestTheTrunkWritesSegmentsAndBoundaryEvents(t *testing.T) {
	baseline := goroutineBaseline(t)

	written := runTrunk(t)

	testgolden.Assert(t, "timeline", renderTimeline(t, written.events, "ch-a"))
	testgolden.Assert(t, "segments", renderSegments(t, written))

	assertNoGoroutineGrowth(t, baseline)
}

// TestTheTrunkProducesPlayableBytes commits what a player is actually handed: the
// two init segments, one media segment of each track, and the MPD that addresses
// them.
//
// These are goldens for the ordinary reason — a change nobody meant to make shows up
// as a diff — but they are also the artifacts the manual conformance step runs. They
// are real media: the payloads came off the committed capture, so the segments decode
// and the MPD is the document the origin serves for them. Laid out under the paths
// the MPD names, this directory is a playable channel with no process running, which
// is the whole of ARC-3's claim about the read side made concrete.
func TestTheTrunkProducesPlayableBytes(t *testing.T) {
	t.Parallel()
	written := runTrunk(t)

	origin, err := output.NewOrigin(output.OriginOptions{
		Store:    written.segments,
		Timeline: written.events,
		Clock:    timing.NewScriptedClock(sinkEpoch),
		Window:   func(api.ChannelID) time.Duration { return 60 * time.Second },
	})
	if err != nil {
		t.Fatalf("NewOrigin: %v", err)
	}

	// A frozen view instant six seconds in: the capture is six seconds long, so this
	// is the live edge of everything it produced (OUT-6).
	manifest := fetch(t, origin, "/channels/ch-a/dash/manifest.mpd?nowMS="+
		decimal(sinkEpoch.Add(6*time.Second).UnixMilli()))
	testgolden.Assert(t, "manifest.mpd", manifest)

	first := sinkEpoch.Unix() / 2
	for _, track := range []api.TrackID{"a-main", "v720"} {
		testgolden.Assert(t, string(track)+"-init.mp4",
			fetch(t, origin, "/channels/ch-a/1/"+string(track)+"/init-1.mp4"))
		testgolden.Assert(t, string(track)+"-segment.m4s",
			fetch(t, origin, "/channels/ch-a/1/"+string(track)+"/"+decimal(first)+".m4s"))
	}
}

// TestTheConfigurationIsOpenedFromWhatTheStreamSaid: no generation exists before the
// stream has described itself, which is what retires M0's placeholder empty grid.
func TestTheConfigurationIsOpenedFromWhatTheStreamSaid(t *testing.T) {
	t.Parallel()
	written := runTrunk(t)

	lock, err := api.TimingLockAt(written.timelineEvents(t), sinkEpoch.Add(time.Hour))
	if err != nil {
		t.Fatalf("projecting the channel's timeline: %v", err)
	}

	if got, want := lock.ConfigID, api.ConfigID(1); got != want {
		t.Errorf("the first Configuration is %d, want %d", got, want)
	}
	if got, want := lock.Grid.Timescale, timing.VideoTimescale; got != want {
		t.Errorf("the published grid's timescale is %d, want TIME-2's %d", got, want)
	}
	if got, want := lock.Grid.FrameRate, (api.Rational{Num: 25, Den: 1}); got != want {
		t.Errorf("the published rate is %d/%d, want the capture's %d/%d",
			got.Num, got.Den, want.Num, want.Den)
	}
	if !lock.Grid.AvailabilityStart.Equal(timing.Epoch()) {
		t.Errorf("availabilityStartTime is %s, want the immutable grid origin %s",
			lock.Grid.AvailabilityStart, timing.Epoch())
	}
	// Three inits for two declared tracks: the capture's video and audio, plus
	// the I-frame track the packager derives from the video one (PKG-12, AD-3).
	// It is announced here and nowhere else — ConfigurationOpened.Tracks stays
	// the operator's set — because Inits is what the origin narrows by the
	// {track} path parameter and what both renderers read.
	if got, want := len(lock.Inits), 3; got != want {
		t.Errorf("the Configuration carries %d inits, want %d", got, want)
	}
	derived := 0
	for _, ref := range lock.Inits {
		if _, kind := iframe.ParentOf(ref.Track); kind == iframe.KindIFrame {
			derived++
		}
	}
	if derived != 1 {
		t.Errorf("the Configuration carries %d derived tracks, want one per video rendition (1)", derived)
	}
	if got, want := len(lock.Tracks), 2; got != want {
		t.Errorf("the Configuration states %d tracks, want the %d an operator declared", got, want)
	}

	// The inits are announced in a stable order, because a follower replays them
	// and a manifest is rendered from them (HA-4).
	for i := 1; i < len(lock.Inits); i++ {
		if lock.Inits[i-1].Track > lock.Inits[i].Track {
			t.Errorf("the inits are not sorted by track: %s before %s",
				lock.Inits[i-1].Track, lock.Inits[i].Track)
		}
	}
}

// TestTheInitSegmentsAreStoredBeforeTheyAreAnnounced: an announced init a client
// cannot fetch is a manifest promising bytes that are not there.
func TestTheInitSegmentsAreStoredBeforeTheyAreAnnounced(t *testing.T) {
	t.Parallel()
	written := runTrunk(t)

	for _, ref := range written.inits(t) {
		data, err := written.segments.ReadInit(api.TrackRef{
			Channel:  "ch-a",
			ConfigID: 1,
			Track:    ref.Track,
		}, ref.Version)
		if err != nil {
			t.Errorf("the announced init for %s v%d is not in the store: %v", ref.Track, ref.Version, err)
			continue
		}
		if len(data) == 0 {
			t.Errorf("the init for %s is empty", ref.Track)
		}
	}
}

// TestARestartReusesTheConfigurationRatherThanMintingOne is ADR-0004's rule: two
// runs of content that differ only by an outage between them share one
// Configuration. Minting a new one on every start would put a new grid namespace,
// a new init and a new DASH Period in front of every player for a two-second
// supervisor blip.
func TestARestartReusesTheConfigurationRatherThanMintingOne(t *testing.T) {
	t.Parallel()
	segments := store.NewMemory(store.Options{})
	events := timeline.New()
	defer func() { _ = events.Close() }()

	first := runTrunkOn(t, segments, events, sinkEpoch)
	if got := first.ConfigID(); got != 1 {
		t.Fatalf("the first run wrote under Configuration %d, want 1", got)
	}

	// The second run sees the same stream: the same grid, the same track set, the
	// same inits. The store's monotonic cursor is what keeps it from rewriting the
	// first run's numbers, so reusing the namespace is safe as well as correct.
	second := runTrunkOn(t, segments, events, sinkEpoch.Add(20*time.Second))
	if got := second.ConfigID(); got != 1 {
		t.Errorf("a restart wrote under Configuration %d, want the same 1 (ADR-0004)", got)
	}

	configurations := 0
	for _, event := range publishedBy(t, events, "ch-a") {
		if _, opened := event.(api.ConfigurationOpened); opened {
			configurations++
		}
	}
	if configurations != 2 {
		t.Errorf("the log holds %d ConfigurationOpened rows, want 2 — one per run, both naming 1",
			configurations)
	}
}

// TestASegmentNumberNeverRegressesAcrossARestart: the store's monotonic cursor is
// the enforcement, and this is the test that it is never asked to refuse anything.
func TestASegmentNumberNeverRegressesAcrossARestart(t *testing.T) {
	t.Parallel()
	segments := store.NewMemory(store.Options{})
	events := timeline.New()
	defer func() { _ = events.Close() }()

	runTrunkOn(t, segments, events, sinkEpoch)
	// Twenty seconds later the grid has moved on by ten segments, so the resumed
	// run's numbers are strictly above the first run's.
	runTrunkOn(t, segments, events, sinkEpoch.Add(20*time.Second))

	numbers := segments.SegmentNumbers(api.TrackRef{Channel: "ch-a", ConfigID: 1, Track: "v720"})
	if len(numbers) < 4 {
		t.Fatalf("the two runs produced %d segments, want at least 4", len(numbers))
	}
	for i := 1; i < len(numbers); i++ {
		if numbers[i] <= numbers[i-1] {
			t.Errorf("segment %d follows %d", numbers[i], numbers[i-1])
		}
	}
}

// TestAFencedWriterIsADemotionAndNotAFault: a stale term says another writer holds
// this channel, so the sink returns it as-is for the supervisor to recognize.
// Retrying it with backoff would be a node arguing with the fence.
func TestAFencedWriterIsADemotionAndNotAFault(t *testing.T) {
	t.Parallel()
	segments := store.NewMemory(store.Options{})
	events := timeline.New()
	defer func() { _ = events.Close() }()

	// A newer term takes the channel before this writer opens.
	held, err := segments.OpenWrite(t.Context(), api.WriteScope{Channel: "ch-a", ConfigID: 1, Term: 9})
	if err != nil {
		t.Fatalf("taking the channel at term 9: %v", err)
	}
	defer func() { _ = held.Close() }()

	sink := NewSink(sinkOptions(segments, events, sinkEpoch))
	source := syntheticSource(readFixture(t), sinkEpoch)

	media, _, err := source(t.Context())
	if err != nil {
		t.Fatalf("starting the synthetic source: %v", err)
	}

	drainErr := sink.Drain(t.Context(), media, nil)
	if !errors.Is(drainErr, api.ErrStaleTerm) {
		t.Errorf("Drain returned %v, want it to carry api.ErrStaleTerm", drainErr)
	}
}

// TestAChannelWithNoDeclaredTracksDrains: a Configuration is a track set, and an
// empty one is not one. It is the state of a node being set up rather than a fault,
// and what makes it visible is that channel_state never leaves STOPPED.
func TestAChannelWithNoDeclaredTracksDrains(t *testing.T) {
	t.Parallel()
	segments := store.NewMemory(store.Options{})
	events := timeline.New()
	defer func() { _ = events.Close() }()

	options := sinkOptions(segments, events, sinkEpoch)
	options.Tracks = nil
	sink := NewSink(options)

	source := syntheticSource(readFixture(t), sinkEpoch)
	media, _, err := source(t.Context())
	if err != nil {
		t.Fatalf("starting the synthetic source: %v", err)
	}

	if err := sink.Drain(t.Context(), media, nil); err != nil {
		t.Errorf("Drain: %v", err)
	}
	if got := sink.ConfigID(); got != 0 {
		t.Errorf("a channel with no tracks opened Configuration %d", got)
	}
	if published := publishedBy(t, events, "ch-a"); len(published) != 0 {
		t.Errorf("a channel with no tracks recorded %d timeline events", len(published))
	}
}

// --- fixtures -------------------------------------------------------------

// trunkRun is what one pass of the trunk left behind.
type trunkRun struct {
	sink     *Sink
	segments *store.Memory
	events   *timeline.InProcess
}

func (r trunkRun) ConfigID() api.ConfigID { return r.sink.ConfigID() }

func (r trunkRun) timelineEvents(t *testing.T) []api.TimelineEvent {
	t.Helper()
	events, err := r.events.QueryChannel("ch-a", time.Time{}, time.Time{})
	if err != nil {
		t.Fatalf("QueryChannel: %v", err)
	}
	return events
}

// grid is the Configuration's grid as the log published it, rebuilt so a test can do
// the same arithmetic the packager did.
func (r trunkRun) grid(t *testing.T) timing.Grid {
	t.Helper()

	lock, err := api.TimingLockAt(r.timelineEvents(t), sinkEpoch.Add(time.Hour))
	if err != nil {
		t.Fatalf("projecting the channel's timeline: %v", err)
	}
	grid, err := timing.NewGrid(lock.Grid, 500*time.Millisecond)
	if err != nil {
		t.Fatalf("rebuilding the published grid: %v", err)
	}
	return grid
}

// timescale is the media timescale a track's samples are counted in.
func (r trunkRun) timescale(track api.TrackID) int64 {
	for _, declared := range declaredFixtureTracks() {
		if declared.id == track {
			return declared.timescale
		}
	}
	return timing.VideoTimescale
}

// boxTiming reads a segment's declared start and its total sample duration back out
// of the bytes, which is what a conformance tool reads.
func boxTiming(t *testing.T, body []byte) (tfdt, duration uint64) {
	t.Helper()

	parsed, err := mp4.DecodeFile(bytes.NewReader(body))
	if err != nil {
		t.Fatalf("re-parsing a stored segment: %v", err)
	}
	if len(parsed.Segments) != 1 || len(parsed.Segments[0].Fragments) == 0 {
		t.Fatalf("a stored segment parsed as %d segments", len(parsed.Segments))
	}

	tfdt = parsed.Segments[0].Fragments[0].Moof.Traf.Tfdt.BaseMediaDecodeTime()
	for _, fragment := range parsed.Segments[0].Fragments {
		for _, sample := range fragment.Moof.Traf.Trun.Samples {
			duration += uint64(sample.Dur)
		}
	}
	return tfdt, duration
}

func (r trunkRun) inits(t *testing.T) []api.InitRef {
	t.Helper()
	lock, err := api.TimingLockAt(r.timelineEvents(t), sinkEpoch.Add(time.Hour))
	if err != nil {
		t.Fatalf("projecting the channel's timeline: %v", err)
	}
	return lock.Inits
}

// runTrunk runs the fixture through a fresh store and timeline.
func runTrunk(t *testing.T) trunkRun {
	t.Helper()

	segments := store.NewMemory(store.Options{})
	events := timeline.New()
	t.Cleanup(func() { _ = events.Close() })

	return runTrunkOn(t, segments, events, sinkEpoch)
}

// runTrunkOn runs the fixture through the given store and timeline, anchored at
// base.
func runTrunkOn(t *testing.T, segments *store.Memory, events *timeline.InProcess, base time.Time) trunkRun {
	t.Helper()

	sink := NewSink(sinkOptions(segments, events, base))
	source := syntheticSource(readFixture(t), base)

	media, sourceEvents, err := source(t.Context())
	if err != nil {
		t.Fatalf("starting the synthetic source: %v", err)
	}
	// The source owns both channels and closes both; draining the events keeps the
	// goroutine-leak bracket honest about who is still running.
	go func() {
		for range sourceEvents {
		}
	}()

	if err := sink.Drain(t.Context(), media, nil); err != nil {
		t.Fatalf("Drain: %v", err)
	}
	return trunkRun{sink: sink, segments: segments, events: events}
}

// sinkOptions is the declaration examples/single-track.cue makes, as the sink takes
// it. The clock is scripted and never advanced: the boundary events are stamped at
// one instant, so the goldens are a function of the units rather than of how long
// the test took.
func sinkOptions(segments *store.Memory, events *timeline.InProcess, at time.Time) SinkOptions {
	return SinkOptions{
		Channel:         "ch-a",
		Store:           segments,
		Timeline:        events,
		Clock:           timing.NewScriptedClock(at),
		Tracks:          declaredFixtureTracks(),
		SegmentDuration: 2 * time.Second,
		ChunkDuration:   500 * time.Millisecond,
		Window:          60 * time.Second,
		Classification:  api.ClassificationPolicy{JudgeFrames: 1, DriftTolerance: time.Second, Debounce: 8},
	}
}

// renderTimeline turns the log into the readable text the golden pins. It goes
// through the package's own codec rather than through %+v, so a change to the wire
// format an external adapter depends on breaks this fixture too.
//
// It reads the log the way the origin does, by channel: QueryChannel matches on
// the scope the sink attached, so a row reaching this rendering is a row that
// was attributed to the channel named here — which is what printing the name
// beside each event claims.
func renderTimeline(t *testing.T, events *timeline.InProcess, channel api.ChannelID) []byte {
	t.Helper()

	var out strings.Builder
	for _, event := range publishedBy(t, events, channel) {
		eventType, payload, err := api.MarshalEvent(event)
		if err != nil {
			t.Fatalf("MarshalEvent(%T): %v", event, err)
		}
		fmt.Fprintf(&out, "%s %s %s %s %s\n",
			event.At().UTC().Format(time.RFC3339),
			channel,
			api.KindOf(eventType), eventType, payload)
	}
	return []byte(out.String())
}

// publishedBy is every event this channel put on the log, in the order it
// appended them.
func publishedBy(t *testing.T, events *timeline.InProcess, channel api.ChannelID) []api.TimelineEvent {
	t.Helper()

	published, err := events.QueryChannel(channel, time.Time{}, time.Time{})
	if err != nil {
		t.Fatalf("QueryChannel(%q): %v", channel, err)
	}
	return published
}

// renderSegments lists what reached the store: which segments, how many bytes, and
// whether they were completed.
func renderSegments(t *testing.T, run trunkRun) []byte {
	t.Helper()

	var out strings.Builder
	out.WriteString("# what the trunk wrote, per track\n")
	out.WriteString("#\n")
	out.WriteString("# tfdt is pinned beside the byte count because the two together are the whole\n")
	out.WriteString("# claim: each segment declares the decode time of the sample that opens it, so\n")
	out.WriteString("# tfdt(N+1) is tfdt(N) plus the durations between them. Video lands on d·N\n")
	out.WriteString("# exactly (an IDR on every boundary); audio does not, and must not pretend to.\n")
	out.WriteString("#\n")
	out.WriteString("# v720-iframe is PKG-12's derived track: one sample per position, so its byte\n")
	out.WriteString("# count is a picture rather than a position and its tfdt is its parent's.\n")
	out.WriteString("# track    segment  bytes    tfdt  gridStart\n")

	for _, track := range []api.TrackID{"a-main", "v720", "v720-iframe"} {
		ref := api.TrackRef{Channel: "ch-a", ConfigID: run.sink.ConfigID(), Track: track}

		type stored struct {
			number int64
			length int64
		}
		var found []stored
		for _, number := range run.segments.SegmentNumbers(ref) {
			_, size, err := run.segments.Read(ref, number)
			if err != nil {
				t.Fatalf("Read(%s/%d): %v", track, number, err)
			}
			found = append(found, stored{number: number, length: size})
		}

		trackGrid, err := run.grid(t).Track(run.timescale(track))
		if err != nil {
			t.Fatalf("the grid for %s: %v", track, err)
		}

		var previous uint64
		for i, segment := range found {
			body := make([]byte, segment.length)
			reader, _, readErr := run.segments.Read(ref, segment.number)
			if readErr != nil {
				t.Fatalf("reading %s segment %d: %v", track, segment.number, readErr)
			}
			if _, err := reader.ReadAt(body, 0); err != nil && !errors.Is(err, io.EOF) {
				t.Fatalf("reading %s segment %d: %v", track, segment.number, err)
			}

			tfdt, duration := boxTiming(t, body)
			fmt.Fprintf(&out, "%-8s %9d %6d %15d %10d\n",
				track, segment.number, segment.length, tfdt,
				trackGrid.PresentationStart(segment.number))

			// The identity a player uses to know a segment continues the one before
			// it. It is asserted here rather than only in the packager's own tests
			// because this is the path with a real anchor and real timestamps on it.
			if i > 0 && tfdt != previous {
				t.Errorf("%s segment %d declares tfdt %d, but the previous segment ended at %d",
					track, segment.number, tfdt, previous)
			}
			previous = tfdt + duration
		}
	}
	return []byte(out.String())
}

// fetch performs one request against the origin and returns the body, failing on
// anything but a 200 — these are the paths the manifest names, so a 404 is the test
// finding a broken reference rather than a case to handle.
func fetch(t *testing.T, origin *output.Origin, path string) []byte {
	t.Helper()

	request := httptest.NewRequest(http.MethodGet, path, nil)
	response := httptest.NewRecorder()
	origin.ServeHTTP(response, request)

	if response.Code != http.StatusOK {
		t.Fatalf("GET %s = %d: %s", path, response.Code, response.Body)
	}
	return response.Body.Bytes()
}

// decimal renders an int64 the one way this file renders one.
func decimal(v int64) string { return strconv.FormatInt(v, 10) }

// goroutineBaseline and assertNoGoroutineGrowth bracket the scenario tests, so the
// stages the sink composes — the anchoring goroutine above all — are held to
// account for exiting when their input closes.
//
// Both now delegate to internal/testsupport, which holds this same settle
// logic once for this package, internal/hub and internal/ingest — internal/hub
// imports internal/ingest, so a helper declared in either package's test
// files could not travel to the other without an import cycle in the test
// binary, and internal/testsupport imports nothing from this module so it can
// sit above all three. This package sets StableSamples above 1, selecting the
// stricter "N consecutive equal readings" settle rule rather than the default
// non-increase one: the sink composes the most stages of any package here —
// the anchor plus every renderer plus the origin — which is the concrete case
// where a single non-increasing reading could land on a plateau mid-unwind
// rather than at the true resting count.
var goroutineOptions = testsupport.GoroutineOptions{
	SettleWindow:  2 * time.Second,
	PollInterval:  10 * time.Millisecond,
	StableSamples: 3,
	LeakMessage:   "a sink stage outliving the scenario that composed it — the anchoring goroutine above all — is the leak this check exists to catch",
}

func goroutineBaseline(t *testing.T) int {
	t.Helper()
	return settledGoroutines(t)
}

func assertNoGoroutineGrowth(t *testing.T, baseline int) {
	t.Helper()
	testsupport.AssertNoGoroutineGrowth(t, baseline, goroutineOptions)
}

// settledGoroutines polls until the count stops moving, so a goroutine that is on
// its way out is not counted as a leak.
func settledGoroutines(t *testing.T) int {
	t.Helper()
	return testsupport.SettledGoroutineCount(t, goroutineOptions)
}
