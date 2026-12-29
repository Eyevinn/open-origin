//go:build live

package live

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/dash-mpd/mpd"
	"github.com/Eyevinn/mp4ff/mp4"
)

// The failover lane: ING-13's criterion at the only level it can be settled at.
//
// Twenty cycles, because one switch proves the mechanism and twenty prove the
// arithmetic. A switch is a re-anchor, and a re-anchor is where segment
// numbering can go wrong in a way that only shows up on the *next* one: a
// standby placed back where its own timestamps pointed would have every segment
// after the switch refused for the life of the channel, and a single cycle
// against a store whose cursor had not yet advanced past the overlap would pass.
// So the lane runs the cycle twenty times and then asks the playlist whether
// the numbers are still strictly increasing and contiguous.
//
// # What it declares that it will trip, and the one it cannot declare through
// the harness
//
// Forty re-anchors in one run crosses A18 (increase(reanchors_total[1h]) > 6)
// by design, and that is the point of stating it: an operator watching this
// scenario on a real node would page, and the runbook's answer is the switch
// count beside it. h.expectsCounterToMove is the harness's way of saying so,
// and it cannot be used here: it accepts only the zero-tolerance counters
// the teardown sweep holds at zero (quiet_live_test.go's quietCounters), and
// open_origin_reanchors_total is not one of them — deliberately, since half a
// dozen existing lanes re-anchor on purpose. Adding it to that list would
// change the sweep for every one of them. So the declaration is this paragraph
// and the assertion below, which is the stronger statement anyway: not "this
// counter may move" but "it moved by exactly forty".
//
// What the sweep does hold this lane to is the three counters that matter most
// here — segments_refused_total above all, which is what a re-anchor the store
// refused would climb. Only cutLeg's own declaration is in force
// (dropped_units_total, for the half a PES packet a cut can leave), and
// Harness.Close runs assertQuiet unchanged.
//
// # Why the switch takes a loss timeout and not a socket close
//
// Cutting the active's tap stops its media with the node's socket still bound,
// which is the outage every datagram transport actually delivers: UDP is
// connectionless, so nothing fails and no SourceLost is emitted. The arbiter
// therefore reaches the starvation verdict — the clock-driven half of the rule
// — after lossTimeout, which is also when the filler decides to stand in. The
// two thresholds are the same number on purpose (one answer per channel), so
// a failover on this transport costs a short filler span, and the lane asserts
// the positions under it are whole rather than pretending they are not there.
// A connection-oriented door switches on the close instead and costs none;
// that is dev-156's lane, not this one.
func TestTwentyFailoverCyclesSwitchAndReturnWithNoRefusedSegment(t *testing.T) {
	t.Parallel()
	h := newHarness(t, "redundancy")
	h.expectsFillerReturnDiscards(anyAmount, "each outage fills before the switch, and the leg that takes over arrives into filled "+
		"positions: 2821 to 3538 units in the run that first counted it")
	h.expectsTruncationDiscards(anyAmount, "each switch is a re-anchor whose IDR can land inside the position the other leg left "+
		"open: 634 to 653 units in the run that first counted it")
	h.expectsReanchorDiscards(anyAmount, "every switch between the two live encoders is a re-anchor, and each can discard what the "+
		"pacer held ahead of the clock for the old anchor as well as what maps below the new one: "+
		"1700 units over the twenty cycles in the run that first counted it (dev-645)")
	h.declareDiscards("ts-ingest", eachReanchor, boundedByEvents, "the two encoders' timestamps never meet, so a failover "+
		"continues nothing, and what the standby held from the active's last unit to the switch is counted on its door "+
		"(dev-920): a loss timeout of media and the arbiter's lag, about one position on this grid, a failover and almost "+
		"nothing a switch-back, so one position a switch, each a re-anchor, bounds a cycle: 1027 units on v720 and 2057 "+
		"on a-main over the twenty cycles in the run that first counted it")
	waitForLive(t, h, "v720", "a-main")
	waitForPublishedHLSPlaylists(t, h)

	const (
		cycles  = 20
		segment = 2 * time.Second
	)
	h.expectsReanchors("ladder", 2*cycles, "input switch", requiredAtEvents, "every switch and every return opens "+
		"an Interval on the other encoder's timeline, which the lane asserts below and the survey of dev-1674 showed")

	// Forty switches are forty WARN lines, and the teardown sweep holds a
	// scenario to the warnings it declared. It is a warning rather than an info
	// line for the reason the max-filler alarm is one: an operator arriving at
	// the log after a dashboard moved is looking for the instant the channel
	// changed what it was serving, and that instant has to be findable by
	// filtering to warnings. Declaring it here is the harness's way of saying
	// "this scenario produces this on purpose", which is what keeps the sweep
	// meaningful for the lanes that do not.
	h.expectsWarning("the channel switched input",
		"the lane cuts and restores the active twenty times, and each switch is announced once")

	// Both legs are delivering and exactly one is live, which is the steady
	// state every cycle below returns to.
	h.WaitFor(20*time.Second, "the active leg carrying the channel", func() (bool, string, error) {
		return liveLegIs(h, "main")
	})

	intervalsBefore := len(recordsOfType(timelineRecords(t, h), "interval.opened"))
	reanchorsBefore := readReanchors(t, h, "ladder")

	// Each half-cycle waits for the *re-anchor*, not merely for the gauge to
	// move, and that ordering is the lane's one hard-won lesson. A first version
	// restored the active as soon as the standby read live — about a second after
	// the cut — and the two legs then changed places every three seconds, faster
	// than the timing stage can settle a boundary: the arbiter did its job
	// perfectly (forty switches, twenty each way) and the channel produced three
	// Intervals rather than forty, spending the run in DEGRADED and on filler
	// with held runs abandoned before they could corroborate. A failover is a
	// decision an audience lives with for longer than one segment, so the lane
	// lets each one land before it causes the next.
	intervals := intervalsBefore
	settle := func(cycle int, leg string, expect int) {
		h.WaitFor(25*time.Second,
			fmt.Sprintf("cycle %d: %s carrying the channel under a new anchor", cycle, leg),
			func() (bool, string, error) {
				live, observation, err := liveLegIs(h, leg)
				if err != nil {
					return false, observation, err
				}
				opened := len(recordsOfType(timelineRecords(t, h), "interval.opened"))
				return live && opened >= expect, fmt.Sprintf("%s, %d Intervals (want %d)",
					observation, opened, expect), nil
			})
		intervals = expect
	}

	for cycle := 1; cycle <= cycles; cycle++ {
		h.cutLeg("hi")
		settle(cycle, "backup", intervals+1)

		h.restoreLeg("hi")
		settle(cycle, "main", intervals+1)
	}

	// **Twenty switches and twenty switch-backs**, counted off the arbiter's own
	// log line rather than off the gauge: open_origin_input_active is a gauge and
	// says which leg is live, never how many times the channel moved, which is
	// MON-12's bound working as intended.
	away, back := countSwitches(t, h)
	if away != cycles || back != cycles {
		t.Errorf("the log records %d switches to the standby and %d back, want %d of each",
			away, back, cycles)
	}

	// **The Interval count moved by forty**, which is the half that needs two
	// encoders: one feed relayed to two ports would return the same PTS on both
	// legs, the anchor in force would still hold, and this number would be zero
	// for a channel that was failing over perfectly well.
	opened := len(recordsOfType(timelineRecords(t, h), "interval.opened"))
	if got, want := opened-intervalsBefore, 2*cycles; got != want {
		t.Errorf("%d Intervals opened across %d cycles, want %d — one per switch and one per return",
			got, cycles, want)
	}

	// **Forty re-anchors**, the metric beside the timeline. A18 is crossed on
	// purpose; see the header.
	reanchors := readReanchors(t, h, "ladder")
	if got, want := reanchors-reanchorsBefore, float64(2*cycles); got != want {
		t.Errorf("open_origin_reanchors_total moved by %.0f across %d cycles, want %.0f", got, cycles, want)
	}
	t.Logf("%d cycles: %d switches away, %d back, %d Intervals, %.0f re-anchors — A18's bound of 6 "+
		"per hour is crossed by design", cycles, away, back, opened-intervalsBefore, reanchors-reanchorsBefore)

	// **Zero refused segments**, which is the assertion the twenty cycles exist
	// for: a switch that reused a number would have the store refuse the
	// rewrite, and every segment after it. It is read here as well as swept at
	// teardown, so the failure names this lane rather than the sweep.
	if refused, present, body, err := h.metric(`open_origin_segments_refused_total{channel="ladder"}`); err != nil {
		t.Errorf("reading the refusal counter: %v", err)
	} else if present && refused != 0 {
		t.Errorf("open_origin_segments_refused_total = %.0f after %d switches; a re-anchor that reused "+
			"a number is refused per segment for the life of the channel:\n%s", refused, 2*cycles, body)
	}

	// **No position is lost on either track, and any that were would be
	// declared.** The bound was one lost audio position per re-anchor until
	// dev-176, and both halves of that — the one and the audio — are worth keeping
	// written down, because the mechanism was not what it looked like.
	//
	// It was never the mux's interleaving. Instrumented over this lane: what a
	// re-anchor drops is every audio unit that arrived between the break and the
	// anchoring video IDR, all of it entirely below the new anchor's PTS and
	// none of it straddling — audio needs no random-access point to resume and
	// the anchor waits up to a GOP for one (ADR-0002), so audio arrives for the
	// whole of that wait and video's first position always holds the IDR itself.
	// That left a-main three positions behind the live edge when its fill
	// opened, and this scenario's one-segment lossTimeout let the fill reach
	// only one, so the position in between was written by nobody and recorded
	// missing. internal/channel's fillBacklog now reaches the backstop's
	// frontier whatever the timeout, and the same twenty cycles record zero
	// segments.missing rows where they recorded twenty.
	//
	// The declaration check stays under the zero rather than being replaced by
	// it: if a position is ever lost again it is ADR-0012's posture that has to
	// hold — a missing segment is signalled, not served — and a lane that
	// asserted only the count would let a silent hole through.
	declared := damagedPositions(timelineRecords(t, h))
	gaps := 0
	for _, track := range []string{"v720", "a-main"} {
		positions, playlist, err := mediaPositions(h, track)
		if err != nil {
			t.Fatalf("reading the %s playlist: %v", track, err)
		}
		for _, position := range positions {
			if !position.Gap {
				continue
			}
			gaps++
			if track == "v720" {
				t.Errorf("v720 advertises EXT-X-GAP at position %d after %d switches; the video "+
					"track is what the anchor is established on and it must not lose a position "+
					"to a re-anchor:\n%s", position.Number, 2*cycles, playlist)
				continue
			}
			if why, described := declared[track][position.Number]; !described {
				t.Errorf("%s advertises EXT-X-GAP at position %d and the timeline describes no "+
					"row for it; a hole nothing declared is not a signalled hole (ADR-0012):\n%s",
					track, position.Number, playlist)
			} else {
				t.Logf("%s position %d is gapped and declared (%s)", track, position.Number, why)
			}
		}
		assertNoRepeatedPosition(t, h, track)
	}
	if gaps != 0 {
		t.Errorf("%d gapped positions across %d re-anchors, want none: a re-anchor leaves a track "+
			"behind the live edge and the fill reaches back to the backstop's frontier for it (dev-176)",
			gaps, 2*cycles)
	}

	// The three filler assertions, reused as they stand: no repeated position
	// (above), published bytes stable across two reads, and every healthy
	// position whole. Together they are "no overlapping segment numbers" as an
	// observer outside the process can put it — a position, once published, is
	// those bytes — which is what a switch could break without the playlist
	// ever showing it.
	assertPublishedBytesAreStable(t, h, segment, "v720", "a-main")
	assertHealthyPositionsAreWhole(t, h, timelineRecords(t, h), segment, "v720", "a-main")

	h.Close()
}

