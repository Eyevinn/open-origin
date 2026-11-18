//go:build live

package live

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// This file is M2's live lane: the always-on channel's switchover, its
// continuity, its debounce, partial loss and its deadline, measured against a
// real ffmpeg feed and a real node rather than in process. internal/channel
// already asserts every one of these properties against a scripted clock, and
// that is the point of running them again here — the scripted arms cannot see
// the two things only a running channel has, which are a detector tick of
// nonzero width and an ingest whose last real unit arrives when it arrives.
//
// The reference instant, and why it is the tap and not the metric. Every timing
// claim below is measured from the moment the harness closed the tap, because
// that is the only instant in the run that corresponds to "the input stopped".
// Reading it off the channel's own DEGRADED edge instead would measure the
// timeout against a number the same detector produced, and would hide the
// presence threshold entirely.
//
// What these scenarios deliberately do not do is expect a transport-driven
// switchover. UDP is connectionless: closing the tap leaves the node's socket
// bound and silent, no read fails, and no api.SourceLost is delivered — so
// every outage here travels the silence clause, which is the ordinary path on
// M1's transports and will stay so until M3's SRT and eRTMP arrive. A live test
// that asserted an immediate transport-driven fill would be asserting something
// that cannot happen, which is worse than a test that fails.

// timelineRecord is one `timeline event` line out of the node's log. The node
// logs every timeline event through pkg/api's own codec (cmd/fluxpackr's
// logTimeline), so the payload here is the same JSON an external timeline
// adapter would store — which is what makes the log an acceptable observer for
// a timeline claim and not a stand-in for one.
//
// Logged and At are both kept because they are different facts and the
// switchover criterion needs both: Logged is when the channel *decided*, At is
// the instant the decision is *about*. For a filler span those two are up to a
// loss timeout apart by design, and a record that conflated them could not say
// so.
type timelineRecord struct {
	Logged  time.Time
	At      time.Time
	Channel string
	Kind    string
	Type    string
	Payload map[string]any
}

func timelineRecords(t *testing.T, h *Harness) []timelineRecord {
	t.Helper()
	var records []timelineRecord
	for _, line := range strings.Split(processText(h.node), "\n") {
		fields := timelineLine.FindStringSubmatch(strings.TrimRight(line, "\r"))
		if fields == nil {
			continue
		}
		logged, loggedErr := time.Parse("2006-01-02T15:04:05.999Z", fields[1])
		at, atErr := time.Parse(time.RFC3339, fields[3])
		payload, unquoteErr := strconv.Unquote(fields[6])
		if loggedErr != nil || atErr != nil || unquoteErr != nil {
			t.Fatalf("a timeline line did not parse (logged=%v at=%v unquote=%v):\n%s", loggedErr, atErr, unquoteErr, line)
		}
		record := timelineRecord{Logged: logged, At: at, Channel: fields[2], Kind: fields[4], Type: fields[5]}
		if err := json.Unmarshal([]byte(payload), &record.Payload); err != nil {
			t.Fatalf("a timeline payload did not parse (%v):\n%s", err, payload)
		}
		records = append(records, record)
	}
	return records
}

// withoutFillerJoins drops each filler.opened written while a span of its
// Configuration was already open. Such a row is a track joining that span
// (#566) — partial loss becoming whole loss, or one leg of a whole loss declared
// a tick after another — and not a span of its own, so a lane that counts
// filler.opened rows as spans counts them through this. It drops each
// filler.closed naming tracks too: those tracks leaving a span that stays open
// (#664), one leg of a whole loss coming back a tick before another, and not
// the span's close, so a lane counts filler.closed rows through it as well.
func withoutFillerJoins(records []timelineRecord) []timelineRecord {
	var spans []timelineRecord
	open := map[any]bool{}
	for _, record := range records {
		switch record.Type {
		case "filler.opened":
			if open[record.Payload["configID"]] {
				continue
			}
			open[record.Payload["configID"]] = true
		case "filler.closed":
			if tracks, _ := record.Payload["tracks"].([]any); len(tracks) > 0 {
				continue
			}
			open[record.Payload["configID"]] = false
		}
		spans = append(spans, record)
	}
	return spans
}

func recordsOfType(records []timelineRecord, eventType string) []timelineRecord {
	var matching []timelineRecord
	for _, record := range records {
		if record.Type == eventType {
			matching = append(matching, record)
		}
	}
	return matching
}

// payloadInstant reads one RFC 3339 field out of an event payload. It fails
// rather than returning a zero time: a missing instant would otherwise make
// every comparison against it read as a huge negative interval, which is a
// green assertion in the wrong direction.
func payloadInstant(t *testing.T, record timelineRecord, field string) time.Time {
	t.Helper()
	raw, ok := record.Payload[field].(string)
	if !ok {
		t.Fatalf("%s carries no %s: %v", record.Type, field, record.Payload)
	}
	instant, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		t.Fatalf("%s %s = %q: %v", record.Type, field, raw, err)
	}
	return instant
}

// fillerAlarmLine is the max-filler transition the detector announces when it
// declares a channel dead (internal/channel's declareDead).
var fillerAlarmLine = regexp.MustCompile(
	`msg="the channel has been wholly on filler past its maximum[^"]*" channel=(\S+) ` +
		`at=(\S+) since=(\S+) elapsed=(\S+) `)

// fillerAlarm is the newest max-filler alarm in the node's log: the span the
// deadline was counted over, as an interval and as two instants.
type fillerAlarm struct {
	// At and Since are the span's ends as the wall clock will admit them, and
	// they are what a reader correlates against filler.opened or another node's
	// log. Their difference is *not* Elapsed — see Elapsed.
	At, Since time.Time

	// Elapsed is how long the channel had been wholly on filler, as the node
	// measured it. It is the reading the deadline was applied to and the only
	// one an assertion about the deadline may use: the detector compares two
	// instants it took from its clock, Go's instants carry a monotonic reading
	// that their comparisons prefer, and no rendering of an instant can show it.
	// Subtracting At and Since instead measures the same span through a wall
	// clock that NTP is slewing underneath it, which at the few tens of ppm that
	// is ordinary comes out a millisecond or so short over 30 s — every time,
	// far too small to see and far too systematic to be jitter. That is #62.
	Elapsed time.Duration
}

// readFillerAlarm reads the newest max-filler alarm out of the node's log.
//
// A missing line is a retry rather than a failure: the gauge and the line are
// written on one tick, but the gauge is scraped over HTTP and a scrape can land
// between the two.
func readFillerAlarm(t *testing.T, h *Harness) (alarm fillerAlarm, found bool) {
	t.Helper()
	for _, line := range strings.Split(processText(h.node), "\n") {
		fields := fillerAlarmLine.FindStringSubmatch(strings.TrimRight(line, "\r"))
		if fields == nil {
			continue
		}
		at, atErr := time.Parse(time.RFC3339Nano, fields[2])
		since, sinceErr := time.Parse(time.RFC3339Nano, fields[3])
		elapsed, elapsedErr := time.ParseDuration(fields[4])
		if atErr != nil || sinceErr != nil || elapsedErr != nil {
			t.Fatalf("a max-filler alarm line did not parse (at=%v since=%v elapsed=%v):\n%s",
				atErr, sinceErr, elapsedErr, line)
		}
		alarm, found = fillerAlarm{At: at, Since: since, Elapsed: elapsed}, true
	}
	return alarm, found
}

// waitForFillerState is the switchover observation, and it returns both readings
// the criterion asks for: when the metric flipped, as this process saw it, and
// the filler.opened record the channel wrote.
func waitForFillerState(t *testing.T, h *Harness) (metricAt time.Time, opened timelineRecord) {
	t.Helper()
	h.WaitFor(30*time.Second, "channel_state FILLER together with a filler.opened record", func() (bool, string, error) {
		body, err := h.metrics()
		if err != nil {
			return false, string(body), err
		}
		if !strings.Contains(string(body), `fluxpackr_channel_state{channel="ladder",state="FILLER"} 1`) {
			return false, "state not yet FILLER", nil
		}
		metricAt = time.Now()
		records := recordsOfType(withoutFillerJoins(timelineRecords(t, h)), "filler.opened")
		if len(records) == 0 {
			return false, "FILLER reported with no filler.opened record", nil
		}
		opened = records[len(records)-1]
		return true, fmt.Sprintf("filler.opened at=%s", opened.At), nil
	})
	return metricAt, opened
}

// fillerTransitions counts the state.change records that enter or leave FILLER.
//
// It is not the state.change count. A genuinely flapping input also moves a
// channel between LIVE and DEGRADED as presence loses and regains a track, and
// that churn is honest reporting about the input rather than a switchover: no
// producer changes, no timeline span opens, and no player sees anything. The
// criterion bounds the transitions the switchover makes, so those are what this
// counts, and the rest is logged.
func fillerTransitions(records []timelineRecord) (into, outOf int, states []string) {
	previous := ""
	for _, record := range recordsOfType(records, "state.change") {
		state, _ := record.Payload["state"].(string)
		states = append(states, state)
		switch {
		case state == "FILLER" && previous != "FILLER":
			into++
		case previous == "FILLER" && state != "FILLER":
			outOf++
		}
		previous = state
	}
	return into, outOf, states
}

func fetchInitDigest(t *testing.T, h *Harness, configID, track string) [32]byte {
	t.Helper()
	body, status, err := h.get(h.public, h.publicBase+"/channels/ladder/"+configID+"/"+track+"/init-1.mp4")
	if err != nil || status != 200 {
		t.Fatalf("init for %s/%s: status=%d err=%v", configID, track, status, err)
	}
	return sha256.Sum256(body)
}

// configIDInForce reads the Configuration a media playlist's EXT-X-MAP points
// at, so an init comparison is made against the identity the channel is
// actually publishing rather than against a hardcoded "1".
func configIDInForce(t *testing.T, h *Harness, track string) string {
	t.Helper()
	_, playlist, err := mediaPositions(h, track)
	if err != nil {
		t.Fatalf("reading %s playlist: %v", track, err)
	}
	match := regexp.MustCompile(`#EXT-X-MAP:URI="\.\./([^/]+)/`).FindStringSubmatch(playlist)
	if match == nil {
		t.Fatalf("%s playlist carries no EXT-X-MAP:\n%s", track, playlist)
	}
	return match[1]
}

