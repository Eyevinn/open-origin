//go:build live

package live

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// dev-233's two lanes: a source that comes back with its own timeline restarted.
//
// They began as recording lanes during the investigation (2026-09-21)
// and assert the repair now. What they measured before it is written
// into each one, because the numbers are what say the repair is a repair.

// TestIssue233APlainEncoderRestartIsAbsorbedAtEveryOutageLength is the bisect
// dev-233 asked for, and it came back negative — which is the claim.
//
// A CMAF-Ingest encoder that is stopped and started again, restarting its own
// timeline from zero (test/cmafposter on a fresh start, and any encoder that
// carries no wall-clock base), costs the channel one re-anchor and no media.
// The length of the outage changes nothing: the video half breaks the anchor
// and every other track is released against the new one.
//
// Measured at every gap below, before and after the repair: implausible 0 and
// unanchorable 0 on both tracks, reanchors +1.
func TestIssue233APlainEncoderRestartIsAbsorbedAtEveryOutageLength(t *testing.T) {
	t.Parallel()
	feed := matrixFeed{size: "640x360", rate: 25, chunked: true}
	for _, gap := range []time.Duration{
		10 * time.Second, 30 * time.Second, 60 * time.Second, 90 * time.Second,
	} {
		t.Run(fmt.Sprintf("gap-%s", gap), func(t *testing.T) {
			r := startMatrix(t, scenarioSpec{Transport: "cmaf-ingest", LossTimeout: "10s"}, "ffmpeg")
			r.declareOutageNoise()
			r.expectsTruncationDiscards(anyAmount, "the encoder is taken away wherever the stream is, and the one that "+
				"returns can open on an IDR inside the position the old one left open; never measured moving here, "+
				"so no bound has been held against a run")
			// Bounded here, and required after the return where the fill wrote
			// a position the return owns (dev-913, dev-2744), as on the matrix lanes.
			returnsReason := "the encoder restarts after the gap into positions the fill wrote over it: 153 to 194 " +
				"units in the run that first counted it"
			r.expectsFillerReturnDiscards(boundedByEvents, returnsReason)
			r.expectsReanchors("ladder", 1, "encoder restart", requiredAtEvents, "the restart after the gap begins a "+
				"timeline of its own, which the lane asserts and every gap of the four archived runs (dev-1674) shows")
			r.expectsReanchorDiscards(boundedByEvents, "the restart after the gap is re-anchored, and the units of the new session that no "+
				"Interval can place, ahead of its first IDR or below its boundary, are discarded: 8 to 46 "+
				"units a gap in the run that first counted it (dev-645)")
			r.startFeed(feed)
			waitForLive(t, r.Harness, r.tracks()...)
			waitForPublishedHLSPlaylists(t, r.Harness)

			// How long the encoder ran before it was taken away is the other
			// half of the distance the plausibility clamp measures — the age of
			// the anchor, not the outage — so it is written down rather than
			// left to whatever the rig happened to take.
			const ranFor = 20 * time.Second
			time.Sleep(ranFor)

			before := ParseMetrics(mustScrape(t, r.Harness))
			intervalsBefore := len(recordsOfType(timelineRecords(t, r.Harness), "interval.opened"))
			stopped := time.Now()
			r.stopFeed()
			time.Sleep(gap)
			r.startFeed(feed)
			r.WaitFor(90*time.Second, "the channel back on real media after the restart",
				func() (bool, string, error) {
					body, err := r.metrics()
					if err != nil {
						return false, string(body), err
					}
					values := ParseMetrics(body)
					live := strings.Contains(string(body),
						`open_origin_channel_state{channel="ladder",state="LIVE"} 1`)
					key := producedKey(r.video)
					return live && values[key] > before[key],
						fmt.Sprintf("produced=%.0f->%.0f live=%t", before[key], values[key], live), nil
				})
			// Settled, so that a counter the seam moves a second later is this
			// lane's finding rather than the next lane's.
			time.Sleep(10 * time.Second)
			after := ParseMetrics(mustScrape(t, r.Harness))
			if returnLandedInFill(t, r.Harness, intervalsBefore) {
				r.expectsFillerReturnDiscards(requiredAtEvents, returnsReason)
			} else {
				t.Logf("gap=%s: the restart re-anchored on the boundary after the fill's last position, so the fill "+
					"wrote no position it owns and sink is bounded but not required to move", gap)
			}

			for _, track := range r.tracks() {
				for _, name := range []string{
					"open_origin_pts_implausible_total", "open_origin_units_unanchorable_total",
				} {
					was, now := trackSeries(before, name, "ladder", track), trackSeries(after, name, "ladder", track)
					if now != was {
						t.Errorf("a %s outage cost %s %.0f units on %s (was %.0f); an encoder "+
							"restart both tracks make together is a re-anchor and costs none",
							gap, track, now, name, was)
					}
				}
			}
			if got := reanchorsOf(after, "ladder") - reanchorsOf(before, "ladder"); got != 1 {
				t.Errorf("a %s outage opened %.0f Intervals under a broken anchor, want exactly 1: "+
					"the returning timeline is one re-anchor and the grid does not move", gap, got)
			}
			// And the two halves came back together. Since the video-presence
			// gate came off, the audio half of a restart is often repaired by
			// a map of its own *before* the video half breaks the channel
			// anchor — it corroborates first — so the seam now has two
			// mechanisms acting on it within a second of each other, and where
			// the two tracks end up is worth asserting rather than assuming.
			assertEdgesAligned(t, r, fmt.Sprintf("a %s outage", gap))

			dir := r.persistReport("issue233-restart-"+gap.String(), map[string]any{
				"gap": gap.String(), "ranFor": ranFor.String(),
				"recovered": time.Since(stopped).String(),
				"reanchors": reanchorsOf(after, "ladder") - reanchorsOf(before, "ladder"),
			})
			t.Logf("gap=%s: the encoder restarted and the channel absorbed it in one re-anchor "+
				"with nothing refused; evidence in %s", gap, dir)
			r.Close()
		})
	}
}