// TestAnActiveThatNeverArrivesBringsTheChannelUpOnItsStandby is dev-554's cold
// start as dev-599 refined it. Before the active has delivered, a standby takes
// the channel once it has delivered for a full loss timeout with the active
// silent, measured from the later of the channel's start and the standby's
// first unit, and not before. So a channel started while its active's encoder
// is down comes up on the standby about one loss timeout after the standby's
// first unit. Under the literal first rule it never came up at all. The
// restored active then returns under this template's "preferred", which is the
// ordinary switch-back.
//
// That a standby merely up first does not win against an active arriving
// inside the timeout, or a few milliseconds behind it after the timeout, is
// internal/ingest's unit tests and, for the second, the CMAF-Ingest pair lane:
// this rig cannot place an active's first unit that finely.
//
// The cold start is a node restart with the active's tap cut, which is the one
// way this harness has of starting a node with only one leg delivering: the feed
// is started before the node, so the first start has both.
func TestAnActiveThatNeverArrivesBringsTheChannelUpOnItsStandby(t *testing.T) {
	t.Parallel()
	h := newHarness(t, "redundancy")
	waitForLive(t, h, "v720", "a-main")
	h.WaitFor(20*time.Second, "the active leg carrying the channel", func() (bool, string, error) {
		return liveLegIs(h, "main")
	})
	h.expectsWarning("the channel switched input",
		"the restarted node starts with its active cut, so the standby takes the channel a loss timeout after its first unit, "+
			"and the restored active returns under preferred")
	h.expectsReanchors("ladder", 1, "switch back to the restored active", boundedByEvents, "the switch back "+
		"re-anchors on the active's timeline: one in the one archived run, the survey of dev-1674")
	h.expectsReanchorDiscards(boundedByEvents, "the restored active returns under preferred, each switch is a re-anchor, and the audio "+
		"re-map at the switch back can discard what maps below the new anchor, when the phase against the grid "+
		"allows (runbook A7, dev-233, dev-645): 11 units on a-main in the run that first counted it (dev-892)")
	h.expectsDiscards("ts-ingest", "the cold start's switch discards what the standby delivered before it, which the channel "+
		"carried nothing for, and counts it on the door (dev-920): a loss timeout of media and the arbiter's lag, just over the "+
		"one position the timeline's single re-anchor allows, so no event bounds it: 51 units on v720 and 77 on a-main in "+
		"the run that first counted it")

	// redundancy.cue.tmpl's filler.lossTimeout, which is the arbiter's too.
	const lossTimeout = 2 * time.Second

	h.stopNode(os.Interrupt)
	h.cutLeg("hi")
	h.restartNode()
	restarted := time.Now()

	// The group is built on the active, and the standby takes the channel a loss
	// timeout after its own first unit, which arrives after the node has bound
	// the input. restarted is read up to one 50 ms startup poll after the node
	// logged that it was serving, so the bound allows 100 ms of that slack.
	var tookOver time.Duration
	h.WaitFor(lossTimeout+10*time.Second, "the standby taking a channel whose active never arrived",
		func() (bool, string, error) {
			live, observation, err := liveLegIs(h, "backup")
			if live {
				tookOver = time.Since(restarted)
			}
			return live, fmt.Sprintf("%s, %s after the restart", observation,
				time.Since(restarted).Round(time.Millisecond)), err
		})
	if tookOver < lossTimeout-100*time.Millisecond {
		t.Errorf("the standby took the channel %s after the restart, before it could have delivered for "+
			"the %s loss timeout", tookOver.Round(time.Millisecond), lossTimeout)
	}
	t.Logf("the standby took the channel %s after the node reported serving (lossTimeout %s)",
		tookOver.Round(time.Millisecond), lossTimeout)
	waitForLive(t, h, "v720", "a-main")

	h.restoreLeg("hi")
	h.WaitFor(25*time.Second, "the restored active carrying the channel again", func() (bool, string, error) {
		return liveLegIs(h, "main")
	})
	if away, back := countSwitches(t, h); away != 1 || back != 1 {
		t.Errorf("the restarted node logs %d switches to the standby and %d back, want one of each: the "+
			"cold-start takeover and the preferred return", away, back)
	}

	h.Close()
}

