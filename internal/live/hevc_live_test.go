//go:build live

package live

import (
	"bytes"
	"fmt"
	"net"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/mp4ff/hevc"
	"github.com/Eyevinn/mp4ff/mp4"
)

// This file is the HEVC live lane: an always-on channel whose video is HEVC,
// fed by a real libx265 encoder, cut and restored until the counts are evidence
// rather than an anecdote — and a channel that goes on air before its first
// packet ever arrives.
//
// Everything the filler lane (filler_live_test.go) measures is measured here
// again on the other codec, and that is the point rather than duplication:
// every property that lane proves runs through internal/slate's backend
// dispatch, and dev-101 added a second arm to it. The hermetic tests in
// internal/slate assert that arm against parameter sets a test wrote down.
// Nothing but this lane asserts it against parameter sets an encoder wrote.
//
// # The trap this lane exists to avoid falling into
//
// hi265 v0.5.0 could not code a P-skip against a picture parameter set with
// weighted prediction set, and x265 sets it from the `veryfast` preset upward,
// so ffmpeg's own default `medium` has it and only `ultrafast` escapes (dev-111). A
// channel fed by such an encoder was not fillable at all: the track was DEGRADED
// rather than FILLER (dev-24), and a lane that only counted filler spans would find
// zero and expect zero, and pass: a vacuous gate. hi265 v0.6.0 codes the
// P-skip, so the trap is now the opposite one: a lane fed at `ultrafast` fills
// against a PPS no default encode carries and stays green if that support
// regresses. That is why `weightp=1` is pinned in the harness's own encoder
// flag set and asserted there by a test of its own.
//
// Two more guards sit here, in this file, because a flag can be right while the
// run is still about the wrong thing:
//
//   - assertVideoIsHEVCOnTheWire reads the codec out of the multivariant
//     playlist before any cutting starts. A harness that quietly resolved the
//     encoder to VideoToolbox — because LIVE_VIDEO_ENCODER said so, or because a
//     fallback was reintroduced — would run this whole lane on AVC and pass
//     every assertion in it.
//   - assertTheFeedUsesWeightedPrediction reads weighted_pred_flag out of the
//     init segment the channel is publishing. A mutation probe proved a guard
//     here necessary when it read the flag the other way: the lane passed with
//     `weightp=0` removed, because the preset rather than the flag decided the
//     PPS. Read its comment before changing the harness's encoder flags.
//   - waitForFillToAdvance per cycle. It requires segments_filled_total to have
//     moved past the value it had *before this cycle's cut*, on both tracks, so
//     a cycle in which the generator refused the Configuration fails inside that
//     cycle, naming it, rather than at the end as a count that came up short.
//     The filler lane's helper it replaces reads the same counter against zero,
//     which is a sound precondition for a channel's first span and for no other
//     one.

// hevcCycles is how many times the lane cuts the feed and restores it.
//
// Twenty rather than the two or three that would show the mechanism works,
// because what a repeated cycle measures is not the mechanism: it is the state
// that survives one. A fill cursor that advances one position too far per span,
// a slice cache that is rebuilt per Configuration instead of per fill, an
// Interval that is not retired — none of those is visible in one transit and all
// of them are arithmetic in the cycle count. Twenty is also what makes the
// equality below an assertion rather than a coincidence: exactly twenty opened
// and exactly twenty closed cannot be met by a channel that flapped.
const hevcCycles = 20

// hevcSegment is test/live/filler.cue.tmpl's grid, restated for the assertions
// that need a duration rather than a playlist reading.
const hevcSegment = 2 * time.Second

// codecsAttribute lifts the CODECS list out of an EXT-X-STREAM-INF line.
var codecsAttribute = regexp.MustCompile(`CODECS="([^"]*)"`)