// TestIssue233ATrackThatReturnsAloneOntoAChannelWithNoVideoKeepsItsMedia is the
// seam the issue actually read, and since the video-presence gate came off it
// is the repair's hardest case rather than its declared limit.
//
// **What this seam is, measured on 2026-09-21.** The poster's video feeder
// spends its twenty reconnect attempts inside twenty seconds and gives up; the
// audio feeder, whose fragments are longer, still has attempts left when the
// window clears, so the door readmits **stream1 alone** and stream0 never
// declares its format again. The channel's video half is slate from the cut
// onward.
//
// **What used to happen.** The audio track was refused in whole evidence
// buffers for as long as it kept sending — 4352 units, seventeen buffers of
// 256, measured twice — because the repair required a video reading to sync a
// second anchor to and there was none. The node therefore held one of its two
// tracks and would not place it, and the channel reported **FILLER**: whole
// loss, on a channel that had real audio in hand.
//
// **What happens now.** The track is restored to the offset its own Interval
// established, which needs no other track to be correct, so it keeps its media
// and lands at the live edge. The channel reports DEGRADED — partial loss,
// which is the true statement — and that is asserted here because the state was
// the sharpest evidence that refusing cost more than the media.
//
// **"Is the video half back" is produced minus filled, and the distinction is
// this lane's own finding.** open_origin_segments_produced_total counts every
// segment the packager closes, filler included, so a video track that has been
// slate for two minutes reads as producing. The first version of this lane
// asked it that way, concluded the video was back, and asserted against a
// channel that was on filler throughout.
func TestIssue233ATrackThatReturnsAloneOntoAChannelWithNoVideoKeepsItsMedia(t *testing.T) {
	t.Parallel()
	feed := matrixFeed{size: "640x360", rate: 25, chunked: true}
	r := startMatrix(t, scenarioSpec{Transport: "cmaf-ingest", LossTimeout: "10s",
		AttemptsPerMinute: 8}, "ffmpeg")
	r.declareFlapNoise(false)
	r.expectsFillerReturnDiscards(requiredAtEvents, "the audio track returns alone into positions the fill wrote: 143 to 171 units in the run "+
		"that first counted it")
	r.expectsDiscards("sink", "the audio track's return alone has measured past two positions: 207 units "+
		"against 188 for one return (dev-889)")
	r.expectsReanchors("ladder", 1, "video track's return", boundedByEvents, "when the door's window clears for the video "+
		"feeder too, stream0 comes back on a timeline of its own: one re-anchor in the one archived run that readmitted "+
		"it, none in the ten that kept it out (dev-2582)")
	r.startFeed(feed)
	waitForLive(t, r.Harness, r.tracks()...)
	waitForPublishedHLSPlaylists(t, r.Harness)
	time.Sleep(20 * time.Second)
	before := ParseMetrics(mustScrape(t, r.Harness))

	// The encoder goes, and the door's budget is spent by manifest POSTs,
	// which are routed, counted and dropped: this lane wants the door
	// exhausted, not a channel flapping.
	r.stopFeed()
	poster := newCMAFFlapper(r.Harness)
	began := time.Now()
	for range 16 {
		time.Sleep(500 * time.Millisecond)
		_, _ = poster.post()
		time.Sleep(500 * time.Millisecond)
	}
	t.Logf("the flap ran %s: %d attempts, %d admitted, %d refused",
		time.Since(began), poster.attempts, poster.admitted, poster.refused)

	// The encoder comes back into a door that is still refusing it, and the
	// wait is a fixed span rather than a condition: which of the two tracks is
	// admitted, and whether the other one ever is, is the measurement.
	r.startFeed(feed)
	time.Sleep(2 * time.Minute)
	body := mustScrape(t, r.Harness)
	after := ParseMetrics(body)

	videoReturned := realSegments(after, r.video) > realSegments(before, r.video)
	implausible := seamLoss(after, before, "open_origin_pts_implausible_total", r.tracks())
	unanchorable := seamLoss(after, before, "open_origin_units_unanchorable_total", r.tracks())

	for _, series := range []struct {
		name string
		loss map[string]float64
	}{{"open_origin_pts_implausible_total", implausible},
		{"open_origin_units_unanchorable_total", unanchorable}} {
		for track, lost := range series.loss {
			if lost != 0 {
				t.Errorf("%s lost %.0f units on %s across the seam; a track whose own timeline "+
					"moved takes a map of its own, and needs no video to do it (dev-233)",
					track, lost, series.name)
			}
		}
	}

	// The declaration above is the sweep's, which sees only the channel's
	// count; the zero the video-out case owes is held here, on the scrape
	// videoReturned is read from (dev-2582).
	reanchors := reanchorsOf(after, "ladder") - reanchorsOf(before, "ladder")
	if !videoReturned && reanchors != 0 {
		t.Errorf("the video half never came back and the channel re-anchored %.0f time(s); the audio track "+
			"alone takes a map of its own and does not move the channel's anchor (dev-233, dev-2582)", reanchors)
	}

	// The channel says what the node actually has. With the audio track placed
	// and the video half on slate this is partial loss, and a node that reports
	// whole loss while holding one of its two tracks is a node whose state is
	// lying about its own media.
	if !videoReturned {
		degraded := fmt.Sprintf(`open_origin_channel_state{channel="ladder",state=%q} 1`,
			"DEGRADED")
		if !strings.Contains(string(body), degraded) {
			t.Errorf("the video half never came back and the audio half is being placed, and the "+
				"channel does not report DEGRADED; FILLER is whole loss and this is not that\n%s",
				channelStates(string(body)))
		}
	}

	admitted := []string{}
	for _, line := range strings.Split(processText(r.node), "\n") {
		if strings.Contains(line, "a cmaf-ingest track declared its format") {
			admitted = append(admitted, strings.TrimSpace(line))
		}
	}
	dir := r.persistReport("issue233-flap-seam", map[string]any{
		"videoReturned": videoReturned, "implausible": implausible,
		"unanchorable": unanchorable, "admissions": len(admitted),
		"channelStates": channelStates(string(body)),
		"reanchors":     reanchors,
	})
	t.Logf("the encoder returned %s after it was taken away; video producing again: %t; "+
		"implausible %v, unanchorable %v; states %s; evidence in %s\nthe door admitted:\n%s",
		time.Since(began), videoReturned, implausible, unanchorable,
		channelStates(string(body)), dir, strings.Join(admitted, "\n"))
	r.Close()
}

