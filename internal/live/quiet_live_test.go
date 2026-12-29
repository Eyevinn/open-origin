//go:build live

package live

import (
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/config"
)

// This file is the teardown sweep every `//go:build live` scenario reaches, and
// it owns no test of its own.
//
// It exists because of dev-79. `open_origin_segments_refused_total` is the counter
// runbook A7 tickets on; it was non-zero in every filler scenario for five days
// and no lane read it. The corruption lane permits refusals and requires only
// its drops and implausible timestamps to rise, so nothing held refusals to
// anything, and the node logs the harness retains carried the WARN line
// throughout with nothing sweeping them. A counter nobody reads is a counter
// that is allowed to move.
//
// The sweep runs from Harness.Close rather than from a call each scenario makes,
// and the reason is the defect itself: newHarness registers Close as a
// t.Cleanup, so a scenario written from here on reaches the sweep without
// remembering to. An explicit call is one more line a new lane can leave out,
// which is exactly the state internal/live was in.
//
// A scenario that means to move a counter or log a warning declares it by name
// with a reason (expectsCounterToMove, expectsWarning), and a declaration with
// no reason is refused. A counter's declaration permits, it does not require:
// the corruption lane asserts its own drops and implausible timestamps rise, so
// a permission that went stale there is red in that lane rather than silent
// here. A discard edge's
// declaration can say more: that the edge moves by at most its event's size, or
// that it must move once the event has happened (dev-769, discardbounds_test.go).

// quietCounters are the nine the sweep holds at zero. They are the ones whose
// non-zero value is a ticket rather than a reading: bytes the archive would not
// take, units dropped anywhere (each edge on its own, sweptAs), timestamps no
// anchor could explain, media this node could not anchor although the
// timestamps were sound (dev-233), packs the disk tier would not write, which
// is seekable depth lost (dev-1034), a redundant pair's merge continuing a
// switch on a DTS that was not unique inside its window, which no lane's feed
// is shaped to make (dev-1096), an output that broke a format's identity, which no
// lane declares, a re-anchor, which a lane that makes one declares by its
// event (expectsReanchors, dev-1674), and the timing stage's state breaking an
// invariant, which every lane counts with node.timingInvariants on and none
// may declare: the invariants hold across re-anchors (dev-1678).
var quietCounters = []string{
	"open_origin_segments_refused_total",
	"open_origin_pts_implausible_total",
	"open_origin_units_unanchorable_total",
	"open_origin_dropped_units_total",
	"open_origin_spill_packs_refused_total",
	"open_origin_ingest_dts_recurrences_total",
	"open_origin_output_identity_violations_total",
	reanchorsFamily,
	timingInvariantsFamily,
}

// timingInvariantsFamily is the invariant counter (dev-1678), named apart for
// expectsCounterToMove's refusal.
const timingInvariantsFamily = "open_origin_timing_invariant_violations_total"

// timingInvariantsOn matches a document that sets node.timingInvariants: true,
// inside node: {…} as a template writes it or on one line as a document built
// in Go does.
var timingInvariantsOn = regexp.MustCompile(`(?m)^\s*(node: )?timingInvariants: true$`)

// requireTimingInvariants refuses a lane document that leaves
// node.timingInvariants off: every document a lane hands the harness, template
// or built in Go, runs with the check on (dev-1678). Calibration and scale write
// their own documents, with it off, and never come through here (dev-1755).
func requireTimingInvariants(t *testing.T, template string, body []byte) {
	t.Helper()
	if !timingInvariantsOn.Match(body) {
		t.Fatalf("%s: the lane document does not set node.timingInvariants: true (dev-1678)", template)
	}
}

// readTimingInvariants records node.timingInvariants as the document the node
// is about to start from sets it, for silentInvariantChannels.
func (h *Harness) readTimingInvariants() {
	cfg, err := config.Load(config.FromFile(h.configPath))
	h.timingInvariants, h.timingInvariantsErr = err == nil && cfg.Node.TimingInvariants, err
}

