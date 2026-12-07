package output

import (
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Eyevinn/dash-mpd/mpd"

	"github.com/Eyevinn/open-origin/internal/store"
	"github.com/Eyevinn/open-origin/internal/timeline"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// eviction_test.go asserts the two halves of window against each other on a node
// whose ring is the only tier. This file asserts the same property one tier down,
// where it does not hold for free: a disk tier that refused a pack holds less than
// window says, and the manifest has to follow the tier rather than the knob.
//
// The measurement this file exists to close is section 3 of
// 21-manual-verification-spill-and-window.md: a segdirQuota at 20% of the
// projected window produced 30 of 59 advertised positions returning 404, in
// steady state, with the channel running, health ok, the quota honoured to the
// byte, every refusal counted, and zero WARN and zero ERROR in the whole run.
//
// internal/store's retention_test.go (same basename) proves the floor itself —
// that RetainedFrom agrees with which bytes the store actually evicted;
// internal/dash's and internal/hls's prove the same field in the MPD and media
// playlist renderers. This file is the wiring between them: that the origin
// actually reads the floor off the store it was handed rather than silently
// falling back to the configured window.

// The origin reads the floor off the same store it reads bytes from, so a store
// that answered no floor would come out as a silent fallback to the configured
// window rather than as a build failure — which is the failure this whole file is
// about, arriving through the wiring instead of through the arithmetic. This is
// the assertion that makes it fail by name.
var _ api.SegmentStore = (*store.Memory)(nil)

// spillWindow is four partitions of depth plus the janitor's margin: resident is
// ceil(40s/10s)+1 = 5 partitions, and the ring keeps the hot tail of 2, so three
// partitions of the advertised window live only on disk. That gap is what a
// refusal takes away.
const spillWindow = 40 * time.Second

// spillQuota is deliberately below what spillWindow needs, which is the
// misconfiguration the live run made by hand. One segment is 24 bytes here, 52
// behind its 28-byte marker, and a committed pack is 436 (5 segments, a free box
// holding a fixed-width index and the footer, and an mfra with no entries, since
// the segments are not MP4), so this holds two packs where the window asks for
// five.
const spillQuota = 874

// countingReporter is store.Reporter, hand-written, recording only the one
// series an assertion here reads. All eight methods are implemented because the
// interface has eight: a test that cares about one still has to satisfy it, which
// is the compile-time drift check Decision 6 buys.
type countingReporter struct {
	mu      sync.Mutex
	refused []int64
}

func (r *countingReporter) PartitionEvicted(api.TrackRef, int64, int)   {}
func (r *countingReporter) Resident(api.TrackRef, int)                  {}
func (r *countingReporter) HeldByCommit(api.TrackRef, int)              {}
func (r *countingReporter) TimeShiftDepth(api.ChannelID, time.Duration) {}
func (r *countingReporter) SpillResident(api.TrackRef, int64)           {}
func (r *countingReporter) PackWritten(api.TrackRef, int64, int64)      {}
func (r *countingReporter) SpillReadFailed(api.TrackRef)                {}
func (r *countingReporter) Released(api.TrackRef)                       {}

func (r *countingReporter) PackRefused(_ api.TrackRef, partition int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.refused = append(r.refused, partition)
}

func (r *countingReporter) refusals() []int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]int64(nil), r.refused...)
}

// spillingFixture is evictingFixture with a disk tier under the ring and a quota
// too small to hold the window, wired the way a composition root wires it: the
// *store.Spill goes in as WriteThrough and the Durable half comes with it
// (Decision 12).
func spillingFixture(t *testing.T, segments int64) (*Origin, *countingReporter) {
	t.Helper()

	memStore, events, reporter := spilledChannel(t, segments)
	origin, err := NewOrigin(OriginOptions{
		Store:    memStore,
		Timeline: events,
		Clock:    timing.NewScriptedClock(originEpoch),
		Window:   func(api.ChannelID) time.Duration { return spillWindow },
	})
	if err != nil {
		t.Fatalf("NewOrigin: %v", err)
	}
	return origin, reporter
}

