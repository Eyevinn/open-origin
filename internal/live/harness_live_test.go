//go:build live

package live

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// This file is the reusable harness every `//go:build live` scenario builds
// on; it owns no test of its own. Harness owns the temporary runtime
// directory, an isolated set of ports held bound by portReservation from the
// kernel `:0` that picked them until their owner takes them (retried with
// freshly reserved ports and a freshly rendered config on a startup collision
// — whether the node's bind or a PTS tap's lost the race — never worked
// around by editing a committed port), the feed/node child processes and their captured
// logs, and cleanup: Close terminates every owned process, waits for it, and
// persistReport copies evidence to LIVE_REPORT_DIR/<test>-<timestamp>/ before
// the temporary directory is removed, so a failed or diagnostic run stays
// inspectable after the test process exits.
//
// WaitFor is the harness's central contract: every readiness or mutation wait
// is a poll against an observed product fact (a parsed metric, an HTTP
// response, a log line) on a deadline, never a blind time.Sleep standing in
// for readiness. A caller that cannot express its wait as an observe function
// is missing evidence, not missing a longer sleep.

type Ports struct{ Control, Public, Hi, Mid, Lo, RelayHi, RelayMid, RelayLo int }

type Process struct {
	name string
	cmd  *exec.Cmd
	mu   sync.Mutex
	log  bytes.Buffer
	done chan struct{}
	exit error
}

func (p *Process) text() string { p.mu.Lock(); defer p.mu.Unlock(); return p.log.String() }

func processText(p *Process) string {
	if p == nil {
		return "<not started>"
	}
	return p.text()
}

type lockedWriter struct{ process *Process }

func (w lockedWriter) Write(body []byte) (int, error) {
	w.process.mu.Lock()
	defer w.process.mu.Unlock()
	return w.process.log.Write(body)
}

type Harness struct {
	t                                                  *testing.T
	tmp                                                string
	ports                                              Ports
	feed, node                                         *Process
	retired                                            []*Process
	control, public                                    *http.Client
	controlBase, publicBase                            string
	configPath                                         string
	multicastGroup, multicastLocal, multicastInterface string
	rtp                                                bool
	taps                                               map[string]*udpPTSTap
	reservation                                        *portReservation
	nodePorts                                          []int
	closed                                             bool

	// movingCounters and allowedWarnings are what this scenario declares to the
	// teardown sweep; quiet_live_test.go owns both and the reason they are
	// per-scenario rather than global.
	movingCounters, allowedWarnings []quietDeclaration

	// encoder is the feed's -c:v flag set, resolved once per harness by
	// videoEncoder (encoder_test.go holds the choice and its unit tests). It is
	// per-harness rather than per-process so the chosen encoder is named in the
	// log of every scenario that produced evidence, not only the first one.
	encoderOnce sync.Once
	encoder     []string

	// choice is what this scenario pinned about its own feed before the harness
	// started one. See feedChoice.
	choice feedChoice
}

// feedChoice is the small set of things a scenario may pin about its own feed,
// and its zero value is what every M1 and M2 scenario has always had: the video
// encoder LIVE_VIDEO_ENCODER resolves to, AAC audio at 96 kb/s on every leg, and
// the feed started and producing frames before the node is started at all.
//
// It is a struct rather than three variadic options because the two lanes that
// use it are pinning a *codec* — the choice they make about video, audio and
// startup order is one choice, and a scenario that pinned half of it would
// measure a channel nobody runs.
//
// Why the pins are per-harness and not the LIVE_VIDEO_ENCODER environment
// variable, which already exists and would need no code: the variable is
// process-wide and this suite runs four harnesses at once, so a t.Setenv would
// either forbid t.Parallel in the pinning scenario or silently change the
// encoder under the three beside it. A scenario's evidence has to name the
// encoder that produced it (encoder_test.go's reason for the whole choice), and
// a run where that is decided by whichever test happened to reach Setenv first
// names nothing.
type feedChoice struct {
	// videoEncoder pins this harness's -c:v, overriding LIVE_VIDEO_ENCODER for
	// this scenario alone. Empty means the environment's choice, then auto.
	// A name this build of ffmpeg does not have is a failure here rather than a
	// substitution, for videoEncoder's own stated reason.
	videoEncoder string

	// audio replaces the `-c:a aac -b:a 96k` every leg otherwise carries. It is
	// the whole audio half of the command, so a scenario pinning it states the
	// codec, the rate and the layout together — the three things a dac3 or dec3
	// record has to match for internal/slate to have a silence for the track
	// (#108's matrix), and the three that are wrong together or right together.
	audio []string

	// coldStart starts the node with no feed at all, which is the one thing the
	// enforced startup order (feed first, then origin) exists to prevent and the
	// one scenario shape that needs it: a channel that goes on air on slate
	// before its first packet has ever arrived (GEN-5). The feed is started
	// later, by the scenario, with startColdStartFeed.
	coldStart bool
}