// silentInvariantChannels is a finding for every running channel with no
// invariant series. With node.timingInvariants on, each timing stage reports
// every invariant at zero as it starts, so a running channel with none is one
// whose stage was never handed the switch, and the zero the sweep would read
// off its absence is nothing judged (dev-1755).
func silentInvariantChannels(values map[string]float64) []string {
	judged := map[string]bool{}
	for name := range values {
		if strings.HasPrefix(name, timingInvariantsFamily+"{") {
			judged[labelOf(name, "channel")] = true
		}
	}
	var findings []string
	for name, value := range values {
		channel := labelOf(name, "channel")
		if value == 1 && strings.HasPrefix(name, "open_origin_channel_lifecycle{") &&
			labelOf(name, "lifecycle") == "running" && !judged[channel] {
			findings = append(findings, fmt.Sprintf("channel %q is running on a node with node.timingInvariants on "+
				"and exports no %s series: its timing stage judges nothing (dev-1755)", channel, timingInvariantsFamily))
		}
	}
	return findings
}

// declarations is this scenario's declaration list as sweepDeclarations
// (sweepdeclarations_test.go) builds it, so a replay with no node builds it
// through the same calls (dev-2185). The four methods below forward to it.
func (h *Harness) declarations() sweepDeclarations {
	return sweepDeclarations{h.t, &h.movingCounters}
}

// declareDiscards is every discard declaration's one path: per is the event
// whose size bounds the edge, unless bound is anyAmount.
//
// A lane that permits the packager's drops permits its hole WARN with them: the
// packager logs one beside the drops of each position it cuts short at a hole
// (dev-2267), and which drops are a hole's rather than a re-anchor's or a lost
// head's depends on where the event lands against the grid. A lane that permits
// ingest-demux's drops permits its continuity WARN on the same reasoning: the
// branch logs one beside each datagram whose continuity break dropped a frame
// (dev-2279), and whether a cut tears a frame on the counter depends on where it
// lands in the stream. The same holds for its arrival-gap WARN (dev-2286), logged
// beside the frames a silence of over a second tore: whether a lane's loss is
// seen as a silence or as a counter break depends on how long the cut lasts.
func (h *Harness) declareDiscards(edge string, per discardEvent, bound discardBound, reason string) {
	h.t.Helper()
	h.declarations().declareDiscards(edge, per, bound, reason)
	switch edge {
	case packagerEdge:
		h.expectsWarning(holeWarning, "the lane permits the packager's drops: "+reason)
	case ingestDemuxEdge:
		h.expectsWarning(continuityWarning, "the lane permits ingest-demux's drops: "+reason)
		h.expectsWarning(tearWarning, "the lane permits ingest-demux's drops: "+reason)
	}
}

// packagerEdge is the packager's discard edge (packager.StageEdge), and
// holeWarning the line it logs once for each position it cuts short at a hole.
const (
	packagerEdge = "packager"
	holeWarning  = "packager: a hole inside a position"

	// ingestDemuxEdge is the demux's own loss edge (monitor.EdgeIngestDemux),
	// continuityWarning the line a branch logs beside each datagram whose
	// continuity break dropped a frame, and tearWarning the one it logs beside
	// each arrival gap that dropped one (dev-2286).
	ingestDemuxEdge   = "ingest-demux"
	continuityWarning = "a continuity-counter break on this input dropped the frame in progress"
	tearWarning       = "an arrival gap on this input dropped the frame in progress"
)

// expectsReanchorDiscards declares that this scenario re-anchors and that the
// re-anchor may discard media (dev-645): at most a position of each track's media
// a re-anchor, unless bound is anyAmount.
func (h *Harness) expectsReanchorDiscards(bound discardBound, reason string) {
	h.t.Helper()
	h.declarations().expectsReanchorDiscards(bound, reason)
}

