package channel

import (
	"bytes"
	"slices"
	"testing"

	"github.com/Eyevinn/open-origin/internal/monitor"
	"github.com/Eyevinn/open-origin/internal/store"
	"github.com/Eyevinn/open-origin/internal/timeline"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// TestADamagedSPSCostsTwoConfigurationsOnlyWhenItStillBuildsAnInit is
// DEMUX-10's note on one corrupted SPS (dev-1065, dev-1113): on a continuous
// timeline, the third GOP's IDR states a damaged copy of the channel's SPS and
// the fourth GOP's IDR states the intact one again.
//
// A damage the init builder can still read, here level_idc one bit down (3.1
// to 3.0), is a different init: the damaged set opens Configuration 2 and the
// intact one returning opens Configuration 3, two boundaries, nothing dropped.
// A damage it cannot read, the SPS cut after its level byte, opens none: the
// track is quarantined, its unit and every v720 unit after it dropped and
// counted until the intact set returns, which joins Configuration 1 again.
// No door hands such a set to the sink: over every door the demuxer or the
// ingest refuses it first (es/avc.go's checkSPSBounds, cmafread.go's and
// ertmp.go's init checks), so this arm pins the sink's backstop for a set that
// reaches it unpackageable.
func TestADamagedSPSCostsTwoConfigurationsOnlyWhenItStillBuildsAnInit(t *testing.T) {
	t.Parallel()
	const damagedAt, intactAt = 2 * reconfGOP, 3 * reconfGOP
	levelDown := bytes.Clone(reconf720SPS)
	levelDown[3] ^= 0x01
	for _, tc := range []struct {
		name           string
		damaged        []byte
		configurations []api.ConfigID
		dropped        int
	}{
		{"it still builds an init", levelDown, []api.ConfigID{1, 2, 3}, 0},
		{"the init builder refuses it", reconf720SPS[:4], []api.ConfigID{1}, intactAt - damagedAt},
	} {
		t.Run(tc.name, func(t *testing.T) {
			segments := store.NewMemory(store.Options{})
			events := timeline.New()
			t.Cleanup(func() { _ = events.Close() })
			options := sinkOptions(segments, events, sinkEpoch)
			states := &recordingStates{}
			options.Report = states
			sink := NewSink(options)

			units := reconfigureUnits(sinkEpoch)
			for i := range units {
				unit := &units[i]
				if unit.TrackID != "v720" {
					continue
				}
				switch unit.PTS {
				case damagedAt * reconfVideoStep:
					unit.ParamSets = &api.ParamSets{Codec: api.CodecAVC, Records: [][]byte{tc.damaged, reconfPPS}}
				case intactAt * reconfVideoStep:
					unit.ParamSets = &api.ParamSets{Codec: api.CodecAVC, Records: [][]byte{reconf720SPS, reconfPPS}}
				}
			}

			in := make(chan api.MediaUnit)
			go func() {
				defer close(in)
				for _, unit := range units {
					in <- unit
				}
			}()
			if err := sink.Drain(t.Context(), in, nil); err != nil {
				t.Fatalf("a damaged SPS failed the channel: %v", err)
			}

			var opened []api.ConfigID
			for _, event := range (trunkRun{events: events}).timelineEvents(t) {
				if configuration, ok := event.(api.ConfigurationOpened); ok {
					opened = append(opened, configuration.ConfigID)
				}
			}
			if !slices.Equal(opened, tc.configurations) {
				t.Errorf("the log opened Configurations %v, want %v", opened, tc.configurations)
			}
			if got := states.droppedOnTracks(monitor.EdgeSink)["v720"]; got != tc.dropped {
				t.Errorf("%d v720 units were dropped on %q, want %d", got, monitor.EdgeSink, tc.dropped)
			}
			if len(sink.unpackageable) != 0 {
				t.Errorf("the intact set did not release the quarantine: %v", sink.unpackageable)
			}
		})
	}
}
