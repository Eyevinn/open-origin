//go:build live

package live

import (
	"bytes"
	"fmt"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// SRT's two directions, and the one thing SRT changes downstream (ING-4).
//
// The transport itself is the least of what these lanes measure, because the
// transport is structurally the same as UDP: srtReader is a third
// datagramReader behind dev-155's producer seam and the payload reaches the demux
// session UDP already feeds, so "the same bytes arrive" is true by construction
// and the lanes only have to show that bytes arrive at all.
//
// What is genuinely new is the loss signal. lossDetector.observe treats
// SourceLost as authoritative — a closed socket is a fact, not an inference —
// and on UDP that event fires only when the socket itself fails, which is why
// the user guide says it almost never does. A disconnect *is* the loss here, so
// the fill decision is made at the instant the connection dies rather than after
// a starvation timeout, and that difference is the whole of ING-4's operational
// value. TestASRTDisconnectReachesFillerAheadOfTheStarvationPath is what
// measures it, and it records both instants and the margin rather than asserting
// a bound and throwing the numbers away.

// TestASRTListenerModeInputServesAChannelAndADisconnectFillsItAheadOfStarvation
// is the listener direction end to end: ffmpeg dials the node's own SRT door
// with the streamid that routes it, the channel goes LIVE on both declared
// tracks, and a real media position is fetchable.
func TestASRTListenerModeInputServesAChannelAndADisconnectFillsItAheadOfStarvation(t *testing.T) {
	t.Parallel()
	h := newHarness(t, "srt")
	h.expectsFillerReturnDiscards(anyAmount, "the feed reconnects after the disconnect into positions the fill wrote: 86 to 125 units "+
		"in the run that first counted it")
	h.expectsTruncationDiscards(anyAmount, "the reconnected feed's IDR can land inside the position the old session left open: 50 "+
		"units in the run that first counted it")
	h.expectsReanchors("ladder", 1, "reconnect after the disconnect", boundedByEvents, "the reconnected feed begins a "+
		"timeline of its own: one re-anchor in the one archived run, the survey of dev-1674")
	h.expectsReanchorDiscards(anyAmount, "the feed that reconnects after the disconnect is re-anchored, and the units of the new "+
		"session that no Interval can place, ahead of its first IDR or below its boundary, are "+
		"discarded: 1 unit in the run that first counted it (dev-645)")

	// The node is the side that binds, so the harness started it with no feed
	// at all and this is where the feeder joins. startSRTFeed waits for the
	// node's own log line naming the address its door took, which is proof the
	// socket exists rather than the two seconds a person would allow.
	h.startSRTFeed()
	waitForLive(t, h, "v1080", "a-main")

	restartKey := `open_origin_channel_restarts_total{channel="ladder"}`
	producedKey := `open_origin_segments_produced_total{channel="ladder",track="v1080"}`
	refusalPrefix := "open_origin_ingest_refusals_total"
	restartsBefore, _, _, _ := h.metric(restartKey)
	producedBefore, _, _, _ := h.metric(producedKey)

	h.WaitFor(20*time.Second, "continued production over SRT with no refusal and no restart",
		func() (bool, string, error) {
			body, err := h.metrics()
			values := ParseMetrics(body)
			// A refused connection on this door would mean the streamid did not
			// route, which is a different lane's failure arriving here as a
			// silence: the channel would simply never go live.
			if strings.Contains(string(body), refusalPrefix) {
				return false, "the door refused something:\n" + string(body), nil
			}
			ready := values[producedKey] > producedBefore && values[restartKey] == restartsBefore
			return ready, fmt.Sprintf("produced=%.0f->%.0f restarts=%.0f->%.0f",
				producedBefore, values[producedKey], restartsBefore, values[restartKey]), err
		})

	var positions []Position
	h.WaitFor(15*time.Second, "an SRT-backed video position", func() (bool, string, error) {
		var body string
		var err error
		positions, body, err = mediaPositions(h, "v1080")
		return err == nil && len(positions) > 0, body, err
	})
	position := positions[len(positions)-1]
	report, err := ProbeAvailability(t.Context(), h.public, []Position{position})
	requireCompleteAvailability(t, "SRT v1080", []Position{position}, report, err)
	if report.Positions[0].Status != 200 {
		t.Fatalf("SRT-backed position %d returned HTTP %d, want 200: %#v",
			position.Number, report.Positions[0].Status, report)
	}

	// **OPS-5, and it is measured against the value the door was configured
	// with.** The harness wrote a pre-shared key into the file the rendered
	// document points at and the feeder presented the same one, so a
	// successfully live channel means the encrypted handshake happened — and
	// the key must appear in no line of the node's log.
	if log := processText(h.node); strings.Contains(log, srtLanePassphrase) {
		t.Fatalf("the node's log carries the configured SRT passphrase (OPS-5):\n%s", log)
	}

	// The endpoint rendering, on both surfaces that carry it.
	//
	// Address.String() is what branch's logger is built from, so every node log
	// line about this input carries it — which is the same string
	// api.SourceInfo.Endpoint carries, and the trap dev-155 left behind is that a
	// listener-mode SRT input has no host and no port and a single rendering
	// would have logged "srt://:0" for the life of the channel.
	//
	// It used to be read off the log **only**, because nothing in non-test code
	// called api.IngestSource.Describe() and no SourceInfo reached
	// internal/monitor at all. dev-166 plumbed it, and the /api/streams half below is
	// the assertion that reaches the composition root: it is the one place in the
	// tree where the node's own describer wiring (cmd/open-origin) is exercised
	// end to end.
	log := processText(h.node)
	if !strings.Contains(log, "address=srt://"+srtLaneStreamID) {
		t.Fatalf("no node log line renders this input by its routing key %q:\n%s", srtLaneStreamID, log)
	}
	if strings.Contains(log, "srt://:0") {
		t.Fatalf("the node renders a listener-mode SRT input as srt://:0:\n%s", log)
	}

	readout, body, err := streamsChannel(h, "ladder")
	if err != nil {
		t.Fatalf("reading /api/streams: %v\n%s", err, body)
	}
	if len(readout.Inputs) != 1 {
		t.Fatalf("/api/streams renders %d inputs for the ladder channel, want the one it declares:\n%s",
			len(readout.Inputs), body)
	}
	input := readout.Inputs[0]
	if input.Transport != "srt" || input.Endpoint != "srt://"+srtLaneStreamID {
		t.Errorf("/api/streams renders the input as %s on %q, want srt on %q",
			input.Transport, input.Endpoint, "srt://"+srtLaneStreamID)
	}
	if input.TimelineInherited {
		t.Error("/api/streams says this channel reads its grid rather than estimating it, and " +
			"the scenario declares no anchorSource, so it is on the arrival-time anchor (dev-248)")
	}
	// A datagram transport meters arrival, so this one has a rate beside its
	// description — the pairing the block exists to show.
	if input.BitsPerSecond == nil || *input.BitsPerSecond <= 0 {
		t.Errorf("/api/streams renders no arrival rate for a live SRT input:\n%s", body)
	}
	// And OPS-5 on the control body, not only on the log: the door was
	// configured with a pre-shared key and the feeder presented it.
	if strings.Contains(body, srtLanePassphrase) {
		t.Fatalf("/api/streams carries the configured SRT passphrase (OPS-5):\n%s", body)
	}

	// The measurement. The margin is between two paths to the same state:
	//
	//   - the SourceLost path, which is this transport's own: the connection
	//     dies, the read fails, the branch emits SourceLost, and the detector
	//     treats it as satisfying the loss timeout outright;
	//   - the starvation path, which is a connectionless transport's: nothing
	//     arrives, and the gap reaches lossTimeout.
	//
	// The template's lossTimeout is five segments precisely so the two are
	// distinguishable at all, and the claim is that the first beats the second
	// by at least one segment duration.
	const (
		lossTimeout     = 10 * time.Second
		segmentDuration = 2 * time.Second
	)
	disconnect := h.cutSRTFeed()

	h.WaitFor(lossTimeout, "channel_state FILLER after the SRT disconnect", func() (bool, string, error) {
		body, err := h.metrics()
		if err != nil {
			return false, string(body), err
		}
		return strings.Contains(string(body),
			`open_origin_channel_state{channel="ladder",state="FILLER"} 1`), string(body), nil
	})
	filled := time.Since(disconnect)
	margin := lossTimeout - filled

	// The loss the fill was decided on, as the node reported it: the peer it
	// was with, the reason the read failed, and no credential. On UDP there is
	// no such line at all — the socket stays bound and silent — which is why
	// this is the one assertion in this lane that could not be made about a
	// connectionless transport.
	lost := processText(h.node)
	if !strings.Contains(lost, "the input went away; rebinding") {
		t.Fatalf("the node reported no loss after the SRT peer was killed:\n%s", lost)
	}
	if !strings.Contains(lost, "127.0.0.1:") || !strings.Contains(lost, "error=") {
		t.Fatalf("the loss line carries neither the peer nor a reason:\n%s", lost)
	}
	if strings.Contains(lost, srtLanePassphrase) {
		t.Fatalf("the loss line carries the configured passphrase (OPS-5):\n%s", lost)
	}

	// Recorded rather than only asserted: the verification record carries both
	// instants and the margin, the way the restart lanes carry theirs.
	t.Logf("SRT disconnect measurement: disconnect at %s, FILLER %s later; "+
		"the starvation path would have reached it at lossTimeout = %s, so the margin is %s (one segment is %s)",
		disconnect.Format(time.RFC3339Nano), filled, lossTimeout, margin, segmentDuration)

	if margin < segmentDuration {
		t.Fatalf("FILLER %s after the disconnect against a %s loss timeout leaves a margin of %s, "+
			"which is less than the %s segment duration: the SourceLost path is not measurably ahead "+
			"of the starvation path", filled, lossTimeout, margin, segmentDuration)
	}

	// And it comes back. The restore is the other half of the connection-
	// oriented cut, and what it shows is that the door's lifetime is right: the
	// listener never stopped listening, and the branch's route stayed
	// registered across the disconnect — so a new peer presenting the same
	// streamid is re-accepted rather than refused as a stopped channel.
	//
	// **The assertion is the re-accept and resumed production, and deliberately
	// not a return to LIVE.** A killed feeder is replaced by a new ffmpeg, and
	// a new ffmpeg is a new *timeline*: its timestamps restart, so the node
	// closes the interval with `reason: "anchor-broken"` and opens another on a
	// new anchor (TIME-8). How quickly a re-anchored channel re-reaches LIVE is
	// the anchoring stage's business and dev-160's and dev-161's subject; it is not
	// this door's, and asserting it here would make an SRT lane fail for a
	// reason that has nothing to do with SRT. Measured on the first run of this
	// lane: the channel re-anchored 14 ms after the re-accept and read DEGRADED
	// five seconds later, producing on some positions and padding others.
	//
	// That a reconnecting encoder which restarts its timestamps costs exactly
	// one Interval is itself worth knowing on a connection-oriented transport,
	// and it is recorded in the verification record rather than asserted here.
	producedBefore, _, _, _ = h.metric(producedKey)
	restored := h.restoreSRTFeed()

	h.WaitFor(30*time.Second, "a second bind of this input and production resuming after it",
		func() (bool, string, error) {
			body, err := h.metrics()
			if err != nil {
				return false, string(body), err
			}
			log := processText(h.node)
			binds := strings.Count(log, "bound the input")
			produced := ParseMetrics(body)[producedKey]
			// Two binds and not one: the branch opened a second session on the
			// same route, which is the re-accept. A single bind would mean the
			// route had gone away with the first connection, which is the bug
			// the registration's own lifetime exists to prevent — and which a
			// unit test found this way before this lane existed.
			return binds >= 2 && produced > producedBefore,
				fmt.Sprintf("binds=%d produced=%.0f->%.0f", binds, producedBefore, produced), nil
		})
	t.Logf("SRT reconnect: the feeder returned at %s and the input was re-accepted with production "+
		"resuming %s later", restored.Format(time.RFC3339Nano), time.Since(restored))

	// The re-accept is a *re*connection and not a first connection, which is
	// what keeps the recovery edge the one every other transport reports.
	if log := processText(h.node); !strings.Contains(log, "kind=source detail=reconnected") {
		t.Fatalf("the node never traced a source reconnection after the peer came back:\n%s", log)
	}
	h.Close()
}

// TestASRTCallerModeInputDialsItsPeerAndServesAChannel is the other direction,
// and it is deliberately narrow: what is new is which end connects, and
// everything downstream of the first payload byte is the listener lane's and the
// UDP lanes' already.
//
// ffmpeg is the listener here and the node dials it, so the harness's ordinary
// feed-first order is the right one — and the two smoke-test gotchas are the
// feeder's: the listening side starts first, and it carries `-f mpegts`
// explicitly because ffmpeg cannot infer a container for an srt:// output it has
// not connected yet.
func TestASRTCallerModeInputDialsItsPeerAndServesAChannel(t *testing.T) {
	t.Parallel()
	h := newHarness(t, "srt-caller")

	// A caller dials out, so a caller whose peer is gone reports the loss — and
	// at teardown the peer *is* gone: Close stops the feeder before it stops the
	// node, so whether the branch gets one redial in before the node shuts down
	// is a race with the process teardown.
	//
	// It is declared rather than avoided, and re-running this lane is how it was
	// found: the first run of it passed, because that redial lost the race. A
	// declaration that only holds when a race goes one way is a lane that fails
	// one run in some number, which is worse than a lane that says what its own
	// teardown does.
	h.expectsWarning("ingest: dialling srt://",
		"a caller-mode input dials out, and Close stops the feeder before the node: "+
			"a redial that lands in that window finds no peer and reports the loss")

	waitForLive(t, h, "v1080", "a-main")

	// The negotiated latency, read off the node rather than off the peer
	// (dev-272): the caller's 300ms beats the feeder's 120ms, so 0.3 says the
	// input's latency was applied and the handshake's result was reported.
	latencyKey := `open_origin_ingest_srt_latency_seconds{channel="ladder",input="hi"}`
	if latency, present, body, err := h.metric(latencyKey); err != nil || !present || latency != 0.3 {
		t.Fatalf("%s = %v (present %v, %v), want 0.3:\n%s", latencyKey, latency, present, err, body)
	}
	// The same number on /api/streams, where the input's other facts are.
	readout, streams, err := streamsChannel(h, "ladder")
	if err != nil || len(readout.Inputs) != 1 || readout.Inputs[0].SRTLatencyMS == nil ||
		*readout.Inputs[0].SRTLatencyMS != 300 {
		t.Fatalf("/api/streams does not render the caller's srt_latency_ms as 300 (%v):\n%s", err, streams)
	}

	producedKey := `open_origin_segments_produced_total{channel="ladder",track="v1080"}`
	restartKey := `open_origin_channel_restarts_total{channel="ladder"}`
	producedBefore, _, _, _ := h.metric(producedKey)
	restartsBefore, _, _, _ := h.metric(restartKey)

	h.WaitFor(20*time.Second, "continued production over a dialled SRT connection",
		func() (bool, string, error) {
			body, err := h.metrics()
			values := ParseMetrics(body)
			ready := values[producedKey] > producedBefore && values[restartKey] == restartsBefore
			return ready, fmt.Sprintf("produced=%.0f->%.0f restarts=%.0f->%.0f",
				producedBefore, values[producedKey], restartsBefore, values[restartKey]), err
		})

	var positions []Position
	h.WaitFor(15*time.Second, "a position served from a dialled SRT connection", func() (bool, string, error) {
		var body string
		var err error
		positions, body, err = mediaPositions(h, "v1080")
		return err == nil && len(positions) > 0, body, err
	})
	position := positions[len(positions)-1]
	report, err := ProbeAvailability(t.Context(), h.public, []Position{position})
	requireCompleteAvailability(t, "SRT caller v1080", []Position{position}, report, err)

	// A caller's endpoint *is* a host and a port, unlike a listener's, so the
	// same rendering that must not say "srt://:0" for one must say exactly this
	// for the other. Read off the node's log rather than off /api/streams
	// because the log line is written at bind and this lane's channel may still
	// be coming up; the listener lane above asserts the same rendering on the
	// control body, which is where dev-166 put it.
	want := fmt.Sprintf("address=srt://127.0.0.1:%d", h.ports.SRT)
	if log := processText(h.node); !strings.Contains(log, want) {
		t.Fatalf("no node log line renders the caller's peer as %q:\n%s", want, log)
	}
	h.Close()
}

// TestTheSameCaptureOverSRTAndOverUDPProducesTheSameSegmentBytes holds that the
// transport changes nothing in what the node serves.
//
// The claim is structural before it is measured: srtReader is a third
// datagramReader behind dev-155's producer seam, b.tsSession wraps it in the demux
// session UDP already feeds, and there is one demuxer, one grid and one set of
// parsers. So the only thing that can differ between two datagram transports is
// which bytes arrive — and on the same capture, the same bytes do. This lane is
// the confirmation, not the argument.
//
// It is one node with two channels and **one feeder**, because the one thing
// that is not deterministic across two runs is the anchor: every source in this
// build anchors from the wall-clock arrival of an IDR (ADR-0002). One ffmpeg
// replaying the capture with `-c copy` to two outputs gives both channels the
// same bytes at the same instant, so both anchor from the same IDR and the
// segments are comparable at the same {track, number} — which is what
// "compared as bytes over the same positions, not as a manifest diff" asks for.
//
// "The same IDR" is not quite "the same instant", and that is the one way this
// lane can compare the wrong bytes. The SRT leg carries a 120 ms latency buffer
// the UDP leg does not, so the shared IDR reaches the SRT channel about that
// much later — and when the UDP arrival falls inside that skew before a grid
// boundary, the two channels snap their anchors to adjacent cells (ADR-0002,
// timing.SnapToGrid). Both then number their positions off the same wall
// clock, so they list the same numbers and the intersection is full; what
// differs is the media under each number, by exactly one segment, for the life
// of the anchor. Measured (dev-219): 1 run in 24 under contention anchored
// `srt at :50Z, udp at :48Z`, and its oldest shared position held 302072 bytes
// over SRT against 272983 over UDP — the sizes a straight run prints for two
// *adjacent* positions. So the alignment is read off the producer's own record,
// the two interval.opened rows, before a byte is fetched, and a run whose
// channels anchored apart is started over rather than compared or skipped:
// anchoredTogether says how many times it had to.
func TestTheSameCaptureOverSRTAndOverUDPProducesTheSameSegmentBytes(t *testing.T) {
	t.Parallel()

	const (
		overSRT = "srt"
		overUDP = "udp"
	)
	channels := []string{overSRT, overUDP}
	tracks := []string{"v1080", "a-main"}
	h := anchoredTogether(t, channels, tracks)

	// Enough closed positions on both channels that the comparison is over a
	// run of segments and not over one that happened to line up. Closed, not
	// listed: see sharedPositions for the entry each side is not trusted on.
	const want = 3
	positions := map[string]map[string][]Position{}
	h.WaitFor(40*time.Second, fmt.Sprintf("%d shared closed positions on both channels", want),
		func() (bool, string, error) {
			positions = map[string]map[string][]Position{}
			var observed []string
			for _, channel := range channels {
				positions[channel] = map[string][]Position{}
				for _, track := range tracks {
					found, body, err := channelPositions(h, channel, track)
					if err != nil {
						return false, body, err
					}
					positions[channel][track] = found
					observed = append(observed, fmt.Sprintf("%s/%s=%d", channel, track, len(found)))
				}
			}
			for _, track := range tracks {
				if len(sharedPositions(positions[overSRT][track], positions[overUDP][track])) < want {
					return false, strings.Join(observed, " "), nil
				}
			}
			return true, strings.Join(observed, " "), nil
		})

	compared, initsCompared := 0, 0
	for _, track := range tracks {
		srtSide, udpSide := positions[overSRT][track], positions[overUDP][track]
		shared := sharedPositions(srtSide, udpSide)

		// What the exclusion in sharedPositions did, on the record: each side's
		// newest listed entry against the number of positions its packager has
		// completed. Fewer completions than listed entries is a newest entry
		// that was still being written when this comparison ran. (The channel
		// is younger than its window here, so the listed run starts at the
		// anchor and nothing has rolled out — the counter and the list count
		// the same positions.)
		for _, channel := range channels {
			side := positions[channel][track]
			newest := side[len(side)-1].Number
			completed, _, _, err := h.metric(fmt.Sprintf(
				`open_origin_segments_produced_total{channel=%q,track=%q}`, channel, track))
			if err != nil {
				t.Fatalf("%s/%s: reading the completion counter: %v", channel, track, err)
			}
			state := "closed"
			if int(completed) < len(side) {
				state = "still open"
			}
			t.Logf("%s/%s: newest listed %d is %s (%d listed from %d, %v completed); excluded",
				channel, track, newest, state, len(side), side[0].Number, completed)
		}
		t.Logf("%s: comparing %d shared closed position(s) %d..%d",
			track, len(shared), shared[0], shared[len(shared)-1])

		bySRT, byUDP := byNumber(srtSide), byNumber(udpSide)
		for _, number := range shared {
			srtPosition, udpPosition := bySRT[number], byUDP[number]

			// The init segment first: the EXT-X-MAP each side is under carries
			// the parameter sets and the timescale, so two channels whose
			// inits differed would be two channels whose segments could not be
			// compared at all.
			if srtPosition.Init != "" && udpPosition.Init != "" {
				srtInit, udpInit := fetchBytes(t, h, srtPosition.Init), fetchBytes(t, h, udpPosition.Init)
				if !bytes.Equal(srtInit, udpInit) {
					t.Fatalf("%s position %d: the init segments differ (%d vs %d bytes, first difference at %d)",
						track, number, len(srtInit), len(udpInit), firstDifference(srtInit, udpInit))
				}
				initsCompared++
			}

			srtBytes, udpBytes := fetchBytes(t, h, srtPosition.URI), fetchBytes(t, h, udpPosition.URI)
			if len(srtBytes) == 0 {
				t.Fatalf("%s position %d over SRT is empty", track, number)
			}
			if !bytes.Equal(srtBytes, udpBytes) {
				t.Fatalf("%s position %d is NOT byte-identical: %d bytes over SRT against %d over UDP, "+
					"first difference at byte %d. One demuxer feeds both transports, so a difference here "+
					"is a difference in what arrived",
					track, number, len(srtBytes), len(udpBytes), firstDifference(srtBytes, udpBytes))
			}
			compared++
			t.Logf("%s position %d: %d bytes, byte-identical over SRT and UDP", track, number, len(srtBytes))
		}
	}
	if compared < want {
		t.Fatalf("only %d segment(s) were compared, want at least %d", compared, want)
	}
	t.Logf("byte-identity: %d segments and %d init segments compared across %v, all byte-identical",
		compared, initsCompared, tracks)
	h.Close()
}

// waitForLiveChannel is waitForLive for a node running more than one channel.
// The existing helper names "ladder" throughout, and this scenario's channels
// are named after their transports on purpose.
func waitForLiveChannel(t *testing.T, h *Harness, channel string, tracks ...string) {
	t.Helper()
	h.WaitFor(40*time.Second, "LIVE channel "+channel, func() (bool, string, error) {
		body, err := h.metrics()
		text := string(body)
		if err != nil {
			return false, text, err
		}
		if !strings.Contains(text, fmt.Sprintf(`open_origin_channel_state{channel=%q,state="LIVE"} 1`, channel)) {
			return false, text, nil
		}
		for _, track := range tracks {
			if !strings.Contains(text,
				fmt.Sprintf(`open_origin_track_missing{channel=%q,track=%q} 0`, channel, track)) {
				return false, text, nil
			}
		}
		return true, text, nil
	})
}

// anchoredTogether starts the identity node and its one feeder until every
// channel has gone LIVE on every track *and* they all anchored on the same grid
// cell — and it says, on the record, how many starts that took.
//
// The precondition is read off the producer, not inferred from the playlists:
// the interval.opened row each channel logs carries the anchor ADR-0002 snapped
// for it, and two channels whose rows disagree hold different media under the
// same numbers for as long as those anchors live. Nothing this lane could fetch
// would make them comparable, because the packager derives each segment's tfdt
// from its number (TIME-3), so even the "same" media a cell apart differs in its
// moof. The only honest ways out are to say so or to anchor again. Starting the
// node over does the second cleanly — a fresh node has no anchor, no filler span
// and nothing for the teardown sweep to declare — and the cost is the ~8 s a
// start takes, paid with the probability of the straddle itself: about the SRT
// leg's latency over the segment duration, 120 ms in 2 s, and somewhat more
// under load. Three straddles in a row is a few tenths of a percent at worst,
// and past that the run fails with the two anchors in the message rather than
// trying again, because a skew that large is a finding and not a phase.
//
// This is a bounded restart of the *setup*, never of the assertion: the bytes
// are compared once, after the precondition is on the record.
func anchoredTogether(t *testing.T, channels, tracks []string) *Harness {
	t.Helper()

	const attempts = 3
	for attempt := 1; ; attempt++ {
		h := newHarness(t, "srt-identity")
		h.startSRTIdentityFeed()

		var described []string
		agreed := true
		var first api.TimingAnchor
		for i, channel := range channels {
			waitForLiveChannel(t, h, channel, tracks...)
			anchor := anchorOf(t, h, channel)
			described = append(described, fmt.Sprintf("%s pts %d at %s (position %d)",
				channel, anchor.PTS, anchor.At.UTC().Format(time.RFC3339),
				gridPositionAt(anchor.At, 2*time.Second)))
			if i == 0 {
				first = anchor
			} else if anchor.PTS != first.PTS || !anchor.At.Equal(first.At) {
				agreed = false
			}
		}
		if agreed {
			t.Logf("start %d: the channels anchored together: %s", attempt, strings.Join(described, "; "))
			return h
		}
		if attempt == attempts {
			t.Fatalf("the channels anchored apart on %d consecutive starts, the last as %s. "+
				"One skew of a segment's width is ADR-0002's straddle; three in a row is not a "+
				"phase and wants looking at", attempts, strings.Join(described, "; "))
		}
		t.Logf("start %d: the shared IDR's arrival straddled a grid boundary (%s), which ADR-0002 "+
			"makes possible and which puts different media under the same numbers; starting the "+
			"node over rather than comparing them", attempt, strings.Join(described, "; "))
		h.Close()
	}
}

// anchorOf is one channel's Interval anchor, read off the node's own timeline
// record (the interval.opened row) rather than inferred from what it publishes.
func anchorOf(t *testing.T, h *Harness, channel string) api.TimingAnchor {
	t.Helper()
	opened := openedIntervals(t, h, channel)
	if len(opened) == 0 {
		t.Fatalf("%s: no interval.opened row on the timeline", channel)
	}
	return opened[len(opened)-1].Anchor
}

// openedInterval is one interval.opened row: when the node logged it, the
// anchor it opened on, and that anchor's timescale — the Configuration's, which
// is what api.TimingAnchor states its PTS in.
type openedInterval struct {
	Logged    time.Time
	Anchor    api.TimingAnchor
	Timescale int64
}

// openedIntervals is every Interval one channel opened, in log order.
func openedIntervals(t *testing.T, h *Harness, channel string) []openedInterval {
	t.Helper()
	records := timelineRecords(t, h)
	timescales := map[float64]int64{}
	for _, record := range recordsOfType(records, "configuration.opened") {
		if record.Channel != channel {
			continue
		}
		grid, _ := record.Payload["grid"].(map[string]any)
		timescale, _ := grid["timescale"].(float64)
		id, _ := record.Payload["configID"].(float64)
		timescales[id] = int64(timescale)
	}
	var opened []openedInterval
	for _, record := range recordsOfType(records, "interval.opened") {
		if record.Channel != channel {
			continue
		}
		anchor, ok := record.Payload["anchor"].(map[string]any)
		if !ok {
			t.Fatalf("%s: interval.opened carries no anchor: %v", channel, record.Payload)
		}
		pts, _ := anchor["pts"].(float64)
		rawAt, _ := anchor["at"].(string)
		at, err := time.Parse(time.RFC3339, rawAt)
		if err != nil {
			t.Fatalf("%s: anchor at %q: %v", channel, rawAt, err)
		}
		id, _ := record.Payload["configID"].(float64)
		opened = append(opened, openedInterval{Logged: record.Logged,
			Anchor: api.TimingAnchor{PTS: int64(pts), At: at}, Timescale: timescales[id]})
	}
	return opened
}

// channelPositions is mediaPositions for a named channel.
func channelPositions(h *Harness, channel, track string) ([]Position, string, error) {
	target := h.publicBase + "/channels/" + channel + "/hls/" + track + ".m3u8"
	body, status, err := h.get(h.public, target)
	if err != nil {
		return nil, "", err
	}
	if status != 200 {
		return nil, string(body), fmt.Errorf("playlist status %d", status)
	}
	base, _ := url.Parse(target)
	positions, err := ParseMediaPlaylist(base, body)
	return positions, string(body), err
}

// sharedPositions is the position numbers both sides list as closed, in order.
//
// Neither side's window is the other's — one channel may have rolled a position
// off while the other has not — so the comparison is over the intersection.
//
// Each side's newest entry is left out, because an LL-HLS playlist lists the
// position that is still being written. The document's upper bound is the wall
// clock's — internal/hls's mediaRuns lists N once the clock passes d·(N+1) —
// and the packager completes N some hundreds of milliseconds after that (dev-183),
// so for that long the newest entry names an open segment. The origin streams
// an open position to completion (OUT-3) rather than tearing it, which is why
// reading one never *compared* torn bytes — measured on the SRT/UDP lane, a
// fetch of the newest entry blocked 429–845 ms against 1–3 ms for the ones
// below it (dev-219) — but it makes the comparison wait on the producer against
// the harness's two-second client, and the rule is to land off the producer,
// never off a playlist (docs/developer-guide.md section 6). Every entry below
// the newest is closed as long as the packager keeps pace with the grid, which
// LIVE on every track already says it does; a two-node round that skips its
// newest entry compares it on the next round.
func sharedPositions(left, right []Position) []int64 {
	present := map[int64]bool{}
	for _, position := range closed(right) {
		present[position.Number] = true
	}
	var shared []int64
	for _, position := range closed(left) {
		if present[position.Number] {
			shared = append(shared, position.Number)
		}
	}
	return shared
}

// closed is a playlist without its newest entry, the one that may still be open.
func closed(positions []Position) []Position {
	if len(positions) == 0 {
		return nil
	}
	return positions[:len(positions)-1]
}

func byNumber(positions []Position) map[int64]Position {
	out := make(map[int64]Position, len(positions))
	for _, position := range positions {
		out[position.Number] = position
	}
	return out
}

// fetchBytes reads one media or init segment off the delivery origin.
func fetchBytes(t *testing.T, h *Harness, target string) []byte {
	t.Helper()
	body, status, err := h.get(h.public, target)
	if err != nil || status != 200 {
		t.Fatalf("GET %s = %d: %v", target, status, err)
	}
	return body
}

// firstDifference is where two byte slices part, for a failure message that
// says where rather than only that.
func firstDifference(left, right []byte) int {
	for i := range min(len(left), len(right)) {
		if left[i] != right[i] {
			return i
		}
	}
	return min(len(left), len(right))
}
