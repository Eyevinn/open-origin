//go:build live

package live

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

// alikeLine is the running node's line for each track its same-cut gate passed
// on (cmd/open-origin's hand-off, #2402): the position both processes cut alike
// and the sha256 of each one's bytes.
var alikeLine = regexp.MustCompile(`msg="the same-cut gate passed on this track: the taker cut a position ` +
	`as this node did" channel=(\S+) track=(\S+) position=(\d+) sha256=([0-9a-f]{64}) taker_sha256=([0-9a-f]{64})`)

// withdrewLeader is the taker's line at Release naming a segments.missing span
// it withdrew on the leading rendition's track (cmd/open-origin's logWithdrawn,
// #2501).
var withdrewLeader = regexp.MustCompile(`missing_withdrawn="?\[[^\]]*ladder/\d+/v2000/\d+-\d+`)

// requireGatePassedOnDigests fails t unless the takeover handed over on a
// same-cut gate that compared every one of channel's tracks on digests (the
// lead, 2026-11-27): the running node logged, for each track, a position whose
// sha256 the taker's matched, all before its seal line, then handed over, and
// the taker logged the seal and its answer. No gap and no discontinuity
// alone is not a pass: a gate that judged no track seals at once.
func requireGatePassedOnDigests(t *testing.T, running, taker, channel string, tracks []string) {
	t.Helper()
	sealed := strings.Index(running, "sealed for the process taking this node over")
	handed := strings.Index(running, "handed over to the process taking this node over; exiting")
	if sealed < 0 || handed < sealed {
		t.Fatalf("the running node did not seal and then hand over (seal at %d, hand-over at %d)\n%s",
			sealed, handed, running)
	}
	if !strings.Contains(taker, "the running node sealed and this node answered") {
		t.Fatalf("the taker did not answer the seal\n%s", taker)
	}
	var judged []string
	for _, at := range alikeLine.FindAllStringSubmatchIndex(running[:sealed], -1) {
		field := func(i int) string { return running[at[2*i]:at[2*i+1]] }
		if field(1) != channel {
			continue
		}
		if field(4) != field(5) {
			t.Errorf("%s position %s: the gate passed on sha256 %s, the taker's %s", field(2), field(3),
				field(4), field(5))
		}
		judged = append(judged, field(2))
	}
	slices.Sort(judged)
	want := slices.Sorted(slices.Values(tracks))
	if !slices.Equal(judged, want) {
		t.Fatalf("before its seal the running node's gate passed on tracks %v of %s, want each of %v once\n%s",
			judged, channel, want, running)
	}
}

