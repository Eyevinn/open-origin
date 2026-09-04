package dash

import (
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/fluxpackr/internal/timing"
	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// A restart is a real discontinuity, and #39 is what the two documents used to
// say about one. With `segdir` configured the previous run's committed packs are
// still on the volume and still fetchable — that is OUT-8 working — so the store
// answers RetainedFrom with a floor a whole window back and the MPD went on
// advertising `timeShiftBufferDepth="PT1M"`. The media playlist next to it
// listed the positions this process had produced and nothing else, because
// internal/hls floors every run at its Configuration's handover
// (TestTheWindowNeverPrecedesTheAnchor). One segment set, two documents, two
// different answers to "how far back may I seek", and the disagreement was
// invisible until somebody restarted a node.
//
// The decision is to clamp the MPD to what this process has produced: both
// documents start at the live edge after a restart, and the spilled bytes stay
// fetchable by direct URL without being advertised as seekable range. The depth
// is real only for the tracks and positions the startup sweep actually adopted,
// and @timeShiftBufferDepth has no way to say "this much, but only here" — so
// two manifests that agree and under-promise beat one that over-promises and one
// that under-reports.
//
// What makes this safe to do at all is the negative case below: the clamp is
// read off the timeline the renderer already projects from, so a node that has
// been running longer than its window has a handover below that window and pays
// nothing. Getting that wrong would cost every running node its DVR silently,
// which is why it is asserted first and separately.

// upFor is the fixture the whole file turns on: a channel whose log begins `age`
// before the view instant. A restart is exactly that and nothing more — the
// standalone profile keeps the log in process (docs/user-guide.md §9.4), so the
// new process opens a Configuration and an Interval at the instant it came back,
// and a node six seconds past a restart is indistinguishable from a channel six
// seconds old. The window still asks for a minute either way.
//
// It claims no retention floor. The floor is the other clamp on the same
// attribute, and a fixture that carried one everywhere would let the two rescue
// each other: a handover clamp broken in the widening direction still renders
// the right literal if a floor happens to sit at the window's own start. Each
// test states the floor it is actually about.
func upFor(at time.Time, age time.Duration) api.ManifestInput {
	in := input(at)
	restart := at.Add(-age)
	in.Events = []api.TimelineEvent{
		api.ConfigurationOpened{
			ConfigID: 7,
			Grid:     in.Grid,
			Tracks:   []api.TrackID{"a-main", "v720"},
			Opened:   restart,
		},
		api.IntervalOpened{
			ConfigID:   7,
			IntervalID: 1,
			Anchor:     api.TimingAnchor{PTS: 0, At: restart},
			Opened:     restart,
		},
	}
	return in
}

// spilled is the previous run's window, still on the volume and still
// retrievable: the floor a node with `segdir` configured reports after a restart
// has swept the committed packs back in. It is the truth about the store, and
// #39 is that it is not the truth about this document.
func spilled(in api.ManifestInput, at time.Time) api.ManifestInput {
	floor := timing.SegmentAt(in.Grid, at.Add(-time.Minute))
	in.RetainedFrom = map[api.TrackID]int64{"v720": floor, "a-main": floor}
	return in
}

// TestARunningNodeStillAdvertisesItsWholeConfiguredWindow is the negative case,
// and it is the one that matters. The clamp below is a floor on every document
// this renderer produces, not a restart-only branch, so a node that has been up
// for an hour has to go on advertising the minute its operator configured. A
// clamp that quietly cost every running channel its DVR would be a far worse
// defect than the one #39 reports.
func TestARunningNodeStillAdvertisesItsWholeConfiguredWindow(t *testing.T) {
	at := renderEpoch.Add(time.Hour)
	in := upFor(at, time.Hour)

	for name, body := range map[string]string{
		"manifest.mpd": mustRender(t, in),
		"timeline.mpd": mustRenderTimeline(t, in),
	} {
		if want := `timeShiftBufferDepth="PT1M"`; !strings.Contains(body, want) {
			t.Errorf("%s does not carry %s — a node that never restarted lost the window it was "+
				"configured with:\n%s", name, want, body)
		}
	}
}

// TestARestartedNodeAdvertisesOnlyWhatThisProcessHasProduced is #39 itself. The
// retention floor says a minute is still fetchable and it is telling the truth;
// the depth is six seconds anyway, because six seconds is what this process's
// timeline covers.
func TestARestartedNodeAdvertisesOnlyWhatThisProcessHasProduced(t *testing.T) {
	at := renderEpoch.Add(time.Hour)
	in := spilled(upFor(at, 6*time.Second), at)

	for name, body := range map[string]string{
		"manifest.mpd": mustRender(t, in),
		"timeline.mpd": mustRenderTimeline(t, in),
	} {
		if want := `timeShiftBufferDepth="PT6S"`; !strings.Contains(body, want) {
			t.Errorf("%s does not carry %s:\n%s", name, want, body)
		}
		if unwanted := `timeShiftBufferDepth="PT1M"`; strings.Contains(body, unwanted) {
			t.Errorf("%s still advertises %s over a timeline that begins six seconds ago:\n%s",
				name, unwanted, body)
		}
	}
}

// TestTheAdvertisedDepthNamesNoInstantTheSegmentRunDoesNot is the consistency
// the clamp buys, stated inside this package rather than across the two
// protocols: the SegmentTimeline enumerates from the handover already, so a
// depth reaching below its first S@t would be one document contradicting itself.
// The instants are compared rather than the literals, because "PT6S" and a
// first S at the sixth-second boundary agreeing by coincidence is exactly what a
// literal-only assertion would call a pass.
func TestTheAdvertisedDepthNamesNoInstantTheSegmentRunDoesNot(t *testing.T) {
	at := renderEpoch.Add(time.Hour)
	in := spilled(upFor(at, 6*time.Second), at)

	handover := timing.SegmentAt(in.Grid, at.Add(-6*time.Second))
	block := representationBlock(t, mustRenderTimeline(t, in), "v720")
	if want := `t="` + decimalDash(dashSegmentTime(handover)) + `"`; !strings.Contains(block, want) {
		t.Fatalf("the S run does not begin at the handover (%s):\n%s", want, block)
	}

	// The depth reaches back exactly to that same S, and no further.
	reach := at.Sub(timing.InstantOfSegment(in.Grid, handover))
	if reach != 6*time.Second {
		t.Fatalf("the S run begins %v back, so the fixture is not the six seconds this asserts", reach)
	}
	if body := mustRender(t, in); !strings.Contains(body, `timeShiftBufferDepth="PT6S"`) {
		t.Errorf("the depth does not stop where the S run starts (%v back):\n%s", reach, body)
	}
}

// TestARetentionFloorAboveTheHandoverStillNarrowsTheDepth: the two clamps are
// floors of different kinds — one per Configuration, from the log, and one per
// track, from the local tiers — and the deeper of the two has to win. A restart
// that also lost some of what it produced since must not advertise back to its
// handover.
func TestARetentionFloorAboveTheHandoverStillNarrowsTheDepth(t *testing.T) {
	at := renderEpoch.Add(time.Hour)
	in := upFor(at, 20*time.Second)
	held := timing.SegmentAt(in.Grid, at.Add(-8*time.Second))
	in.RetainedFrom = map[api.TrackID]int64{"v720": held, "a-main": held}

	if body := mustRender(t, in); !strings.Contains(body, `timeShiftBufferDepth="PT8S"`) {
		t.Errorf("the depth followed the handover past a floor above it:\n%s", body)
	}
}

// TestTwoRefreshesInsideOneSecondAreOneDocument. A depth measured from the
// window the caller asked for is a constant — Window.From is `now` minus the
// window — but a depth measured from a handover is measured from a fixed grid
// instant, so it grows by a millisecond every millisecond. Left unquantised it
// would make every refresh of a live channel a different document and two nodes
// serving one second disagree about bytes neither was asked for at a particular
// millisecond, which is the one thing this renderer exists to make impossible.
//
// The assertion is on the whole document rather than on the attribute, because
// publishTime is written to the second and the rest of the document is derived
// from the grid: inside one second there is nothing left that may legitimately
// move.
func TestTwoRefreshesInsideOneSecondAreOneDocument(t *testing.T) {
	at := renderEpoch.Add(time.Hour).Add(1300 * time.Millisecond)
	first := upFor(at, 6*time.Second)
	again := upFor(at.Add(137*time.Millisecond), 6*time.Second)
	if at.Truncate(time.Second) != at.Add(137*time.Millisecond).Truncate(time.Second) {
		t.Fatalf("the two view instants are not inside one second, so this asserts nothing")
	}

	if a, b := mustRender(t, first), mustRender(t, again); a != b {
		t.Errorf("two refreshes 137ms apart rendered two documents:\n%s\n---\n%s", a, b)
	}
	if a, b := mustRenderTimeline(t, first), mustRenderTimeline(t, again); a != b {
		t.Errorf("two timeline refreshes 137ms apart rendered two documents:\n%s\n---\n%s", a, b)
	}
}