// liveLegIs reads open_origin_input_active and reports whether exactly the named
// leg is carrying the channel.
//
// Exactly, and not merely "this one reads 1": the gauge is published for every
// declared input of the group, so a reading where both are live is a bug in the
// arbiter's own bookkeeping and not a transitional state — moveTo snapshots the
// whole group under one lock.
func liveLegIs(h *Harness, leg string) (bool, string, error) {
	body, err := h.metrics()
	if err != nil {
		return false, "", err
	}
	values := ParseMetrics(body)
	main := values[`open_origin_input_active{channel="ladder",input="main"}`]
	backup := values[`open_origin_input_active{channel="ladder",input="backup"}`]
	observation := fmt.Sprintf("input_active main=%.0f backup=%.0f", main, backup)
	switch leg {
	case "main":
		return main == 1 && backup == 0, observation, nil
	case "backup":
		return backup == 1 && main == 0, observation, nil
	}
	return false, observation, fmt.Errorf("no such leg %q", leg)
}

// switchLine is the arbiter's own log line (internal/ingest/redundancy.go). It
// is the only per-switch record there is: the event carries the same two names
// in Detail, and neither the metric nor the timeline counts switches.
var switchLine = regexp.MustCompile(`msg="the channel switched input" \S+ from=(\S+) to=(\S+)`)

// countSwitches returns how many switches went to the standby and how many came
// back to the active.
func countSwitches(t *testing.T, h *Harness) (away, back int) {
	t.Helper()
	for _, match := range switchLine.FindAllStringSubmatch(processText(h.node), -1) {
		from, to := strings.Trim(match[1], `"`), strings.Trim(match[2], `"`)
		switch {
		case from == "main" && to == "backup":
			away++
		case from == "backup" && to == "main":
			back++
		default:
			t.Errorf("the log records a switch from %q to %q, and this channel has two legs", from, to)
		}
	}
	return away, back
}

