package live

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/config"
	"github.com/Eyevinn/open-origin/internal/hub"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// The scale lanes' configuration is generated here, in Go, and this file is its
// untagged half: the generator, and the three things about it that have to be
// true before `make scale-soak` or `make scale-load` starts a process.
//
// Generated rather than a new test/live/*.cue.tmpl, and the reason is a red
// `make check` rather than a preference. TestEveryLiveTemplateRendersToAValid
// Configuration (config_test.go) globs that directory, has no build tag, and
// fails on any @TOKEN@ missing from a hard-coded replacement map before handing
// what is left to assertScenarioTemplate, which reads cfg.Channels["ladder"].
// reservePorts (harness_live_test.go) reserves exactly two TCP and six UDP ports
// into a fixed eight-field struct with named INPUT_HI/MID/LO placeholders.
// Neither scales to twenty channels, and a template in that directory would turn
// a lane nobody runs by default into a failing default gate.
//
// What the live lanes then do with this document costs hours of wall clock. What
// it *claims* -- that fifty of these channels exactly fill the node's shipped
// budget and the fifty-first does not fit it, for the reason the budget exists
// rather than the reason the count exists -- costs milliseconds and is checked
// below, so a scale run that fails says something about the node instead of
// something about this file.

const (
	// scaleSoakChannels is `make scale-soak`'s channel count. The PRD's figure;
	// it is well inside both admission gates, because the soak is asking about
	// growth over time and not about the edge of the node's sizing.
	scaleSoakChannels = 20

	// scaleLoadChannels is `make scale-load`'s, and it is the shipped
	// maxChannels default (internal/config/schema/defaults.cue) rather than a
	// number chosen here.
	scaleLoadChannels = 50

	// scaleVideoBandwidth and scaleAudioBandwidth put each generated channel in
	// the shape node.maxUnits' own default is expressed in: one medium video
	// rendition, one audio track, one UDP input. hub.ReferenceChannelUnits is
	// that shape's price, and TestFiftyScaleChannelsExactlyFillTheShippedBudget
	// below is what keeps this a fact rather than an intention.
	scaleVideoBandwidth = 3_000_000
	scaleAudioBandwidth = 128_000

	// scaleSegmentDuration and scaleWindow are the ladder lane's own grid and a
	// window short enough that fifty channels' worth of it is a working set and
	// not a memory measurement of its own.
	scaleSegmentDuration = "2s"
	scaleChunkDuration   = "500ms"
	scaleWindow          = "20s"
)

