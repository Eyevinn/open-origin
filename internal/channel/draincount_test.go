package channel

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"testing"

	"github.com/Eyevinn/open-origin/internal/config"
	"github.com/Eyevinn/open-origin/internal/hub"
	"github.com/Eyevinn/open-origin/internal/monitor"
	"github.com/Eyevinn/open-origin/internal/testsupport"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// The count for units the hub's pipeline drains after the sink has returned
// (dev-885). This package's stage builder registers that count, and it lands on
// open_origin_dropped_units_total's sink edge with each unit's own track, read back
// off /metrics. The hub's balance test registers a count of its own; this file
// checks the builder's registration, with a scripted source and sink around the
// real builder.

// TestWhatAPipelineDrainsAfterTheSinkReturnsIsCountedOnSink is dev-885's wiring:
// the stages this package builds register the count the hub's pipeline calls
// for each unit it drains from the sink's input once the sink has returned, and
// that count lands on open_origin_dropped_units_total's sink edge with the unit's
// own track. The hub's own balance test registers a count of its own; this one
// is the builder's registration, read back off /metrics.
//
// The stages are the real builder's, run for what it registers on the stage
// options, around a scripted pair: the source sends six units, alternating
// video and audio, which the sink takes, and five more once the sink has
// returned at the stop, which only the pipeline's drain reads.
func TestWhatAPipelineDrainsAfterTheSinkReturnsIsCountedOnSink(t *testing.T) {
	t.Parallel()
	const before, after = 6, 5
	tracks := []api.TrackID{"v720", "a-main"}

	cfg, err := config.Load(config.FromBytes("config.cue", fmt.Appendf(nil, declaredDocument, 5000, captureVideoPID)))
	if err != nil {
		t.Fatalf("loading the document: %v", err)
	}
	health := monitor.NewHealth(timing.NewScriptedClock(sinkEpoch))
	built := Stages(Options{Health: health})

	stages := func(o hub.StageOptions) (hub.Source, hub.Sink) {
		// The real builder, for the count it registers on o; its source and
		// sink are never run.
		built(o)

		returned := make(chan struct{})
		source := func(ctx context.Context) (<-chan api.MediaUnit, <-chan api.SourceEvent, error) {
			media := make(chan api.MediaUnit)
			events := make(chan api.SourceEvent)
			go func() {
				defer close(events)
				defer close(media)
				send := func(n int) {
					for i := range n {
						media <- api.MediaUnit{TrackID: tracks[i%len(tracks)]}
					}
				}
				send(before)
				<-returned
				send(after)
				<-ctx.Done()
			}()
			return media, events, nil
		}
		sink := func(_ context.Context, in <-chan api.MediaUnit, _ <-chan api.SourceEvent) error {
			defer close(returned)
			for range before {
				<-in
			}
			<-o.Graceful
			return nil
		}
		return source, sink
	}

	channels := hub.New(hub.Options{
		Config: cfg,
		Clock:  timing.NewScriptedClock(sinkEpoch),
		Logger: slog.New(slog.DiscardHandler),
		Stages: stages,
	})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	channels.Start(ctx)

	stop, release := context.WithTimeout(t.Context(), testsupport.WaitCap(t))
	defer release()
	if err := channels.Stop(stop); err != nil {
		t.Fatalf("Stop: %v", err)
	}

	scraped := scrapeHealth(t, health)
	for track, want := range map[api.TrackID]int{"v720": 3, "a-main": 2} {
		series := fmt.Sprintf(`open_origin_dropped_units_total{channel="ch-a",edge="sink",track=%q} %d`, track, want)
		if !strings.Contains(scraped, series+"\n") {
			t.Errorf("want %s: the units the pipeline drained after the sink returned are not counted on "+
				"the sink edge with their track (dev-885)\n%s", series, grepLines(scraped, `edge="sink"`))
		}
	}
}

// grepLines is the lines of s that contain substr.
func grepLines(s, substr string) string {
	var kept []string
	for line := range strings.SplitSeq(s, "\n") {
		if strings.Contains(line, substr) {
			kept = append(kept, line)
		}
	}
	return strings.Join(kept, "\n")
}
