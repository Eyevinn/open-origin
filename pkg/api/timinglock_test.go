package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/testgolden"
)

// lockEpoch is the fixture log's origin. The projection is pure, so these tests
// need no clock at all — which is the property that makes a follower's adoption
// path testable with no cluster.
var lockEpoch = time.Date(2026, time.August, 14, 12, 0, 0, 0, time.UTC)

// fixtureLog is one channel's life: a Configuration, an Interval, an anchor
// break with a filler span across it, a second Interval, then a reconfiguration.
//
// The EPG entry is appended first and dated last on purpose. A timeline
// legitimately carries future-dated rows, and a projection that trusted append
// order rather than event time would adopt a grid from the wrong instant.
func fixtureLog() []TimelineEvent {
	grid := func(d int64, num, den int64) GridConfig {
		return GridConfig{
			SegmentDuration:   d,
			Timescale:         240000,
			FrameRate:         Rational{Num: num, Den: den},
			AvailabilityStart: time.Date(1970, time.January, 1, 0, 0, 0, 0, time.UTC),
		}
	}
	inits := func(codec CodecID) []InitRef {
		return []InitRef{{
			Track:     "v0",
			Version:   1,
			ParamSets: ParamSets{Codec: codec, Records: [][]byte{{0x67, 0x64, 0x00, 0x28}}},
		}}
	}

	return []TimelineEvent{
		ProgrammeEntry{
			ProgrammeID: "prog-1", Title: "Sena nyheter",
			From: lockEpoch.Add(2 * time.Hour), To: lockEpoch.Add(3 * time.Hour),
		},
		ConfigurationOpened{
			ConfigID: 1, Grid: grid(480000, 25, 1), Tracks: []TrackID{"v0"}, Inits: inits(CodecAVC),
			Classification: ClassificationPolicy{JudgeFrames: 1, DriftTolerance: 200 * time.Millisecond, Debounce: 2},
			Opened:         lockEpoch,
		},
		IntervalOpened{
			ConfigID: 1, IntervalID: 1,
			Anchor: TimingAnchor{PTS: 1_000_000, At: lockEpoch},
			Opened: lockEpoch,
		},
		IntervalClosed{
			ConfigID: 1, IntervalID: 1, Reason: IntervalAnchorBroken,
			Closed: lockEpoch.Add(30 * time.Second),
		},
		FillerOpened{ConfigID: 1, From: lockEpoch.Add(30 * time.Second)},
		FillerClosed{ConfigID: 1, To: lockEpoch.Add(45 * time.Second)},
		IntervalOpened{
			ConfigID: 1, IntervalID: 2,
			Anchor: TimingAnchor{PTS: 4_600_000, At: lockEpoch.Add(45 * time.Second)},
			Opened: lockEpoch.Add(45 * time.Second),
		},
		IntervalClosed{
			ConfigID: 1, IntervalID: 2, Reason: IntervalReconfigured,
			Closed: lockEpoch.Add(60 * time.Second),
		},
		ConfigurationOpened{
			ConfigID: 2, Grid: grid(400000, 50, 1), Tracks: []TrackID{"v0"}, Inits: inits(CodecHEVC),
			Classification: ClassificationPolicy{JudgeFrames: 1, DriftTolerance: 200 * time.Millisecond, Debounce: 2},
			Opened:         lockEpoch.Add(60 * time.Second),
		},
		IntervalOpened{
			ConfigID: 2, IntervalID: 3,
			Anchor: TimingAnchor{PTS: 0, At: lockEpoch.Add(60 * time.Second)},
			Opened: lockEpoch.Add(60 * time.Second),
		},
	}
}