// The lane's timings. They are here rather than beside the scenarios because
// two pieces of arithmetic over them are checked without running anything: the
// floor a too-short window is refused by, and the deadline each recipe hands
// `go test`.
const (
	// scaleOutage and scaleHealthy are one churn cycle, and they are the filler
	// lane's own: the outage outlasts the loss timeout (two segments on this
	// 2 s grid) and the healthy phase outlasts the hysteresis, with a segment of
	// room either side, so every cycle is a whole live -> filler -> live transit.
	scaleOutage, scaleHealthy = 20 * time.Second, 40 * time.Second

	// scaleChurnCycle is one whole transit, and scaleAdoptionBudget is what the
	// first cycle costs on top of it: up to two minutes for the node to report a
	// format change and ninety seconds back to LIVE.
	scaleChurnCycle     = scaleOutage + scaleHealthy
	scaleAdoptionBudget = 3*time.Minute + 30*time.Second

	// scaleAdmissionBound is how long fifty channels have to all reach LIVE with
	// their declared tracks producing. It is stated rather than derived because
	// it is the claim: a node handed fifty channels at once is on air inside
	// three minutes on the machine the evidence names.
	scaleAdmissionBound = 3 * time.Minute

	// scaleCostWindow is the settled interval a per-channel cost is a difference
	// over. Long enough that the CPU figure is not a scheduling artefact and the
	// RSS one is past the ring's fill, short enough that `make scale-load`
	// measures twenty channels and then fifty inside ten minutes.
	scaleCostWindow = 2 * time.Minute

	// scaleSettleCap is how long a cold node is given to stop growing before a
	// cost is taken from it. A cap and not a duration: the wait ends when the
	// climb does.
	//
	// Twelve minutes rather than eight since #150, and the arithmetic is the
	// fifty-channel span's own. Eight minutes is thirty-two scaleSettleStep
	// readings, of which that span's fill took twenty-two before it went flat,
	// leaving ten -- so scaleSettlePlateauSteps was unreachable in the lane
	// that reported the defect, and the fix would have changed nothing there.
	// Twelve is forty-eight, and the same fill leaves twenty-six. It buys wall
	// clock only from a node that neither descends nor holds still for six
	// minutes, which is the one case where the longer look is the point.
	scaleSettleCap = 12 * time.Minute

	// How waitForSettledRSS decides the climb is over. The reading has to stay
	// within scaleSettleTolerance of one anchor for scaleSettleFlatSteps
	// consecutive steps of scaleSettleStep, and then either come back down from
	// the highest reading the wait saw, or -- scaleSettlePlateauSteps below --
	// hold on for long enough that no fill this lane has recorded paused that
	// long.
	//
	// Eight steps is two minutes inside two per cent, and the number is measured
	// rather than chosen. One step was the first version and settled a fill at
	// 103 MB. Three steps was the second, and a twenty-channel soak on
	// 2026-09-13 settled it at 163.8 MB and then grew to 204.5 in the next
	// minute -- because a Go heap does not fill smoothly: it plateaus while the
	// allocator has headroom and steps up when GC raises the goal, so a
	// forty-five second plateau is an ordinary event mid-fill and says nothing.
	//
	// The descent is what makes the rule discriminating rather than merely
	// longer. A plateau mid-fill sits *at* the maximum seen -- there is nothing
	// above it yet -- while a process past its fill is usually one GC cycle from
	// giving pages back (twenty channels: peak 294 MB, quarter means 276 then
	// 261). So a reading that is still the highest one seen is not a settled
	// reading on the strength of being flat.
	//
	// "Usually", because #150 is the two runs where it was not, and the clause
	// that ends their wait is scaleSettlePlateauSteps.
	scaleSettleStep      = 15 * time.Second
	scaleSettleTolerance = 0.02
	scaleSettleFlatSteps = 8

	// scaleSettlePlateauSteps is the second way this wait can end, and it is
	// here because the descent above is not something every settled process
	// does. A node that stops growing *at* its high-water mark and hands no
	// pages back reads below its peak never, so "flat and descended" is a rule
	// it satisfies one half of forever. `make scale-load` reported one of those
	// still climbing at ten flat steps (730.6 MB against a 730.6 MB peak) and
	// `make scale-soak`'s pre-flight another at twenty (311.8 against 311.8) in
	// one session on 2026-09-13 -- and the soak's then moved 4 MB over the next
	// ten minutes and finished its three-hour window 0.15% above the plateau.
	// Neither was climbing (#150).
	//
	// Duration is what separates the two shapes, because nothing else does: a
	// mid-fill plateau and a finished one read identically for as long as the
	// mid-fill one lasts. Twenty-four steps is six minutes, against a longest
	// recorded mid-fill plateau of three (2026-09-13, 163.8 MB on its way to
	// 278.6) and the nine the fixture below pins -- eight times the measured
	// one, nearly three times the fixture's -- while the two readings this path
	// exists to end a wait on had held for ten and twenty steps when the cap
	// cut them off.
	scaleSettlePlateauSteps = 24

	// scaleTail is what the soak keeps back from its window for the closing
	// assertions: every channel still LIVE, the last cycle's filler span closed,
	// and a second per-channel cost taken with the node warm.
	scaleTail = 3 * time.Minute
)

// scaleSoakFloor is the shortest window `make scale-soak` will run, and the
// reason it refuses anything below it by name: a window that cannot hold two
// whole live -> filler -> live transits and one format adoption measures
// nothing about churn, and a soak that reported "passed" over one cycle is the
// failure mode this epic has caught repeatedly in other forms.
//
// The phases outside the loop are not in here. They used to be -- an eight
// minute "settle" term that also stood for the admission wait and the ring fill
// -- and that was double counting, because `started` is reset after all of them
// and scaleSoakOverhead is what budgets them.
const scaleSoakFloor = 2*scaleChurnCycle + scaleAdoptionBudget + scaleTail

// TestTheShortestAcceptedSoakWindowStillFitsTwoWholeCyclesAndAnAdoption walks
// the loop's own condition over the floor, first cycle's adoption included. The
// floor is a constant and the condition is three terms; the two agreeing is not
// something to be read off, and a window that quietly fitted one cycle would
// pass the lane while measuring a healthy node.
func TestTheShortestAcceptedSoakWindowStillFitsTwoWholeCyclesAndAnAdoption(t *testing.T) {
	elapsed, cycles := time.Duration(0), 0
	for elapsed+scaleChurnCycle+scaleTail <= scaleSoakFloor {
		elapsed += scaleChurnCycle
		if cycles == 0 {
			elapsed += scaleAdoptionBudget
		}
		cycles++
	}
	if cycles < 2 {
		t.Fatalf("the floor %s fits %d cycles of %s with a %s tail and a %s adoption; the lane refuses anything under two",
			scaleSoakFloor, cycles, scaleChurnCycle, scaleTail, scaleAdoptionBudget)
	}
}

// rssSettleTracker is waitForSettledRSS's decision with the clock and the
// process taken out of it, so the thing that was wrong about it can be tested.
//
// What was wrong: it returned settled on the *first* step that grew by no more
// than the tolerance, compared against the step before. `ps` RSS is not
// monotonic across GC cycles, so one flat 15 s window inside a fill ends the
// wait -- and a mid-fill reading is the exact number the wait exists to stop
// being taken (46 MB against a settled 274). Step-against-previous also cannot
// see a climb of just under the tolerance every step, which is flat forever.
//
// So: consecutive steps, against an anchor that only moves when a step breaks
// the tolerance.
type rssSettleTracker struct {
	anchor  float64
	first   float64
	peak    float64
	flat    int
	moves   int
	started bool
}

