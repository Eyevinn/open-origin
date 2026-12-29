//go:build live

package live

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/mp4ff/mp4"
)

// The transport matrix: one scenario body per operational situation, run over
// every transport that can carry it.
//
// **Why this shape.** The suite grew one file per transport, and the coverage
// grew with it: the always-on scenarios were measured over UDP, four of them
// were measured again over SRT, and the two contribution doors had only
// healthy-encoder lanes until the doors' own outage lanes were written. None
// of that was a decision — no one chose to leave a door's flap untested — it
// is what a file-per-transport suite does on its own, because an absent file
// is invisible while a hole in a table is not. A node treats all four
// transports as one kind of thing (an input that produces access units), so
// the suite says so too: the scenario is the subject, the transport is a
// parameter, and every cell is either measured or named as impossible.
//
// **What is genuinely not equal, and how the matrix carries it.** The claim in
// each scenario is one sentence for every transport. The *mechanism* that
// satisfies it is not, and the differences are measured rather than assumed:
//
//   - **A loss is reported on three transports and starved into on one.** UDP's
//     socket stays bound and silent when the sender goes away, so nothing is
//     reported and the written-down lossTimeout is the only clock. The three
//     doors each close a connection, which the branch reports in milliseconds.
//   - **A return is a resumption on two transports and a re-anchor on two.** A
//     UDP or SRT sender can keep its timeline across a cut; an eRTMP publisher
//     re-publishes its sequence headers from timestamp zero, and a
//     CMAF-Ingest encoder brings a timeline of its own.
//   - **An "attempt" is three different units.** A TCP connection on eRTMP
//     (the limiter is asked after Accept, before the handshake), a handshake
//     on SRT, one HTTP request on CMAF-Ingest, and nothing at all on UDP,
//     which has no door to count anything.
//   - **Only one transport has a door-side clock for a silent peer**, and it is
//     not the one an operator would guess: see the wedged scenario.
//
// Each scenario therefore has a per-transport expectation row beside the
// shared claim, and the row is the documentation of the difference.

// matrixLossTimeout is what every outage scenario writes down, and
// matrixSegment is the grid it is written against.
//
// Five segments, which is srt.cue.tmpl's deviation for srt.cue.tmpl's reason:
// there are two paths to FILLER and the outage scenarios are about which one a
// transport takes, so the starvation path has to be far enough away from the
// reported one to be told apart at all.
const (
	matrixLossTimeout = 10 * time.Second
	matrixSegment     = 2 * time.Second

	// matrixReportedBound is how long a *reported* loss may take to reach the
	// channel's decision to fill. The number asserted is not this one — the
	// measurement is the interval, logged — it is the gap between it and the
	// written-down timeout.
	matrixReportedBound = time.Second

	// matrixFillTick is how often a channel on this grid asks whether its
	// input has been silent long enough to fill: twice per segment
	// (internal/channel/fill.go). It is why a starvation fill is quantised and
	// a reported one is not.
	matrixFillTick = time.Second
)

// matrixRun is one arm: a node, the transport it is fed over, and the two
// track names that transport forced.
type matrixRun struct {
	*Harness
	transport    string
	video, audio string
	spec         scenarioSpec

	// poster is the built test/cmafposter, made on first use.
	poster string

	// framing is what the transport carries its transport stream in, and
	// sender is who sends it (senders_test.go).
	framing string
	sender  string
}

// wire is the arm's transport as the input's address declares it: RTP is a
// framing on the UDP row, and only the config spells it as a transport.
func (r *matrixRun) wire() string { return addressTransport(r.transport, r.framing) }

// startMatrix brings up one arm and starts nothing else. The feed is the
// scenario's to start, because the scenarios differ in when it should arrive —
// a cold start needs the node on air without one.
func startMatrix(t *testing.T, spec scenarioSpec, sender string) *matrixRun {
	t.Helper()
	video, audio := matrixTrackNames(spec.Transport)
	door := ""
	if spec.Transport != "udp" {
		door = spec.Transport
	}
	framing := spec.Framing
	if framing == "" {
		framing = "ts"
	}
	h := newHarnessFromBody(t, "matrix-"+addressTransport(spec.Transport, framing), scenarioDocument(spec),
		feedChoice{coldStart: true, door: door})
	h.sender = sender
	if status := senderStatuses[sender]; status != nil {
		h.sender += " " + status.version
	}
	return &matrixRun{Harness: h, transport: spec.Transport, video: video, audio: audio, spec: spec,
		framing: framing, sender: sender}
}

// tracks is what every scenario waits on and probes.
func (r *matrixRun) tracks() []string { return []string{r.video, r.audio} }

// matrixFeed is the media every arm sends, and it is the same media on all
// four: 25 fps colour bars and a sine, coded by the harness's own encoder
// choice, with **one** audio channel.
//
// The same source on every arm is the point. A scenario whose UDP arm replayed
// a committed capture and whose CMAF arm posted a fixture would be comparing
// two measurements of two different things, and the transport would be the one
// variable it was not isolating. Mono is here rather than in the cold-start
// arm alone because it costs nothing elsewhere and is load-bearing there (dev-77).
type matrixFeed struct {
	size string
	rate int

	// chunked asks the CMAF-Ingest arm for test/cmafposter's long-running POST
	// per track instead of ffmpeg's per-fragment dash muxer. It matters in
	// exactly one scenario: on this door an attempt is a request, so a
	// per-fragment encoder spends the flap scenario's whole budget on its own
	// healthy traffic before the flap has begun.
	chunked bool

	// offset is ffmpeg's -output_ts_offset, which moves where the encoder's
	// timeline begins. The restart scenario's replay arms set it so that the
	// restarted encoder begins a chosen distance behind where the first run
	// ended, rather than wherever the rig's timing happened to leave it (dev-269).
	offset time.Duration

	// rtp pins where an RTP sender's numbering begins; nil leaves it to the
	// sender, which picks at random. Only the RTP framing reads it.
	rtp *rtpPlacement
}

func defaultMatrixFeed() matrixFeed { return matrixFeed{size: "640x360", rate: 25} }

// coldStartMatrixFeed is the media the declared channel was declared for.
func coldStartMatrixFeed() matrixFeed { return matrixFeed{size: "1280x720", rate: 25} }

// startFeed starts the arm's encoder and returns when it has reported
// progress, waiting first for the door to name the address it bound on the
// three transports that have one.
func (r *matrixRun) startFeed(feed matrixFeed) time.Time {
	r.t.Helper()
	r.waitForDoor()
	what, marker := r.launchFeed(feed)
	r.WaitFor(60*time.Second, what, func() (bool, string, error) {
		log := processText(r.feed)
		return strings.Contains(log, marker), log, nil
	})
	return time.Now()
}

// launchFeed starts the arm's encoder and returns at once, naming what it
// says once it is sending. The flap scenario's reconnecting arms start it this
// way, because a door refusing the encoder is one of the things they are there
// to see, and a refused encoder never says it is sending.
func (r *matrixRun) launchFeed(feed matrixFeed) (what, marker string) {
	r.t.Helper()
	if r.transport == "cmaf-ingest" && feed.chunked {
		// A built binary, once per arm: the flap relaunches the poster every cycle
		// inside a 10 s bind window, and `go run` would compile and link each time (dev-1193).
		if r.poster == "" {
			r.poster = buildThePoster(r.Harness)
		}
		r.feed = startProcess(r.t, "cmafposter", r.poster,
			"-url", fmt.Sprintf("http://127.0.0.1:%d%s", r.ports.CMAFIngest, matrixIngestPath),
			"-fixture", filepath.Join("..", "..", "test", "cmafposter", "testdata"))
		return "the poster to read its fixture and start posting", "tracks from"
	}
	return r.launchSender(feed)
}

// waitForDoor waits for the node's own line naming the address its door took,
// which is proof the socket exists rather than the two seconds a person would
// allow. UDP binds its input with the channel and has no such line.
func (r *matrixRun) waitForDoor() {
	r.t.Helper()
	door := matrixDoorFor(r.transport)
	if door == "" {
		return
	}
	port := map[string]int{"srt": r.ports.SRT, "rtmp": r.ports.RTMP, "cmafIngest": r.ports.CMAFIngest}[door]
	r.WaitFor(20*time.Second, fmt.Sprintf("the node's %s door to name the address it bound", door),
		func() (bool, string, error) {
			log := processText(r.node)
			return strings.Contains(log, fmt.Sprintf("%s=127.0.0.1:%d", door, port)), log, nil
		})
}

// feedArgs is the one ffmpeg command every arm runs, differing in its last
// three arguments.
//
// The UDP arm feeds the harness's **relay** port rather than the input's, so
// that the PTS taps forward it: that is what gives a connectionless transport
// a cut that does not kill the encoder, which the flap scenario needs.
func (r *matrixRun) feedArgs(feed matrixFeed) []string {
	args := []string{"-hide_banner", "-loglevel", "error", "-re",
		"-f", "lavfi", "-i", fmt.Sprintf("testsrc2=size=%s:rate=%d", feed.size, feed.rate),
		"-f", "lavfi", "-i", "sine=frequency=1000:sample_rate=48000",
		"-map", "0:v", "-map", "1:a", "-pix_fmt", "yuv420p"}
	if r.sender == bframeSender {
		// The encode `make live-senders` generates tsduck's feed with, B-frames
		// and all (has_b_frames=2), rather than a zero-latency one (dev-297).
		args = append(args, "-c:v", encoderX264, "-preset", "veryfast", "-bf", "3",
			"-keyint_min", "50", "-sc_threshold", "0")
	} else {
		args = append(args, r.videoEncoder()...)
	}
	// -g 50 is two seconds at 25 fps, so a key frame lands on every segment
	// boundary the grid declares, and one audio channel for matrixFeed's
	// stated reason.
	args = append(args, "-g", "50", "-c:a", "aac", "-b:a", "128k", "-ac", "1")
	if feed.offset != 0 {
		args = append(args, "-output_ts_offset", fmt.Sprintf("%.3f", feed.offset.Seconds()))
	}
	switch r.transport {
	case "udp":
		if r.framing == "rtp" {
			// The same transport stream behind an RTP header: seven packets
			// per RTP payload, which pkt_size's 1328 is (twelve bytes of
			// header and 1316 of packets), and the RTP muxer's own random
			// SSRC and first sequence number unless the arm places them.
			if feed.rtp != nil {
				args = append(args, "-rtp_muxer_options",
					fmt.Sprintf("seq=%d:ssrc=%d", feed.rtp.sequence, feed.rtp.ssrc))
			}
			return append(args, "-f", "rtp_mpegts",
				fmt.Sprintf("rtp://127.0.0.1:%d?pkt_size=1328", r.ports.RelayHi),
				"-progress", "pipe:1", "-nostats")
		}
		return append(args, "-f", "mpegts",
			fmt.Sprintf("udp://127.0.0.1:%d?pkt_size=1316", r.ports.RelayHi),
			"-progress", "pipe:1", "-nostats")
	case "srt":
		url := fmt.Sprintf("srt://127.0.0.1:%d?mode=caller&latency=120000&streamid=%s&pkt_size=1316",
			r.ports.SRT, matrixStreamID)
		if r.spec.Passphrase {
			url += "&passphrase=" + srtLanePassphrase
		}
		return append(args, "-f", "mpegts", url, "-progress", "pipe:1", "-nostats")
	case "ertmp":
		// -f flv before the URL, because rtmp:// is the one container ffmpeg
		// will not infer from a scheme.
		return append(args, "-f", "flv",
			fmt.Sprintf("rtmp://127.0.0.1:%d/%s/%s", r.ports.RTMP, matrixApp, rtmpLaneStreamKey),
			"-progress", "pipe:1", "-nostats")
	default:
		return append(args, "-f", "dash", "-seg_duration", "2", "-use_template", "1", "-use_timeline", "0",
			"-method", "POST", "-streaming", "1", "-http_persistent", "1",
			"-init_seg_name", "stream$RepresentationID$/init.cmf",
			"-media_seg_name", "stream$RepresentationID$/$Number%04d$.cmf",
			fmt.Sprintf("http://127.0.0.1:%d%s/manifest.mpd", r.ports.CMAFIngest, matrixIngestPath),
			"-progress", "pipe:1", "-nostats")
	}
}

// reported says whether this transport tells the node that its source went
// away, which is the one difference that decides every outage measurement in
// this file.
func (r *matrixRun) reported() bool { return r.transport != "udp" }

// declareOutageNoise is what an arm owes the teardown sweep when a scenario
// takes its encoder away on purpose.
//
// Permissions and not predictions, the way cutSRTFeed's are: a cut lands
// wherever the stream is, so a transport-stream arm can be left holding half a
// PES packet, and the three doors report the loss in a line the fill decision
// is made on — which is the event the outage scenarios are about, so an arm
// that suppressed it would be hiding its own subject.
func (r *matrixRun) declareOutageNoise() {
	r.expectsDiscards("ingest-demux",
		"a cut lands wherever the stream is, and a message boundary is not a PES one")
	// The packager's cut is each lane's own declaration, bounded where one
	// position a re-anchor holds (dev-769): one unbounded declaration here
	// would lift every lane's bound.
	r.expectsWarning("a transport packet on this input could not be demuxed",
		"the same half a PES packet, announced once per branch")
	if r.reported() {
		r.expectsWarning("the input went away; rebinding",
			"on a connection-oriented transport the cut is a closed connection the branch "+
				"reports, which is the signal the fill is decided on")
	}
	if r.transport == "cmaf-ingest" {
		// The branch withdraws its route while it rebinds, and the encoder's
		// other track retries into that window. Since dev-232 that is answered
		// 503 rebinding rather than 404 path-unknown-channel, which is what
		// theRebindWindowSaysItIsARebind asserts; here it is only permitted.
		r.expectsWarning("a cmaf-ingest request was refused",
			"the encoder's other track retries into the second in which the branch has "+
				"withdrawn its route and not yet rebound it (dev-232)")
		// dev-235: on a per-fragment encoder the door's own idle bound is what
		// reports the loss, and it logs a line of its own for it.
		r.expectsWarning("a cmaf-ingest input delivered nothing for the door's idle bound",
			"a per-fragment encoder that goes away closes no connection, so the door's "+
				"sourceIdleTimeout is what notices (dev-235)")
	}
}

// matrixArm is one row of a scenario's table: a transport, the feed shape it
// is exercised with, and whether a loss on that combination is *reported* by
// the transport or has to be starved into.
//
// A transport is usually one row. CMAF-Ingest is two, and that is the first
// thing this matrix found: see matrixOutageArms.
type matrixArm struct {
	name      string
	transport string
	framing   string
	feed      matrixFeed

	// reported says the node learns its source is gone rather than waiting
	// the written-down timeout out. It is a property of the *combination*,
	// not of the transport.
	reported bool

	// idle is the CMAF-Ingest door's sourceIdleTimeout on this arm, and is
	// empty on the three transports that have no such door.
	idle string

	// attempts is the door's attemptsPerMinute where an arm declares one, and
	// zero — no bound — everywhere else. Only the loss scenario reads it, and
	// only the CMAF rows set it: see matrixCMAFAttempts.
	attempts int

	// reportedAfter is how long after the source goes away the loss reaches
	// the branch. Zero is "as fast as a closed connection" — the transport
	// itself said so, in tens of milliseconds. Non-zero is a door-side clock,
	// and the only arm with one is the per-fragment CMAF encoder: its
	// disappearance closes no connection, so nothing announces it and the
	// door's own idle bound is what notices (dev-235).
	reportedAfter time.Duration

	// replayBehind is, on the restart scenario's replay arms, how far behind
	// the end of the first run the restarted encoder's timeline begins (dev-269).
	replayBehind time.Duration

	// rtpRestart is, on the restart scenario's placed RTP arms, where the
	// restarted sender's numbering begins; the first run's is feed.rtp (dev-294).
	rtpRestart *rtpPlacement
}

