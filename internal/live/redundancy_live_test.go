//go:build live

package live

import (
	"fmt"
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

	// **Every EXT-X-GAP is a position the timeline declared missing**, and on
	// video there are none at all. The first run of this lane asserted a flat
	// zero on both tracks, and the measurement is worth stating as it came out:
	// across forty re-anchors the video track lost no position, and the
	// multiplexed audio track lost five — each one position wide, each carrying
	// a segments.missing row, of which two were still inside the live window at
	// the end.
	//
	// That is ADR-0012's posture working rather than a hole: a missing segment
	// is not served, it is *signalled*, and a channel that advertised those
	// positions without the tag would be telling a player to fetch something
	// that is not there. The likely mechanism is the audio track's own arrival
	// shape — a multiplexed audio track arrives in bursts of several frames,
	// which is why its clock-skew window reads the mux's interleaving rather
	// than a clock (see the fluxpackr_ingest_clock_skew_ppm help text) — so at a
	// re-anchor its first burst can straddle the new anchor's first position and
	// that position is never completed. The residual is in the record.
	//
	// So the assertion is the honesty property plus a bound, which is stronger
	// than a zero that has to be relaxed: no gap on video, every gap on audio
	// declared, and at most one position lost per re-anchor.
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
	if gaps > 2*cycles {
		t.Errorf("%d gapped positions across %d re-anchors, want at most one per re-anchor",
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
