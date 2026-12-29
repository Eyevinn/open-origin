//go:build live

package live

import (
	"fmt"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/datarhei/gosrt"
)

// dev-502: the live lane for dev-476, a source that returns late on its own
// continuing timeline after its session was lost.
//
// No other lane reaches that path. The SRT flap's relay drops what it reads
// while it is cut, so its return has stepped by the outage and arrives on
// time; the relay's own first dial is offset ten seconds (srtFlapper), so it
// re-anchors on the step; a restarted encoder brings a new timeline; and the
// wedged lane's frozen sender never comes back on a new session. This lane's
// relay holds what it reads while it is cut and sends it on after the return,
// paced as it was read, so the node sees the timeline carry on from the last
// timestamp it placed, seconds late on the wall clock.
//
// SRT only. A UDP or RTP source that goes silent keeps its socket and its
// session, so it is never stamped as a resumption and cannot reach dev-476's path
// (developer-guide §8.14, runbook A7).

// lateReturnOutage is how long the relay is cut, and so how late its return
// is: past the packager backstop's 2·d on this grid, which is what made a late
// return cost positions before dev-476 (dev-471).
const lateReturnOutage = 3 * matrixSegment

// TestASourceThatReturnsLateOnItsOwnTimelineReanchors is dev-476's claim, live.
//
// **The claim:** an SRT source whose connection fails and which returns on a
// new connection more than 2·d late, with its timeline continuing where it
// stopped, re-anchors. The channel opens a new Interval at the return, the
// archive refuses nothing (runbook A7), no unit of the video is left
// unanchorable (A26), and the viewer's playlist carries on past the return
// with every position it lists fetchable.
//
// Before dev-476 the return was placed on the anchor it left, its whole length
// behind its arrival; the packager's backstop had already completed those
// positions short, and the archive refused each tail (dev-469, dev-471).
func TestASourceThatReturnsLateOnItsOwnTimelineReanchors(t *testing.T) {
	t.Parallel()
	r := startMatrix(t, scenarioSpec{Transport: "srt", LossTimeout: "10s"}, "ffmpeg")
	// Bounded here, and required after the return where the fill wrote a
	// position the return owns (dev-913, dev-2744), as on the matrix lanes. Where
	// the predicate reads false, the audio ahead of the return's first IDR can
	// still map into the fill's last position and drop (dev-933): a-main 32, v720
	// 0, in a head gate of dev-2744.
	returnsReason := "the source is away long enough to fill, and its late return lands in filled positions: " +
		"32 to 176 units in the runs that first counted it"
	r.expectsFillerReturnDiscards(boundedByEvents, returnsReason)
	r.expectsTruncationDiscards(boundedByEvents, "the late return's IDR can land inside the position the old session left open: 34 units in "+
		"the run that first counted it")
	r.expectsReanchors("ladder", 1, "late return", requiredAtEvents, "the lane's subject, a rebind: one re-anchor in "+
		"each of the four archived runs (dev-1674)")
	r.expectsReanchorDiscards(boundedByEvents, "the late return is re-anchored, which is the lane's subject, and the units no Interval "+
		"can place, below the new boundary or the closed Interval's tail, are discarded: 9 units "+
		"in the run that first counted it (dev-645)")
	r.expectsDiscards("ingest-demux",
		"the cut lands wherever the stream is, and the new session's demuxer starts inside a "+
			"PES packet the old one had begun")
	r.expectsWarning("a transport packet on this input could not be demuxed",
		"the same half a PES packet, announced once per branch")
	r.expectsWarning("the input went away; rebinding",
		"the cut is a closed connection the branch reports, and the rebind after it is what "+
			"stamps the return as a resumption (dev-471)")

	relay := newLateSRTRelay(t, r.Harness)
	relay.connect(t)
	waitForLive(t, r.Harness, r.tracks()...)
	waitForPublishedHLSPlaylists(t, r.Harness)
	// Past the hysteresis window the cold start's adoption opened, so the cut
	// lands on a channel producing the relay's media.
	time.Sleep(flapWindow)

	before := ParseMetrics(mustScrape(t, r.Harness))
	priorIntervals := len(openedIntervals(t, r.Harness, "ladder"))
	beforeCut, _, err := mediaPositions(r.Harness, r.video)
	if err != nil || len(beforeCut) == 0 {
		t.Fatalf("reading the video playlist before the cut: %d positions, %v", len(beforeCut), err)
	}
	lastBeforeCut := beforeCut[len(beforeCut)-1].Number

	cut := relay.cut()
	r.WaitFor(10*time.Second, "the node to report the relay's connection gone",
		func() (bool, string, error) {
			_, gone := firstNodeLineAfter(t, r.Harness, "the input went away; rebinding", cut)
			return gone, "", nil
		})
	time.Sleep(lateReturnOutage - time.Since(cut))
	returned := relay.resume(t)
	r.WaitFor(10*time.Second, "the node to bind the relay's return", func() (bool, string, error) {
		_, bound := firstNodeLineAfter(t, r.Harness, "bound the input", returned)
		return bound, "", nil
	})

	// The rig's own account first (AGENTS.md rule 14): the return continued
	// the timeline the relay had stopped on, and arrived late by the outage.
	// A lane whose relay restarted its timeline, or caught up, would pass
	// here without asking anything of dev-476.
	seam := relay.seam(t)
	t.Logf("the relay's last video PTS before the cut was %d, its first after the return %d "+
		"(a step of %s on the source clock), sent %s apart on the wall clock and %s late",
		seam.lastPTS, seam.firstPTS, seam.step, seam.gap, seam.delay)
	if seam.step <= 0 || seam.step >= time.Second {
		t.Fatalf("the relay's return stepped %s on its own timeline, want one frame's worth and "+
			"inside the 1 s DriftTolerance: this is not a continuing timeline", seam.step)
	}
	if seam.delay <= 2*matrixSegment {
		t.Fatalf("the relay returned %s late, want more than 2·d (%s): this is not a late return",
			seam.delay, 2*matrixSegment)
	}

	// The re-anchor: an Interval opened after the return, and the channel back
	// on real media. Polled without failing, so that a node that never
	// re-anchors reports every claim below rather than only a timeout.
	var reanchored []openedInterval
	deadline := time.Now().Add(40 * time.Second)
	for time.Now().Before(deadline) {
		reanchored = reanchored[:0]
		for _, opened := range openedIntervals(t, r.Harness, "ladder")[priorIntervals:] {
			if !opened.Logged.Before(returned) {
				reanchored = append(reanchored, opened)
			}
		}
		if len(reanchored) > 0 && waitForLiveNonFatal(r.Harness, time.Second, r.tracks()...) == nil {
			break
		}
		time.Sleep(500 * time.Millisecond)
	}
	// Settled, so that a counter the seam moves a little later is this lane's.
	time.Sleep(4 * matrixSegment)
	after := ParseMetrics(mustScrape(t, r.Harness))
	if returnLandedInFill(t, r.Harness, priorIntervals) {
		r.expectsFillerReturnDiscards(requiredAtEvents, returnsReason)
	} else {
		t.Logf("the late return re-anchored on the boundary after the fill's last position, so the fill wrote " +
			"no position it owns and sink is bounded but not required to move")
	}

	if len(reanchored) == 0 {
		t.Errorf("no Interval opened after the late return: the node placed it on the anchor it "+
			"left, %s behind its arrival (dev-471)", seam.delay)
	}
	for track, refused := range seamLoss(after, before, "open_origin_segments_refused_total", r.tracks()) {
		if refused != 0 {
			t.Errorf("the archive refused %.0f segments of %s across the late return (runbook A7), "+
				"want none", refused, track)
		}
	}
	if lost := seamLoss(after, before, "open_origin_units_unanchorable_total",
		[]string{r.video})[r.video]; lost != 0 {
		t.Errorf("%.0f units of the channel's video were unanchorable across the late return "+
			"(runbook A26), want none: the video re-anchors", lost)
	}
	if realSegments(after, r.video) <= realSegments(before, r.video) {
		t.Errorf("the video produced no real segment after the late return (%.0f before the cut, "+
			"%.0f after)", realSegments(before, r.video), realSegments(after, r.video))
	}

	// The viewer's playlist continued: it lists positions past the ones it
	// listed before the cut, and every one of them is served.
	positions, _, err := mediaPositions(r.Harness, r.video)
	if err != nil || len(positions) == 0 {
		t.Fatalf("reading the video playlist after the return: %d positions, %v", len(positions), err)
	}
	if last := positions[len(positions)-1].Number; last <= lastBeforeCut {
		t.Errorf("the video playlist ends at position %d, and it ended at %d before the cut: it "+
			"has not carried on past the outage", last, lastBeforeCut)
	}
	report, err := ProbeAvailability(t.Context(), r.public, positions)
	requireCompleteAvailability(t, "the video playlist after the late return", positions, report, err)

	dir := r.persistReport("late-return", map[string]any{
		"outage": lateReturnOutage.String(), "delay": seam.delay.String(), "step": seam.step.String(),
		"lastPTS": seam.lastPTS, "firstPTS": seam.firstPTS, "intervalsAfterReturn": len(reanchored),
		"refused":      seamLoss(after, before, "open_origin_segments_refused_total", r.tracks()),
		"unanchorable": seamLoss(after, before, "open_origin_units_unanchorable_total", r.tracks()),
	})
	t.Logf("a return %s late on its own timeline opened %d Interval(s) and refused nothing; "+
		"evidence in %s", seam.delay, len(reanchored), dir)
	// Before Harness.Close, which checks that the relay let its port go.
	relay.close()
	r.Close()
}