// matrixRTPSSRC is the SSRC both runs of a placed RTP arm keep, so that the
// sequence jump is the only thing that says the sender restarted.
const matrixRTPSSRC = 0x4C414444

// matrixRTPRestartLoss is the most an RTP arm's ingest edge may count across
// an encoder restart. The cut itself costs a handful — half a PES packet that
// the demuxer finds when the next sender's datagrams arrive — and the defect
// this bounds counted the whole jump in sequence numbers, 19,800 on the placed
// arm that lands ahead, and every datagram of the arm that lands behind (dev-294).
const matrixRTPRestartLoss = 100

// cell is what this arm asks of its sender.
func (a matrixArm) cell() cellShape {
	return cellShape{transport: a.transport, framing: a.framing, placesTimeline: a.replayBehind > 0}
}

// matrixCMAFIdle is the CMAF-Ingest door's own idle bound wherever this matrix
// declares one.
//
// Five seconds, and the number is chosen to be SRT's: gosrt's peer-idle timeout
// is five, so the two doors that have a clock are read against the same figure
// and the wedged scenario's table lines up without arithmetic. It is under the
// schema's 8 s default, which is safe here and would not be in production —
// both of this matrix's CMAF feeders deliver on a 2 s grid, so five seconds is
// two and a half fragments of silence.
const matrixCMAFIdle = 5 * time.Second

// matrixCMAFAttempts is the attempt bound the loss scenario holds its
// CMAF-Ingest arms to, and it is there to catch dev-249 rather than to measure
// the bound.
//
// **An attempt on this door was one HTTP request until dev-249, and a
// per-fragment encoder makes about ninety of them a minute** — two tracks of
// fragments plus a manifest per segment — so a two-track encoder spent its own
// budget on itself and the node ran with one track live and the other refused
// under `attempts`. Twenty is far above what the rule that replaced it charges
// (a source *turning up*: roughly three on the initial connect and three more
// on the reconnect this scenario provokes) and far below what the old one did,
// so the arm passes on this build and goes red within seconds on the one
// before it. The refusal sweep at the end of the arm is what reads the
// verdict: `attempts` is not a reason this lane admits.
const matrixCMAFAttempts = 20

// matrixOutageArms is the table every outage scenario runs, and the CMAF-Ingest
// pair in it is a measurement rather than thoroughness.
//
// **What is reported on CMAF-Ingest depended on the POST shape the encoder
// chose, and the normative shape was the one that lost.** Measured on
// 2026-09-21, the first run of this matrix: a chunked encoder — one
// long-running POST per track, which several deployed encoders do and which
// test/cmafposter imitates — has its POST end when it dies, the reader returns
// at once, and the channel fills in about 15 ms. A per-fragment encoder — one
// object per request, which is what DASH-IF Interface 1 §6.2 item 3 actually
// describes and what ffmpeg's dash muxer sends — has no open request to end,
// so its disappearance was indistinguishable from silence and the channel
// waited the whole written-down lossTimeout out: 10.6 s against a 10 s timeout,
// which is the starvation path to the millisecond.
//
// **dev-235 gave the door a clock, so the pair now measures something else.** Both
// rows are reported, and what differs is *what does the reporting*: the chunked
// row is reported by the transport, at the speed a closed connection is, and
// the per-fragment row by the door's own sourceIdleTimeout, at the bound the
// arm declares. The pair is still two rows for the same reason it always was —
// neither half can regress unseen — and the fact it now records is that the
// door's clock is what makes the normative shape's outage a bounded one rather
// than a starvation.
func matrixOutageArms() []matrixArm {
	return []matrixArm{
		{name: "udp", transport: "udp", feed: defaultMatrixFeed(), reported: false},
		{name: "udp-rtp", transport: "udp", framing: "rtp", feed: defaultMatrixFeed(), reported: false},
		{name: "srt", transport: "srt", feed: defaultMatrixFeed(), reported: true},
		{name: "ertmp", transport: "ertmp", feed: defaultMatrixFeed(), reported: true},
		{name: "cmaf-ingest-chunked", transport: "cmaf-ingest",
			feed: matrixFeed{size: "640x360", rate: 25, chunked: true}, reported: true,
			idle: matrixCMAFIdle.String(), attempts: matrixCMAFAttempts},
		{name: "cmaf-ingest-per-fragment", transport: "cmaf-ingest",
			feed: defaultMatrixFeed(), reported: true,
			idle: matrixCMAFIdle.String(), reportedAfter: matrixCMAFIdle,
			attempts: matrixCMAFAttempts},
	}
}

// TestAnInputThatGoesAwayFillsAndComesBackOnEveryTransport is the user guide's
// "input loss and recovery" (section 3, by hand), measured on all four transports at once.
//
// **The claim, one sentence for every arm:** a channel whose source goes away
// fills without restarting, and serves real media again when it comes back,
// with one filler span opened and one closed.
//
// **The expectation rows**, which are where the transports differ:
//
//	udp         nothing is reported; the fill is the starvation path and lands
//	            at the written-down lossTimeout, quantised by the fill tick
//	srt         the closed connection is reported; the fill is immediate
//	ertmp       the closed connection is reported; the fill is immediate, and
//	            the return re-anchors because an RTMP publisher restarts its
//	            timestamps at zero
//	cmaf-ingest the ended POST is reported; the fill is immediate, and the
//	            return brings the encoder's own timeline with it
func TestAnInputThatGoesAwayFillsAndComesBackOnEveryTransport(t *testing.T) {
	t.Parallel()
	for _, arm := range matrixOutageArms() {
		runCell(t, arm.name, arm.cell(), arm.feed.chunked, occasionalRepeats(t), func(t *testing.T, sender string) {
			transport := arm.transport
			r := startMatrix(t, scenarioSpec{
				Transport: transport, Framing: arm.framing, LossTimeout: "10s", Passphrase: transport == "srt",
				SourceIdleTimeout: arm.idle, AttemptsPerMinute: arm.attempts,
			}, sender)
			r.declareOutageNoise()
			// Bounded here, and required after the return where the fill wrote
			// a position the return owns (dev-913), in every arm and for every
			// sender (dev-2091).
			returnsReason := "the encoder that went away comes back into positions the fill wrote over the outage: " +
				"94 to 278 units in the run that first counted it"
			r.expectsFillerReturnDiscards(boundedByEvents, returnsReason)
			r.expectsTruncationDiscards(boundedByEvents, "the returning encoder's first IDR can land inside the position its predecessor left open: "+
				"50 units on SRT in the run that first counted it")
			if arm.name == "cmaf-ingest-chunked" {
				r.expectsDiscards("timing-reanchor", "a chunked CMAF-Ingest re-anchor has measured past one position: "+
					"147 to 149 units at one re-anchor, against 144 for a position of both tracks (dev-889)")
			}
			r.expectsReanchorDiscards(boundedByEvents, "the feed that returns after the outage is re-anchored, and the units of the new session "+
				"that no Interval can place, ahead of its first IDR or below its boundary, are discarded: "+
				"1 unit an arm, 17 on chunked CMAF-Ingest, in the run that first counted it (dev-645)")
			r.expectsReanchors("ladder", 1, "return after the outage", requiredAtEvents, "the encoder that comes back "+
				"begins a timeline of its own: one re-anchor in every arm of the four archived runs (dev-1674)")
			r.startFeed(arm.feed)
			waitForLive(t, r.Harness, r.tracks()...)
			// Settled before the cut: a cut that lands in the same instant the
			// channel reached LIVE opens its span at the next grid position,
			// and the interval read off the timeline would be the grid's
			// rather than the outage's.
			waitForPublishedHLSPlaylists(t, r.Harness)

			restartKey := `open_origin_channel_restarts_total{channel="ladder"}`
			producedKey := fmt.Sprintf(`open_origin_segments_produced_total{channel="ladder",track=%q}`, r.video)
			restartsBefore, _, _, _ := r.metric(restartKey)

			// --- the cut ---------------------------------------------------
			//
			// The instant is taken before the signal and never after, so every
			// interval measured from it is at least as long as the real one.
			cut := time.Now()
			r.stopFeed()
			decided := waitForFillerDecision(t, r.Harness, cut)
			filled := decided.Sub(cut)
			t.Logf("%s: the source was taken away at %s and the channel decided FILLER %s later, "+
				"against a written-down lossTimeout of %s (a loss on this combination is "+
				"reported: %t)",
				arm.name, cut.Format(time.RFC3339Nano), filled, matrixLossTimeout, arm.reported)

			if arm.reported {
				// The report beats the written-down timeout by the whole of
				// it, and the margin the claim needs is one segment.
				//
				// An arm whose report comes from a door-side clock rather than
				// from a closed connection is allowed that clock and no more.
				// Its window is wider on the *early* side by a whole segment,
				// and that is a measurement rather than slack: the door's bound
				// runs from the last fragment it took, and a per-fragment
				// encoder's own output buffer puts that instant up to one
				// fragment before the cut. On the late side it is a fill tick,
				// because the fill is still decided on the tick.
				floor, allowed := time.Duration(0), matrixReportedBound
				clock := "the transport's own closed connection"
				if arm.reportedAfter > 0 {
					floor = arm.reportedAfter - matrixSegment - matrixReportedBound
					allowed = arm.reportedAfter + matrixFillTick + matrixReportedBound
					clock = "the door's " + arm.reportedAfter.String() + " idle bound"
				}
				if filled < floor || filled > allowed {
					t.Fatalf("%s reports its losses, and this one reached FILLER in %s, outside "+
						"[%s, %s]: what reports this arm's loss is %s",
						arm.name, filled, floor, allowed, clock)
				}
				if margin := matrixLossTimeout - filled; margin < matrixSegment {
					t.Fatalf("%s filled %s after the cut against a %s timeout, a margin of %s and "+
						"less than the %s segment: the reported path is not measurably ahead of "+
						"starvation", transport, filled, matrixLossTimeout, margin, matrixSegment)
				}
				if log := processText(r.node); !strings.Contains(log, "the input went away; rebinding") {
					t.Fatalf("%s reported no loss after its source was taken away:\n%s", transport, log)
				}
			} else {
				// Nothing was reported, so the channel waited its own timeout
				// out. A starvation fill is decided on the tick, so the window
				// is the timeout plus one of those and a second of slack.
				floor := matrixLossTimeout - matrixReportedBound/4
				ceiling := matrixLossTimeout + matrixFillTick + matrixReportedBound
				if filled < floor || filled > ceiling {
					t.Fatalf("%s reports nothing, so its fill is the starvation path and belongs "+
						"in [%s, %s]; it landed at %s", arm.name, floor, ceiling, filled)
				}
				if log := processText(r.node); strings.Contains(log, "the input went away; rebinding") {
					t.Fatalf("%s: nothing should have been reported on this combination and the "+
						"node reported the input going away:\n%s", arm.name, log)
				}
			}

			body, err := r.metrics()
			if err != nil {
				t.Fatalf("scraping during the outage: %v", err)
			}
			if !strings.Contains(string(body), `open_origin_channel_state{channel="ladder",state="FILLER"} 1`) {
				t.Fatalf("%s: the channel is not on filler while its only source is gone:\n%s",
					transport, body)
			}
			if restarts := ParseMetrics(body)[restartKey]; restarts != restartsBefore {
				t.Fatalf("%s: the channel restarted %v times over the outage (was %v): a source "+
					"going away is an outage, not a channel fault", transport, restarts, restartsBefore)
			}

			// --- the return ------------------------------------------------
			//
			// The baseline is re-read here rather than reused from before the
			// cut, because media the node had already taken completes its
			// position inside the outage: a threshold from before it is one
			// the recovery does not have to cross.
			producedBefore, _, _, _ := r.metric(producedKey)
			intervalsBefore := len(recordsOfType(timelineRecords(t, r.Harness), "interval.opened"))
			returned := r.startFeed(arm.feed)
			r.WaitFor(40*time.Second, "the channel back on real media after the source returned",
				func() (bool, string, error) {
					body, err := r.metrics()
					if err != nil {
						return false, string(body), err
					}
					values := ParseMetrics(body)
					live := strings.Contains(string(body),
						`open_origin_channel_state{channel="ladder",state="LIVE"} 1`)
					return live && values[producedKey] > producedBefore,
						fmt.Sprintf("produced=%.0f->%.0f live=%t",
							producedBefore, values[producedKey], live), nil
				})
			recovered := time.Since(returned)

			records := timelineRecords(t, r.Harness)
			opened := recordsOfType(withoutFillerJoins(records), "filler.opened")
			closed := recordsOfType(withoutFillerJoins(records), "filler.closed")
			if len(opened) != 1 || len(closed) != 1 {
				t.Errorf("%s: the outage produced %d filler.opened and %d filler.closed records, "+
					"want one of each: one source went away once and came back once",
					transport, len(opened), len(closed))
			}
			// Live-wins drops only the return's media for a position the fill
			// wrote. A return that re-anchors on a boundary before the fill's
			// next tick owns the position after the fill's last and drops
			// nothing (dev-913). Over 770 archived runs of these arms, sink moved
			// in all 731 where returnLandedInFill reads true and in none of
			// the 39 where it reads false (dev-2075).
			if returnLandedInFill(t, r.Harness, intervalsBefore) {
				r.expectsFillerReturnDiscards(requiredAtEvents, returnsReason)
			} else {
				t.Logf("%s: the return re-anchored on the boundary after the fill's last position, so the fill "+
					"wrote no position it owns and sink is bounded but not required to move", arm.name)
			}
			positions, _, err := mediaPositions(r.Harness, r.video)
			if err != nil {
				t.Fatalf("%s: reading the video playlist after the return: %v", transport, err)
			}
			report, err := ProbeAvailability(t.Context(), r.public, positions)
			requireCompleteAvailability(t, transport+" after the return", positions, report, err)
			// The slate → live seam the return just made is in this window, and
			// it is the one dev-297 overlapped on a feed with B-frames.
			requireOnePositionOfMedia(t, r.Harness, arm.name+" after the return", positions)

			final, err := r.metrics()
			if err != nil {
				t.Fatalf("%s: scraping at the end of the arm: %v", transport, err)
			}
			if restarts := ParseMetrics(final)[restartKey]; restarts != restartsBefore {
				t.Fatalf("%s: the channel restarted %v times across the outage and the return "+
					"(was %v)", transport, restarts, restartsBefore)
			}
			// dev-232, measured on the door that produces it: a branch that has
			// reported a loss withdraws its route while it rebinds, and an
			// encoder retrying inside that window is now told to come back
			// rather than told its publishing point does not exist. Every
			// other arm must have refused nothing at all — an outage with no
			// bounds declared is not a refusal.
			rebind := time.Duration(0)
			if transport == "cmaf-ingest" {
				rebind = theRebindWindowSaysItIsARebind(t, r.Harness, string(final))
			} else if reasons := refusalReasons(string(final)); len(reasons) != 0 {
				t.Fatalf("%s: the door refused under %v over an outage with no bounds declared\n%s",
					arm.name, reasons, final)
			}

			dir := r.persistReport("matrix-loss-"+arm.name, map[string]any{
				"transport": transport, "arm": arm.name, "reported": arm.reported,
				"rebindWindow": rebind.String(),
				"filled":       filled.String(), "lossTimeout": matrixLossTimeout.String(),
				"recovered": recovered.String(), "fillerSpans": len(opened),
			})
			t.Logf("%s: FILLER %s after the cut, LIVE again %s after the source returned, %d span; "+
				"evidence in %s", arm.name, filled, recovered, len(opened), dir)
			r.Close()
		})
	}
}

