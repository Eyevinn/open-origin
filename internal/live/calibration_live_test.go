//go:build live

package live

import (
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// The calibration lane (OPS-1): one transport at one channel count, measured
// from outside the node, so that internal/hub/cost.go's per-input terms are
// numbers with a run behind them rather than numbers priced ahead of a
// transport's arrival.
//
// **Why this is a lane of its own and not an arm of `make scale-load`.** The
// scale lanes measure a node: fifty channels, one encoder, a fan-out relay, and
// a report whose subject is growth. This measures a *difference*: the same
// reference channel over four transports, one arm at a time, on one machine in
// one run. The two have almost nothing in common but the two functions that
// take the reading — waitForSettledRSS and measurePerChannelCost — and this
// lane reuses those rather than copying them, because a second copy of a
// settle decision is a second thing to keep honest (dev-150's whole history).
//
// **Why one arm per process.** Four transports at two channel counts is eight
// arms, and two arms in one process would share an RSS. The transport is named
// by the environment and the recipe runs the eight in sequence, which is also
// what makes the run auditable: eight report directories under LIVE_REPORT_DIR,
// each with its own node.log, feed.log and report.json.
//
// **Why one feeder process for the fan-out arms.** Twenty ffmpegs measure
// twenty encoders — the scale lane's own words. So the three transport-stream
// arms are fed by one ffmpeg replaying the committed capture with `-c copy` to
// twenty outputs: one read, one pace, twenty muxers, no encode. Every channel
// then receives the same bytes at the same instant, which is startSRTIdentityFeed's
// design and for the same reason — the measurement must be of the transport and
// not of an encoder.

const (
	// calibrationSettleCap and calibrationCostWindow are the scale lanes' own,
	// named here so that a reader of this file does not have to hold that
	// they are: the settle decision and the window a per-channel figure is a
	// difference over are properties of the *measurement*, not of the lane,
	// and taking them at two different lengths in two lanes would make the
	// twenty-channel UDP arm here incomparable with `make scale-soak`'s.
	calibrationSettleCap   = scaleSettleCap
	calibrationCostWindow  = scaleCostWindow
	calibrationStartupWait = 3 * time.Minute
)

// calibrationRun is one arm: the node, the one feeder chain behind it, and the
// channel count the reading is divided by.
type calibrationRun struct {
	*Harness
	spec  calibrationNode
	posts []*Process
	// origin is the hls-pull arm's HLS origin, which startFeeders hands to feed
	// so that its log is kept as the feed's evidence.
	origin *Process
	// fixture is the CMAF-Ingest and hls-pull arms' fixture directory
	// (calibrationFixture).
	fixture string
}

// meter is how this lane borrows the scale lane's two measurement functions
// without borrowing its feed chain.
//
// A scaleRun whose only populated fields are the ones those two functions read:
// the Harness they take t and the node's pid from, and a spec whose channel
// count is what a per-channel figure is divided by. It is a view and not a
// second run — nothing here starts a relay, and nothing there is called.
func (r *calibrationRun) meter() *scaleRun {
	return &scaleRun{Harness: r.Harness, spec: scaleNode{Inputs: make([]int, r.spec.Channels)}}
}

// reserveCalibrationReservation reserves the ports one arm needs, into the same
// portReservation every other lane uses: control and public always, the one
// door this transport binds, and — for the udp arm alone — one input port per
// channel.
//
// Per transport rather than always-all, because a reserved port is a number
// held out of the kernel's pool for the length of a fourteen-minute arm, and
// twenty-one of them held by an arm that binds one door would be twenty free
// numbers no other harness could have.
func reserveCalibrationReservation(t *testing.T, transport string, channels int) (*portReservation, int, []int) {
	t.Helper()
	portHandover.Lock()
	defer portHandover.Unlock()
	r := &portReservation{tcp: map[int]net.Listener{}, udp: map[int]*net.UDPConn{}, sinks: map[int]chan struct{}{}}
	streams := 2
	if transport == "ertmp" || transport == "cmaf-ingest" {
		streams = 3
	}
	stream := make([]int, 0, streams)
	for range streams {
		listener, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		port := listener.Addr().(*net.TCPAddr).Port
		r.tcp[port] = listener
		stream = append(stream, port)
	}
	datagrams := 0
	switch transport {
	case "udp":
		datagrams = channels
	case "srt":
		datagrams = 1
	}
	datagram := make([]int, 0, datagrams)
	for range datagrams {
		socket, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.ParseIP("127.0.0.1")})
		if err != nil {
			t.Fatal(err)
		}
		port := socket.LocalAddr().(*net.UDPAddr).Port
		r.udp[port] = socket
		datagram = append(datagram, port)
	}
	r.ports = Ports{Control: stream[0], Public: stream[1]}
	switch transport {
	case "udp":
		return r, 0, datagram
	case "srt":
		r.ports.SRT = datagram[0]
		return r, datagram[0], nil
	case "hls-pull":
		// No door and no input port: the node dials the origin out.
		return r, 0, nil
	case "ertmp":
		r.ports.RTMP = stream[2]
		return r, stream[2], nil
	default:
		r.ports.CMAFIngest = stream[2]
		return r, stream[2], nil
	}
}