// lateSRTRelay is this lane's feed path: one long-lived ffmpeg paces a
// committed capture at a UDP socket this process owns, and this relays each
// datagram onto an SRT connection, as srtFlapper does. What differs is the
// cut: srtFlapper drops what it reads while it is cut, so its return has
// stepped by the outage and arrives on time. This one queues it, and after the
// return sends every datagram as late after it was read as the outage was
// long, so the timeline carries on where it stopped and arrives late — dev-469's
// relay, which dialled with the sender's last timestamps, made on purpose.
//
// No -output_ts_offset (srtRelayTimelineOffset): the replay is the channel's
// only encoder, so there is nothing for it to be mistaken for.
type lateSRTRelay struct {
	h       *Harness
	source  *net.UDPConn
	address string

	closeOnce sync.Once
	done      chan struct{}

	mu    sync.Mutex
	conn  srt.Conn
	queue []relayedDatagram
	// delay is how long after a datagram was read it is sent: zero until the
	// return, the outage after it.
	delay    time.Duration
	returned bool
	writeErr error

	// The video timestamps either side of the seam, read off what was sent.
	lastPTS, firstPTS   uint64
	lastSent, firstSent time.Time
	sawLast, sawFirst   bool
	firstRead           time.Time
}

type relayedDatagram struct {
	payload []byte
	read    time.Time
}