// TestAWedgedSourceIsEndedByWhicheverClockIsShortestOnEveryTransport is the
// user guide's "a written-down loss timeout" (§6.1), and it is the scenario where
// the four transports differ most.
//
// A killed source is reported on three of them and so never reaches the
// written-down timeout at all. The one outage that timeout could still govern
// is a source that holds its connection open and goes silent — an encoder
// frozen on a full disk or a stalled capture card — and the honest way to
// produce one is SIGSTOP, because a stopped process is exactly that.
//
// **The finding this scenario carried, and what came of it: only SRT had a
// door-side clock, and now three of the four do.** internal/ingest/ertmp.go
// cleared the connection's deadline once the routing pair was known and put
// nothing in its place — no idle timeout, no keepalive, no read deadline — so a
// frozen publisher was indistinguishable from a slow one for as long as its
// process existed, and it held its connection slot the whole time. dev-236
// replaced that deadline rather than dropping it: `listeners.rtmp.idleTimeout`,
// re-armed on every message the branch reads, defaulting to the same five
// seconds gosrt gives the SRT door.
//
// CMAF-Ingest had the only *configurable* clock and it was the wrong one. Since
// dev-237 it is `sourceIdleTimeout` and not `readTimeout`: the latter is a
// deadline on the whole request, measured from the instant it started, so on a
// door where a healthy chunked POST lasts as long as the programme it cut
// healthy encoders on a timer, blamed them for it under `fragment-malformed`,
// and shortened no outage at all. The two CMAF arms here are the knob on and
// the knob off, so that "this door has a clock" and "this field is what
// provides it" are separate measurements.
//
// SRT's listening side has gosrt's five-second PeerIdleTimeout, reset by any
// packet including a keepalive, which a frozen process does not send. UDP is
// left as the one transport with no door to hold a deadline at all.
//
//	udp                                  starvation: the channel's own lossTimeout
//	srt                                  gosrt's 5 s peer-idle timeout, reported
//	ertmp                                the door's own 5 s idleTimeout, reported (dev-236)
//	cmaf-ingest, sourceIdleTimeout 0s    starvation: the door was asked for no
//	                                     patience, and readTimeout 5s on the same
//	                                     arm does not stand in for one
//	cmaf-ingest, sourceIdleTimeout 5s    the door's own idle bound, reported (dev-237)
func TestAWedgedSourceIsEndedByWhicheverClockIsShortest(t *testing.T) {
	t.Parallel()
	// The door-side clock the three reporting arms are measured against. Five
	// seconds three times over: gosrt's default, written out here because the
	// library is the node's dependency and not this test's subject; the RTMP
	// door's own idleTimeout, whose schema default is deliberately that same
	// number (dev-236); and the CMAF door's sourceIdleTimeout set to it so the arms are
	// comparable at a glance.
	const doorClock = matrixCMAFIdle
	for _, arm := range []struct {
		name      string
		transport string
		feed      matrixFeed
		// idle is the CMAF door's sourceIdleTimeout, and readTimeout the
		// whole-request deadline beside it. Empty on the transports with no
		// such door.
		idle        string
		readTimeout string
		// endedBy is the clock expected to end the silence, and reported says
		// whether the node learns of it rather than starving.
		endedBy  time.Duration
		reported bool
		// earlyBy is how far before the freeze this arm's clock may already
		// have started, which is a property of what resets it. SRT's peer-idle
		// timeout is reset by any packet and a transport-stream feed delivers
		// one every 40 ms, so its clock starts at the freeze. The CMAF door's
		// bound is reset by a complete *fragment*, and a frozen encoder was
		// on average half a fragment past its last one — so that arm's window
		// opens a whole fragment earlier, which is a fact about the door's
		// granularity rather than slack.
		earlyBy time.Duration
		// framing is the UDP row's RTP arm; empty is TS.
		framing string
	}{
		{"udp", "udp", defaultMatrixFeed(), "", "", matrixLossTimeout, false, 0, ""},
		{"udp-rtp", "udp", defaultMatrixFeed(), "", "", matrixLossTimeout, false, 0, "rtp"},
		{"srt", "srt", defaultMatrixFeed(), "", "", doorClock, true, 0, ""},
		// The arm this scenario's finding came from, now asserting the fix:
		// the door reaps the frozen publisher on its own idleTimeout and the
		// branch reports the loss, instead of the channel starving into one
		// while the connection slot stays spent (dev-236).
		{"ertmp", "ertmp", defaultMatrixFeed(), "", "", doorClock, true, 0, ""},
		// The knob off, with a readTimeout of five seconds beside it so the arm
		// says both things at once: a door asked for no idle patience starves,
		// and the whole-request deadline that used to be mistaken for one does
		// not stand in for it. See theWholeRequestDeadlineIsNotAnIdleBound.
		{"cmaf-ingest-no-idle-bound", "cmaf-ingest",
			matrixFeed{size: "640x360", rate: 25, chunked: true}, "0s", "5s",
			matrixLossTimeout, false, 0, ""},
		// The knob on: the arm the readTimeout one was written to be, and was
		// not until dev-237. See theIdleBoundEndedTheOutageAndNamedItself.
		{"cmaf-ingest-idle-bound", "cmaf-ingest",
			matrixFeed{size: "640x360", rate: 25, chunked: true}, doorClock.String(), "0s",
			doorClock, true, matrixSegment, ""},
	} {
		runCell(t, arm.name, cellShape{transport: arm.transport, framing: arm.framing}, arm.feed.chunked, 1, func(t *testing.T, sender string) {
			r := startMatrix(t, scenarioSpec{Transport: arm.transport, Framing: arm.framing, LossTimeout: "10s",
				ReadTimeout: arm.readTimeout, SourceIdleTimeout: arm.idle,
				Passphrase: arm.transport == "srt"}, sender)
			// Permissions rather than predictions: the freeze stops the source
			// mid-stream and the session ends with whatever the demuxer had of
			// the last PES packet.
			r.expectsDiscards("ingest-demux",
				"the freeze stops the source mid-stream and the session ends where it stands")
			r.expectsWarning("a transport packet on this input could not be demuxed",
				"the same half a PES packet, announced once per branch")
			if arm.reported {
				r.expectsWarning("the input went away; rebinding",
					"the clock that ends this arm's silence is the transport's or the door's, and "+
						"the branch reports it: that instant is what the arm measures")
			}
			if arm.transport == "ertmp" {
				// The line this arm's whole subject produces: the door letting
				// go of a publisher that stopped sending, named as a reaping so
				// that an operator can tell it from a client that hung up and
				// from one refused for a fault of its own (dev-236).
				r.expectsWarning("the rtmp door reaped a publisher that delivered nothing",
					"the door's own idleTimeout ending a frozen publisher, which is what "+
						"this arm measures")
			}
			if arm.transport == "cmaf-ingest" {
				// Two different refusals on this door, and the arm declares
				// whichever it has earned: the rebind window's 503 (dev-232) when
				// the loss is reported, and the door ending its own request
				// when either of its two deadlines expires — reason=idle
				// since dev-237, which is what the two helpers below assert
				// rather than merely permit.
				r.expectsWarning("a cmaf-ingest request was refused",
					"either the rebind window's 503 (dev-232) or the door ending its own request "+
						"when one of its deadlines expired (dev-237)")
				r.expectsWarning("a cmaf-ingest input delivered nothing for the door's idle bound",
					"on the arm that declares one, these are the door's idle lines: one per track "+
						"that passes the bound while another is still inside it, then the one "+
						"reporting the wedged encoder gone — the measurement itself (dev-235, dev-1271)")
			}

			r.startFeed(arm.feed)
			waitForLive(t, r.Harness, r.tracks()...)
			waitForPublishedHLSPlaylists(t, r.Harness)
			restartKey := `open_origin_channel_restarts_total{channel="ladder"}`
			restartsBefore, _, _, _ := r.metric(restartKey)

			frozen := pauseProcess(t, r.feed)
			decided := waitForFillerDecision(t, r.Harness, frozen)
			fill := decided.Sub(frozen)
			_, reported := firstNodeLineAfter(t, r.Harness, "the input went away; rebinding", frozen)
			t.Logf("%s: the source was frozen at %s and the channel decided FILLER %s later; the "+
				"node reported the source gone: %t (expected clock: %s)",
				arm.name, frozen.Format(time.RFC3339Nano), fill, reported, arm.endedBy)

			// Whichever clock won, a frozen source is not a closed connection:
			// nothing can be reported at the instant of the freeze, so a fill
			// inside the reported bound would mean the process died rather
			// than stopped.
			if fill < matrixReportedBound {
				t.Fatalf("%s: a frozen source reached FILLER in %s, inside the %s a *reported* "+
					"loss takes: the connection was closed, not silent", arm.name, fill,
					matrixReportedBound)
			}
			floor, ceiling := arm.endedBy-matrixReportedBound-arm.earlyBy,
				arm.endedBy+matrixReportedBound
			if !arm.reported {
				// A starvation fill is decided on the fill tick, so its window
				// is a tick wider on the late side. It is also wider on the
				// *early* side, and that is a measurement rather than slack:
				// the channel's clock runs from the last unit it placed, and
				// the encoder's own output buffer means that instant precedes
				// the freeze. Measured on 2026-09-21: 10.36 s over UDP, 9.37 s
				// over eRTMP and 9.33 s over CMAF-Ingest, all against a 10 s
				// timeout — so the doors, which deliver framed access units,
				// run about two thirds of a second ahead of the datagram arm.
				floor = arm.endedBy - 2*matrixReportedBound
				ceiling = arm.endedBy + matrixFillTick + matrixReportedBound
			}
			if arm.earlyBy > 0 {
				// A door clock that runs from the last *fragment* reports a
				// fragment's worth of silence before a channel counting from
				// the last unit would, and the fill still lands on the tick.
				ceiling += matrixFillTick
			}
			if fill < floor || fill > ceiling {
				t.Fatalf("%s: a frozen source filled after %s, outside [%s, %s]: the claim is that "+
					"%s is the shortest clock on this combination", arm.name, fill, floor, ceiling,
					arm.endedBy)
			}
			if reported != arm.reported {
				t.Fatalf("%s: the node reported the source gone: %t, want %t — on this combination "+
					"the clock that ends the silence is %s", arm.name, reported, arm.reported, arm.endedBy)
			}

			// The door is not involved on any arm that is not its own: a
			// silent peer is not a connection attempt, so nothing is refused
			// and no bound is approached.
			body, err := r.metrics()
			if err != nil {
				t.Fatalf("%s: scraping during the freeze: %v", arm.name, err)
			}
			for _, reason := range refusalReasons(string(body)) {
				switch reason {
				case "rebinding":
					// dev-232's rebind window, on the arms whose loss is reported.
					// It is rare now that a request arriving in that window is
					// held rather than refused, and it is still legitimate: a
					// rebind slower than the door's patience earns it.
				case "idle":
					// A door letting go of a source that stopped sending: the
					// eRTMP door's own idleTimeout reaping a wedged publisher
					// (dev-236), or this door's sourceIdleTimeout expiring (dev-237).
					// It is the arm's whole subject wherever one of those is
					// configured, and a finding anywhere else.
					if arm.transport != "ertmp" && (arm.idle == "" || arm.idle == "0s") {
						t.Errorf("%s: the door reported an input idle with no idle clock "+
							"configured\n%s", arm.name, body)
					}
				case "request-deadline":
					// listeners.readTimeout ending a whole request, which is
					// not a loss and not the encoder's fault (dev-237). Only the
					// arm that declares a readTimeout may produce it.
					if arm.readTimeout == "" || arm.readTimeout == "0s" {
						t.Errorf("%s: the door ended a request on a whole-request deadline with no "+
							"readTimeout configured\n%s", arm.name, body)
					}
				case "fragment-malformed":
					t.Errorf("%s: the door refused a fragment as malformed over a source that was "+
						"merely silent — a receiver-side deadline has a reason of its own since "+
						"dev-237, and this is the label a genuinely bad fragment earns\n%s",
						arm.name, body)
				default:
					t.Errorf("%s: the door refused under %q while the source was merely silent\n%s",
						arm.name, reason, body)
				}
			}
			if restarts := ParseMetrics(body)[restartKey]; restarts != restartsBefore {
				t.Fatalf("%s: the channel restarted %v times over a wedged source (was %v)",
					arm.name, restarts, restartsBefore)
			}
			switch arm.name {
			case "cmaf-ingest-idle-bound":
				theIdleBoundEndedTheOutageAndNamedItself(t, r, doorClock, fill)
			case "cmaf-ingest-no-idle-bound":
				theWholeRequestDeadlineIsNotAnIdleBound(t, r, fill)
			}
			killFrozenProcess(t, r.feed)
			dir := r.persistReport("matrix-wedged-"+arm.name, map[string]any{
				"transport": arm.transport, "arm": arm.name, "filled": fill.String(),
				"expectedClock": arm.endedBy.String(), "reported": reported,
				"lossTimeout": matrixLossTimeout.String(), "readTimeout": arm.readTimeout,
				"sourceIdleTimeout": arm.idle,
			})
			t.Logf("%s: frozen source filled after %s (clock %s, reported %t); evidence in %s",
				arm.name, fill, arm.endedBy, reported, dir)
			r.Close()
		})
	}
}