// TestALostInputFillsAndComesBackWithoutOverlappingANumber is the switchover
// criterion, run twice over the one thing that decides whether recovery opens a
// new Interval: whether the returning input re-anchors.
//
// The two arms exist because the criterion says recovery yields "a new
// Interval", and on a real feed that is true of one of the two recoveries an
// operator actually sees. A tap that closes and reopens under a *running*
// encoder returns PTS that continues the anchor already in force, so TIME-8 has
// nothing to re-anchor and the timeline is filler.closed and nothing else. An
// encoder that died and came back is a new PTS base, and that recovery does open
// an Interval. Asserting only the second would have left the first — the
// commoner outage of the two — unmeasured, and asserting the second's shape on
// the first would have failed for a correct channel.
func TestALostInputFillsAndComesBackWithoutOverlappingANumber(t *testing.T) {
	t.Parallel()
	// restore answers with the instant the input came back, and both arms read it
	// off the taps rather than off a clock beside the restore. Neither arm could
	// be trusted to do otherwise: the encoder arm had only ffmpeg's `frame=`
	// progress line to go on, which is written on ffmpeg's cadence and lags the
	// first packet by more as the machine gets busier, and the tap arm's
	// `time.Now()` sat on a goroutine that had just blocked handing a socket over
	// and could be scheduled back long after the taps beside it had forwarded.
	// Both errors run one way — later than the truth — and every millisecond of
	// them comes off the hysteresis measured below. See armLegReturns in
	// harness_live_test.go for the measurements.
	for _, arm := range []struct {
		name            string
		lose            func(*Harness)
		restore         func(*Harness) time.Time
		wantNewInterval bool
	}{
		{
			// The arm #51's mutation round read as blind to the recovery
			// hysteresis. It is not the arm that is blind: what holds either
			// arm's recovery margin is stated, and measured, at the hysteresis
			// assertion below (#59).
			"a reopened tap under a running encoder",
			func(h *Harness) { h.cutLeg("hi"); h.cutLeg("mid") },
			func(h *Harness) time.Time {
				h.restoreLeg("hi")
				h.restoreLeg("mid")
				return h.legsReturnedAt("hi", "mid")
			},
			false,
		},
		{
			"an encoder that died and returned",
			func(h *Harness) { h.stopFeed() },
			func(h *Harness) time.Time {
				h.armLegReturns("hi", "mid")
				h.restartFeed()
				return h.legsReturnedAt("hi", "mid")
			},
			true,
		},
	} {
		t.Run(arm.name, func(t *testing.T) {
			t.Parallel()
			h := newHarness(t, "filler")
			// Required once the span has closed, and only where the fill wrote a
			// position the return owns (#913):
			// an encoder whose return re-anchors on a boundary before the fill's
			// next tick owns that position, the span closes at its anchor, and
			// nothing is dropped (gate 7a5f771d, #2070).
			returnsReason := "the input comes back into positions the fill wrote over its loss: 144 to 181 units in the " +
				"run that first counted it"
			h.expectsFillerReturnDiscards(boundedByEvents, returnsReason)
			if arm.wantNewInterval {
				h.expectsReanchors("ladder", 1, "encoder return", boundedByEvents, "the encoder that returned begins a "+
					"timeline of its own: one re-anchor in the one archived run, the survey of #1674")
				h.expectsReanchorDiscards(boundedByEvents, "the encoder that returned is re-anchored on, and the units of the new session that no "+
					"Interval can place, ahead of its first IDR or below its boundary, are discarded: 1 unit "+
					"in the run that first counted it (#645)")
			}
			waitForLive(t, h, "v720", "a-main")
			waitForPublishedHLSPlaylists(t, h)
			segment := 2 * time.Second
			configID := configIDInForce(t, h, "v720")
			initBefore := fetchInitDigest(t, h, configID, "v720")
			intervalsBefore := len(recordsOfType(timelineRecords(t, h), "interval.opened"))
			restartsBefore, ok, metrics, err := h.metric(`fluxpackr_channel_restarts_total{channel="ladder"}`)
			if err != nil || !ok {
				t.Fatalf("restart baseline: present=%t err=%v\n%s", ok, err, metrics)
			}
			live, _, err := mediaPositions(h, "v720")
			if err != nil || len(live) == 0 {
				t.Fatalf("no live positions before the cut: %v", err)
			}
			lastLive := live[len(live)-1].Number

			arm.lose(h)
			// Taken after the loss and not before it: cutLeg is instantaneous
			// but stopFeed waits for the encoder to be gone, and a reference
			// instant that included that wait would charge the detector for the
			// harness's own teardown.
			lost := time.Now()
			metricAt, opened := waitForFillerState(t, h)

			// The metric reading, and the one place these scenarios do not meet
			// the criterion as written. The deadline backstop is polled twice a
			// segment (Sink.deadlineCheckInterval), so the first tick at which
			// the measured gap has reached the loss timeout is up to d/2 after
			// the timeout itself. 2·d is what the criterion asks for; 2·d + d/2
			// is what the shipped cadence can hold, and it is asserted here as
			// the bound with the observer's own 100 ms poll and one HTTP scrape
			// added, so that a regression to 8 s still fails while a run that
			// lands on the wrong side of one tick does not.
			//
			// Nothing is lost by it. fillFrom backfills from where the media
			// stopped rather than from the tick that noticed, so the tick moves
			// the metric's edge and not the output — which is why the timeline
			// reading below is the strict one.
			metricDelay := metricAt.Sub(lost)
			if bound := 2*segment + segment/2 + 500*time.Millisecond; metricDelay > bound {
				t.Fatalf("channel_state reached FILLER %s after the input stopped, past 2·d+d/2 plus observation = %s", metricDelay, bound)
			}
			t.Logf("FILLER metric %s after the input stopped (2·d = %s, detector tick = %s)", metricDelay, 2*segment, segment/2)

			// The timeline reading, which is the stronger of the two: the span
			// is dated from the instant the media stopped, not from the tick
			// that noticed, so a catch-up view regenerating this Configuration
			// sees no interval of grid nothing accounts for.
			openedFrom := payloadInstant(t, opened, "from")
			if openedFrom.After(lost.Add(2*segment)) || openedFrom.Before(lost.Add(-2*segment)) {
				t.Fatalf("filler.opened from = %s, more than 2·d from the input stopping at %s", openedFrom, lost.UTC())
			}
			if lag := opened.Logged.Sub(openedFrom); lag < 0 {
				t.Fatalf("filler.opened was logged at %s, before the instant %s it is about", opened.Logged, openedFrom)
			}
			t.Logf("filler.opened from=%s, dated %s before the decision at %s", openedFrom, opened.Logged.Sub(openedFrom), opened.Logged)

			// Slate is going out, on both declared tracks, and the positions it
			// produced are served rather than merely counted.
			h.WaitFor(20*time.Second, "both declared tracks producing filler", func() (bool, string, error) {
				body, err := h.metrics()
				values := ParseMetrics(body)
				video := values[`fluxpackr_segments_filled_total{channel="ladder",track="v720"}`]
				audio := values[`fluxpackr_segments_filled_total{channel="ladder",track="a-main"}`]
				return video > 0 && audio > 0, fmt.Sprintf("filled v720=%.0f a-main=%.0f", video, audio), err
			})
			var filled []Position
			h.WaitFor(20*time.Second, fmt.Sprintf("an advertised v720 position above the last live one, %d", lastLive), func() (bool, string, error) {
				positions, playlist, err := mediaPositions(h, "v720")
				if err != nil {
					return false, playlist, err
				}
				filled = filled[:0]
				for _, position := range positions {
					if position.Number > lastLive {
						if position.Gap {
							return false, playlist, fmt.Errorf("position %d during a filler span is advertised EXT-X-GAP", position.Number)
						}
						filled = append(filled, position)
					}
				}
				return len(filled) >= 2, fmt.Sprintf("filled positions %v", positionNumbers(filled)), nil
			})
			report, err := ProbeAvailability(t.Context(), h.public, filled)
			requireCompleteAvailability(t, "filled v720", filled, report, err)

			restored := arm.restore(h)
			waitForLive(t, h, "v720", "a-main")
			var closed []timelineRecord
			h.WaitFor(30*time.Second, "a filler.closed record", func() (bool, string, error) {
				closed = recordsOfType(withoutFillerJoins(timelineRecords(t, h)), "filler.closed")
				return len(closed) == 1, fmt.Sprintf("filler.closed records=%d", len(closed)), nil
			})
			closedTo := payloadInstant(t, closed[0], "to")
			if closedTo.Before(openedFrom) {
				t.Fatalf("filler.closed to = %s, before the span opened at %s", closedTo, openedFrom)
			}
			if returnLandedInFill(t, h, intervalsBefore) {
				h.expectsFillerReturnDiscards(requiredAtEvents, returnsReason)
			} else {
				t.Logf("the return re-anchored on the boundary after the fill's last position, so the fill wrote " +
					"no position it owns and sink is bounded but not required to move")
			}
			// The hysteresis is a floor under the recovery, and it is asserted
			// against the decision instant rather than against `to`: `to` is a
			// grid instant and may round down below the debounce it stands for,
			// so comparing it would be asserting the grid.
			//
			// What the floor is made of is max(recovery window, anti-flap
			// window) and not the recovery window alone, because both are the
			// one `filler.hysteresis` knob (schema channel.cue, fillerPolicy in
			// internal/channel/loss.go): decide() will not believe a recovery
			// until real media has run for a whole window, and settled() will
			// not let a track transition twice inside one — and the track's last
			// transition here is the one that opened this span. Whichever of the
			// two expires later is what this assertion measures, and which one
			// that is depends on how long the slate phase above ran before the
			// restore, not on which arm is running.
			//
			// Measured 2026-09-11 (#59), narrowing only the recovery window to
			// Hysteresis/4 and leaving settled() whole — #51's mutation — over
			// four rounds of both arms, `held` per round:
			//
			//	a reopened tap under a running encoder   5.909 4.951 5.931 5.884
			//	an encoder that died and returned        5.725 5.745 4.709 5.709
			//
			// against 5.652-5.986 over six unmutated arms. Six of the eight
			// mutant arms land inside the unmutated band: the quartered recovery
			// window is invisible to them because settled() is holding the
			// floor. The two below 5s are the rounds whose slate phase ran long
			// enough that settled() had already expired, and they are one arm
			// each — so the asymmetry #51 recorded (tap blind, encoder failing)
			// is a timing sample and not a property of the tap arm.
			//
			// Which is why this stays one knob and one assertion: raising
			// `filler.hysteresis` for a noisier contribution path moves both
			// windows together, and neither arm can say which of them moved.
			if held := closed[0].Logged.Sub(restored); held < 5*time.Second {
				t.Fatalf("the span closed %s after the input returned, inside the 5s hysteresis — "+
					"which is max(recovery window, anti-flap window since the span's own transition at %s), "+
					"both read off filler.hysteresis, so either may be what moved",
					held, opened.Logged)
			}
			t.Logf("filler.closed to=%s, %s of span, decided %s after the input returned", closedTo, closedTo.Sub(openedFrom), closed[0].Logged.Sub(restored))

			// The Interval claim, per arm. A count is read on both sides
			// rather than asserted absent, because "no interval.opened was ever
			// logged" and "the count held steady" are different claims and only
			// the second is the one being made.
			intervals := recordsOfType(timelineRecords(t, h), "interval.opened")
			if arm.wantNewInterval && len(intervals) <= intervalsBefore {
				t.Fatalf("a re-anchoring recovery opened no new Interval: %d before, %d after", intervalsBefore, len(intervals))
			}
			if !arm.wantNewInterval && len(intervals) != intervalsBefore {
				t.Fatalf("a continuous recovery opened %d Interval(s) it had no anchor for: %d before, %d after", len(intervals)-intervalsBefore, intervalsBefore, len(intervals))
			}

			// Zero overlapping numbers, and one init across the whole cycle.
			assertNoRepeatedPosition(t, h, "v720")
			assertNoRepeatedPosition(t, h, "a-main")
			assertPublishedBytesAreStable(t, h, segment, "v720", "a-main")
			if after := fetchInitDigest(t, h, configIDInForce(t, h, "v720"), "v720"); after != initBefore {
				t.Fatalf("the v720 init changed across the filler span: %x -> %x", initBefore, after)
			}
			restartsAfter, ok, metrics, err := h.metric(`fluxpackr_channel_restarts_total{channel="ladder"}`)
			if err != nil || !ok || restartsAfter != restartsBefore {
				t.Fatalf("channel restarts moved %.0f -> %.0f (present=%t err=%v)\n%s", restartsBefore, restartsAfter, ok, err, metrics)
			}
			// And the positions the cycle left behind are whole. Every
			// assertion above this one reads numbers, states and digests; a
			// recovery that published a position holding one frame would
			// satisfy all of them (#84).
			assertHealthyPositionsAreWhole(t, h, timelineRecords(t, h), segment, "v720", "a-main")
			h.Close()
		})
	}
}