// portReservation is one scenario's claim on the eight ports it may use, and it
// keeps every one of them bound for as long as nothing else holds it.
//
// The idiom it replaces left a hole open. Binding `:0`, reading the number the
// kernel picked and closing the socket hands back a port that *nothing holds*:
// from that close until its real owner binds, the kernel is free to give the
// same number to another harness's `:0` — or to the source port of an ffmpeg
// UDP output, which draws from the same pool. At `-parallel 4` it does. The
// loser is not always the harness that lost the bind, either: Close checks that
// the ports this harness owned were let go, so a stranger sitting on a number
// this harness never gave to anyone is reported there as `remains bound`, a
// leak that never happened.
//
// The widest version of that window was not the milliseconds around a bind but
// whole tests. A template that names one input — quota, spill, watermark, rtp,
// multicast — leaves INPUT_MID_PORT and INPUT_LO_PORT with no owner at all, and
// the rtp and multicast shapes start no PTS taps, so their three relay numbers
// were free from reservation to Close. Those are the ports a thief had the best
// odds of taking, and they are the ones the reservation now never lets go of.
//
// A port therefore leaves the reservation only at the instant its owner takes
// it: takeUDP hands a live socket straight to a PTS tap with no window at all,
// and yield closes the node's own ports a few instructions before exec, under
// the read side of portHandover.
//
// A port whose owner deliberately goes away mid-scenario comes back the same
// way: cutLeg hands its relay port to reclaimUDP the instant the tap's socket
// closes, because a leg that stays cut for a minute is a minute of a number
// sitting free, and over one run those cuts left almost as many free
// port-seconds as the ports no template ever named.
//
// The window from stopNode to restartNode is left open for the node's *control
// and public* ports and closed for its *input* ports, and the two halves are
// left open and closed for the same reason.
//
// Open, for the control port: a control port that accepts a connection instead
// of refusing it while the node is down is a different fact from the one the
// restart scenarios assert, and holding it would fake the node's presence. That
// gap keeps the loud handling it always had — a lost bind says "address already
// in use", and newHarness retries with fresh ports.
//
// Closed, for the input ports, because nothing asserts anything about them
// while the node is down. Nothing here reads them, nothing measures them
// refusing, and a datagram sent to one during the gap is lost either way. What
// the gap *did* buy was #58: the number goes back to the kernel's pool, another
// harness's `:0` is handed it, and that harness's feed starts sending an
// unrelated transport stream to it. The restarted node then binds it with
// SO_REUSEPORT (ING-3, internal/ingest/reuseport_unix.go) — which on Darwin
// does not load-balance at all: the *last* binder takes every datagram, measured
// A=0 B=200. So the foreign stream is not a share of the input, it is the whole
// of it, and the node sees another channel's parameter sets change under it. So
// stopNode hands the input ports straight back to the reservation, whose sink
// goroutine reads and discards for as long as it holds them, and startNode's
// yield hands them back a few instructions before exec.
type portReservation struct {
	ports Ports
	mu    sync.Mutex
	tcp   map[int]net.Listener
	udp   map[int]*net.UDPConn
	sinks map[int]chan struct{}
}

// portHandover orders reservations against hand-overs, which is the one thing
// the plain sync.Mutex this replaced never did: that lock serialised callers
// *inside* reservePorts, but every port was released before use, so two
// sequential callers could still be handed the same number. Hand-overs are
// compatible with one another — they touch disjoint port sets — but every one
// of them must exclude the kernel `:0` calls that could be handed a number
// mid-flight, so a hand-over takes the read side and a reservation the write
// side. Every hand-over here is a handful of instructions; none of them waits
// on a child, because a read lock held across a process start would serialise
// this suite's harnesses behind each other's boots.
var portHandover sync.RWMutex

func reservePorts(t *testing.T) *portReservation {
	t.Helper()
	portHandover.Lock()
	defer portHandover.Unlock()
	r := &portReservation{tcp: make(map[int]net.Listener, 2), udp: make(map[int]*net.UDPConn, 6), sinks: map[int]chan struct{}{}}
	control := make([]int, 0, 2)
	for range 2 {
		listener, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		port := listener.Addr().(*net.TCPAddr).Port
		r.tcp[port] = listener
		control = append(control, port)
	}
	datagram := make([]int, 0, 6)
	for range 6 {
		socket, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.ParseIP("127.0.0.1")})
		if err != nil {
			t.Fatal(err)
		}
		port := socket.LocalAddr().(*net.UDPAddr).Port
		r.udp[port] = socket
		datagram = append(datagram, port)
	}
	r.ports = Ports{control[0], control[1], datagram[0], datagram[1], datagram[2], datagram[3], datagram[4], datagram[5]}
	return r
}

// takeUDP gives the caller the reservation's own live socket for a port, so that
// a PTS tap starts listening on the very socket the kernel picked — at the start
// of a scenario, or the one cutLeg reclaimed — rather than re-binding a number
// that was free in between. nil means the reservation is not holding it, which
// after a cut means the reclaim lost its bind; that caller binds it the old way
// and retries.
func (r *portReservation) takeUDP(port int) *net.UDPConn {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	socket, sink := r.udp[port], r.sinks[port]
	delete(r.udp, port)
	delete(r.sinks, port)
	r.mu.Unlock()
	if sink == nil {
		return socket
	}
	// A reclaimed socket is being read by a sink goroutine. Wake it with a
	// deadline in the past, wait for it to be gone, and hand over a socket that
	// no one else will ever read a packet from.
	_ = socket.SetReadDeadline(time.Now())
	<-sink
	_ = socket.SetReadDeadline(time.Time{})
	return socket
}