// TestAnEncoderThatRestartsIsAbsorbedWithoutRestartingTheChannel is the
// user guide's "encoder restart" (section 3, by hand), on every transport.
//
// **The claim:** an encoder that stops and starts again costs the channel one
// outage and no restart, and the channel serves its media again on the other
// side, with every position it advertises fetchable.
//
// The mechanism differs and the scenario records which side of it each
// transport is on: a UDP or SRT sender that restarts hands the node a fresh
// timeline just as an eRTMP publisher does, so all four re-anchor here —
// what changes is only whether the outage in between was reported.
func TestAnEncoderThatRestartsIsAbsorbedWithoutRestartingTheChannel(t *testing.T) {
	t.Parallel()
	arms := matrixOutageArms()
	// The replay arms are dev-269's shape, placed rather than sampled: the
	// restarted encoder begins a fixed distance behind where the first run
	// ended, whatever the run's length, so its units step back by less than
	// the drift tolerance — an encoder restarted less than the tolerance into
	// its run. Before dev-269 that step read as a continuation and the replay was
	// placed on the anchor it abandoned: refused for a settled position on
	// UDP, dropped behind the fill on SRT, with no discontinuity either way.
	//
	// The distance is per transport because what counts is the step from the
	// last unit the node *received*, and an SRT caller stopped with SIGINT
	// never delivers the last 0.55 to 0.62 s of its run (measured: the replay
	// begun 0.5 s behind out_time stepped 0.12 s *forward* of the last unit
	// placed). 1.2 s behind is a 0.6 s step back on SRT; UDP's relay delivers
	// the whole run, so 0.5 s behind is a 0.5 s step there, in either framing.
	for transport, behind := range map[string]time.Duration{
		"udp": 500 * time.Millisecond, "udp-rtp": 500 * time.Millisecond, "srt": 1200 * time.Millisecond,
	} {
		for _, arm := range matrixOutageArms() {
			if arm.name == transport {
				arm.name += "-replay-inside-tolerance"
				arm.replayBehind = behind
				arms = append(arms, arm)
			}
		}
	}
	// The RTP arms whose numbering is placed rather than sampled (dev-294). A
	// restarted RTP sender begins at a new sequence number, and a reader that
	// follows sequence numbers has to recognise the new sender rather than
	// read the jump as reordering or loss: before dev-294 a new number behind the
	// old one had every datagram dropped as late until it caught up, and one
	// ahead counted the jump as loss. Both runs keep one SSRC, so what
	// recognises the new sender here is the jump alone and not the SSRC
	// shortcut the unplaced arm above takes, whose sender picks a new one.
	for name, restart := range map[string]uint16{"behind": 10000, "ahead": 60000} {
		for _, arm := range matrixOutageArms() {
			if arm.name == "udp-rtp" {
				arm.name += "-sequence-" + name
				arm.feed.rtp = &rtpPlacement{ssrc: matrixRTPSSRC, sequence: 40000}
				arm.rtpRestart = &rtpPlacement{ssrc: matrixRTPSSRC, sequence: restart}
				arms = append(arms, arm)
			}
		}
	}
	// Both CMAF rows, though the difference the pair exists to measure —
	// whether the outage is reported — is the loss scenario's: the chunked row
	// is the suite's own poster replaying one capture, so the per-fragment row
	// is the only one on which an encoder on the sender axis restarts, and a
	// restart with B-frames reaches CMAF-Ingest nowhere else (dev-297).
	for _, arm := range arms {
		runCell(t, arm.name, arm.cell(), arm.feed.chunked, occasionalRepeats(t), func(t *testing.T, sender string) {
			r := startMatrix(t, scenarioSpec{Transport: arm.transport, Framing: arm.framing, LossTimeout: "10s",
				Passphrase: arm.transport == "srt"}, sender)
			r.declareOutageNoise()
			returnsReason := "a restart the transport reports goes to filler, and the restarted encoder's media for " +
				"the filled positions is dropped: 144 to 278 units in the run that first counted it"
			// Required where the fill wrote a position the return owns, read off
			// the node's log after the return (below, dev-913), in every reported
			// arm and for every sender (dev-2091).
			if r.reported() {
				// On SRT and CMAF-Ingest the restart can land past the filled
				// positions.
				r.expectsFillerReturnDiscards(boundedByEvents, returnsReason)
			}
			r.expectsTruncationDiscards(boundedByEvents, "the restarted encoder's first IDR can land inside the position its predecessor left open: "+
				"50 to 148 units in the run that first counted it")
			r.expectsDiscards("packager", "a restart's cut has measured past one position: a per-fragment "+
				"CMAF-Ingest restart with B-frames cut 98 units of audio against 94 at one re-anchor, and "+
				"gstreamer's 145 against 144 (dev-889)")
			if arm.name == "cmaf-ingest-chunked" {
				r.expectsDiscards("timing-reanchor", "a chunked CMAF-Ingest re-anchor has measured past one position: "+
					"147 to 149 units at one re-anchor, against 144 for a position of both tracks (dev-889)")
			}
			if arm.name == "cmaf-ingest-per-fragment" {
				// The restarted audio arrives ahead of its video and takes a map
				// of its own on the Interval's offset (dev-233), so its media 0 lands
				// as far after the first run's as its first fragment arrived
				// after the first run's. Inside d, with the first run past its
				// first boundary, its head is for the position before the one the
				// track holds open, and the packager refuses it (dev-869): 2 of about
				// 190 archived runs, both under contention, returning 1.97 s after (dev-2432).
				r.expectsWarning(settledRefusalWarning, "a restarted per-fragment encoder whose audio returns "+
					"less than d after the first run's lands its head in a settled position (dev-2432)")
			}
			r.expectsReanchorDiscards(boundedByEvents, "the restart is re-anchored, and the units of the new session that no Interval can place, "+
				"ahead of its first IDR or below its boundary, are discarded: 1 to 5 units an arm, 18 on "+
				"chunked CMAF-Ingest, in the run that first counted it (dev-645)")
			r.expectsReanchors("ladder", 1, "encoder restart", requiredAtEvents, "the restarted encoder begins a "+
				"timeline of its own: one re-anchor in every arm of the four archived runs (dev-1674)")
			r.startFeed(arm.feed)
			waitForLive(t, r.Harness, r.tracks()...)
			live := time.Now()
			waitForPublishedHLSPlaylists(t, r.Harness)
			// The feed runs longer than the channel's drift tolerance (half a
			// segment) before it is restarted, and that is controlled rather
			// than sampled (dev-253). ffmpeg restarts on the timestamps it began
			// on, so the step back is the length of the run; a run shorter than
			// the tolerance is a step no different from a continuation, the
			// replay is placed on the old anchor and dropped behind the fill,
			// and no discontinuity is published — measured on the SRT arm, whose
			// bring-up sometimes left 0.1 s between LIVE and the restart. That
			// shape is a finding of its own; this scenario is the restart the
			// header describes, which re-anchors.
			time.Sleep(time.Until(live.Add(1500 * time.Millisecond)))

			restartKey := `open_origin_channel_restarts_total{channel="ladder"}`
			producedKey := fmt.Sprintf(`open_origin_segments_produced_total{channel="ladder",track=%q}`, r.video)
			restartsBefore, _, _, _ := r.metric(restartKey)
			beforeAttribute, beforeMPD := publishedGrid(t, r.Harness, arm.name+" before the restart")

			// The restart, as short as the rig can make it: the encoder is
			// killed and started again at once, which is what an operator
			// bouncing an encoder does and is short enough that the return is
			// not the long-outage path (dev-233).
			stopped := time.Now()
			first := r.feed
			r.stopFeed()
			producedBefore, _, _, _ := r.metric(producedKey)
			intervalsBefore := len(recordsOfType(timelineRecords(t, r.Harness), "interval.opened"))
			feed := arm.feed
			if arm.rtpRestart != nil {
				feed.rtp = arm.rtpRestart
			}
			droppedKey := `open_origin_dropped_units_total{channel="ladder",edge="ingest-demux",track=""}`
			droppedBefore, _, _, _ := r.metric(droppedKey)
			if arm.replayBehind > 0 {
				ran := lastOutTime(t, processText(first))
				feed.offset = ran - arm.replayBehind
				t.Logf("%s: the first run ended %s into its timeline; the restart begins %s behind that",
					arm.name, ran, arm.replayBehind)
			}
			r.startFeed(feed)
			r.WaitFor(60*time.Second, "the channel back on real media after the encoder restarted",
				func() (bool, string, error) {
					body, err := r.metrics()
					if err != nil {
						return false, string(body), err
					}
					values := ParseMetrics(body)
					live := strings.Contains(string(body),
						`open_origin_channel_state{channel="ladder",state="LIVE"} 1`)
					return live && values[producedKey] > producedBefore,
						fmt.Sprintf("produced=%.0f->%.0f live=%t",
							producedBefore, values[producedKey], live), nil
				})
			recovered := time.Since(stopped)
			// Every archived eRTMP run moved sink while the paced stage held
			// the lost session's tail. Released on time (dev-889), a B-frame
			// sender's last frames can reach the position after the loss's,
			// the fill writes nothing the return then anchors in, and sink
			// stays 0 (3 of 3 ffmpeg-bframes runs on dev-928). Live-wins drops
			// only the return's media for a position the fill wrote, so the
			// move is required exactly there, as in the go-away lane. Over 160
			// archived eRTMP runs, sink moved in all 135 where returnLandedInFill
			// reads true; of the 25 where it reads false, 24 stayed at 0 and one
			// moved a single audio unit that landed early (dev-2075). The eRTMP
			// count is the original evidence: dev-2091's sweep of 481 archived
			// restart runs found none of the SRT, chunked CMAF and non-ffmpeg
			// runs where it reads true with sink at 0. A per-fragment CMAF-Ingest
			// encoder closes no connection, so a restart this short does
			// re-anchor before the door's idle bound fires, which is the
			// schema's 8 s since this lane writes no SourceIdleTimeout: no
			// fill, no return from it, and nothing for the predicate to read
			// (4 of 4 runs of each ffmpeg sender, dev-2091).
			noFill := arm.name == "cmaf-ingest-per-fragment" &&
				len(recordsOfType(withoutFillerJoins(timelineRecords(t, r.Harness)), "filler.closed")) == 0
			if noFill {
				t.Logf("%s: the restart re-anchored before the door's idle bound, so the channel never filled and "+
					"sink is bounded but not required to move", arm.name)
			} else if r.reported() {
				if returnLandedInFill(t, r.Harness, intervalsBefore) {
					r.expectsFillerReturnDiscards(requiredAtEvents, returnsReason)
				} else {
					t.Logf("%s: the restart re-anchored on the boundary after the fill's last position, so the fill "+
						"wrote no position it owns and sink is bounded but not required to move", arm.name)
				}
			}
			if r.framing == "rtp" {
				after, exported := ParseMetrics(mustScrape(t, r.Harness))[droppedKey]
				if !exported {
					// A transport edge's one series is always exported; a
					// missing key is this reader out of step with the label
					// set (dev-768), and would read as nothing dropped.
					t.Fatalf("%s: no %s in the scrape", arm.name, droppedKey)
				}
				dropped := after - droppedBefore
				t.Logf("%s: the ingest edge counted %.0f dropped across the restart", arm.name, dropped)
				if dropped > matrixRTPRestartLoss {
					t.Errorf("%s: the ingest edge counted %.0f units dropped across an encoder restart, "+
						"and the cut itself costs a handful: the reorder window read the restarted "+
						"sender's new numbering as loss (dev-294)", arm.name, dropped)
				}
			}

			// The grid did not move. This is the assertion that separates
			// "the channel absorbed a new timeline" from "the channel started
			// again": a restart of the *channel* would re-derive the grid,
			// and TIME-1 says it may not.
			afterAttribute, afterMPD := publishedGrid(t, r.Harness, arm.name+" after the restart")
			if afterAttribute != beforeAttribute {
				t.Fatalf("%s: availabilityStartTime is %s after the encoder restart and was %s "+
					"before it; an encoder restart moved the grid (TIME-1)\nbefore:\n%s\nafter:\n%s",
					arm.name, afterAttribute, beforeAttribute, beforeMPD, afterMPD)
			}
			if restarts := ParseMetrics(mustScrape(t, r.Harness))[restartKey]; restarts != restartsBefore {
				t.Fatalf("%s: the channel restarted %v times over an encoder restart (was %v): "+
					"absorbing a new timeline is not a channel fault", arm.name, restarts, restartsBefore)
			}
			// The playlist is read until it carries the boundary, for up to three
			// segments: a re-anchor is decided when the replay arrives and
			// published with the first position it completes, and on a loaded
			// machine the recovery condition above can be met before that —
			// measured once in a full suite, 0.66 s after the restart, with the
			// new Interval already open and not yet in the playlist.
			var positions []Position
			var playlist string
			for deadline := time.Now().Add(6 * time.Second); ; time.Sleep(200 * time.Millisecond) {
				var err error
				positions, playlist, err = mediaPositions(r.Harness, r.video)
				if err != nil {
					t.Fatalf("%s: reading the playlist after the restart: %v", arm.name, err)
				}
				if strings.Contains(playlist, "#EXT-X-DISCONTINUITY") || time.Now().After(deadline) {
					break
				}
			}
			report, err := ProbeAvailability(t.Context(), r.public, positions)
			requireCompleteAvailability(t, arm.name+" after the encoder restart", positions, report, err)
			requireOnePositionOfMedia(t, r.Harness, arm.name+" after the encoder restart", positions)
			discontinuities := strings.Count(playlist, "#EXT-X-DISCONTINUITY")
			// Asserted rather than logged since dev-253: the UDP arm published none in
			// every run measured, because the feed is restarted about two seconds
			// in and ffmpeg replays the timestamps it began on, which fitted
			// inside the margin anomalous allowed behind arrival. The replay was
			// placed on the abandoned anchor — refused as a position already
			// settled when the run had crossed a boundary, appended into the open
			// position when it had not — so the WARN was the visible half of a
			// defect every run carried, and where the restart landed only decided
			// which half showed.
			if discontinuities == 0 {
				t.Errorf("%s: the encoder restarted and the playlist carries no EXT-X-DISCONTINUITY; "+
					"a restarted timeline was placed on the anchor it abandoned\n%s", arm.name, playlist)
			}

			dir := r.persistReport("matrix-encoder-restart-"+arm.name, map[string]any{
				"transport": arm.transport, "arm": arm.name, "recovered": recovered.String(),
				"discontinuities": discontinuities, "availabilityStartTime": afterAttribute,
			})
			t.Logf("%s: the encoder restarted and the channel was serving real media again %s "+
				"later, with the grid unmoved (%s) and %d discontinuity in the window; evidence in %s",
				arm.name, recovered, afterAttribute, discontinuities, dir)
			r.Close()
		})
	}
}