func TestTimingLockProjection(t *testing.T) {
	var rendered bytes.Buffer
	for _, offset := range []time.Duration{
		0,                // the first Interval, just opened
		15 * time.Second, // mid-Interval
		35 * time.Second, // inside the filler span: a grid, no anchor
		50 * time.Second, // the second Interval
		90 * time.Second, // after the reconfiguration
		4 * time.Hour,    // past the future-dated EPG entry
	} {
		at := lockEpoch.Add(offset)
		lock, err := TimingLockAt(fixtureLog(), at)
		if err != nil {
			t.Fatalf("TimingLockAt(+%s): %v", offset, err)
		}
		_, _ = fmt.Fprintf(&rendered, "at +%s\n%s\n", offset, renderLock(lock))
	}
	testgolden.Assert(t, "projection", rendered.Bytes())
}

// TestTheProjectionIsPure: the same log at the same instant produces the same
// lock, and projecting does not consume or reorder the caller's slice. Byte
// identity across nodes rests on both.
func TestTheProjectionIsPure(t *testing.T) {
	events := fixtureLog()
	at := lockEpoch.Add(50 * time.Second)

	first, err := TimingLockAt(events, at)
	if err != nil {
		t.Fatalf("TimingLockAt: %v", err)
	}
	second, err := TimingLockAt(events, at)
	if err != nil {
		t.Fatalf("TimingLockAt: %v", err)
	}
	if !reflect.DeepEqual(first, second) {
		t.Errorf("two projections of one log disagree:\n%s\n%s", renderLock(first), renderLock(second))
	}
	if !reflect.DeepEqual(events, fixtureLog()) {
		t.Error("the projection modified the caller's event slice")
	}
}

// TestAnInstantBeforeTheFirstConfigurationHasNoLock: a follower that joins
// before the leader has published anything must wait, not guess a grid.
func TestAnInstantBeforeTheFirstConfigurationHasNoLock(t *testing.T) {
	_, err := TimingLockAt(fixtureLog(), lockEpoch.Add(-time.Second))
	if !errors.Is(err, ErrNoTimingLock) {
		t.Errorf("error = %v, want %v", err, ErrNoTimingLock)
	}
	if _, emptyErr := TimingLockAt(nil, lockEpoch); !errors.Is(emptyErr, ErrNoTimingLock) {
		t.Errorf("an empty log projected %v, want %v", emptyErr, ErrNoTimingLock)
	}
}

// TestAFillerSpanHasAGridButNoAnchor: output during dead air is a deterministic
// function of the Configuration, so the lock keeps the grid and drops the
// anchor — and HasInterval is how a caller tells the two states apart.
func TestAFillerSpanHasAGridButNoAnchor(t *testing.T) {
	lock, err := TimingLockAt(fixtureLog(), lockEpoch.Add(35*time.Second))
	if err != nil {
		t.Fatalf("TimingLockAt: %v", err)
	}
	if lock.HasInterval() {
		t.Errorf("interval %d is reported open inside a filler span", lock.IntervalID)
	}
	if lock.Anchor != (TimingAnchor{}) {
		t.Errorf("anchor = %+v inside a filler span, want the zero anchor", lock.Anchor)
	}
	if lock.Grid.SegmentDuration == 0 {
		t.Error("the grid was dropped with the anchor; filler is generated on the same grid")
	}
}

// TestEventsAfterTheInstantAreIgnored lets a caller pass the whole log rather
// than pre-filtering it — which is what makes a view service's read path and a
// follower's adoption path the same call.
func TestEventsAfterTheInstantAreIgnored(t *testing.T) {
	lock, err := TimingLockAt(fixtureLog(), lockEpoch.Add(15*time.Second))
	if err != nil {
		t.Fatalf("TimingLockAt: %v", err)
	}
	if lock.ConfigID != 1 {
		t.Errorf("configID = %d, want 1: a later Configuration reached a projection before it", lock.ConfigID)
	}
	if lock.IntervalID != 1 {
		t.Errorf("intervalID = %d, want 1", lock.IntervalID)
	}
}

