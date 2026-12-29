//go:build live

package live

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// A channel restarted under a connected encoder admits that encoder's return on
// every transport (dev-792, dev-730): the route takeover of dev-452, dev-495 and dev-556
// end to end, with the outage bounded by the encoder. The clauses are held at
// unit level by internal/ingest's routetakeover_test.go. Live tag only.

// TestARestartedChannelAdmitsItsReconnectingEncoderOnEveryTransport is the user
// guide's "a restart disconnects a door's encoder" (dev-792, dev-730), on every
// transport and every sender that can carry it.
//
// **The claim:** a channel restarted under a connected encoder, here by a reload
// that edits a field the reapply cannot apply in place, lets the encoder go on
// the three doors and not on UDP or RTP; the successor's route admits the
// encoder's return without refusing anything; and the outage is bounded by the
// encoder: the new Interval opens within one held position and one of the
// sender's GOPs of the return, with no fill and no more EXT-X-GAP positions than
// the outage covers.
//
// This is the route takeover of dev-452, dev-495 and dev-556 end to end. The four
// clauses are held at unit level on every door by
// TestTheRouteTakeoverClausesHoldOnEveryDoor (internal/ingest); this lane is the
// clause an operator sees, a restart that does not cost the encoder its route.
//
// The rig relaunches a sender that exits (relaunchingSender), which stands in
// for an encoder that reconnects by itself at once: ffmpeg, gst-launch-1.0 and
// tsp do not. The chunked CMAF-Ingest arm's poster reconnects by itself (§6.2
// item 5), so the rig never relaunches it and its let-go is its POST ending.
func TestARestartedChannelAdmitsItsReconnectingEncoderOnEveryTransport(t *testing.T) {
	t.Parallel()
	for _, arm := range matrixOutageArms() {
		runCell(t, arm.name, arm.cell(), arm.feed.chunked, 1, func(t *testing.T, sender string) {
			r := startMatrix(t, scenarioSpec{Transport: arm.transport, Framing: arm.framing,
				LossTimeout: matrixLossTimeout.String(), Passphrase: arm.transport == "srt",
				SourceIdleTimeout: arm.idle, AttemptsPerMinute: arm.attempts}, sender)
			d := matrixSegment
			r.expectsPipelineEndDiscards("the reload rebuilds the channel under its running encoder")
			r.expectsDiscards("timing", "the reload cancels the old pipeline's stage with media still held, "+
				"and the rebuilt one anchors again on the encoder's return (dev-658)")
			switch arm.transport {
			case "udp", "srt":
				r.declareDiscards("ts-ingest", eachPipelineEnd, boundedByEvents, "the reload cancels the "+
					"branch with the feed running, and a datagram's units the trunk had not taken are "+
					"counted on its door (dev-827)")
			case "ertmp":
				r.declareDiscards("ertmp-ingest", eachPipelineEnd, boundedByEvents, "the reload cancels the "+
					"branch with the publish running, and a unit the trunk had not taken is counted on "+
					"its door (dev-827)")
			case "cmaf-ingest":
				if arm.feed.chunked {
					// cmafingest_live_test.go's TestACMAFIngestChannelRestartedMidPostCountsTheFragmentItDrops:
					// the stop closes the session under the poster's open POST, whose next fragment is
					// read into it and counted whole, every time; the reload below is aimed as that
					// lane aims its restart, so the bound is one fragment and not dev-766's two.
					r.declareDiscards("cmaf-ingest", eachPipelineEnd, requiredAtEvents, "the reload closes "+
						"the session under the poster's open POST, whose next fragment is read into it and "+
						"counted whole (dev-658, dev-830)")
				} else {
					r.declareDiscards("cmaf-ingest", eachPipelineEnd, boundedByEvents, "the reload closes "+
						"the session under ffmpeg's streamed segment, and whether a chunk is in its buffer "+
						"at the stop is the stop's phase (dev-658, dev-766)")
					r.expectsWarning("transport=cmaf-ingest reason=no-init", "a reload that lands between "+
						"two of ffmpeg's uploads lets its next reach the successor, which asks for the header "+
						"(412); the lane holds every such refusal to before the let-go (encoderReturn, dev-1087)")
				}
			}

			began := r.startFeed(arm.feed)
			waitForLive(t, r.Harness, r.tracks()...)
			waitForPublishedHLSPlaylists(t, r.Harness)
			before, _, err := mediaPositions(r.Harness, r.video)
			if err != nil {
				t.Fatalf("%s: reading the playlist before the reload: %v", arm.name, err)
			}
			listedBefore := int64(0)
			for _, position := range before {
				listedBefore = max(listedBefore, position.Number)
			}

			document, err := os.ReadFile(r.configPath)
			if err != nil {
				t.Fatal(err)
			}
			stated := fmt.Sprintf("lossTimeout: %q", matrixLossTimeout)
			if !bytes.Contains(document, []byte(stated)) {
				t.Fatalf("%s: the document no longer states %s, which the reload edits:\n%s",
					arm.name, stated, document)
			}
			// lossTimeout is not one of config.LiveFields, so the reapply restarts
			// the channel.
			edited := bytes.Replace(document, []byte(stated),
				fmt.Appendf(nil, "lossTimeout: %q", matrixLossTimeout+time.Second), 1)
			if err := os.WriteFile(r.configPath, edited, 0o600); err != nil {
				t.Fatal(err)
			}
			// The chunked poster's reload is aimed as the mid-POST lane aims its
			// restart (aimMidPost).
			var nextPost time.Time
			if arm.feed.chunked {
				nextPost = aimMidPost(began, d)
			}

			rig := r.relaunchingSender(arm.feed, 0)
			posts := func() int { return strings.Count(processText(rig.first), "ended at fragment") }
			postsBefore := posts()
			t0 := time.Now()
			if err := r.node.cmd.Process.Signal(syscall.SIGHUP); err != nil {
				t.Fatal(err)
			}
			r.WaitFor(10*time.Second, "a reapply that restarts the channel", func() (bool, string, error) {
				_, rebuilt := firstNodeLineAfter(t, r.Harness, "rebuilt=1", t0)
				return rebuilt, tail(processText(r.node)), nil
			})
			if rebuilt, _ := firstNodeLineAfter(t, r.Harness, "rebuilt=1", t0); arm.feed.chunked &&
				!rebuilt.Before(nextPost) {
				t.Fatalf("inconclusive-harness: the reapply ended at %s, past the poster's next post at %s; "+
					"the stop may have landed in a fragment's forward", rebuilt.Format(time.RFC3339Nano),
					nextPost.Format(time.RFC3339Nano))
			}

			// Watched until the new Interval is open and one held position and one d
			// have passed after it, so every position the outage cost is listed.
			// lossTimeout bounds the wait for the Interval: past it the channel
			// fills, and an outage the fill ends is not the one this lane measures.
			// The whole watch ends one held position and one d after that, so a
			// door that keeps its encoder while the successor still gets its media
			// reaches the let-go assertion below rather than the run's timeout.
			var letGo time.Time
			var opened *openedInterval
			gaps := map[int64]bool{}
			for {
				rig.poll()
				if letGo.IsZero() && (rig.first.hasExited() || posts() > postsBefore) {
					letGo = time.Now()
				}
				if positions, _, err := mediaPositions(r.Harness, r.video); err == nil {
					for _, position := range positions {
						if position.Gap && position.Number > listedBefore {
							gaps[position.Number] = true
						}
					}
				}
				if opened == nil {
					for _, interval := range openedIntervals(t, r.Harness, "ladder") {
						if !interval.Logged.Before(t0.Truncate(time.Millisecond)) {
							opened = &interval
							break
						}
					}
				}
				if opened == nil && time.Since(t0) > matrixLossTimeout {
					t.Fatalf("%s: no Interval opened in the %s after the reload (let go: %t, relaunched: %v)\n%s",
						arm.name, matrixLossTimeout, !letGo.IsZero(), rig.relaunched,
						tail(processText(r.node)))
				}
				if opened != nil && (time.Since(opened.Logged) > 2*d && (!r.reported() || !letGo.IsZero()) ||
					time.Since(t0) > matrixLossTimeout+2*d) {
					break
				}
				time.Sleep(100 * time.Millisecond)
			}

			// On a door the stop lets the encoder go; on UDP and RTP the sender
			// never notices.
			if r.reported() && letGo.IsZero() {
				t.Errorf("%s: the restart did not let the encoder go: the sender is still running and "+
					"its POST did not end", arm.name)
			}
			if !r.reported() && (rig.first.hasExited() || len(rig.relaunched) > 0) {
				t.Errorf("%s: the sender exited across the restart (%v); a UDP or RTP sender has no "+
					"connection for the restart to end", arm.name, rig.first.exitStatus())
			}

			// The successor's route admits the return, with nothing refused. On
			// eRTMP the door logs the bind after Reader.Initialize's two-second
			// analyzePeriod (newERTMPProducer), so the return read here is about two
			// seconds after the reconnect and the Interval opens at once after it.
			// On CMAF-Ingest the return is the first header the successor accepted,
			// and a no-init refusal before the let-go was the let-go encoder's next
			// upload, not the return (encoderReturn, dev-1087).
			returned, strays, ok := encoderReturn(processText(r.node), arm.transport, t0, letGo)
			if !ok {
				t.Fatalf("%s: the successor never took the encoder's return\n%s", arm.name,
					tail(processText(r.node)))
			}
			if r.reported() && returned.Before(letGo.Truncate(time.Millisecond)) {
				t.Errorf("%s: the successor took an input at %s, before the encoder was let go at %s: "+
					"it took the session the stop ended, not the return", arm.name,
					returned.Format(time.RFC3339Nano), letGo.Format(time.RFC3339Nano))
			}
			scrape := string(mustScrape(t, r.Harness))
			for name, value := range ParseMetrics([]byte(scrape)) {
				if strings.Contains(name, `reason="no-init"`) && strings.Contains(name, `transport="cmaf-ingest"`) {
					value -= float64(strays)
				}
				if strings.HasPrefix(name, "open_origin_ingest_refusals_total{") && value > 0 {
					t.Errorf("%s: the door refused across the restart: %v", arm.name, refusalSeries(scrape))
					break
				}
			}

			// The outage is the encoder's: one held position, the one the
			// successor holds until the return's first IDR, and the sender's GOP, which
			// puts that IDR at most one GOP away (dev-955). The GOP is read off the
			// sender's own command, not assumed to be d.
			outage, bound := opened.Logged.Sub(returned), d+r.senderGOP(arm.feed)
			if outage > bound {
				t.Errorf("%s: the new Interval opened %s after the return, more than one held position "+
					"and one GOP of the sender (%s)", arm.name, outage, bound)
			}
			for _, record := range recordsOfType(timelineRecords(t, r.Harness), "filler.opened") {
				if !record.Logged.Before(t0.Truncate(time.Millisecond)) {
					t.Errorf("%s: the channel filled at %s across a restart its encoder came straight "+
						"back from", arm.name, record.Logged.Format(time.RFC3339Nano))
				}
			}
			// The restarted channel reads its log back before it records the
			// Programme on air, so the restart adds no second row for it (dev-1293).
			programmes := map[any]int{}
			for _, record := range recordsOfType(timelineRecords(t, r.Harness), "programme.entry") {
				programmes[record.Payload["programmeID"]]++
			}
			if len(programmes) == 0 {
				t.Errorf("%s: the log holds no Programme; the hourly default records the one on air", arm.name)
			}
			for id, rows := range programmes {
				if rows > 1 {
					t.Errorf("%s: the log holds %d rows for Programme %v across one restart, want 1",
						arm.name, rows, id)
				}
			}
			covered := int((opened.Logged.Sub(t0) + d - 1) / d)
			if len(gaps) > covered {
				t.Errorf("%s: %d EXT-X-GAP positions after the restart, more than the %d positions the "+
					"%s from the reload to the new Interval covers", arm.name, len(gaps), covered,
					opened.Logged.Sub(t0))
			}

			dir := r.persistReport("channel-restart-"+arm.name, map[string]any{
				"transport": arm.transport, "arm": arm.name, "sender": sender,
				"letGoAfter": durationSince(letGo, t0), "relaunched": rig.relaunched,
				"returnedAfter": returned.Sub(t0).String(), "intervalAfter": opened.Logged.Sub(t0).String(),
				"intervalAfterReturn": outage.String(), "gaps": len(gaps), "firstExit": fmt.Sprint(rig.first.exitStatus()),
				"refusedBeforeLetGo": strays,
			})
			t.Logf("%s/%s: let go after %s, returned after %s, new Interval %s after the return, %d gap "+
				"positions; evidence in %s", arm.name, sender, durationSince(letGo, t0),
				returned.Sub(t0), outage, len(gaps), dir)
			r.Close()
		})
	}
}