// TestALockedPairWhoseSetsDifferPublishesEachLegUnderItsOwnSets is dev-718's lane
// (dev-762): a redundancy pair whose standby describes its video differently,
// which no other lane has. Every other pair in this suite runs two encoders with
// the same arguments, so their SPS and PPS are byte-identical and a restatement
// after a switch (dev-605, dev-651) equals the sets the channel already holds: one that
// went missing, or carried the wrong leg's, changed nothing a lane could see, and
// the dev-605 mutant passed all three redundancy lanes.
//
// So the pair here is dev-718's: two encoders locked on one timeline whose SPS
// differ by the level alone, as the probe that found dev-719 ran it. Both legs are
// pinned to libx264 because its sets are a function of its arguments and it
// honours -level, so the difference is the same on every machine; the lane
// encodes one frame with each leg's own arguments and refuses to run if the two
// SPS are equal, because then it would pass for a channel that never restated
// anything.
//
// One timeline makes every switch a Configuration change and not a re-anchor,
// and the lane cycles failover and switch-back under the template's hysteresis
// and under zero, the second being dev-651's arm. After every switch it holds three
// things:
//
//  1. the Configuration in force carries the SPS of the leg carrying the
//     channel, in its configuration.opened row and in the init its EXT-X-MAP
//     serves (dev-605, dev-651);
//  2. every segment the HLS playlists or the SegmentTimeline MPD list answers
//     200, a gap 200 or 404 (dev-719);
//  3. after a switch-back, the Configuration it opened starts on an IDR: its
//     first position is a segment and not a gap, and that segment's first sample
//     is a sync sample (dev-825's make-before-break).
//
// Failover stays immediate by design, so it opens its Configuration on whatever
// unit the standby sends next and may lose that position's head to a gap; 1 and
// 2 are what it is held to. Since dev-825 it is also the only switch that reaches
// a lost head, so it is the failovers that hold dev-719: with dev-719's fix reverted,
// a failover's position is listed bare and answers 404.
func TestALockedPairWhoseSetsDifferPublishesEachLegUnderItsOwnSets(t *testing.T) {
	t.Parallel()
	template, err := os.ReadFile(filepath.Join("..", "..", "test", "live", "redundancy.cue.tmpl"))
	if err != nil {
		t.Fatal(err)
	}
	hysteresis := templateDuration(t, template, "hysteresis")
	for _, arm := range []time.Duration{hysteresis, 0} {
		t.Run("hysteresis="+arm.String(), func(t *testing.T) {
			t.Parallel()
			runLockedPair(t, withTemplateDuration(t, template, "hysteresis", arm))
		})
	}
}

