//go:build live

package live

import (
	"regexp"
	"strings"
	"testing"
	"time"
)

// This file is the cold-start lane, and until it existed `internal/live` had no
// cold-start scenario for any codec — not for AVC either. GEN-5's bound, the
// join a real encoder makes, and what happens to the channel's filler across
// that join had all been measured by a person driving a node by hand (#77 for
// AVC, #107 for HEVC) and by nothing that re-runs.
//
// What a hand run cannot do is fail tomorrow. #107's own record says so and
// hands the work here; the recipe below is that record's ffmpeg command and the
// assertions are its three tables.
//
// # Why the join matters more than the bound
//
// The bound is the criterion, and it is the less interesting half: a declared
// channel opens its Configuration from the declaration, so publishing slate
// inside ten seconds is arithmetic on a loss timeout. The finding is what
// happens when the real encoder finally arrives, and it is invisible at the join
// itself — the playlist shows an ordinary discontinuity and a new EXT-X-MAP,
// which is expected and correct. It becomes visible at the *next input loss*,
// which may be months later: the synthesised parameter sets are fillable and
// x265's are not unless the encoder was configured `weightp=0` (#111), so a
// channel that went on air showing slate can be permanently unable to show it
// again. An operator will not think to test that transition. This lane does, and
// it does it in the direction that must hold — the feed carries `weightp=0`, so
// the channel is still fillable after the join, and a regression that broke that
// is a red lane rather than a support case.

// coldStartBound is GEN-5's: a declared channel publishes slate within ten
// seconds of the node starting.
//
// It is measured from the node's own first log line rather than from a
// time.Now() this process takes, for the reason #62 settled for the max-filler
// alarm: every instant this process can write down is a wall-clock reading, the
// node's are too, and the two clocks are the only pair here that were read on
// the same machine by the same runtime. Taking the harness's own start would
// also charge the template render and three tap binds to the product's bound,
// and would turn the newHarness retry — which restarts the node with fresh ports
// — into a spurious failure of a criterion it has nothing to do with.
const coldStartBound = 10 * time.Second

// nodeLogInstant is the timestamp of the node's first log line: the earliest
// moment the process was running and had opened its logger.
var nodeLogInstant = regexp.MustCompile(`(?m)^time=(\S+) `)

func firstNodeLogInstant(t *testing.T, h *Harness) time.Time {
	t.Helper()
	match := nodeLogInstant.FindStringSubmatch(processText(h.node))
	if match == nil {
		t.Fatalf("the node wrote no timestamped log line, so the cold-start bound has no floor:\n%s", processText(h.node))
	}
	instant, err := time.Parse("2006-01-02T15:04:05.999Z", match[1])
	if err != nil {
		t.Fatalf("the node's first log instant %q did not parse: %v", match[1], err)
	}
	return instant
}

// mapURI is an EXT-X-MAP a media playlist carries, whole, so a change in it is
// reported as the two strings rather than as a boolean.
var mapURI = regexp.MustCompile(`#EXT-X-MAP:URI="([^"]+)"`)

// initAtTheLiveEdge is the **last** EXT-X-MAP in the playlist, and taking the
// last rather than the first is the difference between this lane working and
// this lane timing out on a channel that did exactly the right thing.
//
// A Configuration boundary does not replace the playlist, it appends to it: the
// old Configuration's positions stay advertised under their own EXT-X-MAP until
// they roll out of the window, so for a whole window after the join the playlist
// carries two of them and the first one is the Configuration that is over. This
// lane's window is 60 s, and a 30 s wait on the first tag is a wait for
// something that cannot happen.
//
// It was worth the failed run: read from the front, a channel that had adopted
// the encoder in four seconds looked like a channel that never adopted it at
// all, and the diagnosis was two configuration.opened lines in a node log.
func initAtTheLiveEdge(t *testing.T, h *Harness, track string) string {
	t.Helper()
	_, playlist, err := mediaPositions(h, track)
	if err != nil {
		t.Fatalf("reading the %s playlist: %v", track, err)
	}
	matches := mapURI.FindAllStringSubmatch(playlist, -1)
	if len(matches) == 0 {
		t.Fatalf("the %s playlist carries no EXT-X-MAP:\n%s", track, playlist)
	}
	return matches[len(matches)-1][1]
}