// TestAnHLSPullChannelRidesThroughATakeover is #2402's lane (the user,
// 2026-11-27, design A): a takeover of a node whose one channel pulls an
// origin, on the PDT anchor and on arrival time. The taker pulls the origin
// itself from its live edge, forwarded nothing; the same-cut gate judges the
// pull's tracks, so the press seals only once both processes cut a position
// alike. The lane passes only on the gate's own outcome: before its seal the
// running node logged, for every one of the five tracks, a position whose
// sha256 the taker's matched, then handed over (requireGatePassedOnDigests);
// the playlist then lists no gap it did not list before the press, and no
// EXT-X-DISCONTINUITY, across it.
// Ungated, the running node sealed at once and the positions between its last
// and the taker's first were a hole.
//
// On both anchors the origin lists v2000's next segment one segment before its
// video siblings' (-lead-rendition, #2510). On arrival time the taker joins
// v2000 a segment ahead of them: #2501's condition. The taker rules the
// position v2000 skips missing, the running node completes it, and the taker
// withdraws the span at Release (#2505); unwithdrawn, it is a gap across the
// press, and the lane requires the withdrawal's line there. On the PDT anchor the
// siblings listed a segment behind once went to filler on both nodes at
// different instants, and the running node refused the takeover, the taker
// having cut no position alike within 10 s (#2515: presence's relative clause,
// which that anchor no longer applies).
func TestAnHLSPullChannelRidesThroughATakeover(t *testing.T) {
	t.Parallel()
	for _, anchor := range []string{"hls-program-date-time", "arrival-time"} {
		t.Run(anchor, func(t *testing.T) {
			t.Parallel()
			master := startHLSOrigin(t, "-lead-rendition", "video1")
			body := strings.Replace(string(pullDocument(master, map[string]int{"uncapped": 0})),
				"channels: uncapped:", "channels: ladder:", 1)
			body = strings.Replace(body, `anchorSource: "hls-program-date-time"`,
				fmt.Sprintf("anchorSource: %q", anchor), 1)
			body = strings.Replace(body, `node: role: "all-in-one"`,
				`node: {role: "all-in-one", segdir: @SEGDIR@, segdirQuota: "1GiB"}`, 1)
			h := pullHarness(t, []byte(body))
			tracks := []string{"v4000", "v2000", "v1000", "a0", "a1"}
			waitForLiveChannel(t, h, "ladder", tracks...)
			// A press on a channel with a few positions behind it, so the window
			// reaches back past the hand-over.
			h.WaitFor(30*time.Second, "three positions listed before the press", func() (bool, string, error) {
				listed, text, err := mediaPositions(h, "v1000")
				return err == nil && len(listed) >= 3, text, err
			})
			// On the skew, the gaps the running node lists before the press are
			// its own, not the hand-over's: v2000, joined a segment ahead at the
			// channel's start, has its first position ruled missing there.
			startGaps := map[string][]int64{}
			for _, track := range tracks {
				listed, text, err := mediaPositions(h, track)
				if err != nil {
					t.Fatalf("%s: no media playlist before the press: %v\n%s", track, err, text)
				}
				startGaps[track] = gapNumbers(listed)
			}

			running := h.node
			h.takeOverNode() // fatal on a refused takeover (#2333)
			requireGatePassedOnDigests(t, processText(running), processText(h.node), "ladder", tracks)
			waitForLiveChannel(t, h, "ladder", tracks...)

			before, text, err := mediaPositions(h, "v1000")
			if err != nil || len(before) == 0 {
				t.Fatalf("no media playlist after the press: %v\n%s", err, text)
			}
			first := before[len(before)-1].Number
			for _, track := range tracks {
				var positions []Position
				var report AvailabilityReport
				var playlist string
				h.WaitFor(3*2*time.Second+20*time.Second, track+": three positions past the press that serve",
					func() (bool, string, error) {
						listed, body, listErr := mediaPositions(h, track)
						if listErr != nil || len(listed) == 0 {
							return false, body, listErr
						}
						probe, probeErr := ProbeAvailability(t.Context(), h.public, listed)
						positions, report, playlist = listed, probe, body
						return probeErr == nil && listed[len(listed)-1].Number >= first+3 && probe.Plain404 == 0 &&
								len(probe.Unexpected) == 0,
							fmt.Sprintf("%v probe=%+v\n%s", positionNumbers(listed), probe, body), probeErr
					})
				requireCompleteAvailability(t, anchor+" "+track+" across the press", positions, report, nil)
				gapped := slices.DeleteFunc(gapNumbers(positions), func(at int64) bool {
					return slices.Contains(startGaps[track], at)
				})
				if len(gapped) != 0 {
					t.Errorf("%s: positions %v are gaps across the takeover; the gate sealed only once the "+
						"taker's pull cut a position alike, so none is lost (#2402)\n%s", track, gapped, playlist)
				}
				if marks := strings.Count(playlist, "#EXT-X-DISCONTINUITY\n"); marks != 0 {
					t.Errorf("%s: the playlist lists %d EXT-X-DISCONTINUITY across the takeover (#2402)\n%s",
						track, marks, playlist)
				}
			}
			if anchor == "arrival-time" && !withdrewLeader.MatchString(processText(h.node)) {
				t.Errorf("the taker withdrew no segments.missing span on v2000 at Release: the press did not "+
					"reach #2501's condition, or the span stayed (#2505)\n%s", processText(h.node))
			}
		})
	}
}