// relaySeam is the relay's own account of the return.
type relaySeam struct {
	lastPTS, firstPTS uint64
	// step is how far the timeline moved across the seam, gap how far apart
	// the two were sent, and delay how late the return is.
	step, gap, delay time.Duration
}

// newLateSRTRelay takes the harness's Hi port, starts the replay into it, and
// starts relaying. The first dial is the lane's (connect).
func newLateSRTRelay(t *testing.T, h *Harness) *lateSRTRelay {
	t.Helper()
	h.WaitFor(15*time.Second, "the node's srt door to name the address it bound",
		func() (bool, string, error) {
			log := processText(h.node)
			return strings.Contains(log, fmt.Sprintf("srt=127.0.0.1:%d", h.ports.SRT)), log, nil
		})
	source := h.reservation.takeUDP(h.ports.Hi)
	if source == nil {
		t.Fatalf("the reservation no longer holds UDP port %d for the relay to read on", h.ports.Hi)
	}
	f := &lateSRTRelay{h: h, source: source, address: fmt.Sprintf("127.0.0.1:%d", h.ports.SRT),
		done: make(chan struct{})}
	t.Cleanup(f.close)

	h.feed = startProcess(t, "ffmpeg udp replay", "ffmpeg",
		"-hide_banner", "-loglevel", "error", "-re", "-stream_loop", "-1",
		"-i", loopableCapture(t, t.TempDir()),
		"-map", "0", "-c", "copy", "-f", "mpegts",
		fmt.Sprintf("udp://127.0.0.1:%d?pkt_size=1316", h.ports.Hi),
		"-progress", "pipe:1", "-nostats")
	h.WaitFor(20*time.Second, "the replay feed's progress", func() (bool, string, error) {
		log := processText(h.feed)
		return strings.Contains(log, "frame="), log, nil
	})
	go f.read()
	go f.send()
	return f
}

// read queues every datagram with the instant it was read.
func (f *lateSRTRelay) read() {
	buffer := make([]byte, 2048)
	for {
		n, err := f.source.Read(buffer)
		if err != nil {
			return
		}
		read := time.Now()
		f.mu.Lock()
		f.queue = append(f.queue, relayedDatagram{payload: append([]byte(nil), buffer[:n]...), read: read})
		f.mu.Unlock()
	}
}