// TestAColdStartedHEVCChannelServesSlateAndAdoptsTheEncoderThatJoinsIt is #107's
// hand run, made something that re-runs.
func TestAColdStartedHEVCChannelServesSlateAndAdoptsTheEncoderThatJoinsIt(t *testing.T) {
	t.Parallel()
	// No feed. This is the one scenario in the suite whose node starts into
	// silence, and the harness's enforced order carries the exception by name.
	h := newHarnessWith(t, "cold-start-hevc", feedChoice{
		videoEncoder: encoderX265,
		coldStart:    true,
	})
	tracks := []string{"v720", "a-main"}
	started := firstNodeLogInstant(t, h)

	// --- the bound -----------------------------------------------------------
	//
	// Slate that is *published* rather than slate that is decided: filler.opened
	// says the channel chose to fill, and a playlist with a fetchable position
	// in it says a player could have seen something. The criterion is about a
	// channel being on air, so it is the second.
	waitForFillerState(t, h)
	waitForFilledSegments(t, h, tracks...)
	waitForPublishedHLSPlaylists(t, h)
	records := timelineRecords(t, h)
	opened := recordsOfType(records, "filler.opened")
	if len(opened) == 0 {
		t.Fatalf("a declared channel with no feed opened no filler span:\n%s", processText(h.node))
	}
	configurations := recordsOfType(records, "configuration.opened")
	if len(configurations) == 0 {
		t.Fatalf("a declared channel opened no Configuration before its first packet:\n%s", processText(h.node))
	}
	toConfiguration := configurations[0].Logged.Sub(started)
	toSlate := opened[0].Logged.Sub(started)
	t.Logf("cold start: configuration.opened at %s, filler.opened at %s, both from the node's first log line",
		toConfiguration, toSlate)
	if toSlate > coldStartBound || toSlate < 0 {
		t.Errorf("a declared HEVC channel published slate %s after the node started, and GEN-5's bound is %s",
			toSlate, coldStartBound)
	}

	// The codec, before any media has arrived. A cold start that synthesised AVC
	// for a channel declaring HEVC would fill, publish and hold its grid; what it
	// would not do is play.
	assertVideoIsHEVCOnTheWire(t, h)
	synthesised := initAtTheLiveEdge(t, h, "v720")
	positions, _, err := mediaPositions(h, "v720")
	if err != nil {
		t.Fatal(err)
	}
	report, err := ProbeAvailability(t.Context(), h.public, positions)
	requireCompleteAvailability(t, "cold-start slate", positions, report, err)

	// --- the join ------------------------------------------------------------
	//
	// A real encoder arrives. Two Configurations and not three: the audio half of
	// this declaration matches what ffmpeg produces byte for byte, so only the
	// video track opens a boundary and the discontinuity the audio playlist shows
	// is the video half's — #77's lesson, applied in the declaration rather than
	// discovered afterwards.
	h.startColdStartFeed("1280x720", feedVideoFrameRate)
	waitForLive(t, h, tracks...)
	h.WaitFor(30*time.Second, "the video track's EXT-X-MAP moving to the encoder's own Configuration",
		func() (bool, string, error) {
			return initAtTheLiveEdge(t, h, "v720") != synthesised, initAtTheLiveEdge(t, h, "v720"), nil
		})
	adopted := initAtTheLiveEdge(t, h, "v720")
	_, playlist, err := mediaPositions(h, "v720")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(playlist, "#EXT-X-DISCONTINUITY") {
		t.Errorf("the video playlist changed its EXT-X-MAP from %s to %s without an EXT-X-DISCONTINUITY:\n%s",
			synthesised, adopted, playlist)
	}
	t.Logf("join: EXT-X-MAP %s -> %s", synthesised, adopted)

	// --- and the finding -----------------------------------------------------
	//
	// The channel loses its input again, now under the encoder's own parameter
	// sets. With weightp=0 it fills exactly as it did before the join; without it
	// this is where a cold-started HEVC channel goes DEGRADED with every video
	// position marked EXT-X-GAP and never shows slate again (#111, #107).
	//
	// The assertion is deliberately the *positive* one. A lane that asserted the
	// broken behaviour would pin a defect; this pins the property an operator
	// depends on, and a hi265 that regained or lost the ability makes it red.
	refusalsAtJoin := refusalCount(t, h) // sampled for the report; the teardown sweep owns the verdict
	spansBefore := len(recordsOfType(timelineRecords(t, h), "filler.opened"))
	// The count from before the cut, not "above zero": this channel has already
	// filled once, at the cold start, so segments_filled_total is cumulative
	// evidence of that span and says nothing about this one. See
	// waitForFillToAdvance.
	filledBefore := filledCounts(t, h, tracks...)
	h.stopFeed()
	waitForFillerState(t, h)
	waitForFillToAdvance(t, h, filledBefore, tracks...)
	observation := observeAcrossSpan(t, h, 3*hevcSegment, tracks...)
	if observation.gaps != 0 {
		t.Fatalf("after adopting the encoder's Configuration, %d of %d polls read an EXT-X-GAP on a filled track: %s. "+
			"That is the shape a channel takes when its parameter sets carry weighted prediction and hi265 can code no "+
			"P-skip against them (#111) — check the feed's -x265-params",
			observation.gaps, observation.polls, observation.gappedTracks())
	}
	spansAfter := len(recordsOfType(timelineRecords(t, h), "filler.opened"))
	if spansAfter <= spansBefore {
		t.Fatalf("the channel opened no filler span after the encoder joined: %d spans before, %d after",
			spansBefore, spansAfter)
	}

	dir := h.persistReport("cold-start-hevc", map[string]any{
		"toConfiguration": toConfiguration.String(), "toSlate": toSlate.String(),
		"bound": coldStartBound.String(), "synthesisedInit": synthesised, "adoptedInit": adopted,
		"spansBeforeJoin": spansBefore, "spansAfterJoin": spansAfter,
		"refusalsAtJoin": refusalsAtJoin, "gapPollsAfterJoin": observation.gaps, "pollsAfterJoin": observation.polls,
	})
	t.Logf("cold start → slate %s (bound %s) → join %s → still filling after the join (%d spans → %d); evidence in %s",
		toSlate, coldStartBound, adopted, spansBefore, spansAfter, dir)
	h.Close()
}