// startCalibrationRun brings up one arm and returns once the node is serving.
// Every channel reaching LIVE is the caller's assertion, not this function's.
func startCalibrationRun(t *testing.T, transport string, channels int, thumbnails bool, window string) *calibrationRun {
	t.Helper()
	h := &Harness{t: t, tmp: shortTempDir(t),
		control: &http.Client{Timeout: 10 * time.Second},
		public:  &http.Client{Timeout: 10 * time.Second}}
	// The one line every node this harness starts logs on the way up. The spill
	// warning the template-driven harness declares does not apply: this
	// document sets no segDir.
	h.expectsWarning("the control plane is unauthenticated",
		"the generated calibration document binds the control plane to loopback with no token, which MON-10 allows there")
	run := &calibrationRun{Harness: h}
	// The one HLS origin every hls-pull channel pulls, up before the document
	// is rendered because its URL is in it. It is outside the measured pid, as
	// the TS arms' one ffmpeg is, and its ladder is the one video rendition at
	// the reference channel's bandwidth beside the fixture's audio.
	if transport == "cmaf-ingest" || transport == "hls-pull" {
		run.fixture = calibrationFixture(t)
	}
	masterURL := ""
	if transport == "hls-pull" {
		masterURL, run.origin = startHLSOriginProcess(t, calibrationOriginArgs(run.fixture)...)
	}
	// Registered before Close and therefore run after it, because cleanups are
	// LIFO: the teardown sweep scrapes /metrics with the node still up and the
	// feed still arriving, and a feeder stopped first would hand it a node that
	// had just lost every input.
	t.Cleanup(run.stopFeeders)
	t.Cleanup(h.Close)
	h.configPath = filepath.Join(h.tmp, "scenario.cue")

	for attempt := 1; attempt <= 3; attempt++ {
		run.stopFeeders()
		h.reservation.release()
		reservation, door, inputs := reserveCalibrationReservation(t, transport, channels)
		h.reservation, h.ports = reservation, reservation.ports
		run.spec = calibrationNode{Transport: transport,
			Control: h.ports.Control, Public: h.ports.Public, Door: door,
			MasterURL: masterURL, SegDir: h.tmp, UDPPorts: inputs, Channels: channels, Thumbnails: thumbnails, Window: window}
		h.nodePorts = append([]int{h.ports.Control, h.ports.Public}, inputs...)
		if door != 0 {
			h.nodePorts = append(h.nodePorts, door)
		}
		h.controlBase = fmt.Sprintf("http://127.0.0.1:%d", h.ports.Control)
		h.publicBase = fmt.Sprintf("http://127.0.0.1:%d", h.ports.Public)
		run.writeCredentials()
		if err := os.WriteFile(h.configPath, calibrationDocument(run.spec), 0o600); err != nil {
			t.Fatal(err)
		}

		// The enforced order, with the exception the three contribution
		// transports all make: on udp the feed is producing before the origin
		// starts, and on a connection-oriented door the node is the side that
		// binds, so there is nothing to dial until it is up (startSRTFeed).
		if transport == "udp" {
			run.startFeeders()
		}
		if h.startNode(30 * time.Second) {
			if transport != "udp" {
				run.startFeeders()
			}
			return run
		}
		log := processText(h.node)
		if !strings.Contains(log, "address already in use") || attempt == 3 {
			t.Fatalf("open-origin did not start on attempt %d\n%s", attempt, h.diagnostics("startup", nil))
		}
		stopProcess(h.node)
		h.node = nil
	}
	t.Fatal("unreachable")
	return nil
}