// spilledChannel is spillingFixture's store and log, before an origin is put
// over them: Configuration 1 on v720 at d = 2 s, segments positions written
// from firstSegment under the refusing quota.
func spilledChannel(t *testing.T, segments int64) (*store.Memory, *timeline.InProcess, *countingReporter) {
	t.Helper()
	memStore, _, _, events, reporter := spilledRun(t, segments)
	return memStore, events, reporter
}

// spilledRun is spilledChannel with its spill tier and its writer as well.
func spilledRun(t *testing.T, segments int64) (*store.Memory, *store.Spill, *Writer, *timeline.InProcess,
	*countingReporter) {
	t.Helper()

	const d = 2 * time.Second
	retention := func(api.ChannelID) store.Retention {
		return store.Retention{Window: spillWindow, SegmentDuration: d}
	}
	reporter := &countingReporter{}
	spill, err := store.NewSpill(store.SpillOptions{
		Dir:       t.TempDir(),
		Quota:     spillQuota,
		Retention: retention,
		Reporter:  reporter,
	})
	if err != nil {
		t.Fatalf("NewSpill: %v", err)
	}
	memStore := store.NewMemory(store.Options{
		WriteThrough: spill,
		Retention:    retention,
		Reporter:     reporter,
	})

	events := timeline.New()
	t.Cleanup(func() { _ = events.Close() })

	writer, err := NewWriter(t.Context(), WriterOptions{
		Channel:     "ch-a",
		ConfigID:    1,
		Store:       memStore,
		Timeline:    events,
		Checkpoints: events,
		Clock:       timing.NewScriptedClock(originEpoch),
		Grid: api.GridConfig{
			SegmentDuration:   2 * timing.VideoTimescale,
			Timescale:         timing.VideoTimescale,
			FrameRate:         api.Rational{Num: 25, Den: 1},
			AvailabilityStart: timing.Epoch(),
		},
		Tracks: []api.TrackID{"v720"},
		Inits: []Init{{
			Ref:  api.InitRef{Track: "v720", Version: 1, ParamSets: videoParamSets},
			Data: []byte("video-init-bytes"),
		}},
		Classification: api.ClassificationPolicy{DriftTolerance: time.Second, Debounce: 8},
		Anchor:         api.TimingAnchor{PTS: 0, At: originEpoch},
	})
	if err != nil {
		t.Fatalf("NewWriter: %v", err)
	}
	t.Cleanup(func() { _ = writer.Close() })

	for i := range segments {
		segment, beginErr := writer.BeginSegment("v720", firstSegment+i)
		if beginErr != nil {
			t.Fatalf("BeginSegment(%d): %v", firstSegment+i, beginErr)
		}
		if err = segment.Append([]byte(fmt.Sprintf("segment-%d-bytes", firstSegment+i))); err != nil {
			t.Fatalf("Append(%d): %v", firstSegment+i, err)
		}
		if err = segment.Complete(); err != nil {
			t.Fatalf("Complete(%d) = %v, want nil — a full volume must not stop a channel packaging",
				firstSegment+i, err)
		}
		// A node's commits land within the partition after their roll; here the
		// whole run takes microseconds, so an evicted pack's quota would still be
		// in flight when the next pack asks for room, and which packs are refused
		// would follow the scheduler (#2304). Settle gives each segment the time
		// a real partition would.
		spill.Settle()
	}
	return memStore, spill, writer, events, reporter
}