// returnLandedInFill reports whether the feed that came back after channel
// ladder's first filler span brought media for a position the fill had written,
// which is the only media live-wins drops on sink (#913): where it reads true,
// sink is required to move. Either of two shapes says so. The span closed past
// the anchor of the Interval in force (fillWroteReturnPosition). Or the return
// re-anchored: its span then closes at its anchor whether or not the fill wrote
// a position it owns, and the Interval tells the two apart, since its anchor is
// pushed past the positions the fill wrote while `opened` stays on the boundary
// the anchor snapped to (Sink.reanchor). So one of the Intervals opened after
// the first intervalsBefore begins before its anchor. A return that beat the
// fill's tick opens on its anchor and drops nothing (#913).
func returnLandedInFill(t *testing.T, h *Harness, intervalsBefore int) bool {
	t.Helper()
	wrote, err := fillWroteReturnPosition(processText(h.node), "ladder")
	if err != nil {
		t.Fatalf("reading whether the fill wrote a position the return owns: %v", err)
	}
	if wrote {
		return true
	}
	for _, interval := range recordsOfType(timelineRecords(t, h), "interval.opened")[intervalsBefore:] {
		anchor, _ := interval.Payload["anchor"].(map[string]any)
		at, err := time.Parse(time.RFC3339, fmt.Sprint(anchor["at"]))
		if err != nil {
			t.Fatalf("interval.opened carries no anchor instant (%v): %v", err, interval.Payload)
		}
		if payloadInstant(t, interval, "opened").Before(at) {
			return true
		}
	}
	return false
}

// assertNoRepeatedPosition re-reads the playlist and requires that the numbers
// it advertises are strictly increasing and contiguous.
func assertNoRepeatedPosition(t *testing.T, h *Harness, track string) {
	t.Helper()
	positions, playlist, err := mediaPositions(h, track)
	if err != nil {
		t.Fatalf("reading %s playlist: %v", track, err)
	}
	for i := 1; i < len(positions); i++ {
		if positions[i].Number != positions[i-1].Number+1 {
			t.Fatalf("%s advertises %d after %d:\n%s", track, positions[i].Number, positions[i-1].Number, playlist)
		}
	}
}

// assertPublishedBytesAreStable is "zero overlapping segment numbers" as an
// observer outside the process can put it.
//
// Overlap is a claim about producers, and the store is where it is decided;
// internal/channel asserts it there. What reaches a client is narrower and is
// the part that matters to one: a position, once published, is those bytes. If
// the ingest and the generator both wrote a grid position, the second write is
// either refused — and nothing changes — or taken, and the bytes a client
// fetched a moment ago are not the bytes it would fetch now. The playlist cannot
// show that, because a position appears in it exactly once either way.
//
// So every advertised position is hashed twice, a segment duration apart, and
// required to be identical. It is deliberately run after recovery, when both
// producers have served the same span within one window.
func assertPublishedBytesAreStable(t *testing.T, h *Harness, gap time.Duration, tracks ...string) {
	t.Helper()
	first := map[string][32]byte{}
	for pass := range 2 {
		if pass == 1 {
			time.Sleep(gap)
		}
		for _, track := range tracks {
			configID := configIDInForce(t, h, track)
			positions, _, err := mediaPositions(h, track)
			if err != nil {
				t.Fatalf("reading %s playlist: %v", track, err)
			}
			for _, position := range positions {
				key := fmt.Sprintf("%s/%d", track, position.Number)
				body, status, err := h.get(h.public,
					fmt.Sprintf("%s/channels/ladder/%s/%s/%d.m4s", h.publicBase, configID, track, position.Number))
				if err != nil || status != 200 {
					// Only a position both passes saw is being judged; one that
					// rolled out of the window between them is not evidence.
					continue
				}
				digest := sha256.Sum256(body)
				if pass == 0 {
					first[key] = digest
					continue
				}
				if before, seen := first[key]; seen && before != digest {
					t.Fatalf("%s changed between two reads %s apart: %x -> %x — a published position was written twice",
						key, gap, before, digest)
				}
			}
		}
	}
	if len(first) == 0 {
		t.Fatalf("no position was readable twice, so nothing was compared")
	}
	t.Logf("%d positions unchanged across two reads %s apart", len(first), gap)
}

// waitForFilledSegments polls until the slate generator has produced for every
// named track, and it is the precondition observeAcrossSpan's *first* sample
// owes a filler span.
//
// channel_state = FILLER is not that precondition. The state is set on the
// detector tick that decides the input is gone, and on that tick the fill has
// not yet completed a segment on every track — so the first scrape after
// waitForFillerState can read a freshness that is the age of the track's last
// *live* completion, which is the loss timeout plus a tick, and on this grid
// that is around 4.7 s against a d + d/4 bound of 2.5 s. It is the loss timeout
// doing its job, read as if it were the fill falling behind.
//
// Measured: twelve parallel runs of TestAMinuteOfFillerIsContinuous produced two
// failures at 4.696 s and 4.715 s, and instrumenting every poll above the bound
// showed both of them at poll 0 and nothing above 2.0 s for the remaining ~128
// polls of the span. Under the default LIVE_PARALLEL it does not appear at all.
//
// The two sibling scenarios in this file never had the problem because they
// already wait on segments_filled_total before they start observing; this is
// that same wait, named, for the one that did not.
//
// **It is a precondition for the first span of a channel and for no other one.**
// segments_filled_total is cumulative, so from the second span onward "above
// zero" is true before the input has even been noticed missing, and a caller
// that starts observing on it samples the head of the span — the positions the
// deadline backstop ruled on before the fill reached back, which are correctly
// EXT-X-GAP. Every scenario in this file fills once, so every one of them is
// entitled to this. A scenario that fills repeatedly wants
// waitForFillToAdvance (hevc_live_test.go), which takes the count from before
// the cut; #109's twenty-cycle lane read four of four polls gapped at cycle 5
// on a perfectly behaved channel before it did.
func waitForFilledSegments(t *testing.T, h *Harness, tracks ...string) {
	t.Helper()
	h.WaitFor(30*time.Second, "the slate generator producing on every named track", func() (bool, string, error) {
		body, err := h.metrics()
		if err != nil {
			return false, string(body), err
		}
		values := ParseMetrics(body)
		ready := true
		observed := make([]string, 0, len(tracks))
		for _, track := range tracks {
			filled := values[`fluxpackr_segments_filled_total{channel="ladder",track="`+track+`"}`]
			ready = ready && filled > 0
			observed = append(observed, fmt.Sprintf("%s filled=%.0f", track, filled))
		}
		return ready, strings.Join(observed, " "), nil
	})
}

// spanObservation is what observeAcrossSpan accumulates while a scenario runs:
// every position number any poll saw, the worst freshness any poll read, and
// whether any playlist ever carried an EXT-X-GAP.
type spanObservation struct {
	numbers        map[int64]int
	worstFreshness map[string]float64
	polls          int
	gaps           int
	// firstEdge and lastEdge are the newest position the first track's
	// playlist listed at the first poll and at the last, so a caller can say
	// the span advanced rather than only that it never read a gap (#968).
	firstEdge, lastEdge int64
	// gapped is every (track, position) any poll saw advertised EXT-X-GAP. It
	// is the positions and not a count because a gap inside a materialised
	// filler span is a finding, and a finding needs its coordinates: which
	// rendition, which grid positions, and — once they are known — whether the
	// origin serves them or refuses them, which is the difference between a
	// player skipping a segment and a player fetching a 404.
	gapped map[string][]int64
}

func (o spanObservation) gappedTracks() string {
	var described []string
	for track, positions := range o.gapped {
		described = append(described, fmt.Sprintf("%s%v", track, positions))
	}
	slices.Sort(described)
	return strings.Join(described, " ")
}

