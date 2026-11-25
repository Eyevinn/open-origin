//go:build live

package live

import (
	"fmt"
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
// which may be months later: the synthesised parameter sets are fillable, and
// until hi265 v0.6.0 x265's were not unless the encoder was configured
// `weightp=0` (#111), so a channel that went on air showing slate could be
// permanently unable to show it again. An operator will not think to test that
// transition. This lane does, and it does it in the direction that must hold —
// the feed carries weighted prediction (`weightp=1`, encoder_test.go), so the
// channel is still fillable after the join, and a regression that broke that is
// a red lane rather than a support case.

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
	// Bounded and not required (#2321), as the matrix's cold-start lane is
	// (#921, #933): whether the join binds in a position the fill wrote turns on
	// the join's phase against the fill's tick. Five archived runs joined 34 to
	// 595 ms after a boundary, before the fill wrote the next position, and
	// nothing was dropped on sink. This lane's rows do tell the shapes apart
	// (filler.closed's log instant against its `to`), so requiring the drop
	// only when the join came before `to` is a possible follow-up.
	h.expectsFillerReturnDiscards(boundedByEvents, "the channel starts on slate, and the encoder that joins it arrives into positions the fill "+
		"already wrote, or into one it has not reached and drops nothing: 144 units in the run that first counted it")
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
	// sets, weighted prediction on. It fills exactly as it did before the join;
	// before hi265 v0.6.0 this is where a cold-started HEVC channel went DEGRADED
	// with every video position marked EXT-X-GAP and never showed slate again
	// (#111, #107).
	//
	// The assertion is deliberately the *positive* one. A lane that asserted the
	// broken behaviour would pin a defect; this pins the property an operator
	// depends on, and a hi265 that regained or lost the ability makes it red.
	refusalsAtJoin := refusalCount(t, h) // sampled for the report; the teardown sweep owns the verdict
	spansBefore := len(recordsOfType(withoutFillerJoins(timelineRecords(t, h)), "filler.opened"))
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
			"That is the shape a channel takes when hi265 can code no P-skip against its parameter sets — "+
			"weighted prediction until hi265 v0.6.0 (#111)",
			observation.gaps, observation.polls, observation.gappedTracks())
	}
	spansAfter := len(recordsOfType(withoutFillerJoins(timelineRecords(t, h)), "filler.opened"))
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

// ---------------------------------------------------------------------------
// The AVC cold start's shared pieces
// ---------------------------------------------------------------------------
//
// The lane above is HEVC, from the codecs epic. The shape an operator actually
// copies is AVC — `examples/cold-start.cue`, the user guide's scenario 14 — and
// it runs in the transport matrix (matrix_live_test.go's
// TestAColdStartedChannelServesSlateAndAdoptsItsEncoder), on every transport,
// with the declarations and helpers below. Before that lane it had been
// verified exactly once, by a person driving a node by hand in M2
// (`docs/internal/archive/m2-verification.md`, "Phase 1 — the cold start on a
// real node"), plus unit tests over the decision
// (`internal/channel/coldstart_test.go`).
//
// The doors are where cold start earns its documented claim.
// `startPolicy: "strict"` is the default, and a strict channel whose publisher
// misses the ten-second start deadline fails, closes its branch and **withdraws
// its route from the door**: every later publish on that key is refused for as
// long as the node runs (#168, `docs/runbook.md`). §6.5 of the user guide
// offers cold start as the answer to that, and
// `docs/internal/archive/scenario-walkthrough-record.md`'s SRT section warns a
// person running the seven scenarios to delete or feed the unfed channels for
// the same reason. So the lane holds the channel through the deadline with
// nothing connected, proves the route is still there, and only then dials.

// coldStartAVCSize is the coded size the matrix's declared channel states,
// restated here because the feed has to match it (#77). One value for every
// transport deliberately — a size that differed between them would be a second
// variable in a comparison that has one.
const coldStartAVCSize = "1280x720"