// yield releases ports whose owner is a child process, which cannot be handed
// an open socket. Callers hold portHandover's read side across this and the
// exec that follows it.
func (r *portReservation) yield(ports ...int) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, port := range ports {
		if listener, held := r.tcp[port]; held {
			_ = listener.Close()
			delete(r.tcp, port)
		}
		if socket, held := r.udp[port]; held {
			_ = socket.Close()
			delete(r.udp, port)
			delete(r.sinks, port)
		}
	}
}

func (r *portReservation) holdsTCP(port int) bool {
	if r == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	_, held := r.tcp[port]
	return held
}

func (r *portReservation) holdsUDP(port int) bool {
	if r == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	_, held := r.udp[port]
	return held
}

// reclaimUDP binds a port back into the reservation the moment its owner lets go
// of it, so that a scenario which cuts a leg for a minute is not offering that
// number to the kernel's pool for a minute. It is best effort by design: losing
// this bind means someone was handed the number in the microseconds it was
// free, which is the case restoreLeg's retry already exists for.
//
// The sink goroutine is not decoration. A bound socket nobody reads collects
// what the feed keeps sending, and this machine's receive buffer holds around
// four hundred kilobytes — one to two seconds of a leg. The tap that adopted
// such a socket forwarded all of it the instant the leg came back, and the node
// dated its recovery from that stale burst: the reopened-tap arm of
// TestALostInputFillsAndComesBackWithoutOverlappingANumber read the span closing
// 4.9s after the input returned, inside the 5s hysteresis it asserts, in four
// runs out of eleven. Reading and discarding for as long as the port is
// reclaimed is what makes "the harness holds this port" and "nothing reaches the
// node through it" the same statement.
func (r *portReservation) reclaimUDP(port int) {
	if r == nil {
		return
	}
	socket, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: port})
	if err != nil {
		return
	}
	sink := make(chan struct{})
	r.mu.Lock()
	r.udp[port] = socket
	r.sinks[port] = sink
	r.mu.Unlock()
	go func() {
		defer close(sink)
		buf := make([]byte, 64<<10)
		for {
			if _, _, err := socket.ReadFromUDP(buf); err != nil {
				return
			}
		}
	}()
}

// release drops everything still held: the ports this scenario never handed to
// anyone, at Close, and the whole set when a startup collision sends newHarness
// back for a fresh reservation. Closing a socket ends its sink goroutine's read,
// so the sinks need no separate stop.
func (r *portReservation) release() {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for port, listener := range r.tcp {
		_ = listener.Close()
		delete(r.tcp, port)
	}
	for port, socket := range r.udp {
		_ = socket.Close()
		delete(r.udp, port)
	}
}

// nodeOwnedPorts is the subset of this harness's ports that the rendered
// configuration will tell the node to bind. It is read from the template rather
// than assumed, because most templates name a single input: INPUT_MID_PORT and
// INPUT_LO_PORT appear only in the ladder-shaped ones, and a port no
// configuration mentions has nobody to hand it to. Yielding one of those would
// put an unowned number back in the kernel's pool for the length of the test,
// which is the window this whole type exists to close.
func (h *Harness) nodeOwnedPorts(template []byte) []int {
	ports := []int{h.ports.Control, h.ports.Public}
	for _, input := range []struct {
		placeholder string
		port        int
	}{{"INPUT_HI_PORT", h.ports.Hi}, {"INPUT_MID_PORT", h.ports.Mid}, {"INPUT_LO_PORT", h.ports.Lo}} {
		if bytes.Contains(template, []byte(input.placeholder)) {
			ports = append(ports, input.port)
		}
	}
	return ports
}

func newHarness(t *testing.T, template string) *Harness {
	t.Helper()
	return newHarnessWith(t, template, feedChoice{})
}

