//go:build live

package live

import (
	"bytes"
	"fmt"
	"maps"
	"math"
	"net"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

// Concern: two nodes fed by the same two-encoder ladder serve an identical
// reference rendition (#1452).

// TestTwoNodesFedByATwoEncoderLadderServeAnIdenticalReferenceRendition is
// #1452: two nodes, each running the two-encoder ladder's channel (#1255), fed
// by the same two encoders. Each leg's datagrams are copied to both nodes, so
// the legs share one clock and both nodes read the same bytes, each copy
// through that node's own tap and input socket.
//
// #1260's input contract, as the user decided on 2026-10-28: two-node byte
// identity holds for one encoder (TestTwoNodesFedByOneEncoderServeByteIdenticalSegments)
// and, for a multi-encoder ladder, only on the reference rendition. The
// channel's map is the reference's alone (#1262, decision O1), so v1080, the
// first declared video, and a-main, the audio its encoder carries, are
// asserted byte-identical on both nodes over the window: the same keys listed
// on both (edges trimmed, as runTwoNodeIdentity does), the same init and the
// same bytes at each, and a position served on one node only fails too.
// a-main is placed from its own PTS on the reference's map, so lo's arrival
// order reaches it only where it reaches v1080 as well (the user's decision of
// 2026-10-28 on #1452, from review r1 of PR #1453).
//
// This is the reference-identity lane. It does not measure #1449's order
// dependence (law 6), where the sibling is placed differently depending on how
// its units fall among the reference's. That needs the map to move while lo's
// keyframe of the same instant is within a frame of hi's IDR, and here neither
// happens: hi is unjittered, so the reference never re-anchors, and lo is held
// back until both nodes place hi's video, 0.6 to 1.9 s behind it (#1448's rig). v540
// is compared and each difference logged, not asserted, and its count is
// expected to be 0. A sibling difference that refuses or drops a unit, as all
// 165 of #1449 review r3's were, would fail the teardown sweep rather than be
// logged. The arm that makes the sibling's arrival order differ between the
// nodes is the next lane (#1454).
//
// The legs are TestALegOutsideTheBandIsAlarmedNotArbitrated's inside the band:
// hi unjittered and carrying the audio, lo 30 ms late jittering ±1 ms, held
// back until the channel places hi's video. Positions are compared from the first one
// after both nodes are LIVE on every track, so each node's start (slate, then
// hi, then lo joining) is not in the claim.
func TestTwoNodesFedByATwoEncoderLadderServeAnIdenticalReferenceRendition(t *testing.T) {
	t.Parallel()
	twoNodeLadder(t, func(left, right *Harness) {
		left.startLadderHiThenLoOnEach(nil, ladderLeg{input: "hi", size: "640x360", audio: true},
			ladderLeg{input: "lo", size: "320x180", offset: 30 * time.Millisecond, jitter: 1, seed: 1106}, right)
	}, nil)
}

// twoNodeLadder is the two-node ladder's comparison: two nodes running the
// ladder's channel, legs started by start, compared from the first position
// after both are LIVE on every track. v1080 and a-main are asserted
// byte-identical over the window and v540's differences logged with their
// cause. before runs once the window is compared, with both nodes and both legs
// still up and neither node swept.
func twoNodeLadder(t *testing.T, start func(left, right *Harness), before func(nodes map[string]*Harness)) {
	t.Helper()
	const (
		channel   = "twoencoders"
		reference = "v1080"
		positions = 25 // positions of each asserted track compared on both nodes: 50 s of media
	)
	tracks := []string{reference, "v540", "a-main"}
	asserted := map[string]bool{reference: true, "a-main": true}
	left := newHarnessFromBody(t, channel, []byte(twoLegLadderDocument), feedChoice{coldStart: true})
	right := newHarnessFromBody(t, channel, []byte(twoLegLadderDocument), feedChoice{coldStart: true})
	nodes := map[string]*Harness{"left": left, "right": right}
	start(left, right)
	floor := int64(-1)
	for name, h := range nodes {
		waitForLiveChannel(t, h, channel, tracks...)
		for _, track := range tracks {
			listed, _, err := channelPositions(h, channel, track)
			if err != nil {
				t.Fatalf("the %s node's %s playlist: %v", name, track, err)
			}
			for _, position := range listed {
				floor = max(floor, position.Number)
			}
		}
	}
	t.Logf("both nodes LIVE on %v; comparing positions above %d", tracks, floor)

	differ := map[string][]string{}   // per track, each differing key
	compared := map[segmentKey]bool{} // every key compared, identical or not
	// seen is each node's listed keys of the asserted tracks, for assertKeySetsAgree.
	seen := map[string]map[segmentKey]string{"left": {}, "right": {}}
	// pair fetches one segment from both nodes. It reports why the two differ,
	// a 404 on one node only included, and false when there is nothing to
	// compare: a GET this harness could not complete, or a position that rolled
	// out of both windows between the playlist read and the fetch.
	pair := func(what, leftURI, rightURI string) (string, bool) {
		var bodies [2][]byte
		var statuses [2]int
		for i, side := range []struct {
			h   *Harness
			uri string
		}{{left, leftURI}, {right, rightURI}} {
			body, status, err := side.h.get(side.h.public, side.uri)
			if err != nil {
				t.Logf("GET %s: %v (not compared)", side.uri, err)
				return "", false
			}
			if status != 200 && status != 404 {
				t.Fatalf("GET %s = %d", side.uri, status)
			}
			bodies[i], statuses[i] = body, status
		}
		switch {
		case statuses[0] == 404 && statuses[1] == 404:
			return "", false
		case statuses[0] != statuses[1]:
			return fmt.Sprintf("its %s is served on one node only (left %d, right %d)", what, statuses[0], statuses[1]), true
		case !bytes.Equal(bodies[0], bodies[1]):
			return fmt.Sprintf("its %s differs: %d bytes on the left, %d on the right, first difference at byte %d\nleft:\n%s\nright:\n%s",
				what, len(bodies[0]), len(bodies[1]), firstDifference(bodies[0], bodies[1]), boxTree(bodies[0]), boxTree(bodies[1])), true
		}
		return "", true
	}
	deadline := time.Now().Add(positions*2*time.Second + time.Minute)
	for misses := 0; ; time.Sleep(2 * time.Second) {
		listed := map[string]map[string][]Position{}
		for name, h := range nodes {
			listed[name] = map[string][]Position{}
			for _, track := range tracks {
				found, _, err := channelPositions(h, channel, track)
				if err != nil {
					// A playlist this harness could not read is not the nodes
					// disagreeing; only a run of them is (runTwoNodeIdentity's rule).
					if misses++; misses >= 10 {
						t.Fatalf("ten consecutive rounds could not read both nodes' playlists; the last: the %s node's %s: %v", name, track, err)
					}
					listed = nil
					break
				}
				listed[name][track] = found
			}
			if listed == nil {
				break
			}
		}
		if listed != nil {
			misses = 0
			for _, track := range tracks {
				if asserted[track] {
					for name, found := range listed {
						for _, position := range found[track] {
							if position.Number > floor {
								seen[name][segmentKey{configID: configIDOf(t, position.URI), track: track, number: position.Number}] = position.URI
							}
						}
					}
				}
				leftSide, rightSide := listed["left"][track], listed["right"][track]
				byLeft, byRight := byNumber(leftSide), byNumber(rightSide)
				for _, number := range sharedPositions(leftSide, rightSide) {
					if number <= floor {
						continue
					}
					l, r := byLeft[number], byRight[number]
					key := segmentKey{configID: configIDOf(t, l.URI), track: track, number: number}
					if compared[key] {
						continue
					}
					why := ""
					switch rightConfig := configIDOf(t, r.URI); {
					case key.configID != rightConfig:
						why = "under Configuration " + rightConfig + " on the right"
					case l.Gap != r.Gap:
						why = fmt.Sprintf("a gap on one node only (left %t, right %t)", l.Gap, r.Gap)
					default:
						ok := true
						if l.Init != "" && r.Init != "" {
							why, ok = pair("init", l.Init, r.Init)
						}
						if ok && why == "" {
							why, ok = pair("media segment", l.URI, r.URI)
						}
						if !ok {
							continue
						}
					}
					compared[key] = true
					if why == "" {
						continue
					}
					if asserted[track] {
						t.Fatalf("%s, from the reference encoder, is NOT byte-identical on the two nodes: %s. The channel's map is "+
							"the reference's alone (#1262) and both nodes read the same bytes from the same encoders", key, why)
					}
					differ[track] = append(differ[track], key.String())
					t.Logf("measured, not asserted (#1452): %s differs on the two nodes, %s: %s", key, siblingCause(left, right, l, r), why)
				}
			}
		}
		// Every asserted track, not the reference alone: a track whose GETs
		// keep failing, or that is a gap on both nodes, is compared never.
		short := ""
		for track := range asserted {
			done := 0
			for key := range compared {
				if key.track == track {
					done++
				}
			}
			if done < positions {
				short = fmt.Sprintf("%s (%d)", track, done)
			}
		}
		if short == "" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("by the deadline fewer than %d positions of %s were compared on both nodes", positions, short)
		}
	}

	// The two nodes' playlists are read moments apart, so in the last round a
	// boundary can fall between the reads and one node's newest key be the
	// other's newest but one. assertKeySetsAgree trims each node's own newest,
	// so keys above the lower of the two are dropped first.
	for track := range asserted {
		newest := map[string]int64{}
		for name, keys := range seen {
			for key := range keys {
				if key.track == track {
					newest[name] = max(newest[name], key.number)
				}
			}
		}
		for _, keys := range seen {
			for key := range keys {
				if key.track == track && key.number > min(newest["left"], newest["right"]) {
					delete(keys, key)
				}
			}
		}
	}
	assertKeySetsAgree(t, seen)
	if before != nil {
		before(nodes)
	}

	// Both nodes are closed here, the right first: each still has both legs
	// while it is swept, which the cleanups' order (the lo encoder's first)
	// would not give the second.
	right.Close()
	left.Close()

	for _, track := range tracks {
		total := 0
		for key := range compared {
			if key.track == track {
				total++
			}
		}
		sort.Strings(differ[track])
		t.Logf("%s: %d of %d positions differ on the two nodes %v", track, len(differ[track]), total, differ[track])
	}
}