// send writes each queued datagram once it is due, while there is a
// connection. A millisecond's poll is the pacing's resolution, against a feed
// that sends a datagram every few.
func (f *lateSRTRelay) send() {
	for {
		select {
		case <-f.done:
			return
		default:
		}
		f.mu.Lock()
		due := f.conn != nil && len(f.queue) > 0 && !time.Now().Before(f.queue[0].read.Add(f.delay))
		if !due {
			f.mu.Unlock()
			time.Sleep(time.Millisecond)
			continue
		}
		next := f.queue[0]
		f.queue = f.queue[1:]
		if _, err := f.conn.Write(next.payload); err != nil {
			f.writeErr = err
			_ = f.conn.Close()
			f.conn = nil
		} else {
			f.observe(next)
		}
		f.mu.Unlock()
	}
}

// observe records the video timestamps either side of the seam. Called with
// f.mu held.
func (f *lateSRTRelay) observe(sent relayedDatagram) {
	for at := 0; at+188 <= len(sent.payload); at += 188 {
		observation, ok := mediaPESPTS(sent.payload[at : at+188])
		if !ok || observation.Kind != "video" {
			continue
		}
		now := time.Now()
		if !f.returned {
			f.lastPTS, f.lastSent, f.sawLast = observation.PTS90k, now, true
		} else if !f.sawFirst {
			f.firstPTS, f.firstSent, f.sawFirst = observation.PTS90k, now, true
			f.firstRead = sent.read
		}
	}
}

func (f *lateSRTRelay) dial() (srt.Conn, error) {
	config := srt.DefaultConfig()
	config.StreamId = srtLossStreamID
	config.ConnectionTimeout = 3 * time.Second
	return srt.Dial("srt", f.address, config)
}

// connect is the first dial.
func (f *lateSRTRelay) connect(t *testing.T) {
	t.Helper()
	conn, err := f.dial()
	if err != nil {
		t.Fatalf("the door refused the relay's first connect: %v", err)
	}
	f.mu.Lock()
	f.conn = conn
	f.mu.Unlock()
}

// cut closes the connection and returns the instant it did, taken before the
// close. What the replay sends from here is queued.
func (f *lateSRTRelay) cut() time.Time {
	at := time.Now()
	f.mu.Lock()
	conn := f.conn
	f.conn = nil
	f.mu.Unlock()
	if conn != nil {
		_ = conn.Close()
	}
	return at
}

// resume dials again and sends the queue on from where the cut stopped it,
// each datagram as late after it was read as the oldest one queued is now.
func (f *lateSRTRelay) resume(t *testing.T) time.Time {
	t.Helper()
	at := time.Now()
	conn, err := f.dial()
	if err != nil {
		t.Fatalf("the door refused the relay's return: %v", err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.queue) == 0 {
		t.Fatal("the relay queued nothing while it was cut: the replay stopped")
	}
	f.delay = time.Since(f.queue[0].read)
	f.returned = true
	f.conn = conn
	return at
}

// seam is the relay's account of the return, once it has sent a video
// timestamp after it.
func (f *lateSRTRelay) seam(t *testing.T) relaySeam {
	t.Helper()
	f.h.WaitFor(10*time.Second, "the relay to send a video timestamp after the return",
		func() (bool, string, error) {
			f.mu.Lock()
			defer f.mu.Unlock()
			return f.sawFirst, fmt.Sprintf("write error %v", f.writeErr), nil
		})
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.sawLast {
		t.Fatal("the relay sent no video timestamp before the cut")
	}
	ticks := func(pts uint64) time.Duration {
		return time.Duration(pts) * time.Second / 90000
	}
	return relaySeam{
		lastPTS: f.lastPTS, firstPTS: f.firstPTS,
		step:  ticks(f.firstPTS) - ticks(f.lastPTS),
		gap:   f.firstSent.Sub(f.lastSent),
		delay: f.firstSent.Sub(f.firstRead),
	}
}

// close ends the relay and gives the port back; idempotent, for the t.Cleanup
// under a lane that fails before it gets there.
func (f *lateSRTRelay) close() {
	f.closeOnce.Do(func() {
		close(f.done)
		f.cut()
		_ = f.source.Close()
	})
}