// newHarnessWith is newHarness with the feed pinned. See feedChoice.
func newHarnessWith(t *testing.T, template string, choice feedChoice) *Harness {
	t.Helper()
	h := &Harness{t: t, tmp: t.TempDir(), control: &http.Client{Timeout: 2 * time.Second}, public: &http.Client{Timeout: 2 * time.Second}}
	h.choice = choice
	h.rtp = template == "rtp"
	if template == "multicast" {
		h.multicastLocal = os.Getenv("LIVE_MULTICAST_LOCALADDR")
		var resolveErr error
		h.multicastInterface, resolveErr = interfaceNameForIP(h.multicastLocal)
		if resolveErr != nil {
			t.Fatal(resolveErr)
		}
		h.multicastGroup = fmt.Sprintf("239.192.%d.%d", time.Now().UnixNano()>>8&255, time.Now().UnixNano()&255)
	}
	// The two lines every node this harness starts logs on the way up. They are
	// declared here rather than by each scenario because both are facts about how
	// the harness renders a configuration: the control plane binds 127.0.0.1 with
	// no token, and SEGDIR is this harness's own temporary directory, which
	// already holds the scenario.cue rendered into it.
	h.expectsWarning("the control plane is unauthenticated",
		"every template binds the control plane to loopback with no token, which MON-10 allows there and says so once")
	h.expectsWarning("this spill directory holds files fluxpackr did not mark as its own",
		"SEGDIR is the harness's temporary directory, and the one entry a node with a spill directory finds unmarked is the scenario.cue rendered into it")
	t.Cleanup(h.Close)
	body, err := os.ReadFile(filepath.Join("..", "..", "hack", "live", template+".cue.tmpl"))
	if err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(h.tmp, "scenario.cue")
	h.configPath = configPath
	for attempt := 1; attempt <= 3; attempt++ {
		h.reservation.release()
		h.reservation = reservePorts(t)
		h.ports = h.reservation.ports
		h.nodePorts = h.nodeOwnedPorts(body)
		h.controlBase = fmt.Sprintf("http://127.0.0.1:%d", h.ports.Control)
		h.publicBase = fmt.Sprintf("http://127.0.0.1:%d", h.ports.Public)
		replacements := map[string]string{"CONTROL_PORT": fmt.Sprint(h.ports.Control), "PUBLIC_PORT": fmt.Sprint(h.ports.Public), "INPUT_HI_PORT": fmt.Sprint(h.ports.Hi), "INPUT_MID_PORT": fmt.Sprint(h.ports.Mid), "INPUT_LO_PORT": fmt.Sprint(h.ports.Lo), "SEGDIR": strconv.Quote(h.tmp), "MULTICAST_GROUP": h.multicastGroup, "MULTICAST_INTERFACE": h.multicastInterface}
		rendered, renderErr := RenderTemplate(body, replacements)
		if renderErr != nil {
			t.Fatal(renderErr)
		}
		if err := os.WriteFile(configPath, rendered, 0o600); err != nil {
			t.Fatal(err)
		}
		if template != "multicast" && !h.rtp {
			if err := h.startTaps(); err != nil {
				if attempt == 3 {
					t.Fatalf("PTS taps did not bind on attempt %d: %v", attempt, err)
				}
				h.stopTaps()
				continue
			}
		}
		// The enforced order — feed evidence first, then the origin — with the
		// one documented exception. A cold-start channel has no feed to take
		// evidence from, and the 10 s start deadline the order exists to protect
		// is not at risk: a channel that declares its tracks does not wait for
		// media to open its first Configuration, which is the whole property
		// under test.
		if !h.choice.coldStart {
			h.startFeed()
			h.WaitFor(15*time.Second, "feed progress", func() (bool, string, error) {
				log := processText(h.feed)
				return strings.Contains(log, "frame=") || h.rtp && strings.Contains(log, "-> clean"), log, nil
			})
		}
		if h.startNode(10 * time.Second) {
			return h
		}
		log := processText(h.node)
		if !strings.Contains(log, "address already in use") || attempt == 3 {
			t.Fatalf("fluxpackr did not start on attempt %d\n%s", attempt, h.diagnostics("startup", nil))
		}
		stopProcess(h.node)
		stopProcess(h.feed)
		h.stopTaps()
		h.node, h.feed = nil, nil
	}
	t.Fatal("unreachable")
	return nil
}

// startNode hands the node the ports its own configuration names and starts it.
// The release and the exec happen under the hand-over read lock and nothing
// else does: the lock is not held across the wait, because a read lock held for
// a whole startup would put every other harness's reservation behind this
// node's boot, and this suite measures things in tenths of a second. What is
// left uncovered is the child's own bind latency, which is the case the
// three-attempt retry in newHarness was written for and reports by name.
func (h *Harness) startNode(timeout time.Duration) bool {
	func() {
		portHandover.RLock()
		defer portHandover.RUnlock()
		h.reservation.yield(h.nodePorts...)
		h.node = startProcess(h.t, "fluxpackr", os.Getenv("FLUXPACKR_BIN"), "serve", "-config", h.configPath)
	}()
	return h.waitForNodeStartup(timeout)
}

func (h *Harness) restartNode() {
	if !h.startNode(10 * time.Second) {
		h.t.Fatalf("restarted fluxpackr did not become ready\n%s", h.diagnostics("restart", nil))
	}
}

func (h *Harness) waitForNodeStartup(timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		log := processText(h.node)
		if strings.Contains(log, "fluxpackr serving") {
			return true
		}
		if strings.Contains(log, "address already in use") {
			return false
		}
		time.Sleep(50 * time.Millisecond)
	}
	return false
}

func startProcess(t *testing.T, name, command string, args ...string) *Process {
	t.Helper()
	if command == "" {
		t.Fatalf("%s command is empty", name)
	}
	p := &Process{name: name, done: make(chan struct{})}
	p.cmd = exec.Command(command, args...)
	p.cmd.Stdout, p.cmd.Stderr = lockedWriter{p}, lockedWriter{p}
	if err := p.cmd.Start(); err != nil {
		t.Fatalf("starting %s: %v", name, err)
	}
	go func() {
		err := p.cmd.Wait()
		p.mu.Lock()
		p.exit = err
		p.mu.Unlock()
		close(p.done)
	}()
	return p
}

func (p *Process) exitStatus() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.exit
}

func (p *Process) hasExited() bool {
	if p == nil {
		return true
	}
	select {
	case <-p.done:
		return true
	default:
		return false
	}
}

// videoEncoder is the encoder half of this harness's feed command, resolved on
// first use and logged, so a scenario's persisted evidence names the encoder
// that produced it rather than leaving it to be inferred from the machine.
//
// A machine with neither encoder fails here, at the point the choice is made
// and with both names in the message. The alternative is what an unresolvable
// choice used to look like: ffmpeg exits immediately on an option it does not
// know, the harness waits out its full 15 s feed-progress deadline, and the
// scenario reports a timeout — a symptom that names neither the cause nor the
// fix.
func (h *Harness) videoEncoder() []string {
	h.encoderOnce.Do(func() {
		// A scenario's own pin beats the environment's, because the pin is the
		// scenario's subject: an HEVC filler lane run on VideoToolbox because
		// LIVE_VIDEO_ENCODER said so is not a slow HEVC lane, it is an AVC lane
		// with an HEVC name. It still goes through chooseVideoEncoder, so a pin
		// this ffmpeg cannot honour fails by name rather than falling back.
		requested := h.choice.videoEncoder
		if requested == "" {
			requested = os.Getenv(videoEncoderVar)
		}
		chosen, err := chooseVideoEncoder(requested, func(name string) bool {
			return ffmpegEncoders()[name]
		})
		if err != nil {
			h.t.Fatalf("choosing the feed's video encoder: %v", err)
		}
		h.t.Logf("feed video encoder: %s", chosen)
		h.encoder = videoEncoderArgs(chosen)
	})
	return h.encoder
}