// observe feeds one reading and reports whether the climb is over.
func (s *rssSettleTracker) observe(rss float64) bool {
	s.peak = max(s.peak, rss)
	if !s.started {
		s.anchor, s.first, s.started = rss, rss, true
		return false
	}
	if rss > s.anchor*(1+scaleSettleTolerance) {
		s.anchor, s.flat = rss, 0
		s.moves++
		return false
	}
	s.flat++
	// Flat for long enough and below the highest reading this wait has seen --
	// a plateau in the middle of a fill is flat and *is* the highest reading,
	// which is how the two are told apart -- or flat for so long that no fill
	// this lane has recorded has ever paused that long, which is the only thing
	// that can end the wait on a process that plateaus at its own peak and
	// hands nothing back (#150).
	return s.flat >= scaleSettleFlatSteps && rss < s.peak*(1-scaleSettleTolerance) ||
		s.flat >= scaleSettlePlateauSteps
}

// record is what the lane writes into its report.
func (s *rssSettleTracker) record(settled bool, rss float64, waited time.Duration) settledRSS {
	return settledRSS{Settled: settled, RSSMB: rss, PeakMB: s.peak, FirstMB: s.first,
		AnchorMoves: s.moves, FlatSteps: s.flat,
		FlatStepsRequired: scaleSettleFlatSteps, PlateauStepsRequired: scaleSettlePlateauSteps,
		StepSeconds: scaleSettleStep.Seconds(), WaitedSeconds: waited.Round(time.Second).Seconds()}
}

// TestAFillWithAPlateauInItIsNotASettledProcess is both readings this wait has
// been wrong about, replayed.
//
// The first is a ring climbing about 19 MB a step -- twenty channels, 46 MB to
// 274 in two minutes -- with one step that happens to come in flat, which is what
// a GC cycle does to `ps` RSS. The first version of this wait settled there, at
// 103 MB.
//
// The second is the plateau a twenty-channel soak produced on 2026-09-13: a Go
// heap stops growing while the allocator has headroom and steps up when GC
// raises the goal, so it sat at 163.8 MB for three steps and then went on to
// 204.5. The second version settled there. Neither is a settled process, and
// both are flat.
func TestAFillWithAPlateauInItIsNotASettledProcess(t *testing.T) {
	fill := []float64{46, 65, 84, 103, 103, 122, 141, 160}
	plateau := []float64{163.8, 163.8, 163.8, 163.8, 163.8, 163.8, 163.8, 163.8, 163.8, 163.8}
	climbOn := []float64{180, 204.5, 224, 245, 266, 288, 294}
	var tracker rssSettleTracker
	for _, phase := range [][]float64{fill, plateau, climbOn} {
		for i, rss := range phase {
			if tracker.observe(rss) {
				t.Fatalf("the fill was called settled at %.1f MB, reading %d of a phase that goes on to %.1f",
					rss, i+1, climbOn[len(climbOn)-1])
			}
		}
	}
	// And then it really does stop: past the peak, a GC cycle gives pages back
	// and the readings oscillate below it. That is a settled process, and the
	// wait ends as many steps into it as it is meant to -- on the descent, three
	// times sooner than the plateau path above would have.
	settledAt := 0
	for step := 1; step <= scaleSettleFlatSteps+2; step++ {
		if tracker.observe(280) {
			settledAt = step
			break
		}
	}
	if settledAt != scaleSettleFlatSteps {
		t.Fatalf("a settled process was called settled after %d flat steps, want %d", settledAt, scaleSettleFlatSteps)
	}
	got := tracker.record(true, 280, 90*time.Second)
	if !got.Settled || got.FlatSteps != scaleSettleFlatSteps || got.WaitedSeconds != 90 || got.PeakMB != 294 {
		t.Errorf("the record reads %+v", got)
	}
}