// requireOnePositionOfMedia holds every video position a playlist lists to
// one position of media (dev-271): its samples decode across no more than d plus
// a frame, and they end at the next position's first decode time: not after
// it, which is media presented twice, and not before it, which is a decode gap
// no playlist states (dev-327: a tail cut mid-reorder ended one to three frames
// short of the next IDR, padded or not).
//
// The wholeness assertions check that a position is not short. This is the
// other side: a restarted encoder anchored into the position its predecessor's
// tail was still open in, and the packager appended the new GOP behind the old
// frames, so the seam position held 74 frames under EXTINF:2.000 and its last
// 0.92 s was presented again by the position after it. d is read off the
// segment itself — TIME-3 makes a video segment's tfdt d·N — so the check
// needs nothing the playlist does not already name.
//
// It also logs each position's lead — how far before d·N its first sample
// decodes. Since dev-304 that is zero on every feed, B-frames or not (TIME-3); a
// feed with B-frames used to read its reorder depth here (dev-297).
func requireOnePositionOfMedia(t *testing.T, h *Harness, label string, positions []Position) {
	t.Helper()

	type span struct{ first, end, frame uint64 }
	spans := map[int64]span{}
	leads := map[uint64][]int64{}
	frame := uint64(0)
	for _, position := range positions {
		if position.Gap || position.Number <= 0 {
			continue
		}
		body, ok := fetchSegment(t, h, position.URI)
		if !ok {
			continue
		}
		parsed, err := mp4.DecodeFile(bytes.NewReader(body))
		if err != nil || len(parsed.Segments) != 1 {
			t.Fatalf("%s: position %d does not parse as one segment: %v", label, position.Number, err)
		}
		var samples []mp4.FullSample
		for _, fragment := range parsed.Segments[0].Fragments {
			got, err := fragment.GetFullSamples(nil)
			if err != nil {
				t.Fatalf("%s: position %d: reading its samples: %v", label, position.Number, err)
			}
			samples = append(samples, got...)
		}
		if len(samples) == 0 {
			continue
		}
		first, last := samples[0], samples[len(samples)-1]
		spans[position.Number] = span{first.DecodeTime, last.DecodeTime + uint64(last.Dur), uint64(first.Dur)}
		// d·N less the first decode time, exact while the lead is under N
		// ticks, which it always is: it is under d.
		n := uint64(position.Number)
		lead := (n - first.DecodeTime%n) % n
		leads[lead] = append(leads[lead], position.Number)
		frame = uint64(first.Dur)

		d := first.DecodeTime / uint64(position.Number)
		if held := last.DecodeTime + uint64(last.Dur) - first.DecodeTime; held > d+uint64(first.Dur) {
			t.Errorf("%s: position %d holds %d samples spanning %d ticks, more than one position "+
				"(%d ticks) and a frame: media placed twice at a seam (dev-271)",
				label, position.Number, len(samples), held, d)
		}
	}
	t.Logf("%s: positions by the ticks their first sample decodes before d·N, a frame being %d: %v",
		label, frame, leads)
	for number, this := range spans {
		next, listed := spans[number+1]
		if listed && this.end > next.first+this.frame/2 {
			t.Errorf("%s: position %d decodes to %d, past position %d's first sample at %d: "+
				"%d ticks of media are presented twice (dev-271)",
				label, number, this.end, number+1, next.first, this.end-next.first)
		}
		if listed && this.end+this.frame/2 < next.first {
			t.Errorf("%s: position %d decodes to %d, short of position %d's first sample at %d: "+
				"a %d-tick decode gap between two listed positions (dev-327)",
				label, number, this.end, number+1, next.first, next.first-this.end)
		}
	}
}

// lastOutTime is the last out_time_us an ffmpeg -progress log reported, which
// for a feed stopped with SIGINT is its final block: how far into its own
// timeline the run got.
func lastOutTime(t *testing.T, log string) time.Duration {
	t.Helper()
	at := strings.LastIndex(log, "out_time_us=")
	if at < 0 {
		t.Fatalf("the stopped feed reported no out_time_us:\n%s", log)
	}
	field := log[at+len("out_time_us="):]
	if end := strings.IndexByte(field, '\n'); end >= 0 {
		field = field[:end]
	}
	micros, err := strconv.ParseInt(strings.TrimSpace(field), 10, 64)
	if err != nil {
		t.Fatalf("the stopped feed's out_time_us %q: %v", field, err)
	}
	return time.Duration(micros) * time.Microsecond
}

// TestANodeRestartRepublishesTheSameGridOnEveryTransport is the user guide's
// "packager restart" (section 3, by hand), which until now had been measured over UDP alone —
// and UDP is the transport where it asks the least.
//
// **The claim:** a node that is stopped and started again republishes the same
// grid and serves the channel again.
//
// **Why a door makes it a different question.** A UDP sender does not know the
// node went away: it keeps sending, and the datagrams that land during the gap
// are simply lost. On all three doors the node *is* the peer — the connection
// dies with it, the encoder sees the far side close, and coming back requires
// the encoder to reconnect into a door that has only just bound. So this
// scenario measures what an operator actually cares about on a contribution
// node: how long after a restart the channel is serving again once the encoder
// has reconnected, and whether the grid the player was using survived it.
//
// Each arm runs twice: as a restart, and as a takeover (ADR-0017, dev-2264), where
// serve --takeover starts beside the running node on a spill directory and the
// running node hands over and exits. The takeover is graded on the two udp
// arms, TS and RTP, where the feed runs on through it: no position a gap and no
// EXT-X-DISCONTINUITY (dev-2794). On a door the encoder's connection ends at the
// seal and it reconnects to the taker, a restart for that encoder (ADR-0017),
// whose gaps and discontinuities are recorded.
func TestANodeRestartRepublishesTheSameGridOnEveryTransport(t *testing.T) {
	t.Parallel()
	for _, takeover := range []bool{false, true} {
		for _, arm := range matrixOutageArms() {
			if arm.name == "cmaf-ingest-per-fragment" {
				continue // One CMAF row, for the encoder-restart scenario's reason.
			}
			name, how := arm.name, "restart"
			if takeover {
				name, how = arm.name+"-takeover", "takeover"
			}
			runCell(t, name, arm.cell(), arm.feed.chunked, 1, func(t *testing.T, sender string) {
				nodeRestartRepublishesTheSameGrid(t, arm, sender, how)
			})
		}
	}
}

func nodeRestartRepublishesTheSameGrid(t *testing.T, arm matrixArm, sender, how string) {
	takeover := how == "takeover"
	r := startMatrix(t, scenarioSpec{Transport: arm.transport, Framing: arm.framing, LossTimeout: "10s",
		Passphrase: arm.transport == "srt", SegDir: takeover}, sender)
	if arm.transport == "cmaf-ingest" {
		// Declared ahead of declareOutageNoise's dev-232 line, which the
		// same WARN would match first: the sweep takes the first match.
		r.expectsWarning("reason=fragment-malformed",
			"the node's graceful stop closes the encoder's in-flight POST inside a fragment, "+
				"or the encoder cuts it between Drain and CloseIngest, and the door refuses "+
				"that fragment-malformed (dev-1958, dev-1790; dev-1960)")
	}
	r.declareOutageNoise()
	r.expectsTruncationDiscards(anyAmount, "the encoder is taken away with the node wherever the stream is, "+
		"and the one that reconnects can open on an IDR inside the position the old one left open")
	r.startFeed(arm.feed)
	waitForLive(t, r.Harness, r.tracks()...)
	waitForPublishedHLSPlaylists(t, r.Harness)
	beforeAttribute, beforeMPD := publishedGrid(t, r.Harness, arm.name+" before the node restart")

	// The node goes down and comes back. On a door the encoder's
	// connection dies with it, so the feed is restarted too — which is
	// the scenario, not a workaround: an encoder whose receiver
	// restarted has to reconnect, and a lane that pretended otherwise
	// would be measuring UDP's indifference on every transport.
	stopped := time.Now()
	if takeover {
		r.takeOverNode()
		if arm.transport != "udp" {
			r.stopFeed()
			r.startFeed(arm.feed)
		}
	} else {
		r.stopNode(os.Interrupt)
		if arm.transport != "udp" {
			r.stopFeed()
		}
		r.restartNode()
		if arm.transport != "udp" {
			r.startFeed(arm.feed)
		}
	}
	waitForLive(t, r.Harness, r.tracks()...)
	recovered := time.Since(stopped)

	afterAttribute, afterMPD := publishedGrid(t, r.Harness, arm.name+" after the node restart")
	if afterAttribute != beforeAttribute {
		t.Fatalf("%s: availabilityStartTime is %s after the node restart and was %s before "+
			"it; the grid origin moved across a restart (TIME-1)\nbefore:\n%s\nafter:\n%s",
			arm.name, afterAttribute, beforeAttribute, beforeMPD, afterMPD)
	}
	if afterAttribute != epochGridAvailabilityStartTime {
		t.Fatalf("%s: availabilityStartTime is %s, want the epoch literal %s\n%s",
			arm.name, afterAttribute, epochGridAvailabilityStartTime, afterMPD)
	}

	// And the channel serves again: every position the playlist
	// advertises after the restart is fetchable.
	var positions []Position
	var listed string
	r.WaitFor(40*time.Second, "positions that serve after the node restart",
		func() (bool, string, error) {
			found, playlist, err := mediaPositions(r.Harness, r.video)
			if err != nil || len(found) == 0 {
				return false, playlist, err
			}
			probe, probeErr := ProbeAvailability(t.Context(), r.public, found)
			if probeErr != nil || probe.Plain404 != 0 || len(probe.Unexpected) != 0 {
				return false, fmt.Sprintf("probe=%+v\n%s", probe, playlist), probeErr
			}
			positions, listed = found, playlist
			return true, "serving", nil
		})

	gapped := gapNumbers(positions)
	marks := strings.Count(listed, "#EXT-X-DISCONTINUITY\n")
	if takeover && arm.transport == "udp" {
		if len(gapped) != 0 {
			t.Errorf("%s: positions %v are gaps after the takeover; the feed ran on through it and "+
				"the taker read on from the running node's seal, so none is lost (dev-2264, dev-2794)\n%s",
				arm.name, gapped, listed)
		}
		if marks != 0 {
			t.Errorf("%s: the playlist lists %d EXT-X-DISCONTINUITY after the takeover; the taker carries on "+
				"the running node's Interval (OUT-8, dev-2794)\n%s", arm.name, marks, listed)
		}
	}
	dir := r.persistReport("matrix-node-"+how+"-"+arm.name, map[string]any{
		"transport": arm.transport, "arm": arm.name, "recovered": recovered.String(),
		"availabilityStartTime": afterAttribute, "positions": len(positions), "gaps": gapped,
		"discontinuities": marks,
	})
	t.Logf("%s: the node's %s left the channel LIVE again %s later on the same "+
		"grid (%s), serving %d positions, gaps %v, %d EXT-X-DISCONTINUITY; evidence in %s",
		arm.name, how, recovered, afterAttribute, len(positions), gapped, marks, dir)
	r.Close()
}

// mustScrape is one /metrics read that fails the test rather than returning an
// error, for the assertions that are a single comparison and would otherwise
// spend three lines on a scrape that has never failed at that point in a run.
func mustScrape(t *testing.T, h *Harness) []byte {
	t.Helper()
	body, err := h.metrics()
	if err != nil {
		t.Fatalf("scraping /metrics: %v", err)
	}
	return body
}

// theIdleBoundEndedTheOutageAndNamedItself is the wedged scenario's second
// measurement, and it is the one the readTimeout arm was written to make and
// could not.
//
// **The history matters, because this helper replaces an arm that recorded a
// defect.** `cmafIngest.readTimeout` was the only door-side patience with a
// silent encoder any of the four transports offered, so the original arm set it
// to five seconds against a ten-second lossTimeout expecting the door to end
// the outage at five. It did not, in three measured ways (dev-237): it is handed
// to http.Server.ReadTimeout and so measured from the instant the request
// *starts* — the POST began at 15:55:00.579 and was cut at 15:55:05.581, which
// is 5.002 s later and 3.5 s after the encoder froze, where an idle deadline
// would have fired at 07.07; the cut was recorded as
// `reason=fragment-malformed status=400` with the detail "reading a box header:
// ... i/o timeout", which is the reason and the counter a genuinely bad
// fragment earns; and it was not a reported loss, so the channel still reached
// FILLER by starvation at 11.398 and the knob bought the outage nothing.
//
// What `sourceIdleTimeout` has to do instead is all three of those the right
// way round, and this asserts each of them:
//
//   - **The door names its own clock.** The refusal counter moves under
//     `reason="idle"`, and `fragment-malformed` must not appear at all: a
//     receiver-side deadline and a bad fragment are now different lines and
//     different counters. The counter and not the `reason=idle` log line,
//     because the door's lines are rate-limited per reason and route (dev-1153)
//     and the counter carries every refusal: when the watchdog's own idle line
//     has just spoken for the same route, the 408's line is folded into it
//     (dev-1276).
//   - **It is reported as a loss.** "the input went away; rebinding" follows,
//     which is what the branch turns into a SourceLost and what the fill
//     decision is made on.
//   - **It shortens the outage.** The channel fills at the bound rather than at
//     the written-down lossTimeout, with a fill tick of slack, and measurably
//     ahead of starvation.
func theIdleBoundEndedTheOutageAndNamedItself(t *testing.T, r *matrixRun, idle, fill time.Duration) {
	t.Helper()
	log := processText(r.node)
	const idleRefusals = `open_origin_ingest_refusals_total{reason="idle",transport="cmaf-ingest"}`
	if counted, _, body, err := r.metric(idleRefusals); err != nil {
		t.Errorf("reading %s: %v", idleRefusals, err)
	} else if counted < 1 {
		t.Errorf("the door's sourceIdleTimeout of %s ended nothing under its own reason: %s is %.0f; "+
			"this arm exists to measure what the one configurable door-side clock actually does\n%s",
			idle, idleRefusals, counted, body)
	}
	if strings.Contains(log, `reason=fragment-malformed`) {
		t.Errorf("a receiver-side deadline was filed under fragment-malformed, which is what dev-237 "+
			"was about: the operator is told their encoder sent garbage when this node's own "+
			"clock ran out\n%s", log)
	}
	if !strings.Contains(log, "the input went away; rebinding") {
		t.Errorf("the door ended its own request and reported no loss, so the outage is still the "+
			"starvation path and the knob buys the channel nothing\n%s", log)
	}
	if fill > idle+matrixFillTick+matrixReportedBound {
		t.Errorf("the channel filled %s after the freeze against a %s idle bound: the door's clock "+
			"is not what ended this outage", fill, idle)
	}
	if margin := matrixLossTimeout - fill; margin < matrixSegment {
		t.Errorf("the channel filled %s after the freeze against a %s lossTimeout, a margin of %s "+
			"and less than the %s segment: the door's clock is not measurably ahead of starvation",
			fill, matrixLossTimeout, margin, matrixSegment)
	}
	t.Logf("cmaf-ingest sourceIdleTimeout=%s: the door reported the input gone under reason=idle "+
		"and the channel filled %s after the freeze, against a written-down lossTimeout of %s",
		idle, fill, matrixLossTimeout)
}