// channelStates is the ladder's state series, for a message that has to say
// which state the channel was in rather than only which one it was not.
func channelStates(body string) string {
	var in []string
	for _, line := range strings.Split(body, "\n") {
		if strings.HasPrefix(line, `open_origin_channel_state{channel="ladder"`) &&
			strings.HasSuffix(strings.TrimSpace(line), " 1") {
			in = append(in, strings.TrimSpace(line))
		}
	}
	return strings.Join(in, " ")
}

// TestIssue233ATrackThatReconnectsAloneKeepsItsMedia is the repair's own lane,
// and the seam is scripted rather than waited for.
//
// **Why it has to be scripted.** The case dev-233 exists for is one track's
// timeline moving while the channel's does not, and no flap produces that on
// purpose: a flap takes the whole encoder, and which of its tracks the door
// readmits first is decided by an attempt table. The investigation caught it
// twice by luck — on 2026-09-21 the audio feeder's POST was closed by the
// rebind window (dev-232) and reconnected while the video half kept running, which
// is how 4352 units came to be measured — and a lane that can only be produced
// by luck is a lane that measures nothing on the runs where the luck does not
// happen. test/cmafposter's -restart-track ends one feeder's session where it
// has got to, and run reconnects it from the fragment after: exactly what a
// receiver closing one POST does to a real source (§6.2 item 5), and exactly
// the one-fragment forward step the repair is about.
//
// **The claim:** the audio track's own timeline steps, the video track's does
// not, and the audio keeps its media — nothing on either counter, no Interval
// boundary, and the channel does not leave LIVE for it.
func TestIssue233ATrackThatReconnectsAloneKeepsItsMedia(t *testing.T) {
	t.Parallel()
	r := startMatrix(t, scenarioSpec{Transport: "cmaf-ingest", LossTimeout: "10s"}, "ffmpeg")
	r.expectsTruncationDiscards(anyAmount, "the track that reconnects alone opens a new run whose first sample can land inside the "+
		"position its last session left open: 89 units in the run that first counted it")
	// The reconnect is one closed POST on one track: the branch reports the
	// track it lost and refuses the request that arrives while it rebinds
	// (dev-232), and neither is this lane's subject.
	r.expectsWarning("the input went away; rebinding",
		"one track's POST ends and reconnects, which the branch reports as it reports any "+
			"closed connection")
	r.expectsWarning("a cmaf-ingest request was refused",
		"the reconnecting track lands in the second the branch has withdrawn its route and not "+
			"yet rebound it (dev-232)")

	const restartAfter = 30 * time.Second
	r.waitForDoor()
	r.feed = startProcess(t, "cmafposter", "go",
		"run", filepath.Join("..", "..", "test", "cmafposter"),
		"-url", fmt.Sprintf("http://127.0.0.1:%d%s", r.ports.CMAFIngest, matrixIngestPath),
		"-fixture", filepath.Join("..", "..", "test", "cmafposter", "testdata"),
		"-restart-track", "stream1", "-restart-after", restartAfter.String())
	r.WaitFor(60*time.Second, "the poster to read its fixture and start posting",
		func() (bool, string, error) {
			log := processText(r.feed)
			return strings.Contains(log, "tracks from"), log, nil
		})
	waitForLive(t, r.Harness, r.tracks()...)
	waitForPublishedHLSPlaylists(t, r.Harness)
	// An arrival-time channel exports the A/V drift (dev-1672's other half): the
	// gauge appears once both reference tracks place, so it is waited for, and
	// before the reconnect below, which is not this check's to span.
	r.WaitFor(60*time.Second, "open_origin_av_drift_seconds on an arrival-time channel",
		func() (bool, string, error) {
			_, present, body, err := r.metric(`open_origin_av_drift_seconds{channel="ladder"}`)
			return present, body, err
		})
	before := ParseMetrics(mustScrape(t, r.Harness))

	// The poster says when it has done it, so the lane waits on the event
	// rather than on the clock that was meant to produce it.
	r.WaitFor(restartAfter+60*time.Second, "the audio track's session to end and reconnect",
		func() (bool, string, error) {
			log := processText(r.feed)
			return strings.Contains(log, "on purpose"), log, nil
		})
	// Long enough that a run refused at the evidence buffer's bound would have
	// reached it several times over: one buffer is 256 units, about 5.5 s of
	// audio on this fixture.
	time.Sleep(45 * time.Second)
	after := ParseMetrics(mustScrape(t, r.Harness))

	if got := realSegments(after, r.video) - realSegments(before, r.video); got <= 0 {
		t.Fatalf("the video half produced %.0f real segments across the seam; this lane needs it "+
			"running, or it is measuring the refusal branch by accident", got)
	}
	for _, name := range []string{
		"open_origin_pts_implausible_total", "open_origin_units_unanchorable_total",
	} {
		for track, lost := range seamLoss(after, before, name, r.tracks()) {
			if lost != 0 {
				t.Errorf("%s lost %.0f units on %s when one track reconnected alone; the channel "+
					"anchor is not that track's to move, but its own map is (dev-233)",
					track, lost, name)
			}
		}
	}
	if got := reanchorsOf(after, "ladder") - reanchorsOf(before, "ladder"); got != 0 {
		t.Errorf("one track reconnecting opened %.0f Intervals under a broken anchor; a track "+
			"that cannot anchor the channel must not move the channel's anchor", got)
	}
	// The repair engaged rather than the seam simply not happening. Without
	// this the lane passes when the poster's restart flag silently does
	// nothing, which is the failure mode a lane built on a new rig knob has.
	if !strings.Contains(processText(r.node), "a track's own timeline moved and the channel's did not") {
		t.Error("the node never said a track took a map of its own, so this lane measured a seam " +
			"that did not happen rather than the repair")
	}

	// **Alignment is read off the grid and not off open_origin_av_drift_seconds.**
	// That gauge is grid time minus arrival, differenced between the reference
	// tracks: it says when the two tracks arrived, which moves with the feeder's
	// pacing, not where they were published. On a healthy channel fed by this
	// poster with -wallclock it read about 0.02 s, flat across 12 minutes. The
	// 0.07–0.18 s this lane once persisted came from the poster sleeping a
	// fragment's duration after each post, which let the tracks fall behind
	// their own decode times at different rates (dev-1035). Where the tracks actually sit is a question about
	// the positions they published, and the playlists answer it without any
	// arrival stamp in the arithmetic.
	videoEdge, audioEdge := assertEdgesAligned(t, r, "the reconnect")

	dir := r.persistReport("issue233-single-track-reconnect", map[string]any{
		"restartAfter": restartAfter.String(),
		"implausible":  seamLoss(after, before, "open_origin_pts_implausible_total", r.tracks()),
		"unanchorable": seamLoss(after, before, "open_origin_units_unanchorable_total", r.tracks()),
		"avDriftGauge": after[`open_origin_av_drift_seconds{channel="ladder"}`],
		"videoEdge":    videoEdge,
		"audioEdge":    audioEdge,
		"reanchors":    reanchorsOf(after, "ladder") - reanchorsOf(before, "ladder"),
	})
	t.Logf("the audio track reconnected alone and kept its media; the two edges are %d positions "+
		"apart and the A/V gauge reads %.4fs; evidence in %s",
		videoEdge-audioEdge, after[`open_origin_av_drift_seconds{channel="ladder"}`], dir)
	r.Close()
}