// TestAnUnsettledCreepAndAnUnsettledPlateauAreTheSameRecordUntilTheMovementIsIn
// is #183, replayed: the two shapes a wait can end on without settling, and the
// fields that tell them apart.
//
// The first is the one-channel CMAF-Ingest arm as measured on 2026-09-17 —
// 39.0 MB at the first reading, 44.9 four minutes later, the tolerance anchor
// moving four times on the way — and the second is a process that has stopped
// and is sitting at its high-water mark. Every field the record carried before
// #183 reads identically for the two: the same current reading, the same peak,
// the same count of consecutive flat steps, the same false verdict. That is how
// an arm's report came to be read as a flat process wrongly refused, when what
// it described was one that had grown six megabytes while the wait watched.
//
// The fixture asserts the ambiguity first and the answer second, because a
// fixture whose two series happened to differ somewhere else would prove
// nothing about the fields that were added.
func TestAnUnsettledCreepAndAnUnsettledPlateauAreTheSameRecordUntilTheMovementIsIn(t *testing.T) {
	// The measured arm, through the last anchor move, and then flat.
	creep := []float64{39.031, 39.969, 41.438, 44.000, 44.078, 44.547, 44.594, 44.656, 44.656,
		44.703, 44.703, 44.703, 44.703, 44.734, 44.812, 44.859, 44.859, 44.906}
	flats := make([]float64, 21)
	for i := range flats {
		flats[i] = 45.1
	}

	var climbing rssSettleTracker
	for _, rss := range append(append([]float64{}, creep...), flats...) {
		if climbing.observe(rss) {
			t.Fatalf("the creep settled at %.3f MB; it crosses the tolerance too often to reach %d flat steps",
				rss, scaleSettlePlateauSteps)
		}
	}
	var holding rssSettleTracker
	for _, rss := range append([]float64{44.9}, flats...) {
		if holding.observe(rss) {
			t.Fatalf("the plateau settled at %.3f MB after fewer than %d flat steps", rss, scaleSettlePlateauSteps)
		}
	}

	crept := climbing.record(false, 45.1, scaleSettleCap)
	held := holding.record(false, 45.1, scaleSettleCap)

	if crept.Settled != held.Settled || crept.RSSMB != held.RSSMB || crept.PeakMB != held.PeakMB ||
		crept.FlatSteps != held.FlatSteps {
		t.Fatalf("the two series no longer read alike on the fields that used to be all there was "+
			"(%+v against %+v); the fixture has drifted and proves nothing about what was added", crept, held)
	}
	if held.AnchorMoves != 0 {
		t.Errorf("a process that never left the tolerance moved the anchor %d times", held.AnchorMoves)
	}
	if crept.AnchorMoves < 4 {
		t.Errorf("the measured creep crossed the tolerance four times and the record says %d", crept.AnchorMoves)
	}
	if grew := crept.RSSMB - crept.FirstMB; grew < 6 {
		t.Errorf("the measured creep grew %.1f MB over the wait and the record says %.1f", 45.1-39.031, grew)
	}
	if grew := held.RSSMB - held.FirstMB; grew > 0.5 {
		t.Errorf("a process that had stopped is recorded as having grown %.1f MB over the wait", grew)
	}
}

// TestAPlateauAtThePeakThatStepsUpAgainIsNotSettled is the plateau path's
// refusing half: a run one step short of scaleSettlePlateauSteps that then goes
// on climbing, which is the shape the descent half was written for and which a
// long-enough-flat-run escape hatch could undo if its run were short.
//
// The reading it is built from is the one #146 settled wrongly: a Go heap
// plateaus while the allocator has headroom and steps up when GC raises the
// goal, so flat and at the maximum seen says only that nothing above it has
// happened *yet*.
func TestAPlateauAtThePeakThatStepsUpAgainIsNotSettled(t *testing.T) {
	var tracker rssSettleTracker
	for _, rss := range []float64{150, 311.8} {
		if tracker.observe(rss) {
			t.Fatalf("a two-reading fill was called settled at %.1f MB", rss)
		}
	}
	for step := 1; step < scaleSettlePlateauSteps; step++ {
		if tracker.observe(311.8) {
			t.Fatalf("a plateau at the peak was called settled after %d steps, one of a run that has to reach %d",
				step, scaleSettlePlateauSteps)
		}
	}
	// And then it does what a mid-fill plateau does, which is the whole reason
	// the run has to be longer than any fill has been seen to pause for.
	if tracker.observe(340) {
		t.Fatal("the step up out of the plateau was called settled")
	}
	record := tracker.record(false, 340, scaleSettleCap)
	if record.Settled || record.FlatSteps != 0 || record.PeakMB != 340 {
		t.Errorf("the record reads %+v", record)
	}
}

// TestAPlateauAtThePeakThatHoldsIsSettledOnTheStepItOutlastsAFill is the other
// half, and it is the reading #150 was filed for: `make scale-soak`'s pre-flight
// sat at 311.8 MB against a 311.8 MB peak for twenty steps, was reported "still
// climbing" at the cap, and then drifted 0.15% over the following three hours.
//
// The wait has to end on it, at the step the run becomes long enough and not
// later, because every step past that is cap the next lane's fill does not get.
func TestAPlateauAtThePeakThatHoldsIsSettledOnTheStepItOutlastsAFill(t *testing.T) {
	var tracker rssSettleTracker
	for _, rss := range []float64{150, 311.8} {
		if tracker.observe(rss) {
			t.Fatalf("a two-reading fill was called settled at %.1f MB", rss)
		}
	}
	settledAt := 0
	for step := 1; step <= scaleSettlePlateauSteps+2; step++ {
		if tracker.observe(311.8) {
			settledAt = step
			break
		}
	}
	if settledAt != scaleSettlePlateauSteps {
		t.Fatalf("a process flat at its own peak was called settled after %d steps, want %d",
			settledAt, scaleSettlePlateauSteps)
	}
	// The record a plateau settles on reads like a floor -- the reading is the
	// peak -- so the step count is the only thing in it that says which it is,
	// and #147 read that field to decide whether it had a measurement.
	got := tracker.record(true, 311.8, scaleSettleCap)
	if !got.Settled || got.FlatSteps != scaleSettlePlateauSteps || got.RSSMB != got.PeakMB {
		t.Errorf("the record reads %+v", got)
	}
}