// coldStartAVCFrameRate is the same declaration's rate as a multivariant
// playlist spells it. `feedVideoFrameRate` is the integer the feeder is given;
// this is what HLS writes, and the two are stated separately because a lane
// that formatted one from the other could not tell a manifest carrying the
// declaration from a manifest carrying whatever the lane had just computed.
const coldStartAVCFrameRate = "25.000"

// coldStartSegment is the two-second grid the matrix's declared channel
// states, restated for the assertions that need a duration rather than a
// playlist reading.
const coldStartSegment = 2 * time.Second

// strictStartDeadline is the wait a channel that declared *nothing* spends
// before `startPolicy: "strict"` rejects it: five segments (internal/channel's
// startGraceSegments), which is ten on this grid. It is the deadline the cold
// start's door half is about, and the lane holds its channel past it before
// anything dials, because a route proved alive at nine seconds proves nothing.
const strictStartDeadline = 5 * coldStartSegment

// assertVideoIsAVCOnTheWire is assertVideoIsHEVCOnTheWire's mirror and it is
// here for the mirror of its reason.
//
// The HEVC lane guards against running on the AVC path under an HEVC name. This
// one guards against the reverse, which is the likelier accident: a declaration
// copied from the HEVC template, or a LIVE_VIDEO_ENCODER pinned to libx265, would put the codecs epic's subject
// under this lane's name and every assertion below would pass. Read from the
// manifest a player reads, for the reason that one gives.
func assertVideoIsAVCOnTheWire(t *testing.T, h *Harness) {
	t.Helper()
	body, status, err := h.get(h.public, h.publicBase+"/channels/ladder/hls/index.m3u8")
	if err != nil || status != 200 {
		t.Fatalf("reading the multivariant playlist: status=%d err=%v", status, err)
	}
	found := codecsAttribute.FindAllStringSubmatch(string(body), -1)
	if len(found) == 0 {
		t.Fatalf("the multivariant playlist declares no CODECS, so this lane cannot say which codec it measured:\n%s", body)
	}
	for _, match := range found {
		if !strings.Contains(match[1], "avc1.") {
			t.Fatalf("this lane's channel is not AVC — CODECS=%q. Either the template declares another codec or "+
				"the feed's encoder resolved to one, and every assertion below would have measured the HEVC "+
				"cold start a second time:\n%s", match[1], body)
		}
	}
	t.Logf("codec on the wire: %s", found[0][1])
}

// resolutionAttribute and frameRateAttribute are the two values M2's Phase 1
// recorded off a cold-started channel's multivariant playlist and said in so
// many words came "from the declaration and from nothing else".
var (
	resolutionAttribute = regexp.MustCompile(`RESOLUTION=(\d+x\d+)`)
	frameRateAttribute  = regexp.MustCompile(`FRAME-RATE=([0-9.]+)`)
)

