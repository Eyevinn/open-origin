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

// ---------------------------------------------------------------------------
// The AVC cold start, in two arms
// ---------------------------------------------------------------------------
//
// The lane above is HEVC, from the codecs epic. The shape an operator actually
// copies is AVC — `examples/cold-start.cue`, the user guide's scenario 14 — and
// until these two arms it had been verified exactly once, by a person driving a
// node by hand in M2 (`docs/internal/m2-verification.md`, "Phase 1 — the cold
// start on a real node"), plus unit tests over the decision
// (`internal/channel/coldstart_test.go`). Nothing in `make live` started an AVC
// channel on slate with no feed and then had an encoder join it.
//
// Two arms and one set of assertions, because the second arm is not a second
// codec — it is the same channel behind a door, and the door is where cold
// start earns its documented claim. `startPolicy: "strict"` is the default, and
// a strict channel whose publisher misses the ten-second start deadline fails,
// closes its branch and **withdraws its route from the door**: every later
// publish on that key is refused for as long as the node runs (#168,
// `docs/runbook.md`). §6.5 of the user guide offers cold start as the answer to
// that, and `docs/internal/scenario-walkthrough-record.md`'s SRT section warns
// a person running the seven scenarios to delete or feed the unfed channels for
// the same reason. So the SRT arm holds the channel through the deadline with
// nothing connected, proves the route is still there, and only then dials.
//
// What differs between the arms is the transport and nothing else: the same
// declaration, the same encoder, the same size and rate, the same assertions.

// coldStartAVCSize is the coded size both cold-start AVC templates declare,
// restated here because the feed has to match it (#77). One value for both arms
// deliberately — a size that differed between them would be a second variable
// in a comparison that has one.
const coldStartAVCSize = "1280x720"

// coldStartAVCFrameRate is the same declaration's rate as a multivariant
// playlist spells it. `feedVideoFrameRate` is the integer the feeder is given;
// this is what HLS writes, and the two are stated separately because a lane
// that formatted one from the other could not tell a manifest carrying the
// declaration from a manifest carrying whatever the lane had just computed.
const coldStartAVCFrameRate = "25.000"

// coldStartSegment is the two-second grid both cold-start AVC templates
// declare, restated for the assertions that need a duration rather than a
// playlist reading.
const coldStartSegment = 2 * time.Second

// strictStartDeadline is the wait a channel that declared *nothing* spends
// before `startPolicy: "strict"` rejects it: five segments (internal/channel's
// startGraceSegments), which is ten on this grid. It is the deadline the SRT
// arm's whole point is about, and the lane holds its channel past it before
// anything dials, because a route proved alive at nine seconds proves nothing.
const strictStartDeadline = 5 * coldStartSegment

// assertVideoIsAVCOnTheWire is assertVideoIsHEVCOnTheWire's mirror and it is
// here for the mirror of its reason.
//
// The HEVC lane guards against running on the AVC path under an HEVC name. This
// one guards against the reverse, which is the likelier accident now that there
// are two cold-start templates in one directory: a copied template, or a
// LIVE_VIDEO_ENCODER pinned to libx265, would put the codecs epic's subject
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
// mutation probe fed this arm a 640x360 encoder against a 1280x720 declaration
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

