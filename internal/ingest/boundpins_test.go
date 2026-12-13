package ingest

import (
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/packager"
	"github.com/Eyevinn/open-origin/internal/timing"
)

// testBackstop is the packager's deadline backstop on a channel at the
// defaults, a 60 s window on a 2 s grid: what internal/channel hands an
// inherited-timeline test's CompositeOptions.DeadlineBackstop.
var testBackstop = packager.DeadlineBackstop(60*time.Second, 2*time.Second)

// TestTheVisibleIngestBoundsAreTheirDerivedValues pins the CMAF-Ingest and
// door-limiter bounds a publisher or operator meets against the literal each
// gives (#2672 item 6, #2677), so a moved derivation is a red row rather than
// a changed refusal nobody saw.
func TestTheVisibleIngestBoundsAreTheirDerivedValues(t *testing.T) {
	// too-many-samples: the reader's fragment ceiling at E-AC-3's 187.5 units
	// a second, and 4096 on a reader nothing caps.
	for _, row := range []struct {
		ceiling time.Duration
		want    int
	}{
		{8 * time.Second, 1500},  // a CMAF-Ingest door at the default sourceIdleTimeout
		{12 * time.Second, 2250}, // one raised for 12 s fragments
		{21 * time.Second, 3937}, // the last whole second under the cap
		{22 * time.Second, 4096}, // capped from about 21.8 s (#2731 review r2 B4)
		{time.Hour, 4096},        // not 675000, past what a moof can declare
		{0, 4096},                // hls-pull, and a door with sourceIdleTimeout "0s"
	} {
		if got := fragmentSamples(row.ceiling); got != row.want {
			t.Errorf("fragmentSamples(%s) is %d, want %d", row.ceiling, got, row.want)
		}
	}
	// Two fragments of back-pressure headroom at the default.
	if ingestUnitBuffer != 3000 {
		t.Errorf("ingestUnitBuffer is %d, want 3000: two fragments of 1500", ingestUnitBuffer)
	}

	// tfdt-not-wallclock: the packager's backstop, the window's positions.
	for _, row := range []struct {
		window, d time.Duration
		want      int64
	}{
		{60 * time.Second, 2 * time.Second, 30}, // the defaults
		{4 * time.Hour, 2 * time.Second, 7200},  // the default window with node.segdir
		{60 * time.Second, 6 * time.Second, 10}, // a longer d
	} {
		if got := wallclockPositions(packager.DeadlineBackstop(row.window, row.d)); got != row.want {
			t.Errorf("the wall-clock bound at window %s, d %s is %d positions, want %d",
				row.window, row.d, got, row.want)
		}
	}

	// attempts and bytes: the attempt and byte-budget tables refuse an
	// untracked source past this. Not derived: #2677's recommended
	// derivation refused a second source inside the minute on a door of one
	// connection (doorlimits_test.go), so it waits on the user.
	if maxTrackedSources != 4096 {
		t.Errorf("maxTrackedSources is %d, want 4096", maxTrackedSources)
	}
}

// TestTheWallclockBoundFollowsTheChannelsBackstop: on a channel at the
// defaults (60 s window, 2 s grid) a first fragment 30 positions from this
// node's clock is taken and one 31 positions away is refused. It was 10000
// positions, 5.6 hours.
func TestTheWallclockBoundFollowsTheChannelsBackstop(t *testing.T) {
	arrival := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	const timescale = 90000
	d := int64(2 * timescale)
	first := arrival.Unix() / 2 * d
	for _, row := range []struct {
		positions int64
		want      string
	}{{30, ""}, {31, RefusedTfdtNotWallclock}} {
		session := videoSession(CompositeOptions{
			SegmentDuration:  2 * time.Second,
			Timescale:        timing.VideoTimescale,
			DeadlineBackstop: packager.DeadlineBackstop(60*time.Second, 2*time.Second),
		})
		body := encodeInit(t, testAVCInit(t, timescale))
		body = append(body, testFragment(t, 1, uint64(first-row.positions*d),
			testVideoSamples(2, timescale), 48)...)
		if _, reason := deliverBody(t, session, body, arrival); reason != row.want {
			t.Errorf("a first fragment %d positions behind the clock gave %q, want %q",
				row.positions, reason, row.want)
		}
	}
}

// TestTheRatifiedBoundsAreTheValuesTheDocumentsState pins four bounds an operator
// or publisher can see to the literal each document states, so that moving one
// fails here and not only in a test that builds its input from the symbol (#2672).
// The right-hand column is written out, never computed from the constant: a pin
// that read its own symbol would agree with any value.
//
// The bounds are ratified as they are (constants audit, group B, 2026-12-10).
// maxSamplesPerFragment, maxWallclockPositions, maxTrackedSources and
// MaxArrivalSilence are not here: #2677 derives them, and a literal pinned now
// would be undone there.
func TestTheRatifiedBoundsAreTheValuesTheDocumentsState(t *testing.T) {
	for _, pin := range []struct {
		name string
		got  int64
		want int64
		says string
	}{
		{"maxIngestPath", maxIngestPath, 1024, "runbook.md: a path over 1024 bytes is path-too-long"},
		{"defaultFragmentBudget", defaultFragmentBudget, 16 * 1024 * 1024, "user-guide.md: fragment size 16 MiB"},
		{"defaultWindow", defaultWindow, 16, "user-guide.md: a 16-datagram reorder window"},
		{"rebindGrace over redialDelay", int64(rebindGrace / redialDelay), 5, "cmafingest.go: five redials"},
	} {
		if pin.got != pin.want {
			t.Errorf("%s is %d, want %d (%s)", pin.name, pin.got, pin.want, pin.says)
		}
	}
}