// TestTwoNodesFedByATwoEncoderLadderInOpposingArrivalOrdersServeAnIdenticalReferenceRendition
// is #1454: the two-node ladder with the sibling's arrival order flipped
// between the nodes, so the arm reaches #1449's order dependence (law 6) that
// the reference-identity lane above cannot. It changes three things together
// (review r1 (b) of PR #1453):
//
//   - Both legs start together, from one ffmpeg with an output each, so frame
//     k of each leaves the process together and no exec race is between them.
//   - hi jitters ±1 ms on seed 1262, TestALegOutsideTheBandIsAlarmedNotArbitrated's
//     reference, so the reference moves the map now and then by itself (at its
//     keyframes 10, 14, 22, 24 and 44 s in there; #1101, and #1450's fix).
//   - The copier holds every hi datagram half a frame to both nodes, and every
//     lo datagram a whole frame to the right node only. On the left, lo's
//     keyframe of each instant then arrives about half a frame ahead of hi's
//     IDR, and on the right about half a frame behind, for any spread between
//     the legs under half a frame. hi's copies are held alike, so every
//     arrival-snapped anchor and every judgement of the reference reads the same
//     arrivals on both nodes.
//
// lo is a quarter frame late, inside the band (a frame late, half a frame
// early) and clear of its edges and of ±1 ms on each leg. #1451's early first
// keyframe, which lost its GOP below the channel's first Interval, is placed at
// the anchor since #1938; what stays of that class is a lone mid-stream early
// step with no anchor.
// The offset moves lo's PTS and not when ffmpeg writes it, so it is not in the
// arrival order.
//
// The flip is this arm's precondition, measured and asserted: the copier
// records when it read each leg's keyframes and when it sent each on to each
// node, and at least one instant must have lo's keyframe ahead of hi's on one
// node and behind it on the other, or a run with no sibling difference would
// say nothing. The legs' spread as the copier read them is logged, the premise
// the holds rest on.
//
// The reference rendition is asserted as in the lane above. The sibling's
// differing positions are logged with their cause: placed differently, or lost
// on one node, refused or dropped, which each node's v540 counters split at the
// end. So the teardown sweep does not fail a refused- or drop-shaped sibling
// difference, the arm declares those counters and the WARN lines each shape
// writes (the band's leaving it, the packager's refusing a settled position).
// The declarations are a family's and a line's, not a track's, so the arm holds
// v1080's and a-main's series and lines at zero on both nodes itself: the
// sweep, run without the declarations, on the reference's findings alone. It
// runs with both legs up, just before the nodes are swept, so what the reference
// loses in the seconds until each node's own sweep is permitted by the
// declarations and not held.
func TestTwoNodesFedByATwoEncoderLadderInOpposingArrivalOrdersServeAnIdenticalReferenceRendition(t *testing.T) {
	t.Parallel()
	const frame = 40 * time.Millisecond // the ladder's 25 fps
	var copiers map[string]*ladderCopier
	twoNodeLadder(t, func(left, right *Harness) {
		// Each declaration permits every track's series or line; the
		// reference's are held at zero by the lane itself, below.
		const held = "; it permits every track's, and the lane holds the reference's at zero itself (#1454)"
		for _, h := range []*Harness{left, right} {
			h.expectsCounterToMove("fluxpackr_units_unanchorable_total", "the sibling's units are refused on one "+
				"node and not the other where its keyframe falls on the other side of the reference's IDR (#1449)"+held)
			for _, edge := range []string{"timing", "timing-reanchor", "packager"} {
				h.expectsDiscards(edge, "the sibling's units are dropped on one node and not the other where its "+
					"keyframe falls on the other side of the reference's IDR (#1449)"+held)
			}
			h.expectsReanchors("twoencoders", 0, "judged jump on hi", anyAmount, jitterReanchors+": hi is sent with "+
				"jitter 1 on seed 1262, which re-anchored each node 5 times, at hi's keyframes 10, 14, 22, 24 and 44 s, in "+
				"the run that first counted it (#1890, #1674's sweep)")
			h.expectsWarning(outOfBandWarning, "the band refuses the sibling's media once its keyframes stop "+
				"opening their positions, and says so once (#1262), the refused shape of #1449"+held)
			h.expectsWarning(settledRefusalWarning, "the packager refuses a sibling unit for a position already "+
				"settled, once per position (#869), a dropped shape of #1449"+held)
		}
		copiers = left.startLadderLegsOnEach(map[string][]time.Duration{"hi": {frame / 2, frame / 2}, "lo": {0, frame}},
			[]ladderLeg{{input: "hi", size: "640x360", audio: true, jitter: 1, seed: 1262},
				{input: "lo", size: "320x180", offset: frame / 4, jitter: 1, seed: 1106}}, right)
	}, func(nodes map[string]*Harness) {
		spread := func(lead map[int64]time.Duration) string {
			if len(lead) == 0 {
				return "no keyframe paired"
			}
			ahead, low, high := 0, time.Duration(math.MaxInt64), time.Duration(math.MinInt64)
			for _, d := range lead {
				low, high = min(low, d), max(high, d)
				if d < 0 {
					ahead++
				}
			}
			return fmt.Sprintf("lo's keyframe %s to %s after hi's, ahead at %d of %d instants", low, high, ahead, len(lead))
		}
		hi, lo := copiers["hi"], copiers["lo"]
		t.Logf("the legs as the copier read them: %s", spread(keyframeLead(hi.at(hi.read), lo.at(lo.read), frame)))
		sent := map[string]map[int64]time.Duration{}
		for i, name := range []string{"left", "right"} {
			sent[name] = keyframeLead(hi.at(hi.sent[i]), lo.at(lo.sent[i]), frame)
			t.Logf("the legs as sent to the %s node: %s", name, spread(sent[name]))
		}
		flipped, both := 0, 0
		for pts, l := range sent["left"] {
			if r, ok := sent["right"][pts]; ok {
				both++
				if (l < 0) != (r < 0) {
					flipped++
				}
			}
		}
		t.Logf("lo's keyframe arrived on opposite sides of hi's IDR on the two nodes at %d of %d instants", flipped, both)
		if flipped == 0 {
			t.Errorf("lo's keyframe never arrived on opposite sides of hi's IDR on the two nodes (%d instants): the arm "+
				"did not flip the sibling's order, so its differences say nothing about #1449", both)
		}
		for _, name := range []string{"left", "right"} {
			h := nodes[name]
			counters, warnings := h.movingCounters, h.allowedWarnings
			h.movingCounters, h.allowedWarnings = nil, nil
			for _, finding := range append(h.unquietCounters(), h.unexpectedWarnings()...) {
				if referenceTrack.MatchString(finding) {
					t.Errorf("the %s node: %s. The arm's declarations are for the sibling; the reference rendition "+
						"is held to losing nothing", name, finding)
				}
			}
			h.movingCounters, h.allowedWarnings = counters, warnings
			body, err := h.metrics()
			if err != nil {
				t.Fatalf("the %s node's metrics: %v", name, err)
			}
			values := ParseMetrics(body)
			var lost []string
			for series, value := range values {
				family, _, _ := strings.Cut(series, "{")
				if value != 0 && strings.Contains(series, `track="v540"`) && slices.Contains(quietCounters, family) {
					lost = append(lost, fmt.Sprintf("%s = %v", series, value))
				}
			}
			sort.Strings(lost)
			t.Logf("the %s node re-anchored %v times; v540 refused or dropped there: %v", name, reanchorsOf(values, "twoencoders"), lost)
		}
	})
}