// aColdStartedAVCChannelAdoptsALateEncoder is both arms. The transport is in
// `join`, which dials whatever the arm's template declared and returns the
// instant the feed reported progress; everything else here is shared, which is
// what makes the two arms comparable rather than merely similar.
func aColdStartedAVCChannelAdoptsALateEncoder(t *testing.T, h *Harness, arm string, join func() time.Time) {
	t.Helper()
	tracks := []string{"v720", "a-main"}
	started := firstNodeLogInstant(t, h)

	// --- the bound -----------------------------------------------------------
	//
	// The HEVC lane's measurement, unchanged: slate *published* rather than
	// slate decided, measured from the node's own first log line for the reason
	// coldStartBound states.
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
	toSlate := opened[0].Logged.Sub(started)
	t.Logf("%s cold start: configuration.opened at %s, filler.opened at %s, both from the node's first log line",
		arm, configurations[0].Logged.Sub(started), toSlate)
	if toSlate > coldStartBound || toSlate < 0 {
		t.Errorf("%s: a declared AVC channel published slate %s after the node started, and GEN-5's bound is %s",
			arm, toSlate, coldStartBound)
	}
	// LIVE must never have been true. A channel that discovered its format from
	// a feed that arrived early would satisfy every line above and would not be
	// a cold start at all.
	if state, present, body, err := h.metric(`fluxpackr_channel_state{channel="ladder",state="LIVE"}`); err != nil {
		t.Fatalf("%s: scraping channel_state: %v", arm, err)
	} else if !present || state != 0 {
		t.Fatalf("%s: channel_state LIVE = %v (present=%t) while the channel is on slate with no feed:\n%s",
			arm, state, present, body)
	}

	assertVideoIsAVCOnTheWire(t, h)
	assertTheManifestStatesTheDeclaration(t, h, arm+" cold-start slate", coldStartAVCSize, coldStartAVCFrameRate)
	synthesised := initAtTheLiveEdge(t, h, "v720")
	positions, _, err := mediaPositions(h, "v720")
	if err != nil {
		t.Fatal(err)
	}
	report, err := ProbeAvailability(t.Context(), h.public, positions)
	requireCompleteAvailability(t, arm+" cold-start slate", positions, report, err)
	assertDASHIsAddressable(t, h, arm+" cold-start slate")

	// --- past the deadline ---------------------------------------------------
	//
	// The channel is held on slate until the ten-second strict start deadline
	// has gone by with a margin, because that deadline is what the second arm
	// is about and a route proved alive before it proves nothing. The wait is
	// an observation rather than a sleep: it is also the evidence that the
	// slate is continuous and ungapped while nothing at all is connected.
	hold := time.Until(started.Add(strictStartDeadline + coldStartSegment))
	if hold < 2*coldStartSegment {
		hold = 2 * coldStartSegment
	}
	slate := observeAcrossSpan(t, h, hold, tracks...)
	if slate.gaps != 0 {
		t.Errorf("%s: %d of %d polls read an EXT-X-GAP on a cold-started channel's slate: %s",
			arm, slate.gaps, slate.polls, slate.gappedTracks())
	}
	sinceStart := time.Since(started)
	if sinceStart < strictStartDeadline {
		t.Fatalf("%s: the hold ended %s after the node started, which is inside the %s start deadline; "+
			"nothing below would be the counter-case this lane exists for", arm, sinceStart, strictStartDeadline)
	}
	// The three readings that say the channel did **not** take the strict
	// rejection: it is not STOPPED, it has not restarted, and its log carries
	// none of absentInputs' sentence. A channel that failed its deadline would
	// fail all three, and it is the first that a withdrawn route follows from.
	if state, present, body, err := h.metric(`fluxpackr_channel_state{channel="ladder",state="STOPPED"}`); err != nil {
		t.Fatalf("%s: scraping channel_state: %v", arm, err)
	} else if present && state != 0 {
		t.Fatalf("%s: the channel is STOPPED %s after the node started. A declared channel must not reach the "+
			"start deadline at all (user guide §6.5):\n%s", arm, sinceStart, body)
	}
	if log := processText(h.node); strings.Contains(log, "no input at ") {
		t.Fatalf("%s: the node applied the strict start policy to a channel that declared its format:\n%s", arm, log)
	}
	restarts, _, _, _ := h.metric(`fluxpackr_channel_restarts_total{channel="ladder"}`)
	if restarts != 0 {
		t.Fatalf("%s: channel_restarts_total = %v on a channel that has only ever served slate", arm, restarts)
	}
	t.Logf("%s: still on slate %s after the node started, past the %s strict start deadline, over %d polls",
		arm, sinceStart, strictStartDeadline, slate.polls)

	// --- the join ------------------------------------------------------------
	//
	// A real encoder arrives, late. Expect a Configuration boundary for the
	// video half and none for the audio: slate is coded AVC Baseline and x264
	// defaults to High, which is a difference in the sample entry's codec
	// string and so init-defining (user guide §6.5), while the synthesised
	// AudioSpecificConfig for one mono channel at 48 kHz is byte-identical to
	// ffmpeg's — which is why the templates declare `channels: 1` (#77).
	joined := join()
	waitForLive(t, h, tracks...)
	h.WaitFor(30*time.Second, arm+": the video track's EXT-X-MAP moving to the encoder's own Configuration",
		func() (bool, string, error) {
			return initAtTheLiveEdge(t, h, "v720") != synthesised, initAtTheLiveEdge(t, h, "v720"), nil
		})
	adopted := initAtTheLiveEdge(t, h, "v720")
	_, playlist, err := mediaPositions(h, "v720")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(playlist, "#EXT-X-DISCONTINUITY") {
		t.Errorf("%s: the video playlist changed its EXT-X-MAP from %s to %s without an EXT-X-DISCONTINUITY:\n%s",
			arm, synthesised, adopted, playlist)
	}
	t.Logf("%s join: EXT-X-MAP %s -> %s, %s after the feed reported progress",
		arm, synthesised, adopted, time.Since(joined))
	// The encoder that joined is the one the channel was declared for, which is
	// the half of the join a boundary alone cannot tell you. See the helper.
	assertTheManifestStatesTheDeclaration(t, h, arm+" after the join", coldStartAVCSize, coldStartAVCFrameRate)

	// The counter that says the channel *decided* this rather than merely
	// looking different afterwards. `adopted` is the outcome for a change that
	// altered an init-defining field (MON-12, ADR-0008's response set), which
	// is what a Baseline-to-High join is; the audio is counted for nothing,
	// because its records never changed.
	metrics, err := h.metrics()
	if err != nil {
		t.Fatalf("%s: scraping metrics after the join: %v", arm, err)
	}
	values := ParseMetrics(metrics)
	videoAdopted := values[`fluxpackr_format_adoptions_total{channel="ladder",outcome="adopted",track="v720"}`]
	if videoAdopted < 1 {
		t.Errorf("%s: format_adoptions_total{outcome=\"adopted\",track=\"v720\"} = %v after a join that opened a "+
			"new init; the boundary is in the playlist and the channel did not count it:\n%s", arm, videoAdopted, metrics)
	}
	for _, outcome := range []string{"absorbed", "adopted", "rate"} {
		series := fmt.Sprintf(`fluxpackr_format_adoptions_total{channel="ladder",outcome=%q,track="a-main"}`, outcome)
		if got := values[series]; got != 0 {
			t.Errorf("%s: %s = %v, want 0 — the declared mono AAC matches what ffmpeg sends, so the audio half "+
				"adopts nothing (#77)", arm, series, got)
		}
	}
	if got := values[`fluxpackr_channel_restarts_total{channel="ladder"}`]; got != 0 {
		t.Errorf("%s: channel_restarts_total = %v across the join; adoption is a reconfiguration and not a restart",
			arm, got)
	}

	// And the transition on the timeline, which is the record an external
	// adapter would store: the span the channel opened before its first packet
	// is closed by the media that arrived, rather than left open beside a live
	// channel.
	after := timelineRecords(t, h)
	closed := recordsOfType(after, "filler.closed")
	if len(closed) == 0 {
		t.Fatalf("%s: the channel is LIVE and no filler.closed record was written; the cold start's span is still "+
			"open on the timeline:\n%s", arm, processText(h.node))
	}
	if reopened := recordsOfType(after, "filler.opened"); len(reopened) != 1 || len(closed) != 1 {
		t.Errorf("%s: %d filler.opened and %d filler.closed records, want exactly one of each — a cold start is "+
			"one span, ended once", arm, len(reopened), len(closed))
	}
	if opened := recordsOfType(after, "configuration.opened"); len(opened) != 2 {
		t.Errorf("%s: %d configuration.opened records, want the declared one and the encoder's", arm, len(opened))
	}

	dir := h.persistReport("cold-start-avc-"+arm, map[string]any{
		"arm": arm, "toSlate": toSlate.String(), "bound": coldStartBound.String(),
		"heldForStart": sinceStart.String(), "strictStartDeadline": strictStartDeadline.String(),
		"synthesisedInit": synthesised, "adoptedInit": adopted,
		"videoAdoptions": videoAdopted, "slatePolls": slate.polls, "slateGapPolls": slate.gaps,
	})
	t.Logf("%s: cold start → slate %s (bound %s) → held to %s → join → adopted %s; evidence in %s",
		arm, toSlate, coldStartBound, sinceStart, adopted, dir)
	h.Close()
}