func runLockedPair(t *testing.T, body []byte) {
	h := newHarnessFromBody(t, "redundancy", body, feedChoice{
		videoEncoder:  encoderX264,
		lockedStandby: []string{"-level:v", "4.1"},
	})
	h.expectsWarning("the channel switched input",
		"the lane cuts and restores the active, and each switch is announced once")
	h.expectsFillerReturnDiscards(anyAmount, "each failover fills before the switch, and the standby arrives into filled positions")
	h.expectsTruncationDiscards(anyAmount, "a switch is a Configuration change, and the leg left behind can leave its last position short")
	h.declareDiscards("ts-ingest", eachReanchor, boundedByEvents, "a failover whose sets differ replays nothing (dev-855), "+
		"so what the standby held after its copy of the active's last unit is counted on its door (dev-920): a loss timeout "+
		"of media and the arbiter's lag, about one position on this grid, a failover and almost nothing a switch-back, so "+
		"one position a switch, each opening a Configuration, bounds a cycle: 97 units on v720 and 180 on a-main over "+
		"two cycles in the run that first counted it")
	h.expectsReanchorDiscards(boundedByEvents, "each switch opens a Configuration, which closes the Interval and "+
		"anchors the next one on the new leg's unit, so audio that decodes below that anchor is discarded as at any "+
		"re-anchor (dev-645): 15 units on a-main in 1 of 4 hysteresis=3s runs at 80989148, 0 in the others (dev-935)")
	// The pair is on one timeline, so no switch breaks the anchor's timeline:
	// the bound is the Configuration change's, a position a switch, and a
	// re-anchor past it would mean the lane had stopped running its case.

	// Two cycles, and not one, because the dev-605 mutant's first missed
	// restatement is cycle 2's failover: each leg restates on the first switch
	// that hands it the channel and forgets its sets after that, so one cycle
	// passes the mutant. Two cycles are also four failovers across the arms, and
	// dev-719 is reached per failover (one that lands on an IDR loses no head).
	const cycles = 2
	segment := templateDuration(t, body, "segmentDuration")
	lossTimeout := templateDuration(t, body, "lossTimeout")
	hysteresis := templateDuration(t, body, "hysteresis")
	// The longest a switch-back waits for the returning leg's IDR (dev-825).
	gop := legGOP(t, h)
	// From the unit a switch is made on to a playlist naming its Configuration:
	// the position that unit lands in, the next one (on a failover the fill's
	// frontier), and the listing, which names a position once it is complete.
	publish := 3 * segment

	sps := map[string][]byte{"main": legSPS(t, h, false), "backup": legSPS(t, h, true)}
	if bytes.Equal(sps["main"], sps["backup"]) {
		t.Fatalf("both legs encode the same SPS (%x), so no switch can show whose sets the channel carries", sps["main"])
	}
	whose := func(got []byte) string {
		for leg, want := range sps {
			if bytes.Equal(got, want) {
				return leg + "'s"
			}
		}
		return fmt.Sprintf("neither leg's (%x)", got)
	}
	t.Logf("SPS level_idc: main %d, backup %d", sps["main"][3], sps["backup"][3])

	waitForLive(t, h, "v720", "a-main")

	settle := func(step, leg string, bound time.Duration, switchBack bool) {
		t.Helper()
		var config lockedConfig
		h.WaitFor(bound, fmt.Sprintf("%s: %s carrying the channel under a Configuration with its SPS", step, leg),
			func() (bool, string, error) {
				live, observation, err := liveLegIs(h, leg)
				if err != nil {
					return false, observation, err
				}
				config, err = lockedConfigInForce(t, h)
				if err != nil {
					return false, observation, err
				}
				return live && bytes.Equal(config.rowSPS, sps[leg]), fmt.Sprintf("%s; Configuration %s in force, its row carrying %s SPS",
					observation, config.id, whose(config.rowSPS)), nil
			})

		// 1. The init the playlist points at, not only the row.
		if got := initSPS(t, h, config.init); !bytes.Equal(got, sps[leg]) {
			t.Errorf("%s: Configuration %s's init %s carries %s SPS while %s carries the channel",
				step, config.id, config.init, whose(got), leg)
		}

		// 2. Every segment either document lists answers 200 (dev-719): HLS's
		// positions other than gaps, and every S the SegmentTimeline MPD lists,
		// since it omits a gap rather than marking it. A gap answers 200 or 404.
		for _, track := range []string{"v720", "a-main"} {
			positions, _, err := mediaPositions(h, track)
			if err != nil {
				t.Fatalf("%s: reading the %s playlist: %v", step, track, err)
			}
			for _, result := range probeToleratingHangs(t.Context(), h.public, positions).Positions {
				if result.Gap && (result.Status == http.StatusOK || result.Status == http.StatusNotFound) {
					continue
				}
				if result.Status != http.StatusOK {
					t.Errorf("%s: %s lists position %d (gap=%t) and it answers %d (0 is no response; dev-719)",
						step, track, result.Number, result.Gap, result.Status)
				}
			}
		}
		for _, listed := range dashListedSegments(t, h) {
			if _, status, err := h.get(h.public, listed); err != nil || status != http.StatusOK {
				t.Errorf("%s: timeline.mpd lists %s and it answers %d (%v; dev-719)", step, listed, status, err)
			}
		}

		// 3. A switch-back's Configuration opens on an IDR.
		if switchBack {
			first, ok := firstPositionOf(t, h, "v720", config.id)
			switch {
			case !ok:
				t.Errorf("%s: the v720 playlist lists no position of Configuration %s", step, config.id)
			case first.Gap:
				t.Errorf("%s: Configuration %s's first position %d is a gap: the switch-back opened it on a "+
					"unit that is not an IDR and lost its head (dev-825)", step, config.id, first.Number)
			case !opensOnSyncSample(t, h, first):
				t.Errorf("%s: Configuration %s's first position %d does not start on a sync sample (dev-825)",
					step, config.id, first.Number)
			default:
				t.Logf("%s: Configuration %s opens on an IDR at position %d", step, config.id, first.Number)
			}
		}
	}

	settle("before any switch", "main", publish, false)
	for cycle := 1; cycle <= cycles; cycle++ {
		h.cutLeg("hi")
		settle(fmt.Sprintf("cycle %d failover", cycle), "backup", lossTimeout+publish, false)
		h.restoreLeg("hi")
		settle(fmt.Sprintf("cycle %d switch-back", cycle), "main", hysteresis+gop+publish, true)
	}
	if away, back := countSwitches(t, h); away != cycles || back != cycles {
		t.Errorf("the log records %d switches to the standby and %d back, want %d of each", away, back, cycles)
	}
	h.Close()
}

// templateField matches one `name: "duration"` field of a scenario document.
func templateField(name string) *regexp.Regexp {
	return regexp.MustCompile(`(\b` + name + `:\s*)"([^"]+)"`)
}

// templateDuration reads one duration field out of a scenario document, so a
// lane's bounds are the grid it runs on rather than a copy of it.
func templateDuration(t *testing.T, body []byte, name string) time.Duration {
	t.Helper()
	matches := templateField(name).FindAllSubmatch(body, -1)
	if len(matches) != 1 {
		t.Fatalf("the scenario document has %d %s fields, want one", len(matches), name)
	}
	value, err := time.ParseDuration(string(matches[0][2]))
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return value
}

// withTemplateDuration is the document with one duration field set.
func withTemplateDuration(t *testing.T, body []byte, name string, value time.Duration) []byte {
	t.Helper()
	templateDuration(t, body, name)
	return templateField(name).ReplaceAll(body, []byte(`${1}"`+value.String()+`"`))
}

// legSPS encodes one frame with a redundancy leg's own video arguments and
// returns its SPS, which is the SPS that leg's encoder sends.
func legSPS(t *testing.T, h *Harness, standby bool) []byte {
	t.Helper()
	args := []string{"-hide_banner", "-loglevel", "error", "-f", "lavfi", "-i", redundantLegPicture}
	args = append(args, h.redundantLegEncoder(standby)...)
	args = append(args, "-frames:v", "1", "-an", "-f", "h264", "pipe:1")
	stream, err := exec.CommandContext(t.Context(), "ffmpeg", args...).Output()
	if err != nil {
		t.Fatalf("encoding a frame with %v: %v", args, err)
	}
	for _, nal := range bytes.Split(stream, []byte{0, 0, 1}) {
		if nal = bytes.TrimRight(nal, "\x00"); len(nal) > 3 && nal[0]&0x1f == 7 {
			return nal
		}
	}
	t.Fatalf("a frame encoded with %v carries no SPS", args)
	return nil
}

// legGOP is the active leg's GOP: its encoder's -g over the picture's rate.
func legGOP(t *testing.T, h *Harness) time.Duration {
	t.Helper()
	args := h.redundantLegEncoder(false)
	index := slices.Index(args, "-g")
	rate := regexp.MustCompile(`rate=(\d+)`).FindStringSubmatch(redundantLegPicture)
	if index < 0 || index+1 == len(args) || rate == nil {
		t.Fatalf("no -g in %v or no rate in %s", args, redundantLegPicture)
	}
	frames, framesErr := strconv.Atoi(args[index+1])
	perSecond, rateErr := strconv.Atoi(rate[1])
	if framesErr != nil || rateErr != nil || perSecond == 0 {
		t.Fatalf("-g %s at rate %s: %v %v", args[index+1], rate[1], framesErr, rateErr)
	}
	return time.Duration(frames) * time.Second / time.Duration(perSecond)
}