// TestAnIntervalUnderAnotherConfigurationIsAnError: the log is the only source
// of truth, so an inconsistent one is reported rather than projected past.
func TestAnIntervalUnderAnotherConfigurationIsAnError(t *testing.T) {
	events := []TimelineEvent{
		ConfigurationOpened{ConfigID: 1, Opened: lockEpoch},
		IntervalOpened{ConfigID: 9, IntervalID: 1, Opened: lockEpoch.Add(time.Second)},
	}
	if _, err := TimingLockAt(events, lockEpoch.Add(time.Minute)); err == nil {
		t.Error("an interval opening under a configuration that is not in force was projected without complaint")
	}
}

func renderLock(lock TimingLock) string {
	var out bytes.Buffer
	_, _ = fmt.Fprintf(&out, "  configuration %d  grid d=%d/%d fps=%d/%d ast=%s\n",
		lock.ConfigID, lock.Grid.SegmentDuration, lock.Grid.Timescale,
		lock.Grid.FrameRate.Num, lock.Grid.FrameRate.Den,
		lock.Grid.AvailabilityStart.UTC().Format(time.RFC3339))
	_, _ = fmt.Fprintf(&out, "  tracks %v  classification drift=%s debounce=%d\n",
		lock.Tracks, lock.Classification.DriftTolerance, lock.Classification.Debounce)
	for _, init := range lock.Inits {
		_, _ = fmt.Fprintf(&out, "  init %s v%d codec=%s records=%d\n",
			init.Track, init.Version, init.ParamSets.Codec, len(init.ParamSets.Records))
	}
	if !lock.HasInterval() {
		_, _ = fmt.Fprintf(&out, "  no interval open (filler span)\n")
		return out.String()
	}
	_, _ = fmt.Fprintf(&out, "  interval %d  anchor pts=%d at=%s\n",
		lock.IntervalID, lock.Anchor.PTS, lock.Anchor.At.UTC().Format(time.RFC3339))
	return out.String()
}

// TestABoundaryStampedAtItsConfigurationsInstantIsProjectedInAppendOrder pins
// the contract the writer's floor relies on (#222): rows that tie on their
// instant keep the order they were appended in, so a re-anchor whose boundary
// snapped to before its Configuration opened — and was therefore stamped *at*
// the Configuration's own instant — is read as the Interval in force, not as an
// Interval opening under a Configuration that is not.
//
// The control is the same four rows with the boundary left where the grid put
// it, 112 ms before the Configuration: sorted by instant the boundary rows come
// first, and the projection is right to refuse them. That is the log #222's
// channel had, and it is what the writer no longer writes.
func TestABoundaryStampedAtItsConfigurationsInstantIsProjectedInAppendOrder(t *testing.T) {
	opened := lockEpoch.Add(112 * time.Millisecond)
	stamped := []TimelineEvent{
		ConfigurationOpened{ConfigID: 1, Opened: opened},
		IntervalOpened{ConfigID: 1, IntervalID: 1, Anchor: TimingAnchor{At: lockEpoch.Add(-2 * time.Second)}, Opened: opened},
		IntervalClosed{ConfigID: 1, IntervalID: 1, Reason: IntervalAnchorBroken, Closed: opened},
		IntervalOpened{ConfigID: 1, IntervalID: 2, Anchor: TimingAnchor{At: lockEpoch}, Opened: opened},
	}
	lock, err := TimingLockAt(stamped, lockEpoch.Add(10*time.Second))
	if err != nil {
		t.Fatalf("four rows tied on one instant, appended in order, were refused: %v", err)
	}
	if lock.IntervalID != 2 || !lock.Anchor.At.Equal(lockEpoch) {
		t.Fatalf("interval %d anchored at %s is in force, want interval 2 anchored at %s: a tie did not keep append order",
			lock.IntervalID, lock.Anchor.At.UTC().Format(time.RFC3339Nano), lockEpoch.Format(time.RFC3339Nano))
	}

	unfloored := []TimelineEvent{
		ConfigurationOpened{ConfigID: 1, Opened: opened},
		IntervalOpened{ConfigID: 1, IntervalID: 1, Anchor: TimingAnchor{At: lockEpoch.Add(-2 * time.Second)}, Opened: opened},
		IntervalClosed{ConfigID: 1, IntervalID: 1, Reason: IntervalAnchorBroken, Closed: lockEpoch},
		IntervalOpened{ConfigID: 1, IntervalID: 2, Anchor: TimingAnchor{At: lockEpoch}, Opened: lockEpoch},
	}
	if _, err := TimingLockAt(unfloored, lockEpoch.Add(10*time.Second)); err == nil {
		t.Fatal("a boundary stamped 112 ms before the Configuration that owns it was projected without complaint; " +
			"the writer's floor exists because this log is unreadable, and the projection must go on saying so")
	}
}