// writeCredentials writes the secrets the rendered document points at, before
// the node starts.
//
// Before, and not lazily, on the rule every contribution template here already
// keeps: a #SecretRef is resolved once, at bind, so a file that arrived later
// would be a startup failure rather than a late success. With a trailing
// newline on purpose — that is what a secret mount writes, and
// config.ResolveSecret trims it for a file reference precisely so a credential
// off by a "\n" cannot fail in the least diagnosable way there is.
func (r *calibrationRun) writeCredentials() {
	r.t.Helper()
	switch r.spec.Transport {
	case "srt":
		if err := os.WriteFile(filepath.Join(r.tmp, "srt-passphrase"),
			[]byte(srtLanePassphrase+"\n"), 0o600); err != nil {
			r.t.Fatal(err)
		}
	case "ertmp":
		for index := range r.spec.Channels {
			if err := os.WriteFile(filepath.Join(r.tmp, calibrationStreamKeyFile(index)),
				[]byte(calibrationStreamKey(index)+"\n"), 0o600); err != nil {
				r.t.Fatal(err)
			}
		}
	}
}

// calibrationStreamKey is channel index's eRTMP stream key. A literal in the
// test and a file reference in the document, for rtmpLaneStreamKey's reason: a
// committed document must not carry a credential (OPS-5), so the harness writes
// it where the document points.
func calibrationStreamKey(index int) string {
	return fmt.Sprintf("open-origin-calibration-key-%02d", index)
}

// calibrationOutputs is the transport half of the one feeder's command line:
// one `-f <container> <url>` per channel, all fed from the same decoded-nothing
// input.
func (r *calibrationRun) calibrationOutputs() []string {
	var args []string
	for index := range r.spec.Channels {
		args = append(args, "-map", "0", "-c", "copy")
		switch r.spec.Transport {
		case "udp":
			args = append(args, "-f", "mpegts",
				fmt.Sprintf("udp://127.0.0.1:%d?pkt_size=1316", r.spec.UDPPorts[index]))
		case "srt":
			// latency and passphrase as the door declares them, and the
			// streamid the channel's input matches exactly: a near miss reaches
			// no input at all, which on a twenty-channel arm would read as a
			// cheap transport rather than as a routing mistake.
			args = append(args, "-f", "mpegts",
				fmt.Sprintf("srt://127.0.0.1:%d?mode=caller&latency=120000&streamid=%s&passphrase=%s&pkt_size=1316",
					r.spec.Door, calibrationStreamID(index), srtLanePassphrase))
		case "ertmp":
			// -f flv before the URL, because rtmp:// is the one container
			// ffmpeg will not infer from a scheme.
			args = append(args, "-f", "flv",
				fmt.Sprintf("rtmp://127.0.0.1:%d/ladder/%s", r.spec.Door, calibrationStreamKey(index)))
		}
	}
	return args
}

