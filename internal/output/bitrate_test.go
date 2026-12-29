package output

import (
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/store"
	"github.com/Eyevinn/open-origin/internal/timeline"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// The writer is the only place a segment's weight is knowable: the packager
// counts samples, the store keeps a buffer whose length it never reports, and the
// renderer sees no bytes at all. So the measurement is taken on the way past, and
// these tests are about the three ways that could produce a number worse than the
// declaration it raises — weighing a fraction of a segment, weighing a segment
// the store refused, and weighing nothing at all as if it were zero bits per
// second.
//
// internal/timeline's bitrate_test.go (same basename) proves what happens to the
// number once it is published: that the measured peak is monotonic and the
// average is not. This file proves the number itself is correctly measured in
// the first place.

// recordingCheckpoints is a hand-written api.Timeline that keeps every checkpoint
// call. It records every verb on purpose even though these tests only assert
// about one: a double that answered for the interface partially would stop being
// a compile-time check on the seam.
//
// The embedded api.Timeline is nil, which is the honest shape for a double the
// writer never appends through: a test that reached OpenAppend on it would panic
// by name rather than quietly append into nothing.
type recordingCheckpoints struct {
	api.Timeline

	watermarks []watermarkCall
	resolved   []watermarkCall
	bitrates   []bitrateCall
}

type watermarkCall struct {
	track   api.TrackID
	through int64
}

type bitrateCall struct {
	track   api.TrackID
	peak    int
	average int
}

func (c *recordingCheckpoints) PublishPackaged(_ api.WriteScope, track api.TrackID, through int64) error {
	c.watermarks = append(c.watermarks, watermarkCall{track: track, through: through})
	return nil
}

func (c *recordingCheckpoints) PublishResolved(_ api.WriteScope, track api.TrackID, through int64) error {
	c.resolved = append(c.resolved, watermarkCall{track: track, through: through})
	return nil
}

func (c *recordingCheckpoints) PublishBitrate(_ api.WriteScope, track api.TrackID, peak, average int) error {
	c.bitrates = append(c.bitrates, bitrateCall{track: track, peak: peak, average: average})
	return nil
}

// latest is the last figures published for a track, which is what a reader of the
// checkpoint would see.
func (c *recordingCheckpoints) latest(track api.TrackID) (bitrateCall, bool) {
	for i := len(c.bitrates) - 1; i >= 0; i-- {
		if c.bitrates[i].track == track {
			return c.bitrates[i], true
		}
	}
	return bitrateCall{}, false
}

// measuringWriter is a writer over an in-memory store with the checkpoints
// recorded, on the same 2 s grid every other fixture in this package uses.
func measuringWriter(t *testing.T, segments api.SegmentStore) (*Writer, *recordingCheckpoints) {
	t.Helper()

	checkpoints := &recordingCheckpoints{}
	writer, err := NewWriter(t.Context(), WriterOptions{
		Channel:     "ch-a",
		ConfigID:    1,
		Store:       segments,
		Timeline:    timeline.New(),
		Checkpoints: checkpoints,
		Clock:       timing.NewScriptedClock(originEpoch),
		Grid: api.GridConfig{
			SegmentDuration:   2 * timing.VideoTimescale,
			Timescale:         timing.VideoTimescale,
			FrameRate:         api.Rational{Num: 25, Den: 1},
			AvailabilityStart: timing.Epoch(),
		},
		Tracks: []api.TrackID{"v720"},
		Inits: []Init{{
			Ref:  api.InitRef{Track: "v720", Version: 1, ParamSets: videoParamSets, Bandwidth: 1_000_000},
			Data: []byte("video-init-bytes"),
		}},
		Classification: api.ClassificationPolicy{DriftTolerance: time.Second, Debounce: 8},
		Anchor:         api.TimingAnchor{PTS: 0, At: originEpoch},
	})
	if err != nil {
		t.Fatalf("NewWriter: %v", err)
	}
	t.Cleanup(func() { _ = writer.Close() })
	return writer, checkpoints
}

// write puts one segment through the writer in the chunk sizes given, so that a
// measurement taken per chunk rather than per segment is visible. It returns
// Complete's error rather than failing on it: the two cases these tests care
// about most — a refused segment and an empty one — are both completions that
// do not succeed.
func write(t *testing.T, writer *Writer, track api.TrackID, seg int64, chunks ...int) error {
	t.Helper()

	segment, err := writer.BeginSegment(track, seg)
	if err != nil {
		t.Fatalf("BeginSegment(%d): %v", seg, err)
	}
	for _, size := range chunks {
		if err := segment.Append(make([]byte, size)); err != nil {
			t.Fatalf("Append: %v", err)
		}
	}
	return segment.Complete()
}

// mustWrite is write for the segments a test expects to land.
func mustWrite(t *testing.T, writer *Writer, track api.TrackID, seg int64, chunks ...int) {
	t.Helper()

	if err := write(t, writer, track, seg, chunks...); err != nil {
		t.Fatalf("Complete(%d): %v", seg, err)
	}
}

// TestTheMeasuredPeakIsASegmentsWeightOverTheDurationTheManifestStates. A
// validator divides a segment's size by its EXTINF, so that is the arithmetic
// this has to reproduce — 500_000 bytes over the grid's 2 s cell is 2_000_000
// bits per second, and any other divisor makes the manifest and the measurement
// disagree about one number.
//
// The chunking is the second half: three chunks of one segment must weigh one
// segment. A measurement folded on Append would publish a third of the rate and
// then hold it as the peak for the life of the Configuration, which is
// under-declaring dressed as a measurement.
func TestTheMeasuredPeakIsASegmentsWeightOverTheDurationTheManifestStates(t *testing.T) {
	writer, checkpoints := measuringWriter(t, store.NewMemory(store.Options{}))

	mustWrite(t, writer, "v720", firstSegment, 200_000, 200_000, 100_000)

	published, found := checkpoints.latest("v720")
	if !found {
		t.Fatal("a completed segment published no bitrate")
	}
	if got, want := published.peak, 2_000_000; got != want {
		t.Errorf("the peak is %d bit/s, want %d — 500000 bytes over the grid's 2 s cell", got, want)
	}
	if got, want := published.average, 2_000_000; got != want {
		t.Errorf("the average over one segment is %d, want the same %d", got, want)
	}
}

// TestADerivedTracksBitrateIsMeasuredLikeAnyOthers checks the hypothesis dev-145's
// bandwidth regression (Issue dev-145's cold-start under-declaration) invited: that
// PKG-12's derived track, like the SLI, the missing recorder and the concealment
// row, has its bitrate withheld too, so MeasuredPeak never carries an entry for
// it and internal/hls's bandwidthOf falls back to the nominal forever.
//
// It does not hold. observeBitrate (writer.go) is called from
// segmentWriter.Complete unconditionally, by track name alone — this package has
// no notion of "derived" at all, that distinction lives one layer up in
// internal/packager's TrackSpec.DerivedFrom, which gates only fragmenter.reporter
// and fragmenter.recorder (internal/packager/fragment.go), never the writer's
// bitrate fold. So a track completed under an I-frame track's name is measured
// exactly like any other, which this proves directly rather than by reading the
// call graph.
func TestADerivedTracksBitrateIsMeasuredLikeAnyOthers(t *testing.T) {
	writer, checkpoints := measuringWriter(t, store.NewMemory(store.Options{}))

	// v720-iframe is not among writer.Tracks/Inits (measuringWriter only declares
	// v720): the point is that BeginSegment/Complete take any api.TrackID, and
	// nothing about "derived" gates the fold, not even a track this writer was
	// never told about.
	mustWrite(t, writer, "v720-iframe", firstSegment, 21_000)

	published, found := checkpoints.latest("v720-iframe")
	if !found {
		t.Fatal("a derived track's completed segment published no bitrate")
	}
	if got, want := published.peak, 84_000; got != want {
		t.Errorf("the peak is %d bit/s, want %d — 21000 bytes over the grid's 2 s cell", got, want)
	}
}

// TestTheMeasuredPeakIsTheLargestSegmentAndTheAverageIsTheMean, over segments
// that differ, because a peak and a mean computed from a constant feed are the
// same number and a test over one proves neither.
func TestTheMeasuredPeakIsTheLargestSegmentAndTheAverageIsTheMean(t *testing.T) {
	writer, checkpoints := measuringWriter(t, store.NewMemory(store.Options{}))

	// 2, 6 and 4 Mbit/s over the 2 s cell: the largest is not the last, so a
	// measurement that simply kept the newest figure fails here.
	for i, bytes := range []int{500_000, 1_500_000, 1_000_000} {
		mustWrite(t, writer, "v720", firstSegment+int64(i), bytes)
	}

	published, _ := checkpoints.latest("v720")
	if got, want := published.peak, 6_000_000; got != want {
		t.Errorf("the peak is %d, want the largest segment's %d", got, want)
	}
	if got, want := published.average, 4_000_000; got != want {
		t.Errorf("the average is %d, want the mean %d — 3000000 bytes over three 2 s cells", got, want)
	}
}

// TestASegmentTheStoreRefusedIsNotWeighed. CompleteSegment is where a quota
// refusal, a full volume or a demotion arrives, and a segment that was refused is
// not a segment a client can fetch — so weighing it would raise a peak over bytes
// nobody will ever receive, permanently, because the peak does not fall.
//
// This is the same distinction the watermark draws one line above, and it is
// drawn twice on purpose: the two facts are published by different calls and a
// refusal has to stop both.
func TestASegmentTheStoreRefusedIsNotWeighed(t *testing.T) {
	refused := firstSegment + 1
	writer, checkpoints := measuringWriter(t, refusingStore{
		SegmentStore: store.NewMemory(store.Options{}), refuse: refused,
	})

	mustWrite(t, writer, "v720", firstSegment, 500_000)
	if err := write(t, writer, "v720", refused, 5_000_000); err == nil {
		t.Fatal("the refusing store accepted the segment it was built to refuse")
	}
	mustWrite(t, writer, "v720", firstSegment+2, 500_000)

	published, _ := checkpoints.latest("v720")
	if got, want := published.peak, 2_000_000; got != want {
		t.Errorf("the peak is %d, want %d — the refused segment was weighed", got, want)
	}
	if got, want := published.average, 2_000_000; got != want {
		t.Errorf("the average is %d, want %d — the refused segment is in the mean", got, want)
	}
}

// TestASegmentThatCarriedNoBytesIsNotAMeasurement. The deadline backstop
// completes a position that never flushed a chunk, which is an ordinary event on
// a stalled track — and folding it in as zero bits per second would drag the mean
// down by however long the outage lasted, so AVERAGE-BANDWIDTH would describe the
// outage rather than the stream.
//
// The store refuses such a completion today (a segment comes into existence on
// its first chunk, so there is nothing to complete), which is one of the two
// reasons nothing is weighed here. It is not the reason relied on: observe()
// drops a zero-byte segment itself, because "the store happens to error first" is
// a property of a collaborator and this is a property of the measurement.
// Asserted through both, one after the other.
func TestASegmentThatCarriedNoBytesIsNotAMeasurement(t *testing.T) {
	writer, checkpoints := measuringWriter(t, store.NewMemory(store.Options{}))

	if err := write(t, writer, "v720", firstSegment); err == nil {
		t.Error("the store completed a segment that never carried a chunk")
	}
	if _, found := checkpoints.latest("v720"); found {
		t.Error("an empty segment published a bitrate, so a track with no media states one")
	}

	// And directly, without the store in the way: the fold itself refuses a
	// weightless segment rather than counting it as one at zero.
	var running trackBitrate
	running.observe(500_000, 2*time.Second)
	running.observe(0, 2*time.Second)
	if got, want := running.average(2*time.Second), 2_000_000; got != want {
		t.Errorf("the average is %d, want %d — a weightless segment is in the mean", got, want)
	}
}

// TestTheAverageHoldsAcrossADaysWeight folds a day of a broadcast-rate track,
// about half a terabit. The sum fits an int64 for millennia, but the sum times
// time.Second does not: it wrapped past 9.22 Gbit, 26 minutes into a 5.9 Mb/s
// track, and AVERAGE-BANDWIDTH froze or fell towards zero from there (dev-1058).
func TestTheAverageHoldsAcrossADaysWeight(t *testing.T) {
	const d = 3200 * time.Millisecond // svt1.cue's grid
	const rate = 5_900_000
	var running trackBitrate
	for n := 1; n <= int(24*time.Hour/d); n++ {
		running.observe(int64(rate)*int64(d)/int64(8*time.Second), d)
		if got := running.average(d); got != rate {
			t.Fatalf("after %d segments (%.0f min) the average is %d, want %d",
				n, float64(n)*d.Minutes(), got, rate)
		}
	}
}

// TestTheOriginHandsTheRendererWhatTheTimelinePublished is the seam this all
// exists to cross. The measurement is taken by a writer and read by an origin
// that shares nothing with it but the checkpoint, which is what makes a follower
// or a view service state the same bitrate rather than weighing its own bytes
// (HA-4) — so a manifest served by the origin has to carry the writer's number
// and not the configuration's.
func TestTheOriginHandsTheRendererWhatTheTimelinePublished(t *testing.T) {
	segments := store.NewMemory(store.Options{})
	events := timeline.New()
	t.Cleanup(func() { _ = events.Close() })

	writer, err := NewWriter(t.Context(), WriterOptions{
		Channel:     "ch-a",
		ConfigID:    1,
		Store:       segments,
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
			// Declared at 1 Mbit/s and fed 2 Mbit/s, which is the shape of the
			// finding: the configuration is under what the encoder sends.
			Ref:  api.InitRef{Track: "v720", Version: 1, ParamSets: videoParamSets, Bandwidth: 1_000_000},
			Data: []byte("video-init-bytes"),
		}},
		Classification: api.ClassificationPolicy{DriftTolerance: time.Second, Debounce: 8},
		Anchor:         api.TimingAnchor{PTS: 0, At: originEpoch},
	})
	if err != nil {
		t.Fatalf("NewWriter: %v", err)
	}
	t.Cleanup(func() { _ = writer.Close() })

	for i := range int64(3) {
		mustWrite(t, writer, "v720", firstSegment+i, 500_000)
	}

	origin, err := NewOrigin(OriginOptions{
		Store:    segments,
		Timeline: events,
		Clock:    timing.NewScriptedClock(originEpoch),
		Window:   func(api.ChannelID) time.Duration { return 60 * time.Second },
	})
	if err != nil {
		t.Fatalf("NewOrigin: %v", err)
	}

	body, response := get(t, origin,
		"/channels/ch-a/dash/manifest.mpd?nowMS="+millis(originEpoch.Add(6*time.Second)))
	if response.Code != 200 {
		t.Fatalf("GET manifest.mpd = %d: %s", response.Code, body)
	}
	if want := `bandwidth="2000000"`; !strings.Contains(string(body), want) {
		t.Errorf("the origin's manifest does not carry the measured %s:\n%s", want, body)
	}
	if unwanted := `bandwidth="1000000"`; strings.Contains(string(body), unwanted) {
		t.Errorf("the origin's manifest still states the declared %s:\n%s", unwanted, body)
	}
}

// Compile-time proof that the one object every real composition passes really
// does answer for the whole timeline seam, checkpoint verbs included, and for
// this package's projection over it. A drift between either interface and the log
// fails by name here rather than at a struct literal somewhere else.
var (
	_ api.Timeline    = (*timeline.InProcess)(nil)
	_ ChannelTimeline = (*timeline.InProcess)(nil)
)
