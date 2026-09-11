package output

import (
	"testing"
	"time"

	"github.com/Eyevinn/fluxpackr/internal/store"
	"github.com/Eyevinn/fluxpackr/internal/timeline"
	"github.com/Eyevinn/fluxpackr/internal/timing"
	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// A writer opened for a Configuration a restart *resumed* states what the
// volume already holds under it (#119), and the two statements it makes are the
// two a renderer reads: a produced-through watermark, so the adopted positions
// are listed rather than predicted away, and a closed missing span per hole, so
// the ones no bytes cover are marked instead of 404ing.
//
// internal/channel's spilledfloor_test.go drives the same seeding through a real
// sink over a real segdir. These two are the shape of the rows themselves, which
// is where the subtlety is: a span is *closed* only if it is recorded the way
// internal/packager records a closed one.

// resumedWriter opens a Configuration with the given resumption and returns the
// log it wrote into.
func resumedWriter(t *testing.T, resumed Resumption) (*timeline.InProcess, int64) {
	t.Helper()

	memStore := store.NewMemory(store.Options{})
	events := timeline.New()
	t.Cleanup(func() { _ = events.Close() })

	grid := api.GridConfig{
		SegmentDuration:   2 * timing.VideoTimescale,
		Timescale:         timing.VideoTimescale,
		FrameRate:         api.Rational{Num: 25, Den: 1},
		AvailabilityStart: timing.Epoch(),
	}
	writer, err := NewWriter(t.Context(), WriterOptions{
		Channel:     "ch-a",
		ConfigID:    1,
		Store:       memStore,
		Timeline:    events,
		Checkpoints: events,
		Clock:       timing.NewScriptedClock(originEpoch),
		Grid:        grid,
		Tracks:      []api.TrackID{"v720", "a-main"},
		Inits: []Init{
			{Ref: api.InitRef{Track: "v720", Version: 1, ParamSets: videoParamSets}, Data: []byte("v")},
			{Ref: api.InitRef{Track: "a-main", Version: 1, ParamSets: audioParamSets}, Data: []byte("a")},
		},
		Classification: api.ClassificationPolicy{DriftTolerance: time.Second, Debounce: 8},
		Anchor:         api.TimingAnchor{PTS: 0, At: originEpoch},
		Window:         time.Minute,
		Resumed:        resumed,
	})
	if err != nil {
		t.Fatalf("NewWriter: %v", err)
	}
	t.Cleanup(func() { _ = writer.Close() })

	return events, timing.SegmentAt(grid, originEpoch)
}

// TestAResumedWriterSeedsTheWatermarksTheVolumeEarned. Without this the
// watermark says the Configuration has produced nothing, and
// timing.PackagedThrough walks the listed run down to that floor: a window
// advertised from where the volume's media begins, holding no segments.
func TestAResumedWriterSeedsTheWatermarksTheVolumeEarned(t *testing.T) {
	events, opens := resumedWriter(t, Resumption{
		PackagedThrough: map[api.TrackID]int64{"v720": adoptedAt(6)},
	})

	produced := events.PackagedThrough("ch-a", 1)
	if got, want := produced["v720"], adoptedAt(6); got != want {
		t.Errorf("v720's seeded watermark is %d, want %d — the highest position the volume holds "+
			"under this namespace", got, want)
	}
	// And the track that inherited nothing keeps the floor a mint gets, which is
	// the position before the one its anchor could first have placed a unit in.
	if got, want := produced["a-main"], opens-1; got != want {
		t.Errorf("a-main's watermark is %d, want %d — a track the volume holds nothing of has "+
			"produced nothing, and saying otherwise advertises positions that 404", got, want)
	}
}

// TestASeededHoleIsRecordedAsAClosedSpan is the one that is easy to get wrong
// and impossible to see afterwards. timing.MissingSegments reads a span carried
// by exactly one row as still open and extends it to the backstop's frontier —
// so a hole written once would put EXT-X-GAP over every position this run is
// about to produce, for as long as the Configuration lives.
func TestASeededHoleIsRecordedAsAClosedSpan(t *testing.T) {
	events, _ := resumedWriter(t, Resumption{
		PackagedThrough: map[api.TrackID]int64{"v720": adoptedAt(6)},
		Holes: []Hole{
			{Track: "v720", From: adoptedAt(3), To: adoptedAt(5)},
			// A hole of nothing, which the arithmetic upstream can produce when
			// a graceful restart costs no position at all: it must not reach the
			// log, because a zero-width span is one nothing ever closes.
			{Track: "a-main", From: adoptedAt(7), To: adoptedAt(7)},
		},
	})

	rows := 0
	for _, event := range records(t, events) {
		missing, ok := event.(api.SegmentsMissing)
		if !ok {
			continue
		}
		rows++
		if missing.Track != "v720" {
			t.Errorf("the log holds a missing span for %s, which was seeded with an empty hole: %+v",
				missing.Track, missing)
		}
		if missing.From != adoptedAt(3) || missing.To != adoptedAt(5) {
			t.Errorf("the seeded span is [%d,%d), want [%d,%d)",
				missing.From, missing.To, adoptedAt(3), adoptedAt(5))
		}
		if missing.Detected.IsZero() {
			t.Error("the seeded span carries no Detected instant; a row with no time on it is one " +
				"no window can place")
		}
	}
	if rows != 2 {
		t.Errorf("the seeded hole was recorded under %d rows, want 2: internal/timing reads one row "+
			"as a span still open and extends it to the frontier, which would mark every position "+
			"this run produces a gap", rows)
	}
}

// TestAMintedWriterSeedsNoHoles: the zero Resumption is a mint, and a mint
// inherits nothing to describe.
func TestAMintedWriterSeedsNoHoles(t *testing.T) {
	events, opens := resumedWriter(t, Resumption{})

	for _, event := range records(t, events) {
		if missing, ok := event.(api.SegmentsMissing); ok {
			t.Errorf("a minted Configuration recorded %+v", missing)
		}
	}
	for track, through := range events.PackagedThrough("ch-a", 1) {
		if through != opens-1 {
			t.Errorf("%s opened with watermark %d, want the floor %d", track, through, opens-1)
		}
	}
}

// adoptedAt is a grid position relative to the one the fixture's Configuration
// opens at, which is where originEpoch falls on a two-second grid counted from
// the epoch. The positions a volume holds are absolute wall-clock numbers, so
// spelling them relative to the open is what keeps the expectations readable.
func adoptedAt(offset int64) int64 {
	return timing.SegmentAt(api.GridConfig{
		SegmentDuration:   2 * timing.VideoTimescale,
		Timescale:         timing.VideoTimescale,
		AvailabilityStart: timing.Epoch(),
	}, originEpoch) + offset
}

func records(t *testing.T, events *timeline.InProcess) []api.TimelineEvent {
	t.Helper()

	out, err := events.QueryChannel("ch-a", time.Time{}, time.Time{})
	if err != nil {
		t.Fatalf("QueryChannel: %v", err)
	}
	return out
}