func TestAClimbJustUnderTheToleranceNeverSettles(t *testing.T) {
	// The shape a step-against-previous test cannot see at all: under the
	// tolerance every step, and two and a half times bigger by the end.
	var tracker rssSettleTracker
	rss := 100.0
	for range 50 {
		if tracker.observe(rss) {
			t.Fatalf("a climb of %.1f%% a step was called settled at %.1f MB", scaleSettleTolerance*100, rss)
		}
		rss *= 1 + scaleSettleTolerance*0.95
	}
	if rss < 200 {
		t.Fatalf("the series only reached %.1f MB, which is not a climb worth refusing", rss)
	}
}

// settledRSS is what waitForSettledRSS observed, and it goes into the report
// whole rather than as a bool.
//
// A bool cannot tell task #147 the difference between the two things it has to
// tell apart: a node that genuinely stopped growing, and one that ran out of cap
// still climbing -- whose per-channel figure is a floor. The step count and the
// elapsed time are what separate them, and they also say how hard the wait
// worked, which is the first thing to look at when a figure looks wrong.
type settledRSS struct {
	// Settled is whether the climb stopped inside the cap.
	Settled bool `json:"settled"`

	// RSSMB is the reading the verdict was reached on, and PeakMB the highest
	// the wait saw. The two being equal is how a run that timed out mid-climb
	// reads -- and, since #150, also how a process that settled at its own
	// high-water mark reads, which is why Settled is the field that tells them
	// apart and the equality on its own is not.
	RSSMB  float64 `json:"rssMB"`
	PeakMB float64 `json:"peakMB"`

	// FirstMB is the reading this wait started from and AnchorMoves how many
	// times the tolerance anchor had to move, and they are here because the two
	// fields above cannot say what an unsettled run did (#183).
	//
	// A process that creeps upward reads RSSMB == PeakMB at every step, exactly
	// as a process sitting still at its high-water mark does, so an unsettled
	// record showing "45.1 MB against a 45.1 MB peak" was read as a flat
	// process wrongly reported -- when what it described was one that had
	// climbed 6 MB since the wait began, crossing the tolerance often enough
	// that six consecutive minutes inside it never happened. FirstMB says how
	// far the process moved over the whole wait; AnchorMoves says how many
	// times that movement was large enough to restart the count.
	FirstMB     float64 `json:"firstMB"`
	AnchorMoves int     `json:"anchorMoves"`

	// FlatSteps is how many consecutive steps came in inside the tolerance, and
	// the two Required fields are the two runs that end the wait: FlatSteps
	// reaching FlatStepsRequired settles a reading that has also descended from
	// the peak, and reaching PlateauStepsRequired settles one that has not.
	// Both are carried because an unsettled run showing more flat steps than
	// the first of them is not a contradiction, and read as one before #150.
	FlatSteps            int     `json:"consecutiveFlatSteps"`
	FlatStepsRequired    int     `json:"consecutiveFlatStepsRequired"`
	PlateauStepsRequired int     `json:"consecutiveFlatStepsAtPeakRequired"`
	StepSeconds          float64 `json:"stepSeconds"`
	WaitedSeconds        float64 `json:"waitedSeconds"`
}

// --- what each recipe has to budget --------------------------------------

// The phases a scale lane spends outside the window it is asked for. `go test`
// kills a run at its -timeout, so a recipe that budgets the window plus a round
// number is a recipe that can kill the lane a minute before it writes its
// report -- and scale-soak's did: its phases outside the window sum to nineteen
// minutes against a six-minute allowance.
//
// They are named here, summed below, and held against the Makefile's own
// numbers by TestEachScaleRecipeBudgetsEveryPhaseItRuns, so the next constant
// that grows is caught by `make check` rather than by a killed three-hour run.
const (
	// scaleStartupBudget is startScaleRun's worst case: three attempts, each a
	// 20 s wait for the encoder and a 30 s wait for the node.
	scaleStartupBudget = 3 * (20*time.Second + 30*time.Second)

	// scaleSoakCostWindow is the soak's own cost interval, taken once before the
	// churn and once after. Shorter than scaleCostWindow because the soak's
	// subject is the hours between them.
	scaleSoakCostWindow = time.Minute

	// scaleClosingWait is the soak's closing "every channel still LIVE".
	scaleClosingWait = 2 * time.Minute

	// scaleLoopOverrun is what one churn cycle can cost above the cycle length
	// the loop reserves for it: two 60 s state waits, and on the first cycle the
	// adoption's 2 min for a format change and 90 s back to LIVE.
	scaleLoopOverrun = 5 * time.Minute

	// scaleReapplyWait is scale-load's wait for the reapply that carries the
	// fifty-first channel.
	scaleReapplyWait = 2 * time.Minute

	// scaleReportBudget is teardown, the sweep, and writing the reports, for
	// each lane.
	scaleReportBudget = 3 * time.Minute
)