// assertVideoIsHEVCOnTheWire is the first of this lane's two non-vacuity guards,
// and it is read from the manifest a player would read rather than from the
// harness's own idea of what it started.
//
// The failure it exists for is silent in every other assertion: an AVC channel
// fills, recovers, keeps its init and holds its grid exactly as well as an HEVC
// one, so a lane that ran on the wrong encoder would be green from end to end
// and would have measured the filler lane's subject a second time.
func assertVideoIsHEVCOnTheWire(t *testing.T, h *Harness) {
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
		if !strings.Contains(match[1], "hvc1.") {
			t.Fatalf("this lane's channel is not HEVC — CODECS=%q. The feed's encoder was resolved to something "+
				"other than libx265, and every assertion below would have measured the AVC path under an HEVC name:\n%s",
				match[1], body)
		}
	}
	t.Logf("codec on the wire: %s", found[0][1])
}

// assertTheFeedUsesWeightedPrediction is the second non-vacuity guard, and it
// exists because the first attempt at guarding this lane's PPS was measured and
// did not work.
//
// Until hi265 v0.6.0 the claim the lane rested on was that this channel's
// parameter sets admit a P-skip, which a weighted-prediction PPS did not (dev-111),
// and the guard was `weightp=0` in the harness's flag set plus a unit test
// pinning the flag. **A mutation probe found that insufficient.** Removing the
// flag and running this lane produced a green run — because the flag was never
// what decided the PPS. `-preset ultrafast` was.
//
// Measured on ffmpeg 9.0.1 with x265 4.3, same command at four presets:
//
//	ultrafast              PPS 4401c07183120000   weighted_pred_flag clear
//	veryfast/medium/slow   PPS 4401c172b4624000   weighted_pred_flag set
//	medium + weightp=0     PPS 4401c172b0624000   weighted_pred_flag clear
//
// The claim is now the reverse: this channel is filled against the PPS x265
// writes by default, weighted prediction on, which is the P-skip dev-111 asked for.
// The harness pins `weightp=1` to get it at `ultrafast`, and this reads the
// property rather than the flag: the picture parameter set out of the init
// segment the channel is actually publishing, parsed with mp4ff. A preset
// change, a flag removal or a different ffmpeg all show up here, and none of
// them shows up in a flag string.
func assertTheFeedUsesWeightedPrediction(t *testing.T, h *Harness, configID, track string) {
	t.Helper()
	body, status, err := h.get(h.public, fmt.Sprintf("%s/channels/ladder/%s/%s/init-1.mp4",
		h.publicBase, configID, track))
	if err != nil || status != 200 {
		t.Fatalf("fetching the %s init to read its parameter sets: status=%d err=%v", track, status, err)
	}
	file, err := mp4.DecodeFile(bytes.NewReader(body))
	if err != nil {
		t.Fatalf("decoding the %s init: %v", track, err)
	}
	stsd := file.Moov.Traks[0].Mdia.Minf.Stbl.Stsd
	if stsd.HvcX == nil || stsd.HvcX.HvcC == nil {
		t.Fatalf("the %s init carries no hvc1 sample entry with an hvcC", track)
	}
	spsNALUs := stsd.HvcX.HvcC.GetNalusForType(hevc.NALU_SPS)
	ppsNALUs := stsd.HvcX.HvcC.GetNalusForType(hevc.NALU_PPS)
	if len(spsNALUs) == 0 || len(ppsNALUs) == 0 {
		t.Fatalf("the %s hvcC carries %d SPS and %d PPS", track, len(spsNALUs), len(ppsNALUs))
	}
	sps, err := hevc.ParseSPSNALUnit(spsNALUs[0])
	if err != nil {
		t.Fatalf("parsing the %s SPS: %v", track, err)
	}
	pps, err := hevc.ParsePPSNALUnit(ppsNALUs[0], map[uint32]*hevc.SPS{uint32(sps.SpsID): sps})
	if err != nil {
		t.Fatalf("parsing the %s PPS: %v", track, err)
	}
	if !pps.WeightedPredFlag {
		t.Fatalf("the %s feed's PPS clears weighted_pred_flag (%x), so this lane would fill against a PPS no "+
			"default x265 encode carries and dev-111's P-skip would go unexercised. Check the harness's "+
			"-x265-params: `weightp=1` is what makes the lane independent of the preset", track, ppsNALUs[0])
	}
	t.Logf("the feed's PPS is %x — weighted_pred_flag set, so the filler codes dev-111's P-skip", ppsNALUs[0])
}