// expectsFillerReturnDiscards declares that this scenario's feed returns into
// positions the fill already wrote, whose media for them is dropped on the sink
// edge (live-wins, dev-79, dev-658): at most two positions of each track's media a
// return, unless bound is anyAmount. reason says what returns.
func (h *Harness) expectsFillerReturnDiscards(bound discardBound, reason string) {
	h.t.Helper()
	h.declarations().expectsFillerReturnDiscards(bound, reason)
}

// expectsReanchors declares that this scenario re-anchors channel at an event
// it makes times (an encoder restart, a splice, a switch; dev-1674): bounded, at
// most one re-anchor an event; required, exactly one; anyAmount, any number,
// and the reason then says why the count is not the event's. An undeclared
// channel is held at zero. Each bound is read off the lane's archived runs
// (AGENTS.md rule 20), and the reason says which.
func (h *Harness) expectsReanchors(channel string, times int, event string, bound discardBound, reason string) {
	h.t.Helper()
	h.declarations().expectsReanchors(channel, times, event, bound, reason)
}

// expectsDiscards declares that this scenario makes the event an edge's
// discards are the cost of, and that it may discard media there, by any
// amount.
func (h *Harness) expectsDiscards(edge, reason string) {
	h.t.Helper()
	h.declareDiscards(edge, "", anyAmount, reason)
}

// expectsPipelineEndDiscards declares that this scenario ends a channel's
// pipeline with the node up (a restart, a reload's rebuild, a removal), and
// that what the trunk still sent after the sink returned may be discarded on
// sink (dev-885): at most a position of each track's media a pipeline end. It
// need not move, and rarely does.
func (h *Harness) expectsPipelineEndDiscards(reason string) {
	h.t.Helper()
	h.declareDiscards("sink", eachPipelineEnd, boundedByEvents, "a pipeline that ends drops what its trunk "+
		"still sent after the sink returned (dev-885): "+reason)
}

// The anchoring stage's own discards (dev-658) are swept against where each
// channel stood when it first published a segment of its own media. Every
// channel a harness starts joins a live feed wherever it is, so its first
// anchor drops the partial GOP ahead of the first IDR and the audio before it,
// and that is a channel starting, allowed without a declaration. Its own
// media and not its first segment, because a cold-started channel publishes
// slate first and anchors only when its encoder joins. What the edge counts
// after that is held at zero like any other: a stop, a reload or a restart,
// which ends a pipeline with media still in it, is declared by the call that
// makes it or by the scenario.
//
// Two holes, stated rather than closed: a channel that never publishes a
// segment of its own media is let through whatever it counts (all of it is
// read as a channel starting), and so is a discard in the span between its
// first anchor and its first such segment, about one segment long.

// watchChannelStarts records, per channel, the timing edge's value the first
// time one of the channel's tracks has produced a segment that was not filler
// (segments_produced_total above segments_filled_total), polling /metrics
// while the node runs. One watcher per harness at a time: stopNode stops it
// before its signal and startNode starts it again, into the same record.
func (h *Harness) watchChannelStarts() {
	if h.watching != nil {
		return
	}
	h.watching, h.watched = make(chan struct{}), make(chan struct{})
	done, watched := h.watching, h.watched
	channel := regexp.MustCompile(`channel="([^"]+)"`)
	go func() {
		defer close(watched)
		tick := time.NewTicker(100 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-done:
				return
			case <-tick.C:
			}
			// Only /metrics, never h.node: startNode replaces the node while
			// this runs, and a scrape that finds no node simply fails.
			body, err := h.metrics()
			if err != nil {
				continue
			}
			values := ParseMetrics(body)
			h.timingStartMu.Lock()
			for name, value := range values {
				filled := "open_origin_segments_filled_total" + strings.TrimPrefix(name, "open_origin_segments_produced_total")
				if !strings.HasPrefix(name, "open_origin_segments_produced_total{") || value <= values[filled] {
					continue
				}
				m := channel.FindStringSubmatch(name)
				if m == nil {
					continue
				}
				if h.timingStart == nil {
					h.timingStart = map[string]map[string]float64{}
				}
				if _, seen := h.timingStart[m[1]]; !seen {
					// Per track (dev-768): the sweep reads each track's series
					// against its own value here.
					prefix := `open_origin_dropped_units_total{channel="` + m[1] + `",edge="timing",`
					start := map[string]float64{}
					for series, value := range values {
						if strings.HasPrefix(series, prefix) {
							start[series] = value
						}
					}
					h.timingStart[m[1]] = start
				}
			}
			h.timingStartMu.Unlock()
		}
	}()
}