// observeAcrossSpan polls the playlists and the freshness gauges for a whole
// scenario phase. It is a poll rather than a pair of endpoint reads because the
// continuity criterion is a claim about *throughout* — a numbering that breaks
// and heals between two reads, or a freshness that spikes for one segment, is
// invisible to endpoints and is precisely the defect worth finding.
func observeAcrossSpan(t *testing.T, h *Harness, phase time.Duration, tracks ...string) spanObservation {
	t.Helper()
	observation := spanObservation{numbers: map[int64]int{}, worstFreshness: map[string]float64{}, gapped: map[string][]int64{}}
	deadline := time.Now().Add(phase)
	for time.Now().Before(deadline) {
		body, err := h.metrics()
		if err != nil {
			t.Fatalf("metrics during the span: %v", err)
		}
		values := ParseMetrics(body)
		for _, track := range tracks {
			key := `fluxpackr_segment_freshness_seconds{channel="ladder",track="` + track + `"}`
			freshness, present := values[key]
			if !present {
				t.Fatalf("%s reports no freshness during the span:\n%s", track, body)
			}
			if freshness > observation.worstFreshness[track] {
				observation.worstFreshness[track] = freshness
			}
			positions, playlist, err := mediaPositions(h, track)
			if err != nil {
				t.Fatalf("reading %s playlist during the span: %v", track, err)
			}
			if strings.Contains(playlist, "#EXT-X-GAP") {
				observation.gaps++
			}
			for _, position := range positions {
				if position.Gap && !slices.Contains(observation.gapped[track], position.Number) {
					observation.gapped[track] = append(observation.gapped[track], position.Number)
					slices.Sort(observation.gapped[track])
				}
				if track == tracks[0] {
					observation.numbers[position.Number]++
				}
			}
			if track == tracks[0] && len(positions) > 0 {
				observation.lastEdge = positions[len(positions)-1].Number
				if observation.polls == 0 {
					observation.firstEdge = observation.lastEdge
				}
			}
		}
		observation.polls++
		time.Sleep(500 * time.Millisecond)
	}
	return observation
}

// contiguous reports the numbers observed as a range, and the first hole in it.
func (o spanObservation) contiguous() (low, high int64, hole int64, ok bool) {
	seen := make([]int64, 0, len(o.numbers))
	for number := range o.numbers {
		seen = append(seen, number)
	}
	slices.Sort(seen)
	if len(seen) == 0 {
		return 0, 0, 0, false
	}
	for i := 1; i < len(seen); i++ {
		if seen[i] != seen[i-1]+1 {
			return seen[0], seen[len(seen)-1], seen[i-1], false
		}
	}
	return seen[0], seen[len(seen)-1], 0, true
}

// positionStart is where a grid position begins on the wall clock. Every grid in
// this tree counts from the Unix epoch (the Configuration's own
// availabilityStart is 1970-01-01T00:00:00Z), so a position number and a segment
// duration are the whole of it.
func positionStart(number int64, segment time.Duration) time.Time {
	return time.Unix(0, 0).UTC().Add(time.Duration(number) * segment)
}

// assertFreshnessHeld is the freshness criterion as an external poller can
// honestly make it.
//
// segment_freshness_seconds is now minus the instant the track last *completed*
// a segment, so its series is a sawtooth whose peak is one segment duration on a
// perfectly healthy channel — MON-11's own shape, carried since M1 as the
// observation that freshness uses completion time rather than the published
// segment's nominal end. A poller outside the process therefore reads a value
// marginally above d whenever a scrape lands just before a completion that is
// itself a few milliseconds late, and a live track does this as readily as a
// filled one: the reading that first found this was 2.006 s on the *live* video
// track of an audio-only outage.
//
// So a bound of exactly d asserted from here would be a claim about the
// poller's luck. The bound is d + d/4, and it is the bound the criterion is
// actually about: a fill that produces every other position, or stops, moves
// this to 2·d immediately, and 2·d is what this catches with room to spare.
// The measured worst is logged either way, because that number and not the
// verdict is what the record carries.
func assertFreshnessHeld(t *testing.T, observation spanObservation, segment time.Duration, phase string, tracks ...string) {
	t.Helper()
	bound := segment + segment/4
	for _, track := range tracks {
		worst := observation.worstFreshness[track]
		if worst >= bound.Seconds() {
			t.Fatalf("%s freshness reached %.3fs during %s, past d+d/4 = %s; a missed completion reads 2·d = %s",
				track, worst, phase, bound, 2*segment)
		}
		t.Logf("%s worst freshness %.3fs during %s (d = %s)", track, worst, phase, segment)
	}
}

// judgeGaps is what these scenarios do with an EXT-X-GAP they were not expecting,
// and it is deliberately two assertions rather than one refusal.
//
// The first is the one that is never allowed: a gap over a position the origin
// answers 200 for. That is the defect internal/packager's closeSegment comment
// records — a marker telling a client to skip bytes the origin will happily
// serve — and hls.js treats it as fatal. Nothing in this tree may produce one.
//
// The second bounds where a gap may appear at all. A partial loss has a seam at
// the head of its span: the deadline backstop gives a position 2·d of grace and
// the loss timeout is also 2·d, so the position the input died inside and the
// first position of the span are decided by two rules whose deadlines coincide.
// A gap there is the seam, and it is reported by name and by coordinate rather
// than tolerated silently. A gap anywhere else is a hole in a materialised
// filler span, which is the criterion failing, and it fails here.
func judgeGaps(t *testing.T, h *Harness, observation spanObservation, spanFrom time.Time, segment time.Duration) {
	t.Helper()
	if observation.gaps == 0 {
		return
	}
	var served, late []string
	for track, positions := range observation.gapped {
		for _, number := range positions {
			body, status, err := h.get(h.public, fmt.Sprintf("%s/channels/ladder/%s/%s/%d.m4s",
				h.publicBase, configIDInForce(t, h, track), track, number))
			if status == 200 {
				served = append(served, fmt.Sprintf("%s/%d served %d bytes behind an EXT-X-GAP", track, number, len(body)))
			}
			start := positionStart(number, segment)
			if start.Before(spanFrom.Add(-2*segment)) || start.After(spanFrom.Add(2*segment)) {
				late = append(late, fmt.Sprintf("%s/%d starts %s at %s, away from the span opening at %s (err=%v)",
					track, number, start.Sub(spanFrom), start, spanFrom, err))
			}
		}
	}
	slices.Sort(served)
	slices.Sort(late)
	if len(served) > 0 {
		t.Fatalf("an EXT-X-GAP was advertised over bytes the origin serves:\n  %s", strings.Join(served, "\n  "))
	}
	if len(late) > 0 {
		t.Fatalf("an EXT-X-GAP appeared inside a materialised filler span, away from its head:\n  %s", strings.Join(late, "\n  "))
	}
	t.Logf("%d of %d polls read an EXT-X-GAP at the head of the span, every one refused by the origin: %s",
		observation.gaps, observation.polls, observation.gappedTracks())
}

// TestAMinuteOfFillerIsContinuous is the continuity criterion, and every one of
// its four claims is read while the span is running rather than at its ends.
//
// A minute is the criterion's number and it is also the shortest span that can
// falsify the interesting failure: the grid is 2 s, so sixty seconds is thirty
// consecutive positions no encoder contributed a byte to, which is long enough
// for a fill cursor that drifts by one position per pass to lose a whole
// segment and for a freshness gauge fed by generated units to fall behind.
func TestAMinuteOfFillerIsContinuous(t *testing.T) {
	t.Parallel()
	h := newHarness(t, "filler")
	waitForLive(t, h, "v720", "a-main")
	waitForPublishedHLSPlaylists(t, h)
	waitForCompletedSegments(t, h, "v720", "a-main")
	segment := 2 * time.Second
	configID := configIDInForce(t, h, "v720")
	initBefore := map[string][32]byte{
		"v720":   fetchInitDigest(t, h, configID, "v720"),
		"a-main": fetchInitDigest(t, h, configID, "a-main"),
	}
	h.cutLeg("hi")
	h.cutLeg("mid")
	waitForFillerState(t, h)
	waitForFilledSegments(t, h, "v720", "a-main")

	observation := observeAcrossSpan(t, h, 65*time.Second, "v720", "a-main")
	low, high, hole, ok := observation.contiguous()
	if !ok {
		t.Fatalf("the filler span's numbering breaks after %d (observed %d..%d over %d polls)", hole, low, high, observation.polls)
	}
	if span := time.Duration(high-low+1) * segment; span < 60*time.Second {
		t.Fatalf("observed only %s of positions (%d..%d), want at least 60s", span, low, high)
	}
	if observation.gaps != 0 {
		t.Fatalf("%d of %d polls read an EXT-X-GAP inside a materialised filler span: %s", observation.gaps, observation.polls, observation.gappedTracks())
	}
	assertFreshnessHeld(t, observation, segment, "the filler span", "v720", "a-main")
	t.Logf("%d positions (%d..%d) over %d polls, worst freshness v720=%.3fs a-main=%.3fs",
		high-low+1, low, high, observation.polls, observation.worstFreshness["v720"], observation.worstFreshness["a-main"])

	// Byte-identical init. GEN-4's shared init is the property that lets a
	// player cross into slate without re-initialising, so it is hashed rather
	// than compared field by field: a decoder configuration that differs in any
	// byte is a new init as far as a player's source buffer is concerned.
	for _, track := range []string{"v720", "a-main"} {
		if after := fetchInitDigest(t, h, configIDInForce(t, h, track), track); after != initBefore[track] {
			t.Fatalf("the %s init changed inside the filler span: %x -> %x", track, initBefore[track], after)
		}
	}

	// Nothing the span advertised may 404, which is the claim the numbering
	// alone cannot make: a contiguous playlist over positions the origin
	// cannot serve is the failure a manifest-only assertion reads as green.
	positions, _, err := mediaPositions(h, "v720")
	if err != nil {
		t.Fatal(err)
	}
	report, err := ProbeAvailability(t.Context(), h.public, positions)
	requireCompleteAvailability(t, "filler-span v720", positions, report, err)
	h.Close()
}