// refusalCount reads open_origin_segments_refused_total for the whole channel.
//
// The teardown sweep already holds this counter at zero and would fail the
// scenario if it moved, so reading it here is not the assertion — it is the
// series. The counter is sampled once per cycle and the samples are logged,
// because the sweep can say "it moved" and cannot say *when*, and a refusal that
// appears at cycle 14 of 20 is a different defect from one present from the
// first transit (the log announces once per track per minute, the counter does
// not lie).
func refusalCount(t *testing.T, h *Harness) float64 {
	t.Helper()
	body, err := h.metrics()
	if err != nil {
		t.Fatalf("scraping metrics for the refusal sample: %v", err)
	}
	total := 0.0
	for name, value := range ParseMetrics(body) {
		if strings.HasPrefix(name, "open_origin_segments_refused_total") {
			total += value
		}
	}
	return total
}

// filledCounts reads segments_filled_total for each named track.
func filledCounts(t *testing.T, h *Harness, tracks ...string) map[string]float64 {
	t.Helper()
	body, err := h.metrics()
	if err != nil {
		t.Fatalf("scraping metrics for the fill baseline: %v", err)
	}
	values := ParseMetrics(body)
	counts := make(map[string]float64, len(tracks))
	for _, track := range tracks {
		counts[track] = values[`open_origin_segments_filled_total{channel="ladder",track="`+track+`"}`]
	}
	return counts
}

// waitForFillToAdvance is waitForFilledSegments for a scenario that fills more
// than once, and the difference between them is a vacuous precondition.
//
// segments_filled_total is cumulative over the life of the channel. Every
// scenario of the filler lane fills exactly once, so "the counter is above
// zero" is a sound way to say "this span has materialised"; from the second
// span onward it is true before the cut has even been noticed, and an
// observation started on it samples the *head* of the span — the positions the
// deadline backstop ruled on before the fill reached back over them, which are
// legitimately EXT-X-GAP and are exactly what judgeGaps describes.
//
// This lane found that the hard way: cycle 5 read four of four polls with
// a-main marked, on a channel behaving perfectly. A gap assertion whose
// precondition has silently stopped holding does not measure a laxer property,
// it measures a different one, and it fails on correct code — which is the
// friendlier of the two ways for it to be wrong. The other way is a scenario
// that asserts something *is* filled and starts sampling before it is.
func waitForFillToAdvance(t *testing.T, h *Harness, before map[string]float64, tracks ...string) {
	t.Helper()
	h.WaitFor(30*time.Second, "this cycle's own filled segment on every named track", func() (bool, string, error) {
		body, err := h.metrics()
		if err != nil {
			return false, string(body), err
		}
		values := ParseMetrics(body)
		ready := true
		observed := make([]string, 0, len(tracks))
		for _, track := range tracks {
			filled := values[`open_origin_segments_filled_total{channel="ladder",track="`+track+`"}`]
			ready = ready && filled > before[track]
			observed = append(observed, fmt.Sprintf("%s filled=%.0f (was %.0f)", track, filled, before[track]))
		}
		return ready, strings.Join(observed, " "), nil
	})
}