// scaleSoakOverhead is every second `make scale-soak` spends outside
// SCALE_SOAK_SECONDS: the harness coming up, twenty channels reaching LIVE, the
// ring filling, a cost measurement either side of the churn, the churn loop
// overrunning its own reservation, and the closing wait.
const scaleSoakOverhead = scaleStartupBudget + scaleAdmissionBound + scaleSettleCap +
	2*scaleSoakCostWindow + scaleLoopOverrun + scaleClosingWait + scaleReportBudget

// scaleLoadBudget is the whole of `make scale-load`, which has no window knob:
// twenty channels measured, then fifty measured, then the fifty-first offered.
const scaleLoadBudget = 2*scaleStartupBudget + 3*scaleAdmissionBound + 2*scaleSettleCap +
	2*scaleCostWindow + scaleReapplyWait + 2*scaleReportBudget

// makefileNumber lifts one `NAME ?= n` or `NAME = n` assignment out of the
// Makefile.
var makefileNumber = func(t *testing.T, name string) time.Duration {
	t.Helper()
	body, err := os.ReadFile(filepath.Join("..", "..", "Makefile"))
	if err != nil {
		t.Fatal(err)
	}
	match := regexp.MustCompile(`(?m)^` + regexp.QuoteMeta(name) + `\s*\??=\s*([0-9]+)\s*$`).FindSubmatch(body)
	if match == nil {
		t.Fatalf("the Makefile declares no %s", name)
	}
	seconds, err := strconv.Atoi(string(match[1]))
	if err != nil {
		t.Fatal(err)
	}
	return time.Duration(seconds) * time.Second
}

// TestEachScaleRecipeBudgetsEveryPhaseItRuns is the guard over the one thing a
// lane cannot report on: being killed. `go test -timeout` ends the process, so
// an under-budgeted recipe loses the run *and* its evidence, and it does so
// only on the long runs where a phase actually reaches its cap.
func TestEachScaleRecipeBudgetsEveryPhaseItRuns(t *testing.T) {
	for _, c := range []struct {
		recipe, variable string
		needs            time.Duration
	}{
		{"scale-soak", "SCALE_SOAK_OVERHEAD_SECONDS", scaleSoakOverhead},
		{"scale-load", "SCALE_LOAD_TIMEOUT_SECONDS", scaleLoadBudget},
	} {
		if budgeted := makefileNumber(t, c.variable); budgeted < c.needs {
			t.Errorf("make %s budgets %s in %s, and the phases it runs need %s; "+
				"raise the Makefile's number or shorten a phase -- go test kills the lane at its -timeout, "+
				"which loses the evidence as well as the run", c.recipe, budgeted, c.variable, c.needs)
		}
	}
}

// scaleChannelName is the generated channel id. Zero-padded so that the id
// sorts the way the channel index does, in /api/streams and in every log line.
func scaleChannelName(index int) api.ChannelID { return api.ChannelID(fmt.Sprintf("ch-%02d", index)) }

// scaleNode is everything the generated document is a function of.
type scaleNode struct {
	Control, Public int

	// Inputs is one UDP port per channel, in channel order. Its length is the
	// channel count.
	Inputs []int

	// MaxChannels overrides the schema's default when it is non-zero.
	//
	// `make scale-load` sets it, and that is not incidental: Admit answers role,
	// then the count, then the budget, in a fixed order that is a documented
	// contract (internal/hub/admission.go). A fifty-first channel offered to a
	// node whose maxChannels is fifty is refused at_capacity and the budget is
	// never consulted -- so a lane that wants to see the *budget* refuse has to
	// leave the count with nothing to say.
	MaxChannels int
}

func (n scaleNode) Channels() int { return len(n.Inputs) }