// theWholeRequestDeadlineIsNotAnIdleBound is the other CMAF arm's own
// measurement: with the door's idle bound switched off, `readTimeout` does not
// stand in for it.
//
// The arm carries `readTimeout: "5s"` precisely so this can be said rather than
// assumed. The deadline still fires — it is http.Server's, and it still cuts a
// request five seconds after that request began, which on a healthy chunked
// encoder is a cut on a timer. Since dev-237 it is no longer filed under
// `fragment-malformed`; it has a reason of its own, `request-deadline`, and
// that reason is deliberately *not* the idle bound's.
//
// **The split was measured rather than reasoned into.** With the two folded
// together, this arm filled 4.3 s after the freeze and logged "the input went
// away; rebinding" — which reads as an improvement and is a healthy encoder's
// outage in disguise: such an encoder's request is always five seconds old five
// seconds in, so it would earn a branch rebind on a timer for ever. So the
// deadline ends the request and reports nothing, the channel starves as it
// always did, and the operator's answer is still to set readTimeout to "0s" and
// use sourceIdleTimeout instead.
func theWholeRequestDeadlineIsNotAnIdleBound(t *testing.T, r *matrixRun, fill time.Duration) {
	t.Helper()
	log := processText(r.node)
	if strings.Contains(log, `reason=fragment-malformed`) {
		t.Errorf("a receiver-side deadline was filed under fragment-malformed (dev-237)\n%s", log)
	}
	if !strings.Contains(log, `reason=request-deadline`) {
		t.Errorf("a readTimeout of 5s ended no request over a freeze this long, or ended one under "+
			"some other reason; the arm measures what the whole-request deadline actually "+
			"does\n%s", log)
	}
	if strings.Contains(log, `reason=idle`) {
		t.Errorf("a whole-request deadline was counted as the door's idle bound, which promises "+
			"the input has been reported gone (dev-237)\n%s", log)
	}
	if strings.Contains(log, "the input went away; rebinding") {
		t.Errorf("a whole-request deadline was reported as a loss; a healthy chunked encoder meets "+
			"that deadline every readTimeout seconds, so this is a branch rebind on a timer\n%s", log)
	}
	if fill < matrixLossTimeout-2*matrixReportedBound {
		t.Errorf("the channel filled %s after the freeze with sourceIdleTimeout at 0s, which is "+
			"inside the written-down %s: this door appears to have a clock nothing asked it for",
			fill, matrixLossTimeout)
	}
	t.Logf("cmaf-ingest sourceIdleTimeout=0s, readTimeout=5s: the door ended its own request under "+
		"reason=request-deadline, reported nothing, and the channel filled %s after the freeze on "+
		"the starvation path — a whole-request deadline is not an idle bound", fill)
}

// TestAFlappingSourceDoesNotFlapTheChannelAndIsRefusedByABoundDoor is the
// user guide's "a flapping input" (§6.1) and the door bound that answers it, on
// every transport.
//
// **The claims, one sentence each for all four:** a source whose path to the
// node comes and goes does not take the channel down and up with it — at most
// six transitions into or out of FILLER, and no channel restart — and a door
// that counts attempts refuses a source that reconnects too often.
//
// **What a flap *is* differs, and that is the scenario's second subject.** On
// UDP and SRT the encoder survives its own connection: the path can be severed
// under a running process, so the flap is a connection flapping beneath a
// healthy timeline. On eRTMP and CMAF-Ingest the encoder *is* the connection —
// a publisher that reconnects has republished its sequence headers, and a
// poster that reconnects has started a new request — so the honest flap there
// is the encoder itself reconnecting into the door, which is also exactly what
// the attempt bound is about. The rows say which shape each transport got:
//
//	udp         the tap between the encoder and the input is cut and restored;
//	            no door exists, so nothing is ever refused and nothing fills —
//	            a 500 ms silence never reaches a 10 s timeout
//	srt         the matrix sender is stopped, a relay replaying a capture
//	            takes the channel back to LIVE, and the relay's connection is
//	            then dropped and re-dialled under its running replay
//	ertmp       the publisher itself is stopped and started again each cycle
//	cmaf-ingest the poster itself is stopped and started again each cycle
//
// **Each admitted reconnect carries media, and the channel is producing when
// the flap starts (dev-362).** A cycle is a 500 ms cut, the reconnect, the wait
// for the node to bind it, and flapHeld of media on the bound connection. The
// wait is the part that matters: a door takes an admitted connection from
// half a second (SRT, CMAF-Ingest: the branch's 1 s redial delay after the
// cut) to two and a half seconds (eRTMP, measured 2026-09-25) to bind, and
// until dev-362 every door arm cut on a fixed clock that landed within
// milliseconds of the bind or before it. No admitted connection on any of the
// three doors ever delivered a unit: SRT's relay was bound for 0–9 ms per
// cycle, eRTMP's flap was bare TCP dials and CMAF-Ingest's was manifest POSTs,
// and all three channels sat on FILLER from the encoder's stop to the end, so
// "does not flap the channel" held for a channel that had nothing to flap.
//
// Two seconds of media on a bound connection is shorter than the 5 s
// filler.hysteresis, so a recovery never survives the window and the channel
// stays on the span the first cut opened: [LIVE FILLER] on eRTMP and
// CMAF-Ingest, [LIVE FILLER … LIVE FILLER] on SRT, whose relay first ends the
// span the matrix sender's stop opened (the dots are the Configuration changes
// the relay's capture brings and, sometimes, a DEGRADED while its second track
// catches up — neither is a transition into or out of FILLER). That is one
// transition, or three on SRT, against the allowance of six. A channel without
// the debounce ends the fill on the first units of every admitted reconnect and
// opens it again at the next cut: with the channel's hysteresis forced to zero
// every door arm recorded eight transitions into FILLER, seven out and seven or
// eight spans, and failed here (dev-362, measured 2026-09-25).
func TestAFlappingSourceDoesNotFlapTheChannelAndIsRefusedByABoundDoor(t *testing.T) {
	t.Parallel()
	for _, arm := range []struct {
		name      string
		transport string
		feed      matrixFeed
		// bound says the door counts attempts on this transport, which is
		// every transport but UDP.
		bound bool
		// survives says the encoder outlives its own connection, so the flap
		// is a path flapping rather than a client reconnecting.
		survives bool
		// alsoRefuses are the reasons *besides* the bound that a reconnect
		// loop legitimately provokes on this transport, named here so that
		// any reason not in the list is a finding rather than noise. It is
		// empty on every row. CMAF-Ingest listed "path-unknown-channel" until
		// dev-362, from manifest POSTs landing in the rebind window (dev-232); the
		// flap there is now the poster reconnecting, and the branch's redial
		// takes its POSTs, so nothing else has been refused (measured
		// 2026-09-25).
		//
		// SRT listed "republish" here until dev-347, and every one of those was
		// the relay's own dial accepted and closed behind the matrix sender it
		// was never bound past. The door now lets a route go when the session
		// holding it ends, and the relay re-dials half a second after closing
		// its connection, so a republish here would mean the node took longer
		// than that to read a shutdown: a finding, not the flap.
		alsoRefuses []string
		// recovers asks the arm to stay until the attempt window has cleared
		// and the door admits a source again, which is the other half of the
		// bound: a door that refused a reconnect loop for ever would be an
		// outage of its own.
		//
		// **One arm and not three**, and the reason is the clock rather than
		// thoroughness: the window is a fixed minute measured from the first
		// *admitted* attempt (internal/ingest/limits.go), so each arm that
		// waits it out costs a minute of wall clock. The limiter is one
		// implementation shared by all three doors — the same table, the same
		// window, the same eviction — so the clearance is a property of that
		// code and not of a transport, and measuring it once is enough to
		// notice if it stops happening. The arm chosen is SRT's because its
		// flapper re-dials under a live encoder, so the recovery it measures
		// is the door admitting a source rather than a feeder restarting. Until
		// dev-347 the dial that "cleared" was accepted and closed behind the
		// matrix sender like every other; since, it is bound (the node logs
		// `bound the input` for it).
		recovers bool
		// framing is the UDP row's RTP arm; empty is TS.
		framing string
	}{
		{"udp", "udp", defaultMatrixFeed(), false, true, nil, false, ""},
		{"udp-rtp", "udp", defaultMatrixFeed(), false, true, nil, false, "rtp"},
		{"srt", "srt", defaultMatrixFeed(), true, true, nil, true, ""},
		{"ertmp", "ertmp", defaultMatrixFeed(), true, false, nil, false, ""},
		{"cmaf-ingest", "cmaf-ingest", matrixFeed{size: "640x360", rate: 25, chunked: true},
			true, false, nil, false, ""},
	} {
		runCell(t, arm.name, cellShape{transport: arm.transport, framing: arm.framing}, arm.feed.chunked, 1, func(t *testing.T, sender string) {
			attempts := 0
			if arm.bound {
				// Eight reconnects a minute, and the number is arithmetic.
				// The table holds each *admitted* attempt for a minute
				// (internal/ingest/limits.go), and the first is the matrix
				// sender's connect at t0. SRT's relay dials once to bring the
				// channel back, so the budget admits six flap cycles; eRTMP's
				// and CMAF-Ingest's encoder was the first, so it admits seven
				// (CMAF-Ingest sometimes eight, below).
				// An admitted cycle is 3 s on SRT and CMAF-Ingest and 5 s on
				// eRTMP (500 ms cut, the bind, flapHeld) and a refused one is
				// 2.5 s, so the budget is spent 20–40 s into the flap and its
				// last five or six cycles are refused. Measured (2026-09-25),
				// the flap ends about t0+35 s on CMAF-Ingest, t0+45 s on SRT
				// (whose relay's return and the hysteresis window come first)
				// and t0+50–55 s on eRTMP: before the matrix sender's attempt
				// leaves the window at t0+60 s, so nothing in the flap is
				// admitted by the window clearing, and SRT's recovery below
				// waits it out — about fifteen seconds. A run slow enough to
				// push eRTMP past t0+60 s has its last cycle admitted again,
				// which none of the assertions below mind.
				//
				// CMAF-Ingest counts a request, and a chunked poster's
				// reconnect is one POST per track, two here — so eight
				// reconnects is at most sixteen attempts. A reconnect costs
				// one or two: the second track's POST of a session already
				// up is charged nothing (internal/ingest/limits.go), so the
				// door admits seven or eight and the re-anchors run 7 to 9.
				attempts = 8
				if arm.transport == "cmaf-ingest" {
					attempts = 16
				}
			}
			r := startMatrix(t, scenarioSpec{Transport: arm.transport, Framing: arm.framing, LossTimeout: "10s",
				AttemptsPerMinute: attempts}, sender)
			r.declareFlapNoise(arm.survives)
			if arm.transport == "cmaf-ingest" {
				r.expectsDiscards("timing-reanchor", "a re-anchor on the chunked CMAF-Ingest arm costs about one audio fragment, "+
					"94 frames and a straddling one, against a position of 95 units: 667 against a bound of 665 "+
					"at 7 re-anchors, 95.3 a re-anchor, when the door's count left one fewer re-anchor (dev-889, dev-1056)")
			}
			if r.reported() {
				// Unbounded: the reconnects return into one open span, which
				// closes once on the timeline (dev-769).
				r.expectsFillerReturnDiscards(anyAmount, "each reported loss in the flap fills, and the next reconnect returns into the filled "+
					"positions: 821 to 1903 units in the run that first counted it")
			}
			r.expectsTruncationDiscards(anyAmount, "each reconnect's IDR can land inside a position the last session left open: 14 to 358 "+
				"units in the run that first counted it")

			r.startFeed(arm.feed)
			waitForLive(t, r.Harness, r.tracks()...)
			waitForPublishedHLSPlaylists(t, r.Harness)
			restartKey := `open_origin_channel_restarts_total{channel="ladder"}`
			restartsBefore, _, _, _ := r.metric(restartKey)

			flap := r.flapper(t, arm.feed)
			began := time.Now()
			var firstRefusal time.Time
			const cycles = 12
			if !arm.survives {
				// A reconnect the door admits is a new session, re-anchored on:
				// 7 on eRTMP and 7 or 8 on CMAF-Ingest in the four archived runs.
				// A flap under a live encoder is the same timeline, and none.
				r.expectsReanchors("ladder", cycles, "reconnect", boundedByEvents, "each admitted reconnect is a new session "+
					"on its own timeline, and the door refuses the rest (dev-1674)")
			}
			for cycle := range cycles {
				if err := flap.cycle(); err != nil && firstRefusal.IsZero() {
					firstRefusal = time.Now()
					t.Logf("%s: the door began refusing %s into the flap, on attempt %d: %v",
						arm.name, firstRefusal.Sub(began), cycle+1, err)
				}
			}
			t.Logf("%s: %d cycles over %s, %d admitted and %d refused",
				arm.name, cycles, time.Since(began), flap.admitted, flap.refused)

			body, err := r.metrics()
			if err != nil {
				t.Fatalf("%s: scraping after the flap: %v", arm.name, err)
			}
			reasons := refusalReasons(string(body))
			if arm.bound {
				if firstRefusal.IsZero() {
					t.Fatalf("%s: %d attempts against a bound of %d and the door refused none of "+
						"them; a door counts every attempt, its own encoder included",
						arm.name, flap.attempts, attempts)
				}
				refusedByTheBound := false
				for _, reason := range reasons {
					switch {
					case reason == "attempts":
						refusedByTheBound = true
					case slices.Contains(arm.alsoRefuses, reason):
						// Named in the arm's own row above, with what it means.
					default:
						t.Fatalf("%s: the door refused under %v, and %q is not the bound nor one "+
							"of the reasons a reconnect loop is known to provoke on this "+
							"transport (%v)\n%s", arm.name, reasons, reason, arm.alsoRefuses, body)
					}
				}
				if !refusedByTheBound {
					t.Fatalf("%s: the door refused under %v and none of it was the attempt "+
						"bound\n%s", arm.name, reasons, body)
				}
				counted := ParseMetrics(body)[fmt.Sprintf(
					`open_origin_ingest_refusals_total{reason="attempts",transport=%q}`, arm.transport)]
				t.Logf("%s: the door counted %v refusals under reason=attempts against the %d this "+
					"side saw rejected", arm.name, counted, flap.refused)
				if counted <= 0 {
					t.Fatalf("%s: the bound refused a source and counted nothing\n%s", arm.name, body)
				}
				// The log is the witness the counter is not: a door logs the
				// first refusal of a reason on its route (dev-1153), so a bound
				// that refused logged its "on attempts" line at least once.
				if !strings.Contains(processText(r.node), "on attempts") {
					t.Fatalf("%s: the door counted %v refusals under reason=attempts and logged no "+
						"refusal \"on attempts\"", arm.name, counted)
				}
			} else if len(reasons) != 0 {
				t.Fatalf("%s has no door, so nothing can be refused, and the node refused under "+
					"%v\n%s", arm.name, reasons, body)
			}

			// The channel did not flap with its source. The allowance is six; the exact
			// counts are recorded beside it, because reporting only the allowance would
			// let a regression from one span to five read as a pass.
			records := timelineRecords(t, r.Harness)
			spans := recordsOfType(withoutFillerJoins(records), "filler.opened")
			closed := recordsOfType(withoutFillerJoins(records), "filler.closed")
			into, outOf, states := fillerTransitions(records)
			t.Logf("%s: %d filler.opened, %d filler.closed, %d transitions into FILLER and %d out "+
				"of it over %s of flapping; the state sequence was %v",
				arm.name, len(spans), len(closed), into, outOf, time.Since(began), states)
			if into+outOf > 6 || len(spans) > 6 {
				t.Fatalf("%s: a flap produced %d transitions into FILLER, %d out of it and %d "+
					"spans, past the allowance of 6", arm.name, into, outOf, len(spans))
			}
			if !arm.bound && len(spans) != 0 {
				t.Errorf("%s: a 500 ms flap on a %s timeout opened %d filler span(s); over a "+
					"connectionless transport a silence that short is never a loss",
					arm.name, matrixLossTimeout, len(spans))
			}
			// Nor does the state word flap with the link (dev-372). A cut that
			// swallows a boundary IDR loses the head of that video position,
			// which the packager then publishes nothing for, so the track
			// really is past its deadline and DEGRADED is the true word. What
			// is not true is LIVE in between: before dev-372 the backstop's
			// verdict was withdrawn by the next arriving unit, which the
			// packager dropped too, and the channel read DEGRADED and LIVE by
			// turns at every other poll, 3–5 times over the flap (measured
			// 2026-09-26). A run of missed positions is now one DEGRADED,
			// ended by a completed segment.
			if !arm.bound {
				degraded := 0
				for _, state := range states {
					if state == "DEGRADED" {
						degraded++
					}
				}
				if degraded > udpFlapDegradedAllowance {
					t.Errorf("%s: a 500 ms flap took the channel into DEGRADED %d times, past "+
						"the allowance of %d: the state word is flapping with the link (%v)",
						arm.name, degraded, udpFlapDegradedAllowance, states)
				}
				// And the one DEGRADED ends: the link is whole again, so the
				// next boundary IDR opens a position the packager completes.
				// That takes the rest of a GOP and a position, so 10 s is five
				// positions of margin.
				returned := time.Now()
				if err := waitForLiveNonFatal(r.Harness, 10*time.Second, r.tracks()...); err != nil {
					t.Errorf("%s: the flap ended and the channel did not return to LIVE: %v", arm.name, err)
				} else {
					t.Logf("%s: the channel was LIVE again %s after the flap ended",
						arm.name, time.Since(returned).Round(time.Millisecond))
				}
			}
			if restarts := ParseMetrics(body)[restartKey]; restarts != restartsBefore {
				t.Fatalf("%s: the channel restarted %v times over the flap (was %v): a refused or "+
					"flapping source is an outage, not a channel fault",
					arm.name, restarts, restartsBefore)
			}

			// The window clears and the door admits a source again. The
			// attempt table records only admitted attempts, so the budget
			// frees its first slot one minute after the *first* admitted
			// attempt of the run — the connect that brought the channel up,
			// not the last dial of the flap. Re-dialling on the poll is
			// deliberate: a refused dial does not extend the window, so the
			// first success *is* the clearance.
			cleared := time.Duration(0)
			if arm.recovers {
				stopped := time.Now()
				r.WaitFor(2*time.Minute, "the attempt window to clear and the next connect to be admitted",
					func() (bool, string, error) {
						if err := flap.cycle(); err != nil {
							return false, err.Error(), nil
						}
						return true, "admitted", nil
					})
				cleared = time.Since(stopped)
				t.Logf("%s: the flap stopped and the door admitted a source again %s later (the "+
					"attempt window is one minute)", arm.name, cleared)
			}

			dir := r.persistReport("matrix-flap-"+arm.name, map[string]any{
				"transport": arm.transport, "arm": arm.name, "bound": attempts,
				"attempts": flap.attempts, "admitted": flap.admitted, "refused": flap.refused,
				"fillerSpans": len(spans), "transitionsIn": into, "transitionsOut": outOf,
				"states":               states,
				"attemptWindowCleared": cleared.String(),
			})
			t.Logf("%s: %d attempts, %d refused, %d span(s), no restart; evidence in %s",
				arm.name, flap.attempts, flap.refused, len(spans), dir)
			// Before Harness.Close and not deferred past it: that function
			// checks that the ports this harness handed out were let go, and
			// the SRT arm's relay is holding one of them.
			flap.close()
			r.Close()
		})
	}
}