// dashListedSegments is every media segment URL the SegmentTimeline MPD lists,
// in every Period and Representation, each S expanded by its repeat count.
func dashListedSegments(t *testing.T, h *Harness) []string {
	t.Helper()
	manifest := h.publicBase + "/channels/ladder/dash/timeline.mpd"
	body, status, err := h.get(h.public, manifest)
	if err != nil || status != http.StatusOK {
		t.Fatalf("fetching %s: status=%d err=%v", manifest, status, err)
	}
	document, err := mpd.MPDFromBytes(body)
	if err != nil {
		t.Fatalf("%s does not parse: %v", manifest, err)
	}
	base, _ := url.Parse(manifest)
	var segments []string
	for _, period := range document.Periods {
		for _, set := range period.AdaptationSets {
			for _, representation := range set.Representations {
				template := representation.GetSegmentTemplate()
				if template == nil || template.SegmentTimeline == nil {
					t.Fatalf("%s: Representation %s has no SegmentTimeline:\n%s", manifest, representation.Id, body)
				}
				var at uint64
				for _, s := range template.SegmentTimeline.S {
					if s.T != nil {
						at = *s.T
					}
					if s.R < 0 {
						t.Fatalf("%s: an open-ended S@r in Representation %s:\n%s", manifest, representation.Id, body)
					}
					for range s.R + 1 {
						relative := strings.ReplaceAll(template.Media, "$Time$", strconv.FormatUint(at, 10))
						reference, err := url.Parse(relative)
						if err != nil {
							t.Fatalf("%s: media %q: %v", manifest, relative, err)
						}
						segments = append(segments, base.ResolveReference(reference).String())
						at += s.D
					}
				}
			}
		}
	}
	if len(segments) == 0 {
		t.Fatalf("%s lists no segment:\n%s", manifest, body)
	}
	return segments
}

// lockedConfig is the Configuration a v720 playlist's live edge is under: its
// id, the SPS its configuration.opened row records, and its init's URI.
type lockedConfig struct {
	id     string
	rowSPS []byte
	init   string
}

var initConfig = regexp.MustCompile(`/channels/ladder/([^/]+)/v720/`)

func lockedConfigInForce(t *testing.T, h *Harness) (lockedConfig, error) {
	positions, playlist, err := mediaPositions(h, "v720")
	if err != nil {
		return lockedConfig{}, err
	}
	if len(positions) == 0 {
		return lockedConfig{}, fmt.Errorf("the v720 playlist lists nothing:\n%s", playlist)
	}
	config := lockedConfig{init: positions[len(positions)-1].Init}
	match := initConfig.FindStringSubmatch(config.init)
	if match == nil {
		return lockedConfig{}, fmt.Errorf("the live edge's init %q names no Configuration", config.init)
	}
	config.id = match[1]
	for _, record := range recordsOfType(timelineRecords(t, h), "configuration.opened") {
		if fmt.Sprint(record.Payload["configID"]) != config.id {
			continue
		}
		var inits []struct {
			Track     string `json:"track"`
			ParamSets struct {
				Records [][]byte `json:"records"`
			} `json:"paramSets"`
		}
		raw, _ := json.Marshal(record.Payload["inits"])
		if err := json.Unmarshal(raw, &inits); err != nil {
			return lockedConfig{}, fmt.Errorf("Configuration %s's inits: %w", config.id, err)
		}
		for _, init := range inits {
			for _, set := range init.ParamSets.Records {
				if init.Track == "v720" && len(set) > 3 && set[0]&0x1f == 7 {
					config.rowSPS = set
				}
			}
		}
	}
	if config.rowSPS == nil {
		return config, fmt.Errorf("no configuration.opened row records a v720 SPS for Configuration %s", config.id)
	}
	return config, nil
}

// initSPS is the SPS an init's avcC carries.
func initSPS(t *testing.T, h *Harness, uri string) []byte {
	t.Helper()
	body, status, err := h.get(h.public, uri)
	if err != nil || status != http.StatusOK {
		t.Fatalf("fetching the init %s: status=%d err=%v", uri, status, err)
	}
	parsed, err := mp4.DecodeFile(bytes.NewReader(body))
	if err != nil || parsed.Init == nil || len(parsed.Init.Moov.Traks) == 0 {
		t.Fatalf("the init %s does not parse: %v", uri, err)
	}
	entry := parsed.Init.Moov.Traks[0].Mdia.Minf.Stbl.Stsd.AvcX
	if entry == nil || entry.AvcC == nil || len(entry.AvcC.SPSnalus) == 0 {
		t.Fatalf("the init %s carries no avcC SPS", uri)
	}
	return entry.AvcC.SPSnalus[0]
}

// firstPositionOf is the first position a playlist lists under a Configuration.
func firstPositionOf(t *testing.T, h *Harness, track, configID string) (Position, bool) {
	t.Helper()
	positions, _, err := mediaPositions(h, track)
	if err != nil {
		t.Fatalf("reading the %s playlist: %v", track, err)
	}
	for _, position := range positions {
		if strings.Contains(position.Init, "/"+configID+"/") {
			return position, true
		}
	}
	return Position{}, false
}

// opensOnSyncSample reports whether a position's segment starts on a sync sample.
func opensOnSyncSample(t *testing.T, h *Harness, position Position) bool {
	t.Helper()
	body, status, err := h.get(h.public, position.URI)
	if err != nil || status != http.StatusOK {
		t.Fatalf("fetching position %d: status=%d err=%v", position.Number, status, err)
	}
	parsed, err := mp4.DecodeFile(bytes.NewReader(body))
	if err != nil || len(parsed.Segments) == 0 || len(parsed.Segments[0].Fragments) == 0 {
		t.Fatalf("position %d does not parse as a segment: %v", position.Number, err)
	}
	samples, err := parsed.Segments[0].Fragments[0].GetFullSamples(nil)
	if err != nil || len(samples) == 0 {
		t.Fatalf("position %d: reading its first sample: %v", position.Number, err)
	}
	return mp4.IsSyncSampleFlags(samples[0].Flags)
}