// TestAFlappingInputDoesNotFlapTheChannel is the hysteresis criterion, in the
// two arms a 500 ms toggle can actually take.
//
// The first arm is the criterion read literally — toggle a healthy input every
// 500 ms for thirty seconds — and it measures a property of the *loss timeout*
// rather than of the hysteresis: no 500 ms silence ever reaches 2·d, so nothing
// is ever filled and there is nothing to debounce. That is a real measurement
// and it is worth having, but on its own it would be a vacuous test of
// hysteresis: it would pass identically against a channel with the debounce
// deleted.
//
// The second arm is the case the debounce exists for. The input is broken first,
// the channel goes to slate, and *then* it comes back for 500 ms at a time.
// Without hysteresis each of those thirty flickers ends the fill and the next
// silence reopens it; with a 5 s window none of them survives long enough to be
// believed, and the span stays open. Sixty transitions or one, from the same
// input.
func TestAFlappingInputDoesNotFlapTheChannel(t *testing.T) {
	t.Parallel()
	for _, arm := range []struct {
		name       string
		fillFirst  bool
		wantOpened int
		wantClosed int
	}{
		{"a healthy input flapping is absorbed by the loss timeout", false, 0, 0},
		{"an input flapping back onto a filling channel opens one span and closes it once", true, 1, 1},
	} {
		t.Run(arm.name, func(t *testing.T) {
			t.Parallel()
			h := newHarness(t, "filler")
			h.expectsTruncationDiscards(anyAmount, "each flap is a hole inside a position, which is cut short there: 675 to 701 units in the "+
				"run that first counted it")
			if arm.fillFirst {
				h.expectsFillerReturnDiscards(boundedByEvents, "the input flaps back onto a channel already filling: 34 to 66 units in the run that "+
					"first counted it")
				// A feed that started behind the clock and caught up during the
				// flap returns off its anchor and is re-anchored on (#1088): its
				// units ahead of the first IDR have no Interval. Whether it does
				// turns on load, so the bound is the re-anchors the timeline
				// shows, and a run with none is held at zero.
				h.expectsReanchorDiscards(boundedByEvents, "a return the feed's catch-up moved off its anchor is "+
					"re-anchored on, and its units ahead of the first IDR are discarded: 20 units of a-main and "+
					"18 of v720 in gate e39291df (#1303, #1088)")
				h.expectsReanchors("ladder", 1, "encoder return", boundedByEvents, "a feed that started behind the "+
					"clock and closed its lag during the flap is re-anchored on once, by the timing stage's own judgment "+
					"and not at the fill's close, and a feed that closed no lag is not: one in gate e39291df, at the end "+
					"of the 30 s of toggling, and none in 13 other archived passes, 4 of them under the #1674 sweep "+
					"(nights 2026-11-14 and 2026-11-16) and 9 read off the timeline's re-anchor count (nights "+
					"2026-11-10), never two (#2061, #1088)")
			}
			waitForLive(t, h, "v720", "a-main")
			waitForPublishedHLSPlaylists(t, h)
			if arm.fillFirst {
				h.cutLeg("hi")
				h.cutLeg("mid")
				waitForFillerState(t, h)
			}
			// The toggle. Thirty cycles of 500 ms is the criterion's shape; the
			// legs move together because a channel-level transition count is
			// what is being bounded, and moving one leg would measure a partial
			// loss instead.
			flap := time.Now()
			for cycle := 0; time.Since(flap) < 30*time.Second; cycle++ {
				if cycle%2 == 0 {
					h.cutLeg("hi")
					h.cutLeg("mid")
				} else {
					h.restoreLeg("hi")
					h.restoreLeg("mid")
				}
				time.Sleep(500 * time.Millisecond)
			}
			records := timelineRecords(t, h)
			opened := recordsOfType(withoutFillerJoins(records), "filler.opened")
			closed := recordsOfType(withoutFillerJoins(records), "filler.closed")
			into, outOf, states := fillerTransitions(records)
			// The milestone's allowance, asserted as the loose bound it is,
			// then the exact counts this arm produces. Reporting only the
			// allowance would let a regression from one span to five read as a
			// pass.
			if into+outOf > 6 || len(opened) > 6 {
				t.Fatalf("a 500 ms flap produced %d transitions into FILLER, %d out of it and %d timeline spans, past the allowance of 6",
					into, outOf, len(opened))
			}
			if len(opened) != arm.wantOpened || len(closed) != arm.wantClosed {
				t.Fatalf("a 500 ms flap produced %d filler.opened and %d filler.closed, want %d and %d",
					len(opened), len(closed), arm.wantOpened, arm.wantClosed)
			}
			if arm.fillFirst {
				// The hysteresis, as the only thing about it a flap can
				// measure: the span may end, but not before the debounce has
				// run. A channel with the window deleted would close on the
				// first flicker, which is inside the first second.
				// Measured against the decision instant and not against the
				// event's own `to`, which is a grid instant and can round down
				// below the interval it is standing for.
				if held := closed[0].Logged.Sub(flap); held < 5*time.Second {
					t.Fatalf("the span closed %s into a 500 ms flap, inside the 5s hysteresis", held)
				}
				t.Logf("the span closed %s into the flap (to=%s), past the 5s hysteresis, and did not re-open",
					closed[0].Logged.Sub(flap), payloadInstant(t, closed[0], "to"))
			}
			t.Logf("%d filler.opened, %d filler.closed, %d into FILLER, %d out of it, over 30s of 500 ms toggling; the state sequence was %v",
				len(opened), len(closed), into, outOf, states)
			// The criterion above was met exactly by a run on which both
			// reference players froze (#70); this is the assertion that can
			// see what they saw. Before the legs are restored, so the segments
			// measured are the flap's own.
			assertShortPositionsHoldTheirEXTINF(t, h, records, "v720", "a-main")
			// Cut before restoring, because the toggle ends on whichever half of
			// its cycle the clock ran out in. cutLeg is a no-op on a leg already
			// cut; restoreLeg on a leg still bound is not — it re-binds a port
			// this harness itself still owns, retries for two seconds and fails
			// by name, which is a harness bug wearing a product failure's
			// clothes.
			h.cutLeg("hi")
			h.cutLeg("mid")
			h.restoreLeg("hi")
			h.restoreLeg("mid")
			waitForLive(t, h, "v720", "a-main")
			assertNoRepeatedPosition(t, h, "v720")
			h.Close()
		})
	}
}

// assertShortPositionsHoldTheirEXTINF is #70's playback-shaped assertion, the
// one the flap criterion could not make: a 500 ms flap met "zero transitions,
// zero spans" exactly while both reference players froze, because every
// position had been completed short under GEN-8's default policy and listed at
// 2.000 over a quarter second of media. For each segment.concealed row
// answered short whose position the track's playlist still lists, the bytes
// are fetched behind their init and measured with ffprobe: the media duration
// must be the URI's EXTINF within one frame, and a video segment's first
// sample must be a sync sample — the head rule #70 states for the packager,
// held here on every video segment fetched, because a segment that opens on a
// non-sync frame is undecodable whatever its EXTINF says.
//
// ffprobe is the lane's own dependency (docs/developer-guide.md) and its
// absence is reported by name rather than passed over, the way the encoder
// probe treats a missing ffmpeg. A flap that left no short row still listed is
// reported too: the arm has then measured nothing, and a pass it did not earn
// would be the criterion's blindness back again.
func assertShortPositionsHoldTheirEXTINF(t *testing.T, h *Harness, records []timelineRecord, tracks ...string) {
	t.Helper()
	ffprobe, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Logf("ffprobe is not on PATH; #70's media-duration arm measured nothing")
		return
	}
	measured := 0
	for _, track := range tracks {
		positions, playlist, err := mediaPositions(h, track)
		if err != nil {
			t.Fatalf("reading %s playlist: %v\n%s", track, err, playlist)
		}
		listed := make(map[int64]Position, len(positions))
		for _, position := range positions {
			listed[position.Number] = position
		}
		for _, row := range recordsOfType(records, "segment.concealed") {
			if row.Payload["track"] != track || row.Payload["policy"] != "short" {
				continue
			}
			number, _ := row.Payload["position"].(float64)
			position, still := listed[int64(number)]
			if !still {
				continue
			}
			// A time.Duration on the wire is its nanoseconds.
			shortfall, _ := row.Payload["shortfall"].(float64)
			probe := probeSegment(t, h, ffprobe, position)
			measured++
			if drift := (probe.duration - position.Duration).Abs(); drift > probe.frame {
				t.Errorf("%s position %d: EXTINF %s over %s of media in %d samples (shortfall %s): %s apart, and one frame is %s",
					track, position.Number, position.Duration, probe.duration, probe.samples,
					time.Duration(shortfall), drift, probe.frame)
			}
			if probe.video && !probe.opensOnSync {
				t.Errorf("%s position %d opens on a non-sync sample: the head of the position was lost and a segment was published on it anyway (#70)",
					track, position.Number)
			}
			t.Logf("%s position %d: EXTINF %s, media %s in %d samples, shortfall %s, opens on a sync sample: %t",
				track, position.Number, position.Duration, probe.duration, probe.samples, time.Duration(shortfall), probe.opensOnSync)
		}
	}
	if measured == 0 {
		t.Logf("the flap left no short-concealed position still listed; #70's media-duration arm measured nothing")
	}
}

// segmentProbe is what ffprobe says about one segment behind its init: the
// media duration as the sum of the sample durations — summed rather than
// last-minus-first, because a reordered stream's packets arrive in decode
// order — the longest single sample as "one frame", and whether the first
// sample in decode order is a sync sample.
type segmentProbe struct {
	duration, frame time.Duration
	samples         int
	video           bool
	opensOnSync     bool
}

func probeSegment(t *testing.T, h *Harness, ffprobe string, position Position) segmentProbe {
	t.Helper()
	var media []byte
	for _, target := range []string{position.Init, position.URI} {
		body, status, err := h.get(h.public, target)
		if err != nil || status != 200 {
			t.Fatalf("fetching %s: status=%d err=%v", target, status, err)
		}
		media = append(media, body...)
	}
	file := filepath.Join(t.TempDir(), fmt.Sprintf("%d.mp4", position.Number))
	if err := os.WriteFile(file, media, 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(ffprobe, "-v", "error", "-show_entries", "packet=codec_type,duration_time,flags", "-of", "csv=p=0", file).Output()
	if err != nil {
		t.Fatalf("ffprobe on %s: %v", position.URI, err)
	}
	var probe segmentProbe
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		fields := strings.Split(line, ",")
		if len(fields) != 3 {
			t.Fatalf("ffprobe packet line %q on %s, want codec_type,duration_time,flags", line, position.URI)
		}
		seconds, err := strconv.ParseFloat(fields[1], 64)
		if err != nil {
			t.Fatalf("ffprobe duration %q on %s: %v", fields[1], position.URI, err)
		}
		sample := time.Duration(math.Round(seconds * float64(time.Second)))
		if probe.samples == 0 {
			probe.video = fields[0] == "video"
			probe.opensOnSync = strings.Contains(fields[2], "K")
		}
		probe.samples++
		probe.duration += sample
		probe.frame = max(probe.frame, sample)
	}
	if probe.samples == 0 {
		t.Fatalf("ffprobe found no sample in %s", position.URI)
	}
	return probe
}