// stopWatchingChannelStarts ends the watcher and waits out a scrape it has in
// flight, before the sweep reads what it recorded and before stopNode signals.
func (h *Harness) stopWatchingChannelStarts() {
	if h.watching != nil {
		close(h.watching)
		<-h.watched
		h.watching = nil
	}
}

// timingAtStart is the timing edge's value when a channel first published a
// segment of its own media, and whether it ever did.
func (h *Harness) timingAtStart(series string) (float64, bool) {
	m := regexp.MustCompile(`channel="([^"]+)"`).FindStringSubmatch(series)
	if m == nil {
		return 0, false
	}
	h.timingStartMu.Lock()
	defer h.timingStartMu.Unlock()
	// A track the channel declared after it first published started at zero.
	start, seen := h.timingStart[m[1]]
	return start[series], seen
}

// expectsTruncationDiscards declares that this scenario may cut a position short
// and that the packager drops the rest of it (GEN-8, dev-271, dev-658). It may move
// and need not: whether an event lands inside a position still open depends on
// its phase against the grid. Bounded, the cut is a re-anchor's, at most a
// position of each track's media each; a hole in the input is anyAmount, since
// the timeline counts no hole. reason says what cuts the position.
func (h *Harness) expectsTruncationDiscards(bound discardBound, reason string) {
	h.t.Helper()
	h.declareDiscards("packager", eachReanchor, bound, "a position cut short drops the rest of its media, and "+
		"whether one is depends on where the cut lands against the grid: "+reason)
}

// expectsLifecycleFailure declares that this scenario fails channel on purpose
// (dev-1674). A failed channel moves no counter the sweep holds, so a lane that
// read its manifests before the failure landed was green on it.
func (h *Harness) expectsLifecycleFailure(channel, reason string) {
	h.t.Helper()
	if reason == "" {
		h.t.Fatalf("the expectation for channel %s's failure carries no reason", channel)
	}
	h.movingCounters = append(h.movingCounters, quietDeclaration{match: "lifecycle failed:" + channel, reason: reason})
}

// unexpectedFailures reports each channel whose lifecycle ended in failed, on
// any node this harness started, that nothing declared.
func (h *Harness) unexpectedFailures() []string {
	var findings []string
	for _, process := range h.nodeProcesses() {
		for _, m := range failedLifecycle.FindAllStringSubmatch(processText(process), -1) {
			if declaration, declared := declarationFor(h.movingCounters, "lifecycle failed:"+m[1]); declared {
				h.t.Logf("teardown sweep: channel %s failed, declared by this scenario: %s", m[1], declaration.reason)
				continue
			}
			findings = append(findings, fmt.Sprintf("channel %s's lifecycle ended in failed, and nothing declared "+
				"it (runbook A14): %s", m[1], strings.TrimSpace(m[0])))
		}
	}
	return findings
}

// warningMessage lifts the msg= field out of a slog text line so repeats of one
// warning collapse to one finding with a count, rather than to one finding per
// occurrence of a line that differs only in its channel or its error.
var warningMessage = regexp.MustCompile(`msg="((?:[^"\\]|\\.)*)"`)