func (h *Harness) startFeed() {
	if h.rtp {
		// The RTP feed drops a packet every 503 and reorders every 11 on purpose,
		// which is the lane's subject; a dropped unit is that loss arriving.
		h.expectsCounterToMove("fluxpackr_dropped_units_total",
			"the RTP feed is started with --rtp-loss-every 503, so the loss it injects is what this lane measures")
		h.feed = startProcess(h.t, "tsfeed RTP", "python3", filepath.Join("..", "..", "hack", "tsfeed", "tsfeed.py"),
			"--file", filepath.Join("..", "channel", "testdata", "capture.ts"), "--host", "127.0.0.1", "--port", fmt.Sprint(h.ports.Hi),
			"--transport", "rtp", "--rtp-loss-every", "503", "--rtp-reorder-every", "11", "--plan", "clean:300", "--loop")
		return
	}
	if h.multicastGroup != "" {
		args := []string{"-hide_banner", "-loglevel", "error", "-re", "-f", "lavfi", "-i", "testsrc2=size=640x360:rate=25", "-f", "lavfi", "-i", "sine=frequency=1000:sample_rate=48000", "-map", "0:v", "-map", "1:a"}
		args = append(args, h.videoEncoder()...)
		args = append(args, "-c:a", "aac", "-f", "mpegts", fmt.Sprintf("udp://%s:%d?pkt_size=1316&localaddr=%s", h.multicastGroup, h.ports.Hi, h.multicastLocal), "-progress", "pipe:1", "-nostats")
		h.feed = startProcess(h.t, "ffmpeg multicast", "ffmpeg", args...)
		return
	}
	h.startFeedWithSizes("640x360", "480x270", "320x180")
}

func (h *Harness) startFeedWithSizes(hi, mid, lo string) {
	encoder := h.videoEncoder()
	audio := h.choice.audio
	if audio == nil {
		audio = []string{"-c:a", "aac", "-b:a", "96k"}
	}
	leg := func(size string, port int) []string {
		args := []string{"-map", "0:v", "-map", "1:a", "-s:v", size}
		args = append(args, encoder...)
		args = append(args, audio...)
		return append(args, "-f", "mpegts",
			fmt.Sprintf("udp://127.0.0.1:%d?pkt_size=1316", port))
	}
	args := []string{"-hide_banner", "-loglevel", "error", "-re", "-f", "lavfi", "-i", "testsrc2=size=640x360:rate=25", "-f", "lavfi", "-i", "sine=frequency=1000:sample_rate=48000"}
	args = append(args, leg(hi, h.ports.RelayHi)...)
	args = append(args, leg(mid, h.ports.RelayMid)...)
	args = append(args, leg(lo, h.ports.RelayLo)...)
	args = append(args, "-progress", "pipe:1", "-nostats")
	h.feed = startProcess(h.t, "ffmpeg", "ffmpeg", args...)
}

func (h *Harness) stopFeed() {
	stopProcess(h.feed)
	h.retired = append(h.retired, h.feed)
	h.feed = nil
}

func (h *Harness) restartFeed() {
	h.startFeed()
	h.WaitFor(15*time.Second, "restarted ffmpeg frame progress", func() (bool, string, error) {
		log := processText(h.feed)
		return strings.Contains(log, "frame="), log, nil
	})
}

// startColdStartFeed starts the single leg a cold-start template names, at the
// size and rate the declaration states, and returns the instant ffmpeg first
// reported progress.
//
// It is a second feed shape rather than a size argument to the first because a
// cold-start channel is a different topology: one input carrying one video and
// one audio track, declared before it exists, against three legs of a ladder
// whose tracks are discovered. The size and the rate are arguments and not
// constants for the reason #77 was filed — a declaration that contradicts its
// own feed opens a Configuration boundary nobody expected — so the caller passes
// what its template declares and the two cannot drift apart in one file without
// drifting apart in the other.
//
// The encoder flag set is the lane's own (encoder_test.go), not the `-preset
// medium` of the recipe in the verification record under #107. That recipe was a
// person at a terminal watching one node; this runs beside three other harnesses
// under -parallel, where a medium-preset 720p HEVC encode does not keep up with
// `-re` and the feed becomes the subject. What matters is preserved and is
// asserted rather than assumed: `weightp=0`, so the channel that adopts these
// parameter sets is still fillable (#111).
func (h *Harness) startColdStartFeed(size string, rate int) time.Time {
	h.t.Helper()
	args := []string{"-hide_banner", "-loglevel", "error", "-re",
		"-f", "lavfi", "-i", fmt.Sprintf("testsrc2=size=%s:rate=%d", size, rate),
		"-f", "lavfi", "-i", "sine=frequency=1000:sample_rate=48000",
		"-map", "0:v", "-map", "1:a", "-pix_fmt", "yuv420p"}
	args = append(args, h.videoEncoder()...)
	args = append(args, "-c:a", "aac", "-b:a", "128k", "-ac", "1", "-f", "mpegts",
		fmt.Sprintf("udp://127.0.0.1:%d?pkt_size=1316", h.ports.RelayHi),
		"-progress", "pipe:1", "-nostats")
	h.feed = startProcess(h.t, "ffmpeg cold-start", "ffmpeg", args...)
	h.WaitFor(20*time.Second, "cold-start feed progress", func() (bool, string, error) {
		log := processText(h.feed)
		return strings.Contains(log, "frame="), log, nil
	})
	return time.Now()
}

