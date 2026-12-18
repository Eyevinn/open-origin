//go:build live

package live

import (
	"fmt"
	"regexp"
	"strings"
	"testing"
	"time"
)

// Concern: a leg outside the band is alarmed, not arbitrated (#1262 criteria 3
// and 4), on a real two-rendition feed.

// outOfBandWarning is the WARN line the timing stage writes once when a leg
// other than the reference leaves the band (#1262).
const outOfBandWarning = "a rendition's keyframes do not open the positions the channel's map gives them"

// outOfBandLine is that line for one track, and when the node wrote it.
func outOfBandLine(track string) *regexp.Regexp {
	return regexp.MustCompile(`(?m)^time=(\S+) level=WARN .*` + regexp.QuoteMeta(outOfBandWarning) + `.* track=` + regexp.QuoteMeta(track) + `\b.*$`)
}

// TestALegOutsideTheBandIsAlarmedNotArbitrated is #1262's criteria 3 and 4 on
// the two-encoder ladder (#1255): hi, the channel's reference video (v1080,
// the first declared), and lo, another encoder stamping its own timeline,
// each jittering ±1 ms on its own seed. A reference stamped ±1 ms on a
// millisecond clock moves the map now and then by itself (the cut rule's
// judgement on one frame, #1101; on seed 1262 at its keyframes 10, 14, 22,
// 24 and 44 s in).
//
// This lane reaches #1450's mechanism, a leg released from the hold past the
// band after the reference moves the map, only now and then (#1449's run at
// c41bed7c did), so it does not prove that fix; the timing stage's unit rows
// do. lo arrives a lag after the instant its units map to that no re-anchor
// changes: its start after hi's, plus how far into its position hi's
// anchoring keyframe arrived, which a re-anchor on hi's own jitter keeps. The
// bypass needs about 3 s of it (the lane's own streams replayed through the
// stage). A lo that late from its start was held from its first unit, its
// parameter sets read as a run only the reference may act on, against the
// strict start's ten seconds: lo started 4.2 s behind hi failed the channel in
// every outside arm. With nothing placed it now goes on hi's map at once
// while it is less than the packager's grace behind or ahead of it (#1459,
// #1794), which the arms started apart, below, hold.
//
// Outside the band: lo starts 10 ms late, inside the band, so its keyframes
// open their positions and it is placed there (decision 1 of 2026-10-28 on
// PR #1449: a rendition off the grid from its first segment is the sink's
// PKG-6 stop, not this), and steps at its 150th frame, one of its keyframes.
// Not on time to start with: lo shares hi's timestamp origin, so on time sits
// on ±1 ms. #1451's early first keyframe, which lost its GOP below the
// channel's first Interval, is placed at the anchor since #1938; what stays of
// that class is a lone mid-stream early step with no anchor. The band is a frame late and half a frame
// early (decisions 2 of 2026-10-28 on PR #1449 and its revision on #1262 the
// same day: the packager moves a position's presentation by at most half a
// frame, decision 28), so each arm sits clear of its edge and of ±1 ms:
//
//   - late, 40 ms more, to 50 ms on 40 ms frames (not 60 ms: there lo's
//     frames sit half a frame off the lattice, where ±1 ms flips them from one
//     side to the other and the noise estimator warns). From the step the
//     frame before each keyframe sits 10 ms past the boundary, so each
//     position opens on a frame the packager drops whole. The stepped
//     keyframe still opens its position, the next is the first whose position
//     lo had already opened. The frame lo stamps past the boundary before it
//     is placed, and the packager drops it once: at most
//     floor(50 ms / 40 ms) = 1 unit of lo.
//   - early, 35 ms back, to 25 ms early (not a whole frame back, which would
//     stamp the keyframe on the frame before it). From the step each keyframe
//     sits in the position before its boundary, and the frame after it opens
//     the position off a sync sample. The stepped keyframe lands in a position
//     lo opened on a keyframe, as a scene cut does, so the next is the first
//     that shows the departure, and the GOP between, one position of lo, is
//     placed and the packager drops it once.
//
// Only the reference moves the map (decision O1 of 2026-10-28): every Interval
// the channel opens is anchored on one of hi's keyframes, none on lo's,
// whatever order the legs' units arrive in.
// One WARN names lo within one segment of the first keyframe that shows the
// departure, as the leg is held a segment from there ("persistently", one
// segment duration), so the line comes about two segments after the step; the
// bound adds half a segment for the delivery. lo's media is refused and
// counted on open_origin_units_unanchorable_total (A26), the filler covers its
// positions, and hi loses nothing: no position of it filled, no unit dropped
// by the packager (decision 3).
//
// Inside the band, 30 ms late from the start, lo's keyframes open their
// positions (the frame before each sits 10 ms before the boundary): no WARN,
// nothing refused, nothing filled on either leg, no Interval on lo
// (criterion 4). The teardown sweep holds every arm to every other counter and
// WARN line.
//
// The rig's start is #1448's: lo reaches the node once the channel places hi's
// video, its sender started beside hi's and held till then (#2126).
func TestALegOutsideTheBandIsAlarmedNotArbitrated(t *testing.T) {
	t.Parallel()
	const (
		d      = 2 * time.Second
		frame  = 40 * time.Millisecond
		settle = 4                     // segments after the WARN, or after lo is on air, over which nothing else may move
		onset  = 10 * time.Millisecond // lo's offset before its step, inside the band
		stepAt = 150                   // lo's video packet that steps, a keyframe three segments in
		gop    = 50                    // the harness encoders' keyframe cadence, in frames
		grace  = 5 * d                 // the node's start grace at this d (startGraceSegments in internal/channel)
		jitter = 2                     // ms an anchor may sit off hi's keyframe lattice: its own ±1 and hi's first frame's
	)
	metric := func(h *Harness, name, track string) float64 {
		body, err := h.metrics()
		if err != nil {
			t.Fatalf("metrics: %v", err)
		}
		return trackSeries(ParseMetrics(body), name, "twoencoders", track)
	}
	// reanchoredOnHi is decision O1 read off the timeline: every Interval the
	// channel opened is anchored on a keyframe of hi, which keys every gop'th
	// frame from its first, and none on lo's, which sit at least 8 ms off
	// them. It returns the channel's re-anchors, and wants one at least: with
	// none it holds only the first Interval (#1462 N3). hi's jitter at seed
	// 1262 first moves the map at its keyframe 10 s after its first frame
	// (firstMove, the first of the list above), judged on the frame after it,
	// so it waits for that re-anchor until hi's tap has sent its next keyframe,
	// a GOP on: a judgement not made by then is a whole GOP late, and the next
	// move, at 14 s, is a GOP further still. Inside the band reads once lo has
	// sent 10 s, about hi's own 10 s, and a single read there raced the
	// re-anchor and lost it under a full make live (#2226). The started-apart
	// arms read with hi already past its 10 s keyframe, usually after the
	// re-anchor; where it is not yet counted they wait the same way.
	reanchoredOnHi := func(t *testing.T, h *Harness) float64 {
		hi := h.taps["hi"].videoPTS()
		if len(hi) == 0 {
			t.Fatal("the hi tap saw no video")
		}
		const tick = 90 // 90 kHz ticks per millisecond
		const firstMove = 5 * gop * frame
		due := hi[0] + int64((firstMove+gop*frame)/time.Millisecond)*tick
		var reanchors float64
		h.WaitFor(settle*d+5*time.Second, "hi's first re-anchor, or hi's keyframe a GOP after it", func() (bool, string, error) {
			body, err := h.metrics()
			if err != nil {
				return false, "", err
			}
			reanchors = reanchorsOf(ParseMetrics(body), "twoencoders")
			sent := h.taps["hi"].videoPTS()
			last := sent[len(sent)-1]
			return reanchors >= 1 || last >= due, fmt.Sprintf("%v re-anchors, hi sent %.3f s of %.3f s",
				reanchors, float64(last-hi[0])/90000, float64(due-hi[0])/90000), nil
		})
		if reanchors < 1 {
			t.Errorf("the channel re-anchored %v times by hi's keyframe a GOP after the one its jitter first moves "+
				"the map on, want at least one: the lattice check below then holds only the first Interval "+
				"(decision O1)", reanchors)
		}
		key := int64(gop*frame/time.Millisecond) * tick
		for _, interval := range openedIntervals(t, h, "twoencoders") {
			if interval.Timescale <= 0 {
				t.Fatalf("an Interval anchored at %v in a Configuration with no timescale", interval.Anchor)
			}
			off := (interval.Anchor.PTS*90000/interval.Timescale - hi[0]) % key
			if off > key/2 {
				off -= key
			} else if off < -key/2 {
				off += key
			}
			if off < -jitter*tick || off > jitter*tick {
				t.Errorf("an Interval opened at %s anchored %.1f ms off hi's keyframes, want within %d ms: only "+
					"the reference moves the map (decision O1)", interval.Logged.Format(time.RFC3339Nano),
					float64(off)/tick, jitter)
			}
		}
		return reanchors
	}
	start := func(t *testing.T, offset, step time.Duration) *Harness {
		h := newHarnessFromBody(t, "twoencoders", []byte(twoLegLadderDocument), feedChoice{coldStart: true})
		h.expectsReanchors("twoencoders", 0, "judged jump on hi", anyAmount, jitterReanchors+": hi is sent with "+
			"jitter 1, and the arms re-anchored 1 to 2 times in the survey of #1674, each held to hi's keyframes below")
		h.startLadderHiThenLo(ladderLeg{input: "hi", size: "640x360", audio: true, jitter: 1, seed: 1262},
			ladderLeg{input: "lo", size: "320x180", offset: offset, jitter: 1, seed: 1106, step: step, stepAt: stepAt})
		hi, _ := h.taps["hi"].returnedAt()
		if lo, ok := h.taps["lo"].returnedAt(); ok {
			t.Logf("lo's first datagram came %s after hi's", lo.Sub(hi))
		}
		return h
	}

	for _, arm := range []struct {
		name   string
		step   time.Duration // lo's step at stepAt, from onset
		why    string        // how lo leaves the band
		placed string        // what lo places before the keyframe that shows it left
		bound  float64       // the most of that the packager drops
	}{
		{"outside the band, late", 40 * time.Millisecond,
			"lo steps to 50 ms late, a frame of its own or more, so its keyframes open no position (#1262)",
			"the frames lo stamps past the boundary", float64(50 * time.Millisecond / frame)},
		{"outside the band, early", -35 * time.Millisecond,
			"lo steps to 25 ms early, more than half a frame, so its keyframes open no position (#1262)",
			"the GOP after lo's first keyframe in the position before its boundary, taken for a scene cut,", float64(d / frame)},
	} {
		t.Run(arm.name, func(t *testing.T) {
			h := start(t, onset, arm.step)
			h.expectsWarning(outOfBandWarning, arm.why)
			h.expectsCounterToMove("open_origin_units_unanchorable_total",
				"lo's media is refused outside the band and counted on A26 (#1262, decision O3)")
			h.expectsDiscards("packager", arm.placed+" before the keyframe that shows lo left the band open a "+
				"position off a sync sample, and the packager drops them (loseHead) before the stage can know; "+
				"asserted below (#1262, decision 3 of 2026-10-28 on PR #1449)")
			var warned time.Time
			h.WaitFor(stepAt*frame+5*d, "one WARN naming v540", func() (bool, string, error) {
				log := processText(h.node)
				match := outOfBandLine("v540").FindStringSubmatch(log)
				if match == nil {
					return false, log, nil
				}
				instant, err := time.Parse("2006-01-02T15:04:05.999Z", match[1])
				warned = instant
				return true, match[0], err
			})
			first, ok := h.taps["lo"].returnedAt()
			if !ok {
				t.Fatal("the lo tap saw no datagram")
			}
			// -re paces lo at its frame rate from its first datagram.
			stepped := first.Add(stepAt * frame)
			if after, bound := warned.Sub(stepped), 2*d+d/2; after > bound {
				t.Errorf("the WARN came %s after lo stepped, want within %s: one segment after its keyframe after the step", after, bound)
			} else {
				t.Logf("the WARN came %s after lo stepped", after)
			}
			h.WaitFor(settle*d+5*time.Second, "lo's positions filled and its media counted", func() (bool, string, error) {
				filled, refused := metric(h, "open_origin_segments_filled_total", "v540"), metric(h, "open_origin_units_unanchorable_total", "v540")
				return filled >= settle && refused > 0, fmt.Sprintf("v540 filled %v, refused %v", filled, refused), nil
			})
			if n := strings.Count(processText(h.node), outOfBandWarning); n != 1 {
				t.Errorf("the node wrote the WARN %d times, want once while lo stays outside the band", n)
			}
			if got := metric(h, "open_origin_units_unanchorable_total", "v1080"); got != 0 {
				t.Errorf("v1080 had %v units refused, want none: only the leg outside the band loses media", got)
			}
			if got := metric(h, "open_origin_segments_filled_total", "v1080"); got != 0 {
				t.Errorf("v1080 had %v positions filled, want none", got)
			}
			t.Logf("the channel re-anchored %v times", reanchoredOnHi(t, h))
			dropped := func(track string) float64 {
				body, err := h.metrics()
				if err != nil {
					t.Fatalf("metrics: %v", err)
				}
				return ParseMetrics(body)[fmt.Sprintf(`open_origin_dropped_units_total{channel="twoencoders",edge="packager",track=%q}`, track)]
			}
			if got := dropped("v540"); got > arm.bound {
				t.Errorf("the packager dropped %v units of v540, want at most %v: %s before the keyframe that shows "+
					"the departure, once", got, arm.bound, arm.placed)
			} else {
				t.Logf("the packager dropped %v units of v540", got)
			}
			if got := dropped("v1080"); got != 0 {
				t.Errorf("the packager dropped %v units of v1080, want none", got)
			}
		})
	}

	t.Run("inside the band", func(t *testing.T) {
		h := start(t, 30*time.Millisecond, 0)
		waitForLiveChannel(t, h, "twoencoders", "v1080", "v540", "a-main")
		h.WaitFor(settle*d+5*time.Second, fmt.Sprintf("%d segments on air", settle), func() (bool, string, error) {
			lo := len(h.taps["lo"].videoPTS())
			return time.Duration(lo)*frame >= settle*d+d, fmt.Sprintf("lo %d frames", lo), nil
		})
		for _, track := range []string{"v1080", "v540"} {
			if got := metric(h, "open_origin_segments_filled_total", track); got != 0 {
				t.Errorf("%s had %v positions filled, want none: inside the band nothing is lost", track, got)
			}
		}
		t.Logf("the channel re-anchored %v times", reanchoredOnHi(t, h))
		if strings.Contains(processText(h.node), outOfBandWarning) {
			t.Error("the node warned that a leg left the band, 30 ms late: its keyframes still open their positions")
		}
	})

	// Started apart (#1459, user 2026-11-10): lo, in phase 10 ms late, starts
	// with its units arriving 3.5 s behind the instant they map to, past
	// anomalous's margin (d + DriftTolerance, 3 s) and inside the packager's
	// grace (two segments, 4 s, past which a position closes after its
	// deadline). With nothing placed when its first unit arrives, it goes on
	// hi's map from there: the strict start opens the channel, nothing of lo is
	// refused, no WARN names it, and the teardown sweep holds the packager's
	// edge at nothing dropped.
	//
	// Ahead the same (#1794, user 2026-11-10): lo started 2.5 s ahead, past
	// DriftTolerance and inside the grace, is placed the same way. It waits in
	// the pacer for its instants, and what waits there when hi re-anchors is
	// re-placed on the new anchor, so the teardown sweep holds B4 at zero.
	//
	// Past the grace ahead (#1809, user 2026-11-10), lo started more than an
	// eighth of a segment past it is refused: held from its first unit and
	// judged on the anchor in force, and, when hi re-anchors while lo holds a
	// run, judged again on the new one (releaseFrom), as hold judges it. One
	// WARN names lo and its media is counted on A26, hi loses nothing and stays
	// on air, and the teardown sweep holds the invariants at zero. On a degraded
	// start, since whether a strict one opens turns on hi re-anchoring before its
	// ten seconds are out.
	//
	// hi's anchor snaps down onto the epoch's grid (ADR-0002), so hi's units
	// arrive the snap after their instants; lo shares hi's timestamp origin, so
	// stamped a whole number of GOPs on, which keeps its phase, it maps that far
	// past the snap. Each arm aims lo's arrival at the middle of its window, the
	// bounds asserted below, through a relay that holds each of lo's datagrams
	// the same time, so that no sender's start-up moves where lo lands (#1983).
	// lo's sender starts beside hi's, so their start-ups overlap: one after the
	// other, under a full make live, hi's start-up and placement, lo's and a
	// retry's added up past the start grace (#2227). Started before hi's phase on
	// the grid is known, lo is stamped the fewest GOPs that keep its aim from
	// falling before hi's first datagram at any phase, and the relay takes the
	// aim once hi is placed. Not stamped on hi's start-up: a cold hi took
	// seconds, and lo, stamped and held that much more, reached the node past its
	// start grace, which decided lo absent (#2002). Where lo's aim fell before
	// its sender reached the relay, or before hi was placed, the sender is
	// stopped before anything of it is passed on and started again on its own
	// start-up. Where lo landed is read back off the channel's first Interval
	// once it is on air.
	for _, arm := range []struct {
		name     string
		from, to time.Duration // the window lo arrives in behind its instants, open; negative is ahead
		refused  bool          // past the packager's grace
	}{
		{"started 3.5 s behind its map", d + d/2, 2 * d, false},
		{"started 2.5 s ahead of its map", -2 * d, -d / 2, false},
		{"started past the grace ahead of its map", -3 * d, -2*d - d/8, true},
	} {
		t.Run(arm.name, func(t *testing.T) {
			body := twoLegLadderDocument
			if arm.refused {
				body = strings.Replace(body, `startPolicy: "strict"`, `startPolicy: "degraded"`, 1)
			}
			h := newHarnessFromBody(t, "twoencoders", []byte(body), feedChoice{coldStart: true})
			h.expectsReanchors("twoencoders", 0, "judged jump on hi", anyAmount, jitterReanchors+": hi is sent with "+
				"jitter 1, each re-anchor held to hi's keyframes below")
			if arm.refused {
				h.expectsWarning(outOfBandWarning, "lo starts ahead of its map past the packager's grace "+
					"and is refused, across hi's re-anchors too (#1809, user 2026-11-10)")
				h.expectsCounterToMove("open_origin_units_unanchorable_total",
					"lo's media is refused on A26 ahead of its map past the packager's grace (#1809)")
			}
			// The channel's start, to within 50 ms: the harness returns once its
			// 50 ms poll of the node's output sees "open-origin serving", so began
			// trails the sink's start by up to that, and the start grace runs
			// from the sink's.
			began := time.Now()
			key, target := gop*frame, onset+(arm.from+arm.to)/2
			loLeg := func(gops time.Duration) ladderLeg {
				return ladderLeg{input: "lo", size: "320x180", offset: onset + gops*key, jitter: 1, seed: 1106}
			}
			h.startLadderProcess(ladderLeg{input: "hi", size: "640x360", audio: true, jitter: 1, seed: 1262})
			gops := max(0, (d-target+key-1)/key)
			aim, launched := make(chan time.Time, 1), time.Now()
			sender, arrived := h.startAimedLeg(loLeg(gops), aim)
			h.waitForHiPlaced(15*time.Second, "the channel placing the hi leg's video")
			hi, _ := h.taps["hi"].returnedAt()
			aimed := hi.Add(target - hi.Sub(time.Unix(0, 0))%d)
			for {
				due := aimed.Add(gops * key)
				if after := due.Sub(began); after >= grace {
					t.Fatalf("the rig would release lo %s after the channel started, past its start grace %s: "+
						"the channel decides lo absent first, so the arm cannot reach what it holds", after, grace)
				}
				aim <- due
				first, ok := arrived()
				if ok {
					break
				}
				stopProcess(sender)
				startup := first.Sub(launched)
				t.Logf("lo's aim fell before lo's sender reached the relay, %s after it started, "+
					"or before hi was placed: started again on that", startup)
				gops = 0
				if behind := time.Now().Add(startup).Sub(aimed); behind > 0 {
					gops = (behind + key - 1) / key
				}
				aim, launched = make(chan time.Time, 1), time.Now()
				sender, arrived = h.startAimedLeg(loLeg(gops), aim)
			}
			offset := onset + gops*key
			degraded := func() (bool, string) {
				produced := metric(h, "open_origin_segments_produced_total", "v1080")
				body, _ := h.metrics()
				on := strings.Contains(string(body), `open_origin_channel_state{channel="twoencoders",state="DEGRADED"} 1`)
				return on, fmt.Sprintf("DEGRADED %t, v1080 produced %v", on, produced)
			}
			if arm.refused {
				// On air serving hi first, so the rig's read-back below comes
				// before the WARN it is for.
				h.WaitFor(settle*d+15*time.Second, "the channel DEGRADED, serving hi", func() (bool, string, error) {
					on, state := degraded()
					return on, state, nil
				})
			} else {
				waitForLiveChannel(t, h, "twoencoders", "v1080", "v540", "a-main")
			}
			if len(h.taps["lo"].videoPTS()) == 0 {
				t.Fatal("the lo tap saw no video")
			}
			first := openedIntervals(t, h, "twoencoders")[0]
			lo, _ := h.taps["lo"].returnedAt()
			mapped := first.Anchor.At.Add(time.Duration(h.taps["lo"].videoPTS()[0]-first.Anchor.PTS*90000/first.Timescale) *
				time.Millisecond / 90)
			late := lo.Sub(mapped)
			t.Logf("lo arrived %s behind its map, stamped %s on", late, offset)
			if late <= arm.from || late >= arm.to {
				want := "past the margin and inside the packager's grace"
				if arm.refused {
					want = "more than an eighth of a segment past the packager's grace ahead"
				}
				t.Fatalf("the rig put lo %s behind its map, want %s: the arm did not reach what it holds", late, want)
			}
			if arm.refused {
				h.WaitFor(settle*d+15*time.Second, "one WARN naming v540 and its media counted", func() (bool, string, error) {
					refused := metric(h, "open_origin_units_unanchorable_total", "v540")
					warned := outOfBandLine("v540").MatchString(processText(h.node))
					return warned && refused > 0, fmt.Sprintf("v540 refused %v, warned %v", refused, warned), nil
				})
			}
			h.WaitFor(settle*d+5*time.Second, fmt.Sprintf("%d segments of lo sent", settle), func() (bool, string, error) {
				lo := len(h.taps["lo"].videoPTS())
				return time.Duration(lo)*frame >= settle*d+d, fmt.Sprintf("lo %d frames", lo), nil
			})
			if arm.refused {
				// What the arm holds is lo's run judged at hi's re-anchor
				// (#1809): without one after lo started, every check below
				// holds on the base too. lo holds a run from its first unit
				// to the end, each refused at the evidence buffer's bound.
				first, _ := h.taps["lo"].returnedAt()
				h.WaitFor(settle*d+15*time.Second, "an Interval hi opened after lo's first datagram", func() (bool, string, error) {
					intervals := openedIntervals(t, h, "twoencoders")
					for _, interval := range intervals {
						if interval.Logged.After(first) {
							return true, "", nil
						}
					}
					return false, fmt.Sprintf("the rig: %d Intervals, none after lo started at %s, so the arm "+
						"did not reach what it holds", len(intervals), first.Format(time.RFC3339Nano)), nil
				})
				// A degraded start opens on the start grace, because lo, refused,
				// never describes itself; lo's settle segments of frames end about
				// a second after that, so hi's are still to come: wait for the
				// grace's remainder and for them.
				h.WaitFor(grace+settle*d, "the channel DEGRADED and serving hi's segments after the refusal", func() (bool, string, error) {
					on, state := degraded()
					return on && metric(h, "open_origin_segments_produced_total", "v1080") >= settle, state, nil
				})
				if n := strings.Count(processText(h.node), outOfBandWarning); n != 1 {
					t.Errorf("the node wrote the WARN %d times, want once", n)
				}
				if got := metric(h, "open_origin_units_unanchorable_total", "v1080"); got != 0 {
					t.Errorf("v1080 had %v units refused, want none: only lo is refused", got)
				}
				if got := metric(h, "open_origin_segments_filled_total", "v1080"); got != 0 {
					t.Errorf("v1080 had %v positions filled, want none", got)
				}
				// Which side of the degraded open hi's first re-anchor fell, so a
				// green run says whether it held the jump (#1952): a jump whose
				// cell ended before the open was held and replayed, one anchored
				// after the open came after it, one in the open's cell is either.
				side := "none after Interval 1"
				if intervals := openedIntervals(t, h, "twoencoders"); len(intervals) > 1 {
					open, at := intervals[0].Logged, intervals[1].Anchor.At
					switch {
					case !at.Add(d).After(open):
						side = "held before the open and replayed (#1952)"
					case at.After(open):
						side = "after the open"
					default:
						side = "in the open's own cell, either side of it"
					}
					side += fmt.Sprintf(": anchored at %s, the open logged at %s",
						at.Format(time.RFC3339Nano), open.Format(time.RFC3339Nano))
				}
				t.Logf("hi's first re-anchor: %s", side)
			} else {
				if got := metric(h, "open_origin_units_unanchorable_total", "v540"); got != 0 {
					t.Errorf("v540 had %v units refused, want none: a leg with nothing placed goes on the map in force", got)
				}
				if strings.Contains(processText(h.node), outOfBandWarning) {
					t.Errorf("the node warned that a leg left the band: lo, %s, is inside the packager's grace and "+
						"goes on the map in force", arm.name)
				}
			}
			t.Logf("the channel re-anchored %v times", reanchoredOnHi(t, h))
		})
	}
}