// TestKillingTheAudioStreamAloneFillsAudioAndLeavesThePictureLive is the
// partial-loss criterion. It is the scenario hack/live/filler.cue.tmpl exists
// for: on the ladder template a-main rides the hi leg beside the video, so
// cutting audio there cuts the picture with it.
//
// The claim is four-sided, and the fourth side is the one an in-process test
// cannot make: the channel reports DEGRADED and *not* FILLER, video's produced
// counter keeps climbing while its filled counter stays at zero, audio's filled
// counter climbs, and both tracks keep advertising the same position range —
// which is what A/V alignment looks like from outside the process, since a
// filled audio segment that landed on the wrong grid boundary would advertise a
// number the video track does not have.
func TestKillingTheAudioStreamAloneFillsAudioAndLeavesThePictureLive(t *testing.T) {
	t.Parallel()
	h := newHarness(t, "filler")
	h.expectsFillerReturnDiscards(requiredAtEvents, "the audio stream comes back into positions the fill wrote: 60 to 71 units in the run that "+
		"first counted it")
	waitForLive(t, h, "v720", "a-main")
	waitForPublishedHLSPlaylists(t, h)
	waitForCompletedSegments(t, h, "v720", "a-main")
	producedKey := `fluxpackr_segments_produced_total{channel="ladder",track="v720"}`
	// Waited for rather than read once: a first advertised position is not a
	// first *completed* one, and segments_produced_total is absent until a
	// segment completes. A single read here was a baseline of zero against a
	// metric that had not appeared yet, which is a comparison that can only
	// pass.
	var videoProduced float64
	h.WaitFor(20*time.Second, "a non-vacuous video production baseline", func() (bool, string, error) {
		value, ok, metrics, err := h.metric(producedKey)
		videoProduced = value
		return ok && value > 0, fmt.Sprintf("produced=%.0f present=%t\n%s", value, ok, metrics), err
	})

	h.cutLeg("mid")
	var opened timelineRecord
	h.WaitFor(30*time.Second, "DEGRADED with audio filled and the picture untouched", func() (bool, string, error) {
		body, err := h.metrics()
		values := ParseMetrics(body)
		audioFilled := values[`fluxpackr_segments_filled_total{channel="ladder",track="a-main"}`]
		videoFilled := values[`fluxpackr_segments_filled_total{channel="ladder",track="v720"}`]
		degraded := values[`fluxpackr_channel_state{channel="ladder",state="DEGRADED"}`] == 1
		if !degraded || audioFilled == 0 || videoFilled != 0 {
			return false, fmt.Sprintf("degraded=%t audioFilled=%.0f videoFilled=%.0f", degraded, audioFilled, videoFilled), err
		}
		records := recordsOfType(withoutFillerJoins(timelineRecords(t, h)), "filler.opened")
		if len(records) == 0 {
			return false, "audio filled with no filler.opened record", nil
		}
		opened = records[len(records)-1]
		return true, fmt.Sprintf("degraded audioFilled=%.0f filler.opened at=%s", audioFilled, opened.At), nil
	})
	spanFrom := payloadInstant(t, opened, "from")

	// Thirty seconds of it, watched rather than sampled: the picture must be
	// live for the *whole* run, and a video track that stalled for two segments
	// halfway through would satisfy any pair of endpoint reads.
	observation := observeAcrossSpan(t, h, 30*time.Second, "v720", "a-main")
	body, err := h.metrics()
	if err != nil {
		t.Fatal(err)
	}
	values := ParseMetrics(body)
	if state := values[`fluxpackr_channel_state{channel="ladder",state="FILLER"}`]; state != 0 {
		t.Fatalf("a channel with live video and filled audio reported FILLER; the state vocabulary calls that DEGRADED")
	}
	if filled := values[`fluxpackr_segments_filled_total{channel="ladder",track="v720"}`]; filled != 0 {
		t.Fatalf("the live video track was filled %.0f times during an audio-only loss", filled)
	}
	if produced := values[producedKey]; produced <= videoProduced {
		t.Fatalf("video production did not advance during an audio-only loss: %.0f -> %.0f", videoProduced, produced)
	}
	if values[`fluxpackr_track_missing{channel="ladder",track="v720"}`] != 0 ||
		values[`fluxpackr_track_missing{channel="ladder",track="a-main"}`] != 1 {
		t.Fatalf("track_missing does not name audio alone:\n%s", body)
	}
	assertFreshnessHeld(t, observation, 2*time.Second, "an audio-only loss", "v720", "a-main")
	judgeGaps(t, h, observation, spanFrom, 2*time.Second)

	// A/V alignment, as the one thing a manifest can say about it: the filled
	// audio positions and the live video positions are the same numbers.
	h.WaitFor(20*time.Second, "one shared position range across a live video track and a filled audio track", func() (bool, string, error) {
		video, videoBody, err := mediaPositions(h, "v720")
		if err != nil {
			return false, videoBody, err
		}
		audio, audioBody, err := mediaPositions(h, "a-main")
		if err != nil {
			return false, audioBody, err
		}
		return len(video) > 0 && fmt.Sprint(positionNumbers(video)) == fmt.Sprint(positionNumbers(audio)),
			fmt.Sprintf("video=%v audio=%v", positionNumbers(video), positionNumbers(audio)), nil
	})
	audio, _, err := mediaPositions(h, "a-main")
	if err != nil {
		t.Fatal(err)
	}
	report, err := ProbeAvailability(t.Context(), h.public, audio)
	requireCompleteAvailability(t, "filled a-main", audio, report, err)

	// And a video position ahead of the live edge is a 404, not slate (#566):
	// the open span fills audio alone, and no position above the view's last
	// complete one exists yet to be regenerated. Five ahead, so the store has
	// not begun it either.
	video, _, err := mediaPositions(h, "v720")
	if err != nil {
		t.Fatal(err)
	}
	edge := video[len(video)-1]
	suffix := "/" + strconv.FormatInt(edge.Number, 10) + ".m4s"
	if !strings.HasSuffix(edge.URI, suffix) {
		t.Fatalf("v720's last advertised URI %s does not end in %s", edge.URI, suffix)
	}
	ahead := strings.TrimSuffix(edge.URI, suffix) + "/" + strconv.FormatInt(edge.Number+5, 10) + ".m4s"
	if body, status, err := h.get(h.public, ahead); err != nil || status != 404 {
		t.Fatalf("GET %s, five positions ahead of v720's live edge %d during the audio fill = %d (%d bytes, %v), "+
			"want 404: only a filled track's complete positions are regenerated", ahead, edge.Number, status, len(body), err)
	}

	h.restoreLeg("mid")
	waitForLive(t, h, "v720", "a-main")
	assertNoRepeatedPosition(t, h, "v720")
	assertNoRepeatedPosition(t, h, "a-main")
	h.Close()
}

