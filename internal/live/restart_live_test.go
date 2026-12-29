//go:build live

package live

import (
	"fmt"
	"maps"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/config"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// This file's one scenario stops and restarts the shared feed process — the
// same PTS-reset shape internal/channel and internal/timing's reanchor_test.go
// exercise with a hand-built stream — but through the real product over real
// sockets.

// ladderSegmentDuration must match test/live/ladder.cue.tmpl's d. The outage
// SLI is useful to operators only if it changes before one more segment can be
// expected after the last media the channel accepted (dev-1081), so this duration
// is the core of the test's deadline rather than loose margin: see
// outageEvidenceBound for the terms between that instant and the feed's stop.
const ladderSegmentDuration = 2 * time.Second

// outageEvidenceBound is how long after the feed's stop the outage evidence may
// take to be seen, as the sum of the terms between the two instants (dev-1081):
//
//   - presence's own bound, d after the last unit the packager accepted: the
//     sink polls every d/2 (Sink.deadlineCheckInterval) and a poll skips a track
//     delivered to since the previous one, so the verdict lands at most two
//     polls after the last delivery;
//   - the paced stage's release of what it still holds once arrivals stop,
//     within lostAfter plus one ticker cadence, which is lostAfter again, of
//     each unit's own instant (timing.LostAfter, the stage's own value at the
//     feed's rate; dev-889);
//   - the feed's lead, how far its last placed units' grid instants were ahead
//     of their arrivals, which the pacer holds them by; and
//   - WaitFor's poll, by which a scrape can see the evidence late.
func outageEvidenceBound(feedLead time.Duration) time.Duration {
	presence := 2 * (ladderSegmentDuration / 2)
	lostAfter := timing.LostAfter(ladderSegmentDuration, api.Rational{Num: feedVideoFrameRate, Den: 1})
	return presence + 2*lostAfter + feedLead + waitForPoll
}

// feedLeadIn is the largest lead open_origin_ingest_clock_skew_seconds reports on
// the ladder's tracks in one scrape: the signed PTS-grid-minus-arrival distance
// of the last unit each track placed, where only a grid instant ahead of its
// arrival is held by the pacer.
func feedLeadIn(body []byte) time.Duration {
	metrics := ParseMetrics(body)
	lead := time.Duration(0)
	for _, track := range []string{"v1080", "v720", "v540", "a-main"} {
		skew := metrics[`open_origin_ingest_clock_skew_seconds{channel="ladder",track="`+track+`"}`]
		lead = max(lead, time.Duration(skew*float64(time.Second)))
	}
	return lead
}

// TestAnEncoderRestartReanchorsAndPublishesOneDiscontinuity requires the
// re-anchor counter to move exactly once (not zero, not more than once), the
// HLS projection to carry exactly one EXT-X-DISCONTINUITY across the boundary,
// the DASH projection to remain addressable, and the post-restart positions to
// be fully available — closing the loop the hand-built unit tests cannot: that
// the classification those tests pin actually reaches a live playlist a client
// can fetch. Since GEN-4 the outage it restarts across is one the channel filled,
// so all four are claims about a live→filler→live transit.
func TestAnEncoderRestartReanchorsAndPublishesOneDiscontinuity(t *testing.T) {
	t.Parallel()
	h := newHarness(t, "ladder")
	h.expectsFillerReturnDiscards(boundedByEvents, "the restart goes to filler, and the restarted encoder's media for the filled positions is "+
		"dropped: 256 to 269 units in the run that first counted it")
	h.expectsReanchors("ladder", 1, "encoder restart", requiredAtEvents, "the lane's subject: one re-anchor in each "+
		"of the four archived runs (dev-1674)")
	h.expectsReanchorDiscards(boundedByEvents, "the restart is re-anchored, and the units of the new session that no Interval can place, "+
		"ahead of its first IDR or below its boundary, are discarded: 1 unit in the run that first "+
		"counted it (dev-645)")
	waitForLive(t, h, "v1080", "v720", "v540", "a-main")
	before, ok, raw, err := h.reanchors("ladder")
	if err != nil || !ok {
		t.Fatalf("reanchor baseline: present=%t err=%v\n%s", ok, err, raw)
	}
	_, livePlaylist, err := mediaPositions(h, "v1080")
	configsBefore := configurationsIn(livePlaylist)
	if err != nil || len(configsBefore) != 1 {
		t.Fatalf("the channel is live under Configurations %v (err=%v), want one\n%s", configsBefore, err, livePlaylist)
	}
	h.stopFeed()
	outageStarted := time.Now()
	// WaitFor's loop, with a deadline that grows with the feed's lead: the units
	// the feed sent last can be placed after the first scrape, so every scrape
	// reads the lead again and the largest one seen sets the bound.
	var outageEvidence string
	var feedLead time.Duration
	var scrapeErr error
	for {
		if elapsed := time.Since(outageStarted); elapsed > outageEvidenceBound(feedLead) {
			t.Fatalf("no missing or degraded outage evidence %s after the stop, past the %s one segment after the "+
				"last accepted media allows at a feed lead of %s\n%s",
				elapsed, outageEvidenceBound(feedLead), feedLead, h.diagnostics(outageEvidence, scrapeErr))
		}
		body, err := h.metrics()
		text := string(body)
		outageEvidence, scrapeErr = text, err
		feedLead = max(feedLead, feedLeadIn(body))
		missing := strings.Contains(text, `open_origin_track_missing{channel="ladder",track="v1080"} 1`) ||
			strings.Contains(text, `open_origin_track_missing{channel="ladder",track="v720"} 1`) ||
			strings.Contains(text, `open_origin_track_missing{channel="ladder",track="v540"} 1`) ||
			strings.Contains(text, `open_origin_track_missing{channel="ladder",track="a-main"} 1`)
		degraded := strings.Contains(text, `open_origin_channel_state{channel="ladder",state="DEGRADED"} 1`)
		if err == nil && (missing || degraded) {
			break
		}
		time.Sleep(waitForPoll)
	}
	outageSLILatency := time.Since(outageStarted)
	// The step that stood here waited for open_origin_segments_missed_deadline_total
	// to move on v1080, inside a bound derived from the packager's deadline
	// backstop and measured over eleven consecutive runs. That verdict no longer
	// arrives, and not because the bound was wrong: GEN-4's fill runs before
	// CheckDeadlines on the same tick, so on a channel whose tracks the generator
	// can stand in for -- which is this ladder, at the schema's own filler
	// defaults -- every lost position is written before the backstop can give up
	// on it. The counter is now the set the fill cannot cover (MON-11, dev-22), and
	// this scenario is not in it.
	//
	// The eleven runs bounded the *backstop's* arrival and nothing else. The
	// fill's loss timeout is a separate number that merely coincides with the
	// backstop's grace at 2*d, so those measurements do not transfer to it and
	// are deleted rather than repointed: a filled-position assertion inside that
	// bound would read as the old claim while measuring a different one.
	//
	// What this scenario needs in their place is not a latency. It is that the
	// restart below crosses a *covered* outage -- the ladder publishes slate over
	// the gap it used to leave as a hole -- because that is what makes the one
	// discontinuity, the addressable MPD and the complete post-restart
	// availability asserted further down claims about a live->filler->live
	// transit. How fast the switchover itself is belongs to filler_live_test.go
	// and is measured there; the bound waitForFillerState carries is slack.
	fillerAt, fillerOpened := waitForFillerState(t, h)
	h.restartFeed()
	timelineBefore := reanchorsFor(ParseMetrics([]byte(raw)), "ladder", timing.CauseTimeline)
	var restarted string
	h.WaitFor(30*time.Second, "exactly one re-anchor after encoder restart", func() (bool, string, error) {
		value, present, body, err := h.reanchors("ladder")
		restarted = body
		return present && value == before+1, fmt.Sprintf("want=%.0f got=%.0f present=%t\n%s", before+1, value, present, body), err
	})
	// Counted as what it is (dev-759, dev-814): the restarted encoder came back on a
	// UDP door's new session, the one after a lost one, and on a timeline of its
	// own. That is a timeline break and not a rebind, which is a session back
	// on the timeline the lost one was on.
	if got := reanchorsFor(ParseMetrics([]byte(restarted)), "ladder", timing.CauseTimeline) - timelineBefore; got != 1 {
		t.Errorf("the encoder restart moved cause=%q by %.0f, want 1:\n%s", timing.CauseTimeline, got, restarted)
	}
	waitForLive(t, h, "v1080", "v720", "v540", "a-main")
	// The bytes either side of the re-anchor, read here rather than at the end
	// of the scenario because the position the Interval died inside is twenty
	// seconds from leaving the window and the assertions below take their time.
	assertBytesEitherSideOfEachReanchor(t, h, timelineRecords(t, h), ladderSegmentDuration, "v1080", "v720", "v540")
	var spanning []byte
	h.WaitFor(20*time.Second, "HLS projection with exactly one discontinuity after re-anchor", func() (bool, string, error) {
		body, status, err := h.get(h.public, h.publicBase+"/channels/ladder/hls/v1080.m3u8")
		spanning = body
		observation := fmt.Sprintf("status=%d discontinuities=%d\n%s", status, strings.Count(string(body), "#EXT-X-DISCONTINUITY\n"), body)
		return err == nil && status == 200 && strings.Count(string(body), "#EXT-X-DISCONTINUITY\n") == 1, observation, err
	})
	// DEMUX-10: a re-anchor is a new Interval under the same configID (dev-1173). The
	// restarted encode is the same command, so nothing init-defining changed; the
	// playlist spanning the discontinuity addresses every segment and map on both
	// sides of it under the one namespace.
	if after := configurationsIn(string(spanning)); !maps.Equal(after, configsBefore) {
		t.Errorf("the playlist across the re-anchor addresses Configurations %v, want the %v it was live under;"+
			" a re-anchor keeps the configID\n%s", after, configsBefore, spanning)
	}
	// RFC 8216 section 4.3.2.5: an I-frames-only playlist states EXT-X-MAP on the
	// first segment after each discontinuity (dev-1028). A WaitFor, as the sibling
	// above, because the I-frame track may close a position after its rendition.
	h.WaitFor(20*time.Second, "I-frame playlist restating EXT-X-MAP after the discontinuity", func() (bool, string, error) {
		body, status, err := h.get(h.public, h.publicBase+"/channels/ladder/hls/v1080-iframe.m3u8")
		lines := strings.Split(string(body), "\n")
		restated := false
		for i, line := range lines {
			if line != "#EXT-X-DISCONTINUITY" {
				continue
			}
			for _, next := range lines[i+1:] {
				if strings.HasPrefix(next, "#EXTINF:") {
					break
				}
				restated = restated || strings.HasPrefix(next, "#EXT-X-MAP:")
			}
		}
		observation := fmt.Sprintf("status=%d restated=%t\n%s", status, restated, body)
		return err == nil && status == 200 && strings.Count(string(body), "#EXT-X-DISCONTINUITY\n") == 1 && restated, observation, err
	})
	var reanchoredMPD []byte
	h.WaitFor(20*time.Second, "DASH projection remains addressable after re-anchor", func() (bool, string, error) {
		body, status, err := h.get(h.public, h.publicBase+"/channels/ladder/dash/manifest.mpd")
		reanchoredMPD = body
		return err == nil && status == 200 && strings.Contains(string(body), "<Period"), fmt.Sprintf("status=%d\n%s", status, body), err
	})
	if after := configurationsIn(string(reanchoredMPD)); !maps.Equal(after, configsBefore) {
		t.Errorf("the MPD after the re-anchor addresses Configurations %v, want the %v it was live under\n%s",
			after, configsBefore, reanchoredMPD)
	}
	positions, body, err := mediaPositions(h, "v1080")
	if err != nil {
		t.Fatalf("playlist: %v\n%s", err, body)
	}
	report, err := ProbeAvailability(t.Context(), h.public, positions)
	requireCompleteAvailability(t, "post-restart v1080", positions, report, err)
	assertHealthyPositionsAreWhole(t, h, timelineRecords(t, h), ladderSegmentDuration, "v1080", "v720", "v540", "a-main")
	h.persistReport("encoder-restart", map[string]any{
		"outageEvidence":   outageEvidence,
		"outageSLILatency": outageSLILatency,
		"outageSLIBound":   outageEvidenceBound(feedLead),
		"feedLead":         feedLead,
		"fillerSLILatency": fillerAt.Sub(outageStarted),
		"fillerOpenedAt":   fillerOpened.At,
		"segmentDuration":  ladderSegmentDuration,
		"reanchorBefore":   before,
		"reanchorAfter":    before + 1,
		"availability":     report,
	})
	h.Close()
}

// configurationsIn is every Configuration namespace a document addresses
// v1080 under, playlist or MPD alike (configPathPattern).
func configurationsIn(document string) map[string]bool {
	configs := map[string]bool{}
	for _, match := range configPathPattern.FindAllStringSubmatch(document, -1) {
		configs[match[1]] = true
	}
	return configs
}

// availabilityStartTimeAttribute lifts DASH's availabilityStartTime out of an MPD
// exactly as it was serialised, quotes and all.
//
// As bytes rather than as a parsed instant, and that is the whole point of the
// assertion it serves. Two documents that both mean "the epoch" but render it as
// `1970-01-01T00:00:00Z` and `1970-01-01T00:00:00.000Z` have not agreed on
// anything a CDN can cache or a two-node byte-identity gate can pass, and a
// comparison that reformats both sides before comparing them would call that
// agreement. So the raw substring is what travels.
var availabilityStartTimeAttribute = regexp.MustCompile(`availabilityStartTime="[^"]*"`)

// epochGridAvailabilityStartTime is the attribute every manifest this build
// publishes carries. It is a literal rather than a value read once and compared
// against itself, because a restart cannot tell the difference: both sides of a
// before/after comparison move together, so a build whose grid counted from some
// other instant would publish two identical wrong documents and pass. The literal
// is what catches that, and it is what a second node's document will be held
// against when HA has a byte-identity gate.
const epochGridAvailabilityStartTime = `availabilityStartTime="1970-01-01T00:00:00Z"`

// publishedGrid fetches the MPD and returns the availabilityStartTime attribute
// as published, with the document beside it for evidence.
func publishedGrid(t *testing.T, h *Harness, label string) (string, []byte) {
	t.Helper()
	body, status, err := h.get(h.public, h.publicBase+"/channels/ladder/dash/manifest.mpd")
	if err != nil || status != 200 {
		t.Fatalf("%s MPD status=%d err=%v\n%s", label, status, err, body)
	}
	attribute := availabilityStartTimeAttribute.FindString(string(body))
	if attribute == "" {
		t.Fatalf("%s MPD carries no availabilityStartTime\n%s", label, body)
	}
	return attribute, body
}

// advertisedDepth is @timeShiftBufferDepth read off a published MPD. The depth
// is truncated to whole grid positions before it is written, so on this
// harness's two-second grid it always spells as whole minutes and whole seconds;
// the seconds are parsed as a decimal anyway, because a grid whose d is not a
// whole number of seconds would legitimately produce a fraction and a parse that
// refused one would be diagnosing the wrong thing.
func advertisedDepth(t *testing.T, document []byte) time.Duration {
	t.Helper()
	match := advertisedDepthAttribute.FindStringSubmatch(string(document))
	if match == nil {
		t.Fatalf("the MPD carries no timeShiftBufferDepth this build could have written\n%s", document)
	}
	var depth time.Duration
	if match[1] != "" {
		minutes, err := strconv.Atoi(match[1])
		if err != nil {
			t.Fatalf("timeShiftBufferDepth minutes %q: %v", match[1], err)
		}
		depth += time.Duration(minutes) * time.Minute
	}
	if match[2] != "" {
		seconds, err := strconv.ParseFloat(match[2], 64)
		if err != nil {
			t.Fatalf("timeShiftBufferDepth seconds %q: %v", match[2], err)
		}
		depth += time.Duration(seconds * float64(time.Second))
	}
	return depth
}

var advertisedDepthAttribute = regexp.MustCompile(`timeShiftBufferDepth="PT(?:(\d+)M)?(?:([0-9]+(?:\.[0-9]+)?)S)?"`)

// requireOneAdvertisedWindow is dev-39's claim, measured, as dev-1018 restates it:
// the MPD's depth and the media playlist's oldest position describe one
// segment set at one moment, and the playlist lists the shorter of that depth
// and the channel's hlsWindow. DASH lists the window the node keeps and HLS
// lists hlsWindow of it, so where the two differ the playlist starts later by
// exactly the difference. Before the clamp they differed by a whole configured
// window after a restart — the MPD went on offering a minute the playlist had
// never listed — so the tolerance below has many positions of room to be wrong
// in and needs two.
//
// Two positions of slack, because the two documents are two requests: the depth
// is a duration measured at the MPD's publishTime and the playlist's oldest is
// an integer, so one position comes from the rounding between them, and the
// other from the playlist's packaged-through watermark holding its edge one
// below the MPD's predictive one.
func requireOneAdvertisedWindow(t *testing.T, h *Harness, label string) {
	t.Helper()
	_, document := publishedGrid(t, h, label+" window-agreement")
	listed, playlist, err := mediaPositions(h, "v1080")
	if err != nil || len(listed) == 0 {
		t.Fatalf("no media playlist to compare the advertised depth against: %v\n%s", err, playlist)
	}

	depth := advertisedDepth(t, document)
	hls := scenarioHLSWindow(t, h)
	positions := int64((min(depth, hls) + ladderSegmentDuration - 1) / ladderSegmentDuration)
	edge := listed[len(listed)-1].Number
	reach := edge + 1 - positions
	if drift := listed[0].Number - reach; drift < -2 || drift > 2 {
		t.Errorf("%s: the MPD advertises %v of depth and the channel's hlsWindow is %v, so the media "+
			"playlist reaches back to position %d, and it starts at %d — %d positions apart. The two "+
			"documents describe one segment set, and the playlist lists the shorter of the two "+
			"(dev-39, dev-1018)\n%s\n%s",
			label, depth, hls, reach, listed[0].Number, drift, document, playlist)
	}
}

// scenarioHLSWindow is how much of the window the scenario's HLS media playlist
// lists, read off the document the node was started with and worked out here
// from dev-1018's decision rather than by the product's own function, so the
// assertion is a statement about the published numbers: hlsWindow when the
// scenario writes it, otherwise config.DefaultHLSWindowSegments segments, and
// never more than the window.
func scenarioHLSWindow(t *testing.T, h *Harness) time.Duration {
	t.Helper()
	cfg, err := config.Load(config.FromFile(h.configPath))
	if err != nil {
		t.Fatalf("loading the scenario's own document %s: %v", h.configPath, err)
	}
	ladder := cfg.Channels["ladder"]
	hls := ladder.HLSWindow.Duration()
	if hls == 0 {
		hls = config.DefaultHLSWindowSegments * ladder.SegmentDuration.Duration()
	}
	return min(hls, ladder.Window.Duration())
}

// gridPositionAt is TIME-1's arithmetic and nothing else: the grid counts from
// the Unix epoch, so the position an instant falls in is the elapsed time divided
// by d. It is written here rather than imported so the assertion is a statement
// about the published numbers rather than a re-run of the product's own function.
func gridPositionAt(at time.Time, d time.Duration) int64 { return at.UnixNano() / int64(d) }

// TestANodeRestartRepublishesTheSameGrid is OUT-8's positive half, over a channel
// with no spill tier: the node is stopped and started under an untouched feed,
// and what it publishes afterwards has to be the same grid rather than a
// plausible new one.
//
// Four separate claims, because three of them pass on their own for the wrong
// reasons:
//
//   - The availabilityStartTime is byte-identical across the restart *and* is the
//     epoch literal. The first alone cannot fail on a moved grid — both sides move
//     together — and the second is what makes the comparison transferable to a
//     second node.
//   - The numbering continues. Both the pre- and post-restart live edges are the
//     position TIME-1's arithmetic puts "now" in, which is the assertion a
//     perturbed epoch actually fails, and the first position after the restart is
//     past the last one before it rather than a counter starting again.
//   - The manifest a player fetches after the restart is internally consistent. A
//     correct availabilityStartTime over an empty timeline is a broken restart
//     that this file's other claims would all pass, so the post-restart document
//     has to carry a Period and a SegmentTemplate, and every position it
//     advertises has to fetch.
//   - The DVR window is gone. Without a spill directory the ring left with the
//     process, so a URL a player held from before the restart is a 404 and the
//     advertised depth is what has been rebuilt since. This is the half
//     TestASpilledWindowSurvivesANodeRestart contradicts with segdir configured
//     — where since dev-119 the previous window is advertised as well as served —
//     and neither is a contract without the other. What spill buys is stated
//     exactly by the gap between these two tests, so a change that blurred it
//     would be a change to OUT-8.
func TestANodeRestartRepublishesTheSameGrid(t *testing.T) {
	t.Parallel()
	h := newHarness(t, "ladder")
	waitForLive(t, h, "v1080", "v720", "v540", "a-main")

	// A window deep enough that losing it is visible. ladder.cue.tmpl advertises
	// 20 s at d = 2 s, so ten positions is full; eight is full enough to make
	// "shrank to the live edge" a measurement rather than a rounding.
	var before []Position
	h.WaitFor(40*time.Second, "a RAM window deep enough for its loss to be measurable",
		func() (bool, string, error) {
			positions, body, err := mediaPositions(h, "v1080")
			before = positions
			return err == nil && len(positions) >= 8, fmt.Sprintf("%v\n%s", positionNumbers(positions), body), err
		})
	beforeAttribute, beforeMPD := publishedGrid(t, h, "pre-restart")
	oldest := before[0]
	baseline, baselineStatus, baselineErr := h.get(h.public, oldest.URI)
	if baselineErr != nil || baselineStatus != 200 || len(baseline) == 0 {
		t.Fatalf("the oldest advertised position did not serve before the restart: status=%d err=%v",
			baselineStatus, baselineErr)
	}
	liveEdge := before[len(before)-1].Number
	if want := gridPositionAt(time.Now(), ladderSegmentDuration); liveEdge < want-2 || liveEdge > want {
		t.Fatalf("the pre-restart live edge is position %d and the epoch grid puts now at %d; "+
			"the numbering is not the wall clock over d", liveEdge, want)
	}

	h.stopNode(os.Interrupt)
	restartedAt := time.Now()
	h.restartNode()
	waitForLive(t, h, "v1080", "v720", "v540", "a-main")

	afterAttribute, afterMPD := publishedGrid(t, h, "post-restart")
	if afterAttribute != beforeAttribute {
		t.Fatalf("availabilityStartTime is %s after the restart and was %s before it; the grid "+
			"origin moved across a restart (TIME-1)\nbefore:\n%s\nafter:\n%s",
			afterAttribute, beforeAttribute, beforeMPD, afterMPD)
	}
	if afterAttribute != epochGridAvailabilityStartTime {
		t.Fatalf("availabilityStartTime is %s, want the epoch literal %s; a restart cannot detect "+
			"a moved grid on its own because both sides move with it\n%s",
			afterAttribute, epochGridAvailabilityStartTime, afterMPD)
	}

	// Bounded by two segment durations plus the margin one completion needs: the
	// first post-restart position cannot exist before the boundary it covers has
	// passed, and until it does the playlist is legitimately a correct header with
	// nothing under it. That transient is the reason this waits for positions
	// rather than reading them once — and the reason it then requires them to
	// fetch, because the header alone was never the claim.
	var after []Position
	var report AvailabilityReport
	h.WaitFor(3*ladderSegmentDuration+10*time.Second,
		"an internally consistent manifest after the restart: a Period, a template, and positions that serve",
		func() (bool, string, error) {
			positions, playlist, err := mediaPositions(h, "v1080")
			if err != nil || len(positions) == 0 {
				return false, playlist, err
			}
			mpd, status, mpdErr := h.get(h.public, h.publicBase+"/channels/ladder/dash/manifest.mpd")
			if mpdErr != nil || status != 200 ||
				!strings.Contains(string(mpd), "<Period") ||
				!strings.Contains(string(mpd), "<SegmentTemplate") {
				return false, fmt.Sprintf("mpd status=%d\n%s", status, mpd), mpdErr
			}
			probe, probeErr := ProbeAvailability(t.Context(), h.public, positions)
			if probeErr != nil || probe.Plain404 != 0 || len(probe.Unexpected) != 0 {
				return false, fmt.Sprintf("%v probe=%+v\n%s", positionNumbers(positions), probe, playlist), probeErr
			}
			after, report = positions, probe
			return true, fmt.Sprintf("%v probe=%+v", positionNumbers(positions), probe), nil
		})
	requireCompleteAvailability(t, "post-restart v1080", after, report, nil)

	first, last := after[0].Number, after[len(after)-1].Number
	if resumed := gridPositionAt(restartedAt, ladderSegmentDuration); first < resumed {
		t.Errorf("the first position after the restart is %d and the grid puts the restart at %d; "+
			"the numbering did not resume where the wall clock says it should", first, resumed)
	}
	if first <= liveEdge {
		t.Errorf("the first position after the restart is %d and the last before it was %d; a "+
			"restart that renumbers is a restart a player cannot ride through", first, liveEdge)
	}
	if want := gridPositionAt(time.Now(), ladderSegmentDuration); last < want-2 || last > want {
		t.Errorf("the post-restart live edge is position %d and the epoch grid puts now at %d; "+
			"the recomputed numbering is not the wall clock over d", last, want)
	}

	// The DVR half. Without segdir the ring went with the process, so the URL a
	// player was holding is a 404 and the depth starts again from the live edge.
	lost, lostStatus, lostErr := h.get(h.public, oldest.URI)
	if lostErr != nil || lostStatus != 404 {
		t.Errorf("position %d served status=%d err=%v after a restart with no spill tier; the RAM "+
			"window cannot survive the process that held it", oldest.Number, lostStatus, lostErr)
	}
	if len(after) >= len(before) {
		t.Errorf("the advertised window is %d positions after the restart and was %d before it; "+
			"without segdir it has to shrink to what has been rebuilt since",
			len(after), len(before))
	}

	h.persistReport("node-restart-grid", map[string]any{
		"availabilityStartTime": afterAttribute,
		"windowBefore":          positionNumbers(before),
		"windowAfter":           positionNumbers(after),
		"liveEdgeBefore":        liveEdge,
		"restartedAtPosition":   gridPositionAt(restartedAt, ladderSegmentDuration),
		"lostPosition":          oldest.Number,
		"lostStatus":            lostStatus,
		"lostBaselineBytes":     len(lost) + len(baseline),
		"availability":          report,
	})
	h.Close()
}