// TestEverySegmentTheWindowListsSurvivesARefusedPack is the defect in miniature.
//
// It is asserted by fetching every listed position rather than by comparing two
// depths, for eviction_test.go's reason and one more: a depth comparison would
// pass just as happily over a node whose tier never refused anything, which is
// precisely the node the live run was not.
func TestEverySegmentTheWindowListsSurvivesARefusedPack(t *testing.T) {
	// 40 segments is 80s of media over eight 10s partitions — long enough for
	// the quota to fill, for the janitor to start unlinking behind it, and for
	// the hot tail to move well past whatever the quota refused.
	const written = 40
	origin, reporter := spillingFixture(t, written)
	viewAt := originEpoch.Add(written * 2 * time.Second)

	// The fixture is only evidence if the quota actually refused something. A
	// green run over a tier that never refused a pack asserts nothing at all.
	if refused := reporter.refusals(); len(refused) == 0 {
		t.Fatal("no pack was refused: the quota is not below the window, so this fixture tests nothing")
	}

	body, response := get(t, origin, "/channels/ch-a/hls/v720.m3u8?nowMS="+millis(viewAt))
	if response.Code != http.StatusOK {
		t.Fatalf("GET v720.m3u8 = %d: %s", response.Code, body)
	}

	listed := listedSegments(string(body))
	if len(listed) == 0 {
		t.Fatalf("the playlist lists nothing at all:\n%s", body)
	}

	var bare int
	for _, seg := range listed {
		uri := fmt.Sprintf("/channels/ch-a/1/v720/%d.m4s", seg)
		if _, segment := get(t, origin, uri); segment.Code != http.StatusOK {
			bare++
			t.Errorf("GET %s = %d, want 200 — the window advertises a position a refused pack never held",
				uri, segment.Code)
		}
	}
	if bare > 0 {
		t.Logf("%d of %d advertised positions are bare 404s", bare, len(listed))
	}

	// The other half, and the one that keeps the assertion above from being
	// satisfiable by advertising nothing: the depth really did shrink, so the
	// oldest position window alone would have listed is gone. A manifest that
	// listed it would be the defect; a manifest that lists nothing would be a
	// different one.
	oldest := firstSegment + written - int64(spillWindow/(2*time.Second))
	uri := fmt.Sprintf("/channels/ch-a/1/v720/%d.m4s", oldest)
	if _, segment := get(t, origin, uri); segment.Code != http.StatusNotFound {
		t.Errorf("GET %s = %d, want 404 — the quota never cost this fixture any depth", uri, segment.Code)
	}
	if listed[0] <= oldest {
		t.Errorf("the playlist starts at %d, which is at or below the position window alone would ask "+
			"for (%d) — the advertised depth is still following the knob rather than the tier",
			listed[0], oldest)
	}

	// The MPD says the same thing as a number rather than by listing, because
	// that is the only thing a $Number$ client reads to decide how far back it
	// may seek. The two documents describe one node and must not disagree.
	mpd, response := get(t, origin, "/channels/ch-a/dash/manifest.mpd?nowMS="+millis(viewAt))
	if response.Code != http.StatusOK {
		t.Fatalf("GET manifest.mpd = %d: %s", response.Code, mpd)
	}
	if strings.Contains(string(mpd), `timeShiftBufferDepth="PT40S"`) {
		t.Errorf("the MPD still advertises the configured PT40S over a node holding less:\n%s", mpd)
	}
	// PT30S is 30s in the one spelling the renderer produces; asserting the
	// literal rather than reformatting a duration keeps this a statement about
	// the document a client parses, which is eviction_test.go's rule. The
	// playlist length is asserted beside it so the two documents cannot drift
	// apart silently: 15 positions at d = 2s is the same 30 seconds.
	if want := `timeShiftBufferDepth="PT30S"`; !strings.Contains(string(mpd), want) {
		t.Errorf("the MPD does not carry %s:\n%s", want, mpd)
	}
	if got, want := len(listed), 15; got != want {
		t.Errorf("the playlist lists %d positions where the MPD advertises %d — the two documents "+
			"describe one node and disagree about it", got, want)
	}
}