// TestAConfigurationLoggedWithoutJudgeFramesIsAdoptedJudgingOne is decision 25
// on #1257: a ConfigurationOpened appended before JudgeFrames existed decodes
// with 0, which the stage refuses. It was opened judging one frame, the derived
// default, so the projection adopts 1, and an upgrade never refuses a timeline
// already on disk.
func TestAConfigurationLoggedWithoutJudgeFramesIsAdoptedJudgingOne(t *testing.T) {
	logged := []byte(`{"configID":1,"grid":{"segmentDuration":480000,"timescale":240000,` +
		`"frameRate":{"num":25,"den":1},"availabilityStart":"1970-01-01T00:00:00Z"},"tracks":["v0"],` +
		`"inits":null,"classification":{"driftTolerance":200000000,"debounce":2},` +
		`"opened":"2026-08-14T12:00:00Z"}`)
	var opened ConfigurationOpened
	if err := json.Unmarshal(logged, &opened); err != nil {
		t.Fatal(err)
	}
	if opened.Classification.JudgeFrames != 0 {
		t.Fatalf("the logged event decoded JudgeFrames %d, want the 0 it never stated",
			opened.Classification.JudgeFrames)
	}

	lock, err := TimingLockAt([]TimelineEvent{opened}, lockEpoch.Add(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if got := lock.Classification.JudgeFrames; got != 1 {
		t.Errorf("the lock adopted JudgeFrames %d, want 1", got)
	}
}

// TestTheLockAdoptsTheDeclaredReferenceVideoFromTheRow is #1664's criterion 3: a
// follower replaying the log takes the reference the row states rather than
// recomputing it, and a row logged before the field existed decodes with none,
// which is today's rule, the first video track the channel declares.
func TestTheLockAdoptsTheDeclaredReferenceVideoFromTheRow(t *testing.T) {
	stated := ConfigurationOpened{ConfigID: 1, Tracks: []TrackID{"v1080", "v540"},
		ReferenceVideo: "v540", Opened: lockEpoch}
	lock, err := TimingLockAt([]TimelineEvent{stated}, lockEpoch.Add(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if lock.ReferenceVideo != "v540" {
		t.Errorf("the lock adopted reference %q, want the row's v540", lock.ReferenceVideo)
	}

	logged := []byte(`{"configID":1,"grid":{"segmentDuration":480000,"timescale":240000,` +
		`"frameRate":{"num":25,"den":1},"availabilityStart":"1970-01-01T00:00:00Z"},"tracks":["v0"],` +
		`"inits":null,"classification":{"judgeFrames":1,"driftTolerance":200000000,"debounce":2},` +
		`"opened":"2026-08-14T12:00:00Z"}`)
	var old ConfigurationOpened
	if err := json.Unmarshal(logged, &old); err != nil {
		t.Fatal(err)
	}
	lock, err = TimingLockAt([]TimelineEvent{old}, lockEpoch.Add(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if lock.ReferenceVideo != "" {
		t.Errorf("a row logged before the field existed adopted reference %q, want none", lock.ReferenceVideo)
	}
}
