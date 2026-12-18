//go:build live

package live

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

// The identical-`tfdt` pair (ING-13, ING-14, PKG-15, m3-contribution AD-5 and
// AD-6) — the second of the epic's two cross-task assertions, and the one #162
// stated in code for this task to close.
//
// **The claim.** A hot/standby pair whose two publishers hand the channel
// fragments carrying the *same* `tfdt` switches with **zero** new
// `interval.opened` rows and **zero** movement in `open_origin_reanchors_total`,
// because the anchor never moved. On `cmaf-ingest-tfdt` a fragment's grid
// position is its own `tfdt` over `d` against a grid whose origin is the epoch,
// so there is no arrival-time claim in the placement at all: the standby's first
// fragment lands exactly where the anchor already maps it, nothing breaks the
// anchor, and nothing opens.
//
// **It is the complement of #162's lane and not a duplicate of it.** That lane
// is two independent encoders on arrival-time — two clocks, so every switch is a
// genuine re-anchor, and it counts forty of them across twenty cycles. The two
// lanes together are the whole statement: a switch costs an Interval when the
// legs disagree about time and costs nothing when they do not, and which of the
// two a deployment gets is a property of the anchor rather than of the
// redundancy.
//
// **Why the assertion needed a third task.** #159 owns the inherited anchor and
// #162 owns the arbiter; the claim is about the two together, and each task
// could only have asserted it by reaching into the other's subject. #162 wrote
// the expectation and its reason into `internal/channel/switch_test.go`'s header
// instead, which is what this lane closes.
//
// # Two publishers, and why not one fanned out to both
//
// hack/cmafposter takes `-url` repeatedly and posts the same bytes to every
// destination from one process, which is what the two-node byte-identity lane
// uses and is the strongest possible guarantee that two destinations receive
// identical `tfdt`s. It cannot be used here, for a reason that is about the
// scenario rather than the tool: **a switch has to be caused**, and the cause
// available on a connection-oriented door is the active's publisher going away.
// One process feeding both legs cannot go away from one of them.
//
// So it is two processes, and the guarantee is recovered rather than assumed.
// `-wallclock` counts decode times from `time.Now()` floored to a multiple of
// eight seconds, so two independent starts could land one bucket apart (#1304).
// The standby is therefore started with `-base` set to the base the active
// poster printed, which makes the two equal by construction. Each poster still
// prints the base it counts from, and this lane reads both lines and **fails if
// they differ**, rather than passing on a premise it did not check: a mismatch
// now means the `-base` flag was not honoured, and two legs on two clocks are
// #162's scenario and would produce #162's answer.
var cmafPosterBase = regexp.MustCompile(`counting decode times from (\d+) seconds since the epoch`)

// The two publishing points the template declares, and the two roles they are
// declared under.
const (
	tfdtPairActivePath  = "/live/lead"
	tfdtPairStandbyPath = "/live/spare"
)

// buildThePoster builds hack/cmafposter into this harness's temporary
// directory and returns the binary's path.
//
// **A built binary and not `go run`, and the reason is a harness defect this
// lane found.** Every other CMAF-Ingest lane starts the poster with `go run`,
// which is right for a feeder that runs to teardown: it uses the build cache
// the suite has already warmed. It was wrong for a feeder this lane has to
// **kill mid-scenario**. `go run` compiles, then execs the program as a *child*
// of itself, so `stopProcess` signalled and then killed the `go run` parent
// while the poster carried on holding the stdout pipe it inherited —
// `cmd.Wait()` never returned, and `stopProcess`'s final `<-p.done` after its
// three-second Kill had nothing to wait for. Measured: fourteen minutes blocked
// at `harness_live_test.go`'s `<-p.done`, until the run was killed by hand.
//
// `stopProcess` now signals the process *group*, so a `go run` feeder would
// stop here too (#183, stopprocess_live_test.go). The poster is still built and
// exec'd directly, because that is the better lane either way: the process this
// one signals is then the process that is posting, and what the scenario
// measures is a publisher going away rather than a tree going away.
func buildThePoster(h *Harness) string {
	h.t.Helper()
	binary := filepath.Join(h.tmp, "cmafposter")
	build := startProcess(h.t, "go build cmafposter", "go", "build", "-o", binary,
		filepath.Join("..", "..", "hack", "cmafposter"))
	h.WaitFor(120*time.Second, "hack/cmafposter to build", func() (bool, string, error) {
		if !build.hasExited() {
			return false, processText(build), nil
		}
		if _, err := os.Stat(binary); err != nil {
			return false, "", fmt.Errorf("building hack/cmafposter: %v\n%s", err, processText(build))
		}
		return true, "built", nil
	})
	h.retired = append(h.retired, build)
	return binary
}