// TestAChannelWhollyOnFillerAlarmsAtItsDeadline is the max-filler criterion and
// the deliberate limit beside it, in one file because the second is only
// meaningful against the first.
//
// The alarm arm measures from the instant the channel went wholly on filler to
// the instant the bound was reached, and bounds the interval above and below: a
// gauge that flipped early would be alarming on a channel inside its allowance,
// and one that flipped late is the alarm not working. The detector polls twice a
// segment, so the window is [maxDuration, maxDuration + d/2] and the criterion's
// 30–32 s contains it.
//
// The interval is the one the node reports having measured, off the alarm line
// the detector writes, and not a subtraction this process performs (#62). It
// used to be `time.Now()` minus the log instant of filler.opened, which added a
// scrape of the gauge and a log write to a reading that was already wrong: the
// deadline is applied to two instants the node took from its clock, Go compares
// those on their monotonic readings, and every way of writing an instant down —
// this test's, the timeline's, the log's — can only write the wall one. NTP
// slews the two apart at a few tens of ppm, so a 30 s monotonic span reads back
// as a millisecond short of 30 s of wall clock, every run. A tolerance wide
// enough to absorb that would be a tolerance on the difference between two
// clocks, and would grow with the deadline it was protecting.
//
// So the assertion is on the duration, and the instants the line carries beside
// it are held to two things this process can check independently: the span
// cannot have begun before filler.opened says it did, and the two of them have
// to describe the interval the node reported to within far more than the slew.
//
// The partial arm asserts the thing #6 argued for and chose: max-filler
// measures the *wholly* on-filler span, so a channel with live video and filled
// audio is DEGRADED and is never declared dead however long the audio stays
// gone. That is a decision, not a defect — alarming "dead" on a channel still
// publishing real video would page an operator to say the programme is off air
// while most of it is on — and it is asserted here so that a future change to
// it is a failing test rather than a silently different product.
func TestAChannelWhollyOnFillerAlarmsAtItsDeadline(t *testing.T) {
	t.Parallel()
	alarmKey := `fluxpackr_filler_max_duration_exceeded{channel="ladder"}`
	deadline := 30 * time.Second
	segment := 2 * time.Second

	t.Run("a whole-channel outage alarms at maxDuration", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t, "filler-deadline")
		h.expectsFillerReturnDiscards(requiredAtEvents, "the whole channel returns from its outage into filled positions: 102 to 117 units in the "+
			"run that first counted it")
		// The encoder runs through the outage, so the return is a torn session on
		// the anchor's timeline. A feed that started behind the clock and closed
		// that lag over the 30 s comes back off its anchor and is re-anchored on
		// (#1088), as on the gap lane (#2024); whether it does turns on load. The
		// sink moved in every such run, so it stays required.
		h.expectsReanchorDiscards(boundedByEvents, "a return the feed's closing lag moved off its anchor is "+
			"re-anchored on, and its units ahead of the first IDR are discarded: a-main 18 and v720 27, 13 and "+
			"35 in gate 7a5f771d's repeat 3, probe 8d578f12 and gate 4d3f0f8c (#2070, #1088)")
		h.expectsReanchors("ladder", 1, "encoder return", boundedByEvents, "the return a closing lag moved off its "+
			"anchor is re-anchored on, once, and a feed that closed no lag is not: one in each of the three runs "+
			"above, each with the feed opening at 0.05x to 0.28x, none in the three re-runs of 4d3f0f8c, never "+
			"two (#2070, #1674)")
		// The alarm's own lines. This lane exists to make the channel exceed its
		// maximum filler duration and come back, and readFillerAlarm parses both
		// lines as the evidence it asserts on.
		h.expectsWarning("the channel has been wholly on filler past its maximum and is declared dead",
			"exceeding maxDuration is what this lane arranges, and the line is the announcement it reads")
		h.expectsWarning("the channel is no longer wholly on filler and is no longer declared dead",
			"the recovery half of the same alarm, read by the same parser")
		waitForLive(t, h, "v720", "a-main")
		waitForPublishedHLSPlaylists(t, h)
		if alarm, ok, metrics, err := h.metric(alarmKey); err != nil || !ok || alarm != 0 {
			t.Fatalf("alarm baseline = %.0f present=%t err=%v\n%s", alarm, ok, err, metrics)
		}
		h.cutLeg("hi")
		h.cutLeg("mid")
		_, opened := waitForFillerState(t, h)
		var announced fillerAlarm
		h.WaitFor(deadline+3*segment, "the max-filler alarm", func() (bool, string, error) {
			alarm, ok, metrics, err := h.metric(alarmKey)
			if err != nil || !ok {
				return false, metrics, err
			}
			if alarm != 1 {
				return false, fmt.Sprintf("alarm=%.0f", alarm), nil
			}
			var logged bool
			if announced, logged = readFillerAlarm(t, h); !logged {
				return false, "alarm=1 with no max-filler line logged yet", nil
			}
			return true, "alarm=1", nil
		})
		// The floor under the span, and the one end of it this process can place
		// without taking the node's word for it: the channel cannot have been
		// declared wholly on filler before the span containing it opened. Without
		// this the whole reading would be the detector's own, and a span start
		// stamped at the wrong instant would read as a pass.
		if announced.Since.Before(opened.At) {
			t.Fatalf("the channel was wholly on filler at %s, before the span opened at %s",
				announced.Since, opened.At)
		}
		// And the instants describe the interval. A second is four orders of
		// magnitude above the wall-versus-monotonic slew this deliberately does
		// not measure, so what it catches is an instant rendered wrongly rather
		// than a clock disagreeing.
		if rendered := announced.At.Sub(announced.Since); (rendered - announced.Elapsed).Abs() > time.Second {
			t.Fatalf("the alarm reports %s on filler but its instants %s..%s span %s",
				announced.Elapsed, announced.Since, announced.At, rendered)
		}
		if announced.Elapsed < deadline {
			t.Fatalf("the max-filler alarm fired %s after the channel went wholly on filler, inside the %s allowance",
				announced.Elapsed, deadline)
		}
		if announced.Elapsed > deadline+2*segment {
			t.Fatalf("the max-filler alarm fired %s after the channel went wholly on filler, past %s",
				announced.Elapsed, deadline+2*segment)
		}
		t.Logf("the alarm fired %s after the channel went wholly on filler at %s (deadline %s, detector tick %s); its instants span %s and the filler span opened %s before it",
			announced.Elapsed, announced.Since, deadline, segment/2,
			announced.At.Sub(announced.Since), announced.Since.Sub(opened.At))

		// No fifth state, by design: the channel is still publishing slate, so
		// it stays FILLER and the gauge is what carries the verdict. This is
		// asserted rather than assumed because "declared dead" is the words the
		// criterion uses, and a reader could reasonably expect a state.
		body, err := h.metrics()
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(body), `fluxpackr_channel_state{channel="ladder",state="FILLER"} 1`) {
			t.Fatalf("a channel past its filler deadline left FILLER:\n%s", body)
		}
		for _, state := range []string{"DEAD", "OFFAIR"} {
			if strings.Contains(string(body), `state="`+state+`"`) {
				t.Fatalf("the state vocabulary gained %q; MON-11's alarm is the gauge, not a state", state)
			}
		}
		// The slate does not stop at the deadline. Reaching maxDuration alarms
		// and changes nothing else, and a channel that went quiet here would be
		// the alarm having taken the channel off air.
		filledBefore := ParseMetrics(body)[`fluxpackr_segments_filled_total{channel="ladder",track="v720"}`]
		h.WaitFor(3*segment, "slate still going out past the deadline", func() (bool, string, error) {
			later, err := h.metrics()
			filled := ParseMetrics(later)[`fluxpackr_segments_filled_total{channel="ladder",track="v720"}`]
			return filled > filledBefore, fmt.Sprintf("filled %.0f -> %.0f", filledBefore, filled), err
		})

		// And it clears on recovery rather than latching.
		h.restoreLeg("hi")
		h.restoreLeg("mid")
		waitForLive(t, h, "v720", "a-main")
		h.WaitFor(20*time.Second, "the alarm clearing on recovery", func() (bool, string, error) {
			alarm, ok, metrics, err := h.metric(alarmKey)
			return ok && alarm == 0, fmt.Sprintf("alarm=%.0f present=%t\n%s", alarm, ok, metrics), err
		})
		h.Close()
	})

	t.Run("an audio-only outage never reaches the deadline", func(t *testing.T) {
		t.Parallel()
		h := newHarness(t, "filler-deadline")
		h.expectsFillerReturnDiscards(requiredAtEvents, "the audio rendition returns from its outage into filled positions: 102 to 117 units in the "+
			"run that first counted it")
		waitForLive(t, h, "v720", "a-main")
		waitForPublishedHLSPlaylists(t, h)
		waitForCompletedSegments(t, h, "v720", "a-main")
		h.cutLeg("mid")
		var opened timelineRecord
		h.WaitFor(30*time.Second, "audio filled while the picture stays live", func() (bool, string, error) {
			body, err := h.metrics()
			values := ParseMetrics(body)
			if values[`fluxpackr_segments_filled_total{channel="ladder",track="a-main"}`] == 0 ||
				values[`fluxpackr_channel_state{channel="ladder",state="DEGRADED"}`] != 1 {
				return false, string(body), err
			}
			records := recordsOfType(withoutFillerJoins(timelineRecords(t, h)), "filler.opened")
			if len(records) == 0 {
				return false, "audio filled with no filler.opened record", nil
			}
			opened = records[len(records)-1]
			return true, string(body), nil
		})
		deadlineSpanFrom := payloadInstant(t, opened, "from")
		// Held past the deadline by half again, so a gauge that measured the
		// audio track's own fill instead of the channel's would have fired.
		observed := observeAcrossSpan(t, h, deadline+deadline/2, "v720", "a-main")
		alarm, ok, metrics, err := h.metric(alarmKey)
		if err != nil || !ok || alarm != 0 {
			t.Fatalf("a channel with live video and %s of filled audio alarmed: %.0f present=%t err=%v\n%s",
				deadline+deadline/2, alarm, ok, err, metrics)
		}
		if !strings.Contains(metrics, `fluxpackr_channel_state{channel="ladder",state="DEGRADED"} 1`) {
			t.Fatalf("an audio-only outage past the deadline left DEGRADED:\n%s", metrics)
		}
		judgeGaps(t, h, observed, deadlineSpanFrom, segment)
		t.Logf("%s of filled audio beside live video: alarm 0, state DEGRADED, %d polls clean", deadline+deadline/2, observed.polls)
		h.restoreLeg("mid")
		waitForLive(t, h, "v720", "a-main")
		h.Close()
	})
}

// --- the soak ---------------------------------------------------------------

// TestAFillerChannelSoaksThroughPeriodicLoss is the milestone's two-hour soak,
// and it is opt-in for the reason every long lane here is: a two-hour default
// is a lane nobody runs. `make filler-soak` sets FILLER_SOAK=1 and the window.
//
// Periodic loss, not one outage. The criterion asks for a channel that keeps
// losing and regaining its input, which is the shape that would leak: every
// cycle opens a filler span, allocates a generator cursor, opens and closes a
// timeline span and re-enters a state. A single long outage would exercise the
// steady state of one fill and none of the churn.
//
// The cycle is deliberately longer than the thresholds it crosses rather than a
// round number: 2·d of loss timeout and 5 s of hysteresis have to both elapse
// inside it, or the channel spends the soak in one state and the run measures
// nothing. It is asserted, not assumed — a soak that produced fewer spans than
// cycles fails, and so does one that produced more.
//
// What is measured is what the criterion names, and it is measured from the
// node's own process rather than from inside it: RSS and goroutine count, once a
// second, through hack/tsfeed/sample.py — the same sampler the composed macOS
// lane reads. A Go test cannot ask a separate process for runtime.NumGoroutine,
// and the control listener publishes it, which is why the sampler exists.
func TestAFillerChannelSoaksThroughPeriodicLoss(t *testing.T) {
	if os.Getenv("FILLER_SOAK") != "1" {
		t.Skip("the filler soak runs only through make filler-soak")
	}
	window := 7200 * time.Second
	if raw := os.Getenv("FILLER_SOAK_SECONDS"); raw != "" {
		seconds, err := strconv.Atoi(raw)
		if err != nil || seconds <= 0 {
			t.Fatalf("FILLER_SOAK_SECONDS=%q is not a positive number of seconds", raw)
		}
		window = time.Duration(seconds) * time.Second
	}
	// live, then out, then back: one cycle crosses the loss timeout on the way
	// down and the hysteresis on the way up, with a segment of room either side.
	const outage, healthy = 20 * time.Second, 40 * time.Second
	cycle := outage + healthy

	h := newHarness(t, "filler")
	h.expectsFillerReturnDiscards(boundedByEvents, "every periodic loss fills and every return lands in filled positions: 1093 units over the "+
		"1200 s soak that first counted it")
	waitForLive(t, h, "v720", "a-main")
	waitForPublishedHLSPlaylists(t, h)
	sampler := startSamplerFor(t, h, int(window.Seconds())+120, "v720", "a-main")

	started := time.Now()
	cycles := 0
	for time.Since(started)+cycle <= window {
		h.cutLeg("hi")
		h.cutLeg("mid")
		waitForFillerState(t, h)
		time.Sleep(outage)
		h.restoreLeg("hi")
		h.restoreLeg("mid")
		waitForLive(t, h, "v720", "a-main")
		time.Sleep(healthy)
		cycles++
		// Per cycle, the two things a leak would show up in first: the
		// advertised numbering is still unbroken, and nothing the playlist
		// advertises is missing. Checked here rather than at the end because a
		// soak that broke in its second minute should say so then.
		assertNoRepeatedPosition(t, h, "v720")
		assertNoRepeatedPosition(t, h, "a-main")
	}
	if cycles < 2 {
		t.Fatalf("the soak window %s fitted %d cycles of %s; it measures nothing below two", window, cycles, cycle)
	}

	stopProcess(sampler)
	rows := parseSamplerOutput(processText(sampler))
	if len(rows) < int(window.Seconds())/2 {
		t.Fatalf("the sampler produced %d rows over %s, too few to be a memory series", len(rows), window)
	}
	growth := summariseGrowth(rows)

	records := timelineRecords(t, h)
	opened := recordsOfType(withoutFillerJoins(records), "filler.opened")
	closed := recordsOfType(withoutFillerJoins(records), "filler.closed")
	evidence := map[string]any{
		"window": window.String(), "cycles": cycles, "growth": growth,
		"fillerOpened": len(opened), "fillerClosed": len(closed),
	}
	dir := h.persistReport("filler-soak", evidence)
	t.Logf("%d cycles over %s: %s, %d spans; evidence in %s", cycles, window, growth, len(opened), dir)

	// One span per cycle, both ends. Fewer means a cycle did not reach slate and
	// the soak was measuring a healthy channel; more means the channel flapped.
	if len(opened) != cycles || len(closed) != cycles {
		t.Fatalf("%d cycles produced %d filler.opened and %d filler.closed, want one of each per cycle; evidence in %s",
			cycles, len(opened), len(closed), dir)
	}

	// Flat, as the criterion words it, against the bounds every lane that gates
	// on growth shares (growthSeries, probe_test.go). A leak of one generator
	// cursor -- or one socket, or one segment file left open -- per cycle is
	// arithmetic in the cycle count, which these catch long before two hours are
	// up.
	for _, finding := range growth.findings() {
		t.Errorf("%s over %d cycles; evidence in %s", finding, cycles, dir)
	}
	// A file-descriptor series nobody could read is flat and says nothing. This
	// lane claims to watch descriptors, so a run that could not watch them fails
	// rather than reporting the claim.
	if !growth.fdsMeasured() {
		t.Errorf("the fd count was unreadable in %d of %d samples, so this run gates on two series and not three; evidence in %s",
			growth.FDsUnreadable, growth.Samples, dir)
	}
	h.Close()
}