// startFeeders starts the arm's feed: one ffmpeg for the three
// transport-stream arms, and one test/cmafposter per channel for the
// CMAF-Ingest arm.
//
// **One encode, `-c copy` to every channel.** Twenty encoders would put twenty
// encoders' cost on the machine beside the node being measured, so one ffmpeg
// encodes 720p25 H.264 with AAC — the reference channel's own shape — at a GOP
// of exactly d, and a second copies that one stream to every channel's output.
// The node is measured from outside by its own pid, so the one encoder is
// contention every arm carries alike, and no arm's figure.
//
// It was the committed 6 s capture replayed with `-stream_loop -1` until
// 2026-10-14, and that feed no longer measures a channel: the capture's audio
// outlasts its video, so each pass restarts the video 37 ms late and the IDRs
// walk off the grid's position boundaries. Measured on the 1-channel udp arm
// (dev-485): v720 DEGRADED twelve seconds in, its positions missing for minutes at
// a time, and 13,688 units dropped at the packager edge over the arm. The
// senders that still loop the capture replay loopableCapture's copy, whose
// laps continue on the lattice (dev-1394).
//
// **The CMAF-Ingest arm cannot share that feeder, and carries its media
// anyway.** Interface 1 carries CMAF fragments over chunked POSTs, not a
// transport stream, so its feeder is this repository's own poster, reading a
// fixture cut at run time from the same encode (calibrationFixture), and the
// hls-pull arm's origin serves that fixture too. Until dev-1320 both read
// test/cmafposter/testdata, 1.21 Mbit/s against the encode's 3.13, and the
// ratio measured the bit rate rather than the transport. `-wallclock` because a
// poster replaying a fixture at its own pace would deliver a measurement's
// worth of media in seconds.
func (r *calibrationRun) startFeeders() {
	r.t.Helper()
	if r.spec.Transport == "hls-pull" {
		// Nothing to start: the origin is already up (startCalibrationRun) and
		// the node pulls it. Its log is the feed's evidence.
		r.feed = r.origin
		return
	}
	if r.spec.Transport == "cmaf-ingest" {
		r.WaitFor(20*time.Second, "the node's cmafIngest door to name the address it bound",
			func() (bool, string, error) {
				log := processText(r.node)
				return strings.Contains(log, fmt.Sprintf("cmafIngest=127.0.0.1:%d", r.spec.Door)), log, nil
			})
		for index := range r.spec.Channels {
			poster := startProcess(r.t, fmt.Sprintf("cmafposter %02d", index), "go",
				calibrationPosterArgs(r.spec.Door, index, r.fixture)...)
			r.posts = append(r.posts, poster)
			// The first poster is the one whose readiness is waited on: they
			// are the same program reading the same fixture, so a second one
			// that could not read it would fail the channel's own wait below
			// rather than hide.
			if index == 0 {
				r.feed = poster
				r.WaitFor(60*time.Second, "the first poster to read its fixture and start posting",
					func() (bool, string, error) {
						log := processText(poster)
						return strings.Contains(log, "tracks from"), log, nil
					})
			}
		}
		return
	}

	if door := r.spec.Door; door != 0 {
		name := "srt"
		if r.spec.Transport == "ertmp" {
			name = "rtmp"
		}
		r.WaitFor(20*time.Second, fmt.Sprintf("the node's %s door to name the address it bound", name),
			func() (bool, string, error) {
				log := processText(r.node)
				return strings.Contains(log, fmt.Sprintf("%s=127.0.0.1:%d", name, door)), log, nil
			})
	}
	segment, err := time.ParseDuration(scaleSegmentDuration)
	if err != nil {
		r.t.Fatal(err)
	}
	encode := append([]string{"ffmpeg", "-hide_banner", "-loglevel", "error", "-re"}, calibrationEncode(segment)...)
	pipe := calibrationPipeContainer(r.spec.Transport)
	encode = append(encode, "-f", pipe, "-")
	fanout := calibrationFanout(pipe, r.calibrationOutputs())
	r.feed = startProcess(r.t, "ffmpeg calibration encode and fan-out", "bash", "-c",
		shellWords(encode)+" | "+shellWords(fanout))
	r.WaitFor(60*time.Second, "the feeder's progress", func() (bool, string, error) {
		log := processText(r.feed)
		return strings.Contains(log, "frame="), log, nil
	})
}

