//go:build live

package live

import (
	"fmt"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"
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
// and it cannot be used here: it accepts only the three zero-tolerance counters
// the teardown sweep holds at zero (quiet_live_test.go's quietCounters), and
// fluxpackr_reanchors_total is not one of them — deliberately, since half a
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
// two thresholds are the same number on purpose (m3-contribution AD-3: one
// answer per channel), so a failover on this transport costs a short filler
// span, and the lane asserts the positions under it are whole rather than
// pretending they are not there. A connection-oriented door switches on the
// close instead and costs none; that is #156's lane, not this one.
func TestTwentyFailoverCyclesSwitchAndReturnWithNoRefusedSegment(t *testing.T) {
	t.Parallel()
	h := newHarness(t, "redundancy")
	h.expectsFillerReturnDiscards("each outage fills before the switch, and the leg that takes over arrives into filled " +
		"positions: 2821 to 3538 units in the run that first counted it")
	h.expectsTruncationDiscards("each switch is a re-anchor whose IDR can land inside the position the other leg left " +
		"open: 634 to 653 units in the run that first counted it")
	h.expectsReanchorDiscards("every switch between the two live encoders is a re-anchor, and each can discard what the " +
		"pacer held ahead of the clock for the old anchor as well as what maps below the new one: " +
		"1700 units over the twenty cycles in the run that first counted it (#645)")
	waitForLive(t, h, "v720", "a-main")
	waitForPublishedHLSPlaylists(t, h)

	const (
		cycles  = 20
		segment = 2 * time.Second
	)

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
	reanchorsBefore := readCounter(t, h, `fluxpackr_reanchors_total{channel="ladder"}`)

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
	// log line rather than off the gauge: fluxpackr_input_active is a gauge and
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
	reanchors := readCounter(t, h, `fluxpackr_reanchors_total{channel="ladder"}`)
	if got, want := reanchors-reanchorsBefore, float64(2*cycles); got != want {
		t.Errorf("fluxpackr_reanchors_total moved by %.0f across %d cycles, want %.0f", got, cycles, want)
	}
	t.Logf("%d cycles: %d switches away, %d back, %d Intervals, %.0f re-anchors — A18's bound of 6 "+
		"per hour is crossed by design", cycles, away, back, opened-intervalsBefore, reanchors-reanchorsBefore)

	// **Zero refused segments**, which is the assertion the twenty cycles exist
	// for: a switch that reused a number would have the store refuse the
	// rewrite, and every segment after it. It is read here as well as swept at
	// teardown, so the failure names this lane rather than the sweep.
	if refused, present, body, err := h.metric(`fluxpackr_segments_refused_total{channel="ladder"}`); err != nil {
		t.Errorf("reading the refusal counter: %v", err)
	} else if present && refused != 0 {
		t.Errorf("fluxpackr_segments_refused_total = %.0f after %d switches; a re-anchor that reused "+
			"a number is refused per segment for the life of the channel:\n%s", refused, 2*cycles, body)
	}

	// **No position is lost on either track, and any that were would be
	// declared.** The bound was one lost audio position per re-anchor until
	// #176, and both halves of that — the one and the audio — are worth keeping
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
			"behind the live edge and the fill reaches back to the backstop's frontier for it (#176)",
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

// TestAnActiveThatNeverArrivesBringsTheChannelUpOnItsStandby is #554's cold
// start as the user refined it (2026-10-02, #599). Before the active has
// delivered, a standby takes the channel once it has delivered for a full loss
// timeout with the active silent, measured from the later of the channel's start
// and the standby's first unit, and not before. So a channel started while its
// active's encoder is down comes up on the standby about one loss timeout after
// the standby's first unit. Under the literal first rule it never came up at
// all. The restored active then returns under this template's "preferred",
// which is the ordinary switch-back.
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

// liveLegIs reads fluxpackr_input_active and reports whether exactly the named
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
	main := values[`fluxpackr_input_active{channel="ladder",input="main"}`]
	backup := values[`fluxpackr_input_active{channel="ladder",input="backup"}`]
	observation := fmt.Sprintf("input_active main=%.0f backup=%.0f", main, backup)
	switch leg {
	case "main":
		return main == 1 && backup == 0, observation, nil
	case "backup":
		return backup == 1 && main == 0, observation, nil
	}
	return false, observation, fmt.Errorf("no such leg %q", leg)
}

func readCounter(t *testing.T, h *Harness, series string) float64 {
	t.Helper()
	value, present, _, err := h.metric(series)
	if err != nil {
		t.Fatalf("reading %s: %v", series, err)
	}
	if !present {
		// A counter nothing has moved yet is absent, which is the tree's rule
		// for a reading nobody took, and zero is the right baseline for it.
		return 0
	}
	return value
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