// realSegments is the media a track actually produced: every segment the
// packager closed, less the ones the generator filled.
//
// The subtraction is the point. open_origin_segments_produced_total counts what
// the packager closed whoever wrote the samples, so a track that has been slate
// for two minutes still climbs — which is not a defect in the series (a filled
// segment *is* produced, and that is what keeps the timeline unbroken) but it
// is not the question "is this track's encoder back", and asking it that way is
// how one of these lanes first read a filled channel as a live one.
func realSegments(values map[string]float64, track string) float64 {
	return values[producedKey(track)] -
		values[fmt.Sprintf(`open_origin_segments_filled_total{channel="ladder",track=%q}`, track)]
}

// producedKey is the ladder's per-track production series.
func producedKey(track string) string {
	return fmt.Sprintf(`open_origin_segments_produced_total{channel="ladder",track=%q}`, track)
}

// seamLoss is how far one counter family moved on each track across the seam,
// summed over any label besides channel and track (trackSeries).
func seamLoss(after, before map[string]float64, name string, tracks []string) map[string]float64 {
	loss := map[string]float64{}
	for _, track := range tracks {
		loss[track] = trackSeries(after, name, "ladder", track) - trackSeries(before, name, "ladder", track)
	}
	return loss
}

// assertEdgesAligned reads where the two tracks actually are, off the positions
// they published, and reports the pair.
//
// **Alignment is read off the grid and not off open_origin_av_drift_seconds.**
// That gauge is grid time minus arrival, differenced between the reference
// tracks: it says when the two tracks arrived, which moves with the feeder's
// pacing, not where they were published (dev-1035; about 0.02 s on a healthy
// channel). Where the tracks sit is a question about what they published, and
// the playlists answer it with no arrival stamp in the arithmetic at all.
func assertEdgesAligned(t *testing.T, r *matrixRun, what string) (video, audio int64) {
	t.Helper()
	videoAt, _, err := mediaPositions(r.Harness, r.video)
	if err != nil {
		t.Fatalf("reading the video playlist after %s: %v", what, err)
	}
	audioAt, _, err := mediaPositions(r.Harness, r.audio)
	if err != nil {
		t.Fatalf("reading the audio playlist after %s: %v", what, err)
	}
	if len(videoAt) == 0 || len(audioAt) == 0 {
		t.Fatalf("a track published no positions after %s: video %d, audio %d",
			what, len(videoAt), len(audioAt))
	}
	video, audio = videoAt[len(videoAt)-1].Number, audioAt[len(audioAt)-1].Number
	if apart := video - audio; apart < -1 || apart > 1 {
		t.Errorf("after %s the video edge is at position %d and the audio edge at %d, %d apart; "+
			"a track given a map of its own must stay on the channel's own live edge",
			what, video, audio, apart)
	}
	return video, audio
}