// TestARingOnlyOriginStillAdvertisesTheWholeWindow is the direction the fix must
// not get wrong. A store that is not a local tier — a view service over an
// archive, a test double — claims no floor at all, and every renderer falls back
// to the window it was configured with. The origin resolves the floor by a type
// assertion, so this is also the assertion that the fallback is a fallback and
// not a nil dereference.
func TestARingOnlyOriginStillAdvertisesTheWholeWindow(t *testing.T) {
	const written = 45
	withTier, _ := evictingFixture(t, written)
	viewAt := originEpoch.Add(written * 2 * time.Second)

	body, response := get(t, withTier, "/channels/ch-a/hls/v720.m3u8?nowMS="+millis(viewAt))
	if response.Code != http.StatusOK {
		t.Fatalf("GET v720.m3u8 = %d: %s", response.Code, body)
	}
	// evictionWindow is 30s at d = 2s, so the ring's own floor is well below the
	// window's — the janitor rounds up to a whole partition and banks a margin —
	// and the playlist is the window's, unchanged by the floor being read at all.
	if got, want := len(listedSegments(string(body))), int(evictionWindow/(2*time.Second)); got != want {
		t.Errorf("a ring-only origin lists %d positions, want the configured %d:\n%s", got, want, body)
	}
}

// The two renderers describe one window, and this is the only package that can
// say so. internal/dash cannot see a media playlist and internal/hls cannot see
// an MPD; internal/output imports both, and until now the claim that the MPD's
// advertised depth and the playlist's first listed position agree lived only in
// the live gate — where it costs a three-minute run and names a scenario rather
// than a function.
//
// The property is not that the two documents carry the same literal. They cannot:
// one is an ISO-8601 attribute and the other is a list of URIs. It is that the
// instant the depth reaches back to is the position the playlist starts listing
// at — the same window, spelled the two ways the two protocols spell it.

// afterARestart is #39's fixture: a log that begins `age` before the view
// instant, a window still asking for a minute, and a retention floor a whole
// minute back because `segdir` swept the previous process's committed packs
// back in. A restart is exactly that — the standalone profile keeps the log in
// process — so a node twenty seconds past one is indistinguishable from a
// channel twenty seconds old.
//
// Since #119 that is the shape of a restart that **mints**: an edited
// declaration, or a volume with no record of this one, opens a namespace with
// nothing under it and both documents begin where this process did. A restart
// that *resumes* writes a different log — its Interval is anchored back where
// the volume's media begins and its holes are missing spans — and the claim
// below is the same claim over it, because both documents read the handover off
// whichever log they are given. internal/dash/restart_test.go holds the two
// shapes apart; this fixture is the mint's.
//
// The floor sits *below* the handover on purpose. It is the other clamp on the
// same attribute, and a fixture that put it above would let the two rescue each
// other: a handover floor broken in the widening direction still lands on the
// right position if a retention floor happens to sit there.
func afterARestart(at time.Time, age time.Duration) api.ManifestInput {
	grid := api.GridConfig{
		SegmentDuration:   2 * timing.VideoTimescale,
		Timescale:         timing.VideoTimescale,
		FrameRate:         api.Rational{Num: 25, Den: 1},
		AvailabilityStart: timing.Epoch(),
	}
	restart := at.Add(-age)
	spilled := timing.SegmentAt(grid, at.Add(-time.Minute))
	return api.ManifestInput{
		Grid: grid,
		Inits: map[api.TrackID]api.InitRef{
			"v720":   {Track: "v720", Version: 1, ParamSets: videoParamSets},
			"a-main": {Track: "a-main", Version: 1, ParamSets: audioParamSets},
		},
		Events: []api.TimelineEvent{
			api.ConfigurationOpened{
				ConfigID: 1,
				Grid:     grid,
				Tracks:   []api.TrackID{"a-main", "v720"},
				Opened:   restart,
			},
			api.IntervalOpened{
				ConfigID:   1,
				IntervalID: 1,
				Anchor:     api.TimingAnchor{PTS: 0, At: restart},
				Opened:     restart,
			},
		},
		RetainedFrom: map[api.TrackID]int64{"v720": spilled, "a-main": spilled},
		Window:       api.Window{From: at.Add(-time.Minute)},
		Protocol:     api.ProtocolDASH,
		NowMS:        at.UnixMilli(),
	}
}

