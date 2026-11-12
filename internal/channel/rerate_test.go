package channel

import (
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/Eyevinn/fluxpackr/internal/monitor"
	"github.com/Eyevinn/fluxpackr/internal/store"
	"github.com/Eyevinn/fluxpackr/internal/timeline"
	"github.com/Eyevinn/fluxpackr/internal/timing"
	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// A frame-rate change is the one Configuration-opening change the bitstream
// states nowhere. No parameter set carries a frame rate, so under the sink's
// original rule — ParamSets mints, anything else re-anchors — a stream that
// settled at a new rate could only ever re-anchor, into a grid that no longer
// described it. This file is the channel-level half of TIME-5's answer: the
// timing stage reaches classify's VerdictRerated and stamps
// GridUnit.Reconfigures, and the sink mints instead of re-anchoring.
//
// internal/timing's rate_test.go is the layer under it —
// TestARunThatSettledAtANewRateOpensAConfiguration — and it states why such a
// run reaches classify in the first place.

// TestASettledFrameRateMintsAConfigurationAndNoInterval is the criterion: a new
// ConfigID whose grid carries the new rate, exactly one more
// ConfigurationOpened row, one format adoption counted as "rate", and
// fluxpackr_reanchors_total flat.
func TestASettledFrameRateMintsAConfigurationAndNoInterval(t *testing.T) {
	t.Parallel()
	segments := store.NewMemory(store.Options{})
	events := timeline.New()
	t.Cleanup(func() { _ = events.Close() })

	health := monitor.NewHealth(timing.NewScriptedClock(sinkEpoch))
	report := health.Channel("ch-a")

	options := sinkOptions(segments, events, sinkEpoch)
	options.Report = report
	// Three, so the resumed run is judged inside one GOP rather than after
	// eight frames of the new rate — the shape ADR-0008's debounce has on a
	// change the encoder made deliberately.
	options.Classification = api.ClassificationPolicy{JudgeFrames: 1, DriftTolerance: time.Second, Debounce: 3}
	sink := NewSink(options)

	in := make(chan api.MediaUnit)
	go func() {
		defer close(in)
		for _, unit := range rerateUnits(sinkEpoch) {
			in <- unit
		}
	}()
	if err := sink.Drain(t.Context(), in, nil); err != nil {
		t.Fatalf("Drain: %v", err)
	}

	run := trunkRun{sink: sink, segments: segments, events: events}
	var opened []api.ConfigurationOpened
	intervals := 0
	for _, event := range run.timelineEvents(t) {
		switch typed := event.(type) {
		case api.ConfigurationOpened:
			opened = append(opened, typed)
		case api.IntervalOpened:
			intervals++
		}
	}

	if len(opened) != 2 {
		t.Fatalf("the log holds %d ConfigurationOpened rows, want 2 — one per rate", len(opened))
	}
	if got, want := opened[0].Grid.FrameRate, (api.Rational{Num: 25, Den: 1}); got != want {
		t.Errorf("the first Configuration's rate is %d/%d, want %d/%d", got.Num, got.Den, want.Num, want.Den)
	}
	if got, want := opened[1].Grid.FrameRate, (api.Rational{Num: 50, Den: 1}); got != want {
		t.Errorf("the second Configuration's rate is %d/%d, want %d/%d", got.Num, got.Den, want.Num, want.Den)
	}
	// One Interval per Configuration and not one more. Every Configuration
	// opens with an Interval — that is what an Interval is — so what a rate
	// change must not add is a *third*: a broken anchor under the Configuration
	// it just minted. fluxpackr_reanchors_total below is the same statement
	// from the operator's side, and it is the one the criterion names.
	if intervals != len(opened) {
		t.Errorf("a settled rate change left %d Intervals against %d Configurations,"+
			" want one each: a Configuration change is not a broken anchor (TIME-8)",
			intervals, len(opened))
	}

	exported := scrapeHealth(t, health)
	if want := `fluxpackr_format_adoptions_total{channel="ch-a",outcome="rate",track="v720"} 1`; !strings.Contains(exported, want) {
		t.Errorf("the rate adoption was not counted:\nwant %s\ngot:\n%s", want, exported)
	}
	for _, cause := range timing.ReanchorCauses() {
		if series := `fluxpackr_reanchors_total{cause="` + string(cause) + `",channel="ch-a"} 0`; !strings.Contains(exported, series) {
			t.Errorf("fluxpackr_reanchors_total moved for a rate change (want %s):\n%s", series, exported)
		}
	}
}

// rerateUnits is an encoder that ran at 25 fps, stopped, was reconfigured to
// 50 fps, and came back: a jump past DriftTolerance whose resumed run steps at
// the new rate on the same 90 kHz clock.
//
// The jump is what puts the resumed run in the evidence buffer at all —
// `anomalous` is the entry trigger and TIME-8 keeps it exactly as it is — and
// ADR-0008 says that is what a real frame-rate change looks like: "A format /
// frame-rate change on a real feed rarely happens frame-to-frame — the encoder
// reconfigures".
func rerateUnits(base time.Time) []api.MediaUnit {
	const (
		settled = 150 // three 2 s GOPs at 25 fps
		resumed = 200 // four at 50 fps
		newStep = reconfVideoStep / 2
		jump    = 10 * int64(90000)
	)
	arrival := func(elapsed int64) time.Time {
		return base.Add(time.Duration(elapsed) * time.Second / 90000)
	}

	var units []api.MediaUnit
	for frame := range settled {
		pts := int64(frame) * reconfVideoStep
		unit := api.MediaUnit{
			TrackID:      "v720",
			Payload:      []byte{0x00, 0x00, 0x00, 0x01, byte(frame)},
			PTS:          pts,
			DTS:          pts,
			ArrivalTS:    arrival(pts),
			RandomAccess: frame%reconfGOP == 0,
		}
		if frame == 0 {
			unit.ParamSets = &api.ParamSets{Codec: api.CodecAVC, Records: [][]byte{reconf720SPS, reconfPPS}}
		}
		units = append(units, unit)
	}
	for frame := range resumed {
		elapsed := int64(settled)*reconfVideoStep + int64(frame)*newStep
		pts := int64(settled)*reconfVideoStep + jump + int64(frame)*newStep
		units = append(units, api.MediaUnit{
			TrackID:      "v720",
			Payload:      []byte{0x00, 0x00, 0x00, 0x01, byte(frame)},
			PTS:          pts,
			DTS:          pts,
			ArrivalTS:    arrival(elapsed),
			RandomAccess: frame%(2*reconfGOP) == 0,
		})
	}

	// Audio runs through the whole thing unchanged, which is what makes the
	// Configuration the sink mints a complete one.
	for frame := range 750 {
		pts := int64(frame) * reconfAudioStep
		unit := api.MediaUnit{
			TrackID:      "a-main",
			Payload:      []byte{0x21, byte(frame)},
			PTS:          pts,
			DTS:          pts,
			ArrivalTS:    arrival(pts),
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

// scrapeHealth renders the health collector's series the way an operator reads
// them: through the /metrics route rather than out of the registry, which is
// internal/monitor's own test convention copied rather than imported (a _test
// file cannot be).
func scrapeHealth(t *testing.T, health *monitor.Health) string {
	t.Helper()

	metrics := monitor.NewMetrics()
	metrics.RegisterHealth(health)
	handler := promhttp.HandlerFor(metrics.Registry(), promhttp.HandlerOpts{})
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if response.Code != http.StatusOK {
		t.Fatalf("GET /metrics = %d", response.Code)
	}
	return response.Body.String()
}
