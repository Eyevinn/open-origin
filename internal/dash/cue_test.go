package dash

import (
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/dash-mpd/mpd"

	"github.com/Eyevinn/open-origin/internal/testgolden"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// Sections built by TSDuck 3.46: a 30 s break out of the network, its return, its
// cancellation, one time_signal that starts a 60 s break and the 30 s placement in
// it, and one that ends that placement and starts the next, of 15 s.
const (
	cueOut    = "FC302500000000000000FFF01405000012347FEFFE000DBBA0FE002932E0000100000000FEF4F623"
	cueIn     = "FC302000000000000000FFF00F05000012347F4FFE0036EE8000010000000042BAAD92"
	cueCancel = "FC301600000000000000FFF0050500001234FF00001945FF60"
	cueNested = "FC305700000000000000FFF00506FE000DBBA00041021443554549000000077FFF00005265C00000220101022943" +
		"554549000000087FFF00002932E00F1368747470733A2F2F612E6578616D706C652F3134010100006C7C2470"
	cueNext = "FC303F00000000000000FFF00506FE0036EE800029020F43554549000000087FBF00003501010216435545490000" +
		"00097FFF00001499700000340101000082BB2203"
)

// withCue logs a cue announced and splicing that long after epoch.
func withCue(t *testing.T, in api.ManifestInput, epoch time.Time, section string, announced, splice time.Duration,
) api.ManifestInput {
	t.Helper()
	in.Events = append(in.Events[:len(in.Events):len(in.Events)],
		api.SpliceCue{Section: cueBytes(t, section), Announced: epoch.Add(announced), Splice: epoch.Add(splice)})
	return in
}

func cueBytes(t *testing.T, section string) []byte {
	t.Helper()
	raw, err := hex.DecodeString(section)
	if err != nil {
		t.Fatalf("the test's own section is not hex: %v", err)
	}
	return raw
}

// stated is a document's events, each as its Period, its time after epoch, its
// duration and which section it carries.
func stated(t *testing.T, body string, epoch time.Time) string {
	t.Helper()
	var all []string
	for _, period := range parseMPD(t, body).Periods {
		if len(period.EventStreams) > 1 {
			t.Errorf("Period %s has %d EventStreams of one scheme, want at most 1", period.Id, len(period.EventStreams))
		}
		for _, stream := range period.EventStreams {
			if stream.SchemeIdUri != "urn:scte:scte35:2014:xml+bin" {
				t.Errorf("the EventStream's scheme is %q", stream.SchemeIdUri)
			}
			seen, last := map[uint64]bool{}, uint64(0)
			for _, event := range stream.Events {
				if seen[*event.Id] {
					t.Errorf("Period %s states event %d twice", period.Id, *event.Id)
				}
				if event.PresentationTime < last {
					t.Errorf("Period %s states its events out of order", period.Id)
				}
				seen[*event.Id], last = true, event.PresentationTime

				seconds := float64(event.PresentationTime-uint64(epoch.Unix())*uint64(*stream.Timescale)) / float64(*stream.Timescale)
				line := fmt.Sprintf("%s %gs", period.Id, seconds)
				if event.Duration != nil {
					line += fmt.Sprintf("+%gs", float64(*event.Duration)/float64(*stream.Timescale))
				}
				section, err := base64.StdEncoding.DecodeString(event.Signal.Binary.Value)
				if err != nil {
					t.Fatalf("the event's Binary is not base64: %v", err)
				}
				for name, sent := range map[string]string{"out": cueOut, "in": cueIn, "cancel": cueCancel, "nested": cueNested, "next": cueNext} {
					if strings.EqualFold(hex.EncodeToString(section), sent) {
						line += " " + name
					}
				}
				if event.Status != "" {
					line += " " + string(event.Status)
				}
				all = append(all, line)
			}
		}
	}
	return strings.Join(all, "; ")
}

func TestTheBreaksOfAChannelAreEvents(t *testing.T) {
	const second = time.Second
	in := input(renderEpoch.Add(20 * second))
	cue := func(in api.ManifestInput, section string, announced, splice time.Duration) api.ManifestInput {
		return withCue(t, in, renderEpoch, section, announced, splice)
	}
	late := in
	late.Window.From = renderEpoch.Add(10 * second)
	past := input(renderEpoch.Add(60 * second))
	past.Window.From = renderEpoch.Add(40 * second)
	programme := in
	programme.Window = api.Window{From: renderEpoch.Add(4 * second), To: renderEpoch.Add(12 * second)}

	for _, c := range []struct {
		name string
		in   api.ManifestInput
		want string
	}{
		{"ahead of the live edge", cue(in, cueOut, 18*second, 26*second), "cfg-7 26s+30s out"},
		{"inside a segment, at its own time", cue(in, cueOut, 2*second, 8400*time.Millisecond), "cfg-7 8.4s+30s out"},
		{"with its return, which lasts nothing",
			cue(cue(in, cueOut, 2*second, 8*second), cueIn, 9*second, 14*second), "cfg-7 8s+30s out; cfg-7 14s+0s in"},
		{"a section with two descriptors is one event, of the outer one's duration",
			cue(in, cueNested, 2*second, 8*second), "cfg-7 8s+60s nested"},
		{"a section that ends one placement and starts the next is the next one's start",
			cue(cue(in, cueNested, 2*second, 4*second), cueNext, 6*second, 12*second), "cfg-7 4s+60s nested; cfg-7 12s+15s next"},
		{"a cancelled splice is updated and not removed",
			cue(cue(in, cueOut, 18*second, 26*second), cueCancel, 19*second, 19*second), "cfg-7 26s+0s cancel update"},
		{"a moved splice point is the same event updated",
			cue(cue(in, cueOut, 18*second, 26*second), cueOut, 19*second, 27*second), "cfg-7 27s+30s out update"},
		{"a cancelled return is updated and not removed",
			cue(cue(cue(in, cueOut, 2*second, 8*second), cueIn, 15*second, 30*second), cueCancel, 17*second, 17*second),
			"cfg-7 8s+30s out; cfg-7 30s+0s cancel update"},
		{"a moved return is the same event updated",
			cue(cue(cue(in, cueOut, 2*second, 8*second), cueIn, 15*second, 30*second), cueIn, 17*second, 26*second),
			"cfg-7 8s+30s out; cfg-7 26s+0s in update"},
		{"a moved start keeps the return",
			cue(cue(cue(in, cueOut, 2*second, 26*second), cueIn, 3*second, 40*second), cueOut, 17*second, 28*second),
			"cfg-7 28s+30s out update; cfg-7 40s+0s in"},
		{"a break running over the document's start", cue(late, cueOut, 2*second, 8*second), "cfg-7 8s+30s out"},
		{"a break that returned early, until its planned end has left the window",
			cue(cue(late, cueOut, 2*second, 4*second), cueIn, 5*second, 8*second), "cfg-7 4s+30s out; cfg-7 8s+0s in"},
		{"a break whose planned end is before the document",
			cue(cue(past, cueOut, 2*second, 4*second), cueIn, 5*second, 8*second), ""},
		{"a programme has its own breaks and not the one after it",
			cue(cue(cue(programme, cueOut, second, 6*second), cueIn, 7*second, 8*second), cueOut, 9*second, 12*second),
			"cfg-7 6s+30s out; cfg-7 8s+0s in"},
	} {
		t.Run(c.name, func(t *testing.T) {
			for name, render := range renderers {
				if got := stated(t, mustRenderWith(t, render, c.in), renderEpoch); got != c.want {
					t.Errorf("%s states %q, want %q", name, got, c.want)
				}
			}
		})
	}
}

// TestAMovedSplicePointKeepsItsEventID: an MPD update may not remove an event with
// an @id, so the moved event has to be the one a player already holds.
func TestAMovedSplicePointKeepsItsEventID(t *testing.T) {
	last := func(in api.ManifestInput) uint64 {
		events := parseMPD(t, mustRender(t, in)).Periods[0].EventStreams[0].Events
		return *events[len(events)-1].Id
	}
	first := withCue(t, input(renderEpoch.Add(20*time.Second)), renderEpoch, cueOut, 18*time.Second, 26*time.Second)
	for name, then := range map[string]api.ManifestInput{
		"moved":     withCue(t, first, renderEpoch, cueOut, 19*time.Second, 27*time.Second),
		"cancelled": withCue(t, first, renderEpoch, cueCancel, 19*time.Second, 19*time.Second),
	} {
		if was, is := last(first), last(then); was != is {
			t.Errorf("%s, the event's id went from %d to %d", name, was, is)
		}
	}
	first = withCue(t, first, renderEpoch, cueIn, 18*time.Second, 56*time.Second)
	for name, then := range map[string]api.ManifestInput{
		"the return moved":     withCue(t, first, renderEpoch, cueIn, 27*time.Second, 50*time.Second),
		"the return cancelled": withCue(t, first, renderEpoch, cueCancel, 27*time.Second, 27*time.Second),
	} {
		then.NowMS = renderEpoch.Add(30 * time.Second).UnixMilli()
		if was, is := last(first), last(then); was != is {
			t.Errorf("%s, the event's id went from %d to %d", name, was, is)
		}
	}
}

// TestAnEventIsInThePeriodItsSplicePointFallsIn, on a document of two Periods,
// with one break starting exactly on the boundary and one running over it.
func TestAnEventIsInThePeriodItsSplicePointFallsIn(t *testing.T) {
	in := reanchored(reconfigureEpoch.Add(40*time.Second), api.PeriodPerInterval)
	boundary := time.Unix(2*reconfigureHandover, 0).Sub(reconfigureEpoch)
	in = withCue(t, in, reconfigureEpoch, cueNested, 0, boundary-4*time.Second)
	in = withCue(t, in, reconfigureEpoch, cueOut, boundary-3*time.Second, boundary)

	want := fmt.Sprintf("cfg-7 %gs+60s nested; cfg-7-i2 %gs+30s out", (boundary - 4*time.Second).Seconds(), boundary.Seconds())
	for name, render := range renderers {
		body := mustRenderWith(t, render, in)
		if got := stated(t, body, reconfigureEpoch); got != want {
			t.Errorf("%s states %q, want %q", name, got, want)
		}
		for _, period := range parseMPD(t, body).Periods {
			offset := time.Duration(period.EventStreams[0].PresentationTimeOffset/240000) * time.Second
			if start := time.Duration(*mustStart(t, period)); offset != start {
				t.Errorf("%s: Period %s starts at %s and its events count from %s", name, period.Id, start, offset)
			}
		}
	}
}

// TestAnEventIsOnTheTickOfItsPicture: the timeline holds a splice point cut to a
// nanosecond, and 1/240000 s is no whole number of them.
func TestAnEventIsOnTheTickOfItsPicture(t *testing.T) {
	grid := input(renderEpoch).Grid
	placed, err := timing.NewGrid(grid, 500*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	for _, tick := range []int64{1, 2, 3, 47, 8008, 239999} {
		ticks := renderEpoch.Unix()*grid.Timescale + tick
		at := placed.InstantOf(ticks, grid.Timescale)
		if got := nearestTick(at.Sub(grid.AvailabilityStart), grid.Timescale); got != ticks {
			t.Errorf("tick %d comes back as %d", ticks, got)
		}
	}
}

func mustStart(t *testing.T, period *mpd.Period) *mpd.Duration {
	t.Helper()
	if period.Start == nil {
		t.Fatalf("Period %s states no start", period.Id)
	}
	return period.Start
}

// TestTheBreaksAreAGolden pins both documents, which is what the DASH-IF validator
// reads: a break that ended, one that is running and one still ahead.
func TestTheBreaksAreAGolden(t *testing.T) {
	const second = time.Second
	in := input(renderEpoch.Add(40 * second))
	for _, c := range []struct {
		section           string
		announced, splice time.Duration
	}{{cueOut, 2 * second, 8 * second}, {cueIn, 12 * second, 18 * second}, {cueNested, 24 * second, 30 * second}, {cueOut, 38 * second, 44 * second}} {
		in = withCue(t, in, renderEpoch, c.section, c.announced, c.splice)
	}
	testgolden.Assert(t, "manifest.mpd", []byte(mustRender(t, in)))
	testgolden.Assert(t, "timeline.mpd", []byte(mustRenderTimeline(t, in)))
}