// TestTwoNodesWhoseArrivalsStraddleABoundaryAnchorExactlyOneSegmentApart is
// ADR-0002's straddle (#1479 gap 19): two nodes anchoring on arrival time
// agree unless their arrival of the same anchoring IDR falls either side of a
// grid boundary, and then they differ by exactly one segment for the life of
// the anchor, which fluxpackr_channel_anchor_nondeterministic = 1 says. The
// copier holds every datagram of both legs to the right node by d, the
// channel's segment duration, so its arrival of each IDR is the left's plus d
// and floor((a+d)/d) is floor(a/d)+1 wherever a falls: the straddle is the
// rig's, not chance's, for an exact hold. A hold under d straddles only when a
// falls within it of the next boundary. The copier's wake-up and the loopback
// add an error ε to the hold, and an anchor then lands at an offset of 0 or 2
// instead of 1 with probability about |ε|/d (about 0.05 % at 1 ms, d = 2 s):
// a hold of d is the best a rig can do without knowing a.
//
// Both nodes export the gauge at 1 under source="arrival-time", and open the
// same Intervals on the same anchoring PTS, the right's pinned one segment
// after the left's, once both are LIVE and again ten positions later, so the
// offset persists rather than settles. The legs are the reference-identity
// lane's: hi unjittered, so the reference does not re-anchor, and lo 30 ms late
// jittering ±1 ms, held back until both nodes place hi. Bytes are not compared:
// tfdt is d·N (TIME-3), so the same media differs by d in tfdt on the two nodes.
func TestTwoNodesWhoseArrivalsStraddleABoundaryAnchorExactlyOneSegmentApart(t *testing.T) {
	t.Parallel()
	const (
		channel   = "twoencoders"
		d         = 2 * time.Second // twoLegLadderDocument's segmentDuration
		positions = 10              // positions the offset is held over: 20 s of media
	)
	tracks := []string{"v1080", "v540", "a-main"}
	left := newHarnessFromBody(t, channel, []byte(twoLegLadderDocument), feedChoice{coldStart: true})
	right := newHarnessFromBody(t, channel, []byte(twoLegLadderDocument), feedChoice{coldStart: true})
	nodes := map[string]*Harness{"left": left, "right": right}
	holds := map[string][]time.Duration{"hi": {0, d}, "lo": {0, d}}
	left.startLadderHiThenLoOnEach(holds, ladderLeg{input: "hi", size: "640x360", audio: true},
		ladderLeg{input: "lo", size: "320x180", offset: 30 * time.Millisecond, jitter: 1, seed: 1106}, right)

	newest := func(h *Harness) (int64, string, error) {
		listed, body, err := channelPositions(h, channel, "v1080")
		number := int64(-1)
		for _, position := range listed {
			number = max(number, position.Number)
		}
		return number, body, err
	}
	gauge := fmt.Sprintf(`fluxpackr_channel_anchor_nondeterministic{channel=%q,source="arrival-time"}`, channel)
	oneApart := func(when string) {
		for name, h := range nodes {
			if value, present, body, err := h.metric(gauge); err != nil || !present || value != 1 {
				t.Errorf("%s, the %s node exports %s present=%t value=%v (err %v), want 1\n%s",
					when, name, gauge, present, value, err, body)
			}
		}
		l, r := openedIntervals(t, left, channel), openedIntervals(t, right, channel)
		if len(l) == 0 || len(l) != len(r) {
			t.Fatalf("%s, the left node opened %d Intervals and the right %d, want the same number, one at least", when, len(l), len(r))
		}
		for i := range l {
			la, ra := l[i].Anchor, r[i].Anchor
			if ra.PTS != la.PTS || gridPositionAt(ra.At, d)-gridPositionAt(la.At, d) != 1 {
				t.Errorf("%s, Interval %d is anchored at PTS %d on position %d on the left and PTS %d on position %d "+
					"on the right, want the same PTS one position later on the right", when, i,
					la.PTS, gridPositionAt(la.At, d), ra.PTS, gridPositionAt(ra.At, d))
			}
		}
	}

	floors := map[string]int64{}
	for name, h := range nodes {
		waitForLiveChannel(t, h, channel, tracks...)
		floor, _, err := newest(h)
		if err != nil {
			t.Fatalf("the %s node's v1080 playlist: %v", name, err)
		}
		floors[name] = floor
	}
	oneApart("once both are LIVE")
	for name, h := range nodes {
		want := floors[name] + positions
		h.WaitFor(4*positions*d, fmt.Sprintf("the %s node listing v1080 position %d", name, want), func() (bool, string, error) {
			number, body, err := newest(h)
			if err != nil {
				return false, err.Error(), nil
			}
			return number >= want, body, nil
		})
	}
	oneApart(fmt.Sprintf("%d positions later", positions))
}