// advertisedDepth is @timeShiftBufferDepth as a duration, read out of the
// rendered document rather than off the value that produced it: what a $Number$
// client has to decide how far back it may seek is the attribute in the bytes.
func advertisedDepth(t *testing.T, document string) time.Duration {
	t.Helper()

	_, after, found := strings.Cut(document, `timeShiftBufferDepth="`)
	if !found {
		t.Fatalf("the MPD carries no timeShiftBufferDepth:\n%s", document)
	}
	value, _, found := strings.Cut(after, `"`)
	if !found {
		t.Fatalf("timeShiftBufferDepth is unterminated:\n%s", document)
	}
	depth, err := mpd.ParseDuration(value)
	if err != nil {
		t.Fatalf("timeShiftBufferDepth=%q does not parse as a duration: %v", value, err)
	}
	return depth
}

// TestTheAdvertisedDepthAndThePlaylistFloorAreOneWindow is that claim, from one
// api.ManifestInput rendered twice.
//
// Both sides hold it for one reason, and that reason is what makes this test
// bite: internal/dash's timeShiftBufferDepth and internal/hls's mediaRuns each
// floor at the Configuration's handover. Take the floor out of either one and
// that document falls back to the start of the window its operator configured
// while the other stays at the handover — which is precisely the disagreement
// #39 found, arriving through whichever half regressed.
func TestTheAdvertisedDepthAndThePlaylistFloorAreOneWindow(t *testing.T) {
	view := originEpoch.Add(time.Hour).Add(1300 * time.Millisecond)
	in := afterARestart(view, 20*time.Second)

	ladder, _, err := api.RenderManifest(in)
	if err != nil {
		t.Fatalf("rendering the MPD: %v", err)
	}

	// A per-track document is the same input with Inits narrowed to one track —
	// that narrowing is the whole of the origin's track selector, which is why
	// api.ManifestInput needs no field for it (Origin.manifestInput). So this
	// really is one input rendered twice, and not two fixtures that agree.
	perTrack := in
	perTrack.Protocol = protocolHLSMedia
	perTrack.Inits = map[api.TrackID]api.InitRef{"v720": in.Inits["v720"]}
	playlist, _, err := api.RenderManifest(perTrack)
	if err != nil {
		t.Fatalf("rendering the media playlist: %v", err)
	}

	listed := listedSegments(string(playlist))
	if len(listed) == 0 {
		t.Fatalf("the playlist lists nothing at all:\n%s", playlist)
	}

	// The fixture is only evidence if the handover is doing work on this side.
	// A playlist that started where the configured window starts would agree
	// with an unclamped depth just as happily, and the agreement would mean
	// nothing.
	windowFloor := timing.SegmentAt(in.Grid, in.Window.From)
	if listed[0] <= windowFloor {
		t.Fatalf("the playlist starts at %d, at or below the position the configured window alone "+
			"asks for (%d): the run is not floored at the handover, so there is no narrowed window "+
			"left for the MPD to agree with:\n%s", listed[0], windowFloor, playlist)
	}

	depth := advertisedDepth(t, string(ladder))
	if reach := timing.SegmentAt(in.Grid, view.Add(-depth)); reach != listed[0] {
		t.Errorf("the MPD advertises %v of depth, reaching back to position %d, while the media "+
			"playlist begins at %d — one segment set, two documents, two answers to how far back a "+
			"client may seek:\n%s", depth, reach, listed[0], ladder)
	}
}
