//go:build live

package live

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/hub"
)

// The two scale lanes (OPS-3, FR-10): `make scale-soak` watches twenty channels
// for a window, and `make scale-load` starts fifty and offers a fifty-first.
//
// Both are opt-in for the reason every long lane here is, and both are built on
// Harness rather than beside it. That is not tidiness: Harness.Close runs the
// teardown sweep, and assertQuiet scrapes /metrics once with no channel filter
// over the three zero-tolerance counters (quiet_live_test.go). So the criterion
// "zero open_origin_segments_refused_total node-wide" is answered by building on
// Harness and costs no code here. It could not have been answered from
// sample.py, whose every metric line is filtered through a single --channel
// regex: a twenty-channel soak gating on that column would be gating on one
// twentieth of the node.
//
// The configuration is generated in Go (scale_test.go, with the two facts about
// it that hold before anything starts). The feed is one encoder fanned out by
// hack/tsfeed/legrelay.py, because twenty ffmpegs measure twenty encoders.

// --- the run ----------------------------------------------------------------

// The lane's timings all live in the untagged half beside the channel counts
// (scale_test.go), so that the arithmetic over them -- the window floor a short
// run is refused by, the settle decision, and the `go test -timeout` each recipe
// budgets -- is checked on every `make check` rather than only when a lane is
// run. What stays here is what only the scenario means anything to.

// scaleChurnChannels is how many of the soak's twenty lose and regain their
// input. A subset rather than all of them, because two things are being asked at
// once: that churn does not leak, and that a node carrying twenty channels is not
// disturbed by three of them flapping.
const scaleChurnChannels = 3

// scaleRun is one scale lane's node, the single encoder behind it, and the
// relays between the two.
type scaleRun struct {
	*Harness
	spec scaleNode

	// fanout is the port the encoder sends to and the first-level relay reads.
	fanout int

	// ownRelay is, per channel index that has one, the second-level relay that
	// forwards to that channel alone, and the port it listens on. Killing one
	// cuts one channel's input and touches nothing else; a channel without one
	// is fed straight from the fan-out and cannot be interrupted on its own.
	ownRelay     map[int]*Process
	ownRelayPort map[int]int

	fanoutRelay *Process
}

// reserveScaleReservation reserves two TCP ports and as many UDP ports as the
// run needs, into the same portReservation every other lane uses, so a scale
// port is held bound from the instant the kernel picked it until its owner takes
// it. reservePorts' own eight-field struct does not scale past one channel; the
// numbers beyond Control and Public are returned as a slice instead.
func reserveScaleReservation(t *testing.T, datagrams int) (*portReservation, []int) {
	t.Helper()
	portHandover.Lock()
	defer portHandover.Unlock()
	r := &portReservation{tcp: make(map[int]net.Listener, 2), udp: make(map[int]*net.UDPConn, datagrams), sinks: map[int]chan struct{}{}}
	control := make([]int, 0, 2)
	for range 2 {
		listener, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		r.tcp[listener.Addr().(*net.TCPAddr).Port] = listener
		control = append(control, listener.Addr().(*net.TCPAddr).Port)
	}
	ports := make([]int, 0, datagrams)
	for range datagrams {
		socket, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.ParseIP("127.0.0.1")})
		if err != nil {
			t.Fatal(err)
		}
		port := socket.LocalAddr().(*net.UDPAddr).Port
		r.udp[port] = socket
		ports = append(ports, port)
	}
	r.ports = Ports{Control: control[0], Public: control[1]}
	return r, ports
}