// calibrationFixture writes calibrationFixtureCommands' fixture into a
// directory of the test's own and returns it.
func calibrationFixture(t *testing.T) string {
	t.Helper()
	segment, err := time.ParseDuration(scaleSegmentDuration)
	if err != nil {
		t.Fatal(err)
	}
	window, err := time.ParseDuration(scaleWindow)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	for _, track := range []string{"stream0", "stream1"} {
		if err := os.Mkdir(filepath.Join(dir, track), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, command := range calibrationFixtureCommands(dir, segment, window) {
		cmd := exec.Command(command[0], command[1:]...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("deriving the CMAF fixture: %v\n%s\n%s", err, strings.Join(command, " "), out)
		}
	}
	return dir
}

// shellWords quotes each argument for bash, so a URL's & and ? reach ffmpeg as
// written.
func shellWords(args []string) string {
	quoted := make([]string, len(args))
	for i, arg := range args {
		quoted[i] = "'" + strings.ReplaceAll(arg, "'", `'\''`) + "'"
	}
	return strings.Join(quoted, " ")
}

func (r *calibrationRun) stopFeeders() {
	for _, poster := range r.posts {
		stopProcess(poster)
		r.retired = append(r.retired, poster)
	}
	r.posts = nil
	if r.spec.Transport != "cmaf-ingest" {
		stopProcess(r.feed)
	}
	r.feed = nil
}

// waitForEveryCalibrationChannel waits until every generated channel is LIVE,
// and names the ones that are not.
func (r *calibrationRun) waitForEveryCalibrationChannel(timeout time.Duration) {
	r.t.Helper()
	meter := r.meter()
	r.WaitFor(timeout, fmt.Sprintf("all %d channels LIVE", r.spec.Channels),
		func() (bool, string, error) {
			states, err := meter.channelStates()
			if err != nil {
				return false, "", err
			}
			var wrong []string
			for index := range r.spec.Channels {
				name := string(scaleChannelName(index))
				if states[name] != "LIVE" {
					wrong = append(wrong, fmt.Sprintf("%s=%s", name, orDash(states[name])))
				}
			}
			return len(wrong) == 0, fmt.Sprintf("%d not there: %s", len(wrong), strings.Join(wrong, " ")), nil
		})
}

// TestThePerChannelCostOfOneTransport is one arm of the calibration run.
//
// It asserts nothing about the numbers. That is the point, and it is dev-147's
// own: a lane that failed when SRT cost more than a named figure would be a
// lane asserting the constant it exists to produce. What it does assert is that
// the arm is a *measurement* — every channel LIVE, the RSS settled rather than
// still climbing, and the reading taken as a difference over a stated window
// from outside the process — because a reading taken during a fill is a number
// that means nothing and the first version of the scale lane took one (dev-150).
func TestThePerChannelCostOfOneTransport(t *testing.T) {
	if os.Getenv("CALIBRATE") == "" {
		t.Skip("set CALIBRATE=1 to run the calibration arm (make calibrate-weights)")
	}
	transport := os.Getenv("CALIBRATE_TRANSPORT")
	if transport == "" {
		t.Fatal("CALIBRATE_TRANSPORT must name one of udp, srt, ertmp, cmaf-ingest, hls-pull")
	}
	channels, err := strconv.Atoi(os.Getenv("CALIBRATE_CHANNELS"))
	if err != nil || channels < 1 {
		t.Fatalf("CALIBRATE_CHANNELS must be a positive integer, got %q", os.Getenv("CALIBRATE_CHANNELS"))
	}

	// CALIBRATE_THUMBNAILS=1 is the thumbnails arm (dev-485): the same reference
	// channel with `thumbnails: true`, so its slope less its transport arm's is
	// what the image track costs.
	thumbnails := os.Getenv("CALIBRATE_THUMBNAILS") == "1"

	// CALIBRATE_WINDOW is the window every channel writes, unset for the arm's
	// own (calibrationNode.window): scaleWindow, or the image playlist's minimum
	// on a thumbnails arm (dev-1162). The thumbnails term is priced against a udp
	// arm on the thumbnails arm's window, CALIBRATE_WINDOW=94s, because the ring
	// holds the whole window and a longer one is not the image track's cost.
	window := os.Getenv("CALIBRATE_WINDOW")
	if _, err := time.ParseDuration(window); window != "" && err != nil {
		t.Fatalf("CALIBRATE_WINDOW must be a duration such as 94s, got %q", window)
	}

	run := startCalibrationRun(t, transport, channels, thumbnails, window)
	offered := time.Now()
	run.declareTheJoinSpread()
	run.waitForEveryCalibrationChannel(calibrationStartupWait)
	t.Logf("%d %s channels reached LIVE in %s", channels, transport, time.Since(offered).Round(time.Second))

	meter := run.meter()
	settled := meter.waitForSettledRSS(calibrationSettleCap)
	cost := meter.measurePerChannelCost(calibrationCostWindow)
	cost["transport"] = transport
	cost["thumbnails"] = thumbnails
	cost["rssSettle"] = settled
	cost["context"] = run.calibrationContext()
	t.Logf("CALIBRATION %s thumbnails=%t at %d channels: %v", transport, thumbnails, channels, cost)
	run.reportDroppedUnits()
	if thumbnails {
		run.requireTilesWereDecoded()
	}
	t.Logf("the arm's evidence is under %s", run.persistReport("calibration", cost))
}

// declareTheJoinSpread declares the one zero-tolerance counter this rig moves,
// with the mechanism rather than with a shrug — measured on the twenty-channel
// SRT arm of 2026-09-16, which is where it first appeared.
//
// **One feeder, twenty connections, and they cannot join at the same instant.**
// The three contribution transports each complete a handshake before a byte of
// payload moves, and an encrypted SRT handshake is the slowest of them: the
// twenty connections of that arm were routed over a **26 ms spread**
// (19:01:19.163 to .189, every one `encrypted=true`). The feeder's twenty
// outputs all started with the process, so a channel whose handshake finished
// 19 ms late joins an already-running transport stream **mid-PES** — about
// 3.5 KB in at 1.5 Mbit/s — and the demux drops that one partial packet and says
// so. One channel of twenty did, for 17 units; the other nineteen were clean,
// and the twenty-channel *UDP* arm was clean throughout, because there is no
// handshake to finish late.
//
// It is declared rather than tolerated silently, and the value is read back into
// the arm's own log below, so a run where this became a *large* number would be
// visible as the number rather than as a passing teardown. What it must not do
// is fail the arm: the reading this lane exists to take is complete before the
// sweep runs, and a cost measurement thrown away over a join artefact is a
// quarter of an hour of machine time thrown away with it.
func (r *calibrationRun) declareTheJoinSpread() {
	r.t.Helper()
	if !calibrationJoinsMidStream(r.spec.Transport, r.spec.Channels) {
		return
	}
	r.expectsDiscards("ingest-demux",
		"one feeder and N connections that cannot complete their handshakes at the same instant: "+
			"a channel that joins the already-running feed mid-PES drops that one partial packet")
}

// reportDroppedUnits reads the declared counter back, so that the arm's log
// carries the number rather than only the permission.
func (r *calibrationRun) reportDroppedUnits() {
	r.t.Helper()
	body, err := r.metrics()
	if err != nil {
		r.t.Logf("could not read the dropped-units counter at the end of the arm: %v", err)
		return
	}
	total, channels := 0.0, 0
	for name, value := range ParseMetrics(body) {
		// The ingest edge only: a stage edge has a series per track (dev-768),
		// and this counts channels.
		if strings.HasPrefix(name, "open_origin_dropped_units_total{") &&
			strings.Contains(name, fmt.Sprintf(`edge=%q`, calibrationDropEdge(r.spec.Transport))) && value > 0 {
			total += value
			channels++
		}
	}
	r.t.Logf("units dropped at the ingest edge over the whole arm: %.0f, on %d of %d channels "+
		"(the join spread; see declareTheJoinSpread)", total, channels, r.spec.Channels)
}

// requireTilesWereDecoded is what makes a thumbnails arm a measurement of the
// decode: a stage that wrote only blank sheets, because every tile position
// opened without an IDR or every decode failed, would price a JPEG encode of
// black and call it the image track. So every channel's failures counter is
// read back and must be zero, and the first channel's image track must be
// writing sheets, whose tiles the hermetic tests and the thumbnail lanes hold
// to being decoded pictures.
func (r *calibrationRun) requireTilesWereDecoded() {
	r.t.Helper()
	body, err := r.metrics()
	if err != nil {
		r.t.Fatalf("reading the thumbnail failures at the end of the arm: %v", err)
	}
	failed, series := 0.0, 0
	for name, value := range ParseMetrics(body) {
		if strings.HasPrefix(name, "open_origin_thumbnail_failures_total{") {
			failed += value
			series++
		}
	}
	if series == 0 || failed != 0 {
		r.t.Fatalf("the thumbnails arm's tiles: %.0f failures over %d series; the arm did not measure decoding", failed, series)
	}
	video, _ := calibrationTrackNames(r.spec.Transport)
	playlist := fmt.Sprintf("%s/channels/%s/hls/%s-thumbs.m3u8", r.publicBase, scaleChannelName(0), video)
	// Two sheets' spans (3k·d is 30 s on this grid): on a 20 s window a sheet
	// is listed only while its last tile is inside it, so a read can fall
	// between two.
	segment, err := time.ParseDuration(scaleSegmentDuration)
	if err != nil {
		r.t.Fatal(err)
	}
	grid := api.GridConfig{Timescale: int64(time.Second), SegmentDuration: int64(segment)}
	r.WaitFor(2*time.Duration(timing.SheetSpan(grid))*segment, "a sheet listed on "+string(scaleChannelName(0)),
		func() (bool, string, error) {
			listed, status, err := r.get(r.public, playlist)
			return err == nil && status == 200 && strings.Contains(string(listed), ".jpg"), string(listed), nil
		})
	r.t.Logf("thumbnail failures over the whole arm: 0 across %d series; %s lists sheets", series, playlist)
}

// calibrationContext is what a calibration number means nothing without: a
// per-channel cost is a fact about a machine, a feed and a channel shape rather
// than about open-origin, so the three travel with the numbers in the same
// report. It is measurementContext's counterpart for a lane whose feed is not
// an encoder.
func (r *calibrationRun) calibrationContext() map[string]any {
	host, _ := os.Hostname()
	feed := "one ffmpeg encoding testsrc2 1280x720p25 (libx264 veryfast, 3 Mbit/s, GOP d) and AAC, piped to " +
		"one ffmpeg copying it with -c copy to one output per channel"
	encoder := "one libx264 encode for every channel, outside the measured pid"
	switch r.spec.Transport {
	case "cmaf-ingest":
		feed = "one test/cmafposter -wallclock per channel over one window of that encode, cut into CMAF fragments of d before the arm"
		encoder = "none during the arm: the fixture is encoded before the node starts"
	case "hls-pull":
		feed = "one test/cmafposter -serve hls origin over one window of that encode, cut into CMAF fragments of d, pulled by every channel"
		encoder = "none during the arm: the fixture is encoded before the node starts"
	}
	return map[string]any{
		"host": host, "transport": r.spec.Transport, "channels": r.spec.Channels, "thumbnails": r.spec.Thumbnails,
		"ladder": fmt.Sprintf("the reference channel: one %s input, one video track declared at %d bit/s and one audio track at %d bit/s, %s segments on a %s window",
			r.spec.Transport, scaleVideoBandwidth, scaleAudioBandwidth, scaleSegmentDuration, r.spec.window()),
		"feed":     feed,
		"encoder":  encoder,
		"settleAt": calibrationSettleCap.String(), "window": calibrationCostWindow.String(),
	}
}
