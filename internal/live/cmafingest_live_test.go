//go:build live

package live

import (
	"bytes"
	"fmt"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

// DASH-IF CMAF-Ingest end to end (ING-14): three lanes at the node's own
// CMAF-Ingest door — this repository's own poster, then ffmpeg's dash muxer,
// then one oversize fragment.
//
// What these measure that no unit test can is the whole path an encoder takes:
// a real POST over a real socket, through the bounded reader and the box
// decoder, into api.MediaUnits carrying the encoder's own tfdt, onto the grid,
// and out as playlists a player fetches. The unit tests drive the handler
// in-process with fragments this repository built, which makes them also the
// tests that cannot discover a real muxer's quirks — that a CMAF header's mdhd
// timescale differs between the video and audio tracks, for one, which is the
// measurement the whole wire-learned-timescale decision rests on.
//
// **Two feeders, because the receiver accepts two POST shapes and only one of
// them is the protocol's.** test/cmafposter holds one chunked POST per track
// open for the length of the stream, which is what several deployed encoders do
// and is not what §6.2 item 3 describes; ffmpeg's dash muxer posts one object
// per request, which is. A lane that ran only the first would leave the
// normative shape asserted and not measured, and a lane that ran only the
// second would leave the shape this repository's own poster uses — and dev-159's
// two-node lane depends on — unmeasured.
//
// **25 fps on the ffmpeg feeder, and -g 50, so a key frame lands on every
// segment boundary the template declares.** The poster's fixture is the
// transport-stream capture this repository already commits, at its own rate.

// TestACMAFIngestPostServesAChannelOnBothDeclaredTracks is the long-running
// chunked shape, end to end.
func TestACMAFIngestPostServesAChannelOnBothDeclaredTracks(t *testing.T) {
	t.Parallel()
	h := newHarness(t, "cmaf-ingest")

	// The node is the side that binds, so the harness started it with no feed
	// at all and this is where the encoder joins. startCMAFIngestFeed waits for
	// the node's own line naming the address its door took, which is proof the
	// socket exists rather than the two seconds a person would allow.
	h.startCMAFIngestFeed()
	assertCMAFIngestServesTheChannel(t, h)

	// **The tfdt reached the grid as the encoder counted it.** This is the
	// assertion the lane exists for and it is stronger than a number: the
	// fixture's video track counts in 90 kHz and its audio track in 48 kHz, so
	// a receiver that took one timescale for both, or that rescaled the video
	// on the way in and lost the residue, would place the two tracks' units
	// nearly two to one apart on the grid and no position would ever be
	// complete on both tracks. The availability probe in the shared body is
	// what would fail, and it fetches a position on the video track while
	// waitForLive has already required both.
}

// TestAnFFmpegDashMuxerPostsPerFragmentToTheSameDoor is §6.2 item 3's shape:
// one CMAF segment per request, on a persistent connection.
//
// It is a lane of its own rather than a subtest because it is a different
// program with a different flag set reaching the same receiver, and because its
// failure means something different: the poster failing is this repository's
// encoder being wrong, and ffmpeg failing is this repository's *receiver* being
// wrong about what a real muxer sends.
func TestAnFFmpegDashMuxerPostsPerFragmentToTheSameDoor(t *testing.T) {
	t.Parallel()
	h := newHarness(t, "cmaf-ingest")

	h.WaitFor(15*time.Second, "the node's cmafIngest door to name the address it bound",
		func() (bool, string, error) {
			log := processText(h.node)
			return strings.Contains(log, fmt.Sprintf("cmafIngest=127.0.0.1:%d", h.ports.CMAFIngest)),
				log, nil
		})
	h.feed = startProcess(h.t, "ffmpeg dash-post", "ffmpeg",
		h.cmafIngestFFmpegArgs(h.videoEncoder())...)
	h.WaitFor(40*time.Second, "the dash muxer to start posting", func() (bool, string, error) {
		log := processText(h.feed)
		return strings.Contains(log, "frame="), log, nil
	})

	assertCMAFIngestServesTheChannel(t, h)
}

// assertCMAFIngestServesTheChannel is the shared body of the two carrying
// lanes: the channel goes live on both declared tracks, a real media position
// is fetchable, and production continues with no refusal and no restart.
func assertCMAFIngestServesTheChannel(t *testing.T, h *Harness) {
	t.Helper()

	waitForLive(t, h, "stream0", "stream1")

	restartKey := `open_origin_channel_restarts_total{channel="ladder"}`
	producedKey := `open_origin_segments_produced_total{channel="ladder",track="stream0"}`
	restartsBefore, _, _, _ := h.metric(restartKey)
	producedBefore, _, _, _ := h.metric(producedKey)

	h.WaitFor(30*time.Second, "continued production over CMAF-Ingest with no refusal and no restart",
		func() (bool, string, error) {
			body, err := h.metrics()
			values := ParseMetrics(body)
			// A refusal on this door would mean a path did not route, a
			// credential did not match, or a fragment was over the budget —
			// each of which is a different lane's subject arriving here as a
			// silence, because the channel would simply never go live.
			if strings.Contains(string(body), "open_origin_ingest_refusals_total") {
				return false, "the door refused something:\n" + string(body), nil
			}
			ready := values[producedKey] > producedBefore && values[restartKey] == restartsBefore
			return ready, fmt.Sprintf("produced=%.0f->%.0f restarts=%.0f->%.0f",
				producedBefore, values[producedKey], restartsBefore, values[restartKey]), err
		})

	var positions []Position
	h.WaitFor(20*time.Second, "a CMAF-Ingest-backed video position", func() (bool, string, error) {
		var body string
		var err error
		positions, body, err = mediaPositions(h, "stream0")
		return err == nil && len(positions) > 0, body, err
	})
	position := positions[len(positions)-1]
	report, err := ProbeAvailability(t.Context(), h.public, []Position{position})
	requireCompleteAvailability(t, "CMAF-Ingest stream0", []Position{position}, report, err)
	if report.Positions[0].Status != 200 {
		t.Fatalf("a CMAF-Ingest-backed position %d returned HTTP %d, want 200: %#v",
			position.Number, report.Positions[0].Status, report)
	}

	// **SourceInfo.TimelineInherited, on the operator's surface.** This was once a
	// recorded absence rather than an assertion: the inputs block was built from
	// the arrival *rate* readings, and an access-unit producer reports no rate at
	// all — it has no datagrams to count — so a live CMAF-Ingest input appeared
	// nowhere on that body. dev-166 made the block the *declared* inputs, which is
	// what put this transport on it, and the field ING-14 says Describe exists for
	// with it.
	//
	// The branch's own answer is asserted in internal/ingest
	// (TestAnInputReportsItsChannelsAnchorAndNotItsOwnTransport); this is the
	// same answer having travelled through internal/hub, internal/monitor and
	// the node's own wiring.
	//
	// **And the answer for this scenario is false**, which is dev-248 and not a
	// regression: cmaf-ingest.cue.tmpl declares no anchorSource, so this
	// channel is on the arrival-time anchor and its timing stage estimates the
	// grid from arrival — exactly like the same door's channel in
	// cmaf-ingest-anchored.cue.tmpl does not. The field once said true here
	// because it was read off the transport's name, and that reading is what sent
	// dev-233's investigation to the wrong stage. The true half is asserted on the
	// anchored lane (anchor_live_test.go).
	readout, body, err := streamsChannel(h, "ladder")
	if err != nil {
		t.Fatalf("reading /api/streams: %v\n%s", err, body)
	}
	if len(readout.Inputs) != 1 {
		t.Fatalf("/api/streams renders %d inputs for the ladder channel, want the one it declares:\n%s",
			len(readout.Inputs), body)
	}
	input := readout.Inputs[0]
	if input.Transport != "cmaf-ingest" || input.TimelineInherited {
		t.Errorf("/api/streams renders the input as %s with timeline_inherited=%t, want "+
			"cmaf-ingest with false — this scenario declares no anchorSource, so the node "+
			"estimates its grid from arrival whatever door it came through (dev-248)",
			input.Transport, input.TimelineInherited)
	}
	if input.Endpoint == "" {
		t.Errorf("/api/streams renders no endpoint for a live CMAF-Ingest input:\n%s", body)
	}
	// An access-unit producer counts no packets, so this input has a
	// description and no rate — and a zero rendered here would read as a live
	// channel receiving nothing, which is why the field is absent instead.
	if input.BitsPerSecond != nil {
		t.Errorf("/api/streams renders an arrival rate of %v for a transport that meters none",
			*input.BitsPerSecond)
	}
}

// TestAnOversizeFragmentIsRefusedAndTheChannelKeepsProducing is the door's
// per-fragment byte budget, measured rather than asserted.
//
// The receiver's per-fragment byte budget is the one bound on this door whose
// whole point is that it fires on a live connection, and the unit tests can
// only show that it fires. What they cannot show is the half an operator cares
// about: that the *channel* survives it. A bound that refused an oversize
// fragment by taking the channel off air would be worse than no bound at all.
//
// Three readings, because any one of them alone is weak. The counter advances,
// under the closed transport and reason labels the contribution doors' one
// refusal series uses (MON-12); the node's log names the refusal, so an
// operator can act on it; and the channel goes on producing positions across
// it.
func TestAnOversizeFragmentIsRefusedAndTheChannelKeepsProducing(t *testing.T) {
	t.Parallel()
	h := newHarness(t, "cmaf-ingest")

	// The two lines this lane exists to produce, declared so the teardown sweep
	// reads them as the subject rather than as noise. Declaring them is not a
	// formality: the sweep is what keeps a lane from passing while the node
	// complains about something nobody looked at.
	h.expectsWarning("a cmaf-ingest request was refused",
		"the poster sends one oversize fragment on purpose; this line, with the reason and the "+
			"status in it, is one of the three readings the lane asserts")
	h.expectsWarning("the input went away; rebinding",
		"the refusal closes the connection, which leaves the branch with no session — the ordinary "+
			"SourceLost and rebind path, and the reason the channel recovers rather than stopping")
	// The refusal counter is deliberately *not* declared to the sweep. The
	// sweep's zero-tolerance set is the three counters a healthy channel must
	// never move — refused segments, implausible timestamps, dropped units —
	// and a door refusal is none of them: it is a fact about a peer and not
	// about this channel's own production. The lane reads it directly instead,
	// which is the stronger reading anyway, because it checks the value rather
	// than the fact that something moved.

	const refusalKey = `open_origin_ingest_refusals_total{reason="fragment-too-large",transport="cmaf-ingest"}`
	before, _, _, _ := h.metric(refusalKey)

	// The oversize fragment is the third the poster sends, so the CMAF header
	// and two good fragments have already been accepted: the channel is live
	// and producing before the bound fires, which is what makes "keeps
	// producing" a measurement about recovery rather than about a channel that
	// never started.
	h.startCMAFIngestFeed("-oversize", "3", "-oversize-bytes", fmt.Sprint(32<<20))
	waitForLive(t, h, "stream0", "stream1")

	h.WaitFor(60*time.Second, "the refusal counter to advance by one", func() (bool, string, error) {
		body, err := h.metrics()
		values := ParseMetrics(body)
		got := values[refusalKey]
		return got >= before+1, fmt.Sprintf("refusals=%.0f->%.0f", before, got), err
	})

	h.WaitFor(20*time.Second, "the node to name the refusal with its reason and status",
		func() (bool, string, error) {
			log := processText(h.node)
			return strings.Contains(log, "reason=fragment-too-large") &&
				strings.Contains(log, "status=400"), log, nil
		})

	// And the channel keeps producing across it. The reading is taken *after*
	// the refusal so the growth cannot be production that happened before it,
	// which is the way this assertion is usually got wrong.
	producedKey := `open_origin_segments_produced_total{channel="ladder",track="stream0"}`
	producedAfterRefusal, _, _, _ := h.metric(producedKey)
	restartKey := `open_origin_channel_restarts_total{channel="ladder"}`
	restartsAfterRefusal, _, _, _ := h.metric(restartKey)

	h.WaitFor(40*time.Second, "the channel to keep producing after the refusal",
		func() (bool, string, error) {
			body, err := h.metrics()
			values := ParseMetrics(body)
			ready := values[producedKey] > producedAfterRefusal &&
				values[restartKey] == restartsAfterRefusal
			return ready, fmt.Sprintf("produced=%.0f->%.0f restarts=%.0f->%.0f",
				producedAfterRefusal, values[producedKey],
				restartsAfterRefusal, values[restartKey]), err
		})

	// The refusal is answered with a status and never with a detail about the
	// document: the reason is a metric label and the path is a log field, and
	// neither is a response body (§5.3 gives a receiver status codes and says
	// nothing about a body).
	if log := processText(h.node); strings.Contains(log, "credential") {
		t.Fatalf("the node's log mentions a credential on a door in mode none:\n%s", log)
	}
}

// aimMidPost sleeps until half a fragment past the chunked poster's next post
// and returns the post after it, which a stop aimed there has to finish
// before. The poster posts fragment i at its session's start plus i fragments
// (dev-1035), so post i goes out at about began + i·fragment on every track.
// Half a fragment past a post, a stop is not caught while a fragment's batch
// is on its way to the trunk (dev-766). Each caller judges the stop's end on its
// own evidence.
func aimMidPost(began time.Time, fragment time.Duration) time.Time {
	next := int64(time.Since(began)/fragment) + 1
	time.Sleep(time.Until(began.Add(time.Duration(next)*fragment + fragment/2)))
	return began.Add(time.Duration(next+1) * fragment)
}

// TestACMAFIngestChannelRestartedMidPostCountsTheFragmentItDrops is path (f)'s
// first live run (dev-729, dev-830): a control-plane restart of the channel,
// with the node up and the poster's long-running POST open on each track.
//
// The restart closes the session that POST is attached to. The POST stays
// open, so the encoder's next fragment is read into the closed session and
// counted whole on cmaf-ingest (deliver, dev-658) before the door answers and
// the encoder reconnects to the successor. That is one fragment a track a
// stop, every time: eight restarts measured 50 video and 94 audio units each,
// one grid position of each track, which is the fixture's fragment (one
// segment, gen.go). So the edge is required to move at each pipeline end and
// bounded by a position of each track's media a pipeline end.
//
// The stop is aimed half a fragment past one of the poster's posts. A stop
// that landed while a fragment's batch was still on its way to the trunk
// would add that fragment's tail (dev-766) and could read up to two positions.
func TestACMAFIngestChannelRestartedMidPostCountsTheFragmentItDrops(t *testing.T) {
	t.Parallel()
	h := newHarness(t, "cmaf-ingest")

	document, err := os.ReadFile(h.configPath)
	if err != nil {
		t.Fatalf("reading the scenario document: %v", err)
	}
	const anchor = `startPolicy: "strict"`
	declared := regexp.MustCompile(`segmentDuration: "([^"]+)"`).FindSubmatch(document)
	if !bytes.Contains(document, []byte(anchor)) || declared == nil {
		t.Fatalf("the cmaf-ingest scenario no longer declares %s and a segmentDuration; this lane edits "+
			"beside the first and aims by the second:\n%s", anchor, document)
	}
	fragment, err := time.ParseDuration(string(declared[1]))
	if err != nil {
		t.Fatalf("the scenario's segmentDuration %q: %v", declared[1], err)
	}

	h.declareDiscards("cmaf-ingest", eachPipelineEnd, requiredAtEvents, "the restart closes the session "+
		"under the poster's open POST, whose next fragment is read into it and counted whole (dev-658, path (f))")
	h.expectsDiscards("timing", "the restart cancels the old pipeline's stage with media still held, "+
		"and the restarted one starts again on the live feed (dev-658)")
	h.expectsPipelineEndDiscards("the restart ends the channel's pipeline with its feed posting")

	began := h.startCMAFIngestFeed()
	waitForLive(t, h, "stream0", "stream1")

	nextPost := aimMidPost(began, fragment)
	ended := func(track string) int { return strings.Count(processText(h.feed), "track "+track+": attempt") }
	endedBefore := map[string]int{"stream0": ended("stream0"), "stream1": ended("stream1")}
	_, tag, _ := controlConfig(t, h)
	edited := bytes.Replace(document, []byte(anchor), []byte(anchor+"\n\theartbeatInterval: \"1s\""), 1)
	if status, body := controlPut(t, h, "/api/config", tag, edited); status != http.StatusOK ||
		planAction(t, body) != "restart" {
		t.Fatalf("PUT /api/config with a new heartbeatInterval = %d, want 200 and a restart: %s", status, body)
	}
	// The bound has no headroom: it holds only if the stop finished before the
	// next post, inside the half fragment the aim left it.
	if late := time.Since(nextPost); late >= 0 {
		t.Fatalf("inconclusive-harness: the restart outlasted half a segment (%s past the next post); the stop "+
			"may have landed in a fragment's forward", late)
	}

	// The poster's own account of its POST ending, which it can only give after
	// the door answered the fragment the closed session counted: it fails up
	// to two writes past that fragment, since a write small enough to be taken
	// whole can still succeed into the closing connection (audio, every run).
	for track, before := range endedBefore {
		h.WaitFor(3*fragment, "the poster's "+track+" POST to end under the restart", func() (bool, string, error) {
			return ended(track) > before, processText(h.feed), nil
		})
	}
	waitForLive(t, h, "stream0", "stream1")

	body, err := h.metrics()
	if err != nil {
		t.Fatalf("scraping: %v", err)
	}
	evidence := map[string]float64{}
	for name, value := range ParseMetrics(body) {
		if strings.HasPrefix(name, `open_origin_dropped_units_total{channel="ladder",edge="cmaf-ingest",`) {
			evidence[name] = value
		}
	}
	t.Logf("after the restart: %v (report %s)", evidence, h.persistReport("cmaf-ingest-restart-mid-post", evidence))
}

// TestASegmentPostOverTheFragmentBudgetIsPackaged is dev-553 on a real socket:
// §6.2 item 3's one POST per segment, the segment sent as three CMAF chunks
// each padded to over 6 MiB, so every POST declares a Content-Length past the
// 16 MiB per-fragment budget while every fragment in it is inside the budget.
// The door used to refuse each such POST on its declared length before a body
// byte, and the channel never went live. The padding is mdat bytes no sample
// references, so what is packaged is the fixture.
func TestASegmentPostOverTheFragmentBudgetIsPackaged(t *testing.T) {
	t.Parallel()
	h := newHarness(t, "cmaf-ingest")

	const refusalKey = `open_origin_ingest_refusals_total{reason="fragment-too-large",transport="cmaf-ingest"}`
	h.startCMAFIngestFeed("-shape", "per-fragment", "-per-post", "3", "-pad-bytes", fmt.Sprint(6<<20))

	segmentPost := regexp.MustCompile(`track stream0: a POST of 3 fragments and (\d+) bytes was answered 200`)
	h.WaitFor(30*time.Second, "the poster to name a segment POST over the budget answered 200",
		func() (bool, string, error) {
			log := processText(h.feed)
			match := segmentPost.FindStringSubmatch(log)
			if match == nil {
				return false, log, nil
			}
			size, err := strconv.Atoi(match[1])
			if err != nil || size <= 16<<20 {
				return false, log, fmt.Errorf("the segment POST was %s bytes, not over 16 MiB", match[1])
			}
			return true, match[0], nil
		})
	waitForLive(t, h, "stream0", "stream1")

	producedKey := `open_origin_segments_produced_total{channel="ladder",track="stream0"}`
	produced, _, _, _ := h.metric(producedKey)
	h.WaitFor(40*time.Second, "the channel to keep packaging the segment POSTs",
		func() (bool, string, error) {
			got, _, _, err := h.metric(producedKey)
			return got > produced, fmt.Sprintf("produced=%.0f->%.0f", produced, got), err
		})
	if refused, _, _, _ := h.metric(refusalKey); refused != 0 {
		t.Errorf("%s = %.0f, want 0: no fragment the poster sent was over the budget", refusalKey, refused)
	}
}

// TestAnInheritedChannelFedAtANon90kVideoTimescaleIsPackaged is dev-551 on a real
// socket: the inherited anchor fed with the fixture's 25 fps video counted at
// mdhd 12800, the timescale ffmpeg's mp4 muxer writes for it. The door's grid
// was computed in that timescale and checked against 90 kHz ticks, so seven of
// every eight on-grid fragments were refused off-grid and the channel never
// had video. Every fragment here is on the grid, so none may be refused.
func TestAnInheritedChannelFedAtANon90kVideoTimescaleIsPackaged(t *testing.T) {
	t.Parallel()
	h := newHarness(t, "cmaf-ingest-anchored")

	const refusalKey = `open_origin_ingest_refusals_total{reason="off-grid",transport="cmaf-ingest"}`
	h.startCMAFIngestFeed("-wallclock", "-video-timescale", "12800")
	h.WaitFor(10*time.Second, "the poster to retime the video track to 12800",
		func() (bool, string, error) {
			log := processText(h.feed)
			return strings.Contains(log, "track stream0 retimed from mdhd timescale 90000 to 12800"), log, nil
		})

	waitForLiveChannel(t, h, identityChannel, identityTracks...)
	assertAnchorIsDeterministic(t, "the", h)

	producedKey := `open_origin_segments_produced_total{channel="ladder",track="stream0"}`
	produced, _, _, _ := h.metric(producedKey)
	h.WaitFor(40*time.Second, "the channel to keep packaging video",
		func() (bool, string, error) {
			got, _, _, err := h.metric(producedKey)
			return got > produced+2, fmt.Sprintf("produced=%.0f->%.0f", produced, got), err
		})
	if refused, _, _, _ := h.metric(refusalKey); refused != 0 {
		t.Errorf("%s = %.0f, want 0: every fragment the poster sent is on the grid", refusalKey, refused)
	}
}