// TestAOneEncoderPairOnTwoPathsSwitchesWithoutCuttingAPosition is dev-763's lane:
// a redundancy pair fed by one encoder over two network paths, which is a
// redundant path and not a redundant encoder. Both legs carry the same bytes and
// the same timestamps, so a switch continues the anchor in force (no Interval
// opens) and whatever the trunk loses or repeats at the switch reaches the
// packager, which cuts the rest of the position at a hole or a step back
// (GEN-8). The trunk continues such a switch by DTS (internal/ingest's
// continuity), and this lane is what a viewer sees of it.
//
// The standby's path runs one frame of the feed ahead of the active's in one arm
// and one behind it in the other, one frame being the smallest skew a path can
// have that is not lockstep. Each switch is measured from the node's own
// evidence: the units the packager, the sink and a re-anchor discarded between
// the switch and the publication of the position after it, and every
// segment.concealed and segments.missing row in that span, whose shortfall is
// the cut a viewer sees.
//
// What it holds, and what it only logs:
//
//   - **No Interval opens** in either arm: one encoder is one clock. Before
//     dev-763 a switch-back with the standby ahead stepped the trunk's DTS back to
//     the returning leg's IDR, and one of four switches re-anchored.
//   - **A switch-back with the standby ahead cuts nothing.** The trunk already
//     carries the instant of the returning leg's IDR and the next, so the leg
//     continues after them (dev-825's switch-back is made on the IDR, and with the
//     sets the trunk already carries it opens no Configuration). Before dev-763
//     both switch-backs cut v720's position at the IDR: 1.92 s and 1.96 s short,
//     50 units on the packager edge each, and a-main 229 ms short in one.
//   - A switch-back with the standby behind is logged. Its video starts at the
//     returning leg's IDR and replays nothing the leg sent before it (dev-825), so
//     a video unit the standby had not delivered yet when the IDR arrived stays
//     a hole: one frame of v720 at the boundary, counted on ts-ingest (dev-920),
//     when the phase lets the IDR arrive first. Its audio is replayed past the
//     trunk's like a failover's. Before dev-763 it measured v720 40 ms short in
//     one cycle and a-main 464 ms in the other.
//   - A failover is logged. On this transport the cut is a tap that stops, so
//     the switch waits out the loss timeout, and the filler covers it when its
//     tick judges the trunk starved before the standby arrives (the redundancy
//     template's header; not every time, dev-964): the rows are the cut's and the
//     fill's.
//     Before dev-763: v720 1.4 s to 1.64 s and a-main 1.65 s to 1.93 s short at
//     every failover, in both arms.
func TestAOneEncoderPairOnTwoPathsSwitchesWithoutCuttingAPosition(t *testing.T) {
	t.Parallel()
	frame := time.Second / feedVideoFrameRate
	for _, arm := range []struct {
		name string
		lead time.Duration
	}{{"standby-behind", -frame}, {"standby-ahead", frame}} {
		t.Run(arm.name, func(t *testing.T) {
			t.Parallel()
			runOneEncoderPair(t, arm.lead)
		})
	}
}

func runOneEncoderPair(t *testing.T, lead time.Duration) {
	template, err := os.ReadFile(filepath.Join("..", "..", "test", "live", "redundancy.cue.tmpl"))
	if err != nil {
		t.Fatal(err)
	}
	h := newHarnessFromBody(t, "redundancy", template, feedChoice{oneEncoder: true, standbyLead: lead})
	h.expectsWarning("the channel switched input",
		"the lane cuts and restores the active, and each switch is announced once")
	h.expectsFillerReturnDiscards(anyAmount, "a failover that fills before the switch has the standby arrive into filled positions")
	// Per switch the node logged, not per return from filler: a failover need
	// not fill (dev-964). The arbiter and the channel's fill judge the same loss
	// timeout on different clocks, the arbiter on each standby unit and the fill
	// on the sink's tick, so a switch that delivers the standby before the tick
	// has judged the trunk starved opens no span.
	h.declareDiscards("ts-ingest", eachSwitch, boundedByEvents, "with the standby behind, the video unit before the "+
		"returning leg's IDR that the standby had not sent yet is a hole, counted on the active's door (dev-920): one frame "+
		"a switch-back, 1 unit on v720 in the run that first counted it")
	segment := templateDuration(t, template, "segmentDuration")
	lossTimeout := templateDuration(t, template, "lossTimeout")
	hysteresis := templateDuration(t, template, "hysteresis")
	gop := legGOP(t, h)

	waitForLive(t, h, "v720", "a-main")
	h.WaitFor(20*time.Second, "the active leg carrying the channel", func() (bool, string, error) {
		return liveLegIs(h, "main")
	})
	intervalsBefore := len(recordsOfType(timelineRecords(t, h), "interval.opened"))

	const cycles = 2
	for cycle := 1; cycle <= cycles; cycle++ {
		measureSwitch(t, h, fmt.Sprintf("cycle %d failover", cycle), "backup", lossTimeout+3*segment,
			func() { h.cutLeg("hi") })
		back := measureSwitch(t, h, fmt.Sprintf("cycle %d switch-back", cycle), "main", hysteresis+gop+3*segment,
			func() { h.restoreLeg("hi") })
		if lead > 0 && len(back.cut) != 0 {
			t.Errorf("cycle %d: the switch-back with the standby ahead cut %v; the trunk already carried the "+
				"returning leg's IDR instant, so the leg continues after it (dev-763)", cycle, back.cut)
		}
	}
	if away, back := countSwitches(t, h); away != cycles || back != cycles {
		t.Errorf("the log records %d switches to the standby and %d back, want %d of each", away, back, cycles)
	}
	// One encoder is one clock: every switch continues the anchor in force.
	if opened := len(recordsOfType(timelineRecords(t, h), "interval.opened")) - intervalsBefore; opened != 0 {
		t.Errorf("%d Intervals opened across %d switches of one encoder's two paths, want none", opened, 2*cycles)
	}
	h.Close()
}

