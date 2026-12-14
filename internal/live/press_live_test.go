//go:build live

package live

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// The console's Restart on a real node (MON-3, #2397), pressed through POST
// /api/node/restart, in its three outcomes (#2400): handed over, refused by the
// same-cut gate, and refused by a node that cannot be taken over. They replace
// the lane that held the press to a drain and exit 75 (#2204), which #2397 had
// already rewritten to the takeover. A fourth lane presses a node fed over
// CMAF-Ingest, whose reconnecting encoder the successor joins cold (#2545).

// pullTracks is the stub origin's ladder as pullDocument declares it.
var pullTracks = []string{"v4000", "v2000", "v1000", "a0", "a1"}

// pressLaneD is the largest segment duration on either of the handed-over
// lane's nodes: the ladder's and the rtp channel's 2 s, and the stub origin's
// 2 s segments, which the pulled channels take as theirs (hlspull_live_test.go).
const pressLaneD = matrixSegment

// pressLaneWindow covers the longest the handed-over lane can take from the
// end of the programme it waits for to its read of the successor's list, every
// wait at its bound: that programme (one length), the wait for the origin to
// hold the delivery request under way (20 s, requireTheOriginIsBlocked), the
// press's outcome (pressOutcomeBound), the pressed node's exit (30 s) and the
// read itself (one position). Both the journal's floor and the list's are the
// window behind now, so the programme is still in both; every channel keeps the
// same window, so a channel's window still reaches back past the hand-over when
// its positions are read.
var pressLaneWindow = restartProgrammeLength + 20*time.Second + pressOutcomeBound(pressLaneD) +
	30*time.Second + matrixSegment

// pressOutcomeBound is how long a press on a node whose largest d is d and
// whose drain timeout is the schema's can take to be decided, by the node's own
// bounds (cmd/open-origin/takeover.go): the same-cut gate's five positions of d
// (#2469), the seal at its floor, the drain timeout (sealOpenPacks, #2359), the
// taker's answer, waited for the drain timeout from the seal (#2331), and 10 s
// for the successor to start and reach the hand-off socket.
func pressOutcomeBound(d time.Duration) time.Duration {
	return 5*d + 2*schemaDrainDefault + 10*time.Second
}

// pressPullDocument is the handed-over lane's judged node, over a segdir:
// "pdt" and "arrival", pulling the stub origin at master on each anchor
// (#2402), on a schedule of restartProgrammeLength programmes, so the catch-up
// route counts their concealed positions and the programme journal lists one
// that ended before the press. The schema's drain timeout stands.
func pressPullDocument(t *testing.T, master string) []byte {
	t.Helper()
	schedule := scheduleField(writeShortProgrammes(t, restartProgrammeLength, 0))
	var b strings.Builder
	b.WriteString(pressNodeHead)
	for _, pulled := range []struct{ name, anchor string }{
		{"pdt", "hls-program-date-time"}, {"arrival", "arrival-time"},
	} {
		fmt.Fprintf(&b, `channels: %s: {
	anchorSource: %q
	frameRate:    "25"
	inputs: origin: {
		address: {transport: "hls-pull", url: %q}
		tracks: [
			{name: "v4000", kind: "video", bandwidth: 4000000, resolution: "1280x720", rendition: "video0"},
			{name: "v2000", kind: "video", bandwidth: 2000000, resolution: "1280x720", rendition: "video1"},
			{name: "v1000", kind: "video", bandwidth: 1000000, resolution: "1280x720", rendition: "video2"},
			{name: "a0", kind: "audio", bandwidth: 128000, channels: 2, rendition: "audio0"},
			{name: "a1", kind: "audio", bandwidth: 128000, channels: 2, rendition: "audio1"},
		]
	}
	window:      %q
	startPolicy: "degraded"
	%s
}
`, pulled.name, pulled.anchor, master, pressLaneWindow.String(), schedule)
	}
	return []byte(b.String())
}

// pressNodeHead is both handed-over nodes' listeners, logging and node block:
// a segdir, which holds the hand-off socket, and the schema's drain timeout.
const pressNodeHead = `listeners: {
	control: {host: "127.0.0.1", port: @CONTROL_PORT@}
	public: {host: "127.0.0.1", port: @PUBLIC_PORT@}
}
logging: {handler: "text", level: "info", utc: true}
node: {role: "all-in-one", segdir: @SEGDIR@, segdirQuota: "1GiB"}
node: timingInvariants: true
`

// pressUDPRTPDocument is the handed-over lane's recorded node, over a segdir:
// "ladder", the drain template's three udp inputs fed by the harness, and
// "rtp", one rtp input on the standby port, fed by startPressRTPSender.
func pressUDPRTPDocument() []byte {
	return fmt.Appendf([]byte(pressNodeHead), `channels: ladder: {
	inputs: {
		hi: {address: {transport: "udp", host: "127.0.0.1", port: @INPUT_HI_PORT@}, tracks: [{name: "v1080", kind: "video", bandwidth: 3000000}, {name: "a-main", kind: "audio", bandwidth: 128000}]}
		mid: {address: {transport: "udp", host: "127.0.0.1", port: @INPUT_MID_PORT@}, tracks: [{name: "v720", kind: "video", bandwidth: 1800000}]}
		lo: {address: {transport: "udp", host: "127.0.0.1", port: @INPUT_LO_PORT@}, tracks: [{name: "v540", kind: "video", bandwidth: 900000}]}
	}
	segmentDuration: "2s"
	chunkDuration: "500ms"
	window: %[1]q
	startPolicy: "strict"
}
channels: rtp: {
	inputs: rtp: {
		address: {transport: "rtp", host: "127.0.0.1", port: @INPUT_STANDBY_PORT@}
		tracks: [{name: "v360", kind: "video", bandwidth: 1000000}, {name: "a-rtp", kind: "audio", bandwidth: 128000}]
	}
	segmentDuration: "2s"
	chunkDuration: "500ms"
	window: %[1]q
	startPolicy: "strict"
}
`, pressLaneWindow.String())
}