// armLegReturns and legsReturnedAt are how a scenario timestamps "the input
// returned" without asking a clock on its own goroutine.
//
// The instant matters because a recovery is measured against a floor, and every
// millisecond between the media coming back and the reading being taken is
// subtracted from that recovery. Two things spend those milliseconds, and this
// suite has been bitten by both. ffmpeg's `-progress pipe:1` writes `frame=` on
// its own cadence, so a scenario that restarts an encoder and reads the clock
// when the first progress line lands is timing the logging: isolated margins of
// 5.29-5.35 s against a hard 5 s floor, and 4.29 s under a full suite. And a
// `time.Now()` after restoreLeg sits on a goroutine that has just blocked handing
// a socket over — takeUDP waits for the reclaim sink to exit — so on a loaded
// machine it can be scheduled back long after the taps beside it have forwarded:
// measured at 94 ms on 2026-09-04, which put the same 5 s floor at 4.906 s on the
// arm that never touches ffmpeg's stdout at all.
//
// The tap has neither problem. It stamps the datagram when it reads it, before
// parsing and before forwarding, so its instant is strictly earlier than the one
// the node can record as that media's arrival, and a floor measured from it is
// the floor rather than less. The datagram and not the first PES header in it:
// a leg carries up to a frame of continuation packets before the next header,
// and those milliseconds run the wrong way too.
//
// The earliest across the named legs, because a whole-channel outage recovers per
// track: every track's window is measured from an arrival no earlier than its
// leg's first datagram here, so the earliest of these is at or before anything
// the product could be counting from. A hysteresis that shrank still fails.
//
// A leg with no tap is skipped rather than refused: cutLeg deleted it and the tap
// restoreLeg puts back arms itself, because that tap's first datagram *is* the
// return.
func (h *Harness) armLegReturns(legs ...string) {
	for _, leg := range legs {
		if tap := h.taps[leg]; tap != nil {
			tap.armReturn()
		}
	}
}

func (h *Harness) legsReturnedAt(legs ...string) time.Time {
	h.t.Helper()
	var returned time.Time
	for _, leg := range legs {
		tap := h.taps[leg]
		if tap == nil {
			h.t.Fatalf("no %s tap to time the input's return from", leg)
		}
		var at time.Time
		h.WaitFor(20*time.Second, "a first datagram on the restored "+leg+" leg", func() (bool, string, error) {
			instant, ok := tap.returnedAt()
			at = instant
			return ok, fmt.Sprintf("%s returned=%t", leg, ok), nil
		})
		if returned.IsZero() || at.Before(returned) {
			returned = at
		}
	}
	return returned
}

func (h *Harness) stopNode(signal os.Signal) {
	if h.node == nil {
		return
	}
	_ = h.node.cmd.Process.Signal(signal)
	select {
	case <-h.node.done:
	case <-time.After(3 * time.Second):
		_ = h.node.cmd.Process.Kill()
		<-h.node.done
	}
	h.retired = append(h.retired, h.node)
	h.node = nil

	// The node's input ports are unowned from here until restartNode, and an
	// unowned UDP port is how one scenario's feed reaches another scenario's
	// node — see portReservation for why that is total rather than partial on
	// Darwin. The control and public ports stay free: something asserts what
	// they do while the node is down.
	portHandover.RLock()
	defer portHandover.RUnlock()
	for _, port := range h.nodePorts {
		if port == h.ports.Control || port == h.ports.Public {
			continue
		}
		h.reservation.reclaimUDP(port)
	}
}

// legPorts is the port pair one leg's PTS tap bridges: the port ffmpeg sends
// to, and the port the rendered configuration tells the node to read.
func (h *Harness) legPorts(leg string) (relay, input int) {
	switch leg {
	case "hi":
		return h.ports.RelayHi, h.ports.Hi
	case "mid":
		return h.ports.RelayMid, h.ports.Mid
	case "lo":
		return h.ports.RelayLo, h.ports.Lo
	}
	h.t.Fatalf("no such leg %q: the harness bridges hi, mid and lo", leg)
	return 0, 0
}