// expectsCounterToMove declares that this scenario moves one of quietCounters on
// purpose. name is the metric family, without labels.
func (h *Harness) expectsCounterToMove(name, reason string) {
	h.t.Helper()
	if reason == "" {
		h.t.Fatalf("the expectation for %s carries no reason", name)
	}
	if !slices.Contains(quietCounters, name) {
		h.t.Fatalf("%s is not one of the zero-tolerance counters %v", name, quietCounters)
	}
	if name == timingInvariantsFamily {
		h.t.Fatalf("%s is declared by no lane: an invariant broken is a defect wherever it happens (dev-1678)", name)
	}
	if name == "open_origin_dropped_units_total" {
		// The family is swept one edge at a time (sweptAs), and what its name
		// alone still matches is demux-trunk, which no lane may move (dev-1034).
		h.t.Fatalf("%s is declared one edge at a time, with expectsDiscards: by its family name it would permit "+
			"demux-trunk, where a drop is a bug", name)
	}
	h.movingCounters = append(h.movingCounters, quietDeclaration{match: name, reason: reason})
}

// expectsWarning declares one WARN line this scenario produces on purpose. match
// is a substring of the logged line, so a declaration can be as narrow as the
// scenario needs it to be.
func (h *Harness) expectsWarning(match, reason string) {
	h.t.Helper()
	if reason == "" {
		h.t.Fatalf("the expectation for the warning %q carries no reason", match)
	}
	h.allowedWarnings = append(h.allowedWarnings, quietDeclaration{match: match, reason: reason})
}

// assertQuiet is the sweep: one /metrics scrape and one pass over every node log
// this harness owns, held against what the scenario declared.
func (h *Harness) assertQuiet() {
	h.t.Helper()
	for _, finding := range slices.Concat(h.unquietCounters(), h.unexpectedWarnings(), h.unexpectedFailures()) {
		h.reportUnquiet("%s", finding)
	}
}

// reportUnquiet is the sweep's one verdict path.
//
// A scenario that has already failed gets its findings as evidence rather than
// as a second verdict: a broken channel refuses segments and warns about it, and
// a run whose story is one defect should not be read as several.
func (h *Harness) reportUnquiet(format string, args ...any) {
	h.t.Helper()
	if h.t.Failed() {
		h.t.Logf("teardown sweep, after the scenario had already failed: "+format, args...)
		return
	}
	h.t.Errorf("teardown sweep: "+format, args...)
}