func scaleDocument(n scaleNode) []byte {
	var b strings.Builder
	b.WriteString("// Generated by internal/live/scale_test.go for make scale-soak / make scale-load.\n")
	b.WriteString("// Every channel is one UDP input carrying one video and one audio track: the\n")
	b.WriteString("// shape node.maxUnits' default is priced in, so the node's two sizing gates\n")
	b.WriteString("// are being measured against the channel they were written for.\n")
	fmt.Fprintf(&b, "listeners: {\n\tcontrol: {host: \"127.0.0.1\", port: %d}\n\tpublic: {host: \"127.0.0.1\", port: %d}\n}\n", n.Control, n.Public)
	b.WriteString("logging: {handler: \"text\", level: \"info\", utc: true}\n")
	b.WriteString("node: {\n\trole: \"all-in-one\"\n")
	if n.MaxChannels != 0 {
		fmt.Fprintf(&b, "\tmaxChannels: %d\n", n.MaxChannels)
	}
	b.WriteString("}\n")
	b.WriteString("channels: {\n")
	for index, port := range n.Inputs {
		fmt.Fprintf(&b, "\t%s: {\n", strconv.Quote(string(scaleChannelName(index))))
		fmt.Fprintf(&b, "\t\tinputs: main: {address: {transport: \"udp\", host: \"127.0.0.1\", port: %d}, tracks: [{name: \"v720\", kind: \"video\", bandwidth: %d}, {name: \"a-main\", kind: \"audio\", bandwidth: %d, language: \"en\"}]}\n",
			port, scaleVideoBandwidth, scaleAudioBandwidth)
		fmt.Fprintf(&b, "\t\tsegmentDuration: %q\n\t\tchunkDuration: %q\n\t\twindow: %q\n\t\tstartPolicy: \"strict\"\n\t}\n",
			scaleSegmentDuration, scaleChunkDuration, scaleWindow)
	}
	b.WriteString("}\n")
	return []byte(b.String())
}

// scaleNodeFor is how a lane names the node it wants. Both lanes go through one
// of the two below and so do the tests, which is the point: a constructor the
// lane calls and the test does not is a document shape nothing loads until the
// lane runs, and these lanes take minutes to hours to say so.
type scaleNodeFor func(control, public int, inputs []int) scaleNode

// scaleSoakNode is `make scale-soak`'s: twenty channels and **no maxChannels at
// all**, so the node runs on the shipped default. The soak is about growth over
// time and has no business near either admission gate.
func scaleSoakNode(control, public int, inputs []int) scaleNode {
	return scaleNode{Control: control, Public: public, Inputs: inputs}
}

// scaleLoadNode is `make scale-load`'s: fifty channels and one more maxChannels
// than that, for the reason scaleNode.MaxChannels states.
func scaleLoadNode(control, public int, inputs []int) scaleNode {
	return scaleNode{Control: control, Public: public, Inputs: inputs, MaxChannels: scaleLoadChannels + 1}
}

func scalePorts(first, count int) []int {
	ports := make([]int, count)
	for i := range ports {
		ports[i] = first + i
	}
	return ports
}

// TestTheGeneratedScaleDocumentIsAValidConfiguration loads **both** documents:
// the one `make scale-soak` runs and the one `make scale-load` runs.
//
// Both, because they are not the same document. scaleDocument writes the
// maxChannels line only for a node that names one, and only scale-load does --
// so for as long as this test built its documents through scaleLoadNode alone,
// the branch the soak takes was never loaded by anything, and a defect in the
// shape the three-hour lane runs would have surfaced three hours in. That is the
// failure this file exists to prevent, in this file.
func TestTheGeneratedScaleDocumentIsAValidConfiguration(t *testing.T) {
	for _, lane := range []struct {
		name        string
		node        scaleNodeFor
		count       int
		maxChannels int
	}{
		{"scale-soak", scaleSoakNode, scaleSoakChannels, 0},
		{"scale-load", scaleLoadNode, scaleLoadChannels, scaleLoadChannels + 1},
	} {
		t.Run(lane.name, func(t *testing.T) {
			count := lane.count
			document := scaleDocument(lane.node(18080, 18081, scalePorts(15000, count)))
			// The branch itself, before the loader can paper over it with a
			// default: a document that names no maxChannels must not carry the
			// line, and one that does must.
			if declares := strings.Contains(string(document), "maxChannels"); declares != (lane.maxChannels != 0) {
				t.Fatalf("%s's document declares maxChannels = %t, want %t\n%s", lane.name, declares, lane.maxChannels != 0, document)
			}
			cfg, err := config.Load(config.FromBytes("scale.cue", document))
			if err != nil {
				t.Fatalf("the generated %d-channel document is invalid: %v\n%s", count, err, document)
			}
			// A node that names none runs on the schema's own default, which is
			// the claim `make scale-soak` makes by not naming one.
			want := lane.maxChannels
			if want == 0 {
				want = scaleLoadChannels
			}
			if cfg.Node.MaxChannels != want {
				t.Fatalf("%s's node reads maxChannels %d, want %d", lane.name, cfg.Node.MaxChannels, want)
			}
			if len(cfg.Channels) != count {
				t.Fatalf("the document declares %d channels, want %d", len(cfg.Channels), count)
			}
			for index := range count {
				channel, declared := cfg.Channels[scaleChannelName(index)]
				if !declared {
					t.Fatalf("channel %s is missing from the loaded document", scaleChannelName(index))
				}
				input, hasInput := channel.Inputs["main"]
				if !hasInput {
					t.Fatalf("channel %s declares no main input", scaleChannelName(index))
				}
				if got := input.Address.Port; int(got) != 15000+index {
					t.Fatalf("channel %s reads port %d, want %d -- the generated ports are off by channel", scaleChannelName(index), got, 15000+index)
				}
			}
		})
	}
}

