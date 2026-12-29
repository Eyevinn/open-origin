package timing

import (
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// SameMap is the one question both renderers ask of a later Interval (dev-1076):
// did its anchor move the PTS→grid map of the Interval before it? An anchor
// restated along its own map (PushPast, PullBackTo, or simply a later point
// on it) is the same map. One that moved by a single tick or a single
// nanosecond is not, and neither is an encoder that restarted its timestamps.

func TestSameMapHoldsExactlyWhenEveryTimestampLandsWhereItDid(t *testing.T) {
	t.Parallel()
	const timescale = 240000
	grid := api.GridConfig{
		Timescale:         timescale,
		SegmentDuration:   2 * timescale,
		AvailabilityStart: time.Unix(0, 0).UTC(),
	}
	a := api.TimingAnchor{PTS: 2400000, At: time.Date(2026, time.August, 14, 11, 0, 10, 0, time.UTC)}
	along := func(ticks int64, span time.Duration) api.TimingAnchor {
		return api.TimingAnchor{PTS: a.PTS + ticks, At: a.At.Add(span)}
	}
	position := SegmentAt(grid, a.At)

	for _, c := range []struct {
		name string
		b    api.TimingAnchor
		same bool
	}{
		{"the anchor itself", a, true},
		{"a later point on its map", along(10*timescale, 10*time.Second), true},
		{"an earlier point on its map", along(-3*timescale, -3*time.Second), true},
		{"a point a week along its map", along(7*24*3600*timescale, 7*24*time.Hour), true},
		{"a millisecond along its map", along(timescale/1000, time.Millisecond), true},
		{"the anchor pushed past an occupied cell", PushPast(a, grid, position+2), true},
		{"the anchor pulled back to an older cell", PullBackTo(a, grid, position-5), true},
		{"one tick later in PTS", along(1, 0), false},
		{"one nanosecond later in time", along(0, time.Nanosecond), false},
		{"a tick against the nanosecond that floors to it", along(1, 4166), false},
		{"a tick against the nanosecond above it", along(1, 4167), false},
		{"timestamps 100ms further than the instant", along(10*timescale+timescale/10, 10*time.Second), false},
		{"an encoder that restarted at PTS 0", api.TimingAnchor{PTS: 0, At: a.At.Add(10 * time.Second)}, false},
	} {
		if got := SameMap(a, c.b, timescale); got != c.same {
			t.Errorf("%s: SameMap = %v, want %v", c.name, got, c.same)
		}
	}
	// A TS feed whose 33-bit PTS rolled over between the two anchors, each
	// published from its 90 kHz value as Published does. A resumed stage counts
	// its wraps from zero, so the later anchor states the raw wrapped PTS.
	epoch := a.At
	ts := func(raw int64, after time.Duration) api.TimingAnchor {
		return api.TimingAnchor{PTS: Rescale(raw, MPEG2TSTimescale, timescale), At: epoch.Add(after)}
	}
	second := MPEG2TSTimescale
	beforeWrap := ptsWrap - 9*second
	for _, c := range []struct {
		name string
		a, b api.TimingAnchor
		same bool
	}{
		{"a feed that ran on through the wrap", ts(beforeWrap, 0), ts(second, 10*time.Second), true},
		{"a feed that ran on through three wraps", ts(beforeWrap, 0),
			ts((beforeWrap+200000*second)%ptsWrap, 200000*time.Second), true},
		{"an unwrapped anchor against a raw one", ts(ptsWrap+5*second, 0), ts(15*second, 10*time.Second), true},
		{"a feed 100ms further than its instant after the wrap", ts(beforeWrap, 0),
			ts(second+second/10, 10*time.Second), false},
		{"one 90 kHz tick off after the wrap", ts(beforeWrap, 0), ts(second+1, 10*time.Second), false},
		{"an encoder that restarted at PTS 0 after the wrap", ts(beforeWrap, 0), ts(0, 10*time.Second), false},
	} {
		if got := SameMap(c.a, c.b, timescale); got != c.same {
			t.Errorf("%s: SameMap = %v, want %v", c.name, got, c.same)
		}
	}
	// The wrap is read off the 90 kHz value an anchor was rescaled from, which a
	// timescale coarser than 90 kHz cannot restate.
	if coarse := int64(1000); SameMap(api.TimingAnchor{PTS: 8589934, At: epoch},
		api.TimingAnchor{PTS: 1000, At: epoch.Add(10 * time.Second)}, coarse) {
		t.Error("SameMap across a wrap at a 1 kHz timescale = true, want false")
	}
	if SameMap(a, a, 0) {
		t.Error("SameMap under a timescale of 0 = true, want false: no map is stated")
	}
}