// settledRefusalWarning is the WARN line the packager writes once per position
// when it refuses a unit for a position already settled (#869).
const settledRefusalWarning = "packager: refusing a unit for a position already settled"

// referenceTrack matches a sweep finding that names the reference rendition's
// tracks, as a series label (track="v1080") or a log field (track=v1080).
var referenceTrack = regexp.MustCompile(`track="?(v1080|a-main)\b`)

// siblingCause is why a sibling position differs between the nodes, read from
// its samples: placed differently where both hold as many, and lost on the node
// with fewer, refused or dropped, which that node's counters split.
func siblingCause(left, right *Harness, l, r Position) string {
	var samples [2]int
	for i, side := range []struct {
		h        *Harness
		position Position
	}{{left, l}, {right, r}} {
		if side.position.Gap {
			continue // a gap holds none
		}
		body, status, err := side.h.get(side.h.public, side.position.URI)
		if err != nil || status != 200 {
			return fmt.Sprintf("cause not read (GET %s = %d, %v)", side.position.URI, status, err)
		}
		if samples[i], err = samplesInSegment(body); err != nil {
			return fmt.Sprintf("cause not read (%s: %v)", side.position.URI, err)
		}
	}
	switch {
	case samples[0] == samples[1]:
		return fmt.Sprintf("placed differently, %d samples on each", samples[0])
	case samples[0] < samples[1]:
		return fmt.Sprintf("lost on the left, %d samples against %d: refused or dropped", samples[0], samples[1])
	}
	return fmt.Sprintf("lost on the right, %d samples against %d: refused or dropped", samples[1], samples[0])
}

