package live

import (
	"encoding/json"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Eyevinn/open-origin/internal/paramsets"
	"github.com/Eyevinn/open-origin/internal/slate"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// This file is the teardown sweep's arithmetic for the discard edges, untagged
// so it runs under `go test` without a node (dev-769). quiet_live_test.go owns the
// sweep itself; what it hands here is one /metrics scrape, the node's log and
// the scenario's declarations, and what comes back is the findings.
//
// A declaration permits its edge to move. It may also bound the move, and it
// may require one (dev-729). The bound is the runbook's size of one event's
// discards, counted in positions of each track's media and sized from the grid
// the node itself published, never a constant: a return from filler costs at
// most two positions a track, a re-anchor at most one. The events are counted
// off the lane's own timeline, so a lane that makes two returns is allowed two
// returns' worth and a lane whose return never happened is allowed none. A
// requirement is for a lane whose event moves the edge every time it happens,
// not just when its phase against the grid allows: once the event is on the
// timeline, the edge must have moved, and a run with the event nowhere on it
// fails the requirement (dev-955).

// discardEdges are open_origin_dropped_units_total's edges a lane may declare:
// the ones that count one stage's deliberate discard, a re-anchor's (dev-645), and
// the anchoring stage's own, the sink's, the packager's, the CMAF-Ingest door's
// (dev-658), and the eRTMP and transport-stream doors' (dev-827); and one transport
// edge, ingest-demux, the demux's own loss, what a cut leaves of a PES packet or
// the reorder window gives up (ING-11, dev-1034), normal on a lossy network and
// counted under track="" alone, so never bounded (boundable). Each is held at
// zero, swept on its own and declared on its own, because a lane that drops
// units at the demux on purpose says nothing about whether it re-anchors,
// returns from filler or stops, and a family-wide declaration would let one
// stand in for another. The family's one other edge, demux-trunk, is the merge
// below the demux, where a drop is a bug (NFR-3): nothing declares it.
var discardEdges = []string{
	"timing-reanchor", "timing", "sink", "packager", "cmaf-ingest", "ertmp-ingest", "ts-ingest", "ingest-demux",
	"hls-pull",
}

// discards is the sweep's name for one of discardEdges.
func discards(edge string) string {
	return `open_origin_dropped_units_total{edge="` + edge + `"}`
}

// sweptAs is the name the sweep holds a scraped series under, and so the name a
// declaration must carry to permit it: a series on one of discardEdges is that
// edge's, and any other is its family's. demux-trunk's is the family's, a name
// expectsCounterToMove refuses to declare (dev-1034).
func sweptAs(series string) string {
	for _, edge := range discardEdges {
		if strings.Contains(series, `edge="`+edge+`"`) {
			return discards(edge)
		}
	}
	family, _, _ := strings.Cut(series, "{")
	return family
}

// boundable says whether a declaration can bound or require an edge. A bound is
// positions of each track's media, read off the edge's per-track series
// (discardSeries, droppedOn), and ingest-demux has none: its one series is
// track="", so a bound there would hold nothing and a requirement would never
// find the edge.
func boundable(edge string) bool {
	return edge != "ingest-demux"
}

// trackless is the discard edge a open_origin_dropped_units_total series under
// track="" is on, or "" for any other series. Every stage's discard edge is
// counted per track, and has no track="" series (dev-768). ts-ingest's track=""
// series is the datagrams an input's allowSources refused (dev-826), and
// ingest-demux has only that series, a transport's loss that belongs to no
// track; both are swept as their edge's, declared or not.
func trackless(name string) string {
	if !strings.HasPrefix(name, "open_origin_dropped_units_total{") || !strings.Contains(name, `track=""`) {
		return ""
	}
	for _, edge := range discardEdges {
		if edge != "ts-ingest" && edge != "ingest-demux" && strings.Contains(name, `edge="`+edge+`"`) {
			return edge
		}
	}
	return ""
}

func declarationFor(declarations []quietDeclaration, name string) (quietDeclaration, bool) {
	for _, declaration := range declarations {
		if declaration.match == name {
			return declaration, true
		}
	}
	return quietDeclaration{}, false
}

// droppedOn is one channel's count on one discard edge, summed over the
// edge's per-track series (dev-768), and whether any such series was exported.
// Absent is a reading of its own: every discard edge carries a series for each
// declared track from the moment a Configuration opens, so a scrape with none
// is a label set this reader no longer matches, never a zero.
func droppedOn(values map[string]float64, channel, edge string) (float64, bool) {
	prefix := `open_origin_dropped_units_total{channel="` + channel + `",edge="` + edge + `",track="`
	total, present := 0.0, false
	for name, value := range values {
		// track="" is no track's: on ts-ingest it is the allowlist's count
		// (dev-826), and on every other discard edge the sweep reports it.
		if strings.HasPrefix(name, prefix) && !strings.HasPrefix(name, prefix+`"`) {
			total, present = total+value, true
		}
	}
	return total, present
}

// discardSeries reads one discard edge's per-track series name.
var discardSeries = regexp.MustCompile(`^open_origin_dropped_units_total\{channel="([^"]*)",edge="([^"]*)",track="([^"]+)"\}$`)

// discardEvent is a timeline event a declaration bounds its edge by.
type discardEvent string

const (
	// eachReturn is a filler.closed row: a span closing, or tracks leaving
	// one. The returning feed's media for the positions the fill wrote is the
	// fill's (live-wins), and the runbook's sink row puts it at two positions
	// of media a return. Counted per channel, not per track, so a track that
	// never filled is allowed the same: no archived run has measured it
	// dropping (v720 0 in every run of the two lanes where it never fills),
	// and a per-track count would read each track's span membership off the
	// rows and change the bound of every lane that declares a return (dev-2744).
	eachReturn discardEvent = "return from filler"
	// eachReanchor is an interval.closed row for any reason but the channel
	// stopping: a broken anchor or a new Configuration. The runbook puts a
	// re-anchor's cost at about a segment of media on timing-reanchor, and a
	// position cut short is at most the one position the cut lands in.
	eachReanchor discardEvent = "re-anchor"
	// eachPartialGOP is a filler.closed row too, sized for a late return
	// whose IDR stays on the map in force: it opens no Interval (dev-1421) and
	// discards the video ahead of the first IDR the return delivers on
	// timing-reanchor (dev-2057), and no audio. That is under a GOP when that
	// IDR is the return's first, and more when it was lost, so the bound is a
	// lane's own: one position for the gap lane, whose cut is a fill-length
	// loss on the live feed's -g 50 on a 2 s grid at 25 fps. A bound is per
	// edge, not per track, so audio is allowed the position too.
	eachPartialGOP discardEvent = "return's partial GOP"
	// eachPipelineEnd is a state.change to STOPPED, or an interval.closed
	// for the channel stopping, with the node up: a channel restarted,
	// rebuilt by a reload, or removed. What the trunk still
	// sends after the sink returned is counted on sink (dev-885); the trunk is
	// paced at the clock, so that is less than the position it is in. A
	// CMAF-Ingest POST still open on the closed session delivers the
	// encoder's next fragment into it, counted whole on cmaf-ingest (dev-658,
	// dev-830): a fragment is at most a segment, so one position.
	eachPipelineEnd discardEvent = "pipeline end"
	// eachSwitch is a redundancy group's arbiter moving the channel from one
	// input to another, either way, as the node logs it ("the channel switched
	// input"): there is no timeline row for a switch. What continuity drops at
	// a switch is counted on the door's edge (dev-920), and a leg one frame off
	// the other leaves one frame, so a position bounds it (dev-964).
	eachSwitch discardEvent = "input switch"
)

// positionsPer is each event's size in positions of each track's media.
var positionsPer = map[discardEvent]int64{eachReturn: 2, eachReanchor: 1, eachPartialGOP: 1, eachPipelineEnd: 1, eachSwitch: 1}

// switchedLine is the arbiter's WARN line for one switch.
var switchedLine = regexp.MustCompile(`msg="the channel switched input" channel=(\S+) from=`)

// quietDeclaration is one scenario's expectation: what may move or be logged,
// and why. The reason is not decoration — an allow-list entry whose reason
// nobody can state is an entry nobody can retire.
//
// A discard declaration may also name the event its edge moves with (per): the
// edge is then bounded by that event's size times the times it is on the
// timeline. One declaration of an edge with no event leaves the edge unbounded,
// because the lane has a cause the timeline cannot count, and its reason says
// which. required says the edge must move once per's event has happened.
type quietDeclaration struct {
	match, reason string
	per           discardEvent
	required      bool
	times         int // a re-anchor declaration's count of its event (expectsReanchors)
}

// timelineLine is one `timeline event` line out of the node's log.
var timelineLine = regexp.MustCompile(`^time=(\S+) .*msg="timeline event" channel=(\S+) at=(\S+) kind=(\S+) type=(\S+) event=("(?:[^"\\]|\\.)*")`)

// discardTimeline is what the sweep reads off a node's timeline to size and
// count: per channel, the units of each track one grid position holds, and
// the times each discardEvent happened.
type discardTimeline struct {
	positionUnits map[string]map[string]int64
	events        map[discardEvent]map[string]int
}

// readDiscardTimeline reads a node's log. A track's units per position are
// sized from each ConfigurationOpened row's grid and init, the largest across
// the channel's Configurations.
func readDiscardTimeline(log string) (discardTimeline, error) {
	timeline := discardTimeline{positionUnits: map[string]map[string]int64{}, events: map[discardEvent]map[string]int{}}
	count := func(event discardEvent, channel string) {
		if timeline.events[event] == nil {
			timeline.events[event] = map[string]int{}
		}
		timeline.events[event][channel]++
	}
	stoppedIntervals := map[string]int{}
	for _, line := range strings.Split(log, "\n") {
		if switched := switchedLine.FindStringSubmatch(line); switched != nil {
			count(eachSwitch, switched[1])
			continue
		}
		fields := timelineLine.FindStringSubmatch(strings.TrimRight(line, "\r"))
		if fields == nil {
			continue
		}
		channel, eventType := fields[2], fields[5]
		payload, err := strconv.Unquote(fields[6])
		if err != nil {
			return discardTimeline{}, fmt.Errorf("a timeline line did not unquote (%w): %s", err, line)
		}
		switch eventType {
		case "configuration.opened":
			var opened api.ConfigurationOpened
			if err := json.Unmarshal([]byte(payload), &opened); err != nil {
				return discardTimeline{}, fmt.Errorf("a configuration.opened row did not parse (%w): %s", err, payload)
			}
			if err := timeline.size(channel, opened); err != nil {
				return discardTimeline{}, err
			}
		case "filler.closed":
			count(eachReturn, channel)
			count(eachPartialGOP, channel)
		case "interval.closed":
			var closed api.IntervalClosed
			if err := json.Unmarshal([]byte(payload), &closed); err != nil {
				return discardTimeline{}, fmt.Errorf("an interval.closed row did not parse (%w): %s", err, payload)
			}
			if closed.Reason != api.IntervalChannelStopped {
				count(eachReanchor, channel)
			} else {
				stoppedIntervals[channel]++
			}
		case "state.change":
			var change api.StateChange
			if err := json.Unmarshal([]byte(payload), &change); err != nil {
				return discardTimeline{}, fmt.Errorf("a state.change row did not parse (%w): %s", err, payload)
			}
			if change.State == "STOPPED" {
				count(eachPipelineEnd, channel)
			}
		}
	}
	// A pipeline that ends with an Interval open closes it as well as
	// stopping, so whichever of the two rows a channel has more of is its
	// count of pipeline ends.
	for channel, stopped := range stoppedIntervals {
		for timeline.events[eachPipelineEnd][channel] < stopped {
			count(eachPipelineEnd, channel)
		}
	}
	return timeline, nil
}

// fillWroteReturnPosition reads a node's log for channel's first filler span
// to close and reports whether it ended past both its own start and the anchor
// of the Interval in force when it closed (a span that closed where it opened
// wrote nothing, dev-1280): whether the fill wrote a position the returning feed
// also owns, which is the only media live-wins drops on sink (dev-913). A return
// that re-anchors on a boundary before the fill's next tick claims the
// position after the fill's last one, so its span closes at its anchor and
// nothing it sends is dropped.
func fillWroteReturnPosition(log, channel string) (bool, error) {
	var anchor, from time.Time
	for _, line := range strings.Split(log, "\n") {
		fields := timelineLine.FindStringSubmatch(strings.TrimRight(line, "\r"))
		if fields == nil || fields[2] != channel || (fields[5] != "interval.opened" && fields[5] != "filler.opened" && fields[5] != "filler.closed") {
			continue
		}
		payload, err := strconv.Unquote(fields[6])
		if err != nil {
			return false, fmt.Errorf("a timeline line did not unquote (%w): %s", err, line)
		}
		if fields[5] == "filler.opened" {
			var opened api.FillerOpened
			if err := json.Unmarshal([]byte(payload), &opened); err != nil {
				return false, fmt.Errorf("a filler.opened row did not parse (%w): %s", err, payload)
			}
			if from.IsZero() {
				from = opened.From // later rows of the span name tracks joining it
			}
			continue
		}
		if fields[5] == "interval.opened" {
			var opened api.IntervalOpened
			if err := json.Unmarshal([]byte(payload), &opened); err != nil {
				return false, fmt.Errorf("an interval.opened row did not parse (%w): %s", err, payload)
			}
			anchor = opened.Anchor.At
			continue
		}
		var closed api.FillerClosed
		if err := json.Unmarshal([]byte(payload), &closed); err != nil {
			return false, fmt.Errorf("a filler.closed row did not parse (%w): %s", err, payload)
		}
		if len(closed.Tracks) > 0 {
			continue // tracks leaving a span that stays open
		}
		if anchor.IsZero() {
			return false, fmt.Errorf("channel %s's filler span closed at %s under no Interval", channel, closed.To)
		}
		return closed.To.After(anchor) && closed.To.After(from), nil
	}
	return false, fmt.Errorf("channel %s closed no filler span", channel)
}

// size records the units one position of each of the Configuration's tracks
// holds: the grid's frame rate for video, and the sample rate the init states
// over the codec's samples a frame for audio. A part-unit rounds up, since a
// unit that starts inside a position is the position's.
//
// Audio counts one frame more: the frames whose span touches the position, not
// only those that start in it (dev-933). A video position starts on the IDR the
// anchor pins to d·N, but a feed's audio frames sit at its own phase against
// that IDR, so a cut at a boundary meets the audio frame that runs up to or
// across it as well as the position's own. An eRTMP return showed it: ffmpeg's
// first audio frame presents one frame (21 ms) ahead of its first IDR, lands in
// the position before the return's, and was discarded with the return's first
// position, 1 + 94 = 95 units at d = 2 s, 48 kHz. Traced on sink; packager read
// the same 95 where the return bound in a position the fill left open.
func (timeline discardTimeline) size(channel string, opened api.ConfigurationOpened) error {
	grid := opened.Grid
	if grid.SegmentDuration <= 0 || grid.Timescale <= 0 {
		return fmt.Errorf("channel %s: configuration %d has no grid to size a position by", channel, opened.ConfigID)
	}
	ceil := func(num, den int64) int64 { return (num + den - 1) / den }
	declared := map[api.TrackID]bool{}
	for _, track := range opened.Tracks {
		declared[track] = true
	}
	for _, init := range opened.Inits {
		if !declared[init.Track] {
			continue
		}
		var units int64
		if paramsets.KindOf(init.ParamSets) == paramsets.KindAudio {
			_, rate, _, err := paramsets.AudioCodecString(init.ParamSets)
			if err != nil {
				return fmt.Errorf("channel %s: track %s's init states no sample rate: %w", channel, init.Track, err)
			}
			// The frame sizes internal/slate synthesises silence in. Neither
			// init states its own: an AudioSpecificConfig without
			// frameLengthFlag is 1024, and a dec3 box carries no block count,
			// so E-AC-3 is assumed at slate's six blocks. A stream of fewer
			// blocks has more frames a position, and its bound would read low
			// (a red, not a pass).
			samples, known := slate.FrameSamples(init.ParamSets.Codec)
			if !known {
				return fmt.Errorf("channel %s: track %s's codec %s has no frame size", channel, init.Track, init.ParamSets.Codec)
			}
			units = ceil(grid.SegmentDuration*int64(rate), grid.Timescale*samples) + 1
		} else {
			if grid.FrameRate.Num <= 0 || grid.FrameRate.Den <= 0 {
				return fmt.Errorf("channel %s: configuration %d has no frame rate to size %s by", channel, opened.ConfigID, init.Track)
			}
			units = ceil(grid.SegmentDuration*grid.FrameRate.Num, grid.Timescale*grid.FrameRate.Den)
		}
		if timeline.positionUnits[channel] == nil {
			timeline.positionUnits[channel] = map[string]int64{}
		}
		timeline.positionUnits[channel][string(init.Track)] = max(timeline.positionUnits[channel][string(init.Track)], units)
	}
	return nil
}

// discardBoundFindings holds each discard edge against what its declarations
// bound and require, on the events of the node's timeline. An edge with no
// declaration is the sweep's other arm's (held at zero); one declaration of an
// edge with no event leaves its size unchecked. notes are what passed, for the
// lane's log.
func discardBoundFindings(values map[string]float64, timeline discardTimeline, declarations []quietDeclaration) (findings, notes []string) {
	for _, edge := range discardEdges {
		events, bounded := map[discardEvent]int64{}, true
		var required []quietDeclaration
		declared := false
		for _, declaration := range declarations {
			if declaration.match != discards(edge) {
				continue
			}
			declared = true
			if declaration.per == "" {
				bounded = false
				continue
			}
			events[declaration.per] = max(events[declaration.per], positionsPer[declaration.per])
			if declaration.required {
				required = append(required, declaration)
			}
		}
		if !declared {
			continue
		}
		for _, declaration := range required {
			// A requirement whose event never happened held nothing, and a
			// lane declares one because its event discards every time it happens, so a
			// run without the event is a finding rather than a pass at zero (dev-955).
			if len(timeline.events[declaration.per]) == 0 {
				findings = append(findings, fmt.Sprintf("%s: this scenario requires the %s edge to move at each %s, "+
					"and no %s is on the node's timeline, so the requirement held nothing: %s", discards(edge), edge,
					declaration.per, declaration.per, declaration.reason))
				continue
			}
			channels := make([]string, 0, len(timeline.events[declaration.per]))
			for channel := range timeline.events[declaration.per] {
				channels = append(channels, channel)
			}
			sort.Strings(channels)
			for _, channel := range channels {
				happened := timeline.events[declaration.per][channel]
				total, present := droppedOn(values, channel, edge)
				switch {
				case !present:
					findings = append(findings, fmt.Sprintf("%s: channel %s exports no series on the %s edge, which this "+
						"scenario requires to move at each %s (%d on its timeline)", discards(edge), channel, edge, declaration.per, happened))
				case total == 0:
					findings = append(findings, fmt.Sprintf("%s: channel %s's %s edge did not move, and this scenario "+
						"requires it to at each %s (%d on its timeline): %s", discards(edge), channel, edge, declaration.per,
						happened, declaration.reason))
				default:
					notes = append(notes, fmt.Sprintf("%s: channel %s moved %v, required at each %s (%d on its timeline)",
						discards(edge), channel, total, declaration.per, happened))
				}
			}
		}
		if !bounded {
			continue
		}
		names := make([]string, 0, len(values))
		for name := range values {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			fields := discardSeries.FindStringSubmatch(name)
			if fields == nil || fields[2] != edge {
				continue
			}
			channel, track, value := fields[1], fields[3], values[name]
			units, sized := timeline.positionUnits[channel][track]
			if !sized {
				findings = append(findings, fmt.Sprintf("%s = %v: no Configuration on the timeline sizes a position of "+
					"track %s, so its bound cannot be read", name, value, track))
				continue
			}
			var bound int64
			var terms []string
			for _, event := range []discardEvent{eachReturn, eachReanchor, eachPartialGOP, eachPipelineEnd, eachSwitch} {
				if events[event] == 0 {
					continue
				}
				happened := int64(timeline.events[event][channel])
				bound += happened * events[event] * units
				terms = append(terms, fmt.Sprintf("%d %s(s) × %d position(s) × %d units", happened, event, events[event], units))
			}
			if value > float64(bound) {
				findings = append(findings, fmt.Sprintf("%s = %v, over its bound of %d (%s): the edge discarded more "+
					"than the events on its timeline account for", name, value, bound, strings.Join(terms, " + ")))
				continue
			}
			notes = append(notes, fmt.Sprintf("%s = %v, within its bound of %d (%s)", name, value, bound, strings.Join(terms, " + ")))
		}
	}
	return findings, notes
}

// reanchorsFamily is held per channel, summed over cause, against the
// scenario's expectsReanchors: one re-anchor at each of the lane's own events,
// which the lane counts (dev-1674).
const reanchorsFamily = "open_origin_reanchors_total"

var channelLabel = regexp.MustCompile(`channel="([^"]+)"`)

// reanchorFindings holds each channel's re-anchors against its declaration.
func reanchorFindings(values map[string]float64, declarations []quietDeclaration) (findings, notes []string) {
	counts := map[string]float64{}
	for series, value := range values {
		if m := channelLabel.FindStringSubmatch(series); m != nil && strings.HasPrefix(series, reanchorsFamily+"{") {
			counts[m[1]] += value
		}
	}
	for _, channel := range slices.Sorted(maps.Keys(counts)) {
		count := counts[channel]
		declaration, declared := declarationFor(declarations, reanchorsFamily+":"+channel)
		reading, bound := fmt.Sprintf("%s on channel %s = %v", reanchorsFamily, channel, count), float64(declaration.times)
		switch {
		case !declared && count > 0:
			findings = append(findings, reading+", and nothing declared it (runbook A18)")
		case !declared:
		case declaration.per != "" && count > bound:
			findings = append(findings, fmt.Sprintf("%s, over its bound of one a %s: %s", reading, declaration.per, declaration.reason))
		case declaration.required && count < bound:
			findings = append(findings, fmt.Sprintf("%s, under the one a %s it requires: %s", reading, declaration.per, declaration.reason))
		default:
			notes = append(notes, fmt.Sprintf("%s, declared by this scenario: %s", reading, declaration.reason))
		}
	}
	return findings, notes
}

// failedLifecycle is the ERROR line a channel's terminal failure logs
// (hub.TraceEvent.Fatal), which the sweep's lifecycle arm reads (dev-1674).
var failedLifecycle = regexp.MustCompile(`(?m)^.*msg="channel trace" .*channel=(\S+) kind=lifecycle detail="?failed.*$`)