// declareFlapNoise is what a flapping arm owes the teardown sweep.
func (r *matrixRun) declareFlapNoise(survives bool) {
	r.expectsTruncationDiscards(anyAmount, "each flap takes the encoder away wherever the stream is, and each reconnect can "+
		"open on an IDR inside a position the last session left open")
	if survives {
		r.expectsDiscards("ingest-demux",
			"a cut lands wherever the stream is, and a message boundary is not a PES one")
		r.expectsWarning("a transport packet on this input could not be demuxed",
			"the same half a PES packet, announced once per branch")
	}
	if r.transport != "udp" {
		r.expectsWarning("the input went away; rebinding",
			"every cut on a connection-oriented transport is a closed connection the branch "+
				"reports, and a branch waiting for a source that is being refused says so once "+
				"per rebind")
	}
	switch r.transport {
	case "srt":
		r.expectsWarning("an srt connection was refused",
			"the flap crosses attemptsPerMinute, which is half of what this scenario is about")
	case "ertmp":
		r.expectsWarning("the rtmp door refused a connection",
			"the flap crosses attemptsPerMinute, which is half of what this scenario is about")
	case "cmaf-ingest":
		r.expectsWarning("a cmaf-ingest request was refused",
			"the flap crosses attemptsPerMinute, and dev-233's lane spends it with manifest POSTs, "+
				"which the rebind window (dev-232) can refuse too")
	}
	if r.transport != "udp" {
		r.expectsDiscards("ingest-demux",
			"the encoder is taken away, by the flap or before it, and the session ends "+
				"wherever the stream was")
		r.expectsReanchorDiscards(boundedByEvents, "each reconnect is a session the channel re-anchors on, and the units of the new session "+
			"that no Interval can place, ahead of its first IDR or below its boundary, add up over the "+
			"flap: 7 units on eRTMP, about 60 on SRT and 590 on CMAF-Ingest in the run that first "+
			"counted it (dev-645)")
	} else {
		// UDP reconnects nothing, so a re-anchor here is only the feed's own
		// catch-up (dev-1088): a feed that started behind the clock returns
		// mapped off its anchor, and its units ahead of the first IDR have no
		// Interval. Whether it happens turns on how late the feed started,
		// which is load, so the declaration is bounded by the re-anchors the
		// timeline shows and a run with none is held at zero.
		r.expectsReanchorDiscards(boundedByEvents, "a feed that started behind the clock and caught up during the flap "+
			"returns off its anchor and is re-anchored on, and its units ahead of the first IDR have no Interval: "+
			"18 units of a-main and 21 of v720 on udp-rtp/ffmpeg-bframes in one run (dev-1303, dev-1088)")
	}
}

// matrixFlapper is one arm's way of making its source come and go, and the
// three shapes behind it are the transports' own.
type matrixFlapper struct {
	cycle                       func() error
	close                       func()
	attempts, admitted, refused int
}

// flapper builds the flap mechanism this transport allows.
//
// On the three doors a cycle is the same four steps whatever reconnects: cut,
// flapDown, reconnect, and — when the door admitted it — wait for the node to
// bind the connection and leave it flapHeld of media. The wait is what makes
// the flap carry anything (see the scenario's doc), and an admitted reconnect
// the node never binds fails the arm rather than passing as a quiet cycle.
func (r *matrixRun) flapper(t *testing.T, feed matrixFeed) *matrixFlapper {
	t.Helper()
	const half = 500 * time.Millisecond
	f := &matrixFlapper{close: func() {}}
	switch r.transport {
	case "udp":
		f.cycle = func() error {
			f.attempts++
			r.cutLeg("hi")
			time.Sleep(half)
			r.restoreLeg("hi")
			time.Sleep(half)
			f.admitted++
			return nil
		}
	case "srt":
		// The matrix sender goes first here too, though this encoder survives
		// its connection: the door keeps an input's route for the connection
		// holding it and refuses a second caller as a republish (dev-347), so a
		// relay dialling beside a live sender is refused at its first connect.
		// The relay dials once the branch has reported the sender's connection
		// gone, which is the instant the door let the route go.
		stopped := time.Now()
		r.stopFeed()
		r.WaitFor(15*time.Second, "the node to let the matrix sender's connection go",
			func() (bool, string, error) {
				_, gone := firstNodeLineAfter(t, r.Harness, "the input went away; rebinding", stopped)
				return gone, "", nil
			})
		relay := newSRTFlapper(t, r.Harness)
		relay.connect(t)
		f.close = relay.close

		// The relay takes the channel back to LIVE and holds it there past the
		// hysteresis window before the first cut, so the flap begins under a
		// channel producing the relay's media rather than one still inside
		// the window its own return opened — a cut there is held off by the
		// debounce in the other direction, and the channel reports DEGRADED
		// and LIVE by turns until the window runs out (measured 2026-09-25).
		waitForLive(t, r.Harness, r.tracks()...)
		r.requireANewMap(t, stopped)
		time.Sleep(flapWindow)

		f.cycle = func() error {
			relay.disconnect()
			time.Sleep(flapDown)
			dialled := time.Now()
			err := relay.dial()
			f.attempts, f.admitted, f.refused = relay.attempts, relay.admitted, relay.refused
			if err != nil {
				time.Sleep(flapHeld)
				return err
			}
			r.holdBoundReconnect(t, dialled, nil)
			return nil
		}
	default:
		// eRTMP and CMAF-Ingest: the encoder is the connection, so the cycle
		// stops it and starts it again. It is started without waiting for it
		// to say it is sending, because a refused one never does.
		//
		// A refusal is read off the attempt bound's counter moving, and not off
		// the door's refusal line: the door logs a reason's repeats at most once
		// a minute (dev-1153), and the counter counts every one.
		attempts := fmt.Sprintf(`open_origin_ingest_refusals_total{reason="attempts",transport=%q}`, r.transport)
		refusedSince := func(before float64) func() bool {
			return func() bool {
				counted, _, _, _ := r.metric(attempts)
				return counted > before
			}
		}
		f.cycle = func() error {
			r.stopFeed()
			time.Sleep(flapDown)
			dialled := time.Now()
			before, _, _, err := r.metric(attempts)
			if err != nil {
				t.Fatalf("scraping the attempt bound's counter before a reconnect: %v", err)
			}
			r.launchFeed(feed)
			f.attempts++
			if r.holdBoundReconnect(t, dialled, refusedSince(before)) {
				f.refused++
				return errors.New("the door refused the reconnect under its attempt bound")
			}
			f.admitted++
			return nil
		}
	}
	return f
}

// requireANewMap fails the lane when the SRT relay's return kept the matrix
// sender's map, which is the rig splicing two encoders into one timeline
// rather than the flap this lane measures (dev-469): the latest Interval opened
// after `stopped` must place timestamps other than the sender's last did.
func (r *matrixRun) requireANewMap(t *testing.T, stopped time.Time) {
	t.Helper()
	var sender, relay *openedInterval
	for _, opened := range openedIntervals(t, r.Harness, "ladder") {
		if opened.Logged.Before(stopped) {
			sender = &opened
		}
		relay = &opened
	}
	if sender == nil || sender.Timescale <= 0 || relay.Timescale <= 0 {
		t.Fatalf("no Interval before the relay, or one with no Configuration timescale, to compare "+
			"its map with: %+v and %+v", sender, relay)
	}
	if origin := anchorOrigin(*sender); origin.Equal(anchorOrigin(*relay)) {
		t.Fatalf("the relay's return kept the matrix sender's map (timestamp zero at %s on both, "+
			"anchors %+v and %+v): the node read the relay as the sender carrying on, so the lane "+
			"is measuring a splice of two encoders and not a flap", origin, sender.Anchor, relay.Anchor)
	}
}

// anchorOrigin is the instant an Interval's anchor puts timestamp zero at, each
// in its own Configuration's timescale; two Intervals on one map agree on it.
// Whole seconds and the remainder apart, so a 33-bit PTS cannot overflow.
func anchorOrigin(opened openedInterval) time.Time {
	pts, scale := opened.Anchor.PTS, opened.Timescale
	offset := time.Duration(pts/scale)*time.Second + time.Duration(pts%scale*int64(time.Second)/scale)
	return opened.Anchor.At.Add(-offset)
}

// flapDown, flapHeld and flapWindow are the door arms' cycle. flapHeld is two
// seconds because that is a whole segment of media on this grid, which is the
// most a reconnect can carry and still stay well inside the 5 s
// filler.hysteresis — the default, which the scenario does not set — that
// flapWindow is.
// udpFlapDegradedAllowance is how many times the UDP arms' flap may take the
// channel into DEGRADED: one run of video positions whose head was lost, and a
// second when the cut's phase drifts across a boundary and lets one position
// complete in between.
const udpFlapDegradedAllowance = 2

const (
	flapDown   = 500 * time.Millisecond
	flapHeld   = 2 * time.Second
	flapWindow = 5 * time.Second
)

// holdBoundReconnect waits for the node to bind a reconnect made at `since`
// and then leaves it flapHeld of media, or, when refusal is not nil and says
// the door refused it first, reports the reconnect refused and waits flapHeld
// anyway so a refused cycle keeps the flap's pace.
func (r *matrixRun) holdBoundReconnect(t *testing.T, since time.Time, refusal func() bool) (refused bool) {
	t.Helper()
	r.WaitFor(10*time.Second, "the node to bind or refuse the flap's reconnect",
		func() (bool, string, error) {
			if refusal != nil {
				if refused = refusal(); refused {
					return true, "", nil
				}
			}
			_, bound := firstNodeLineAfter(t, r.Harness, "bound the input", since)
			return bound, "", nil
		})
	time.Sleep(flapHeld)
	return refused
}