// judgeGapsAcrossSpans is judgeGaps for a scenario that opens more than one
// filler span, and the difference is the window rather than the assertion.
//
// judgeGaps holds every currently-marked position against *the* span's opening
// and calls anything more than two segments away a hole inside a materialised
// span. That is exactly right for a scenario with one outage in it. It composes
// badly with twenty, because a gap is never taken back (dev-21): the position each
// earlier outage began inside stays marked and stays 404 for as long as it is in
// the window, and this channel's window is sixty seconds against a cycle of
// about nine. So from the third transit onward the playlist legitimately carries
// marks belonging to spans that closed half a minute ago, and reading them
// against the current span's opening reports a channel doing precisely what it
// was designed to do — measured here at a-main/894480750, marked 16 s before the
// span it was judged against opened, refused by the origin throughout.
//
// The invariant that does hold across repeated spans is the one this asserts:
// every marked position is at the head of *some* span this run opened, and no
// marked position is served. The second half is unchanged and is the sharp one —
// a gap over bytes the origin answers 200 for is the seam hls.js treats as fatal
// and is fatal here at any cycle count.
func judgeGapsAcrossSpans(t *testing.T, h *Harness, observation spanObservation, openings []time.Time, segment time.Duration) {
	t.Helper()
	if observation.gaps == 0 {
		return
	}
	var served, orphaned []string
	for track, positions := range observation.gapped {
		for _, number := range positions {
			body, status, err := h.get(h.public, fmt.Sprintf("%s/channels/ladder/%s/%s/%d.m4s",
				h.publicBase, configIDInForce(t, h, track), track, number))
			if status == 200 {
				served = append(served, fmt.Sprintf("%s/%d served %d bytes behind an EXT-X-GAP", track, number, len(body)))
			}
			start := positionStart(number, segment)
			atSomeHead := slices.ContainsFunc(openings, func(from time.Time) bool {
				return !start.Before(from.Add(-2*segment)) && !start.After(from.Add(2*segment))
			})
			if !atSomeHead {
				orphaned = append(orphaned, fmt.Sprintf("%s/%d starts at %s, at the head of none of the %d spans this run opened (err=%v)",
					track, number, start, len(openings), err))
			}
		}
	}
	slices.Sort(served)
	slices.Sort(orphaned)
	if len(served) > 0 {
		t.Fatalf("an EXT-X-GAP was advertised over bytes the origin serves:\n  %s", strings.Join(served, "\n  "))
	}
	if len(orphaned) > 0 {
		t.Fatalf("an EXT-X-GAP was advertised over a position no filler span began inside:\n  %s", strings.Join(orphaned, "\n  "))
	}
}

// lateReturns counts the returns every node this harness started held as later
// than its drift tolerance and re-anchored on: the stage's one INFO line per
// such return (dev-1432).
func lateReturns(h *Harness) int {
	count := 0
	for _, process := range h.nodeProcesses() {
		count += strings.Count(processText(process), "a track returned on its own timeline later than the drift tolerance")
	}
	return count
}

// heldReturn is how late the held-return arm's last cycle delivers its feed:
// past the drift tolerance (d/2, internal/channel's classificationPolicy) by
// three seconds, 7.5 times under MaxLead (30 s) and 15 times under the
// plausibility clamp (60 s).
const heldReturn = 2 * hevcSegment

// holdLeg puts a cut leg back as restoreLeg does, except that every datagram
// reaches the node late by late after this relay read it (dev-1445). A tap cut
// alone returns on time with its timeline stepped by the outage, so the node
// re-anchors on nothing; held, the step arrives behind its Interval's offset,
// which is the return the stage holds as late and re-anchors on.
func holdLeg(t *testing.T, h *Harness, leg string, late time.Duration) {
	t.Helper()
	relay, input := h.legPorts(leg)
	portHandover.RLock()
	conn := h.reservation.takeUDP(relay)
	portHandover.RUnlock()
	if conn == nil {
		t.Fatalf("the %s leg's relay port %d was not reclaimed by its cut, so there is no socket to hold", leg, relay)
	}
	// Kept as the leg's tap, so the harness closes it with the others before
	// its teardown asks whether the relay port was let go.
	tap := &udpPTSTap{conn: conn, done: make(chan struct{})}
	h.taps[leg] = tap
	type datagram struct {
		due  time.Time
		body []byte
	}
	queue := make(chan datagram, 1<<14)
	go func() {
		defer close(tap.done)
		defer close(queue)
		buf := make([]byte, 64<<10)
		for {
			n, _, err := conn.ReadFromUDP(buf)
			if err != nil {
				return
			}
			queue <- datagram{time.Now().Add(late), bytes.Clone(buf[:n])}
		}
	}()
	go func() {
		target := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: input}
		for held := range queue {
			time.Sleep(time.Until(held.due))
			_, _ = conn.WriteToUDP(held.body, target)
		}
	}()
}