// cutLeg and restoreLeg interrupt one named leg.
//
// An earlier lo-only shape was not a decision so much as the only leg anything had
// needed to cut, and it quietly bounded what the harness could measure: on
// hack/live/ladder.cue.tmpl the audio track `a-main` rides the *hi* leg beside
// v1080, so for as long as "lo" was the only interruptible leg, **no test could
// interrupt the audio path at all**. A reproducer that expected missing audio
// positions therefore could not produce one, and read the healthy feed it was
// actually watching as a changed signature.
func (h *Harness) cutLeg(leg string) {
	tap := h.taps[leg]
	if tap == nil {
		return
	}
	// A cut lands wherever the stream happens to be, so the last datagram the
	// node saw can be half a PES packet, and the first after the restore can open
	// mid-packet too. The demux drops that unit and says so once per branch. It
	// is declared by the call that creates the condition rather than by each
	// scenario that cuts a leg, because it is the cut that makes it true and it
	// does not make it true every time: it was one dropped unit in six cycles of
	// the hysteresis lane on the report-only pass and nothing in the four other
	// lanes that cut. The two counters #79 was about are untouched by this and
	// stay at zero here.
	h.expectsCounterToMove("fluxpackr_dropped_units_total",
		"cutting a leg can leave the demux half a PES packet, which it drops")
	h.expectsWarning("a transport packet on this input could not be demuxed",
		"the same half a PES packet, announced once per branch")
	// The close and the reclaim run under one hand-over read lock, so the relay
	// port passes from the tap back to the reservation without ever being a
	// number the kernel could hand to anybody else.
	portHandover.RLock()
	defer portHandover.RUnlock()
	tap.Close()
	delete(h.taps, leg)
	relay, _ := h.legPorts(leg)
	h.reservation.reclaimUDP(relay)
}

func (h *Harness) restoreLeg(leg string) {
	// startTap adopts the socket cutLeg reclaimed, so the usual path here binds
	// nothing and cannot fail. The retry covers the one case that is left: the
	// reclaim itself lost, and the number is held by a stranger. That is worth
	// waiting out but not worth waiting out for long — a reservation that took
	// it keeps it for the whole of its own scenario, so a port still taken after
	// two seconds is reported by name rather than waited for.
	relay, input := h.legPorts(leg)
	var err error
	for attempt := 0; attempt < 20; attempt++ {
		if err = h.startTap(leg, relay, input); err == nil {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	h.t.Fatalf("%v", err)
}

// startTaps binds the three PTS taps and reports the first failure instead of
// ending the test: a tap bind lost the same release-then-bind race the node's
// "address already in use" retry in newHarness already covers, and the caller
// there retries with freshly reserved ports rather than treating one loser of
// that race differently from the other.
func (h *Harness) startTaps() error {
	h.taps = make(map[string]*udpPTSTap)
	if err := h.startTap("hi", h.ports.RelayHi, h.ports.Hi); err != nil {
		return err
	}
	if err := h.startTap("mid", h.ports.RelayMid, h.ports.Mid); err != nil {
		return err
	}
	return h.startTap("lo", h.ports.RelayLo, h.ports.Lo)
}

func (h *Harness) startTap(name string, listen, target int) error {
	// The reservation has held this port bound since the kernel picked it, so
	// the tap adopts that socket instead of re-binding a number that was free
	// in between. Only restoreLeg arrives with nothing to adopt: cutLeg closed
	// the tap's socket, and the port has been free since — which is why that
	// caller, and not this one, carries a retry.
	if socket := h.reservation.takeUDP(listen); socket != nil {
		h.taps[name] = adoptUDPPTSTap(socket, target)
		return nil
	}
	tap, err := newUDPPTSTap(listen, target)
	if err != nil {
		return fmt.Errorf("start %s PTS tap: %w", name, err)
	}
	h.taps[name] = tap
	return nil
}

func (h *Harness) stopTaps() {
	for _, tap := range h.taps {
		tap.Close()
	}
	h.taps = nil
}

func (h *Harness) metric(name string) (float64, bool, string, error) {
	body, err := h.metrics()
	if err != nil {
		return 0, false, string(body), err
	}
	value, ok := ParseMetrics(body)[name]
	return value, ok, string(body), nil
}

func (h *Harness) WaitFor(timeout time.Duration, description string, observe func() (bool, string, error)) {
	h.t.Helper()
	deadline := time.Now().Add(timeout)
	var last string
	var lastErr error
	for time.Now().Before(deadline) {
		ok, observation, err := observe()
		last, lastErr = observation, err
		if err == nil && ok {
			return
		}
		select {
		case <-time.After(100 * time.Millisecond):
		case <-h.t.Context().Done():
			h.t.Fatalf("%s\n%s", description, h.diagnostics(last, lastErr))
		}
	}
	h.t.Fatalf("timed out waiting for %s\n%s", description, h.diagnostics(last, lastErr))
}

func (h *Harness) get(client *http.Client, target string) ([]byte, int, error) {
	response, err := client.Get(target)
	if err != nil {
		return nil, 0, err
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	return body, response.StatusCode, err
}

func (h *Harness) metrics() ([]byte, error) {
	body, status, err := h.get(h.control, h.controlBase+"/metrics")
	if err == nil && status != 200 {
		err = fmt.Errorf("metrics status %d", status)
	}
	return body, err
}

func (h *Harness) diagnostics(last string, err error) string {
	return fmt.Sprintf("last=%q error=%v\nfeed:\n%s\nnode:\n%s", last, err, processText(h.feed), processText(h.node))
}

func stopProcess(p *Process) {
	if p == nil || p.cmd == nil || p.cmd.Process == nil {
		return
	}
	_ = p.cmd.Process.Signal(os.Interrupt)
	select {
	case <-p.done:
	case <-time.After(3 * time.Second):
		_ = p.cmd.Process.Kill()
		<-p.done
	}
}

func (h *Harness) Close() {
	if h.closed {
		return
	}
	h.closed = true
	// Before the node is stopped, because the sweep scrapes /metrics.
	h.assertQuiet()
	stopProcess(h.node)
	stopProcess(h.feed)
	h.stopTaps()
	// What these two loops check is that the processes this harness started let
	// go of the ports it handed them — not that the numbers are free, which is a
	// fact about the whole machine and none of this test's business. A port the
	// reservation still holds was never handed to anything and has nothing to
	// answer for, and skipping it is also what stops this check from reporting
	// the reservation's own socket as somebody else's leak.
	for _, port := range []int{h.ports.Control, h.ports.Public} {
		if port == 0 || h.reservation.holdsTCP(port) {
			continue
		}
		listener, err := net.Listen("tcp4", fmt.Sprintf("127.0.0.1:%d", port))
		if err != nil {
			h.t.Errorf("owned port %d remains bound: %v", port, err)
			continue
		}
		_ = listener.Close()
	}
	for _, port := range []int{h.ports.Hi, h.ports.Mid, h.ports.Lo, h.ports.RelayHi, h.ports.RelayMid, h.ports.RelayLo} {
		if port == 0 || h.reservation.holdsUDP(port) {
			continue
		}
		socket, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: port})
		if err != nil {
			h.t.Errorf("owned UDP port %d remains bound: %v", port, err)
			continue
		}
		_ = socket.Close()
	}
	h.reservation.release()
	if h.t.Failed() {
		h.persistReport("failure", nil)
	}
}

func (h *Harness) persistReport(kind string, evidence any) string {
	root := os.Getenv("LIVE_REPORT_DIR")
	if root == "" {
		root = filepath.Join(h.tmp, "reports")
	}
	dir := filepath.Join(root, strings.ReplaceAll(h.t.Name(), "/", "-")+"-"+time.Now().UTC().Format("20060102T150405.000000000Z"))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		h.t.Errorf("creating report: %v", err)
		return ""
	}
	sha, _ := exec.Command("git", "rev-parse", "HEAD").Output()
	ffmpeg, _ := exec.Command("ffmpeg", "-version").Output()
	report := map[string]any{"kind": kind, "test": h.t.Name(), "at": time.Now().UTC(), "sha": strings.TrimSpace(string(sha)), "go": runtime.Version(), "ffmpeg": strings.SplitN(string(ffmpeg), "\n", 2)[0], "evidence": evidence}
	body, _ := json.MarshalIndent(report, "", "  ")
	_ = os.WriteFile(filepath.Join(dir, "report.json"), body, 0o644)
	_ = os.WriteFile(filepath.Join(dir, "feed.log"), []byte(processText(h.feed)), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "node.log"), []byte(processText(h.node)), 0o644)
	for i, process := range h.retired {
		_ = os.WriteFile(filepath.Join(dir, fmt.Sprintf("retired-%02d-%s.log", i, strings.ReplaceAll(process.name, " ", "-"))), []byte(processText(process)), 0o644)
	}
	return dir
}