// unquietCounters scrapes once and reports every zero-tolerance counter that is
// off its declared expectation.
func (h *Harness) unquietCounters() []string {
	if h.node == nil || h.node.hasExited() {
		// A scenario that ends with its node gone — every drain and every
		// stopNode lane — has no /metrics to scrape. The log arm below still
		// reads the whole of that node's life, so the sweep is not blind here,
		// only narrower.
		return nil
	}
	body, err := h.metrics()
	if err != nil {
		return []string{fmt.Sprintf("/metrics did not answer at teardown with the node still up: %v", err)}
	}
	values := ParseMetrics(body)
	// The declared discard edges' sizes and required moves, against the
	// events on this node's own timeline: the scrape is this node's, so a
	// retired node's events are not its counters' (dev-769).
	var findings []string
	if timeline, err := readDiscardTimeline(processText(h.node)); err != nil {
		findings = append(findings, fmt.Sprintf("the node's timeline did not read, so no discard bound was held: %v", err))
	} else {
		var notes []string
		findings, notes = discardBoundFindings(values, timeline, h.movingCounters)
		for _, note := range notes {
			h.t.Logf("teardown sweep: %s", note)
		}
	}
	reanchors, notes := reanchorFindings(values, h.movingCounters)
	findings = append(findings, reanchors...)
	if h.timingInvariantsErr != nil {
		findings = append(findings, fmt.Sprintf("the node's document did not load here, so its node.timingInvariants "+
			"was not read: %v", h.timingInvariantsErr))
	} else if h.timingInvariants {
		findings = append(findings, silentInvariantChannels(values)...)
	}
	for _, note := range notes {
		h.t.Logf("teardown sweep: %s", note)
	}
	for name, value := range values {
		family, _, _ := strings.Cut(name, "{")
		if blank := trackless(name); blank != "" {
			// At any value: a stage drop is always a track's, so a series
			// without one is a drop that lost its track (dev-768).
			findings = append(findings, fmt.Sprintf("%s = %v: the %s edge has a series under track=\"\"", name, value, blank))
			continue
		}
		if !slices.Contains(quietCounters, family) || family == reanchorsFamily || value == 0 {
			continue
		}
		family = sweptAs(name)
		if declaration, declared := declarationFor(h.movingCounters, family); declared {
			h.t.Logf("teardown sweep: %s = %v, declared by this scenario: %s", name, value, declaration.reason)
			continue
		}
		if family == discards("timing") {
			// A channel starting is allowed; what came after its first segment
			// of its own media is not, unless declared (dev-658).
			start, published := h.timingAtStart(name)
			if !published {
				h.t.Logf("teardown sweep: %s = %v, from a channel that never published its own media: "+
					"all of it is the channel starting", name, value)
				continue
			}
			if value <= start {
				h.t.Logf("teardown sweep: %s = %v, all of it before the channel's first segment of its own "+
					"media: the channel starting", name, value)
				continue
			}
			findings = append(findings, fmt.Sprintf("%s = %v, %v of it after the channel's first segment of "+
				"its own media, and nothing declared it (runbook A7)", name, value, value-start))
			continue
		}
		findings = append(findings, fmt.Sprintf("%s = %v, and nothing declared it (runbook A7)", name, value))
	}
	sort.Strings(findings)
	return findings
}

// unexpectedWarnings reports every WARN line no declaration matches, one finding
// per distinct message with the number of times it was logged.
func (h *Harness) unexpectedWarnings() []string {
	counts, declared := map[string]int{}, map[string]int{}
	examples := map[string]string{}
	for _, process := range h.nodeProcesses() {
		for _, line := range strings.Split(processText(process), "\n") {
			if !strings.Contains(line, "level=WARN") {
				continue
			}
			if declaration, allowed := matchingDeclaration(h.allowedWarnings, line); allowed {
				declared[declaration.match]++
				continue
			}
			message := strings.TrimSpace(line)
			if fields := warningMessage.FindStringSubmatch(line); fields != nil {
				message = fields[1]
			}
			counts[message]++
			examples[message] = strings.TrimSpace(line)
		}
	}
	// What the allow-list actually matched, one line per entry rather than per
	// occurrence: an entry that matched nothing is an entry whose scenario has
	// stopped producing the line it was written for, and this is where that
	// shows.
	for _, declaration := range h.allowedWarnings {
		h.t.Logf("teardown sweep: %d WARN line(s) declared by %q, %s", declared[declaration.match], declaration.match, declaration.reason)
	}
	var findings []string
	for message, count := range counts {
		findings = append(findings, fmt.Sprintf("the node logged %d WARN line(s) nothing declared: %s", count, examples[message]))
	}
	sort.Strings(findings)
	return findings
}

// nodeProcesses is every open-origin this harness started, the retired ones first.
// A scenario that restarts its node retires the first one, and a warning logged
// before the restart is as much this scenario's as one logged after it.
func (h *Harness) nodeProcesses() []*Process {
	processes := make([]*Process, 0, len(h.retired)+1)
	for _, process := range h.retired {
		if process != nil && process.name == "open-origin" {
			processes = append(processes, process)
		}
	}
	if h.node != nil {
		processes = append(processes, h.node)
	}
	return processes
}

func matchingDeclaration(declarations []quietDeclaration, line string) (quietDeclaration, bool) {
	for _, declaration := range declarations {
		if strings.Contains(line, declaration.match) {
			return declaration, true
		}
	}
	return quietDeclaration{}, false
}