// TestAnHEVCChannelFillsAndRecoversTwentyTimes is the lane's headline claim,
// and every clause of it is asserted from outside the process.
func TestAnHEVCChannelFillsAndRecoversTwentyTimes(t *testing.T) {
	t.Parallel()
	h := newHarnessWith(t, "filler", feedChoice{videoEncoder: encoderX265})
	h.expectsFillerReturnDiscards(requiredAtEvents, "each of the twenty outages ends in a return into filled positions: 2227 to 3560 units in "+
		"the run that first counted it")
	h.expectsReanchors("ladder", 1, "held return", requiredAtEvents, "the held-return arm's last cycle comes back "+
		"later than the drift tolerance, which re-anchors by design (dev-1445)")
	h.expectsReanchorDiscards(boundedByEvents, "the held return re-anchors, and its units ahead of the returning IDR, "+
		"which no Interval can place, are discarded: 34 v720 and 17 a-main units in the run that first counted it (dev-1445)")
	waitForLive(t, h, "v720", "a-main")
	waitForPublishedHLSPlaylists(t, h)
	waitForCompletedSegments(t, h, "v720", "a-main")
	assertVideoIsHEVCOnTheWire(t, h)

	tracks := []string{"v720", "a-main"}
	configID := configIDInForce(t, h, "v720")
	assertTheFeedUsesWeightedPrediction(t, h, configID, "v720")
	initBefore := map[string][32]byte{}
	for _, track := range tracks {
		initBefore[track] = fetchInitDigest(t, h, configID, track)
	}

	refusals := make([]float64, 0, hevcCycles+1)
	refusals = append(refusals, refusalCount(t, h))
	gapPolls, polls := 0, 0
	openings := make([]time.Time, 0, hevcCycles)

	for cycle := 1; cycle <= hevcCycles; cycle++ {
		filledBefore := filledCounts(t, h, tracks...)
		h.cutLeg("hi")
		h.cutLeg("mid")
		_, spanOpened := waitForFillerState(t, h)
		openings = append(openings, payloadInstant(t, spanOpened, "from"))
		// The cycle's own non-vacuity guard, and it has to be this cycle's:
		// a Configuration the generator refused reaches FILLER and never
		// produces, and this is where that fails — inside the cycle it happened
		// in, rather than at the end as a count that came up short.
		waitForFillToAdvance(t, h, filledBefore, tracks...)

		// Watched rather than sampled, and judged by judgeGaps' own reading of what
		// "zero EXT-X-GAP on filled tracks" means rather than by a stricter one
		// invented here.
		//
		// The stricter one was tried first and it is wrong, which is worth
		// recording because the wrongness is not obvious. A span opens with the
		// positions the deadline backstop ruled on during the loss timeout
		// already marked, the fill reaches back over the ones it can, and the
		// head position — the one the outage began inside — stays marked and
		// stays 404. That position is not a filled position: nothing was
		// generated for it and no player is told to skip slate. judgeGaps is the
		// assertion this lane actually wants, and it is sharp: a marked position the
		// origin *serves* is a fatal finding, and so is a marked position away from
		// the span's head, which is a hole inside a materialised span (dev-21, dev-70,
		// dev-71).
		observation := observeAcrossSpan(t, h, hevcSegment, tracks...)
		polls += observation.polls
		gapPolls += observation.gaps
		judgeGapsAcrossSpans(t, h, observation, openings, hevcSegment)

		// The last cycle is the held-return arm (dev-1445): both legs come back
		// heldReturn late, so the node holds one return as late and re-anchors
		// on it, and the allowance below is exercised at a count of one. Last,
		// because every later return would have to be held as late again to
		// stay on the map it moves.
		if cycle == hevcCycles {
			holdLeg(t, h, "hi", heldReturn)
			holdLeg(t, h, "mid", heldReturn)
		} else {
			h.restoreLeg("hi")
			h.restoreLeg("mid")
		}
		waitForLive(t, h, tracks...)

		// Per cycle rather than at the end, for the reason the filler soak states: a
		// run that broke in its second transit should say so in its second
		// transit. The init is hashed every cycle because GEN-4's shared init is
		// what makes the transit seamless, and a Configuration that reopened
		// mid-run would leave the final reading identical to the first if it
		// reopened twice.
		for _, track := range tracks {
			if after := fetchInitDigest(t, h, configIDInForce(t, h, track), track); after != initBefore[track] {
				t.Fatalf("cycle %d: the %s init changed across the transit: %x -> %x",
					cycle, track, initBefore[track], after)
			}
			assertNoRepeatedPosition(t, h, track)
		}
		refusals = append(refusals, refusalCount(t, h))
	}

	records := timelineRecords(t, h)
	opened := recordsOfType(withoutFillerJoins(records), "filler.opened")
	closed := recordsOfType(withoutFillerJoins(records), "filler.closed")
	evidence := map[string]any{
		"cycles": hevcCycles, "fillerOpened": len(opened), "fillerClosed": len(closed),
		"refusalSamples": refusals, "gapPolls": gapPolls, "polls": polls,
		"initDigestV720":  fmt.Sprintf("%x", initBefore["v720"]),
		"initDigestAMain": fmt.Sprintf("%x", initBefore["a-main"]),
	}
	dir := h.persistReport("hevc-filler", evidence)
	t.Logf("%d HEVC cycles: %d filler.opened, %d filler.closed, %d/%d polls saw a gap on a filled track, "+
		"segments_refused_total %v across the run, init v720=%x a-main=%x; evidence in %s",
		hevcCycles, len(opened), len(closed), gapPolls, polls, refusals,
		initBefore["v720"], initBefore["a-main"], dir)

	// Exactly, in both directions. Fewer means a cycle did not reach slate and
	// the lane measured a healthy channel through part of its run; more means
	// the channel flapped, which is a different defect and not a better one.
	// Spans, not rows: a track joining an open span writes a filler.opened of
	// its own (dev-566), and since dev-692 one does whenever its ingest wrote the
	// position the span opens at, a quarter or so of these cycles (dev-703).
	// withoutFillerJoins drops those and keeps a span that closes and reopens.
	if len(opened) != hevcCycles || len(closed) != hevcCycles {
		t.Fatalf("%d cycles produced %d filler.opened and %d filler.closed, want exactly %d of each; evidence in %s",
			hevcCycles, len(opened), len(closed), hevcCycles, dir)
	}
	if last := refusals[len(refusals)-1]; last != 0 {
		t.Fatalf("open_origin_segments_refused_total reached %.0f over %d HEVC transits; samples %v; evidence in %s",
			last, hevcCycles, refusals, dir)
	}

	// dev-91's invariants, on the positions nothing is wrong with. They are the
	// reason this lane reads bytes at all: dev-84 and dev-86 both satisfied every
	// playlist-level assertion in this suite, and both were holes in served
	// media.
	//
	// dev-91's re-anchor arm is not called here. Cutting a tap under a running
	// encoder returns PTS that continues the anchor already in force, so on cycles
	// 1 to 19 TIME-8 has nothing to re-anchor and no interval.closed row is
	// written — the commoner of the two recoveries an operator sees, and the one
	// the filler lane's switchover scenario runs as its first arm for that reason.
	// Cycle 20 is the held-return arm: its return comes back later than the drift
	// tolerance and re-anchors by design, so every run now has exactly one
	// boundary. Whether to call assertBytesEitherSideOfEachReanchor on it is left
	// to a later change (dev-1445).
	//
	// The one Interval a cut may open is declared (dev-1432): a return the node held
	// as later than its drift tolerance whose IDR moves the map re-anchors by
	// design (dev-253, ADR-0002), and the node says so in one line per such return.
	// Each line allows one row, read from the node, never from a constant here;
	// any other row is red. The held-return arm makes the count one at least.
	assertHealthyPositionsAreWhole(t, h, records, hevcSegment, tracks...)
	boundaries, late := recordsOfType(records, "interval.closed"), lateReturns(h)
	t.Logf("%d interval.closed rows, %d returns the node held as late", len(boundaries), late)
	if late == 0 {
		t.Errorf("the held-return arm brought both legs back %s late and the node held no return as late: "+
			"the allowance below was not exercised", heldReturn)
	}
	if len(boundaries) != late {
		t.Errorf("twenty tap cuts under a running encoder produced %d interval.closed rows and the node "+
			"held %d returns as late; a recovery that continues the encoder's own timeline has nothing "+
			"to re-anchor unless it came back late", len(boundaries), late)
	}

	positions, _, err := mediaPositions(h, "v720")
	if err != nil {
		t.Fatal(err)
	}
	report, err := ProbeAvailability(t.Context(), h.public, positions)
	requireCompleteAvailability(t, "hevc v720 after twenty transits", positions, report, err)
	h.Close()
}