// durationSince is at - since, or "never" for a zero at.
func durationSince(at, since time.Time) string {
	if at.IsZero() {
		return "never"
	}
	return at.Sub(since).String()
}

// relaunchingSender is the rig's reconnecting encoder: it relaunches the arm's
// sender once it has exited and stayed gone for delay. A delay of zero is the
// best case, an encoder that reconnects at once; a real encoder's own retry
// delay is a non-zero one (dev-756 measures those against the start grace).
//
// poll is called from the test goroutine, because launchFeed can fail the test.
// A sender that never exits, the chunked CMAF-Ingest poster that reconnects by
// itself, is never relaunched.
type relaunchingSender struct {
	r     *matrixRun
	feed  matrixFeed
	delay time.Duration

	// first is the sender running when the rig was made.
	first *Process
	// exited and relaunched are when each exit was seen and each relaunch
	// made, in order.
	exited, relaunched []time.Time
}

// senderGOP is the GOP of the arm's sender, read off the command that encodes
// it as legGOP reads the redundant legs' (dev-955): ffmpeg's -g or GStreamer's
// key-int-max, over the feed's rate. tsduck replays a file, so its GOP is read
// off the Makefile recipe that encodes that file. The chunked poster replays a
// capture cut into fragments of d, each opening on an IDR, so its GOP is at
// most d.
func (r *matrixRun) senderGOP(feed matrixFeed) time.Duration {
	r.t.Helper()
	if r.transport == "cmaf-ingest" && feed.chunked {
		return matrixSegment
	}
	command, rate := strings.Join(r.feedArgs(feed), " "), feed.rate
	keyframes := regexp.MustCompile(`(?:^| )-g (\d+)(?: |$)`)
	switch r.sender {
	case "gstreamer":
		command, keyframes = strings.Join(r.gstreamerArgs(feed), " "), regexp.MustCompile(`key-int-max=(\d+)`)
	case "tsduck":
		makefile, err := os.ReadFile(filepath.Join("..", "..", "Makefile"))
		if err != nil {
			r.t.Fatalf("reading the Makefile for tsduck's feed recipe: %v", err)
		}
		_, recipe, _ := strings.Cut(string(makefile), "$(LIVE_SENDER_FEEDS)/feed-%.ts:")
		recipe, _, _ = strings.Cut(recipe, "\n\n")
		fps := regexp.MustCompile(`rate=(\d+)`).FindStringSubmatch(recipe)
		if fps == nil {
			r.t.Fatalf("no rate in tsduck's feed recipe:\n%s", recipe)
		}
		command = recipe
		rate, _ = strconv.Atoi(fps[1])
	}
	match := keyframes.FindStringSubmatch(command)
	if match == nil || rate <= 0 {
		r.t.Fatalf("no GOP or rate (%d) in %s's command: %s", rate, r.sender, command)
	}
	frames, err := strconv.Atoi(match[1])
	if err != nil {
		r.t.Fatalf("the GOP %q in %s's command: %v", match[1], r.sender, err)
	}
	return time.Duration(frames) * time.Second / time.Duration(rate)
}

// relaunchingSender wraps the arm's running sender.
func (r *matrixRun) relaunchingSender(feed matrixFeed, delay time.Duration) *relaunchingSender {
	return &relaunchingSender{r: r, feed: feed, delay: delay, first: r.feed}
}

// poll notes an exit of the running sender and relaunches it once delay has
// passed since.
func (s *relaunchingSender) poll() {
	if !s.r.feed.hasExited() {
		return
	}
	if len(s.exited) == len(s.relaunched) {
		s.exited = append(s.exited, time.Now())
	}
	if time.Since(s.exited[len(s.exited)-1]) < s.delay {
		return
	}
	s.relaunched = append(s.relaunched, time.Now())
	s.r.launchFeed(s.feed)
}