// ladderCopier is one leg's copier's record, by each video keyframe's PTS.
type ladderCopier struct {
	mu   sync.Mutex
	read map[int64]time.Time   // when the copier read each keyframe
	sent []map[int64]time.Time // per node, h first, when the copier sent each keyframe on
}

// at is a copy of one of the copier's records.
func (c *ladderCopier) at(record map[int64]time.Time) map[int64]time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return maps.Clone(record)
}

// startLadderLegsOnEach starts the legs from one encoder, owned by h, and sends
// every datagram each leg writes to that leg's port on h and on each other
// harness, held by holds[leg] for each node in that order (none where it gives
// none). Each node's copies go out in order from their own goroutine, so a hold
// to one node does not delay another's, and each then passes its own node's tap
// to its own node's input.
func (h *Harness) startLadderLegsOnEach(holds map[string][]time.Duration, legs []ladderLeg, others ...*Harness) map[string]*ladderCopier {
	h.t.Helper()
	return h.copyLadderLegsToEach(holds, legs, others, func() { h.startLadderEncoder(legs...) })
}

// startLadderHiThenLoOnEach is startLadderLegsOnEach for hi and lo from two
// senders, started together, with nothing of lo passed to any node until every
// node has placed hi's video, so each anchors on hi whichever sender encodes
// first (#1390). Started one after the other, the start-ups added up on the
// node's clock: hi's, each node's placement of hi, then lo's. A cold ffmpeg
// takes 1 to 3.5 s on a loaded Mac, and the right node's holds add to the sum,
// so it overran the node's start grace, which fails a strict channel's
// declared input that has sent nothing (#2127, as #2126 found for
// startLadderHiThenLo). Together, the grace holds the longer start-up and the
// placements. lo's sender writes through startHeldLeg's relay into lo's
// copier, which applies its holds to each datagram as the relay passes it on,
// so lo is held once for every node alike and keeps the same hold between
// them.
//
// The placement is waited for only as long as lo can still arrive from the
// call: the start grace less lo's longest hold. The left node starts before
// the right, by the right's start-up, so its grace is the binding one and a
// release in that margin fails at the node and not here.
func (h *Harness) startLadderHiThenLoOnEach(holds map[string][]time.Duration, hi, lo ladderLeg, others ...*Harness) map[string]*ladderCopier {
	h.t.Helper()
	began := time.Now()
	copiers := h.copyLadderLegsToEach(holds, []ladderLeg{hi}, others, func() { h.startLadderProcess(hi) })
	var sender *Process
	var release func()
	maps.Copy(copiers, h.copyLadderLegsToEach(holds, []ladderLeg{lo}, others, func() { sender, release = h.startHeldLeg(lo) }))
	bound := ladderStartGrace - slices.Max(append([]time.Duration{0}, holds[lo.input]...))
	for i, node := range append([]*Harness{h}, others...) {
		node.WaitFor(bound-time.Since(began), fmt.Sprintf("node %d placing the hi leg's video inside the start grace, so it anchored on hi", i), func() (bool, string, error) {
			body, err := node.metrics()
			if err != nil {
				return false, err.Error(), nil
			}
			_, placed := ParseMetrics(body)[`fluxpackr_ingest_clock_skew_seconds{channel="twoencoders",track="v1080"}`]
			return placed, string(body), nil
		})
	}
	release()
	h.waitForLadderProcess(sender, lo.input)
	return copiers
}