// TestPlayersStayContinuousAcrossAnHEVCFillerSpan is the automatable half of the
// HEVC player check.
//
// The whole check is the player scenarios run on an HEVC channel **with a
// person watching** hls.js, dash.js and Safari, and nothing here substitutes
// for a person; what this does is the part a machine can repeat, which is the
// same live→filler→live transit TestPlayersStayContinuousAcrossAFillerSpan
// drives, on the other codec.
//
// It is a separate test rather than a second arm of
// TestPlayersStayContinuousAcrossAFillerSpan because the two have different
// expected outcomes and should be able to disagree. Browser HEVC in Media Source
// Extensions is a platform decision rather than a property of these bytes:
// Chrome plays `hvc1` where the operating system and the build allow it and
// refuses it elsewhere, so a red verdict here can mean the channel is wrong or
// can mean this machine's Chrome will not play HEVC at all. Folding that into
// the AVC test would let a platform fact fail a channel assertion.
//
// The channel is asserted to have reached slate either way, for the reason the
// AVC version gives: a driver whose stop-encoder was refused produces a green
// player verdict over a channel that never went to slate, which is a pass that
// measured nothing.
func TestPlayersStayContinuousAcrossAnHEVCFillerSpan(t *testing.T) {
	t.Parallel()
	requirePlayerDriver(t)
	h := newHarnessWith(t, "filler", feedChoice{videoEncoder: encoderX265})
	h.expectsFillerReturnDiscards(boundedByEvents, "each of the three restarts returns into positions the fill wrote: 100 "+
		"units of v720 and 188 to 198 of a-main in the three runs that first counted it (dev-1003)")
	h.expectsReanchors("ladder", 3, "encoder restart", boundedByEvents, "each restarted encoder begins a timeline of "+
		"its own: three in the one archived run, of 2026-11-03 (dev-1674)")
	h.expectsReanchorDiscards(boundedByEvents, "each restarted encoder is re-anchored on, and the units of the new "+
		"session that no Interval can place are discarded: 2 to 3 units of a-main in the three runs that first "+
		"counted it (dev-645, dev-1003)")
	h.expectsDiscards("ingest-demux", feedRestartedOnItsSession)
	waitForLive(t, h, "v720", "a-main")
	waitForPlayableWindow(t, h, "v720", "a-main")
	assertVideoIsHEVCOnTheWire(t, h)
	pc := startPlayerControlFor(t, h, "v720", "a-main")
	page := startPlayerPage(t, h)

	run := runDriver(t, 8*time.Minute, driveArgs(page, "encoder-restart", "--control", pc.base))
	records := timelineRecords(t, h)
	opened := recordsOfType(withoutFillerJoins(records), "filler.opened")
	closed := recordsOfType(withoutFillerJoins(records), "filler.closed")
	into, outOf, states := fillerTransitions(records)
	dir := h.persistReport("player-hevc-filler-span", map[string]any{
		"driver":       run,
		"fillerOpened": len(opened), "fillerClosed": len(closed),
		"intoFiller": into, "outOfFiller": outOf, "states": states,
	})

	// The channel first, so a player failure is never reported over a channel
	// that was also wrong.
	if len(opened) != 3 || len(closed) != 3 {
		t.Fatalf("three encoder restarts produced %d filler.opened and %d filler.closed on the HEVC channel, "+
			"want one span each; states %v; evidence in %s", len(opened), len(closed), states, dir)
	}
	if run.Overall != "passed" {
		t.Fatalf("a player across an HEVC filler span: overall verdict %q, want passed. The channel produced "+
			"its three spans, so this is the players' verdict and not the channel's — check whether this "+
			"machine's Chrome plays hvc1 in Media Source Extensions at all before reading it as a defect; "+
			"evidence in %s\nstderr:\n%s", run.Overall, dir, run.Stderr)
	}
	t.Logf("players passed x3 across %d HEVC filler spans (%d into FILLER, %d out); states %v; evidence in %s",
		len(opened), into, outOf, states, dir)
	h.Close()
}