// tfdtPairPoster starts one poster against one publishing point and returns it
// with the base it chose.
//
// `-wallclock` is the whole point and is not optional: without it the poster
// counts decode times from zero, which puts the channel's live edge in 1970 and
// is the failure mode runbook A25 describes at length.
func tfdtPairPoster(h *Harness, binary, name, path, fixedBase string) (*Process, string) {
	h.t.Helper()
	args := []string{
		"-url", fmt.Sprintf("http://127.0.0.1:%d%s", h.ports.CMAFIngest, path),
		"-fixture", filepath.Join("..", "..", "hack", "cmafposter", "testdata"),
		"-wallclock"}
	if fixedBase != "" {
		args = append(args, "-base", fixedBase)
	}
	poster := startProcess(h.t, "cmafposter "+name, binary, args...)
	var base string
	h.WaitFor(60*time.Second, name+" to name the instant it counts from", func() (bool, string, error) {
		log := processText(poster)
		match := cmafPosterBase.FindStringSubmatch(log)
		if match == nil {
			return false, log, nil
		}
		base = match[1]
		return true, base, nil
	})
	return poster, base
}

// TestACMAFIngestPairWithIdenticalTfdtsSwitchesWithoutOpeningAnInterval is the
// assertion.
func TestACMAFIngestPairWithIdenticalTfdtsSwitchesWithoutOpeningAnInterval(t *testing.T) {
	t.Parallel()
	h := newHarness(t, "cmaf-ingest-pair")
	h.expectsFillerReturnDiscards(boundedByEvents, "the active publisher is killed and the channel fills until the pair switches, and the "+
		"media that arrives for the filled positions is dropped: 143 units in the run that first counted it. Not required: the "+
		"switch is made inside a tick, and a run whose fill has not closed on the timeline by the sweep has no return to "+
		"require it at (1 of 3 on the Mac at c38c82ac, D9 on #955)")
	h.expectsDiscards("sink", "unbounded until a timeline of this lane shows its fill closing before the "+
		"sweep: the lane ends six seconds after the switch, and no archived run kept its node log (#769)")

	// The arbiter announces the switch, and the announcement is this lane's
	// subject rather than a surprise — declared here so the teardown sweep does
	// not read it as one.
	h.expectsWarning("the channel switched input",
		"the lane kills the active publisher on purpose; the switch is what it measures")
	// The door's own report of the killed publisher, and it is not incidental —
	// it is the *mechanism*. A CMAF-Ingest POST that ends inside a box is a
	// closed connection the receiver can see, so `SourceLost` is immediate and
	// the arbiter decides on a fact rather than on a starvation timeout. Without
	// this line the switch would have cost a whole `lossTimeout`.
	h.expectsWarning("the input went away; rebinding",
		"the active publisher is killed on purpose, and the door's report of the truncated POST is "+
			"what makes the switch immediate rather than a timeout")

	// The node is the side that binds on this door, so both publishers join
	// after it. The standby is given the active poster's base, so the bases are
	// equal by construction rather than by landing in one eight-second bucket
	// (#1304) — and still checked below.
	poster := buildThePoster(h)
	active, activeBase := tfdtPairPoster(h, poster, "active", tfdtPairActivePath, "")
	standby, standbyBase := tfdtPairPoster(h, poster, "standby", tfdtPairStandbyPath, activeBase)
	if activeBase != standbyBase {
		t.Fatalf("the two publishers count from different instants (%s and %s), so their tfdts are "+
			"not identical and this lane's premise does not hold. The standby was started with "+
			"-base set to the active poster's base, so hack/cmafposter did not honour the flag. A pair whose legs disagree about time is redundancy_live_test.go's scenario.",
			activeBase, standbyBase)
	}
	t.Logf("both publishers count decode times from %s seconds since the epoch", activeBase)

	waitForLive(t, h, "stream0", "stream1")
	if live, observation, err := liveLegIs(h, "main"); err != nil || !live {
		t.Fatalf("the active leg is not the one carrying the channel before the switch: %s (%v)",
			observation, err)
	}

	// The two readings the claim is about, taken with the channel healthy on
	// the active leg. `interval.opened` off the timeline and the re-anchor count
	// off the metric, because they are two independent records of one fact and
	// a lane that read only one could be fooled by a defect in that one.
	intervalsBefore := len(recordsOfType(timelineRecords(t, h), "interval.opened"))
	reanchorsBefore := readReanchors(t, h, "ladder")
	if intervalsBefore == 0 {
		t.Fatalf("no interval.opened row before the switch, so the zero below would be a zero " +
			"against nothing: the channel has not anchored")
	}

	// The cause. A closed connection is a fact this transport reports rather
	// than an inference, so the arbiter decides inside a tick and the 2 s
	// lossTimeout is the backstop it does not reach.
	stopProcess(active)
	h.retired = append(h.retired, active)
	killed := time.Now()

	h.WaitFor(30*time.Second, "the standby carrying the channel", func() (bool, string, error) {
		return liveLegIs(h, "backup")
	})
	t.Logf("the standby took the channel %s after the active publisher was killed",
		time.Since(killed).Round(time.Millisecond))

	// The switch happened once and to the right leg. Counted off the arbiter's
	// own log line, because neither the metric nor the timeline counts switches.
	if away, back := countSwitches(t, h); away != 1 || back != 0 {
		t.Errorf("the log records %d switches away and %d back, want exactly 1 and 0", away, back)
	}

	// **The assertion.** Given time for the standby's fragments to be placed,
	// segmented and published — a switch that was going to break the anchor
	// would have broken it by the first fragment, so what this wait buys is the
	// chance for the failure to appear rather than for the success to.
	h.WaitFor(25*time.Second, "the standby producing on the grid the anchor already held",
		func() (bool, string, error) {
			produced, _, _, err := h.metric(`open_origin_segments_produced_total{channel="ladder",track="stream0"}`)
			if err != nil {
				return false, "", err
			}
			// Two segments past the switch on a 2 s grid, so the wait is over
			// media rather than over a clock.
			return produced > 0 && time.Since(killed) > 6*time.Second,
				fmt.Sprintf("produced=%.0f, %s since the switch", produced, time.Since(killed).Round(time.Second)), nil
		})

	records := timelineRecords(t, h)
	opened := len(recordsOfType(records, "interval.opened"))
	reanchors := readReanchors(t, h, "ladder")

	if got := opened - intervalsBefore; got != 0 {
		t.Errorf("%d interval.opened rows after the switch, want 0.\n"+
			"On cmaf-ingest-tfdt the standby's fragments carry the same tfdt as the active's, so the "+
			"anchor in force still places them and nothing breaks it. A non-zero count here means "+
			"either the anchor is not the inherited one — check "+
			"open_origin_channel_anchor_nondeterministic, runbook A25 — or the two publishers' tfdts "+
			"were not identical after all.", got)
	}
	if got := reanchors - reanchorsBefore; got != 0 {
		t.Errorf("open_origin_reanchors_total moved by %.0f across the switch, want 0", got)
	}

	// The anchor the channel is actually running on, read rather than assumed:
	// a 1 here is a channel that asked for the inherited anchor and got
	// arrival-time, which would make the two zeros above an accident.
	if nondeterministic, present, body, err := h.metric(
		`open_origin_channel_anchor_nondeterministic{channel="ladder",source="cmaf-ingest-tfdt"}`,
	); err != nil {
		t.Errorf("reading the anchor series: %v", err)
	} else if !present || nondeterministic != 0 {
		t.Errorf("open_origin_channel_anchor_nondeterministic{source=\"cmaf-ingest-tfdt\"} present=%t value=%v, "+
			"want present and 0 — the two zeros above mean nothing on an arrival-time channel:\n%s",
			present, nondeterministic, body)
	}

	// An inherited timeline's arrivals are object arrivals, so its A/V drift
	// would read the phase between the two tracks' POSTs: the node exports no
	// such series there (#1672), and A17 cannot fire on this channel.
	if drift, present, _, err := h.metric(`open_origin_av_drift_seconds{channel="ladder"}`); err != nil {
		t.Errorf("reading the A/V drift series: %v", err)
	} else if present {
		t.Errorf("open_origin_av_drift_seconds{channel=\"ladder\"} = %v on a cmaf-ingest-tfdt channel, want "+
			"absent: its arrivals are POSTs, not lip-sync (runbook A17)", drift)
	}

	// And the switch cost no numbering: a re-anchor that reused a position is
	// refused per segment for the life of the channel, so this is the reading
	// that says the zero above is a switch that worked rather than a switch
	// that did not happen.
	if refused, present, body, err := h.metric(`open_origin_segments_refused_total{channel="ladder"}`); err != nil {
		t.Errorf("reading the refusal counter: %v", err)
	} else if present && refused != 0 {
		t.Errorf("open_origin_segments_refused_total = %.0f after the switch:\n%s", refused, body)
	}

	t.Logf("one switch on an inherited anchor: %d interval.opened rows (%d before, %d after) and "+
		"%.0f re-anchors — the anchor never moved",
		opened-intervalsBefore, intervalsBefore, opened, reanchors-reanchorsBefore)

	// The standby is stopped by the harness's own teardown; naming it here keeps
	// the linter and the reader from wondering.
	_ = standby

	if strings.Contains(processText(h.node), "the deadline backstop did not catch up") {
		t.Errorf("the node logged the 1970 symptom, which means a tfdt counted from zero reached it:\n%s",
			processText(h.node))
	}
}