// TestAColdStartedAVCChannelServesSlateAndAdoptsTheEncoderThatJoinsIt is the UDP
// arm: M2's Phase 1 hand run, made something that re-runs.
func TestAColdStartedAVCChannelServesSlateAndAdoptsTheEncoderThatJoinsIt(t *testing.T) {
	t.Parallel()
	// No feed. The harness's enforced order carries the exception by name.
	h := newHarnessWith(t, "cold-start-avc", feedChoice{coldStart: true})
	aColdStartedAVCChannelAdoptsALateEncoder(t, h, "udp", func() time.Time {
		return h.startColdStartFeed(coldStartAVCSize, feedVideoFrameRate)
	})
}

// TestAColdStartedAVCChannelKeepsItsSRTRouteAndAdoptsALateCaller is the door
// arm, and it is #168's counter-case rather than a second transport.
//
// #168 is about a channel that gave up: a strict channel whose publisher is not
// connected within the ten-second start deadline fails, closes its branch and
// withdraws its route, after which every later publish on that streamid is
// refused for as long as the node runs, with no restart counter moving and the
// door still accepting connections. `docs/user-guide.md` §6.5 documents cold
// start as the answer. This is that answer measured: the channel is held on
// slate past the deadline with nothing connected, the door is shown to still be
// routing, and only then does a caller dial — well after the grace an
// undeclared channel would have died at.
//
// The assertion about the route is written against the whole SRT refusal
// family and not against `reason="route"`, and the difference is worth stating
// because the runbook's sentence names that label. `route` is the **eRTMP**
// door's spelling, which folds every cause into one reason; the SRT door
// separates its own (`internal/ingest/srt.go`). Measured, by stripping the
// declaration out of this arm's template and dialling at 16 s, the shape here
// is `reason="stopped"`:
//
//	WARN msg="an srt connection was refused" door=srt route=ladder/hi
//	  reason=stopped error="ingest: the streamid names a channel that is not running: ladder/hi"
//
// preceded at ten seconds by `failed (track a-main on input hi: no input at
// srt://ladder/hi after 10s; …)` and `channel_state{state="STOPPED"} 1`. So on
// this door it is the *channel* that is gone rather than the route table entry,
// which is the same outcome for a publisher and a different string to grep. The
// family is what covers both, and giving eRTMP a reason of its own is #168's
// actual ask.
func TestAColdStartedAVCChannelKeepsItsSRTRouteAndAdoptsALateCaller(t *testing.T) {
	t.Parallel()
	// No feed, and the node is the side that binds: both exceptions to the
	// enforced feed-then-origin order at once.
	h := newHarnessWith(t, "cold-start-srt", feedChoice{coldStart: true})
	aColdStartedAVCChannelAdoptsALateEncoder(t, h, "srt", func() time.Time {
		assertTheSRTRouteIsStillThere(t, h)
		return h.startColdStartSRTFeed(coldStartAVCSize, feedVideoFrameRate)
	})
}