// copyLadderLegsToEach is startLadderLegsOnEach's copiers for legs, then start,
// which starts the sender that writes to them.
func (h *Harness) copyLadderLegsToEach(holds map[string][]time.Duration, legs []ladderLeg, others []*Harness, start func()) map[string]*ladderCopier {
	h.t.Helper()
	type datagram struct {
		body []byte
		read time.Time
		pts  int64
		key  bool
	}
	copiers := map[string]*ladderCopier{}
	for _, leg := range legs {
		socket, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.ParseIP("127.0.0.1")})
		if err != nil {
			h.t.Fatal(err)
		}
		h.t.Cleanup(func() { _ = socket.Close() })
		copier := &ladderCopier{read: map[int64]time.Time{}}
		var queues []chan datagram
		for i, node := range append([]*Harness{h}, others...) {
			target := &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: node.ladderLegPort(leg.input)}
			hold := time.Duration(0)
			if i < len(holds[leg.input]) {
				hold = holds[leg.input][i]
			}
			sent := map[int64]time.Time{}
			copier.sent = append(copier.sent, sent)
			queue := make(chan datagram, 1<<12)
			queues = append(queues, queue)
			go func() {
				for d := range queue {
					time.Sleep(time.Until(d.read.Add(hold)))
					_, _ = socket.WriteToUDP(d.body, target)
					if d.key {
						copier.mu.Lock()
						sent[d.pts] = time.Now()
						copier.mu.Unlock()
					}
				}
			}()
		}
		go func() {
			defer func() {
				for _, queue := range queues {
					close(queue)
				}
			}()
			buffer := make([]byte, 64<<10)
			for {
				n, err := socket.Read(buffer)
				if err != nil {
					return
				}
				d := datagram{body: bytes.Clone(buffer[:n]), read: time.Now()}
				if d.pts, d.key = videoKeyframePTS(d.body); d.key {
					copier.mu.Lock()
					copier.read[d.pts] = d.read
					copier.mu.Unlock()
				}
				for _, queue := range queues {
					queue <- d
				}
			}
		}()
		// The sender writes to h's port for its leg, so that port stands as the
		// copier's for the one call, as newFlipRelay does with the matrix's.
		// Restored by defer, so a failed start still leaves Close's port check on
		// the tap's port and not the copier's.
		relay := h.ladderLegRelay(leg.input)
		defer func(saved int) { *relay = saved }(*relay)
		*relay = socket.LocalAddr().(*net.UDPAddr).Port
		copiers[leg.input] = copier
		h.t.Logf("ladder leg %s copied to %d node(s), held %v", leg.input, len(queues), holds[leg.input])
	}
	start()
	return copiers
}

// videoKeyframePTS is the PTS of the video keyframe a datagram starts, if it
// starts one: a PES whose first packet carries the random access indicator,
// which ffmpeg's muxer sets on each keyframe.
func videoKeyframePTS(datagram []byte) (int64, bool) {
	for at := 0; at+188 <= len(datagram); at += 188 {
		packet := datagram[at : at+188]
		if packet[3]&0x20 == 0 || packet[4] == 0 || packet[5]&0x40 == 0 {
			continue
		}
		if observation, ok := mediaPESPTS(packet); ok && observation.Kind == "video" {
			return int64(observation.PTS90k), true
		}
	}
	return 0, false
}

// keyframeLead pairs each of hi's keyframes with lo's of the same frame, the
// one within half a frame of its PTS, and gives how long after hi's each of
// lo's came, by hi's PTS: negative where lo's came first.
func keyframeLead(hi, lo map[int64]time.Time, frame time.Duration) map[int64]time.Duration {
	half := int64(frame/2) * 90000 / int64(time.Second)
	lead := map[int64]time.Duration{}
	for t, hiAt := range hi {
		for p, loAt := range lo {
			if p-t > -half && p-t < half {
				lead[t] = loAt.Sub(hiAt)
			}
		}
	}
	return lead
}