// startAimedLeg starts leg's sender through a relay that holds each datagram
// the sender writes the same time, so that the first reaches the leg's tap at
// the instant aim gives whatever the sender took to start, and the rest at the
// sender's own pacing (#1983). The relay takes that instant once it has read
// the first datagram, so the sender can start before the instant is known
// (#2227). arrived waits for that read and returns when it was and whether the
// instant was still to come: if not, the relay passes nothing on.
func (h *Harness) startAimedLeg(leg ladderLeg, aim <-chan time.Time) (sender *Process, arrived func() (time.Time, bool)) {
	h.t.Helper()
	type read struct {
		at time.Time
		ok bool
	}
	firstRead, done := make(chan read, 1), make(chan struct{})
	h.t.Cleanup(func() { close(done) })
	sender = h.startRelayedLeg(leg, func(first time.Time) (time.Duration, bool) {
		var want time.Time
		select {
		case want = <-aim:
		case <-done:
			return 0, false
		}
		ok := !want.Before(time.Now())
		firstRead <- read{first, ok}
		return want.Sub(first), ok
	})
	return sender, func() (time.Time, bool) {
		h.t.Helper()
		var got read
		h.WaitFor(15*time.Second, "ladder leg "+leg.input+" reaching the rig's relay", func() (bool, string, error) {
			select {
			case got = <-firstRead:
				return true, "", nil
			default:
				return false, processText(sender), nil
			}
		})
		return got.at, got.ok
	}
}