// --- the gap that is taken back ---------------------------------------------

// gapHistory is every advertised position's gap mode, in the order the polls saw
// it. A flip is the finding; a position that was only ever one or the other is
// not.
type gapHistory struct {
	modes  map[string]map[int64][]bool
	polls  int
	tracks []string
}

func watchGapModes(t *testing.T, h *Harness, phase time.Duration, tracks ...string) gapHistory {
	t.Helper()
	history := gapHistory{modes: map[string]map[int64][]bool{}, tracks: tracks}
	for _, track := range tracks {
		history.modes[track] = map[int64][]bool{}
	}
	for deadline := time.Now().Add(phase); time.Now().Before(deadline); {
		for _, track := range tracks {
			positions, playlist, err := mediaPositions(h, track)
			if err != nil {
				t.Fatalf("reading %s playlist: %v\n%s", track, err, playlist)
			}
			for _, position := range positions {
				seen := history.modes[track][position.Number]
				if len(seen) == 0 || seen[len(seen)-1] != position.Gap {
					history.modes[track][position.Number] = append(seen, position.Gap)
				}
			}
		}
		history.polls++
		time.Sleep(400 * time.Millisecond)
	}
	return history
}

// markedPosition is one advertised position of one track.
type markedPosition struct {
	track  string
	number int64
}

// markedNow is every position whose latest advertised mode is EXT-X-GAP, which
// is the set the origin must answer 404 for.
func (g gapHistory) markedNow() []markedPosition {
	var marked []markedPosition
	for _, track := range g.tracks {
		for number, modes := range g.modes[track] {
			if len(modes) > 0 && modes[len(modes)-1] {
				marked = append(marked, markedPosition{track: track, number: number})
			}
		}
	}
	slices.SortFunc(marked, func(a, b markedPosition) int {
		if a.track != b.track {
			return strings.Compare(a.track, b.track)
		}
		return int(a.number - b.number)
	})
	return marked
}

// unmarked lists the positions whose gap mode went from EXT-X-GAP to no
// EXT-X-GAP. That transition is the one Apple's validator calls critical: a
// client told to skip a position is not told to come back for it.
func (g gapHistory) unmarked() []string {
	var found []string
	for _, track := range g.tracks {
		for number, modes := range g.modes[track] {
			for i := 1; i < len(modes); i++ {
				if modes[i-1] && !modes[i] {
					found = append(found, fmt.Sprintf("%s/%d %v", track, number, modes))
					break
				}
			}
		}
	}
	slices.Sort(found)
	return found
}

// TestAGapIsNeverTakenBackAtAnyLossTimeout is criterion 7's live half, at the
// derived loss timeout and at one an operator wrote down.
//
// Apple's mediastreamvalidator, run over a real live→filler→live stream, called
// this out as CRITICAL MUST fix: "Media Entry gap mode not match previous
// playlist for MEDIA-SEQUENCE N: YES vs NO", four positions, both tracks,
// repeated on nearly every playlist refresh. A position advertised EXT-X-GAP
// and then advertised without it is a position a client was told to skip and
// never told to come back for.
//
// It used to happen at any timeout above the derived one, and it turned on
// three files disagreeing about timing.DeadlineGraceSegments. The backstop
// ruled on a position that grace behind the live edge; the renderers extended a
// still-open span all the way *to* the live edge, marking positions nobody had
// ruled on; and the fill reached back the whole loss timeout, writing slate
// into positions already marked. Written down longer than the grace — as
// examples/filler.cue does, with a good argument — and every position in
// between was advertised as a gap, then filled, then unmarked (#21). The three
// now meet at that one number: the marked positions stay marked and stay 404,
// the positions the fill takes were never advertised as gaps, and no mode
// flips at either timeout.
//
// Both arms therefore assert the same property, and the second one is what says
// the fix is not the default configuration getting lucky. Both also fetch every
// position they saw marked: a gap over bytes the origin serves is the same seam
// from its other end, and it is the shape hls.js treats as fatal.
func TestAGapIsNeverTakenBackAtAnyLossTimeout(t *testing.T) {
	t.Parallel()
	for _, arm := range []struct {
		name     string
		template string
	}{
		{"the derived 2·d timeout, which the backstop's grace matches", "filler"},
		{"a written-down 5·d timeout, which it does not", "filler-slow"},
	} {
		t.Run(arm.name, func(t *testing.T) {
			t.Parallel()
			h := newHarness(t, arm.template)
			h.expectsTheGapLanesDiscards()
			waitForLive(t, h, "v720", "a-main")
			waitForPublishedHLSPlaylists(t, h)
			h.cutLeg("hi")
			h.cutLeg("mid")
			// Watched from the cut and not from the fill: the window this is
			// about is precisely the one between the backstop's deadline and
			// the fill's, and waiting for FILLER would step over it.
			history := watchGapModes(t, h, 40*time.Second, "v720", "a-main")
			waitForFillerState(t, h)
			if unmarked := history.unmarked(); len(unmarked) > 0 {
				t.Errorf("a %s loss timeout advertised EXT-X-GAP and then took it back over %d polls: %v",
					arm.template, history.polls, unmarked)
			}
			marked := history.markedNow()
			for _, position := range marked {
				body, status, err := h.get(h.public, fmt.Sprintf("%s/channels/ladder/%s/%s/%d.m4s",
					h.publicBase, configIDInForce(t, h, position.track), position.track, position.number))
				if status == 200 {
					t.Errorf("%s/%d is advertised EXT-X-GAP and the origin serves %d bytes for it (err=%v)",
						position.track, position.number, len(body), err)
				}
			}
			t.Logf("%s: %d marked positions over %d polls", arm.template, len(marked), history.polls)
			h.restoreLeg("hi")
			h.restoreLeg("mid")
			waitForLive(t, h, "v720", "a-main")
			h.Close()
		})
	}
}

// expectsTheGapLanesDiscards is TestAGapIsNeverTakenBackAtAnyLossTimeout's
// declarations, one place for its arms and for the replay that holds them.
func (h *Harness) expectsTheGapLanesDiscards() {
	h.t.Helper()
	h.expectsFillerReturnDiscards(anyAmount, "the cut leg returns into positions the fill wrote: 9 to 213 units in the run that first "+
		"counted it")
	// The encoder keeps running through the cut, so the return is a torn
	// session on the timeline the anchor was taken on. A feed that
	// started behind the clock and closed that lag during the cut comes
	// back mapped more than the drift tolerance ahead of where its
	// Interval placed it, and the return is re-anchored on (#471, #198):
	// its units ahead of the first IDR, and what the pacer held for the
	// old anchor, have no Interval. Whether it re-anchors turns on how
	// late the feed started, which is load (#1088). The audio after the
	// video's IDR is the same encoder's and is placed beside it, not read
	// as the closed Interval's tail (#1102).
	h.expectsReanchorDiscards(boundedByEvents, "a return the feed's closing lag moved off its anchor is "+
		"re-anchored on, and its units ahead of the first IDR and those the pacer held for the old anchor "+
		"are discarded: 7 units of a-main in the run that first counted it (#1088)")
	// A late return held as a break whose IDR still lands in the position the
	// anchor in force maps it to stays on that map and opens no Interval
	// (#1421), so neither the timeline nor fluxpackr_reanchors_total counts
	// it; its video ahead of that IDR is still discarded on timing-reanchor
	// (breakAnchor's same-map branch into releaseFrom). The return is the one
	// event on the timeline it comes with, sized at one position (#2057).
	h.declareDiscards("timing-reanchor", eachPartialGOP, boundedByEvents, "a late return whose IDR stays on the "+
		"anchor's map opens no Interval (#1421) and still discards the video ahead of the first IDR it delivers "+
		"and no audio: under a GOP when that IDR is the return's first (v720 28, a-main 0, with no re-anchor, in "+
		"night 2026-11-14 pair-0035-A's 5·d arm, #2057), so one position at -g 50 on the 2 s grid at 25 fps, and "+
		"more when it was lost")
	h.expectsReanchors("ladder", 1, "encoder return", boundedByEvents, "the return a closing lag moved off its "+
		"anchor is re-anchored on, once, and a feed that closed no lag is not: one in night 2026-11-14 "+
		"pair-0035-A and in repeat 2 of gate 759073de, and one or none in each of the 18 arm-runs of the "+
		"2026-11-10 nights, never two (#2024, #1674)")
}

// TestTheGapLaneAdmitsAReturnThatStaysOnItsAnchorsMap replays, with no node,
// the teardown sweep of night 2026-11-14 pair-0035-A's 5·d arm against the
// lane's declarations: one fill and one return on a 2 s grid at 25 fps, no
// re-anchor on the timeline or the counter, and 28 v720 units on
// timing-reanchor, which a same-map return discards (#1421, #2057). One
// position of v720 is 50 units, and a unit past it is refused.
func TestTheGapLaneAdmitsAReturnThatStaysOnItsAnchorsMap(t *testing.T) {
	t.Parallel()
	h := &Harness{t: t}
	h.expectsTheGapLanesDiscards()
	timeline := readTimeline(t, timelineLog(t, "ladder", ladderOpened(480000, 240000, 25, 1, aac48k),
		api.FillerOpened{ConfigID: 1, Tracks: []api.TrackID{"a-main", "v720"}}, api.FillerClosed{ConfigID: 1},
		api.IntervalClosed{ConfigID: 1, IntervalID: 1, Reason: api.IntervalChannelStopped},
		api.StateChange{ChannelID: "ladder", State: "STOPPED"}))
	reanchor := func(track string) string {
		return `fluxpackr_dropped_units_total{channel="ladder",edge="timing-reanchor",track="` + track + `"}`
	}
	values := map[string]float64{reanchor("v720"): 28, reanchor("a-main"): 0}
	if findings, _ := discardBoundFindings(values, timeline, h.movingCounters); len(findings) != 0 {
		t.Errorf("the gap lane refuses the discards of a return that stayed on its anchor's map: %v", findings)
	}
	values[reanchor("v720")] = 51
	if findings, _ := discardBoundFindings(values, timeline, h.movingCounters); len(findings) != 1 ||
		!strings.Contains(findings[0], "bound of 50") {
		t.Errorf("51 v720 units past a return that stayed on its map: findings %v, want one naming its bound of 50", findings)
	}
}