// switchCost is what one switch cost the channel, read off the node: the
// units each edge discarded, every concealed or missing row written, and cut,
// the rows for the position the switch was seen at or a later one.
type switchCost struct {
	packager, sink, reanchor float64
	rows, cut                []string
}

// measureSwitch runs one switch and reports its cost: from the action to the
// playlist listing the second position after the last one listed when the
// switch was seen, so the position the switch landed in is complete and judged.
func measureSwitch(t *testing.T, h *Harness, step, leg string, bound time.Duration, act func()) switchCost {
	t.Helper()
	// Summed over the edge's per-track series (dev-768).
	dropped := func(edge string) float64 {
		body, err := h.metrics()
		if err != nil {
			t.Fatalf("reading the %s edge: %v", edge, err)
		}
		value, exported := droppedOn(ParseMetrics(body), "ladder", edge)
		if !exported {
			t.Fatalf("the %s edge exported no per-track series for the channel", edge)
		}
		return value
	}
	packager, sink, reanchor := dropped("packager"), dropped("sink"), dropped("timing-reanchor")
	rows := len(timelineRecords(t, h))
	act()
	h.WaitFor(bound, step+": "+leg+" carrying the channel", func() (bool, string, error) {
		return liveLegIs(h, leg)
	})
	switched := lastListed(t, h, "v720")
	h.WaitFor(bound, step+": the position after the switch published", func() (bool, string, error) {
		last := lastListed(t, h, "v720")
		return last >= switched+2, fmt.Sprintf("v720 lists up to %d, want %d", last, switched+2), nil
	})
	cost := switchCost{
		packager: dropped("packager") - packager,
		sink:     dropped("sink") - sink,
		reanchor: dropped("timing-reanchor") - reanchor,
	}
	for _, row := range timelineRecords(t, h)[rows:] {
		track, _ := row.Payload["track"].(string)
		var at int64
		var described string
		switch row.Type {
		case "segment.concealed":
			position, _ := row.Payload["position"].(float64)
			shortfall, _ := row.Payload["shortfall"].(float64)
			at = int64(position)
			described = fmt.Sprintf("%s@%d short %s", track, at, time.Duration(shortfall).Round(time.Millisecond))
		case "segments.missing":
			from, _ := row.Payload["from"].(float64)
			to, _ := row.Payload["to"].(float64)
			at = int64(to) - 1
			described = fmt.Sprintf("%s@[%d,%d) missing", track, int64(from), int64(to))
		default:
			continue
		}
		cost.rows = append(cost.rows, described)
		if at >= switched {
			cost.cut = append(cost.cut, described)
		}
	}
	t.Logf("MEASURE %s: v720 listed up to %d at the switch; dropped packager=%.0f sink=%.0f timing-reanchor=%.0f; "+
		"rows=%v", step, switched, cost.packager, cost.sink, cost.reanchor, cost.rows)
	return cost
}

// lastListed is the highest position a track's media playlist lists.
func lastListed(t *testing.T, h *Harness, track string) int64 {
	t.Helper()
	positions, playlist, err := mediaPositions(h, track)
	if err != nil {
		t.Fatalf("reading the %s playlist: %v\n%s", track, err, playlist)
	}
	if len(positions) == 0 {
		return -1
	}
	return positions[len(positions)-1].Number
}

// startOneEncoderPair is the redundancy pair's feed when the scenario asks for
// one encoder over two paths (feedChoice.oneEncoder): one ffmpeg sends to a
// fan-out socket, which forwards every datagram unchanged to both legs' taps and
// holds the one on the later path back by the skew. The bytes, and so the
// timestamps and the parameter sets, are the same on both legs.
func (h *Harness) startOneEncoderPair() *Process {
	loopback := net.IPv4(127, 0, 0, 1)
	fan, err := net.ListenUDP("udp4", &net.UDPAddr{IP: loopback})
	if err != nil {
		h.t.Fatalf("binding the fan-out socket: %v", err)
	}
	h.t.Cleanup(func() { _ = fan.Close() })
	near := &net.UDPAddr{IP: loopback, Port: h.ports.RelayHi}
	far := &net.UDPAddr{IP: loopback, Port: h.ports.RelayStandby}
	skew := h.choice.standbyLead
	if skew > 0 {
		near, far = far, near
	} else {
		skew = -skew
	}
	type datagram struct {
		due  time.Time
		body []byte
	}
	later := make(chan datagram, 1<<14)
	go func() {
		for d := range later {
			time.Sleep(time.Until(d.due))
			_, _ = fan.WriteToUDP(d.body, far)
		}
	}()
	go func() {
		defer close(later)
		buf := make([]byte, 64<<10)
		for {
			n, _, err := fan.ReadFromUDP(buf)
			if err != nil {
				return
			}
			body := slices.Clone(buf[:n])
			_, _ = fan.WriteToUDP(body, near)
			later <- datagram{due: time.Now().Add(skew), body: body}
		}
	}()
	args := []string{
		"-hide_banner", "-loglevel", "error", "-re",
		"-f", "lavfi", "-i", redundantLegPicture,
		"-f", "lavfi", "-i", "sine=frequency=1000:sample_rate=48000",
		"-map", "0:v", "-map", "1:a",
	}
	args = append(args, h.redundantLegEncoder(false)...)
	args = append(args, "-c:a", "aac", "-b:a", "96k", "-f", "mpegts",
		fmt.Sprintf("udp://127.0.0.1:%d?pkt_size=1316", fan.LocalAddr().(*net.UDPAddr).Port),
		"-progress", "pipe:1", "-nostats")
	return startProcess(h.t, "ffmpeg one encoder, two paths", "ffmpeg", args...)
}
