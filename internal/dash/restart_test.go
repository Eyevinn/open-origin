package dash

import (
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// A restart is a real discontinuity, and dev-39 is what the two documents used to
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
// The decision was to clamp the MPD to what this process has produced: both
// documents start at the live edge after a restart, and the spilled bytes stay
// fetchable by direct URL without being advertised as seekable range. The depth
// is real only for the tracks and positions the startup sweep actually adopted,
// and @timeShiftBufferDepth has no way to say "this much, but only here" — so
// two manifests that agree and under-promise beat one that over-promises and one
// that under-reports.
//
// **dev-119 kept the clamp and removed the premise.** A restart that resumes its
// namespace reaches its Configuration's numbering back to the oldest position
// the volume holds and records every hole as a closed missing span, so the
// timeline *does* say "this much, and not these positions" — and the clamp,
// which is read off that timeline, follows it down with nothing added here. The
// two cases are the two tests below: a mint still starts at the live edge, and a
// resumption advertises the window it adopted.
//
// What makes this safe to do at all is the negative case below: the clamp is
// read off the timeline the renderer already projects from, so a node that has
// been running longer than its window has a handover below that window and pays
// nothing. Getting that wrong would cost every running node its DVR silently,
// which is why it is asserted first and separately.

// upFor is the fixture the whole file turns on: a channel whose log begins `age`
// before the view instant. A restart is exactly that and nothing more — the
// standalone profile keeps the log in process (docs/developer-guide.md §8.11), so the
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
// dev-39 is that it is not the truth about this document.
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
// defect than the one dev-39 reports.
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

// TestAMintedRestartAdvertisesOnlyWhatThisProcessHasProduced is dev-39 itself, and
// since dev-119 it is dev-39's remaining half: a restart with an edited declaration,
// or over a volume with no record of this one, opens a namespace with nothing
// under it. The retention floor says a minute is still fetchable and it is
// telling the truth — about the *previous* Configuration's packs, which this one
// may not list. The depth is six seconds, because six seconds is what this
// Configuration's timeline covers.
func TestAMintedRestartAdvertisesOnlyWhatThisProcessHasProduced(t *testing.T) {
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

// resumedOver is upFor for the other kind of restart: one that *resumed* its
// namespace rather than minting one (dev-119).
//
// The difference is entirely on the log, which is the point. The previous run's
// packs are under the live ConfigID, so the Configuration's earliest Interval is
// anchored where that media begins — a minute back, the oldest position the
// volume still holds — and the fourteen seconds between the last position it
// holds and this run's first are a closed api.SegmentsMissing span. Nothing
// about this renderer changes; what changes is what the timeline says, which is
// where every bound in this file is read from.
func resumedOver(at time.Time) api.ManifestInput {
	in := spilled(upFor(at, time.Minute), at)
	// Both rows were *recorded* at the restart, six seconds ago; only the
	// anchor reaches back to where the volume's media begins. That is the shape
	// a resumption writes and no other fixture in this package produces — an
	// Interval whose anchor is a minute older than the instant it opened at —
	// and getting it wrong is not cosmetic: api.TimingLockAt walks the rows in
	// time order, so an Interval stamped before its own Configuration is one no
	// projection accepts.
	restart := at.Add(-6 * time.Second)
	for i, event := range in.Events {
		switch row := event.(type) {
		case api.ConfigurationOpened:
			row.Opened = restart
			in.Events[i] = row
		case api.IntervalOpened:
			row.Opened = restart
			in.Events[i] = row
		}
	}
	in.PackagedThrough = map[api.TrackID]int64{
		"v720":   timing.SegmentAt(in.Grid, at) - 1,
		"a-main": timing.SegmentAt(in.Grid, at) - 1,
	}
	for _, track := range []api.TrackID{"a-main", "v720"} {
		outage := api.SegmentsMissing{
			ConfigID: 7,
			Track:    track,
			From:     timing.SegmentAt(in.Grid, at.Add(-14*time.Second)),
			To:       timing.SegmentAt(in.Grid, at.Add(-6*time.Second)),
			Detected: at,
		}
		// Two rows: a span carried by one row is one still open, and this one
		// closed before the process that is rendering it started.
		in.Events = append(in.Events, outage, outage)
	}
	return in
}

// TestAResumedNodeAdvertisesTheWindowItAdopted is the test above inverted, and
// the inversion is dev-119.
//
// dev-39's clamp is right about a mint and was only ever wrong about the reason: it
// is not that a restarted node cannot advertise its spilled window, it is that a
// *depth* could not say "this much, but only for the positions the sweep found".
// A Configuration that resumed says it on the timeline instead — its numbering
// begins where the volume's media does, and the holes are spans — so the clamp
// this file exists for follows the handover down on its own, with no case of its
// own to answer and nothing to say about "only here". The depth is a minute
// because a minute is what both documents list.
func TestAResumedNodeAdvertisesTheWindowItAdopted(t *testing.T) {
	at := renderEpoch.Add(time.Hour)
	in := resumedOver(at)

	for name, body := range map[string]string{
		"manifest.mpd": mustRender(t, in),
		"timeline.mpd": mustRenderTimeline(t, in),
	} {
		if want := `timeShiftBufferDepth="PT1M"`; !strings.Contains(body, want) {
			t.Errorf("%s does not carry %s — a Configuration whose numbering begins a minute back "+
				"is advertising a window it can serve for every position it lists, and clamping it "+
				"to the live edge is the previous window listed by nobody (dev-119):\n%s",
				name, want, body)
		}
	}
}

// TestAnAdoptedWindowsOutageBreaksTheSegmentTimeline is the other half of the
// same claim, and it is what makes the depth above honest: the positions the
// restart cost are not in the S run at all, so a client reading the timeline is
// never told to fetch one. internal/hls lists them with EXT-X-GAP instead —
// different mechanisms, one window, which is the property both renderers
// projecting the same spans buys.
func TestAnAdoptedWindowsOutageBreaksTheSegmentTimeline(t *testing.T) {
	at := renderEpoch.Add(time.Hour)
	in := resumedOver(at)

	block := representationBlock(t, mustRenderTimeline(t, in), "v720")
	adopted := timing.SegmentAt(in.Grid, at.Add(-time.Minute))
	if want := `t="` + decimalDash(dashSegmentTime(adopted)) + `"`; !strings.Contains(block, want) {
		t.Errorf("the S run does not begin at the oldest position the volume holds (%s):\n%s",
			want, block)
	}
	resumedAt := timing.SegmentAt(in.Grid, at.Add(-6*time.Second))
	if want := `t="` + decimalDash(dashSegmentTime(resumedAt)) + `"`; !strings.Contains(block, want) {
		t.Errorf("the S run does not re-open at the position this run produced first (%s); an "+
			"adopted window's outage is a break in the run, not a stretch of it:\n%s", want, block)
	}
	if got, want := strings.Count(block, "<S "), 2; got != want {
		t.Errorf("the timeline holds %d S elements, want %d — one run either side of the "+
			"outage:\n%s", got, want, block)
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