// startScaleRun brings up channels channels, the ones named in ownRelay fed
// through a relay of their own, and returns once the node is serving. Every
// channel reaching LIVE is the caller's assertion, not this function's.
//
// node is scaleSoakNode or scaleLoadNode and never a scaleNode built here: the
// untagged half loads whatever those two produce on every `make check`, and a
// document shape assembled at the call site is one nothing checks until the
// lane runs.
func startScaleRun(t *testing.T, channels int, ownRelay []int, node scaleNodeFor) *scaleRun {
	t.Helper()
	h := &Harness{t: t, tmp: t.TempDir(),
		control: &http.Client{Timeout: 10 * time.Second},
		public:  &http.Client{Timeout: 10 * time.Second}}
	// The one line every node this harness starts logs on the way up. The spill
	// warning the template-driven harness also declares does not apply: this
	// document sets no segDir.
	h.expectsWarning("the control plane is unauthenticated",
		"the generated scale document binds the control plane to loopback with no token, which MON-10 allows there")
	run := &scaleRun{Harness: h, ownRelay: map[int]*Process{}, ownRelayPort: map[int]int{}}
	// Registered before Close and therefore run after it, because cleanups are
	// LIFO: the teardown sweep scrapes /metrics with the node still up and the
	// feed still arriving, and a relay stopped first would hand it a node that
	// had just lost every input.
	t.Cleanup(run.stopFeedChain)
	t.Cleanup(h.Close)
	h.configPath = filepath.Join(h.tmp, "scenario.cue")

	for attempt := 1; attempt <= 3; attempt++ {
		run.stopFeedChain()
		h.reservation.release()
		// One per channel, plus the port the encoder sends to, plus one for each
		// channel that gets a relay of its own.
		reservation, datagrams := reserveScaleReservation(t, channels+1+len(ownRelay))
		h.reservation, h.ports = reservation, reservation.ports
		inputs := datagrams[:channels]
		run.fanout = datagrams[channels]
		for i, index := range ownRelay {
			run.ownRelayPort[index] = datagrams[channels+1+i]
		}
		run.spec = node(h.ports.Control, h.ports.Public, inputs)
		h.nodePorts = append([]int{h.ports.Control, h.ports.Public}, inputs...)
		h.controlBase = fmt.Sprintf("http://127.0.0.1:%d", h.ports.Control)
		h.publicBase = fmt.Sprintf("http://127.0.0.1:%d", h.ports.Public)
		if err := os.WriteFile(h.configPath, scaleDocument(run.spec), 0o600); err != nil {
			t.Fatal(err)
		}

		// The enforced order every lane here keeps: the feed is producing before
		// the origin is started.
		run.startFanout()
		if h.startNode(30 * time.Second) {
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

// startFanout starts the single encoder and the relays under it: one first-level
// relay from the encoder to every channel that is fed directly, and one
// second-level relay per churn channel.
//
// The relays are child processes and cannot be handed an open socket, so their
// listening ports leave the reservation a few instructions before exec, under
// the hand-over read lock, exactly as the node's do.
func (r *scaleRun) startFanout() {
	r.t.Helper()
	encoder := r.videoEncoder()
	args := []string{"-hide_banner", "-loglevel", "error", "-re",
		"-f", "lavfi", "-i", "testsrc2=size=640x360:rate=25",
		"-f", "lavfi", "-i", "sine=frequency=1000:sample_rate=48000",
		"-map", "0:v", "-map", "1:a"}
	args = append(args, encoder...)
	args = append(args, "-c:a", "aac", "-b:a", "96k", "-f", "mpegts",
		fmt.Sprintf("udp://127.0.0.1:%d?pkt_size=1316", r.fanout), "-progress", "pipe:1", "-nostats")
	r.feed = startProcess(r.t, "ffmpeg fan-out source", "ffmpeg", args...)
	r.WaitFor(20*time.Second, "fan-out feed progress", func() (bool, string, error) {
		log := processText(r.feed)
		return strings.Contains(log, "frame="), log, nil
	})

	// A channel with no relay of its own is fed straight from the first-level
	// relay; one that has a relay gets that relay's port here instead.
	destinations := make([]string, 0, len(r.spec.Inputs))
	for index, port := range r.spec.Inputs {
		if relay, own := r.ownRelayPort[index]; own {
			destinations = append(destinations, strconv.Itoa(relay))
			continue
		}
		destinations = append(destinations, strconv.Itoa(port))
	}
	r.fanoutRelay = r.startRelay("legrelay fan-out", r.fanout, destinations...)
	for index := range r.ownRelayPort {
		r.restoreChannelInput(index)
	}
}

func (r *scaleRun) startRelay(name string, listen int, destinations ...string) *Process {
	r.t.Helper()
	portHandover.RLock()
	defer portHandover.RUnlock()
	r.reservation.yield(listen)
	args := append([]string{filepath.Join(repoRoot(r.t), "hack", "tsfeed", "legrelay.py"), strconv.Itoa(listen)}, destinations...)
	return startProcess(r.t, name, "python3", args...)
}

// cutChannelInput and restoreChannelInput are the churn. Killing a channel's own
// relay stops exactly one input: the encoder is untouched, every other channel's
// stream is untouched, and the channel's PTS never goes backwards -- which is
// why this is a relay and not a second encoder (hack/tsfeed/legrelay.py).
func (r *scaleRun) cutChannelInput(index int) {
	r.t.Helper()
	// A cut lands wherever the stream happens to be, so the last datagram the
	// node saw can be half a PES packet and the first after the restore can open
	// mid-packet. The demux drops that unit and says so once per branch. The two
	// counters this lane is actually about -- refusals and implausible PTS --
	// are untouched by it and stay at zero.
	r.expectsDiscards("ingest-demux",
		"cutting a channel's relay can leave the demux half a PES packet, which it drops")
	r.expectsWarning("a transport packet on this input could not be demuxed",
		"the same half a PES packet, announced once per branch")
	relay := r.ownRelay[index]
	stopProcess(relay)
	r.retired = append(r.retired, relay)
	delete(r.ownRelay, index)
	portHandover.RLock()
	defer portHandover.RUnlock()
	if err := r.reservation.reclaimUDP(r.ownRelayPort[index]); err != nil {
		r.t.Logf("relay port %d stays free while channel %d's input is cut: %v", r.ownRelayPort[index], index, err)
	}
}

func (r *scaleRun) restoreChannelInput(index int) {
	r.t.Helper()
	r.ownRelay[index] = r.startRelay(fmt.Sprintf("legrelay ch-%02d", index), r.ownRelayPort[index], strconv.Itoa(r.spec.Inputs[index]))
}

// stopFeedChain stops the encoder and every relay under it, newest first, and
// keeps their logs for the report.
func (r *scaleRun) stopFeedChain() {
	for index, relay := range r.ownRelay {
		stopProcess(relay)
		r.retired = append(r.retired, relay)
		delete(r.ownRelay, index)
	}
	if r.fanoutRelay != nil {
		stopProcess(r.fanoutRelay)
		r.retired = append(r.retired, r.fanoutRelay)
		r.fanoutRelay = nil
	}
	if r.feed != nil {
		stopProcess(r.feed)
		r.retired = append(r.retired, r.feed)
		r.feed = nil
	}
}

// --- what the lanes observe -------------------------------------------------

// channelStates reads every generated channel's state out of one /metrics
// scrape, so a twenty- or fifty-channel assertion costs one request rather than
// one per channel.
func (r *scaleRun) channelStates() (map[string]string, error) {
	body, err := r.metrics()
	if err != nil {
		return nil, err
	}
	states := map[string]string{}
	for name, value := range ParseMetrics(body) {
		if !strings.HasPrefix(name, `open_origin_channel_state{`) || value != 1 {
			continue
		}
		channel, state := labelOf(name, "channel"), labelOf(name, "state")
		if channel != "" && state != "" {
			states[channel] = state
		}
	}
	return states, nil
}

// labelOf lifts one label out of a ParseMetrics key, which keeps the whole
// `name{labels}` string as its key.
func labelOf(series, label string) string {
	_, after, found := strings.Cut(series, label+`="`)
	if !found {
		return ""
	}
	value, _, _ := strings.Cut(after, `"`)
	return value
}

// waitForEveryChannel waits until every generated channel is in one of the
// named states, and names the ones that are not.
func (r *scaleRun) waitForEveryChannel(timeout time.Duration, want ...string) {
	r.t.Helper()
	r.WaitFor(timeout, fmt.Sprintf("all %d channels in %s", r.spec.Channels(), strings.Join(want, " or ")),
		func() (bool, string, error) {
			states, err := r.channelStates()
			if err != nil {
				return false, "", err
			}
			var wrong []string
			for index := range r.spec.Channels() {
				name := string(scaleChannelName(index))
				state := states[name]
				if !slices.Contains(want, state) {
					wrong = append(wrong, fmt.Sprintf("%s=%s", name, orDash(state)))
				}
			}
			return len(wrong) == 0, fmt.Sprintf("%d not there: %s", len(wrong), strings.Join(wrong, " ")), nil
		})
}

func (r *scaleRun) waitForChannel(index int, timeout time.Duration, want string) {
	r.t.Helper()
	name := string(scaleChannelName(index))
	r.WaitFor(timeout, fmt.Sprintf("%s in %s", name, want), func() (bool, string, error) {
		states, err := r.channelStates()
		if err != nil {
			return false, "", err
		}
		return states[name] == want, name + "=" + orDash(states[name]), nil
	})
}

func orDash(state string) string {
	if state == "" {
		return "-"
	}
	return state
}

// scaleStream is the part of /api/streams these lanes read.
//
// Tracks and not the freshness map, because "producing" is the fact this lane
// asserts and the map cannot express it: a declared track that has never
// produced is missing from it entirely, indistinguishable there from a track the
// Configuration never declared (internal/monitor/streams.go).
//
// Budget decodes into hub.Budget itself -- the type the refusal is built from,
// whose fields the wire names in lower case and encoding/json matches
// case-insensitively -- so the assertion below is against the product's own
// arithmetic rather than a restatement of it.
type scaleStream struct {
	ID        string      `json:"id"`
	Lifecycle string      `json:"lifecycle"`
	State     string      `json:"state"`
	Reason    string      `json:"reason"`
	Budget    *hub.Budget `json:"budget"`
	Tracks    []struct {
		ID        string `json:"id"`
		Producing bool   `json:"producing"`
	} `json:"tracks"`
}

func (r *scaleRun) streams() []scaleStream {
	r.t.Helper()
	body, status, err := r.get(r.control, r.controlBase+"/api/streams")
	if err != nil || status != 200 {
		r.t.Fatalf("GET /api/streams: status=%d err=%v\n%s", status, err, body)
	}
	var envelope struct {
		Channels []scaleStream `json:"channels"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		r.t.Fatalf("decoding /api/streams: %v\n%s", err, body)
	}
	return envelope.Channels
}

// startSeries and stopSeries are the RSS/goroutine/fd series beside a cost
// measurement, from hack/tsfeed/sample.py -- the same sampler the soaks gate on.
//
// It is here and not only in the soak because the calibration report is what
// task #147 reads, and a per-channel megabyte figure taken as a difference of
// two `ps` readings is one number with nothing around it: the series is what
// says whether the node was flat while it was being measured. The sampler's own
// stdout is retired into the report directory beside node.log and feed.log.
func (r *scaleRun) startSeries() *Process {
	r.t.Helper()
	return startSamplerForChannel(r.t, r.Harness,
		int((scaleSettleCap + scaleCostWindow + time.Minute).Seconds()),
		string(scaleChannelName(0)), "v720", "a-main")
}

func (r *scaleRun) stopSeries(sampler *Process) growthSeries {
	r.t.Helper()
	stopProcess(sampler)
	r.retired = append(r.retired, sampler)
	return summariseGrowth(parseSamplerOutput(processText(sampler)))
}

// measurementContext is what a calibration number means nothing without. Task
// #147 turns these figures into weight constants, and a per-channel cost is a
// fact about a machine, an encoder and a channel shape rather than about
// open-origin -- so the three travel with the numbers in the same report.
//
// persistReport already records the SHA, the Go version and the ffmpeg banner;
// this is the half it cannot know.
func (r *scaleRun) measurementContext() map[string]any {
	host, _ := os.Hostname()
	return map[string]any{
		"host": host, "os": runtime.GOOS, "arch": runtime.GOARCH, "cpus": runtime.NumCPU(),
		"videoEncoder": strings.Join(r.videoEncoder(), " "),
		"ladder": fmt.Sprintf("one udp input, v720 video at %d bit/s and a-main audio at %d bit/s, %s segments on a %s window",
			scaleVideoBandwidth, scaleAudioBandwidth, scaleSegmentDuration, scaleWindow),
		"feed": "one ffmpeg at 640x360/25 fanned out by hack/tsfeed/legrelay.py",
	}
}

// nodeCPUSeconds is the node process's consumed CPU time, which is what a
// per-channel cost is a difference of.
func (r *scaleRun) nodeCPUSeconds() float64 {
	r.t.Helper()
	out, err := exec.Command("ps", "-o", "cputime=", "-p", strconv.Itoa(r.node.cmd.Process.Pid)).Output()
	if err != nil {
		r.t.Fatalf("reading the node's CPU time: %v", err)
	}
	seconds, err := parseCPUTime(string(out))
	if err != nil {
		r.t.Fatalf("%v", err)
	}
	return seconds
}

// measurePerChannelCost is what task #147 reads: a fraction of one core and a
// number of megabytes, per channel, over a settled interval. Both are
// differences taken from outside the process over a stated window, so neither is
// a first-second reading and neither includes the node's own start-up.
func (r *scaleRun) measurePerChannelCost(over time.Duration) map[string]any {
	r.t.Helper()
	startCPU := r.nodeCPUSeconds()
	startRSS := r.nodeRSSMB()
	time.Sleep(over)
	cpu, rss := r.nodeCPUSeconds()-startCPU, r.nodeRSSMB()
	channels := float64(r.spec.Channels())
	return map[string]any{
		"channels":           r.spec.Channels(),
		"overSeconds":        over.Seconds(),
		"cpuSeconds":         cpu,
		"coresPerChannel":    cpu / over.Seconds() / channels,
		"rssMBAtStartOfSpan": startRSS,
		"rssMB":              rss,
		// The whole process divided by its channels, so it carries the node's
		// own fixed cost as well. That is deliberate and is why both lanes
		// record it at twenty and at fifty: two points separate the per-channel
		// slope from the intercept, and one point cannot.
		"rssMBPerChannel": rss / channels,
	}
}

// waitForSettledRSS polls the node's RSS until it has stopped climbing, and is
// what a per-channel figure has to be taken after.
//
// A channel's RAM ring is empty when it opens and fills to its window over the
// following minute or two, and every declared track producing -- which is what
// the admission bound waits for -- is a long way before that. A cost measured
// from there charges the fill to the steady state: measured on twenty channels
// at 46 MB when the last track started producing and 281 MB two minutes later.
//
// Consecutive steps, and against an anchor rather than against the step before,
// because one flat step is not a settled process and the first version of this
// took it for one. `ps` RSS is not monotonic -- a GC cycle moves it either way
// -- so a single 15 s window can come in flat in the middle of a fill, which is
// exactly the reading this function was written to stop being taken. Holding
// within the tolerance of one anchor for scaleSettleFlatSteps steps also rules
// out the shape a step-against-previous test cannot see at all: a climb of just
// under the tolerance every step, which is flat forever and doubles in ten
// minutes.
//
// A process that stops growing at its high-water mark and hands no pages back
// satisfies the flat half forever and the descended half never, so there is a
// second exit -- scaleSettlePlateauSteps -- and the log line below names both,
// because "N of the 8 flat steps needed" was a half-truth for exactly the runs
// that most needed the whole one (#150).
//
// It reports rather than fails when the climb has not stopped inside the cap,
// because this is a measurement lane: a number the report says is a floor is
// more use to task #147 than no number at all. What it must not do is report a
// floor as a steady state, which is what settledRSS carries into the report.
func (r *scaleRun) waitForSettledRSS(limit time.Duration) settledRSS {
	r.t.Helper()
	started := time.Now()
	deadline := started.Add(limit)
	var tracker rssSettleTracker
	current := r.nodeRSSMB()
	tracker.observe(current)
	for time.Now().Before(deadline) {
		time.Sleep(scaleSettleStep)
		current = r.nodeRSSMB()
		if tracker.observe(current) {
			settled := tracker.record(true, current, time.Since(started))
			why := fmt.Sprintf("and back below the %.1f MB peak the wait saw", settled.PeakMB)
			if current >= settled.PeakMB*(1-scaleSettleTolerance) {
				why = fmt.Sprintf("held at the %.1f MB peak for longer than any fill this lane has recorded pausing for", settled.PeakMB)
			}
			r.t.Logf("the node's RSS settled at %.1f MB after %s: %d consecutive flat %s steps, %s",
				current, time.Since(started).Round(time.Second), settled.FlatSteps, scaleSettleStep, why)
			return settled
		}
	}
	// "did not settle" and not "was still climbing", and the movement is stated
	// rather than asserted (#183). The line used to say a process was climbing
	// on the strength of the wait having ended, and print the current reading
	// against the peak -- which are the same number both for a process that has
	// stopped at its high-water mark and for one creeping steadily upward. A
	// reader of a one-channel arm took the equality for flatness and the verdict
	// for a false negative; the process had grown 6 MB over the wait.
	record := tracker.record(false, current, time.Since(started))
	r.t.Logf("the node's RSS did not settle inside %s: %.1f MB against a %.1f MB peak, %+.1f MB on the %.1f MB "+
		"this wait started from, over %d move(s) of the tolerance anchor and %d consecutive flat %s steps; "+
		"the wait ends on %d flat steps *and* a reading under %.1f MB, or on %d flat steps at any reading at all, and this run reached neither; "+
		"the per-channel figures below are a floor, not a steady state",
		limit, current, record.PeakMB, current-record.FirstMB, record.FirstMB, record.AnchorMoves,
		record.FlatSteps, scaleSettleStep,
		scaleSettleFlatSteps, record.PeakMB*(1-scaleSettleTolerance), scaleSettlePlateauSteps)
	return record
}

func (r *scaleRun) nodeRSSMB() float64 {
	r.t.Helper()
	out, err := exec.Command("ps", "-o", "rss=", "-p", strconv.Itoa(r.node.cmd.Process.Pid)).Output()
	if err != nil {
		r.t.Fatalf("reading the node's RSS: %v", err)
	}
	kb, err := strconv.ParseFloat(strings.TrimSpace(string(out)), 64)
	if err != nil {
		r.t.Fatalf("reading the node's RSS from %q: %v", out, err)
	}
	return kb / 1024
}

// scaleWindowFrom reads one lane's window knob, and refuses by name a window too
// short to measure what the lane claims to measure.
func scaleWindowFrom(t *testing.T, variable string, fallback, floor time.Duration, why string) time.Duration {
	t.Helper()
	window := fallback
	if raw := os.Getenv(variable); raw != "" {
		seconds, err := strconv.Atoi(raw)
		if err != nil || seconds <= 0 {
			t.Fatalf("%s=%q is not a positive number of seconds", variable, raw)
		}
		window = time.Duration(seconds) * time.Second
	}
	if window < floor {
		t.Fatalf("%s=%s is below the %s this lane needs: %s", variable, window, floor, why)
	}
	return window
}

// --- make scale-soak --------------------------------------------------------

// TestTwentyChannelsSoakThroughChurnAndAFormatAdoption is OPS-3 at scale, and it
// is three claims in one window: a node carrying twenty channels does not grow,
// three of them losing and regaining their input does not make it grow, and a
// twenty-first thing happening -- one channel's encoder changing format under it
// -- does not either.
//
// The window defaults to three hours (SCALE_SOAK_SECONDS), which is a decision
// and not a reading of the requirement. OPS-3 says "multi-day" and the PRD's
// FR-10 spells it 72 h; the knob reaches those and the default does not, so the
// verification record this feeds must say the window it ran and mark OPS-3
// partial rather than satisfied. What three hours still buys is throughput: at
// twenty channels it is sixty channel-hours against `make filler-soak`'s two, so
// anything leaking per segment or per channel-second shows up with margin. What
// it gives up is the class that tracks wall clock rather than throughput --
// rotation boundaries, sequence rollovers, ticker-driven reconciliation.
//
// The floor below is what keeps that from being vacuous: a window that cannot
// hold two whole live -> filler -> live transits and one format adoption is
// refused by name rather than run.
func TestTwentyChannelsSoakThroughChurnAndAFormatAdoption(t *testing.T) {
	if os.Getenv("SCALE_SOAK") != "1" {
		t.Skip("the scale soak runs only through make scale-soak")
	}
	cycle := scaleChurnCycle
	window := scaleWindowFrom(t, "SCALE_SOAK_SECONDS", 3*time.Hour, scaleSoakFloor,
		fmt.Sprintf("two %s churn cycles, %s for the format adoption, and a %s tail for the closing assertions",
			cycle, scaleAdoptionBudget, scaleTail))

	// The churn subset is the first three; the format adoption is the last
	// channel, which is a different channel on purpose -- the criterion asks for
	// churn on a subset and an adoption on another. Each of the four is fed
	// through a relay of its own, because both operations are "this channel's
	// input and nobody else's" and the fan-out carries one stream to everybody.
	adopting := scaleSoakChannels - 1
	relayed := make([]int, 0, scaleChurnChannels+1)
	for index := range scaleChurnChannels {
		relayed = append(relayed, index)
	}
	relayed = append(relayed, adopting)
	run := startScaleRun(t, scaleSoakChannels, relayed, scaleSoakNode)
	// Both operations move a discard edge by design, and neither re-anchors: the
	// adoption's new Configuration closes its Interval reconfigured, which the
	// timing-reanchor edge counts as its event and open_origin_reanchors_total does
	// not (0 re-anchors on every channel in the run below, #1705).
	run.expectsFillerReturnDiscards(boundedByEvents, "each churned channel's return lands in positions the fill "+
		"wrote: 590 units of a-main and 276 of v720 on each of the three over 10 returns in the 900 s run on the trial box "+
		"that first counted it (#1705)")
	run.expectsReanchorDiscards(boundedByEvents, "the adopting channel's reconfigured close discards the units of "+
		"the new session no Interval can place: 1 unit of a-main in the same run (#1705)")
	run.waitForEveryChannel(scaleAdmissionBound, "LIVE")

	sampler := startSamplerForChannel(t, run.Harness, int(window.Seconds())+300, string(scaleChannelName(0)), "v720", "a-main")
	settled := run.waitForSettledRSS(scaleSettleCap)
	cost := run.measurePerChannelCost(scaleSoakCostWindow)
	cost["rssSettle"] = settled
	t.Logf("twenty channels settled: %v", cost)

	started := time.Now()
	adopted := false
	cycles := 0
	for time.Since(started)+cycle+scaleTail <= window {
		for index := range scaleChurnChannels {
			run.cutChannelInput(index)
		}
		for index := range scaleChurnChannels {
			run.waitForChannel(index, 60*time.Second, "FILLER")
		}
		time.Sleep(scaleOutage)
		for index := range scaleChurnChannels {
			run.restoreChannelInput(index)
		}
		for index := range scaleChurnChannels {
			run.waitForChannel(index, 60*time.Second, "LIVE")
		}
		// Between the first cycle's recovery and the second's cut, because a
		// format adoption on a node that is also churning is the interaction
		// this lane exists to watch and not a phase of its own.
		if !adopted {
			run.adoptNewFormat(adopting)
			adopted = true
		}
		time.Sleep(scaleHealthy)
		cycles++
	}
	if cycles < 2 {
		t.Fatalf("the soak window %s fitted %d cycles of %s; it measures nothing below two", window, cycles, cycle)
	}
	if !adopted {
		t.Fatalf("the soak window %s held no format adoption", window)
	}

	// Every channel is still on air, including the three that churned and the
	// one that changed format. A leak that took a channel off the grid is a
	// finding here rather than a smaller number in the growth series.
	run.waitForEveryChannel(2*time.Minute, "LIVE")

	stopProcess(sampler)
	run.retired = append(run.retired, sampler)
	rows := parseSamplerOutput(processText(sampler))
	if len(rows) < int(window.Seconds())/4 {
		t.Fatalf("the sampler produced %d rows over %s, too few to be a growth series", len(rows), window)
	}
	growth := summariseGrowth(rows)
	evidence := map[string]any{
		"window": window.String(), "channels": scaleSoakChannels, "churned": scaleChurnChannels,
		"cycles": cycles, "adoptedFormatOn": scaleChannelName(adopting),
		"growth": growth, "perChannelAtStart": cost,
		"perChannelAtEnd": run.measurePerChannelCost(scaleSoakCostWindow),
		"measuredOn":      run.measurementContext(),
	}
	dir := run.persistReport("scale-soak", evidence)
	t.Logf("%d channels, %d cycles over %s with one format adoption: %s; evidence in %s",
		scaleSoakChannels, cycles, window, growth, dir)

	for _, finding := range growth.findings() {
		t.Errorf("%s over %d cycles at %d channels; evidence in %s", finding, cycles, scaleSoakChannels, dir)
	}
	if !growth.fdsMeasured() {
		t.Errorf("the fd count was unreadable in %d of %d samples, so this run gates on two series and not three; evidence in %s",
			growth.FDsUnreadable, growth.Samples, dir)
	}
	// And the node-wide refusal gate, which is Close's own sweep: assertQuiet
	// scrapes /metrics with no channel filter, so this is all twenty channels
	// and not the one sample.py was watching.
	run.Close()
}

// adoptNewFormat restarts one channel's own encoder at a different frame size,
// so the node opens a new Configuration for a channel that is already on air.
// It is the one thing the fan-out cannot do: every channel behind it shares one
// stream, so a format change there would be twenty adoptions at once and no
// steady neighbours to compare against.
func (r *scaleRun) adoptNewFormat(index int) {
	r.t.Helper()
	before := r.formatChanges(index)
	// Its own relay stops first, or the channel would be fed two encoders at
	// once on one port.
	if relay := r.ownRelay[index]; relay != nil {
		stopProcess(relay)
		r.retired = append(r.retired, relay)
		delete(r.ownRelay, index)
	}
	encoder := r.videoEncoder()
	args := []string{"-hide_banner", "-loglevel", "error", "-re",
		"-f", "lavfi", "-i", "testsrc2=size=480x270:rate=25",
		"-f", "lavfi", "-i", "sine=frequency=1000:sample_rate=48000",
		"-map", "0:v", "-map", "1:a"}
	args = append(args, encoder...)
	args = append(args, "-c:a", "aac", "-b:a", "96k", "-f", "mpegts",
		fmt.Sprintf("udp://127.0.0.1:%d?pkt_size=1316", r.spec.Inputs[index]), "-progress", "pipe:1", "-nostats")
	adopting := startProcess(r.t, fmt.Sprintf("ffmpeg ch-%02d 480x270", index), "ffmpeg", args...)
	r.t.Cleanup(func() { stopProcess(adopting) })
	r.WaitFor(2*time.Minute, fmt.Sprintf("a format change on %s", scaleChannelName(index)), func() (bool, string, error) {
		now := r.formatChanges(index)
		return now > before, fmt.Sprintf("format_changes_total %v -> %v", before, now), nil
	})
	r.waitForChannel(index, 90*time.Second, "LIVE")
}

func (r *scaleRun) formatChanges(index int) float64 {
	body, err := r.metrics()
	if err != nil {
		return -1
	}
	total := 0.0
	prefix := fmt.Sprintf(`open_origin_format_changes_total{channel="%s"`, scaleChannelName(index))
	for name, value := range ParseMetrics(body) {
		if strings.HasPrefix(name, prefix) {
			total += value
		}
	}
	return total
}

// --- make scale-load --------------------------------------------------------

// TestFiftyChannelsAreAdmittedAndTheFiftyFirstIsRefusedOverBudget is the sizing
// claim, measured rather than argued: fifty channels of the shape node.maxUnits'
// default is priced in all reach LIVE with their declared tracks producing, and
// the fifty-first is refused for the reason the budget exists.
//
// over_budget and not at_capacity is the whole point, and it is why the
// generated document raises maxChannels by one: Admit answers role, then the
// count, then the budget, in that fixed order, so a node still at maxChannels
// fifty would answer at_capacity and the budget would never be consulted. The
// arithmetic behind that is checked without a process in scale_test.go; what is
// measured here is that the node really does it.
func TestFiftyChannelsAreAdmittedAndTheFiftyFirstIsRefusedOverBudget(t *testing.T) {
	if os.Getenv("SCALE_LOAD") != "1" {
		t.Skip("the scale load lane runs only through make scale-load")
	}
	// Twenty first, on this machine and in this run, because one point cannot
	// separate a per-channel slope from the node's own fixed cost and two can.
	// Task #147 subtracts them.
	var atTwenty map[string]any
	t.Run(fmt.Sprintf("%d-channels", scaleSoakChannels), func(t *testing.T) {
		twenty := startScaleRun(t, scaleSoakChannels, nil, scaleSoakNode)
		twenty.waitForEveryChannel(scaleAdmissionBound, "LIVE")
		twenty.waitForEveryTrack(scaleAdmissionBound)
		sampler := twenty.startSeries()
		settled := twenty.waitForSettledRSS(scaleSettleCap)
		atTwenty = twenty.measurePerChannelCost(scaleCostWindow)
		atTwenty["rssSettle"] = settled
		atTwenty["growth"] = twenty.stopSeries(sampler)
		t.Logf("twenty channels: %v", atTwenty)
		// Its own directory, because the report is the calibration input and a
		// measurement whose node.log, feed.log and growth series live somewhere
		// else is a number with nothing behind it.
		t.Logf("evidence in %s", twenty.persistReport("scale-load", map[string]any{
			"channels": scaleSoakChannels, "perChannel": atTwenty,
			"measuredOn": twenty.measurementContext(),
		}))
		twenty.Close()
	})
	if t.Failed() {
		t.Fatalf("the twenty-channel measurement did not complete, so the fifty-channel one has nothing to be read beside")
	}

	run := startScaleRun(t, scaleLoadChannels, nil, scaleLoadNode)
	offered := time.Now()
	run.waitForEveryChannel(scaleAdmissionBound, "LIVE")
	admitted := time.Since(offered).Round(time.Second)
	t.Logf("%d channels reached LIVE in %s", scaleLoadChannels, admitted)

	// LIVE is the channel's verdict; this is the tracks'. A channel whose audio
	// never produced is LIVE with a missing track, and "every one producing
	// inside a stated bound" is the claim.
	run.waitForEveryTrack(scaleAdmissionBound)
	producing := time.Since(offered).Round(time.Second)
	sampler := run.startSeries()
	settled := run.waitForSettledRSS(scaleSettleCap)
	atFifty := run.measurePerChannelCost(scaleCostWindow)
	atFifty["rssSettle"] = settled
	atFifty["growth"] = run.stopSeries(sampler)
	t.Logf("fifty channels: %v", atFifty)

	// The fifty-first. The document is rewritten and the node signalled, which
	// is the operator's own path: SIGHUP re-reads the sources and reconciles.
	//
	// The refusal is this lane's subject, so the WARN line it writes is declared
	// here rather than swept as a surprise -- and declared at the point that
	// creates it, so a run that never reached the reapply has nothing standing
	// permitted.
	run.expectsWarning("channel not admitted",
		"the fifty-first channel is offered on purpose and refused on purpose; the refusal is what this lane measures")
	before := run.reconciledLines()
	run.spec.Inputs = append(run.spec.Inputs, run.reserveOneMoreInput())
	if err := os.WriteFile(run.configPath, scaleDocument(run.spec), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := run.Harness.node.cmd.Process.Signal(syscall.SIGHUP); err != nil {
		t.Fatalf("signalling the node: %v", err)
	}
	var reconciled string
	run.WaitFor(2*time.Minute, "a reapply carrying the fifty-first channel", func() (bool, string, error) {
		lines := run.reconciledLines()
		if len(lines) <= len(before) {
			return false, fmt.Sprintf("%d reconcile lines", len(lines)), nil
		}
		reconciled = lines[len(lines)-1]
		return true, reconciled, nil
	})

	// The plan, from the node's own line: fifty-one channels considered, fifty
	// untouched, one rebuilt. A reapply that restarted the fifty already running
	// would be a different and much worse outcome than a refused fifty-first.
	for _, want := range []string{
		fmt.Sprintf("channels=%d", scaleLoadChannels+1),
		fmt.Sprintf("untouched=%d", scaleLoadChannels),
		"rebuilt=1",
	} {
		if !strings.Contains(reconciled, want) {
			t.Errorf("the reapply reported %q, which does not carry %q", reconciled, want)
		}
	}

	fiftyFirst := string(scaleChannelName(scaleLoadChannels))
	var refused *scaleStream
	var running int
	for _, stream := range run.streams() {
		if stream.ID == fiftyFirst {
			refused = &stream
			continue
		}
		if stream.Lifecycle == "running" {
			running++
		}
	}
	if running != scaleLoadChannels {
		t.Errorf("%d of the original %d channels are still running after the reapply", running, scaleLoadChannels)
	}
	if refused == nil {
		t.Fatalf("%s is absent from /api/streams; a refused channel stays visible", fiftyFirst)
	}
	if refused.Lifecycle != "rejected" || refused.Reason != hub.ReasonOverBudget {
		t.Errorf("%s is %s/%s, want rejected/%s -- at_capacity here would mean maxChannels answered before the budget did",
			fiftyFirst, refused.Lifecycle, refused.Reason, hub.ReasonOverBudget)
	}
	weight := hub.ReferenceChannelUnits
	want := hub.Budget{Weight: weight, Used: weight * scaleLoadChannels, Budget: weight * scaleLoadChannels}
	if refused.Budget == nil || *refused.Budget != want {
		t.Errorf("%s carries budget %+v, want %+v", fiftyFirst, refused.Budget, want)
	}

	dir := run.persistReport("scale-load", map[string]any{
		"channels": scaleLoadChannels, "liveIn": admitted.String(), "producingIn": producing.String(),
		"perChannelAtTwenty": atTwenty, "perChannelAtFifty": atFifty, "reconciled": reconciled,
		"fiftyFirst": refused, "measuredOn": run.measurementContext(),
	})
	t.Logf("evidence in %s", dir)
	run.Close()
}

// waitForEveryTrack waits until every declared track of every channel is
// producing, and names the ones that are not.
func (r *scaleRun) waitForEveryTrack(timeout time.Duration) {
	r.t.Helper()
	r.WaitFor(timeout, "every declared track of every channel producing", func() (bool, string, error) {
		var missing []string
		for _, stream := range r.streams() {
			declared := map[string]bool{}
			for _, track := range stream.Tracks {
				declared[track.ID] = track.Producing
			}
			for _, track := range []string{"v720", "a-main"} {
				if !declared[track] {
					missing = append(missing, stream.ID+"/"+track)
				}
			}
		}
		return len(missing) == 0, fmt.Sprintf("%d not producing: %s", len(missing), strings.Join(missing, " ")), nil
	})
}

// reserveOneMoreInput is the fifty-first channel's input port. It is never fed:
// the channel is refused before it is started, and a port the node never binds
// is one the reservation goes on holding.
func (r *scaleRun) reserveOneMoreInput() int {
	r.t.Helper()
	portHandover.Lock()
	defer portHandover.Unlock()
	socket, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.ParseIP("127.0.0.1")})
	if err != nil {
		r.t.Fatal(err)
	}
	port := socket.LocalAddr().(*net.UDPAddr).Port
	r.reservation.mu.Lock()
	r.reservation.udp[port] = socket
	r.reservation.mu.Unlock()
	return port
}

// reconciledLines is every "channels reconciled" line the node has logged, which
// is where the reapply's plan is summarised (cmd/open-origin/serve.go).
func (r *scaleRun) reconciledLines() []string {
	var lines []string
	for _, line := range strings.Split(processText(r.Harness.node), "\n") {
		if strings.Contains(line, "channels reconciled") {
			lines = append(lines, line)
		}
	}
	return lines
}