// startPressRTPSender is the rtp channel's encoder: the harness's lavfi source
// and encoder behind an RTP header, sent straight to the node's standby port.
// Its RTCP goes to the standby relay port, which the reservation holds and
// reads away in a lane with no redundancy pair, so no other harness's socket is
// sent a sender report (portReservation). It is held back, as the harness's own
// feed is, until it has caught up with wall time (waitForFeedCaughtUp).
func (h *Harness) startPressRTPSender() *Process {
	h.t.Helper()
	args := []string{"-hide_banner", "-loglevel", "error", "-re",
		"-f", "lavfi", "-i", "testsrc2=size=640x360:rate=25",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000", "-map", "0:v", "-map", "1:a"}
	args = append(args, h.videoEncoder()...)
	args = append(args, "-c:a", "aac", "-b:a", "96k", "-f", "rtp_mpegts",
		fmt.Sprintf("rtp://127.0.0.1:%d?pkt_size=1328&rtcpport=%d", h.ports.Standby, h.ports.RelayStandby),
		"-progress", "pipe:1", "-nostats")
	sender := startProcess(h.t, "ffmpeg rtp", "ffmpeg", args...)
	h.t.Cleanup(func() { stopProcess(sender) })
	h.WaitFor(feedProgressTimeout, "the rtp sender's progress", func() (bool, string, error) {
		log := processText(sender)
		return strings.Contains(log, "frame="), log, nil
	})
	h.waitForFeedCaughtUp(sender)
	return sender
}

// TestAPressHandsTheNodeOverAndEveryChannelServesOn is the handed-over press
// (#2400; the user, 2026-11-27) on two nodes, pressed at once, each over a
// segdir, so what is judged and what is recorded do not share a same-cut gate:
// the gate covers every track of every channel a node runs (#2482), and a udp
// or rtp track that never cut alike would refuse an hls-pull press with it.
//
// hls-pull (pressHandsTheNodeOverOnHLSPull): the goal for it is identical
// bytes in steady state (the user, 2026-11-27).
//
// udp-rtp (pressHandsTheNodeOverOnUDPAndRTP): recorded until the milestone #7
// close-out, now judged as hls-pull is on gaps and discontinuities, and a
// refused press fails it (the user, 2026-12-14, #2794).
//
// Each logs its gate's time to agreement, or to refusal, against its bound.
func TestAPressHandsTheNodeOverAndEveryChannelServesOn(t *testing.T) {
	t.Parallel()
	t.Run("hls-pull", func(t *testing.T) {
		t.Parallel()
		pressHandsTheNodeOverOnHLSPull(t)
	})
	t.Run("udp-rtp", func(t *testing.T) {
		t.Parallel()
		pressHandsTheNodeOverOnUDPAndRTP(t)
	})
}

// pressHandsTheNodeOverOnHLSPull is the judged node: "pdt" and "arrival", one
// hls-pull channel on each anchor, from a stub origin. POST /api/node/restart
// asked for as a form is refused 415, since a page on another site can send a
// form without a preflight; asked for as JSON it answers 202, and the successor
// it starts takes the node over (pressRestart). The press passes only on the
// same-cut gate's own outcome, every track of both channels compared alike on
// sha256 before the seal (requireGatePassedOnDigests), and then no position is
// a gap, the playlist lists no EXT-X-DISCONTINUITY and the MPD no new Period,
// no segment.concealed row is logged from the press on, and the catch-up
// route's segments_concealed is flat. A delivery request under way when the
// pressed node's delivery drain begins finishes whole, and the drain answers
// nothing pipelined after it (idleConnection, requireTheDrainReachedTheFetch);
// the control and public listeners answer throughout; the pressed node's
// /readyz, asked inside its delivery drain, answers as oldNodeReady says
// (OUT-8, #2794); the pressed node exits 0 (Close), and the pdt
// programme that ended before the press is listed by the successor from the
// programme journal (DEMUX-12, #2221), its playlist listing only positions in
// its [From, To) (OUT-12, #2794).
func pressHandsTheNodeOverOnHLSPull(t *testing.T) {
	master := startHLSOrigin(t)
	h := newHarnessFromBody(t, "hls-pull-press", pressPullDocument(t, master), feedChoice{})
	pulled := []string{"pdt", "arrival"}
	for _, channel := range pulled {
		waitForLiveChannel(t, h, channel, pullTracks...)
		// A press on a channel with a few positions behind it, so the window
		// reaches back past the hand-over.
		h.WaitFor(30*time.Second, channel+": three positions listed before the press", func() (bool, string, error) {
			listed, text, err := channelPositions(h, channel, "v1000")
			return err == nil && len(listed) >= 3, text, err
		})
	}

	if status, body := controlRestart(t, h, "application/x-www-form-urlencoded"); status != http.StatusUnsupportedMediaType {
		t.Fatalf("a restart asked for as a form = %d, want 415: a page on another site sends a form with no "+
			"preflight, so only JSON may restart the node\n%s", status, body)
	}

	aired := waitForAnEndedProgramme(t, h, "pdt")
	periodsBefore := map[string]int{}
	concealedBefore := map[string]map[string]int{}
	for _, channel := range pulled {
		periodsBefore[channel] = strings.Count(channelMPD(t, h, channel), "<Period")
		concealedBefore[channel] = concealedByProgramme(t, h, channel)
	}

	// A delivery request under way at the press: a whole position of the PDT
	// channel's top rendition, held mid-response by the client until the
	// successor has answered (holdSegmentFetch).
	settled, text, err := channelPositions(h, "pdt", "v4000")
	if err != nil || len(settled) < 2 {
		t.Fatalf("no settled position to hold a request for: %v\n%s", err, text)
	}
	held := settled[len(settled)-2]
	address, err := url.Parse(held.URI)
	if err != nil {
		t.Fatalf("the held position's URI %q: %v", held.URI, err)
	}
	reference := referenceBytes(t, h, address.Path)
	served, _, err := mediaRequestsServed(h)
	if err != nil {
		t.Fatalf("reading the delivery counter: %v", err)
	}
	fetch := holdSegmentFetch(t, h, address.Path, reference)
	defer fetch.Close()
	opening := fetch.readSome(t, 1)
	requireTheOriginIsBlocked(t, h, served)
	// Its end marks the pressed node's delivery drain beginning, so the held
	// fetch is read inside it (idleConnection).
	publicAddr := fmt.Sprintf("127.0.0.1:%d", h.ports.Public)
	idle := openIdleConnection(t, dialHeldFetch(t, publicAddr), publicAddr, "/channels/pdt/hls/v1000.m3u8")
	defer idle.Close()

	answering := watchListenersAnswer(h, h.controlBase+"/api/streams",
		h.publicBase+"/channels/pdt/hls/v1000.m3u8")
	running := h.node
	logged := len(processText(running))
	h.pressRestart(pressLaneD, func() {
		// The pressed node stops its channels, then drains delivery, within
		// its drain timeout of the answer (takenOver).
		if !idle.ended(schemaDrainDefault) {
			t.Fatalf("the pressed node's delivery drain did not begin within %v of the answer: an idle "+
				"connection to it is still open", schemaDrainDefault)
		}
		// Only the pressed node accepts here: its channels have stopped, the
		// held fetch keeps its delivery drain open, and the successor accepts
		// on none of the passed sockets until it has drained (ADR-0017 (f)).
		body, status, err := h.get(freshConnection, h.controlBase+"/readyz")
		if err != nil || !oldNodeReady(status, string(body)) {
			t.Errorf("the pressed node's /readyz inside its delivery drain = %d %q (%v): the old node never "+
				"fails readiness by draining on a takeover (OUT-8, #2794)", status, body, err)
		}
		whole := fetch.finish(t, opening, reference)
		requireTheDrainReachedTheFetch(t, whole, fetch.requests)
		t.Logf("the request under way when the pressed node's drain began finished whole: %d answers of %d "+
			"asked for %s on one connection, the drain answering none after it", whole, fetch.requests, address.Path)
	})

	// aired ended before the press, so the successor never had it on air:
	// only the journal it replays at open can list it.
	h.WaitFor(matrixSegment, "the Programme that aired before the press in the successor's list",
		func() (bool, string, error) {
			list, body, err := listedProgrammes(h, "pdt")
			if err != nil {
				return false, body, err
			}
			for _, p := range list {
				if p.From == aired.From {
					return p.To == aired.To, body, nil
				}
			}
			return false, fmt.Sprintf("no programme from %s: %s", aired.From, body), nil
		})
	requireProgrammePlaylistInSpan(t, h, "pdt", "v1000", aired)

	both := processText(running) // the pressed node's output, which the successor shares
	logGateTime(t, both[logged:], pressLaneD)
	for _, channel := range pulled {
		requireGatePassedOnDigests(t, both, both, channel, pullTracks)
	}

	for _, channel := range pulled {
		waitForLiveChannel(t, h, channel, pullTracks...)
		for _, track := range pullTracks {
			positions, playlist := servingPastThePress(t, h, channel, track)
			if gapped := gapNumbers(positions); len(gapped) != 0 {
				t.Errorf("%s %s: positions %v are gaps across the press; the gate sealed only once the "+
					"taker's pull cut a position alike, so none is lost (#2402)\n%s", channel, track, gapped, playlist)
			}
			if marks := strings.Count(playlist, "#EXT-X-DISCONTINUITY\n"); marks != 0 {
				t.Errorf("%s %s: the playlist lists %d EXT-X-DISCONTINUITY across the press (#2402)\n%s",
					channel, track, marks, playlist)
			}
		}
		if mpd := channelMPD(t, h, channel); strings.Count(mpd, "<Period") > periodsBefore[channel] {
			t.Errorf("%s: the MPD lists %d Periods after the press and %d before it; the taker carries on the "+
				"running node's Interval, so it opens none (#2264)\n%s", channel, strings.Count(mpd, "<Period"),
				periodsBefore[channel], mpd)
		}
		rows, named := concealedNotWithdrawn(t, processText(running)[logged:], channel)
		if len(named) != 0 {
			t.Logf("%s: segment.concealed rows %v logged from the press on, each named in the taker's withdrawn= "+
				"line", channel, named)
		}
		if len(rows) != 0 {
			t.Errorf("%s: segment.concealed rows %v logged from the press on, and the taker's withdrawn= line "+
				"names none of them; it withdraws each row it appends for a position the running node cut "+
				"(the user, 2026-12-01; #2389)", channel, rows)
		}
		after := concealedByProgramme(t, h, channel)
		for from, count := range after {
			if count != concealedBefore[channel][from] {
				t.Errorf("%s: the programme from %s counts %d segments_concealed after the press and %d "+
					"before it; segments_concealed is flat across a press (#2400)", channel, from, count,
					concealedBefore[channel][from])
			}
		}
	}

	for _, failure := range answering.stop() {
		t.Errorf("a listener did not answer across the press: %s", failure)
	}
	// Close stops the successor and holds the pressed node to exit 0.
	h.Close()
}

var (
	concealedRow = regexp.MustCompile(`msg="timeline event" channel=(\S+) .*type=segment\.concealed event=("(?:[^"\\]|\\.)*")`)
	withdrawnRow = regexp.MustCompile(`level=INFO msg="[^"]*" withdrawn="?\[([^\]]*)\]`)
)

// concealedNotWithdrawn is each segment.concealed row channel's output text
// appends, as channel/configID/track/position, that no INFO withdrawn= line in
// text names, and each that one names. The taker logs that line once it serves the positions it
// appended a row for as the running node cut them; the append line stays (the
// user, 2026-12-01).
func concealedNotWithdrawn(t *testing.T, text, channel string) (rows, withdrawn []string) {
	t.Helper()
	named := map[string]bool{}
	for _, m := range withdrawnRow.FindAllStringSubmatch(text, -1) {
		for _, row := range strings.Fields(m[1]) {
			named[row] = true
		}
	}
	for _, m := range concealedRow.FindAllStringSubmatch(text, -1) {
		if m[1] != channel {
			continue
		}
		var event struct {
			ConfigID int    `json:"configID"`
			Track    string `json:"track"`
			Position int64  `json:"position"`
		}
		body, err := strconv.Unquote(m[2])
		if err == nil {
			err = json.Unmarshal([]byte(body), &event)
		}
		if err != nil {
			t.Fatalf("%s: a segment.concealed row whose event does not read: %v\n%s", channel, err, m[0])
		}
		if row := fmt.Sprintf("%s/%d/%s/%d", channel, event.ConfigID, event.Track, event.Position); named[row] {
			withdrawn = append(withdrawn, row)
		} else {
			rows = append(rows, row)
		}
	}
	// Every append line is read for its row, or none could pass unread.
	lines := regexp.MustCompile(`msg="timeline event" channel=`+regexp.QuoteMeta(channel)+
		` .*type=segment\.concealed`).FindAllString(text, -1)
	if len(lines) != len(rows)+len(withdrawn) {
		t.Fatalf("%s: %d segment.concealed lines logged and %d of them read for their row; the event= this "+
			"lane reads no longer follows type= on them\n%s", channel, len(lines), len(rows)+len(withdrawn),
			strings.Join(lines, "\n"))
	}
	return rows, withdrawn
}

// pressHandsTheNodeOverOnUDPAndRTP is the udp and rtp node: "ladder", a udp
// ladder, and "rtp". The press is handed over (pressRestart), and the successor
// serves three positions past it on every track with no position a gap, no
// EXT-X-DISCONTINUITY in the playlist and no new Period in the MPD: the taker
// read on from the running node's seal on the same Interval (OUT-8, #2264;
// the user, 2026-12-14, #2794). The pressed node exits 0 (Close).
func pressHandsTheNodeOverOnUDPAndRTP(t *testing.T) {
	h := newHarnessFromBody(t, "press", pressUDPRTPDocument(), feedChoice{})
	h.startPressRTPSender()
	tracks := map[string][]string{"ladder": {"v1080", "v720", "v540", "a-main"}, "rtp": {"v360", "a-rtp"}}
	for channel, names := range tracks {
		waitForLiveChannel(t, h, channel, names...)
	}
	h.expectsWarning("hand-off send buffer smaller than requested", "the node forwards three udp inputs and "+
		"one rtp input, so it asks 4 MiB of hand-off send buffer for each, 16 MiB, past what a default macOS "+
		"or Linux host grants a socket (#2314)")
	// A taker that stops reading after the seal pauses this node's udp reads:
	// one WARN as they pause, and one as they end at the hand-over (#2665 (2),
	// the user 2026-12-10). What arrives meanwhile waits in the sockets'
	// buffers, so the pause is no gap, which the lane judges below.
	for _, pause := range []string{
		"the process taking this node over stopped reading what this node forwards after the seal",
		"paused since a stall after the seal",
	} {
		h.expectsWarning(pause, "a taker that stops reading after the seal pauses the node's udp reads, "+
			"which it says, and the datagrams wait in the sockets' buffers until the taker reads them (#2665)")
	}

	periodsBefore := map[string]int{}
	for channel := range tracks {
		periodsBefore[channel] = strings.Count(channelMPD(t, h, channel), "<Period")
	}
	running := h.node
	logged := len(processText(running))
	h.pressRestart(pressLaneD, nil)
	logGateTime(t, processText(running)[logged:], pressLaneD)
	for channel, names := range tracks {
		waitForLiveChannel(t, h, channel, names...)
		for _, track := range names {
			positions, playlist := servingPastThePress(t, h, channel, track)
			if gapped := gapNumbers(positions); len(gapped) != 0 {
				t.Errorf("%s %s: positions %v are gaps across the press; the feed ran on through it and the "+
					"taker read on from the running node's seal, so none is lost (OUT-8, #2794)\n%s",
					channel, track, gapped, playlist)
			}
			if marks := strings.Count(playlist, "#EXT-X-DISCONTINUITY\n"); marks != 0 {
				t.Errorf("%s %s: the playlist lists %d EXT-X-DISCONTINUITY across the press; the taker carries "+
					"on the running node's Interval (OUT-8, #2794)\n%s", channel, track, marks, playlist)
			}
		}
		if mpd := channelMPD(t, h, channel); strings.Count(mpd, "<Period") > periodsBefore[channel] {
			t.Errorf("%s: the MPD lists %d Periods after the press and %d before it; the taker carries on the "+
				"running node's Interval, so it opens none (OUT-8, #2794)\n%s", channel,
				strings.Count(mpd, "<Period"), periodsBefore[channel], mpd)
		}
	}
	// Close stops the successor and holds the pressed node to exit 0.
	h.Close()
}

// TestAPressOnAPerFragmentCMAFIngestInputJoinsColdAndCutsNoPosition is the press
// on a CMAF-Ingest input (#2545), read for the per-press audio loss #2461
// declared (the user, 2026-11-26). A sender on a connection is not carried over
// a takeover: it stays with the pressed node until the successor answers and
// then reconnects, which is a restart for that encoder (ADR-0017), so the lane
// stops the encoder at the answer and starts it again once the pressed node has
// exited. The successor was forwarded nothing of the door and no longer runs
// beside its predecessor, so a per-fragment ffmpeg back at tfdt 0 lands a whole
// run off the map the channel's log left, past the drift tolerance: the
// successor derives its anchor afresh, a cold join (internal/timing's adopt).
// Its packager never held the first run, so neither of #2461's holes can open,
// and the press is held to what this path does (the user, 2026-12-04, #2545):
// edge="packager" unmoved on both tracks, no hole WARN, and the successor's
// "derived the anchor afresh" line. #2461's per-press loss stays unasserted on
// CMAF-Ingest, since this path cannot produce it.
func TestAPressOnAPerFragmentCMAFIngestInputJoinsColdAndCutsNoPosition(t *testing.T) {
	t.Parallel()
	for _, arm := range matrixOutageArms() {
		if arm.name == "cmaf-ingest-per-fragment" {
			runCell(t, arm.name, arm.cell(), arm.feed.chunked, 1, func(t *testing.T, sender string) {
				pressJoinsColdAndCutsNoPosition(t, arm, sender)
			})
		}
	}
}

func pressJoinsColdAndCutsNoPosition(t *testing.T, arm matrixArm, sender string) {
	r := startMatrix(t, scenarioSpec{Transport: arm.transport, LossTimeout: "10s", SegDir: true}, sender)
	// Declared ahead of declareOutageNoise's #232 line, which the same WARN
	// would match first: the sweep takes the first match.
	r.expectsWarning("reason=fragment-malformed", "the encoder stopped at the successor's answer can cut its "+
		"in-flight POST inside a fragment, and the door refuses that fragment-malformed (#1958, #1790, #1960)")
	r.declareOutageNoise()
	r.expectsReanchorDiscards(boundedByEvents, "the successor's fresh first anchor drops what lies ahead of the "+
		"restarted encoder's first IDR on edge=\"timing\", which the press declares; only a re-anchor would "+
		"drop here, at most a position of each track's media (#645)")
	r.expectsReanchors("ladder", 1, "encoder restart at the press", anyAmount, "no run of a press on this "+
		"door is archived yet; the restart arm counts one re-anchor for the same encoder in the same process "+
		"(#1674), and the successor, which never held the first run, takes the restarted media as its "+
		"first anchor instead")
	r.startFeed(arm.feed)
	waitForLive(t, r.Harness, r.tracks()...)
	waitForPublishedHLSPlaylists(t, r.Harness)
	// The successor derives its anchor afresh only when the restarted encoder's
	// first IDR, back at tfdt 0, lands further from the map the log left than the
	// drift tolerance, d/2 (internal/channel's classificationPolicy), and that
	// distance is the wall time between the two runs' first arrivals. A press
	// asked at LIVE left a first run under it and the successor kept the anchor
	// (#2585), so the press waits until the first run has outlasted the
	// tolerance, from the instant the node bound the input.
	tolerance := matrixSegment / 2
	r.WaitFor(matrixSegment, "a first run past the drift tolerance", func() (bool, string, error) {
		bound, ok := lineInstant(processText(r.node), "bound the input")
		return ok && time.Since(bound) > tolerance, fmt.Sprintf("bound the input at %v (found %v)", bound, ok), nil
	})

	running := r.node
	logged := len(processText(running))
	r.pressRestart(matrixSegment, r.stopFeed)
	r.startFeed(arm.feed)
	waitForLive(t, r.Harness, r.tracks()...)
	for _, track := range r.tracks() {
		servingPastThePress(t, r.Harness, "ladder", track)
	}

	since := processText(running)[logged:]
	declared := 0.0 // the per-press loss on edge="packager": none, a cold join
	for _, track := range r.tracks() {
		lost, _, body, err := r.metric(fmt.Sprintf(`open_origin_dropped_units_total{channel="ladder",edge=%q,track=%q}`,
			packagerEdge, track))
		if err != nil {
			t.Fatalf("scraping the successor's /metrics: %v\n%s", err, body)
		}
		t.Logf("the press cost %s %v units on edge=%q, against the declared %v", track, lost, packagerEdge, declared)
		if lost != declared {
			t.Errorf("%s: the successor counts %v units on edge=%q, and the press declares %v: the successor "+
				"joins the reconnected encoder cold, so its packager holds no position the first run left open "+
				"(#2545)", track, lost, packagerEdge, declared)
		}
	}
	if holes := regexp.MustCompile(`(?m)^.*msg="`+regexp.QuoteMeta(holeWarning)+`.*$`).FindAllString(since, -1); len(holes) != 0 {
		t.Errorf("%d hole WARN(s) from the press on; a cold join cuts no position short (#2545)\n%s",
			len(holes), strings.Join(holes, "\n"))
	}
	if !strings.Contains(since, "timing: derived the anchor afresh") {
		t.Errorf("the successor logged no \"derived the anchor afresh\" line from the press on: the reconnected "+
			"encoder was not joined cold, which is the path this lane declares (#2545)\n%s", tail(since))
	}
	r.Close()
}

// logGateTime logs how long the running node's same-cut gate took, from the
// line it logs as the taker reaches the hand-off socket to its first line on
// the gate's outcome: a track it passed on, or the refusal. The lead's record
// of #2400 reads it beside the bound, five positions of d (#2469).
func logGateTime(t *testing.T, log string, d time.Duration) {
	t.Helper()
	started, ok := lineInstant(log, "passed this node's listening sockets and anchors to the process taking it over")
	if !ok {
		t.Logf("same-cut gate: the running node logged no start of a hand-off")
		return
	}
	for _, outcome := range []struct{ marker, said string }{
		{"the same-cut gate passed on this track", "agreed"},
		{"the takeover is refused before the seal; this node runs on", "refused"},
	} {
		if at, found := lineInstant(log, outcome.marker); found {
			t.Logf("same-cut gate: %s %v after it started, against its bound of %v (5 positions of d %v)",
				outcome.said, at.Sub(started), 5*d, d)
			return
		}
	}
	t.Logf("same-cut gate: started, and logged no outcome")
}

// lineInstant is the time= of log's first line carrying marker.
func lineInstant(log, marker string) (time.Time, bool) {
	for line := range strings.SplitSeq(log, "\n") {
		if !strings.Contains(line, marker) {
			continue
		}
		stamp, found := strings.CutPrefix(line, "time=")
		if !found {
			continue
		}
		stamp, _, _ = strings.Cut(stamp, " ")
		if at, err := time.Parse(time.RFC3339Nano, stamp); err == nil {
			return at, true
		}
	}
	return time.Time{}, false
}

// servingPastThePress waits for three positions of channel's track past the
// last one listed now that the listener serves, and returns the window and the
// playlist then. Its bound is the hls-pull takeover lane's: three positions
// and 20 s.
func servingPastThePress(t *testing.T, h *Harness, channel, track string) ([]Position, string) {
	t.Helper()
	before, text, err := channelPositions(h, channel, track)
	if err != nil || len(before) == 0 {
		t.Fatalf("%s %s: no media playlist after the press: %v\n%s", channel, track, err, text)
	}
	first := before[len(before)-1].Number
	var positions []Position
	var report AvailabilityReport
	var playlist string
	h.WaitFor(3*matrixSegment+20*time.Second, channel+" "+track+": three positions past the press that serve",
		func() (bool, string, error) {
			listed, body, listErr := channelPositions(h, channel, track)
			if listErr != nil || len(listed) == 0 {
				return false, body, listErr
			}
			probe, probeErr := ProbeAvailability(t.Context(), h.public, listed)
			positions, report, playlist = listed, probe, body
			return probeErr == nil && listed[len(listed)-1].Number >= first+3 && probe.Plain404 == 0 &&
					len(probe.Unexpected) == 0,
				fmt.Sprintf("%v probe=%+v\n%s", positionNumbers(listed), probe, body), probeErr
		})
	requireCompleteAvailability(t, channel+" "+track+" across the press", positions, report, nil)
	return positions, playlist
}

// TestAPressTheTakerCannotCutAlikeIsRefusedAndTheNodeRunsOn is the refused
// press (#2400): the spill node's one udp input is silent, so the channel is on
// filler and the successor the press starts cuts nothing of it. A carrying
// input that has fallen silent still counts (OUT-8), so the same-cut gate never
// agrees and its bound, five positions of d (#2469), refuses the press before
// the seal. The node runs on and does not drain, /api/streams keeps its pid and
// shows node.restart refused with the gate's reason, and the successor is gone.
func TestAPressTheTakerCannotCutAlikeIsRefusedAndTheNodeRunsOn(t *testing.T) {
	t.Parallel()
	h := newHarness(t, "spill")
	waitForLive(t, h, "v1080", "a-main")
	stopProcess(h.feed)
	h.WaitFor(30*time.Second, "the channel on filler", func() (bool, string, error) {
		body, err := h.metrics()
		return err == nil && strings.Contains(string(body), `open_origin_channel_state{channel="ladder",state="FILLER"} 1`),
			channelStates(string(body)), err
	})
	h.expectsDiscards("timing", "the lane silences the feed mid-stream, and the channel's stage is "+
		"cancelled with media still held (#658)")
	h.expectsLifecycleFailure("ladder", "the refused successor's channel never sees its silent udp input "+
		"within the first-input deadline, and the successor exits")
	node := h.node.cmd.Process.Pid
	logged := len(processText(h.node))

	session := &successorSession{}
	t.Cleanup(session.stop)
	if status, body := controlRestart(t, h, "application/json"); status != http.StatusAccepted {
		t.Fatalf("POST /api/node/restart = %d, want 202: the node can be taken over, so the press starts "+
			"a successor and the gate decides\n%s", status, body)
	}
	successor := session.learn(t, h, h.node)

	var streams nodeStreams
	h.WaitFor(pressOutcomeBound(matrixSegment), "/api/streams showing the press refused", func() (bool, string, error) {
		var body string
		var err error
		streams, body, err = readNodeStreams(h)
		return err == nil && streams.Node.Restart != nil && streams.Node.Restart.State == "refused", body, err
	})
	const gate = "the takeover is refused before the seal; this node runs on: the taker cut no position alike " +
		"on every forwarded track within the same-cut bound of 10s"
	if reason := streams.Node.Restart.Reason; !strings.HasPrefix(reason, gate) {
		t.Errorf("node.restart.reason = %q, want the same-cut gate's refusal at five positions of d = 2s, "+
			"starting %q (#2469)", reason, gate)
	}
	if streams.Node.PID != node {
		t.Errorf("/api/streams names pid %d after the refused press, want the running node's %d", streams.Node.PID, node)
	}
	h.WaitFor(30*time.Second, "the refused successor's exit", func() (bool, string, error) {
		return syscall.Kill(successor, 0) == syscall.ESRCH, tail(processText(h.node)), nil
	})
	requireRanOnWithoutDraining(t, h, logged)
}

// TestAPressOnANodeWithNoSegdirIsRefusedAndNothingDrains is a press on a node
// that cannot be taken over (MON-3): the ladder node has no node.segdir, which
// holds the hand-off socket, so POST /api/node/restart answers 409 with the
// reason as text, starts nothing and drains nothing, and /api/streams shows
// node.restart refused with the same reason.
func TestAPressOnANodeWithNoSegdirIsRefusedAndNothingDrains(t *testing.T) {
	t.Parallel()
	h := newHarness(t, "ladder")
	waitForLive(t, h, "v1080", "v720", "v540", "a-main")
	logged := len(processText(h.node))

	status, body := controlRestart(t, h, "application/json")
	const unable = "this node has no node.segdir and node.segdirQuota, so serve --takeover cannot take it over"
	if status != http.StatusConflict || !strings.Contains(string(body), unable) {
		t.Fatalf("POST /api/node/restart on a node with no segdir = %d %q, want 409 saying %q", status, body, unable)
	}
	streams, text, err := readNodeStreams(h)
	if err != nil || streams.Node.Restart == nil || streams.Node.Restart.State != "refused" ||
		!strings.Contains(streams.Node.Restart.Reason, unable) {
		t.Errorf("/api/streams after the refused press: want node.restart refused saying %q (err %v)\n%s",
			unable, err, text)
	}
	if strings.Contains(processText(h.node)[logged:], "serve --takeover is started") {
		t.Errorf("the node started a successor on a press it refused\n%s", tail(processText(h.node)))
	}
	requireRanOnWithoutDraining(t, h, logged)
}

// requireRanOnWithoutDraining holds the node to running on after a refused
// press, logged bytes into its log: /readyz never answers "draining", the word
// a draining node answers before it consults anything (monitor's readyz), and
// the ladder's v1080 lists a position past the one it listed at the call, so
// the node went on packaging for at least a position, a drain's whole first
// phase; and the node logged no shutdown from the press on, and has not
// exited. Readiness itself is not asked for: its policy reads the content, and
// a channel on filler, or one that has completed no segment yet, is not ready
// on a node that drains nothing (readiness.policy "node").
func requireRanOnWithoutDraining(t *testing.T, h *Harness, logged int) {
	t.Helper()
	listed, text, err := mediaPositions(h, "v1080")
	if err != nil || len(listed) == 0 {
		t.Fatalf("no playlist after the refused press: %v\n%s", err, text)
	}
	last := listed[len(listed)-1].Number
	ready := &http.Client{Timeout: 2 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	h.WaitFor(3*matrixSegment, "a position listed past the refused press, the node not draining throughout",
		func() (bool, string, error) {
			body, status, err := h.get(ready, h.controlBase+"/readyz")
			if err != nil || strings.HasPrefix(string(body), "draining") {
				t.Fatalf("/readyz after the refused press = %d %q (%v): a refused press drains nothing\n%s",
					status, body, err, tail(processText(h.node)))
			}
			now, text, err := mediaPositions(h, "v1080")
			return err == nil && len(now) > 0 && now[len(now)-1].Number > last, text, err
		})
	if since := processText(h.node)[logged:]; strings.Contains(since, `msg="shutting down"`) {
		t.Errorf("the node logged a shutdown after a refused press\n%s", since)
	}
	if h.node.hasExited() {
		t.Errorf("the node exited after a refused press (%v)", h.node.exitStatus())
	}
}

// nodeStreams is the node half of GET /api/streams (MON-3): the serving
// process's pid and the last press's outcome.
type nodeStreams struct {
	Node struct {
		PID     int `json:"pid"`
		Restart *struct {
			State  string `json:"state"`
			At     string `json:"at"`
			Reason string `json:"reason"`
		} `json:"restart"`
	} `json:"node"`
}

// freshConnection asks over a new connection each time, so the answer is from
// whichever process accepts it now, not from the one a kept-alive connection
// was made to.
var freshConnection = &http.Client{Timeout: 2 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}

// readNodeStreams reads GET /api/streams on the control listener, over a new
// connection.
func readNodeStreams(h *Harness) (nodeStreams, string, error) {
	var streams nodeStreams
	body, status, err := h.get(freshConnection, h.controlBase+"/api/streams")
	if err != nil {
		return streams, string(body), err
	}
	if status != http.StatusOK {
		return streams, string(body), fmt.Errorf("/api/streams status %d", status)
	}
	return streams, string(body), json.Unmarshal(body, &streams)
}

// channelMPD is channel's manifest.mpd.
func channelMPD(t *testing.T, h *Harness, channel string) string {
	t.Helper()
	body, status, err := h.get(h.public, h.publicBase+"/channels/"+channel+"/dash/manifest.mpd")
	if err != nil || status != http.StatusOK {
		t.Fatalf("%s MPD status=%d err=%v\n%s", channel, status, err, body)
	}
	return string(body)
}

// concealedByProgramme is the catch-up route's segments_concealed per
// programme of channel, by its From.
func concealedByProgramme(t *testing.T, h *Harness, channel string) map[string]int {
	t.Helper()
	body, status, err := h.get(h.control, h.controlBase+"/api/channels/"+channel+"/catchup")
	if err != nil || status != http.StatusOK {
		t.Fatalf("GET /api/channels/%s/catchup: status=%d err=%v\n%s", channel, status, err, body)
	}
	var catchUp struct {
		Programmes []struct {
			From              string `json:"from"`
			SegmentsConcealed int    `json:"segments_concealed"`
		} `json:"programmes"`
	}
	if err := json.Unmarshal(body, &catchUp); err != nil {
		t.Fatalf("parsing /api/channels/%s/catchup: %v\n%s", channel, err, body)
	}
	counts := map[string]int{}
	for _, p := range catchUp.Programmes {
		counts[p.From] = p.SegmentsConcealed
	}
	return counts
}

// listenerWatch asks each of its URLs once every 100 ms, the period
// watchChannelStarts scrapes at, each over a new connection, so what it
// measures is the listener answering and not a connection kept from before the
// press.
type listenerWatch struct {
	done     chan struct{}
	finished chan struct{}
	mu       sync.Mutex
	failures []string
}

// watchListenersAnswer starts asking urls, and stop ends it and returns every
// answer that was not a 200, at most ten.
func watchListenersAnswer(h *Harness, urls ...string) *listenerWatch {
	w := &listenerWatch{done: make(chan struct{}), finished: make(chan struct{})}
	client := &http.Client{Timeout: 2 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	go func() {
		defer close(w.finished)
		tick := time.NewTicker(100 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-w.done:
				return
			case <-tick.C:
			}
			for _, target := range urls {
				body, status, err := h.get(client, target)
				if err == nil && status == http.StatusOK {
					continue
				}
				w.mu.Lock()
				if len(w.failures) < 10 {
					w.failures = append(w.failures, fmt.Sprintf("%s GET %s = %d %q (%v)",
						time.Now().UTC().Format(time.RFC3339Nano), target, status, lastLine(string(body)), err))
				}
				w.mu.Unlock()
			}
		}
	}()
	return w
}

func (w *listenerWatch) stop() []string {
	close(w.done)
	<-w.finished
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.failures
}

// pressRestart is press, failing the lane on a refused press with the reason
// node.restart carries.
func (h *Harness) pressRestart(d time.Duration, during func()) {
	h.t.Helper()
	if refused := h.press(d, during); refused != "" {
		h.t.Fatalf("the press was refused and the node runs on: %s\n%s", refused, tail(processText(h.node)))
	}
}

// press is a press on the console's Restart (MON-3, #2397): POST
// /api/node/restart as JSON answers 202 and starts serve --takeover with the
// node's own arguments, in a session of its own, which takes the node over
// (ADR-0017). It learns the successor's pid from the INFO line the node logs as
// it starts it, and waits for the press to be decided: node.restart refused on
// /api/streams, whose reason it returns, or the successor's answer to the seal
// on the log. Handed over, it runs during, if set, at once: the pressed node
// drains its delivery from the answer, for at most its drain timeout
// (takenOver), so a request it is still answering is read to its end there.
// It then waits for /api/streams to name the successor's pid and for the
// pressed node to exit. d is the largest segment duration among the node's
// channels, which bounds the wait (pressOutcomeBound).
//
// /api/streams is asked over a new connection each time (readNodeStreams): the
// pressed node answers a connection it holds until it has drained its control
// listener, after its delivery, so a kept-alive one would name it, not the
// successor, for as long as a request under way holds its delivery drain.
//
// h.node stays the pressed node. The successor shares its output, so
// processText(h.node) reads both processes' logs, the quiet sweep's WARN and
// failure arms among its readers, and the pipe stays open, so the sweep's
// counter arm scrapes /metrics, which the successor answers. Close stops the
// successor and holds the pressed node to exit 0 (stopSuccessor).
func (h *Harness) press(d time.Duration, during func()) (refused string) {
	h.t.Helper()
	h.expectsTakeoverDiscards()
	h.stopWatchingChannelStarts()
	h.readTimingInvariants()
	running := h.node
	old := running.cmd.Process.Pid
	// The successor is in a session of its own, which no sweep of this suite's
	// process groups reaches: Close stops it whatever happens, from before
	// anything below can fail.
	h.successor, h.pressed = &successorSession{}, running
	if status, body := controlRestart(h.t, h, "application/json"); status != http.StatusAccepted {
		h.t.Fatalf("POST /api/node/restart = %d, want 202\n%s", status, body)
	}
	successor := h.successor.learn(h.t, h, running)
	if successor == old {
		h.t.Fatalf("the node logged its own pid %d as its successor's", old)
	}
	const answered = "the running node sealed and this node answered"
	h.WaitFor(pressOutcomeBound(d), "the press decided: refused on /api/streams, or the successor's answer logged",
		func() (bool, string, error) {
			if strings.Contains(processText(running), answered) {
				return true, "", nil
			}
			streams, body, err := readNodeStreams(h)
			if err != nil {
				return false, body, err
			}
			if r := streams.Node.Restart; r != nil && r.State == "refused" {
				refused = r.Reason
				return true, body, nil
			}
			return false, body, nil
		})
	if refused != "" {
		h.watchChannelStarts()
		return refused
	}
	if during != nil {
		during()
	}
	// The pressed node drains its delivery and control listeners within its
	// drain timeout of the answer; the successor answers every connection
	// after.
	h.WaitFor(schemaDrainDefault+10*time.Second, "/api/streams naming the successor's pid", func() (bool, string, error) {
		streams, body, err := readNodeStreams(h)
		return err == nil && streams.Node.PID == successor, body, err
	})
	h.watchChannelStarts()
	h.WaitFor(30*time.Second, "the pressed node's exit once its successor answered", func() (bool, string, error) {
		return syscall.Kill(old, 0) == syscall.ESRCH, tail(processText(running)), nil
	})
	h.handedOver = true
	return ""
}

// stopSuccessor stops the successor a press started, if one did, and reports
// whether the pressed node's output, which the successor holds too, has ended,
// so Close signals that node's group only then: once it exited on its own, its
// number is free (signalGroup). A pressed node that handed over is held to exit
// 0 (MON-3).
func (h *Harness) stopSuccessor() bool {
	if h.successor == nil {
		return true
	}
	h.successor.stop()
	if !h.handedOver {
		// A pressed node that ran on is stopped by Close as any node is; one
		// that exited anyway closes its output once the successor has, and
		// this second lets that EOF land before Close reads hasExited.
		select {
		case <-h.pressed.done:
		case <-time.After(time.Second):
		}
		return true
	}
	select {
	case <-h.pressed.done:
	case <-time.After(10 * time.Second):
		h.t.Errorf("the pressed node's output was still open 10 s after its successor stopped\n%s",
			tail(processText(h.pressed)))
		return false
	}
	if err := h.pressed.exitStatus(); err != nil {
		h.t.Errorf("the pressed node exited %v, want 0 once its successor took it over (MON-3)", err)
	}
	return true
}

// successorSession is the successor a press starts, a process this suite did
// not start and so does not track: the watchdog is told of its session once its
// pid is known, so it is stopped however the run ends, and stop stops it once,
// and only while it is known to be alive (AGENTS.md rule 6).
type successorSession struct {
	pid     int
	stopped bool
}

// learn waits for the INFO line the node logs as it starts the successor, and
// reads its pid off it.
func (s *successorSession) learn(t *testing.T, h *Harness, node *Process) int {
	t.Helper()
	started := regexp.MustCompile(`serve --takeover is started and takes this node over.* successor_pid=(\d+)`)
	h.WaitFor(10*time.Second, "the node logging the successor it started", func() (bool, string, error) {
		m := started.FindStringSubmatch(processText(node))
		if m == nil {
			return false, tail(processText(node)), nil
		}
		// Never 0 or 1: a signal to group 0 is this test binary's own.
		pid, err := strconv.Atoi(m[1])
		if err != nil || pid <= 1 {
			t.Fatalf("the node logged successor_pid=%s", m[1])
		}
		s.pid = pid
		return true, "", nil
	})
	watchSession('+', s.pid)
	return s.pid
}

// stop stops the successor's session the way stopProcess stops a group:
// SIGTERM, and SIGKILL once its drain has had its bound. It signals nothing
// once the successor is gone, since its number is then free, nor ever again.
func (s *successorSession) stop() {
	if s.pid <= 1 || s.stopped {
		return
	}
	s.stopped = true
	defer watchSession('-', s.pid)
	for deadline, signalled := time.Now().Add(schemaDrainDefault+5*time.Second), false; ; time.Sleep(50 * time.Millisecond) {
		if syscall.Kill(s.pid, 0) == syscall.ESRCH {
			return
		}
		switch {
		case !signalled:
			_ = syscall.Kill(-s.pid, syscall.SIGTERM)
			signalled = true
		case time.Now().After(deadline):
			_ = syscall.Kill(-s.pid, syscall.SIGKILL)
			return
		}
	}
}

// watchSession tells the watchdog of a session this suite did not start, as
// trackProcess does of a group it did.
func watchSession(op byte, pid int) {
	startedProcesses.Lock()
	defer startedProcesses.Unlock()
	if startedProcesses.watchdog != nil {
		_, _ = fmt.Fprintf(startedProcesses.watchdog, "%c %d\n", op, pid)
	}
}

// restartProgrammeLength is the handed-over lane's programme length: two
// positions, so a programme the first node aired has ended within a few
// seconds of LIVE.
const restartProgrammeLength = 2 * matrixSegment

// oldNodeReady is what the pressed node's /readyz may answer once its channels
// have stopped, inside its delivery drain: 200, or 503 for its content, its
// stopped channels off the grid (MON-14), and never "draining", the drain flag,
// which a takeover never sets (OUT-8; takenOver; the user, 2026-12-14).
func oldNodeReady(status int, body string) bool {
	return status == http.StatusOK || status == http.StatusServiceUnavailable && strings.HasPrefix(body, "not ready")
}

// requireProgrammePlaylistInSpan holds programme p's own media playlist of
// channel's track (OUT-12) to listing at least one position, each dated by its
// EXT-X-PROGRAM-DATE-TIME, or the last one plus the EXTINFs between, inside
// [From, To) with its EXTINF ending by To.
func requireProgrammePlaylistInSpan(t *testing.T, h *Harness, channel, track string, p listedProgramme) {
	t.Helper()
	from, fromErr := time.Parse(time.RFC3339, p.From)
	to, toErr := time.Parse(time.RFC3339, p.To)
	if fromErr != nil || toErr != nil {
		t.Fatalf("%s: the programme's span %q to %q does not read: %v %v", channel, p.From, p.To, fromErr, toErr)
	}
	target := h.publicBase + "/channels/" + channel + "/programmes/" + p.From + "/hls/" + track + ".m3u8"
	body, status, err := h.get(h.public, target)
	if err != nil || status != http.StatusOK {
		t.Fatalf("GET %s = %d (%v), want the programme's playlist\n%s", target, status, err, body)
	}
	base, _ := url.Parse(target)
	positions, err := ParseMediaPlaylist(base, body)
	if err != nil || len(positions) == 0 {
		t.Fatalf("%s: the programme from %s lists no position (%v)\n%s", target, p.From, err, body)
	}
	dated := pdtPerPosition(t, string(body))
	for _, position := range positions {
		at, ok := dated[position.Number]
		if !ok {
			t.Errorf("%s: position %d carries no date (OUT-12)\n%s", target, position.Number, body)
			continue
		}
		if at.Before(from) || at.Add(position.Duration).After(to) {
			t.Errorf("%s: position %d dated %v for %v is not inside the programme's [%s, %s) (OUT-12)\n%s",
				target, position.Number, at, position.Duration, p.From, p.To, body)
		}
	}
	t.Logf("%s: %d positions, %d to %d, inside [%s, %s)", target, len(positions), positions[0].Number,
		positions[len(positions)-1].Number, p.From, p.To)
}

// listedProgrammes reads GET /channels/{channel}/programmes.
func listedProgrammes(h *Harness, channel string) ([]listedProgramme, string, error) {
	body, status, err := h.get(h.public, h.publicBase+"/channels/"+channel+"/programmes")
	if err != nil || status != http.StatusOK {
		return nil, string(body), err
	}
	var list []listedProgramme
	if err := json.Unmarshal(body, &list); err != nil {
		return nil, string(body), err
	}
	return list, string(body), nil
}

// waitForAnEndedProgramme waits for the node to list a programme whose To has
// passed and returns the latest such. The one on air at LIVE ends within one
// programme length, and its row is appended when the channel opens.
func waitForAnEndedProgramme(t *testing.T, h *Harness, channel string) listedProgramme {
	t.Helper()
	var aired listedProgramme
	h.WaitFor(restartProgrammeLength+2*matrixSegment, "a listed programme that has ended",
		func() (bool, string, error) {
			list, body, err := listedProgrammes(h, channel)
			if err != nil {
				return false, body, err
			}
			for _, p := range list {
				if to, err := time.Parse(time.RFC3339, p.To); err == nil && !to.After(time.Now()) {
					aired = p
				}
			}
			return aired.From != "", body, nil
		})
	return aired
}

// controlRestart asks the control listener for a restart, with an empty body
// of the given Content-Type.
func controlRestart(t *testing.T, h *Harness, contentType string) (int, []byte) {
	t.Helper()
	request, err := http.NewRequestWithContext(t.Context(), http.MethodPost,
		h.controlBase+"/api/node/restart", strings.NewReader("{}"))
	if err != nil {
		t.Fatalf("building the restart request: %v", err)
	}
	request.Header.Set("Content-Type", contentType)
	response, err := h.control.Do(request)
	if err != nil {
		t.Fatalf("POST /api/node/restart: %v", err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatalf("reading the restart's answer: %v", err)
	}
	return response.StatusCode, body
}