func repoRoot(t *testing.T) string {
	t.Helper()
	abs, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	return abs
}

// startSamplerFor runs hack/tsfeed/sample.py against this harness's node for at
// most seconds, and is stopped explicitly by whoever started it: sample.py's own
// --duration is a fixed loop rather than a "run until told", so callers pass a
// generous upper bound and terminate it early through the same SIGINT plumbing
// every other harness child uses.
//
// It lives here rather than beside the composed macOS lane that first needed it
// because RSS and goroutine count are not macOS facts. A soak that watches a
// channel for two hours needs exactly this sampler, and a second copy of it
// would be a second thing to keep honest.
func startSamplerFor(t *testing.T, h *Harness, seconds int, tracks ...string) *Process {
	t.Helper()
	sampler := startProcess(t, "sample.py", "python3",
		filepath.Join(repoRoot(t), "hack", "tsfeed", "sample.py"),
		"--control", h.controlBase, "--pid", strconv.Itoa(h.node.cmd.Process.Pid),
		"--duration", strconv.Itoa(seconds), "--channel", "ladder",
		"--tracks", strings.Join(tracks, ","))
	t.Cleanup(func() { stopProcess(sampler) })
	return sampler
}

type sampleRow struct {
	AtSeconds  float64 `json:"atSeconds"`
	RSSMB      float64 `json:"rssMB"`
	Goroutines int     `json:"goroutines"`
}

// parseSamplerOutput reads sample.py's own printed columns positionally
// (whitespace-split; every column sample.py prints is itself
// whitespace-free -- "fresh(...)" values and the trailing
// "lifecycle/health" column both use "/" rather than a space as their
// internal separator) rather than re-deriving RSS/goroutines from
// /metrics directly, so the evidence in the Markdown report is provably
// the same text sample.py's own stdout carries.
func parseSamplerOutput(text string) []sampleRow {
	var rows []sampleRow
	for _, line := range strings.Split(text, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 8 {
			continue
		}
		at, err := strconv.ParseFloat(fields[0], 64)
		if err != nil {
			continue // the header row, or a line sample.py never printed as data
		}
		rss, rssErr := strconv.ParseFloat(fields[6], 64)
		goroutines, goroutinesErr := strconv.Atoi(fields[7])
		if rssErr != nil || goroutinesErr != nil {
			continue
		}
		rows = append(rows, sampleRow{AtSeconds: at, RSSMB: rss, Goroutines: goroutines})
	}
	return rows
}