// assertTheManifestStatesTheDeclaration reads the declared frame size and rate
// off the multivariant playlist, and it is called on **both** sides of the join
// for two different reasons.
//
// Before the join it is Phase 1's observation, re-run: a channel with no feed
// advertises a format it was told rather than one it discovered, and a build
// that quietly advertised nothing, or its own slate's idea of a size, would be
// serving a manifest an ABR player picks its first rendition from.
//
// After the join it is #77's lesson as an assertion, and it is the one thing in
// this lane that a *contradicting* feed fails. The declaration and the feed
// have to agree — that is the whole reason startColdStartFeed takes the size
// and the rate as arguments — and when they do, the join changes the sample
// entry and nothing a viewer's window is sized by. It was worth writing: a
// mutation probe fed an AVC cold start a 640x360 encoder against a 1280x720 declaration
// and the lane was **green**, because every other assertion here is about the
// join *happening* and none of them was about what was joined. A boundary is
// easy to observe and says nothing about whether the right media crossed it.
func assertTheManifestStatesTheDeclaration(t *testing.T, h *Harness, label, resolution, frameRate string) {
	t.Helper()
	body, status, err := h.get(h.public, h.publicBase+"/channels/ladder/hls/index.m3u8")
	if err != nil || status != 200 {
		t.Fatalf("%s: reading the multivariant playlist: status=%d err=%v", label, status, err)
	}
	for _, found := range []struct {
		what    string
		pattern *regexp.Regexp
		want    string
	}{
		{"RESOLUTION", resolutionAttribute, resolution},
		{"FRAME-RATE", frameRateAttribute, frameRate},
	} {
		matches := found.pattern.FindAllStringSubmatch(string(body), -1)
		if len(matches) == 0 {
			t.Fatalf("%s: the multivariant playlist carries no %s:\n%s", label, found.what, body)
		}
		for _, match := range matches {
			if match[1] != found.want {
				t.Fatalf("%s: the multivariant playlist advertises %s=%s, want %s — the channel declared it and "+
					"the feed has to agree with the declaration (#77):\n%s",
					label, found.what, match[1], found.want, body)
			}
		}
		t.Logf("%s: %s=%s", label, found.what, matches[0][1])
	}
}

// assertDASHIsAddressable is the DASH half of "on air on slate", and it is one
// call rather than a repeat of the HLS block because the two protocols are
// projections of one timeline: what is worth asserting about the second is that
// it exists, answers, and carries the Period the first one's positions are in.
//
// GEN-5's criterion is a channel a player can join, and half the players an
// operator points at a cold-started channel are dash.js.
func assertDASHIsAddressable(t *testing.T, h *Harness, label string) {
	t.Helper()
	h.WaitFor(15*time.Second, label+": a DASH manifest with a Period in it", func() (bool, string, error) {
		body, status, err := h.get(h.public, h.publicBase+"/channels/ladder/dash/manifest.mpd")
		return err == nil && status == 200 && strings.Contains(string(body), "<Period"),
			fmt.Sprintf("status=%d\n%s", status, body), err
	})
}

// requireTheSlateAdvanced is what the hold's observation must read besides its
// gaps (#968). "No poll read an EXT-X-GAP" is a reading of 0, and an observer
// that polled nothing, or polled a playlist that stopped moving, reads 0 too:
// the lane passed on it and asserted nothing. So the same observation must also
// have polled, seen the slate's numbering unbroken, watched the live edge move
// by the positions the hold spans, and read freshness inside d + d/4 on every
// track — a reading above 0 that a stalled fill would push past.
func requireTheSlateAdvanced(t *testing.T, label string, slate spanObservation, hold, segment time.Duration, tracks ...string) {
	t.Helper()
	low, high, hole, ok := slate.contiguous()
	if slate.polls == 0 || len(slate.numbers) == 0 {
		t.Fatalf("%s: the observation polled %d times and saw %d positions, so its 0 gaps say nothing",
			label, slate.polls, len(slate.numbers))
	}
	if !ok {
		t.Fatalf("%s: the slate's numbering breaks after %d (observed %d..%d over %d polls)",
			label, hole, low, high, slate.polls)
	}
	// One position fewer than the hold spans: the first and the last poll
	// each land anywhere inside a position.
	want := max(int64(hold/segment)-1, 1)
	if advanced := slate.lastEdge - slate.firstEdge; advanced < want {
		t.Fatalf("%s: the live edge moved %d position(s) (%d to %d) over a %s hold, want at least %d",
			label, advanced, slate.firstEdge, slate.lastEdge, hold, want)
	}
	for _, track := range tracks {
		if slate.worstFreshness[track] <= 0 {
			t.Fatalf("%s: %s read no freshness above 0 over %d polls", label, track, slate.polls)
		}
	}
	assertFreshnessHeld(t, slate, segment, label, tracks...)
	t.Logf("%s: live edge %d to %d over %d polls, positions %d..%d unbroken",
		label, slate.firstEdge, slate.lastEdge, slate.polls, low, high)
}