// TestAColdStartedChannelServesSlateAndAdoptsItsEncoderOnEveryTransport is the
// user guide's "cold start with no feed" (§6.5) and dev-168's counter-case, on every
// transport at once.
//
// **The claim:** a channel that declares its format goes on air on slate
// before its first packet, holds through the strict start deadline with its
// route still offered, and adopts the encoder that finally arrives — one
// filler span, no restart, and one Configuration boundary with a
// discontinuity, or none at all when the encoder's sets describe the declared
// init and are absorbed (dev-755).
//
// The transports differ in what "the route is still offered" can even be read
// from, and each arm reads the strongest thing its door allows: no refusal of
// any kind before the first byte, plus /api/streams rendering the routing key
// the encoder is about to present. On eRTMP that pairing is the whole of it,
// because that door folds every refusal into `reason="route"` and a counter
// cannot say which cause; on CMAF-Ingest the reasons are the finest-grained of
// the four, so "nothing has been refused" is a stronger statement there than
// anywhere else.
func TestAColdStartedChannelServesSlateAndAdoptsItsEncoder(t *testing.T) {
	t.Parallel()
	for _, row := range matrixRows() {
		transport, framing := row.transport, row.framing
		runCell(t, addressTransport(transport, framing), cellShape{transport: transport, framing: framing}, false, 1, func(t *testing.T, sender string) {
			r := startMatrix(t, scenarioSpec{Transport: transport, Framing: framing, Declared: true,
				Window: "1m", Passphrase: transport == "srt"}, sender)
			started := firstNodeLogInstant(t, r.Harness)
			// Bounded on every arm and required on none, eRTMP included
			// (dev-933). A return's sink move is required only where the
			// timeline shows the fill wrote a position the return owns
			// (dev-913), and a join's rows cannot show it: its interval.opened
			// states the Configuration's handover, past the fill, and not the
			// anchor the join was placed on. On eRTMP the join moved sink one
			// position (v720 50, a-main 94) where the fill had written the
			// position it binds in, and sink stayed 0, with no other edge
			// found moving, where it bound in one the fill had not reached
			// (dev-921's red run). Both runs' rows read the same.
			r.expectsFillerReturnDiscards(boundedByEvents, "the channel starts on slate, and the encoder that joins it arrives into positions the "+
				"fill already wrote: 144 units in the run that first counted it")

			// --- slate before the first packet -----------------------------
			waitForFillerState(t, r.Harness)
			waitForFilledSegments(t, r.Harness, r.tracks()...)
			waitForPublishedHLSPlaylists(t, r.Harness)
			records := timelineRecords(t, r.Harness)
			opened := recordsOfType(records, "filler.opened")
			if len(opened) == 0 {
				t.Fatalf("%s: a declared channel with no encoder opened no filler span:\n%s",
					transport, processText(r.node))
			}
			if len(recordsOfType(records, "configuration.opened")) == 0 {
				t.Fatalf("%s: a declared channel opened no Configuration before its first packet:\n%s",
					transport, processText(r.node))
			}
			toSlate := opened[0].Logged.Sub(started)
			if toSlate > coldStartBound || toSlate < 0 {
				t.Errorf("%s: a declared channel published slate %s after the node started, and "+
					"GEN-5's bound is %s", transport, toSlate, coldStartBound)
			}
			if state, present, body, err := r.metric(`open_origin_channel_state{channel="ladder",state="LIVE"}`); err != nil {
				t.Fatalf("%s: scraping channel_state: %v", transport, err)
			} else if !present || state != 0 {
				t.Fatalf("%s: channel_state LIVE = %v (present=%t) while the channel is on slate "+
					"with no encoder:\n%s", transport, state, present, body)
			}
			assertVideoIsAVCOnTheWire(t, r.Harness)
			// The slate is the channel that was *declared*, on both surfaces
			// an operator reads: the multivariant playlist's RESOLUTION and
			// FRAME-RATE, and a DASH manifest that resolves. Ported from the
			// shared cold-start body, because a boundary alone cannot tell you
			// the encoder that joined is the one the channel was declared for.
			assertTheManifestStatesTheDeclaration(t, r.Harness, transport+" cold-start slate",
				coldStartAVCSize, coldStartAVCFrameRate)
			assertDASHIsAddressable(t, r.Harness, transport+" cold-start slate")
			synthesised := initAtTheLiveEdge(t, r.Harness, r.video)

			// --- held past the strict start deadline -----------------------
			waitForFreshness(t, r.Harness, r.tracks()...)
			hold := time.Until(started.Add(strictStartDeadline + coldStartSegment))
			if hold < 2*coldStartSegment {
				hold = 2 * coldStartSegment
			}
			slate := observeAcrossSpan(t, r.Harness, hold, r.tracks()...)
			if slate.gaps != 0 {
				t.Errorf("%s: %d of %d polls read an EXT-X-GAP on a cold-started channel's slate: %s",
					transport, slate.gaps, slate.polls, slate.gappedTracks())
			}
			requireTheSlateAdvanced(t, transport+" cold-start slate", slate, hold, coldStartSegment, r.tracks()...)
			sinceStart := time.Since(started)
			if sinceStart < strictStartDeadline {
				t.Fatalf("%s: the hold ended %s after the node started, inside the %s start "+
					"deadline; nothing below would be the counter-case this scenario exists for",
					transport, sinceStart, strictStartDeadline)
			}
			if state, present, body, err := r.metric(`open_origin_channel_state{channel="ladder",state="STOPPED"}`); err != nil {
				t.Fatalf("%s: scraping channel_state: %v", transport, err)
			} else if present && state != 0 {
				t.Fatalf("%s: the channel is STOPPED %s after the node started. A declared channel "+
					"must not reach the start deadline at all (user guide §6.5):\n%s",
					transport, sinceStart, body)
			}
			if log := processText(r.node); strings.Contains(log, "no input at ") {
				t.Fatalf("%s: the node applied the strict start policy to a channel that declared "+
					"its format:\n%s", transport, log)
			}
			if restarts, _, _, _ := r.metric(`open_origin_channel_restarts_total{channel="ladder"}`); restarts != 0 {
				t.Fatalf("%s: channel_restarts_total = %v on a channel that has only ever served "+
					"slate", transport, restarts)
			}
			r.assertTheRouteIsStillOffered(t)
			t.Logf("%s: still on slate %s after the node started, past the %s strict start "+
				"deadline, over %d polls", transport, sinceStart, strictStartDeadline, slate.polls)

			// --- the join --------------------------------------------------
			//
			// The join is one of two kinds, and the node's own counter says
			// which (dev-755). An encoder whose sets describe another init than
			// the declaration's is adopted: a Configuration boundary, a new
			// EXT-X-MAP and a discontinuity. One whose sets describe the
			// declared init and ride in band, as libx264's Constrained Baseline
			// at -preset ultrafast does on the three transport-stream arms, is
			// absorbed with no boundary at all (README; generation.go's
			// absorbs). Which kind a sender is, is its encoder's business:
			// VideoToolbox and the B-frame encode are adopted on every arm.
			adoptedSeries := fmt.Sprintf(
				`open_origin_format_adoptions_total{channel="ladder",outcome="adopted",track=%q}`, r.video)
			absorbedSeries := fmt.Sprintf(
				`open_origin_format_adoptions_total{channel="ladder",outcome="absorbed",track=%q}`, r.video)
			joined := r.startFeed(coldStartMatrixFeed())
			waitForLive(t, r.Harness, r.tracks()...)
			r.WaitFor(30*time.Second, "the video track's EXT-X-MAP moving to the encoder's own Configuration, "+
				"or the encoder's sets absorbed into the declared one",
				func() (bool, string, error) {
					values := ParseMetrics(mustScrape(t, r.Harness))
					last := initAtTheLiveEdge(t, r.Harness, r.video)
					return last != synthesised || (values[absorbedSeries] >= 1 && values[adoptedSeries] == 0),
						fmt.Sprintf("last=%q absorbed=%v adopted=%v", last, values[absorbedSeries], values[adoptedSeries]), nil
				})
			adopted := initAtTheLiveEdge(t, r.Harness, r.video)
			join := "adopted"
			if adopted == synthesised {
				join = "absorbed"
			}
			positions, playlist, err := mediaPositions(r.Harness, r.video)
			if err != nil {
				t.Fatal(err)
			}
			if join == "adopted" && !strings.Contains(playlist, "#EXT-X-DISCONTINUITY") {
				t.Errorf("%s: the video playlist changed its EXT-X-MAP from %s to %s without an "+
					"EXT-X-DISCONTINUITY:\n%s", transport, synthesised, adopted, playlist)
			}
			t.Logf("%s join %s: EXT-X-MAP %s -> %s, %d discontinuities listed, %s after the encoder reported progress",
				transport, join, synthesised, adopted, strings.Count(playlist, "#EXT-X-DISCONTINUITY"), time.Since(joined))
			assertTheManifestStatesTheDeclaration(t, r.Harness, transport+" after the join",
				coldStartAVCSize, coldStartAVCFrameRate)
			settled := assertTheJoinServesEveryPositionItAdvertises(t, r.Harness, r.video, positions)
			// The join is a slate → live seam, and on a feed with B-frames it
			// overlapped by the reorder depth while live positions decoded before
			// d·N (dev-304).
			requireOnePositionOfMedia(t, r.Harness, transport+" after the join", positions)

			metrics, err := r.metrics()
			if err != nil {
				t.Fatalf("%s: scraping metrics after the join: %v", transport, err)
			}
			values := ParseMetrics(metrics)
			configurations := len(recordsOfType(timelineRecords(t, r.Harness), "configuration.opened"))
			switch {
			case join == "adopted" && values[adoptedSeries] < 1:
				t.Errorf("%s: %s = %v after a join that opened a new init; the boundary is in the "+
					"playlist and the channel did not count it:\n%s",
					transport, adoptedSeries, values[adoptedSeries], metrics)
			case join == "absorbed" && (values[adoptedSeries] != 0 || configurations != 1):
				t.Errorf("%s: the join kept the declared init, and counted %s = %v with %d "+
					"configuration.opened records; an absorbed join opens no Configuration:\n%s",
					transport, adoptedSeries, values[adoptedSeries], configurations, metrics)
			}
			// The audio half opens no boundary: the declaration's one channel
			// at 48 kHz gives a synthesised AudioSpecificConfig byte-identical
			// to ffmpeg's, which is why every arm's feed is mono (dev-77).
			//
			// **One absorbed adoption on CMAF-Ingest, and none on the other
			// three.** Measured on 2026-09-21: the three transport-stream arms
			// count nothing at all on the audio track, and the CMAF-Ingest arm
			// counts exactly one `absorbed` — a change the channel took
			// without redefining the init, which is what "absorbed" means
			// (ADR-0008's response set) and is why it costs no boundary and no
			// discontinuity. It is the encoder's own init segment arriving
			// rather than records lifted off a transport stream, so something
			// in the sample entry differs in a way that is not init-defining.
			// The row is asserted as measured: an `adopted` or a `rate` on the
			// audio track would be a boundary this scenario says there is not.
			for _, outcome := range []string{"absorbed", "adopted", "rate"} {
				series := fmt.Sprintf(
					`open_origin_format_adoptions_total{channel="ladder",outcome=%q,track=%q}`,
					outcome, r.audio)
				got := values[series]
				if outcome == "absorbed" && transport == "cmaf-ingest" {
					if got > 1 {
						t.Errorf("%s: %s = %v, want at most the one absorbed change this door's "+
							"own init segment brings", transport, series, got)
					}
					continue
				}
				if got != 0 {
					t.Errorf("%s: %s = %v, want 0 — the declared mono AAC matches what the encoder "+
						"sends", transport, series, got)
				}
			}
			if restarts := values[`open_origin_channel_restarts_total{channel="ladder"}`]; restarts != 0 {
				t.Errorf("%s: channel_restarts_total = %v across the join; adoption is a "+
					"reconfiguration and not a restart", transport, restarts)
			}
			after := timelineRecords(t, r.Harness)
			if reopened, closed := recordsOfType(withoutFillerJoins(after), "filler.opened"), recordsOfType(withoutFillerJoins(after), "filler.closed"); len(reopened) != 1 || len(closed) != 1 {
				t.Errorf("%s: %d filler.opened and %d filler.closed records, want exactly one of "+
					"each — a cold start is one span, ended once", transport, len(reopened), len(closed))
			}
			// A healthy join goes FILLER → LIVE. Its tracks' fills end a few
			// frames apart, and a poll between the two used to read DEGRADED
			// for one poll on a feed that had lost nothing (dev-319).
			var states []string
			for _, record := range recordsOfType(after, "state.change") {
				state, _ := record.Payload["state"].(string)
				states = append(states, state)
			}
			if slices.Contains(states, "DEGRADED") {
				t.Errorf("%s: the channel read DEGRADED across a healthy cold-start join; "+
					"state.change sequence %v", transport, states)
			}

			dir := r.persistReport("matrix-cold-start-"+transport, map[string]any{
				"transport": transport, "toSlate": toSlate.String(), "bound": coldStartBound.String(),
				"heldForStart": sinceStart.String(), "strictStartDeadline": strictStartDeadline.String(),
				"synthesisedInit": synthesised, "adoptedInit": adopted, "join": join,
				"slatePolls": slate.polls, "slateGapPolls": slate.gaps,
				"boundaryPositionSettled": settled.String(),
			})
			t.Logf("%s: cold start → slate %s (bound %s) → held to %s → join %s → %s; "+
				"evidence in %s", transport, toSlate, coldStartBound, sinceStart, join, adopted, dir)
			r.Close()
		})
	}
}

// assertTheRouteIsStillOffered is the cold start's route reading, taken after
// the strict start deadline and before the encoder arrives.
//
// Two readings, neither conclusive alone and both weaker than the third, which
// is not in this function: the encoder joins next, and a join that is
// admitted, bound and adopted is the route proved alive three times over. The
// refusal family has to be read *before* that, since an encoder that was
// refused would move it and one that was routed would not; /api/streams
// renders the routing key the node is waiting on, which is the runbook's own
// instruction for settling a route refusal but renders for a dead channel too.
func (r *matrixRun) assertTheRouteIsStillOffered(t *testing.T) {
	t.Helper()
	metrics, err := r.metrics()
	if err != nil {
		t.Fatalf("scraping metrics for the refusal reading: %v", err)
	}
	for name, value := range ParseMetrics(metrics) {
		if !strings.HasPrefix(name, "open_origin_ingest_refusals_total{") || value == 0 {
			continue
		}
		t.Fatalf("%s: a door refused something before anything reached it: %s = %v. A cold-started "+
			"channel must hold its route through the start deadline (dev-168, user guide §6.5):\n%s",
			r.transport, name, value, metrics)
	}
	readout, body, err := streamsChannel(r.Harness, "ladder")
	if err != nil {
		t.Fatalf("reading /api/streams: %v\n%s", err, body)
	}
	if len(readout.Inputs) != 1 {
		t.Fatalf("/api/streams renders %d inputs for a channel declaring one:\n%s",
			len(readout.Inputs), body)
	}
	input := readout.Inputs[0]
	if input.Transport != r.wire() {
		t.Fatalf("/api/streams renders the input as %s, want %s — the node is not waiting on the "+
			"transport the encoder is about to use:\n%s", input.Transport, r.wire(), body)
	}
	// The endpoint carries the routing key the encoder will present, and the
	// assertion is that it carries *something* addressable rather than the
	// empty rendering an input with no peer used to have (dev-155's trap, which
	// each door has its own version of).
	want := map[string]string{"udp": "127.0.0.1", "srt": matrixStreamID,
		"ertmp": matrixApp, "cmaf-ingest": matrixIngestPath}[r.transport]
	if !strings.Contains(input.Endpoint, want) {
		t.Errorf("/api/streams renders the waiting %s input as %q, which does not name the %q a "+
			"joining encoder has to match:\n%s", r.transport, input.Endpoint, want, body)
	}
	// An operator deciding whether two nodes can be byte-identical reads exactly
	// this — and what it answers is the channel's anchor, not the door.
	// scenarioDocument declares no anchorSource, so all four transports answer
	// false here, the CMAF-Ingest one included: this node estimates the grid
	// from arrival on every one of them. It read true for cmaf-ingest until
	// dev-248, which was the door answering a question about the timing stage.
	if input.TimelineInherited {
		t.Errorf("/api/streams says timelineInherited=true for a %s input on a channel that "+
			"declares no anchorSource, and whose grid is therefore estimated from arrival (dev-248)",
			r.transport)
	}
	if strings.Contains(body, rtmpLaneStreamKey) || strings.Contains(body, srtLanePassphrase) {
		t.Fatalf("/api/streams carries a configured credential (OPS-5):\n%s", body)
	}
	t.Logf("%s: the door is still routing %s; no refusal, /api/streams renders it",
		r.transport, input.Endpoint)
}
