package main

import (
	"errors"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/channel"
	"github.com/Eyevinn/open-origin/internal/config"
	"github.com/Eyevinn/open-origin/internal/store"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// The hub's Release and Forget hooks as serve wires them (dev-785): a released
// channel gives back its store window one window later and keeps its health
// series, preview and slate, and a forgotten one loses all of them. When the hub
// calls each hook is internal/hub's release_test.go.

// TestTheHubsForgetAndReleaseReachWhatTheNodeHolds is dev-785's wiring: the hooks
// serve hands the hub. A channel that failed or stopped and stays configured
// (release) gives back its store window one window later and keeps its health
// series, preview and slate; a channel a reapply removed (forget) loses all of
// them, its slate generator included.
func TestTheHubsForgetAndReleaseReachWhatTheNodeHolds(t *testing.T) {
	const window, d = 20 * time.Second, 2 * time.Second
	stopped := time.Date(2026, time.October, 9, 12, 0, 0, 0, time.UTC)
	last := int64(stopped.Sub(time.Unix(0, 0)) / d)
	cfg := config.ChannelConfig{}
	cfg.Filler.Appearance = config.FillerAppearance{Pattern: "bars"}

	for _, hook := range []string{"release", "forget"} {
		t.Run(hook, func(t *testing.T) {
			segments := store.NewMemory(store.Options{
				Retention: func(api.ChannelID) store.Retention {
					return store.Retention{Window: window, SegmentDuration: d}
				},
			})
			ref := api.TrackRef{Channel: "ch-a", ConfigID: 1, Track: "v0"}
			_ = segments.RecordConfiguration(ref.Channel, api.ConfigurationOpened{ConfigID: 1, Grid: api.GridConfig{
				SegmentDuration:   int64(d) * 240000 / int64(time.Second),
				Timescale:         240000,
				FrameRate:         api.Rational{Num: 25, Den: 1},
				AvailabilityStart: time.Unix(0, 0).UTC(),
			}})
			session, err := segments.OpenWrite(t.Context(), api.WriteScope{Channel: ref.Channel, ConfigID: 1})
			if err != nil {
				t.Fatal(err)
			}
			if err := session.PutInit(ref.Track, 1, []byte("init")); err != nil {
				t.Fatal(err)
			}
			for seg := last - 3; seg <= last; seg++ {
				if err := session.AppendChunk(ref.Track, seg, []byte("media")); err != nil {
					t.Fatal(err)
				}
				if err := session.CompleteSegment(ref.Track, seg); err != nil {
					t.Fatal(err)
				}
			}
			_ = session.Close()

			slates := channel.NewSlates(nil)
			generator := slates.For(ref.Channel, cfg)
			view := &forgottenView{}
			forget, release := channelForgets(segments, slates, view)
			if hook == "release" {
				release(ref.Channel)
			} else {
				forget(ref.Channel)
			}

			for now := stopped; !now.After(stopped.Add(window + time.Minute)); now = now.Add(10 * time.Second) {
				segments.SweepRemoved(now)
			}
			if _, _, err := segments.Read(ref, last); !errors.Is(err, store.ErrNotFound) {
				t.Errorf("after %s, ch-a's last position a window and a minute after it stopped: %v, "+
					"want ErrNotFound: its window, packs and quota share are still held", hook, err)
			}
			keeps := hook == "release"
			if again := slates.For(ref.Channel, cfg); (again == generator) != keeps {
				t.Errorf("after %s, ch-a's slate generator kept: %v, want %v", hook, again == generator, keeps)
			}
			if forgotten := view.forgotten == 1; forgotten == keeps {
				t.Errorf("after %s, ch-a's health and preview were forgotten %d times, want %d",
					hook, view.forgotten, map[bool]int{true: 0, false: 1}[keeps])
			}
		})
	}
}

// forgottenView stands in for the health store, the preview cells and the
// decoder, which channelForgets treats alike.
type forgottenView struct{ forgotten int }

func (v *forgottenView) Forget(api.ChannelID) { v.forgotten++ }