// TestFiftyScaleChannelsExactlyFillTheShippedBudgetAndTheFiftyFirstDoesNotFit is
// `make scale-load`'s whole premise, checked without starting anything.
//
// It is here because the premise is not obviously true and is not this file's to
// declare: maxUnits' default is derived from the weights in internal/hub/cost.go,
// those weights are provisional until task #147 recalibrates them, and the lane's
// assertion -- that the refusal says over_budget and not at_capacity -- holds
// only while a generated channel weighs exactly a reference channel. If #147
// moves a weight and this stops being so, the failure belongs here, in a second,
// rather than three quarters of an hour into a fifty-channel run.
func TestFiftyScaleChannelsExactlyFillTheShippedBudgetAndTheFiftyFirstDoesNotFit(t *testing.T) {
	document := scaleDocument(scaleLoadNode(18080, 18081, scalePorts(15000, scaleLoadChannels+1)))
	cfg, err := config.Load(config.FromBytes("scale.cue", document))
	if err != nil {
		t.Fatal(err)
	}
	weight := hub.Weigh(cfg.Channels[scaleChannelName(0)])
	if weight != hub.ReferenceChannelUnits {
		t.Fatalf("a generated scale channel weighs %d units, want the reference channel's %d; "+
			"the fifty-first channel's refusal is over_budget only while these agree",
			weight, hub.ReferenceChannelUnits)
	}
	used := weight * scaleLoadChannels
	if used != cfg.Node.MaxUnits {
		t.Fatalf("%d channels weigh %d units against a budget of %d; scale-load's fifty-first channel "+
			"is meant to be the first one that does not fit", scaleLoadChannels, used, cfg.Node.MaxUnits)
	}
	admission := hub.AdmissionFrom(cfg.Node)
	if err := admission.Admit(scaleLoadChannels-1, used-weight, weight); err != nil {
		t.Fatalf("the fiftieth channel was refused: %v", err)
	}
	var rejection *hub.Rejection
	if err := admission.Admit(scaleLoadChannels, used, weight); !errors.As(err, &rejection) {
		t.Fatalf("the fifty-first channel was refused %v, which is not a *hub.Rejection carrying the numbers", err)
	}
	if rejection.Reason != hub.ReasonOverBudget {
		t.Fatalf("the fifty-first channel was refused %q, want %q -- maxChannels is %d and must leave the budget "+
			"something to say", rejection.Reason, hub.ReasonOverBudget, cfg.Node.MaxChannels)
	}
	if rejection.Budget == nil || *rejection.Budget != (hub.Budget{Weight: weight, Used: used, Budget: cfg.Node.MaxUnits}) {
		t.Fatalf("the refusal carries budget %+v, want {weight %d, used %d, budget %d}",
			rejection.Budget, weight, used, cfg.Node.MaxUnits)
	}
}

// parseCPUTime reads `ps -o cputime=`: the CPU seconds a process has consumed
// since it started, as `[[dd-]hh:]mm:ss[.ff]`. Darwin prints hundredths and
// Linux does not; both print the day field only past 24 hours, which a 72-hour
// soak reaches.
//
// It is the number `make scale-load` divides by the channel count to get the
// per-channel cost task #147 calibrates the weights from, so what it must not do
// is round: a lane that reported whole seconds would report a twenty-channel
// node and a fifty-channel node as costing the same per channel for the first
// minute of each.
func parseCPUTime(out string) (float64, error) {
	text := strings.TrimSpace(out)
	if text == "" {
		return 0, fmt.Errorf("ps printed no cputime")
	}
	days := 0.0
	if before, after, found := strings.Cut(text, "-"); found {
		parsed, err := strconv.ParseFloat(before, 64)
		if err != nil {
			return 0, fmt.Errorf("cputime %q has an unreadable day field: %w", out, err)
		}
		days, text = parsed, after
	}
	seconds := 0.0
	for _, field := range strings.Split(text, ":") {
		value, err := strconv.ParseFloat(field, 64)
		if err != nil {
			return 0, fmt.Errorf("cputime %q: %w", out, err)
		}
		seconds = seconds*60 + value
	}
	return days*86400 + seconds, nil
}

func TestCPUTimeIsReadAtTheResolutionPSPrintsIt(t *testing.T) {
	for _, c := range []struct {
		out  string
		want float64
	}{
		{"  0:00.01\n", 0.01},
		{"398:15.37", 398*60 + 15.37},
		{"2:03:04", 2*3600 + 3*60 + 4},
		{"1-02:03:04", 86400 + 2*3600 + 3*60 + 4},
	} {
		got, err := parseCPUTime(c.out)
		if err != nil || got != c.want {
			t.Errorf("parseCPUTime(%q) = %v, %v; want %v", c.out, got, err, c.want)
		}
	}
	for _, bad := range []string{"", "   ", "not-a-time", "1:xx"} {
		if _, err := parseCPUTime(bad); err == nil {
			t.Errorf("parseCPUTime(%q) reported a duration", bad)
		}
	}
}