// assertTheSRTRouteIsStillThere is the SRT arm's own evidence, taken after the
// strict start deadline has passed and before anything dials.
//
// Two readings here, because neither is conclusive on its own. The refusal
// family is the counter a withdrawn route shows up on, and it has to be read
// *before* the dial, since a dial that was refused would move it and a dial
// that was routed would not. `/api/streams` renders the routing key the node is
// actually waiting on, which is the runbook's own instruction for settling a
// `route` refusal — but it renders it for a channel that never started as well,
// so it is corroboration and not proof. The proof is the third reading and it
// is not in this function: the caller dials next, and the whole of the shared
// body then runs against a channel that was routed, bound and adopted.
func assertTheSRTRouteIsStillThere(t *testing.T, h *Harness) {
	t.Helper()
	metrics, err := h.metrics()
	if err != nil {
		t.Fatalf("scraping metrics for the refusal reading: %v", err)
	}
	for name, value := range ParseMetrics(metrics) {
		if !strings.HasPrefix(name, "fluxpackr_ingest_refusals_total{") || !strings.Contains(name, `transport="srt"`) {
			continue
		}
		if value != 0 {
			t.Fatalf("the SRT door has refused something before anything dialled it: %s = %v. A cold-started "+
				"channel must hold its route through the start deadline (#168, user guide §6.5):\n%s",
				name, value, metrics)
		}
	}
	readout, body, err := streamsChannel(h, "ladder")
	if err != nil {
		t.Fatalf("reading /api/streams: %v\n%s", err, body)
	}
	if len(readout.Inputs) != 1 {
		t.Fatalf("/api/streams renders %d inputs for a channel declaring one:\n%s", len(readout.Inputs), body)
	}
	input := readout.Inputs[0]
	if input.Transport != "srt" || input.Endpoint != "srt://"+srtLaneStreamID {
		t.Fatalf("/api/streams renders the input as %s on %q, want srt on %q — the node is not waiting on the "+
			"routing key the caller is about to present", input.Transport, input.Endpoint, "srt://"+srtLaneStreamID)
	}
	t.Logf("the door is still routing %s: no SRT refusal, /api/streams renders it", input.Endpoint)
}
