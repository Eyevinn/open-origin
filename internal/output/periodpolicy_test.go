package output

import (
	"testing"
	"time"

	"github.com/Eyevinn/fluxpackr/internal/store"
	"github.com/Eyevinn/fluxpackr/internal/timeline"
	"github.com/Eyevinn/fluxpackr/internal/timing"
	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// TestEachIntervalRecordsThePeriodPolicyInForceWhenItOpened is #1063's write
// half: the writer reads periodPolicy as each Interval opens and stamps the
// answer on that Interval's row. An edit between two Intervals reaches the
// next one only, and the rows already written keep what they said, so the DASH
// renderer, which reads the rows, renders every Interval under the policy it
// opened with. The default is recorded as empty, so a default channel's rows
// are the rows it wrote before the field existed.
func TestEachIntervalRecordsThePeriodPolicyInForceWhenItOpened(t *testing.T) {
	policy := api.PeriodPerConfiguration
	events := timeline.New()
	t.Cleanup(func() { _ = events.Close() })
	writer, err := NewWriter(t.Context(), WriterOptions{
		Channel:     "ch-a",
		ConfigID:    1,
		Store:       store.NewMemory(store.Options{}),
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
		Inits: []Init{
			{Ref: api.InitRef{Track: "v720", Version: 1, ParamSets: videoParamSets}, Data: []byte("video-init-bytes")},
		},
		Anchor:       api.TimingAnchor{PTS: 0, At: originEpoch},
		Window:       60 * time.Second,
		PeriodPolicy: func(api.ChannelID) string { return policy },
	})
	if err != nil {
		t.Fatalf("NewWriter: %v", err)
	}
	t.Cleanup(func() { _ = writer.Close() })

	for i, next := range []string{api.PeriodPerInterval, api.PeriodPerConfiguration} {
		policy = next
		at := originEpoch.Add(time.Duration(i+1) * 10 * time.Second)
		if err := writer.StartInterval(api.IntervalBoundary{
			IntervalID: api.IntervalID(i + 2),
			Anchor:     api.TimingAnchor{PTS: int64(i+1) * 900000, At: at},
			Reason:     api.IntervalAnchorBroken,
			At:         at,
		}); err != nil {
			t.Fatalf("StartInterval %d: %v", i+2, err)
		}
	}

	log, err := events.QueryChannel("ch-a", time.Time{}, time.Time{})
	if err != nil {
		t.Fatalf("QueryChannel: %v", err)
	}
	got := map[api.IntervalID]string{}
	for _, event := range log {
		if opened, ok := event.(api.IntervalOpened); ok {
			got[opened.IntervalID] = opened.PeriodPolicy
		}
	}
	want := map[api.IntervalID]string{
		1: "",
		2: api.PeriodPerInterval,
		3: "",
	}
	for id, policy := range want {
		if got[id] != policy {
			t.Errorf("Interval %d recorded periodPolicy %q, want %q (the value in force when it opened)",
				id, got[id], policy)
		}
	}
}
